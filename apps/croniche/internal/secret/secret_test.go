package secret

import (
	"bytes"
	"errors"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestBoxRoundTrip(t *testing.T) {
	b, err := OpenBox(filepath.Join(t.TempDir(), "key"), true)
	if err != nil {
		t.Fatal(err)
	}
	x := []byte("s3cret value")
	s1, s2 := b.Seal(x), b.Seal(x)
	if bytes.Equal(s1, s2) {
		t.Fatal("two seals of the same plaintext are identical")
	}
	got, err := b.Open(s1)
	if err != nil || !bytes.Equal(got, x) {
		t.Fatalf("Open = %q, %v", got, err)
	}
	s1[len(s1)-1] ^= 1
	if _, err := b.Open(s1); err == nil {
		t.Fatal("tampered ciphertext opened")
	}
}

func TestOpenBoxKeyFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "key")

	if _, err := OpenBox(path, false); err == nil {
		t.Fatal("missing key with create=false must fail")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("key file was created: %v", err)
	}

	b1, err := OpenBox(path, true)
	if err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.Size() != 32 || st.Mode().Perm() != 0o600 {
		t.Fatalf("size=%d mode=%v", st.Size(), st.Mode().Perm())
	}
	b2, err := OpenBox(path, false)
	if err != nil {
		t.Fatal(err)
	}
	got, err := b2.Open(b1.Seal([]byte("x")))
	if err != nil || string(got) != "x" {
		t.Fatalf("reopened key differs: %q, %v", got, err)
	}

	bad := filepath.Join(dir, "bad")
	if err := os.WriteFile(bad, []byte("short"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenBox(bad, true); err == nil {
		t.Fatal("wrong-length key must fail")
	}
}

func TestOpenBoxRefusesReadableKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "key")
	if _, err := OpenBox(path, true); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []os.FileMode{0o640, 0o604, 0o620, 0o644} {
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
		_, err := OpenBox(path, true)
		if err == nil || !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), "chmod") || !strings.Contains(err.Error(), "0600") {
			t.Errorf("mode %o: err = %v", mode, err)
		}
	}
	for _, mode := range []os.FileMode{0o600, 0o400} {
		os.Chmod(path, mode)
		if _, err := OpenBox(path, false); err != nil {
			t.Errorf("mode %o: %v", mode, err)
		}
	}
}

func TestFailedKeyWriteLeavesNoFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "key")
	signal.Ignore(syscall.SIGXFSZ)
	defer signal.Reset(syscall.SIGXFSZ)
	var old syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_FSIZE, &old); err != nil {
		t.Fatal(err)
	}
	small := old
	small.Cur = 10 // the key write stops after 10 bytes, as on a full disk
	if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &small); err != nil {
		t.Fatal(err)
	}
	_, err := OpenBox(path, true)
	if e := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &old); e != nil {
		t.Fatal(e)
	}
	if err == nil {
		t.Fatal("want an error when the key cannot be written")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("short key file left behind: %v", err)
	}
	if _, err := OpenBox(path, true); err != nil {
		t.Fatalf("retry after a failed write: %v", err)
	}
}

func TestMasker(t *testing.T) {
	cases := []struct {
		secrets  []string
		in, want string
	}{
		{[]string{"hunter2"}, "pw=hunter2!", "pw=***!"},
		{[]string{"abcd", "abcdefgh"}, "x abcdefgh y abcd", "x *** y ***"},
		{[]string{"hunter2\n"}, "pw=hunter2 ok", "pw=*** ok"},
		{[]string{"hunter2"}, "hunt", "hunt"},
		{nil, "plain", "plain"},
	}
	for _, c := range cases {
		for _, byByte := range []bool{false, true} {
			var out bytes.Buffer
			m := NewMasker(&out, c.secrets)
			if byByte {
				for i := 0; i < len(c.in); i++ {
					if n, err := m.Write([]byte{c.in[i]}); n != 1 || err != nil {
						t.Fatalf("Write = %d, %v", n, err)
					}
				}
			} else if n, err := m.Write([]byte(c.in)); n != len(c.in) || err != nil {
				t.Fatalf("Write = %d, %v", n, err)
			}
			if err := m.Close(); err != nil {
				t.Fatal(err)
			}
			if out.String() != c.want {
				t.Errorf("%q byByte=%v: got %q, want %q", c.in, byByte, out.String(), c.want)
			}
		}
	}
}

type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, errors.New("boom") }

func TestMaskerPropagatesError(t *testing.T) {
	m := NewMasker(failWriter{}, []string{"hunter2"})
	if _, err := m.Write([]byte("a long enough line of output")); err == nil {
		t.Fatal("write error not propagated")
	}
}
