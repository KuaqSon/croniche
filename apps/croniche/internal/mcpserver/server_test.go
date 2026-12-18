package mcpserver_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/KuaqSon/croniche/apps/croniche/internal/runner"
	"github.com/KuaqSon/croniche/apps/croniche/internal/secret"
	"github.com/KuaqSon/croniche/apps/croniche/internal/service"
	"github.com/KuaqSon/croniche/apps/croniche/internal/store"
	"github.com/KuaqSon/croniche/apps/croniche/internal/web"
)

var user1 = service.Actor{Type: "user", ID: 1}

func TestMain(m *testing.M) {
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	os.Exit(m.Run())
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

// printRunner writes a fixed log and exits 0.
type printRunner string

func (p printRunner) Run(_ context.Context, _ runner.Request, out io.Writer) (runner.Result, error) {
	io.WriteString(out, string(p))
	return runner.Result{}, nil
}

type env struct {
	t   *testing.T
	url string
	svc *service.Service
}

func newEnv(t *testing.T, r service.Runner) *env {
	t.Helper()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	box, err := secret.OpenBox(filepath.Join(t.TempDir(), "key"), true)
	if err != nil {
		t.Fatal(err)
	}
	clk := &clock{t: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
	svc := service.New(service.Config{Store: st, Box: box, Runner: r, Now: clk.Now})
	t.Cleanup(svc.Shutdown) // runs before the store closes
	if _, err := svc.SetAdmin(t.Context(), "admin", "correct horse battery"); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(web.New(svc, clk.Now))
	t.Cleanup(srv.Close)
	return &env{t: t, url: srv.URL, svc: svc}
}

func (e *env) token(scope string) (service.Token, string) {
	e.t.Helper()
	tok, sec, err := e.svc.CreateToken(e.t.Context(), user1, scope+" agent", scope)
	if err != nil {
		e.t.Fatal(err)
	}
	return tok, sec
}

func (e *env) job(name string, mod func(*service.JobInput)) service.Job {
	e.t.Helper()
	in := service.JobInput{Name: name, Schedule: "0 12 * * *", Timezone: "UTC", Command: "true", TimeoutSec: 60, Enabled: true, RetryBackoffSec: 60}
	if mod != nil {
		mod(&in)
	}
	j, err := e.svc.CreateJob(e.t.Context(), user1, in)
	if err != nil {
		e.t.Fatal(err)
	}
	return j
}

type bearer struct{ token string }

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return http.DefaultTransport.RoundTrip(r)
}

func (e *env) connect(token string) *mcp.ClientSession {
	e.t.Helper()
	c := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	cs, err := c.Connect(e.t.Context(), &mcp.StreamableClientTransport{
		Endpoint: e.url + "/mcp", HTTPClient: &http.Client{Transport: bearer{token}},
		DisableStandaloneSSE: true, MaxRetries: -1,
	}, nil)
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { cs.Close() })
	return cs
}

// call runs a tool and decodes its structured result into out (when not nil).
func call(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any, out any) *mcp.CallToolResult {
	t.Helper()
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	if out != nil && !res.IsError {
		b, _ := json.Marshal(res.StructuredContent)
		if err := json.Unmarshal(b, out); err != nil {
			t.Fatalf("%s: %v in %s", name, err, b)
		}
	}
	return res
}

func errText(res *mcp.CallToolResult) string {
	if !res.IsError || len(res.Content) == 0 {
		return ""
	}
	if tc, ok := res.Content[0].(*mcp.TextContent); ok {
		return tc.Text
	}
	return ""
}

