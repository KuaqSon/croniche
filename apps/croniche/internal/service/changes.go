package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
)

// Change is a job change proposed by an API token, applied only once a user approves it.
// Proposed is empty for a delete. JobID is set for update and delete, and for
// a create once it is approved.
type Change struct {
	ID            int64
	JobID         *int64
	Action        string // create, update or delete
	Proposed      JobInput
	BaseUpdatedAt *time.Time // the job's UpdatedAt when the change was proposed
	TokenID       int64
	Status        string // pending, approved, rejected or stale
	Reason        string // why a change went stale, or "token revoked"
	CreatedAt     time.Time
	ReviewedAt    *time.Time
}

var (
	ErrChangeStale  = errors.New("change is stale")
	ErrChangeClosed = errors.New("change is no longer pending")
	// ErrBaseStale refuses a proposal built from a read of the job that a later edit has overtaken.
	ErrBaseStale = errors.New("job changed since you read it; call get_job and propose again")
	// ErrChangeRevoked refuses to apply a change whose token was revoked; the change is rejected.
	ErrChangeRevoked = errors.New("the token that proposed this change was revoked")
)

func changeTarget(id int64) string { return fmt.Sprintf("change:%d", id) }

const changeCols = `id,job_id,action,payload,base_updated_at,proposed_by_token,status,reason,created_at,reviewed_at`

func scanChange(r scanner) (Change, error) {
	var c Change
	var jobID, base, reviewed sql.NullInt64
	var payload string
	var created int64
	if err := r.Scan(&c.ID, &jobID, &c.Action, &payload, &base, &c.TokenID, &c.Status, &c.Reason, &created, &reviewed); err != nil {
		return c, err
	}
	if c.Action != "delete" {
		c.Proposed.RetryBackoffSec = DefaultRetryBackoffSec // a payload from before retries existed has none
		c.Proposed.Kind = KindShell                         // nor from before HTTP jobs
	}
	if err := json.Unmarshal([]byte(payload), &c.Proposed); err != nil {
		return c, err
	}
	if jobID.Valid {
		c.JobID = &jobID.Int64
	}
	if base.Valid {
		t := fromMS(base.Int64)
		c.BaseUpdatedAt = &t
	}
	if reviewed.Valid {
		t := fromMS(reviewed.Int64)
		c.ReviewedAt = &t
	}
	c.CreatedAt = fromMS(created)
	return c, nil
}

