package main

import (
	"bytes"
	"context"
	"database/sql"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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
	out  *bytes.Buffer
	done chan error
}

func start(t *testing.T, cmd *exec.Cmd) *proc {
	t.Helper()
	p := &proc{cmd: cmd, out: &bytes.Buffer{}, done: make(chan error, 1)}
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
	return start(t, exec.Command(e.bin, "serve", "-data", e.data, "-runner-socket", e.sock, "-key", e.key))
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
