package service

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/KuaqSon/croniche/apps/croniche/internal/runlog"
	"github.com/KuaqSon/croniche/apps/croniche/internal/runner"
	"github.com/KuaqSon/croniche/apps/croniche/internal/schedule"
	"github.com/KuaqSon/croniche/apps/croniche/internal/secret"
)

type Run struct {
	ID, JobID int64
	// Status is a runs.status value, or "stopping" for a running run that
	// was asked to stop and whose process has not exited yet.
	Trigger, Status, Reason string
	ScheduledAt, FinishedAt *time.Time
	StartedAt               time.Time
	ExitCode                *int
	MissedCount             int
	LogBytes                int64
	Attempt                 int // 1 for the first try, then 2, 3, … for retries
}

// errNotResponding ends a run whose runner is still silent well after the job's timeout.
var errNotResponding = errors.New("runner not responding")

type claimResult int

const (
	claimed   claimResult = iota // the caller now owns the job and must release it
	busy                         // another run is in flight
	rejected                     // shutting down or being deleted
	duplicate                    // the same scheduled instant is already in flight
)

// busyEntry describes why a job is reserved. at is the scheduled instant in
// unix milliseconds, the precision the database keeps; hasAt is false for manual runs.
type busyEntry struct {
	deleting bool
	noRetry  bool // the job changed during the run, so a failure is not retried
	hasAt    bool
	at       int64
	stop     *runStop // set once the run's row exists and it is about to execute
}

// runStop lets StopRun cancel one launch. Only the launch records the run's
// result, so a stop and a run that ends on its own never both write it.
type runStop struct {
	runID     int64
	ctx       context.Context // the launch's context; cancelled with a stopCause
	cancel    context.CancelCauseFunc
	requested bool          // a StopRun has asked; guarded by runMu
	stopped   bool          // the stop decided the result; written before done is closed
	done      chan struct{} // closed once the result is recorded
}

// stopCause is the reason recorded for a stopped run.
type stopCause string

func (c stopCause) Error() string { return string(c) }

// stopWait bounds how long StopRun waits for the stopped run to be recorded; tests shorten it.
var stopWait = 5 * time.Second

// claim reserves the job for a run. For claimed and busy it also counts the
// caller in wg, which the caller must Done. Add happens under runMu while not
// closing, so it cannot race with Shutdown's Wait.
func (s *Service) claim(id int64, at *time.Time) claimResult {
	s.runMu.Lock()
	defer s.runMu.Unlock()
	return s.claimLocked(id, at)
}

// claimLocked is claim for a caller that holds runMu.
func (s *Service) claimLocked(id int64, at *time.Time) claimResult {
	if s.closing {
		return rejected
	}
	e, present := s.busy[id]
	e2 := busyEntry{}
	if at != nil {
		e2 = busyEntry{hasAt: true, at: ms(*at)}
	}
	switch {
	case e.deleting:
		return rejected
	case present && e.hasAt && e2.hasAt && e.at == e2.at:
		return duplicate
	case present:
		s.wg.Add(1)
		return busy
	}
	s.busy[id] = e2
	s.wg.Add(1)
	return claimed
}

// release frees the job. A retry that came due while the job was reserved
// for a delete that did not commit runs now.
func (s *Service) release(id int64) {
	s.runMu.Lock()
	delete(s.busy, id)
	p := s.retries[id]
	due := p != nil && p.due
	s.runMu.Unlock()
	if due {
		s.fireRetry(id, p)
	}
}

// Fire starts a scheduled run and returns at once. A job that is still running
// gets a skipped row instead; a disabled or deleted job gets nothing. The new
// instant replaces a retry still waiting from an earlier one, except while the
// job is reserved for a delete, which settles that retry itself.
func (s *Service) Fire(jobID int64, scheduledAt time.Time) {
	s.runMu.Lock()
	if !s.busy[jobID].deleting {
		s.stopRetryLocked(jobID, true)
	}
	r := s.claimLocked(jobID, &scheduledAt)
	s.runMu.Unlock()
	s.start(jobID, r, "schedule", &scheduledAt, 1)
}

