# 0008. In-memory retry timers

- Date: 2026-12-18
- Status: Accepted

## Context
Jobs can retry a failed or timed-out run up to `retry_max` times with exponential backoff. A pending retry has to survive the wait and must not double-run a job, run a deleted or disabled job, or hide the failure behind it. Croniche is one process with one SQLite connection.

## Decision
Pending retries are `time.Timer`s in the service, keyed by job id and guarded by the run mutex. Each attempt is a `runs` row with the same `scheduled_at` and `attempt + 1`; the existing `UNIQUE (job_id, scheduled_at, attempt)` dedupes them. A scheduled fire, an edit, a disable, a delete or shutdown cancels the pending retry. Every cancelled retry alerts the failure behind it, except on delete and shutdown. A stopped run is never retried. Pending retries are lost when `serve` restarts, and the README says so.

## Alternatives considered
- A `pending_retries` table replayed at startup: survives restarts, but adds a migration, a replay path and a new double-run risk across restarts for a rare event.
- Reusing the scheduler (go-cron) with one-shot entries: the library has no one-shot entries and no cancel by key.

## Consequences
Simple and race-free with the existing lock order (job mutex before run mutex; the timer callback takes only the run mutex). A restart or upgrade during a retry wait drops that retry and its alert. If that becomes a problem, persist pending retries in a table and replay them at startup.
