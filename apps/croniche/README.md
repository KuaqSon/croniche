# Croniche

Croniche is a self-hosted cron manager: one Go binary with a web UI, run logs, encrypted variables, Telegram alerts and an MCP endpoint for AI agents.
It runs as two systemd services: `serve` (web, scheduler, SQLite database) as user `croniche`, and `runner` (executes jobs) as a separate job user.
nginx terminates TLS in front of it. Why it is laid out this way: [ADR 0001](../../docs/decisions/0001-separate-job-runner-user.md) and [ADR 0007](../../docs/decisions/0007-deploy-with-systemd-and-nginx.md).

## Requirements

- Linux with systemd (tested with systemd 255 on Ubuntu 24.04), amd64 or arm64.
- Go 1.26 or newer on the machine that builds the binary.
- nginx and certbot, and a DNS name that points at the server.
- Nothing listening on port 890: `ss -ltn 'sport = :890'` prints only the header line.
- `sysctl net.ipv4.ip_unprivileged_port_start` prints `1024` (the default). A lower value would let a job bind port 890 while `serve` is stopped.

## Install

The examples use the host name `cron.example.com` and the job user `deploy`.

**Build** on any machine, from `apps/croniche` in a checkout (set `GOARCH=arm64` for an arm64 server):

```sh
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -ldflags "-s -w" -o croniche .
```

Copy the `croniche` binary and the `deploy/` directory to the server. Run every command below as root, from the directory that holds them.

**1. Users.** `croniche` runs `serve` and owns the data. `deploy` runs the jobs: it must not be root, must not have sudo, and must not be in group `croniche`. To run jobs as an existing user instead, skip the second line and do not edit the shipped unit, because installing the units again on upgrade would overwrite it. Run `systemctl edit croniche-runner.service` and enter `[Service]` and `User=<name>`.

```sh
useradd --system --no-create-home --shell /usr/sbin/nologin croniche
useradd --create-home --shell /bin/bash deploy
```

**2. Binary and units.**

```sh
install -m 0755 croniche /usr/local/bin/croniche
install -m 0644 deploy/croniche.service deploy/croniche-runner.socket deploy/croniche-runner.service /etc/systemd/system/
systemctl daemon-reload
croniche version
```

**3. Login account.** `admin` must run while `serve` is stopped, as the owner of the data directory. It asks for the password twice (at least 12 characters), or reads it as one line from stdin.

```sh
install -d -o croniche -g croniche -m 0700 /var/lib/croniche
runuser -u croniche -- /usr/local/bin/croniche admin -data /var/lib/croniche -username admin
```

**4. Start.** The runner starts on demand, when `serve` sends the first job to its socket.

```sh
systemctl enable --now croniche-runner.socket croniche.service
systemctl is-active croniche.service croniche-runner.socket
curl -s --retry 5 --retry-connrefused -o /dev/null -w '%{http_code}\n' http://127.0.0.1:890/login
```

Both units print `active` and curl prints `200`.

**5. nginx and TLS.** Set `HOST` to your host name. certbot gets the certificate first, because the site refuses to load without it. On a fresh host certbot asks for an email address and agreement to the terms of service; to skip the prompts add `-m <email> --agree-tos`.

```sh
HOST=cron.example.com
apt-get update
apt-get install -y --no-upgrade nginx certbot python3-certbot-nginx
systemctl enable --now nginx
certbot certonly --nginx -d "$HOST" --deploy-hook "systemctl reload nginx"
sed "s/cron.example.com/$HOST/g" deploy/nginx-croniche.conf > /etc/nginx/sites-available/croniche.conf
ln -sf /etc/nginx/sites-available/croniche.conf /etc/nginx/sites-enabled/croniche.conf
```

Only if port 443 on this host is already split by SNI in an nginx `stream` block that forwards with `proxy_protocol` to `127.0.0.1:4443`, run this now, before `nginx -t`. It moves the site to that port and restores the real client address. The stream SNI map must send this host name to `127.0.0.1:4443`. Without this edit the site tries to bind 443, `nginx -t` still passes (it ignores "address in use"), and the reload fails and keeps the old configuration, so Croniche is silently not served.

```sh sni-stream
sed -i -e '/listen \[::\]:443 ssl;/d' \
  -e 's/listen 443 ssl;/listen 127.0.0.1:4443 ssl proxy_protocol;\n    set_real_ip_from 127.0.0.1;\n    real_ip_header proxy_protocol;/' \
  /etc/nginx/sites-available/croniche.conf
```

