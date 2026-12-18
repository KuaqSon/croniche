package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KuaqSon/croniche/apps/croniche/internal/service"
	"github.com/KuaqSon/croniche/apps/croniche/internal/store"
)

// shortDir returns a temp dir with a short path: unix socket paths are limited to about 104 bytes.
func shortDir(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("", "cr")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	return d
}

func TestBadCommandLines(t *testing.T) {
	for _, args := range [][]string{
		nil, {"bogus"}, {"serve"}, {"serve", "-data", "d"}, {"serve", "-runner-socket", "s"},
		{"serve", "-data", "d", "-runner-socket", "s", "-nope"}, {"serve", "-data", "d", "-runner-socket", "s", "extra"},
		{"runner", "-nope"}, {"runner", "extra"}, {"-h"}, {"admin"}, {"admin", "-data", "d"},
		{"serve", "-data", "d", "-runner-socket", "s", "-port", "65536"}, {"serve", "-data", "d", "-runner-socket", "s", "-port", "-1"},
	} {
		var out bytes.Buffer
		if code := run(context.Background(), args, os.Stdin, &out, &out); code == 0 || !strings.Contains(out.String(), "usage:") {
			t.Errorf("%q: exit %d, stderr %q; want non-zero with usage", args, code, out.String())
		}
	}
	var out bytes.Buffer
	run(context.Background(), []string{"bogus"}, os.Stdin, &out, &out)
	if !strings.HasPrefix(out.String(), `croniche: unknown command "bogus"`) {
		t.Errorf("stderr %q does not start with the reason", out.String())
	}
}

func TestListenSocket(t *testing.T) {
	dir := shortDir(t)
	path := filepath.Join(dir, "r.sock")

	// a stale socket file (nothing answers) is replaced, and is 0600 straight away
	old := net.ListenConfig{}
	l0, err := old.Listen(context.Background(), "unix", path)
	if err != nil {
		t.Fatal(err)
	}
	l0.(*net.UnixListener).SetUnlinkOnClose(false)
	l0.Close()
	l, err := listenSocket(path)
	if err != nil {
		t.Fatalf("stale socket: %v", err)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Errorf("socket mode %v, want 0600", fi.Mode().Perm())
	}

	// a live runner is never displaced
	if _, err := listenSocket(path); err == nil || !strings.Contains(err.Error(), "already listening") {
		t.Errorf("live socket: err = %v", err)
	}
	if c, err := net.Dial("unix", path); err != nil {
		t.Errorf("live runner no longer answers: %v", err)
	} else {
		c.Close()
	}
	l.Close()

	// a regular file is never removed
	file := filepath.Join(dir, "f")
	os.WriteFile(file, []byte("x"), 0o600)
	if _, err := listenSocket(file); err == nil || !strings.Contains(err.Error(), "not a socket") {
		t.Errorf("regular file: err = %v", err)
	}
	if _, err := os.Stat(file); err != nil {
		t.Errorf("regular file was removed: %v", err)
	}
}

func TestSystemdListenerNeedsMatchingEnv(t *testing.T) {
	t.Setenv("LISTEN_PID", "1")
	t.Setenv("LISTEN_FDS", "1")
	if _, err := systemdListener(); err == nil {
		t.Fatal("foreign LISTEN_PID accepted")
	}
	if os.Getenv("LISTEN_PID") != "" || os.Getenv("LISTEN_FDS") != "" {
		t.Error("LISTEN_* not cleared")
	}
}

func TestServeRefusesToReplaceMissingKey(t *testing.T) {
	data := shortDir(t)
	key := filepath.Join(t.TempDir(), "secret.key")
	secretValue := "s3cr3t-value"
	st, err := store.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	box, err := openBox(st.DB, key) // no secret yet: the key is created
	if err != nil {
		t.Fatal(err)
	}
	svc := service.New(service.Config{Store: st, Box: box})
	if _, err := svc.CreateVariable(context.Background(), service.Actor{Type: "user", ID: 1},
		service.VariableInput{Name: "TOKEN", Kind: "secret", Value: &secretValue}); err != nil {
		t.Fatal(err)
	}
	st.Close()
	os.Remove(key)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err = serve(ctx, serveConfig{dataDir: data, runnerSocket: filepath.Join(data, "r.sock"), keyPath: key})
	if err == nil || !strings.Contains(err.Error(), "refusing to create") {
		t.Fatalf("err = %v, want refusal", err)
	}
	if _, err := os.Stat(key); !os.IsNotExist(err) {
		t.Errorf("a new key was created: %v", err)
	}
}

// logBuf collects log lines; it is safe to read while serve writes.
type logBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

var httpAddrRE = regexp.MustCompile(`http=(127\.0\.0\.1:\d+)`)

