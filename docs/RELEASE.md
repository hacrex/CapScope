# CapScope v1.0.1

**Find out why a container stopped, even after it disappears.** Open **Crashes** and choose a snapshot to replay the final log lines, resource samples and lifecycle events alongside the most recent deploy. CapScope stores the evidence in SQLite and serves the dashboard from one Go binary.

## What changed

- Use [MCP incident replay](https://github.com/hacrex/CapScope/blob/v1.0.1/docs/MCP.md) to retrieve the same redacted evidence as the HTTP recorder. The local stdio command opens an existing SQLite database read-only.
- **MCP client migration** — Use a valid admin session. Viewer sessions are rejected. Parse JSON from `content[0].text`. SQL requires `CAPSCOPE_MCP_SQL=true` and model summaries require an explicit `OLLAMA_URL`. Session revocation takes effect on the next tool request.
- Try the [interactive crash playground](https://cap-scope.vercel.app/playground.html) with two synthetic exit-137 recordings.
- The upgrade rehearsal now checks v1.0.0 replay, search, a new write, restart and cold restore in addition to the v0.6 migration.

## Install on Linux

Download the executable for your architecture and `SHA256SUMS` from the [v1.0.1 assets](https://github.com/hacrex/CapScope/releases/tag/v1.0.1). In a clean directory with those files, run the following in Bash.

```bash
(
  set -eo pipefail
  case "$(uname -m)" in
    x86_64) arch=amd64 ;;
    aarch64) arch=arm64 ;;
    *) echo "Unsupported architecture" >&2; exit 1 ;;
  esac
  binary="capscope-linux-$arch"
  awk -v f="$binary" '$2 == f' SHA256SUMS | sha256sum --check -
  chmod +x "$binary"
  "./$binary" version
)
```

Expect `capscope v1.0.1`. See the [quick start](https://github.com/hacrex/CapScope/blob/v1.0.1/README.md#quick-start) for credentials and runtime selection. For an upgrade, read the steps below before opening an existing database.

### Docker and Kubernetes

The release includes an offline **Linux AMD64** Docker image and Helm chart **0.2.1**. Download `capscope-linux-amd64.docker.tar.gz` and `capscope-0.2.1.tgz` alongside `SHA256SUMS`. The following commands verify both archives, load the local image and render the chart without deploying it.

```bash
(
  set -eo pipefail
  for file in capscope-linux-amd64.docker.tar.gz capscope-0.2.1.tgz; do
    awk -v f="$file" '$2 == f' SHA256SUMS | sha256sum --check -
  done
  docker load -i capscope-linux-amd64.docker.tar.gz
  docker run --rm --network none --pull=never ghcr.io/hacrex/capscope:v1.0.1 version
  helm template capscope ./capscope-0.2.1.tgz --namespace shop
)
```

The image name above is the tag inside the archive. Load it onto the nodes or set `image.repository` and `image.tag` to an image available in your registry. The [Helm chart](https://github.com/hacrex/CapScope/tree/v1.0.1/deploy/charts/capscope) expects a password Secret named `<fullname>-auth` with key `password`. ARM64 users can use the native executable or build an image from the tag.

## Upgrade and rollback

1. Record the running image digest or binary version, runtime, storage path, owner, Secret references and configuration. Keep a copy of the old executable. Stop all writers. Take a consistent offline backup of the data volume, including SQLite sidecars, session files and any keys. Restrict backup access.
2. Restore the backup to a new test volume with matching permissions. Verify SQLite integrity and record row counts. Never point both versions at the same writable database. Disconnect external notifications and telemetry forwarding for rehearsal.
3. Set a unique `AUTH_PASS` for local authentication. The server rejects `change-me` and `changeme`. For an existing account, change the stored password through account management. Updating the first-start environment does not rotate it. Leave `OTEL_LISTEN` unset or supply a separate `OTEL_INGEST_TOKEN` with 32 to 256 random bearer-token characters.
4. Keep the runtime unchanged during a schema upgrade. For an older Docker-based Helm install, set `runtime=docker` explicitly. Review the socket mount and permissions. The production Compose profile uses UID and GID 65532. Verify that this identity can write the database and its directory. Use a separate database when switching engines or clusters.
5. Start one candidate writer on the test volume. Verify health, unauthenticated rejection, login, an old full-text search, alerts, a deploy marker, historical metrics and an old snapshot. Check a new write and restart once. A pre-recorder snapshot can legitimately have an empty event history.
6. If validation fails, stop the candidate and preserve its volume separately for diagnosis. Restore the complete pre-upgrade backup to a fresh path with the old configuration and ownership. Start only the matching old binary. Recheck integrity, search and login. Never downgrade the migrated file in place. Writes since the backup require separate reconciliation.

Kubernetes polling can miss intermediate restarts and pods deleted between polls. Resource readings and namespace Event reads each require explicit opt-in. Log redaction is best effort. Review exported recordings before sharing.

## Reproduce the release checks

Run these commands from a full repository checkout on a disposable Linux AMD64 host. Use the Go version in `go.mod`, Git history including the v0.6 and v1.0.0 tags, Python 3 with SQLite FTS5, GNU coreutils, Bash, Docker Buildx and Helm. The packaging script reads committed files at HEAD. It refuses an existing output directory.

```bash
bash scripts/build-preview.sh ./bundle --release
bash scripts/check-upgrade.sh ./bundle/capscope-linux-amd64
bash scripts/bench.sh
```

The upgrade test compiles the v0.6 seed tool and server from commit `427230c25197fef3a74613ad9d412c88fb9f73d9`. A temporary empty engine endpoint keeps it off the real Docker socket. The test verifies a cold backup, migration, restart, a new write and a restore with the historical server.

The attached `benchmarks.txt` covers three runs per SQLite workload. The insert benchmarks use 1,000-row batches. OTLP measurements include storage of decoded context. Search requests return the latest 50 matches from 20,000 rows. Recorder requests return 200 events for one replica out of 2,000 total events. The fan-out check counts in-process deliveries to 500 subscribers. Runner load affects timing. These measurements do not predict end-to-end network throughput.

[Full changelog since v1.0.0](https://github.com/hacrex/CapScope/compare/v1.0.0...v1.0.1) · [OTLP setup](https://github.com/hacrex/CapScope/blob/v1.0.1/docs/OTLP.md) · [Report an issue](https://github.com/hacrex/CapScope/issues/new/choose)
