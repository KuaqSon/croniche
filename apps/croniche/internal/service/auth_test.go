package service

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/argon2"
)

const pw = "correct horse battery"

func newAdmin(t *testing.T) *Service {
	t.Helper()
	s := newTestService(t)
	if created, err := s.SetAdmin(ctx, "admin", pw); err != nil || !created {
		t.Fatalf("SetAdmin: %v, %v", created, err)
	}
	return s
}

func wantInvalid(t *testing.T, err error, field string) {
	t.Helper()
	var ve *ValidationError
	if !errors.As(err, &ve) || ve.Field != field {
		t.Fatalf("err = %v, want ValidationError on %q", err, field)
	}
}

func TestSetAdminValidation(t *testing.T) {
	s := newTestService(t)
	for _, u := range []string{"", "a b", strings.Repeat("a", 65)} {
		_, err := s.SetAdmin(ctx, u, pw)
		wantInvalid(t, err, "username")
	}
	for _, p := range []string{"elevenchars", strings.Repeat("a", 1025), "mật-khẩu-dài-lắm", "has\ttab-in-it-1"} {
		_, err := s.SetAdmin(ctx, "admin", p)
		wantInvalid(t, err, "password")
		if strings.Contains(err.Error(), p) {
			t.Errorf("message contains the password: %v", err)
		}
	}
	if _, err := s.SetAdmin(ctx, "admin", "twelve chars"); err != nil {
		t.Fatalf("12 chars with a space: %v", err)
	}
	if ok, _ := s.HasAdmin(ctx); !ok {
		t.Fatal("HasAdmin = false")
	}
}

func TestSetAdminReset(t *testing.T) {
	s := newAdmin(t)
	tok, _, err := s.Login(ctx, "admin", pw)
	if err != nil {
		t.Fatal(err)
	}
	var created0 int64
	mustQuery(t, s, &created0, `SELECT created_at FROM users`)
	later := s.now().Add(time.Hour)
	s.now = func() time.Time { return later }
	if created, err := s.SetAdmin(ctx, "root2", "another password"); err != nil || created {
		t.Fatalf("second SetAdmin: %v, %v", created, err)
	}
	if _, err := s.Authenticate(ctx, tok); !errors.Is(err, ErrNoSession) {
		t.Fatalf("old session: %v", err)
	}
	if _, _, err := s.Login(ctx, "admin", pw); !errors.Is(err, ErrBadLogin) {
		t.Fatalf("old credentials: %v", err)
	}
	if _, _, err := s.Login(ctx, "root2", "another password"); err != nil {
		t.Fatalf("new credentials: %v", err)
	}
	if a := allAudit(t, s); !strings.Contains(a, `user.update|user:1|{"username":"admin"}|{"password_changed":true,"username":"root2"}`) {
		t.Fatalf("audit lacks the password change: %s", a)
	}
	var n, created1 int64
	mustQuery(t, s, &n, `SELECT COUNT(*) FROM users`)
	mustQuery(t, s, &created1, `SELECT created_at FROM users`)
	if n != 1 || created1 != created0 {
		t.Fatalf("rows = %d, created_at %d -> %d", n, created0, created1)
	}
}

func mustQuery(t *testing.T, s *Service, dst any, q string) {
	t.Helper()
	if err := s.db.QueryRow(q).Scan(dst); err != nil {
		t.Fatal(err)
	}
}

func TestLogin(t *testing.T) {
	s := newAdmin(t)
	tok, exp, err := s.Login(ctx, "admin", pw)
	if err != nil {
		t.Fatal(err)
	}
	if want := s.now().Add(7 * 24 * time.Hour); !exp.Equal(want) {
		t.Fatalf("expires %v, want %v", exp, want)
	}
	if u, err := s.Authenticate(ctx, tok); err != nil || u != (User{1, "admin"}) {
		t.Fatalf("Authenticate: %v, %v", u, err)
	}
	for _, c := range [][2]string{{"nobody", pw}, {"admin", "wrong password!"}, {"admin", strings.Repeat("a", 1025)}} {
		if _, _, err := s.Login(ctx, c[0], c[1]); !errors.Is(err, ErrBadLogin) {
			t.Errorf("Login(%q): %v", c[0], err)
		}
	}
	empty := newTestService(t)
	if _, _, err := empty.Login(ctx, "admin", pw); !errors.Is(err, ErrBadLogin) {
		t.Fatalf("no account: %v", err)
	}
}

