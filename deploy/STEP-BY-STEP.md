# CapScope — Step-by-Step Deployment Guide (all platforms)

One guide for every supported platform: **CapRover, Coolify, Dokploy, Dokku, Podman and Kubernetes**
(plus plain Docker / Portainer). Detailed per-platform docs live next to this file
([CAPROVER](../docs/CAPROVER.md) · [COOLIFY](COOLIFY.md) · [DOKPLOY](DOKPLOY.md) ·
[DOKKU](DOKKU.md) · [OTHERS](OTHERS.md)); this is the ordered checklist version.

## What every platform needs (read once)

| Requirement | Why |
|---|---|
| `AUTH_PASS` set to a long random password | The server **refuses to start** without it |
| Persistent volume at `/data` | SQLite DB (`capscope.db`), alert state, snapshots live there |
| Runtime access | Docker socket proxy, local Podman socket or a namespace-scoped Kubernetes service account |
| Exactly **one** replica | Two instances writing the same SQLite file corrupts data |
| HTTPS enforced | Basic-auth credentials travel in clear text on plain HTTP |
| Container port `8080` | `LISTEN=:8080` is baked into the image; health path `/healthz` (auth-free) |

Generate a password first (used everywhere below):

```bash
openssl rand -base64 24
```

The image builds from the repo's multi-stage `Dockerfile` (Go 1.24 → static scratch binary),
so any platform that can build/pull a Docker image works. First build downloads Go modules —
the host needs outbound internet during the build.

---

## 1. CapRover

**Prereq:** CapRover ≥ 1.10, CLI optional.

1. Dashboard → **Apps → Create New App**, name `capscope`.
2. **App Configs** tab:
   - *Environment variables*: `AUTH_USER=admin`, `AUTH_PASS=<generated>`, optionally
     `MAX_DB_MB=2048`, `EXCLUDE=^captain-`.
   - *Container HTTP Port*: `8080`.
   - *Persistent Directories* (add both):
     | Path in container | Host/volume |
     |---|---|
     | `/data` | named volume `capscope-data` |
     | `/var/run/docker.sock` | host path `/var/run/docker.sock` |
   - *Instance count*: `1`.
   - Enable **HTTPS** + **Force HTTPS**.
3. Deploy either way:
   ```bash
   npm i -g caprover && caprover deploy   # reads captain-definition -> Dockerfile
   ```
   or zip the repo (without `.git`) and upload in the **Deployment** tab.
4. Verify: open `https://capscope.<root-domain>`, log in, header chip shows >0 containers.
   Trigger a throwaway crashing container and check the **Crashes** tab.

**Harden (recommended):** create an app `docker-proxy` from `tecnativa/docker-socket-proxy`
(env `CONTAINERS=1 EVENTS=1 PING=1 POST=0`, no public port), remove CapScope's socket mount,
set `DOCKER_HOST=tcp://srv-captain--docker-proxy:2375`. WebSocket support not needed (SSE).

## 2. Coolify

1. Project → **New Resource → Dockerfile**, point at this repo, build context `.`.
2. Set the container port to `8080`; assign a **Domain**; enable HTTPS.
3. Environment: `AUTH_USER`, `AUTH_PASS`, optionally `MAX_DB_MB`, `EXCLUDE=^coolify-`.
4. **Persistent Storage**: add volume → `/data` (label `capscope-data`). Without it history
   is wiped on each redeploy.
5. Docker access, pick one:
   - *Socket proxy (recommended)*: deploy `tecnativa/docker-socket-proxy` as a second
     resource/compose service (`CONTAINERS=1 EVENTS=1 PING=1 POST=0`), then set
     `DOCKER_HOST=tcp://<proxy-service>:2375` on CapScope.
   - *Socket mount*: bind `/var/run/docker.sock` in the resource's run-time volumes
     (root-equivalent — single-user hosts only).
6. Health check path: `/healthz`. Keep replicas at 1. SSE streams fine behind Traefik/Caddy;
   if live tail stalls behind Nginx, disable buffering for `/api/logs/stream`
   (CapScope already sends `X-Accel-Buffering: no`).

## 3. Dokploy

1. Project → **Create Service → Docker Compose**, repo URL as above, compose path
   `deploy/docker-compose.yml` (it builds from repo root and wires the socket + volume).
   *Or* use a **Dockerfile** service and add the mounts manually in Advanced → Volumes:
   `capscope-data:/data` and `/var/run/docker.sock:/var/run/docker.sock`.
