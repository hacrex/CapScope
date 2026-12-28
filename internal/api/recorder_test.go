package api

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"capscope/internal/auth"
	"capscope/internal/store"
)

func TestRecordingScopedExport(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "scope.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	s := &Server{st: st, sessions: auth.NewSessionManager(slog.Default())}
	uid, err := st.CreateUser("reader", "unused", auth.RoleViewer)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.ReplaceUserApps(uid, []string{"web"}); err != nil {
		t.Fatal(err)
	}
	token, err := s.sessions.CreateSession(uid, "reader", auth.RoleViewer)
	if err != nil {
		t.Fatal(err)
	}
	sn := store.Snapshot{TS: 500000, App: "web", Kind: "crash", ContainerID: "one", ExitCode: 137,
		Inspect: json.RawMessage(`{"env":"canary"}`), Logs: []store.LogRow{{Line: "password=canary"}}}
	id, err := st.InsertSnapshot(sn)
	if err != nil {
		t.Fatal(err)
	}
	sn.App = "other"
	other, err := st.InsertSnapshot(sn)
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range []store.LifecycleEvent{
		{App: "web", ContainerID: "one", TimeNS: 500000000000, Action: "die"},
		{App: "web", ContainerID: "one", TimeNS: 500001000000, Action: "destroy"},
		{App: "web", ContainerID: "two", TimeNS: 500002000000, Action: "oom"},
		{App: "web", ContainerID: "one", TimeNS: 500003000000, Action: "kill", HostID: "other"},
	} {
		if err := st.RecordLifecycle(t.Context(), ev); err != nil {
			t.Fatal(err)
		}
	}
	for _, d := range []store.Deploy{
		{App: "web", TS: 499999, Version: "v2", Note: "canary"},
		{App: "web", TS: 400000, Version: "v1"},
	} {
		if _, err := st.RecordDeploy(d); err != nil {
			t.Fatal(err)
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/snapshots/{id}/recorder", s.snapshotRecording)
	mux.HandleFunc("GET /api/recorder/events", s.recorderEvents)
	get := func(path string, code int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != code || strings.Contains(w.Body.String(), "canary") {
			t.Fatalf("%s returned %d, expected %d or leaked a secret", path, w.Code, code)
		}
		return w
	}
	path := "/api/snapshots/" + strconv.FormatInt(id, 10) + "/recorder"
	w := get(path+"?host=other&container_id=two", 200)
	var got recording
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || got.Version != 1 || got.Explanation.Code != "exit_137" ||
		len(got.Events) != 2 || got.Events[0].Action != "die" || got.Events[1].Action != "destroy" ||
		got.Snapshot.Deploy == nil || got.Snapshot.Deploy.Version != "v2" ||
		!strings.Contains(w.Header().Get("Content-Disposition"), ".json") {
		t.Fatalf("unexpected export: %+v, %v", got, err)
	}
	get(path+"?before=-1s", 400)
	get(path+"?after=1h", 400)
	get("/api/snapshots/"+strconv.FormatInt(other, 10)+"/recorder?app=web", 403)
	get("/api/recorder/events?app=other", 403)
	get("/api/recorder/events?app=web&since=1&until=100000000", 400)
	get("/api/recorder/events?app=web&limit=501", 400)
	get("/api/recorder/events?app=web&since=490000&until=500001", 200)
}
