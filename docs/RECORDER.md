# Container Black Box Recorder

The local Docker collector saves lifecycle events to SQLite. Set `RECORDER_ENABLED=false` to stop new event writes. Existing crash snapshots, alerts and historical events remain available. Recording is enabled by default in serve mode. Agent transport and Kubernetes event ingestion are outside this collector.

CapScope records container creation, start, restart, pause, unpause, stop, kill, OOM, exit, removal and health transitions. Entries contain an app, host, container identity, timestamp and the applicable exit code, signal number or health state. Raw labels, environment values, command arguments and exec actions are excluded. The same container include and exclude settings apply.

## Read a recording

Use your existing authenticated dashboard session. Both routes enforce app assignments.

- `GET /api/recorder/events?app=web` returns the latest 200 events in the previous hour, oldest first. Use `host` for an exact host ID (empty means local), `container_id` for an exact ID, `since` and `until` for inclusive Unix milliseconds spanning at most 24 hours, and `limit` from 1 to 500. Clean exits can appear even when their snapshot policy is disabled.
- `GET /api/snapshots/42/recorder?before=5m&after=1m` downloads a versioned JSON recording. The container ID, host and app come from the snapshot. Each side of the event window accepts zero to 30 minutes and retains up to 200 events nearest the incident. `truncated` warns when a side was capped. The snapshot keeps its captured log tail, resource samples and latest prior deploy independently of the event window. Inspect payloads and deploy notes are omitted. Review the file before sharing. Text redaction is best effort.

Event `ts` is Unix milliseconds. `time_ns` is an exact nanosecond decimal string so JavaScript clients preserve ordering. The database deduplicates replays by host, container, timestamp and action. The recorder uses the existing snapshot retention, shorter per-app limits and database size budget. A missing event can reflect downtime, filtering, disabled collection, retention or a write failure. Docker has limited event history, so a reconnect cannot guarantee gap-free evidence.

## Upgrade and verification

Take a consistent database backup before upgrading. The additive migration creates `container_events` and indexes without rewriting snapshots. Older snapshots can have empty event histories. To roll back, stop the writer and restore the matching backup and prior image.

Run `make test` and the [disposable Docker integration suite](../tests/integration/README.md). The Docker suite checks the difference between an explicit signal and a cgroup OOM, clean exits, redaction, removal, replay and data after observer recreation.
