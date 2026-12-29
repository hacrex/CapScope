#!/usr/bin/env bash
# Run on a disposable Linux runner, as a regular user with rootless Podman.
set -euo pipefail
binary=$1
tmp=$(mktemp -d)
name="capscope-podman-$(openssl rand -hex 5)"
service=
observer=
engine() { podman --events-backend=file "$@"; }
cleanup() {
    if [[ -n $observer ]]; then kill "$observer" 2>/dev/null || true; wait "$observer" || true; fi
    if [[ -n $service ]]; then kill "$service" 2>/dev/null || true; wait "$service" || true; fi
    engine rm -f "$name" >/dev/null 2>&1 || true
    rm -rf -- "$tmp"
}
trap cleanup EXIT
trap 'echo "Podman integration failed at line $LINENO"; tail -n 15 "$tmp"/{observer,service}.log 2>/dev/null || true' ERR
podman --version
[[ $(engine info --format '{{.Host.Security.Rootless}}') == true ]]
image=docker.io/library/alpine:3.21
engine pull "$image"
socket="$tmp/podman.sock"
podman --events-backend=file system service --time=0 "unix://$socket" >"$tmp/service.log" 2>&1 &
service=$!
for ((i=0; i<80; i++)); do
    if [[ -S $socket ]]; then break; fi
    sleep 0.1
done
curl -fsS --max-time 5 --unix-socket "$socket" http://podman/_ping >/dev/null
port=17893
base=http://127.0.0.1:$port
CONTAINER_RUNTIME=podman PODMAN_SOCKET="$socket" ALLOW_NO_AUTH=true LISTEN="127.0.0.1:$port" \
    DB_PATH="$tmp/data.db" INCLUDE="^$name\$" STATS_INTERVAL=1s \
    "$binary" >"$tmp/observer.log" 2>&1 &
observer=$!
api() { curl -fsS --max-time 5 "$base$1"; }
wait_for() {
    local path=$1 check=$2
    for ((i=0; i<80; i++)); do
        if api "$path" | jq -e "$check" >/dev/null; then return 0; fi
        sleep 0.5
    done
    echo "No match on $path for $check"
    return 1
}
curl -fsS --retry 15 --retry-connrefused --retry-delay 1 "$base/healthz" >/dev/null
kill -0 "$observer"
cid=$(engine run -d --name "$name" --network=none --pids-limit=32 --log-driver=k8s-file "$image" sh -c '
  printf "line one\nline two\n"
  while [ ! -f /tmp/release ]; do sleep 0.1; done
  echo "ERROR final password=fixture-canary" >&2
  exit 42')
wait_for "/api/logs?app=$name" 'any(.logs[]; .line == "line one") and any(.logs[]; .line == "line two")'
wait_for "/api/recorder/events?app=$name" 'any(.events[]; .action == "start")'
engine exec "$cid" touch /tmp/release
[[ $(timeout 30 podman --events-backend=file wait "$cid") == 42 ]]
wait_for "/api/snapshots?app=$name" '(.snapshots | length) == 1'
sid=$(api "/api/snapshots?app=$name" | jq -er '.snapshots[0].id')
engine rm "$cid"
wait_for "/api/snapshots/$sid/recorder" 'any(.events[]; .action == "destroy")'
api "/api/snapshots/$sid/recorder" | jq -e --arg id "$cid" '
  .snapshot.container_id == $id and .snapshot.exit_code == 42 and
  .explanation.code == "nonzero_exit" and any(.events[]; .action == "die" and .exit_code == 42) and
  any(.snapshot.logs[]; .stream == "e" and (.line | contains("password=[REDACTED]"))) and
  (tostring | contains("fixture-canary") | not)
' >/dev/null
echo "Verified rootless Podman logs, exit 42, redaction, removal and persistent evidence"
