package main

import (
	"context"
	"database/sql"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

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
		j.Schedule, j.Timezone, j.TimeoutSec, j.Enabled = "* * * * *", "UTC", 600, true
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
