package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/KuaqSon/croniche/apps/croniche/internal/secret"
	"github.com/KuaqSon/croniche/apps/croniche/internal/service"
	"github.com/KuaqSon/croniche/apps/croniche/internal/store"
)

// buildBinary compiles the real binary the way it ships (no CGO).
func buildBinary(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(shortDir(t), "croniche")
	cmd := exec.Command("go", "build", "-o", bin, ".")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	return bin
}

// proc is a started croniche process; its stderr is kept for failure messages.
type proc struct {
	cmd  *exec.Cmd
	out  *logBuf
	done chan error
}

func start(t *testing.T, cmd *exec.Cmd) *proc {
	t.Helper()
	p := &proc{cmd: cmd, out: &logBuf{}, done: make(chan error, 1)}
	cmd.Stdout, cmd.Stderr = p.out, p.out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { p.done <- cmd.Wait() }()
	t.Cleanup(func() { p.stop(syscall.SIGTERM, 10*time.Second) }) // always leaves nothing running
	return p
}

// stop sends sig and waits for exit, killing the process if it takes longer than wait.
func (p *proc) stop(sig syscall.Signal, wait time.Duration) {
	if p.exited() {
		return
	}
	p.cmd.Process.Signal(sig)
	select {
	case err := <-p.done:
		p.done <- err
	case <-time.After(wait):
		p.cmd.Process.Kill()
		err := <-p.done
		p.done <- err
	}
}

func (p *proc) exited() bool {
	select {
	case err := <-p.done:
		p.done <- err
		return true
	default:
		return false
	}
}

// seedJobs creates the key, a secret variable and the jobs, then closes the database.
// The first job gets the secret as $SECRET_TOKEN.
func seedJobs(t *testing.T, data, key, secretValue string, jobs ...service.JobInput) {
	t.Helper()
	st, err := store.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	box, err := secret.OpenBox(key, true)
	if err != nil {
		t.Fatal(err)
	}
	svc := service.New(service.Config{Store: st, Box: box})
	a := service.Actor{Type: "user", ID: 1}
	v, err := svc.CreateVariable(context.Background(), a, service.VariableInput{Name: "SECRET_TOKEN", Kind: "secret", Value: &secretValue})
	if err != nil {
		t.Fatal(err)
	}
	for i, j := range jobs {
		j.Schedule, j.Timezone, j.TimeoutSec, j.Enabled, j.RetryBackoffSec = "* * * * *", "UTC", 600, true, 60
		if i == 0 {
			j.VariableIDs = []int64{v.ID}
		}
		if _, err := svc.CreateJob(context.Background(), a, j); err != nil {
			t.Fatal(err)
		}
	}
}

