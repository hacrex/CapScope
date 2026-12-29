package store

import (
	"path/filepath"
	"testing"
	"time"
)

func TestLifecycleReopenIsolationAndRetention(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "events.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ts := time.Now().Add(-48 * time.Hour).UnixMilli()
	zero := 0
	for _, event := range []LifecycleEvent{
		{App: "web", ContainerID: "a", Action: "die", TimeNS: ts*1_000_000 + 2, ExitCode: &zero},
		{App: "web", ContainerID: "a", Action: "start", TimeNS: ts*1_000_000 + 1},
		{App: "web", ContainerID: "a", Action: "die", TimeNS: ts*1_000_000 + 2, ExitCode: &zero},
		{App: "web", ContainerID: "a", Action: "stop", TimeNS: ts*1_000_000 + 3},
		{App: "web", ContainerID: "a", HostID: "remote", Action: "oom", TimeNS: ts*1_000_000 + 2},
		{App: "web", ContainerID: "b", Action: "oom", TimeNS: ts*1_000_000 + 2},
		{App: "secret", ContainerID: "a", Action: "oom", TimeNS: ts*1_000_000 + 4},
	} {
		if err := s.RecordLifecycle(ctx, event); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	q := EventQuery{App: "web", ContainerID: "a", FromMS: ts, ToMS: ts, Limit: 3}
	page, err := s.Lifecycle(ctx, q)
	if err != nil || page.Truncated || len(page.Events) != 3 || page.Events[0].Action != "start" ||
		page.Events[1].ExitCode == nil || *page.Events[1].ExitCode != 0 || page.Events[2].Action != "stop" {
		t.Fatalf("events after replay: %+v %v", page, err)
	}
	q.Limit = 1
	for first, want := range map[bool]string{true: "start", false: "stop"} {
		q.First = first
		page, err := s.Lifecycle(ctx, q)
		if err != nil || !page.Truncated || len(page.Events) != 1 || page.Events[0].Action != want {
			t.Fatalf("limit: %+v, %v", page, err)
		}
	}
	if n, err := s.PrunePerApp(ctx, map[string]time.Duration{"web": time.Hour}); err != nil || n != 5 {
		t.Fatalf("per-app prune: %d, %v", n, err)
	}
	if n, err := s.Prune(ctx, 0, 0, 24*time.Hour); err != nil || n != 1 {
		t.Fatalf("global prune: %d, %v", n, err)
	}
}
