//go:build linux

package main

import (
	"database/sql"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/KuaqSon/croniche/apps/croniche/internal/service"
)

// TestHelperDial is not a test: jobs run it (as a copy of the test binary) to try the runner socket.
func TestHelperDial(t *testing.T) {
	path := os.Getenv("CRONICHE_HELPER_DIAL")
	if path == "" {
		t.Skip("helper for TestIsolation")
	}
	c, err := net.Dial("unix", path)
	if err != nil {
		fmt.Println("DIAL FAILED:", err)
		os.Exit(1)
	}
	c.Close()
	fmt.Println("DIAL OK")
}

func ensureUser(t *testing.T, name string) *user.User {
	t.Helper()
	if _, err := user.Lookup(name); err != nil {
		if out, err := exec.Command("useradd", "-m", "-s", "/bin/sh", name).CombinedOutput(); err != nil {
			t.Fatalf("useradd %s: %v\n%s", name, err, out)
		}
	}
	u, err := user.Lookup(name)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func credential(t *testing.T, u *user.User) *syscall.SysProcAttr {
	uid, _ := strconv.ParseUint(u.Uid, 10, 32)
	gid, _ := strconv.ParseUint(u.Gid, 10, 32)
	return &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uint32(uid), Gid: uint32(gid)}}
}

