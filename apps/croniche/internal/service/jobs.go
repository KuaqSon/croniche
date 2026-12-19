package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/KuaqSon/croniche/apps/croniche/internal/runner"
	"github.com/KuaqSon/croniche/apps/croniche/internal/schedule"
)

const (
	maxCommandBytes    = 100 * 1024 // Linux caps a single argument at 128 KiB
	maxTimeoutSec      = 7 * 24 * 3600
	maxRetries         = 10
	maxRetryBackoffSec = 3600
	// DefaultRetryBackoffSec is the first retry's delay when none is given.
	DefaultRetryBackoffSec = 60
	maxJobBytes            = 2 << 20 // command, workdir and environment together; the runner caps the encoded request
)

const (
	notUTF8     = "must be valid UTF-8" // JSON would silently change anything else on its way to the runner
	jobTooLarge = "command, working directory, environment and variables must total at most 2 MiB"
)

const (
	maxTags   = 10
	maxTagLen = 32
)

var tagName = regexp.MustCompile(`^[a-z0-9._-]+$`)

// TagRule is how a tag must look, for error messages.
const TagRule = "1 to 32 characters from a-z, 0-9, dot, underscore and dash"

// NormalizeTag lower-cases t and reports whether it is a valid tag.
func NormalizeTag(t string) (string, bool) {
	t = strings.ToLower(t)
	return t, len(t) <= maxTagLen && tagName.MatchString(t)
}

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// JobInput's JSON form is what a pending change stores as its payload.
type JobInput struct {
	Name        string            `json:"name"`
	Schedule    string            `json:"schedule"`
	Timezone    string            `json:"timezone"`
	Command     string            `json:"command"`
	Workdir     string            `json:"workdir"`
	Env         map[string]string `json:"env"`
	TimeoutSec  int               `json:"timeout_sec"`
	Enabled     bool              `json:"enabled"`
	VariableIDs []int64           `json:"variable_ids"`
	// RetryMax is how many more attempts a failed or timed-out run gets.
	RetryMax        int `json:"retry_max"`
	RetryBackoffSec int `json:"retry_backoff_sec"`
	// Tags are lower-case labels, stored sorted and without duplicates.
	Tags []string `json:"tags"`
	// Kind is KindShell (Command and Workdir) or KindHTTP (HTTP); empty means shell.
	Kind string           `json:"kind"`
	HTTP *runner.HTTPSpec `json:"http,omitempty"`
}

const (
	KindShell = "shell"
	KindHTTP  = "http"
)

// HTTPMethods are the methods an HTTP job may use.
var HTTPMethods = []string{"GET", "POST", "PUT", "PATCH", "DELETE", "HEAD", "OPTIONS"}

// JobFilter narrows ListJobs; the zero value matches every job.
type JobFilter struct {
	Tag     string // one exact tag
	Query   string // substring of the name, command or HTTP request, ignoring case
	Enabled *bool
}

type Job struct {
	ID int64
	JobInput
	LastScheduledAt, CreatedAt, UpdatedAt time.Time
}

// Scheduler is told about committed job changes. Sync on a disabled job removes it.
type Scheduler interface {
	Sync(Job) error
	Remove(id int64)
}

// SetScheduler is called once at startup; nil is allowed in tests.
func (s *Service) SetScheduler(sc Scheduler) {
	s.jobMu.Lock()
	defer s.jobMu.Unlock()
	s.sched = sc
}

