package collector

import (
	"encoding/json"
	"log/slog"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"capscope/internal/config"
	"capscope/internal/docker"
	"capscope/internal/store"
)

func TestLifecycleAllowlistAndHealth(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "recorder.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	cfg := config.Config{RecorderEnabled: true, Exclude: regexp.MustCompile("^private")}
	m := NewManager(cfg, nil, st, nil, slog.Default())
	var ev docker.Event
	ev.Type = "container"
	ev.TimeNano = 12000000
	ev.Actor.ID = "abc"
	ev.Actor.Attributes = map[string]string{
		"name": "stack-shop-1", "com.docker.compose.project": "stack",
		"com.docker.compose.service": "shop", "token": "canary",
		"signal": "9", "exitCode": "137",
	}
	for _, action := range []string{"create", "exec_start: canary", "health_status: healthy", "kill", "pause", "unpause"} {
		ev.Action = action
		ev.TimeNano++
		m.handleEvent(t.Context(), ev)
	}
	if _, changed := ev.Actor.Attributes["status"]; changed {
		t.Fatal("mutated input attributes")
	}
	ev.Action = "stop"
	ev.Actor.Attributes["name"] = "private-one"
	m.handleEvent(t.Context(), ev)
	ev.Actor.Attributes["name"] = "stack-shop-1"
	m.cfg.RecorderEnabled = false
	m.handleEvent(t.Context(), ev)
	page, err := st.Lifecycle(t.Context(), store.EventQuery{App: "stack/shop", FromMS: 12, ToMS: 12})
	if err != nil || len(page.Events) != 5 || page.Events[1].Health != "healthy" ||
		page.Events[2].Signal == nil || *page.Events[2].Signal != 9 || page.Events[2].ExitCode != nil {
		t.Fatalf("unexpected events: %+v, %v", page, err)
	}
	data, err := json.Marshal(page)
	if err != nil || strings.Contains(string(data), "canary") {
		t.Fatalf("unexpected attribute in events: %s %v", data, err)
	}
}