// asUser runs a command as u and returns its output.
func asUser(t *testing.T, u *user.User, dir string, name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	cmd.Dir, cmd.SysProcAttr = dir, credential(t, u)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestIsolation(t *testing.T) {
	if os.Getenv("CRONICHE_ISOLATION") != "1" || os.Geteuid() != 0 {
		t.Skip("set CRONICHE_ISOLATION=1 and run as root to run")
	}
	app, jobUser := ensureUser(t, "croniche"), ensureUser(t, "deploy")

	base := shortDir(t)
	os.Chmod(base, 0o755) // both users must be able to reach the binaries
	bin := filepath.Join(base, "bin")
	os.Mkdir(bin, 0o755)
	croniche := filepath.Join(bin, "croniche")
	helper := filepath.Join(bin, "helper.test")
	built := buildBinary(t)
	for src, dst := range map[string]string{built: croniche, os.Args[0]: helper} {
		data, err := os.ReadFile(src)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dst, data, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	data, key, sock := filepath.Join(base, "data"), filepath.Join(base, "data", "secret.key"), filepath.Join(base, "r.sock")
	const dialCmd = "CRONICHE_HELPER_DIAL=%s %s -test.run='^TestHelperDial$'"
	probes := []service.JobInput{
		{Name: "read-db", Command: "cat " + filepath.Join(data, "croniche.db")},
		{Name: "read-key", Command: "cat " + key},
		{Name: "read-log", Command: "cat " + filepath.Join(data, "logs", "0", "0.log")},
		{Name: "list-data", Command: "ls " + data},
		{Name: "dial-socket", Command: fmt.Sprintf(dialCmd, sock, helper)},
		{Name: "open-fds", Command: "ls -l /proc/self/fd"},
		{Name: "whoami", Command: "id -un"},
	}
	seedJobs(t, data, key, "isolation-secret", probes...)
	logFile := filepath.Join(data, "logs", "0", "0.log")
	os.MkdirAll(filepath.Dir(logFile), 0o700)
	if err := os.WriteFile(logFile, []byte("earlier run output\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("chown", "-R", app.Username, data).CombinedOutput(); err != nil {
		t.Fatalf("chown: %v\n%s", err, out)
	}

	// Positive control: the files exist and the app user can read them, so the
	// job user's failures below are permission errors, not missing files.
	for _, f := range []string{filepath.Join(data, "croniche.db"), key, logFile} {
		if out, err := asUser(t, app, "/", "cat", f); err != nil {
			t.Fatalf("%s is not readable by %s: %v\n%s", f, app.Username, err, out)
		}
	}
	if out, err := asUser(t, app, "/", "ls", data); err != nil {
		t.Fatalf("ls as %s: %v\n%s", app.Username, err, out)
	}
	if out, err := asUser(t, jobUser, "/", "cat", logFile); err == nil || !strings.Contains(out, "Permission denied") {
		t.Fatalf("control: %s can read the log file: %v\n%s", jobUser.Username, err, out)
	}

	// The runner's socket is owned by the app user, mode 0600, and is handed over on fd 3.
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	uid, _ := strconv.Atoi(app.Uid)
	gid, _ := strconv.Atoi(app.Gid)
	if err := os.Chown(sock, uid, gid); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(sock, 0o600); err != nil {
		t.Fatal(err)
	}
	lf, err := l.(*net.UnixListener).File()
	if err != nil {
		t.Fatal(err)
	}
	runner := exec.Command("/bin/sh", "-c", "LISTEN_PID=$$ LISTEN_FDS=1 exec "+croniche+" runner")
	runner.Dir, runner.SysProcAttr, runner.ExtraFiles = "/", credential(t, jobUser), []*os.File{lf}
	runner.Env = []string{"PATH=/usr/local/bin:/usr/bin:/bin", "HOME=" + jobUser.HomeDir, "USER=deploy", "LOGNAME=deploy"}
	rp := start(t, runner)
	lf.Close()
	l.(*net.UnixListener).SetUnlinkOnClose(false)
	l.Close()

	// Positive control for the socket: the app user can connect, the job user cannot.
	dial := func(u *user.User) (string, error) {
		cmd := exec.Command(helper, "-test.run=^TestHelperDial$")
		cmd.Env = []string{"CRONICHE_HELPER_DIAL=" + sock}
		cmd.SysProcAttr = credential(t, u)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	if out, err := dial(app); err != nil || !strings.Contains(out, "DIAL OK") {
		t.Fatalf("%s cannot connect to the runner socket: %v\n%s", app.Username, err, out)
	}

	serve := exec.Command(croniche, "serve", "-data", data, "-runner-socket", sock, "-port", "0")
	serve.Dir, serve.SysProcAttr = "/", credential(t, app)
	serve.Env = []string{"PATH=/usr/local/bin:/usr/bin:/bin", "HOME=" + app.HomeDir}
	sp := start(t, serve)

	db := openRO(t, data)
	waitFor(t, 90*time.Second, "every probe to finish", func() bool {
		for _, p := range probes {
			if s := runStatus(db, p.Name); s == "" || s == "running" {
				return false
			}
		}
		return true
	}, sp, rp)
	sp.stop(syscall.SIGTERM, 15*time.Second)
	rp.stop(syscall.SIGTERM, 15*time.Second)

	result := func(name string) (code int, log string) {
		var path string
		var c sql.NullInt64
		if err := db.QueryRow(`SELECT r.exit_code, r.log_path FROM runs r JOIN jobs j ON j.id=r.job_id
			WHERE j.name=? ORDER BY r.id DESC LIMIT 1`, name).Scan(&c, &path); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		b, err := os.ReadFile(filepath.Join(data, path))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return int(c.Int64), string(b)
	}
	for _, name := range []string{"read-db", "read-key", "read-log", "list-data"} {
		code, log := result(name)
		t.Logf("%s: exit %d: %s", name, code, strings.TrimSpace(log))
		if code == 0 || !strings.Contains(log, "Permission denied") {
			t.Errorf("%s: exit %d, log %q; want a permission error", name, code, log)
		}
	}
	code, log := result("dial-socket")
	t.Logf("dial-socket: exit %d: %s", code, strings.TrimSpace(log))
	if code == 0 || !strings.Contains(log, "permission denied") {
		t.Errorf("dial-socket: exit %d, log %q; want a permission error", code, log)
	}
	code, log = result("open-fds")
	t.Logf("open-fds:\n%s", log)
	if code != 0 || !strings.Contains(log, " -> ") || strings.Contains(log, "socket:") {
		t.Errorf("open-fds: exit %d; a job can see a socket:\n%s", code, log)
	}
	code, log = result("whoami")
	if code != 0 || strings.TrimSpace(log) != "deploy" {
		t.Errorf("whoami: exit %d, log %q; want deploy", code, log)
	}
	if _, err := os.Stat(sock); err != nil {
		t.Errorf("the runner removed the socket it was given: %v", err)
	}
}
