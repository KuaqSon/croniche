# 0004. One account with server-side sessions

- Date: 2026-12-17
- Status: Accepted

## Context

Croniche is a single-user tool that runs commands on the server, so the web login is the main protection. It listens on `127.0.0.1` behind a reverse proxy that terminates TLS. It must stay small: one binary, no extra services.

## Decision

- **One account.** The database enforces it with `CHECK (id = 1)`. Passwords are hashed with argon2id, one hash at a time, so parallel logins do not multiply memory use.
- **Sessions live on the server.** The cookie holds a random 32-byte token and the database keeps only its SHA-256. A session expires after exactly 7 days and is never extended. Resetting the password deletes every session.
- **Cookie** `__Host-croniche`: `HttpOnly`, `Secure`, `SameSite=Strict`, `Path=/`.
- **CSRF** is handled by Go's `http.CrossOriginProtection` together with `SameSite=Strict`, with no token in forms. `Referrer-Policy` is `same-origin`, because `no-referrer` makes browsers send `Origin: null`.
- **Brute force:** at most 5 failed logins per client IP in 15 minutes, counted in memory.
- **The account is created by `croniche admin` while `serve` is stopped.** The command takes the same lock on the data directory as `serve`, so the two never run together. Running it again resets the name and password, which is also the recovery path.

## Alternatives considered

- **Signed cookies (JWT or similar):** cannot be revoked, so logout and password reset would not end a session.
- **CSRF tokens in forms:** more code and state for the same protection in current browsers.
- **Creating the account in the web UI on first start:** anyone who reaches the port first would own the server.
- **Several accounts:** not needed, and roles would be a large design.

## Consequences

Easier:

- Logout and password reset take effect immediately.
- A stolen database does not contain usable session tokens or passwords.

Harder:

- Restarting `serve` clears the failed-login counters.
- Processes on the same host can reach the port and set their own `X-Forwarded-For`, which avoids the per-IP limit. The 12-character minimum password is the remaining defence.
- Recovering a forgotten password needs shell access and a stopped `serve`.
- `SameSite=Strict` shows the login page when a user follows a link from another site, even with a valid session.
