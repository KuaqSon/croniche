package runner

import (
	"cmp"
	"context"
	"os"
	"os/exec"
	"os/user"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	graceTime = 5 * time.Second  // SIGTERM to SIGKILL
	drainTime = 2 * time.Second  // idle limit for output after the job is stopped
	maxDrain  = 30 * time.Second // hard limit for the same
)

var baseEnv = []string{"PATH", "HOME", "USER", "LOGNAME", "SHELL", "LANG"}

func jobEnv(extra map[string]string) (env []string, home string) {
	vals := map[string]string{}
	for _, k := range baseEnv {
		if v := os.Getenv(k); v != "" {
			vals[k] = v
		}
	}
	vals["PATH"] = cmp.Or(vals["PATH"], "/usr/local/bin:/usr/bin:/bin")
	if vals["HOME"] == "" {
		if u, err := user.Current(); err == nil {
			vals["HOME"] = u.HomeDir
		}
	}
	for k, v := range extra {
		if k != "" && !strings.Contains(k, "=") {
			vals[k] = v
		}
	}
	for k, v := range vals {
		env = append(env, k+"="+v)
	}
	return env, vals["HOME"]
}

// execute runs req under /bin/sh in its own process group and passes output to
// emit. It stops the job when ctx ends, the timeout passes, or emit fails:
// SIGTERM to the group, then SIGKILL once the group is gone or after graceTime.
func execute(ctx context.Context, req Request, emit func([]byte) error) Result {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if req.TimeoutSec > 0 {
		var stop context.CancelFunc
		ctx, stop = context.WithTimeout(ctx, time.Duration(req.TimeoutSec)*time.Second)
		defer stop()
	}

	r, w, err := os.Pipe()
	if err != nil {
		return Result{ExitCode: -1, Error: err.Error()}
	}
	defer r.Close()
	cmd := exec.Command("/bin/sh", "-c", req.Command)
	var home string
	cmd.Env, home = jobEnv(req.Env)
	cmd.Dir = cmp.Or(req.Workdir, home)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stdout, cmd.Stderr = w, w
	err = cmd.Start()
	w.Close()
	if err != nil {
		return Result{ExitCode: -1, Error: err.Error()}
	}
	pgid := cmd.Process.Pid

	waitDone := make(chan struct{})
	go func() { cmd.Wait(); close(waitDone) }()

	var drainFrom atomic.Int64 // unix nanos when the job was stopped, 0 while it runs
	drainDeadline := func() time.Time { return time.Now().Add(drainTime) }
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		buf := make([]byte, 32<<10)
		failed := false
		for {
			if f := drainFrom.Load(); f != 0 {
				r.SetReadDeadline(minTime(drainDeadline(), time.Unix(0, f).Add(maxDrain)))
			}
			n, err := r.Read(buf)
			if n > 0 && !failed && emit(buf[:n]) != nil {
				failed = true
				cancel() // keep reading so the job never blocks on a full pipe
			}
			if err != nil {
				return
			}
		}
	}()

	res := Result{}
	select {
	case <-waitDone:
		syscall.Kill(-pgid, syscall.SIGKILL) // leftover background processes
	case <-ctx.Done():
		res.TimedOut = ctx.Err() == context.DeadlineExceeded
		syscall.Kill(-pgid, syscall.SIGTERM)
		for end := time.Now().Add(graceTime); time.Now().Before(end) && syscall.Kill(-pgid, 0) != syscall.ESRCH; {
			time.Sleep(10 * time.Millisecond)
		}
		syscall.Kill(-pgid, syscall.SIGKILL)
		<-waitDone
	}
	drainFrom.Store(time.Now().UnixNano())
	r.SetReadDeadline(drainDeadline())
	<-readDone

	st := cmd.ProcessState
	res.ExitCode = st.ExitCode()
	if ws, ok := st.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		res.ExitCode = 128 + int(ws.Signal())
	}
	return res
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}
