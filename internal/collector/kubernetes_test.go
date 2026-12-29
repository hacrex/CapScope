package collector

import (
	"encoding/json"
	"encoding/pem"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"capscope/internal/config"
	"capscope/internal/diagnosis"
	"capscope/internal/hub"
	"capscope/internal/k8s"
	"capscope/internal/store"
)

func TestPodCrashRecovery(t *testing.T) {
	// Serve a live pod with one previous execution, a failed init container
	// whose logs have rotated, and then a replacement with a different UID.
	var phase atomic.Int32
	var previousCalls atomic.Int32
	pod := func() string {
		const metadata = `"metadata":{"namespace":"ops","name":"shop","uid":"%s"}`
		if phase.Load() == 2 {
			return "{" + fmt.Sprintf(metadata, "uid2") + `,"status":{"containerStatuses":[{
"name":"api","state":{"terminated":{"reason":"Error","exitCode":137,"containerID":"containerd://first","finishedAt":"2026-01-02T10:00:05Z"}}}]}}`
		}
		current := `"containerID":"containerd://second","state":{"running":{"startedAt":"2026-01-02T10:00:06Z"}}`
		if phase.Load() == 1 {
			current = `"state":{"waiting":{"reason":"CrashLoopBackOff"}}`
		}
		return "{" + fmt.Sprintf(metadata, "uid1") + `,"spec":{"password":"fixture-canary"},"status":{
"initContainerStatuses":[{"name":"init","state":{"terminated":{"reason":"Error","exitCode":1,
"message":"fixture-canary","containerID":"containerd://init","finishedAt":"2026-01-02T09:59:59Z"}}}],
"containerStatuses":[{"name":"api","image":"shop:1","restartCount":1,` + current + `,
"lastState":{"terminated":{"reason":"OOMKilled","exitCode":137,"containerID":"containerd://first",
"startedAt":"2026-01-02T10:00:00Z","finishedAt":"2026-01-02T10:00:05Z"}}}]}}`
	}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/namespaces/ops/pods":
			_, _ = fmt.Fprintf(w, `{"items":[%s]}`, pod())
		case "/api/v1/namespaces/ops/pods/shop":
			_, _ = fmt.Fprint(w, pod())
		case "/api/v1/namespaces/ops/pods/shop/log":
			q := r.URL.Query()
			switch {
			case q.Get("container") == "init":
				http.Error(w, "fixture-canary", http.StatusForbidden)
			case q.Get("previous") == "true":
				previousCalls.Add(1)
				_, _ = fmt.Fprint(w, "2026-01-02T10:00:04Z ERROR password=fixture-canary\n")
			case phase.Load() == 2:
				_, _ = fmt.Fprint(w, "2026-01-02T10:00:04Z replacement\n")
			default:
				_, _ = fmt.Fprint(w, "2026-01-02T10:00:07Z current\n")
			}
		case "/apis/metrics.k8s.io/v1/namespaces/ops/pods/shop":
			http.Error(w, "fixture-canary", http.StatusForbidden)
		default:
			t.Errorf("unexpected request %s", r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	dir := t.TempDir()
	opts := k8s.Options{Namespace: "ops", Endpoint: server.URL, CAFile: filepath.Join(dir, "ca"), TokenFile: filepath.Join(dir, "token")}
	if err := os.WriteFile(opts.CAFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(opts.TokenFile, []byte("test-only"), 0600); err != nil {
		t.Fatal(err)
	}
	client, err := k8s.New(opts)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	cfg := config.Config{
		Runtime: "kubernetes", KubeMetrics: true, StatsInterval: time.Second, RecorderEnabled: true,
		SnapshotKinds: map[string]bool{"crash": true, "oom": true}, SnapshotLogLines: 10,
		RestartLoopWindow: time.Minute, RestartLoopCount: 3,
	}
	ctx := t.Context()
	manager := func() *Manager { return NewManager(cfg, nil, st, hub.New(4), slog.Default()) }
	m := manager()
	syncPod := func() {
		t.Helper()
		if err := m.syncKubernetes(ctx, client); err != nil {
			t.Fatal(err)
		}
	}
	syncPod()
	if running := m.Containers(""); len(running) != 1 || running[0].Name != "ops/shop/api" {
		t.Fatalf("live containers: %+v", running)
	}
	m = manager()
	syncPod()
	phase.Store(1)
	syncPod()
	if len(m.Containers("")) != 0 {
		t.Fatal("waiting container shown as running")
	}
	phase.Store(2)
	syncPod()
	list, err := st.ListSnapshots(ctx, "k8s/ops/shop", "", 10)
	if err != nil || len(list) != 3 || previousCalls.Load() != 1 {
		t.Fatalf("snapshots %v, previous requests %d, err %v", list, previousCalls.Load(), err)
	}
	for _, item := range list {
		sn, err := st.GetSnapshot(ctx, item.ID)
		if err != nil || sn.Kubernetes == nil {
			t.Fatalf("missing pod evidence: %v", err)
		}
		b, err := json.Marshal(sn)
		if err != nil || strings.Contains(string(b), "fixture-canary") || len(sn.Inspect) != 0 {
			t.Fatal("raw Kubernetes API data reached the snapshot")
		}
		report := diagnosis.Analyze(sn)
		switch {
		case sn.Kubernetes.UID == "uid2":
			if report.Code != "exit_137" || len(sn.Logs) != 1 || sn.Logs[0].Line != "replacement" {
				t.Fatalf("incorrect new pod attribution: %+v", sn)
			}
		case sn.Kubernetes.Container == "init":
			if sn.Kubernetes.LogsRead || len(sn.Logs) != 0 || sn.ExitCode != 1 {
				t.Fatal("missing logs suppressed or corrupted the init failure")
			}
		default:
			if !sn.Kubernetes.BackOff || sn.Kubernetes.BackOffSource != "waiting" || !sn.Kubernetes.Previous ||
				sn.RestartCount != 1 || report.Code != "oom" ||
				len(sn.Logs) != 1 || sn.Logs[0].Line != "ERROR password=[REDACTED]" || sn.Logs[0].Stream != "combined" {
				t.Fatalf("incorrect previous state: %+v", sn)
			}
			page, err := st.Lifecycle(ctx, store.EventQuery{App: sn.App, ContainerID: sn.ContainerID, ToMS: sn.TS})
			if err != nil || len(page.Events) != 3 || page.Events[2].Action != "die" {
				t.Fatalf("unexpected lifecycle: %+v %v", page, err)
			}
		}
	}
	rows, err := st.QueryLogs(ctx, store.LogQuery{App: "k8s/ops/shop"})
	if err != nil || len(rows) != 3 {
		t.Fatalf("unexpected repeated logs: %d %v", len(rows), err)
	}
}

func TestPodRetentionOnReplay(t *testing.T) {
	m := &Manager{cfg: config.Config{AppRetention: map[string]time.Duration{"k8s/ops/shop": time.Hour}}}
	old := time.Now().Add(-2 * time.Hour)
	for _, keep := range []time.Duration{0, 24 * time.Hour} {
		if !old.Before(m.podCutoff("k8s/ops/shop", keep)) || old.Before(m.podCutoff("k8s/ops/blog", keep)) {
			t.Errorf("incorrect per-app cutoff for global retention %v", keep)
		}
	}
	if !time.Now().Add(-30 * time.Minute).Before(m.podCutoff("k8s/ops/shop", time.Minute)) {
		t.Fatal("app retention extended the global window")
	}
}