// start acts on a claim made without an actor, by Fire or a retry: it runs
// the attempt in the background when claimed and records it as skipped when busy.
func (s *Service) start(jobID int64, r claimResult, trigger string, at *time.Time, attempt int) {
	switch r {
	case claimed:
		go func() {
			defer s.wg.Done()
			l, ok, err := s.begin(s.runCtx, jobID, trigger, at, nil, attempt)
			switch {
			case err != nil:
				s.release(jobID)
				slog.Error("start run", "job", jobID, "attempt", attempt, "err", err)
			case ok:
				status, shutdown := s.execute(jobID, l)
				s.finish(jobID, l, status, shutdown)
			default:
				s.release(jobID)
				if l.runID != 0 {
					s.alert(l.runID)
				}
			}
		}()
	case busy:
		defer s.wg.Done()
		if err := s.recordSkipped(jobID, trigger, at, attempt); err != nil {
			slog.Error("record skipped run", "job", jobID, "err", err)
		}
	}
}

// RunNow starts a manual run, even for a disabled job, and returns its id once it is recorded.
func (s *Service) RunNow(ctx context.Context, a Actor, jobID int64) (int64, error) {
	switch s.claim(jobID, nil) {
	case busy:
		s.wg.Done()
		return 0, ErrJobRunning
	case rejected:
		s.runMu.Lock()
		closing := s.closing
		s.runMu.Unlock()
		if closing {
			return 0, ErrShuttingDown
		}
		return 0, ErrJobRunning
	}
	l, ok, err := s.begin(ctx, jobID, "manual", nil, &a, 1)
	if err != nil || !ok {
		s.release(jobID)
		if err == nil && l.runID != 0 {
			s.alert(l.runID)
		}
		s.wg.Done()
		return l.runID, err // a run recorded as failed has an id but nothing to execute
	}
	go func() {
		defer s.wg.Done()
		status, shutdown := s.execute(jobID, l)
		s.finish(jobID, l, status, shutdown)
	}()
	return l.runID, nil
}

type launch struct {
	runID   int64
	req     runner.Request
	secrets []string

	stop *runStop

	trigger              string
	at                   *time.Time
	attempt              int
	retryMax, backoffSec int
}

type varValue struct {
	name, kind string
	raw        []byte
}

// oldRunnerCommand is what a runner that predates HTTP jobs runs instead of
// an HTTP job's request, which it does not know about.
// ponytail: a plain shell line instead of a protocol version handshake; the
// runner and the app ship in one binary, so only a runner left unrestarted
// after an upgrade ever runs it.
const oldRunnerCommand = `echo "croniche-runner is too old for HTTP jobs; restart it" >&2; exit 1`

// begin loads the job with its variables and records the run in one transaction.
// ok is false when there is nothing to execute: a disabled job on a schedule or
// a retry, a repeated scheduled instant, or a run recorded as failed before it started.
func (s *Service) begin(ctx context.Context, id int64, trigger string, at *time.Time, a *Actor, attempt int) (l launch, ok bool, err error) {
	unattended := trigger == "schedule" || attempt > 1
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		job, err := loadJob(tx, id)
		if err != nil {
			return err
		}
		if unattended && !job.Enabled {
			return nil
		}
		vars, err := jobVariables(tx, id)
		if err != nil {
			return err
		}
		env := map[string]string{}
		var secrets []string
		status, reason := "running", ""
		for _, v := range vars {
			val := string(v.raw)
			if v.kind == "secret" {
				plain, err := s.box.Open(v.raw)
				if err != nil {
					status, reason = "failed", "cannot decrypt secret "+v.name
					break
				}
				val = string(plain)
				secrets = append(secrets, val)
			}
			env[v.name] = val
		}
		for k, v := range job.Env {
			env[k] = v
		}
		// checked when the job is saved, but its variables may have grown since
		if status == "running" && jobBytes(job.JobInput, env) > maxJobBytes {
			status, reason = "failed", jobTooLarge
		}
		runID, inserted, err := insertRun(tx, id, trigger, at, attempt, status, reason, ms(s.now()), 0)
		if err != nil || !inserted {
			return err
		}
		if at != nil {
			if err := advance(tx, id, *at); err != nil {
				return err
			}
		}
		if a != nil {
			if err := s.audit(tx, *a, "job.run", jobTarget(id), nil, map[string]any{"run_id": runID}); err != nil {
				return err
			}
		}
		l.runID = runID
		retryMax := job.RetryMax
		if !job.Enabled {
			retryMax = 0 // a retry would not run, so this attempt is the last
		}
		if status == "running" {
			ok = true
			if job.Kind == KindHTTP {
				job.Command = oldRunnerCommand
			}
			l = launch{runID: runID, secrets: secrets, req: runner.Request{
				Command: job.Command, Workdir: job.Workdir, Env: env, TimeoutSec: job.TimeoutSec, HTTP: job.HTTP},
				trigger: trigger, at: at, attempt: attempt, retryMax: retryMax, backoffSec: job.RetryBackoffSec}
		}
		return nil
	})
	if errors.Is(err, ErrNotFound) && unattended {
		err = nil
	}
	if err != nil {
		return launch{}, false, err // the commit may have failed after l was filled in
	}
	if ok {
		st := &runStop{runID: l.runID, done: make(chan struct{})}
		st.ctx, st.cancel = context.WithCancelCause(s.runCtx)
		s.runMu.Lock()
		e := s.busy[id]
		e.stop = st
		s.busy[id] = e
		s.runMu.Unlock()
		l.stop = st
	}
	return l, ok, nil
}

