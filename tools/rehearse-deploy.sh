#!/usr/bin/env bash
# Rehearses the production install of apps/croniche/README.md inside a Docker
# container that runs real systemd and nginx, then checks the result through
# nginx. The README's Install, Upgrade and Backup and restore blocks run as
# written, with these substitutions: the build line is dropped (the script
# builds the binary itself), a self-signed certificate replaces certbot (no DNS
# here), and the admin password comes from stdin. nginx, certbot and the other
# packages are preinstalled in the image, so the apt-get line is a no-op. The
# code block marked `sni-stream` (the proxy_protocol edit for hosts whose
# stream block owns 443) is skipped by design: this rehearsal has a plain 443
# listener.
#
# Usage: tools/rehearse-deploy.sh    (needs docker and go; a few minutes)
# Prints PASS or FAIL per check and exits non-zero if any check fails. The
# container and the image tag are removed on exit.
set -euo pipefail

NAME=croniche-rehearsal
IMAGE=croniche-rehearsal:latest
HOST=cron.example.com

if [[ ${1:-} != --inside ]]; then
  root=$(cd "$(dirname "$0")/.." && pwd)
  readme=$root/apps/croniche/README.md
  tmp=
  cleanup() {
    docker rm -f "$NAME" >/dev/null 2>&1 || true
    docker rmi "$IMAGE" >/dev/null 2>&1 || true
    [[ -z $tmp ]] || rm -rf "$tmp"
  }
  trap cleanup EXIT
  cleanup # leftovers of an interrupted run
  tmp=$(mktemp -d)
  mkdir "$tmp/work"

  # block SECTION [N]: the lines of the Nth code block (all if N is 0) of a README section.
  block() {
    awk -v s="## $1" -v n="${2:-0}" '/^## /{on=($0==s)} on&&/^```/{c=!c; if(c){k++; sk=($0~/sni-stream/)} next} on&&c&&!sk&&(n==0||k==n)' "$readme"
  }
  block Install | grep -v '^CGO_ENABLED=' | while IFS= read -r line; do
    case $line in
      certbot*) echo 'mkdir -p "/etc/letsencrypt/live/$HOST" && openssl req -x509 -newkey rsa:2048 -nodes -days 2 -subj "/CN=$HOST" -keyout "/etc/letsencrypt/live/$HOST/privkey.pem" -out "/etc/letsencrypt/live/$HOST/fullchain.pem"' ;;
      runuser*' admin '*) echo "printf '%s\n' \"\$PW\" | $line" ;;
      *) echo "$line" ;;
    esac
  done >"$tmp/work/install.sh"
  block Upgrade >"$tmp/work/upgrade.sh"
  block 'Backup and restore' 1 >"$tmp/work/backup.sh"
  block 'Backup and restore' 2 >"$tmp/work/restore.sh"
  if ! grep -q 'openssl req' "$tmp/work/install.sh" || ! grep -q '"$PW" | runuser' "$tmp/work/install.sh" ||
    grep -q 4443 "$tmp/work/install.sh" || ! grep -q '^```sh sni-stream' "$readme" ||
    [[ ! -s $tmp/work/upgrade.sh || ! -s $tmp/work/backup.sh || ! -s $tmp/work/restore.sh ]]; then
    echo "README layout changed: could not extract the install, upgrade and backup steps" >&2
    exit 1
  fi

  arch=$(docker version -f '{{.Server.Arch}}')
  echo "building croniche for linux/$arch"
  (cd "$root/apps/croniche" && CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -ldflags "-s -w" -o "$tmp/work/croniche" .)
  cp -R "$root/apps/croniche/deploy" "$tmp/work/deploy"

  echo "building image $IMAGE"
  docker build -q -t "$IMAGE" - >/dev/null <<'EOF'
