package service

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KuaqSon/croniche/apps/croniche/internal/runner"
)

type fakeSched struct {
	mu    sync.Mutex
	calls []string
	err   error
}

func (f *fakeSched) Sync(j Job) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, fmt.Sprintf("sync:%d:%s", j.ID, j.Schedule))
	return f.err
}

func (f *fakeSched) Remove(id int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, fmt.Sprintf("remove:%d", id))
}

func goodJob(name string) JobInput {
	return JobInput{Name: name, Schedule: "*/5 * * * *", Timezone: "UTC", Command: "echo hi", TimeoutSec: 60, Enabled: true, RetryBackoffSec: 60}
}

func mustJob(t *testing.T, s *Service, name string) Job {
	t.Helper()
	j, err := s.CreateJob(ctx, actor, goodJob(name))
	if err != nil {
		t.Fatal(err)
	}
	return j
}

func auditCount(t *testing.T, s *Service, action string) int {
	t.Helper()
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM audit_log WHERE action=?`, action).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// bigEnv returns n environment values of 64 KiB.
func bigEnv(n int) map[string]string {
	env := map[string]string{}
	for i := range n {
		env[fmt.Sprintf("E%d", i)] = strings.Repeat("a", 64*1024)
	}
	return env
}

func TestJobValidation(t *testing.T) {
	s := newTestService(t)
	mustJob(t, s, "taken")
	cases := []struct {
		name   string
		mod    func(*JobInput)
		field  string
		accept bool
	}{
		{"empty name", func(i *JobInput) { i.Name = "  " }, "name", false},
		{"duplicate name", func(i *JobInput) { i.Name = "taken" }, "name", false},
		{"bad schedule", func(i *JobInput) { i.Schedule = "nope" }, "schedule", false},
		{"bad timezone", func(i *JobInput) { i.Timezone = "Mars/Base" }, "timezone", false},
		{"empty command", func(i *JobInput) { i.Command = " \n" }, "command", false},
		{"huge command", func(i *JobInput) { i.Command = strings.Repeat("a", 100*1024+1) }, "command", false},
		{"max command", func(i *JobInput) { i.Command = strings.Repeat("a", 100*1024) }, "", true},
		{"relative workdir", func(i *JobInput) { i.Workdir = "tmp" }, "workdir", false},
		{"absolute workdir", func(i *JobInput) { i.Workdir = "/tmp" }, "", true},
		{"timeout 0", func(i *JobInput) { i.TimeoutSec = 0 }, "timeout_sec", false},
		{"timeout max+1", func(i *JobInput) { i.TimeoutSec = 604801 }, "timeout_sec", false},
		{"timeout max", func(i *JobInput) { i.TimeoutSec = 604800 }, "", true},
		{"env name", func(i *JobInput) { i.Env = map[string]string{"A-B": "x"} }, "env", false},
		{"nul command", func(i *JobInput) { i.Command = "a\x00b" }, "command", false},
		{"nul env", func(i *JobInput) { i.Env = map[string]string{"A": "a\x00"} }, "env", false},
		{"env value too big", func(i *JobInput) { i.Env = map[string]string{"A": strings.Repeat("a", 64*1024+1)} }, "env", false},
		{"env value max", func(i *JobInput) { i.Env = map[string]string{"A": strings.Repeat("a", 64*1024)} }, "", true},
		{"env total too big", func(i *JobInput) { i.Env = bigEnv(33) }, "env", false},
		{"huge workdir", func(i *JobInput) { i.Workdir = "/" + strings.Repeat("a", maxJobBytes) }, "env", false},
		{"invalid utf-8 name", func(i *JobInput) { i.Name = "a\xff" }, "name", false},
		{"invalid utf-8 command", func(i *JobInput) { i.Command = "echo \xff" }, "command", false},
		{"invalid utf-8 workdir", func(i *JobInput) { i.Workdir = "/a\xff" }, "workdir", false},
		{"invalid utf-8 env", func(i *JobInput) { i.Env = map[string]string{"A": "a\xff"} }, "env", false},
		{"missing variable", func(i *JobInput) { i.VariableIDs = []int64{999} }, "variable_ids", false},
	}
	for i, c := range cases {
		in := goodJob(fmt.Sprintf("job%d", i))
		c.mod(&in)
		_, err := s.CreateJob(ctx, actor, in)
		var ve *ValidationError
		if c.accept {
			if err != nil {
				t.Errorf("%s: want accepted, got %v", c.name, err)
			}
		} else if !errors.As(err, &ve) || ve.Field != c.field {
			t.Errorf("%s: want ValidationError on %q, got %v", c.name, c.field, err)
		}
	}
	// rename onto an existing name
	j := mustJob(t, s, "other")
	in := goodJob("taken")
	var ve *ValidationError
	if _, err := s.UpdateJob(ctx, actor, j.ID, in); !errors.As(err, &ve) || ve.Field != "name" {
		t.Errorf("rename to duplicate: got %v", err)
	}
	// trimming, empty values non-nil, sorted variable ids
	v1, _ := s.CreateVariable(ctx, actor, VariableInput{Name: "A", Kind: "plain", Value: str("1")})
	v2, _ := s.CreateVariable(ctx, actor, VariableInput{Name: "B", Kind: "plain", Value: str("2")})
	in = goodJob("  trimmed ")
	in.Schedule = " @daily "
	in.VariableIDs = []int64{v2.ID, v1.ID, v2.ID}
	got, err := s.CreateJob(ctx, actor, in)
	if err != nil || got.Name != "trimmed" || got.Schedule != "@daily" || !reflect.DeepEqual(got.VariableIDs, []int64{v1.ID, v2.ID}) {
		t.Fatalf("trim/sort: %+v %v", got, err)
	}
	if j.Env == nil || j.VariableIDs == nil {
		t.Fatalf("empty Env/VariableIDs must be non-nil: %+v", j)
	}
}

func TestCommandNormalizesCRLF(t *testing.T) {
	s := newTestService(t)
	in := goodJob("crlf")
	in.Command = "echo a\r\necho b\r\n"
	j, err := s.CreateJob(ctx, actor, in)
	if err != nil || j.Command != "echo a\necho b\n" {
		t.Fatalf("%q %v", j.Command, err)
	}
	g, _ := s.GetJob(ctx, j.ID)
	if g.Command != "echo a\necho b\n" {
		t.Fatalf("stored %q", g.Command)
	}
}

func TestJobAudit(t *testing.T) {
	s := newTestService(t)
	a, b, c := mustJob(t, s, "a"), mustJob(t, s, "b"), mustJob(t, s, "c")
	in := goodJob("a2")
	if _, err := s.UpdateJob(ctx, actor, a.ID, in); err != nil {
		t.Fatal(err)
	}
	log := allAudit(t, s)
	if !strings.Contains(log, `job.update|job:1|{"command":"echo hi","enabled":true,"env":{},"http":null,"id":1,"kind":"shell","name":"a"`) ||
		!strings.Contains(log, `"name":"a2"`) {
		t.Fatalf("update audit lacks before/after:\n%s", log)
	}
	if err := s.DeleteJob(ctx, actor, c.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.SetEnabled(ctx, actor, []int64{a.ID, b.ID, b.ID}, false); err != nil {
		t.Fatal(err)
	}
	if err := s.SetEnabled(ctx, actor, []int64{a.ID, b.ID}, true); err != nil {
		t.Fatal(err)
	}
	for action, want := range map[string]int{"job.create": 3, "job.update": 1, "job.delete": 1, "job.disable": 2, "job.enable": 2} {
		if got := auditCount(t, s, action); got != want {
			t.Errorf("%s: want %d got %d", action, want, got)
		}
	}
	// a missing ID changes nothing
	before := auditCount(t, s, "job.disable")
	if err := s.SetEnabled(ctx, actor, []int64{a.ID, 999}, false); !errors.Is(err, ErrNotFound) {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
	if g, _ := s.GetJob(ctx, a.ID); !g.Enabled || auditCount(t, s, "job.disable") != before {
		t.Fatal("failed SetEnabled must change nothing")
	}
	// no-op: already in requested state
	if err := s.SetEnabled(ctx, actor, []int64{a.ID}, true); err != nil || auditCount(t, s, "job.enable") != 2 {
		t.Fatalf("no-op SetEnabled must not audit: %v", err)
	}
}

func TestUpdatedAtAlwaysAdvances(t *testing.T) {
	s := newTestService(t)
	j := mustJob(t, s, "a")
	prev := j.UpdatedAt
	for i := 0; i < 2; i++ {
		u, err := s.UpdateJob(ctx, actor, j.ID, goodJob("a"))
		if err != nil || !u.UpdatedAt.After(prev) {
			t.Fatalf("update %d: %v -> %v (%v)", i, prev, u.UpdatedAt, err)
		}
		prev = u.UpdatedAt
	}
	earlier := s.now().Add(-time.Hour)
	s.now = func() time.Time { return earlier }
	u, err := s.UpdateJob(ctx, actor, j.ID, goodJob("a"))
	if err != nil || !u.UpdatedAt.After(prev) {
		t.Fatalf("clock going back: %v -> %v (%v)", prev, u.UpdatedAt, err)
	}
	prev = u.UpdatedAt
	if err := s.SetEnabled(ctx, actor, []int64{j.ID}, false); err != nil {
		t.Fatal(err)
	}
	if g, _ := s.GetJob(ctx, j.ID); !g.UpdatedAt.After(prev) {
		t.Fatal("SetEnabled must advance UpdatedAt")
	}
}

func TestLastScheduledAtReset(t *testing.T) {
	s := newTestService(t)
	t0 := s.now()
	clock := t0
	s.now = func() time.Time { return clock }
	tick := func() time.Time { clock = clock.Add(time.Minute); return clock }

	j := mustJob(t, s, "a")
	if !j.LastScheduledAt.Equal(t0) {
		t.Fatalf("create: %v", j.LastScheduledAt)
	}
	in := goodJob("renamed")
	tick()
	if u, _ := s.UpdateJob(ctx, actor, j.ID, in); !u.LastScheduledAt.Equal(t0) {
		t.Fatalf("rename must not reset: %v", u.LastScheduledAt)
	}
	in.Schedule = "@hourly"
	now := tick()
	if u, _ := s.UpdateJob(ctx, actor, j.ID, in); !u.LastScheduledAt.Equal(now) {
		t.Fatalf("schedule change must reset: %v", u.LastScheduledAt)
	}
	in.Timezone = "Asia/Tokyo"
	now = tick()
	if u, _ := s.UpdateJob(ctx, actor, j.ID, in); !u.LastScheduledAt.Equal(now) {
		t.Fatalf("timezone change must reset: %v", u.LastScheduledAt)
	}
	in.Enabled = false
	tick()
	last := now
	if u, _ := s.UpdateJob(ctx, actor, j.ID, in); !u.LastScheduledAt.Equal(last) {
		t.Fatalf("disabling must not reset: %v", u.LastScheduledAt)
	}
	in.Enabled = true
	now = tick()
	if u, _ := s.UpdateJob(ctx, actor, j.ID, in); !u.LastScheduledAt.Equal(now) {
		t.Fatalf("re-enable via update must reset: %v", u.LastScheduledAt)
	}
	// SetEnabled: no-op keeps, real transition resets
	tick()
	if err := s.SetEnabled(ctx, actor, []int64{j.ID}, true); err != nil {
		t.Fatal(err)
	}
	if g, _ := s.GetJob(ctx, j.ID); !g.LastScheduledAt.Equal(now) {
		t.Fatalf("no-op SetEnabled must not reset: %v", g.LastScheduledAt)
	}
	s.SetEnabled(ctx, actor, []int64{j.ID}, false)
	now = tick()
	s.SetEnabled(ctx, actor, []int64{j.ID}, true)
	if g, _ := s.GetJob(ctx, j.ID); !g.LastScheduledAt.Equal(now) {
		t.Fatalf("re-enable must reset: %v", g.LastScheduledAt)
	}
}

func TestSchedulerNotified(t *testing.T) {
	s := newTestService(t)
	f := &fakeSched{}
	s.SetScheduler(f)
	take := func() []string { c := f.calls; f.calls = nil; return c }

	a := mustJob(t, s, "a")
	b := mustJob(t, s, "b")
	if got := take(); !reflect.DeepEqual(got, []string{"sync:1:*/5 * * * *", "sync:2:*/5 * * * *"}) {
		t.Fatalf("create: %v", got)
	}
	// failures notify nothing
	s.CreateJob(ctx, actor, goodJob("a"))
	s.UpdateJob(ctx, actor, a.ID, JobInput{})
	s.SetEnabled(ctx, actor, []int64{a.ID, 999}, false)
	s.DeleteJob(ctx, actor, 999)
	if got := take(); len(got) != 0 {
		t.Fatalf("failed ops notified: %v", got)
	}
	// notification happens after commit: the job is already readable by the scheduler
	if _, err := s.UpdateJob(ctx, actor, a.ID, goodJob("a")); err != nil {
		t.Fatal(err)
	}
	s.SetEnabled(ctx, actor, []int64{a.ID, b.ID, b.ID}, false)
	s.SetEnabled(ctx, actor, []int64{a.ID, b.ID}, false) // no-op
	s.DeleteJob(ctx, actor, a.ID)
	want := []string{"sync:1:*/5 * * * *", "sync:1:*/5 * * * *", "sync:2:*/5 * * * *", "remove:1"}
	if got := take(); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
	// Sync failure after commit is reported, not swallowed
	f.err = errors.New("boom")
	j, err := s.CreateJob(ctx, actor, goodJob("c"))
	if err == nil || !strings.Contains(err.Error(), "saved but not scheduled") {
		t.Fatalf("want saved-but-not-scheduled error, got %v", err)
	}
	if _, gerr := s.GetJob(ctx, j.ID); gerr != nil {
		t.Fatalf("job must be saved: %v", gerr)
	}
}

func TestListJobs(t *testing.T) {
	s := newTestService(t)
	v, _ := s.CreateVariable(ctx, actor, VariableInput{Name: "A", Kind: "plain", Value: str("1")})
	in := goodJob("zeta")
	in.VariableIDs = []int64{v.ID}
	s.CreateJob(ctx, actor, in)
	mustJob(t, s, "alpha")
	mustJob(t, s, "mid")
	all, err := s.ListJobs(ctx, JobFilter{}, 10, 0)
	if err != nil || len(all) != 3 || all[0].Name != "alpha" || all[2].Name != "zeta" ||
		!reflect.DeepEqual(all[2].VariableIDs, []int64{v.ID}) || all[0].VariableIDs == nil {
		t.Fatalf("%+v %v", all, err)
	}
	page, _ := s.ListJobs(ctx, JobFilter{}, 1, 1)
	if len(page) != 1 || page[0].Name != "mid" {
		t.Fatalf("page: %+v", page)
	}
	if _, err := s.GetJob(ctx, 99); !errors.Is(err, ErrNotFound) {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
}

func TestTagsNormalize(t *testing.T) {
	in := goodJob("a")
	in.Tags = []string{"Prod", "backup", "prod"}
	if err := normalizeJob(&in); err != nil || !reflect.DeepEqual(in.Tags, []string{"backup", "prod"}) {
		t.Fatalf("%v %v", in.Tags, err)
	}
	none := goodJob("b")
	if err := normalizeJob(&none); err != nil || none.Tags == nil || len(none.Tags) != 0 {
		t.Fatalf("nil tags: %#v %v", none.Tags, err)
	}
	many := make([]string, 11)
	for i := range many {
		many[i] = fmt.Sprintf("t%d", i)
	}
	for name, tags := range map[string][]string{"eleven": many, "space": {"a b"}, "long": {strings.Repeat("x", 33)}, "unicode": {"ổ"}, "empty": {""}} {
		bad := goodJob("c")
		bad.Tags = tags
		var ve *ValidationError
		if err := normalizeJob(&bad); !errors.As(err, &ve) || ve.Field != "tags" {
			t.Errorf("%s: want tags ValidationError, got %v", name, err)
		}
	}
	ok := goodJob("d")
	ok.Tags = []string{strings.Repeat("x", 32), "a.b_c-d"}
	if err := normalizeJob(&ok); err != nil {
		t.Fatal(err)
	}
}

func TestListJobsFilter(t *testing.T) {
	s := newTestService(t)
	add := func(name, cmd string, en bool, tags ...string) {
		in := goodJob(name)
		in.Command, in.Enabled, in.Tags = cmd, en, tags
		if _, err := s.CreateJob(ctx, actor, in); err != nil {
			t.Fatal(err)
		}
	}
	add("a-prod", "echo", true, "prod", "backup")
	add("b-production", "echo", true, "production")
	add("c-50% off", "echo", false)
	add("d-500", "echo", true, "a_b")
	add("e-x", "Run O'Brien", true, "aXb")
	names := func(f JobFilter) string {
		js, err := s.ListJobs(ctx, f, 0, 0)
		if err != nil {
			t.Fatalf("%+v: %v", f, err)
		}
		var n []string
		for _, j := range js {
			n = append(n, j.Name)
		}
		return strings.Join(n, ",")
	}
	no := false
	for _, c := range []struct {
		f    JobFilter
		want string
	}{
		{JobFilter{Tag: "prod"}, "a-prod"},
		{JobFilter{Tag: "a_b"}, "d-500"},
		{JobFilter{Tag: "nope"}, ""},
		{JobFilter{Query: "50%"}, "c-50% off"},
		{JobFilter{Query: "_"}, ""},
		{JobFilter{Query: "O'Brien"}, "e-x"},
		{JobFilter{Query: "ECHO", Enabled: &no}, "c-50% off"},
		{JobFilter{Tag: "prod", Query: "PROD"}, "a-prod"},
	} {
		if got := names(c.f); got != c.want {
			t.Errorf("%+v = %q, want %q", c.f, got, c.want)
		}
	}
	if got := names(JobFilter{Query: `\`}); got != "" {
		t.Errorf("backslash = %q", got)
	}
	tags, err := s.ListTags(ctx)
	if err != nil || !reflect.DeepEqual(tags, []string{"a_b", "axb", "backup", "prod", "production"}) {
		t.Fatalf("tags %v %v", tags, err)
	}
}

func httpJob(name string) JobInput {
	in := goodJob(name)
	in.Kind = KindHTTP
	in.HTTP = &runner.HTTPSpec{Method: "POST", URL: "https://example.com/hook?t=${TOK}",
		Headers: map[string]string{"Authorization": "Bearer ${TOK}"}, Body: `{"a":1}`, ExpectStatus: 204}
	return in
}

func TestHTTPJobValidation(t *testing.T) {
	s := newTestService(t)
	cases := []struct {
		name   string
		mod    func(*JobInput)
		field  string
		accept bool
	}{
		{"unknown kind", func(i *JobInput) { i.Kind = "ftp" }, "kind", false},
		{"no spec", func(i *JobInput) { i.HTTP = nil }, "url", false},
		{"ftp url", func(i *JobInput) { i.HTTP.URL = "ftp://x" }, "url", false},
		{"empty url", func(i *JobInput) { i.HTTP.URL = "" }, "url", false},
		{"unicode space in url", func(i *JobInput) { i.HTTP.URL = "https://x.test/a\u00a0b" }, "url", false},
		{"c1 control in url", func(i *JobInput) { i.HTTP.URL = "https://x.test/a\u0085b" }, "url", false},
		{"lower-case method", func(i *JobInput) { i.HTTP.Method = "get" }, "", true},
		{"empty method", func(i *JobInput) { i.HTTP.Method = "" }, "", true},
		{"trace", func(i *JobInput) { i.HTTP.Method = "TRACE" }, "method", false},
		{"header name with space", func(i *JobInput) { i.HTTP.Headers = map[string]string{"Bad Name": "x"} }, "headers", false},
		{"header value with newline", func(i *JobInput) { i.HTTP.Headers = map[string]string{"X-A": "a\nb"} }, "headers", false},
		{"host header", func(i *JobInput) { i.HTTP.Headers = map[string]string{"host": "x"} }, "headers", false},
		{"headers differing by case", func(i *JobInput) {
			i.HTTP.Headers = map[string]string{"content-type": "a", "Content-Type": "b"}
		}, "headers", false},
		{"body too big", func(i *JobInput) { i.HTTP.Body = strings.Repeat("a", 100*1024+1) }, "body", false},
		{"body max", func(i *JobInput) { i.HTTP.Body = strings.Repeat("a", 100*1024) }, "", true},
		{"status 99", func(i *JobInput) { i.HTTP.ExpectStatus = 99 }, "expect_status", false},
		{"status 600", func(i *JobInput) { i.HTTP.ExpectStatus = 600 }, "expect_status", false},
		{"status any", func(i *JobInput) { i.HTTP.ExpectStatus = 0 }, "", true},
		{"too large", func(i *JobInput) {
			i.HTTP.Body = strings.Repeat("a", 100*1024)
			i.HTTP.Headers = map[string]string{}
			for n := range 32 {
				i.HTTP.Headers[fmt.Sprintf("X-%d", n)] = strings.Repeat("a", 64*1024)
			}
		}, "env", false},
	}
	for i, c := range cases {
		in := httpJob(fmt.Sprintf("job%d", i))
		c.mod(&in)
		_, err := s.CreateJob(ctx, actor, in)
		var ve *ValidationError
		if c.accept {
			if err != nil {
				t.Errorf("%s: want accepted, got %v", c.name, err)
			}
		} else if !errors.As(err, &ve) || ve.Field != c.field {
			t.Errorf("%s: want ValidationError on %q, got %v", c.name, c.field, err)
		}
	}
	in := httpJob("method")
	in.HTTP.Method = " get "
	j, err := s.CreateJob(ctx, actor, in)
	if err != nil || j.HTTP.Method != "GET" {
		t.Fatalf("method = %+v, %v", j.HTTP, err)
	}
	in = httpJob("default method")
	in.HTTP.Method = ""
	if j, err = s.CreateJob(ctx, actor, in); err != nil || j.HTTP.Method != "GET" {
		t.Fatalf("default method = %+v, %v", j.HTTP, err)
	}
}

func TestHTTPJobRoundTrip(t *testing.T) {
	s := newTestService(t)
	in := httpJob("h")
	in.Workdir = "/tmp"
	j, err := s.CreateJob(ctx, actor, in)
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.GetJob(ctx, j.ID)
	if err != nil || got.Kind != KindHTTP || got.Command != "" || got.Workdir != "" || !reflect.DeepEqual(got.HTTP, httpJob("h").HTTP) {
		t.Fatalf("job = %+v, http = %+v, %v", got, got.HTTP, err)
	}
	a := allAudit(t, s)
	if !strings.Contains(a, `"kind":"http"`) || !strings.Contains(a, `"Bearer ${TOK}"`) {
		t.Fatalf("audit = %s", a)
	}
	up := goodJob("h")
	up.HTTP = httpJob("x").HTTP // ignored for a shell job
	got, err = s.UpdateJob(ctx, actor, j.ID, up)
	if err != nil || got.Kind != KindShell || got.HTTP != nil || got.Command != "echo hi" {
		t.Fatalf("shell = %+v, %v", got, err)
	}
	var col string
	if err := s.db.QueryRow(`SELECT http FROM jobs WHERE id=?`, j.ID).Scan(&col); err != nil || col != "" {
		t.Fatalf("http column = %q", col)
	}
}

func TestListJobsSearchURL(t *testing.T) {
	s := newTestService(t)
	mustJob(t, s, "shell")
	if _, err := s.CreateJob(ctx, actor, httpJob("hook")); err != nil {
		t.Fatal(err)
	}
	amp := httpJob("amp")
	amp.HTTP.URL = "https://x.test/?a=1&b=<2>"
	if _, err := s.CreateJob(ctx, actor, amp); err != nil {
		t.Fatal(err)
	}
	for q, want := range map[string]string{"example.com/ho": "hook", "a=1&b=<2>": "amp"} {
		jobs, err := s.ListJobs(ctx, JobFilter{Query: q}, 0, 0)
		if err != nil || len(jobs) != 1 || jobs[0].Name != want {
			t.Errorf("%q: jobs = %+v, %v", q, jobs, err)
		}
	}
}