// post sends one raw JSON-RPC message to /mcp.
func (e *env) post(token, body string, mods ...func(*http.Request)) (*http.Response, string) {
	e.t.Helper()
	r, _ := http.NewRequest("POST", e.url+"/mcp", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json, text/event-stream")
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	for _, m := range mods {
		m(r)
	}
	resp, err := http.DefaultTransport.RoundTrip(r)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

const listTools = `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`

func TestMCPNeedsToken(t *testing.T) {
	e := newEnv(t, nil)
	tok, sec := e.token("read")
	if resp, body := e.post(sec, listTools); resp.StatusCode != 200 || !strings.Contains(body, "list_jobs") {
		t.Fatalf("valid token: %d %s", resp.StatusCode, body)
	}
	if err := e.svc.RevokeToken(t.Context(), user1, tok.ID); err != nil {
		t.Fatal(err)
	}
	// a valid session cookie is no substitute for the token
	form := url.Values{"username": {"admin"}, "password": {"correct horse battery"}}
	lr, _ := http.NewRequest("POST", e.url+"/login", strings.NewReader(form.Encode()))
	lr.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	login, err := http.DefaultTransport.RoundTrip(lr)
	if err != nil {
		t.Fatal(err)
	}
	login.Body.Close()
	cookie := login.Header.Get("Set-Cookie")
	if login.StatusCode != 303 || cookie == "" {
		t.Fatalf("login: %d", login.StatusCode)
	}
	cases := map[string]struct {
		token string
		mods  []func(*http.Request)
	}{
		"none":    {},
		"wrong":   {token: "cnch_" + strings.Repeat("A", 43)},
		"revoked": {token: sec},
		"cookie":  {mods: []func(*http.Request){func(r *http.Request) { r.Header.Set("Cookie", strings.Split(cookie, ";")[0]) }}},
		"basic":   {mods: []func(*http.Request){func(r *http.Request) { r.Header.Set("Authorization", "Basic YTpi") }}},
	}
	for name, c := range cases {
		resp, body := e.post(c.token, listTools, c.mods...)
		if resp.StatusCode != 401 || !strings.HasPrefix(resp.Header.Get("WWW-Authenticate"), "Bearer") {
			t.Errorf("%s: %d %q %s", name, resp.StatusCode, resp.Header.Get("WWW-Authenticate"), body)
		}
		if resp.Header.Get("Cache-Control") != "no-store" || resp.Header.Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s: security headers missing: %v", name, resp.Header)
		}
	}
}

func toolNames(t *testing.T, cs *mcp.ClientSession) []string {
	t.Helper()
	res, err := cs.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tl := range res.Tools {
		names = append(names, tl.Name)
	}
	slices.Sort(names)
	return names
}

func TestMCPToolsByScope(t *testing.T) {
	e := newEnv(t, nil)
	read := []string{"get_job", "get_run_log", "list_jobs", "list_runs", "list_variables"}
	operate := []string{"disable_job", "enable_job", "get_job", "get_run_log", "list_jobs", "list_runs", "list_variables", "run_job_now", "stop_run"}
	write := slices.Sorted(slices.Values(append(slices.Clone(operate), "create_job", "update_job", "delete_job", "get_change")))
	for scope, want := range map[string][]string{"read": read, "operate": operate, "write": write} {
		_, sec := e.token(scope)
		if got := toolNames(t, e.connect(sec)); !slices.Equal(got, want) {
			t.Errorf("%s: %v", scope, got)
		}
	}
}

func TestMCPScopeEnforcedOnCall(t *testing.T) {
	e := newEnv(t, nil)
	j := e.job("backup", nil)
	_, sec := e.token("read")
	for _, tool := range []string{"enable_job", "disable_job", "run_job_now"} {
		resp, body := e.post(sec, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+tool+`","arguments":{"id":1}}}`)
		if resp.StatusCode != 200 || !(strings.Contains(body, `"error"`) || strings.Contains(body, `"isError":true`)) {
			t.Errorf("%s: %d %s", tool, resp.StatusCode, body)
		}
	}
	got, _ := e.svc.GetJob(t.Context(), j.ID)
	runs, _ := e.svc.ListRuns(t.Context(), j.ID, 0, 0)
	if !got.Enabled || len(runs) != 0 {
		t.Fatalf("job changed: enabled=%v runs=%d", got.Enabled, len(runs))
	}
}

func TestMCPReadTools(t *testing.T) {
	line := strings.Repeat("x", 99) + "\n"
	out := "FIRSTLINE\n" + strings.Repeat(line, 3000) + "END\n" // about 300 KiB
	e := newEnv(t, printRunner(out))
	plain, err := e.svc.CreateVariable(t.Context(), user1, service.VariableInput{Name: "API_URL", Kind: "plain", Value: ptr("https://plain-value")})
	if err != nil {
		t.Fatal(err)
	}
	pw, err := e.svc.CreateVariable(t.Context(), user1, service.VariableInput{Name: "PW", Kind: "secret", Description: "db password", Value: ptr("hunter2")})
	if err != nil {
		t.Fatal(err)
	}
	ran := e.job("ran", func(in *service.JobInput) {
		in.Env = map[string]string{"MODE": "fast"}
		in.VariableIDs = []int64{plain.ID, pw.ID}
	})
	e.job("idle", func(in *service.JobInput) { in.Enabled = false })
	runID, err := e.svc.RunNow(t.Context(), user1, ran.ID)
	if err != nil {
		t.Fatal(err)
	}
	for r, _ := e.svc.GetRun(t.Context(), runID); r.Status == "running"; r, _ = e.svc.GetRun(t.Context(), runID) {
		time.Sleep(time.Millisecond)
	}
	_, sec := e.token("read")
	cs := e.connect(sec)

	type jobItem struct {
		ID       int64  `json:"id"`
		Name     string `json:"name"`
		Schedule string `json:"schedule"`
		Enabled  bool   `json:"enabled"`
		LastRun  *struct {
			ID     int64  `json:"id"`
			Status string `json:"status"`
		} `json:"last_run"`
		NextRun string `json:"next_run"`
	}
	var list struct {
		Jobs    []jobItem `json:"jobs"`
		HasMore bool      `json:"has_more"`
	}
	call(t, cs, "list_jobs", nil, &list)
	if len(list.Jobs) != 2 || list.HasMore || list.Jobs[0].Name != "idle" || list.Jobs[1].Name != "ran" {
		t.Fatalf("list_jobs: %+v", list)
	}
	r := list.Jobs[1]
	if r.LastRun == nil || r.LastRun.ID != runID || r.LastRun.Status != "success" || r.NextRun != "2026-01-02T12:00:00Z" {
		t.Errorf("ran: %+v", r)
	}
	if list.Jobs[0].LastRun != nil || list.Jobs[0].NextRun != "" {
		t.Errorf("idle: %+v", list.Jobs[0])
	}
	call(t, cs, "list_jobs", map[string]any{"enabled": false}, &list)
	if len(list.Jobs) != 1 || list.Jobs[0].Name != "idle" {
		t.Errorf("enabled=false: %+v", list)
	}
	if res := call(t, cs, "list_jobs", map[string]any{"tag": "prod backup"}, nil); !strings.HasPrefix(errText(res), "tag: ") {
		t.Errorf("invalid tag: %q", errText(res))
	}
	call(t, cs, "list_jobs", map[string]any{"page": 2}, &list)
	if len(list.Jobs) != 0 {
		t.Errorf("page 2: %+v", list)
	}

	res := call(t, cs, "get_job", map[string]any{"id": ran.ID}, nil)
	b, _ := json.Marshal(res.StructuredContent)
	var job struct {
		Name      string            `json:"name"`
		Env       map[string]string `json:"env"`
		Variables []string          `json:"variables"`
		Timeout   int               `json:"timeout_sec"`
	}
	json.Unmarshal(b, &job)
	if job.Name != "ran" || job.Env["MODE"] != "fast" || !slices.Equal(job.Variables, []string{"API_URL", "PW"}) || job.Timeout != 60 {
		t.Errorf("get_job: %s", b)
	}
	if res := call(t, cs, "get_job", map[string]any{"id": 99}, nil); errText(res) != "not found" {
		t.Errorf("get_job 99: %+v", res)
	}

	var runs struct {
		Runs []struct {
			ID       int64  `json:"id"`
			Trigger  string `json:"trigger"`
			Status   string `json:"status"`
			ExitCode *int   `json:"exit_code"`
		} `json:"runs"`
		HasMore bool `json:"has_more"`
	}
	call(t, cs, "list_runs", map[string]any{"job_id": ran.ID}, &runs)
	if len(runs.Runs) != 1 || runs.Runs[0].ID != runID || runs.Runs[0].Trigger != "manual" || runs.Runs[0].ExitCode == nil || runs.HasMore {
		t.Errorf("list_runs: %+v", runs)
	}

	vres := call(t, cs, "list_variables", nil, nil)
	vb, _ := json.Marshal(vres.StructuredContent)
	if !strings.Contains(string(vb), `"name":"PW"`) || !strings.Contains(string(vb), `"description":"db password"`) ||
		!strings.Contains(string(vb), `"kind":"secret"`) || strings.Contains(string(vb), `"value"`) {
		t.Errorf("list_variables: %s", vb)
	}
	for _, raw := range []string{string(b), string(vb), textOf(res), textOf(vres)} {
		if strings.Contains(raw, "hunter2") || strings.Contains(raw, "plain-value") {
			t.Errorf("variable value leaked: %s", raw)
		}
	}

	var lg struct {
		Log       string `json:"log"`
		Truncated bool   `json:"truncated"`
	}
	call(t, cs, "get_run_log", map[string]any{"run_id": runID, "max_bytes": 1000}, &lg)
	if !lg.Truncated || len(lg.Log) > 1000 || !strings.HasSuffix(lg.Log, "END\n") || !strings.HasPrefix(lg.Log, "x") {
		t.Errorf("max_bytes 1000: %v %d", lg.Truncated, len(lg.Log))
	}
	call(t, cs, "get_run_log", map[string]any{"run_id": runID}, &lg)
	if !lg.Truncated || len(lg.Log) > 64<<10 || len(lg.Log) < 63<<10 {
		t.Errorf("default: %v %d", lg.Truncated, len(lg.Log))
	}
	call(t, cs, "get_run_log", map[string]any{"run_id": runID, "max_bytes": 1 << 30}, &lg)
	if !lg.Truncated || len(lg.Log) > 256<<10 || len(lg.Log) < 255<<10 || strings.Contains(lg.Log, "FIRSTLINE") {
		t.Errorf("clamped: %v %d", lg.Truncated, len(lg.Log))
	}
	if res := call(t, cs, "get_run_log", map[string]any{"run_id": 99}, nil); errText(res) != "not found" {
		t.Errorf("get_run_log 99: %+v", res)
	}
}

func textOf(res *mcp.CallToolResult) string {
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String()
}

func ptr[T any](v T) *T { return &v }

func TestMCPOperateTools(t *testing.T) {
	e := newEnv(t, printRunner("hi\n"))
	j := e.job("backup", nil)
	tok, sec := e.token("operate")
	cs := e.connect(sec)
	var st struct {
		ID      int64 `json:"id"`
		Enabled bool  `json:"enabled"`
	}
	call(t, cs, "disable_job", map[string]any{"id": j.ID}, &st)
	if got, _ := e.svc.GetJob(t.Context(), j.ID); got.Enabled || st.ID != j.ID || st.Enabled {
		t.Fatalf("disable: %+v %v", st, got.Enabled)
	}
	call(t, cs, "enable_job", map[string]any{"id": j.ID}, &st)
	if got, _ := e.svc.GetJob(t.Context(), j.ID); !got.Enabled || !st.Enabled {
		t.Fatalf("enable: %+v %v", st, got.Enabled)
	}
	var run struct {
		RunID int64 `json:"run_id"`
	}
	call(t, cs, "run_job_now", map[string]any{"id": j.ID}, &run)
	if r, err := e.svc.GetRun(t.Context(), run.RunID); err != nil || r.JobID != j.ID {
		t.Fatalf("run: %+v %v", r, err)
	}
	if res := call(t, cs, "enable_job", map[string]any{"id": 99}, nil); errText(res) != "not found" {
		t.Errorf("enable 99: %+v", res)
	}
	audit, err := e.svc.ListAudit(t.Context(), service.AuditFilter{ActorType: "token"}, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	var actions []string
	for _, a := range audit {
		if a.ActorID != tok.ID {
			t.Errorf("audit actor: %+v", a)
		}
		actions = append(actions, a.Action)
	}
	slices.Sort(actions)
	if !slices.Equal(actions, []string{"job.disable", "job.enable", "job.run"}) {
		t.Errorf("audit: %v", actions)
	}
}

func TestMCPRateLimit(t *testing.T) {
	e := newEnv(t, printRunner("hi\n"))
	_, a := e.token("operate")
	_, b := e.token("read")
	for i := range 30 {
		if resp, body := e.post(a, listTools); resp.StatusCode != 200 {
			t.Fatalf("request %d: %d %s", i, resp.StatusCode, body)
		}
	}
	resp, _ := e.post(a, listTools)
	if resp.StatusCode != 429 || resp.Header.Get("Retry-After") != "1" {
		t.Fatalf("31st: %d %q", resp.StatusCode, resp.Header.Get("Retry-After"))
	}
	if resp, _ := e.post(b, listTools); resp.StatusCode != 200 {
		t.Fatalf("other token: %d", resp.StatusCode)
	}

	_, c := e.token("operate")
	cs := e.connect(c)
	for i := range 4 {
		j := e.job("job"+string(rune('a'+i)), nil)
		res := call(t, cs, "run_job_now", map[string]any{"id": j.ID}, nil)
		if i < 3 && res.IsError {
			t.Fatalf("run %d: %s", i, errText(res))
		}
		if i == 3 && errText(res) != "rate limit exceeded, retry in 60s" {
			t.Fatalf("4th run: %q", errText(res))
		}
	}
}

// Wrong tokens count per client address: the sixth gets 429 before any lookup,
// so even a valid token from there is refused. The login form keeps its own
// count, so neither side locks the other out.
func TestMCPBadTokenRateLimited(t *testing.T) {
	e := newEnv(t, nil)
	_, sec := e.token("read")
	from := func(ip string) func(*http.Request) {
		return func(r *http.Request) { r.Header.Set("X-Forwarded-For", ip) }
	}
	login := func(ip, pass string) int {
		t.Helper()
		form := url.Values{"username": {"admin"}, "password": {pass}}
		lr, _ := http.NewRequest("POST", e.url+"/login", strings.NewReader(form.Encode()))
		lr.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		from(ip)(lr)
		resp, err := http.DefaultTransport.RoundTrip(lr)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	bad := "cnch_" + strings.Repeat("B", 43)
	for i := range 5 {
		if resp, body := e.post(bad, listTools, from("198.51.100.7")); resp.StatusCode != 401 {
			t.Fatalf("bad token %d: %d %s", i+1, resp.StatusCode, body)
		}
	}
	resp, _ := e.post(bad, listTools, from("198.51.100.7"))
	if resp.StatusCode != 429 || resp.Header.Get("Retry-After") != "900" {
		t.Fatalf("6th bad token: %d %q", resp.StatusCode, resp.Header.Get("Retry-After"))
	}
	if resp, _ := e.post(sec, listTools, from("198.51.100.7")); resp.StatusCode != 429 {
		t.Errorf("valid token from the blocked address: %d", resp.StatusCode)
	}
	if resp, body := e.post(sec, listTools, from("198.51.100.8")); resp.StatusCode != 200 || !strings.Contains(body, "list_jobs") {
		t.Errorf("valid token from another address: %d %s", resp.StatusCode, body)
	}
	if code := login("198.51.100.7", "correct horse battery"); code != 303 {
		t.Errorf("login from the address blocked on /mcp: %d", code)
	}
	// and the reverse: failed logins leave the address's tokens working
	for i := range 5 {
		if code := login("198.51.100.9", "wrong password!"); code != 401 {
			t.Fatalf("bad login %d: %d", i+1, code)
		}
	}
	if resp, _ := e.post(sec, listTools, from("198.51.100.9")); resp.StatusCode != 200 {
		t.Errorf("valid token after failed logins: %d", resp.StatusCode)
	}
}

// The first refused call of a lockout is logged, once.
func TestMCPTokenBlockLogged(t *testing.T) {
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	e := newEnv(t, nil)
	bad := "cnch_" + strings.Repeat("C", 43)
	xff := func(r *http.Request) { r.Header.Set("X-Forwarded-For", "198.51.100.20") }
	for range 8 {
		e.post(bad, listTools, xff)
	}
	if out := buf.String(); strings.Count(out, "mcp token blocked") != 1 || !strings.Contains(out, "198.51.100.20") || strings.Contains(out, "login blocked") {
		t.Errorf("log:\n%s", out)
	}
}

func TestMCPBehindProxy(t *testing.T) {
	e := newEnv(t, nil)
	_, sec := e.token("read")
	resp, body := e.post(sec, listTools, func(r *http.Request) {
		r.Host = "cron.example.com"
		r.Header.Set("X-Forwarded-For", "203.0.113.9")
		r.Header.Set("X-Forwarded-Proto", "https")
	})
	if resp.StatusCode != 200 || !strings.Contains(body, "list_jobs") {
		t.Fatalf("%d %s", resp.StatusCode, body)
	}
	r, _ := http.NewRequest("GET", e.url+"/mcp", nil)
	r.Header.Set("Authorization", "Bearer "+sec)
	get, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	get.Body.Close()
	if get.StatusCode != 405 {
		t.Errorf("GET /mcp: %d", get.StatusCode)
	}
}

func TestMCPLogsNoToken(t *testing.T) {
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })
	e := newEnv(t, nil)
	_, sec := e.token("read")
	bad := "cnch_" + strings.Repeat("Z", 43)
	e.post(sec, listTools)
	e.post(sec, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get_job","arguments":{"id":7}}}`)
	_, body := e.post(bad, listTools)
	call(t, e.connect(sec), "list_jobs", nil, nil)
	for _, s := range []string{sec, bad, sec[5:], bad[5:]} {
		if strings.Contains(buf.String(), s) || strings.Contains(body, s) {
			t.Fatalf("token appears in the log or the error:\n%s\n%s", buf.String(), body)
		}
	}
}

func TestMCPCrossOrigin(t *testing.T) {
	e := newEnv(t, nil)
	_, sec := e.token("read")
	resp, _ := e.post(sec, listTools, func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "cross-site") })
	if resp.StatusCode != 403 {
		t.Fatalf("cross-site: %d", resp.StatusCode)
	}
}

