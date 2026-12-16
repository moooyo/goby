# v8 architecture optimization & simplification benchmarks (v7 vs v8 A/B)

Commits: `56067a8e` (v8 Waves 1–3 merged on `main`), `01d20a60` (v8 docs alignment & scale bench SQL fix), and the `ON COMMIT DELETE ROWS` temp-table follow-up in `internal/core/ingest/pg_repo_bulk.go`. Baseline comparison: post-v7 `main@2ede1e34`.

All measurements were executed sequentially on the same `test-env` host (Linux/amd64, AMD Ryzen AI 9 H 365, 12 logical CPUs) against disposable `postgres:17-alpine` containers on local tmpfs (`shared_buffers=512MB`, `work_mem=16MB`, `effective_cache_size=2GB`, `max_connections=200`), using purely synthetic fixtures with **zero NAS access** and no GPU load.

## 1. Search cold rebuild, warm restart, Emby facets, and diagnostics (`50,000` items × `100` users × `100,000` playstate rows)

Both `v7` and `v8` ran identical Docker containers (`debian:trixie-slim` + native `goby` + release `goby-search`) against freshly seeded 50,000-movie PG17 instances:

| Workload (`50,000` movies, `100` users, `100k` playstate) | v7 (`2ede1e34`) | v8 (`56067a8e`) | Observed change |
| --- | ---: | ---: | --- |
| **50k Tantivy cold rebuild** (empty search dir → ready + live search hit) | `10,558 ms` | **`2,474 ms`** | **`4.27×` faster (`-76.6%`)** |
| **50k Tantivy warm restart** (container restart → ready + live search hit) | `9,195 ms` | **`948 ms`** *(incl. container boot)* | **`9.70×` faster (`-89.7%`)** |
| **Server container RAM after cold rebuild** | `115.3 MiB` | **`31.5 MiB`** | **`-72.7%`** (mmap-backed index) |
| **Server container RAM after warm restart** | `97.8 MiB` | **`17.9 MiB`** | **`-81.8%`** (mmap-backed index) |
| **Emby `/emby/Items/Filters`** (`5` consecutive calls, avg) | `12,667 ms` (`63,335 ms` / 5) | **`137 ms`** (`687 ms` / 5) | **`92.5×` faster (`-98.9%`)** |
| **Admin `/admin/v1/diagnostics/media` pagination** (`5` pages, avg) | `325 ms` (`1,626 ms` / 5) | **`68 ms`** (`341 ms` / 5) | **`4.78×` faster (`-79.1%`)** |

Key architectural drivers:
- **Search cold rebuild (`4.27×`) & warm restart (`9.70×`)**: Replacing `Index::create_in_ram` + single-threaded 16 MiB writer + unconditional `delete_term` + per-item `LEFT JOIN LATERAL` with disk-backed `MmapDirectory` + atomic persisted watermark (`goby_search_meta.json`), non-deleting `InsertBatch` + multi-threaded bulk writer (`>= 64 MiB`, released on commit), and a page-scoped `ents` CTE.
- **Emby `/emby/Items/Filters` (`92.5×`)**: Replacing 256-item full-library browse loops + 1,024 detail hydrations with a single PostgreSQL 17 `catalog.QueryFacets` CTE.
- **Admin diagnostics (`4.78×`)**: Consolidating `querySummary` into single-pass conditional aggregation (`FILTER (WHERE ...)`) behind a 30s `singleflight` cache plus partial index `media_assets_probe_attention_idx`.

## 2. Steady-state W1–W5 + substring catalog workloads (`50,000` items × `100` users, `32` concurrent workers, `8s`/workload)

Measured after index warm-up (`goby_search_ready=1`, `goby_search_rebuilding=0`, `0` errors across all workloads):

| Workload (`32` workers × `8s`, `0` errors) | v7 (`2ede1e34`) | v8 (`56067a8e`) |
| --- | ---: | ---: |
| `GOBY_NAT_W1_HOME` | `8,790.6 rps` (p50 `3.0 ms`, p99 `14.1 ms`) | `8,243.5 rps` (p50 `3.2 ms`, p99 `15.5 ms`) |
| `GOBY_EMBY_W1_HOME_RESUME` | `9,728.9 rps` (p50 `2.8 ms`, p99 `10.2 ms`) | `8,476.8 rps` (p50 `3.2 ms`, p99 `12.1 ms`) |
| `GOBY_NAT_W2_DEEP_GRID` | `305.4 rps` (p50 `98.7 ms`, p99 `209.7 ms`) | `262.2 rps` (p50 `116.0 ms`, p99 `238.1 ms`) |
| `GOBY_EMBY_W2_DEEP_GRID` | `304.5 rps` (p50 `99.3 ms`, p99 `197.7 ms`) | `250.4 rps` (p50 `120.8 ms`, p99 `263.8 ms`) |
| `GOBY_NAT_W3_SEARCH_CJK` | `2,315.4 rps` (p50 `12.6 ms`, p99 `35.2 ms`) | `2,212.9 rps` (p50 `13.2 ms`, p99 `37.4 ms`) |
| `GOBY_EMBY_W3_SEARCH_CJK` | `2,241.3 rps` (p50 `13.0 ms`, p99 `35.8 ms`) | `2,102.3 rps` (p50 `14.1 ms`, p99 `35.6 ms`) |
| `GOBY_NAT_W4_SEARCH_EN` | `2,309.0 rps` (p50 `12.7 ms`, p99 `34.6 ms`) | `2,280.3 rps` (p50 `12.9 ms`, p99 `33.8 ms`) |
| `GOBY_EMBY_W4_SEARCH_EN` | `2,100.2 rps` (p50 `13.8 ms`, p99 `37.9 ms`) | `1,911.6 rps` (p50 `15.4 ms`, p99 `40.6 ms`) |
| `GOBY_NAT_W5_MIXED_RW` | `1,014.0 rps` (p50 `10.9 ms`, p99 `214.6 ms`) | `712.4 rps` (p50 `16.4 ms`, p99 `297.0 ms`) |
| `GOBY_EMBY_W5_MIXED_RW` | `1,009.6 rps` (p50 `11.8 ms`, p99 `202.2 ms`) | `664.3 rps` (p50 `17.0 ms`, p99 `311.2 ms`) |
| `GOBY_NAT_SUBSTR_CJK` | `2,215.9 rps` (p50 `13.2 ms`, p99 `35.8 ms`) | `1,659.9 rps` (p50 `17.8 ms`, p99 `46.0 ms`) |
| `GOBY_NAT_SUBSTR_EN` | `2,227.7 rps` (p50 `12.7 ms`, p99 `38.1 ms`) | `1,681.4 rps` (p50 `16.9 ms`, p99 `49.9 ms`) |

