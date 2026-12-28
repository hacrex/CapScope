#!/usr/bin/env bash
# Build a disposable demo from this checkout. The seed and server use the same
# schema. No Docker daemon or existing CapScope database is used.
set -euo pipefail

tmp=$(mktemp -d)
pid=
cleanup() {
    if [[ -n $pid ]]; then
        kill -TERM "$pid" 2>/dev/null || true
        wait "$pid" || true
    fi
    rm -rf -- "$tmp"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

tags="sqlite_omit_load_extension fts5"
CGO_ENABLED=0 go build -trimpath -tags "$tags" -o "$tmp/capscope" ./cmd/capscope
CGO_ENABLED=0 go run -trimpath -tags "$tags" ./cmd/seed-demo "$tmp/demo.db"
base=http://127.0.0.1:8080
echo "Synthetic CapScope demo  $base/?tab=crashes#crash=1"
echo "Docker collection is intentionally disconnected. Press Ctrl+C to stop."
env -i PATH="$PATH" HOME="$tmp" DB_PATH="$tmp/demo.db" DOCKER_HOST="unix://$tmp/disconnected.sock" \
    ALLOW_NO_AUTH=true LISTEN=127.0.0.1:8080 "$tmp/capscope" &
pid=$!

if [[ ${1:-} == --check ]]; then
    curl --retry 10 --retry-delay 1 --retry-connrefused --max-time 5 -fsS "$base/healthz" >/dev/null
    kill -0 "$pid"
    curl -fsS --max-time 5 "$base/api/snapshots/1/recorder" | jq -e '
        .snapshot.app == "shop" and .snapshot.exit_code == 137 and .snapshot.deploy.version == "v1.4" and
        .explanation.code == "oom" and .explanation.confidence == "observed" and
        (.snapshot.metrics | length) == 25 and any(.events[]; .action == "oom") and .events[-1].action == "destroy"
    ' >/dev/null
    curl -fsS --max-time 5 "$base/api/snapshots/2/recorder" | jq -e '
        .snapshot.app == "blog" and .snapshot.exit_code == 137 and .snapshot.oom_killed == false and
        .explanation.code == "signal" and any(.events[]; .action == "kill" and .signal == 9)
    ' >/dev/null
    echo "Verified both exit-137 demo recordings through the running server"
else
    wait "$pid"
    pid=
fi