// openRO opens the database read-only, so it can be read while serve runs.
func openRO(t *testing.T, data string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(data, "croniche.db")+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func runStatus(db *sql.DB, job string) string {
	var s string
	db.QueryRow(`SELECT r.status FROM runs r JOIN jobs j ON j.id=r.job_id WHERE j.name=? ORDER BY r.id DESC LIMIT 1`, job).Scan(&s)
	return s
}

// waitFor polls cond until it holds or timeout passes.
func waitFor(t *testing.T, timeout time.Duration, what string, cond func() bool, procs ...*proc) {
	t.Helper()
	for end := time.Now().Add(timeout); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
		if cond() {
			return
		}
		for _, p := range procs {
			if p.exited() {
				t.Fatalf("process exited while waiting for %s:\n%s", what, p.out)
			}
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

func sleeping(arg string) bool {
	return exec.Command("pgrep", "-f", "^sleep "+arg+"$").Run() == nil
}

type e2eEnv struct {
	bin, data, key, sock string
	runner               *proc
}

func newE2E(t *testing.T) *e2eEnv {
	t.Helper()
	if os.Getenv("CRONICHE_E2E") != "1" {
		t.Skip("set CRONICHE_E2E=1 to run")
	}
	t.Parallel()
	dir := shortDir(t)
	e := &e2eEnv{bin: buildBinary(t), data: filepath.Join(dir, "d"), key: filepath.Join(dir, "secret.key"), sock: filepath.Join(dir, "r.sock")}
	return e
}

func (e *e2eEnv) startRunner(t *testing.T) {
	e.runner = start(t, exec.Command(e.bin, "runner", "-socket", e.sock))
	waitFor(t, 5*time.Second, "runner socket", func() bool { _, err := os.Stat(e.sock); return err == nil }, e.runner)
}

func (e *e2eEnv) startServe(t *testing.T) *proc {
	return start(t, exec.Command(e.bin, "serve", "-data", e.data, "-runner-socket", e.sock, "-key", e.key, "-port", "0"))
}

func TestE2ESchedule(t *testing.T) {
	e := newE2E(t)
	const secretValue = "hunter2-very-secret"
	seedJobs(t, e.data, e.key, secretValue,
		service.JobInput{Name: "echo", Command: `echo "token=$SECRET_TOKEN"`},
		service.JobInput{Name: "sleeper", Command: "exec sleep 300"})
	e.startRunner(t)
	srv := e.startServe(t)
	db := openRO(t, e.data)
	waitFor(t, 75*time.Second, "a successful run and a running sleeper", func() bool {
		return runStatus(db, "echo") == "success" && runStatus(db, "sleeper") == "running"
	}, srv, e.runner)

	srv.stop(syscall.SIGTERM, 15*time.Second)
	if !srv.exited() {
		t.Fatal("serve did not exit")
	}
	waitFor(t, 10*time.Second, "sleep 300 to die", func() bool { return !sleeping("300") })

	var scheduled, started int64
	var logPath string
	if err := db.QueryRow(`SELECT scheduled_at, started_at, log_path FROM runs r JOIN jobs j ON j.id=r.job_id
		WHERE j.name='echo' AND r.status='success'`).Scan(&scheduled, &started, &logPath); err != nil {
		t.Fatal(err)
	}
	if lag := started - scheduled; lag < 0 || lag >= 1000 {
		t.Errorf("run started %d ms after its schedule, want under 1000", lag)
	}
	log, err := os.ReadFile(filepath.Join(e.data, logPath))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(log), secretValue) || !strings.Contains(string(log), "token=***") {
		t.Errorf("log not masked: %q", log)
	}
	if got := runStatus(db, "sleeper"); got != "interrupted" {
		t.Errorf("sleeper after stop = %q, want interrupted", got)
	}

	// reopening keeps the history
	srv = e.startServe(t)
	time.Sleep(time.Second)
	srv.stop(syscall.SIGTERM, 15*time.Second)
	if got := runStatus(db, "sleeper"); got != "interrupted" {
		t.Errorf("sleeper after reopen = %q, want interrupted", got)
	}
}

// A crashed app leaves its run marked running; the runner must still kill the job.
func TestE2ECrash(t *testing.T) {
	e := newE2E(t)
	seedJobs(t, e.data, e.key, "unused-secret", service.JobInput{Name: "sleeper", Command: "exec sleep 302"})
	e.startRunner(t)
	srv := e.startServe(t)
	db := openRO(t, e.data)
	waitFor(t, 75*time.Second, "a running sleeper", func() bool { return runStatus(db, "sleeper") == "running" }, srv, e.runner)

	srv.stop(syscall.SIGKILL, 5*time.Second)
	waitFor(t, 10*time.Second, "sleep 302 to die", func() bool { return !sleeping("302") })
	if got := runStatus(db, "sleeper"); got != "running" {
		t.Fatalf("after a crash the run is %q, want running", got)
	}

	srv = e.startServe(t)
	waitFor(t, 10*time.Second, "the run to be interrupted", func() bool { return runStatus(db, "sleeper") == "interrupted" }, srv)
	srv.stop(syscall.SIGTERM, 15*time.Second)
}

// addr waits for the address serve reports on its "serving" line.
func (p *proc) addr(t *testing.T) string {
	t.Helper()
	var addr string
	waitFor(t, 10*time.Second, "the serving line", func() bool {
		m := httpAddrRE.FindStringSubmatch(p.out.String())
		if m != nil {
			addr = m[1]
		}
		return m != nil
	}, p)
	return addr
}

func (e *e2eEnv) admin(t *testing.T, password string) (string, error) {
	cmd := exec.Command(e.bin, "admin", "-data", e.data, "-username", "admin")
	cmd.Stdin = strings.NewReader(password + "\n")
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// get sends one request with no redirect following; the cookie, if any, is attached by hand.
func get(t *testing.T, addr, path, cookie string) *http.Response {
	t.Helper()
	req, err := http.NewRequest("GET", "http://"+addr+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp
}

func TestE2EAuth(t *testing.T) {
	e := newE2E(t)
	const password = "correct horse 42"
	srv := e.startServe(t)
	srv.addr(t) // wait until it holds the data directory
	if out, err := e.admin(t, password); err == nil || !strings.Contains(out, `stop "croniche serve" first`) {
		t.Fatalf("admin while serving: err %v, output %q", err, out)
	}
	srv.stop(syscall.SIGTERM, 15*time.Second)
	if out, err := e.admin(t, password); err != nil {
		t.Fatalf("admin: %v\n%s", err, out)
	}

	srv = e.startServe(t)
	addr := srv.addr(t)
	for _, path := range []string{"/", "/nope", "/login/../", "//"} {
		if r := get(t, addr, path, ""); r.StatusCode != http.StatusSeeOther || r.Header.Get("Location") != "/login" {
			t.Errorf("GET %s signed out: %d to %q, want 303 to /login", path, r.StatusCode, r.Header.Get("Location"))
		}
	}
	login := func(addr, pw string) *http.Response {
		client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		resp, err := client.PostForm("http://"+addr+"/login", url.Values{"username": {"admin"}, "password": {pw}})
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp
	}
	if r := login(addr, "wrong password 1"); r.StatusCode != http.StatusUnauthorized || len(r.Cookies()) != 0 {
		t.Errorf("wrong password: %d with %d cookies", r.StatusCode, len(r.Cookies()))
	}
	r := login(addr, password)
	if r.StatusCode != http.StatusSeeOther || len(r.Cookies()) != 1 {
		t.Fatalf("login: %d with %d cookies\n%s", r.StatusCode, len(r.Cookies()), srv.out)
	}
	cookie := r.Cookies()[0].Name + "=" + r.Cookies()[0].Value
	if got := get(t, addr, "/", cookie); got.StatusCode != http.StatusOK {
		t.Fatalf("GET / signed in: %d", got.StatusCode)
	}

	// the session survives a restart
	srv.stop(syscall.SIGTERM, 15*time.Second)
	srv = e.startServe(t)
	addr = srv.addr(t)
	if got := get(t, addr, "/", cookie); got.StatusCode != http.StatusOK {
		t.Fatalf("GET / after restart: %d", got.StatusCode)
	}

	// a password reset logs every session out
	srv.stop(syscall.SIGTERM, 15*time.Second)
	if out, err := e.admin(t, "another password 7"); err != nil {
		t.Fatalf("admin reset: %v\n%s", err, out)
	}
	srv = e.startServe(t)
	addr = srv.addr(t)
	if got := get(t, addr, "/", cookie); got.StatusCode != http.StatusSeeOther {
		t.Errorf("old session after reset: %d, want 303", got.StatusCode)
	}
	srv.stop(syscall.SIGTERM, 15*time.Second)
}

// post sends a form like a non-browser client (no Origin, so CrossOriginProtection lets it through).
func post(t *testing.T, addr, path, cookie string, form url.Values) *http.Response {
	t.Helper()
	req, err := http.NewRequest("POST", "http://"+addr+path, strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Cookie", cookie)
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp
}

func getBody(t *testing.T, addr, path, cookie string) string {
	t.Helper()
	req, _ := http.NewRequest("GET", "http://"+addr+path, nil)
	req.Header.Set("Cookie", cookie)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}

func TestE2EWebJobFlow(t *testing.T) {
	e := newE2E(t)
	const secretValue = "s3cr3t-value-for-e2e"
	const token = "123456:ABCDEFGHIJKLMNOPQRSTUVWXYZabcdef_-12"

	var mu sync.Mutex
	var msgs []string
	tg := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		mu.Lock()
		msgs = append(msgs, r.URL.Path+" "+r.PostForm.Get("text"))
		mu.Unlock()
		w.Write([]byte(`{"ok":true}`))
	}))
	defer tg.Close()

	e.startRunner(t)
	first := e.startServe(t)
	first.addr(t)
	first.stop(syscall.SIGTERM, 15*time.Second)
	if out, err := e.admin(t, "correct horse 42"); err != nil {
		t.Fatalf("admin: %v\n%s", err, out)
	}
	srv := start(t, exec.Command(e.bin, "serve", "-data", e.data, "-runner-socket", e.sock, "-key", e.key, "-port", "0", "-telegram-api", tg.URL))
	addr := srv.addr(t)

	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.PostForm("http://"+addr+"/login", url.Values{"username": {"admin"}, "password": {"correct horse 42"}})
	if err != nil || len(resp.Cookies()) != 1 {
		t.Fatalf("login: %v %v", err, resp)
	}
	resp.Body.Close()
	cookie := resp.Cookies()[0].Name + "=" + resp.Cookies()[0].Value

	must := func(r *http.Response, want int, what string) {
		t.Helper()
		if r.StatusCode != want {
			t.Fatalf("%s: %d, want %d\n%s", what, r.StatusCode, want, srv.out)
		}
	}
	must(post(t, addr, "/settings/telegram", cookie, url.Values{"chat_id": {"42"}, "token": {token}}), 303, "save telegram")
	must(post(t, addr, "/variables", cookie, url.Values{"name": {"TOKEN"}, "kind": {"secret"}, "value": {secretValue}}), 303, "create variable")
	db := openRO(t, e.data)
	var varID int
	if err := db.QueryRow(`SELECT id FROM variables WHERE name='TOKEN'`).Scan(&varID); err != nil {
		t.Fatal(err)
	}
	must(post(t, addr, "/jobs", cookie, url.Values{
		"name": {"web-job"}, "schedule": {"0 0 1 1 *"}, "timezone": {"UTC"}, "command": {`echo "$TOKEN" && exit 3`},
		"timeout_sec": {"30"}, "enabled": {"1"}, "variable_id": {strconv.Itoa(varID)},
	}), 303, "create job")
	var jobID int
	if err := db.QueryRow(`SELECT id FROM jobs WHERE name='web-job'`).Scan(&jobID); err != nil {
		t.Fatal(err)
	}
	r := post(t, addr, "/jobs/"+strconv.Itoa(jobID)+"/run", cookie, url.Values{})
	must(r, 303, "run now")
	runPath := r.Header.Get("Location")
	if !strings.HasPrefix(runPath, "/runs/") {
		t.Fatalf("run redirect %q", runPath)
	}
	waitFor(t, 20*time.Second, "run to finish", func() bool { return runStatus(db, "web-job") == "failed" }, srv)

	page := getBody(t, addr, runPath, cookie)
	if !strings.Contains(page, "failed") || !strings.Contains(page, "<dd>3</dd>") {
		t.Errorf("run page lacks failed/exit 3:\n%s", page)
	}
	logs := getBody(t, addr, runPath+"/log", cookie)
	if strings.Contains(page+logs, secretValue) || !strings.Contains(logs, "***") {
		t.Errorf("log not masked:\n%s", logs)
	}

	waitFor(t, 10*time.Second, "telegram message", func() bool { mu.Lock(); defer mu.Unlock(); return len(msgs) > 0 }, srv)
	time.Sleep(time.Second) // a duplicate would land by now
	mu.Lock()
	defer mu.Unlock()
	if len(msgs) != 1 || strings.Contains(msgs[0], secretValue) || !strings.HasPrefix(msgs[0], "/bot"+token+"/sendMessage ") {
		t.Errorf("telegram messages: %q", msgs)
	}
	srv.stop(syscall.SIGTERM, 15*time.Second)
}

func TestE2EHTTPJob(t *testing.T) {
	e := newE2E(t)
	const secretValue = "tok-e2e-http-secret-value"

	var mu sync.Mutex
	var auths []string
	status := http.StatusOK
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method != "POST" || r.URL.Path != "/hook" {
			http.NotFound(w, r)
			return
		}
		auths = append(auths, r.Header.Get("Authorization"))
		w.WriteHeader(status)
		w.Write([]byte("hello from the api"))
	}))
	defer api.Close()

	e.startRunner(t)
	first := e.startServe(t)
	first.addr(t)
	first.stop(syscall.SIGTERM, 15*time.Second)
	if out, err := e.admin(t, "correct horse 42"); err != nil {
		t.Fatalf("admin: %v\n%s", err, out)
	}
	srv := e.startServe(t)
	addr := srv.addr(t)

	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.PostForm("http://"+addr+"/login", url.Values{"username": {"admin"}, "password": {"correct horse 42"}})
	if err != nil || len(resp.Cookies()) != 1 {
		t.Fatalf("login: %v %v", err, resp)
	}
	resp.Body.Close()
	cookie := resp.Cookies()[0].Name + "=" + resp.Cookies()[0].Value
	must := func(r *http.Response, want int, what string) {
		t.Helper()
		if r.StatusCode != want {
			t.Fatalf("%s: %d, want %d\n%s", what, r.StatusCode, want, srv.out)
		}
	}

	must(post(t, addr, "/variables", cookie, url.Values{"name": {"TOK"}, "kind": {"secret"}, "value": {secretValue}}), 303, "create variable")
	db := openRO(t, e.data)
	var varID int
	if err := db.QueryRow(`SELECT id FROM variables WHERE name='TOK'`).Scan(&varID); err != nil {
		t.Fatal(err)
	}
	must(post(t, addr, "/jobs", cookie, url.Values{
		"name": {"http-job"}, "schedule": {"0 0 1 1 *"}, "timezone": {"UTC"}, "kind": {"http"},
		"method": {"POST"}, "url": {"http://${HOST}/hook"}, "headers": {"Authorization: Bearer ${TOK}"},
		"env": {"HOST=" + api.Listener.Addr().String()}, "timeout_sec": {"30"}, "variable_id": {strconv.Itoa(varID)},
	}), 303, "create job")
	var jobID int
	if err := db.QueryRow(`SELECT id FROM jobs WHERE name='http-job'`).Scan(&jobID); err != nil {
		t.Fatal(err)
	}
	runNow := func(want string) string {
		t.Helper()
		r := post(t, addr, "/jobs/"+strconv.Itoa(jobID)+"/run", cookie, url.Values{})
		must(r, 303, "run now")
		runPath := r.Header.Get("Location")
		waitFor(t, 20*time.Second, "run to be "+want, func() bool { return runStatus(db, "http-job") == want }, srv)
		logs := getBody(t, addr, runPath+"/log", cookie)
		if strings.Contains(logs, secretValue) {
			t.Errorf("log holds the secret:\n%s", logs)
		}
		return logs
	}

	logs := runNow("success")
	if !strings.Contains(logs, "> POST http://${HOST}/hook") || !strings.Contains(logs, "< 200") || !strings.Contains(logs, "hello from the api") {
		t.Errorf("success log:\n%s", logs)
	}
	mu.Lock()
	if len(auths) != 1 || auths[0] != "Bearer "+secretValue {
		t.Errorf("api saw Authorization %q", auths)
	}
	status = http.StatusInternalServerError
	mu.Unlock()

	if logs := runNow("failed"); !strings.Contains(logs, "expected 2xx, got 500") {
		t.Errorf("failed log:\n%s", logs)
	}
	srv.stop(syscall.SIGTERM, 15*time.Second)
}

