# Runtime, ownership and consistency

[Architecture](README.md) · [Library and storage](library-and-storage.md) · [Playback](playback.md)

A Goby node is a composition of services with explicit ownership. The default process runs the whole server. Splitting roles changes the set of handlers, projections and background loops on a node, not the meaning of a write or the identity of a media object. There is no cluster leader that owns all playback decisions.

## Process boundaries

| Unit | Owns | Interface |
| --- | --- | --- |
| [goby](../../cmd/goby) | Configuration, dependency wiring, HTTP listeners and shutdown | Public and internal HTTP handlers, database pools, local subprocesses |
| [goby-search](../../cmd/goby-search) | A single node's Tantivy index, query and commit operations | [Search client](../../internal/platform/search); local files, never a shared writer directory |
| [Media helper workspace](../../cmd/goby-gpu-helper) | Media probing, indexing, encoding, image and font work through specialized executables | Local helper control messages, file descriptors, binary output |
| [goby-worker](../../cmd/goby-worker) | Remote encode slots, warm helper lifecycle and short completed-window reuse | Registration and heartbeats to a server; authenticated window requests from servers |
| PostgreSQL 17 | Transactional application state and coordination | Foreground and background pools, direct operations and notification connections |
| Storage backends | Source bytes or content-addressed objects, according to the backend contract | Read-only source interface, separate mutable blob interface |

The server and worker are Go programs built with `CGO_ENABLED=0` for release. Native media dependencies live in helper processes rather than in the HTTP process. The logical split between interactive work and background work is not a requirement to deploy a worker, a GPU or a separate search service. Software execution is a valid configuration. No external message broker is required.

### Code ownership

The [composition root](../../cmd/goby/node.go) injects repositories, policies, schedulers, helpers and callbacks. It does not import database drivers or execute SQL. HTTP routing and protocol translation depend on core services, not the reverse. The [kernel](../../internal/kernel) holds reusable formats and algorithms. The [platform](../../internal/platform) supplies PostgreSQL, storage, event, cache, search, backup and observability implementations. The [core](../../internal/core) owns domain rules and its corresponding storage operations. The media plane coordinates requests for bytes; it is not the catalog transaction layer.

| Domain | Decision it owns |
| --- | --- |
| `identity` | Login sessions, roles, grants, account policy and revocation state |
| `catalog`, `collections` | Item and library reads, visibility, navigation, shared collections, query projections and user overlays |
| `media`, `metadata` | Asset resolution, library operations, catalog invalidation, canonical metadata, curation, import and export |
| `ingest`, `jobs` | Storage reconciliation, durable work descriptions, execution leases and publication of results |
| `playback` | Source equivalence, track choices, timeline, output compatibility and grant construction; no direct database driver |
| `playstate` | Admission, progress ownership, terminal state, durable receipts and user-level rollups |
| `compute` | Producer ownership, capacity, scheduling, remote selection and retry eligibility |

The [architecture checks](../../internal/archlint/clean_room_archlint_test.go) enforce dependency direction, package size, a thin SQL-free composition root, and database mutation rules. Do not solve a cyclic dependency with a second copy of a business rule in the adapter or handler. Pass the narrow operation needed by the caller.

## Placement

`GOBY_NODE_ROLE` selects one server role. An unset value selects `all`. The [role filter](../../cmd/goby/roles.go) restricts the primary HTTP surface **before** the mux; the normal handler checks still apply. Every role exposes `/healthz`.

| Role | Primary application routes | Local search | Playback state | Jobs claimed |
| --- | --- | --- | --- | --- |
| `all` | Native, Admin, media, optional Emby and UI | Yes | Full service | All registered kinds |
| `api` | Same public surface as `all` | Yes | Full service | None |
| `delivery` | `/media/v1/` | No | No live-session replica | None |
| `index` | GET/HEAD `/api/v1/search` and `/api/v1/libraries/{id}/items` | Yes | Durable user-state observer | None |
| `ingest` | None | No | No live-session replica | Discovery, imports, scraping, subtitle extraction, media indexes and analysis |
| `maintenance` | None | No | Retention loop | Metadata export and blob GC |

The `api` role can still deliver media and execute local searches. An ingress rule, not an internal RPC, sends selected native queries to `index` or asset routes to `delivery`. Keep third-party Emby paths on an API-capable role. A dedicated index is ready only after the database and local search projection are ready. An ingest node keeps background helper capacity; index and maintenance nodes do not need interactive helper pools. The separate compute worker is not a seventh server role.

