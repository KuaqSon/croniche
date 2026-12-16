package runlog

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTruncatesAtMax(t *testing.T) {
	p := filepath.Join(t.TempDir(), "a", "r.log")
	w := New(p, 10)
	for _, s := range []string{"12345", "67890", "abc", "def"} {
		if n, err := w.Write([]byte(s)); n != len(s) || err != nil {
			t.Fatalf("Write = %d, %v", n, err)
		}
	}
	if err := w.Close(); err != nil || w.Err() != nil {
		t.Fatal(err, w.Err())
	}
	got, _ := os.ReadFile(p)
	if want := "1234567890\n[log truncated]\n"; string(got) != want {
		t.Fatalf("got %q want %q", got, want)
	}
	if w.Size() != int64(len(got)) {
		t.Fatalf("Size = %d", w.Size())
	}
	if fi, _ := os.Stat(p); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", fi.Mode())
	}
}

func TestExactlyMaxIsNotTruncated(t *testing.T) {
	p := filepath.Join(t.TempDir(), "r.log")
	w := New(p, 4)
	w.Write([]byte("abc\n"))
	w.Close()
	if got, _ := os.ReadFile(p); strings.Contains(string(got), "truncated") {
		t.Fatalf("got %q", got)
	}
}

func TestNoWriteNoFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "r.log")
	w := New(p, 10)
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Fatalf("file exists: %v", err)
	}
}

func TestUnwritableDirKeepsWriteSucceeding(t *testing.T) {
	dir := t.TempDir()
	os.Chmod(dir, 0o500)
	t.Cleanup(func() { os.Chmod(dir, 0o700) })
	w := New(filepath.Join(dir, "sub", "r.log"), 10)
	if n, err := w.Write([]byte("hello")); n != 5 || err != nil {
		t.Fatalf("Write = %d, %v", n, err)
	}
	if w.Err() == nil {
		t.Fatal("want Err")
	}
}
