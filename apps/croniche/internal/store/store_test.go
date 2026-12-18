package store

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"
)

func pragma(t *testing.T, s *Store, name string) string {
	t.Helper()
	var v string
	if err := s.DB.QueryRow("PRAGMA " + name).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestOpenMigratesAndReopens(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(`INSERT INTO settings(key, value) VALUES ('k', CAST('v' AS BLOB))`); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	s, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for name, want := range map[string]string{"user_version": "5", "journal_mode": "wal", "foreign_keys": "1"} {
		if got := pragma(t, s, name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	var v string
	if err := s.DB.QueryRow(`SELECT value FROM settings WHERE key = 'k'`).Scan(&v); err != nil || v != "v" {
		t.Fatalf("data lost: %q, %v", v, err)
	}
}

func TestOpenLocksDir(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := Open(dir); !errors.Is(err, ErrLocked) {
		t.Fatalf("err = %v, want ErrLocked", err)
	}
}

func TestOpenPermissions(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for path, want := range map[string]os.FileMode{dir: 0o700, filepath.Join(dir, "croniche.db"): 0o600} {
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := fi.Mode().Perm(); got != want {
			t.Errorf("%s mode = %o, want %o", path, got, want)
		}
	}
}

func TestOpenRejectsNewerSchema(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec("PRAGMA user_version = 999"); err != nil {
		t.Fatal(err)
	}
	s.Close()

	if _, err := Open(dir); err == nil {
		t.Fatal("expected error for newer schema")
	}
	// the failed Open must have released the lock and left the schema untouched
	db, err := sql.Open("sqlite", filepath.Join(dir, "croniche.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var v int
	if err := db.QueryRow("PRAGMA user_version").Scan(&v); err != nil || v != 999 {
		t.Fatalf("user_version = %d, %v", v, err)
	}
}

func TestOpenRelativeDir(t *testing.T) {
	t.Chdir(t.TempDir())
	s, err := Open("data")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if !filepath.IsAbs(s.Dir) {
		t.Errorf("Dir = %q, want absolute", s.Dir)
	}
}

func TestOpenTightensExistingDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	fi, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := fi.Mode().Perm(); got != 0o700 {
		t.Errorf("mode = %o, want 700", got)
	}
}

// Migration 005 rejects pending changes left by tokens revoked before revoking did that itself.
func TestMigration005RejectsChangesOfRevokedTokens(t *testing.T) {
	db, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "c.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	files, _ := migrationFS.ReadDir("migrations")
	for i, f := range files[:4] {
		body, _ := migrationFS.ReadFile("migrations/" + f.Name())
		if err := applyMigration(db, string(body), i+1); err != nil {
			t.Fatal(err)
		}
	}
	for _, q := range []string{
		`INSERT INTO api_tokens(id,name,token_hash,scope,created_at,revoked_at) VALUES(1,'old',x'01','write',1,2),(2,'live',x'02','write',1,NULL)`,
		`INSERT INTO pending_changes(id,action,payload,proposed_by_token,status,created_at) VALUES
			(1,'create','{}',1,'pending',1),(2,'create','{}',2,'pending',1),(3,'create','{}',1,'approved',1)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if err := migrate(db); err != nil {
		t.Fatal(err)
	}
	want := map[int]string{1: "rejected|token revoked|true", 2: "pending||false", 3: "approved||false"}
	for id, w := range want {
		var status, reason string
		var reviewed sql.NullInt64
		if err := db.QueryRow(`SELECT status,reason,reviewed_at FROM pending_changes WHERE id=?`, id).Scan(&status, &reason, &reviewed); err != nil {
			t.Fatal(err)
		}
		got := status + "|" + reason + "|" + map[bool]string{true: "true", false: "false"}[reviewed.Valid && reviewed.Int64 > 1e12]
		if got != w {
			t.Errorf("change %d = %s, want %s", id, got, w)
		}
	}
}