2. Set `CAPSCOPE_AUTH_PASS` for Compose or `AUTH_PASS` for a Dockerfile service,
   optionally `EXCLUDE=^dkp-`, `MAX_DB_MB`.
3. Add a **Domain** bound to container port `8080`; enable Let's Encrypt/HTTPS.
4. Health check path: `/healthz` (image also carries a Docker HEALTHCHECK).
5. Caveats: Dokploy runs on Swarm — CapScope only sees containers on the node its task lands
   on; pin placement to your workload node. Never scale beyond 1 replica. For the safer
   socket-proxy variant, see the [production profile](PRODUCTION.md).

## 4. Dokku

Run these on the Dokku host (or via ssh):

```bash
dokku apps:create capscope
dokku storage:ensure-directory capscope --chown-on-add
dokku storage:mount capscope /var/lib/dokku/data/storage/capscope:/data
dokku storage:mount capscope /var/run/docker.sock:/var/run/docker.sock   # or skip, see proxy
dokku config:set capscope AUTH_USER=admin AUTH_PASS='<generated>'
dokku config:set capscope MAX_DB_MB=2048 EXCLUDE='^nginx|traefik'        # optional
git remote add dokku dokku@<dokku-host>:capscope
git push dokku main                       # CHECKS file gates routing on /healthz
dokku domains:set capscope capscope.example.com
dokku letsencrypt:set --global email you@example.com
dokku letsencrypt capscope
```

Notes: Dokku auto-maps the first exposed port (8080); no `ports:set` needed unless you skip
the web proxy (`dokku ports:set capscope http:80:8080`). Keep `web=1` — do **not**
`ps:scale web=2`. Socket-proxy alternative: run tecnativa proxy on the app network, drop the
socket mount, `dokku config:set capscope DOCKER_HOST=tcp://<proxy-name>:2375`, redeploy.

## 5. Rootless Podman

1. Build the current checkout with `make build` as the account that owns the workloads.
2. Start the user socket with `systemctl --user start podman.socket`.
3. Set `CONTAINER_RUNTIME=podman` and `PODMAN_SOCKET=$XDG_RUNTIME_DIR/podman/podman.sock`.
4. Use a new database and a loopback listener. See the [complete Podman example](../docs/PODMAN.md).

## 6. Plain Docker / Portainer (bonus)

```bash
read -rsp 'CapScope admin password: ' CAPSCOPE_AUTH_PASS
echo
export CAPSCOPE_AUTH_PASS
cd deploy && docker compose up -d --build
```
Portainer: Stacks → paste `deploy/docker-compose.yml`. Exclude noise with `EXCLUDE=^portainer`.

---

## 7. Kubernetes

1. Select a workload namespace and build a collector-enabled image available to its nodes.
2. Create the admin password Secret and install the [Helm chart](charts/capscope/README.md).
3. Port-forward the service and check **Crashes** for current or previous terminations.
4. If you want CPU and memory samples, enable `kubernetes.metrics` and verify the cluster has a Metrics API provider.

## Post-deploy verification checklist (any platform)

1. Verify that `/healthz` returns HTTP 200 over a trusted connection.
2. Sign in and check the sidebar after the first collection cycle.
3. Open a container → **Live tail** streams (SSE; if silent, check proxy buffering).
4. Search a known log string (FTS5) → results with timestamps.
5. Crash a throwaway container → **Crashes** tab shows a snapshot; export markdown includes
   the “Last deploy” line (V9 fix).
6. Alerts tab → **Send test alert** exercises every configured webhook channel.
7. Restart the CapScope container → logs/metrics/snapshots survive (proves `/data` persisted).

## Troubleshooting quick table

| Symptom | Cause / fix |
|---|---|
| Container exits instantly with “AUTH_PASS …” | Password not set — set it in the platform env UI |
| Sidebar empty | Verify the selected socket or namespace, pod access, label selector and `EXCLUDE` |
| Live tail stalls | Reverse proxy buffering SSE — honor `X-Accel-Buffering: no` or disable buffering on `/api/logs/stream` |
| Data gone after redeploy | `/data` not on a persistent volume |
| Corrupt DB / locked errors | More than one replica running against the same volume — scale to 1 |
| Only some containers visible (Swarm/Podman rootless) | Check the node placement or run the observer as the user that owns the workloads |

Use a single writer for the SQLite database. Multi-replica HA is unsupported.
