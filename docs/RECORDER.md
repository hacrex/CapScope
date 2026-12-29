# Container Black Box Recorder

The Docker, [Podman](PODMAN.md) and [Kubernetes](KUBERNETES.md) collectors save lifecycle evidence to SQLite. Set `RECORDER_ENABLED=false` to stop new event writes. Existing crash snapshots, alerts and historical events remain available. Recording is enabled by default in serve mode. Kubernetes derives start and exit times from pod status. Optional Kubernetes restart warnings can annotate a crash snapshot. Raw Events and agent streams are excluded from the journal.

CapScope records container creation, start, restart, pause, unpause, stop, kill, OOM, exit, removal and health transitions. Entries contain an app, host, container identity, timestamp and the applicable exit code, signal number or health state. Raw labels, environment values, command arguments and exec actions are excluded. The same container include and exclude settings apply.

## Replay an incident

Open **Crashes**, select a snapshot and look for **Incident Time Machine**. **Previous**, **Next** and the slider step through recorded observations. **Play** advances one observation at a time regardless of the interval between samples. Offsets show elapsed time relative to the incident. Resource values come from the most recent sample at or before the selected time. The UI never interpolates across a gap.

Use **Lifecycle**, **Logs**, **Resources** and **Deploys** to filter the list. The incident remains visible under each filter. **Jump to incident** returns to time zero. The default view covers five minutes before and one minute after the incident. **Download JSON** requests a fresh recording and includes the full captured snapshot, which can extend beyond those bounds. An older incident may have only a snapshot and no lifecycle history.

## Read a recording

Use your existing authenticated dashboard session. Both routes enforce app assignments.

- `GET /api/recorder/events?app=web` returns the latest 200 events in the previous hour, oldest first. Use `host` for an exact host ID (empty means local), `container_id` for an exact ID, `since` and `until` for inclusive Unix milliseconds spanning at most 24 hours, and `limit` from 1 to 500. Clean exits can appear even when their snapshot policy is disabled.
- `GET /api/snapshots/42/recorder?before=5m&after=1m` downloads a versioned JSON recording. The container ID, host and app come from the snapshot. Each side of the event window accepts zero to 30 minutes and retains up to 200 events nearest the incident. `truncated` warns when a side was capped. The snapshot keeps its captured log tail, resource samples and latest prior deploy independently of the event window. Inspect payloads and deploy notes are omitted. Review the file before sharing. Text redaction is best effort.

Event `ts` is Unix milliseconds. `time_ns` is an exact nanosecond decimal string so JavaScript clients preserve ordering. The database deduplicates replays by host, container, timestamp and action. The recorder uses the existing snapshot retention, shorter per-app limits and database size budget. A missing event can reflect downtime, filtering, disabled collection, retention or a write failure. Docker has limited event history, so a reconnect cannot guarantee gap-free evidence.

## How CapScope explains an incident

`GET /api/snapshots/{id}`, the recording and `GET /api/advice/{id}` return an `explanation` object. Each report contains a conclusion, confidence, supporting facts and suggested checks. The confidence describes the available evidence for the conclusion. It is independent of severity.

- **Observed** means the selected runtime or collector recorded the event. A signal before death establishes a signal was sent. It does not identify who sent it.
- **Inferred** identifies a conventional interpretation of an exit code, such as 139 being consistent with a segmentation fault.
- **Unknown** leaves the cause open. An isolated exit 137 is insufficient to identify an OOM. An OOM observation is required to recommend a memory investigation as the primary check.

Sampled peaks, error counts, repeated deaths and deploys in the preceding 15 minutes add context. They do not upgrade a possible cause to an observed one. The report never executes a remediation command. Markdown, incident HTML and the rule-based MCP fallback use the same rules. Older snapshots retain their original stored summaries.

## Upgrade and verification

Take a consistent database backup before upgrading. The additive migration creates `container_events` and indexes without rewriting snapshots. Older snapshots can have empty event histories. To roll back, stop the writer and restore the matching backup and prior image.

Run `make test` and the [disposable Docker integration suite](../tests/integration/README.md). The Docker suite checks the difference between an explicit signal and a cgroup OOM, clean exits, redaction, removal, replay and data after observer recreation.
