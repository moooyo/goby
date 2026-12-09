# Phase 2 Backup & Recovery Slim-Down: Logical Backup Migration Blueprint

## 1. Context & Motivation

Goby historically shipped an in-process physical PostgreSQL backup, verification, and two-generation live database swap subsystem spanning `internal/backuppg`, `internal/recovery`, `internal/recoverydb`, `internal/recoverycontrol`, `internal/backupformat`, `internal/backupstore`, and `cmd/goby/generation.go`. While rigorous, that architecture couples the media server binary tightly to:

- PostgreSQL major-version wire/dump compatibility (`pg_dump`/`pg_restore` binary orchestration and schema-level validation inside Goby).
- Linux-specific filesystem descriptor and control-record state machines (`internal/recoverycontrol`, `internal/backupstore`).
- Multi-generation process lifecycle orchestration (`cmd/goby/generation.go`) where a single `goby` process prepares, swaps, and rolls back active database generations while serving live traffic.

In Phase 2 of the modernization roadmap (`docs/architecture/modernization-roadmap.md`), Goby cleanly splits **application-level portable state** from **infrastructure-level PostgreSQL disaster recovery**:

1. **Application-level logical backup (`internal/logicalbackup` + `/admin/v1/logical-backups/*`)**: A small, pure-Go, schema-independent `tar+gzip` (+ optional `filippo.io/age`) NDJSON bundle format (`goby.logical.v1`) exporting and importing user accounts, watch states, manual metadata overrides/locks, curated collections, and settings keyed by portable domain identities rather than database primary keys. Catalog media facts remain rebuildable from library rescans.
2. **Infrastructure-level disaster recovery (PostgreSQL 17 standard tooling)**: Operators requiring byte-identical full-cluster snapshots or seconds-level RPO use standard PostgreSQL 17 operational mechanisms (`pg_basebackup`, continuous WAL archiving / PITR via `pgBackRest` or `Barman`, or managed PostgreSQL snapshots) completely outside Goby's application binary.

---

## 2. Codebase Footprint Comparison

Measured across production Go source files (excluding `*_test.go`) and test suites:

| Subsystem | Package / File | Prod LoC | Test LoC | Total LoC | Target State |
| :--- | :--- | ---: | ---: | ---: | :--- |
| **Legacy physical PG recovery & generation swap** | `internal/backuppg` | 5,170 | 7,904 | 13,074 | **Retire & delete (Stage D)** |
| | `internal/recovery` | 5,814 | 7,052 | 12,866 | **Retire & delete (Stage D)** |
| | `internal/recoverydb` | 700 | 2,387 | 3,087 | **Retire & delete (Stage D)** |
| | `internal/recoverycontrol` | 593 | 1,329 | 1,922 | **Retire & delete (Stage D)** |
| | `cmd/goby/generation.go` | 579 | — | 579 | **Simplify to single-generation lifecycle (Stage C)** |
| *Subtotal (Core physical recovery)* | | **12,856** | **18,672** | **31,528** | |
| **Legacy archive/storage & HTTP/CLI adapters** | `internal/backupformat` | 847 | 844 | 1,691 | **Retire & delete (Stage D)** |
| | `internal/backupstore` | 1,930 | 2,879 | 4,809 | **Retire & delete (Stage D)** |
| | `internal/server/admin_backups.go` | 828 | — | 828 | **Retire after sunset (Stage D)** |
| | `internal/server/admin_backup_policy.go` | 195 | — | 195 | **Retire after sunset (Stage D)** |
| | `cmd/goby/recovery_cli*.go` | ~420 | — | ~420 | **Retire & delete (Stage C)** |
| *Total legacy recovery footprint* | | **~17,076** | **~22,395+** | **~39,471+** | |
| **Portable logical backup engine** | `internal/logicalbackup` | 1,696 | 1,307 | 3,003 | **Keep (pure stdlib + `filippo.io/age`)** |
| **Admin API + PG adapter** | `internal/server/admin_logical_backup*.go` | 2,143 | 1,243 | 3,386 | **Keep (control-plane guarded)** |
| *Total target logical backup footprint* | | **3,839** | **2,550** | **6,389** | **~78% production LoC reduction** |

### Architectural Comparison

| Dimension | Legacy Physical PG Recovery (`backuppg` + `recovery`) | Target Logical Backup (`logicalbackup`) + PG 17 Native |
| :--- | :--- | :--- |
| **Portability across PG major versions** | Coupled to PG major version & schema migrations | 100% schema- and PG-version-independent (`goby.logical.v1`) |
| **Bundle size (100k items)** | Hundreds of MB to multi-GB (includes catalog/indexes/analysis) | Typically 1–20 MB compressed NDJSON (catalog rebuilt by scan) |
| **Conflict resolution on merge** | Full database replacement only (destructive swap) | Non-destructive `skip`, `overwrite`, and deterministic `merge_latest` |
| **Secret & credential handling** | Always whole-archive age encryption | Strips password hashes & secrets by default; enforces `age` encryption when `includeSecrets` or `includeCredentials` is enabled |
| **Control-plane / Data-plane compatibility** | Requires local process generation swap + storage bindings | Control-plane guarded (`503 dataplane_read_only` on stateless replicas); `inspect` works anywhere |
| **Point-in-time recovery (PITR)** | Not supported (snapshot granularity only) | Handled natively by PostgreSQL 17 WAL archiving (`pg_basebackup`, `pgBackRest`, `Barman`) |
| **OS coupling** | Linux-only `openat2` / directory-FD storage (`*_linux.go`) | Cross-platform pure Go streams (`io.Reader` / `io.Writer`) |