// normalizeJob trims and normalizes in place, then validates everything that needs no database.
func normalizeJob(in *JobInput) error {
	in.Name, in.Schedule = strings.TrimSpace(in.Name), strings.TrimSpace(in.Schedule)
	in.Command = strings.ReplaceAll(in.Command, "\r\n", "\n")
	switch {
	case in.Name == "":
		return invalid("name", "is required")
	case !utf8.ValidString(in.Name):
		return invalid("name", notUTF8)
	case schedule.Validate("* * * * *", in.Timezone) != nil:
		return invalid("timezone", "is not a valid time zone")
	case schedule.Validate(in.Schedule, in.Timezone) != nil:
		return invalid("schedule", "is not a supported cron schedule")
	case in.TimeoutSec < 1 || in.TimeoutSec > maxTimeoutSec:
		return invalid("timeout_sec", "must be between 1 and 604800")
	case in.RetryMax < 0 || in.RetryMax > maxRetries:
		return invalid("retry_max", "must be between 0 and 10")
	case in.RetryBackoffSec < 1 || in.RetryBackoffSec > maxRetryBackoffSec:
		return invalid("retry_backoff_sec", "must be between 1 and 3600")
	}
	for k, v := range in.Env {
		if !envName.MatchString(k) {
			return invalid("env", "invalid variable name "+k)
		}
		if strings.ContainsRune(v, 0) {
			return invalid("env", "value of "+k+" must not contain NUL bytes")
		}
		if !utf8.ValidString(v) {
			return invalid("env", "value of "+k+" "+notUTF8)
		}
		if len(v) > maxValueBytes {
			return invalid("env", "value of "+k+" must be at most 64 KiB")
		}
	}
	if in.Env == nil {
		in.Env = map[string]string{}
	}
	if in.Kind == "" {
		in.Kind = KindShell
	}
	switch in.Kind {
	case KindShell:
		in.HTTP = nil
		if err := checkCommand(in); err != nil {
			return err
		}
	case KindHTTP:
		in.Command, in.Workdir = "", ""
		if err := normalizeHTTP(in); err != nil {
			return err
		}
	default:
		return invalid("kind", "must be shell or http")
	}
	tags := make([]string, 0, len(in.Tags))
	for _, t := range in.Tags {
		t, ok := NormalizeTag(t)
		if !ok {
			return invalid("tags", "must each be "+TagRule)
		}
		tags = append(tags, t)
	}
	slices.Sort(tags)
	in.Tags = slices.Compact(tags)
	if len(in.Tags) > maxTags {
		return invalid("tags", "must be at most 10")
	}
	in.VariableIDs = slices.Clone(in.VariableIDs)
	slices.Sort(in.VariableIDs)
	in.VariableIDs = slices.Compact(in.VariableIDs)
	if in.VariableIDs == nil {
		in.VariableIDs = []int64{}
	}
	return nil
}

func checkCommand(in *JobInput) error {
	switch {
	case strings.TrimSpace(in.Command) == "":
		return invalid("command", "is required")
	case len(in.Command) > maxCommandBytes:
		return invalid("command", "must be at most 100 KiB")
	case strings.ContainsRune(in.Command, 0):
		return invalid("command", "must not contain NUL bytes")
	case !utf8.ValidString(in.Command):
		return invalid("command", notUTF8)
	case !utf8.ValidString(in.Workdir):
		return invalid("workdir", notUTF8)
	case in.Workdir != "" && !filepath.IsAbs(in.Workdir):
		return invalid("workdir", "must be an absolute path")
	}
	return nil
}

// isToken reports whether s is an HTTP token (RFC 7230 tchar), as a header name must be.
func isToken(s string) bool {
	return s != "" && !strings.ContainsFunc(s, func(r rune) bool {
		return r > '~' || !(r >= '0' && r <= '9' || r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || strings.ContainsRune("!#$%&'*+-.^_`|~", r))
	})
}

// normalizeHTTP checks an HTTP job's request. The URL is checked only for its
// scheme: ${NAME} may stand anywhere in it, the host included.
func normalizeHTTP(in *JobInput) error {
	if in.HTTP == nil {
		return invalid("url", "is required")
	}
	h := *in.HTTP // a copy, so normalizing leaves the caller's spec alone
	in.HTTP = &h
	h.Method = strings.ToUpper(strings.TrimSpace(h.Method))
	if h.Method == "" {
		h.Method = "GET"
	}
	h.URL = strings.TrimSpace(h.URL)
	rest, ok := strings.CutPrefix(strings.ToLower(h.URL), "https://")
	if !ok {
		rest, ok = strings.CutPrefix(strings.ToLower(h.URL), "http://")
	}
	switch {
	case !slices.Contains(HTTPMethods, h.Method):
		return invalid("method", "must be one of "+strings.Join(HTTPMethods, ", "))
	case !ok || rest == "":
		return invalid("url", "must start with http:// or https://")
	case !utf8.ValidString(h.URL):
		return invalid("url", notUTF8)
	case strings.ContainsFunc(h.URL, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }):
		return invalid("url", "must not contain spaces or control characters")
	case len(h.Body) > maxCommandBytes:
		return invalid("body", "must be at most 100 KiB")
	case strings.ContainsRune(h.Body, 0):
		return invalid("body", "must not contain NUL bytes")
	case !utf8.ValidString(h.Body):
		return invalid("body", notUTF8)
	case h.ExpectStatus != 0 && (h.ExpectStatus < 100 || h.ExpectStatus > 599):
		return invalid("expect_status", "must be between 100 and 599, or 0 for any 2xx")
	}
	headers := make(map[string]string, len(h.Headers))
	seen := make(map[string]bool, len(h.Headers))
	for k, v := range h.Headers {
		lk := strings.ToLower(k)
		switch {
		case seen[lk]:
			return invalid("headers", "duplicate header "+k)
		case !isToken(k):
			return invalid("headers", "invalid header name "+k)
		case strings.EqualFold(k, "Host"):
			return invalid("headers", "Host cannot be set; put the host in the URL")
		case strings.ContainsAny(v, "\r\n\x00"):
			return invalid("headers", "value of "+k+" must not contain line breaks or NUL bytes")
		case !utf8.ValidString(v):
			return invalid("headers", "value of "+k+" "+notUTF8)
		}
		seen[lk] = true
		headers[k] = v
	}
	h.Headers = headers
	return nil
}

