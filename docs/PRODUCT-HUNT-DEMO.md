# Two containers, one exit code

## Product Hunt listing

**Name** · CapScope

**Tagline**

Replay the last minutes of a crashed container

**Description**

When a container disappears, its last log lines can disappear with it. CapScope saves logs, resource samples and lifecycle events in SQLite. Replay an incident, check the preceding deploy and see whether the runtime recorded an out-of-memory kill. Exit 137 alone leaves the cause open. Self-host one Go binary with Docker, rootless Podman or a single Kubernetes namespace.

**Details**

- [Website](https://cap-scope.vercel.app/) · [Source](https://github.com/hacrex/CapScope) · [Release and installation](https://github.com/hacrex/CapScope/releases/tag/v1.0.0)
- Free and open source under the MIT license. Self-hosted.
- Suggested topics include Developer Tools, Open Source and DevOps.

## Screenshot gallery

The **Marketing preview** workflow creates PNGs from the checked-in [website screenshots](../m-site/assets/screens) and the existing CapScope icon. Download the `capscope-marketing` artifact, select `capscope-logo.png` for the 240 × 240 thumbnail and use the five numbered 1270 × 760 images in order. The remaining images are internal previews. The workflow only generates assets. It does not post to Product Hunt.

| File | Caption |
| --- | --- |
| `01-replay.png` | Follow the last memory sample, allocation failure, OOM event, exit and removal in the Incident Time Machine. |
| `02-shop.png` | Docker recorded an OOM kill for the shop container. A recent deployment gives the team a release to investigate. |
| `03-blog-events.png` | The blog also exited with 137. Here the recorded event was signal 9, with the sender unknown. |
| `04-logs.png` | Find slow queries and upstream timeouts in the saved application logs. |
| `05-access.png` | Check the reverse proxy’s request totals, status codes and top paths. |

To refresh the site captures, run **Marketing preview** on a trusted checkout, inspect the new unnumbered images from the isolated demo, and replace the matching files in `m-site/assets/screens/`. Keep the replay and assessment from the same run. Check the screenshot dimensions and captions in `m-site/index.html`. Run the workflow again to generate the numbered images from the reviewed set.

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