Make sure this site cannot become nginx's implicit default server: check `nginx -T | grep default_server`, and if port 80, or 443 (4443 on an SNI host), has no `default_server`, add one to another server block before enabling this site. Then:

```sh
nginx -t
systemctl reload nginx
tail -n 5 /var/log/nginx/error.log
```

The log must show no `bind() ... failed`; `curl -sI https://$HOST` should print Croniche's response headers (a redirect to `/login`), not a connection error. Open `https://cron.example.com` and log in.

## Upgrade

Build the new binary as above and copy it to the server, then:

```sh
install -m 0755 croniche /usr/local/bin/croniche
systemctl restart croniche-runner.service croniche.service
croniche version
```

Jobs that are running at that moment are recorded as `interrupted`. Retries still waiting for their delay are dropped; the next scheduled run of the job starts as usual. Jobs, variables, sessions and `/var/lib/croniche/secret.key` are kept. If a release changes the files in `deploy/`, install the units again and run `systemctl daemon-reload` before the restart.

## Backup and restore

Everything lives in `/var/lib/croniche`: the database, run logs, and `secret.key`, which decrypts the secret variables and the Telegram token. A backup without the key cannot decrypt them, and a backup with it must be kept as private as the server. Stop `serve` so the copy is consistent. This interrupts any running jobs, so pick a quiet moment:

```sh
systemctl stop croniche.service
tar -C /var/lib -czf /root/croniche-backup.tar.gz croniche
systemctl start croniche.service
```

To restore, put the old directory aside and unpack the backup:

```sh
systemctl stop croniche.service
mv /var/lib/croniche /var/lib/croniche.before-restore
tar -C /var/lib -xzpf /root/croniche-backup.tar.gz
systemctl start croniche.service
```

On a new server, run the Install steps except `admin` first, then restore as above. Always move the old directory aside: unpacking over a directory where `serve` already ran leaves stale files, and an old `-wal` file could be replayed.

A restore brings back everything as it was at backup time, including the old password and the sessions that were open then.

## MCP

Create a token on the **Tokens** page and choose its scope (`read`, `operate` or `write`). Point an MCP client that speaks streamable HTTP at `https://cron.example.com/mcp` with the header `Authorization: Bearer <token>`. Job changes proposed with a `write` token wait on the **Changes** page until you approve them. nginx needs no extra configuration for `/mcp`: responses are plain JSON, not streams.

## Security notes

- All jobs run as the same user, so a job can read the environment, and therefore the secrets, of another job running at the same time ([ADR 0001](../../docs/decisions/0001-separate-job-runner-user.md)). Jobs cannot read `/var/lib/croniche`, connect to the runner socket, or attach to the runner process.
- Jobs never run as root. Isolation is lost if the job user has sudo or is in the `docker` group.
- Anyone who logs in to the web UI can run commands as the job user. Use a long password.
- Any local process, jobs included, can connect to `127.0.0.1:890` directly and send its own `X-Forwarded-For`, which bypasses the per-IP login limit. This is an accepted limit: the 12-character password minimum makes brute force impractical.
- If the disk fills up, `serve` may fail to start. Free space (old run logs in `/var/lib/croniche/logs`, `journalctl --vacuum-size=200M`), then run `systemctl start croniche.service`.
- Failed logins are limited per client address, which nginx passes in `X-Forwarded-For`. Behind a proxy such as Cloudflare, nginx sees the proxy's address, so every visitor shares one counter and five failures lock everyone out for 15 minutes. Configure nginx's `real_ip` module with the proxy's address ranges before putting Croniche behind one.

## Troubleshooting

Logs of both services:

```sh
journalctl -u croniche -u croniche-runner
```

- **`port 890: ... address already in use`**: another process holds the port. `ss -ltnp 'sport = :890'` shows which. **`permission denied`** on the port means the unit lost `AmbientCapabilities=CAP_NET_BIND_SERVICE`.
- **`/var/lib/croniche is owned by uid N; run this command as the user that owns it`**: the directory or its files were created by another user, usually root running `admin` without `runuser -u croniche --`. Fix with `chown -R croniche:croniche /var/lib/croniche`.
- **`the data directory is in use; stop "croniche serve" first`**: run `systemctl stop croniche.service` before `admin`, and start it again afterwards.
- **`encrypted data exists ... but the key cannot be loaded`**: `secret.key` is missing or unreadable while secret variables or a Telegram token are stored. Restore the key from a backup. `serve` refuses to create a new key, because it could not decrypt the stored secrets.
- **Runs fail because the runner cannot be reached**: `ls -l /run/croniche/runner.sock` must show `root croniche` and `srw-rw----`, and `systemctl status croniche-runner.socket` must be active.
