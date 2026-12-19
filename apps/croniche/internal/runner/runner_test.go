package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func tempDir(t *testing.T) string {
	dir, err := os.MkdirTemp("", "cr") // short path: unix socket paths are limited to ~104 bytes
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

func listen(t *testing.T) (net.Listener, string) {
	sock := filepath.Join(tempDir(t), "s")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	return l, sock
}

// startServer serves until the test ends; stopping the server kills any job left behind.
func startServer(t *testing.T) Client {
	l, sock := listen(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, l) }()
	t.Cleanup(func() { cancel(); <-done })
	return Client{Socket: sock}
}

func run(t *testing.T, c Client, req Request) (string, Result) {
	t.Helper()
	if req.TimeoutSec == 0 {
		req.TimeoutSec = 30
	}
	var buf bytes.Buffer
	res, err := c.Run(context.Background(), req, &buf)
	if err != nil {
		t.Fatal(err)
	}
	return buf.String(), res
}

func alive(pid int) bool {
	if syscall.Kill(pid, 0) == syscall.ESRCH {
		return false
	}
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return true
	}
	// an orphaned zombie that nobody reaps (pid 1 in a container) is dead for our purposes
	i := bytes.LastIndexByte(b, ')')
	return i < 0 || i+2 >= len(b) || b[i+2] != 'Z'
}

func waitDead(t *testing.T, pid int, within time.Duration) {
	t.Helper()
	t.Cleanup(func() { syscall.Kill(pid, syscall.SIGKILL) })
	for end := time.Now().Add(within); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if !alive(pid) {
			return
		}
	}
	t.Fatalf("process %d still alive after %v", pid, within)
}

func parsePID(t *testing.T, s string) int {
	t.Helper()
	pid, err := strconv.Atoi(strings.TrimSpace(strings.SplitN(s, "\n", 2)[0]))
	if err != nil {
		t.Fatalf("no pid in %q", s)
	}
	t.Cleanup(func() { syscall.Kill(pid, syscall.SIGKILL) })
	return pid
}

func readPID(t *testing.T, path string) int {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if b, err := os.ReadFile(path); err == nil && bytes.HasSuffix(b, []byte("\n")) {
			return parsePID(t, string(b))
		}
	}
	t.Fatal("job never wrote its pid")
	return 0
}

type countWriter int

func (c *countWriter) Write(p []byte) (int, error) { *c += countWriter(len(p)); return len(p), nil }

func TestRunOutputAndExit(t *testing.T) {
	out, res := run(t, startServer(t), Request{Command: "echo out; echo err >&2; exit 3"})
	if !strings.Contains(out, "out\n") || !strings.Contains(out, "err\n") || res.ExitCode != 3 {
		t.Fatalf("out=%q res=%+v", out, res)
	}
}

func TestRunEnv(t *testing.T) {
	t.Setenv("LISTEN_FDS", "2")
	t.Setenv("RUNNER_ONLY", "x")
	out, _ := run(t, startServer(t), Request{Command: "env", Env: map[string]string{"A": "1"}})
	env := map[string]string{}
	for _, l := range strings.Split(out, "\n") {
		if k, v, ok := strings.Cut(l, "="); ok {
			env[k] = v
		}
	}
	if env["A"] != "1" || env["PATH"] == "" || env["HOME"] == "" {
		t.Fatalf("missing vars: %q", out)
	}
	for _, k := range []string{"LISTEN_FDS", "RUNNER_ONLY"} {
		if _, ok := env[k]; ok {
			t.Fatalf("%s leaked into the job", k)
		}
	}
}

func TestRunWorkdir(t *testing.T) {
	c := startServer(t)
	dir, _ := filepath.EvalSymlinks(tempDir(t))
	out, res := run(t, c, Request{Command: "pwd -P", Workdir: dir})
	if strings.TrimSpace(out) != dir || res.Error != "" {
		t.Fatalf("out=%q res=%+v", out, res)
	}
	_, res = run(t, c, Request{Command: "true", Workdir: filepath.Join(dir, "missing")})
	if res.Error == "" {
		t.Fatal("expected an error for a missing workdir")
	}
}

