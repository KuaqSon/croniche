package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KuaqSon/croniche/apps/croniche/internal/runner"
)

func agentActor(t *testing.T, s *Service) Actor {
	t.Helper()
	tok, _, err := s.CreateToken(ctx, actor, "agent", "write")
	if err != nil {
		t.Fatal(err)
	}
	return Actor{Type: "token", ID: tok.ID}
}

func changeRows(t *testing.T, s *Service) int {
	t.Helper()
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM pending_changes`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestProposeDoesNotTouchJob(t *testing.T) {
	s := newTestService(t)
	agent := agentActor(t, s)
	j := mustJob(t, s, "j")
	in := j.JobInput
	in.Command = "echo changed"
	c, err := s.ProposeUpdate(ctx, agent, j.ID, j.UpdatedAt, in)
	if err != nil {
		t.Fatal(err)
	}
	if c.Status != "pending" || c.Action != "update" || c.TokenID != agent.ID || c.JobID == nil || *c.JobID != j.ID ||
		c.BaseUpdatedAt == nil || !c.BaseUpdatedAt.Equal(j.UpdatedAt) || c.Proposed.Command != "echo changed" || c.ReviewedAt != nil {
		t.Fatalf("change = %+v", c)
	}
	got, _ := s.GetJob(ctx, j.ID)
	if got.Command != "echo hi" || !got.UpdatedAt.Equal(j.UpdatedAt) {
		t.Fatalf("job changed: %+v", got)
	}
	g, err := s.GetChange(ctx, c.ID)
	if err != nil || !reflect.DeepEqual(g, c) {
		t.Fatalf("GetChange = %+v, %v; want %+v", g, err, c)
	}
	var at string
	var aid int64
	if err := s.db.QueryRow(`SELECT actor_type, actor_id FROM audit_log WHERE action='change.propose' AND target=?`,
		"change:1").Scan(&at, &aid); err != nil || at != "token" || aid != agent.ID {
		t.Fatalf("audit actor = %s %d, %v", at, aid, err)
	}
	if n, _ := s.CountPendingChanges(ctx); n != 1 {
		t.Fatalf("pending = %d", n)
	}
	if _, err := s.ProposeDelete(ctx, actor, j.ID); err == nil {
		t.Fatal("a user must not propose")
	}
}

func TestProposeStaleBaseMessage(t *testing.T) {
	s := newTestService(t)
	agent := agentActor(t, s)
	j := mustJob(t, s, "j")
	// the job is edited after the agent read it and before the proposal lands
	edit := j.JobInput
	edit.Command = "echo human"
	if _, err := s.UpdateJob(ctx, actor, j.ID, edit); err != nil {
		t.Fatal(err)
	}
	in := j.JobInput
	in.Command = "echo agent"
	_, err := s.ProposeUpdate(ctx, agent, j.ID, j.UpdatedAt, in)
	if !errors.Is(err, ErrBaseStale) || err.Error() != "job changed since you read it; call get_job and propose again" {
		t.Fatalf("err = %v, want ErrBaseStale", err)
	}
	if n := changeRows(t, s); n != 0 {
		t.Fatalf("rows = %d", n)
	}
}

func TestProposeSendsTelegram(t *testing.T) {
	s := newTestService(t)
	f := newFakeTelegram(t, s)
	agent := agentActor(t, s) // named "agent"
	j := mustJob(t, s, "nightly backup")
	// unconfigured: nothing is sent
	if _, err := s.ProposeDelete(ctx, agent, j.ID); err != nil {
		t.Fatal(err)
	}
	settle(s)
	if c := f.all(); len(c) != 0 {
		t.Fatalf("unconfigured calls = %+v", c)
	}
	configureTelegram(t, s)
	t0 := s.now()
	tick := func(n int) { s.now = func() time.Time { return t0.Add(time.Duration(n) * time.Minute) } } // past each message's throttle window
	tick(1)
	in := goodJob("new job")
	in.Command = "echo SECRETCMD"
	in.Env = map[string]string{"SECRETKEY": "SECRETVAL"}
	created, err := s.ProposeCreate(ctx, agent, in)
	if err != nil {
		t.Fatal(err)
	}
	tick(2)
	up := j.JobInput
	up.Name = "renamed backup"
	up.Command = "echo SECRETCMD"
	updated, err := s.ProposeUpdate(ctx, agent, j.ID, j.UpdatedAt, up)
	if err != nil {
		t.Fatal(err)
	}
	tick(3)
	deleted, err := s.ProposeDelete(ctx, agent, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	settle(s)
	want := map[string]bool{
		fmt.Sprintf(`Croniche: agent "agent" proposed to create job "new job" (change #%d). Review it in Approvals.`, created.ID):        true,
		fmt.Sprintf(`Croniche: agent "agent" proposed to update job "nightly backup" (change #%d). Review it in Approvals.`, updated.ID): true,
		fmt.Sprintf(`Croniche: agent "agent" proposed to delete job "nightly backup" (change #%d). Review it in Approvals.`, deleted.ID): true,
	}
	c := f.all()
	if len(c) != 3 {
		t.Fatalf("calls = %+v", c)
	}
	for _, call := range c {
		txt := call.form.Get("text")
		if !want[txt] || strings.Contains(txt, "SECRET") || strings.Contains(txt, "http") {
			t.Errorf("unexpected text %q", txt)
		}
		delete(want, txt)
	}
}

