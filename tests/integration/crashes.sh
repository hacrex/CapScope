# Sourced by docker.sh after verifying the production profile. Each workload
# has a unique name. Keep the OOM case bounded even on a misconfigured host.
fixture_image=python:3.13-alpine
docker pull "$fixture_image" >/dev/null
fixture_program='
import os, sys, time
case = sys.argv[1]
print("fixture ready", flush=True)
deadline = time.monotonic() + 75
while not os.path.exists("/tmp/release"):
    if time.monotonic() > deadline:
        sys.exit(70)
    time.sleep(0.1)
print("ERROR final marker password=fixture-canary", file=sys.stderr, flush=True)
if case == "oom":
    # Touch memory inside the cgroup. Never grow without an upper bound.
    pages = []
    for _ in range(96):
        pages.append(bytearray(1024 * 1024))
        time.sleep(0.02)
    sys.exit(71)
if case == "loop":
    time.sleep(3)
    sys.exit(1)
sys.exit(0 if case == "clean" else 42)
'

wait_api() {
    local route=$1 condition=$2 result
    for ((attempt=0; attempt<80; attempt++)); do
        if result=$(api "$route") && jq -e "$condition" <<< "$result" >/dev/null; then
            return 0
        fi
        sleep 0.5
    done
    echo "Timed out waiting for $condition at $route" >&2
    compose logs --tail 25 capscope >&2
    return 1
}

start_fixture() {
    local scenario=$1
    shift
    app="$project-fixture-$scenario"
    cid=$(docker run -d --name "$app" --network none --memory 64m --memory-swap 64m \
        --pids-limit 32 --cpus 0.5 --label "capscope.integration=$project" \
        "$@" "$fixture_image" python -c "$fixture_program" "$scenario")
    wait_api "/api/logs?app=$app" 'any(.logs[]; .line == "fixture ready")'
}

release_fixture() {
    docker exec "$cid" touch /tmp/release
}

check_snapshot() {
    local expected_kind=$1 expected_exit=$2 expected_oom=$3 detail
    local path="/api/snapshots?app=$app"
    wait_api "$path" '(.snapshots | length) == 1'
    snapshot_id=$(api "$path" | jq -er '.snapshots[0].id')
    detail=$(api "/api/snapshots/$snapshot_id")
    jq -e --arg cid "$cid" --arg app "$app" --arg kind "$expected_kind" \
        --argjson code "$expected_exit" --argjson oom "$expected_oom" '
        .container_id == $cid and .app == $app and .kind == $kind and
        .exit_code == $code and .oom_killed == $oom and (.summary | length) > 0 and
        any(.logs[]; .line == "fixture ready") and (tostring | contains("fixture-canary") | not)
    ' <<< "$detail" >/dev/null
    api "/api/snapshots/$snapshot_id/recorder" |
        jq -e --arg cid "$cid" --argjson code "$expected_exit" '
            .version == 1 and .enabled and .snapshot.container_id == $cid and
            all(.events[]; .container_id == $cid) and
            any(.events[]; .action == "start") and
            ([.events[] | select(.action == "die" and .exit_code == $code)] | length) == 1 and
            (tostring | contains("fixture-canary") | not)
        ' >/dev/null
    local assessment
    case "$expected_kind" in
        crash) assessment=nonzero_exit ;;
        killed) assessment=signal ;;
        oom) assessment=oom ;;
        *) return 1 ;;
    esac
    jq -e --arg code "$assessment" '.explanation.code == $code' <<< "$detail" >/dev/null
    api "/api/advice/$snapshot_id" | jq -e --arg code "$assessment" '
        .explanation.code == $code and (.advice | length) > 0 and
        (if $code == "oom" then .advice[0].category == "memory"
         else all(.advice[]; .category != "memory") end)
    ' >/dev/null
    echo "Verified $expected_kind, exit $expected_exit, OOM flag $expected_oom and assessment $assessment"
}

