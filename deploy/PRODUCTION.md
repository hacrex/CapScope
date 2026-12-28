# CapScope with a restricted Docker API proxy

Use [docker-compose.prod.yml](docker-compose.prod.yml) to keep the Docker socket out of CapScope. This profile publishes no host ports. The proxy shares a private network with the server. Only the server connects to the frontend network.

From the repository root, set `CAPSCOPE_AUTH_PASS` in your deployment secret manager or enter it at a Bash prompt. Use an image built from this revision to provision a new volume with the correct owner.

```bash
read -rsp 'CapScope admin password: ' CAPSCOPE_AUTH_PASS
echo
export CAPSCOPE_AUTH_PASS
docker build --tag capscope:local .
export CAPSCOPE_IMAGE=capscope:local
docker compose -p capscope -f deploy/docker-compose.prod.yml config --quiet
docker compose -p capscope -f deploy/docker-compose.prod.yml up -d
docker compose -p capscope -f deploy/docker-compose.prod.yml ps
```

For repeatable deployments set `CAPSCOPE_IMAGE` and `SOCKET_PROXY_IMAGE` to reviewed image digests. The fallback tags can change. Keep credentials out of version control and avoid sharing output from `docker compose config` without `--quiet`.

## Existing installations

- Make a consistent backup and stop the old writer before switching. Confirm the project and named volume refer to the intended database. Production runs as UID and GID 65532 with a read-only root filesystem. Existing volumes and bind mounts must already allow that user to write the database, WAL and session files. Check ownership before restarting. A new named volume inherits the directory owner from this Dockerfile.
- The password seeds the first admin on an empty database. Changing the environment later does not rotate a stored password. Replace any old example password in the account itself before exposing the service.
- The proxy allows container reads, events, ping and version. Reads can reveal environment variables, files and logs. Do not expose port 2375 or attach unrelated workloads to the engine network. Docker mutations, including container lifecycle operations, are intentionally unavailable in this profile. A raw socket mounted `:ro` still grants powerful Docker API access.
- For rollback, stop this stack without deleting the named volume. Restore the matching image, ownership and backup before restarting the previous writer.

## HTTPS reverse proxy

Attach your TLS proxy to `capscope_frontend` and publish its HTTPS port. Leave the API proxy isolated. The following nginx example keeps live-tail streams unbuffered.

```nginx
server {
    listen 443 ssl;
    server_name capscope.example.com;

    ssl_certificate /etc/letsencrypt/live/capscope.example.com/fullchain.pem;
    ssl_certificate_key /etc/letsencrypt/live/capscope.example.com/privkey.pem;

    location / {
        proxy_pass http://capscope:8080;
        proxy_set_header Host $host;
        proxy_set_header X-Forwarded-Proto $scheme;
        proxy_set_header X-Forwarded-For $remote_addr;
    }

    # SSE live-tail must not be buffered
    location /api/logs/stream {
        proxy_pass http://capscope:8080;
        proxy_set_header Host $host;
        proxy_set_header X-Forwarded-Proto $scheme;
        proxy_set_header X-Forwarded-For $remote_addr;
        proxy_buffering off;
        proxy_cache off;
        proxy_read_timeout 300s;
    }
}
```