func jobVariables(tx *sql.Tx, jobID int64) ([]varValue, error) {
	rows, err := tx.Query(`SELECT name,kind,value FROM variables WHERE id IN
		(SELECT variable_id FROM job_variables WHERE job_id=?) ORDER BY name`, jobID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []varValue
	for rows.Next() {
		var v varValue
		if err := rows.Scan(&v.name, &v.kind, &v.raw); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// insertRun adds a row; inserted is false when the scheduled instant already has that attempt.
func insertRun(tx *sql.Tx, jobID int64, trigger string, at *time.Time, attempt int, status, reason string, now int64, missed int) (id int64, inserted bool, err error) {
	var sched, finished any
	if at != nil {
		sched = ms(*at)
	}
	if status != "running" {
		finished = now
	}
	res, err := tx.Exec(`INSERT INTO runs(job_id,trigger,scheduled_at,attempt,started_at,finished_at,status,reason,missed_count)
		VALUES(?,?,?,?,?,?,?,?,?) ON CONFLICT DO NOTHING`, jobID, trigger, sched, attempt, now, finished, status, reason, missed)
	if err != nil {
		return 0, false, err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return 0, false, err
	}
	id, err = res.LastInsertId()
	return id, err == nil, err
}

// advance moves last_scheduled_at forward only; updated_at is not touched.
func advance(tx *sql.Tx, jobID int64, t time.Time) error {
	_, err := tx.Exec(`UPDATE jobs SET last_scheduled_at=max(last_scheduled_at,?) WHERE id=?`, ms(t), jobID)
	return err
}

func (s *Service) recordSkipped(id int64, trigger string, at *time.Time, attempt int) error {
	return s.inTx(s.runCtx, func(tx *sql.Tx) error {
		job, err := loadJob(tx, id)
		if errors.Is(err, ErrNotFound) || (err == nil && !job.Enabled) {
			return nil
		}
		if err != nil {
			return err
		}
		if _, _, err := insertRun(tx, id, trigger, at, attempt, "skipped", "previous run still running", ms(s.now()), 0); err != nil {
			return err
		}
		if at == nil {
			return nil
		}
		return advance(tx, id, *at)
	})
}

// execute runs the job and records the outcome; shutdown reports a run cut
// short by Shutdown. The job stays reserved by the caller until it returns.
func (s *Service) execute(jobID int64, l launch) (status string, shutdown bool) {
	rel := logRel(jobID, l.runID)
	lw := runlog.New(filepath.Join(s.dir, rel), runlog.MaxBytes)
	m := secret.NewMasker(lw, l.secrets)
	defer l.stop.cancel(nil)
	// The runner enforces the timeout; this deadline only catches one that never answers.
	ctx, cancel := context.WithTimeoutCause(l.stop.ctx,
		time.Duration(l.req.TimeoutSec)*time.Second+s.runnerMargin, errNotResponding)
	defer cancel()
	res, err := s.runner.Run(ctx, l.req, m)
	m.Close() // flush the masker's tail into the writer before closing it
	lw.Close()

	var reason string
	var exit *int
	var stop stopCause
	switch {
	case err == nil:
		exit = &res.ExitCode
		switch {
		case res.Error != "":
			status, reason = "failed", res.Error
		case res.TimedOut:
			status = "timeout"
		case res.ExitCode == 0:
			status = "success"
		default:
			status = "failed"
		}
	case errors.Is(err, runner.ErrUnavailable):
		status, reason = "failed", "runner unavailable"
	case errors.Is(err, runner.ErrLost):
		status, reason = "interrupted", "runner connection lost"
	case errors.As(context.Cause(ctx), &stop): // a real result above wins over a late stop
		status, reason = "interrupted", string(stop)
	case context.Cause(ctx) == errNotResponding:
		status, reason = "failed", errNotResponding.Error()
	case s.runCtx.Err() != nil:
		status, reason, shutdown = "interrupted", "app shutting down", true
	default:
		status, reason = "failed", err.Error()
	}
	if lw.Err() != nil {
		slog.Error("write run log", "run", l.runID, "err", lw.Err())
		if reason != "" {
			reason += "; "
		}
		reason += "log write failed"
	}
	path := ""
	if lw.Size() > 0 {
		path = rel
	}
	s.recordResult(l.runID, status, `UPDATE runs SET status=?,reason=?,exit_code=?,finished_at=max(?,started_at),log_path=?,log_bytes=? WHERE id=?`,
		status, reason, exit, ms(s.now()), path, lw.Size(), l.runID)
	l.stop.stopped = stop != ""
	close(l.stop.done)
	// Off the caller's path so the job is released at once; the caller's wg count
	// is still held, so Add cannot race with Shutdown's Wait.
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		if err := s.trimLogs(context.Background()); err != nil {
			slog.Error("trim run logs", "err", err)
		}
	}()
	return status, shutdown
}

// recordResult runs the update until it succeeds, waiting longer after each
// failure. Shutdown cuts the wait short and leaves one last attempt.
func (s *Service) recordResult(runID int64, status, update string, args ...any) {
	for delay := time.Second; ; delay = min(2*delay, 30*time.Second) {
		last := s.runCtx.Err() != nil
		// not the run context: it may already be cancelled
		_, err := s.db.ExecContext(context.Background(), update, args...)
		if err == nil {
			return
		}
		slog.Error("record run result", "run", runID, "status", status, "giving_up", last, "err", err)
		if last {
			return
		}
		select {
		case <-time.After(delay):
		case <-s.runCtx.Done():
		}
	}
}

// StopRun cancels a run in flight, which then ends interrupted with the reason
// "stopped by <actor type>", and waits up to stopWait for it to be recorded.
// The run's own goroutine records it, so a run that ends on its own first keeps
// its result and StopRun returns ErrRunFinished, as for any run not in flight,
// including a failed one waiting for its retry. A run still not recorded after
// stopWait gives ErrStopPending; it is audited later if the stop decides it.
func (s *Service) StopRun(ctx context.Context, a Actor, runID int64) error {
	r, err := s.GetRun(ctx, runID)
	if err != nil {
		return err
	}
	s.runMu.Lock()
	st := s.busy[r.JobID].stop
	if st == nil || st.runID != runID {
		s.runMu.Unlock()
		return ErrRunFinished
	}
	if st.requested { // another stop is still waiting for the run to end
		s.runMu.Unlock()
		select {
		case <-st.done:
			return ErrRunFinished
		default:
			return ErrStopPending
		}
	}
	st.requested = true
	st.cancel(stopCause("stopped by " + a.Type))
	s.runMu.Unlock()
	select {
	case <-st.done:
		if !st.stopped {
			return ErrRunFinished
		}
		return s.auditStop(context.WithoutCancel(ctx), a, r)
	case <-time.After(stopWait):
	}
	// The launch is counted in wg until done closes, so Shutdown waits for this too.
	s.runMu.Lock()
	if !s.closing {
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			<-st.done
			if st.stopped {
				s.auditStop(context.Background(), a, r)
			}
		}()
	}
	s.runMu.Unlock()
	return ErrStopPending
}

// auditStop records a stop that decided its run's outcome. The run is already
// recorded as stopped, so a failure here is logged with the run.
func (s *Service) auditStop(ctx context.Context, a Actor, r Run) error {
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		return s.audit(tx, a, "run.stop", jobTarget(r.JobID), nil, map[string]any{"run_id": r.ID})
	})
	if err != nil {
		slog.Error("audit stopped run", "run", r.ID, "err", err)
	}
	return err
}

