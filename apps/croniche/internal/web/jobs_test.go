package web

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/KuaqSon/croniche/apps/croniche/internal/runner"
	"github.com/KuaqSon/croniche/apps/croniche/internal/service"
)

var user1 = service.Actor{Type: "user", ID: 1}

type fakeRunner struct{ block chan struct{} }

func (f fakeRunner) Run(ctx context.Context, _ runner.Request, out io.Writer) (runner.Result, error) {
	if f.block != nil {
		select {
		case <-f.block:
		case <-ctx.Done():
		}
	}
	io.WriteString(out, "hi\n")
	return runner.Result{}, nil
}

func jobForm(name string) url.Values {
	return url.Values{"name": {name}, "schedule": {"*/5 * * * *"}, "timezone": {"UTC"}, "command": {"echo hi"},
		"timeout_sec": {"60"}, "enabled": {"1"}}
}

func (e *env) newJob(name string) service.Job {
	e.t.Helper()
	j, err := e.svc.CreateJob(e.t.Context(), user1, service.JobInput{Name: name, Schedule: "0 12 * * *", Timezone: "UTC",
		Command: "true", TimeoutSec: 60, Enabled: true, RetryBackoffSec: 60})
	if err != nil {
		e.t.Fatal(err)
	}
	return j
}

func TestJobCreateEditDelete(t *testing.T) {
	e := newEnv(t)
	c := withCookie(e.login())
	w := e.do("POST", "/jobs", jobForm("backup"), c)
	if w.Code != 303 || location(w) != "/jobs/1" {
		t.Fatalf("create: %d %q %s", w.Code, location(w), w.Body)
	}
	if a, _ := e.svc.ListAudit(t.Context(), service.AuditFilter{Target: "job:1"}, 0, 0); len(a) != 1 || a[0].Action != "job.create" || a[0].ActorType != "user" || a[0].ActorID != 1 {
		t.Fatalf("audit: %+v", a)
	}
	if w = e.do("GET", "/jobs/1/edit", nil, c); w.Code != 200 || !strings.Contains(w.Body.String(), `value="backup"`) {
		t.Fatalf("edit page: %d %s", w.Code, w.Body)
	}
	if w = e.do("POST", "/jobs/1", jobForm("backup2"), c); w.Code != 303 || location(w) != "/jobs/1" {
		t.Fatalf("update: %d %q", w.Code, location(w))
	}
	if j, _ := e.svc.GetJob(t.Context(), 1); j.Name != "backup2" {
		t.Fatalf("name %q", j.Name)
	}
	if w = e.do("POST", "/jobs/1/delete", nil, c); w.Code != 303 || location(w) != "/" {
		t.Fatalf("delete: %d %q", w.Code, location(w))
	}
	if _, err := e.svc.GetJob(t.Context(), 1); !errors.Is(err, service.ErrNotFound) {
		t.Fatalf("GetJob after delete: %v", err)
	}
	for _, p := range []string{"/jobs/1/edit", "/jobs/x/edit"} {
		if w = e.do("GET", p, nil, c); w.Code != 404 {
			t.Errorf("GET %s = %d", p, w.Code)
		}
	}
	if w = e.do("POST", "/jobs/1", jobForm("x"), c); w.Code != 404 {
		t.Errorf("update missing = %d", w.Code)
	}
}

func TestJobFormValidation(t *testing.T) {
	e := newEnv(t)
	c := withCookie(e.login())
	e.newJob("taken")
	cases := []struct {
		name string
		mod  func(url.Values)
		want string
	}{
		{"schedule", func(v url.Values) { v.Set("schedule", "bad") }, "is not a supported cron schedule"},
		{"env", func(v url.Values) { v.Set("env", "NOEQUALS") }, "line 1: expected KEY=VALUE"},
		{"name", func(v url.Values) { v.Set("name", "taken") }, "already exists"},
		{"timeout", func(v url.Values) { v.Set("timeout_sec", "abc") }, "must be a whole number"},
		{"empty env name", func(v url.Values) { v.Set("env", "=x") }, "invalid variable name"},
	}
	for _, tc := range cases {
		v := jobForm("fresh")
		v.Set("command", "echo <kept>")
		tc.mod(v)
		w := e.do("POST", "/jobs", v, c)
		body := w.Body.String()
		if w.Code != 422 || !strings.Contains(body, tc.want) || !strings.Contains(body, "echo &lt;kept&gt;") {
			t.Errorf("%s: %d, want %q and kept command in %s", tc.name, w.Code, tc.want, body)
		}
	}
	if jobs, _ := e.svc.ListJobs(t.Context(), service.JobFilter{}, 0, 0); len(jobs) != 1 {
		t.Errorf("%d jobs", len(jobs))
	}
}