func TestProposeValidates(t *testing.T) {
	s := newTestService(t)
	agent := agentActor(t, s)
	j := mustJob(t, s, "j")
	mustJob(t, s, "taken")
	bad := func(mod func(*JobInput)) JobInput { in := goodJob("new"); mod(&in); return in }
	cases := []struct {
		name, field string
		propose     func() error
	}{
		{"schedule", "schedule", func() error {
			_, err := s.ProposeCreate(ctx, agent, bad(func(i *JobInput) { i.Schedule = "nope" }))
			return err
		}},
		{"variable", "variable_ids", func() error {
			_, err := s.ProposeCreate(ctx, agent, bad(func(i *JobInput) { i.VariableIDs = []int64{99} }))
			return err
		}},
		{"name create", "name", func() error {
			_, err := s.ProposeCreate(ctx, agent, goodJob("taken"))
			return err
		}},
		{"bidi command", "command", func() error {
			_, err := s.ProposeCreate(ctx, agent, bad(func(i *JobInput) { i.Command = "echo \u202eevil" }))
			return err
		}},
		{"bidi name", "name", func() error {
			_, err := s.ProposeCreate(ctx, agent, bad(func(i *JobInput) { i.Name = "a\u2066b" }))
			return err
		}},
		{"bidi workdir", "workdir", func() error {
			_, err := s.ProposeCreate(ctx, agent, bad(func(i *JobInput) { i.Workdir = "/tmp/\u200f" }))
			return err
		}},
		{"bidi env value", "env", func() error {
			_, err := s.ProposeCreate(ctx, agent, bad(func(i *JobInput) { i.Env = map[string]string{"A": "x\u061c"} }))
			return err
		}},
		{"name update", "name", func() error {
			_, err := s.ProposeUpdate(ctx, agent, j.ID, j.UpdatedAt, goodJob("taken"))
			return err
		}},
	}
	for _, c := range cases {
		var ve *ValidationError
		if err := c.propose(); !errors.As(err, &ve) || ve.Field != c.field {
			t.Errorf("%s: got %v", c.name, err)
		}
	}
	if _, err := s.ProposeUpdate(ctx, agent, 999, time.Time{}, goodJob("x")); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing job: %v", err)
	}
	if _, err := s.ProposeDelete(ctx, agent, 999); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing job delete: %v", err)
	}
	if n := changeRows(t, s); n != 0 {
		t.Fatalf("rows = %d", n)
	}
}