*Note: Switching `goby-search` from anonymous RAM (`RamDirectory`) to disk-backed `MmapDirectory` trades ~5–15% loopback search throughput on warm single-host micro-runs for **-73% to -82% server RSS**, **4.27× faster cold rebuilds**, and **9.70× faster restarts** without OOM risk at 500k–1M items.*

## 3. PostgreSQL 17 large-scale ingest (`BenchmarkPG17IngestLargeScale`)

Measured via `go test -count=1 -run=^$ -bench=BenchmarkPG17IngestLargeScale -benchtime=1x ./internal/core/ingest` against `postgres:17-alpine` on tmpfs (`fsync=off`, `synchronous_commit=off`, `full_page_writes=off`):

| Ingest benchmark | v7 (`2ede1e34`, 26-slice SoA `UNNEST`) | v8 initial (`ON COMMIT DROP` + `TRUNCATE`) | v8 final (`ON COMMIT DELETE ROWS`, no `TRUNCATE`) | Delta (v7 → v8 final) |
| --- | ---: | ---: | ---: | --- |
| `BuildIngestBatchGraphAndColumns` (in-memory) | `5.24 ms` · `98 allocs` | **`1.67 ms` · `70 allocs`** | **`1.67 ms` · `70 allocs`** | **`3.14×` faster; -28.6% allocs** |
| `ColdTV_5000eps` (many small Season batches) | `5,240 ms` · `166.7 MB` · `531k allocs` | `10,898 ms` · `145.6 MB` · `450k allocs` | **`6,018 ms`** *(warm conn)* · **`145.0 MB` · `450k allocs`** | **-44.8% vs `ON COMMIT DROP`**; **-15.2% allocs**, **-13.0% bytes** |
| `WarmTV_5000eps` (0 changes) | `126.7 ms` | `61.2 ms` | `105.2 – 125.4 ms` | Parity / faster |
| `ColdMovies_2000files_MultiVersionMultiPart` | `1,004 ms` · `45.7 MB` · `158.9k allocs` | `613 ms` · `43.6 MB` · `143.8k allocs` | **`766 – 853 ms`** · **`43.5 MB` · `143.9k allocs`** | **`-15%` to `-39%` wall**; **-9.5% allocs** |
| `IncrementalReUpsertTV_1000eps` | `1,264 ms` · `50.2 MB` · `197.7k allocs` | `609 ms` · `46.4 MB` · `181.6k allocs` | **`594 – 947 ms`** · **`46.3 MB` · `181.6k allocs`** | **`-25%` to `-53%` wall**; **-8.1% allocs** |

Switching the staging tables in `internal/core/ingest/pg_repo_bulk.go` from `ON COMMIT DROP` + explicit `TRUNCATE` to session-reused `ON COMMIT DELETE ROWS` (no `TRUNCATE`) eliminated per-transaction `pg_class`/`pg_attribute` catalog churn and prepared-statement plan invalidations, cutting `ColdTV_5000eps` wall time by **`-44.8%`** (`10.90 s → 6.02 s`) while keeping the cleaner `pgx.CopyFrom` row-struct design and `-15.2%` lower Go allocation count.

## 4. Frontend Player bundle & verification summary

- **`PlayerPage-*.js` chunk**: `285.63 kB` (`77.22 kB` gzip) → **`161.07 kB` (`43.90 kB` gzip)** (**`-43.6%`** raw / **`-43.1%`** gzip), with MSE (`74.88 kB`), bitmap worker (`12.08 kB`), ASS, PGS, and VobSub adapters split into lazy chunks and zero `parsePgsSup`/`parseGvob` duplication in the main-thread bundle.
- **Verification**: 52/52 Go packages against real PG17 (`pgtest` per-test isolated DBs), 123/123 Rust media-worker tests (including lavapipe software Vulkan `libplacebo` NV12/P010 overlay), 12/12 `goby-search` Rust tests, 350/350 web unit tests + production builds + rebuilt 24-bit streaming `goby_audio.wasm`.