// testServe starts serve on a free port and returns the address it reports.
func testServe(t *testing.T, data string) (addr string, log *logBuf, stop func() error) {
	t.Helper()
	log = &logBuf{}
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(log, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- serve(ctx, serveConfig{dataDir: data, runnerSocket: filepath.Join(data, "r.sock"), keyPath: filepath.Join(data, "secret.key")})
	}()
	stop = func() error {
		cancel()
		select {
		case err := <-done:
			return err
		case <-time.After(15 * time.Second):
			return fmt.Errorf("serve did not stop; log:\n%s", log)
		}
	}
	t.Cleanup(func() { cancel() })
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if m := httpAddrRE.FindStringSubmatch(log.String()); m != nil {
			return m[1], log, stop
		}
		select {
		case err := <-done:
			t.Fatalf("serve exited early: %v", err)
		default:
		}
	}
	t.Fatalf("serve did not report an address; log:\n%s", log)
	return
}

// rawDB opens the database directly, for seeding while serve is stopped or reading while it runs.
func rawDB(t *testing.T, data string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(data, "croniche.db")+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func seedBareJob(t *testing.T, data, name string) {
	t.Helper()
	st, err := store.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	_, err = service.New(service.Config{Store: st}).CreateJob(context.Background(), service.Actor{Type: "user", ID: 1},
		service.JobInput{Name: name, Schedule: "* * * * *", Timezone: "UTC", Command: "true", TimeoutSec: 60, Enabled: true, RetryBackoffSec: 60})
	if err != nil {
		t.Fatal(err)
	}
}

func TestServePortInUse(t *testing.T) {
	data := shortDir(t)
	seedBareJob(t, data, "due")
	st, err := store.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	if _, err := st.DB.Exec(`UPDATE jobs SET last_scheduled_at=?`, now-10*60_000); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB.Exec(`INSERT INTO runs (job_id,trigger,started_at,status) VALUES (1,'manual',?,'running')`, now-1000); err != nil {
		t.Fatal(err)
	}
	st.Close()

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	port := l.Addr().(*net.TCPAddr).Port
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	err = serve(ctx, serveConfig{dataDir: data, runnerSocket: filepath.Join(data, "r.sock"), keyPath: filepath.Join(data, "secret.key"), port: port})
	if err == nil || !strings.Contains(err.Error(), fmt.Sprint(port)) {
		t.Fatalf("err = %v, want one naming port %d", err, port)
	}
	db := rawDB(t, data)
	var n int
	var status string
	if err := db.QueryRow(`SELECT count(*), min(status) FROM runs`).Scan(&n, &status); err != nil {
		t.Fatal(err)
	}
	if n != 1 || status != "running" {
		t.Errorf("runs: %d rows, status %q; want the one untouched running row", n, status)
	}
}

func TestServeHTTP(t *testing.T) {
	data := shortDir(t)
	addr, _, stop := testServe(t, data)
	if h, _, _ := net.SplitHostPort(addr); h != "127.0.0.1" {
		t.Fatalf("listens on %q", addr)
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Get("http://" + addr + "/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/login" {
		t.Errorf("GET /: %d to %q, want 303 to /login", resp.StatusCode, resp.Header.Get("Location"))
	}
	// an idle keep-alive connection must not hold the shutdown or the port
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	fmt.Fprintf(conn, "GET /login HTTP/1.1\r\nHost: x\r\n\r\n")
	conn.Read(make([]byte, 64))

	if err := stop(); err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("port not released: %v", err)
	}
	l.Close()
	if _, err := store.Open(data); err != nil { // the lock was released
		t.Fatal(err)
	}
}

func TestServeWiring(t *testing.T) {
	data := shortDir(t)
	seedBareJob(t, data, "missed")
	seedBareJob(t, data, "broken")
	st, err := store.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	old := now - 90*24*3600_000
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`UPDATE jobs SET last_scheduled_at=? WHERE name='missed'`, []any{now - 10*60_000}},
		{`UPDATE jobs SET schedule='not a schedule' WHERE name='broken'`, nil},
		{`INSERT INTO runs (job_id,trigger,started_at,finished_at,exit_code,status) VALUES (1,'manual',?,?,0,'success')`, []any{old, old + 1000}},
	} {
		if _, err := st.DB.Exec(q.sql, q.args...); err != nil {
			t.Fatal(err)
		}
	}
	st.Close()

	_, log, stop := testServe(t, data)
	db := rawDB(t, data)
	count := func(q string) (n int) {
		if err := db.QueryRow(q).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return
	}
	for end := time.Now().Add(10 * time.Second); count(`SELECT count(*) FROM runs WHERE status='success'`) != 0 && time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
	}
	if n := count(`SELECT count(*) FROM runs WHERE status='success'`); n != 0 {
		t.Errorf("the expired run was not cleaned up")
	}
	if n := count(`SELECT count(*) FROM runs WHERE status='missed'`); n != 1 {
		t.Errorf("%d missed rows, want 1", n)
	}
	if !strings.Contains(log.String(), "job not scheduled") || !strings.Contains(log.String(), `no account yet: stop serve and run \"croniche admin\"`) { // the text handler quotes the message
		t.Errorf("log lacks the expected warnings:\n%s", log)
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}