---

## 3. Target Division of Responsibilities

### 3.1 What `internal/logicalbackup` Owns (`goby.logical.v1`)
All irreplaceable user and operator state that cannot be reconstructed by re-scanning media libraries:

- **`users.ndjson`**: User accounts, admin/hidden/disabled flags, policy JSON, preferences JSON, and (only when `includeCredentials: true` with `age` passphrase encryption) password hashes. Ephemeral session tokens are never exported.
- **`watch_state.ndjson`**: Per-user played flags, favorites, playback positions, play counts, and `last_played_at` timestamps keyed by `(username, media_type, library_name, relative_path, provider_ids)`.
- **`metadata_overrides.ndjson`**: Administrator-edited metadata overrides and locked fields from `item_metadata_state`, keyed by portable media identity.
- **`collections.ndjson`**: Curated `media_collections` and ordered member references as `PortableMediaRef` entries.
- **`settings.ndjson`**: `managed_settings`, `server_policy_settings`, `server_settings`, and encrypted `provider_configuration` entries. Keys carrying secrets/credentials are tagged `secret: true` and skipped unless `includeSecrets: true` + `age` encryption are both active.
- **`manifest.json`**: Format version, server identity, export timestamp, encryption/secret flags, and per-stream SHA-256 digest, byte length, and exact record count verified in Phase 1 before any Phase 2 database transaction begins.

### 3.2 What Standard PostgreSQL 17 Tooling Owns
- **Hot physical cluster snapshots**: `pg_basebackup` or managed cloud PG snapshots.
- **Continuous WAL archiving & PITR**: Standard PostgreSQL 17 `archive_mode = on` with `pgBackRest`, `Barman`, or `wal-g`.
- **Zero-rescan cold restores**: Restoring an entire PG 17 data directory including catalog rows, FFprobe/native probe caches, preview/intro/credits analysis tables, and task history.

---

## 4. API & CLI Deprecation Sequence

### 4.1 Admin HTTP API Mapping

| Legacy Endpoint (Physical Recovery) | Replacement | Deprecation Stage |
| :--- | :--- | :--- |
| `POST /admin/v1/backups` | `POST /admin/v1/logical-backups/export` (or external PG 17 `pg_basebackup`) | Stage B: `Deprecation` header; Stage D: remove |
| `GET /admin/v1/backups/{id}/file` | Streaming download directly from `POST /admin/v1/logical-backups/export` | Stage B: `Deprecation` header; Stage D: remove |
| `POST /admin/v1/backups/import` | `POST /admin/v1/logical-backups/inspect` + `POST /admin/v1/logical-backups/import` | Stage B: `Deprecation` header; Stage D: remove |
| `POST /admin/v1/restores/plans` | `POST /admin/v1/logical-backups/import?dryRun=true&strategy=merge_latest` | Stage B: `Deprecation` header; Stage D: remove |
| `POST /admin/v1/restores/{id}/apply` | `POST /admin/v1/logical-backups/import?dryRun=false&strategy=merge_latest` | Stage B: `Deprecation` header; Stage D: remove |
| `POST /admin/v1/restores/rollback` | PostgreSQL 17 PITR / external snapshot rollback (logical import itself is transactional) | Stage B: `Deprecation` header; Stage D: remove |
| `GET/PUT/PATCH /admin/v1/backups/policy` | Scheduled logical export job or external cron/systemd timer calling `/export` | Stage B: deprecate; Stage D: remove |
| `GET /admin/v1/backups/status`, `/backups`, `/backup-operations*`, `DELETE /admin/v1/backups/{id}` | Not needed for stateless streaming export/import | Stage B: deprecate; Stage D: remove |

### 4.2 CLI Command Mapping (`cmd/goby/recovery_cli.go`)

| Legacy CLI Command | Replacement | Removal Stage |
| :--- | :--- | :--- |
| `goby recovery status`, `jobs`, `cancel`, `resume` | Standard PostgreSQL health/PITR monitoring + stateless HTTP logical import | Stage C |
| `goby backup list`, `backup import` | `POST /admin/v1/logical-backups/export` & `inspect` / `import` (or thin `goby logical-backup` CLI wrapper if needed) | Stage C |
| `goby restore plan`, `apply`, `rollback` | `POST /admin/v1/logical-backups/import?dryRun=true|false` for portable state; `pg_restore` / `pg_basebackup` for physical DR | Stage C |

