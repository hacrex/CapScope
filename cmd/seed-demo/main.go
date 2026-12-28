// Command seed-demo fills a database with synthetic apps and two exit-137 incidents,
// so the UI can be tried without Docker using make demo.
package main

import (
	"context"
	"fmt"
	"os"
	"time"

	"capscope/internal/diagnosis"
	"capscope/internal/store"
)

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: seed-demo PATH")
		os.Exit(2)
	}
	st, err := store.Open(os.Args[1])
	if err != nil {
		panic(err)
	}
	defer func() { _ = st.Close() }()
	now := time.Now()
	for _, app := range []string{"shop", "blog"} {
		if err := st.UpsertContainer(store.ContainerRow{ID: app + "c1", Name: "srv-captain--" + app + ".1.x", App: app, Image: app + ":latest", Replica: "1", State: "running", FirstSeen: now.UnixMilli(), LastSeen: now.UnixMilli()}); err != nil {
			panic(err)
		}
		var rows []store.LogRow
		for i := 0; i < 300; i++ {
			ts := now.Add(time.Duration(i-300) * time.Second)
			lvl, line := "info", fmt.Sprintf(`{"level":"info","msg":"request handled","path":"/api/items/%d","ms":%d}`, i, 5+i%30)
			if i%37 == 0 {
				lvl, line = "error", fmt.Sprintf("ERROR upstream timeout calling payments (attempt %d)", i)
			}
			if i%23 == 0 {
				lvl, line = "warn", "WARN slow query 1200ms"
			}
			rows = append(rows, store.LogRow{TS: ts.UnixNano(), TSMs: ts.UnixMilli(), ContainerID: app + "c1", Container: "srv-captain--" + app + ".1.x", App: app, Stream: "o", Level: lvl, Line: line})
		}
		if err := st.InsertLogs(rows); err != nil {
			panic(err)
		}
		for i := 0; i < 120; i++ {
			ts := now.Add(time.Duration(i-120) * 10 * time.Second).UnixMilli()
			if err := st.InsertMetric(app+"c1", app, store.MetricPoint{TS: ts, CPU: 10 + float64(i%20), Mem: int64(100+i*2) << 20, MemLimit: 512 << 20}); err != nil {
				panic(err)
			}
		}
	}
	if err := seedIncidents(context.Background(), st, now.Add(-20*time.Minute)); err != nil {
		panic(err)
	}

	// Access-log style rows as if a reverse proxy emitted them: mixed paths,
	// status codes and client IPs, so the Access tab has data to show.
	ips := []string{"203.0.113.0", "198.51.100.0", "192.0.2.0"}
	paths := []string{"/", "/blog", "/api/items", "/api/items/7", "/static/app.js", "/vanity-url", "/wp-login.php"}
	statuses := []int{200, 200, 200, 200, 201, 301, 304, 404, 403, 500}
	var acc []store.AccessRow
	for i := 0; i < 900; i++ {
		ts := now.Add(-time.Duration(3600-i*4) * time.Second).UnixMilli()
		stt := statuses[i%len(statuses)]
		acc = append(acc, store.AccessRow{
			TS: ts, ContainerID: "nginx1", Container: "captain-nginx", App: "nginx",
			IP: ips[i%len(ips)], Method: "GET", Path: paths[i%len(paths)],
			Status: stt, Bytes: int64(200 + i%50*37), Referer: "", UA: "Mozilla/5.0",
		})
	}
	if err := st.InsertAccess(acc); err != nil {
		panic(err)
	}
}

// Both incidents end with exit 137. Only one has positive OOM evidence.
func seedIncidents(ctx context.Context, st *store.Store, crash time.Time) error {
	oom := store.Snapshot{
		TS: crash.UnixMilli(), DieTS: crash.UnixMilli(), Kind: "oom",
		ContainerID: "shopc0", Container: "srv-captain--shop.1.old", App: "shop",
		Image: "shop:1.4", ExitCode: 137, OOMKilled: true, MemLimit: 512 << 20, UptimeSec: 260,
		Logs: []store.LogRow{
			{TSMs: crash.Add(-26 * time.Second).UnixMilli(), Stream: "o", Level: "warn", Line: "WARN cache eviction queue full"},
			{TSMs: crash.Add(-2 * time.Second).UnixMilli(), Stream: "e", Level: "error", Line: "ERROR allocation failed"},
		},
	}
	for i := 0; i < 25; i++ {
		oom.Metrics = append(oom.Metrics, store.MetricPoint{
			TS:  crash.Add(time.Duration(i-25) * 10 * time.Second).UnixMilli(),
			CPU: 20 + float64(i), Mem: int64(202+i*12) << 20, MemLimit: oom.MemLimit,
		})
	}
	if _, err := st.RecordDeploy(store.Deploy{TS: crash.Add(-270 * time.Second).UnixMilli(), App: oom.App, Version: "v1.4"}); err != nil {
		return err
	}
	if err := writeIncident(ctx, st, oom, []store.LifecycleEvent{
		{TimeNS: crash.Add(-260 * time.Second).UnixNano(), Action: "start"},
		{TimeNS: crash.Add(-30 * time.Second).UnixNano(), Action: "health_status", Health: "unhealthy"},
		{TimeNS: crash.Add(-time.Second).UnixNano(), Action: "oom"},
	}); err != nil {
		return err
	}

	stop := crash.Add(-10 * time.Minute)
	signal := 9
	killed := store.Snapshot{
		TS: stop.UnixMilli(), DieTS: stop.UnixMilli(), Kind: "killed",
		ContainerID: "blogc0", Container: "srv-captain--blog.1.old", App: "blog",
		Image: "blog:2.1", ExitCode: 137, MemLimit: 512 << 20, UptimeSec: 180,
		Logs: []store.LogRow{
			{TSMs: stop.Add(-3 * time.Second).UnixMilli(), Stream: "o", Level: "info", Line: "INFO request completed"},
		},
		Metrics: []store.MetricPoint{
			{TS: stop.Add(-10 * time.Second).UnixMilli(), CPU: 5, Mem: 90 << 20, MemLimit: 512 << 20},
		},
	}
	return writeIncident(ctx, st, killed, []store.LifecycleEvent{
		{TimeNS: stop.Add(-180 * time.Second).UnixNano(), Action: "start"},
		{TimeNS: stop.Add(-100 * time.Millisecond).UnixNano(), Action: "kill", Signal: &signal},
	})
}

func writeIncident(ctx context.Context, st *store.Store, sn store.Snapshot, events []store.LifecycleEvent) error {
	sn.Summary = diagnosis.Analyze(sn).Conclusion
	if _, err := st.InsertSnapshot(sn); err != nil {
		return err
	}
	when := time.UnixMilli(sn.TS)
	events = append(events,
		store.LifecycleEvent{TimeNS: when.UnixNano(), Action: "die", ExitCode: &sn.ExitCode},
		store.LifecycleEvent{TimeNS: when.Add(5 * time.Second).UnixNano(), Action: "destroy"},
	)
	for _, e := range events {
		e.App, e.Container, e.ContainerID = sn.App, sn.Container, sn.ContainerID
		if err := st.RecordLifecycle(ctx, e); err != nil {
			return err
		}
	}
	return nil
}
