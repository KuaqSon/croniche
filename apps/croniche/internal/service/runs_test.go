package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/KuaqSon/croniche/apps/croniche/internal/runner"
)

type fakeRunner struct {
	mu    sync.Mutex
	calls []runner.Request
	fn    func(ctx context.Context, req runner.Request, out io.Writer) (runner.Result, error)
}

func (f *fakeRunner) Run(ctx context.Context, req runner.Request, out io.Writer) (runner.Result, error) {
	f.mu.Lock()
	f.calls = append(f.calls, req)
	f.mu.Unlock()
	if f.fn == nil {
		return runner.Result{}, nil
	}
	return f.fn(ctx, req, out)
}

func (f *fakeRunner) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func withRunner(s *Service, fn func(ctx context.Context, req runner.Request, out io.Writer) (runner.Result, error)) *fakeRunner {
	f := &fakeRunner{fn: fn}
	s.runner = f
	return f
}

// settle waits for every started run to finish; it must not race with new starts.
func settle(s *Service) { s.wg.Wait() }

func runsOf(t *testing.T, s *Service, jobID int64) []Run {
	t.Helper()
	r, err := s.ListRuns(ctx, jobID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestRunStatuses(t *testing.T) {
	cases := []struct {
		name         string
		res          runner.Result
		err          error
		status, why  string
		wantExitCode bool
	}{
		{"success", runner.Result{}, nil, "success", "", true},
		{"nonzero", runner.Result{ExitCode: 3}, nil, "failed", "", true},
		{"timeout", runner.Result{ExitCode: 143, TimedOut: true}, nil, "timeout", "", true},
		{"start error", runner.Result{ExitCode: -1, Error: "no such dir"}, nil, "failed", "no such dir", true},
		{"unavailable", runner.Result{}, runner.ErrUnavailable, "failed", "runner unavailable", false},
		{"lost", runner.Result{}, runner.ErrLost, "interrupted", "runner connection lost", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := newTestService(t)
			j := mustJob(t, s, "j")
			withRunner(s, func(context.Context, runner.Request, io.Writer) (runner.Result, error) { return c.res, c.err })
			id, err := s.RunNow(ctx, actor, j.ID)
			if err != nil {
				t.Fatal(err)
			}
			settle(s)
			r := runsOf(t, s, j.ID)
			if len(r) != 1 || r[0].ID != id {
				t.Fatalf("runs = %+v", r)
			}
			if r[0].Status != c.status || r[0].Reason != c.why || r[0].Trigger != "manual" {
				t.Fatalf("got %+v", r[0])
			}
			if (r[0].ExitCode != nil) != c.wantExitCode || r[0].FinishedAt == nil {
				t.Fatalf("exit/finished: %+v", r[0])
			}
		})
	}
}

func TestRunReceivesOnlyAssignedVariables(t *testing.T) {
	s := newTestService(t)
	a, _ := s.CreateVariable(ctx, actor, VariableInput{Name: "A", Kind: "plain", Value: str("a1")})
	b, _ := s.CreateVariable(ctx, actor, VariableInput{Name: "B", Kind: "secret", Value: str("shared-b")})
	s.CreateVariable(ctx, actor, VariableInput{Name: "C", Kind: "plain", Value: str("c1")})
	in := goodJob("j")
	in.VariableIDs = []int64{a.ID, b.ID}
	in.Env = map[string]string{"B": "job"}
	j, err := s.CreateJob(ctx, actor, in)
	if err != nil {
		t.Fatal(err)
	}
	f := withRunner(s, nil)
	s.RunNow(ctx, actor, j.ID)
	settle(s)
	env := f.calls[0].Env
	if len(env) != 2 || env["A"] != "a1" || env["B"] != "job" {
		t.Fatalf("env = %v", env)
	}
	if f.calls[0].Command != j.Command || f.calls[0].TimeoutSec != 60 {
		t.Fatalf("req = %+v", f.calls[0])
	}
	s.UpdateVariable(ctx, actor, a.ID, VariableInput{Name: "A", Kind: "plain", Value: str("a2")})
	s.RunNow(ctx, actor, j.ID)
	settle(s)
	if got := f.calls[1].Env["A"]; got != "a2" {
		t.Fatalf("A = %q", got)
	}
}

func TestRunLogMasked(t *testing.T) {
	s := newTestService(t)
	v, _ := s.CreateVariable(ctx, actor, VariableInput{Name: "PW", Kind: "secret", Value: str("hunter2")})
	in := goodJob("j")
	in.VariableIDs = []int64{v.ID}
	j, _ := s.CreateJob(ctx, actor, in)
	withRunner(s, func(_ context.Context, _ runner.Request, out io.Writer) (runner.Result, error) {
		out.Write([]byte("pw=hunt"))
		out.Write([]byte("er2 done\n"))
		return runner.Result{}, nil
	})
	id, _ := s.RunNow(ctx, actor, j.ID)
	settle(s)
	rc, err := s.OpenRunLog(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	b, _ := io.ReadAll(rc)
	if string(b) != "pw=*** done\n" {
		t.Fatalf("log = %q", b)
	}
	r := runsOf(t, s, j.ID)[0]
	if r.LogBytes != int64(len(b)) {
		t.Fatalf("LogBytes = %d", r.LogBytes)
	}
	rel := filepath.Join("logs", "1", "1.log")
	var p string
	s.db.QueryRow(`SELECT log_path FROM runs WHERE id=?`, id).Scan(&p)
	if p != rel {
		t.Fatalf("log_path = %q", p)
	}
}

func TestSecretThatCannotBeDecrypted(t *testing.T) {
	s := newTestService(t)
	v, _ := s.CreateVariable(ctx, actor, VariableInput{Name: "PW", Kind: "secret", Value: str("hunter2")})
	in := goodJob("j")
	in.VariableIDs = []int64{v.ID}
	j, _ := s.CreateJob(ctx, actor, in)
	mustExec(t, s, `UPDATE variables SET value=? WHERE id=?`, []byte("garbage-garbage-garbage-garbage"), v.ID)
	f := withRunner(s, nil)
	id, err := s.RunNow(ctx, actor, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	settle(s)
	r := runsOf(t, s, j.ID)[0]
	if id != r.ID || f.count() != 0 || r.Status != "failed" || !strings.Contains(r.Reason, "PW") || r.FinishedAt == nil {
		t.Fatalf("calls=%d run=%+v", f.count(), r)
	}
}

func TestFireSkipsWhileRunning(t *testing.T) {
	s := newTestService(t)
	j := mustJob(t, s, "j")
	started, release := make(chan struct{}), make(chan struct{})
	f := withRunner(s, func(context.Context, runner.Request, io.Writer) (runner.Result, error) {
		close(started)
		<-release
		return runner.Result{}, nil
	})
	t1 := time.Date(2026, 1, 2, 3, 5, 0, 0, time.UTC)
	t2 := t1.Add(5 * time.Minute)
	s.Fire(j.ID, t1)
	<-started
	s.Fire(j.ID, t2)
	if _, err := s.RunNow(ctx, actor, j.ID); !errors.Is(err, ErrJobRunning) {
		t.Fatalf("RunNow err = %v", err)
	}
	r := runsOf(t, s, j.ID)
	if len(r) != 2 {
		t.Fatalf("runs = %+v", r)
	}
	var sk Run
	for _, x := range r {
		if x.Status == "skipped" {
			sk = x
		}
	}
	if sk.Trigger != "schedule" || sk.FinishedAt == nil || !sk.FinishedAt.Equal(sk.StartedAt) || !sk.ScheduledAt.Equal(t2) {
		t.Fatalf("skipped = %+v", sk)
	}
	close(release)
	settle(s)
	if f.count() != 1 {
		t.Fatalf("runner calls = %d", f.count())
	}
	got, _ := s.GetJob(ctx, j.ID)
	if !got.LastScheduledAt.Equal(t2) || !got.UpdatedAt.Equal(j.UpdatedAt) {
		t.Fatalf("last=%v updated=%v", got.LastScheduledAt, got.UpdatedAt)
	}
}

func TestFireSameInstantOnce(t *testing.T) {
	s := newTestService(t)
	j := mustJob(t, s, "j")
	f := withRunner(s, nil)
	at := time.Date(2026, 1, 2, 3, 5, 0, 0, time.UTC)
	s.Fire(j.ID, at)
	settle(s)
	s.Fire(j.ID, at)
	settle(s)
	if n := len(runsOf(t, s, j.ID)); n != 1 || f.count() != 1 {
		t.Fatalf("runs=%d calls=%d", n, f.count())
	}
	s.Fire(j.ID, at.Add(-time.Hour)) // never moves last_scheduled_at back
	settle(s)
	got, _ := s.GetJob(ctx, j.ID)
	if !got.LastScheduledAt.Equal(at) {
		t.Fatalf("last = %v", got.LastScheduledAt)
	}
}

func TestFireDuplicateInstantRunsOnce(t *testing.T) {
	for range 30 {
		s := newTestService(t)
		j := mustJob(t, s, "j")
		f := withRunner(s, nil)
		at := time.Date(2026, 1, 2, 3, 5, 0, 0, time.UTC)
		s.Fire(j.ID, at)
		s.Fire(j.ID, at)
		settle(s)
		r := runsOf(t, s, j.ID)
		if len(r) != 1 || r[0].Status != "success" || f.count() != 1 {
			t.Fatalf("runs=%+v calls=%d", r, f.count())
		}
	}
}

func TestFireIgnoresDisabledOrDeleted(t *testing.T) {
	s := newTestService(t)
	j := mustJob(t, s, "j")
	f := withRunner(s, nil)
	s.SetEnabled(ctx, actor, []int64{j.ID}, false)
	s.Fire(j.ID, time.Now())
	s.Fire(9999, time.Now())
	settle(s)
	if n := len(runsOf(t, s, j.ID)); n != 0 || f.count() != 0 {
		t.Fatalf("runs=%d calls=%d", n, f.count())
	}
	if _, err := s.RunNow(ctx, actor, j.ID); err != nil {
		t.Fatal(err)
	}
	settle(s)
	if f.count() != 1 {
		t.Fatal("manual run of a disabled job must run")
	}
	if _, err := s.RunNow(ctx, actor, 9999); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
}

func TestRunNowAudited(t *testing.T) {
	s := newTestService(t)
	j := mustJob(t, s, "j")
	withRunner(s, nil)
	s.RunNow(ctx, actor, j.ID)
	settle(s)
	if auditCount(t, s, "job.run") != 1 {
		t.Fatal("missing job.run audit")
	}
}

func TestLogFailureKeepsResult(t *testing.T) {
	s := newTestService(t)
	j := mustJob(t, s, "j")
	os.MkdirAll(filepath.Join(s.dir, "logs"), 0o700)
	os.WriteFile(filepath.Join(s.dir, "logs", "1"), nil, 0o600) // a file where the job's log dir must go
	withRunner(s, func(_ context.Context, _ runner.Request, out io.Writer) (runner.Result, error) {
		out.Write([]byte("hi"))
		return runner.Result{}, nil
	})
	s.RunNow(ctx, actor, j.ID)
	settle(s)
	r := runsOf(t, s, j.ID)[0]
	if r.Status != "success" || r.Reason != "log write failed" {
		t.Fatalf("run = %+v", r)
	}
	// a run that already has a reason gets the log note appended
	s.runner = &fakeRunner{fn: func(_ context.Context, _ runner.Request, out io.Writer) (runner.Result, error) {
		out.Write([]byte("hi"))
		return runner.Result{ExitCode: -1, Error: "boom"}, nil
	}}
	s.RunNow(ctx, actor, j.ID)
	settle(s)
	if r := runsOf(t, s, j.ID)[0]; r.Reason != "boom; log write failed" {
		t.Fatalf("reason = %q", r.Reason)
	}
}

func TestOpenRunLog(t *testing.T) {
	s := newTestService(t)
	j := mustJob(t, s, "j")
	withRunner(s, func(_ context.Context, _ runner.Request, out io.Writer) (runner.Result, error) {
		out.Write([]byte("x"))
		return runner.Result{}, nil
	})
	id, _ := s.RunNow(ctx, actor, j.ID)
	settle(s)
	os.Remove(filepath.Join(s.dir, "logs", "1", "1.log"))
	if _, err := s.OpenRunLog(ctx, id); !errors.Is(err, ErrLogGone) {
		t.Fatalf("err = %v", err)
	}
	if _, err := s.OpenRunLog(ctx, 999); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
	withRunner(s, nil)
	id, _ = s.RunNow(ctx, actor, j.ID)
	settle(s)
	rc, err := s.OpenRunLog(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	if b, _ := io.ReadAll(rc); len(b) != 0 {
		t.Fatalf("log = %q", b)
	}
}

func TestReadRunLogTail(t *testing.T) {
	s := newTestService(t)
	j := mustJob(t, s, "j")
	out := "FIRST\n" + strings.Repeat("abcdefghi\n", 20) + "END\n"
	withRunner(s, func(_ context.Context, _ runner.Request, w io.Writer) (runner.Result, error) {
		io.WriteString(w, out)
		return runner.Result{}, nil
	})
	id, _ := s.RunNow(ctx, actor, j.ID)
	settle(s)
	if log, trunc, err := s.ReadRunLogTail(ctx, id, 1000); err != nil || trunc || log != out {
		t.Fatalf("whole: %q %v %v", log, trunc, err)
	}
	log, trunc, err := s.ReadRunLogTail(ctx, id, 25) // last 25 bytes, cut after the first newline
	if err != nil || !trunc || log != "abcdefghi\nabcdefghi\nEND\n" {
		t.Fatalf("tail: %q %v %v", log, trunc, err)
	}
	if _, _, err := s.ReadRunLogTail(ctx, 999, 10); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing run: %v", err)
	}
	os.Remove(filepath.Join(s.dir, "logs", "1", "1.log"))
	if _, _, err := s.ReadRunLogTail(ctx, id, 10); !errors.Is(err, ErrLogGone) {
		t.Fatalf("gone: %v", err)
	}
}

func TestRecordMissed(t *testing.T) {
	s := newTestService(t) // now = 03:04:05
	j := mustJob(t, s, "j")
	off := mustJob(t, s, "off")
	s.SetEnabled(ctx, actor, []int64{off.ID}, false)
	base := time.Date(2026, 1, 2, 2, 52, 5, 0, time.UTC)
	mustExec(t, s, `UPDATE jobs SET last_scheduled_at=?`, ms(base))
	if err := s.RecordMissed(ctx); err != nil {
		t.Fatal(err)
	}
	r := runsOf(t, s, j.ID)
	if len(r) != 1 || r[0].Status != "missed" || r[0].MissedCount != 2 || r[0].Trigger != "schedule" || r[0].FinishedAt == nil {
		t.Fatalf("runs = %+v", r)
	}
	if want := time.Date(2026, 1, 2, 3, 0, 0, 0, time.UTC); !r[0].ScheduledAt.Equal(want) {
		t.Fatalf("scheduled_at = %v", r[0].ScheduledAt)
	}
	s.RecordMissed(ctx)
	if n := len(runsOf(t, s, j.ID)); n != 1 {
		t.Fatalf("runs = %d", n)
	}
	if n := len(runsOf(t, s, off.ID)); n != 0 {
		t.Fatalf("disabled job runs = %d", n)
	}
}

func TestRecoverRuns(t *testing.T) {
	s := newTestService(t)
	j := mustJob(t, s, "j")
	mustExec(t, s, `INSERT INTO runs(job_id,trigger,started_at,status) VALUES(?,?,?,?)`, j.ID, "manual", ms(s.now()), "running")
	mustExec(t, s, `INSERT INTO runs(job_id,trigger,started_at,status) VALUES(?,?,?,?)`, j.ID, "manual", ms(s.now())+1, "running")
	os.MkdirAll(filepath.Join(s.dir, "logs", "1"), 0o700)
	os.WriteFile(filepath.Join(s.dir, "logs", "1", "1.log"), []byte("before crash"), 0o600)
	if err := s.RecoverRuns(ctx); err != nil {
		t.Fatal(err)
	}
	runs := runsOf(t, s, j.ID)
	for _, r := range runs {
		if r.Status != "interrupted" || r.Reason != "app restarted" || r.FinishedAt == nil {
			t.Fatalf("run = %+v", r)
		}
	}
	if runs[1].LogBytes != 12 || runs[0].LogBytes != 0 {
		t.Fatalf("log bytes = %d, %d", runs[1].LogBytes, runs[0].LogBytes)
	}
	rc, err := s.OpenRunLog(ctx, runs[1].ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	if b, _ := io.ReadAll(rc); string(b) != "before crash" {
		t.Fatalf("log = %q", b)
	}
}

func TestOpenRunLogInProgress(t *testing.T) {
	s := newTestService(t)
	j := mustJob(t, s, "j")
	wrote, release := make(chan struct{}), make(chan struct{})
	withRunner(s, func(_ context.Context, _ runner.Request, out io.Writer) (runner.Result, error) {
		close(wrote)
		<-release
		return runner.Result{}, nil
	})
	id, _ := s.RunNow(ctx, actor, j.ID)
	<-wrote
	read := func() string {
		rc, err := s.OpenRunLog(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		defer rc.Close()
		b, _ := io.ReadAll(rc)
		return string(b)
	}
	if got := read(); got != "" {
		t.Fatalf("log before any output = %q", got)
	}
	os.MkdirAll(filepath.Join(s.dir, "logs", "1"), 0o700)
	os.WriteFile(filepath.Join(s.dir, "logs", "1", "1.log"), []byte("partial"), 0o600)
	if got := read(); got != "partial" {
		t.Fatalf("log = %q", got)
	}
	close(release)
	settle(s)
}

func TestShutdownInterrupts(t *testing.T) {
	s := newTestService(t)
	j := mustJob(t, s, "j")
	started := make(chan struct{})
	f := withRunner(s, func(ctx context.Context, _ runner.Request, _ io.Writer) (runner.Result, error) {
		close(started)
		<-ctx.Done()
		return runner.Result{}, ctx.Err()
	})
	s.Fire(j.ID, time.Date(2026, 1, 2, 3, 5, 0, 0, time.UTC))
	<-started
	s.Shutdown()
	r := runsOf(t, s, j.ID)
	if len(r) != 1 || r[0].Status != "interrupted" || r[0].Reason != "app shutting down" || r[0].FinishedAt == nil {
		t.Fatalf("runs = %+v", r)
	}
	s.Fire(j.ID, time.Date(2026, 1, 2, 3, 10, 0, 0, time.UTC))
	if _, err := s.RunNow(ctx, actor, j.ID); err == nil {
		t.Fatal("RunNow after Shutdown must fail")
	}
	if n := len(runsOf(t, s, j.ID)); n != 1 || f.count() != 1 {
		t.Fatalf("runs=%d calls=%d", n, f.count())
	}
}

func TestShutdownKeepsRealResult(t *testing.T) {
	s := newTestService(t)
	j := mustJob(t, s, "j")
	started := make(chan struct{})
	withRunner(s, func(ctx context.Context, _ runner.Request, _ io.Writer) (runner.Result, error) {
		close(started)
		<-ctx.Done()
		return runner.Result{ExitCode: 143}, nil
	})
	s.RunNow(ctx, actor, j.ID)
	<-started
	s.Shutdown()
	if r := runsOf(t, s, j.ID)[0]; r.Status != "failed" {
		t.Fatalf("run = %+v", r)
	}
}

func TestShutdownRacesStarts(t *testing.T) {
	s := newTestService(t)
	j := mustJob(t, s, "j")
	withRunner(s, func(ctx context.Context, _ runner.Request, _ io.Writer) (runner.Result, error) {
		<-ctx.Done()
		return runner.Result{}, ctx.Err()
	})
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Add(2)
		go func() { defer wg.Done(); s.Fire(j.ID, time.Unix(int64(1000+i*60), 0)) }()
		go func() { defer wg.Done(); s.RunNow(ctx, actor, j.ID) }()
	}
	s.Shutdown()
	wg.Wait()
	for _, r := range runsOf(t, s, j.ID) {
		if r.Status == "running" {
			t.Fatalf("run left running: %+v", r)
		}
	}
}

func TestDeleteRunningJobRefused(t *testing.T) {
	s := newTestService(t)
	j := mustJob(t, s, "j")
	started, release := make(chan struct{}), make(chan struct{})
	withRunner(s, func(context.Context, runner.Request, io.Writer) (runner.Result, error) {
		close(started)
		<-release
		return runner.Result{}, nil
	})
	s.RunNow(ctx, actor, j.ID)
	<-started
	if err := s.DeleteJob(ctx, actor, j.ID); !errors.Is(err, ErrJobRunning) {
		t.Fatalf("err = %v", err)
	}
	close(release)
	settle(s)
	if _, err := s.GetJob(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteJob(ctx, actor, j.ID); err != nil {
		t.Fatal(err)
	}
}

func TestDeleteJobRemovesLogs(t *testing.T) {
	s := newTestService(t)
	j := mustJob(t, s, "j")
	withRunner(s, func(_ context.Context, _ runner.Request, out io.Writer) (runner.Result, error) {
		out.Write([]byte("x"))
		return runner.Result{}, nil
	})
	s.RunNow(ctx, actor, j.ID)
	settle(s)
	dir := filepath.Join(s.dir, "logs", "1")
	if _, err := os.Stat(dir); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteJob(ctx, actor, j.ID); err != nil {
		t.Fatal(err)
	}
	var n int
	s.db.QueryRow(`SELECT COUNT(*) FROM runs`).Scan(&n)
	if _, err := os.Stat(dir); !os.IsNotExist(err) || n != 0 {
		t.Fatalf("stat err=%v runs=%d", err, n)
	}
	if auditCount(t, s, "job.run") != 1 || auditCount(t, s, "job.delete") != 1 {
		t.Fatal("audit rows must stay")
	}
}

func TestDeleteRacesFire(t *testing.T) {
	s := newTestService(t)
	j := mustJob(t, s, "j")
	withRunner(s, nil)
	var wg sync.WaitGroup
	for i := range 10 {
		wg.Add(2)
		go func() { defer wg.Done(); s.Fire(j.ID, time.Unix(int64(1000+i*60), 0)) }()
		go func() { defer wg.Done(); s.RunNow(ctx, actor, j.ID) }()
	}
	err := s.DeleteJob(ctx, actor, j.ID)
	wg.Wait()
	settle(s)
	if err != nil && !errors.Is(err, ErrJobRunning) {
		t.Fatal(err)
	}
	if err == nil {
		var n int
		s.db.QueryRow(`SELECT COUNT(*) FROM runs`).Scan(&n)
		if n != 0 {
			t.Fatalf("runs left after delete: %d", n)
		}
	}
}

// failRunUpdates makes the next n updates of runs fail, counting them down in the
// table "failures"; RAISE(FAIL) keeps the count while refusing the update.
func failRunUpdates(t *testing.T, s *Service, n int) {
	t.Helper()
	mustExec(t, s, `CREATE TABLE failures(n INTEGER)`)
	mustExec(t, s, `INSERT INTO failures VALUES(?)`, n)
	mustExec(t, s, `CREATE TRIGGER fail_runs BEFORE UPDATE ON runs WHEN (SELECT n FROM failures)>0
		BEGIN UPDATE failures SET n=n-1; SELECT RAISE(FAIL,'disk full'); END`)
}

func failuresLeft(t *testing.T, s *Service) (n int) {
	t.Helper()
	if err := s.db.QueryRow(`SELECT n FROM failures`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func waitFailuresLeft(t *testing.T, s *Service, want int) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); failuresLeft(t, s) > want; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("%d failures left, want %d", failuresLeft(t, s), want)
		}
	}
}

func TestResultWriteIsRetried(t *testing.T) {
	s := newTestService(t)
	j, other := mustJob(t, s, "j"), mustJob(t, s, "other")
	withRunner(s, func(_ context.Context, _ runner.Request, out io.Writer) (runner.Result, error) {
		out.Write([]byte("hello"))
		return runner.Result{ExitCode: 3}, nil
	})
	failRunUpdates(t, s, 1)
	if _, err := s.RunNow(ctx, actor, j.ID); err != nil {
		t.Fatal(err)
	}
	waitFailuresLeft(t, s, 0)
	if _, err := s.RunNow(ctx, actor, j.ID); !errors.Is(err, ErrJobRunning) {
		t.Fatalf("job not reserved while its result is pending: %v", err)
	}
	// another job runs to the end meanwhile
	if _, err := s.RunNow(ctx, actor, other.ID); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(700 * time.Millisecond); runsOf(t, s, other.ID)[0].Status == "running"; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("another job is blocked by the pending result")
		}
	}
	settle(s)
	r := runsOf(t, s, j.ID)
	if len(r) != 1 || r[0].Status != "failed" || r[0].ExitCode == nil || *r[0].ExitCode != 3 || r[0].LogBytes != 5 || r[0].FinishedAt == nil {
		t.Fatalf("runs = %+v", r)
	}
}

func TestShutdownWhileResultPending(t *testing.T) {
	for _, c := range []struct {
		name     string
		failures int
		status   string
	}{{"last attempt works", 2, "success"}, {"last attempt fails", 3, "running"}} {
		t.Run(c.name, func(t *testing.T) {
			s := newTestService(t)
			j := mustJob(t, s, "j")
			withRunner(s, nil)
			failRunUpdates(t, s, c.failures)
			s.RunNow(ctx, actor, j.ID)
			waitFailuresLeft(t, s, c.failures-2) // the next retry is now 2 s away
			start := time.Now()
			s.Shutdown()
			if d := time.Since(start); d > 1500*time.Millisecond {
				t.Fatalf("Shutdown took %v", d)
			}
			if r := runsOf(t, s, j.ID)[0]; r.Status != c.status || failuresLeft(t, s) != 0 {
				t.Fatalf("run = %+v, failures left = %d", r, failuresLeft(t, s))
			}
		})
	}
}

func TestRunNowCommitFailure(t *testing.T) {
	s := newTestService(t)
	j := mustJob(t, s, "j")
	f := withRunner(s, nil)
	// a deferred foreign key violation is only reported by COMMIT
	mustExec(t, s, `CREATE TABLE bad(job INTEGER REFERENCES jobs(id) DEFERRABLE INITIALLY DEFERRED)`)
	mustExec(t, s, `CREATE TRIGGER fail_commit AFTER INSERT ON runs BEGIN INSERT INTO bad VALUES(-1); END`)
	if id, err := s.RunNow(ctx, actor, j.ID); err == nil || id != 0 {
		t.Fatalf("id=%d err=%v", id, err)
	}
	mustExec(t, s, `DROP TRIGGER fail_commit`)
	if id, err := s.RunNow(ctx, actor, j.ID); err != nil || id == 0 {
		t.Fatalf("after a failed commit: id=%d err=%v", id, err)
	}
	settle(s)
	if n := len(runsOf(t, s, j.ID)); n != 1 || f.count() != 1 {
		t.Fatalf("runs=%d calls=%d", n, f.count())
	}
}

// listenUnix returns a listener on a path short enough for a unix socket.
func listenUnix(t *testing.T) net.Listener {
	t.Helper()
	dir, err := os.MkdirTemp("", "cr")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	l, err := net.Listen("unix", filepath.Join(dir, "s"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	return l
}

func TestRunnerThatNeverAnswers(t *testing.T) {
	setup := func(t *testing.T) (*Service, Job) {
		s := newTestService(t)
		s.runner = runner.Client{Socket: listenUnix(t).Addr().String()} // connections queue, nobody reads them
		s.runnerMargin = 200 * time.Millisecond
		in := goodJob("j")
		in.TimeoutSec = 1
		j, err := s.CreateJob(ctx, actor, in)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.RunNow(ctx, actor, j.ID); err != nil {
			t.Fatal(err)
		}
		return s, j
	}
	t.Run("deadline", func(t *testing.T) {
		s, j := setup(t)
		done := make(chan struct{})
		go func() { settle(s); close(done) }()
		select {
		case <-done:
		case <-time.After(10 * time.Second): // the client waits out the runner's stop grace
			s.Shutdown()
			t.Fatal("run never ended")
		}
		if r := runsOf(t, s, j.ID)[0]; r.Status != "failed" || r.Reason != "runner not responding" {
			t.Fatalf("run = %+v", r)
		}
	})
	t.Run("shutdown", func(t *testing.T) {
		s, j := setup(t)
		s.Shutdown()
		if r := runsOf(t, s, j.ID)[0]; r.Status != "interrupted" || r.Reason != "app shutting down" {
			t.Fatalf("run = %+v", r)
		}
	})
}

// bigVariables creates n variables of 64 KiB made of c.
func bigVariables(t *testing.T, s *Service, n int, c string) (ids []int64) {
	t.Helper()
	for i := range n {
		v, err := s.CreateVariable(ctx, actor, VariableInput{Name: fmt.Sprintf("BIG_%d", i), Kind: "plain", Value: str(strings.Repeat(c, maxValueBytes))})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, v.ID)
	}
	return ids
}

func TestLargeJobsWithRealRunner(t *testing.T) {
	s := newTestService(t)
	l := listenUnix(t)
	rctx, cancel := context.WithCancel(ctx)
	served := make(chan error, 1)
	go func() { served <- runner.Serve(rctx, l) }()
	defer func() { cancel(); <-served }()
	s.runner = runner.Client{Socket: l.Addr().String()}

	run := func(name string, ids []int64, env map[string]string) Run {
		t.Helper()
		in := goodJob(name)
		in.VariableIDs, in.Env = ids, env
		j, err := s.CreateJob(ctx, actor, in)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.RunNow(ctx, actor, j.ID); err != nil {
			t.Fatal(err)
		}
		settle(s)
		return runsOf(t, s, j.ID)[0]
	}
	ids := bigVariables(t, s, 20, "<") // JSON encodes each byte as six
	if r := run("fits", ids[:10], nil); r.Status != "success" || r.LogBytes != 3 {
		t.Fatalf("run = %+v", r)
	}
	// more than macOS takes in total and, in one entry, more than Linux takes
	long := map[string]string{strings.Repeat("N", 70000): strings.Repeat("a", maxValueBytes)}
	if r := run("os limit", ids, long); r.Status != "failed" || !strings.Contains(r.Reason, "argument list too long") {
		t.Fatalf("status=%s reason=%.200q", r.Status, r.Reason)
	}
}

func TestJobTotalSize(t *testing.T) {
	s := newTestService(t)
	f := withRunner(s, nil)
	ids := bigVariables(t, s, 32, "a")
	in := goodJob("j")
	in.VariableIDs = ids
	var ve *ValidationError
	if _, err := s.CreateJob(ctx, actor, in); !errors.As(err, &ve) {
		t.Fatalf("create: want ValidationError, got %v", err)
	}
	in.VariableIDs = ids[:31]
	j, err := s.CreateJob(ctx, actor, in)
	if err != nil {
		t.Fatal(err)
	}
	in.VariableIDs = ids
	if _, err := s.UpdateJob(ctx, actor, j.ID, in); !errors.As(err, &ve) {
		t.Fatalf("update: want ValidationError, got %v", err)
	}

	// variables that grow after they were assigned
	small, err := s.CreateVariable(ctx, actor, VariableInput{Name: "GROWS", Kind: "plain", Value: str("x")})
	if err != nil {
		t.Fatal(err)
	}
	in.VariableIDs = append([]int64{small.ID}, ids[:31]...)
	if _, err := s.UpdateJob(ctx, actor, j.ID, in); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateVariable(ctx, actor, small.ID, VariableInput{Name: "GROWS", Kind: "plain", Value: str(strings.Repeat("x", maxValueBytes))}); err != nil {
		t.Fatal(err)
	}
	id, err := s.RunNow(ctx, actor, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	settle(s)
	if r := runsOf(t, s, j.ID)[0]; r.ID != id || r.Status != "failed" || !strings.Contains(r.Reason, "2 MiB") || f.count() != 0 {
		t.Fatalf("calls=%d run=%+v", f.count(), r)
	}
}

func TestGetRun(t *testing.T) {
	s := newTestService(t)
	j := mustJob(t, s, "j")
	withRunner(s, nil)
	id, err := s.RunNow(ctx, actor, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	settle(s)
	got, err := s.GetRun(ctx, id)
	if err != nil || got.ID != id || got.JobID != j.ID || got.Trigger != "manual" || got.FinishedAt == nil || got.ExitCode == nil {
		t.Fatalf("GetRun = %+v, %v", got, err)
	}
	if _, err := s.GetRun(ctx, id+99); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
}

func TestLatestRuns(t *testing.T) {
	s := newTestService(t)
	a, b := mustJob(t, s, "a"), mustJob(t, s, "b")
	withRunner(s, nil)
	var last int64
	for i := 0; i < 3; i++ {
		last, _ = s.RunNow(ctx, actor, a.ID)
		settle(s)
	}
	got, err := s.LatestRuns(ctx, []int64{a.ID, b.ID})
	if err != nil || len(got) != 1 || got[a.ID].ID != last {
		t.Fatalf("got %+v, %v", got, err)
	}
	if got, err = s.LatestRuns(ctx, nil); err != nil || len(got) != 0 {
		t.Fatalf("empty: %+v, %v", got, err)
	}
}

// blockUntilCancelled is a runner that signals started and runs until its context ends.
func blockUntilCancelled(started chan struct{}) func(context.Context, runner.Request, io.Writer) (runner.Result, error) {
	return func(ctx context.Context, _ runner.Request, _ io.Writer) (runner.Result, error) {
		started <- struct{}{}
		<-ctx.Done()
		return runner.Result{}, ctx.Err()
	}
}

func TestStopRun(t *testing.T) {
	s := newTestService(t)
	j := mustJob(t, s, "j")
	started := make(chan struct{}, 1)
	withRunner(s, blockUntilCancelled(started))
	id, err := s.RunNow(ctx, actor, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	<-started
	if err := s.StopRun(ctx, actor, id); err != nil {
		t.Fatal(err)
	}
	// recorded by the time StopRun returns
	if r, _ := s.GetRun(ctx, id); r.Status != "interrupted" || r.Reason != "stopped by user" || r.FinishedAt == nil {
		t.Fatalf("run = %+v", r)
	}
	settle(s)
	if a := allAudit(t, s); !strings.Contains(a, fmt.Sprintf("run.stop|job:%d||{\"run_id\":%d}", j.ID, id)) {
		t.Fatalf("audit = %s", a)
	}
	withRunner(s, nil)
	next, err := s.RunNow(ctx, actor, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	settle(s)
	if r, _ := s.GetRun(ctx, next); r.Status != "success" {
		t.Fatalf("next run = %+v", r)
	}
	if err := s.StopRun(ctx, actor, 99); !errors.Is(err, ErrNotFound) {
		t.Fatalf("StopRun(99) = %v", err)
	}
}

func TestStopRunFinished(t *testing.T) {
	s := newTestService(t)
	j := mustJob(t, s, "j")
	withRunner(s, nil)
	id, _ := s.RunNow(ctx, actor, j.ID)
	settle(s)
	if err := s.StopRun(ctx, actor, id); !errors.Is(err, ErrRunFinished) {
		t.Fatalf("err = %v", err)
	}
	if r, _ := s.GetRun(ctx, id); r.Status != "success" || r.Reason != "" {
		t.Fatalf("run = %+v", r)
	}
	if strings.Contains(allAudit(t, s), "run.stop") {
		t.Fatal("finished run audited as stopped")
	}

	// a failed run waiting for its retry is finished too; the retry stays
	r2 := retryJob(t, s, "r", 1)
	fr := withFakeRetries(s)
	withRunner(s, exitWith(1))
	id2, _ := s.RunNow(ctx, actor, r2.ID)
	settle(s)
	if err := s.StopRun(ctx, actor, id2); !errors.Is(err, ErrRunFinished) {
		t.Fatalf("pending retry: err = %v", err)
	}
	s.runMu.Lock()
	pending := s.retries[r2.ID] != nil
	s.runMu.Unlock()
	if !pending || fr.count() != 1 {
		t.Fatal("StopRun dropped the pending retry")
	}
}

func TestStopRunRace(t *testing.T) {
	n := 0
	for i := range 20 {
		s := newTestService(t)
		j := mustJob(t, s, "j")
		started, release := make(chan struct{}, 1), make(chan struct{})
		withRunner(s, func(ctx context.Context, _ runner.Request, _ io.Writer) (runner.Result, error) {
			started <- struct{}{}
			select {
			case <-release:
				return runner.Result{}, nil
			case <-ctx.Done():
				return runner.Result{}, ctx.Err()
			}
		})
		id, err := s.RunNow(ctx, actor, j.ID)
		if err != nil {
			t.Fatal(err)
		}
		<-started
		errc := make(chan error, 1)
		go func() { errc <- s.StopRun(ctx, actor, id) }()
		// vary which side wins: the job ending on its own or the stop
		time.Sleep(time.Duration(i%5) * 100 * time.Microsecond)
		close(release)
		stopErr := <-errc
		settle(s)
		r, _ := s.GetRun(ctx, id)
		stopped := strings.Contains(allAudit(t, s), "run.stop")
		switch {
		case stopErr == nil && r.Status == "interrupted" && r.Reason == "stopped by user" && stopped:
			n++
		case errors.Is(stopErr, ErrRunFinished) && r.Status == "success" && !stopped:
		default:
			t.Fatalf("round %d: StopRun=%v run=%+v audited=%v", i, stopErr, r, stopped)
		}
	}
	t.Logf("stopped %d of 20 rounds", n)
}

func TestStopNoRetry(t *testing.T) {
	s := newTestService(t)
	f := newFakeTelegram(t, s)
	configureTelegram(t, s)
	j := retryJob(t, s, "j", 3)
	fr := withFakeRetries(s)
	started := make(chan struct{}, 1)
	withRunner(s, blockUntilCancelled(started))
	id, _ := s.RunNow(ctx, actor, j.ID)
	<-started
	if err := s.StopRun(ctx, Actor{Type: "token", ID: 7}, id); err != nil {
		t.Fatal(err)
	}
	settle(s)
	if r := runsOf(t, s, j.ID); len(r) != 1 || r[0].Reason != "stopped by token" || fr.count() != 0 {
		t.Fatalf("runs=%+v retries=%d", r, fr.count())
	}
	if c := f.all(); len(c) != 0 { // the stop was deliberate, so it is not alerted
		t.Fatalf("alerts = %+v", c)
	}
}

func TestStopRunPending(t *testing.T) {
	s := newTestService(t)
	j := mustJob(t, s, "j")
	old := stopWait
	stopWait = 20 * time.Millisecond
	t.Cleanup(func() { stopWait = old })
	started, release := make(chan struct{}, 1), make(chan struct{})
	withRunner(s, func(ctx context.Context, _ runner.Request, _ io.Writer) (runner.Result, error) {
		started <- struct{}{}
		<-ctx.Done()
		<-release // a job slow to die
		return runner.Result{}, ctx.Err()
	})
	id, _ := s.RunNow(ctx, actor, j.ID)
	<-started
	if err := s.StopRun(ctx, actor, id); !errors.Is(err, ErrStopPending) {
		t.Fatalf("err = %v", err)
	}
	// a second stop while the first is still waiting is told the same
	if err := s.StopRun(ctx, actor, id); !errors.Is(err, ErrStopPending) {
		t.Fatalf("second stop: err = %v", err)
	}
	if strings.Contains(allAudit(t, s), "run.stop") {
		t.Fatal("audited before the stop decided the outcome")
	}
	close(release)
	settle(s)
	if r, _ := s.GetRun(ctx, id); r.Status != "interrupted" || r.Reason != "stopped by user" {
		t.Fatalf("run = %+v", r)
	}
	if !strings.Contains(allAudit(t, s), "run.stop") {
		t.Fatal("stop that decided the outcome was not audited")
	}
}

// A stopped job that ignores SIGTERM keeps its job busy, shown as stopping,
// until the runner has killed it.
func TestStopHoldsJobUntilExit(t *testing.T) {
	s := newTestService(t)
	old := stopWait
	stopWait = 20 * time.Millisecond
	t.Cleanup(func() { stopWait = old })
	l := listenUnix(t)
	rctx, cancel := context.WithCancel(ctx)
	served := make(chan error, 1)
	go func() { served <- runner.Serve(rctx, l) }()
	defer func() { cancel(); <-served }()
	s.runner = runner.Client{Socket: l.Addr().String()}

	pidFile := filepath.Join(t.TempDir(), "pid")
	in := goodJob("stubborn")
	in.Command = "trap '' TERM; echo $$ > " + pidFile + "; sleep 60"
	j, err := s.CreateJob(ctx, actor, in)
	if err != nil {
		t.Fatal(err)
	}
	id, err := s.RunNow(ctx, actor, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	pid := 0
	for end := time.Now().Add(5 * time.Second); pid == 0 && time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if b, err := os.ReadFile(pidFile); err == nil && strings.HasSuffix(string(b), "\n") {
			pid, _ = strconv.Atoi(strings.TrimSpace(string(b)))
		}
	}
	if pid == 0 {
		t.Fatal("job never wrote its pid")
	}
	t.Cleanup(func() { syscall.Kill(pid, syscall.SIGKILL) })

	start := time.Now()
	if err := s.StopRun(ctx, actor, id); !errors.Is(err, ErrStopPending) {
		t.Fatalf("StopRun = %v", err)
	}
	if r, _ := s.GetRun(ctx, id); r.Status != "stopping" {
		t.Fatalf("GetRun = %+v", r)
	}
	if l, _ := s.LatestRuns(ctx, []int64{j.ID}); l[j.ID].Status != "stopping" {
		t.Fatalf("LatestRuns = %+v", l)
	}
	t1 := time.Date(2026, 1, 2, 3, 5, 0, 0, time.UTC)
	s.Fire(j.ID, t1) // still busy: skipped
	settle(s)
	if d := time.Since(start); d < 4*time.Second {
		t.Fatalf("job released after %v", d)
	}
	if syscall.Kill(pid, 0) != syscall.ESRCH {
		t.Fatal("job released while its process was alive")
	}
	runs := runsOf(t, s, j.ID)
	if len(runs) != 2 || runs[0].Status != "skipped" || runs[1].Status != "interrupted" || runs[1].Reason != "stopped by user" {
		t.Fatalf("runs = %+v", runs)
	}

	f := withRunner(s, nil)
	s.Fire(j.ID, t1.Add(5*time.Minute))
	settle(s)
	if f.count() != 1 || runsOf(t, s, j.ID)[0].Status != "success" {
		t.Fatalf("next Fire: calls=%d runs=%+v", f.count(), runsOf(t, s, j.ID))
	}
}

func TestRunHTTPJobRequest(t *testing.T) {
	s := newTestService(t)
	v, err := s.CreateVariable(ctx, actor, VariableInput{Name: "TOK", Kind: "secret", Value: str("hunter2")})
	if err != nil {
		t.Fatal(err)
	}
	in := httpJob("h")
	in.VariableIDs = []int64{v.ID}
	j, err := s.CreateJob(ctx, actor, in)
	if err != nil {
		t.Fatal(err)
	}
	f := withRunner(s, func(_ context.Context, _ runner.Request, out io.Writer) (runner.Result, error) {
		out.Write([]byte("tok=hunter2\n"))
		return runner.Result{}, nil
	})
	id, err := s.RunNow(ctx, actor, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	settle(s)
	req := f.calls[0]
	if !reflect.DeepEqual(req.HTTP, j.HTTP) || req.Env["TOK"] != "hunter2" ||
		!strings.Contains(req.Command, "too old for HTTP jobs") || !strings.Contains(req.Command, "exit 1") {
		t.Fatalf("req = %+v, http = %+v", req, req.HTTP)
	}
	rc, err := s.OpenRunLog(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	if b, _ := io.ReadAll(rc); string(b) != "tok=***\n" {
		t.Fatalf("log = %q", b)
	}
}