func TestApproveCreateUpdateDelete(t *testing.T) {
	s := newTestService(t)
	fs := &fakeSched{}
	s.SetScheduler(fs)
	agent := agentActor(t, s)

	c, err := s.ProposeCreate(ctx, agent, goodJob("made"))
	if err != nil {
		t.Fatal(err)
	}
	c, err = s.ApproveChange(ctx, actor, c.ID)
	if err != nil || c.Status != "approved" || c.ReviewedAt == nil || c.JobID == nil {
		t.Fatalf("approve create: %+v, %v", c, err)
	}
	j, err := s.GetJob(ctx, *c.JobID)
	if err != nil || j.Name != "made" {
		t.Fatalf("job = %+v, %v", j, err)
	}

	in := j.JobInput
	in.Schedule = "0 * * * *"
	c, _ = s.ProposeUpdate(ctx, agent, j.ID, j.UpdatedAt, in)
	if c, err = s.ApproveChange(ctx, actor, c.ID); err != nil || c.Status != "approved" {
		t.Fatalf("approve update: %+v, %v", c, err)
	}
	if j, _ = s.GetJob(ctx, j.ID); j.Schedule != "0 * * * *" {
		t.Fatalf("schedule = %q", j.Schedule)
	}

	c, _ = s.ProposeDelete(ctx, agent, j.ID)
	if c, err = s.ApproveChange(ctx, actor, c.ID); err != nil || c.Status != "approved" {
		t.Fatalf("approve delete: %+v, %v", c, err)
	}
	if _, err := s.GetJob(ctx, j.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("job still there: %v", err)
	}

	want := []string{"sync:1:*/5 * * * *", "sync:1:0 * * * *", "remove:1"}
	if !reflect.DeepEqual(fs.calls, want) {
		t.Fatalf("sched = %v", fs.calls)
	}
	for _, act := range []string{"job.create", "job.update", "job.delete"} {
		var typ string
		if err := s.db.QueryRow(`SELECT actor_type FROM audit_log WHERE action=?`, act).Scan(&typ); err != nil || typ != "user" {
			t.Errorf("%s actor = %q, %v", act, typ, err)
		}
	}
	if auditCount(t, s, "change.approve") != 3 || auditCount(t, s, "change.propose") != 3 {
		t.Fatal("change audit missing")
	}
	if n, _ := s.CountPendingChanges(ctx); n != 0 {
		t.Fatalf("pending = %d", n)
	}
}

func TestApproveStale(t *testing.T) {
	s := newTestService(t)
	agent := agentActor(t, s)
	j := mustJob(t, s, "j")

	// edited after the proposal
	in := j.JobInput
	in.Command = "echo agent"
	c, _ := s.ProposeUpdate(ctx, agent, j.ID, j.UpdatedAt, in)
	edit := j.JobInput
	edit.Command = "echo human"
	if _, err := s.UpdateJob(ctx, actor, j.ID, edit); err != nil {
		t.Fatal(err)
	}
	got, err := s.ApproveChange(ctx, actor, c.ID)
	if !errors.Is(err, ErrChangeStale) || got.Status != "stale" || got.Reason == "" || got.ReviewedAt == nil {
		t.Fatalf("approve = %+v, %v", got, err)
	}
	if j2, _ := s.GetJob(ctx, j.ID); j2.Command != "echo human" {
		t.Fatalf("command = %q", j2.Command)
	}
	if g, _ := s.GetChange(ctx, c.ID); g.Status != "stale" {
		t.Fatalf("stored status = %q", g.Status)
	}

	// deleted after the proposal
	c, _ = s.ProposeDelete(ctx, agent, j.ID)
	cur, _ := s.GetJob(ctx, j.ID)
	c2, _ := s.ProposeUpdate(ctx, agent, j.ID, cur.UpdatedAt, edit)
	if err := s.DeleteJob(ctx, actor, j.ID); err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{c.ID, c2.ID} {
		if got, err := s.ApproveChange(ctx, actor, id); !errors.Is(err, ErrChangeStale) || got.Status != "stale" {
			t.Fatalf("approve on deleted job = %+v, %v", got, err)
		}
	}

	// name taken since the proposal
	c, _ = s.ProposeCreate(ctx, agent, goodJob("dup"))
	mustJob(t, s, "dup")
	got, err = s.ApproveChange(ctx, actor, c.ID)
	if !errors.Is(err, ErrChangeStale) || got.Reason != "a job with this name already exists" {
		t.Fatalf("approve dup = %+v, %v", got, err)
	}

	// variable deleted since the proposal
	v, err := s.CreateVariable(ctx, actor, VariableInput{Name: "V", Kind: "plain", Value: str("1")})
	if err != nil {
		t.Fatal(err)
	}
	in = goodJob("withvar")
	in.VariableIDs = []int64{v.ID}
	c, err = s.ProposeCreate(ctx, agent, in)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteVariable(ctx, actor, v.ID); err != nil {
		t.Fatal(err)
	}
	got, err = s.ApproveChange(ctx, actor, c.ID)
	if !errors.Is(err, ErrChangeStale) || got.Reason != "variable 1 no longer exists" {
		t.Fatalf("approve missing var = %+v, %v", got, err)
	}
	// every stale approval is audited, as stale
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM audit_log WHERE action='change.approve' AND actor_type='user'
		AND target LIKE 'change:%' AND after LIKE '%"result":"stale"%' AND after LIKE '%"reason":"%'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 5 || auditCount(t, s, "change.approve") != 5 {
		t.Fatalf("stale audit rows = %d of %d", n, auditCount(t, s, "change.approve"))
	}
}

