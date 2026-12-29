#!/usr/bin/env bash
# All cluster actions use a private kubeconfig for a new disposable kind cluster.
set -euo pipefail
tmp=$(mktemp -d)
export KUBECONFIG="$tmp/config"
cluster="capscope-$(openssl rand -hex 5)"
ns=capscope-test
chart=deploy/charts/capscope
image="capscope:$cluster"
fixture=alpine:3.21
forward=
metrics=${CAPSCOPE_TEST_METRICS:-0}
stop_forward() {
    if [[ -n $forward ]]; then
        kill "$forward" 2>/dev/null || true
        wait "$forward" || true
        forward=
    fi
}
cleanup() {
    stop_forward
    kind delete cluster --name "$cluster" >/dev/null 2>&1 || true
    docker image rm "$image" >/dev/null 2>&1 || true
    rm -rf -- "$tmp"
}
trap cleanup EXIT
k() { kubectl --context "kind-$cluster" --namespace "$ns" "$@"; }
diagnose() {
    echo "Kubernetes check failed at line $1"
    k get pods,pvc --request-timeout=10s || true
    if [[ $metrics == 1 ]]; then
        kubectl --context "kind-$cluster" -n kube-system logs deployment/metrics-server --tail=10 --request-timeout=10s || true
    fi
    k logs deployment/capscope --tail=20 --request-timeout=10s || true
    k get events --sort-by=.lastTimestamp --request-timeout=10s | tail -12 || true
}
trap 'diagnose "$LINENO"' ERR
helm lint "$chart"
helm template capscope "$chart" --namespace "$ns" >"$tmp/render"
if grep -Eq 'hostPath:|docker.sock|kind: ClusterRole|metrics.k8s.io|resources: \["events"\]' "$tmp/render"; then
    echo "Unexpected default permissions or host mount"
    exit 1
fi
helm template capscope "$chart" --set kubernetes.metrics=true >"$tmp/metrics"
grep -q 'metrics.k8s.io' "$tmp/metrics"
helm template capscope "$chart" --set runtime=docker >"$tmp/docker"
grep -q 'docker.sock' "$tmp/docker"
grep -q 'automountServiceAccountToken: false' "$tmp/docker"
if grep -Eq 'kind: (Role|ClusterRole)' "$tmp/docker"; then exit 1; fi
echo "Verified default and optional Helm profiles"
kind version
kind create cluster --name "$cluster" --wait 150s
if [[ $metrics == 1 ]]; then
    # Never install this in an existing cluster. Only the disposable kind
    # node uses a self-signed kubelet serving certificate.
    version=v0.9.2
    sha=2c8b89d78dadd8e0b73c8d00a684d5e5e067f622616ef0f6af9b0278638cf504
    curl --proto '=https' --proto-redir '=https' -fsSL --retry 3 --max-time 60 \
        "https://github.com/kubernetes-sigs/metrics-server/releases/download/$version/components.yaml" -o "$tmp/metrics.yaml"
    echo "$sha  $tmp/metrics.yaml" | sha256sum --check -
    kubectl --context "kind-$cluster" apply -f "$tmp/metrics.yaml"
    kubectl --context "kind-$cluster" -n kube-system patch deployment metrics-server --type=json \
        -p='[{"op":"add","path":"/spec/template/spec/containers/0/args/-","value":"--kubelet-insecure-tls"}]'
fi
docker build -t "$image" .
docker pull "$fixture"
docker pull python:3.13-alpine
kind load docker-image "$image" "$fixture" python:3.13-alpine --name "$cluster"
if [[ $metrics == 1 ]]; then
    kubectl --context "kind-$cluster" -n kube-system rollout status deployment/metrics-server --timeout=180s
    kubectl --context "kind-$cluster" wait --for=condition=Available apiservice/v1beta1.metrics.k8s.io --timeout=90s
fi
k create namespace "$ns"
pass=$(openssl rand -hex 24)
printf '%s' "$pass" | k create secret generic capscope-auth --from-file=password=/dev/stdin
helm install capscope "$chart" --kube-context "kind-$cluster" --namespace "$ns" \
    --set image.repository=capscope --set-string image.tag="$cluster" --set image.pullPolicy=Never \
    --set-string kubernetes.labelSelector='capscope-test=yes' --set-string kubernetes.pollInterval=2s \
    --set kubernetes.backoffEvents=true --set persistence.size=256Mi --wait --timeout 150s
sa="system:serviceaccount:$ns:capscope"
k auth can-i get pods --subresource=log --as="$sa"
k auth can-i list pods --as="$sa"
k auth can-i list events --as="$sa"
for check in 'get secrets' 'create pods' 'list nodes' 'list pods --all-namespaces' 'get pods.metrics.k8s.io'; do
    # A denial is mandatory. A discovery or transport error cannot count as a pass.
    read -r -a args <<< "$check"
    result=$(k auth can-i "${args[@]}" --as="$sa" 2>/dev/null || true)
    [[ $result == no ]]
