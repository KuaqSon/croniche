package schedule

import (
	"context"
	"log"
	"strconv"
	"strings"
	"sync"
	"time"

	cron "github.com/netresearch/go-cron"
)

// Scheduler calls fire for every scheduled instant of every job that was Set.
// The instant passed to fire is the schedule's time, not the time the callback started.
// The same instant can be delivered more than once (for example when the clock steps back),
// so fire must ignore repeats.
type Scheduler struct {
	mu   sync.Mutex // makes Set and Remove atomic: look up then update or add
	cron *cron.Cron
	fire func(jobID int64, at time.Time)
}

// New returns a stopped scheduler. opts are applied first, so they cannot replace the parser or location.
func New(fire func(jobID int64, at time.Time), opts ...cron.Option) *Scheduler {
	opts = append(opts[:len(opts):len(opts)], cron.WithParser(parser), cron.WithLocation(time.UTC))
	return &Scheduler{cron: cron.New(opts...), fire: fire}
}

// Set adds the job or replaces its schedule. An invalid spec returns an error and keeps the old schedule.
func (s *Scheduler) Set(id int64, spec, tz string) error {
	if err := Validate(spec, tz); err != nil {
		return err
	}
	job := cron.FuncJobWithContext(func(ctx context.Context) {
		defer func() {
			// The library re-panics in its job goroutine, which would end the process.
			if r := recover(); r != nil {
				log.Printf("scheduler: job %d callback panicked: %v", id, r)
			}
		}()
		if info, ok := cron.RunInfoFromContext(ctx); ok {
			s.fire(id, info.ScheduledTime)
		}
	})
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.cron.UpsertJob(fullSpec(strings.TrimSpace(spec), tz), job, cron.WithName(strconv.FormatInt(id, 10)))
	return err
}

// Remove stops scheduling the job. An unknown id is ignored.
func (s *Scheduler) Remove(id int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cron.RemoveByName(strconv.FormatInt(id, 10))
}

// Start begins scheduling; calling it again is a no-op.
func (s *Scheduler) Start() { s.cron.Start() }

// Stop ends scheduling and waits for callbacks that are already running.
func (s *Scheduler) Stop() { s.cron.StopAndWait() }
