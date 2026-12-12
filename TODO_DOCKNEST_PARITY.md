# DockNest Parity — CapScope Feature Roadmap

Features from [DockNest](https://github.com/DahanItamar/DockNest) adopted by
CapScope to become a complete Docker operations platform.

Status key: `☐` not started · `▶` in progress · `✅` done

---

## P0 — Critical (data loss / security / parity gap)

### ✅ P0.1 Off-site encrypted backups of CapScope's own data
Package `internal/backup/` provides AES-256-GCM encrypted scheduled backups of
CapScope's SQLite DB + session file.
- [✅] Scheduled backup of `DB_PATH` + `.sessions` file
- [✅] AES-256-GCM encryption with PBKDF2 key derivation
- [✅] Retention policy (keep N backups)
- [✅] Restore from backup (`Restore()` method)
- [✅] Backup verification (`PRAGMA integrity_check` on temp restore)
- [✅] Storage targets: local folder, S3-compatible (MinIO/R2/B2/Wasabi) with AWS Signature V4, SFTP with pinned host keys

Config: `BACKUP_ENABLED`, `BACKUP_STORAGE_DIR`, `BACKUP_SCHEDULE`, `BACKUP_RETAIN_COUNT`,
`BACKUP_VERIFY_RESTORES`, `BACKUP_KEY_PATH`, `BACKUP_PASSPHRASE`,
`SFTP_HOST`, `SFTP_USER`, `SFTP_PASSWORD`, `SFTP_KEY_PATH`, `SFTP_HOST_KEY`

### ✅ P0.2 Host-level metrics in UI
Fixed `loadOverview()` in `internal/web/static/app.js` to merge top-level
`d.cpu`/`d.mem` gauges (from `HostSampler`) into the single-host card so
`hostCard()` renders CPU/memory panels.

### ✅ P0.3 TOTP/MFA authentication
Package `internal/auth/totp/` implements RFC 6238 TOTP multi-factor authentication.
- [✅] TOTP secret generation with QR code URI (`otpauth://`)
- [✅] TOTP code verification with ±1 time-step clock skew tolerance
- [✅] Recovery codes (10 codes, SHA-256 hashed, single-use)
- [✅] Enrolment flow returns plaintext codes for one-time display
- [✅] Unit tests covering code verification, recovery codes, and reuse prevention

### ✅ P0.4 Docker container/application backups (like DockNest)
Package `internal/appbackup/` backs up Docker containers, volumes, bind mounts,
and databases with AES-256-GCM encryption.
- [✅] Container config export (Docker inspect JSON)
- [✅] Volume backup (tar via helper container)
- [✅] Bind mount backup (host directory copy with exclusions)
- [✅] Database capture: PostgreSQL, MySQL/MariaDB, Redis/Valkey, MongoDB, SQLite
- [✅] Encrypted tar archives (AES-256-GCM)
- [✅] Backup verification (decrypt + tar integrity check)
- [✅] Retention enforcement (per-app retain count)
- [✅] Restore to separate container (never overwrites live app)
- [✅] API endpoints: `GET /api/appbackup/backups`, `POST /api/appbackup/backup`
- [☐] Incremental backups

Config: `APP_BACKUP_ENABLED`, `APP_BACKUP_STORAGE_DIR`, `APP_BACKUP_SCHEDULE`,
`APP_BACKUP_RETAIN`, `APP_BACKUP_WORK_DIR`, `APP_BACKUP_KEY_PATH`,
`APP_BACKUP_PASSPHRASE`

Docker client additions: `Exec()`, `CreateContainer()`, `StartContainer()`,
`StopContainer()`, `RemoveContainer()`, `ContainerConfig`, `HostConfig`

---

## P1 — Important (competitive vs Dozzle / DockNest)

### ✅ P1.1 Swarm cross-node visibility
- [✅] `GET /api/hosts` endpoint lists all registered agent hosts
- [✅] `host_id` on all stored rows (logs, metrics, containers, snapshots)
- [✅] `/api/overview` supports `?host=` filter
- [✅] `/api/containers` supports `?host=` filter
- [✅] `SwarmNodeID` field on `ContainerInfo` from `com.docker.swarm.node.id` label
- [✅] `by_node` grouping in `/api/containers` response
- [✅] UI host selector chip and host grouping in sidebar
- [✅] Swarm node grouping in `/api/containers` (`by_node` map)

### ✅ P1.2 Multi-storage backup targets
- [✅] Local folder target (self-backup + app backup)
- [✅] S3-compatible target with AWS Signature V4 (self-backup)
- [✅] SFTP target with pinned host keys (self-backup)
- [☐] S3 target for app backups
- [☐] Google Drive, OneDrive, Dropbox, WebDAV, SMB

### ☐ P1.3 Kubernetes collector path
Package `internal/k8s/` provides stub types and interfaces.
- [✅] PodInfo, ContainerInfo types defined
- [✅] Collector interface stub (ListPods, CollectLogs, CollectMetrics, WatchEvents)
- [☐] Actual k8s.io/client-go integration

---

## P2 — Valuable (differentiation)

### ✅ P2.1 Safe Edit / auto-rollback for container changes
Package `internal/safeedit/` provides safe container configuration changes.
- [✅] Change types: environment, ports, image, compose
- [✅] Pre-change backup before any modification
- [✅] Recreate container with new config (stop → remove → create → start)
- [✅] Post-change health check verification
- [✅] Auto-rollback on failure or unhealthy state
- [✅] API endpoint: `POST /api/safeedit/apply` (admin only)

---

## P3 — Nice to have (polish)

### ✅ P3.1 Server cleanup (disk reclamation)
Package `internal/cleanup/` previews and reclaims Docker resources.
- [✅] Preview: unused images, stopped containers, anonymous volumes, build cache
- [✅] Size estimates per resource type
- [✅] Actual deletion via `Clean()` (prune images, volumes, containers, build cache)
- [✅] API endpoint: `GET /api/cleanup/preview` (admin only)

### ✅ P3.2 Hardening scorecard (A–F per container)
Package `internal/hardening/` grades containers with plain-text fixes.
- [✅] Detects: Docker socket mounted, privileged mode, root user, no memory limit, public ports, writable rootfs, missing no-new-privileges
- [✅] A–F grade with score (0–100)
- [✅] Findings with severity, detail, and fix instructions
- [✅] API endpoint: `GET /api/hardening/scan` (admin only)

### ✅ P3.3 Built-in update center
Package `internal/update/` checks for newer CapScope images.
- [✅] Queries GitHub Container Registry for latest tags
- [✅] Reports update_available flag
- [✅] Cached last result, on-demand check
- [✅] API endpoint: `GET /api/update/check`
- [☐] One-command binary update

### ✅ P3.4 Problem reports
Package `internal/reports/` generates pre-filled GitHub issue links.
- [✅] Typed problem report form (category, description, steps, expected, actual)
- [✅] No server names, IPs, or paths leaked
- [✅] GitHub issue URL generation
- [✅] API endpoint: `POST /api/reports`

---

## Files Changed / Added

| File | Change |
|------|--------|
| `internal/api/server.go` | Nil session check in `/api/login`; swarm node grouping in `/api/containers`; new API handlers for update, hardening, cleanup, app backup, reports, safe edit |
| `internal/web/static/app.js` | Host card merges top-level CPU/mem gauges |
| `internal/backup/backup.go` | Self-backup of CapScope's own data (encrypted, scheduled, verified) |
| `internal/backup/s3.go` | S3-compatible storage with AWS Signature V4 |
| `internal/backup/sftp.go` | SFTP storage with pinned host keys |
| `internal/config/config.go` | Added `Backup*`, `AppBackup*`, `SFTP*` config fields |
| `cmd/capscope/serve.go` | Wired self-backup, app backup, update, hardening, cleanup, safe edit services |
| `internal/appbackup/appbackup.go` | Docker container/app backup engine with restore |
| `internal/appbackup/helpers.go` | Encryption, tar, bind mount helpers |
| `internal/auth/totp/totp.go` | TOTP MFA (RFC 6238) with recovery codes |
| `internal/auth/totp/totp_test.go` | Unit tests for TOTP |
| `internal/docker/client.go` | Added `Exec()`, `CreateContainer()`, `StartContainer()`, `StopContainer()`, `RemoveContainer()`, `PruneBuildCache()`, `PruneVolumes()`, `PruneStoppedContainers()`, `PruneUnusedImages()`; expanded `Inspect` and `HostConfig` structs |
| `internal/collector/manager.go` | `SwarmNodeID` on `ContainerInfo`, populated from `com.docker.swarm.node.id` label |
| `internal/collector/tracker.go` | `swarmNodeID` field on tracker |
| `internal/hardening/hardening.go` | Docker container hardening scorecard (A–F) |
| `internal/cleanup/cleanup.go` | Docker host disk reclamation preview + deletion |
| `internal/update/update.go` | Opt-in update center (registry check) |
| `internal/reports/reports.go` | Problem report generation (GitHub issue links) |
| `internal/safeedit/safeedit.go` | Safe container edits with auto-rollback |
| `internal/k8s/k8s.go` | Kubernetes collector stub types and interfaces |
| `TODO_DOCKNEST_PARITY.md` | Updated status |