func TestApproveTwoChangesSameJob(t *testing.T) {
	s := newTestService(t)
	agent := agentActor(t, s)
	j := mustJob(t, s, "j")
	a, b := j.JobInput, j.JobInput
	a.Command, b.Command = "echo a", "echo b"
	ca, _ := s.ProposeUpdate(ctx, agent, j.ID, j.UpdatedAt, a)
	cb, _ := s.ProposeUpdate(ctx, agent, j.ID, j.UpdatedAt, b)
	if _, err := s.ApproveChange(ctx, actor, ca.ID); err != nil {
		t.Fatal(err)
	}
	if got, err := s.ApproveChange(ctx, actor, cb.ID); !errors.Is(err, ErrChangeStale) || got.Status != "stale" {
		t.Fatalf("second = %+v, %v", got, err)
	}
	if j2, _ := s.GetJob(ctx, j.ID); j2.Command != "echo a" {
		t.Fatalf("command = %q", j2.Command)
	}
}

func TestApproveDeleteRunningJob(t *testing.T) {
	s := newTestService(t)
	agent := agentActor(t, s)
	j := mustJob(t, s, "j")
	started, release := make(chan struct{}), make(chan struct{})
	withRunner(s, func(context.Context, runner.Request, io.Writer) (runner.Result, error) {
		close(started)
		<-release
		return runner.Result{}, nil
	})
	c, err := s.ProposeDelete(ctx, agent, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.RunNow(ctx, actor, j.ID); err != nil {
		t.Fatal(err)
	}
	<-started
	if got, err := s.ApproveChange(ctx, actor, c.ID); !errors.Is(err, ErrJobRunning) || got.ID != 0 {
		t.Fatalf("got = %+v, err = %v", got, err)
	}
	close(release)
	settle(s)
	if g, _ := s.GetChange(ctx, c.ID); g.Status != "pending" || g.ReviewedAt != nil {
		t.Fatalf("change = %+v", g)
	}
	if _, err := s.GetJob(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ApproveChange(ctx, actor, c.ID); err != nil {
		t.Fatal(err)
	}
}

func TestApproveClosed(t *testing.T) {
	s := newTestService(t)
	agent := agentActor(t, s)
	j := mustJob(t, s, "j")
	approved, _ := s.ProposeCreate(ctx, agent, goodJob("a"))
	if _, err := s.ApproveChange(ctx, actor, approved.ID); err != nil {
		t.Fatal(err)
	}
	rejected, _ := s.ProposeDelete(ctx, agent, j.ID)
	if err := s.RejectChange(ctx, actor, rejected.ID); err != nil {
		t.Fatal(err)
	}
	if g, _ := s.GetChange(ctx, rejected.ID); g.Status != "rejected" || g.ReviewedAt == nil {
		t.Fatalf("rejected = %+v", g)
	}
	stale, _ := s.ProposeCreate(ctx, agent, goodJob("b"))
	mustJob(t, s, "b")
	if _, err := s.ApproveChange(ctx, actor, stale.ID); !errors.Is(err, ErrChangeStale) {
		t.Fatal(err)
	}
	for _, id := range []int64{approved.ID, rejected.ID, stale.ID} {
		if _, err := s.ApproveChange(ctx, actor, id); !errors.Is(err, ErrChangeClosed) {
			t.Errorf("approve %d: %v", id, err)
		}
		if err := s.RejectChange(ctx, actor, id); !errors.Is(err, ErrChangeClosed) {
			t.Errorf("reject %d: %v", id, err)
		}
	}
	if _, err := s.ApproveChange(ctx, actor, 999); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing: %v", err)
	}
	if auditCount(t, s, "change.reject") != 1 {
		t.Fatal("reject not audited once")
	}
	if all, _ := s.ListChanges(ctx, "", 0, 0); len(all) != 3 || all[0].ID != stale.ID {
		t.Fatalf("list = %+v", all)
	}
	if r, _ := s.ListChanges(ctx, "rejected", 10, 0); len(r) != 1 || r[0].ID != rejected.ID {
		t.Fatalf("list rejected = %+v", r)
	}
}

func TestApproveConcurrent(t *testing.T) {
	s := newTestService(t)
	fs := &fakeSched{}
	s.SetScheduler(fs)
	agent := agentActor(t, s)
	c, _ := s.ProposeCreate(ctx, agent, goodJob("once"))
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok := 0
	for range 10 {
		wg.Go(func() {
			_, err := s.ApproveChange(ctx, actor, c.ID)
			if err != nil && !errors.Is(err, ErrChangeClosed) {
				t.Error(err)
			}
			mu.Lock()
			if err == nil {
				ok++
			}
			mu.Unlock()
		})
	}
	wg.Wait()
	jobs, _ := s.ListJobs(ctx, JobFilter{}, 0, 0)
	if ok != 1 || len(jobs) != 1 || len(fs.calls) != 1 || auditCount(t, s, "job.create") != 1 {
		t.Fatalf("ok=%d jobs=%d sched=%v", ok, len(jobs), fs.calls)
	}
}

// A change whose token was revoked without rejecting it (before revoking did
// that) is refused and closed, not applied.
func TestApproveRevokedTokenRefused(t *testing.T) {
	s := newTestService(t)
	agent := agentActor(t, s)
	c, err := s.ProposeCreate(ctx, agent, goodJob("x"))
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, s, `UPDATE api_tokens SET revoked_at=1 WHERE id=?`, agent.ID)
	got, err := s.ApproveChange(ctx, actor, c.ID)
	if !errors.Is(err, ErrChangeRevoked) || got.Status != "rejected" || got.Reason != "token revoked" {
		t.Fatalf("approve = %+v, %v", got, err)
	}
	if g, _ := s.GetChange(ctx, c.ID); g.Status != "rejected" || g.ReviewedAt == nil {
		t.Fatalf("stored = %+v", g)
	}
	if jobs, _ := s.ListJobs(ctx, JobFilter{}, 0, 0); len(jobs) != 0 {
		t.Fatalf("job created: %+v", jobs)
	}
	if !strings.Contains(allAudit(t, s), `change.approve|change:1||{"reason":"token revoked","result":"rejected"}`) {
		t.Fatalf("audit:\n%s", allAudit(t, s))
	}
}