func loadChange(tx *sql.Tx, id int64) (Change, error) {
	c, err := scanChange(tx.QueryRow(`SELECT `+changeCols+` FROM pending_changes WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return c, ErrNotFound
	}
	return c, err
}

func (s *Service) ProposeCreate(ctx context.Context, a Actor, in JobInput) (Change, error) {
	return s.propose(ctx, a, "create", nil, time.Time{}, &in)
}

// ProposeUpdate proposes in as the whole new job, not a patch.
func (s *Service) ProposeUpdate(ctx context.Context, a Actor, jobID int64, base time.Time, in JobInput) (Change, error) {
	return s.propose(ctx, a, "update", &jobID, base, &in)
}

func (s *Service) ProposeDelete(ctx context.Context, a Actor, jobID int64) (Change, error) {
	return s.propose(ctx, a, "delete", &jobID, time.Time{}, nil)
}

// noBidi rejects bidirectional control characters, which can reorder how a
// command looks to the reviewer.
func noBidi(in *JobInput) error {
	has := func(s string) bool {
		return strings.IndexFunc(s, func(r rune) bool { return unicode.Is(unicode.Bidi_Control, r) }) >= 0
	}
	for _, f := range [][2]string{{"name", in.Name}, {"command", in.Command}, {"workdir", in.Workdir}, {"schedule", in.Schedule}, {"timezone", in.Timezone}} {
		if has(f[1]) {
			return invalid(f[0], bidiMsg)
		}
	}
	for k, v := range in.Env {
		if has(k) || has(v) {
			return invalid("env", bidiMsg)
		}
	}
	if h := in.HTTP; h != nil {
		for _, f := range [][2]string{{"method", h.Method}, {"url", h.URL}, {"body", h.Body}} {
			if has(f[1]) {
				return invalid(f[0], bidiMsg)
			}
		}
		for k, v := range h.Headers {
			if has(k) || has(v) {
				return invalid("headers", bidiMsg)
			}
		}
	}
	return nil
}

const bidiMsg = "must not contain bidirectional control characters"

// propose validates like CreateJob and UpdateJob and records the change; the job is not touched.
func (s *Service) propose(ctx context.Context, a Actor, action string, jobID *int64, base time.Time, in *JobInput) (Change, error) {
	if a.Type != "token" {
		return Change{}, errors.New("only an API token can propose a job change")
	}
	payload := []byte("{}")
	if in != nil {
		if err := normalizeJob(in); err != nil {
			return Change{}, err
		}
		if err := noBidi(in); err != nil {
			return Change{}, err
		}
		var err error
		if payload, err = json.Marshal(in); err != nil {
			return Change{}, err
		}
	}
	c := Change{Action: action, JobID: jobID, TokenID: a.ID, Status: "pending", CreatedAt: fromMS(ms(s.now()))}
	var tokenName, jobName string
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		// a revoke that commits first leaves the token unable to propose
		err := tx.QueryRow(`SELECT name FROM api_tokens WHERE id=? AND revoked_at IS NULL`, a.ID).Scan(&tokenName)
		if errors.Is(err, sql.ErrNoRows) {
			return invalid("token", "is revoked")
		}
		if err != nil {
			return err
		}
		var old Job
		var baseMS *int64
		if jobID != nil {
			var err error
			if old, err = loadJob(tx, *jobID); err != nil {
				return err
			}
			// the proposal was built from a read that a later edit has overtaken
			if action == "update" && ms(old.UpdatedAt) != ms(base) {
				return ErrBaseStale
			}
			c.BaseUpdatedAt = &old.UpdatedAt
			jobName = old.Name
			b := ms(old.UpdatedAt)
			baseMS = &b
		}
		if in != nil {
			if taken, err := jobNameTaken(tx, in.Name, old.ID); err != nil {
				return err
			} else if taken {
				return invalid("name", "already exists")
			}
			if err := checkVariables(tx, *in); err != nil {
				return err
			}
			c.Proposed = *in
			if jobName == "" {
				jobName = in.Name
			}
		}
		res, err := tx.Exec(`INSERT INTO pending_changes(job_id,action,payload,base_updated_at,proposed_by_token,status,created_at)
			VALUES(?,?,?,?,?,'pending',?)`, jobID, action, string(payload), baseMS, a.ID, ms(c.CreatedAt))
		if err != nil {
			return err
		}
		if c.ID, err = res.LastInsertId(); err != nil {
			return err
		}
		after := map[string]any{"action": action, "job_id": jobID}
		if in != nil {
			after["job"] = in
		}
		return s.audit(tx, a, "change.propose", changeTarget(c.ID), nil, after)
	})
	if err != nil {
		return Change{}, err
	}
	// names only: the command, env and variables never leave the server
	s.notifyChange(a.ID, c.ID, fmt.Sprintf("Croniche: agent %q proposed to %s job %q (change #%d). Review it in Approvals.",
		clip(tokenName), action, clip(jobName), c.ID))
	return c, nil
}

func (s *Service) GetChange(ctx context.Context, id int64) (Change, error) {
	var out Change
	err := s.inTx(ctx, func(tx *sql.Tx) (err error) {
		out, err = loadChange(tx, id)
		return
	})
	return out, err
}

// ListChanges returns changes newest first; an empty status matches all, limit <= 0 means no limit.
func (s *Service) ListChanges(ctx context.Context, status string, limit, offset int) ([]Change, error) {
	if limit <= 0 {
		limit = -1
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+changeCols+` FROM pending_changes WHERE ?1='' OR status=?1
		ORDER BY id DESC LIMIT ?2 OFFSET ?3`, status, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Change{}
	for rows.Next() {
		c, err := scanChange(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *Service) CountPendingChanges(ctx context.Context) (n int, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pending_changes WHERE status='pending'`).Scan(&n)
	return
}

// ApproveChange applies a pending change as a by a, checking that the job is
// unchanged since the proposal. The check, the job write and the change's new
// status commit in one transaction. A change that can no longer apply is
// recorded as stale, audited, and returned with ErrChangeStale; one whose token
// was revoked is rejected, audited, and returned with ErrChangeRevoked. Any other
// error returns the zero Change.
//
// It holds jobMu throughout, like every job write; a delete also reserves the
// job under runMu, taken after jobMu as in DeleteJob.
func (s *Service) ApproveChange(ctx context.Context, a Actor, id int64) (Change, error) {
	s.jobMu.Lock()
	defer s.jobMu.Unlock()
	c, err := s.GetChange(ctx, id)
	if err != nil {
		return Change{}, err
	}
	if c.Status != "pending" {
		return Change{}, ErrChangeClosed
	}
	if c.Action == "delete" {
		if err := s.reserveDelete(*c.JobID); err != nil {
			return Change{}, err
		}
		defer s.release(*c.JobID)
	}
	var job Job
	var stale string
	var revoked bool
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		// re-read: a reject may have closed it since
		if c, err = loadChange(tx, id); err != nil {
			return err
		}
		if c.Status != "pending" {
			return ErrChangeClosed
		}
		if err := tx.QueryRow(`SELECT revoked_at IS NOT NULL FROM api_tokens WHERE id=?`, c.TokenID).Scan(&revoked); err != nil {
			return err
		}
		if revoked {
			now := fromMS(ms(s.now()))
			c.Status, c.Reason, c.ReviewedAt = "rejected", "token revoked", &now
			if _, err := tx.Exec(`UPDATE pending_changes SET status=?,reason=?,reviewed_at=? WHERE id=?`, c.Status, c.Reason, ms(now), id); err != nil {
				return err
			}
			return s.audit(tx, a, "change.approve", changeTarget(id), nil, map[string]any{"result": "rejected", "reason": c.Reason})
		}
		if job, stale, err = s.applyChange(tx, a, c); err != nil {
			return err
		}
		c.Status, c.Reason = "approved", stale
		if stale != "" {
			c.Status = "stale"
		} else if c.Action == "create" {
			c.JobID = &job.ID
		}
		now := fromMS(ms(s.now()))
		c.ReviewedAt = &now
		if _, err := tx.Exec(`UPDATE pending_changes SET status=?,reason=?,reviewed_at=?,job_id=? WHERE id=?`,
			c.Status, c.Reason, ms(now), c.JobID, id); err != nil {
			return err
		}
		if stale != "" {
			return s.audit(tx, a, "change.approve", changeTarget(id), nil, map[string]any{"result": "stale", "reason": stale})
		}
		return s.audit(tx, a, "change.approve", changeTarget(id), nil, map[string]any{"action": c.Action, "job_id": c.JobID})
	})
	switch {
	case err != nil:
		return Change{}, err
	case revoked:
		return c, ErrChangeRevoked
	case stale != "":
		return c, ErrChangeStale
	case c.Action == "delete":
		s.deleted(job.ID)
		return c, nil
	}
	return c, s.notify(job)
}