// A handler panic reaches the log that main configures (text handler, default level).
func TestHTTPServerErrorsAreLogged(t *testing.T) {
	log := &logBuf{}
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(log, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := newHTTPServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("boom-marker") }))
	go srv.Serve(ln)
	defer srv.Close()
	if resp, err := http.Get("http://" + ln.Addr().String() + "/"); err == nil {
		resp.Body.Close()
	}
	for end := time.Now().Add(5 * time.Second); !strings.Contains(log.String(), "boom-marker") && time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
	}
	if !strings.Contains(log.String(), "boom-marker") {
		t.Errorf("handler panic not logged:\n%s", log)
	}
}

// A handler still running when the shutdown timeout ends must finish before
// stop returns, because serve closes the database right after.
func TestShutdownClosesHandlersBeforeDB(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	dbErr := make(chan error, 1)
	srv := newHTTPServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		close(started)
		time.Sleep(300 * time.Millisecond) // a slow handler that ignores its context
		_, err := st.DB.Exec(`SELECT 1`)
		dbErr <- err
	}))
	go srv.Serve(ln)
	go func() {
		if resp, err := http.Get("http://" + ln.Addr().String() + "/"); err == nil {
			resp.Body.Close()
		}
	}()
	<-started
	srv.stop(50 * time.Millisecond)
	st.Close()
	select {
	case err := <-dbErr:
		if err != nil {
			t.Fatalf("handler hit the closed database: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("handler never finished")
	}
}

func TestOpenBoxRefusesNewKeyWithTelegramToken(t *testing.T) {
	key := filepath.Join(t.TempDir(), "secret.key")
	st, err := store.Open(shortDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	box, err := openBox(st.DB, key)
	if err != nil {
		t.Fatal(err)
	}
	svc := service.New(service.Config{Store: st, Box: box})
	token := "123456:ABCdefGHIjklMNOpqrSTUvwxYZ0123456789"
	if err := svc.UpdateTelegram(context.Background(), service.Actor{Type: "user", ID: 1}, "-100123", &token); err != nil {
		t.Fatal(err)
	}
	os.Remove(key)
	if _, err := openBox(st.DB, key); err == nil || !strings.Contains(err.Error(), "refusing to create") {
		t.Fatalf("err = %v, want refusal", err)
	}
	if _, err := os.Stat(key); !os.IsNotExist(err) {
		t.Errorf("a new key was created: %v", err)
	}
}

func TestServeRefusesForeignDataDir(t *testing.T) {
	data := shortDir(t)
	old := geteuid
	geteuid = func() int { return os.Geteuid() + 1 }
	t.Cleanup(func() { geteuid = old })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := serve(ctx, serveConfig{dataDir: data, runnerSocket: filepath.Join(data, "r.sock"), keyPath: filepath.Join(data, "secret.key")})
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("owned by uid %d", os.Geteuid())) {
		t.Fatalf("err = %v, want the owner's uid", err)
	}
	if entries, _ := os.ReadDir(data); len(entries) != 0 {
		t.Errorf("serve created %d files", len(entries))
	}
}

func TestVersionCommand(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := run(context.Background(), []string{"version"}, os.Stdin, &out, &errOut); code != 0 {
		t.Fatalf("exit %d, stderr %q", code, errOut.String())
	}
	if s := out.String(); !strings.HasPrefix(s, "croniche ") || strings.Count(s, "\n") != 1 || !strings.HasSuffix(s, "\n") {
		t.Fatalf("output %q, want one line", s)
	}
	if code := run(context.Background(), []string{"version", "extra"}, os.Stdin, &out, &errOut); code != 2 {
		t.Errorf("extra argument: exit %d", code)
	}
}

func TestServeStopsDuringStartup(t *testing.T) {
	data := shortDir(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // the signal arrives before serve listens
	done := make(chan error, 1)
	go func() {
		done <- serve(ctx, serveConfig{dataDir: data, runnerSocket: filepath.Join(data, "r.sock"), keyPath: filepath.Join(data, "secret.key")})
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("err = %v, want a clean stop", err)
		}
	case <-time.After(time.Second):
		t.Fatal("serve did not stop within 1s")
	}
}

func TestServeCreatesMissingDataDir(t *testing.T) {
	data := filepath.Join(shortDir(t), "d")
	_, _, stop := testServe(t, data)
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(data); err != nil || !fi.IsDir() {
		t.Fatalf("data directory not created: %v", err)
	}
}

func TestStartupErrKeepsRealFailures(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := startupErr(ctx, "step", fmt.Errorf("wrapped: %w", context.Canceled)); err != nil {
		t.Errorf("cancelled step: %v", err)
	}
	if err := startupErr(ctx, "step", errors.New("disk full")); err == nil || !strings.Contains(err.Error(), "step: disk full") {
		t.Errorf("real failure during shutdown: %v", err)
	}
}