func jobNameTaken(tx *sql.Tx, name string, exceptID int64) (bool, error) {
	var n int
	err := tx.QueryRow(`SELECT COUNT(*) FROM jobs WHERE name=? AND id<>?`, name, exceptID).Scan(&n)
	return n > 0, err
}

// jobBytes is the size of what a job passes to the runner, before encoding;
// env replaces in.Env, so a run can count its variables too.
func jobBytes(in JobInput, env map[string]string) int {
	n := len(in.Command) + len(in.Workdir)
	if in.HTTP != nil {
		n += len(in.HTTP.URL) + len(in.HTTP.Body)
		for k, v := range in.HTTP.Headers {
			n += len(k) + len(v)
		}
	}
	for k, v := range env {
		n += len(k) + len(v)
	}
	return n
}

// checkVariables requires the assigned variables to exist and to fit, together
// with the rest of the job, in maxJobBytes.
func checkVariables(tx *sql.Tx, in JobInput) error {
	total := jobBytes(in, in.Env)
	for _, id := range in.VariableIDs {
		var n int
		err := tx.QueryRow(`SELECT length(name)+length(value) FROM variables WHERE id=?`, id).Scan(&n)
		if errors.Is(err, sql.ErrNoRows) {
			return invalid("variable_ids", fmt.Sprintf("variable %d does not exist", id))
		}
		if err != nil {
			return err
		}
		total += n
	}
	if total > maxJobBytes {
		return invalid("env", jobTooLarge)
	}
	return nil
}

func setJobVariables(tx *sql.Tx, id int64, ids []int64) error {
	if _, err := tx.Exec(`DELETE FROM job_variables WHERE job_id=?`, id); err != nil {
		return err
	}
	for _, v := range ids {
		if _, err := tx.Exec(`INSERT INTO job_variables(job_id,variable_id) VALUES(?,?)`, id, v); err != nil {
			return err
		}
	}
	return nil
}

const jobCols = `id,name,schedule,timezone,command,workdir,env,timeout_sec,enabled,retry_max,retry_backoff_sec,tags,kind,http,last_scheduled_at,created_at,updated_at`

type scanner interface{ Scan(...any) error }

func scanJob(r scanner) (Job, error) {
	var j Job
	var env, tags, spec string
	var en, last, c, u int64
	if err := r.Scan(&j.ID, &j.Name, &j.Schedule, &j.Timezone, &j.Command, &j.Workdir, &env, &j.TimeoutSec, &en, &j.RetryMax, &j.RetryBackoffSec, &tags, &j.Kind, &spec, &last, &c, &u); err != nil {
		return j, err
	}
	if spec != "" {
		if err := json.Unmarshal([]byte(spec), &j.HTTP); err != nil {
			return j, err
		}
		if j.HTTP.Headers == nil {
			j.HTTP.Headers = map[string]string{}
		}
	}
	if err := json.Unmarshal([]byte(env), &j.Env); err != nil {
		return j, err
	}
	if j.Env == nil {
		j.Env = map[string]string{}
	}
	j.Enabled = en != 0
	j.Tags = strings.Fields(tags)
	if j.Tags == nil {
		j.Tags = []string{}
	}
	j.LastScheduledAt, j.CreatedAt, j.UpdatedAt = fromMS(last), fromMS(c), fromMS(u)
	j.VariableIDs = []int64{}
	return j, nil
}

