// Package store opens the SQLite database and applies schema migrations.
package store

import (
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"syscall"

	_ "modernc.org/sqlite"
)

//go:embed migrations/*.sql
var migrationFS embed.FS

// ErrLocked means another process already holds the data directory.
var ErrLocked = errors.New("data directory is in use by another process")

type Store struct {
	DB  *sql.DB
	Dir string

	lock *os.File
}

// Open creates dataDir if needed, locks it, and returns a migrated database.
func Open(dataDir string) (*Store, error) {
	dataDir, err := filepath.Abs(dataDir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, err
	}
	// MkdirAll leaves an existing directory's mode alone; the job user must not read it.
	if err := os.Chmod(dataDir, 0o700); err != nil {
		return nil, err
	}
	lock, err := os.OpenFile(filepath.Join(dataDir, "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lock.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrLocked
		}
		return nil, err
	}
	s := &Store{Dir: dataDir, lock: lock}
	if err := s.open(); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) open() error {
	dbPath := filepath.Join(s.Dir, "croniche.db")
	// Create the file first so it gets 0600 instead of the driver's default.
	f, err := os.OpenFile(dbPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	f.Close()

	q := url.Values{"_pragma": {"journal_mode(WAL)", "busy_timeout(5000)", "foreign_keys(1)"}, "_txlock": {"immediate"}}
	dsn := (&url.URL{Scheme: "file", Path: dbPath, RawQuery: q.Encode()}).String()
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return err
	}
	// One connection: never run a query while holding an open *sql.Rows,
	// or it deadlocks waiting for the only connection.
	db.SetMaxOpenConns(1)
	s.DB = db
	return migrate(db)
}

func migrate(db *sql.DB) error {
	files, err := migrationFS.ReadDir("migrations")
	if err != nil {
		return err
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Name() < files[j].Name() })

	var current int
	if err := db.QueryRow("PRAGMA user_version").Scan(&current); err != nil {
		return err
	}
	if current > len(files) {
		return fmt.Errorf("database schema version %d is newer than this binary supports (%d)", current, len(files))
	}
	for i := current; i < len(files); i++ {
		body, err := migrationFS.ReadFile("migrations/" + files[i].Name())
		if err != nil {
			return err
		}
		if err := applyMigration(db, string(body), i+1); err != nil {
			return fmt.Errorf("migration %s: %w", files[i].Name(), err)
		}
	}
	return nil
}

func applyMigration(db *sql.DB, body string, version int) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(body); err != nil {
		return err
	}
	// PRAGMA does not accept bound parameters; version is an int we computed.
	if _, err := tx.Exec(fmt.Sprintf("PRAGMA user_version = %d", version)); err != nil {
		return err
	}
	return tx.Commit()
}

// Close closes the database and releases the directory lock.
func (s *Store) Close() error {
	var err error
	if s.DB != nil {
		err = s.DB.Close()
	}
	if s.lock != nil {
		s.lock.Close() // closing the file releases the flock
	}
	return err
}
