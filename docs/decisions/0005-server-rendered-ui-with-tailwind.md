# 0005. Server-rendered UI with Tailwind

- Date: 2026-12-18
- Status: Accepted

## Context

The product spec chose Go `html/template` with htmx for the web screens. The design system follows shadcn/ui, which is written for Tailwind v4 and its semantic color tokens. Croniche ships as one binary built with `CGO_ENABLED=0`, so the build must not need Node, and the page must work under a strict CSP (no inline script, no inline style).

## Decision

- **Tailwind v4 standalone CLI**, pinned to one version with the SHA-256 of each platform binary checked on download (`tools/tailwind.sh`). The binary lives in `var/bin/` and is not committed.
- **The built CSS is committed** (`internal/web/static/app.css`) and embedded in the Go binary together with the font and `app.js`. `go generate ./internal/web` rebuilds it. `go build` never runs Tailwind.
- **No htmx.** Pages are plain forms and links. A small hand-written `app.js` (local time display, confirm before submit, select-all) is the only script.
- **Dark mode follows the system** (`prefers-color-scheme`), with no toggle.
- Inter is self-hosted and icons are inline Lucide SVG, so the CSP only adds `font-src 'self'`.
- Static files are public only at their exact embedded paths, served with a content hash in the URL and a one-year immutable cache.

## Alternatives considered

- **htmx:** adds a dependency and a second way to do things for screens that are simple forms; full-page posts are enough.
- **Tailwind through npm:** needs Node and a lockfile in a Go-only repository.
- **Tailwind from a CDN:** compiles in the browser, which needs inline style and script and a third-party host, and breaks the CSP and the offline use.

## Consequences

- One binary still serves everything, with no runtime dependency on a CDN.
- Changing a template class means rebuilding the CSS; `CRONICHE_CSS=1 go test -run CSSUpToDate ./internal/web/` fails when the committed file is stale.
- The first CSS build downloads the Tailwind binary, so it needs network access once.