// httpColumn is the http column's value: the spec as JSON, or empty for a shell job.
func httpColumn(h *runner.HTTPSpec) (string, error) {
	if h == nil {
		return "", nil
	}
	// not json.Marshal: it escapes & < >, and search matches this text
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	err := enc.Encode(h)
	return strings.TrimSuffix(b.String(), "\n"), err
}

func loadJob(tx *sql.Tx, id int64) (Job, error) {
	j, err := scanJob(tx.QueryRow(`SELECT `+jobCols+` FROM jobs WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return j, ErrNotFound
	}
	if err != nil {
		return j, err
	}
	rows, err := tx.Query(`SELECT variable_id FROM job_variables WHERE job_id=? ORDER BY variable_id`, id)
	if err != nil {
		return j, err
	}
	defer rows.Close()
	for rows.Next() {
		var v int64
		if err := rows.Scan(&v); err != nil {
			return j, err
		}
		j.VariableIDs = append(j.VariableIDs, v)
	}
	return j, rows.Err()
}

func jobAudit(j Job) map[string]any {
	return map[string]any{"id": j.ID, "name": j.Name, "schedule": j.Schedule, "timezone": j.Timezone,
		"command": j.Command, "workdir": j.Workdir, "env": j.Env, "timeout_sec": j.TimeoutSec,
		"enabled": j.Enabled, "variable_ids": j.VariableIDs, "retry_max": j.RetryMax, "retry_backoff_sec": j.RetryBackoffSec, "tags": j.Tags,
		"kind": j.Kind, "http": j.HTTP}
}

func jobTarget(id int64) string { return fmt.Sprintf("job:%d", id) }

// nextUpdatedAt is strictly greater than the previous value, even if the clock stood still or went back.
func (s *Service) nextUpdatedAt(prev time.Time) int64 {
	return max(ms(s.now()), ms(prev)+1)
}

// notify tells the scheduler about committed jobs; the caller holds jobMu.
// A changed job also loses its pending retry, whose failure is then alerted.
func (s *Service) notify(jobs ...Job) error {
	for _, j := range jobs {
		s.cancelRetries(j.ID)
	}
	if s.sched == nil {
		return nil
	}
	var errs []error
	for _, j := range jobs {
		if err := s.sched.Sync(j); err != nil {
			errs = append(errs, err)
		}
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("job saved but not scheduled: %w", err)
	}
	return nil
}

func (s *Service) CreateJob(ctx context.Context, a Actor, in JobInput) (Job, error) {
	if err := normalizeJob(&in); err != nil {
		return Job{}, err
	}
	s.jobMu.Lock()
	defer s.jobMu.Unlock()
	var out Job
	err := s.inTx(ctx, func(tx *sql.Tx) (err error) {
		out, err = s.createJobTx(tx, a, in)
		return err
	})
	if err != nil {
		return Job{}, err
	}
	return out, s.notify(out)
}

// createJobTx inserts a normalized job; the caller holds jobMu and notifies after commit.
func (s *Service) createJobTx(tx *sql.Tx, a Actor, in JobInput) (Job, error) {
	if taken, err := jobNameTaken(tx, in.Name, 0); err != nil {
		return Job{}, err
	} else if taken {
		return Job{}, invalid("name", "already exists")
	}
	if err := checkVariables(tx, in); err != nil {
		return Job{}, err
	}
	env, err := json.Marshal(in.Env)
	if err != nil {
		return Job{}, err
	}
	spec, err := httpColumn(in.HTTP)
	if err != nil {
		return Job{}, err
	}
	now := ms(s.now())
	res, err := tx.Exec(`INSERT INTO jobs(name,schedule,timezone,command,workdir,env,timeout_sec,enabled,retry_max,retry_backoff_sec,tags,kind,http,last_scheduled_at,created_at,updated_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, in.Name, in.Schedule, in.Timezone, in.Command, in.Workdir, string(env),
		in.TimeoutSec, in.Enabled, in.RetryMax, in.RetryBackoffSec, strings.Join(in.Tags, " "), in.Kind, spec, now, now, now)
	if err != nil {
		return Job{}, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return Job{}, err
	}
	if err := setJobVariables(tx, id, in.VariableIDs); err != nil {
		return Job{}, err
	}
	out, err := loadJob(tx, id)
	if err != nil {
		return Job{}, err
	}
	return out, s.audit(tx, a, "job.create", jobTarget(id), nil, jobAudit(out))
}

func (s *Service) UpdateJob(ctx context.Context, a Actor, id int64, in JobInput) (Job, error) {
	if err := normalizeJob(&in); err != nil {
		return Job{}, err
	}
	s.jobMu.Lock()
	defer s.jobMu.Unlock()
	var out Job
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		old, err := loadJob(tx, id)
		if err != nil {
			return err
		}
		out, err = s.updateJobTx(tx, a, old, in)
		return err
	})
	if err != nil {
		return Job{}, err
	}
	return out, s.notify(out)
}

