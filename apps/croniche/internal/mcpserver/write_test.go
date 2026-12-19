package mcpserver_test

import (
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/KuaqSon/croniche/apps/croniche/internal/runner"
	"github.com/KuaqSon/croniche/apps/croniche/internal/service"
)

type proposedOut struct {
	ChangeID int64  `json:"change_id"`
	Status   string `json:"status"`
	Message  string `json:"message"`
}

type changeOut struct {
	ID         int64      `json:"id"`
	Action     string     `json:"action"`
	JobID      *int64     `json:"job_id"`
	Status     string     `json:"status"`
	Reason     string     `json:"reason"`
	CreatedAt  time.Time  `json:"created_at"`
	ReviewedAt *time.Time `json:"reviewed_at"`
}

func TestMCPCreateJobPending(t *testing.T) {
	e := newEnv(t, nil)
	_, sec := e.token("write")
	cs := e.connect(sec)
	var out proposedOut
	res := call(t, cs, "create_job", map[string]any{"name": "nightly", "schedule": "0 2 * * *", "command": "echo hi"}, &out)
	if res.IsError || out.ChangeID == 0 || out.Status != "pending" || out.Message != "Waiting for approval in the Croniche UI." {
		t.Fatalf("create_job = %+v %s", out, errText(res))
	}
	if jobs, _ := e.svc.ListJobs(t.Context(), service.JobFilter{}, 0, 0); len(jobs) != 0 {
		t.Fatalf("job exists before approval: %v", jobs)
	}
	var ch changeOut
	call(t, cs, "get_change", map[string]any{"id": out.ChangeID}, &ch)
	if ch.Status != "pending" || ch.Action != "create" || ch.JobID != nil || ch.ReviewedAt != nil || ch.CreatedAt.IsZero() {
		t.Fatalf("get_change = %+v", ch)
	}
	c, err := e.svc.GetChange(t.Context(), out.ChangeID)
	if err != nil || c.Proposed.Timezone != "UTC" || c.Proposed.TimeoutSec != 3600 || !c.Proposed.Enabled {
		t.Fatalf("defaults: %+v, %v", c.Proposed, err)
	}
	if _, err := e.svc.ApproveChange(t.Context(), user1, out.ChangeID); err != nil {
		t.Fatal(err)
	}
	call(t, cs, "get_change", map[string]any{"id": out.ChangeID}, &ch)
	if ch.Status != "approved" || ch.JobID == nil || ch.ReviewedAt == nil {
		t.Fatalf("after approve = %+v", ch)
	}
	if j, err := e.svc.GetJob(t.Context(), *ch.JobID); err != nil || j.Name != "nightly" {
		t.Fatalf("job = %+v, %v", j, err)
	}
}

func TestMCPUpdateJobPartial(t *testing.T) {
	e := newEnv(t, nil)
	v, err := e.svc.CreateVariable(t.Context(), user1, service.VariableInput{Name: "TOKEN", Kind: "plain", Value: ptr("x")})
	if err != nil {
		t.Fatal(err)
	}
	j := e.job("j", func(in *service.JobInput) {
		in.Env, in.Workdir, in.VariableIDs = map[string]string{"A": "1"}, "/tmp", []int64{v.ID}
	})
	_, sec := e.token("write")
	cs := e.connect(sec)
	var out proposedOut
	if res := call(t, cs, "update_job", map[string]any{"id": j.ID, "command": "echo new"}, &out); res.IsError {
		t.Fatal(errText(res))
	}
	c, _ := e.svc.GetChange(t.Context(), out.ChangeID)
	want := j.JobInput
	want.Command = "echo new"
	if c.Action != "update" || c.Proposed.Command != "echo new" || c.Proposed.Name != want.Name || c.Proposed.Workdir != "/tmp" ||
		c.Proposed.Env["A"] != "1" || !slices.Equal(c.Proposed.VariableIDs, []int64{v.ID}) || c.Proposed.Enabled != want.Enabled {
		t.Fatalf("proposed = %+v", c.Proposed)
	}

	call(t, cs, "update_job", map[string]any{"id": j.ID, "variables": []string{}, "enabled": false}, &out)
	c, _ = e.svc.GetChange(t.Context(), out.ChangeID)
	if len(c.Proposed.VariableIDs) != 0 || c.Proposed.Enabled || c.Proposed.Command != "true" {
		t.Fatalf("cleared = %+v", c.Proposed)
	}
	call(t, cs, "update_job", map[string]any{"id": j.ID, "variables": []string{"TOKEN"}}, &out)
	c, _ = e.svc.GetChange(t.Context(), out.ChangeID)
	if !slices.Equal(c.Proposed.VariableIDs, []int64{v.ID}) {
		t.Fatalf("by name = %+v", c.Proposed)
	}
	if res := call(t, cs, "update_job", map[string]any{"id": 999, "command": "x"}, nil); errText(res) != "not found" {
		t.Fatalf("missing job: %q", errText(res))
	}
}

