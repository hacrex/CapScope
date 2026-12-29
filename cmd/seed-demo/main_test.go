package main

import (
	"path/filepath"
	"testing"
	"time"

	"capscope/internal/diagnosis"
	"capscope/internal/store"
)

func TestDemoRecordings(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "demo.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := t.Context()
	if err := seedIncidents(ctx, st, time.Unix(1700000000, 0)); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[int64]string{1: "oom", 2: "signal"} {
		sn, err := st.GetSnapshot(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		r := diagnosis.Analyze(sn)
		if sn.ExitCode != 137 || r.Code != want || r.Confidence != "observed" || sn.Summary != r.Conclusion {
			t.Errorf("snapshot %d assessment = %+v", id, r)
		}
		start := sn.TS - (5 * time.Minute).Milliseconds()
		if len(sn.Logs) == 0 || len(sn.Metrics) == 0 {
			t.Fatalf("missing evidence for %d", id)
		}
		for _, l := range sn.Logs {
			if l.TSMs < start || l.TSMs > sn.TS {
				t.Errorf("log outside replay window for %d", id)
			}
		}
		for _, m := range sn.Metrics {
			if m.TS < start || m.TS > sn.TS {
				t.Errorf("sample outside replay window for %d", id)
			}
		}
		page, err := st.Lifecycle(ctx, store.EventQuery{
			App: sn.App, ContainerID: sn.ContainerID, FromMS: start, ToMS: sn.TS + 60000,
		})
		if err != nil {
			t.Fatal(err)
		}
		e := page.Events
		if len(e) < 4 || e[0].Action != "start" || e[len(e)-2].Action != "die" ||
			e[len(e)-2].TS != sn.TS || e[len(e)-1].Action != "destroy" {
			t.Fatalf("unexpected recording for %d: %+v", id, e)
		}
		if id == 1 {
			deploy, err := st.DeployBefore(ctx, sn.App, sn.TS)
			if err != nil || deploy.TS < start || deploy.Version != "v1.4" || e[2].Action != "oom" {
				t.Errorf("missing release or OOM evidence: %+v %v", deploy, err)
			}
		} else if e[1].Action != "kill" || e[1].Signal == nil || *e[1].Signal != 9 {
			t.Error("missing SIGKILL")
		}
	}
}
