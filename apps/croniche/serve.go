package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"syscall"
	"time"

	"github.com/KuaqSon/croniche/apps/croniche/internal/runner"
	"github.com/KuaqSon/croniche/apps/croniche/internal/schedule"
	"github.com/KuaqSon/croniche/apps/croniche/internal/secret"
	"github.com/KuaqSon/croniche/apps/croniche/internal/service"
	"github.com/KuaqSon/croniche/apps/croniche/internal/store"
)

const cleanupEvery = time.Hour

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
// variable exists: otherwise a new key would silently orphan the stored secrets.
func openBox(db *sql.DB, keyPath string) (*secret.Box, error) {
	var has bool
	if err := db.QueryRow(`SELECT EXISTS (SELECT 1 FROM variables WHERE kind='secret')`).Scan(&has); err != nil {
		return nil, err
	}
	box, err := secret.OpenBox(keyPath, !has)
	if err != nil && has {
		return nil, fmt.Errorf("secret variables exist but the key cannot be loaded (refusing to create a new one): %w", err)
	}
	return box, err
}

// serve runs the scheduler until ctx is cancelled, then shuts down in order.
func serve(ctx context.Context, dataDir, runnerSocket, keyPath string) error {
	syscall.Umask(0o077)
	st, err := store.Open(dataDir)
	if err != nil {
		return err
	}
	defer st.Close()
	box, err := openBox(st.DB, keyPath)
	if err != nil {
		return err
	}
	svc := service.New(service.Config{Store: st, Box: box, Runner: runner.Client{Socket: runnerSocket}})
	if err := svc.RecoverRuns(ctx); err != nil {
		return fmt.Errorf("recover runs: %w", err)
	}
	sched := jobScheduler{schedule.New(svc.Fire)}
	svc.SetScheduler(sched)
	jobs, err := svc.ListJobs(ctx, 0, 0)
	if err != nil {
		return fmt.Errorf("load jobs: %w", err)
	}
	for _, j := range jobs {
		if err := sched.Sync(j); err != nil {
			slog.Error("job not scheduled", "job", j.ID, "name", j.Name, "err", err)
		}
	}
	if err := svc.RecordMissed(ctx); err != nil {
		return fmt.Errorf("record missed runs: %w", err)
	}
	sched.Start()
	slog.Info("serving", "data", st.Dir, "jobs", len(jobs), "runner_socket", runnerSocket)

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

	<-ctx.Done()
	slog.Info("shutting down")
	sched.Stop()
	svc.Shutdown()
	stopClean()
	cleaning.Wait()
	return nil // the deferred Close releases the database last
}