func TestParseEnv(t *testing.T) {
	got, err := parseEnv("A=1\r\nB=x=y\r\n\r\n")
	if err != nil || !reflect.DeepEqual(got, map[string]string{"A": "1", "B": "x=y"}) {
		t.Fatalf("%v %v", got, err)
	}
	_, err = parseEnv("A=1\nbad")
	if ve, ok := err.(*service.ValidationError); !ok || ve.Field != "env" || ve.Message != "line 2: expected KEY=VALUE" {
		t.Fatalf("%#v", err)
	}
	if got, err := parseEnv(""); err != nil || len(got) != 0 {
		t.Fatalf("%v %v", got, err)
	}
	if s := formatEnv(map[string]string{"B": "2", "A": "1"}); s != "A=1\nB=2" {
		t.Fatalf("%q", s)
	}
}

func TestJobListShowsStateAndPages(t *testing.T) {
	e := newEnvRunner(t, fakeRunner{})
	c := withCookie(e.login())
	if w := e.do("GET", "/", nil, c); !strings.Contains(w.Body.String(), "No jobs yet") || !strings.Contains(w.Body.String(), `href="/jobs/new"`) {
		t.Fatalf("empty: %s", w.Body)
	}
	for i := range 51 {
		e.newJob(fmt.Sprintf("job%02d", i))
	}
	w := e.do("GET", "/", nil, c)
	if n := strings.Count(w.Body.String(), `name="id"`); n != 100 || !strings.Contains(w.Body.String(), `?page=2`) {
		t.Fatalf("page 1: %d rows", n)
	}
	w = e.do("GET", "/?page=2", nil, c)
	if n := strings.Count(w.Body.String(), `name="id"`); n != 2 || !strings.Contains(w.Body.String(), "job50") || !strings.Contains(w.Body.String(), `?page=1`) {
		t.Fatalf("page 2: %d rows", n)
	}

	// state: a finished run, a disabled job, and a next run in the job's zone
	e = newEnvRunner(t, fakeRunner{})
	c = withCookie(e.login())
	j := e.newJob("ran")
	_, err := e.svc.CreateJob(t.Context(), user1, service.JobInput{Name: "tokyo", Schedule: "0 12 * * *", Timezone: "Asia/Tokyo",
		Command: "true", TimeoutSec: 60, Enabled: true, RetryBackoffSec: 60})
	if err != nil {
		t.Fatal(err)
	}
	off := e.newJob("off")
	if err := e.svc.SetEnabled(t.Context(), user1, []int64{off.ID}, false); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.RunNow(t.Context(), user1, j.ID); err != nil {
		t.Fatal(err)
	}
	e.svc.Shutdown() // waits for the run to finish
	body := e.do("GET", "/", nil, c).Body.String()
	for _, want := range []string{"success", "Disabled", "2026-01-03 12:00 JST", "2026-01-02 12:00 UTC"} {
		if !strings.Contains(body, want) {
			t.Errorf("list lacks %q", want)
		}
	}
}

