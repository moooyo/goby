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
	if len(migrations) != 1 {
		t.Fatalf("expected 1 squashed baseline migration, got %d", len(migrations))
	}
	baseline := migrations[0]
	if baseline.Version != 1 {
		t.Fatalf("expected baseline version 1, got %d", baseline.Version)
	}
	if baseline.Name != "0001_baseline.sql" {
		t.Fatalf("unexpected baseline migration name %q", baseline.Name)
	}
	sql := baseline.SQL

	// Verify clean-room and Wave 1 retired-artifact invariants.
	for _, forbidden := range []string{
		"ticks", "EnableAllFolders", "is_hidden", "notification_journal_state",
		"auth_epoch", "catalog_epoch", "UNLOGGED",
		"search_text", "cjk_bigrams", "pg_trgm", "pg_search", "bm25",
		"user_container_rollup", "library_grid_versions",
		"catalog_item_search_tokens", "catalog_item_cjk_bigrams",
		"catalog_item_genres", "library_genre_counts",
		"goby_user_container_state_ins", "user_item_state_resume_v2_idx",
	} {
		if strings.Contains(sql, forbidden) {
			t.Errorf("baseline schema contains forbidden legacy or retired token %q", forbidden)
		}
	}

	re := regexp.MustCompile(`CREATE TABLE IF NOT EXISTS ([a-z_]+)`)
	matches := re.FindAllStringSubmatch(sql, -1)
	tables := make(map[string]bool, len(matches))
	for _, m := range matches {
		tables[m[1]] = true
	}

	required := []string{
		"goby_schema_migrations",
		"users", "user_library_grants", "auth_sessions", "revocations",
		"libraries", "storage_backends", "library_roots",
		"catalog_items", "catalog_orderings", "catalog_item_external_ids", "library_item_counts", "search_outbox",
		"media_versions", "media_assets", "playable_segments", "media_streams", "media_attachments", "media_markers",
		"collections", "collection_entries", "collection_shares",
		"catalog_metadata", "entities", "item_entities",
		"user_item_state", "container_item_counts", "user_container_state",
		"jobs", "cluster_events", "cluster_nodes", "compute_workers",
		"playback_events", "audit_logs",
	}
	for _, tbl := range required {
		if !tables[tbl] {
			t.Errorf("missing required baseline table %q", tbl)
		}
	}

	// Verify surviving columns, constraints, indexes, view, sequence, and triggers.
	for _, mustContain := range []string{
		"auth_gen            BIGINT NOT NULL DEFAULT 1",
		"CREATE INDEX IF NOT EXISTS auth_sessions_expires_idx",
		"CREATE INDEX IF NOT EXISTS libraries_active_idx",
		"CREATE SEQUENCE IF NOT EXISTS catalog_items_search_seq_seq",
		"search_seq       BIGINT NOT NULL DEFAULT nextval('catalog_items_search_seq_seq')",
		"CREATE UNIQUE INDEX IF NOT EXISTS catalog_items_lib_canonical_active_uidx",
		"CREATE INDEX IF NOT EXISTS catalog_items_library_active_idx",
		"CREATE INDEX IF NOT EXISTS catalog_items_lib_sort_active_idx",
		"CREATE INDEX IF NOT EXISTS catalog_items_lib_kind_sort_active_idx",
		"CREATE INDEX IF NOT EXISTS catalog_items_lib_added_active_idx",
		"CREATE INDEX IF NOT EXISTS catalog_items_lib_added_all_active_idx",
		"CREATE INDEX IF NOT EXISTS catalog_items_lib_premiere_year_idx",
		"CREATE INDEX IF NOT EXISTS catalog_items_lib_rating_active_idx",
		"CREATE INDEX IF NOT EXISTS catalog_items_search_seq_idx",
		"CREATE INDEX IF NOT EXISTS catalog_orderings_parent_rev_idx",
		"CREATE INDEX IF NOT EXISTS catalog_orderings_series_rev_idx",
		"CREATE INDEX IF NOT EXISTS catalog_item_external_ids_lookup_idx",
		"CREATE UNIQUE INDEX IF NOT EXISTS media_versions_item_label_uidx",
		"version_id     BIGINT REFERENCES media_versions(id) ON DELETE SET NULL",
		"sidecar_digest TEXT NOT NULL DEFAULT ''",
		"index_blob_key TEXT NOT NULL DEFAULT ''",
		"index_version  SMALLINT NOT NULL DEFAULT 0",
		"CREATE INDEX IF NOT EXISTS media_assets_version_active_idx",
		"CREATE INDEX IF NOT EXISTS media_assets_orphan_gc_idx",
		"CREATE INDEX IF NOT EXISTS playable_segments_asset_idx",
		"CREATE INDEX IF NOT EXISTS playable_segments_version_part_idx",
		"bitrate_bps    BIGINT NOT NULL DEFAULT 0 CHECK (bitrate_bps >= 0)",
		"frame_rate     REAL NOT NULL DEFAULT 0 CHECK (frame_rate >= 0)",
		"is_interlaced  BOOLEAN NOT NULL DEFAULT FALSE",
		"codec_level    INTEGER NOT NULL DEFAULT 0",
		"CREATE INDEX IF NOT EXISTS media_streams_video_codec_height_idx",
		"CREATE INDEX IF NOT EXISTS collections_active_idx",
		"CREATE INDEX IF NOT EXISTS collection_entries_item_idx",
		"CREATE INDEX IF NOT EXISTS catalog_metadata_genres_gin_idx",
		"CREATE INDEX IF NOT EXISTS catalog_metadata_tags_gin_idx",
		"position_updated_at TIMESTAMPTZ",
		"watched_updated_at  TIMESTAMPTZ",
		"favorite_updated_at TIMESTAMPTZ",
		"CREATE INDEX IF NOT EXISTS user_item_state_resume_ordered_idx",
		"CREATE INDEX IF NOT EXISTS user_item_state_watched_recent_idx",
		"CREATE INDEX IF NOT EXISTS user_item_state_item_idx",
		"CREATE INDEX IF NOT EXISTS user_container_state_lookup_idx",
		"CREATE INDEX IF NOT EXISTS user_container_state_nextup_idx",
		"CREATE UNIQUE INDEX IF NOT EXISTS jobs_queued_dedup_idx",
		"CREATE INDEX IF NOT EXISTS jobs_claim_kind_idx",
		"CREATE INDEX IF NOT EXISTS jobs_expired_lease_idx",
		"CREATE INDEX IF NOT EXISTS jobs_finished_updated_idx",
		"CREATE INDEX IF NOT EXISTS jobs_updated_idx",
		"CREATE INDEX IF NOT EXISTS cluster_events_created_idx",
		"CREATE INDEX IF NOT EXISTS cluster_nodes_lease_until_idx",
		"CREATE INDEX IF NOT EXISTS playback_events_user_created_idx",
		"CREATE INDEX IF NOT EXISTS playback_events_item_created_idx",
		"CREATE INDEX IF NOT EXISTS audit_logs_created_idx",
		"CREATE INDEX IF NOT EXISTS audit_logs_actor_created_idx",
		"CREATE OR REPLACE VIEW v_version_playable_summary AS",
		"CREATE TRIGGER catalog_metadata_normalize_tags_trg",
		"CREATE TRIGGER users_normalize_blocked_tags_trg",
		"CREATE TRIGGER catalog_items_lib_counts_ins_trg",
		"CREATE TRIGGER catalog_items_lib_counts_del_trg",
		"CREATE TRIGGER catalog_items_lib_counts_upd_trg",
		"CREATE TRIGGER catalog_items_bump_search_seq_trg",
		"CREATE TRIGGER catalog_metadata_bump_search_seq_trg",
		"CREATE INDEX IF NOT EXISTS search_outbox_created_at_idx",
		"CREATE INDEX IF NOT EXISTS search_outbox_txid_seq_idx",
		"CREATE TRIGGER catalog_items_search_outbox_ins_trg",
		"CREATE TRIGGER catalog_items_search_outbox_upd_trg",
		"CREATE TRIGGER catalog_items_search_outbox_del_trg",
		"CREATE TRIGGER catalog_metadata_search_outbox_ins_trg",
		"CREATE TRIGGER media_versions_search_outbox_upd_trg",
		"CREATE TRIGGER media_assets_search_outbox_upd_trg",
		"CREATE TRIGGER media_streams_search_outbox_ins_trg",
		"CREATE TRIGGER item_entities_search_outbox_ins_trg",
		"CREATE TRIGGER entities_search_outbox_upd_trg",
		"CREATE TRIGGER libraries_search_outbox_del_trg",
		"CREATE TRIGGER libraries_search_outbox_upd_trg",
	} {
		if !strings.Contains(sql, mustContain) {
			t.Errorf("baseline schema missing required clause %q", mustContain)
		}
	}
	if strings.Contains(sql, "canonical_key    TEXT UNIQUE") || strings.Contains(sql, "UNIQUE (library_id, canonical_key)") {
		t.Error("catalog_items.canonical_key must use active-only partial unique index, not unconditional UNIQUE")
	}

	nonIdempotentIdx := regexp.MustCompile(`CREATE\s+(?:UNIQUE\s+)?INDEX\s+[^I]`)
	if nonIdempotentIdx.MatchString(sql) {
		t.Errorf("baseline schema contains non-idempotent CREATE INDEX without IF NOT EXISTS")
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
