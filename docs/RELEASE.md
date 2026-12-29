# CapScope v1.0 preview

This is a pre-release build for evaluation. The release checks package a specific Git commit without creating a Git tag, publishing a registry image or deploying to your cluster. Check the source commit in `BUILD-INFO` against the PR you reviewed. Use the artifact from a successful run of **Release checks**. The artifact expires after 14 days.

## What changed

- The Container Black Box Recorder saves lifecycle events to SQLite. The Incident Time Machine combines those events with the snapshot, log tail, metrics and preceding deploy. Exit 137 alone leaves the cause unknown.
- The OTLP/HTTP receiver accepts logs, traces and metrics on a separate listener. It requires a dedicated bearer token.
- The standalone server defaults to Docker. Rootless Podman uses an explicit local socket. Kubernetes reads a single namespace through its HTTPS API. The Helm chart defaults to Kubernetes.
- The SQLite upgrade repairs historical databases missing the alert delivery column. Unsupported schema versions fail at startup.

## Inspect a preview

Extract the GitHub Actions ZIP into an empty directory. From that directory on Linux, verify all files before running a binary. The checksums detect file corruption. Verify the origin of the workflow run separately.

```bash
sha256sum --check SHA256SUMS
cat BUILD-INFO VERSION
case "$(uname -m)" in
  x86_64) arch=amd64 ;;
  aarch64) arch=arm64 ;;
  *) echo "Unsupported architecture" >&2; exit 1 ;;
esac
chmod +x "capscope-linux-$arch"
"./capscope-linux-$arch" version
```

The native binaries target Linux AMD64 and ARM64. Only the Docker archive targets AMD64. To inspect the image on an isolated AMD64 Docker engine, run the following from the extracted directory.

```bash
docker load -i capscope-linux-amd64.docker.tar.gz
image="ghcr.io/hacrex/capscope:$(cat VERSION)"
docker run --rm --network none --pull=never "$image" version
helm template capscope ./capscope-*.tgz --namespace shop
```

The local image tag matches the packaged chart. For a test cluster, load the image into the nodes or override `image.repository` and `image.tag` with a reviewed build available there. The chart expects a password Secret named `<fullname>-auth` with key `password`. For a new deployment use a separate empty volume and a dedicated namespace.

## Upgrade and rollback

1. Record the running image digest or binary version, runtime, storage path, owner, Secret references and configuration. Keep a copy of the old executable. Stop all writers. Take a consistent offline backup of the data volume, including SQLite sidecars, session files and any keys. Restrict backup access.
2. Restore the backup to a new test volume with matching permissions. Verify SQLite integrity and record row counts. Never point both versions at the same writable database. Disconnect external notifications and telemetry forwarding for rehearsal.
3. Set a unique `AUTH_PASS` for local authentication. The server rejects `change-me` and `changeme`. For an existing account, change the stored password through account management. Updating the first-start environment does not rotate it. Leave `OTEL_LISTEN` unset or supply a separate `OTEL_INGEST_TOKEN` with 32 to 256 random bearer-token characters.
4. Keep the runtime unchanged during a schema upgrade. For an older Docker-based Helm install, set `runtime=docker` explicitly. Review the socket mount and permissions. The production Compose profile uses UID and GID 65532. Verify that this identity can write the database and its directory. Use a separate database when switching engines or clusters.
5. Start one candidate writer on the test volume. Verify health, unauthenticated rejection, login, an old full-text search, alerts, a deploy marker, historical metrics and an old snapshot. Check a new write and restart once. A pre-recorder snapshot can legitimately have an empty event history.
6. If validation fails, stop the candidate and preserve its volume separately for diagnosis. Restore the complete pre-upgrade backup to a fresh path with the old configuration and ownership. Start only the matching old binary. Recheck integrity, search and login. Never downgrade the migrated file in place. Writes since the backup require separate reconciliation.

Kubernetes polling can miss intermediate restarts and pods deleted between polls. Resource readings and namespace Event reads each require explicit opt-in. Log redaction is best effort. Review exported recordings before sharing.

## Reproduce the release checks

Run these commands from a full repository checkout on a disposable Linux AMD64 host. Use the Go version in `go.mod`, Git history including the v0.6 tag, Python 3 with SQLite FTS5, GNU coreutils, Bash, Docker Buildx and Helm. The packaging script reads committed files at HEAD. It refuses an existing output directory.

```bash
bash scripts/build-preview.sh ./preview
bash scripts/check-upgrade.sh ./preview/capscope-linux-amd64
bash scripts/bench.sh
```

The upgrade test compiles the v0.6 seed tool and server from commit `427230c25197fef3a74613ad9d412c88fb9f73d9`. A temporary empty engine endpoint keeps it off the real Docker socket. The test verifies a cold backup, migration, restart, a new write and a restore with the historical server.

The benchmark output in the CI archive covers three runs per SQLite workload. The insert benchmarks use 1,000-row batches. OTLP measurements include storage of decoded context. Search requests return the latest 50 matches from 20,000 rows. Recorder requests return 200 events for one replica out of 2,000 total events. The fan-out check counts in-process deliveries to 500 subscribers. Runner load affects timing. These measurements do not predict end-to-end network throughput.

## Before a stable release

Review the cumulative PR and choose one integration path. Merging the cumulative branch includes the earlier stacked commits. Avoid applying those commits twice. Re-run all checks on the final main commit, verify the backup procedure on a representative copy, review compatibility and obtain release approval before tagging or publishing. A preview is tied to its source commit and should never be relabeled as the stable release.
