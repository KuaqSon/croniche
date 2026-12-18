package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"strconv"
	"syscall"
	"time"

	"github.com/KuaqSon/croniche/apps/croniche/internal/runner"
)

// runRunner serves jobs on socket, or on the socket systemd passes when socket is empty.
func runRunner(ctx context.Context, socket string) error {
	if err := setNotDumpable(); err != nil {
		return fmt.Errorf("prctl PR_SET_DUMPABLE: %w", err)
	}
	var l net.Listener
	var err error
	if socket != "" {
		l, err = listenSocket(socket)
	} else {
		l, err = systemdListener()
	}
	if err != nil {
		return err
	}
	slog.Info("runner ready")
	return runner.Serve(ctx, l)
}

// listenSocket creates a socket that only the current user can use. It replaces
// a stale socket file, but never one a live runner answers on, nor a non-socket.
func listenSocket(path string) (net.Listener, error) {
	fi, err := os.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return nil, err
	case fi.Mode().Type() != fs.ModeSocket:
		return nil, fmt.Errorf("%s exists and is not a socket", path)
	default:
		c, err := net.DialTimeout("unix", path, time.Second)
		if err == nil {
			c.Close()
			return nil, fmt.Errorf("a runner is already listening on %s", path)
		}
		if !errors.Is(err, syscall.ECONNREFUSED) {
			return nil, fmt.Errorf("cannot tell whether %s is in use: %w", path, err)
		}
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	}
	// The mode comes from the umask, so there is no moment when the socket is more open.
	old := syscall.Umask(0o177)
	defer syscall.Umask(old)
	return net.Listen("unix", path)
}

// systemdListener takes the one socket systemd passes on fd 3. The original fd is
// closed once duplicated: left open it would leak into every job, which could then
// accept the app's requests.
func systemdListener() (net.Listener, error) {
	pid, fds := os.Getenv("LISTEN_PID"), os.Getenv("LISTEN_FDS")
	for _, k := range []string{"LISTEN_PID", "LISTEN_FDS", "LISTEN_FDNAMES"} {
		os.Unsetenv(k)
	}
	if pid != strconv.Itoa(os.Getpid()) || fds != "1" {
		return nil, errors.New("no socket from systemd (need LISTEN_PID for this process and LISTEN_FDS=1); use -socket to create one")
	}
	f := os.NewFile(3, "systemd-socket")
	defer f.Close()
	return net.FileListener(f)
}
