# Croniche

Croniche is a self-hosted cron manager for a single server. It replaces a hand-edited crontab with a web UI, keeps the output of every run, and lets AI agents read and propose changes to jobs over MCP, with a human approving each change.

It is one Go binary with no external services: SQLite for storage, no CGO, no Node at build time.

## Features

- **Web UI** to create, edit, enable, disable and run jobs, with an audit log of changes.
- **Schedules** in cron syntax with a time zone per job; runs missed while the server was down are recorded, and a run that would overlap the previous one is skipped.
- **Run logs**: output, exit code and duration of every run, with timeouts and automatic cleanup.
- **Variables and secrets** assigned per job; secrets are encrypted at rest with AES-256-GCM.
- **Telegram alerts** when a run fails, times out or is interrupted.
- **MCP endpoint for AI agents** with scoped API tokens (`read`, `operate`, `write`). Job changes proposed by an agent wait for approval in the web UI.

## Architecture

```text
browser / MCP client
        │ HTTPS
      nginx  (TLS, HSTS)
        │ http://127.0.0.1:890
 croniche serve   user croniche   web UI, MCP, scheduler, SQLite, secret key
        │ Unix socket /run/croniche/runner.sock (systemd socket activation)
 croniche runner  job user        runs each job, enforces timeouts
```

`serve` and `runner` are the same binary running as two systemd services under different users, so jobs cannot read the database, the key or the logs. The reasons behind this and other choices are in [`docs/decisions/`](docs/decisions/).

## Quick start (local development)

Needs Go 1.26 or newer. From `apps/croniche`:

```sh
CGO_ENABLED=0 go build -ldflags "-s -w" -o croniche .
./croniche runner -socket /tmp/croniche-runner.sock &
mkdir -m 0700 /tmp/croniche-data
./croniche admin -data /tmp/croniche-data -username admin
./croniche serve -data /tmp/croniche-data -runner-socket /tmp/croniche-runner.sock
```

`admin` asks for a password of at least 12 characters. Then open `http://127.0.0.1:8080`. In this setup jobs run as your own user.

For a production install with systemd, nginx and TLS, plus upgrades and backups, see [`apps/croniche/README.md`](apps/croniche/README.md).

## Repository layout

- `apps/croniche/`: the Go module (commands, `internal/` packages, `deploy/` units and nginx site).
- `docs/decisions/`: architecture decision records.
- `AGENTS.md`: rules and commands for coding agents (Claude Code reads it through `CLAUDE.md`). It lists the test, lint and build commands, and is the quickest way to learn how to work on the code.

## License

[MIT](LICENSE)
