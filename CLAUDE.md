# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

@AGENTS.md

## Claude Code specifics

- All shared rules live in `AGENTS.md` (also read by Codex). Edit rules there, not here; keep this file for Claude-only notes.
- Superpowers skills (brainstorming, writing-plans, …) must save specs and plans to `docs/running/`, not `docs/superpowers/`, and must not commit them.
- Plan mode already writes to `docs/running/` via `plansDirectory` in `.claude/settings.json`.
