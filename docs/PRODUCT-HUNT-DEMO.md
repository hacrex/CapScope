# Two containers, one exit code

**Launch tagline**

Replay the last minutes of a crashed Docker container.

**Short description**

CapScope stores Docker logs, metrics and lifecycle events in SQLite. After a container disappears, open the incident to see the final log lines, the last memory samples and the evidence behind the crash assessment. Run it on a single Docker host.

## Run the demo

From a checkout with Go 1.26, Make and Bash, run `make demo`. Open the [shop incident](http://127.0.0.1:8080/?tab=crashes#crash=1) and the [blog incident](http://127.0.0.1:8080/?tab=crashes#crash=2) in separate tabs. Use a clean browser profile at 1440 × 900. Keep a visible **Synthetic demo** caption in any published recording.

The launcher uses a fresh temporary database on each run, connects to an unused socket in that temporary directory and binds to `127.0.0.1:8080`. A disconnected Docker status is expected. This local demo has no password. Keep it on loopback and press Ctrl+C to stop it and remove its temporary files.

## 45-second walkthrough

| Time | On screen | Narration |
| --- | --- | --- |
| 0–5 s | Show **Crashes** with both rows | “Two containers disappeared. Both exited with 137. Which one ran out of memory?” |
| 5–12 s | Open **shop**. Point to **Crash assessment** and its evidence | “Docker reported an out-of-memory kill here. The highest sample was 490 MiB against a 512 MiB limit.” |
| 12–20 s | Scroll to **Incident Time Machine**. Select **Deploys**, then **Resources** | “Version 1.4 shipped four and a half minutes earlier. Memory climbed. The timing gives me a release to investigate.” |
| 20–28 s | Select **Logs**, then **Lifecycle**. Step back from the incident and press **Play** | “An allocation failed. Docker recorded the OOM, exit and removal. The evidence survived.” |
| 28–37 s | Switch to **blog**, then **Lifecycle** | “Same exit code. Here Docker recorded signal nine. The evidence doesn’t say who sent it.” |
| 37–45 s | Select **Jump to incident** and **Download JSON** | “I can hand the recording to a teammate. CapScope keeps this history on one Docker host.” |

The replay advances between observations. The offsets show the real gaps. The last sample can be below the limit even when a later OOM is confirmed. A nearby deploy is context for the investigation.

## Before recording

- Compare both links after a fresh `make demo`. Run `bash scripts/demo.sh --check` with curl and jq to exercise both recordings against the running server. Stop any earlier demo first.
- Keep the browser address bar, notifications and downloads free of private data. Inspect the exported JSON before sharing.
- The second example demonstrates a `killed` snapshot. A live deployment must include `killed` in `SNAPSHOT_KINDS` to save those snapshots. The local Docker recorder can retain the signal event independently.
- For real workload verification, see the [Docker integration suite](../tests/integration/README.md). For retention, access controls and evidence limits, see the [recorder guide](RECORDER.md).
