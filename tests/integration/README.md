# Docker integration suite

Run `bash tests/integration/docker.sh` from the repository root on a disposable Linux Docker host. GitHub Actions runs the same command in the Docker workflow. Use a working Docker Engine with cgroup memory enforcement, the Compose plugin, Bash, curl, jq, OpenSSL, Python 3 and GNU core utilities. The test builds an image and pulls public fixture and proxy images. It does not push an image or use repository secrets.

The test boots the production profile on temporary loopback ports and a fresh named volume. It checks password handling and access to the dashboard API before creating workloads. Each workload has networking disabled, a 64 MiB memory limit, a PID limit and a CPU limit. The OOM fixture attempts one 96 MiB allocation. The test fails if the daemon does not confirm the OOM.

| Scenario | Required evidence |
| --- | --- |
| Dedicated OTLP listener | Reject cross-use of session and ingest tokens, accept gzipped signals and query them after recreation |
| Exit 42 | Final redacted stderr, CPU/memory sample, matching snapshot and searchable logs |
| Docker SIGKILL | Exit 137, observed signal and no OOM flag |
| Cgroup OOM | Exit 137, Docker OOM flag and matching OOM snapshot |
| Exit 0 | No crash snapshot |
| Two automatic restarts | Three distinct failures and a restart window count of three |
| Remove app and recreate CapScope | Same snapshot ID and redacted historical log still available |

The test enables `killed` snapshots explicitly. The default policy omits them. An exit trap removes the uniquely labeled fixtures, Compose project, volume and local test image. Never run this suite against a production daemon.
