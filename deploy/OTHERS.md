# CapScope without a PaaS: Portainer, plain Docker, and others

CapScope is one Go binary + a Dockerfile + a compose file. Any platform that can run a Docker image can run it; nothing platform-specific is required.

## Portainer

1. **Stacks** → **Add stack**, paste the contents of [docker-compose.yml](docker-compose.yml).
2. Set the Compose variable `CAPSCOPE_AUTH_PASS` to a unique password. A pasted stack also needs a published `image` in place of the local `build` context.
3. Deploy. Portainer's own container shows up in the sidebar; exclude it with `EXCLUDE=^portainer` if it is noisy.

## Plain Docker Compose

```bash
cd deploy
read -rsp 'CapScope admin password: ' CAPSCOPE_AUTH_PASS
echo
export CAPSCOPE_AUTH_PASS
docker compose up -d --build
# then open http://127.0.0.1:8080
```

For a server, use the [production profile](PRODUCTION.md) with a restricted Docker API proxy.

## Plain `docker run`

```bash
read -rsp 'CapScope admin password: ' AUTH_PASS
echo
export AUTH_PASS
docker run -d --name capscope -p 127.0.0.1:8080:8080 \
  -e AUTH_PASS \
  -v capscope-data:/data \
  -v /var/run/docker.sock:/var/run/docker.sock \
  --restart unless-stopped \
  ghcr.io/hacrex/capscope:latest
```

## Swarm / `docker stack deploy`

```bash
docker stack deploy -c deploy/docker-compose.yml capscope
```

Swarm caveat: CapScope only sees containers on the node its task is scheduled on (it reads the host socket). Pin it to the node with the most containers via placement constraints if you run several nodes.

## Generic requirements (checklist for "my NAS, my homelab panel, ...")

1. Build the image from the `Dockerfile` at the repo root, or run the binary from any host with a Docker daemon reachable via socket or TCP.
2. Persistent volume on `/data` (SQLite lives there).
3. Mount `/var/run/docker.sock` (or set `DOCKER_HOST=tcp://...` to a socket proxy).
4. Environment `AUTH_PASS` (mandatory), optionally `AUTH_USER`, `LOG_RETENTION`, `MAX_DB_MB`, `EXCLUDE` — full list in the [README](../README.md#configuration).
5. Reverse proxy pointing at port `8080`, HTTPS mandatory (Basic auth credentials travel in clear text on HTTP). Health path: `/healthz`.
6. One instance only. Never run two CapScope containers against the same `/data` volume.

## Podman

Podman's `docker` alias is a drop-in CLI for the compose and `docker run` commands above, so building and running the image works unchanged (`podman-compose` or the `podman docker-compose` shim for the stack). Two things differ from Docker:

1. **Socket path.** The Podman-compatible API socket is `/run/podman/podman.sock` (system service; rootful) or `/run/user/$UID/podman/podman.sock` (rootless quadlet/user service), not `/var/run/docker.sock`. Mount whichever applies, e.g. `-v /run/podman/podman.sock:/var/run/docker.sock`, or skip the mount and set `DOCKER_HOST=unix:///run/podman/podman.sock` (the Go client honours `DOCKER_HOST`).
2. **Rootless caveats.** Under rootless Podman, CapScope sees only that user's containers, and stats/events endpoints depend on the Podman Docker-compatible API emulation level — if the sidebar populates but live tail or crash snapshots stay silent, check `podman system service` is running and consider the rootful socket. The scratch image itself runs fine under Podman (static binary, no daemon deps).

## Not supported

- **Kubernetes**: CapScope talks to the Docker Engine API (containers, logs, stats, events), not the kubelet. Run it as a Docker container on a Docker node instead.
- **TrueNAS SCALE / other k8s-based appliances**: same reason — Docker host only.