func TestJobToggleBulkRun(t *testing.T) {
	e := newEnvRunner(t, fakeRunner{})
	c := withCookie(e.login())
	a, b := e.newJob("a"), e.newJob("b")
	enabled := func(id int64) bool { j, _ := e.svc.GetJob(t.Context(), id); return j.Enabled }

	if w := e.do("POST", fmt.Sprintf("/jobs/%d/disable", a.ID), nil, c); w.Code != 303 || location(w) != "/" || enabled(a.ID) {
		t.Fatalf("disable: %d %q", w.Code, location(w))
	}
	if w := e.do("POST", fmt.Sprintf("/jobs/%d/enable", a.ID), nil, c); w.Code != 303 || !enabled(a.ID) {
		t.Fatalf("enable: %d", w.Code)
	}
	if w := e.do("POST", "/jobs/99/enable", nil, c); w.Code != 404 {
		t.Fatalf("enable missing: %d", w.Code)
	}
	if w := e.do("POST", "/jobs/bulk", url.Values{"action": {"disable"}, "id": {"1", "2"}}, c); w.Code != 303 || enabled(a.ID) || enabled(b.ID) {
		t.Fatalf("bulk disable: %d", w.Code)
	}
	if w := e.do("POST", "/jobs/bulk", url.Values{"action": {"enable"}, "id": {"1", "77"}}, c); w.Code != 404 || enabled(a.ID) {
		t.Fatalf("bulk unknown id: %d", w.Code)
	}
	if w := e.do("POST", "/jobs/bulk", url.Values{"action": {"explode"}, "id": {"1"}}, c); w.Code != 400 {
		t.Fatalf("bulk bad action: %d", w.Code)
	}
	if w := e.do("POST", "/jobs/bulk", url.Values{"action": {"enable"}, "id": {"x"}}, c); w.Code != 404 {
		t.Fatalf("bulk bad id: %d", w.Code)
	}
	w := e.do("POST", fmt.Sprintf("/jobs/%d/run", a.ID), nil, c)
	if w.Code != 303 || location(w) != "/runs/1" {
		t.Fatalf("run: %d %q", w.Code, location(w))
	}
	if w := e.do("POST", "/jobs/99/run", nil, c); w.Code != 404 {
		t.Fatalf("run missing: %d", w.Code)
	}
}

func TestRunNowWhileRunning(t *testing.T) {
	block := make(chan struct{})
	e := newEnvRunner(t, fakeRunner{block: block})
	c := withCookie(e.login())
	j := e.newJob("slow")
	p := fmt.Sprintf("/jobs/%d/run", j.ID)
	if w := e.do("POST", p, nil, c); w.Code != 303 {
		t.Fatalf("first run: %d", w.Code)
	}
	w := e.do("POST", p+"?page=2", nil, c)
	close(block)
	e.svc.Shutdown()
	if w.Code != 303 || location(w) != "/?error=running&page=2" {
		t.Fatalf("second run: %d %q", w.Code, location(w))
	}
	w = e.do("GET", location(w), nil, c)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "already running") {
		t.Fatalf("banner: %d %s", w.Code, w.Body)
	}
	if w = e.do("GET", "/?error=shutting-down", nil, c); !strings.Contains(w.Body.String(), "shutting down") {
		t.Fatalf("shutdown banner: %s", w.Body)
	}
}

func TestListPagePastEnd(t *testing.T) {
	e := newEnv(t)
	c := withCookie(e.login())
	e.newJob("a")
	for _, p := range []string{"/?page=5", "/?page=1000000"} {
		w := e.do("GET", p, nil, c)
		if w.Code != 200 || !strings.Contains(w.Body.String(), "No jobs on this page") || strings.Contains(w.Body.String(), "No jobs yet") {
			t.Errorf("%s: %d %s", p, w.Code, w.Body)
		}
	}
}

func TestSchedulePreview(t *testing.T) {
	e := newEnv(t)
	c := withCookie(e.login())
	w := e.do("GET", "/schedule/preview?schedule="+url.QueryEscape("*/5 * * * *")+"&timezone=UTC", nil, c)
	if w.Code != 200 || strings.Count(w.Body.String(), "<time ") != 5 || strings.Contains(w.Body.String(), "<html") {
		t.Fatalf("good: %d %s", w.Code, w.Body)
	}
	for _, q := range []string{"schedule=bad&timezone=UTC", "schedule=*%2F5+*+*+*+*&timezone=Nowhere%2FX"} {
		w = e.do("GET", "/schedule/preview?"+q, nil, c)
		if w.Code != 200 || strings.Contains(w.Body.String(), "<time ") || !strings.Contains(w.Body.String(), "text-destructive") {
			t.Errorf("%s: %d %s", q, w.Code, w.Body)
		}
	}
	w = e.do("GET", "/schedule/preview?schedule=%40hourly&timezone=UTC", nil)
	if w.Code != 303 || location(w) != "/login" {
		t.Fatalf("no session: %d %q", w.Code, location(w))
	}
}