---

## 5. Phased Execution Plan

### Stage A — Parallel Logical Backup Rollout (Complete)
- Ship `internal/logicalbackup` (`goby.logical.v1`) with strict `internal/archlint` isolation boundaries.
- Wire `/admin/v1/logical-backups/{export,inspect,import}` into `internal/server` backed by `pgLogicalBackupStore` (`DataSource` + `DataSink` + `TransactionalSink`).
- Enforce `requireAdmin` on all three endpoints and `requireControlPlane` (`503 dataplane_read_only`) on `/export` and `/import`.
- Keep all legacy `/admin/v1/backups*` and `/admin/v1/restores*` routes untouched and passing.

### Stage B — Soft Deprecation & Admin UI Cutover
- Emit standard `Deprecation: true` and `Link` headers on legacy `/admin/v1/backups*` and `/admin/v1/restores*` responses pointing operators to `/admin/v1/logical-backups/*`.
- Migrate `web/admin` backup/restore views to stream downloads from `POST /admin/v1/logical-backups/export`, preview bundles via `POST /admin/v1/logical-backups/inspect` + `?dryRun=true`, and apply via `POST /admin/v1/logical-backups/import`.
- Document PostgreSQL 17 `pg_basebackup` and WAL archiving recipes in `deploy/oci/` companion docs.
- Optionally add a lightweight scheduled task writing encrypted `goby.logical.v1` bundles to a configured directory if operators want in-app scheduled exports without retaining `backup_policy` / `backupstore`.

### Stage C — CLI & Generation-Swap Decoupling (Complete)
- Removed `cmd/goby/recovery_cli.go`, `cmd/goby/recovery_cli_linux.go`, and their test files, leaving only static `--help` / `--version` handling and `goby [serve]`.
- Collapsed `cmd/goby/generation.go` and `cmd/goby/main.go` into a clean single-generation startup/shutdown and administrator-restart loop, removing live database generation switching, recovery runtime wiring, and rollback generation tracking.
- Stopped instantiating `recovery.Manager` in `cmd/goby`.

### Stage D — Package Deletion & Archlint Cleanup (Complete)
Deleted all retired physical recovery packages, legacy HTTP handlers, config types, and helper scripts (Goby is unreleased, so legacy compatibility shims were not retained):
- `internal/backuppg/`
- `internal/recovery/`
- `internal/recoverydb/`
- `internal/recoverycontrol/`
- `internal/backupformat/`
- `internal/backupstore/`
- `internal/lifecycle/`
- `internal/config/recovery*.go`
- `internal/server/admin_backups*.go` (with `registerAdminLogicalBackupRoutes` registered directly in `internal/server/server.go`)
- `internal/server/admin_backup_policy*.go` and `internal/server/admin_task_backup_results_integration_test.go`
- `scripts/test-env/generate-backuppg-catalog.go`
- Removed retired package entries (`internal/backupformat`, `internal/backupstore`, `internal/recoverycontrol`) from `internal/archlint/archlint_test.go` while keeping `internal/logicalbackup` isolation rules intact, and updated `.github/workflows/ci.yml`.
- Future optional cleanup: add a forward SQL migration dropping unused `backup_policy`, `backup_policy_runs`, and `backup_publication_receipts` tables if schema compaction is desired.

---

## 6. Retirement Gates (Go / No-Go Criteria Before Stage C & D)

No legacy recovery package may be deleted until every gate below is verified:

1. **PostgreSQL End-to-End Fidelity Gate**:
   - Export a populated PostgreSQL instance via `POST /admin/v1/logical-backups/export` (both plaintext and `age`-encrypted with `includeSecrets: true, includeCredentials: true`).
   - Provision a clean PostgreSQL 17 database, run migrations, scan synthetic media fixtures, and import via `POST /admin/v1/logical-backups/import?strategy=merge_latest`.
   - Confirm 100% fidelity on users, credentials/policies, watch states, metadata overrides/locks, collections, and settings, plus deterministic idempotency on repeat import.
2. **Cross-Major-Version PostgreSQL Upgrade Gate**:
   - Export from PostgreSQL 16 -> import into PostgreSQL 17 -> verify zero schema/version errors and full watch-state preservation.
3. **Control-Plane / Data-Plane Isolation Gate**:
   - Verify stateless dataplane replicas (`GOBY_NODE_ROLE=dataplane`) reject `/export` and `/import` with `503 dataplane_read_only` while allowing `/inspect` and unaffected playback traffic.
4. **Zero Active Callers Gate**:
   - Confirm `web/admin`, integration scripts, and operator deployment templates contain zero references to `/admin/v1/backups*`, `/admin/v1/restores*`, or `goby recovery|backup|restore` CLI subcommands.
5. **CI & Archlint Gate**:
   - `go vet ./...`, `go test -race ./...`, and `go test ./internal/archlint` pass cleanly after package removal.
