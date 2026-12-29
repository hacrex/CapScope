package diagnosis

import (
	"encoding/json"
	"strings"
	"testing"

	"capscope/internal/store"
)

func TestRuntimeEvidenceTakesPrecedence(t *testing.T) {
	for _, tc := range []struct {
		kind       string
		exit       int
		oom        bool
		code       string
		confidence string
	}{
		{"oom", 137, true, "oom", "observed"},
		{"crash", 1, true, "oom", "observed"},
		{"killed", 137, false, "signal", "observed"},
		{"crash", 137, false, "exit_137", "unknown"},
		{"crash", 139, false, "possible_segfault", "inferred"},
		{"crash", 143, false, "possible_sigterm", "inferred"},
		{"crash", 126, false, "command", "inferred"},
		{"crash", 127, false, "command", "inferred"},
		{"unhealthy", 0, false, "unhealthy", "observed"},
		{"clean_exit", 0, false, "clean_exit", "observed"},
		{"crash", 42, false, "nonzero_exit", "unknown"},
	} {
		sn := store.Snapshot{Kind: tc.kind, ExitCode: tc.exit, OOMKilled: tc.oom}
		r := Analyze(sn)
		if r.Code != tc.code || r.Confidence != tc.confidence || len(r.Evidence) == 0 || len(r.Checks) == 0 {
			t.Errorf("%+v: %+v", tc, r)
		}
		if !tc.oom && r.Checks[0].Category == "memory" {
			t.Errorf("suggested a memory fix without an OOM observation: %+v", r)
		}
	}
}

func TestCorrelationsAndRedaction(t *testing.T) {
	sn := store.Snapshot{
		App: "cart", TS: 2_000_000, Kind: "crash", ExitCode: 137, RestartsWindow: 3, MemLimit: 1 << 20,
		Metrics: []store.MetricPoint{{Mem: 1 << 20}, {Mem: 100}},
		Logs:    []store.LogRow{{Level: "error", Line: "OOM password=canary"}},
		Deploy:  &store.Deploy{TS: 1_100_000, App: "cart", Version: "canary"},
	}
	r := Analyze(sn)
	data, err := json.Marshal(r)
	if err != nil || strings.Contains(string(data), "canary") || r.Code != "exit_137" || r.Confidence != "unknown" {
		t.Fatalf("correlation must not change cause or copy sensitive values: %+v, %v", r, err)
	}
	facts := map[string]string{}
	for _, fact := range r.Evidence {
		facts[fact.Source] = fact.Detail
	}
	if !strings.Contains(facts["metrics"], "1.0 MiB") || facts["deploy"] == "" || facts["restarts"] == "" || facts["logs"] == "" {
		t.Fatal(facts)
	}
	for _, d := range []store.Deploy{
		{App: "cart", TS: sn.TS + 1},
		{App: "cart", TS: 1_099_999},
		{App: "other", TS: sn.TS - 1},
	} {
		sn.Deploy = &d
		for _, fact := range Analyze(sn).Evidence {
			if fact.Source == "deploy" {
				t.Errorf("unrelated deploy included: %+v", d)
			}
		}
	}
}