// updateJobTx replaces old with a normalized in; the caller holds jobMu and notifies after commit.
func (s *Service) updateJobTx(tx *sql.Tx, a Actor, old Job, in JobInput) (Job, error) {
	id := old.ID
	if taken, err := jobNameTaken(tx, in.Name, id); err != nil {
		return Job{}, err
	} else if taken {
		return Job{}, invalid("name", "already exists")
	}
	if err := checkVariables(tx, in); err != nil {
		return Job{}, err
	}
	env, err := json.Marshal(in.Env)
	if err != nil {
		return Job{}, err
	}
	spec, err := httpColumn(in.HTTP)
	if err != nil {
		return Job{}, err
	}
	last := ms(old.LastScheduledAt)
	if in.Schedule != old.Schedule || in.Timezone != old.Timezone || (in.Enabled && !old.Enabled) {
		last = ms(s.now())
	}
	if _, err := tx.Exec(`UPDATE jobs SET name=?,schedule=?,timezone=?,command=?,workdir=?,env=?,timeout_sec=?,enabled=?,retry_max=?,retry_backoff_sec=?,tags=?,kind=?,http=?,last_scheduled_at=?,updated_at=? WHERE id=?`,
		in.Name, in.Schedule, in.Timezone, in.Command, in.Workdir, string(env), in.TimeoutSec, in.Enabled, in.RetryMax, in.RetryBackoffSec, strings.Join(in.Tags, " "), in.Kind, spec, last,
		s.nextUpdatedAt(old.UpdatedAt), id); err != nil {
		return Job{}, err
	}
	if err := setJobVariables(tx, id, in.VariableIDs); err != nil {
		return Job{}, err
	}
	out, err := loadJob(tx, id)
	if err != nil {
		return Job{}, err
	}
	return out, s.audit(tx, a, "job.update", jobTarget(id), jobAudit(old), jobAudit(out))
}

// DeleteJob refuses a job that is running; while it deletes, no run of the job can start.
func (s *Service) DeleteJob(ctx context.Context, a Actor, id int64) error {
	s.jobMu.Lock()
	defer s.jobMu.Unlock()
	if err := s.reserveDelete(id); err != nil {
		return err
	}
	defer s.release(id)
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		old, err := loadJob(tx, id)
		if err != nil {
			return err
		}
		return s.deleteJobTx(tx, a, old)
	})
	if err != nil {
		return err
	}
	s.deleted(id)
	return nil
}

// reserveDelete keeps runs of the job from starting until release; the caller
// holds jobMu, so the lock order is jobMu then runMu.
func (s *Service) reserveDelete(id int64) error {
	s.runMu.Lock()
	defer s.runMu.Unlock()
	if _, ok := s.busy[id]; ok {
		return ErrJobRunning
	}
	s.busy[id] = busyEntry{deleting: true}
	return nil
}

// deleteJobTx deletes old; the caller holds jobMu and the reservation, and calls deleted after commit.
func (s *Service) deleteJobTx(tx *sql.Tx, a Actor, old Job) error {
	if _, err := tx.Exec(`DELETE FROM jobs WHERE id=?`, old.ID); err != nil {
		return err
	}
	return s.audit(tx, a, "job.delete", jobTarget(old.ID), jobAudit(old), nil)
}

// deleted cleans up after a committed delete; the caller holds jobMu and the
// reservation. The job's pending retry goes silently: its failure went with the job.
func (s *Service) deleted(id int64) {
	s.runMu.Lock()
	s.stopRetryLocked(id, false)
	s.runMu.Unlock()
	if err := os.RemoveAll(filepath.Join(s.dir, "logs", strconv.FormatInt(id, 10))); err != nil {
		slog.Error("remove job logs", "job", id, "err", err)
	}
	if s.sched != nil {
		s.sched.Remove(id)
	}
}

