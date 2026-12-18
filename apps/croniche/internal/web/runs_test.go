package web

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/KuaqSon/croniche/apps/croniche/internal/runner"
	"github.com/KuaqSon/croniche/apps/croniche/internal/service"
)

// printRunner writes a fixed log and exits 0.
type printRunner string

func (p printRunner) Run(_ context.Context, _ runner.Request, out io.Writer) (runner.Result, error) {
	io.WriteString(out, string(p))
	return runner.Result{}, nil
}

// runOnce runs a fresh job once with the given output and waits for it to finish.
func runOnce(t *testing.T, out string) (*env, func(*http.Request), service.Run) {
	t.Helper()
	e := newEnvRunner(t, printRunner(out))
	c := withCookie(e.login())
	j := e.newJob("ran")
	id, err := e.svc.RunNow(t.Context(), user1, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	e.svc.Shutdown()
	r, err := e.svc.GetRun(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return e, c, r
}

func TestJobDetail(t *testing.T) {
	e := newEnvRunner(t, fakeRunner{})
	c := withCookie(e.login())
	v, err := e.svc.CreateVariable(t.Context(), user1, service.VariableInput{Name: "API_URL", Kind: "plain", Value: ptr("https://x")})
	if err != nil {
		t.Fatal(err)
	}
	j, err := e.svc.CreateJob(t.Context(), user1, service.JobInput{Name: "backup", Schedule: "0 12 * * *", Timezone: "Asia/Tokyo",
		Command: "echo backup-cmd", Workdir: "/srv/data", Env: map[string]string{"TOKEN_NAME": "hunter2"}, TimeoutSec: 90,
		Enabled: true, VariableIDs: []int64{v.ID}, RetryBackoffSec: 60})
	if err != nil {
		t.Fatal(err)
	}
	body := e.do("GET", "/jobs/1", nil, c).Body.String()
	for _, want := range []string{"backup", "Enabled", "0 12 * * *", "Asia/Tokyo", "echo backup-cmd", "/srv/data", "90", "TOKEN_NAME", "API_URL",
		"2026-01-03 12:00 JST", "2026-01-07 12:00 JST", "Run now", `action="/jobs/1/run"`, `href="/jobs/1/edit"`} {
		if !strings.Contains(body, want) {
			t.Errorf("job page lacks %q", want)
		}
	}
	if strings.Contains(body, "hunter2") {
		t.Error("job page shows an env value")
	}
	for i := range 51 {
		if _, err := e.svc.RunNow(t.Context(), user1, j.ID); err != nil {
			t.Fatal(i, err)
		}
		for r, _ := e.svc.GetRun(t.Context(), int64(i+1)); r.Status == "running"; r, _ = e.svc.GetRun(t.Context(), int64(i+1)) {
			time.Sleep(time.Millisecond)
		}
		e.clk.Add(time.Minute)
	}
	body = e.do("GET", "/jobs/1", nil, c).Body.String()
	if n := strings.Count(body, `href="/runs/`); n != 50 || !strings.Contains(body, "?page=2") {
		t.Fatalf("page 1: %d run links", n)
	}
	if body = e.do("GET", "/jobs/1?page=2", nil, c).Body.String(); strings.Count(body, `href="/runs/`) != 1 {
		t.Fatal("page 2 should have one run")
	}
	for _, p := range []string{"/jobs/99", "/jobs/x"} {
		if w := e.do("GET", p, nil, c); w.Code != 404 {
			t.Errorf("GET %s = %d", p, w.Code)
		}
	}
}

func TestRunDetail(t *testing.T) {
	e, c, r := runOnce(t, "hello\n")
	body := e.do("GET", fmt.Sprintf("/runs/%d", r.ID), nil, c).Body.String()
	for _, want := range []string{"hello", "success", "Exit code", "manual", `href="/jobs/1"`, "ran"} {
		if !strings.Contains(body, want) {
			t.Errorf("run page lacks %q", want)
		}
	}

	e.clk.Add(3 * 24 * time.Hour)
	if err := e.svc.RecordMissed(t.Context()); err != nil {
		t.Fatal(err)
	}
	body = e.do("GET", "/runs/2", nil, c).Body.String()
	if !strings.Contains(body, "missed") || !strings.Contains(body, "Missed runs") || !strings.Contains(body, ">3<") {
		t.Errorf("missed run page: %s", body)
	}
	for _, p := range []string{"/runs/99", "/runs/x", "/runs/99/log"} {
		if w := e.do("GET", p, nil, c); w.Code != 404 {
			t.Errorf("GET %s = %d", p, w.Code)
		}
	}
}

func TestRunDetailShowsPendingCount(t *testing.T) {
	e, c, r := runOnce(t, "hello\n")
	if _, err := e.svc.ProposeCreate(t.Context(), e.agent(), jobIn("proposed")); err != nil {
		t.Fatal(err)
	}
	body := e.do("GET", fmt.Sprintf("/runs/%d", r.ID), nil, c).Body.String()
	if !strings.Contains(body, "primary-foreground\">1</span>") {
		t.Errorf("run page lacks the Approvals count badge:\n%s", body)
	}
}

func TestRunLogTail(t *testing.T) {
	const size = 300 << 10
	line := strings.Repeat("x", 99) + "\n"
	out := "FIRSTLINE\n" + strings.Repeat(line, size/len(line)) + "END\n"
	e, c, _ := runOnce(t, out)
	w := e.do("GET", "/runs/1", nil, c)
	body := w.Body.String()
	if !strings.Contains(body, "END") || strings.Contains(body, "FIRSTLINE") ||
		!strings.Contains(body, "Showing the last 256 KiB") || !strings.Contains(body, `href="/runs/1/log"`) {
		t.Fatalf("tail page wrong (len %d)", len(body))
	}
	w = e.do("GET", "/runs/1/log", nil, c)
	h := w.Header()
	if w.Code != 200 || h.Get("Content-Type") != "text/plain; charset=utf-8" ||
		h.Get("Content-Disposition") != `attachment; filename="run-1.log"` || w.Body.String() != out {
		t.Fatalf("download: %d %v len %d want %d", w.Code, h, w.Body.Len(), len(out))
	}
}

func TestRunLogGone(t *testing.T) {
	e, c, r := runOnce(t, "hello\n")
	if err := os.RemoveAll(filepath.Join(e.st.Dir, "logs")); err != nil {
		t.Fatal(err)
	}
	w := e.do("GET", fmt.Sprintf("/runs/%d", r.ID), nil, c)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "Log is no longer available") {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if w = e.do("GET", fmt.Sprintf("/runs/%d/log", r.ID), nil, c); w.Code != 404 {
		t.Fatalf("download of a removed log: %d", w.Code)
	}
}

func TestRunningRunRefreshes(t *testing.T) {
	block := make(chan struct{})
	e := newEnvRunner(t, fakeRunner{block: block})
	c := withCookie(e.login())
	j := e.newJob("slow")
	id, err := e.svc.RunNow(t.Context(), user1, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	// app.js reloads, so a confirmed Stop can cancel it; a meta refresh cannot be cancelled
	const meta, attr = `http-equiv="refresh"`, `<body data-refresh="5">`
	body := e.do("GET", fmt.Sprintf("/runs/%d", id), nil, c).Body.String()
	if !strings.Contains(body, attr) || strings.Contains(body, meta) {
		t.Error("running run: want data-refresh on body and no meta refresh")
	}
	if body := e.do("GET", fmt.Sprintf("/jobs/%d", j.ID), nil, c).Body.String(); strings.Contains(body, "data-refresh") {
		t.Error("job page refreshes")
	}
	close(block)
	e.svc.Shutdown()
	if body := e.do("GET", fmt.Sprintf("/runs/%d", id), nil, c).Body.String(); strings.Contains(body, "data-refresh") || strings.Contains(body, meta) {
		t.Error("finished run still refreshes")
	}
}

func TestLogIsEscaped(t *testing.T) {
	e, c, r := runOnce(t, "<script>alert(1)</script>\n")
	body := e.do("GET", fmt.Sprintf("/runs/%d", r.ID), nil, c).Body.String()
	if strings.Contains(body, "<script>alert") || !strings.Contains(body, "&lt;script&gt;alert(1)&lt;/script&gt;") {
		t.Fatalf("log not escaped: %s", body)
	}
}

func ptr[T any](v T) *T { return &v }

func TestRunExitCodeZeroShown(t *testing.T) {
	e, c, r := runOnce(t, "")
	body := e.do("GET", fmt.Sprintf("/runs/%d", r.ID), nil, c).Body.String()
	if !strings.Contains(body, "Exit code</dt><dd>0</dd>") || !strings.Contains(body, "No output") {
		t.Fatalf("%s", body)
	}
}

// untilCancelled runs until its context ends, as a job the runner kills does.
type untilCancelled struct{}

func (untilCancelled) Run(ctx context.Context, _ runner.Request, _ io.Writer) (runner.Result, error) {
	<-ctx.Done()
	return runner.Result{}, ctx.Err()
}

func TestStopRunPage(t *testing.T) {
	e := newEnvRunner(t, untilCancelled{})
	c := withCookie(e.login())
	j := e.newJob("slow")
	id, err := e.svc.RunNow(t.Context(), user1, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	stop := fmt.Sprintf(`action="/runs/%d/stop"`, id)
	for _, p := range []string{fmt.Sprintf("/runs/%d", id), fmt.Sprintf("/jobs/%d", j.ID)} {
		if body := e.do("GET", p, nil, c).Body.String(); !strings.Contains(body, stop) || !strings.Contains(body, "data-confirm=\"Stop run") {
			t.Errorf("%s lacks the Stop button", p)
		}
	}
	if w := e.do("GET", fmt.Sprintf("/runs/%d/stop", id), nil, c); w.Code != 405 {
		t.Errorf("GET stop = %d", w.Code)
	}
	w := e.do("POST", fmt.Sprintf("/runs/%d/stop", id), nil, c)
	if w.Code != 303 || location(w) != fmt.Sprintf("/runs/%d", id) {
		t.Fatalf("POST stop = %d %q", w.Code, location(w))
	}
	if r, _ := e.svc.GetRun(t.Context(), id); r.Status != "interrupted" || r.Reason != "stopped by user" {
		t.Fatalf("run = %+v", r)
	}
	for _, p := range []string{fmt.Sprintf("/runs/%d", id), fmt.Sprintf("/jobs/%d", j.ID)} {
		if body := e.do("GET", p, nil, c).Body.String(); strings.Contains(body, stop) {
			t.Errorf("%s shows Stop for a finished run", p)
		}
	}
	if w := e.do("POST", fmt.Sprintf("/runs/%d/stop", id), nil, c); w.Code != 303 || location(w) != fmt.Sprintf("/runs/%d", id) {
		t.Errorf("stop finished run = %d %q", w.Code, location(w))
	}
	if w := e.do("POST", "/runs/99/stop", nil, c); w.Code != 404 {
		t.Errorf("stop missing run = %d", w.Code)
	}
}