func TestFailedLoginWritesNothing(t *testing.T) {
	s := newAdmin(t)
	before := allAudit(t, s)
	var sess int64
	s.Login(ctx, "admin", "wrong password!")
	s.Login(ctx, "nobody", pw)
	mustQuery(t, s, &sess, `SELECT COUNT(*) FROM sessions`)
	if sess != 0 || allAudit(t, s) != before {
		t.Fatal("a failed login wrote to the database")
	}
}

func TestUnknownUserStillHashes(t *testing.T) {
	s := newAdmin(t)
	orig := argon2Key
	defer func() { argon2Key = orig }()
	var n atomic.Int32
	argon2Key = func(p, salt []byte, time, mem uint32, threads uint8, l uint32) []byte {
		n.Add(1)
		return argon2.IDKey(p, salt, time, mem, threads, l)
	}
	s.Login(ctx, "nobody", pw)
	if n.Load() != 1 {
		t.Fatalf("hashes for an unknown user = %d, want 1", n.Load())
	}
}

func TestSessionExpiry(t *testing.T) {
	s := newAdmin(t)
	tok, exp, _ := s.Login(ctx, "admin", pw)
	keep, _, _ := s.Login(ctx, "admin", pw) // same expiry, removed below by moving the clock
	_ = keep
	s.now = func() time.Time { return exp.Add(-time.Millisecond) }
	if _, err := s.Authenticate(ctx, tok); err != nil {
		t.Fatalf("just before expiry: %v", err)
	}
	s.now = func() time.Time { return exp }
	if _, err := s.Authenticate(ctx, tok); !errors.Is(err, ErrNoSession) {
		t.Fatalf("at expiry: %v", err)
	}
	if _, err := s.Authenticate(ctx, "garbage"); !errors.Is(err, ErrNoSession) {
		t.Fatalf("garbage token: %v", err)
	}

	// Cleanup removes expired sessions and keeps live ones.
	s.now = func() time.Time { return exp.Add(-time.Hour) }
	live, liveExp, _ := s.Login(ctx, "admin", pw)
	s.now = func() time.Time { return exp }
	if err := s.Cleanup(ctx); err != nil {
		t.Fatal(err)
	}
	var n int64
	mustQuery(t, s, &n, `SELECT COUNT(*) FROM sessions`)
	if n != 1 || !liveExp.After(exp) {
		t.Fatalf("sessions after cleanup = %d", n)
	}
	if _, err := s.Authenticate(ctx, live); err != nil {
		t.Fatalf("live session: %v", err)
	}
}

func TestLogout(t *testing.T) {
	s := newAdmin(t)
	a, _, _ := s.Login(ctx, "admin", pw)
	b, _, _ := s.Login(ctx, "admin", pw)
	if err := s.Logout(ctx, a); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Authenticate(ctx, a); !errors.Is(err, ErrNoSession) {
		t.Fatalf("logged out token: %v", err)
	}
	if _, err := s.Authenticate(ctx, b); err != nil {
		t.Fatalf("other session: %v", err)
	}
	n := strings.Count(allAudit(t, s), "\n")
	if err := s.Logout(ctx, a); err != nil {
		t.Fatalf("second logout: %v", err)
	}
	if err := s.Logout(ctx, "unknown"); err != nil {
		t.Fatalf("unknown token: %v", err)
	}
	if strings.Count(allAudit(t, s), "\n") != n {
		t.Fatal("a logout that removed nothing wrote an audit entry")
	}
}

func TestLoginBusy(t *testing.T) {
	s := newAdmin(t)
	s.hashSlot <- struct{}{}
	c, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if _, _, err := s.Login(c, "admin", pw); !errors.Is(err, ErrBusy) {
		t.Fatalf("err = %v, want ErrBusy", err)
	}
	<-s.hashSlot
	if _, _, err := s.Login(ctx, "admin", pw); err != nil {
		t.Fatalf("after release: %v", err)
	}
}

