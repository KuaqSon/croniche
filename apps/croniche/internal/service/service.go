// Package service holds the business logic shared by the web UI and the MCP server.
package service

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"sync"
	"time"

	"github.com/KuaqSon/croniche/apps/croniche/internal/runner"
	"github.com/KuaqSon/croniche/apps/croniche/internal/secret"
	"github.com/KuaqSon/croniche/apps/croniche/internal/store"
)

// Runner executes one job command, streaming its output to out.
type Runner interface {
	Run(ctx context.Context, req runner.Request, out io.Writer) (runner.Result, error)
}

type Config struct {
	Store  *store.Store
	Box    *secret.Box
	Runner Runner
	Now    func() time.Time // nil means time.Now
}

type Service struct {
	db     *sql.DB
	box    *secret.Box
	runner Runner
	now    func() time.Time

	jobMu sync.Mutex // held across a job write's commit and its scheduler notification
	sched Scheduler
}

func New(c Config) *Service {
	now := c.Now
	if now == nil {
		now = time.Now
	}
	return &Service{db: c.Store.DB, box: c.Box, runner: c.Runner, now: now}
}

// Actor is who performed an action: Type is "user" or "token".
type Actor struct {
	Type string
	ID   int64
}

// ValidationError reports a rejected input field. Message never contains a variable's value.
type ValidationError struct{ Field, Message string }

func (e ValidationError) Error() string { return e.Field + ": " + e.Message }

func invalid(field, msg string) error { return &ValidationError{field, msg} }

var (
	ErrNotFound      = errors.New("not found")
	ErrVariableInUse = errors.New("variable is used by a job")
)

// ms converts a time to unix milliseconds UTC.
func ms(t time.Time) int64 { return t.UTC().UnixMilli() }

func fromMS(v int64) time.Time { return time.UnixMilli(v).UTC() }

// inTx runs fn in a transaction, committing only if fn succeeds.
func (s *Service) inTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}
