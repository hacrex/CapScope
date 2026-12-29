# Deploying CapScope on other platforms

CapScope ships everything a PaaS needs: a plain `Dockerfile` (builds on any build system), `EXPOSE 8080`, a `VOLUME /data`, a built-in `HEALTHCHECK`, and an unauthenticated `GET /healthz` endpoint for HTTP-based health checks.

Want one ordered checklist covering every platform? See **[STEP-BY-STEP.md](STEP-BY-STEP.md)**.

| Platform | Guide | What it needs on top |
|---|---|---|
| CapRover | [docs/CAPROVER.md](../docs/CAPROVER.md) | nothing, `captain-definition` is in the repo |
| Coolify | [COOLIFY.md](COOLIFY.md) | Dockerfile resource + socket proxy volume |
| Dokploy | [DOKPLOY.md](DOKPLOY.md) | compose service, Swarm single-node caveat |
| Dokku | [DOKKU.md](DOKKU.md) | `git push` + `storage:mount` overrides |
| Portainer / plain Docker / others | [OTHERS.md](OTHERS.md) | paste the compose stack |
| Podman | [Rootless setup](../docs/PODMAN.md) | Set `CONTAINER_RUNTIME=podman` and provide an explicit local `PODMAN_SOCKET` |
| Kubernetes | [Helm chart](charts/capscope/README.md) | Select a namespace, password Secret and PVC. [Collector guide](../docs/KUBERNETES.md) |

## Deployment checklist

- With local authentication, provide a unique `AUTH_PASS` for the first admin.
- Persist `/data` on a volume and run a single CapScope writer per SQLite file.
- For Docker, prefer the restricted socket proxy in the [production profile](PRODUCTION.md).
- Use the matching runtime configuration for each engine. Keep engine sockets private and Kubernetes permissions scoped to the workload namespace.
