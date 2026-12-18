# AGENTS.md

Instructions for every AI agent (Claude Code, Codex, …) working in this repository. This is the single source of rules: edit here, not in agent-specific files.

## State of the repo

`apps/croniche/` is the first domain (a Go module: self-hosted cron manager). The workspace template layout below still applies to everything else.

## Layout

- `apps/`: the actual project source code, split into one subdirectory per domain (e.g. `apps/frontend/`, `apps/backend/`, `apps/worker/`). Run each domain's commands from inside its own directory.
- `docs/base/`: stable reference docs for the project.
- `docs/decisions/`: architecture decision records (why A over B). Committed.
- `docs/running/`: in-progress working docs: plans, specs, per-task notes, and progress tracking while an agent runs.
- `docs/.private/`: private notes (accounts, personal notes, API keys). Agents may read it for reference.
- `tools/`: helper scripts and tooling.
- `assets/`: design sources only (mockups, original design files). Assets the app actually ships or serves (icons, images, fonts) belong inside their domain in `apps/`, never here.
- `var/`: scratch data and generated output (Unix `/var` style).

## Hard rules

- **NEVER mention `docs/running/` or `docs/.private/` anywhere in code or implementation.** This means no paths, no imports, no comments, no config entries, no test fixtures, no commit messages, and no content copied from them. Code in `apps/` must work and read correctly as if these folders did not exist. Never copy a secret from `docs/.private/` into code or config; use env vars instead.
- **Never commit files in `docs/running/`, `docs/.private/`, or `var/`.** `.gitignore` enforces this (only their `.keep` files are tracked); don't force-add (`git add -f`) anything there.

## 1. Start of every session

1. Check `docs/running/` for an in-progress task file. If one matches the current request, resume from its progress log instead of starting over.
2. Skim `docs/decisions/` before proposing anything architectural, so you don't reopen a settled choice. To change one, say so explicitly and write a new record that supersedes it.

## 2. Plans and task files (`docs/running/`)

**Every plan, spec, or design doc goes in `docs/running/`, whatever tool or skill produces it.** This overrides any tool's default location (e.g. `docs/superpowers/`, `~/.claude/plans/`).

For any task that takes more than a few steps, create `docs/running/YYYY-MM-DD-<task-slug>.md` before writing code:

```markdown
# <Task title>

## Goal
What done looks like, in 1–3 lines.

## Plan
- [ ] Step 1
- [ ] Step 2

## Progress log
- YYYY-MM-DD HH:MM: what was done, what was found, what's next.

## Open questions
```

- Tick plan items and append to the progress log as you go, not at the end. The file must let a fresh session (of either agent) pick up the work with no other context.
- When the plan changes, edit the plan and log why.
- When the task is finished, add a final log entry. Any decision worth keeping goes to `docs/decisions/`, because `docs/running/` is never committed.

## 3. Decision records (`docs/decisions/`)

Write one when you choose a framework, library, data model, protocol, or structure that would be costly to reverse.

File name: `NNNN-<slug>.md` (zero-padded, incrementing). Template:

```markdown
# NNNN. <Title>

- Date: YYYY-MM-DD
- Status: Accepted | Superseded by NNNN

## Context
The problem and the constraints.

## Decision
What was chosen.

## Alternatives considered
What was rejected, and why.

## Consequences
What this makes easier and what it makes harder.
```

Never rewrite an accepted record. Supersede it with a new one and update the old one's `Status`.

## 4. Working in `apps/`

- Keep a task inside one domain when possible. If a change spans domains (e.g. an API change touching `backend` and `frontend`), list every affected domain in the plan.
- Each domain owns its own dependencies, config, and `.env`. Commit a `.env.example` listing every variable without real values.
- When you create a new domain, add its setup, run, test, and lint commands to this file.

### `apps/croniche` (Go)

Run from `apps/croniche/`:

- Test: `go test -race ./...` (`-race` needs CGO; without it use `go test ./...`)
- Vet: `go vet ./...`
- Format: `gofmt -l .` (must print nothing)
- Build: `CGO_ENABLED=0 go build -ldflags "-s -w" -o croniche .`
- Serve: `./croniche serve -data <dir> -runner-socket <path> [-key <path>] [-port <n>] [-telegram-api <url>]` (the key defaults to `<dir>/secret.key`; HTTP listens on `127.0.0.1:<port>`, default 8080, `0` lets the system choose and the `serving` log line shows the address; `-telegram-api` points alerts at another Bot API root, for tests)
- Admin: `./croniche admin -data <dir> -username <name>` creates the login account, or resets its name and password and logs out every session; stop `serve` first. The password is typed twice on a terminal, or read as one line from stdin
- Version: `./croniche version` prints the module version and the commit it was built from
- Runner: `./croniche runner -socket <path>` creates a 0600 socket for development; without `-socket` it takes the socket systemd passes on fd 3
- CSS (after changing templates or `internal/web/styles/app.css`): `go generate ./internal/web`; check it is current with `CRONICHE_CSS=1 go test -run CSSUpToDate ./internal/web/`
- MCP: create a token on the Tokens page, then point an MCP client (streamable HTTP) at `http://127.0.0.1:<port>/mcp` with the header `Authorization: Bearer <token>`
- E2E (real binaries, about a minute): `CRONICHE_E2E=1 go test -run E2E -v .`
- Isolation (needs Linux and root, so use Docker): `docker run --rm -v "$PWD":/src:ro -w /src -e CRONICHE_ISOLATION=1 golang:1.27 go test -run 'Isolation|NotDumpable' -v .`

The shipped binary is built with `CGO_ENABLED=0` and must not need CGO.

Production install, upgrade, backup and troubleshooting (systemd units and nginx site in `deploy/`): `apps/croniche/README.md`. Keep its commands exact: they are meant to be pasted as written.

## 5. Before saying "done"

- Run the domain's typecheck, lint, and tests, and exercise the change for real where possible. Report what you ran and the results, failures included.
- If you couldn't verify something, say so. Don't claim it works.

## 6. Commit messages

Follow [Conventional Commits](https://www.conventionalcommits.org/). A commit message is a **single subject line only**: no body, no footer, no trailers (e.g. no `Co-Authored-By`).

```
<type>(<scope>): <description>
```

- `type`: one of `feat`, `fix`, `refactor`, `perf`, `test`, `docs`, `style`, `build`, `ci`, `chore`, `revert`.
- `scope`: the domain under `apps/` (e.g. `frontend`, `backend`, `worker`), or `docs` / `tools` for those folders. Omit it for repo-wide changes.
- `description`: imperative mood, lowercase, no trailing period, about 72 characters max for the whole line.
- Breaking change: add `!` before the colon (e.g. `feat(backend)!: drop v1 auth endpoints`), since there is no footer.

Examples:

```
feat(frontend): add login form validation
fix(worker): retry failed jobs with backoff
docs: add decision record for database choice
```

## 7. Ask first

Stop and ask the user before you:
- add a new domain, or a major dependency or framework;
- delete files or data, rewrite git history, or push;
- act on requirements that are ambiguous enough to change the design.

## 8. Language

- Reply to the user in the language they write in.
- Code, comments, commit messages, and files in `docs/base/` and `docs/decisions/` are written in English.
