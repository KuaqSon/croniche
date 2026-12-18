# 0007. Deploy with systemd units behind nginx on a loopback port below 1024

- Date: 2026-12-18
- Status: Accepted

## Context

Croniche ships as one binary that runs as two processes ([0001](0001-separate-job-runner-user.md)): `serve` as user `croniche`, and `runner` as a non-root job user. The target is a small VPS that already runs nginx for other sites, sometimes with port 443 split by SNI in an nginx `stream` block. TLS is required: the session cookie is `__Host-` and `Secure` ([0004](0004-session-auth.md)). The failed-login limit counts the client address from the last `X-Forwarded-For` value on loopback connections.

Jobs run arbitrary commands as the job user. While `serve` is stopped or restarting, a job must not be able to take its port and collect passwords, nor connect to the runner socket and start commands of its own.

## Decision

- **Three systemd units** in `apps/croniche/deploy/`:
  - `croniche-runner.socket` owns `/run/croniche/runner.sock`, `root:croniche`, mode `0660`, in a `0750` directory that the unit hands to group `croniche`. Only `serve` (and root) can connect; the job user is not in the group.
  - `croniche-runner.service` runs `croniche runner` as the job user (`deploy` in the examples), started on demand by the socket (fd 3). `KillMode=mixed` sends `SIGTERM` to the runner only, so it stops its own jobs; whatever is left when the runner exits, or after `TimeoutStopSec`, gets `SIGKILL`. It has no `MemoryMax`, because jobs share its cgroup.
  - `croniche.service` runs `croniche serve` as `croniche`, with its data in `StateDirectory=croniche` (`/var/lib/croniche`, `0700`), `MemoryMax=256M`, and sandboxing (`NoNewPrivileges`, `ProtectSystem=strict`, `ProtectHome`, `PrivateTmp`).
- **HTTP on `127.0.0.1:890`.** A port below 1024 cannot be bound by the job user (with the default `net.ipv4.ip_unprivileged_port_start=1024`); `serve` gets only `CAP_NET_BIND_SERVICE`, as both its ambient and bounding set.
- **nginx terminates TLS**, redirects HTTP to HTTPS with 301, sends HSTS (`max-age=31536000`), sets `Host`, and overwrites `X-Forwarded-For` with `$remote_addr` instead of appending, so a remote client cannot choose the address its failed logins count against. Local processes, jobs included, can still connect to `127.0.0.1:890` directly and send their own `X-Forwarded-For`, bypassing the per-IP limit; this is accepted, because the 12-character password minimum keeps brute force impractical. A commented variant listens on `127.0.0.1:4443` with `proxy_protocol` for hosts that split 443 by SNI. certbot provides the certificate.

This changes one detail of [0001](0001-separate-job-runner-user.md): the socket is `root:croniche 0660` rather than `croniche 0600`. The guarantee is the same: `serve` can connect and jobs cannot. A root-owned socket cannot be removed or re-moded by `serve`.

## Alternatives considered

- **`serve` on a Unix socket for nginx:** no port at all, but nginx's user would need group access to it, and the login limit's trust of `X-Forwarded-For` relies on loopback TCP connections. It would need code changes for no gain over a privileged port.
- **A port above 1024 (e.g. 8080):** simpler, but any job could bind it while `serve` is down and show a fake login page.
- **Caddy for automatic TLS:** one less tool, but the VPS already serves other sites on 443 with nginx, and two servers cannot share the port.
- **Runner as a plain service that creates its own socket:** the socket would belong to the job user, so jobs could connect to it. Socket activation lets systemd create it with an owner the job user does not have.

## Consequences

Easier:

- Installing is a handful of copy-pasteable commands; upgrades are a binary swap and a restart, and the secret key stays in `/var/lib/croniche`.
- The runner socket survives runner restarts, and the runner only runs when there is work.
- Real client addresses reach the login limit without trusting anything the client sends.

Harder:

- Port 890 must be free on loopback, and `ip_unprivileged_port_start` must stay at 1024 (containers often lower it to 0).
- Behind another proxy such as Cloudflare, nginx sees the proxy's address, and every visitor shares one login counter until nginx's `real_ip` module is configured.
- Restarting `croniche-runner` interrupts running jobs; processes still alive when the runner exits, or after `TimeoutStopSec=30`, get `SIGKILL`.
- Any local process can bypass the per-IP login limit by talking to port 890 directly (see above).
- The install depends on systemd and nginx; other init systems or proxies need their own equivalents.