FROM ubuntu:24.04
ENV DEBIAN_FRONTEND=noninteractive
RUN apt-get update && apt-get install -y --no-install-recommends systemd systemd-sysv nginx certbot python3-certbot-nginx openssl curl ca-certificates procps python3
CMD ["/sbin/init"]
EOF
  # Docker lowers ip_unprivileged_port_start to 0; a real server keeps 1024.
  docker run -d --name "$NAME" --privileged --cgroupns=host \
    --sysctl net.ipv4.ip_unprivileged_port_start=1024 "$IMAGE" >/dev/null
  docker exec "$NAME" timeout 60 systemctl is-system-running --wait >/dev/null || true
  docker cp "$tmp/work" "$NAME:/root/rehearsal"
  docker cp "$0" "$NAME:/root/rehearse.sh"
  docker exec "$NAME" bash /root/rehearse.sh --inside
  exit
fi

# ---- Inside the container, as root. ----
set +e
cd /root/rehearsal
PW=$(openssl rand -base64 24)
B=https://$HOST
CURL=(curl -sk --resolve "$HOST:443:127.0.0.1" --resolve "$HOST:80:127.0.0.1")
JAR=/root/cookies
fails=0

check() { # status label detail
  if (($1 == 0)); then echo "PASS  $2"; else echo "FAIL  $2 -- $3"; fails=$((fails + 1)); fi
}
readme() { # script: run one extracted README block under set -e
  if ! PW=$PW bash -e "$1" >>/root/readme.log 2>&1; then
    echo "FAIL  README $1 did not run; log:"; tail -n 30 /root/readme.log; exit 1
  fi
  echo "ran   README $1"
}
web() { "${CURL[@]}" -b "$JAR" -c "$JAR" "$@"; }
post() { web -o /dev/null -w '%{http_code} %header{location}' "$B$1" "${@:2}"; }
wait_up() { curl -s --retry 15 --retry-delay 1 --retry-connrefused -o /dev/null http://127.0.0.1:890/login; }
pid() { systemctl show -p MainPID --value "$1"; }
newjob() { # name command [curl args] -> job id
  local r
  r=$(post /jobs --data-urlencode "name=$1" --data-urlencode "command=$2" --data-urlencode 'schedule=0 0 1 1 *' \
    --data-urlencode timezone=UTC --data-urlencode timeout_sec=300 --data-urlencode enabled=1 "${@:3}")
  echo "${r##*/}"
}
start() { local r; r=$(post "/jobs/$1/run" -d ""); echo "${r##*/}"; } # job id -> run id
status() { web "$B/runs/$1" | grep -oE '>(running|success|failed|timeout|interrupted|missed)</span>' | head -1 | cut -d'<' -f1 | tr -d '>'; }
finish() { # run id: wait until it is no longer running, then set STATUS and LOG
  for _ in $(seq 60); do STATUS=$(status "$1"); [[ $STATUS != running && -n $STATUS ]] && break; sleep 1; done
  LOG=$(web "$B/runs/$1/log")
}
run() { finish "$(start "$1")"; } # job id

readme install.sh

# 1. Units are active and the runner waits for its first job.
units=$(systemctl is-active croniche.service croniche-runner.socket | tr '\n' ' ')
before=$(systemctl is-active croniche-runner.service)
[[ $units == 'active active ' && $before == inactive ]]
check $? "1 serve and runner socket active, runner idle until the first job" "units: $units runner: $before"

# 2. Login through nginx, HSTS, and HTTP redirect.
hdr=$("${CURL[@]}" -c "$JAR" -o /dev/null -D - --data-urlencode username=admin --data-urlencode "password=$PW" "$B/login")
grep -q '^HTTP/[0-9.]* 303' <<<"$hdr" && grep -qi '^set-cookie: __Host-croniche=' <<<"$hdr" &&
  grep -qi '^strict-transport-security: max-age=31536000' <<<"$hdr"
check $? "2 https login: 303, __Host-croniche cookie, HSTS" "$(head -1 <<<"$hdr")"
# nginx reload returns before the workers load the site; retry for a moment.
for _ in $(seq 10); do
  redir=$("${CURL[@]}" -o /dev/null -w '%{http_code} %header{location}' "http://$HOST/login")
  [[ $redir == "301 $B/login" ]] && break; sleep 1
done
[[ $redir == "301 $B/login" ]]
check $? "2 http redirects to https with 301" "$redir"

# 3. A job runs as deploy.
rm -f /tmp/rehearsal-ok
run "$(newjob rehearsal-id 'id; touch /tmp/rehearsal-ok')"
[[ $STATUS == success && $LOG == *'(deploy) gid='* && $(stat -c %U /tmp/rehearsal-ok 2>/dev/null) == deploy ]]
check $? "3 job runs as deploy: $(grep -o 'uid=[^ ]*' <<<"$LOG")" "status $STATUS, log: $LOG"
after=$(systemctl is-active croniche-runner.service)
[[ $after == active ]]
check $? "1 runner started by the first job" "runner: $after"

# 4. Jobs cannot reach the data, the runner socket, or the runner's environment.
run "$(newjob read-db 'cat /var/lib/croniche/croniche.db')"
[[ $STATUS == failed && $LOG == *'Permission denied'* ]]
check $? "4 job cannot read the database" "status $STATUS, log: $LOG"
run "$(newjob use-socket "python3 -c 'import socket; socket.socket(socket.AF_UNIX).connect(\"/run/croniche/runner.sock\")'")"
[[ $STATUS == failed && $LOG == *'Permission denied'* ]]
check $? "4 job cannot connect to the runner socket" "status $STATUS, log: $LOG"
rpid=$(pid croniche-runner.service)
run "$(newjob read-environ "cat /proc/$rpid/environ")"
[[ $STATUS == failed && $LOG == *'Permission denied'* ]]
check $? "4 job cannot read /proc/<runner>/environ" "status $STATUS, log: $LOG"

# 5. With serve stopped, the job user cannot take port 890 (but can bind a high port).
systemctl stop croniche.service
bind() { runuser -u deploy -- python3 -c "import socket; socket.socket().bind(('127.0.0.1', $1))" 2>&1; }
low=$(bind 890); lowrc=$?
high=$(bind 8901); highrc=$?
systemctl start croniche.service && wait_up
[[ $lowrc != 0 && $low == *'Permission denied'* && $highrc == 0 ]]
check $? "5 deploy cannot bind 127.0.0.1:890 while serve is down" "890: rc=$lowrc $low; 8901: rc=$highrc $high"

# 6. Restarting the runner interrupts a running job and leaves no process.
srun=$(start "$(newjob sleeper 'sleep 120')")
for _ in $(seq 20); do pgrep -u deploy -x sleep >/dev/null && break; sleep 0.5; done
sleeping=$(pgrep -u deploy -x sleep)
systemctl restart croniche-runner.service
finish "$srun"
left=$(pgrep -u deploy -x sleep)
[[ -n $sleeping && $STATUS == interrupted && -z $left ]]
check $? "6 runner restart: run interrupted, no sleep left" "sleep before: '$sleeping', status $STATUS, left: '$left'"

# 7. Login limit. nginx must not pass the client's X-Forwarded-For through.
# Five failures with a forged 198.51.100.1 should count against the real client
# address (127.0.0.1 here): the sixth try gets 429, and so does a correct
# password sent right after with a different forged address. Expected: 401 x5,
# 429, 429, and the journal names ip=127.0.0.1.
login() { "${CURL[@]}" -o /dev/null -w '%{http_code}' -H "X-Forwarded-For: $1" --data-urlencode username=admin --data-urlencode "password=$2" "$B/login"; }
codes=
for i in 1 2 3 4 5 6; do codes+="$(login 198.51.100.1 "wrong-password-$i") "; done
codes+=$(login 203.0.113.7 "$PW")
blocked=$(journalctl -u croniche.service -o cat | grep 'login blocked' | tail -1)
[[ $codes == '401 401 401 401 401 429 429' && $blocked == *'ip=127.0.0.1'* ]]
check $? "7 forged X-Forwarded-For is ignored: $codes" "codes: $codes; journal: $blocked"

# 8. A token from the web form lists the MCP tools.
page=$(web --data-urlencode name=rehearsal --data-urlencode scope=read "$B/tokens")
tok=$(grep -oE 'id="token" value="cnch_[A-Za-z0-9_-]+"' <<<"$page" | cut -d'"' -f4)
mcp=$("${CURL[@]}" -w '\n%{http_code}' -H "Authorization: Bearer $tok" -H 'Content-Type: application/json' \
  -H 'Accept: application/json, text/event-stream' -d '{"jsonrpc":"2.0","id":1,"method":"tools/list"}' "$B/mcp")
[[ -n $tok && $(tail -1 <<<"$mcp") == 200 && $mcp == *'"list_jobs"'* ]]
check $? "8 MCP tools/list with a bearer token: 200 with list_jobs" "token: ${tok:+set}, response: ${mcp:0:300}"

# 9. Upgrade keeps jobs, secret variables and sessions.
secret=$(openssl rand -hex 16)
want=$(printf %s "$secret" | sha256sum | cut -d' ' -f1)
post /variables --data-urlencode name=REHEARSAL_SECRET --data-urlencode kind=secret --data-urlencode "value=$secret" >/dev/null
vid=$(web "$B/variables" | grep -oE '/variables/[0-9]+/edit' | head -1 | cut -d/ -f3)
probe=$(newjob secret-probe 'printf %s "$REHEARSAL_SECRET" | sha256sum' --data-urlencode "variable_id=$vid")
run "$probe"
[[ $STATUS == success && $LOG == *"$want"* ]]
check $? "9 secret variable reaches the job before the upgrade" "status $STATUS, log: $LOG"
oldpid=$(pid croniche.service)
oldtime=$(stat -c %Y /usr/local/bin/croniche)
sleep 1
touch croniche # stands in for a newly copied build
readme upgrade.sh
wait_up
newpid=$(pid croniche.service)
newtime=$(stat -c %Y /usr/local/bin/croniche)
home=$(web -w '\n%{http_code}' "$B/")
run "$probe"
[[ $newpid != "$oldpid" && $newtime != "$oldtime" && $(tail -1 <<<"$home") == 200 && $home == *secret-probe* &&
  $STATUS == success && $LOG == *"$want"* ]]
check $? "9 upgrade keeps the session, the jobs and the secret ($(croniche version))" \
  "pid $oldpid->$newpid, mtime $oldtime->$newtime, home $(tail -1 <<<"$home"), probe $STATUS"

# 9b. Backup, then restore it in place.
readme backup.sh
files=$(tar -tzf /root/croniche-backup.tar.gz)
[[ $files == *croniche/secret.key* && $files == *croniche/croniche.db* && $(systemctl is-active croniche.service) == active ]]
check $? "9b backup holds the database and secret.key, serve is back up" "files: $(tr '\n' ' ' <<<"$files")"
readme restore.sh
wait_up
home=$(web -w '\n%{http_code}' "$B/")
run "$probe"
[[ -d /var/lib/croniche.before-restore && $(tail -1 <<<"$home") == 200 && $home == *secret-probe* &&
  $STATUS == success && $LOG == *"$want"* ]]
check $? "9b restore brings back the session, the jobs and the secret" "home $(tail -1 <<<"$home"), probe $STATUS"

# 10. Idle memory (PSS) of serve and runner.
sleep 5
mem=
for u in croniche croniche-runner; do
  p=$(pid "$u.service")
  mem+="$u=$(awk '/^Pss:/{print $2}' "/proc/$p/smaps_rollup" 2>/dev/null) kB "
done
[[ $mem =~ ^croniche=([0-9]+)\ kB\ croniche-runner=([0-9]+)\ kB\ $ ]] && ((BASH_REMATCH[1] + BASH_REMATCH[2] < 51200))
check $? "10 idle PSS (budget 50 MB): $mem" "$mem; need numbers and a sum under 51200 kB"

echo
if ((fails)); then echo "$fails check(s) FAILED"; exit 1; fi
echo "all checks passed"