func TestJobRoutesNeedPOST(t *testing.T) {
	e := newEnvRunner(t, fakeRunner{})
	c := withCookie(e.login())
	j := e.newJob("a")
	for _, p := range []string{"/jobs/1/delete", "/jobs/1/run", "/jobs/1/enable", "/jobs/1/disable", "/jobs/bulk"} {
		if w := e.do("GET", p, nil, c); w.Code != 405 && w.Code != 404 {
			t.Errorf("GET %s = %d", p, w.Code)
		}
	}
	if got, err := e.svc.GetJob(t.Context(), j.ID); err != nil || !got.Enabled {
		t.Fatalf("job changed: %+v %v", got, err)
	}
	if r, _ := e.svc.ListRuns(t.Context(), j.ID, 0, 0); len(r) != 0 {
		t.Fatalf("GET started a run")
	}
}

func TestToggleReturnsToJobPage(t *testing.T) {
	e := newEnv(t)
	c := withCookie(e.login())
	e.newJob("a")
	e.newJob("b")
	for _, tc := range []struct{ ret, want string }{
		{"/jobs/1", "/jobs/1"},
		{"/jobs/2", "/"},
		{"https://evil.example/", "/"},
		{"//evil.example/", "/"},
		{"", "/"},
	} {
		w := e.do("POST", "/jobs/1/disable", url.Values{"return": {tc.ret}}, c)
		if w.Code != 303 || location(w) != tc.want {
			t.Fatalf("return %q: %d %q, want %q", tc.ret, w.Code, location(w), tc.want)
		}
	}
	if body := e.do("GET", "/jobs/1", nil, c).Body.String(); !strings.Contains(body, `name="return" value="/jobs/1"`) {
		t.Fatalf("job page lacks the return field")
	}
}