done
echo "Verified namespaced pod and log permissions, with secrets, writes and cluster access denied"
login() {
    stop_forward
    local pod port
    pod=$(k get pods -l app.kubernetes.io/name=capscope -o json |
        jq -er '.items[] | select(.metadata.deletionTimestamp == null and .status.phase == "Running") | .metadata.name')
    # Track kubectl itself, not the PID of a shell wrapper. Use the new pod
    # and a kernel-assigned port on every observer restart.
    : >"$tmp/forward"
    kubectl --context "kind-$cluster" --namespace "$ns" port-forward --address=127.0.0.1 \
        "pod/$pod" :8080 >"$tmp/forward" 2>&1 &
    forward=$!
    for ((attempt=0; attempt<100; attempt++)); do
        port=$(sed -n 's/^Forwarding from 127[.]0[.]0[.]1:\([0-9]*\) .*/\1/p' "$tmp/forward")
        if [[ -n $port ]] && kill -0 "$forward" 2>/dev/null; then
            base="http://127.0.0.1:$port"
            if curl --max-time 3 -fsS "$base/healthz" >/dev/null; then break; fi
        fi
        sleep 0.2
    done
    if ((attempt == 100)); then
        cat "$tmp/forward"
        diagnose "$LINENO"
        return 1
    fi
    kill -0 "$forward"
    [[ $(curl -sS --max-time 5 -o /dev/null -w '%{http_code}' "$base/api/snapshots") == 401 ]]
    token=$(printf '%s' "$pass" | jq -Rs '{username:"admin",password:.}' |
        curl -fsS --max-time 10 -H 'Content-Type: application/json' --data-binary @- "$base/api/login" | jq -er '.token')
}
api() { curl -fsS --max-time 5 -H "Authorization: Bearer $token" "$base$1"; }
wait_for() {
    local path=$1 check=$2
    for ((i=0; i<100; i++)); do
        if api "$path" | jq -e "$check" >/dev/null; then return 0; fi
        sleep 1
    done
    echo "No match on $path for $check"
    return 1
}

# Capture a previous execution. Delay the first poll until the replacement
# is running, so the test cannot accidentally pass using only current logs.
k scale deployment/capscope --replicas=0
k wait --for=delete pod -l app.kubernetes.io/name=capscope --timeout=90s
k apply -f - <<'YAML'
apiVersion: v1
kind: Pod
metadata:
  name: restart-fixture
  labels:
    capscope-test: "yes"
spec:
  automountServiceAccountToken: false
  restartPolicy: OnFailure
  terminationGracePeriodSeconds: 1
  containers:
    - name: worker
      image: alpine:3.21
      imagePullPolicy: Never
      command: ["sh", "-c"]
      args:
        - |
          if [ ! -e /work/once ]; then
            touch /work/once
            echo "ERROR previous password=fixture-canary" >&2
            exit 42
          fi
          echo "new execution"
          # Keep a measurable signal inside the fixture's 100m CPU limit.
          while :; do :; done
      resources:
        limits:
          memory: 32Mi
          cpu: 100m
      volumeMounts:
        - name: state
          mountPath: /work
  volumes:
    - name: state
      emptyDir: {}
YAML
k wait --for=jsonpath='{.status.containerStatuses[0].restartCount}'=1 pod/restart-fixture --timeout=120s
k wait --for=condition=Ready pod/restart-fixture --timeout=60s
uid=$(k get pod restart-fixture -o jsonpath='{.metadata.uid}')
k scale deployment/capscope --replicas=1
k rollout status deployment/capscope --timeout=120s
login
app="k8s/$ns/restart-fixture"
wait_for "/api/snapshots?app=$app" '(.snapshots | length) == 1'
wait_for "/api/logs?app=$app" 'any(.logs[]; .line == "new execution")'
id=$(api "/api/snapshots?app=$app" | jq -er '.snapshots[0].id')
verify_recording() {
    api "/api/snapshots/$id/recorder" | jq -e --arg uid "$uid" '
      .snapshot.kubernetes.uid == $uid and .snapshot.kubernetes.previous and .snapshot.kubernetes.logs_read and
      .snapshot.exit_code == 42 and .snapshot.restart_count == 1 and .explanation.code == "nonzero_exit" and
      any(.snapshot.logs[]; .stream == "combined" and (.line | contains("password=[REDACTED]"))) and
      all(.snapshot.logs[]; .line != "new execution") and (tostring | contains("fixture-canary") | not) and
      ([.events[] | select(.action == "die" and .exit_code == 42)] | length) == 1
    ' >/dev/null
}
verify_recording
echo "Verified previous execution, exit 42, current logs, redaction and pod identity"
if [[ $metrics == 1 ]]; then
    # Upgrade the same PVC and prove the previously denied API is now
    # accessible only for individual pods within this namespace.
    api "/api/metrics?app=$app" | jq -e '(.points | length) == 0' >/dev/null
    stop_forward
    helm upgrade capscope "$chart" --kube-context "kind-$cluster" --namespace "$ns" \
        --reuse-values --set kubernetes.metrics=true --wait --timeout 150s
    k auth can-i get pods.metrics.k8s.io --as="$sa"
    [[ $(k auth can-i list pods.metrics.k8s.io --as="$sa" 2>/dev/null || true) == no ]]
    [[ $(kubectl --context "kind-$cluster" -n default auth can-i get pods.metrics.k8s.io --as="$sa" 2>/dev/null || true) == no ]]