func TestAuthLeaksNothing(t *testing.T) {
	s := newAdmin(t)
	tok, _, _ := s.Login(ctx, "admin", pw)
	s.Login(ctx, "admin", "wrong password!")
	s.SetAdmin(ctx, "admin", "second password!")
	tok2, _, _ := s.Login(ctx, "admin", "second password!")
	s.Logout(ctx, tok2)
	log := allAudit(t, s)
	for _, a := range []string{"user.create", "user.update", "user.login", "user.logout"} {
		if !strings.Contains(log, a+"|") {
			t.Errorf("audit lacks %s:\n%s", a, log)
		}
	}
	for _, bad := range []string{pw, "second password!", "argon2id", tok, tok2} {
		if strings.Contains(log, bad) {
			t.Errorf("audit contains %q", bad)
		}
	}
	tok3, _, _ := s.Login(ctx, "admin", "second password!")
	var raw []byte
	mustQuery(t, s, &raw, `SELECT token_hash FROM sessions`)
	if len(raw) != 32 || strings.Contains(string(raw), tok3) {
		t.Fatalf("token_hash is %d bytes", len(raw))
	}
}

// Consecutive logins must not leave their 19 MiB hash buffers in the process.
func TestLoginReleasesHashMemory(t *testing.T) {
	s := newAdmin(t)
	for i := 0; i < 5; i++ {
		if _, _, err := s.Login(ctx, "admin", pw); err != nil {
			t.Fatal(err)
		}
	}
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	if held := m.HeapSys - m.HeapReleased; held > argonMemory*1024 {
		t.Errorf("%d MiB held by the heap after 5 logins, want under %d", held>>20, argonMemory>>10)
	}
}

func TestLoginRefusedWhenPasswordResetWhileHashing(t *testing.T) {
	s := newAdmin(t)
	orig := argon2Key
	defer func() { argon2Key = orig }()
	argon2Key = func(p, salt []byte, time, mem uint32, threads uint8, l uint32) []byte {
		// Login holds the hash slot here, so change the row directly instead of calling SetAdmin.
		mustExec(t, s, `UPDATE users SET password_hash=? WHERE id=1`, "reset-while-hashing")
		return orig(p, salt, time, mem, threads, l)
	}
	before := allAudit(t, s)
	if _, _, err := s.Login(ctx, "admin", pw); !errors.Is(err, ErrBadLogin) {
		t.Fatalf("Login: %v, want ErrBadLogin", err)
	}
	var n int64
	mustQuery(t, s, &n, `SELECT COUNT(*) FROM sessions`)
	if n != 0 || allAudit(t, s) != before {
		t.Fatalf("sessions = %d, audit changed: %v", n, allAudit(t, s) != before)
	}
}

func TestChangePassword(t *testing.T) {
	s := newAdmin(t)
	const next = "another long password"
	a, _, _ := s.Login(ctx, "admin", pw)
	b, _, _ := s.Login(ctx, "admin", pw)
	if err := s.ChangePassword(ctx, a, "wrong password!!", next); !errors.Is(err, ErrBadLogin) {
		t.Fatalf("wrong current: %v", err)
	}
	wantInvalid(t, s.ChangePassword(ctx, a, pw, "short"), "password")
	if _, err := s.Authenticate(ctx, b); err != nil {
		t.Fatalf("session B died on failures: %v", err)
	}
	if err := s.ChangePassword(ctx, a, pw, next); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Authenticate(ctx, a); err != nil {
		t.Fatalf("kept session: %v", err)
	}
	if _, err := s.Authenticate(ctx, b); !errors.Is(err, ErrNoSession) {
		t.Fatalf("other session: %v", err)
	}
	if _, _, err := s.Login(ctx, "admin", next); err != nil {
		t.Fatalf("new password: %v", err)
	}
	if _, _, err := s.Login(ctx, "admin", pw); !errors.Is(err, ErrBadLogin) {
		t.Fatalf("old password: %v", err)
	}
	if n := auditCount(t, s, "user.password_change"); n != 1 {
		t.Fatalf("audit rows = %d", n)
	}
	es, _ := s.ListAudit(ctx, AuditFilter{}, 0, 0)
	var found bool
	for _, e := range es {
		if e.Action == "user.password_change" {
			found = true
			if e.ActorType != "user" || e.ActorID != 1 || e.After != `{"password_changed":true}` {
				t.Fatalf("entry %+v", e)
			}
		}
	}
	if !found {
		t.Fatal("no entry")
	}
	if all := allAudit(t, s); strings.Contains(all, next) || strings.Contains(all, pw) {
		t.Fatal("password in audit")
	}
}
