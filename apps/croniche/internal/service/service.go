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

	TelegramAPI string // Bot API root; empty means https://api.telegram.org
}

type Service struct {
	db     *sql.DB
	box    *secret.Box
	runner Runner
	now    func() time.Time
	dir    string // data directory; run logs live under dir/logs

	telegramAPI string

	runnerMargin time.Duration // how long past a job's timeout the runner may take to answer

	afterFunc func(time.Duration, func()) *time.Timer // time.AfterFunc; tests replace it

	runMu   sync.Mutex
	busy    map[int64]busyEntry     // jobs with a run in flight or a delete in progress
	retries map[int64]*pendingRetry // the next attempt of a job's failed run, waiting for its timer
	closing bool
	notices map[int64]*notice // last proposal message per token
	wg      sync.WaitGroup    // started runs; Add only under runMu while !closing
	runCtx  context.Context
	cancel  context.CancelFunc

	cleanupMu sync.Mutex // one cleanup or size check at a time

	hashSlot chan struct{} // holds a token while a password is being hashed: one at a time

	jobMu sync.Mutex // held across a job write's commit and its scheduler notification
	sched Scheduler
}

func New(c Config) *Service {
	now := c.Now
	if now == nil {
		now = time.Now
	}
	runCtx, cancel := context.WithCancel(context.Background())
	return &Service{db: c.Store.DB, box: c.Box, runner: c.Runner, now: now, dir: c.Store.Dir, telegramAPI: c.TelegramAPI,
		runnerMargin: time.Minute, busy: map[int64]busyEntry{}, retries: map[int64]*pendingRetry{}, notices: map[int64]*notice{}, afterFunc: time.AfterFunc, runCtx: runCtx, cancel: cancel,
		hashSlot: make(chan struct{}, 1)}
}

// Actor is who performed an action: Type is "user" (the signed-in admin),
// "token" or "cli" (a command run on the host, with ID 0).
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
	ErrJobRunning    = errors.New("job is running")
	ErrLogGone       = errors.New("run log is no longer available")
	ErrShuttingDown  = errors.New("app is shutting down")
	ErrRunFinished   = errors.New("run already finished")
	ErrStopPending   = errors.New("stop requested; the run has not ended yet")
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