func TestSignalExitCode(t *testing.T) {
	_, res := run(t, startServer(t), Request{Command: "kill -9 $$"})
	if res.ExitCode != 128+9 {
		t.Fatalf("res=%+v", res)
	}
}

func TestTimeoutKillsGroup(t *testing.T) {
	out, res := run(t, startServer(t), Request{Command: "sleep 60 & echo $!; wait", TimeoutSec: 1})
	if !res.TimedOut {
		t.Fatalf("res=%+v", res)
	}
	waitDead(t, parsePID(t, out), 2*time.Second)
}

func TestTimeoutEscalates(t *testing.T) {
	start := time.Now()
	_, res := run(t, startServer(t), Request{Command: "trap '' TERM; while :; do sleep 1; done", TimeoutSec: 1})
	if d := time.Since(start); !res.TimedOut || d < 5*time.Second || d > 8*time.Second {
		t.Fatalf("timed out=%v after %v", res.TimedOut, d)
	}
}

func TestTimeoutKeepsForwardingDuringGrace(t *testing.T) {
	// the outer shell dies on TERM at once; its child traps it and cleans up for a second
	cmd := "( trap 'sleep 1; echo cleaned; exit 0' TERM; sleep 60 & wait ) & wait"
	out, res := run(t, startServer(t), Request{Command: cmd, TimeoutSec: 1})
	if !res.TimedOut || !strings.Contains(out, "cleaned\n") {
		t.Fatalf("out=%q res=%+v", out, res)
	}
}

func TestTimeoutWithStalledClient(t *testing.T) {
	c := startServer(t)
	pidFile := filepath.Join(tempDir(t), "pid")
	conn, err := net.Dial("unix", c.Socket)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	req := Request{Command: "echo $$ > " + pidFile + "; exec yes", TimeoutSec: 1}
	if err := json.NewEncoder(conn).Encode(req); err != nil {
		t.Fatal(err)
	}
	// never read: output backs up in the pipe and the socket
	waitDead(t, readPID(t, pidFile), 5*time.Second)
}

func TestBackgroundChildDoesNotHang(t *testing.T) {
	start := time.Now()
	out, res := run(t, startServer(t), Request{Command: "sleep 60 & echo done"})
	if d := time.Since(start); d > 3*time.Second || res.ExitCode != 0 || out != "done\n" {
		t.Fatalf("out=%q res=%+v after %v", out, res, d)
	}
}

func TestDisconnectKillsJob(t *testing.T) {
	c := startServer(t)
	pidFile := filepath.Join(tempDir(t), "pid")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errc := make(chan error, 1)
	go func() {
		_, err := c.Run(ctx, Request{Command: "echo $$ > " + pidFile + "; sleep 60 & wait", TimeoutSec: 60}, &bytes.Buffer{})
		errc <- err
	}()
	pid := readPID(t, pidFile)
	cancel()
	if err := <-errc; !errors.Is(err, context.Canceled) || errors.Is(err, ErrLost) {
		t.Fatalf("err=%v", err)
	}
	waitDead(t, pid, 7*time.Second)
}

func TestCancelWaitsForJobToExit(t *testing.T) {
	c := startServer(t)
	pidFile := filepath.Join(tempDir(t), "pid")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errc := make(chan error, 1)
	go func() {
		_, err := c.Run(ctx, Request{Command: "trap '' TERM; echo $$ > " + pidFile + "; sleep 60", TimeoutSec: 60}, &bytes.Buffer{})
		errc <- err
	}()
	pid := readPID(t, pidFile)
	start := time.Now()
	cancel()
	err := <-errc
	if d := time.Since(start); !errors.Is(err, context.Canceled) || d < 4*time.Second || d > 7*time.Second {
		t.Fatalf("err=%v after %v", err, d)
	}
	if alive(pid) {
		t.Fatal("Run returned while the job was still alive")
	}
}

