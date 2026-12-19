package web

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/KuaqSon/croniche/apps/croniche/internal/runner"
	"github.com/KuaqSon/croniche/apps/croniche/internal/service"
)

func (e *env) agent() service.Actor {
	e.t.Helper()
	tok, _, err := e.svc.CreateToken(e.t.Context(), user1, "deploy-bot", "write")
	if err != nil {
		e.t.Fatal(err)
	}
	return service.Actor{Type: "token", ID: tok.ID}
}

func jobIn(name string) service.JobInput {
	return service.JobInput{Name: name, Schedule: "0 12 * * *", Timezone: "UTC", Command: "true", TimeoutSec: 60, Enabled: true, RetryBackoffSec: 60}
}

func TestChangesList(t *testing.T) {
	e := newEnv(t)
	c := withCookie(e.login())
	a := e.agent()
	for _, n := range []string{"one", "two", "three"} {
		if _, err := e.svc.ProposeCreate(t.Context(), a, jobIn(n)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.svc.ApproveChange(t.Context(), user1, 1); err != nil {
		t.Fatal(err)
	}
	b := e.do("GET", "/changes", nil, c).Body.String()
	if strings.Contains(b, "/changes/1\"") || !strings.Contains(b, "/changes/2\"") || !strings.Contains(b, "/changes/3\"") {
		t.Fatalf("pending list: %s", b)
	}
	if !strings.Contains(b, "Approvals") || !strings.Contains(b, ">2</span>") || !strings.Contains(b, "deploy-bot") {
		t.Fatalf("nav badge or proposer missing: %s", b)
	}
	b = e.do("GET", "/changes?status=all", nil, c).Body.String()
	for _, id := range []string{"1", "2", "3"} {
		if !strings.Contains(b, "/changes/"+id+"\"") {
			t.Fatalf("all lacks %s: %s", id, b)
		}
	}
}

func TestChangeDiff(t *testing.T) {
	e := newEnv(t)
	c := withCookie(e.login())
	a := e.agent()
	vr, err := e.svc.CreateVariable(t.Context(), user1, service.VariableInput{Name: "REGION", Kind: "plain", Value: ptr("eu")})
	if err != nil {
		t.Fatal(err)
	}
	vt, err := e.svc.CreateVariable(t.Context(), user1, service.VariableInput{Name: "TOKEN", Kind: "secret", Value: ptr("sekret-value")})
	if err != nil {
		t.Fatal(err)
	}
	in := jobIn("backup")
	in.Env = map[string]string{"A": "1", "GONE": "x", "SAME": "s"}
	in.VariableIDs = []int64{vr.ID}
	j, err := e.svc.CreateJob(t.Context(), user1, in)
	if err != nil {
		t.Fatal(err)
	}
	up := in
	up.Command = "run-new-thing"
	up.Env = map[string]string{"A": "2", "NEW": "n", "SAME": "s"}
	up.VariableIDs = []int64{vt.ID}
	if _, err := e.svc.ProposeUpdate(t.Context(), a, j.ID, j.UpdatedAt, up); err != nil {
		t.Fatal(err)
	}
	b := e.do("GET", "/changes/1", nil, c).Body.String()
	for _, s := range []string{"true", "run-new-thing", "TOKEN", "REGION", "Added", "Removed", "GONE", "NEW", "unchanged", "bg-muted"} {
		if !strings.Contains(b, s) {
			t.Errorf("detail lacks %q", s)
		}
	}
	if i, k := strings.Index(b, "Added"), strings.Index(b, "TOKEN"); k < i || strings.Index(b, "Removed") < k {
		t.Error("TOKEN not under Added")
	}
	if strings.Contains(b, "sekret-value") || strings.Contains(b, `value="eu"`) {
		t.Error("variable value shown")
	}
	// A deleted job still renders.
	if err := e.svc.DeleteJob(t.Context(), user1, j.ID); err != nil {
		t.Fatal(err)
	}
	if w := e.do("GET", "/changes/1", nil, c); w.Code != 200 || !strings.Contains(w.Body.String(), "job deleted") {
		t.Fatalf("deleted job: %d %s", w.Code, w.Body)
	}
}

func TestChangeShowsEverything(t *testing.T) {
	e := newEnv(t)
	c := withCookie(e.login())
	in := jobIn("big")
	in.Command = strings.Repeat("x", 100<<10-100) + "<script>alert(1)</script>END"
	if _, err := e.svc.ProposeCreate(t.Context(), e.agent(), in); err != nil {
		t.Fatal(err)
	}
	b := e.do("GET", "/changes/1", nil, c).Body.String()
	if !strings.Contains(b, "&lt;script&gt;alert(1)&lt;/script&gt;END") || strings.Contains(b, "<script>alert") {
		t.Fatal("command cut or not escaped")
	}
}

type blockRunner struct{ started, release chan struct{} }

func (b blockRunner) Run(ctx context.Context, _ runner.Request, _ io.Writer) (runner.Result, error) {
	close(b.started)
	select {
	case <-b.release:
	case <-ctx.Done():
	}
	return runner.Result{}, nil
}

func TestApproveRejectFlow(t *testing.T) {
	e := newEnv(t)
	c := withCookie(e.login())
	a := e.agent()
	if _, err := e.svc.ProposeCreate(t.Context(), a, jobIn("made")); err != nil {
		t.Fatal(err)
	}
	j := e.newJob("other")
	up := jobIn("other")
	up.Command = "changed"
	if _, err := e.svc.ProposeUpdate(t.Context(), a, j.ID, j.UpdatedAt, up); err != nil {
		t.Fatal(err)
	}
	w := e.do("POST", "/changes/1/approve", nil, c)
	if w.Code != 303 || location(w) != "/changes/1" {
		t.Fatalf("approve: %d %q", w.Code, location(w))
	}
	if _, err := e.svc.GetJob(t.Context(), 1); err != nil {
		t.Fatalf("job not created: %v", err)
	}
	if b := e.do("GET", "/changes/1", nil, c).Body.String(); !strings.Contains(b, "approved") || strings.Contains(b, "/changes/1/approve") {
		t.Fatalf("after approve: %s", b)
	}
	if w := e.do("POST", "/changes/2/reject", nil, c); w.Code != 303 || location(w) != "/changes/2" {
		t.Fatalf("reject: %d", w.Code)
	}
	got, err := e.svc.GetJob(t.Context(), j.ID)
	if err != nil || got.Command != "true" {
		t.Fatalf("rejected change applied: %q", got.Command)
	}
	if b := e.do("GET", "/changes/2", nil, c).Body.String(); !strings.Contains(b, "rejected") {
		t.Fatalf("after reject: %s", b)
	}
	if w := e.do("POST", "/changes/1/approve", nil, c); w.Code != 409 {
		t.Fatalf("second approve: %d", w.Code)
	}
}

func TestApproveRunningJob(t *testing.T) {
	br := blockRunner{make(chan struct{}), make(chan struct{})}
	e := newEnvRunner(t, br)
	c := withCookie(e.login())
	j := e.newJob("busy")
	if _, err := e.svc.ProposeDelete(t.Context(), e.agent(), j.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.RunNow(t.Context(), user1, j.ID); err != nil {
		t.Fatal(err)
	}
	<-br.started
	if b := e.do("GET", "/changes/1", nil, c).Body.String(); !strings.Contains(b, "Approving deletes this job") {
		t.Error("no delete warning")
	}
	w := e.do("POST", "/changes/1/approve", nil, c)
	close(br.release)
	e.svc.Shutdown()
	if w.Code != 409 || !strings.Contains(w.Body.String(), "running") {
		t.Fatalf("running: %d %s", w.Code, w.Body)
	}
}

func TestApproveStaleShown(t *testing.T) {
	e := newEnv(t)
	c := withCookie(e.login())
	j := e.newJob("edited")
	up := jobIn("edited")
	up.Command = "agent-way"
	if _, err := e.svc.ProposeUpdate(t.Context(), e.agent(), j.ID, j.UpdatedAt, up); err != nil {
		t.Fatal(err)
	}
	e.clk.Add(time.Second)
	user := jobIn("edited")
	user.Command = "user-way"
	if _, err := e.svc.UpdateJob(t.Context(), user1, j.ID, user); err != nil {
		t.Fatal(err)
	}
	if w := e.do("POST", "/changes/1/approve", nil, c); w.Code != 303 || location(w) != "/changes/1" {
		t.Fatalf("stale approve: %d %q", w.Code, location(w))
	}
	ch, err := e.svc.GetChange(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	b := e.do("GET", "/changes/1", nil, c).Body.String()
	if ch.Status != "stale" || ch.Reason == "" || !strings.Contains(b, "stale") || !strings.Contains(b, ch.Reason) {
		t.Fatalf("stale page: %q %s", ch.Reason, b)
	}
	if got, err := e.svc.GetJob(t.Context(), j.ID); err != nil || got.Command != "user-way" {
		t.Fatalf("job = %q", got.Command)
	}
}

func TestChangeRoutesNeedPOST(t *testing.T) {
	e := newEnv(t)
	c := withCookie(e.login())
	if _, err := e.svc.ProposeCreate(t.Context(), e.agent(), jobIn("x")); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/changes/1/approve", "/changes/1/reject"} {
		if w := e.do("GET", p, nil, c); w.Code != 405 && w.Code != 404 {
			t.Errorf("GET %s = %d", p, w.Code)
		}
	}
	if ch, err := e.svc.GetChange(t.Context(), 1); err != nil || ch.Status != "pending" {
		t.Fatal("changed by GET")
	}
	if w := e.do("GET", "/changes/99", nil, c); w.Code != 404 {
		t.Fatalf("unknown: %d", w.Code)
	}
}

func TestAuditShowsTokenName(t *testing.T) {
	e := newEnv(t)
	c := withCookie(e.login())
	a := e.agent()
	if _, err := e.svc.ProposeCreate(t.Context(), a, jobIn("x")); err != nil {
		t.Fatal(err)
	}
	if b := e.do("GET", "/audit", nil, c).Body.String(); !strings.Contains(b, "token deploy-bot (#1)") {
		t.Fatalf("audit: %s", b)
	}
}

func TestEnvRows(t *testing.T) {
	cur := map[string]string{"SAME": "s", "GONE": "g", "CHG": "a", "CLR": "x"}
	prop := map[string]string{"SAME": "s", "NEW": "n", "CHG": "b", "CLR": ""}
	want := map[string]struct {
		changed  bool
		cur, new string
	}{
		"env SAME": {false, "s", "s"}, "env GONE": {true, "g", absent}, "env NEW": {true, absent, "n"},
		"env CHG": {true, "a", "b"}, "env CLR": {true, "x", "(empty)"},
	}
	rows := envRows("update", false, cur, prop)
	if len(rows) != len(want) {
		t.Fatalf("rows = %+v", rows)
	}
	for _, r := range rows {
		if w := want[r.Field]; r.Changed != w.changed || r.Current != w.cur || r.Proposed != w.new {
			t.Errorf("%s = %+v, want %+v", r.Field, r, w)
		}
	}
}

func TestChangeFieldMarks(t *testing.T) {
	e := newEnv(t)
	c := withCookie(e.login())
	j := e.newJob("marks")
	up := jobIn("marks")
	up.Enabled, up.TimeoutSec = false, 120
	if _, err := e.svc.ProposeUpdate(t.Context(), e.agent(), j.ID, j.UpdatedAt, up); err != nil {
		t.Fatal(err)
	}
	b := e.do("GET", "/changes/1", nil, c).Body.String()
	row := func(field string) string {
		i := strings.Index(b, ">"+field)
		if i < 0 {
			t.Fatalf("no row %s", field)
		}
		start := strings.LastIndex(b[:i], "<tr")
		end := strings.Index(b[i:], "</td>")
		return b[start : i+end]
	}
	for _, f := range []string{"Enabled", "Timeout (s)"} {
		if !strings.Contains(row(f), "bg-muted") || strings.Contains(row(f), "unchanged") {
			t.Errorf("%s not marked changed: %s", f, row(f))
		}
	}
	if n := row("Name"); strings.Contains(n, "bg-muted") || !strings.Contains(n, "unchanged") {
		t.Errorf("Name should be unchanged: %s", n)
	}
}

func TestChangeDeletedJobAndVariable(t *testing.T) {
	e := newEnv(t)
	c := withCookie(e.login())
	v, err := e.svc.CreateVariable(t.Context(), user1, service.VariableInput{Name: "DOOMED", Kind: "plain", Value: ptr("x")})
	if err != nil {
		t.Fatal(err)
	}
	j := e.newJob("gone")
	up := jobIn("gone")
	up.Command = "proposed-cmd"
	up.VariableIDs = []int64{v.ID}
	if _, err := e.svc.ProposeUpdate(t.Context(), e.agent(), j.ID, j.UpdatedAt, up); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.DeleteJob(t.Context(), user1, j.ID); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.DeleteVariable(t.Context(), user1, v.ID); err != nil {
		t.Fatal(err)
	}
	b := e.do("GET", "/changes/1", nil, c).Body.String()
	if strings.Contains(b, "unchanged") || !strings.Contains(b, "proposed-cmd") || !strings.Contains(b, "job deleted") {
		t.Fatalf("deleted job page: %s", b)
	}
	if !strings.Contains(b, "#1 (deleted)") {
		t.Fatalf("deleted variable not named: %s", b)
	}
}

func TestChangeWarnsWhenJobEdited(t *testing.T) {
	e := newEnv(t)
	c := withCookie(e.login())
	j, err := e.svc.CreateJob(t.Context(), user1, jobIn("backup"))
	if err != nil {
		t.Fatal(err)
	}
	up := j.JobInput
	up.Command = "run-new-thing"
	if _, err := e.svc.ProposeUpdate(t.Context(), e.agent(), j.ID, j.UpdatedAt, up); err != nil {
		t.Fatal(err)
	}
	const warn = "The job changed since this proposal; approving will mark it stale."
	if b := e.do("GET", "/changes/1", nil, c).Body.String(); strings.Contains(b, warn) {
		t.Error("warning shown for an unchanged job")
	}
	e.clk.Add(time.Minute)
	edit := j.JobInput
	edit.Command = "human-edit"
	if _, err := e.svc.UpdateJob(t.Context(), user1, j.ID, edit); err != nil {
		t.Fatal(err)
	}
	if b := e.do("GET", "/changes/1", nil, c).Body.String(); !strings.Contains(b, warn) {
		t.Errorf("no warning after the job was edited:\n%s", b)
	}
}

func TestChangeDiffRetryFields(t *testing.T) {
	e := newEnv(t)
	c := withCookie(e.login())
	j, err := e.svc.CreateJob(t.Context(), user1, jobIn("j"))
	if err != nil {
		t.Fatal(err)
	}
	up := jobIn("j")
	up.RetryMax, up.RetryBackoffSec = 3, 45
	if _, err := e.svc.ProposeUpdate(t.Context(), e.agent(), j.ID, j.UpdatedAt, up); err != nil {
		t.Fatal(err)
	}
	b := e.do("GET", "/changes/1", nil, c).Body.String()
	for _, s := range []string{"Retries", "Retry delay (s)", ">3<", ">45<"} {
		if !strings.Contains(b, s) {
			t.Errorf("diff lacks %q", s)
		}
	}
}

func TestChangeDiffTags(t *testing.T) {
	e := newEnv(t)
	c := withCookie(e.login())
	in := jobIn("backup")
	in.Tags = []string{"keepme", "oldtag"}
	j, err := e.svc.CreateJob(t.Context(), user1, in)
	if err != nil {
		t.Fatal(err)
	}
	up := in
	up.Tags = []string{"keepme", "newtag"}
	if _, err := e.svc.ProposeUpdate(t.Context(), e.agent(), j.ID, j.UpdatedAt, up); err != nil {
		t.Fatal(err)
	}
	b := e.do("GET", "/changes/1", nil, c).Body.String()
	i, k, r, o := strings.Index(b, "Tags added"), strings.Index(b, "newtag</li>"), strings.Index(b, "Tags removed"), strings.LastIndex(b, "oldtag</li>")
	if i < 0 || k < i || r < k || o < r {
		t.Errorf("tag diff missing or misplaced (%d %d %d %d): %s", i, k, r, o, b)
	}
	if strings.Count(b, "keepme</li>") != 0 {
		t.Error("unchanged tag listed as changed")
	}
}

func TestChangeDiffHTTP(t *testing.T) {
	e := newEnv(t)
	c := withCookie(e.login())
	a := e.agent()
	j, err := e.svc.CreateJob(t.Context(), user1, jobIn("hook"))
	if err != nil {
		t.Fatal(err)
	}
	up := jobIn("hook")
	up.Command, up.Kind = "", service.KindHTTP
	up.HTTP = &runner.HTTPSpec{Method: "POST", URL: "https://example.com/x"}
	if _, err := e.svc.ProposeUpdate(t.Context(), a, j.ID, j.UpdatedAt, up); err != nil {
		t.Fatal(err)
	}
	b := e.do("GET", "/changes/1", nil, c).Body.String()
	row := func(field string) string {
		i := strings.Index(b, ">"+field+"<")
		if i < 0 {
			t.Fatalf("no row %s", field)
		}
		return b[strings.LastIndex(b[:i], "<tr"):][:strings.Index(b[strings.LastIndex(b[:i], "<tr"):], "</tr>")]
	}
	for _, f := range []string{"Type", "Method", "URL", "Command"} {
		if !strings.Contains(row(f), "bg-muted") {
			t.Errorf("%s not marked changed: %s", f, row(f))
		}
	}
	if r := row("Command"); !strings.Contains(r, ">true<") || !strings.Contains(r, "(empty)") {
		t.Errorf("Command row: %s", r)
	}
	if r := row("Expected status"); !strings.Contains(r, ">2xx<") {
		t.Errorf("Expected status row: %s", r)
	}

	if _, err := e.svc.ProposeCreate(t.Context(), a, jobIn("plain")); err != nil {
		t.Fatal(err)
	}
	b = e.do("GET", "/changes/2", nil, c).Body.String()
	for _, f := range []string{"Method", "URL", "Headers", "Body", "Expected status"} {
		if strings.Contains(b, ">"+f+"<") {
			t.Errorf("shell create shows %s", f)
		}
	}
	for _, f := range []string{">Command<", ">Workdir<", ">Type<"} {
		if !strings.Contains(b, f) {
			t.Errorf("shell create lacks %s", f)
		}
	}
}
