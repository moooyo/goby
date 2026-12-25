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
	if len(migrations) == 0 {
		t.Fatal("expected an embedded baseline migration")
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
		"media_streams", "media_attachments", "media_markers",
		"user_item_state_watched_recent_idx",
		"collections_active_idx", "media_assets_lib_rel_path_c_idx",
		"catalog_orderings_parent_rev_idx", "catalog_orderings_series_rev_idx",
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
		"users", "user_library_grants", "auth_sessions", "deleted_user_tombstones",
		"libraries",
		"catalog_items", "catalog_orderings", "catalog_container_counts", "catalog_item_external_ids",
		"media_versions", "media_assets", "playable_segments",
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
		"CREATE INDEX IF NOT EXISTS deleted_user_tombstones_expires_idx",
		"WHERE active_playback_id > 0 AND last_played_at IS NOT NULL;",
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
		"streams               JSONB NOT NULL DEFAULT '[]'::jsonb",
		"attachments           JSONB NOT NULL DEFAULT '[]'::jsonb",
		"markers               JSONB NOT NULL DEFAULT '[]'::jsonb",
		"CREATE INDEX IF NOT EXISTS collection_entries_item_idx",
		"CREATE INDEX IF NOT EXISTS catalog_items_genres_gin_idx",
		"CREATE INDEX IF NOT EXISTS catalog_items_tags_gin_idx",
		"CREATE INDEX IF NOT EXISTS catalog_items_lib_video_summary_idx",
		"CREATE INDEX IF NOT EXISTS catalog_items_search_updated_at_idx",
		"CREATE INDEX IF NOT EXISTS catalog_items_metadata_scrape_pending_idx",
		"CREATE INDEX IF NOT EXISTS media_assets_local_ingest_pending_idx",
		"primary_video_codec           TEXT NOT NULL DEFAULT ''",
		"max_video_height              INTEGER NOT NULL DEFAULT 0",
		"has_hdr                       BOOLEAN NOT NULL DEFAULT FALSE",
		"metadata_scrape_pending       BOOLEAN NOT NULL DEFAULT FALSE",
		"local_ingest_revision      BIGINT NOT NULL DEFAULT 0",
		"local_ingest_attempts      INTEGER NOT NULL DEFAULT 0",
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
		"search_updated_at             TIMESTAMPTZ NOT NULL DEFAULT now()",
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

	var videoRangesSQL, v12SQL, v13SQL string
	for _, m := range migrations {
		switch m.Name {
		case "0004_catalog_video_ranges.sql":
			videoRangesSQL = m.SQL
		case "0005_v12_perf_indexes_and_ingest.sql":
			v12SQL = m.SQL
		case "0006_v13_perf_and_revocation_tombstones.sql":
			if m.Version != 6 {
				t.Errorf("0006 migration version = %d, want 6", m.Version)
			}
			v13SQL = m.SQL
		}
	}
	if videoRangesSQL == "" {
		t.Fatal("missing embedded migration 0004_catalog_video_ranges.sql")
	}
	for _, clause := range []string{
		"ADD COLUMN IF NOT EXISTS has_hlg BOOLEAN NOT NULL DEFAULT FALSE",
		"ADD COLUMN IF NOT EXISTS has_dolby_vision BOOLEAN NOT NULL DEFAULT FALSE",
		"UPDATE catalog_items ci",
	} {
		if !strings.Contains(videoRangesSQL, clause) {
			t.Errorf("0004_catalog_video_ranges.sql missing required clause %q", clause)
		}
	}
	if v12SQL == "" {
		t.Fatal("missing embedded migration 0005_v12_perf_indexes_and_ingest.sql")
	}
	for _, clause := range []string{
		"ADD COLUMN IF NOT EXISTS local_ingest_hints JSONB",
		"user_container_state_last_watched_item_idx",
		"media_versions_primary_asset_idx",
		"user_library_grants_library_idx",
		"user_item_state_last_stopped_idx",
		"user_item_state_last_played_idx",
		"collection_shares_user_idx",
		"INCLUDE (metadata_scrape_next_retry_at)",
		"INCLUDE (local_ingest_next_retry_at)",
		"ON jobs (kind, priority ASC, run_after ASC, id ASC)",
		"jobs_running_key_idx",
	} {
		if !strings.Contains(v12SQL, clause) {
			t.Errorf("0005_v12_perf_indexes_and_ingest.sql missing required clause %q", clause)
		}
	}
	if nonIdempotentIdx.MatchString(v12SQL) {
		t.Errorf("0005_v12_perf_indexes_and_ingest.sql contains non-idempotent CREATE INDEX without IF NOT EXISTS")
	}

	if v13SQL == "" {
		t.Fatal("missing embedded migration 0006_v13_perf_and_revocation_tombstones.sql")
	}
	for _, clause := range []string{
		"DROP INDEX IF EXISTS user_item_state_last_played_idx;",
		"CREATE INDEX IF NOT EXISTS user_item_state_last_played_idx",
		"ON user_item_state (user_id, last_played_at DESC NULLS LAST)",
		"WHERE active_playback_id > 0 AND last_played_at IS NOT NULL;",
		"CREATE TABLE IF NOT EXISTS deleted_user_tombstones",
		"user_id    BIGINT      PRIMARY KEY",
		"expires_at TIMESTAMPTZ NOT NULL",
		"CREATE INDEX IF NOT EXISTS deleted_user_tombstones_expires_idx",
		"ON deleted_user_tombstones (expires_at);",
	} {
		if !strings.Contains(v13SQL, clause) {
			t.Errorf("0006_v13_perf_and_revocation_tombstones.sql missing required clause %q", clause)
		}
	}
	if nonIdempotentIdx.MatchString(v13SQL) {
		t.Errorf("0006_v13_perf_and_revocation_tombstones.sql contains non-idempotent CREATE INDEX without IF NOT EXISTS")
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

func TestAssetJSONBCodecsAndMerge(t *testing.T) {
	// Empty fast paths.
	if s, err := EncodeAssetStreams(nil); err != nil || s != "[]" {
		t.Fatalf("EncodeAssetStreams(nil) = (%q, %v)", s, err)
	}
	if dec, err := DecodeAssetStreams([]byte("[]")); err != nil || len(dec) != 0 {
		t.Fatalf("DecodeAssetStreams([]) = (%+v, %v)", dec, err)
	}
	if dec, err := DecodeAssetAttachments([]byte("null")); err != nil || len(dec) != 0 {
		t.Fatalf("DecodeAssetAttachments(null) = (%+v, %v)", dec, err)
	}
	if dec, err := DecodeAssetMarkers(nil); err != nil || len(dec) != 0 {
		t.Fatalf("DecodeAssetMarkers(nil) = (%+v, %v)", dec, err)
	}

	// Streams: deduplication (last-write-wins), StreamIndex ASC sorting, and full field round-trip.
	rawStreams := []AssetStreamJSON{
		{
			StreamIndex: 2, Kind: "subtitle", Codec: "ass", Language: "eng", Title: "Signs",
			IsDefault: true, IsForced: true, IsExternal: true, BlobKey: "sub-key",
		},
		{
			StreamIndex: 0, Kind: "video", Codec: "h264", Width: 1280, Height: 720,
		},
		{
			StreamIndex: 0, Kind: "video", Codec: "hevc", Profile: "Main 10", CodecLevel: 153,
			BitDepth: 10, Chroma: "4:2:0", Width: 3840, Height: 2160, BitrateBPS: 25_000_000,
			FrameRate: 23.976, IsInterlaced: false, ColorSpace: "bt2020nc", ColorTransfer: "smpte2084",
			DVProfile: 8, DVBLCompatID: 1, IsDefault: true,
		},
		{
			StreamIndex: 1, Kind: "audio", Codec: "eac3", Channels: 6, ChannelLayout: "5.1(side)",
			SampleRate: 48000, Language: "jpn", Title: "Original", IsDefault: true,
		},
	}
	encStreams, err := EncodeAssetStreams(rawStreams)
	if err != nil {
		t.Fatalf("EncodeAssetStreams: %v", err)
	}
	decStreams, err := DecodeAssetStreams([]byte(encStreams))
	if err != nil {
		t.Fatalf("DecodeAssetStreams: %v", err)
	}
	if len(decStreams) != 3 {
		t.Fatalf("len(decStreams) = %d, want 3", len(decStreams))
	}
	if decStreams[0].StreamIndex != 0 || decStreams[0].Codec != "hevc" || decStreams[0].DVProfile != 8 || decStreams[0].DVBLCompatID != 1 || decStreams[0].CodecLevel != 153 || decStreams[0].BitrateBPS != 25_000_000 {
		t.Fatalf("unexpected decoded video stream: %+v", decStreams[0])
	}
	if decStreams[1].StreamIndex != 1 || decStreams[1].ChannelLayout != "5.1(side)" || decStreams[1].SampleRate != 48000 {
		t.Fatalf("unexpected decoded audio stream: %+v", decStreams[1])
	}
	if decStreams[2].StreamIndex != 2 || !decStreams[2].IsExternal || decStreams[2].BlobKey != "sub-key" {
		t.Fatalf("unexpected decoded subtitle stream: %+v", decStreams[2])
	}

	// Attachments: default mime_type, deduplication by filename, Filename ASC sorting.
	decAtts, err := DecodeAssetAttachments([]byte(`[{"filename":"z.ttf","blob_key":"b2"},{"filename":"a.ttf","blob_key":"b1"}]`))
	if err != nil {
		t.Fatalf("DecodeAssetAttachments: %v", err)
	}
	if len(decAtts) != 2 || decAtts[0].Filename != "a.ttf" || decAtts[0].MimeType != "application/octet-stream" {
		t.Fatalf("unexpected decoded attachments: %+v", decAtts)
	}
	encAtts, err := EncodeAssetAttachments([]AssetAttachmentJSON{
		{Filename: "font.ttf", BlobKey: "old"},
		{Filename: "font.ttf", MimeType: "font/ttf", BlobKey: "new"},
		{Filename: "aaa.otf", MimeType: "font/otf", BlobKey: "k0"},
	})
	if err != nil {
		t.Fatalf("EncodeAssetAttachments: %v", err)
	}
	decAtts, err = DecodeAssetAttachments([]byte(encAtts))
	if err != nil || len(decAtts) != 2 || decAtts[0].Filename != "aaa.otf" || decAtts[1].BlobKey != "new" || decAtts[1].MimeType != "font/ttf" {
		t.Fatalf("round-trip attachments = (%+v, %v)", decAtts, err)
	}

	// Markers: validation, default source, MergeContainerMarkers preserving manual non-chapter markers.
	if err := ValidateAssetMarker(AssetMarkerJSON{Kind: "bad", StartMS: 0, EndMS: 10}); err == nil {
		t.Fatal("expected error for invalid marker kind")
	}
	if err := ValidateAssetMarker(AssetMarkerJSON{Kind: "intro", StartMS: 100, EndMS: 50}); err == nil {
		t.Fatal("expected error for end_ms < start_ms")
	}
	existing := []AssetMarkerJSON{
		{Kind: "intro", StartMS: 0, EndMS: 45_000, Title: "Manual Intro", Source: "manual"},
		{Kind: "chapter", StartMS: 0, EndMS: 30_000, Title: "Stale Chapter", Source: "container"},
		{Kind: "recap", StartMS: 5_000, EndMS: 15_000, Title: "Recap", Source: "auto_detect"},
	}
	incoming := []AssetMarkerJSON{
		{Kind: "chapter", StartMS: 0, EndMS: 90_000, Title: "Opening", Source: "container"},
		{Kind: "intro", StartMS: 0, EndMS: 90_000, Title: "Opening", Source: "container"},
		{Kind: "chapter", StartMS: 90_000, EndMS: 200_000, Title: "Main", Source: "container"},
		{Kind: "credits", StartMS: 200_000, EndMS: 260_000, Title: "End Credits", Source: "container"},
	}
	merged := MergeContainerMarkers(existing, incoming)
	encMarkers, err := EncodeAssetMarkers(merged)
	if err != nil {
		t.Fatalf("EncodeAssetMarkers: %v", err)
	}
	decMarkers, err := DecodeAssetMarkers([]byte(encMarkers))
	if err != nil {
		t.Fatalf("DecodeAssetMarkers: %v", err)
	}
	if len(decMarkers) != 5 {
		t.Fatalf("len(decMarkers) = %d, want 5: %+v", len(decMarkers), decMarkers)
	}
	// At start_ms=0: chapter then intro (manual preserved).
	if decMarkers[0].Kind != "chapter" || decMarkers[0].EndMS != 90_000 || decMarkers[0].Source != "container" {
		t.Fatalf("marker[0] = %+v, want replaced container chapter", decMarkers[0])
	}
	if decMarkers[1].Kind != "intro" || decMarkers[1].EndMS != 45_000 || decMarkers[1].Source != "manual" || decMarkers[1].Title != "Manual Intro" {
		t.Fatalf("marker[1] = %+v, want preserved manual intro", decMarkers[1])
	}
	if decMarkers[2].Kind != "recap" || decMarkers[2].Source != "auto_detect" {
		t.Fatalf("marker[2] = %+v, want preserved recap", decMarkers[2])
	}
	if decMarkers[4].Kind != "credits" || decMarkers[4].Source != "container" {
		t.Fatalf("marker[4] = %+v, want promoted container credits", decMarkers[4])
	}

	// Empty-chapter reprobe must strip ALL container markers (chapters + promoted intro/credits)
	// while preserving manual and auto_detect markers.
	stripped := MergeContainerMarkers(decMarkers, nil)
	if len(stripped) != 2 || stripped[0].Source != "manual" || stripped[1].Source != "auto_detect" {
		t.Fatalf("MergeContainerMarkers(decMarkers, nil) = %+v, want only manual + auto_detect", stripped)
	}
}
