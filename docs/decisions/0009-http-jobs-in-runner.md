# 0009. Send HTTP jobs from the runner

- Date: 2026-12-19
- Status: Accepted

## Context
Besides shell commands, a common job is a call to an external HTTP API. Writing it as a shell job means hand-written `curl` with careful quoting, `-f` to fail on errors, and care to keep secrets out of the log. [ADR 0001](0001-separate-job-runner-user.md) separates the app user (`croniche`, which holds the database and the key) from the job user (`runner`), and the app itself never executes job work.

## Decision
A job has a `kind`: `shell` (the default, also for old payloads without the field) or `http`. An HTTP job stores `method`, `url`, `headers`, `body` and `expect_status` instead of a command and working directory. The app sends that spec to the runner over the existing socket, and the runner sends the request with Go's `net/http`.

- **Variables:** only the braced form `${NAME}` is replaced, in the URL, header values and body, from the job's environment (its env plus the variables assigned to it). Bare `$NAME` stays as written so JSON bodies are not mangled, and unknown names stay as written. Substitution happens in the runner, so secrets travel over the socket as they already do for shell jobs.
- **Log:** `> METHOD <URL as written, before substitution>`, then `< <status>`, then the response body, under the existing log size cap and secret masking. Transport and URL errors are logged as `error: ...` without the expanded URL.
- **Result:** the run succeeds when the status matches `expect_status`, or is any 2xx when it is `0`. Otherwise exit code 1 with `expected <2xx|N>, got <N>`. Network and parse errors are exit code 1. The job timeout gives a timed-out run; Stop gives an interrupted run.
- **Transport:** Go's default redirect policy (at most 10, `Authorization` dropped when the host changes), TLS always verified, proxy from the runner's environment. A `Host` header is rejected at validation.
- **Old runners:** for an HTTP job the app also sends a fallback command, `echo "croniche-runner is too old for HTTP jobs; restart it" >&2; exit 1`. A new runner ignores the command when the HTTP spec is present; a runner that was not restarted after an upgrade fails loudly instead of reporting a false success.

## Alternatives considered
- **`serve` sends the request:** less code and no protocol change, but the request would leave from the `croniche` user, which holds the database and the key, and it would cost memory and goroutines in the app. That breaks ADR 0001.
- **Generate a `curl` command from the form:** depends on `curl` being installed on the server, and generated quoting is fragile.

## Consequences
HTTP calls need no shell quoting, and their secrets are masked like any other job output. The runner protocol gains one field, so the app and the runner must be upgraded together; the Upgrade steps already restart both services, and the fallback command makes a missed restart visible. There is no file or multipart body, no auth helper and no check of the response body; a job that needs those stays a shell job.