// SetEnabled changes all jobs in one transaction; jobs already in the requested state are left alone.
func (s *Service) SetEnabled(ctx context.Context, a Actor, ids []int64, enabled bool) error {
	ids = slices.Clone(ids)
	slices.Sort(ids)
	ids = slices.Compact(ids)
	action := "job.disable"
	if enabled {
		action = "job.enable"
	}
	s.jobMu.Lock()
	defer s.jobMu.Unlock()
	var changed []Job
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		for _, id := range ids {
			old, err := loadJob(tx, id)
			if err != nil {
				return err
			}
			if old.Enabled == enabled {
				continue
			}
			last := ms(old.LastScheduledAt)
			if enabled {
				last = ms(s.now())
			}
			if _, err := tx.Exec(`UPDATE jobs SET enabled=?,last_scheduled_at=?,updated_at=? WHERE id=?`,
				enabled, last, s.nextUpdatedAt(old.UpdatedAt), id); err != nil {
				return err
			}
			j, err := loadJob(tx, id)
			if err != nil {
				return err
			}
			if err := s.audit(tx, a, action, jobTarget(id), jobAudit(old), jobAudit(j)); err != nil {
				return err
			}
			changed = append(changed, j)
		}
		return nil
	})
	if err != nil {
		return err
	}
	return s.notify(changed...)
}

func (s *Service) GetJob(ctx context.Context, id int64) (Job, error) {
	var out Job
	err := s.inTx(ctx, func(tx *sql.Tx) (err error) {
		out, err = loadJob(tx, id)
		return
	})
	return out, err
}

// likeEscaper makes a string literal inside a LIKE pattern that uses ESCAPE '\'.
var likeEscaper = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

// where is the WHERE clause of f and its arguments.
func (f JobFilter) where() (string, []any) {
	var conds []string
	var args []any
	if f.Tag != "" {
		conds = append(conds, `(' '||tags||' ') LIKE '% '||?||' %' ESCAPE '\'`)
		args = append(args, likeEscaper.Replace(f.Tag))
	}
	if f.Query != "" {
		q := "%" + likeEscaper.Replace(f.Query) + "%"
		conds = append(conds, `(name LIKE ? ESCAPE '\' OR command LIKE ? ESCAPE '\' OR http LIKE ? ESCAPE '\')`)
		args = append(args, q, q, q)
	}
	if f.Enabled != nil {
		conds = append(conds, `enabled=?`)
		args = append(args, *f.Enabled)
	}
	if len(conds) == 0 {
		return "", nil
	}
	return " WHERE " + strings.Join(conds, " AND "), args
}

// ListJobs returns the jobs matching f ordered by name; limit <= 0 means no limit.
func (s *Service) ListJobs(ctx context.Context, f JobFilter, limit, offset int) ([]Job, error) {
	jobs := []Job{}
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		if limit <= 0 {
			limit = -1
		}
		where, args := f.where()
		args = append(args, limit, offset)
		page := ` FROM jobs` + where + ` ORDER BY name LIMIT ? OFFSET ?`
		rows, err := tx.Query(`SELECT `+jobCols+page, args...)
		if err != nil {
			return err
		}
		byID := map[int64]int{}
		for rows.Next() {
			j, err := scanJob(rows)
			if err != nil {
				rows.Close()
				return err
			}
			byID[j.ID] = len(jobs)
			jobs = append(jobs, j)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		// one query for the whole page; the connection is free again here
		vrows, err := tx.Query(`SELECT job_id,variable_id FROM job_variables
			WHERE job_id IN (SELECT id`+page+`) ORDER BY variable_id`, args...)
		if err != nil {
			return err
		}
		defer vrows.Close()
		for vrows.Next() {
			var jid, vid int64
			if err := vrows.Scan(&jid, &vid); err != nil {
				return err
			}
			j := &jobs[byID[jid]]
			j.VariableIDs = append(j.VariableIDs, vid)
		}
		return vrows.Err()
	})
	return jobs, err
}

// ListTags returns every tag in use, sorted.
func (s *Service) ListTags(ctx context.Context) ([]string, error) {
	set := map[string]bool{}
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.Query(`SELECT tags FROM jobs WHERE tags<>''`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var t string
			if err := rows.Scan(&t); err != nil {
				return err
			}
			for _, tag := range strings.Fields(t) {
				set[tag] = true
			}
		}
		return rows.Err()
	})
	tags := make([]string, 0, len(set))
	for t := range set {
		tags = append(tags, t)
	}
	slices.Sort(tags)
	return tags, err
}
