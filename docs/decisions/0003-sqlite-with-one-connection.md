# 0003. Store state in SQLite through one connection

- Date: 2026-12-17
- Status: Accepted

## Context

Croniche targets small servers and should install as one binary with no external services. Every change must be stored together with its audit entry.

## Decision

Use SQLite through the pure Go driver `modernc.org/sqlite`, in WAL mode, with a connection pool of exactly one connection. `croniche serve` holds an exclusive lock on the data directory.

## Alternatives considered

- **`mattn/go-sqlite3`:** faster, but needs CGO, which complicates cross-compiling a static binary.
- **PostgreSQL:** a second service to install and operate.
- **Separate read and write pools:** better read concurrency, not needed at this scale.

## Consequences

Easier:

- Writes are serialized, so there are no `SQLITE_BUSY` errors to handle inside the app.
- Backup is one database file plus the encryption key, which must be stored separately.

Harder:

- Code must never run a query while rows are open, or outside a transaction while one is open: it deadlocks.
- Operations that must be atomic together need functions that accept an existing transaction.
- Other commands cannot open the data directory while `croniche serve` is running.