// One proposal message per token a minute; the next one counts the rest.
// Run alerts are never held back.
func TestProposeTelegramThrottled(t *testing.T) {
	s := newTestService(t)
	f := newFakeTelegram(t, s)
	configureTelegram(t, s)
	t0 := s.now()
	agent, other := agentActor(t, s), agentActor(t, s)
	for _, n := range []string{"a", "b", "c"} {
		if _, err := s.ProposeCreate(ctx, agent, goodJob(n)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.ProposeCreate(ctx, other, goodJob("d")); err != nil {
		t.Fatal(err)
	}
	j := mustJob(t, s, "failing")
	withRunner(s, func(context.Context, runner.Request, io.Writer) (runner.Result, error) {
		return runner.Result{ExitCode: 1}, nil
	})
	s.RunNow(ctx, actor, j.ID)
	settle(s)
	texts := func() (out []string) {
		for _, c := range f.all() {
			out = append(out, c.form.Get("text"))
		}
		return
	}
	got := texts()
	if len(got) != 3 || !strings.Contains(strings.Join(got, "\n"), `job "a"`) || !strings.Contains(strings.Join(got, "\n"), `job "d"`) ||
		!strings.Contains(strings.Join(got, "\n"), `job "failing" failed`) {
		t.Fatalf("in the window: %q", got)
	}
	s.now = func() time.Time { return t0.Add(59 * time.Second) }
	s.ProposeCreate(ctx, agent, goodJob("e"))
	settle(s)
	if n := len(f.all()); n != 3 {
		t.Fatalf("sent inside the window: %q", texts())
	}
	s.now = func() time.Time { return t0.Add(61 * time.Second) }
	c, _ := s.ProposeCreate(ctx, agent, goodJob("f"))
	settle(s)
	got = texts()
	want := fmt.Sprintf(`Croniche: agent "agent" proposed to create job "f" (change #%d). Review it in Approvals. (+3 more since the last message)`, c.ID)
	if len(got) != 4 || got[3] != want {
		t.Fatalf("after the window: %q", got)
	}
}

// Long names are cut so the message stays within Telegram's limits.
func TestProposeTelegramClipsNames(t *testing.T) {
	s := newTestService(t)
	f := newFakeTelegram(t, s)
	configureTelegram(t, s)
	agent := agentActor(t, s)
	mustExec(t, s, `UPDATE api_tokens SET name=? WHERE id=?`, strings.Repeat("t", 80), agent.ID)
	c, err := s.ProposeCreate(ctx, agent, goodJob(strings.Repeat("é", 100)))
	if err != nil {
		t.Fatal(err)
	}
	settle(s)
	want := fmt.Sprintf(`Croniche: agent "%s…" proposed to create job "%s…" (change #%d). Review it in Approvals.`,
		strings.Repeat("t", 63), strings.Repeat("é", 63), c.ID)
	if got := f.all(); len(got) != 1 || got[0].form.Get("text") != want {
		t.Fatalf("calls = %+v", got)
	}
}

func TestOldPendingCreateWithoutKind(t *testing.T) {
	s := newTestService(t)
	agent := agentActor(t, s)
	b, err := json.Marshal(goodJob("old"))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	delete(m, "kind")
	delete(m, "http")
	if b, err = json.Marshal(m); err != nil {
		t.Fatal(err)
	}
	mustExec(t, s, `INSERT INTO pending_changes(action,payload,proposed_by_token,status,created_at) VALUES('create',?,?,'pending',0)`, string(b), agent.ID)
	c, err := s.ApproveChange(ctx, actor, 1)
	if err != nil || c.Status != "approved" {
		t.Fatalf("approve: %+v, %v", c, err)
	}
	j, err := s.GetJob(ctx, *c.JobID)
	if err != nil || j.Kind != KindShell || j.Command != "echo hi" {
		t.Fatalf("job = %+v, %v", j, err)
	}
	f := withRunner(s, nil)
	if _, err := s.RunNow(ctx, actor, j.ID); err != nil {
		t.Fatal(err)
	}
	settle(s)
	if f.calls[0].HTTP != nil || f.calls[0].Command != "echo hi" {
		t.Fatalf("req = %+v", f.calls[0])
	}
}

func TestProposeHTTPBidi(t *testing.T) {
	s := newTestService(t)
	agent := agentActor(t, s)
	for _, mod := range []func(*JobInput){
		func(i *JobInput) { i.HTTP.URL = "https://example.com/‮" },
		func(i *JobInput) { i.HTTP.Headers = map[string]string{"X-A": "a‮b"} },
		func(i *JobInput) { i.HTTP.Body = "a‮b" },
	} {
		in := httpJob("h")
		mod(&in)
		var ve *ValidationError
		if _, err := s.ProposeCreate(ctx, agent, in); !errors.As(err, &ve) || ve.Message != bidiMsg {
			t.Errorf("got %v", err)
		}
	}
}
