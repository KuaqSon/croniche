package main

import (
	"bytes"
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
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
	} {
		var out bytes.Buffer
		if code := run(context.Background(), args, os.Stdin, &out); code == 0 || !strings.Contains(out.String(), "usage:") {
			t.Errorf("%q: exit %d, stderr %q; want non-zero with usage", args, code, out.String())
		}
	}
	var out bytes.Buffer
	run(context.Background(), []string{"bogus"}, os.Stdin, &out)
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
	err = serve(ctx, data, filepath.Join(data, "r.sock"), key)
	if err == nil || !strings.Contains(err.Error(), "refusing to create") {
		t.Fatalf("err = %v, want refusal", err)
	}
	if _, err := os.Stat(key); !os.IsNotExist(err) {
		t.Errorf("a new key was created: %v", err)
	}
}

func TestServeStartsAndStops(t *testing.T) {
	data := shortDir(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serve(ctx, data, filepath.Join(data, "r.sock"), filepath.Join(data, "secret.key")) }()
	time.Sleep(300 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("serve did not stop")
	}
	if _, err := store.Open(data); err != nil { // the lock was released
		t.Fatal(err)
	}
}
