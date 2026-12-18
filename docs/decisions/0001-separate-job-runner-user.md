# 0001. Run jobs in a separate runner process under its own user

- Date: 2026-12-16
- Status: Accepted; socket ownership superseded by 0007

## Context

Croniche executes arbitrary shell commands and stores secrets that are injected into jobs. If jobs run as the same OS user as the app, any job can read the database and the encryption key, which defeats encrypting secrets at rest. Jobs also need access to scripts that already belong to an existing user on the VPS.

Nothing should require root, and a job that exhausts memory must not take down the app.

## Decision

Ship one binary that runs as two systemd services:

- `croniche serve` runs as `croniche`. It owns the web UI, MCP server, scheduler, SQLite database, encryption key, and log files.
- `croniche runner` runs as an existing non-root user chosen at install time (e.g. `deploy`). It executes jobs, enforces timeouts, kills process groups, and returns output and exit codes.

They communicate over a Unix socket created by systemd socket activation with `SocketUser=croniche` and `SocketMode=0600`, so jobs cannot connect to it. The app sends each job only the variables assigned to it.

If the connection drops, the runner stops its running jobs and the app records those runs as `interrupted`. All jobs share one runner user in v1.

## Alternatives considered

- **Same user for app and jobs:** simplest, but every job can read all secrets and the key.
- **App switches user with `sudo`:** needs sudoers configuration, and the app cannot directly signal processes owned by another user, which complicates timeouts.
- **App runs as root and drops privileges per job:** a web vulnerability would become root access.

## Consequences

Easier:

- Jobs cannot read the database, the key, or stored logs.
- App and jobs live in separate cgroups, so memory limits on the app do not count job usage.
- More job users can be supported later by running one runner per user.

Harder:

- There is an internal protocol and a second service to maintain.
- Restarting or upgrading the app interrupts running jobs.

Not covered:

- Isolation is lost if the runner user has passwordless `sudo` or belongs to the `docker` group.
- Concurrent jobs share a user and can read each other's environment.
- Anyone who takes over the web account can still run commands as the runner user.