func TestJobFormRetryFields(t *testing.T) {
	e := newEnvRunner(t, printRunner("x\n"))
	c := withCookie(e.login())
	body := e.do("GET", "/jobs/new", nil, c).Body.String()
	for _, want := range []string{"Retries", "Retry delay (s)", `name="retry_max" value="0"`, `name="retry_backoff_sec" value="60"`} {
		if !strings.Contains(body, want) {
			t.Errorf("new form lacks %q", want)
		}
	}
	v := jobForm("backup")
	v.Set("retry_max", "2")
	v.Set("retry_backoff_sec", "30")
	if w := e.do("POST", "/jobs", v, c); w.Code != 303 {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	j, _ := e.svc.GetJob(t.Context(), 1)
	if j.RetryMax != 2 || j.RetryBackoffSec != 30 {
		t.Fatalf("job = %+v", j)
	}
	body = e.do("GET", "/jobs/1/edit", nil, c).Body.String()
	if !strings.Contains(body, `name="retry_max" value="2"`) || !strings.Contains(body, `name="retry_backoff_sec" value="30"`) {
		t.Errorf("edit form: %s", body)
	}
	if body = e.do("GET", "/jobs/1", nil, c).Body.String(); !strings.Contains(body, "Retries") || !strings.Contains(body, "2, first after 30 s") {
		t.Errorf("job page lacks the retry setting")
	}
	for field, bad := range map[string]string{"retry_max": "11", "retry_backoff_sec": "0"} {
		v := jobForm("other")
		v.Set(field, bad)
		w := e.do("POST", "/jobs", v, c)
		if w.Code != 422 || !strings.Contains(w.Body.String(), `aria-describedby="`+field+`-error"`) {
			t.Errorf("%s=%s: %d", field, bad, w.Code)
		}
	}
	v = jobForm("noretry")
	v.Set("retry_max", "x")
	if w := e.do("POST", "/jobs", v, c); w.Code != 422 || !strings.Contains(w.Body.String(), "Retries must be a whole number") {
		t.Errorf("non-number: %d", w.Code)
	}

	id, err := e.svc.RunNow(t.Context(), user1, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	e.svc.Shutdown()
	if _, err := e.st.DB.Exec(`UPDATE runs SET attempt=2 WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	if body := e.do("GET", fmt.Sprintf("/runs/%d", id), nil, c).Body.String(); !strings.Contains(body, "Attempt 2 of 3") || !strings.Contains(body, "current retry setting") {
		t.Errorf("run page lacks the attempt")
	}
}

func TestJobsPageFilters(t *testing.T) {
	e := newEnv(t)
	c := withCookie(e.login())
	mk := func(name string, tags ...string) {
		f := jobForm(name)
		f.Set("tags", strings.Join(tags, ", "))
		if w := e.do("POST", "/jobs", f, c); w.Code != 303 {
			t.Fatalf("create %s: %d %s", name, w.Code, w.Body)
		}
	}
	mk("alpha", "Prod", "backup")
	mk("beta", "production")
	mk("gamma")
	body := e.do("GET", "/", nil, c).Body.String()
	for _, want := range []string{`name="q"`, `href="/?tag=prod"`, `href="/?tag=backup"`, `href="/?tag=production"`} {
		if !strings.Contains(body, want) {
			t.Errorf("list lacks %s", want)
		}
	}
	body = e.do("GET", "/?tag=prod", nil, c).Body.String()
	if !strings.Contains(body, "alpha") || strings.Contains(body, "beta") || strings.Contains(body, "gamma") || !strings.Contains(body, "Clear") {
		t.Errorf("tag filter: %s", body)
	}
	// the tag ignores case like the tags themselves; one that is not a tag name is ignored
	body = e.do("GET", "/?tag=PROD", nil, c).Body.String()
	if !strings.Contains(body, "alpha") || strings.Contains(body, "beta") {
		t.Errorf("upper-case tag filter: %s", body)
	}
	body = e.do("GET", "/?tag=prod+backup", nil, c).Body.String()
	if !strings.Contains(body, "alpha") || !strings.Contains(body, "beta") || !strings.Contains(body, "gamma") || strings.Contains(body, "Clear") {
		t.Errorf("invalid tag filter: %s", body)
	}
	body = e.do("GET", "/?q=GAMM", nil, c).Body.String()
	if !strings.Contains(body, "gamma") || strings.Contains(body, "alpha") {
		t.Errorf("search: %s", body)
	}
	body = e.do("GET", "/?q=zzz&tag=prod", nil, c).Body.String()
	if !strings.Contains(body, "No jobs match") || strings.Contains(body, "No jobs yet") || !strings.Contains(body, `value="zzz"`) {
		t.Errorf("empty filter: %s", body)
	}
	// the edit form shows the tags; a failed save keeps what was typed
	if body = e.do("GET", "/jobs/1/edit", nil, c).Body.String(); !strings.Contains(body, `value="backup prod"`) {
		t.Errorf("edit tags: %s", body)
	}
	f := jobForm("bad")
	f.Set("tags", "Ok  bad!tag")
	w := e.do("POST", "/jobs", f, c)
	if w.Code != 422 || !strings.Contains(w.Body.String(), `value="Ok  bad!tag"`) || !strings.Contains(w.Body.String(), "Tags") {
		t.Errorf("bad tags: %d %s", w.Code, w.Body)
	}
}

func TestJobsPagerKeepsFilter(t *testing.T) {
	e := newEnv(t)
	c := withCookie(e.login())
	for i := range pageSize + 1 {
		f := jobForm(fmt.Sprintf("j%03d", i))
		f.Set("tags", "x")
		e.do("POST", "/jobs", f, c)
	}
	body := e.do("GET", "/?tag=x&q=j", nil, c).Body.String()
	if !strings.Contains(body, `href="?q=j&amp;tag=x&amp;page=2"`) {
		t.Errorf("pager: %s", body)
	}
}

func TestJobCardsLinkAndBulk(t *testing.T) {
	e := newEnvRunner(t, fakeRunner{})
	c := withCookie(e.login())
	a, b := e.newJob("a"), e.newJob("b")
	body := e.do("GET", "/", nil, c).Body.String()
	cards := body[strings.Index(body, `<ul class="grid gap-3 md:hidden">`):]
	if !strings.Contains(cards, fmt.Sprintf(`<a href="/jobs/%d" class="`, a.ID)) {
		t.Fatal("card has no link to the job")
	}
	// The table and the cards each carry one checkbox per job; a browser submits both,
	// and the server must treat the repeated id as one.
	if n := strings.Count(body, fmt.Sprintf(`name="id" value="%d"`, a.ID)); n != 2 {
		t.Fatalf("checkboxes for job %d: %d", a.ID, n)
	}
	id := fmt.Sprint(a.ID)
	if w := e.do("POST", "/jobs/bulk", url.Values{"action": {"disable"}, "id": {id, id}}, c); w.Code != 303 {
		t.Fatalf("bulk: %d", w.Code)
	}
	ja, _ := e.svc.GetJob(t.Context(), a.ID)
	jb, _ := e.svc.GetJob(t.Context(), b.ID)
	if ja.Enabled || !jb.Enabled {
		t.Fatalf("enabled a=%v b=%v", ja.Enabled, jb.Enabled)
	}
}

func TestJobDuplicate(t *testing.T) {
	e := newEnv(t)
	c := withCookie(e.login())
	val := "v"
	v, err := e.svc.CreateVariable(t.Context(), user1, service.VariableInput{Name: "REGION", Kind: "plain", Value: &val})
	if err != nil {
		t.Fatal(err)
	}
	j, err := e.svc.CreateJob(t.Context(), user1, service.JobInput{Name: "backup", Schedule: "0 12 * * *", Timezone: "UTC",
		Command: "pg_dump all", TimeoutSec: 60, Enabled: true, RetryMax: 2, RetryBackoffSec: 60,
		Tags: []string{"db"}, VariableIDs: []int64{v.ID}})
	if err != nil {
		t.Fatal(err)
	}
	if body := e.do("GET", fmt.Sprintf("/jobs/%d", j.ID), nil, c).Body.String(); !strings.Contains(body, fmt.Sprintf(`href="/jobs/new?from=%d"`, j.ID)) {
		t.Errorf("job page lacks the Duplicate link")
	}
	w := e.do("GET", fmt.Sprintf("/jobs/new?from=%d", j.ID), nil, c)
	body := w.Body.String()
	if w.Code != 200 {
		t.Fatalf("duplicate form: %d", w.Code)
	}
	for _, want := range []string{`value="backup (copy)"`, "pg_dump all", `value="db"`, `name="retry_max" value="2"`,
		`action="/jobs"`, fmt.Sprintf(`value="%d" type="checkbox" checked`, v.ID)} {
		if !strings.Contains(body, want) {
			t.Errorf("duplicate form lacks %q", want)
		}
	}
	if strings.Contains(body, `name="enabled" value="1" type="checkbox" checked`) {
		t.Errorf("the copy must start disabled")
	}
	for _, p := range []string{"abc", "999999"} {
		if w := e.do("GET", "/jobs/new?from="+p, nil, c); w.Code != 404 {
			t.Errorf("from=%s: %d", p, w.Code)
		}
	}
}

func TestParseHeaders(t *testing.T) {
	got, err := parseHeaders("A: 1\nB:2\r\n\n")
	if err != nil || !reflect.DeepEqual(got, map[string]string{"A": "1", "B": "2"}) {
		t.Fatalf("%v %v", got, err)
	}
	_, err = parseHeaders("A: 1\nbad")
	if ve, ok := err.(*service.ValidationError); !ok || ve.Field != "headers" || !strings.Contains(ve.Message, "line 2") {
		t.Fatalf("%#v", err)
	}
	if _, err = parseHeaders("A: 1\na: 2"); err == nil {
		t.Fatal("duplicate header accepted")
	}
	if s := formatHeaders(map[string]string{"B": "2", "A": "1"}); s != "A: 1\nB: 2" {
		t.Fatalf("%q", s)
	}
}

func httpForm(name string) url.Values {
	v := jobForm(name)
	v.Set("kind", "http")
	v.Set("method", "POST")
	v.Set("url", "https://example.com/hook?a=1&b=2")
	v.Set("headers", "Authorization: Bearer ${TOK}")
	v.Set("body", `{"ping":true}`)
	v.Set("expect_status", "")
	return v
}

func TestHTTPJobFormBodyCRLF(t *testing.T) {
	e := newEnv(t)
	c := withCookie(e.login())
	f := httpForm("crlf")
	f.Set("body", "a\r\nb")
	if w := e.do("POST", "/jobs", f, c); w.Code != 303 {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	if j, err := e.svc.GetJob(t.Context(), 1); err != nil || j.HTTP.Body != "a\nb" {
		t.Fatalf("body %+v %v", j.HTTP, err)
	}
}

func TestHTTPJobForm(t *testing.T) {
	e := newEnv(t)
	c := withCookie(e.login())
	w := e.do("POST", "/jobs", httpForm("hook"), c) // the form's command "echo hi" is ignored
	if w.Code != 303 {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	j, err := e.svc.GetJob(t.Context(), 1)
	want := &runner.HTTPSpec{Method: "POST", URL: "https://example.com/hook?a=1&b=2",
		Headers: map[string]string{"Authorization": "Bearer ${TOK}"}, Body: `{"ping":true}`}
	if err != nil || j.Kind != service.KindHTTP || j.Command != "" || !reflect.DeepEqual(j.HTTP, want) {
		t.Fatalf("job %+v %+v %v", j, j.HTTP, err)
	}

	bad := httpForm("bad")
	bad.Set("expect_status", "abc")
	if w := e.do("POST", "/jobs", bad, c); w.Code != 422 || !strings.Contains(w.Body.String(), `id="expect_status-error"`) ||
		!strings.Contains(w.Body.String(), "Expected status must be a whole number") {
		t.Errorf("expect_status=abc: %d %s", w.Code, w.Body)
	}

	edit := e.do("GET", "/jobs/1/edit", nil, c).Body.String()
	for _, s := range []string{`value="http" type="radio" checked`, `<option selected>POST</option>`,
		`value="https://example.com/hook?a=1&amp;b=2"`, "Authorization: Bearer ${TOK}", "{&#34;ping&#34;:true}", `data-kind="http"`} {
		if !strings.Contains(edit, s) {
			t.Errorf("edit form lacks %q", s)
		}
	}

	page := e.do("GET", "/jobs/1", nil, c).Body.String()
	for _, s := range []string{">Method<", ">POST<", ">URL<", "https://example.com/hook?a=1&amp;b=2", "Authorization: Bearer ${TOK}",
		">Body<", "{&#34;ping&#34;:true}", ">Expected status<", ">2xx<"} {
		if !strings.Contains(page, s) {
			t.Errorf("job page lacks %q", s)
		}
	}
	if strings.Contains(page, ">Command<") {
		t.Error("job page shows Command for an http job")
	}

	dup := e.do("GET", "/jobs/new?from=1", nil, c).Body.String()
	for _, s := range []string{`value="http" type="radio" checked`, `<option selected>POST</option>`, "Authorization: Bearer ${TOK}", "{&#34;ping&#34;:true}"} {
		if !strings.Contains(dup, s) {
			t.Errorf("duplicate form lacks %q", s)
		}
	}

	// Saving the edit form keeps the job http with the same request.
	up := httpForm("hook")
	up.Set("expect_status", "204")
	if w := e.do("POST", "/jobs/1", up, c); w.Code != 303 {
		t.Fatalf("update: %d %s", w.Code, w.Body)
	}
	want.ExpectStatus = 204
	if j, _ = e.svc.GetJob(t.Context(), 1); j.Kind != service.KindHTTP || !reflect.DeepEqual(j.HTTP, want) {
		t.Fatalf("after edit %+v %+v", j, j.HTTP)
	}
	if !strings.Contains(e.do("GET", "/jobs/1", nil, c).Body.String(), ">204<") {
		t.Error("job page lacks expected status 204")
	}

	// A form without a kind field is a shell job.
	if w := e.do("POST", "/jobs/1", jobForm("hook"), c); w.Code != 303 {
		t.Fatalf("shell update: %d %s", w.Code, w.Body)
	}
	if j, _ = e.svc.GetJob(t.Context(), 1); j.Kind != service.KindShell || j.HTTP != nil || j.Command != "echo hi" {
		t.Fatalf("after shell edit %+v", j)
	}
}