func TestServeShutdownStopsJobs(t *testing.T) {
	l, sock := listen(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	served := make(chan error, 1)
	go func() { served <- Serve(ctx, l) }()
	pidFile := filepath.Join(tempDir(t), "pid")
	ran := make(chan struct{})
	go func() {
		Client{Socket: sock}.Run(context.Background(), Request{Command: "echo $$ > " + pidFile + "; sleep 60", TimeoutSec: 60}, &bytes.Buffer{})
		close(ran)
	}()
	pid := readPID(t, pidFile)
	cancel()
	select {
	case <-served:
	case <-time.After(8 * time.Second):
		t.Fatal("Serve did not return")
	}
	if alive(pid) {
		t.Fatal("job survived shutdown")
	}
	<-ran
}

func TestUnavailableAndLost(t *testing.T) {
	_, err := Client{Socket: filepath.Join(tempDir(t), "none")}.Run(context.Background(), Request{Command: "true"}, &bytes.Buffer{})
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("err=%v", err)
	}

	l, sock := listen(t)
	defer l.Close()
	go func() {
		conn, err := l.Accept()
		if err != nil {
			return
		}
		json.NewDecoder(conn).Decode(&Request{})
		conn.Write([]byte(`{"output":"aGk="}` + "\n"))
		conn.Close()
	}()
	var buf bytes.Buffer
	_, err = Client{Socket: sock}.Run(context.Background(), Request{Command: "true"}, &buf)
	if !errors.Is(err, ErrLost) || buf.String() != "hi" {
		t.Fatalf("err=%v out=%q", err, buf.String())
	}
}

func TestMalformedRequest(t *testing.T) {
	c := startServer(t)
	for _, bad := range []string{"not json\n", `{"command":5}` + "\n", "{"} {
		conn, err := net.Dial("unix", c.Socket)
		if err != nil {
			t.Fatal(err)
		}
		conn.Write([]byte(bad))
		conn.(*net.UnixConn).CloseWrite()
		var m message
		if err := json.NewDecoder(conn).Decode(&m); err != nil || m.Result == nil || m.Result.Error == "" {
			t.Fatalf("%q: m=%+v err=%v", bad, m, err)
		}
		conn.Close()
	}
	if out, _ := run(t, c, Request{Command: "echo alive"}); out != "alive\n" {
		t.Fatalf("server broken after bad requests: %q", out)
	}
}

func TestWriteFailureStopsJob(t *testing.T) {
	done := make(chan Result, 1)
	go func() {
		res, _ := execute(context.Background(), Request{Command: "exec yes"}, func([]byte) error { return errors.New("closed") }, func() {})
		done <- res
	}()
	select {
	case <-done:
	case <-time.After(7 * time.Second):
		t.Fatal("job kept running after a write failure")
	}
}

func TestLargeOutput(t *testing.T) {
	var n countWriter
	res, err := startServer(t).Run(context.Background(), Request{Command: "head -c 52428800 /dev/zero", TimeoutSec: 60}, &n)
	if err != nil || res.ExitCode != 0 || n != 50<<20 {
		t.Fatalf("n=%d res=%+v err=%v", n, res, err)
	}
}

func openFDs() int {
	e, _ := os.ReadDir("/dev/fd")
	return len(e)
}

func TestNoLeaks(t *testing.T) {
	c := startServer(t)
	run(t, c, Request{Command: "true"})
	time.Sleep(200 * time.Millisecond)
	fds, gs := openFDs(), runtime.NumGoroutine()
	for range 30 {
		run(t, c, Request{Command: "echo x; sleep 60 & exit 0", TimeoutSec: 1})
	}
	for end := time.Now().Add(3 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		f, g := openFDs(), runtime.NumGoroutine()
		if f <= fds && g <= gs {
			return
		}
		if time.Now().After(end) {
			t.Fatalf("fds %d -> %d, goroutines %d -> %d", fds, f, gs, g)
		}
	}
}