// applyChange writes c's job change, or returns why it no longer applies.
// Every stale check comes before any write.
func (s *Service) applyChange(tx *sql.Tx, a Actor, c Change) (job Job, stale string, err error) {
	var old Job
	if c.Action != "create" {
		old, err = loadJob(tx, *c.JobID)
		if errors.Is(err, ErrNotFound) {
			return Job{}, "the job no longer exists", nil
		}
		if err != nil {
			return Job{}, "", err
		}
		if ms(old.UpdatedAt) != ms(*c.BaseUpdatedAt) {
			return Job{}, "the job changed after this change was proposed", nil
		}
		if c.Action == "delete" {
			return old, "", s.deleteJobTx(tx, a, old)
		}
	}
	in := c.Proposed
	if taken, err := jobNameTaken(tx, in.Name, old.ID); err != nil || taken {
		return Job{}, "a job with this name already exists", err
	}
	for _, v := range in.VariableIDs {
		var n int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM variables WHERE id=?`, v).Scan(&n); err != nil || n == 0 {
			return Job{}, fmt.Sprintf("variable %d no longer exists", v), err
		}
	}
	if c.Action == "create" {
		job, err = s.createJobTx(tx, a, in)
	} else {
		job, err = s.updateJobTx(tx, a, old, in)
	}
	// e.g. a variable grew past the size limit since the proposal
	if ve := (*ValidationError)(nil); errors.As(err, &ve) {
		return Job{}, ve.Error(), nil
	}
	return job, "", err
}

// RejectChange closes a pending change without applying it.
func (s *Service) RejectChange(ctx context.Context, a Actor, id int64) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		c, err := loadChange(tx, id)
		if err != nil {
			return err
		}
		if c.Status != "pending" {
			return ErrChangeClosed
		}
		if _, err := tx.Exec(`UPDATE pending_changes SET status='rejected',reviewed_at=? WHERE id=?`, ms(s.now()), id); err != nil {
			return err
		}
		return s.audit(tx, a, "change.reject", changeTarget(id), nil, map[string]any{"action": c.Action, "job_id": c.JobID})
	})
}