// tokenRE finds the one-time token on the page shown after creating it.
var tokenRE = regexp.MustCompile(`id="token" value="(cnch_[A-Za-z0-9_-]{43})"`)

// createToken makes a token through the web form and reads it from the 200 page.
func createToken(t *testing.T, addr, cookie, scope string) string {
	t.Helper()
	req, _ := http.NewRequest("POST", "http://"+addr+"/tokens", strings.NewReader(url.Values{"name": {scope + " agent"}, "scope": {scope}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Cookie", cookie)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	m := tokenRE.FindSubmatch(b)
	if resp.StatusCode != http.StatusOK || m == nil {
		t.Fatalf("create %s token: %d\n%s", scope, resp.StatusCode, b)
	}
	return string(m[1])
}

type bearer string

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+string(b))
	return http.DefaultTransport.RoundTrip(r)
}

// mcpCall runs a tool and decodes its structured result into out.
func mcpCall(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any, out any) {
	t.Helper()
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	b, _ := json.Marshal(res.StructuredContent)
	if res.IsError {
		t.Fatalf("%s: tool error %v", name, res.Content)
	}
	if err := json.Unmarshal(b, out); err != nil {
		t.Fatalf("%s: %v in %s", name, err, b)
	}
}

// The agent flow of PRD 1.7 against the real binaries: tokens from the web form,
// operate tools, then proposals that a user approves, including one that goes stale.
func TestE2EMCPAgentFlow(t *testing.T) {
	e := newE2E(t)
	e.startRunner(t)
	first := e.startServe(t)
	first.addr(t)
	first.stop(syscall.SIGTERM, 15*time.Second)
	if out, err := e.admin(t, "correct horse 42"); err != nil {
		t.Fatalf("admin: %v\n%s", err, out)
	}
	srv := e.startServe(t)
	addr := srv.addr(t)

	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.PostForm("http://"+addr+"/login", url.Values{"username": {"admin"}, "password": {"correct horse 42"}})
	if err != nil || len(resp.Cookies()) != 1 {
		t.Fatalf("login: %v %v", err, resp)
	}
	resp.Body.Close()
	cookie := resp.Cookies()[0].Name + "=" + resp.Cookies()[0].Value
	must := func(r *http.Response, want int, what string) {
		t.Helper()
		if r.StatusCode != want {
			t.Fatalf("%s: %d, want %d\n%s", what, r.StatusCode, want, srv.out)
		}
	}
	jobForm := func(command string) url.Values {
		return url.Values{"name": {"agent-job"}, "schedule": {"0 0 1 1 *"}, "timezone": {"UTC"}, "command": {command},
			"timeout_sec": {"30"}, "enabled": {"1"}}
	}
	must(post(t, addr, "/jobs", cookie, jobForm("echo from-web-v1")), 303, "create job")

	connect := func(token string) *mcp.ClientSession {
		c := mcp.NewClient(&mcp.Implementation{Name: "e2e", Version: "1"}, nil)
		cs, err := c.Connect(t.Context(), &mcp.StreamableClientTransport{
			Endpoint: "http://" + addr + "/mcp", HTTPClient: &http.Client{Transport: bearer(token)},
			DisableStandaloneSSE: true, MaxRetries: -1,
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { cs.Close() })
		return cs
	}
	operate := connect(createToken(t, addr, cookie, "operate"))
	agent := connect(createToken(t, addr, cookie, "write"))

	var jobs struct {
		Jobs []struct {
			ID   int64  `json:"id"`
			Name string `json:"name"`
		} `json:"jobs"`
	}
	mcpCall(t, agent, "list_jobs", nil, &jobs)
	if len(jobs.Jobs) != 1 || jobs.Jobs[0].Name != "agent-job" {
		t.Fatalf("list_jobs: %+v", jobs)
	}
	id := jobs.Jobs[0].ID
	jobArg := map[string]any{"id": id}

	var en struct{ Enabled bool }
	if mcpCall(t, operate, "disable_job", jobArg, &en); en.Enabled {
		t.Error("disable_job left the job enabled")
	}
	if mcpCall(t, operate, "enable_job", jobArg, &en); !en.Enabled {
		t.Error("enable_job left the job disabled")
	}

	var run struct {
		RunID int64 `json:"run_id"`
	}
	mcpCall(t, operate, "run_job_now", jobArg, &run)
	var runs struct {
		Runs []struct {
			ID     int64  `json:"id"`
			Status string `json:"status"`
		} `json:"runs"`
	}
	waitFor(t, 20*time.Second, "the run to finish", func() bool {
		mcpCall(t, operate, "list_runs", map[string]any{"job_id": id}, &runs)
		return len(runs.Runs) == 1 && runs.Runs[0].ID == run.RunID && runs.Runs[0].Status == "success"
	}, srv)
	var log struct{ Log string }
	if mcpCall(t, operate, "get_run_log", map[string]any{"run_id": run.RunID}, &log); !strings.Contains(log.Log, "from-web-v1") {
		t.Errorf("get_run_log: %q", log.Log)
	}

	// an operate token cannot propose changes
	res, err := operate.CallTool(t.Context(), &mcp.CallToolParams{Name: "update_job", Arguments: map[string]any{"id": id, "command": "echo nope"}})
	if err == nil && !res.IsError {
		t.Error("update_job with an operate token succeeded")
	}

	var change struct {
		ChangeID int64  `json:"change_id"`
		Status   string `json:"status"`
	}
	var status struct{ Status string }
	var job struct{ Command string }
	mcpCall(t, agent, "update_job", map[string]any{"id": id, "command": "echo from-agent"}, &change)
	if change.Status != "pending" {
		t.Fatalf("update_job: %+v", change)
	}
	changePath := "/changes/" + strconv.FormatInt(change.ChangeID, 10)
	if page := getBody(t, addr, changePath, cookie); !strings.Contains(page, "echo from-agent") {
		t.Errorf("change page lacks the proposed command:\n%s", page)
	}
	if mcpCall(t, agent, "get_job", jobArg, &job); job.Command != "echo from-web-v1" {
		t.Errorf("job changed before approval: %q", job.Command)
	}
	r := post(t, addr, changePath+"/approve", cookie, url.Values{})
	must(r, 303, "approve")
	if mcpCall(t, agent, "get_change", map[string]any{"id": change.ChangeID}, &status); status.Status != "approved" {
		t.Errorf("get_change after approve: %q", status.Status)
	}
	if mcpCall(t, agent, "get_job", jobArg, &job); job.Command != "echo from-agent" {
		t.Errorf("get_job after approve: %q", job.Command)
	}

	// a proposal goes stale when the job is edited on the web before approval
	mcpCall(t, agent, "update_job", map[string]any{"id": id, "command": "echo stale-proposal"}, &change)
	changePath = "/changes/" + strconv.FormatInt(change.ChangeID, 10)
	must(post(t, addr, "/jobs/"+strconv.FormatInt(id, 10), cookie, jobForm("echo from-web-v2")), 303, "edit job")
	r = post(t, addr, changePath+"/approve", cookie, url.Values{})
	if must(r, 303, "approve stale"); r.Header.Get("Location") != changePath {
		t.Errorf("stale approve redirects to %q, want %q", r.Header.Get("Location"), changePath)
	}
	if mcpCall(t, agent, "get_change", map[string]any{"id": change.ChangeID}, &status); status.Status != "stale" {
		t.Errorf("get_change after stale approve: %q", status.Status)
	}
	if mcpCall(t, agent, "get_job", jobArg, &job); job.Command != "echo from-web-v2" {
		t.Errorf("get_job after stale approve: %q", job.Command)
	}

	// revoking the token on the web cuts the agent off
	m := regexp.MustCompile(`action="/tokens/(\d+)/revoke" data-confirm="Revoke token write agent\?`).FindStringSubmatch(getBody(t, addr, "/tokens", cookie))
	if m == nil {
		t.Fatal("no revoke form for the write agent token")
	}
	must(post(t, addr, "/tokens/"+m[1]+"/revoke", cookie, url.Values{}), 303, "revoke token")
	if res, err := agent.CallTool(t.Context(), &mcp.CallToolParams{Name: "list_jobs"}); err == nil && !res.IsError {
		t.Error("list_jobs with a revoked token succeeded")
	}
	srv.stop(syscall.SIGTERM, 15*time.Second)
}

// Stopping a run from the web UI kills its process and records it as interrupted.
func TestE2EStopRun(t *testing.T) {
	e := newE2E(t)
	e.startRunner(t)
	first := e.startServe(t)
	first.addr(t)
	first.stop(syscall.SIGTERM, 15*time.Second)
	if out, err := e.admin(t, "correct horse 42"); err != nil {
		t.Fatalf("admin: %v\n%s", err, out)
	}
	srv := e.startServe(t)
	addr := srv.addr(t)

	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.PostForm("http://"+addr+"/login", url.Values{"username": {"admin"}, "password": {"correct horse 42"}})
	if err != nil || len(resp.Cookies()) != 1 {
		t.Fatalf("login: %v %v", err, resp)
	}
	resp.Body.Close()
	cookie := resp.Cookies()[0].Name + "=" + resp.Cookies()[0].Value
	must := func(r *http.Response, want int, what string) {
		t.Helper()
		if r.StatusCode != want {
			t.Fatalf("%s: %d, want %d\n%s", what, r.StatusCode, want, srv.out)
		}
	}
	must(post(t, addr, "/jobs", cookie, url.Values{"name": {"stopper"}, "schedule": {"0 0 1 1 *"}, "timezone": {"UTC"},
		"command": {"sleep 60"}, "timeout_sec": {"120"}, "enabled": {"1"}, "retry_max": {"2"}}), 303, "create job")
	db := openRO(t, e.data)
	var jobID int
	if err := db.QueryRow(`SELECT id FROM jobs WHERE name='stopper'`).Scan(&jobID); err != nil {
		t.Fatal(err)
	}
	r := post(t, addr, "/jobs/"+strconv.Itoa(jobID)+"/run", cookie, url.Values{})
	must(r, 303, "run now")
	runPath := r.Header.Get("Location")
	waitFor(t, 10*time.Second, "sleep 60 to start", func() bool { return sleeping("60") }, srv)
	if page := getBody(t, addr, runPath, cookie); !strings.Contains(page, `action="`+runPath+`/stop"`) {
		t.Fatalf("run page lacks Stop:\n%s", page)
	}

	begin := time.Now()
	r = post(t, addr, runPath+"/stop", cookie, url.Values{})
	must(r, 303, "stop")
	if loc := r.Header.Get("Location"); loc != runPath {
		t.Errorf("stop redirect %q", loc)
	}
	waitFor(t, 3*time.Second, "the run to be interrupted", func() bool { return runStatus(db, "stopper") == "interrupted" }, srv)
	waitFor(t, 3*time.Second, "sleep 60 to die", func() bool { return !sleeping("60") })
	if d := time.Since(begin); d > 3*time.Second {
		t.Errorf("stop took %v", d)
	}
	var reason string
	var n int
	db.QueryRow(`SELECT reason FROM runs WHERE job_id=? ORDER BY id DESC LIMIT 1`, jobID).Scan(&reason)
	db.QueryRow(`SELECT COUNT(*) FROM runs WHERE job_id=?`, jobID).Scan(&n)
	if reason != "stopped by user" || n != 1 {
		t.Errorf("reason %q, runs %d", reason, n)
	}
	if page := getBody(t, addr, runPath, cookie); strings.Contains(page, `action="`+runPath+`/stop"`) {
		t.Error("finished run still shows Stop")
	}

	// A job that ignores SIGTERM shows as stopping until the runner kills it.
	must(post(t, addr, "/jobs", cookie, url.Values{"name": {"stubborn"}, "schedule": {"0 0 1 1 *"}, "timezone": {"UTC"},
		"command": {"trap '' TERM; sleep 61"}, "timeout_sec": {"120"}, "enabled": {"1"}}), 303, "create stubborn job")
	if err := db.QueryRow(`SELECT id FROM jobs WHERE name='stubborn'`).Scan(&jobID); err != nil {
		t.Fatal(err)
	}
	r = post(t, addr, "/jobs/"+strconv.Itoa(jobID)+"/run", cookie, url.Values{})
	must(r, 303, "run stubborn")
	runPath = r.Header.Get("Location")
	waitFor(t, 10*time.Second, "sleep 61 to start", func() bool { return sleeping("61") }, srv)
	begin = time.Now()
	go func() { // the stop waits up to 5 seconds for the run to end
		req, _ := http.NewRequest("POST", "http://"+addr+runPath+"/stop", strings.NewReader(""))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Cookie", cookie)
		if resp, err := client.Do(req); err == nil {
			resp.Body.Close()
		}
	}()
	waitFor(t, 3*time.Second, "the run page to show stopping", func() bool {
		page := getBody(t, addr, runPath, cookie)
		return strings.Contains(page, ">stopping</span>") && strings.Contains(page, `data-refresh="5"`)
	}, srv)
	if !sleeping("61") {
		t.Error("stubborn job died before its grace ended")
	}
	waitFor(t, 10*time.Second, "the stubborn run to be interrupted", func() bool { return runStatus(db, "stubborn") == "interrupted" }, srv)
	if d := time.Since(begin); d < 4*time.Second || sleeping("61") {
		t.Errorf("stubborn run recorded after %v, process alive: %v", d, sleeping("61"))
	}

	// Shutdown waits for a stubborn job, well within systemd's TimeoutStopSec=15.
	r = post(t, addr, "/jobs/"+strconv.Itoa(jobID)+"/run", cookie, url.Values{})
	must(r, 303, "run stubborn again")
	waitFor(t, 10*time.Second, "sleep 61 to start again", func() bool { return sleeping("61") }, srv)
	begin = time.Now()
	srv.stop(syscall.SIGTERM, 15*time.Second)
	if d := time.Since(begin); !srv.exited() || d > 10*time.Second {
		t.Errorf("serve took %v to exit with a stubborn job", d)
	}
	if sleeping("61") || runStatus(db, "stubborn") != "interrupted" {
		t.Errorf("after shutdown: sleeping %v, status %q", sleeping("61"), runStatus(db, "stubborn"))
	}
	t.Logf("shutdown with a stubborn job took %v", time.Since(begin))
}
