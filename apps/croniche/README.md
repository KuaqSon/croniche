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

Make sure this site cannot become nginx's implicit default server: check `nginx -T | grep default_server`, and if port 80, or 443 (4443 on an SNI host), has no `default_server`, add one to another server block before the reload. Then:

```sh
nginx -t
systemctl reload nginx
tail -n 5 /var/log/nginx/error.log
```

The log must show no `bind() ... failed`; `curl -sI https://$HOST` should print Croniche's response headers (a redirect to `/login`), not a connection error. Open `https://cron.example.com` and log in.

## Upgrade

Build the new binary as above and copy it to the server. A newer binary may migrate the database, which an older binary then refuses to open, so take a backup first (see Backup and restore), then install:

```sh
systemctl stop croniche.service
tar -C /var/lib -czf /root/croniche-backup.tar.gz croniche
install -m 0755 croniche /usr/local/bin/croniche
systemctl restart croniche-runner.service croniche.service
croniche version
```

Jobs that are running at that moment are recorded as `interrupted`. Retries still waiting for their delay are dropped, as on any restart of `croniche.service`, and the failure behind a dropped retry is not reported; the next scheduled run of the job starts as usual. A run that fails before its command starts, because a secret variable cannot be decrypted or the job has grown too large, is recorded as `failed` and is not retried; it is alerted at once when Telegram is configured. Jobs, variables, sessions and `/var/lib/croniche/secret.key` are kept. If a release changes the files in `deploy/`, install the units again and run `systemctl daemon-reload` before the restart. An older binary refuses a newer database; to go back, restore that backup.

## Backup and restore

Everything lives in `/var/lib/croniche`: the database, run logs, and `secret.key`, which decrypts the secret variables and the Telegram token. A backup without the key cannot decrypt them, and a backup with it must be kept as private as the server. Stop `serve` so the copy is consistent. This interrupts any running jobs and drops retries still waiting for their delay, so pick a quiet moment:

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

## HTTP jobs

A job's **Type** is either a shell command or an HTTP request. An HTTP job has a method (`GET`, `POST`, `PUT`, `PATCH`, `DELETE`, `HEAD` or `OPTIONS`), a URL that starts with `http://` or `https://`, optional headers (one `Name: value` per line; `Host` is not allowed), an optional body, and an expected status (blank or `0` accepts any 2xx). Why the runner sends it: [ADR 0009](../../docs/decisions/0009-http-jobs-in-runner.md).

`${NAME}` in the URL, header values and body is replaced with the job's environment variable or assigned variable of that name, for example `Authorization: Bearer ${API_TOKEN}`. Only the braced form is replaced: `$NAME` stays as written, and so does `${NAME}` when the job has no such variable. The URL must start with `http://` or `https://` as written, so `${BASE}/hook` is refused; write `https://${HOST}/hook`.

The run log shows `> METHOD <url>` with the URL as written (before `${NAME}` is replaced), then `< <status>`, then the response body, with secret values masked like any job output. The run is:

- `success` when the status is the expected one (any 2xx by default);
- `failed` with exit code 1 when it is another status (the log ends with `expected 2xx, got 500`), or when the request cannot be sent (the log ends with `error: ...`);
- `timeout` when the job's timeout passes; Stop marks it `interrupted`.

Redirects are followed up to 10 times, and `Authorization` is dropped when a redirect changes host. TLS certificates are always verified. The request is sent by `croniche-runner.service`, as the job user and from the server's address, and honours `HTTP_PROXY`, `HTTPS_PROXY` and `NO_PROXY` when they are set in that service's environment.

The app and the runner must run the same release: the Upgrade steps restart both. A runner left on an older release fails every HTTP run with `croniche-runner is too old for HTTP jobs; restart it`; run `systemctl restart croniche-runner.service`.

## MCP

Create a token on the **Tokens** page and choose its scope (`read`, `operate` or `write`). Point an MCP client that speaks streamable HTTP at `https://cron.example.com/mcp` with the header `Authorization: Bearer <token>`. Job changes proposed with a `write` token wait on the **Approvals** page until you approve them. nginx needs no extra configuration for `/mcp`: responses are plain JSON, not streams.

Each proposed change also sends a Telegram message, when Telegram is configured, naming the token, the action, the job and the change number. It never includes the command, environment or variables.

Searching jobs, on the jobs page or with `list_jobs`, ignores case for ASCII letters only: `É` does not match `é`.

## Expose only MCP

To keep the web UI and its login off the internet while agents still reach `/mcp`, let only your VPN or office range through `location /`, and give `/mcp` its own open block. In `/etc/nginx/sites-available/croniche.conf`, replace the `location /` block with these two, and replace `203.0.113.0/24` with your range (add one `allow` line per range):

```nginx
    location = /mcp {
        proxy_pass http://127.0.0.1:890;
        proxy_set_header Host $host;
        proxy_set_header X-Forwarded-For $remote_addr;
    }

    location / {
        allow 203.0.113.0/24;
        deny all;
        proxy_pass http://127.0.0.1:890;
        proxy_set_header Host $host;
        # Overwrite, never append: Croniche counts failed logins per address
        # and trusts the last X-Forwarded-For value from loopback.
        proxy_set_header X-Forwarded-For $remote_addr;
    }
```

Then check and reload:

```sh
nginx -t
systemctl reload nginx
```

From outside the range, `curl -s -o /dev/null -w '%{http_code}\n' https://$HOST/login` prints `403`, and `curl -s -o /dev/null -w '%{http_code}\n' -X POST https://$HOST/mcp` prints `401` (no token). Keep `proxy_set_header X-Forwarded-For $remote_addr;` in both blocks: Croniche counts wrong MCP tokens per client address, so a client that sends five wrong tokens is refused on `/mcp` for 15 minutes before any token is looked up. This count is separate from the login form's, so an agent still using a revoked token does not lock you out of the web UI. On an SNI host (step 5) `$remote_addr` is already the real client address.

## Security notes

- All jobs run as the same user, so a job can read the environment, and therefore the secrets, of another job running at the same time ([ADR 0001](../../docs/decisions/0001-separate-job-runner-user.md)). Jobs cannot read `/var/lib/croniche`, connect to the runner socket, or attach to the runner process.
- Jobs never run as root. Isolation is lost if the job user has sudo or is in the `docker` group.
- Anyone who logs in to the web UI can run commands as the job user. Use a long password.
- Any local process, jobs included, can connect to `127.0.0.1:890` directly and send its own `X-Forwarded-For`, which bypasses the per-IP login limit. This is an accepted limit: the 12-character password minimum makes brute force impractical.
- If the disk fills up, `serve` may fail to start. Free space (old run logs in `/var/lib/croniche/logs`, `journalctl --vacuum-size=200M`), then run `systemctl start croniche.service`.
- Failed logins and wrong MCP tokens are limited per client address, which nginx passes in `X-Forwarded-For`: 5 failures in 15 minutes per IPv4 address or IPv6 /64, and 20 per IPv6 /48. Logins and `/mcp` have separate counts. Behind a proxy such as Cloudflare, nginx sees the proxy's address, so every visitor shares one counter and five failures lock everyone out for 15 minutes. Configure nginx's `real_ip` module with the proxy's address ranges before putting Croniche behind one.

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