// Shutdown stops new runs, drops pending retries, cancels the runs in flight
// and waits for them to be recorded.
func (s *Service) Shutdown() {
	s.runMu.Lock()
	s.closing = true
	for id := range s.retries {
		s.stopRetryLocked(id, false)
	}
	s.runMu.Unlock()
	s.cancel()
	s.wg.Wait()
}

func logRel(jobID, runID int64) string {
	return filepath.Join("logs", strconv.FormatInt(jobID, 10), strconv.FormatInt(runID, 10)+".log")
}

// RecoverRuns marks runs left running by a previous process as interrupted,
// keeping whatever output they wrote before the crash.
func (s *Service) RecoverRuns(ctx context.Context) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.Query(`SELECT id,job_id FROM runs WHERE status='running'`)
		if err != nil {
			return err
		}
		type pair struct{ run, job int64 }
		var running []pair
		for rows.Next() {
			var p pair
			if err := rows.Scan(&p.run, &p.job); err != nil {
				rows.Close()
				return err
			}
			running = append(running, p)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, p := range running {
			rel, size := "", int64(0)
			if fi, err := os.Stat(filepath.Join(s.dir, logRel(p.job, p.run))); err == nil {
				rel, size = logRel(p.job, p.run), fi.Size()
			}
			if _, err := tx.Exec(`UPDATE runs SET status='interrupted',reason='app restarted',
				finished_at=max(?,started_at),log_path=?,log_bytes=? WHERE id=?`, ms(s.now()), rel, size, p.run); err != nil {
				return err
			}
		}
		return nil
	})
}

