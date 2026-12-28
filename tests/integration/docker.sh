#!/usr/bin/env bash
# Run on a disposable Linux Docker daemon. Creates a unique project, volume
# and image. No registry push, personal credentials or existing volumes.
set -euo pipefail
trap 'echo "Integration check failed at ${BASH_SOURCE[0]}:${LINENO}" >&2' ERR
cd "$(dirname "$0")/../.."
project="capscope-ci-$(openssl rand -hex 6)"
export OTEL_INGEST_TOKEN="$(openssl rand -hex 32)"
export CAPSCOPE_IMAGE="$project:local"
export CAPSCOPE_AUTH_PASS="$(openssl rand -hex 24)"
work=$(mktemp -d)
compose() {
    docker compose --env-file /dev/null -p "$project" \
        -f deploy/docker-compose.prod.yml -f "$work/loopback.yml" "$@"
}
cleanup() {
    docker ps -aq --filter "label=capscope.integration=$project" |
        xargs -r docker rm -f >/dev/null 2>&1 || true
    compose down --volumes --timeout 10 >/dev/null 2>&1 || true
    docker image rm "$CAPSCOPE_IMAGE" >/dev/null 2>&1 || true
    rm -rf "$work"
}
trap cleanup EXIT
cat > "$work/loopback.yml" <<YAML
services:
  capscope:
    ports: ["127.0.0.1::8080", "127.0.0.1::4318"]
    environment:
      OTEL_LISTEN: ":4318"
      OTEL_PATH: "/test/v1"
      OTEL_INGEST_TOKEN: "$OTEL_INGEST_TOKEN"
      INCLUDE: "^$project-fixture-"
      ACCESS_LOG: "off"
      SNAPSHOT_KINDS: "crash,oom,killed,unhealthy"
      STATS_INTERVAL: "1s"
YAML

for file in docker-compose.yml deploy/docker-compose.yml deploy/docker-compose.prod.yml; do
    docker compose --env-file /dev/null -f "$file" config --quiet
    if CAPSCOPE_AUTH_PASS='' docker compose --env-file /dev/null -f "$file" config --quiet 2>/dev/null; then
        echo "Missing password accepted in $file" >&2
        exit 1
    fi
    docker compose --env-file /dev/null -f "$file" config --format json | python3 -c '
import json, sys
config = json.load(sys.stdin)
services = config["services"]
server = services["capscope"]
if "docker-socket-proxy" in services:
    proxy = services["docker-socket-proxy"]
    assert not proxy.get("ports") and not server.get("ports")
    assert proxy["environment"]["POST"] == "0"
    assert all(config["networks"][n]["internal"] for n in proxy["networks"])
    assert all(v["target"] != "/var/run/docker.sock" for v in server["volumes"])
    assert server["read_only"] and server["user"] == "65532:65532"
    assert server["environment"]["DOCKER_HOST"] == "tcp://docker-socket-proxy:2375"
else:
    assert len(server["ports"]) == 1 and server["ports"][0]["host_ip"] == "127.0.0.1"
'
done
docker build --tag "$CAPSCOPE_IMAGE" .
if ! compose up -d --wait --wait-timeout 90; then
    compose logs --tail 30 capscope
    exit 1
fi
address=$(compose port capscope 8080)
[[ $address == 127.0.0.1:* ]]
base="http://$address"
[[ $(curl -fsS --max-time 5 "$base/healthz") == ok ]]
[[ $(curl -sS --max-time 5 -o /dev/null -w '%{http_code}' "$base/api/logs") == 401 ]]
for asset in app.js recorder.js style.css; do
    curl -fsS --max-time 5 -o /dev/null "$base/$asset"
done
for path in /api/recorder/events /api/snapshots/1/recorder /api/session; do
    [[ $(curl -sS --max-time 5 -o /dev/null -w '%{http_code}' "$base$path") == 401 ]]
done
login() {
    jq -nc '{username:"admin", password:env.CAPSCOPE_AUTH_PASS}' |
        curl -fsS --max-time 10 -H 'Content-Type: application/json' --data-binary @- "$base/api/login" |
        jq -er '.token | select(length > 0)'
}
token=$(login)
api() {
    curl -fsS --max-time 5 -H "Authorization: Bearer $token" "$base$1"
}
api /api/logs | jq -e '.logs | type == "array"' >/dev/null
echo "Production profile passed startup, health, authentication and SQLite checks"
# shellcheck source=tests/integration/otlp.sh
source tests/integration/otlp.sh
# shellcheck source=tests/integration/crashes.sh
source tests/integration/crashes.sh
check_otlp_history
echo "Verified all OTLP signals after observer recreation"
if [[ -n ${CAPSCOPE_CHROME_PATH:-} ]]; then
    CAPSCOPE_TEST_URL="$base" CAPSCOPE_SNAPSHOT_ID="$saved_id" node tests/integration/recorder.cjs
fi
