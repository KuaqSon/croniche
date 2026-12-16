<div align="center">

<img src=".github/assets/header.svg" alt="vibe-template: one workspace, every agent, same rules" width="100%" />

<a href="#-quick-start">
  <img src="https://readme-typing-svg.demolab.com?font=Fira+Code&weight=500&size=20&pause=1200&color=D97757&center=true&vCenter=true&width=640&lines=Start+building+with+AI+agents+in+minutes;Plans+that+survive+between+sessions;One+rulebook+for+Claude+Code+and+Codex;Scratch+stays+local.+Decisions+get+kept." alt="Typing intro" />
</a>

<br/>

<img src="https://img.shields.io/badge/Claude_Code-ready-D97757?style=for-the-badge&logo=anthropic&logoColor=white" alt="Claude Code ready" />
<img src="https://img.shields.io/badge/Codex-ready-111111?style=for-the-badge&logo=openai&logoColor=white" alt="Codex ready" />
<img src="https://img.shields.io/badge/Conventional_Commits-1.0.0-FE5196?style=for-the-badge&logo=conventionalcommits&logoColor=white" alt="Conventional Commits" />
<img src="https://img.shields.io/badge/License-MIT-6E56CF?style=for-the-badge" alt="MIT License" />

<br/><br/>

**A starter workspace for building apps with AI coding agents.**<br/>
Code, agent rules, decisions and scratch work each get a fixed home,<br/>
so every session starts with the same rules and picks up where the last one stopped.

[Why](#-why) · [Structure](#-structure) · [How a session flows](#-how-a-session-flows) · [Conventions](#-conventions) · [Quick start](#-quick-start)

</div>

---

## ✨ Why

AI agents do their best work when the repo tells them **where things go** and **what not to touch**. Without that, plans scatter, private notes leak into code, and every session starts from zero.

<table>
<tr>
<td width="33%" valign="top">

### 🧭 One rulebook

`AGENTS.md` is loaded automatically by **Codex**, and by **Claude Code** through `CLAUDE.md`. Edit the rules once and both agents follow them.

</td>
<td width="33%" valign="top">

### 🔁 Resumable sessions

Agents keep plans and progress logs in `docs/running/`. A fresh session, from either agent, picks up exactly where the last one stopped.

</td>
<td width="33%" valign="top">

### 🗂️ Keep what matters

Lasting choices become decision records in git. Scratch, private notes and generated output stay on your machine.

</td>
</tr>
</table>

## 🏗️ Structure

```text
vibe-template/
├── 📜 AGENTS.md          shared rules for every agent (source of truth)
├── 🤖 CLAUDE.md          imports AGENTS.md + Claude Code-only notes
├── ⚙️  .claude/           Claude Code project settings
├── 📦 apps/              source code, one folder per domain
│   ├── frontend/
│   ├── backend/
│   └── worker/
├── 📚 docs/
│   ├── base/             stable project reference docs
│   ├── decisions/        architecture decision records
│   ├── running/          plans, specs, progress logs        🔒 local
│   └── .private/         private notes                      🔒 local
├── 🛠️  tools/             helper scripts
├── 🎨 assets/            design sources: mockups, original files
└── 🧪 var/               scratch data and generated output  🔒 local
```

| | Committed to git | Stays local 🔒 |
|---|---|---|
| **Code** | `apps/`, `tools/` | `var/` |
| **Knowledge** | `docs/base/`, `docs/decisions/` | `docs/running/`, `docs/.private/` |
| **Agent setup** | `AGENTS.md`, `CLAUDE.md`, `.claude/` | — |

> [!NOTE]
> `apps/` starts empty. `frontend`, `backend` and `worker` are only examples. Assets the app actually ships (icons, images, fonts) live inside their domain, not in `assets/`.

## 🔄 How a session flows

```mermaid
flowchart LR
    A(["🚀 Session starts"]) --> B{"Task already in<br/>docs/running/?"}
    B -- yes --> C["Resume from<br/>progress log"]
    B -- no --> D["Write a plan in<br/>docs/running/"]
    C --> E["Build in<br/>apps/{domain}/"]
    D --> E
    E --> F["✅ Verify<br/>typecheck · lint · test"]
    F --> G{"Lasting<br/>decision?"}
    G -- yes --> H["📝 docs/decisions/<br/>NNNN-slug.md"]
    G -- no --> I(["💾 type(scope): message"])
    H --> I
```

## 📐 Conventions

> [!IMPORTANT]
> Code must **never** reference `docs/running/` or `docs/.private/`, whether by path, import, comment, config or commit message. Code in `apps/` has to work as if those folders didn't exist.

<details>
<summary><b>🔒 Local-only folders</b></summary>
<br/>

`docs/running/`, `docs/.private/` and `var/` are git-ignored. Only their `.keep` files are tracked, so the folders survive a fresh clone while their contents never leave your machine.

</details>

<details>
<summary><b>🔑 Secrets</b></summary>
<br/>

Each domain keeps its own `.env` (ignored) and commits a `.env.example` that lists every variable without real values.

</details>

<details>
<summary><b>💬 Commit messages</b></summary>
<br/>

[Conventional Commits](https://www.conventionalcommits.org/), **one subject line only**: no body, no footer, no trailers. Scope is the domain.

```text
feat(frontend): add login form validation
fix(worker): retry failed jobs with backoff
feat(backend)!: drop v1 auth endpoints
docs: add decision record for database choice
```

Claude Code's co-author trailer is switched off in `.claude/settings.json`.

</details>

<details>
<summary><b>📝 Decision records</b></summary>
<br/>

`docs/decisions/NNNN-<slug>.md` with Context, Decision, Alternatives and Consequences. Accepted records are never rewritten. A new record supersedes them instead.

</details>

The full rulebook is in [`AGENTS.md`](AGENTS.md).

## 🚀 Quick start

```bash
# 1. Create your project from this template
gh repo create my-app --template KuaqSon/vibe-template --private --clone
cd my-app

# 2. Add your first domain
mkdir -p apps/backend
```

Then:

- [ ] Add the domain's setup, run, test and lint commands to `AGENTS.md`
- [ ] Put the product brief and architecture overview in `docs/base/`
- [ ] Open `claude` or `codex` and start building. Both load the rules automatically.

> [!TIP]
> Mid-task and need to switch agents? Point the new one at the task file in `docs/running/`, and it continues from the progress log.

## 📄 License

Released under the [MIT License](LICENSE).

<img src=".github/assets/footer.svg" alt="" width="100%" />