// RecordMissed adds one missed row per enabled job whose schedule fired while the app was off.
func (s *Service) RecordMissed(ctx context.Context) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.Query(`SELECT ` + jobCols + ` FROM jobs WHERE enabled=1`)
		if err != nil {
			return err
		}
		var jobs []Job
		for rows.Next() {
			j, err := scanJob(rows)
			if err != nil {
				rows.Close()
				return err
			}
			jobs = append(jobs, j)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		now := s.now()
		for _, j := range jobs {
			n, last, err := schedule.Missed(j.Schedule, j.Timezone, j.LastScheduledAt, now)
			if err != nil {
				slog.Error("count missed runs", "job", j.ID, "err", err)
				continue
			}
			if n == 0 {
				continue
			}
			if _, _, err := insertRun(tx, j.ID, "schedule", &last, 1, "missed", "", ms(now), n); err != nil {
				return err
			}
			if err := advance(tx, j.ID, last); err != nil {
				return err
			}
		}
		return nil
	})
}

const runCols = `id,job_id,trigger,status,reason,scheduled_at,started_at,finished_at,exit_code,missed_count,log_bytes,attempt`

func scanRun(sc interface{ Scan(...any) error }) (Run, error) {
	var r Run
	var sched, fin, exit sql.NullInt64
	var started int64
	if err := sc.Scan(&r.ID, &r.JobID, &r.Trigger, &r.Status, &r.Reason, &sched, &started, &fin, &exit, &r.MissedCount, &r.LogBytes, &r.Attempt); err != nil {
		return Run{}, err
	}
	r.StartedAt = fromMS(started)
	if sched.Valid {
		t := fromMS(sched.Int64)
		r.ScheduledAt = &t
	}
	if fin.Valid {
		t := fromMS(fin.Int64)
		r.FinishedAt = &t
	}
	if exit.Valid {
		e := int(exit.Int64)
		r.ExitCode = &e
	}
	return r, nil
}

