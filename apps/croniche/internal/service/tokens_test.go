package service

import (
	"bytes"
	"errors"
	"log/slog"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

var tokenRE = regexp.MustCompile(`^cnch_[A-Za-z0-9_-]{43}$`)

func TestCreateToken(t *testing.T) {
	s := newTestService(t)
	tok, secret, err := s.CreateToken(ctx, actor, "  agent  ", "read")
	if err != nil || !tokenRE.MatchString(secret) || tok.Name != "agent" || tok.Scope != "read" || tok.ID == 0 {
		t.Fatalf("create: %+v %q %v", tok, secret, err)
	}
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM api_tokens WHERE token_hash=?`, tokenHash(secret)).Scan(&n); err != nil || n != 1 {
		t.Fatalf("hash not stored: %d %v", n, err)
	}
	var blob int
	s.db.QueryRow(`SELECT COUNT(*) FROM api_tokens WHERE CAST(token_hash AS TEXT) LIKE ?`, "%"+secret+"%").Scan(&blob)
	if blob != 0 {
		t.Fatal("raw token stored")
	}
	a := allAudit(t, s)
	if strings.Contains(a, secret) || !strings.Contains(a, `token.create|token:1||{"id":1,"name":"agent","scope":"read"}`) {
		t.Fatalf("audit: %s", a)
	}
	for _, c := range []struct{ name, scope string }{
		{"x", "admin"}, {"x", ""}, {"", "read"}, {"   ", "read"}, {strings.Repeat("a", 65), "read"}, {"bad\xff", "read"},
	} {
		var ve *ValidationError
		if _, _, err := s.CreateToken(ctx, actor, c.name, c.scope); !errors.As(err, &ve) {
			t.Fatalf("%q %q: %v", c.name, c.scope, err)
		}
	}
	if _, _, err := s.CreateToken(ctx, actor, strings.Repeat("é", 64), "write"); err != nil {
		t.Fatal(err)
	}
}

func TestVerifyToken(t *testing.T) {
	s := newTestService(t)
	var clk atomic.Int64
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	s.now = func() time.Time { return base.Add(time.Duration(clk.Load())) }
	tok, secret, _ := s.CreateToken(ctx, actor, "a", "operate")
	lastUsed := func() any {
		var v any
		s.db.QueryRow(`SELECT last_used_at FROM api_tokens WHERE id=?`, tok.ID).Scan(&v)
		return v
	}
	if lastUsed() != nil {
		t.Fatal("last_used_at set on create")
	}
	got, err := s.VerifyToken(ctx, secret)
	if err != nil || got.ID != tok.ID || got.Scope != "operate" {
		t.Fatalf("verify: %+v %v", got, err)
	}
	first := lastUsed()
	if first != base.UnixMilli() {
		t.Fatalf("last_used_at = %v", first)
	}
	clk.Store(int64(30 * time.Second))
	if _, err := s.VerifyToken(ctx, secret); err != nil || lastUsed() != first {
		t.Fatalf("rewritten within a minute: %v %v", lastUsed(), err)
	}
	clk.Store(int64(61 * time.Second))
	if _, err := s.VerifyToken(ctx, secret); err != nil || lastUsed() == first {
		t.Fatalf("not rewritten after a minute: %v %v", lastUsed(), err)
	}
	for _, bad := range []string{"", "cnch_x", secret + "x"} {
		if _, err := s.VerifyToken(ctx, bad); !errors.Is(err, ErrNoSession) {
			t.Fatalf("%q: %v", bad, err)
		}
	}
	if err := s.RevokeToken(ctx, actor, tok.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.VerifyToken(ctx, secret); !errors.Is(err, ErrNoSession) {
		t.Fatalf("revoked: %v", err)
	}
}

func TestRevokeToken(t *testing.T) {
	s := newTestService(t)
	tok, secret, _ := s.CreateToken(ctx, actor, "a", "read")
	if err := s.RevokeToken(ctx, actor, tok.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.RevokeToken(ctx, actor, tok.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.RevokeToken(ctx, actor, 999); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown: %v", err)
	}
	if _, err := s.VerifyToken(ctx, secret); !errors.Is(err, ErrNoSession) {
		t.Fatal(err)
	}
	if n := strings.Count(allAudit(t, s), "token.revoke|token:1|"); n != 1 {
		t.Fatalf("revoke audit rows = %d", n)
	}
	s.CreateToken(ctx, actor, "b", "write")
	list, err := s.ListTokens(ctx)
	if err != nil || len(list) != 2 || list[0].Name != "b" || list[1].RevokedAt == nil || list[0].RevokedAt != nil {
		t.Fatalf("list: %+v %v", list, err)
	}
}

func TestScopeAllows(t *testing.T) {
	for _, c := range []struct {
		have, need string
		want       bool
	}{
		{"read", "read", true}, {"read", "operate", false}, {"read", "write", false},
		{"operate", "read", true}, {"operate", "operate", true}, {"operate", "write", false},
		{"write", "read", true}, {"write", "operate", true}, {"write", "write", true},
	} {
		if got := ScopeAllows(c.have, c.need); got != c.want {
			t.Errorf("ScopeAllows(%s,%s) = %v", c.have, c.need, got)
		}
	}
}

// VerifyToken skips the write while the last use is recent, and a failed
// write is logged but does not refuse the token.
func TestVerifyTokenLastUsedWrite(t *testing.T) {
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	s := newTestService(t)
	var clk atomic.Int64
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	s.now = func() time.Time { return base.Add(time.Duration(clk.Load())) }
	tok, secret, _ := s.CreateToken(ctx, actor, "a", "read")
	if _, err := s.VerifyToken(ctx, secret); err != nil {
		t.Fatal(err)
	}
	mustExec(t, s, `CREATE TRIGGER no_use BEFORE UPDATE OF last_used_at ON api_tokens BEGIN SELECT RAISE(ABORT, 'refused'); END`)
	clk.Store(int64(30 * time.Second))
	if got, err := s.VerifyToken(ctx, secret); err != nil || got.ID != tok.ID {
		t.Fatalf("within the window: %+v %v", got, err)
	}
	if buf.Len() != 0 {
		t.Fatalf("an UPDATE ran within the window: %s", buf.String())
	}
	clk.Store(int64(2 * time.Minute))
	if got, err := s.VerifyToken(ctx, secret); err != nil || got.ID != tok.ID {
		t.Fatalf("failed write refused the token: %+v %v", got, err)
	}
	if !strings.Contains(buf.String(), "refused") || strings.Contains(buf.String(), secret) {
		t.Fatalf("log: %s", buf.String())
	}
}