# Have the tracker attached and at least one stats sample on disk before exit.
start_fixture crash
wait_api "/api/metrics?app=$app&range=15m" '(.points | length) > 0'
release_fixture
[[ $(timeout 30 docker wait "$cid") == 42 ]]
check_snapshot crash 42 false
saved_id=$snapshot_id
saved_app=$app
saved_cid=$cid
api "/api/snapshots/$saved_id" | jq -e '
    (.metrics | length) > 0 and
    any(.logs[]; .stream == "e" and (.line | contains("ERROR final marker password=[REDACTED]")))
' >/dev/null
wait_api "/api/logs?app=$app" 'any(.logs[]; .line | contains("final marker password=[REDACTED]"))'
docker rm "$cid" >/dev/null
wait_api "/api/snapshots/$saved_id/recorder" 'any(.events[]; .action == "destroy")'

# An explicit signal and a real cgroup OOM may have the same exit status.
start_fixture killed
docker kill --signal KILL "$cid" >/dev/null
[[ $(docker inspect -f '{{.State.ExitCode}}:{{.State.OOMKilled}}' "$cid") == 137:false ]]
check_snapshot killed 137 false
api "/api/snapshots/$snapshot_id/recorder" |
    jq -e 'any(.events[]; .action == "kill" and .signal == 9) and all(.events[]; .action != "oom")' >/dev/null

start_fixture oom
[[ $(docker inspect -f '{{.HostConfig.Memory}}' "$cid") == 67108864 ]]
release_fixture
[[ $(timeout 30 docker wait "$cid") == 137 ]]
# A completed wait is evidence of exit only. Allow a bounded interval for
# Docker to report the cgroup status, then require an independent OOM flag.
for ((attempt=0; attempt<25; attempt++)); do
    if [[ $(docker inspect -f '{{.State.OOMKilled}}' "$cid") == true ]]; then
        break
    fi
    sleep 0.2
done
if [[ $(docker inspect -f '{{.State.OOMKilled}}' "$cid") != true ]]; then
    echo "Docker did not attest the OOM. Exit 137 alone is insufficient." >&2
    docker inspect -f 'exit={{.State.ExitCode}} oom={{.State.OOMKilled}} memory={{.HostConfig.Memory}}' "$cid" >&2
    api "/api/recorder/events?app=$app" | jq '[.events[].action]' >&2
    exit 1
fi
check_snapshot oom 137 true
api "/api/snapshots/$snapshot_id/recorder" | jq -e 'any(.events[]; .action == "oom")' >/dev/null

start_fixture clean
release_fixture
[[ $(timeout 30 docker wait "$cid") == 0 ]]
clean_app=$app
wait_api "/api/recorder/events?app=$clean_app" 'any(.events[]; .action == "die" and .exit_code == 0)'

# The release file survives restarts of this one container. Its limited
# restart policy leaves the third failure stopped for deterministic inspection.
start_fixture loop --restart on-failure:2
release_fixture
wait_api "/api/snapshots?app=$app" '(.snapshots | length) == 3'
api "/api/snapshots?app=$app" | jq -e '
    .snapshots[0].restarts_window == 3 and
    all(.snapshots[]; .kind == "crash" and .exit_code == 1) and
    ([.snapshots[].id] | unique | length) == 3
' >/dev/null
api "/api/snapshots?app=$clean_app" | jq -e '(.snapshots | length) == 0' >/dev/null
echo "Verified restart-loop counts and clean exit exclusion"

# Recreate the observer itself. The original crash container no longer exists.
compose up -d --no-deps --force-recreate --wait --wait-timeout 90 capscope
address=$(compose port capscope 8080)
[[ $address == 127.0.0.1:* ]]
base="http://$address"
token=$(login)
app=$saved_app
cid=$saved_cid
check_snapshot crash 42 false
[[ $snapshot_id == "$saved_id" ]]
api "/api/snapshots/$saved_id/recorder" |
    jq -e 'any(.events[]; .action == "destroy") and ([.events[].time_ns] == ([.events[].time_ns] | sort))' >/dev/null
echo "Verified persisted lifecycle events and recorder redaction"
api "/api/logs?app=$app&q=marker" | jq -e '
    any(.logs[]; .line | contains("final marker password=[REDACTED]")) and
    (tostring | contains("fixture-canary") | not)
' >/dev/null
echo "Verified persisted evidence after removal and observer recreation"