func TestMCPDeleteJobPending(t *testing.T) {
	e := newEnv(t, nil)
	j := e.job("j", nil)
	_, sec := e.token("write")
	cs := e.connect(sec)
	var out proposedOut
	if res := call(t, cs, "delete_job", map[string]any{"id": j.ID}, &out); res.IsError || out.Status != "pending" {
		t.Fatalf("delete_job = %+v %s", out, errText(res))
	}
	if _, err := e.svc.GetJob(t.Context(), j.ID); err != nil {
		t.Fatalf("job gone before approval: %v", err)
	}
	if _, err := e.svc.ApproveChange(t.Context(), user1, out.ChangeID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.GetJob(t.Context(), j.ID); err == nil {
		t.Fatal("job still there after approval")
	}
}

func TestMCPGetChangeOwnOnly(t *testing.T) {
	e := newEnv(t, nil)
	_, a := e.token("write")
	_, b := e.token("write")
	var out proposedOut
	call(t, e.connect(a), "create_job", map[string]any{"name": "n", "schedule": "0 2 * * *", "command": "true"}, &out)
	cb := e.connect(b)
	for _, id := range []int64{out.ChangeID, 999} {
		if res := call(t, cb, "get_change", map[string]any{"id": id}, nil); errText(res) != "not found" {
			t.Fatalf("id %d: %q", id, errText(res))
		}
	}
}

func TestMCPWriteValidation(t *testing.T) {
	e := newEnv(t, nil)
	e.job("taken", nil)
	_, sec := e.token("write")
	cs := e.connect(sec)
	res := call(t, cs, "create_job", map[string]any{"name": "n", "schedule": "nope", "command": "true"}, nil)
	if !strings.HasPrefix(errText(res), "schedule:") {
		t.Fatalf("schedule: %q", errText(res))
	}
	res = call(t, cs, "create_job", map[string]any{"name": "n", "schedule": "0 2 * * *", "command": "true", "variables": []string{"NOPE"}}, nil)
	if errText(res) != "unknown variable NOPE" {
		t.Fatalf("variable: %q", errText(res))
	}
	res = call(t, cs, "create_job", map[string]any{"name": "taken", "schedule": "0 2 * * *", "command": "true"}, nil)
	if errText(res) != "name: already exists" {
		t.Fatalf("dup: %q", errText(res))
	}
	if n, _ := e.svc.ListChanges(t.Context(), "", 0, 0); len(n) != 0 {
		t.Fatalf("changes recorded: %v", n)
	}
}

func TestMCPStaleVisible(t *testing.T) {
	e := newEnv(t, nil)
	j := e.job("j", nil)
	_, sec := e.token("write")
	cs := e.connect(sec)
	var out proposedOut
	call(t, cs, "update_job", map[string]any{"id": j.ID, "command": "echo agent"}, &out)
	edit := j.JobInput
	edit.Command = "echo human"
	if _, err := e.svc.UpdateJob(t.Context(), user1, j.ID, edit); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.ApproveChange(t.Context(), user1, out.ChangeID); err == nil {
		t.Fatal("approve should be stale")
	}
	var ch changeOut
	call(t, cs, "get_change", map[string]any{"id": out.ChangeID}, &ch)
	if ch.Status != "stale" || ch.Reason == "" || ch.ReviewedAt == nil {
		t.Fatalf("get_change = %+v", ch)
	}
}

func TestMCPRetryFields(t *testing.T) {
	e := newEnv(t, nil)
	j := e.job("j", func(in *service.JobInput) { in.RetryMax, in.RetryBackoffSec, in.Workdir = 2, 30, "/tmp" })
	_, sec := e.token("write")
	cs := e.connect(sec)
	var got struct {
		RetryMax        int `json:"retry_max"`
		RetryBackoffSec int `json:"retry_backoff_sec"`
	}
	if res := call(t, cs, "get_job", map[string]any{"id": j.ID}, &got); res.IsError || got.RetryMax != 2 || got.RetryBackoffSec != 30 {
		t.Fatalf("get_job = %+v %s", got, errText(res))
	}

	var out proposedOut
	if res := call(t, cs, "update_job", map[string]any{"id": j.ID, "retry_max": 5}, &out); res.IsError {
		t.Fatal(errText(res))
	}
	c, _ := e.svc.GetChange(t.Context(), out.ChangeID)
	want := j.JobInput
	want.RetryMax = 5
	if c.Proposed.RetryMax != 5 || c.Proposed.RetryBackoffSec != 30 || c.Proposed.Command != want.Command ||
		c.Proposed.Workdir != "/tmp" || c.Proposed.TimeoutSec != want.TimeoutSec || c.Proposed.Name != want.Name {
		t.Fatalf("proposed = %+v", c.Proposed)
	}
	call(t, cs, "update_job", map[string]any{"id": j.ID, "retry_backoff_sec": 90}, &out)
	if c, _ = e.svc.GetChange(t.Context(), out.ChangeID); c.Proposed.RetryMax != 2 || c.Proposed.RetryBackoffSec != 90 {
		t.Fatalf("backoff only = %+v", c.Proposed)
	}

	call(t, cs, "create_job", map[string]any{"name": "n", "schedule": "0 2 * * *", "command": "true"}, &out)
	if c, _ = e.svc.GetChange(t.Context(), out.ChangeID); c.Proposed.RetryMax != 0 || c.Proposed.RetryBackoffSec != 60 {
		t.Fatalf("create defaults = %+v", c.Proposed)
	}
	call(t, cs, "create_job", map[string]any{"name": "m", "schedule": "0 2 * * *", "command": "true", "retry_max": 3, "retry_backoff_sec": 10}, &out)
	if c, _ = e.svc.GetChange(t.Context(), out.ChangeID); c.Proposed.RetryMax != 3 || c.Proposed.RetryBackoffSec != 10 {
		t.Fatalf("create = %+v", c.Proposed)
	}
	if res := call(t, cs, "update_job", map[string]any{"id": j.ID, "retry_max": 11}, nil); !strings.HasPrefix(errText(res), "retry_max:") {
		t.Fatalf("retry_max 11: %q", errText(res))
	}
}

func TestMCPListJobsByTag(t *testing.T) {
	e := newEnv(t, nil)
	e.job("a", func(in *service.JobInput) { in.Tags = []string{"prod"} })
	e.job("b", func(in *service.JobInput) { in.Tags = []string{"production"}; in.Enabled = false })
	e.job("c", nil)
	_, sec := e.token("write")
	cs := e.connect(sec)
	var list struct {
		Jobs []struct {
			Name string   `json:"name"`
			Tags []string `json:"tags"`
		} `json:"jobs"`
	}
	call(t, cs, "list_jobs", map[string]any{"tag": "prod"}, &list)
	if len(list.Jobs) != 1 || list.Jobs[0].Name != "a" || len(list.Jobs[0].Tags) != 1 {
		t.Fatalf("tag: %+v", list)
	}
	call(t, cs, "list_jobs", map[string]any{"query": "B", "enabled": false}, &list)
	if len(list.Jobs) != 1 || list.Jobs[0].Name != "b" {
		t.Fatalf("query: %+v", list)
	}
	call(t, cs, "list_jobs", map[string]any{}, &list)
	if len(list.Jobs) != 3 || list.Jobs[2].Tags == nil {
		t.Fatalf("all: %+v", list)
	}

	var got struct {
		Tags []string `json:"tags"`
	}
	call(t, cs, "get_job", map[string]any{"id": 1}, &got)
	if len(got.Tags) != 1 {
		t.Fatalf("get_job tags: %+v", got)
	}
	var out proposedOut
	if res := call(t, cs, "create_job", map[string]any{"name": "n", "schedule": "0 2 * * *", "command": "true", "tags": []string{"Ops", "nightly"}}, &out); res.IsError {
		t.Fatal(errText(res))
	}
	if c, _ := e.svc.GetChange(t.Context(), out.ChangeID); !reflect.DeepEqual(c.Proposed.Tags, []string{"nightly", "ops"}) {
		t.Fatalf("create tags = %+v", c.Proposed.Tags)
	}
	call(t, cs, "update_job", map[string]any{"id": 1, "name": "a2"}, &out)
	if c, _ := e.svc.GetChange(t.Context(), out.ChangeID); !reflect.DeepEqual(c.Proposed.Tags, []string{"prod"}) {
		t.Fatalf("update keeps tags = %+v", c.Proposed.Tags)
	}
	call(t, cs, "update_job", map[string]any{"id": 1, "tags": []string{"x"}}, &out)
	if c, _ := e.svc.GetChange(t.Context(), out.ChangeID); !reflect.DeepEqual(c.Proposed.Tags, []string{"x"}) {
		t.Fatalf("update tags = %+v", c.Proposed.Tags)
	}
	call(t, cs, "update_job", map[string]any{"id": 1, "tags": []string{}}, &out)
	if c, _ := e.svc.GetChange(t.Context(), out.ChangeID); len(c.Proposed.Tags) != 0 {
		t.Fatalf("clear tags = %+v", c.Proposed.Tags)
	}
	if res := call(t, cs, "create_job", map[string]any{"name": "z", "schedule": "0 2 * * *", "command": "true", "tags": []string{"bad tag"}}, nil); !strings.HasPrefix(errText(res), "tags:") {
		t.Fatalf("bad tag: %q", errText(res))
	}
}

func TestMCPCreateHTTPJobPending(t *testing.T) {
	e := newEnv(t, nil)
	_, sec := e.token("write")
	cs := e.connect(sec)
	var out proposedOut
	res := call(t, cs, "create_job", map[string]any{"name": "ping", "schedule": "0 2 * * *", "kind": "http",
		"http": map[string]any{"url": "https://example.com/ping", "expect_status": 204}}, &out)
	if res.IsError || out.Status != "pending" {
		t.Fatalf("create_job = %+v %s", out, errText(res))
	}
	c, err := e.svc.GetChange(t.Context(), out.ChangeID)
	if err != nil || c.Proposed.Kind != "http" || c.Proposed.HTTP == nil || c.Proposed.HTTP.URL != "https://example.com/ping" ||
		c.Proposed.HTTP.Method != "GET" || c.Proposed.HTTP.ExpectStatus != 204 || c.Proposed.Command != "" {
		t.Fatalf("proposed = %+v, %v", c.Proposed, err)
	}
	res = call(t, cs, "create_job", map[string]any{"name": "ping2", "schedule": "0 2 * * *", "kind": "http", "http": map[string]any{"method": "GET"}}, nil)
	if !strings.Contains(errText(res), "url") {
		t.Fatalf("missing url: %q", errText(res))
	}
}

// http without kind means an http job, on create and on update.
func TestMCPHTTPImpliesKind(t *testing.T) {
	e := newEnv(t, nil)
	j := e.job("j", nil)
	_, sec := e.token("write")
	cs := e.connect(sec)
	var out proposedOut
	if res := call(t, cs, "create_job", map[string]any{"name": "ping", "schedule": "0 2 * * *",
		"http": map[string]any{"url": "https://example.com/ping"}}, &out); res.IsError {
		t.Fatal(errText(res))
	}
	if c, _ := e.svc.GetChange(t.Context(), out.ChangeID); c.Proposed.Kind != "http" {
		t.Fatalf("create proposed = %+v", c.Proposed)
	}
	if res := call(t, cs, "update_job", map[string]any{"id": j.ID, "http": map[string]any{"url": "https://example.com/x"}}, &out); res.IsError {
		t.Fatal(errText(res))
	}
	if c, _ := e.svc.GetChange(t.Context(), out.ChangeID); c.Proposed.Kind != "http" || c.Proposed.HTTP == nil {
		t.Fatalf("update proposed = %+v", c.Proposed)
	}
}

func TestMCPUpdateJobToHTTP(t *testing.T) {
	e := newEnv(t, nil)
	j := e.job("j", nil)
	_, sec := e.token("write")
	cs := e.connect(sec)
	var out proposedOut
	res := call(t, cs, "update_job", map[string]any{"id": j.ID, "kind": "http", "http": map[string]any{"method": "POST", "url": "https://example.com/x", "body": "{}"}}, &out)
	if res.IsError {
		t.Fatal(errText(res))
	}
	c, _ := e.svc.GetChange(t.Context(), out.ChangeID)
	if c.Proposed.Kind != "http" || c.Proposed.HTTP == nil || c.Proposed.HTTP.Method != "POST" || c.Proposed.HTTP.Body != "{}" ||
		c.Proposed.Command != "" || c.Proposed.Name != j.Name || c.Proposed.Schedule != j.Schedule {
		t.Fatalf("proposed = %+v", c.Proposed)
	}
}

// Changing only the name of an http job keeps its kind and request.
func TestMCPUpdateHTTPJobKeepsSpec(t *testing.T) {
	e := newEnv(t, nil)
	j := e.job("h", func(in *service.JobInput) {
		in.Kind, in.Command = "http", ""
		in.HTTP = &runner.HTTPSpec{Method: "GET", URL: "https://example.com/h", Headers: map[string]string{"X-A": "1"}}
	})
	_, sec := e.token("write")
	cs := e.connect(sec)
	var out proposedOut
	if res := call(t, cs, "update_job", map[string]any{"id": j.ID, "name": "renamed"}, &out); res.IsError {
		t.Fatal(errText(res))
	}
	c, _ := e.svc.GetChange(t.Context(), out.ChangeID)
	if c.Proposed.Name != "renamed" || c.Proposed.Kind != "http" || c.Proposed.HTTP == nil || c.Proposed.HTTP.URL != "https://example.com/h" || c.Proposed.HTTP.Headers["X-A"] != "1" {
		t.Fatalf("proposed = %+v", c.Proposed)
	}
}

func TestMCPGetJobHTTP(t *testing.T) {
	e := newEnv(t, nil)
	j := e.job("h", func(in *service.JobInput) {
		in.Kind, in.Command = "http", ""
		in.HTTP = &runner.HTTPSpec{Method: "GET", URL: "https://example.com/h", Headers: map[string]string{"Authorization": "Bearer ${T}"}}
	})
	_, sec := e.token("read")
	cs := e.connect(sec)
	var out struct {
		Kind string `json:"kind"`
		HTTP *struct {
			URL     string            `json:"url"`
			Headers map[string]string `json:"headers"`
		} `json:"http"`
	}
	if res := call(t, cs, "get_job", map[string]any{"id": j.ID}, &out); res.IsError {
		t.Fatal(errText(res))
	}
	if out.Kind != "http" || out.HTTP == nil || out.HTTP.URL != "https://example.com/h" || out.HTTP.Headers["Authorization"] != "Bearer ${T}" {
		t.Fatalf("get_job = %+v", out)
	}
}
