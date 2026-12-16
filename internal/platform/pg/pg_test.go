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

	// Verify clean-room and Wave 1/Wave 2 retired-artifact invariants.
	for _, forbidden := range []string{
		"ticks", "EnableAllFolders", "is_hidden", "notification_journal_state",
		"auth_epoch", "catalog_epoch", "UNLOGGED",
		"search_text", "cjk_bigrams", "pg_trgm", "pg_search", "bm25",
		"user_container_rollup", "library_grid_versions",
		"catalog_item_search_tokens", "catalog_item_cjk_bigrams",
		"catalog_item_genres", "library_genre_counts",
		"library_item_counts", "container_item_counts",
		"goby_user_container_state_ins", "user_item_state_resume_v2_idx",
		"v_version_playable_summary", "media_assets_version_idx",
		"media_assets_version_active_idx", "media_assets_orphan_gc_idx",
		"catalog_metadata", "jobs_claim_idx", "playable_segments_version_part_idx",
		"media_streams_video_codec_height_idx", "user_item_state_watched_recent_idx",
		"collections_active_idx", "media_assets_lib_rel_path_c_idx",
		"catalog_orderings_parent_rev_idx", "catalog_orderings_series_rev_idx",
		"catalog_items_search_updated_at_idx",
		"CREATE TRIGGER", "CREATE OR REPLACE FUNCTION", "CREATE FUNCTION",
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
		"users", "user_library_grants", "auth_sessions",
		"libraries",
		"catalog_items", "catalog_orderings", "catalog_container_counts", "catalog_item_external_ids",
		"media_versions", "media_assets", "playable_segments", "media_streams", "media_attachments", "media_markers",
		"collections", "collection_entries", "collection_shares",
		"entities", "item_entities",
		"user_item_state", "user_container_state",
		"jobs",
		"playback_events", "audit_logs", "custom_blobs",
	}
	for _, tbl := range required {
		if !tables[tbl] {
			t.Errorf("missing required baseline table %q", tbl)
		}
	}

	// Verify surviving columns, constraints, indexes, view, sequence, and triggers.
	for _, mustContain := range []string{
		"auth_gen            BIGINT NOT NULL DEFAULT 1",
		"CREATE INDEX IF NOT EXISTS users_auth_nondefault_idx",
		"CREATE INDEX IF NOT EXISTS auth_sessions_expires_idx",
		"CREATE INDEX IF NOT EXISTS libraries_active_idx",
		"CREATE UNIQUE INDEX IF NOT EXISTS catalog_items_lib_canonical_active_uidx",
		"CREATE INDEX IF NOT EXISTS catalog_items_library_active_idx",
		"CREATE INDEX IF NOT EXISTS catalog_items_lib_sort_active_idx",
		"CREATE INDEX IF NOT EXISTS catalog_items_lib_kind_sort_active_idx",
		"CREATE INDEX IF NOT EXISTS catalog_items_lib_added_all_active_idx",
		"CREATE INDEX IF NOT EXISTS catalog_items_lib_premiere_year_idx\n    ON catalog_items (library_id, premiere_date DESC NULLS LAST, release_year DESC NULLS LAST, id DESC)\n    WHERE deleted_at IS NULL;",
		"CREATE INDEX IF NOT EXISTS catalog_items_lib_rating_active_idx",
		"CREATE INDEX IF NOT EXISTS catalog_items_leaf_active_idx",
		"ON catalog_orderings (parent_id, scheme, group_num, item_num, item_id);",
		"ON catalog_orderings (series_id, scheme, group_num, item_num, item_id);",
		"CREATE INDEX IF NOT EXISTS catalog_item_external_ids_lookup_idx",
		"rel_path       TEXT COLLATE \"C\" NOT NULL,",
		"CREATE UNIQUE INDEX IF NOT EXISTS media_versions_item_label_uidx",
		"primary_asset_id     BIGINT REFERENCES media_assets(id) ON DELETE SET NULL",
		"sidecar_digest TEXT NOT NULL DEFAULT ''",
		"CREATE INDEX IF NOT EXISTS playable_segments_asset_idx",
		"bitrate_bps    BIGINT NOT NULL DEFAULT 0 CHECK (bitrate_bps >= 0)",
		"frame_rate     REAL NOT NULL DEFAULT 0 CHECK (frame_rate >= 0)",
		"is_interlaced  BOOLEAN NOT NULL DEFAULT FALSE",
		"codec_level    INTEGER NOT NULL DEFAULT 0",
		"CREATE INDEX IF NOT EXISTS collection_entries_item_idx",
		"CREATE INDEX IF NOT EXISTS catalog_items_genres_gin_idx",
		"CREATE INDEX IF NOT EXISTS catalog_items_tags_gin_idx",
		"CREATE INDEX IF NOT EXISTS catalog_items_lib_video_summary_idx",
		"CREATE INDEX IF NOT EXISTS media_assets_local_ingest_pending_idx",
		"primary_video_codec TEXT NOT NULL DEFAULT ''",
		"max_video_height    INTEGER NOT NULL DEFAULT 0",
		"has_hdr             BOOLEAN NOT NULL DEFAULT FALSE",
		"local_ingest_revision BIGINT NOT NULL DEFAULT 0",
		"in_progress         BOOLEAN GENERATED ALWAYS AS (position_ms > 0 AND NOT watched) STORED",
		"position_updated_at TIMESTAMPTZ",
		"watched_updated_at  TIMESTAMPTZ",
		"favorite_updated_at TIMESTAMPTZ",
		"CREATE INDEX IF NOT EXISTS user_item_state_resume_ordered_idx",
		"CREATE INDEX IF NOT EXISTS user_item_state_item_idx",
		"CREATE INDEX IF NOT EXISTS user_container_state_lookup_idx",
		"CREATE INDEX IF NOT EXISTS user_container_state_nextup_idx",
		"CREATE UNIQUE INDEX IF NOT EXISTS jobs_queued_dedup_idx",
		"CREATE INDEX IF NOT EXISTS jobs_claim_kind_idx",
		"CREATE INDEX IF NOT EXISTS jobs_expired_lease_idx",
		"CREATE INDEX IF NOT EXISTS jobs_finished_updated_idx",
		"CREATE INDEX IF NOT EXISTS jobs_updated_idx",
		"CREATE INDEX IF NOT EXISTS playback_events_user_created_idx",
		"CREATE INDEX IF NOT EXISTS playback_events_item_created_idx",
		"CREATE INDEX IF NOT EXISTS audit_logs_created_idx",
		"CREATE INDEX IF NOT EXISTS audit_logs_actor_created_idx",
		"WITH (fillfactor = 80)",
		"WITH (fillfactor = 85)",
		"search_updated_at   TIMESTAMPTZ NOT NULL DEFAULT now()",
		"active_playback_id  BIGINT NOT NULL DEFAULT 0",
		"last_playback_id    BIGINT NOT NULL DEFAULT 0",
		"CREATE INDEX IF NOT EXISTS playback_events_created_idx",
	} {
		if !strings.Contains(sql, mustContain) {
			t.Errorf("baseline schema missing required clause %q", mustContain)
		}
	}
	if strings.Contains(sql, "canonical_key    TEXT UNIQUE") || strings.Contains(sql, "UNIQUE (library_id, canonical_key)") {
		t.Error("catalog_items.canonical_key must use active-only partial unique index, not unconditional UNIQUE")
	}
	if ciStart := strings.Index(sql, "CREATE TABLE IF NOT EXISTS catalog_items ("); ciStart >= 0 {
		if ciEnd := strings.Index(sql[ciStart:], ");"); ciEnd > 0 {
			if strings.Contains(sql[ciStart:ciStart+ciEnd], "external_ids") {
				t.Error("catalog_items must not duplicate external_ids JSONB; catalog_item_external_ids is the single source of truth")
			}
		}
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
	if DefaultForegroundConns != 24 || cfg.ForegroundConns != DefaultForegroundConns {
		t.Fatalf("ForegroundConns = %d (default %d), want 24", cfg.ForegroundConns, DefaultForegroundConns)
	}
	if DefaultBackgroundConns != 12 || cfg.BackgroundConns != DefaultBackgroundConns {
		t.Fatalf("BackgroundConns = %d (default %d), want 12", cfg.BackgroundConns, DefaultBackgroundConns)
	}
	if cfg.SimpleProtocol {
		t.Fatal("SimpleProtocol default must be false")
	}

	var nilPools *Pools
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
