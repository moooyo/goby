# Goby architecture

Goby serves a shared media library to browsers and Emby-compatible clients. A user chooses a logical item. The server resolves which physical media can represent it, authorizes a presentation, and supplies either the original bytes or a compatible stream. The browser reports what it actually presented. A successful file read, cache fill or encode is not evidence of viewing.

This is the current design for the implementation at `e62d2b43`. It replaces the version-by-version reading order. The [historical records](../history/README.md) explain earlier decisions; they are not additional requirements. Change the relevant chapter when behavior changes, not by appending an amendment. API field definitions belong in [Native and Media OpenAPI](../api/v1-openapi.yaml) and [Admin OpenAPI](../api/admin-v1-openapi.yaml). Operational commands belong in the [deployment guide](../../deploy/oci/README.md). Measurements and qualifications belong in [benchmark reports](../benchmarks/execution-boundaries.md).

## Reading paths

| Question | Chapter |
| --- | --- |
| What runs where, what must agree across replicas, and what survives a failure? | [Runtime, ownership and consistency](clean-room-architecture-rfc.md) |
| How does a file become a searchable item? What is preserved on rename, deletion or restore? | [Library, storage and recovery](library-and-storage.md) |
| What is a play, where does the time come from, and who may cancel work? | [Playback, delivery and compute](playback.md) |
| What is the simplified single-instance target architecture? | [Target architecture](target-architecture.md) |
| Which workload limits are measured and what remains open? | [Capacity evidence](../benchmarks/execution-boundaries.md) and [engineering handoff](../handoff.md) |

## System model

```mermaid
flowchart LR
    Web["Web Player"] --> Native["Native API"]
    Admin["Web Admin"] --> Ops["Admin API"]
    Third["Third-party clients"] --> Emby["Emby adapter"]
    Native --> Core["Catalog, identity, planning and playstate"]
    Ops --> Core
    Emby --> Core
    Core --> PG[("PostgreSQL 17")]
    Core --> Index["Local Tantivy projection"]
    PG -->|"catalog outbox"| Index
    Web -->|"authorized media requests"| Media["Media delivery"]
    Emby --> Media
    Media --> Origin[("Read-only media")]
    Media --> CAS[("Referenced blobs")]
    Media --> Cache["Segment cache"]
    Media --> Scheduler["Compute scheduler"]
    Scheduler --> Helper["Local helpers or remote worker"]
    Jobs["Ingest and maintenance"] --> PG
    Jobs --> Origin
    Jobs --> CAS
    Jobs --> Helper
```

The boxes are responsibilities, not a list of services to deploy. One `goby` process can own all server responsibilities. Search and media helpers are isolated processes; an optional `goby-worker` provides remote media compute. PostgreSQL is the common transaction boundary. Neither the web frontends nor an Emby installation is an intermediate server in the playback path.

### Four decisions that shape the system

**Separate authority from projection.** PostgreSQL owns catalog relationships, grants, presentation order, progress and durable work. Original media bytes belong to read-only storage. Referenced objects may be irreplaceable even when their keys are in the database. Search, delivery metadata and segment caches are accelerators. A cache cannot grant access, and deleting a cache is not a data migration.

**Separate the choice of media from its execution.** A version may span several files; a file may cover several episodes. Selecting a version is not selecting a codec. Select an equivalent source, map tracks by meaning, fix the logical window, then choose video, audio, subtitle and transport actions. Compute only the transformations the receiver needs and policy permits. The preferred plan, the worker actually used and the first presented frame are three different observations.

**Keep work proportional to current demand.** The frequent path is another byte range or fragment, not a full catalog load. Avoid decoding or moving unnecessary bytes first; then bound retained and in-flight memory separately. Reads may share immutable pages, viewers may share a producer, and a node may consume invalidations without building an index. None of these imply shared file position, shared authorization or shared resume ownership.

**Recover through durable facts, not live connections.** Catalog and cluster catch-up have different logs. A job has a lease and a publication condition. A viewing instance has a terminal receipt. A restore creates a new dataset generation. These mechanisms solve different problems; a WebSocket message, a helper PID or a high sequence number cannot substitute for them.

## Product and protocol boundaries

| Surface | Responsibilities | Not its responsibility |
| --- | --- | --- |
| [Web Player](../../web/player) | Capability discovery, navigation, tracks, direct playback, MSE/MMS, buffering, subtitles, presentation and progress | Admin operations, Emby translation, server policy decisions |
| [Web Admin](../../web/admin) | Users and grants, libraries, metadata curation, jobs, workers, playback policy, diagnostics and recovery readiness | Running a database restore in a serving process |
| [Native API](../../internal/api/v1) | Browser-facing catalog, collections, sessions, plans and state changes | A second file reader or transcode scheduler |
| [Admin API](../../internal/api/admin) | Authorized control operations and operational views | Bypassing domain transactions or exposing arbitrary storage access |
| [Emby adapter](../../internal/compat/emby) | Map third-party identifiers, device profiles, DTOs, events and stream requests to shared services | Owning another catalog, permission model, planner or watch-history store |
| [Media plane](../../internal/mediaplane) | Validate grants and revisions, resolve the asset, serve bytes, package or request computation | Inferring completion from network activity |

The first-party product is web-only. Native means Goby's own protocol, not an installed desktop or mobile application. The two React applications may ship independently or with an explicitly configured embedded UI. First-party clients do not call Emby endpoints. Compatibility work stays on the adapter side of the boundary.

## One item through the system

1. A scan discovers a file under a library root. The ingest transaction records the item, version, physical asset and applicable presentation segments. It records durable follow-up work and a catalog change. Discovery can succeed while probe facts are still pending.
2. A delivery replica consumes invalidation immediately. A search replica builds documents from committed rows, commits to its private index and then advertises search visibility. A list query applies library access and user overlays. The first two replicas need not be the same process.
3. The player negotiates a playback instance. The selected plan fixes the source revision, timeline, allowed routes and compatible tracks. A later media request can reach a different delivery process with no local copy of that viewer's live session.
4. A direct reader seeks in the original file. A remux reader obtains indexed samples. A transformation subscribes to a producer only on a cache miss. If a second viewer joins, one viewer's seek cannot invalidate the other's bytes.
5. First presentation establishes resume ownership. Progress is coalesced; stop is a synchronous durable operation. A repeated stop returns its receipt. A lost connection eventually leaves an expired lease, not a fabricated completion.
6. A replacement file changes the media revision. A restored database changes the dataset generation. The former invalidates one media identity; the latter prevents pre-restore projections from silently reappearing across the dataset.

## What the architecture does not guarantee

Sharing PostgreSQL does not provide a global download semaphore, automatic ingress failover, a distributed exactly-once encoder or a transaction spanning the database and object store. Dedicated search needs explicit request routing. A software helper test does not certify a GPU backend. Correct responses delivered too late do not establish usable capacity. Size the system against discovery and rescan, registered population and history, concurrent playback, and continuous seeking separately before mixing them.
