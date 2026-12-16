# 0002. Use netresearch/go-cron for scheduling

- Date: 2026-12-17
- Status: Accepted

## Context

Croniche needs cron parsing, a time zone per job, and predictable behavior across daylight saving changes. The common choice, `robfig/cron/v3`, has had no maintained release for years, and the fork's authors report unfixed panics in its time zone parsing.

## Decision

Use `github.com/netresearch/go-cron`, pinned to v0.19.0, behind the `internal/schedule` package.

- The parser runs with `DowOrDom` and `StepWildcard`, so day-of-month and day-of-week combine with OR as in crontab. The library's default is AND.
- `@every` and embedded `TZ=` prefixes are rejected. A job has its own time zone field, and intervals would lose their phase on restart.
- The library only triggers. Deduplication, missed runs and history live in the service layer and the database.

## Alternatives considered

- **`robfig/cron/v3`:** widely used, but unmaintained and silently skips jobs in the spring DST gap.
- **Own scheduler:** full control, but cron and DST rules are easy to get wrong.

## Consequences

Easier:

- DST transitions are handled: a skipped time runs once, and a fixed time in a repeated hour runs once.

Harder:

- The library is pre-1.0 and has few users, so upgrades need the time zone and DST tests to pass.
- It remembers fall-back runs only in memory. A restart inside the repeated hour can run a fixed-time job twice.
- After a clock jump or a host suspend, only the first passed instant runs, late; the others are not recorded.