Run at least one API-capable node for bootstrap. With no `all` instance, run both task roles or some durable work will remain queued. Use unique node IDs and private search, spill and runtime directories. Share the database, dataset identity, media namespace, CAS and compatible signing configuration. Asset-affine routing is necessary when relying on node-local video download admission. Round-robin distribution does not combine counters. Full service nodes also perform retention; role placement does not turn every periodic operation into a singleton.

### Startup and termination

The [node lifecycle](../../cmd/goby/node_lifecycle.go) separates construction from serving. A PG-backed node opens its pools, establishes the dataset generation and builds local services. Auxiliary roles do not bootstrap an administrator or a library. At startup:

1. Capture the durable event-stream watermark **before** loading the account, key and playback-policy snapshots. A commit during hydration must still be observable.
2. Load key rings and buffering policy, warm revocation state and start periodic reconciliation. Capture a separate catalog watermark before the initial catalog refresh.
3. Start state catch-up from the captured position. Start the applicable compatibility adapter, helpers, catalog synchronization, playstate mode, job consumers and periodic tasks. Expose the configured listener with role-specific readiness.

On shutdown, stop accepting work, cancel periodic producers, let handlers and owned background work exit, and close underlying services, caches, subprocesses and pools. A process loss cannot rely on this order: durable work must remain recoverable after a lease expires. Worker draining withdraws new capacity before waiting for active jobs. Readiness does not prove that all clients have rerouted or that a specific media plan will run on hardware.

## Authority and lifetime

| Fact | Authority | Derived or temporary copies | Recovery boundary |
| --- | --- | --- | --- |
| User policy, grants, account and login state | PostgreSQL | Token and revocation caches | Reload and reconcile; do not infer permission from cached media |
| Catalog, editions, assets, relationships, curation | PostgreSQL | Detail and route projections, home views, Tantivy | Replay catalog changes or rebuild |
| Physical source | Read-only backend plus the asset's stored identity and revision | Open handles, pages, temporal indexes | Re-resolve or rescan; a database backup does not contain the movie |
| Custom or generated media objects | CAS content and committed references | Decoded, resized or locally cached variants | Restore required keys; rebuild only documented derivatives |
| Active playback and resume | Active leases, owner versions, item state and terminal receipts in PostgreSQL | Dirty progress, live session views and telemetry | Flush accepted changes; recover terminal results by receipt |
| Work to execute | PostgreSQL job state, lease and target revision | Queue notifications, helper state, partial output | Reclaim and retry only while still applicable |
| Worker availability | Registration, heartbeat freshness and drain state | Local capacity estimates, affinity and backoff | Re-register and re-evaluate on each dispatch |
| Delivery acceleration | No independent authority | Pages, remux buffers, segment tiers and completed worker windows | Discard and recompute within the correct namespace |

These lifetimes are deliberately different. A row can be durable during normal operation without belonging in a disaster-recovery archive. For example, an active lease coordinates serving replicas but must not recreate an active viewer after restoring a backup.

## Transactions and propagation

PostgreSQL is the commit point. The [baseline schema](../../internal/platform/pg/migrations/0001_baseline.sql) does not use business triggers. The writer records affected keys, required durable jobs and the relevant outbox mutation in the owning transaction. `NOTIFY` can reduce delay; it cannot prove a change was applied. A node that misses notifications still needs a bounded catch-up path.

| Mechanism | Contents | Meaning on receipt or loss |
| --- | --- | --- |
| `search_outbox` | Catalog and asset changes, including deletion and invalidation scope | Both invalidation and indexing consume committed changes. Missing retained history requires a conservative rebuild. |
| `cluster_events` | Revocations, durable playstate changes, key rotation and buffering policy | Replay on reconnect. A gap or epoch reset requires refreshing authoritative state. |
| Ephemeral notifications | Catalog and job wakeups, live sessions, worker updates and seek preemption | Hints only. Recheck state, poll durable work or allow stale estimates to expire. |
| Client events | Scoped catalog, user and operational notifications | Prompt the receiver to refresh. They are not used as a database replication log. |

