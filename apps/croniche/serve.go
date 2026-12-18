package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/KuaqSon/croniche/apps/croniche/internal/runner"
	"github.com/KuaqSon/croniche/apps/croniche/internal/schedule"
	"github.com/KuaqSon/croniche/apps/croniche/internal/secret"
	"github.com/KuaqSon/croniche/apps/croniche/internal/service"
	"github.com/KuaqSon/croniche/apps/croniche/internal/store"
	"github.com/KuaqSon/croniche/apps/croniche/internal/web"
)

const (
	cleanupEvery    = time.Hour
	shutdownTimeout = 5 * time.Second
)

type serveConfig struct {
	dataDir, runnerSocket, keyPath string
	port                           int    // 0 lets the system choose
	telegramAPI                    string // empty means the official Bot API
}

// jobScheduler adapts the scheduler to the service's job change notifications.
type jobScheduler struct{ *schedule.Scheduler }

func (s jobScheduler) Sync(j service.Job) error {
	if !j.Enabled {
		s.Remove(j.ID)
		return nil
	}
	return s.Set(j.ID, j.Schedule, j.Timezone)
}

// openBox loads the secret key. A missing key is created only while no secret
// variable or Telegram token exists: otherwise a new key would silently orphan the stored secrets.
func openBox(db *sql.DB, keyPath string) (*secret.Box, error) {
	var has bool
	if err := db.QueryRow(`SELECT EXISTS (SELECT 1 FROM variables WHERE kind='secret')`).Scan(&has); err != nil {
		return nil, err
	}
	if !has {
		var err error
		if has, err = service.HasTelegramToken(db); err != nil {
			return nil, err
		}
	}
	box, err := secret.OpenBox(keyPath, !has)
	if err != nil && has {
		return nil, fmt.Errorf("encrypted data exists (secret variables or the Telegram token) but the key cannot be loaded (refusing to create a new one): %w", err)
	}
	return box, err
}

// httpServer is the site's server. Every handler holds handlers for reading
// while it runs, so stop can wait for them: http.Server.Close does not.
type httpServer struct {
	*http.Server
	handlers sync.RWMutex
}

func newHTTPServer(h http.Handler) *httpServer {
	s := &httpServer{}
	s.Server = &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			s.handlers.RLock()
			defer s.handlers.RUnlock()
			h.ServeHTTP(w, r)
		}),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
		ErrorLog:          slog.NewLogLogger(slog.Default().Handler(), slog.LevelWarn), // handler panics and accept errors
	}
	return s
}

// stop lets requests finish for up to timeout, then closes every connection,
// which cancels the requests still running, and returns once their handlers
// have returned, so none meets the database closed after it. A handler that
// starts later waits until the process exits.
func (s *httpServer) stop(timeout time.Duration) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if err := s.Shutdown(ctx); err != nil {
		s.Close()
	}
	s.handlers.Lock()
}

// startupErr reports a failed startup step, unless a stop signal cancelled it:
// the step's transaction rolled back, so serve stops cleanly instead.
func startupErr(ctx context.Context, step string, err error) error {
	if ctx.Err() != nil && errors.Is(err, context.Canceled) {
		slog.Info("stopped during startup")
		return nil
	}
	return fmt.Errorf("%s: %w", step, err)
}

// serve runs the scheduler until ctx is cancelled, then shuts down in order.
func serve(ctx context.Context, c serveConfig) error {
	// A missing directory is created below, by the user running serve.
	if err := checkOwner(c.dataDir, geteuid()); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	syscall.Umask(0o077)
	st, err := store.Open(c.dataDir)
	if err != nil {
		return err
	}
	defer st.Close()
	box, err := openBox(st.DB, c.keyPath)
	if err != nil {
		return err
	}
	// Open the port before anything runs, so a conflict stops serve with the data untouched.
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(c.port)))
	if err != nil {
		return fmt.Errorf("port %d: %w", c.port, err)
	}
	defer ln.Close()
	svc := service.New(service.Config{Store: st, Box: box, Runner: runner.Client{Socket: c.runnerSocket}, TelegramAPI: c.telegramAPI})
	if err := svc.RecoverRuns(ctx); err != nil {
		return startupErr(ctx, "recover runs", err)
	}
	sched := jobScheduler{schedule.New(svc.Fire)}
	svc.SetScheduler(sched)
	jobs, err := svc.ListJobs(ctx, service.JobFilter{}, 0, 0)
	if err != nil {
		return startupErr(ctx, "load jobs", err)
	}
	for _, j := range jobs {
		if err := sched.Sync(j); err != nil {
			slog.Error("job not scheduled", "job", j.ID, "name", j.Name, "err", err)
		}
	}
	if err := svc.RecordMissed(ctx); err != nil {
		return startupErr(ctx, "record missed runs", err)
	}
	if ok, err := svc.HasAdmin(ctx); err != nil {
		return startupErr(ctx, "check account", err)
	} else if !ok {
		slog.Warn(`no account yet: stop serve and run "croniche admin"`)
	}
	sched.Start()
	srv := newHTTPServer(web.New(svc, nil))
	httpErr := make(chan error, 1)
	go func() { httpErr <- srv.Serve(ln) }()
	slog.Info("serving", "data", st.Dir, "jobs", len(jobs), "runner_socket", c.runnerSocket, "http", ln.Addr().String())

	cleanCtx, stopClean := context.WithCancel(context.Background())
	var cleaning sync.WaitGroup
	cleaning.Add(1)
	go func() {
		defer cleaning.Done()
		for t := time.NewTimer(0); ; t.Reset(cleanupEvery) {
			select {
			case <-cleanCtx.Done():
				t.Stop()
				return
			case <-t.C:
			}
			if err := svc.Cleanup(cleanCtx); err != nil && !errors.Is(err, context.Canceled) {
				slog.Error("cleanup", "err", err)
			}
		}
	}()

	var result error
	select {
	case <-ctx.Done():
	case err := <-httpErr:
		if !errors.Is(err, http.ErrServerClosed) {
			slog.Error("http server", "err", err)
			result = fmt.Errorf("http server: %w", err)
		}
	}
	slog.Info("shutting down")
	srv.stop(shutdownTimeout)
	sched.Stop()
	svc.Shutdown()
	stopClean()
	cleaning.Wait()
	return result // the deferred Close releases the database last
}