type slowWriter struct {
	countWriter
	delay time.Duration
	slept bool
}

func (w *slowWriter) Write(p []byte) (int, error) {
	if !w.slept {
		w.slept = true
		time.Sleep(w.delay)
	}
	return w.countWriter.Write(p)
}

// startCancellable is startServer with a handle on shutdown.
func startCancellable(t *testing.T) (Client, context.CancelFunc, <-chan error) {
	l, sock := listen(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, l) }()
	t.Cleanup(cancel)
	return Client{Socket: sock}, cancel, done
}

func waitServed(t *testing.T, done <-chan error, within time.Duration) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(within):
		t.Fatalf("Serve still running %v after shutdown", within)
	}
}

func TestShutdownInterruptedJobIsLost(t *testing.T) {
	c, cancel, done := startCancellable(t)
	pidFile := filepath.Join(tempDir(t), "pid")
	cmd := "trap 'exit 0' TERM; echo $$ > " + pidFile + "; sleep 60 & wait; echo finished"
	type reply struct {
		res Result
		err error
	}
	got := make(chan reply, 1)
	go func() {
		res, err := c.Run(context.Background(), Request{Command: cmd, TimeoutSec: 60}, &bytes.Buffer{})
		got <- reply{res, err}
	}()
	readPID(t, pidFile)
	cancel()
	waitServed(t, done, 8*time.Second)
	if r := <-got; !errors.Is(r.err, ErrLost) {
		t.Fatalf("interrupted job reported as %+v, %v", r.res, r.err)
	}
}

func TestCancelledServerDoesNotStartJob(t *testing.T) {
	marker := filepath.Join(tempDir(t), "ran")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	cli, srv := net.Pipe()
	done := make(chan struct{})
	go func() { handle(ctx, srv); close(done) }()
	json.NewEncoder(cli).Encode(Request{Command: "touch " + marker})
	cli.Close()
	<-done
	time.Sleep(200 * time.Millisecond)
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("job started after shutdown")
	}
}

func TestDetachedWriterDoesNotHoldRun(t *testing.T) {
	if _, err := exec.LookPath("perl"); err != nil {
		t.Skip("perl not available")
	}
	// perl leaves the process group with setsid (the setsid command is missing on macOS)
	cmd := `perl -MPOSIX -e '$|=1; fork and exit; POSIX::setsid(); while (1) { print "x\n"; select(undef,undef,undef,0.05) }'; echo done`
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	var buf bytes.Buffer
	start := time.Now()
	res, err := startServer(t).Run(ctx, Request{Command: cmd, TimeoutSec: 30}, &buf)
	if d := time.Since(start); err != nil || res.ExitCode != 0 || d > 4*time.Second || !strings.Contains(buf.String(), "done\n") {
		t.Fatalf("res=%+v err=%v after %v", res, err, d)
	}
}

func TestSlowClientKeepsBufferedOutput(t *testing.T) {
	w := &slowWriter{delay: 3 * time.Second}
	res, err := startServer(t).Run(context.Background(), Request{Command: "head -c 4194304 /dev/zero", TimeoutSec: 60}, w)
	if err != nil || res.ExitCode != 0 || w.countWriter != 4<<20 {
		t.Fatalf("got %d bytes, res=%+v err=%v", w.countWriter, res, err)
	}
}

func TestStalledClientDoesNotCostRunningJob(t *testing.T) {
	old := writeTimeout
	writeTimeout = 500 * time.Millisecond
	defer func() { writeTimeout = old }()
	w := &slowWriter{delay: 2 * time.Second}
	res, err := startServer(t).Run(context.Background(), Request{Command: "head -c 4194304 /dev/zero; sleep 3", TimeoutSec: 60}, w)
	if err != nil || res.ExitCode != 0 || w.countWriter != 4<<20 {
		t.Fatalf("got %d bytes, res=%+v err=%v", w.countWriter, res, err)
	}
}

