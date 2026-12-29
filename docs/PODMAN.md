# Podman collection on Linux

Use a **dedicated database** for each engine. With `CONTAINER_RUNTIME=podman`, CapScope uses the Docker-compatible API on the specified Unix socket for discovery, logs, stats and lifecycle events. It ignores `DOCKER_HOST`, refuses HTTP writes and disables Docker management integrations. Having access to the socket still grants the full privileges of its owner. Keep it private. See [Podman's service documentation](https://docs.podman.io/en/latest/markdown/podman-system-service.1.html).

## Run with a rootless user socket

Build the binary from this checkout. Run these commands as the same non-root user as the workloads, on a system with a user systemd session.

```bash
make build
systemctl --user start podman.socket
export CONTAINER_RUNTIME=podman
export PODMAN_SOCKET="$XDG_RUNTIME_DIR/podman/podman.sock"
test -S "$PODMAN_SOCKET"
export LISTEN=127.0.0.1:8080
export DB_PATH="$HOME/.local/share/capscope/podman.db"
read -rsp 'New CapScope admin password: ' AUTH_PASS
echo
export AUTH_PASS
./bin/capscope
```

Sign in on [loopback](http://127.0.0.1:8080). On a new database the default username is `admin`. Unset `AUTH_PASS` after stopping the process. A missing socket prevents collection. CapScope does not try the Docker daemon.

## Evidence and limits

Podman removal becomes a recorder `destroy` event. The collector accepts both `died` and `die`, reads the exit code supplied by the service, and normalizes health updates. It preserves consecutive lines even when older APIs stamp them to the same second. Boundary replay assumes a stable log order and available history. Rotation can leave gaps. CPU and memory availability depends on Podman and the host cgroup configuration. CapScope requires positive OOM evidence to attribute an exit to memory pressure.

Run `bash tests/integration/podman.sh ./bin/capscope` on a disposable Linux runner with Podman, curl, jq, OpenSSL and GNU timeout. It starts a temporary socket service and dashboard, runs a network-isolated Alpine fixture, checks two startup log lines, triggers exit 42, removes the container and verifies the redacted recording.