// markStopping shows a running run that was asked to stop as "stopping"; it
// stays so until its process has exited and the result is recorded.
func (s *Service) markStopping(r *Run) {
	if r.Status != "running" {
		return
	}
	s.runMu.Lock()
	defer s.runMu.Unlock()
	if st := s.busy[r.JobID].stop; st != nil && st.runID == r.ID && st.requested {
		r.Status = "stopping"
	}
}

// GetRun returns one run, or ErrNotFound.
func (s *Service) GetRun(ctx context.Context, id int64) (Run, error) {
	r, err := scanRun(s.db.QueryRowContext(ctx, `SELECT `+runCols+` FROM runs WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Run{}, ErrNotFound
	}
	s.markStopping(&r)
	return r, err
}

// LatestRuns returns the newest run (largest id) of each given job; jobs that never ran are absent.
func (s *Service) LatestRuns(ctx context.Context, jobIDs []int64) (map[int64]Run, error) {
	out := map[int64]Run{}
	if len(jobIDs) == 0 {
		return out, nil
	}
	args := make([]any, len(jobIDs))
	for i, id := range jobIDs {
		args[i] = id
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+runCols+` FROM runs WHERE id IN
		(SELECT MAX(id) FROM runs WHERE job_id IN (?`+strings.Repeat(",?", len(jobIDs)-1)+`) GROUP BY job_id)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		s.markStopping(&r)
		out[r.JobID] = r
	}
	return out, rows.Err()
}

// ListRuns returns a job's runs, newest first; limit <= 0 means no limit.
func (s *Service) ListRuns(ctx context.Context, jobID int64, limit, offset int) ([]Run, error) {
	if limit <= 0 {
		limit = -1
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+runCols+`
		FROM runs WHERE job_id=? ORDER BY started_at DESC, id DESC LIMIT ? OFFSET ?`, jobID, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Run{}
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		s.markStopping(&r)
		out = append(out, r)
	}
	return out, rows.Err()
}

// OpenRunLog opens a run's log. A run that printed nothing yields an empty reader.
func (s *Service) OpenRunLog(ctx context.Context, runID int64) (io.ReadCloser, error) {
	var rel, status string
	var jobID int64
	err := s.db.QueryRowContext(ctx, `SELECT log_path,status,job_id FROM runs WHERE id=?`, runID).Scan(&rel, &status, &jobID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	inProgress := rel == "" && status == "running" // the path is only stored when the run ends
	if inProgress {
		rel = logRel(jobID, runID)
	} else if rel == "" {
		return io.NopCloser(strings.NewReader("")), nil
	}
	f, err := os.Open(filepath.Join(s.dir, rel))
	if errors.Is(err, os.ErrNotExist) {
		if inProgress {
			return io.NopCloser(strings.NewReader("")), nil
		}
		return nil, ErrLogGone
	}
	if err != nil {
		return nil, fmt.Errorf("open run log: %w", err)
	}
	return f, nil
}

// ReadRunLogTail returns at most the last maxBytes bytes of a run's log, starting
// at a line when it is cut. Errors are those of OpenRunLog.
func (s *Service) ReadRunLogTail(ctx context.Context, runID int64, maxBytes int) (log string, truncated bool, err error) {
	rd, err := s.OpenRunLog(ctx, runID)
	if err != nil {
		return "", false, err
	}
	defer rd.Close()
	limit := int64(maxBytes)
	src := io.Reader(rd)
	if sk, ok := rd.(io.Seeker); ok {
		size, err := sk.Seek(0, io.SeekEnd)
		if err != nil {
			return "", false, err
		}
		truncated = size > limit
		if _, err := sk.Seek(max(size-limit, 0), io.SeekStart); err != nil {
			return "", false, err
		}
		src = io.LimitReader(rd, limit) // a running job may still be writing
	}
	b, err := io.ReadAll(src)
	if err != nil {
		return "", false, err
	}
	if int64(len(b)) > limit { // a reader that cannot seek
		b, truncated = b[int64(len(b))-limit:], true
	}
	if truncated {
		if i := bytes.IndexByte(b, '\n'); i >= 0 {
			b = b[i+1:]
		}
	}
	return string(b), truncated, nil
}