func TestShutdownWithIdleConnection(t *testing.T) {
	c, cancel, done := startCancellable(t)
	conn, err := net.Dial("unix", c.Socket)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	time.Sleep(100 * time.Millisecond)
	cancel()
	waitServed(t, done, 1500*time.Millisecond)
}

func TestShutdownWithStalledClient(t *testing.T) {
	c, cancel, done := startCancellable(t)
	pidFile := filepath.Join(tempDir(t), "pid")
	conn, err := net.Dial("unix", c.Socket)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	json.NewEncoder(conn).Encode(Request{Command: "echo $$ > " + pidFile + "; exec yes", TimeoutSec: 60})
	readPID(t, pidFile)
	time.Sleep(300 * time.Millisecond) // let the output back up
	cancel()
	waitServed(t, done, 4*time.Second)
}

func TestDetachedFloodDoesNotHoldRun(t *testing.T) {
	if _, err := exec.LookPath("perl"); err != nil {
		t.Skip("perl not available")
	}
	// the detached child writes in a tight loop, keeping the pipe full after the shell is gone
	cmd := `perl -MPOSIX -e '$|=1; fork and exit; POSIX::setsid(); while (1) { print "x" x 4096 }'; echo done`
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	start := time.Now()
	res, err := startServer(t).Run(ctx, Request{Command: cmd, TimeoutSec: 60}, new(countWriter))
	if d := time.Since(start); err != nil || res.ExitCode != 0 || d > 5*time.Second {
		t.Fatalf("res=%+v err=%v after %v", res, err, d)
	}
}

func TestShutdownForwardsGraceOutput(t *testing.T) {
	c, cancel, done := startCancellable(t)
	pidFile := filepath.Join(tempDir(t), "pid")
	cmd := "trap 'echo t0; sleep 2; echo t2; exit 0' TERM; echo $$ > " + pidFile + "; while :; do sleep 0.1; done"
	var buf bytes.Buffer
	errc := make(chan error, 1)
	go func() {
		_, err := c.Run(context.Background(), Request{Command: cmd, TimeoutSec: 60}, &buf)
		errc <- err
	}()
	readPID(t, pidFile)
	cancel()
	waitServed(t, done, 8*time.Second)
	if err := <-errc; !errors.Is(err, ErrLost) || !strings.Contains(buf.String(), "t0\n") || !strings.Contains(buf.String(), "t2\n") {
		t.Fatalf("err=%v out=%q", err, buf.String())
	}
}

// flakyListener fails Accept with temporary errors before handing over to the real listener.
type flakyListener struct {
	net.Listener
	fails int
}

func (l *flakyListener) Accept() (net.Conn, error) {
	if l.fails > 0 {
		l.fails--
		errs := []error{syscall.EMFILE, syscall.ENFILE, syscall.ECONNABORTED}
		return nil, &net.OpError{Op: "accept", Net: "unix", Err: os.NewSyscallError("accept", errs[l.fails%len(errs)])}
	}
	return l.Listener.Accept()
}

func TestRunnerAcceptRetriesTemporaryErrors(t *testing.T) {
	l, sock := listen(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, &flakyListener{Listener: l, fails: 3}) }()
	t.Cleanup(func() { cancel(); <-done })
	rctx, rcancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer rcancel()
	var out bytes.Buffer
	res, err := Client{Socket: sock}.Run(rctx, Request{Command: "echo hi", TimeoutSec: 30}, &out)
	if err != nil || out.String() != "hi\n" || res.ExitCode != 0 {
		t.Fatalf("out %q, result %+v, err %v", out.String(), res, err)
	}
	select {
	case err := <-done:
		t.Fatalf("Serve returned: %v", err)
	default:
	}
}

func TestRunnerBackoffStopsOnCancel(t *testing.T) {
	l, _ := listen(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, &flakyListener{Listener: l, fails: 1 << 30}) }()
	time.Sleep(1500 * time.Millisecond) // the pause has reached its 1 s cap
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve: %v", err)
		}
	case <-time.After(300 * time.Millisecond):
		t.Fatal("Serve kept backing off after cancel")
	}
}
