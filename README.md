# CapScope

[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)
[![Go](https://img.shields.io/badge/go-1.26-00add8.svg)](https://golang.org/)
[![GitHub stars](https://img.shields.io/github/stars/hacrex/CapScope?style=social)](https://github.com/hacrex/CapScope)
[![GitHub last commit](https://img.shields.io/github/last-commit/hacrex/CapScope)](https://github.com/hacrex/CapScope/commits/main)

**Find out what happened before a container disappeared.**

Two containers exited with code 137. Docker recorded an out-of-memory kill for one and a signal for the other. CapScope keeps the events, last log lines and resource samples in SQLite so you can see what happened after both containers are gone.

Open **Crashes** and choose an incident. The **Incident Time Machine** puts lifecycle events, logs, CPU, memory and the latest deploy marker in time order. The crash assessment shows which facts support its conclusion and what to check next. Exit 137 alone leaves the cause unknown.

[Crash playground](https://cap-scope.vercel.app/playground.html) · [Connect an MCP client](docs/MCP.md) · [Try the two-incident demo](docs/PRODUCT-HUNT-DEMO.md) · [Deploy on Docker](#quick-start) · [Explore the recorder API](docs/RECORDER.md) · [Download v1.0.0](https://github.com/hacrex/CapScope/releases/tag/v1.0.0) · [Upgrade safely](docs/RELEASE.md)

One Go binary with an embedded dashboard. No external database is required.

---

## What CapScope does

| Area | What you get |
|------|--------------|
| **Live logs** | Per-app sidebar, virtual-scrolled live tail over SSE, pause/follow, load older, split view for up to 4 replicas side by side, click any JSON line to pretty-print it, and a live CPU/memory header chip for the selected container |
| **Search history** | FTS5 full-text search over persisted logs, regex mode, or raw SQL (`SELECT` over `logs`, `metrics`, `containers`, `snapshots`, `access` via `/api/sql`); filter by level, stream, and replica |
| **History after redeploy** | Logs and CPU/memory samples persist in SQLite with age and size retention; search an app's logs long after its container is gone |
| **[Container Black Box Recorder](docs/RECORDER.md)** | Record Docker and Podman lifecycle events or derive execution history from Kubernetes pod status. Export a bounded incident window as JSON |
| **Crash snapshots** | Exit code, OOM evidence, restart count, uptime, log tail, captured metrics and suggested checks. Export Markdown or standalone HTML |
| **Incident Time Machine** | Step through the evidence around a crash, filter by source and return to the moment of failure |
| **Restart-loop detection** | Counts deaths per container in a sliding window; flags loops with a `↻` badge in the UI |
| **[OTLP/HTTP](docs/OTLP.md)** | Optional JSON and protobuf ingestion for logs, spans and named metric points, including gzip and a dedicated write token |
| **Access-log dashboard** | GoAccess-style panels from your reverse proxy's access logs: status codes, top paths, client IPs (anonymized by default), referrers, hits/errors timeline, CSV export |
| **Deploy markers** | Record deploys from CI or the UI; markers appear on CPU/memory charts, inline in the log timeline, and on crash details ("Last deploy: v1.4") |
| **Alerts** | Dead-man (silence), restart loop, metric threshold (with duration), log-pattern rules, and live container-event rules (die/OOM/health/update-available); webhook, Telegram, Slack, Discord, and ntfy channels; `${ENV}` placeholders in channel endpoints |
| **Secret redaction** | Masks JWTs, bearer tokens, `password=`/`token=` values, URL credentials, AWS keys, and PEM keys before storage |
| **Auth and RBAC** | Local password auth, OIDC, or reverse-proxy auth; persistent `admin`/`viewer` users; per-app permissions for viewers; session revocation after role/scope changes |

---

## Who it's for

- **Self-hosters** running Docker on a home server or VPS who want observability without operating Grafana + Loki + Prometheus.
- **Homelab brewers** with a dozen apps on one box who need to answer "why did my container restart at 3 AM?"
- **DevOps engineers** managing CapRover, Coolify, Dokploy, Dokku, Portainer, or raw Docker who want crash forensics and log history out of the box.
- **Anyone** who has lost logs after a `docker compose up` or CapRover redeploy replaced a container and took its stdout with it.

---

## Why "CapScope"?

**Cap**tain + **Scope** — a captain who checks his containers.

A ship's captain walks the deck and knows what is aboard: what is running, what is sick, and what went over the side. CapScope does the same job for a Docker host — it follows every container on the node, keeps what they print, and holds on to the evidence after a container is replaced.

That is the whole idea behind the name, and the marketing site lives at **[capscope.live](https://capscope.live)**.

---

## Quick start

### Kubernetes

Set `CONTAINER_RUNTIME=kubernetes` and select one `K8S_NAMESPACE`. CapScope reads current and previous container logs, init failures, restart counts and termination evidence using a service account. CPU and memory readings are optional. See the [Kubernetes guide](docs/KUBERNETES.md) for permissions, setup and polling limits.

### Rootless Podman on Linux

Start the user socket and point the native binary at its absolute path. [Podman setup and limitations](docs/PODMAN.md) covers the integration test and socket permissions.

### Local Docker

These quick starts bind the dashboard to loopback. They give CapScope access to the Docker daemon, including write operations even with a `:ro` socket mount. For a server, use the [restricted socket proxy and non-root production profile](deploy/PRODUCTION.md).

Load the verified [AMD64 image archive](docs/RELEASE.md) or run `docker build -t ghcr.io/hacrex/capscope:v1.0.0 .` from a checkout of the `v1.0.0` tag. Choose a unique password and save it in a password manager. For a new volume, run the following in Bash.

```bash
read -rsp 'CapScope admin password: ' AUTH_PASS
echo
export AUTH_PASS
docker run -d --pull=never --name capscope \
  -p 127.0.0.1:8080:8080 \
  -e AUTH_USER=admin -e AUTH_PASS \
  -v capscope-data:/data \
  -v /var/run/docker.sock:/var/run/docker.sock:ro \
  --restart unless-stopped \
  ghcr.io/hacrex/capscope:v1.0.0
unset AUTH_PASS
```

Open [localhost](http://127.0.0.1:8080) and sign in as `admin`. The environment seeds the first admin only. Existing users keep the password stored in their database. Rotate old example credentials in the account before exposing the service.

### Local Docker Compose

From a checkout of the repository, run the following in Bash. Both quick-start Compose files require `CAPSCOPE_AUTH_PASS` and pass it to CapScope as `AUTH_PASS`.

```bash
read -rsp 'CapScope admin password: ' CAPSCOPE_AUTH_PASS
echo
export CAPSCOPE_AUTH_PASS
docker compose config --quiet
docker compose up -d --build
```

### Build from source

```bash
git clone https://github.com/hacrex/CapScope.git
cd CapScope
make demo
```

Open [the shop incident](http://127.0.0.1:8080/?tab=crashes#crash=1). The demo uses a temporary database and a disconnected Docker socket. It binds to loopback without a password. Press Ctrl+C to stop it.

For local development, `make test` runs the embedded UI checks, Go vet and race tests. `make run` connects to your local Docker daemon with dashboard authentication disabled on loopback. Use the [Docker integration suite](tests/integration/README.md) on a disposable host to exercise real crashes.

---

## Configuration (all via environment variables)

| Variable | Default | Meaning |
|----------|---------|---------|
| `LISTEN` | `:8080` | HTTP listen address |
| `DB_PATH` | `/data/capscope.db` | SQLite file — must be on a persistent volume |
| `CONTAINER_RUNTIME` | `docker` | Select `docker`, `podman` or `kubernetes` |
| `K8S_NAMESPACE` | unset | Required namespace in Kubernetes mode |
| `K8S_LABEL_SELECTOR` | unset | Optional pod selector within the namespace |
| `K8S_POLL_INTERVAL` | `10s` | Delay between completed Kubernetes polls, 2 seconds to 5 minutes |
| `K8S_BACKOFF_EVENTS` | `false` | Match restart warnings for failed containers. Requires list access to Events in the selected namespace |
| `K8S_METRICS` | `false` | Enable optional pod CPU and memory sampling via the Metrics API |
| `PODMAN_SOCKET` | unset | Absolute path to the local Podman API socket |
| `DOCKER_HOST` | `unix:///var/run/docker.sock` | `unix://` socket or `tcp://host:port` (socket proxy) |
| `AUTH_USER` / `AUTH_PASS` | `admin` / none | Local session login. The first admin requires a unique password |
| `ALLOW_NO_AUTH` | `false` | Local testing only. Requires an explicit loopback `LISTEN` such as `127.0.0.1:8080` when the password is empty |
| `AUTH_PROVIDER` | `local` | `local` = shared password above; `proxy` = trust `PROXY_USER_HEADER` set by your reverse proxy (Authelia/Authentik/Cloudflare Access). Never expose CapScope's port directly in this mode |
| `PROXY_USER_HEADER` | `Remote-User` | Which header carries the identity in `proxy` mode (`X-WebAuth-User` works too) |
| `LOG_RETENTION` | `7d` | Delete logs older than this (`d`, `h`, `m`) |
| `METRICS_RETENTION` | `7d` | Same for CPU/memory samples |
| `SNAPSHOT_RETENTION` | `30d` | Same for crash snapshots |
| `MAX_DB_MB` | `1024` | Hard cap on database size; oldest data dropped first |
| `STATS_INTERVAL` | `10s` | Metric sample interval per container (min 1s) |
| `INITIAL_TAIL` | `200` | Lines backfilled the first time a container is seen |
| `MAX_LINE_BYTES` | `16384` | Lines longer than this are truncated |
| `REDACT` | `true` | Mask secrets before storage |
| `ACCESS_LOG` | `auto` | Access-log parsing: `auto`, `all`, `off` |
| `ANON_IPS` | `true` | Anonymize client IPs in stored access logs |
| `GEOIP_DB` | none | Path to a GeoLite2-Country MMDB file; labels parsed access-log rows with a two-letter country code (empty disables GeoIP) |
| `RECORDER_ENABLED` | `true` | Record lifecycle evidence from the selected runtime. Disabling recording preserves stored history until retention expires |
| `SNAPSHOT_KINDS` | `crash,oom,unhealthy` | Which stops create snapshots (`unhealthy` = health-check-failure snapshots, PRD X8) |
| `SNAPSHOT_LOG_LINES` | `200` | Log lines per crash snapshot |
| `SNAPSHOT_LOG_RING_MB` | `2` | Per-container in-memory log ring byte budget (MiB) — tune down on memory-constrained hosts |
| `SSE_SUB_BUFFER_ROWS` | `1024` | Per-SSE-subscriber unread row buffer — tune down to reduce memory per live-tail connection |
| `SSE_WRITER_BUFFER_ROWS` | `2048` | Writer channel buffer rows — tune down to reduce memory under ingestion backpressure |
| `RESTART_LOOP_COUNT` | `3` | Deaths in window to flag a restart loop |
| `RESTART_LOOP_WINDOW` | `5m` | Window for restart-loop detection |
| `INCLUDE` / `EXCLUDE` | none | Regexes matched against container and app names |
| `APP_RETENTION` | none | Per-app retention: `web=3d,api=1d` |
| `APP_MAX_MB` | none | Per-app size budget: `web=500,api=200` |
| `ALERTS_FILE` | `/data/alerts.json` | JSON alert-rules file, hot-reloaded |
| `ALERTS_INTERVAL` | `1m` | Alert evaluation interval (event rules fire immediately instead) |
| `ALERT_WEBHOOK_URL` | none | Generic JSON webhook |
| `ALERT_TELEGRAM_TOKEN` / `ALERT_TELEGRAM_CHAT_ID` | none | Telegram Bot API |
| `ALERT_SLACK_URL` | none | Slack incoming webhook |
| `ALERT_DISCORD_URL` | none | Discord webhook |
| `ALERT_NTFY_URL` | none | ntfy topic URL, e.g. `https://ntfy.sh/capscope` |
| `ALERT_NTFY_TOKEN` | none | Optional ntfy access token (Bearer) |
| `UPDATE_CHECK` | `true` | Daily registry check for newer images; feeds `update_available` alert events |
| `UPDATE_CHECK_INTERVAL` | `24h` | Update-check cadence (min 1h) |
| `AGENT_HOST_ID` | hostname | Stable host identity; tags collected rows with `host_id` for multi-host filtering |
| `AGENT_HUB_LISTEN` | none | Host:port to listen for agent connections (multi-node hub mode) |
| `AGENT_HUB_PINNED_FINGERPRINTS` | none | Comma-separated SHA-256 fingerprints of allowed agent client certs |
| `AGENT_HUB_CERT` / `AGENT_HUB_KEY` | none | Hub server certificate/key PEM for mTLS |
| `AGENT_HUB_CA_CERT` | none | CA certificate PEM used to verify agent client certs |
| `AUTH_PROVIDER` | `local` | `local` = shared password; `proxy` = reverse-proxy header; `oidc` = OpenID Connect |
| `OIDC_ISSUER` | none | OIDC issuer URL (required for `oidc` provider) |
| `OIDC_CLIENT_ID` | none | OAuth 2.0 client ID (required for `oidc` provider) |
| `OIDC_CLIENT_SECRET` | none | OAuth 2.0 client secret (required for `oidc` provider) |
| `OTEL_LISTEN` | none | Optional [OTLP HTTP listener](docs/OTLP.md), for example `127.0.0.1:4318` |
| `OTEL_INGEST_TOKEN` | none | Dedicated write token required when `OTEL_LISTEN` is set. Generate with `openssl rand -hex 32`. |
| `OTEL_PATH` | `/v1` | URL path prefix for OTLP endpoints (`/v1/logs`, `/v1/metrics`, `/v1/traces`) |
| `PIPELINES_FILE` | none | Path to a `pipelines.yaml` file of ingest-time log→metric rollup rules, hot-reloaded (Phase 2) |
| `ARCHIVE_BUCKET` | none | S3/MinIO/local-disk destination for Parquet archive files (Phase 4) |
| `ARCHIVE_PREFIX` | `capscope/` | Key prefix inside the archive bucket |
| `RETENTION_HOT_DAYS` | `30` | Days of data kept hot in SQLite before rolling to the archive tier |
| `LOG_LEVEL` | `info` | `debug`, `info`, `warn`, `error` |

---

## Behind an auth proxy (Authelia, Authentik, Cloudflare Access)

If you already run a forward-auth proxy, let it own authentication:

```yaml
services:
  capscope:
    image: ghcr.io/hacrex/capscope:v1.0.0
    environment:
      AUTH_PROVIDER: proxy            # no AUTH_PASS needed
      PROXY_USER_HEADER: Remote-User  # the header your proxy sets after auth
    volumes:
      - capscope-data:/data
      - /var/run/docker.sock:/var/run/docker.sock
    restart: unless-stopped
```

CapScope then trusts `Remote-User` as the caller identity and serves the UI
without a password prompt. Two rules:

- **Never expose CapScope's port directly in this mode.** The header is trusted
  from anyone who connects directly, so publish only the proxy and keep
  CapScope on an internal network (`expose`, not `ports`).
- Fields like `X-WebAuth-User` work too — set `PROXY_USER_HEADER` to match
  whatever your proxy sends. Live log streaming (SSE) works through the proxy
  as usual.

---

## Users and per-app RBAC

Local and OIDC deployments support two persistent roles:

- **Admin** — full access to every application, user management, application
  assignments, alert rules, webhook tests, and deploy-marker writes.
- **Viewer** — read-only access to explicitly assigned applications. A viewer
  with no assignments sees no application data.

Log history, live SSE streams, exports, dashboards, metrics, access analytics,
crash snapshots, incident exports, deploy markers, and alert history all enforce
the viewer's application scope. Scope changes revoke the affected user's
active sessions, so a newly removed application takes effect immediately.

To manage scopes, sign in as an admin, open **Admin**, and use **Edit apps**
on a viewer row. Applications are assigned by name, for example `shop, blog`.
The same operation is available to automation through:

```bash
GET /api/users/{id}/apps
PUT /api/users/{id}/apps   # {"apps":["shop","blog"]}
```

The `PUT` endpoint is Admin-only. Admin users always have access to all apps;
their scope cannot be reduced through this endpoint.

`AUTH_PROVIDER=proxy` is intentionally different: proxy identities are not
stored as CapScope users, so they remain globally read-only. Use local or OIDC
authentication when per-user application scoping is required.

---

## Platform guides

CapScope works on any Docker host. Pick your platform:

- **Docker Compose / generic Docker** — `deploy/docker-compose.yml`
- **CapRover** — `docs/CAPROVER.md` (native app deployment with persistent `/data` and socket mount)
- **Coolify** — `deploy/COOLIFY.md`
- **Dokploy** — `deploy/DOKPLOY.md`
- **Dokku** — `deploy/DOKKU.md`
- **Portainer** — `deploy/OTHERS.md`

---

## Alert rules example

Alerts are driven by a JSON file (`ALERTS_FILE`), hot-reloaded without restart.

```json
{
  "rules": [
    { "name": "api-silent", "kind": "deadman", "apps": ["api"], "for": "5m" },
    { "name": "api-looping", "kind": "restart_loop", "apps": ["api"], "count": 3, "window": "10m" },
    { "name": "api-mem", "kind": "metric", "apps": ["api"], "metric": "mem_pct", "op": "gt", "value": 85, "for": "5m" },
    { "name": "api-5xx", "kind": "log_pattern", "apps": ["api"], "pattern": "status=5\\d\\d", "hits": 5, "window": "5m" },
    { "name": "api-error-spike", "kind": "log_pattern", "apps": ["api"], "pattern": "(?i)(error|fatal|panic)", "hits": 10, "window": "5m" },
    { "name": "api-crash", "kind": "event", "apps": ["api"], "event": "die" },
    { "name": "any-oom", "kind": "event", "event": "oom" },
    { "name": "api-sick", "kind": "event", "event": "health_status", "status": "unhealthy" }
]
}
```

Rule kinds: `deadman`, `restart_loop`, `metric` (cpu / mem / mem_pct),
`log_pattern`, `event` (Docker lifecycle: `die` / `oom` / `health_status` /
`update_available`).

Extras on the rules:

- `event: die` skips graceful/OOM stops by default (`exclude: [0,130,143,137]`;
  override with your own list, or `"exclude": []` to keep everything).
- `event: health_status` fires when the status equals `status` (default
  `unhealthy`).
- `event` rules fire the moment the collector sees the Docker event.
- Adding `window` to a `metric` rule switches to smoothing: the mean of all
  samples in the window is compared, so one spiky or spotty sample cannot
  flip the alert (default `window` absent = every sample must hold).
- `cooldown` is a Dozzle-compatible alias for `repeat` (silence between
  notifications of the same rule+app).
- Channel URLs/tokens accept `${ENV}` placeholders, expanded at send time;
  names starting with `AWS_`, `DOCKER_`, `KUBERNETES_` or `DOZZLE_` are
  refused so a committed rules file cannot leak host secrets.

Channels: webhook, Telegram, Slack, Discord, ntfy. `ALERT_WEBHOOK_URL` receives
an HTTP POST with a JSON alert payload whenever a rule fires. Configure it
alongside `ALERTS_FILE`, then use the Admin-only **Send test alert** button to
verify delivery before an incident. Channel URLs and tokens support
`${ENV_VAR}` expansion at send time; keep the webhook secret in the deployment
environment rather than committing it to `alerts.json`.

Alert rule saves, validation, rule testing, and webhook test sends are
Admin-only. Viewers may see alert history only for applications assigned to
their account.

---

## Architecture at a glance

```
Docker Engine  →  CapScope (one Go binary)  →  SQLite (one file)
                    │
                    ├─ collector: follows logs + stats per container
                    ├─ hub: SSE fan-out to the browser
                    ├─ store: WAL mode, batched inserts, retention
                    └─ api: REST + SSE + embedded single-page UI
```

- **Single writer**, read-only pool — UI queries never block ingestion.
- **WAL mode**, `synchronous=NORMAL`, batched inserts (~156k rows/sec store-level upper bound).
- **Ring buffers** keep the final log lines and metric samples for crash snapshots even if the DB batch hasn't flushed.
- **Static scratch image** — no shell, no OS layer, just a static musl binary.

---

## SSE load testing

The repository includes `cmd/sse-bench`, a connection soak tool for testing a
running CapScope instance. It opens clients in batches, keeps them connected,
counts received SSE events and read errors, and can sample the target process's
RSS:

```bash
go run ./cmd/sse-bench \
  -url 'http://127.0.0.1:8080/api/logs/stream?app=my-app' \
  -connections 500 \
  -step 50 \
  -duration 60s \
  -pid "$(pidof capscope)"
```

Use a session cookie or bearer token when the endpoint is protected. A zero
event count is normal when no new Docker log lines are generated during the
soak. Read errors reported only after the final result are expected when the
benchmark closes its clients; errors during the soak indicate a connection
stability problem.

---

## Limits to know

- **Multi-node requires agent mode.** A hub can ingest tagged logs and metrics
  from agents; without `AGENT_HUB` you see the Docker node where CapScope runs.
- **Crash catch-up** works only if the container still exists when CapScope starts (it replays Docker events from the last cursor, up to 24h back).
- **Log driver:** `json-file`, `local`, and `journald` are supported via the Docker logs API.
- **Redaction and level detection are heuristics** — don't rely on redaction as your only secret protection.
- **Docker socket access is root equivalent.** Use auth, HTTPS, and preferably a read-only socket proxy in production.

---

## Contributing

CapScope embeds HTML, CSS and JavaScript in the Go binary. The dashboard needs no frontend build step.

```bash
# run tests
go test ./...

# vet
go vet ./...

# build
make build
```

Issues and pull requests are welcome. See `docs/` for the PRD, architecture notes, and API reference.

---

## Roadmap

- **v0.2** — Alerts (done), deploy markers (done), FTS5 search (done), crash catch-up (done)
- **v0.6 / v0.7** — access-log dashboard, crash history, deploy markers, dashboard + alert rule builder, Prometheus `/metrics` (all done)
- **v0.8** — live-tail hardening: gapless SSE resume (`Last-Event-ID`), stack-trace grouping, sidebar filter, cookie sessions for `EventSource` (done)
- **v0.9** — `AUTH_PROVIDER=proxy` forward-proxy header auth for Authelia / Authentik / Cloudflare Access (done)
- **v0.10** — OTel severityNumber/`severityText` + Pino numeric level parsing, raw `.txt` log export, Local/UTC time display, CI pipeline + UI syntax gate (done)
- **v0.11** — Alerts to Dozzle parity: container-event rules (die/OOM/health/update-available), metric smoothing + `cooldown`, ntfy channel, `${ENV}` channel placeholders, daily update-available registry checks (done)
- **v0.12** — Persistent login sessions across restarts, expiring share links/permalinks (`POST /api/share`, `/s/<token>`), any-range JSON export (`fmt=json`), self-contained HTML incident export (done)
- **v0.13** — Multi-host visibility: host selector chip, per-host views (containers/crashes/metrics/dashboard filtered by `host_id`), `?host=` permalinks, `GET /api/hosts` (done)
- **v0.14** — Multi-user auth: OIDC SSO (`AUTH_PROVIDER=oidc`) and multi-user/per-app RBAC are **planned, not yet landed**; `AUTH_PROVIDER=proxy` forward-proxy header auth (v0.9) and per-app viewer scopes are implemented. OIDC SSO, users table, user management API, and audit trail on `access` rows are pending (PRD Z4/Z5, GAP-ANALYSIS §2).
- **v0.15** — MCP server over SQLite: `cmd/capscope mcp` runs an MCP server over stdio with tools `query_logs`, `list_snapshots`, `get_snapshot`, `run_sql`. Session-token authenticated (done).
- **v0.16** — Agent hub ingestion, Admin application assignments, scoped live SSE/history/export APIs, webhook alert hardening, and `cmd/sse-bench` (done). Per-app viewer RBAC is partially implemented; full multi-user + audit is pending.
- **Next** — logs→metrics pipelines, extended trace visualization, Parquet archive tier, incident management, PromQL, fine-grained RBAC, audit log, SAML/LDAP, host-level metrics, GeoIP country labels, health-check-failure snapshots, OIDC. Host-level metrics and GeoIP are **not yet landed**. See `IMPLEMENTATION_PLAN.md` (Phases 0–7) and `GAP-ANALYSIS.md` for the outstanding list.

---

## License

[MIT](LICENSE).

---

**Star this repo** if you run containers at home and ever wished you could see what a container printed before it was replaced.
