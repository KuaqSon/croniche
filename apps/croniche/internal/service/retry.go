package service

import "time"

// maxRetryDelay caps the wait before any one retry.
const maxRetryDelay = 6 * time.Hour

// pendingRetry is the next attempt of a failed run, waiting for its timer.
// A timer that fires after its retry was cancelled finds another pointer, or
// none, in Service.retries and does nothing.
type pendingRetry struct {
	timer   *time.Timer
	trigger string
	at      *time.Time // the failed run's scheduled instant; nil for a manual run
	attempt int
}

// retryDelay is how long attempt (2 or more) waits after the previous one
// ended: backoffSec, doubled for each earlier retry, at most six hours.
func retryDelay(backoffSec, attempt int) time.Duration {
	d := time.Duration(backoffSec) * time.Second
	for range attempt - 2 {
		if d >= maxRetryDelay {
			break
		}
		d *= 2
	}
	return min(d, maxRetryDelay)
}

// stopRetryLocked drops the job's pending retry; the caller holds runMu.
func (s *Service) stopRetryLocked(id int64) {
	if p := s.retries[id]; p != nil {
		p.timer.Stop()
		delete(s.retries, id)
	}
}

// cancelRetries drops the jobs' pending retries and keeps a run of them that
// is in flight from scheduling one. It takes runMu, so a caller holding jobMu
// keeps the lock order.
func (s *Service) cancelRetries(ids ...int64) {
	s.runMu.Lock()
	defer s.runMu.Unlock()
	for _, id := range ids {
		s.stopRetryLocked(id)
		if e, ok := s.busy[id]; ok {
			e.noRetry = true
			s.busy[id] = e
		}
	}
}

// finish releases the job after an attempt and schedules the next one when
// the attempt failed or timed out and the job allows more. The last attempt
// that does not succeed is alerted, unless the app is shutting down. The
// caller still holds its wg count, which alert needs.
func (s *Service) finish(jobID int64, l launch, status string, shutdown bool) {
	s.runMu.Lock()
	e := s.busy[jobID]
	delete(s.busy, jobID)
	retry := (status == "failed" || status == "timeout") && l.attempt <= l.retryMax && !e.noRetry && !s.closing
	if retry {
		p := &pendingRetry{trigger: l.trigger, at: l.at, attempt: l.attempt + 1}
		// the callback blocks on runMu until p is stored
		p.timer = s.afterFunc(retryDelay(l.backoffSec, p.attempt), func() { s.fireRetry(jobID, p) })
		s.retries[jobID] = p
	}
	s.runMu.Unlock()
	if !retry && status != "success" && !shutdown {
		s.alert(l.runID)
	}
}

// fireRetry starts a pending retry, unless it was cancelled meanwhile. It
// claims the job like Fire does, so a busy job gets a skipped row.
func (s *Service) fireRetry(jobID int64, p *pendingRetry) {
	s.runMu.Lock()
	if s.retries[jobID] != p {
		s.runMu.Unlock()
		return
	}
	delete(s.retries, jobID)
	r := s.claimLocked(jobID, p.at)
	s.runMu.Unlock()
	s.start(jobID, r, p.trigger, p.at, p.attempt)
}
