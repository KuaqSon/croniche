package service

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KuaqSon/croniche/apps/croniche/internal/runner"
)

// fakeRetries replaces the retry timers: it records each delay and lets the
// test fire the callback by hand. The real timer it returns never fires.
type fakeRetries struct {
	mu     sync.Mutex
	delays []time.Duration
	fns    []func()
}

func withFakeRetries(s *Service) *fakeRetries {
	f := &fakeRetries{}
	s.afterFunc = func(d time.Duration, fn func()) *time.Timer {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.delays = append(f.delays, d)
		f.fns = append(f.fns, fn)
		return time.AfterFunc(1000*time.Hour, func() {})
	}
	return f
}

func (f *fakeRetries) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.fns)
}

// fire runs the i-th scheduled callback, then waits for the run it starts.
func (f *fakeRetries) fire(s *Service, i int) {
	f.mu.Lock()
	fn := f.fns[i]
	f.mu.Unlock()
	fn()
	settle(s)
}

// testClock is a settable clock for s.now.
type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func withClock(s *Service) *testClock {
	c := &testClock{t: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
	s.now = func() time.Time {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.t
	}
	return c
}

func (c *testClock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func retryJob(t *testing.T, s *Service, name string, max int) Job {
	t.Helper()
	in := goodJob(name)
	in.RetryMax = max
	j, err := s.CreateJob(ctx, actor, in)
	if err != nil {
		t.Fatal(err)
	}
	return j
}

func exitWith(codes ...int) func(context.Context, runner.Request, io.Writer) (runner.Result, error) {
	var mu sync.Mutex
	i := 0
	return func(context.Context, runner.Request, io.Writer) (runner.Result, error) {
		mu.Lock()
		defer mu.Unlock()
		c := codes[min(i, len(codes)-1)]
		i++
		return runner.Result{ExitCode: c}, nil
	}
}

func attemptOf(t *testing.T, s *Service, runID int64) int {
	t.Helper()
	var n int
	if err := s.db.QueryRow(`SELECT attempt FROM runs WHERE id=?`, runID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestRetryDelay(t *testing.T) {
	cases := []struct {
		backoff, attempt int
		want             time.Duration
	}{
		{60, 2, 60 * time.Second},
		{60, 3, 120 * time.Second},
		{60, 4, 240 * time.Second},
		{1, 11, 512 * time.Second},
		{3600, 4, 4 * time.Hour},
		{3600, 10, 6 * time.Hour},
		{3600, 11, 6 * time.Hour},
	}
	for _, c := range cases {
		if got := retryDelay(c.backoff, c.attempt); got != c.want {
			t.Errorf("retryDelay(%d, %d) = %v, want %v", c.backoff, c.attempt, got, c.want)
		}
	}
}

func TestRetryAfterFailure(t *testing.T) {
	s := newTestService(t)
	clk := withClock(s)
	fr := withFakeRetries(s)
	j := retryJob(t, s, "j", 2)
	f := withRunner(s, exitWith(1))
	at := time.Date(2026, 1, 2, 3, 5, 0, 0, time.UTC)
	s.Fire(j.ID, at)
	settle(s)
	for i := range 2 {
		if fr.count() != i+1 {
			t.Fatalf("after attempt %d: %d retries scheduled", i+1, fr.count())
		}
		clk.add(fr.delays[i])
		fr.fire(s, i)
	}
	if fr.count() != 2 || f.count() != 3 {
		t.Fatalf("retries=%d calls=%d", fr.count(), f.count())
	}
	if fr.delays[0] != 60*time.Second || fr.delays[1] != 120*time.Second {
		t.Fatalf("delays = %v", fr.delays)
	}
	r := runsOf(t, s, j.ID) // newest first
	if len(r) != 3 {
		t.Fatalf("runs = %+v", r)
	}
	for i, run := range r {
		if want := 3 - i; run.Attempt != want || attemptOf(t, s, run.ID) != want {
			t.Errorf("run %d attempt = %d, want %d", run.ID, run.Attempt, want)
		}
		if run.Status != "failed" || run.Trigger != "schedule" || run.ScheduledAt == nil || !run.ScheduledAt.Equal(at) {
			t.Errorf("run = %+v", run)
		}
	}
	if d := r[1].StartedAt.Sub(r[2].StartedAt); d != 60*time.Second {
		t.Errorf("attempt 2 started %v after attempt 1", d)
	}
	if d := r[0].StartedAt.Sub(r[1].StartedAt); d != 120*time.Second {
		t.Errorf("attempt 3 started %v after attempt 2", d)
	}
}

func TestRetryManualRun(t *testing.T) {
	s := newTestService(t)
	fr := withFakeRetries(s)
	j := retryJob(t, s, "j", 1)
	withRunner(s, exitWith(1))
	if _, err := s.RunNow(ctx, actor, j.ID); err != nil {
		t.Fatal(err)
	}
	settle(s)
	fr.fire(s, 0)
	r := runsOf(t, s, j.ID)
	if len(r) != 2 || r[0].Attempt != 2 || r[0].Trigger != "manual" || r[0].ScheduledAt != nil || fr.count() != 1 {
		t.Fatalf("runs = %+v, retries = %d", r, fr.count())
	}
	if n := auditCount(t, s, "job.run"); n != 1 {
		t.Fatalf("job.run audits = %d", n)
	}
}

func TestRetryStopsOnSuccess(t *testing.T) {
	s := newTestService(t)
	fr := withFakeRetries(s)
	j := retryJob(t, s, "j", 3)
	f := withRunner(s, exitWith(1, 0))
	s.Fire(j.ID, time.Date(2026, 1, 2, 3, 5, 0, 0, time.UTC))
	settle(s)
	fr.fire(s, 0)
	r := runsOf(t, s, j.ID)
	if fr.count() != 1 || f.count() != 2 || len(r) != 2 || r[0].Status != "success" || r[0].Attempt != 2 {
		t.Fatalf("retries=%d calls=%d runs=%+v", fr.count(), f.count(), r)
	}
}

func TestRetryOnTimeout(t *testing.T) {
	s := newTestService(t)
	fr := withFakeRetries(s)
	j := retryJob(t, s, "j", 1)
	withRunner(s, func(context.Context, runner.Request, io.Writer) (runner.Result, error) {
		return runner.Result{ExitCode: 143, TimedOut: true}, nil
	})
	s.Fire(j.ID, time.Date(2026, 1, 2, 3, 5, 0, 0, time.UTC))
	settle(s)
	if fr.count() != 1 {
		t.Fatalf("retries = %d", fr.count())
	}
}

func TestNoRetryOnSkippedOrInterrupted(t *testing.T) {
	t.Run("interrupted", func(t *testing.T) {
		s := newTestService(t)
		fr := withFakeRetries(s)
		j := retryJob(t, s, "j", 2)
		withRunner(s, func(context.Context, runner.Request, io.Writer) (runner.Result, error) {
			return runner.Result{}, runner.ErrLost
		})
		s.Fire(j.ID, time.Date(2026, 1, 2, 3, 5, 0, 0, time.UTC))
		settle(s)
		if fr.count() != 0 {
			t.Fatalf("retries = %d", fr.count())
		}
	})
	t.Run("skipped", func(t *testing.T) {
		s := newTestService(t)
		fr := withFakeRetries(s)
		j := retryJob(t, s, "j", 2)
		started, release := make(chan struct{}), make(chan struct{})
		withRunner(s, func(context.Context, runner.Request, io.Writer) (runner.Result, error) {
			close(started)
			<-release
			return runner.Result{}, nil
		})
		t1 := time.Date(2026, 1, 2, 3, 5, 0, 0, time.UTC)
		s.Fire(j.ID, t1)
		<-started
		s.Fire(j.ID, t1.Add(5*time.Minute))
		close(release)
		settle(s)
		r := runsOf(t, s, j.ID)
		if fr.count() != 0 || len(r) != 2 {
			t.Fatalf("retries=%d runs=%+v", fr.count(), r)
		}
	})
	t.Run("shutdown", func(t *testing.T) {
		s := newTestService(t)
		fr := withFakeRetries(s)
		j := retryJob(t, s, "j", 2)
		started := make(chan struct{})
		withRunner(s, func(ctx context.Context, _ runner.Request, _ io.Writer) (runner.Result, error) {
			close(started)
			<-ctx.Done()
			return runner.Result{}, ctx.Err()
		})
		s.RunNow(ctx, actor, j.ID)
		<-started
		s.Shutdown()
		if fr.count() != 0 {
			t.Fatalf("retries = %d", fr.count())
		}
	})
}

func TestRetryCancelledByScheduleEditDisableDelete(t *testing.T) {
	at := time.Date(2026, 1, 2, 3, 5, 0, 0, time.UTC)
	// alerts is how many Telegram messages the dropped failure gets: every drop
	// reports it except a delete (the job is gone) and a shutdown.
	cases := []struct {
		name   string
		alerts int
		cancel func(t *testing.T, s *Service, j Job)
	}{
		{"schedule", 1, func(t *testing.T, s *Service, j Job) {
			withRunner(s, exitWith(0))
			s.Fire(j.ID, at.Add(5*time.Minute))
			settle(s)
		}},
		{"edit", 1, func(t *testing.T, s *Service, j Job) {
			in := j.JobInput
			in.Command = "echo edited"
			if _, err := s.UpdateJob(ctx, actor, j.ID, in); err != nil {
				t.Fatal(err)
			}
		}},
		{"disable", 1, func(t *testing.T, s *Service, j Job) {
			if err := s.SetEnabled(ctx, actor, []int64{j.ID}, false); err != nil {
				t.Fatal(err)
			}
		}},
		{"delete", 0, func(t *testing.T, s *Service, j Job) {
			if err := s.DeleteJob(ctx, actor, j.ID); err != nil {
				t.Fatal(err)
			}
		}},
		{"approve update", 1, func(t *testing.T, s *Service, j Job) {
			tok := agentActor(t, s)
			in := j.JobInput
			in.Command = "echo proposed"
			c, err := s.ProposeUpdate(ctx, tok, j.ID, j.UpdatedAt, in)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.ApproveChange(ctx, actor, c.ID); err != nil {
				t.Fatal(err)
			}
		}},
		{"shutdown", 0, func(t *testing.T, s *Service, j Job) { s.Shutdown() }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := newTestService(t)
			tg := newFakeTelegram(t, s)
			configureTelegram(t, s)
			fr := withFakeRetries(s)
			j := retryJob(t, s, "j", 2)
			withRunner(s, exitWith(1))
			s.Fire(j.ID, at)
			settle(s)
			if fr.count() != 1 || len(tg.all()) != 0 {
				t.Fatalf("retries = %d, alerts = %d", fr.count(), len(tg.all()))
			}
			c.cancel(t, s, j)
			before := 0
			if c.name != "delete" {
				before = len(runsOf(t, s, j.ID))
			}
			s.runMu.Lock()
			pending := len(s.retries)
			s.runMu.Unlock()
			if pending != 0 {
				t.Fatalf("%d retries still pending", pending)
			}
			fr.fire(s, 0) // a timer that fired just before the cancel must do nothing
			if c.name != "delete" {
				if n := len(runsOf(t, s, j.ID)); n != before {
					t.Fatalf("runs %d -> %d", before, n)
				}
			}
			settle(s)
			n := 0
			for _, call := range tg.all() {
				if !strings.Contains(call.form.Get("text"), " proposed to ") { // not the proposal's own message
					n++
				}
			}
			if n != c.alerts {
				t.Fatalf("alerts = %d, want %d", n, c.alerts)
			}
		})
	}
}

func TestRetryCancelledWhileRunning(t *testing.T) {
	s := newTestService(t)
	fr := withFakeRetries(s)
	j := retryJob(t, s, "j", 2)
	started, release := make(chan struct{}), make(chan struct{})
	withRunner(s, func(context.Context, runner.Request, io.Writer) (runner.Result, error) {
		close(started)
		<-release
		return runner.Result{ExitCode: 1}, nil
	})
	s.Fire(j.ID, time.Date(2026, 1, 2, 3, 5, 0, 0, time.UTC))
	<-started
	in := j.JobInput
	in.Command = "echo edited"
	if _, err := s.UpdateJob(ctx, actor, j.ID, in); err != nil {
		t.Fatal(err)
	}
	close(release)
	settle(s)
	if fr.count() != 0 {
		t.Fatalf("retries = %d after an edit during the run", fr.count())
	}
}

func TestRetryNotCancelledByRunNow(t *testing.T) {
	s := newTestService(t)
	fr := withFakeRetries(s)
	j := retryJob(t, s, "j", 1)
	withRunner(s, exitWith(1, 0, 1))
	at := time.Date(2026, 1, 2, 3, 5, 0, 0, time.UTC)
	s.Fire(j.ID, at)
	settle(s)
	if _, err := s.RunNow(ctx, actor, j.ID); err != nil {
		t.Fatal(err)
	}
	settle(s)
	fr.fire(s, 0)
	r := runsOf(t, s, j.ID)
	if len(r) != 3 || r[0].Attempt != 2 || r[0].ScheduledAt == nil || !r[0].ScheduledAt.Equal(at) {
		t.Fatalf("runs = %+v", r)
	}
}

// A retry that finds the job busy is skipped, and the failure it would have retried is alerted.
func TestRetrySkippedWhileBusy(t *testing.T) {
	s := newTestService(t)
	tg := newFakeTelegram(t, s)
	configureTelegram(t, s)
	fr := withFakeRetries(s)
	j := retryJob(t, s, "j", 1)
	at := time.Date(2026, 1, 2, 3, 5, 0, 0, time.UTC)
	withRunner(s, exitWith(1))
	s.Fire(j.ID, at)
	settle(s)
	started, release := make(chan struct{}), make(chan struct{})
	withRunner(s, func(context.Context, runner.Request, io.Writer) (runner.Result, error) {
		close(started)
		<-release
		return runner.Result{}, nil
	})
	if _, err := s.RunNow(ctx, actor, j.ID); err != nil {
		t.Fatal(err)
	}
	<-started
	fr.fn(0)()
	close(release)
	settle(s)
	r := runsOf(t, s, j.ID)
	var skipped *Run
	for i := range r {
		if r[i].Status == "skipped" {
			skipped = &r[i]
		}
	}
	if len(r) != 3 || skipped == nil || skipped.Attempt != 2 || skipped.Trigger != "schedule" || !skipped.ScheduledAt.Equal(at) {
		t.Fatalf("runs = %+v", r)
	}
	if c := tg.all(); len(c) != 1 || !strings.Contains(c[0].form.Get("text"), "Run #1 ") {
		t.Fatalf("alerts = %+v", c)
	}
}

// A failed manual run replaces a pending scheduled retry: the replaced chain's
// failure is alerted and only the new chain continues.
func TestRetryReplacedByFailedRunNow(t *testing.T) {
	s := newTestService(t)
	tg := newFakeTelegram(t, s)
	configureTelegram(t, s)
	fr := withFakeRetries(s)
	j := retryJob(t, s, "j", 1)
	withRunner(s, exitWith(1))
	s.Fire(j.ID, time.Date(2026, 1, 2, 3, 5, 0, 0, time.UTC))
	settle(s)
	if _, err := s.RunNow(ctx, actor, j.ID); err != nil {
		t.Fatal(err)
	}
	settle(s)
	if c := tg.all(); fr.count() != 2 || len(c) != 1 || !strings.Contains(c[0].form.Get("text"), "Run #1 ") {
		t.Fatalf("retries = %d, alerts = %+v", fr.count(), c)
	}
	fr.fire(s, 0) // the replaced timer
	if n := len(runsOf(t, s, j.ID)); n != 2 {
		t.Fatalf("replaced retry ran: %d runs", n)
	}
	fr.fire(s, 1)
	r := runsOf(t, s, j.ID)
	if len(r) != 3 || r[0].Attempt != 2 || r[0].Trigger != "manual" || len(tg.all()) != 2 {
		t.Fatalf("runs = %+v, alerts = %d", r, len(tg.all()))
	}
}

// An every-minute job whose retry is always cancelled by the next fire still reports each failure.
func TestRetryCancelledByEachFireAlerts(t *testing.T) {
	s := newTestService(t)
	tg := newFakeTelegram(t, s)
	configureTelegram(t, s)
	withFakeRetries(s)
	j := retryJob(t, s, "j", 3)
	withRunner(s, exitWith(1))
	at := time.Date(2026, 1, 2, 3, 5, 0, 0, time.UTC)
	for i := range 3 {
		s.Fire(j.ID, at.Add(time.Duration(i)*time.Minute))
		settle(s)
	}
	if n := len(tg.all()); n != 2 {
		t.Fatalf("alerts = %d, want 2 (the third fire's retry is still pending)", n)
	}
}

// An alert for a run whose job was deleted meanwhile is dropped quietly.
func TestAlertForDeletedJob(t *testing.T) {
	s := newTestService(t)
	tg := newFakeTelegram(t, s)
	configureTelegram(t, s)
	j := mustJob(t, s, "j")
	withRunner(s, exitWith(0))
	id, _ := s.RunNow(ctx, actor, j.ID)
	settle(s)
	if err := s.DeleteJob(ctx, actor, j.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.sendAlert(ctx, id); err != nil || len(tg.all()) != 0 {
		t.Fatalf("err = %v, alerts = %d", err, len(tg.all()))
	}
}

func (f *fakeRetries) fn(i int) func() {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.fns[i]
}

func TestRetryAlertOnlyOnLastAttempt(t *testing.T) {
	s := newTestService(t)
	tg := newFakeTelegram(t, s)
	configureTelegram(t, s)
	fr := withFakeRetries(s)
	j := retryJob(t, s, "j", 1)
	withRunner(s, exitWith(1))
	s.Fire(j.ID, time.Date(2026, 1, 2, 3, 5, 0, 0, time.UTC))
	settle(s)
	if c := tg.all(); len(c) != 0 {
		t.Fatalf("alert after a retried attempt: %+v", c)
	}
	fr.fire(s, 0)
	if c := tg.all(); len(c) != 1 {
		t.Fatalf("calls = %+v", c)
	}
}

func TestRetryFieldsValidation(t *testing.T) {
	s := newTestService(t)
	cases := []struct {
		name   string
		mod    func(*JobInput)
		field  string
		accept bool
	}{
		{"retry_max -1", func(i *JobInput) { i.RetryMax = -1 }, "retry_max", false},
		{"retry_max 11", func(i *JobInput) { i.RetryMax = 11 }, "retry_max", false},
		{"retry_max 10", func(i *JobInput) { i.RetryMax = 10 }, "", true},
		{"backoff 0", func(i *JobInput) { i.RetryBackoffSec = 0 }, "retry_backoff_sec", false},
		{"backoff 3601", func(i *JobInput) { i.RetryBackoffSec = 3601 }, "retry_backoff_sec", false},
		{"backoff 3600", func(i *JobInput) { i.RetryBackoffSec = 3600 }, "", true},
	}
	for i, c := range cases {
		in := goodJob(string(rune('a' + i)))
		c.mod(&in)
		j, err := s.CreateJob(ctx, actor, in)
		var ve *ValidationError
		if c.accept {
			if err != nil {
				t.Errorf("%s: %v", c.name, err)
			} else if j.RetryMax != in.RetryMax || j.RetryBackoffSec != in.RetryBackoffSec {
				t.Errorf("%s: stored %+v", c.name, j)
			}
		} else if !errors.As(err, &ve) || ve.Field != c.field {
			t.Errorf("%s: want ValidationError on %q, got %v", c.name, c.field, err)
		}
	}
}

// A proposal stored before the retry fields existed applies with their defaults.
func TestOldProposalGetsRetryDefaults(t *testing.T) {
	s := newTestService(t)
	tok := agentActor(t, s)
	c, err := s.ProposeCreate(ctx, tok, goodJob("j"))
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, s, `UPDATE pending_changes SET payload=json_remove(payload,'$.retry_max','$.retry_backoff_sec') WHERE id=?`, c.ID)
	c, err = s.ApproveChange(ctx, actor, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	j, err := s.GetJob(ctx, *c.JobID)
	if err != nil || j.RetryMax != 0 || j.RetryBackoffSec != 60 {
		t.Fatalf("job = %+v, %v", j, err)
	}
}

// Real timers, fired at once: the retries run on their own goroutines.
func TestRetryRealTimers(t *testing.T) {
	s := newTestService(t)
	s.afterFunc = func(_ time.Duration, fn func()) *time.Timer { return time.AfterFunc(0, fn) }
	j := retryJob(t, s, "j", 2)
	f := withRunner(s, exitWith(1))
	s.Fire(j.ID, time.Date(2026, 1, 2, 3, 5, 0, 0, time.UTC))
	deadline := time.Now().Add(5 * time.Second)
	for f.count() < 3 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	s.Shutdown()
	if r := runsOf(t, s, j.ID); len(r) != 3 || r[0].Attempt != 3 || r[0].Status != "failed" {
		t.Fatalf("runs = %+v", r)
	}
}

// A manual run of a disabled job is not retried, so its failure is alerted at once.
func TestNoRetryForDisabledJob(t *testing.T) {
	s := newTestService(t)
	tg := newFakeTelegram(t, s)
	configureTelegram(t, s)
	fr := withFakeRetries(s)
	j := retryJob(t, s, "j", 2)
	if err := s.SetEnabled(ctx, actor, []int64{j.ID}, false); err != nil {
		t.Fatal(err)
	}
	withRunner(s, exitWith(1))
	if _, err := s.RunNow(ctx, actor, j.ID); err != nil {
		t.Fatal(err)
	}
	settle(s)
	if fr.count() != 0 || len(tg.all()) != 1 {
		t.Fatalf("retries=%d alerts=%d", fr.count(), len(tg.all()))
	}
}

// failedWithRetry fires a job that fails once and leaves its retry pending.
func failedWithRetry(t *testing.T, s *Service) (Job, *fakeRetries, *fakeRunner) {
	t.Helper()
	fr := withFakeRetries(s)
	j := retryJob(t, s, "j", 2)
	f := withRunner(s, exitWith(1, 0))
	s.Fire(j.ID, time.Date(2026, 1, 2, 3, 5, 0, 0, time.UTC))
	settle(s)
	if fr.count() != 1 || f.count() != 1 {
		t.Fatalf("retries = %d, calls = %d", fr.count(), f.count())
	}
	return j, fr, f
}

func TestRetryKeptWhenDeleteNotApproved(t *testing.T) {
	s := newTestService(t)
	j, fr, f := failedWithRetry(t, s)
	agent := agentActor(t, s)
	c, err := s.ProposeDelete(ctx, agent, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, s, `UPDATE api_tokens SET revoked_at=1 WHERE id=?`, agent.ID)
	if _, err := s.ApproveChange(ctx, actor, c.ID); !errors.Is(err, ErrChangeRevoked) {
		t.Fatalf("err = %v", err)
	}
	fr.fire(s, 0)
	if f.count() != 2 {
		t.Fatalf("calls = %d, want the retry to run", f.count())
	}
}

func TestRetryKeptWhenDeleteFails(t *testing.T) {
	s := newTestService(t)
	j, fr, f := failedWithRetry(t, s)
	mustExec(t, s, `CREATE TRIGGER no_delete BEFORE DELETE ON jobs BEGIN SELECT RAISE(ABORT, 'no'); END`)
	if err := s.DeleteJob(ctx, actor, j.ID); err == nil {
		t.Fatal("delete succeeded")
	}
	fr.fire(s, 0)
	if f.count() != 2 {
		t.Fatalf("calls = %d, want the retry to run", f.count())
	}
}

// A retry whose timer fires while its job is reserved for deletion waits for
// the outcome: it runs on release if the delete did not commit, and is dropped
// without an alert if it did.
func TestRetryDueDuringDeleteReservation(t *testing.T) {
	for _, commit := range []bool{false, true} {
		s := newTestService(t)
		tg := newFakeTelegram(t, s)
		configureTelegram(t, s)
		j, fr, f := failedWithRetry(t, s)
		s.jobMu.Lock()
		if err := s.reserveDelete(j.ID); err != nil {
			t.Fatal(err)
		}
		s.Fire(j.ID, time.Now()) // rejected, and must leave the retry to the delete
		fr.fn(0)()
		if f.count() != 1 {
			t.Fatalf("commit=%v: the retry ran during the reservation", commit)
		}
		if commit {
			err := s.inTx(ctx, func(tx *sql.Tx) error { return s.deleteJobTx(tx, actor, j) })
			if err != nil {
				t.Fatal(err)
			}
			s.deleted(j.ID)
		}
		s.release(j.ID)
		s.jobMu.Unlock()
		settle(s)
		s.runMu.Lock()
		pending := len(s.retries)
		s.runMu.Unlock()
		want := 2
		if commit {
			want = 1
		}
		if f.count() != want || pending != 0 || len(tg.all()) != 0 {
			t.Fatalf("commit=%v: calls = %d, pending = %d, alerts = %d", commit, f.count(), pending, len(tg.all()))
		}
	}
}