A sequence value is allocated before commit. Suppose transaction A receives an earlier ID and pauses, B commits, and a reader observes B. Saving B's maximum ID as a complete checkpoint could lose A permanently. The [cluster bus](../../internal/platform/bus) and [catalog projector](../../internal/core/catalog/search_engine.go) use transaction-aware positions and safe snapshot bounds rather than wall time or an unconstrained maximum. Preserve ordering within a transaction. A cursor older than the retained floor cannot be repaired by pretending the missing interval was empty.

### Catalog reads and search visibility

A catalog change has **two independent consumers**. The first invalidates affected assets, item details, navigation and users without waiting for the search process. The second builds documents from current committed facts, applies deletes and updates, commits the index and then publishes search visibility. A stopped search process must not leave an obsolete file revision usable on a delivery node. A node without a search client still participates in invalidation.

Use the smallest correct scope: named keys, library, or entire catalog when scope is unknown. A catch-up summary uses an 8,192-key detail budget and a separate user budget. Overflow promotes to library or all-user invalidation instead of accumulating an arbitrarily large notification. This is **not** a limit on how many actual index changes are processed. Library deletion remains visible even after promotion. Refresh boundaries also prevent a slow pre-invalidation read from repopulating a newly cleared cache.

Tantivy is a local read projection, not the authority for a user's history or entitlements. Apply access and user-specific state at query time. The index role observes durable playstate for these overlays without being responsible for live progress. A new dataset generation, lost local index or invalid progress marker requires rebuilding rather than trusting retained index files.

### Identity and policy

A login authenticates a principal. Library grants, account status, content restrictions, download and transcode policy still constrain the operation. Media grants carry a narrower decision and are checked on delivery. Cached item facts contain neither the user's decision nor their progress. A disabled account, changed generation, revoked login or stale projection cannot be made valid by a hot segment.

Account-state writers stamp `users.auth_state_txid` in the same transaction. The [identity repository](../../internal/core/identity/pg_repo.go) starts with a full reconciliation of exceptional states and captures the snapshot xmin. Subsequent passes include changes at or above the preceding xmin and explicitly revoked users that need rechecking. Advance the cursor and freshness only after the required reads succeed. An older transaction can therefore commit after a newer transaction without vanishing from the next pass. Epoch reset, XID regression and periodic full passes prevent an incremental cursor from becoming permanent authority.

The [Admin user directory](../../internal/core/identity/users_page.go) uses an ID cursor without search, or a normalized username and ID cursor for case-insensitive prefix search. Role and status filters apply before the limit. Default 50, maximum 200; fetch one extra row to decide whether another page exists, then resolve grants only for returned IDs. `total` is the number on this page. Changing filters starts a new traversal; the UI discards superseded responses. This is not a snapshot spanning pages, and does not imply every administrative list has a cursor.

## Resource ownership and failure behavior

Requests and maintenance have separate PostgreSQL budgets. A direct connection is used where session semantics or dedicated database work require it. Splitting pools prevents a background client from consuming a foreground connection, not interference through shared CPU, storage or the database server. Multiply per-node pool settings by the replica count before sizing PostgreSQL.

The [node governor](../../internal/platform/obs/governor.go) samples foreground pool occupancy and Go runtime memory relative to its configured limit, and tracks active native media responses. The [job runner](../../internal/core/jobs/jobs.go) also sees foreground compute and media I/O pressure. Reserve a claimant **before** acquiring a lease, allow at least one claimant to make progress, and let existing jobs drain rather than cancelling them indiscriminately. Pressure limits admission, not process RSS, total network bandwidth or every Emby response. A maintenance-only process cannot observe another process's local counters.

| Failure | Correct response | Incorrect inference |
| --- | --- | --- |
| Search commit stalls | Continue catalog invalidation; retry or rebuild search | A route can use the old revision until search commits |
| Ingest worker disappears | Recover the lease and recheck publication authority | The old worker's late result wins because it finished last |
| Compute worker is busy or gone | Apply bounded backoff and retry only where output is replaceable | A new producer may append bytes to an arbitrary partial stream |
| Client disappears | Expire the lease and preserve the last committed position | Loss of connectivity means the title was watched |
| Database or CAS is restored | Stop writers, verify closure, rotate dataset identity and rebuild projections | Pre-restore cache keys and cursors are still valid |

For consistency under media changes see [library reconciliation](library-and-storage.md). For distinctions among a subscriber, a producer and a viewing instance see [playback ownership](playback.md).
