# 0006. MCP endpoint on the official Go SDK, stateless with JSON responses

- Date: 2026-12-18
- Status: Accepted

## Context

AI agents should read and operate jobs through MCP (F-40), authenticated with API tokens instead of the web session. The protocol is young and its SDKs still change their APIs between releases. Croniche listens on `127.0.0.1` behind a reverse proxy, so every request arrives from a loopback address with the public `Host` header, and the binary must stay small and CGO-free.

## Decision

- **Official SDK** `github.com/modelcontextprotocol/go-sdk`, pinned to an exact version, mounted at `POST /mcp` inside the existing web handler.
- **Stateless, JSON responses:** `StreamableHTTPOptions{Stateless: true, JSONResponse: true}`. Each request stands alone: no session ids, no SSE streams; `GET` and `DELETE` get 405 from the SDK.
- **One server per scope** (`read`, `operate`, `write`), built once at start. Each request is routed to the server of its token's scope, so `tools/list` shows only what the token may call, and every tool handler checks the scope again.
- **Bearer tokens** through the SDK's `auth.RequireBearerToken`; the cookie guard skips exactly `/mcp`, while `securityHeaders` and `http.CrossOriginProtection` still apply.
- **Localhost protection off** (`DisableLocalhostProtection: true`): behind the proxy the SDK's DNS rebinding check would refuse every request. A Bearer token and cross-origin protection already stop a browser page from using the endpoint.
- **Per-token rate limits in memory** with `golang.org/x/time/rate`: 2 requests a second with bursts of 30 (HTTP 429), and one `run_job_now` a minute with bursts of 3 (a tool error).

## Alternatives considered

- **Hand-written JSON-RPC:** no new dependency, but we would track the protocol's changes (initialisation, versions, schemas) ourselves.
- **Stateful sessions with SSE:** allows server-to-client notifications, but needs session storage and long-lived connections through the proxy for features we do not use.

## Consequences

Easier:

- Protocol details and version negotiation come from the SDK; a request needs no server state, so restarts drop nothing.

Harder:

- No server-to-client notifications or requests (progress, list-changed, sampling).
- SDK upgrades may change its API and must be checked against our tests.
- The binary grows by the SDK and its dependencies.