// untilCancelled runs until its context ends, as a job the runner kills does.
type untilCancelled struct{}

func (untilCancelled) Run(ctx context.Context, _ runner.Request, _ io.Writer) (runner.Result, error) {
	<-ctx.Done()
	return runner.Result{}, ctx.Err()
}

func TestMCPStopRun(t *testing.T) {
	e := newEnv(t, untilCancelled{})
	j := e.job("slow", nil)
	id, err := e.svc.RunNow(t.Context(), user1, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	_, readSec := e.token("read")
	if slices.Contains(toolNames(t, e.connect(readSec)), "stop_run") {
		t.Error("read token sees stop_run")
	}
	resp, body := e.post(readSec, fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"stop_run","arguments":{"run_id":%d}}}`, id))
	if resp.StatusCode != 200 || !(strings.Contains(body, `"error"`) || strings.Contains(body, `"isError":true`)) {
		t.Fatalf("read call: %d %s", resp.StatusCode, body)
	}
	if r, _ := e.svc.GetRun(t.Context(), id); r.Status != "running" {
		t.Fatalf("read token stopped the run: %+v", r)
	}

	tok, sec := e.token("operate")
	cs := e.connect(sec)
	var out struct {
		RunID  int64  `json:"run_id"`
		Status string `json:"status"`
	}
	call(t, cs, "stop_run", map[string]any{"run_id": id}, &out)
	if out.RunID != id || out.Status != "interrupted" {
		t.Fatalf("out = %+v", out)
	}
	if r, _ := e.svc.GetRun(t.Context(), id); r.Status != "interrupted" || r.Reason != "stopped by token" {
		t.Fatalf("run = %+v", r)
	}
	audit, err := e.svc.ListAudit(t.Context(), service.AuditFilter{ActorType: "token"}, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(audit) != 1 || audit[0].Action != "run.stop" || audit[0].ActorID != tok.ID {
		t.Fatalf("audit = %+v", audit)
	}
	if res := call(t, cs, "stop_run", map[string]any{"run_id": id}, nil); errText(res) != "run already finished" {
		t.Errorf("stop again: %+v", res)
	}
	if res := call(t, cs, "stop_run", map[string]any{"run_id": 99}, nil); errText(res) != "not found" {
		t.Errorf("stop 99: %+v", res)
	}
}
