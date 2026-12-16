package service

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/KuaqSon/croniche/apps/croniche/internal/secret"
	"github.com/KuaqSon/croniche/apps/croniche/internal/store"
)

var (
	ctx   = context.Background()
	actor = Actor{Type: "user", ID: 1}
)

func newTestService(t *testing.T) *Service {
	t.Helper()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	box, err := secret.OpenBox(filepath.Join(t.TempDir(), "key"), true)
	if err != nil {
		t.Fatal(err)
	}
	fixed := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	return New(Config{Store: st, Box: box, Now: func() time.Time { return fixed }})
}

func str(s string) *string { return &s }

func mustExec(t *testing.T, s *Service, q string, args ...any) {
	t.Helper()
	if _, err := s.db.Exec(q, args...); err != nil {
		t.Fatal(err)
	}
}

// allAudit returns every audit row's before and after joined into one string.
func allAudit(t *testing.T, s *Service) string {
	t.Helper()
	rows, err := s.db.Query(`SELECT action, target, COALESCE(before,''), COALESCE(after,'') FROM audit_log ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var b strings.Builder
	for rows.Next() {
		var a, tg, bf, af string
		if err := rows.Scan(&a, &tg, &bf, &af); err != nil {
			t.Fatal(err)
		}
		b.WriteString(a + "|" + tg + "|" + bf + "|" + af + "\n")
	}
	return b.String()
}