else
    stop_forward
    k rollout restart deployment/capscope
fi
k rollout status deployment/capscope --timeout=120s
login
wait_for "/api/containers" 'any(.containers[]; .name == "capscope-test/restart-fixture/worker")'
api "/api/snapshots?app=$app" | jq -e '(.snapshots | length) == 1' >/dev/null
api "/api/logs?app=$app" | jq -e '(.logs | length) == 2' >/dev/null
if [[ $metrics == 1 ]]; then
    wait_for "/api/containers" 'any(.containers[]; .name == "capscope-test/restart-fixture/worker" and .mem > 0 and .cpu > 0 and .sample_ts > 0)'
    cid=$(api "/api/containers" | jq -er '.containers[] | select(.name == "capscope-test/restart-fixture/worker") | .id')
    [[ $cid == "k8s:$uid:worker:"* ]]
    history="/api/metrics?app=$app&container=$cid&range=15m"
    wait_for "$history" '([.points[] | select(.mem > 0 and .cpu > 0)] | length) >= 2'
    k get --raw "/apis/metrics.k8s.io/v1beta1/namespaces/$ns/pods/restart-fixture" | jq -e '
        any(.containers[]; .name == "worker" and .usage.cpu != null and .usage.memory != null)' >/dev/null
    echo "Verified Metrics Server $version, scoped opt-in, live CPU and memory and two history buckets"
fi
k delete pod restart-fixture --timeout=60s
wait_for "/api/containers" '(.containers | length) == 0'
verify_recording
if [[ $metrics == 1 ]]; then
    api "$history" | jq -e '([.points[] | select(.mem > 0 and .cpu > 0)] | length) >= 2' >/dev/null
    echo "Verified per-execution resource history after pod deletion"
fi
echo "Verified no duplicate evidence after restart and recovery from the PVC after pod deletion"

# A bounded allocation under a real memory limit and a separate crash loop.
k apply -f - <<'YAML'
apiVersion: v1
kind: Pod
metadata:
  name: oom-fixture
  labels:
    capscope-test: "yes"
spec:
  automountServiceAccountToken: false
  restartPolicy: Never
  containers:
    - name: worker
      image: python:3.13-alpine
      imagePullPolicy: Never
      resources:
        limits:
          memory: 64Mi
          cpu: 250m
      command: ["python", "-c"]
      args:
        - |
          import time
          pages = []
          for _ in range(96):
              pages.append(bytearray(1024 * 1024))
              time.sleep(0.02)
---
apiVersion: v1
kind: Pod
metadata:
  name: backoff-fixture
  labels:
    capscope-test: "yes"
spec:
  automountServiceAccountToken: false
  restartPolicy: OnFailure
  containers:
    - name: worker
      image: alpine:3.21
      imagePullPolicy: Never
      command: ["sh", "-c", "echo 'ERROR startup failed'; exit 7"]
      resources:
        limits:
          memory: 32Mi
          cpu: 100m
YAML
k wait --for=jsonpath='{.status.containerStatuses[0].state.terminated.reason}'=OOMKilled pod/oom-fixture --timeout=120s
wait_for "/api/snapshots?app=k8s/$ns/oom-fixture" 'any(.snapshots[]; .oom_killed and .exit_code == 137)'
oom_id=$(api "/api/snapshots?app=k8s/$ns/oom-fixture" | jq -er '.snapshots[0].id')
api "/api/snapshots/$oom_id/recorder" | jq -e '
    .snapshot.kubernetes.reason == "OOMKilled" and .explanation.code == "oom" and
    .explanation.confidence == "observed" and any(.events[]; .action == "oom")' >/dev/null
echo "Verified Kubernetes OOMKilled and exit 137 under a 64 MiB cgroup limit"
wait_for "/api/snapshots?app=k8s/$ns/backoff-fixture" 'any(.snapshots[]; .restarts_window >= 2 and .exit_code == 7)'
backoff_seen() {
    local id
    for id in $(api "/api/snapshots?app=k8s/$ns/backoff-fixture" | jq -r '.snapshots[].id'); do
        if api "/api/snapshots/$id/recorder" | jq -e '
            .snapshot.kubernetes.crash_loop_backoff and .snapshot.restart_count > 0 and
            any(.explanation.evidence[]; .detail | contains("CrashLoopBackOff"))' >/dev/null; then
            return 0
        fi
    done
    return 1
}
for ((i=0; i<90; i++)); do
    if backoff_seen; then break; fi
    sleep 1
done
if ! backoff_seen; then
    k get pod backoff-fixture -o json | jq '.status.containerStatuses[] | {restartCount,state,lastState}'
    k get events --field-selector reason=BackOff -o json | jq '.items[] | {reason,lastTimestamp,eventTime,series,involvedObject}'
    diagnose "$LINENO"
    exit 1
fi
echo "Verified repeated exits and observed CrashLoopBackOff evidence"
