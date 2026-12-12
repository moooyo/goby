package pg

import (
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func TestEmbeddedCleanRoomSchema(t *testing.T) {
	migrations, err := LoadMigrations()
	if err != nil {
		t.Fatalf("LoadMigrations: %v", err)
	}
	if len(migrations) != 21 {
		t.Fatalf("expected 21 migrations (v1..v21), got %d", len(migrations))
	}
	byVersion := make(map[int]Migration, len(migrations))
	var allSQLBuilder strings.Builder
	for i, m := range migrations {
		if m.Version != i+1 {
			t.Fatalf("expected consecutive version %d at index %d, got %d", i+1, i, m.Version)
		}
		byVersion[m.Version] = m
		allSQLBuilder.WriteString(m.SQL)
		allSQLBuilder.WriteByte('\n')
	}
	if byVersion[2].Name != "0002_p3_indexes_and_constraints.sql" {
		t.Fatalf("unexpected v2 migration name %q", byVersion[2].Name)
	}
	if byVersion[3].Name != "0003_p0_precomputed_index.sql" {
		t.Fatalf("unexpected v3 migration name %q", byVersion[3].Name)
	}
	if byVersion[4].Name != "0004_p3_playable_segments_and_identity.sql" {
		t.Fatalf("unexpected v4 migration name %q", byVersion[4].Name)
	}
	if byVersion[5].Name != "0005_wave0_playstate_and_jobs.sql" {
		t.Fatalf("unexpected v5 migration name %q", byVersion[5].Name)
	}
	if byVersion[6].Name != "0006_wave0_sidecar_digest.sql" {
		t.Fatalf("unexpected v6 migration name %q", byVersion[6].Name)
	}
	if byVersion[7].Name != "0007_wave1_auth_gen.sql" {
		t.Fatalf("unexpected v7 migration name %q", byVersion[7].Name)
	}
	if byVersion[8].Name != "0008_wave2_decouple_media_assets.sql" {
		t.Fatalf("unexpected v8 migration name %q", byVersion[8].Name)
	}
	if byVersion[9].Name != "0009_wave3_cluster_leases.sql" {
		t.Fatalf("unexpected v9 migration name %q", byVersion[9].Name)
	}
	if byVersion[10].Name != "0010_wave3_catalog_sql_parity.sql" {
		t.Fatalf("unexpected v10 migration name %q", byVersion[10].Name)
	}
	if byVersion[11].Name != "0011_wave3_safety_net_rollups_search.sql" {
		t.Fatalf("unexpected v11 migration name %q", byVersion[11].Name)
	}
	if byVersion[12].Name != "0012_step2_sparse_rollups_and_indexes.sql" {
		t.Fatalf("unexpected v12 migration name %q", byVersion[12].Name)
	}
	if byVersion[13].Name != "0013_step2b_search_grid_indexes.sql" {
		t.Fatalf("unexpected v13 migration name %q", byVersion[13].Name)
	}
	if byVersion[14].Name != "0014_step2c_nextup_sparse_rollup.sql" {
		t.Fatalf("unexpected v14 migration name %q", byVersion[14].Name)
	}
	if byVersion[15].Name != "0015_step3b_cjk_bigram_posting_table.sql" {
		t.Fatalf("unexpected v15 migration name %q", byVersion[15].Name)
	}
	if byVersion[16].Name != "0016_step3c_grid_versions.sql" {
		t.Fatalf("unexpected v16 migration name %q", byVersion[16].Name)
	}
	if byVersion[17].Name != "0017_step3d_home_resume_ordered_index.sql" {
		t.Fatalf("unexpected v17 migration name %q", byVersion[17].Name)
	}
	if byVersion[18].Name != "0018_step3e_token_postings_and_facet_indexes.sql" {
		t.Fatalf("unexpected v18 migration name %q", byVersion[18].Name)
	}
	if byVersion[19].Name != "0019_schema_index_and_soft_delete_fixes.sql" {
		t.Fatalf("unexpected v19 migration name %q", byVersion[19].Name)
	}
	if byVersion[20].Name != "0020_retire_pg_search_and_add_search_seq.sql" {
		t.Fatalf("unexpected v20 migration name %q", byVersion[20].Name)
	}
	if byVersion[21].Name != "0021_retire_nextup_rollup_triggers.sql" {
		t.Fatalf("unexpected v21 migration name %q", byVersion[21].Name)
	}

	sqlV1 := byVersion[1].SQL
	sqlV2 := byVersion[2].SQL
	sqlV3 := byVersion[3].SQL
	sqlV4 := byVersion[4].SQL
	sqlV5 := byVersion[5].SQL
	sqlV6 := byVersion[6].SQL
	sqlV7 := byVersion[7].SQL
	sqlV8 := byVersion[8].SQL
	sqlV9 := byVersion[9].SQL
	sqlV10 := byVersion[10].SQL
	sqlV11 := byVersion[11].SQL
	sqlV12 := byVersion[12].SQL
	sqlV13 := byVersion[13].SQL
	sqlV14 := byVersion[14].SQL
	sqlV15 := byVersion[15].SQL
	sqlV16 := byVersion[16].SQL
	sqlV17 := byVersion[17].SQL
	sqlV18 := byVersion[18].SQL
	sqlV19 := byVersion[19].SQL
	sqlV20 := byVersion[20].SQL
	sqlV21 := byVersion[21].SQL
	allSQL := allSQLBuilder.String()

	// Verify RFC v1.2 clean-room invariants on all migrations.
	for _, forbidden := range []string{"ticks", "EnableAllFolders", "is_hidden", "notification_journal_state", "auth_epoch", "catalog_epoch", "UNLOGGED"} {
		if strings.Contains(allSQL, forbidden) {
			t.Errorf("clean-room schema contains forbidden legacy token %q", forbidden)
		}
	}

	re := regexp.MustCompile(`CREATE TABLE IF NOT EXISTS ([a-z_]+)`)
	matches := re.FindAllStringSubmatch(sqlV1, -1)
	tables := make(map[string]bool, len(matches))
	for _, m := range matches {
		tables[m[1]] = true
	}

	required := []string{
		"users", "user_library_grants", "auth_sessions", "revocations",
		"libraries", "catalog_items", "catalog_orderings",
		"media_versions", "media_assets", "media_streams", "media_attachments", "media_markers",
		"collections", "collection_entries", "collection_shares",
		"catalog_metadata", "entities", "item_entities",
		"user_item_state", "jobs", "cluster_events", "compute_workers",
	}
	for _, tbl := range required {
		if !tables[tbl] {
			t.Errorf("missing required RFC v1.2 table %q", tbl)
		}
	}

	// Verify hardened schema constraints, columns, and indexes in v1.
	for _, mustContain := range []string{
		"UNIQUE (library_id, canonical_key)",
		"bitrate_bps    BIGINT NOT NULL DEFAULT 0 CHECK (bitrate_bps >= 0)",
		"frame_rate     REAL NOT NULL DEFAULT 0 CHECK (frame_rate >= 0)",
		"is_interlaced  BOOLEAN NOT NULL DEFAULT FALSE",
		"codec_level    INTEGER NOT NULL DEFAULT 0",
		"jobs_expired_lease_idx",
		"cluster_events_created_idx",
	} {
		if !strings.Contains(sqlV1, mustContain) {
			t.Errorf("clean-room schema v1 missing required clause %q", mustContain)
		}
	}
	if strings.Contains(sqlV1, "canonical_key    TEXT UNIQUE") {
		t.Error("catalog_items.canonical_key must be scoped per-library, not globally UNIQUE")
	}

	// Verify P3 performance & integrity indexes in v2 and ensure all CREATE INDEX statements are idempotent.
	for _, mustContain := range []string{
		"CREATE INDEX IF NOT EXISTS catalog_metadata_genres_gin_idx",
		"USING GIN (genres)",
		"CREATE INDEX IF NOT EXISTS catalog_metadata_tags_gin_idx",
		"USING GIN (tags)",
		"CREATE INDEX IF NOT EXISTS catalog_items_lib_premiere_year_idx",
		"CREATE INDEX IF NOT EXISTS catalog_items_release_year_idx",
		"CREATE INDEX IF NOT EXISTS media_streams_video_codec_height_idx",
		"CREATE INDEX IF NOT EXISTS jobs_claim_kind_idx",
		"CREATE INDEX IF NOT EXISTS jobs_finished_updated_idx",
		"CREATE INDEX IF NOT EXISTS auth_sessions_expires_idx",
		"CREATE UNIQUE INDEX IF NOT EXISTS media_versions_item_label_uidx",
	} {
		if !strings.Contains(sqlV2, mustContain) {
			t.Errorf("migration v2 missing required clause %q", mustContain)
		}
	}
	nonIdempotentIdx := regexp.MustCompile(`CREATE\s+(?:UNIQUE\s+)?INDEX\s+[^I]`)
	if nonIdempotentIdx.MatchString(sqlV2) {
		t.Errorf("migration v2 contains non-idempotent CREATE INDEX without IF NOT EXISTS")
	}

	for _, mustContain := range []string{
		"ADD COLUMN IF NOT EXISTS index_blob_key TEXT NOT NULL DEFAULT ''",
		"ADD COLUMN IF NOT EXISTS index_version SMALLINT NOT NULL DEFAULT 0",
	} {
		if !strings.Contains(sqlV3, mustContain) {
			t.Errorf("migration v3 missing required clause %q", mustContain)
		}
	}

	// Verify P3-2 playable_segments and catalog_item_external_ids schema in v4.
	for _, mustContain := range []string{
		"CREATE TABLE IF NOT EXISTS playable_segments",
		"CREATE INDEX IF NOT EXISTS playable_segments_asset_idx",
		"INSERT INTO playable_segments",
		"ON CONFLICT (version_id, part_index) DO NOTHING",
		"CREATE TABLE IF NOT EXISTS catalog_item_external_ids",
		"CREATE INDEX IF NOT EXISTS catalog_item_external_ids_lookup_idx",
	} {
		if !strings.Contains(sqlV4, mustContain) {
			t.Errorf("migration v4 missing required clause %q", mustContain)
		}
	}
	if nonIdempotentIdx.MatchString(sqlV4) {
		t.Errorf("migration v4 contains non-idempotent CREATE INDEX without IF NOT EXISTS")
	}

	// Verify Wave 0 PR-0B playstate column timestamps and queued-only job dedup index in v5.
	for _, mustContain := range []string{
		"ADD COLUMN IF NOT EXISTS position_updated_at TIMESTAMPTZ",
		"ADD COLUMN IF NOT EXISTS watched_updated_at  TIMESTAMPTZ",
		"ADD COLUMN IF NOT EXISTS favorite_updated_at TIMESTAMPTZ",
		"DROP INDEX IF EXISTS jobs_active_dedup_idx",
		"CREATE UNIQUE INDEX IF NOT EXISTS jobs_queued_dedup_idx",
		"WHERE state = 'queued'",
	} {
		if !strings.Contains(sqlV5, mustContain) {
			t.Errorf("migration v5 missing required clause %q", mustContain)
		}
	}
	if nonIdempotentIdx.MatchString(sqlV5) {
		t.Errorf("migration v5 contains non-idempotent CREATE INDEX without IF NOT EXISTS")
	}

	// Verify Wave 0 PR-0C sidecar_digest column in v6.
	if !strings.Contains(sqlV6, "ADD COLUMN IF NOT EXISTS sidecar_digest TEXT NOT NULL DEFAULT ''") {
		t.Errorf("migration v6 missing required sidecar_digest column clause")
	}

	// Verify Wave 1 PR-C1 monotonic users.auth_gen column in v7.
	if !strings.Contains(sqlV7, "ADD COLUMN IF NOT EXISTS auth_gen BIGINT NOT NULL DEFAULT 1") {
		t.Errorf("migration v7 missing required auth_gen column clause")
	}

	// Verify Wave 2 PR-M2 physical media_assets decoupling in v8.
	for _, mustContain := range []string{
		"ALTER COLUMN version_id DROP NOT NULL",
		"DROP CONSTRAINT IF EXISTS media_assets_version_id_fkey",
		"FOREIGN KEY (version_id) REFERENCES media_versions(id) ON DELETE SET NULL",
	} {
		if !strings.Contains(sqlV8, mustContain) {
			t.Errorf("migration v8 missing required clause %q", mustContain)
		}
	}

	// Verify Wave 3 PR-M4 dynamic cluster peer leases in v9.
	for _, mustContain := range []string{
		"CREATE TABLE IF NOT EXISTS cluster_nodes",
		"node_id           TEXT PRIMARY KEY",
		"internal_url      TEXT NOT NULL",
		"lease_until       TIMESTAMPTZ NOT NULL",
		"CREATE INDEX IF NOT EXISTS cluster_nodes_lease_until_idx",
	} {
		if !strings.Contains(sqlV9, mustContain) {
			t.Errorf("migration v9 missing required clause %q", mustContain)
		}
	}
	if nonIdempotentIdx.MatchString(sqlV9) {
		t.Errorf("migration v9 contains non-idempotent CREATE INDEX without IF NOT EXISTS")
	}

	// Verify Wave 3 PR-C3 catalog SQL parity view, tag normalization, and pg_trgm guard in v10.
	for _, mustContain := range []string{
		"v_version_playable_summary",
		"playable_segments_version_part_idx",
		"pg_trgm",
	} {
		if !strings.Contains(sqlV10, mustContain) {
			t.Errorf("migration v10 missing required clause %q", mustContain)
		}
	}
	if nonIdempotentIdx.MatchString(sqlV10) {
		t.Errorf("migration v10 contains non-idempotent CREATE INDEX without IF NOT EXISTS")
	}

	// Verify Wave 3 PR-3A safety net, user_container_rollup, and conditional ParadeDB pg_search in v11.
	for _, mustContain := range []string{
		"ADD COLUMN IF NOT EXISTS deleted_at TIMESTAMPTZ",
		"CREATE INDEX IF NOT EXISTS libraries_active_idx",
		"CREATE INDEX IF NOT EXISTS catalog_items_library_active_idx",
		"CREATE INDEX IF NOT EXISTS collections_active_idx",
		"CREATE TABLE IF NOT EXISTS playback_events",
		"CREATE INDEX IF NOT EXISTS playback_events_user_created_idx",
		"CREATE INDEX IF NOT EXISTS playback_events_item_created_idx",
		"CREATE TABLE IF NOT EXISTS audit_logs",
		"CREATE INDEX IF NOT EXISTS audit_logs_created_idx",
		"CREATE INDEX IF NOT EXISTS audit_logs_actor_created_idx",
		"CREATE TABLE IF NOT EXISTS storage_backends",
		"CREATE TABLE IF NOT EXISTS library_roots",
		"CREATE INDEX IF NOT EXISTS media_assets_orphan_gc_idx",
		"CREATE TABLE IF NOT EXISTS user_container_rollup",
		"CREATE INDEX IF NOT EXISTS user_container_rollup_lookup_idx",
		"ADD COLUMN IF NOT EXISTS search_text TEXT NOT NULL DEFAULT ''",
		"CREATE INDEX IF NOT EXISTS catalog_items_search_text_trgm_idx",
		"CREATE EXTENSION IF NOT EXISTS pg_search",
		"CREATE INDEX IF NOT EXISTS catalog_items_bm25_idx",
		"USING bm25",
	} {
		if !strings.Contains(sqlV11, mustContain) {
			t.Errorf("migration v11 missing required clause %q", mustContain)
		}
	}
	if nonIdempotentIdx.MatchString(sqlV11) {
		t.Errorf("migration v11 contains non-idempotent CREATE INDEX without IF NOT EXISTS")
	}

	// Verify Step 2 decoupled sparse container rollups and critical indexes in v12.
	for _, mustContain := range []string{
		"CREATE TABLE IF NOT EXISTS container_item_counts",
		"CREATE TABLE IF NOT EXISTS user_container_state",
		"CREATE INDEX IF NOT EXISTS user_container_state_lookup_idx",
		"DROP TABLE IF EXISTS user_container_rollup",
		"CREATE INDEX IF NOT EXISTS user_item_state_watched_recent_idx",
		"CREATE INDEX IF NOT EXISTS user_item_state_item_idx",
		"CREATE INDEX IF NOT EXISTS catalog_orderings_parent_rev_idx",
		"CREATE INDEX IF NOT EXISTS catalog_orderings_series_rev_idx",
		"CREATE INDEX IF NOT EXISTS collection_entries_item_idx",
		"CREATE INDEX IF NOT EXISTS jobs_updated_idx",
		"DROP INDEX IF EXISTS catalog_items_lib_premiere_idx",
	} {
		if !strings.Contains(sqlV12, mustContain) {
			t.Errorf("migration v12 missing required clause %q", mustContain)
		}
	}
	if nonIdempotentIdx.MatchString(sqlV12) {
		t.Errorf("migration v12 contains non-idempotent CREATE INDEX without IF NOT EXISTS")
	}

	// Verify Step 2b partial sort indexes, library_item_counts, and CJK bigram GIN index in v13.
	for _, mustContain := range []string{
		"CREATE INDEX IF NOT EXISTS catalog_items_lib_sort_active_idx",
		"CREATE INDEX IF NOT EXISTS catalog_items_lib_kind_sort_active_idx",
		"CREATE INDEX IF NOT EXISTS catalog_items_lib_added_active_idx",
		"CREATE TABLE IF NOT EXISTS library_item_counts",
		"CREATE INDEX IF NOT EXISTS catalog_items_cjk_bigrams_gin_idx",
		"goby_extract_cjk_bigrams",
	} {
		if !strings.Contains(sqlV13, mustContain) {
			t.Errorf("migration v13 missing required clause %q", mustContain)
		}
	}
	if nonIdempotentIdx.MatchString(sqlV13) {
		t.Errorf("migration v13 contains non-idempotent CREATE INDEX without IF NOT EXISTS")
	}

	// Verify Step 2c NextUp sparse container rollup columns, covering index, and triggers in v14.
	for _, mustContain := range []string{
		"ADD COLUMN IF NOT EXISTS container_kind",
		"ADD COLUMN IF NOT EXISTS last_watched_item_id",
		"ADD COLUMN IF NOT EXISTS last_watched_group_num",
		"ADD COLUMN IF NOT EXISTS last_watched_item_num",
		"ADD COLUMN IF NOT EXISTS last_watched_at",
		"CREATE INDEX IF NOT EXISTS user_container_state_nextup_idx",
		"ON user_container_state (user_id, last_watched_at DESC NULLS LAST, container_id ASC)",
		"INCLUDE (scheme, watched_count, last_watched_group_num, last_watched_item_num, last_watched_item_id)",
		"WHERE container_kind = 'series' AND watched_count > 0 AND last_watched_item_id IS NOT NULL",
		"CREATE OR REPLACE FUNCTION goby_user_container_state_ins()",
		"CREATE OR REPLACE FUNCTION goby_user_container_state_del()",
		"CREATE OR REPLACE FUNCTION goby_user_container_state_upd()",
		"CREATE TRIGGER user_item_state_container_ins_trg",
		"CREATE TRIGGER user_item_state_container_del_trg",
		"CREATE TRIGGER user_item_state_container_upd_trg",
		"ORDER BY a.user_id ASC, a.container_id ASC, a.scheme ASC",
		"ORDER BY ucs.user_id ASC, ucs.container_id ASC, ucs.scheme ASC",
	} {
		if !strings.Contains(sqlV14, mustContain) {
			t.Errorf("migration v14 missing required clause %q", mustContain)
		}
	}
	if nonIdempotentIdx.MatchString(sqlV14) {
		t.Errorf("migration v14 contains non-idempotent CREATE INDEX without IF NOT EXISTS")
	}

	// Verify Step 3b O(K) CJK bigram posting table and COLLATE "C" prefix indexes in v15.
	for _, mustContain := range []string{
		"CREATE INDEX IF NOT EXISTS catalog_items_title_lower_c_idx",
		"CREATE INDEX IF NOT EXISTS catalog_items_orig_title_lower_c_idx",
		"CREATE TABLE IF NOT EXISTS catalog_item_cjk_bigrams",
		"PRIMARY KEY (bigram, library_id, sort_title_lower, item_id) INCLUDE (kind)",
		"catalog_items_cjk_bigrams_ins_trg",
		"catalog_items_cjk_bigrams_upd_trg",
	} {
		if !strings.Contains(sqlV15, mustContain) {
			t.Errorf("migration v15 missing required clause %q", mustContain)
		}
	}

	// Verify Step 3c per-library monotonic grid_version table and triggers in v16.
	for _, mustContain := range []string{
		"CREATE TABLE IF NOT EXISTS library_grid_versions",
		"goby_library_grid_versions_ins()",
		"goby_library_grid_versions_del()",
		"goby_library_grid_versions_upd()",
		"catalog_items_grid_ver_ins_trg",
		"catalog_items_grid_ver_del_trg",
		"catalog_items_grid_ver_upd_trg",
	} {
		if !strings.Contains(sqlV16, mustContain) {
			t.Errorf("migration v16 missing required clause %q", mustContain)
		}
	}

	// Verify Step 3d ordered Home Resume partial index in v17.
	for _, mustContain := range []string{
		"CREATE INDEX IF NOT EXISTS user_item_state_resume_ordered_idx",
		"ON user_item_state (user_id, last_played_at DESC NULLS LAST, item_id DESC)",
		"WHERE position_ms > 0 AND NOT watched",
		"DROP INDEX IF EXISTS user_item_state_resume_idx",
	} {
		if !strings.Contains(sqlV17, mustContain) {
			t.Errorf("migration v17 missing required clause %q", mustContain)
		}
	}

	// Verify Step 3e ASCII token postings, genre postings/counts, and release-year covering index in v18.
	for _, mustContain := range []string{
		"CREATE TABLE IF NOT EXISTS catalog_item_search_tokens",
		"PRIMARY KEY (token, library_id, sort_title_lower, item_id) INCLUDE (kind)",
		"CREATE TABLE IF NOT EXISTS catalog_item_genres",
		"PRIMARY KEY (genre, library_id, sort_title_lower, item_id) INCLUDE (kind)",
		"CREATE TABLE IF NOT EXISTS library_genre_counts",
		"CREATE INDEX IF NOT EXISTS catalog_items_lib_year_sort_active_idx",
	} {
		if !strings.Contains(sqlV18, mustContain) {
			t.Errorf("migration v18 missing required clause %q", mustContain)
		}
	}
	// Verify v19 duplicate resume index cleanup and active-only canonical_key uniqueness.
	for _, mustContain := range []string{
		"DROP INDEX IF EXISTS user_item_state_resume_v2_idx",
		"CREATE UNIQUE INDEX IF NOT EXISTS catalog_items_lib_canonical_active_uidx",
		"ON catalog_items (library_id, canonical_key)",
		"WHERE deleted_at IS NULL",
	} {
		if !strings.Contains(sqlV19, mustContain) {
			t.Errorf("migration v19 missing required clause %q", mustContain)
		}
	}
	if nonIdempotentIdx.MatchString(sqlV15) {
		t.Errorf("migration v15 contains non-idempotent CREATE INDEX without IF NOT EXISTS")
	}
	// Verify v20 retires in-DB search tables/triggers and introduces monotonic search_seq.
	for _, mustContain := range []string{
		"DROP TABLE IF EXISTS catalog_item_cjk_bigrams",
		"DROP TABLE IF EXISTS catalog_item_search_tokens",
		"DROP TABLE IF EXISTS catalog_item_genres",
		"DROP TABLE IF EXISTS library_genre_counts",
		"DROP TABLE IF EXISTS library_grid_versions",
		"CREATE SEQUENCE IF NOT EXISTS catalog_items_search_seq_seq",
		"CREATE INDEX IF NOT EXISTS catalog_items_search_seq_idx",
	} {
		if !strings.Contains(sqlV20, mustContain) {
			t.Errorf("migration v20 missing required clause %q", mustContain)
		}
	}
	if nonIdempotentIdx.MatchString(sqlV19) {
		t.Errorf("migration v19 contains non-idempotent CREATE INDEX without IF NOT EXISTS")
	}
	// Verify v21 retires user_item_state PL/pgSQL container rollup triggers.
	for _, mustContain := range []string{
		"DROP TRIGGER IF EXISTS user_item_state_container_ins_trg ON user_item_state",
		"DROP TRIGGER IF EXISTS user_item_state_container_del_trg ON user_item_state",
		"DROP TRIGGER IF EXISTS user_item_state_container_upd_trg ON user_item_state",
		"DROP FUNCTION IF EXISTS goby_user_container_state_ins()",
		"DROP FUNCTION IF EXISTS goby_user_container_state_del()",
		"DROP FUNCTION IF EXISTS goby_user_container_state_upd()",
	} {
		if !strings.Contains(sqlV21, mustContain) {
			t.Errorf("migration v21 missing required clause %q", mustContain)
		}
	}
	if nonIdempotentIdx.MatchString(sqlV20) {
		t.Errorf("migration v20 contains non-idempotent CREATE INDEX without IF NOT EXISTS")
	}
}

func TestDefaultConfigAndPoolConfigBuilder(t *testing.T) {
	const dsn = "postgres://goby:secret@127.0.0.1:5432/goby?sslmode=disable"
	cfg := DefaultConfig(dsn)
	if cfg.DatabaseURL != dsn {
		t.Fatalf("DatabaseURL = %q, want %q", cfg.DatabaseURL, dsn)
	}
	if cfg.DirectDatabaseURL != dsn {
		t.Fatalf("DirectDatabaseURL = %q, want %q", cfg.DirectDatabaseURL, dsn)
	}
	if cfg.EffectiveDirectURL() != dsn {
		t.Fatalf("EffectiveDirectURL = %q, want %q", cfg.EffectiveDirectURL(), dsn)
	}
	if cfg.UsesDistinctDirectPool() {
		t.Fatal("default config with matching DirectDatabaseURL must not allocate a distinct direct pool")
	}
	if DefaultForegroundConns != 24 || cfg.ForegroundConns != DefaultForegroundConns {
		t.Fatalf("ForegroundConns = %d (default %d), want 24", cfg.ForegroundConns, DefaultForegroundConns)
	}
	if DefaultBackgroundConns != 12 || cfg.BackgroundConns != DefaultBackgroundConns {
		t.Fatalf("BackgroundConns = %d (default %d), want 12", cfg.BackgroundConns, DefaultBackgroundConns)
	}
	if DefaultDirectConns != 6 || cfg.DirectConns != DefaultDirectConns {
		t.Fatalf("DirectConns = %d (default %d), want 6", cfg.DirectConns, DefaultDirectConns)
	}
	if cfg.SimpleProtocol {
		t.Fatal("SimpleProtocol default must be false")
	}

	// Empty DirectDatabaseURL falls back cleanly to DatabaseURL.
	noDirect := Config{DatabaseURL: dsn}
	if noDirect.EffectiveDirectURL() != dsn {
		t.Fatalf("empty DirectDatabaseURL EffectiveDirectURL = %q, want %q", noDirect.EffectiveDirectURL(), dsn)
	}
	if noDirect.UsesDistinctDirectPool() {
		t.Fatal("empty DirectDatabaseURL must not mark distinct direct pool")
	}

	// Distinct DirectDatabaseURL (e.g. direct PostgreSQL bypassing PgBouncer) builds a
	// dedicated session-mode pool with SimpleProtocol=false even when SimpleProtocol=true.
	const pgbouncerDSN = "postgres://goby:secret@pgbouncer.internal:6432/goby?sslmode=disable"
	const directDSN = "postgres://goby:secret@pg-primary.internal:5432/goby?sslmode=disable"
	splitCfg := DefaultConfig(pgbouncerDSN)
	splitCfg.DirectDatabaseURL = directDSN
	splitCfg.SimpleProtocol = true
	if !splitCfg.UsesDistinctDirectPool() {
		t.Fatal("distinct DirectDatabaseURL must mark UsesDistinctDirectPool=true")
	}
	if splitCfg.EffectiveDirectURL() != directDSN {
		t.Fatalf("split EffectiveDirectURL = %q, want %q", splitCfg.EffectiveDirectURL(), directDSN)
	}
	directPoolCfg, err := buildDirectPoolConfig(splitCfg)
	if err != nil {
		t.Fatalf("buildDirectPoolConfig: %v", err)
	}
	if directPoolCfg.ConnConfig.Host != "pg-primary.internal" || directPoolCfg.ConnConfig.Port != 5432 {
		t.Fatalf("direct pool target = %s:%d, want pg-primary.internal:5432", directPoolCfg.ConnConfig.Host, directPoolCfg.ConnConfig.Port)
	}
	if directPoolCfg.ConnConfig.DefaultQueryExecMode != pgx.QueryExecModeCacheStatement {
		t.Fatalf("direct pool DefaultQueryExecMode = %v, want QueryExecModeCacheStatement (session mode)", directPoolCfg.ConnConfig.DefaultQueryExecMode)
	}
	if directPoolCfg.ConnConfig.RuntimeParams["application_name"] != "goby-direct" {
		t.Fatalf("direct pool application_name = %q, want goby-direct", directPoolCfg.ConnConfig.RuntimeParams["application_name"])
	}
	if directPoolCfg.MaxConns != DefaultDirectConns {
		t.Fatalf("direct pool MaxConns = %d, want %d", directPoolCfg.MaxConns, DefaultDirectConns)
	}

	// Pools.DirectPool fallback behavior and Close() nil safety.
	var nilPools *Pools
	if nilPools.DirectPool() != nil {
		t.Fatal("nil Pools.DirectPool() must return nil")
	}
	nilPools.Close()

	// Default mode uses statement caching for direct PostgreSQL 17 connections.
	cachedCfg, err := buildPoolConfig(dsn, 32, 15*time.Second, 30*time.Second, "goby-fg", false)
	if err != nil {
		t.Fatalf("buildPoolConfig(cache): %v", err)
	}
	if cachedCfg.MaxConns != 32 {
		t.Fatalf("MaxConns = %d, want 32", cachedCfg.MaxConns)
	}
	if cachedCfg.ConnConfig.DefaultQueryExecMode != pgx.QueryExecModeCacheStatement {
		t.Fatalf("DefaultQueryExecMode = %v, want QueryExecModeCacheStatement", cachedCfg.ConnConfig.DefaultQueryExecMode)
	}
	if cachedCfg.ConnConfig.RuntimeParams["application_name"] != "goby-fg" {
		t.Fatalf("application_name = %q, want goby-fg", cachedCfg.ConnConfig.RuntimeParams["application_name"])
	}
	if cachedCfg.ConnConfig.RuntimeParams["jit"] != "off" {
		t.Fatalf("jit = %q, want off", cachedCfg.ConnConfig.RuntimeParams["jit"])
	}
	if cachedCfg.ConnConfig.RuntimeParams["statement_timeout"] != "15000" {
		t.Fatalf("statement_timeout = %q, want 15000", cachedCfg.ConnConfig.RuntimeParams["statement_timeout"])
	}

	// SimpleProtocol mode enables PgBouncer transaction pooling without prepared statements.
	simpleCfg, err := buildPoolConfig(dsn, 16, 30*time.Second, 30*time.Second, "goby-bg", true)
	if err != nil {
		t.Fatalf("buildPoolConfig(simple): %v", err)
	}
	if simpleCfg.MaxConns != 16 {
		t.Fatalf("MaxConns = %d, want 16", simpleCfg.MaxConns)
	}
	if simpleCfg.ConnConfig.DefaultQueryExecMode != pgx.QueryExecModeSimpleProtocol {
		t.Fatalf("DefaultQueryExecMode = %v, want QueryExecModeSimpleProtocol", simpleCfg.ConnConfig.DefaultQueryExecMode)
	}
}
