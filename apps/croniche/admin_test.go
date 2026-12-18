package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KuaqSon/croniche/apps/croniche/internal/service"
	"github.com/KuaqSon/croniche/apps/croniche/internal/store"
)

// pipeIn returns a read end that already holds content and is closed for writing.
func pipeIn(t *testing.T, content string) *os.File {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.WriteString(content); err != nil {
		t.Fatal(err)
	}
	w.Close()
	t.Cleanup(func() { r.Close() })
	return r
}

// canLogin reports whether username and password open a session in dir.
func canLogin(t *testing.T, dir, username, password string) bool {
	t.Helper()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	_, _, err = service.New(service.Config{Store: st}).Login(context.Background(), username, password)
	return err == nil
}

func TestAdminCreatesAndResets(t *testing.T) {
	dir := shortDir(t)
	args := []string{"admin", "-data", dir, "-username", "admin"}
	var out bytes.Buffer
	if code := run(context.Background(), args, pipeIn(t, "first password 1\n"), &out, &out); code != 0 || !strings.Contains(out.String(), `created account "admin" in `+dir+"\n") {
		t.Fatalf("create: exit %d, stderr %q", code, out.String())
	}
	out.Reset()
	if code := run(context.Background(), args, pipeIn(t, "second password 2\n"), &out, &out); code != 0 ||
		!strings.Contains(out.String(), `updated account "admin" in `+dir+`; all sessions were logged out`) {
		t.Fatalf("reset: exit %d, stderr %q", code, out.String())
	}
	if strings.Contains(out.String(), "second password") {
		t.Error("password in stderr")
	}
	if !canLogin(t, dir, "admin", "second password 2") || canLogin(t, dir, "admin", "first password 1") {
		t.Error("the new password must be the only one that works")
	}
}

func TestAdminPipedNewline(t *testing.T) {
	for in, want := range map[string]string{
		"pass word 123\n":     "pass word 123",
		"pass word 123\r\n":   "pass word 123",
		"pass word 123":       "pass word 123",
		"  pass word 123  \n": "  pass word 123  ",
	} {
		dir := shortDir(t)
		if err := setAdmin(context.Background(), dir, "admin", pipeIn(t, in), &bytes.Buffer{}); err != nil {
			t.Fatalf("%q: %v", in, err)
		}
		if !canLogin(t, dir, "admin", want) {
			t.Errorf("%q: login with %q failed", in, want)
		}
	}
	secretish := strings.Repeat("x", 5000)
	for _, in := range []string{"", "\n", secretish + "\n"} {
		err := setAdmin(context.Background(), shortDir(t), "admin", pipeIn(t, in), &bytes.Buffer{})
		if err == nil || strings.Contains(err.Error(), secretish) {
			t.Errorf("input of %d bytes: err = %v", len(in), err)
		}
	}
}

func TestAdminWhileServing(t *testing.T) {
	dir := shortDir(t)
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var out bytes.Buffer
	code := run(context.Background(), []string{"admin", "-data", dir, "-username", "admin"}, pipeIn(t, "first password 1\n"), &out, &out)
	if code != 1 || !strings.Contains(out.String(), `stop "croniche serve" first`) {
		t.Fatalf("exit %d, stderr %q", code, out.String())
	}
}

func TestAdminDataDir(t *testing.T) {
	dir := filepath.Join(shortDir(t), "missing")
	var out bytes.Buffer
	code := run(context.Background(), []string{"admin", "-data", dir, "-username", "admin"}, pipeIn(t, "first password 1\n"), &out, &out)
	if code != 1 || !strings.Contains(out.String(), dir) {
		t.Fatalf("exit %d, stderr %q", code, out.String())
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("the directory was created: %v", err)
	}
	if err := checkOwner(shortDir(t), os.Geteuid()+1); err == nil || !strings.Contains(err.Error(), "run this command as the user that owns") {
		t.Errorf("foreign owner: err = %v", err)
	}
	if err := checkOwner(shortDir(t), os.Geteuid()); err != nil {
		t.Errorf("own directory: %v", err)
	}
}

func TestAdminRejectsBadUsernameBeforePassword(t *testing.T) {
	for _, name := range []string{"", strings.Repeat("a", 65), "two words"} {
		dir := shortDir(t)
		in := pipeIn(t, "first password 1\n")
		var out bytes.Buffer
		code := run(context.Background(), []string{"admin", "-data", dir, "-username", name}, in, &out, &out)
		if code == 0 || !strings.Contains(out.String(), "username") {
			t.Errorf("%q: exit %d, stderr %q", name, code, out.String())
		}
		if b, _ := io.ReadAll(in); string(b) != "first password 1\n" {
			t.Errorf("%q: stdin was read (left %q)", name, b)
		}
		if entries, _ := os.ReadDir(dir); len(entries) != 0 {
			t.Errorf("%q: %d files created", name, len(entries))
		}
	}
}
