package library

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/moooyo/goby/internal/database"
	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/metadata"
)

func metadataMigrationLegacyPool(t *testing.T) (context.Context, *pgxpool.Pool) {
	t.Helper()
	databaseURL := os.Getenv("GOBY_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("GOBY_TEST_DATABASE_URL is required for PostgreSQL integration tests")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	t.Cleanup(cancel)
	admin, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		t.Fatal("create metadata migration administrator pool")
	}
	libraryIntegrationPoolCleanup(t, admin)
	var suffix [12]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		t.Fatalf("generate metadata migration schema: %v", err)
	}
	schema := "goby_metadata_legacy_" + hex.EncodeToString(suffix[:])
	quoted := pgx.Identifier{schema}.Sanitize()
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+quoted); err != nil {
		t.Fatalf("create owned metadata migration schema: %v", err)
	}
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cleanupCancel()
		if _, err := admin.Exec(cleanupCtx, "DROP SCHEMA "+quoted+" CASCADE"); err != nil {
			t.Errorf("remove owned metadata migration schema: %v", err)
		}
	})
	config := admin.Config()
	if config.ConnConfig.RuntimeParams == nil {
		config.ConnConfig.RuntimeParams = make(map[string]string)
	}
	config.ConnConfig.RuntimeParams["search_path"] = schema
	config.MaxConns = 10
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal("create isolated metadata migration pool")
	}
	libraryIntegrationPoolCleanup(t, pool)
	directory := filepath.Join("..", "database", "migrations")
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatalf("read legacy migration fixtures: %v", err)
	}
	names := make(map[int]string)
	for _, entry := range entries {
		prefix, _, ok := strings.Cut(entry.Name(), "_")
		version, err := strconv.Atoi(prefix)
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") || !ok || err != nil || version < 1 || version > 13 {
			continue
		}
		if names[version] != "" {
			t.Fatalf("duplicate legacy migration version %d", version)
		}
		names[version] = entry.Name()
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin schema thirteen fixture: %v", err)
	}
	defer rollback(tx)
	if _, err := tx.Exec(ctx, `CREATE TABLE schema_migrations (
		version bigint PRIMARY KEY, name text NOT NULL, applied_at timestamptz NOT NULL DEFAULT now()
	)`); err != nil {
		t.Fatalf("create legacy migration history: %v", err)
	}
	for version := 1; version <= 13; version++ {
		name := names[version]
		if name == "" {
			t.Fatalf("legacy migration %d is missing", version)
		}
		contents, err := os.ReadFile(filepath.Join(directory, name))
		if err != nil {
			t.Fatalf("read migration %s: %v", name, err)
		}
		if _, err := tx.Exec(ctx, string(contents)); err != nil {
			t.Fatalf("apply legacy migration %s: %v", name, err)
		}
		if _, err := tx.Exec(ctx, "INSERT INTO schema_migrations (version, name) VALUES ($1, $2)", version, name); err != nil {
			t.Fatalf("record legacy migration %s: %v", name, err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit schema thirteen fixture: %v", err)
	}
	return ctx, pool
}

func metadataMigrationTables(t *testing.T, ctx context.Context, pool *pgxpool.Pool) []string {
	t.Helper()
	rows, err := pool.Query(ctx, "SELECT tablename FROM pg_tables WHERE schemaname = current_schema() ORDER BY tablename")
	if err != nil {
		t.Fatalf("enumerate owned legacy tables: %v", err)
	}
	defer rows.Close()
	var tables []string
	for rows.Next() {
		var table string
		if err := rows.Scan(&table); err != nil {
			t.Fatalf("read owned legacy table name: %v", err)
		}
		tables = append(tables, table)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read legacy table inventory: %v", err)
	}
	return tables
}

func metadataMigrationSnapshot(t *testing.T, ctx context.Context, pool *pgxpool.Pool, tables []string) map[string]string {
	t.Helper()
	result := make(map[string]string, len(tables))
	for _, table := range tables {
		statement := `SELECT COALESCE(jsonb_agg(to_jsonb(original) ORDER BY to_jsonb(original)::text), '[]'::jsonb)::text FROM ` + pgx.Identifier{table}.Sanitize() + " original"
		if table == "items" {
			// Source stamp caches are new derived fields; compare every old item field.
			projection := `to_jsonb(original) - ARRAY['media_operation_source_revision','media_operation_source_binding_revision']`
			statement = `SELECT COALESCE(jsonb_agg(` + projection + ` ORDER BY (` + projection + `)::text), '[]'::jsonb)::text FROM items original`
		}
		if table == "scan_jobs" {
			// Nullable task ownership is checked independently after migration.
			statement = `SELECT COALESCE(jsonb_agg(to_jsonb(original) - 'force_probe' - 'task_child_id' ORDER BY id), '[]'::jsonb)::text FROM scan_jobs original`
		}
		if table == "sessions" {
			// Device registration and local authentication add columns without
			// changing historical login data. Their defaults are checked separately.
			projection := `to_jsonb(original) - ARRAY['device_registry_id','local_auth']`
			statement = `SELECT COALESCE(jsonb_agg(` + projection + ` ORDER BY (` + projection + `)::text), '[]'::jsonb)::text FROM sessions original`
		}
		if table == "library_roots" {
			// Storage binding defaults are checked separately; compare every old field.
			statement = `SELECT COALESCE(jsonb_agg(to_jsonb(original) - 'binding_revision' - 'storage_binding' - 'bound_at' - 'bound_by'
				ORDER BY (to_jsonb(original) - 'binding_revision' - 'storage_binding' - 'bound_at' - 'bound_by')::text), '[]'::jsonb)::text FROM library_roots original`
		}
		if table == "libraries" {
			// Edit state was added after schema13; retain every original library field.
			statement = `SELECT COALESCE(jsonb_agg(to_jsonb(original) - 'revision' - 'options'
				ORDER BY (to_jsonb(original) - 'revision' - 'options')::text), '[]'::jsonb)::text FROM libraries original`
		}
		if table == "users" {
			// Exclude only columns added after schema 13. Every original field,
			// including configuration and management_revision, remains compared.
			projection := `to_jsonb(original) - ARRAY['configuration_revision','local_password_hash',
				'profile_pin_ciphertext','local_credentials_revision','local_password_failures','local_password_blocked_until']`
			statement = `SELECT COALESCE(jsonb_agg(` + projection + ` ORDER BY (` + projection + `)::text), '[]'::jsonb)::text FROM users original`
		}
		if table == "user_item_data" {
			// Only the seven schema37 columns are excluded from old user state.
			projection := `to_jsonb(original) - ARRAY['hide_from_resume','rating','likes',
				'remembered_media_source_id','remembered_media_stamp','remembered_audio_stream_index',
				'remembered_subtitle_stream_index']`
			statement = `SELECT COALESCE(jsonb_agg(` + projection + ` ORDER BY (` + projection + `)::text), '[]'::jsonb)::text FROM user_item_data original`
		}
		if table == "play_sessions" || table == "encoding_jobs" || table == "client_playback_references" {
			// New application-client columns do not change any historical field.
			statement = `SELECT COALESCE(jsonb_agg(to_jsonb(original) - 'application_client_id'
				ORDER BY (to_jsonb(original) - 'application_client_id')::text), '[]'::jsonb)::text FROM ` + pgx.Identifier{table}.Sanitize() + " original"
		}
		if table == "play_sessions" {
			// Dynamic playback is new; preserve every schema-13 session field.
			statement = `SELECT COALESCE(jsonb_agg(to_jsonb(original) - 'application_client_id' - 'is_dynamic'
				ORDER BY (to_jsonb(original) - 'application_client_id' - 'is_dynamic')::text), '[]'::jsonb)::text FROM play_sessions original`
		}
		if table == "item_entities" {
			// Music credit groups are checked independently after migration.
			statement = `SELECT COALESCE(jsonb_agg(to_jsonb(original) - 'credit_group'
				ORDER BY (to_jsonb(original) - 'credit_group')::text), '[]'::jsonb)::text FROM item_entities original`
		}
		if table == "schema_migrations" {
			statement += " WHERE version <= 13"
		}
		var snapshot string
		if err := pool.QueryRow(ctx, statement).Scan(&snapshot); err != nil {
			t.Fatalf("snapshot legacy table %s: %v", table, err)
		}
		result[table] = snapshot
	}
	return result
}

func metadataMigrationPhase3Defaults(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()
	var valid bool
	var totalEvents, initializedEvents int
	if err := pool.QueryRow(ctx, `WITH event_defaults AS (
		SELECT count(*) AS total, count(*) FILTER (WHERE name IN
			('ServerStarted','LibraryChanged','ConfigurationChanged','IntroAnalysisRequested','PreviewGenerationRequested',
			 'BackgroundPreviewGenerationRequested','AudioWaveformGenerationRequested','CreditsAnalysisRequested','SubtitleTimelineGenerationRequested',
			 'OnlineImagesRequested','LocalMetadataIngestRequested','OnlineMetadataIngestRequested','VideoSeekIngestRequested','DolbyVisionVerificationRequested','NFORecoveryRequested')
			AND sequence=0 AND lifecycle_key='' AND occurred_at IS NOT NULL) AS initialized
		FROM task_system_events
	) SELECT
		NOT EXISTS(SELECT 1 FROM libraries WHERE revision IS DISTINCT FROM 1
			OR options IS DISTINCT FROM '{"EnableLocalMetadata":true,"EnableLocalImages":true,"EnableEmbeddedArtwork":true}'::jsonb)
		AND NOT EXISTS(SELECT 1 FROM users WHERE configuration_revision IS DISTINCT FROM 1)
		AND NOT EXISTS(SELECT 1 FROM user_item_data WHERE hide_from_resume IS DISTINCT FROM false
			OR rating IS NOT NULL OR likes IS NOT NULL OR remembered_media_source_id IS DISTINCT FROM ''
			OR remembered_media_stamp IS DISTINCT FROM '' OR remembered_audio_stream_index IS NOT NULL
			OR remembered_subtitle_stream_index IS NOT NULL)
		AND NOT EXISTS(SELECT 1 FROM display_preferences)
		AND NOT EXISTS(SELECT 1 FROM artwork_state)
		AND NOT EXISTS(SELECT 1 FROM artwork_images)
		AND NOT EXISTS(SELECT 1 FROM entity_user_data)
		AND NOT EXISTS(SELECT 1 FROM task_triggers WHERE system_event IS NOT NULL OR last_event_sequence IS DISTINCT FROM 0)
		AND (SELECT total=15 AND initialized=15 FROM event_defaults)
		AND NOT EXISTS(SELECT 1 FROM task_system_event_receipts),
		(SELECT total FROM event_defaults), (SELECT initialized FROM event_defaults)`).Scan(&valid, &totalEvents, &initializedEvents); err != nil || !valid {
		t.Fatalf("metadata migration inferred phase 3 library, preference, artwork, or event state: valid=%t total_events=%d initialized_events=%d error=%v",
			valid, totalEvents, initializedEvents, err)
	}
	if err := pool.QueryRow(ctx, `SELECT
		pg_get_serial_sequence('artwork_state','id')::regclass='artwork_state_id_seq'::regclass
		AND EXISTS(SELECT 1 FROM pg_attribute WHERE attrelid='artwork_state'::regclass
			AND attname='id' AND attidentity='a' AND NOT attisdropped)
		AND EXISTS(SELECT 1 FROM pg_sequence WHERE seqrelid='artwork_state_id_seq'::regclass
			AND seqtypid='bigint'::regtype AND seqstart=1 AND seqincrement=1 AND seqmin=1
			AND seqmax=9223372036854775807 AND seqcache=1 AND NOT seqcycle)
		AND last_value=1 AND log_cnt=0 AND NOT is_called
		FROM artwork_state_id_seq`).Scan(&valid); err != nil || !valid {
		t.Fatalf("metadata migration changed the unused managed-artwork identity default: %v", err)
	}
}

func metadataMigrationPlaybackCompatibilityDefaults(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()
	var valid bool
	if err := pool.QueryRow(ctx, `SELECT
		NOT EXISTS(SELECT 1 FROM users WHERE local_password_hash IS NOT NULL
			OR profile_pin_ciphertext IS NOT NULL OR local_credentials_revision IS DISTINCT FROM 1
			OR local_password_failures IS DISTINCT FROM 0 OR local_password_blocked_until IS NOT NULL)
		AND NOT EXISTS(SELECT 1 FROM sessions WHERE local_auth IS DISTINCT FROM false)
		AND NOT EXISTS(SELECT 1 FROM item_intro_state)
		AND NOT EXISTS(SELECT 1 FROM item_credits_state)
		AND NOT EXISTS(SELECT 1 FROM media_operations)
		AND NOT EXISTS(SELECT 1 FROM media_operation_cues)
		AND NOT EXISTS(SELECT 1 FROM item_owned_subtitles)
		AND NOT EXISTS(SELECT 1 FROM item_embedded_artwork)`).Scan(&valid); err != nil || !valid {
		t.Fatalf("metadata migration inferred credentials, playback overrides, media jobs, or derivatives: %v", err)
	}
}

func metadataMigrationEpisodeRosterDefaults(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()
	var valid bool
	if err := pool.QueryRow(ctx, `SELECT
		NOT EXISTS(SELECT 1 FROM series_episode_rosters)
		AND NOT EXISTS(SELECT 1 FROM episode_roster_imports)
		AND NOT EXISTS(SELECT 1 FROM expected_episodes)`).Scan(&valid); err != nil || !valid {
		t.Fatalf("metadata migration inferred episode roster authority, source history, or expected facts: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT
		NOT EXISTS(SELECT 1 FROM managed_settings WHERE runtime_overrides IS DISTINCT FROM
		'{"Network":null,"Hardware":null,"Threads":null,"H264":null,"HEVC":null,"SoftwareToneMapping":null,"VulkanToneMapping":null}'::jsonb)
		AND (SELECT count(*) FROM notification_transport)=1
		AND EXISTS(SELECT 1 FROM notification_transport WHERE id=1 AND revision=1 AND NOT enabled AND endpoint=''
			AND allowed_networks='{}'::text[] AND credential_ciphertext IS NULL AND credential_generation=1)
		AND (SELECT count(*) FROM notification_journal_state)=1
		AND EXISTS(SELECT 1 FROM notification_journal_state WHERE id=1 AND sequence=0)
		AND NOT EXISTS(SELECT 1 FROM notification_registrations) AND NOT EXISTS(SELECT 1 FROM notification_source_events)
		AND NOT EXISTS(SELECT 1 FROM notification_deliveries)`).Scan(&valid); err != nil || !valid {
		t.Fatalf("metadata migration inferred runtime overrides or external notification work: %v", err)
	}
}

func metadataMigrationItem(t *testing.T, ctx context.Context, pool *pgxpool.Pool, itemID string, legacy bool) Item {
	t.Helper()
	columns := itemColumns
	if legacy {
		// Schema 13 has neither source-bound marker table. Their historical
		// values are absent; retain typed slots for the current Item decoder.
		columns = strings.Replace(columns, itemIntroColumn, "NULL::jsonb", 1)
		columns = strings.Replace(columns, itemCreditsColumn, "NULL::jsonb", 1)
		columns = strings.ReplaceAll(columns, itemProjectedMetadataColumn, "i.local_metadata")
		columns = strings.ReplaceAll(columns, itemMetadataColumn, "i.local_metadata")
		// Schema 13 has only legacy associations. Keep the current scan shape
		// while supplying their known group-zero semantics without reading the
		// column introduced by migration 25.
		columns = strings.ReplaceAll(columns, "association.credit_group", "0")
		// The historical catalog predates permanent theme classification. Supply
		// its original ordinary-child and ordinary-ancestor semantics without
		// querying the tables introduced by migrations 26 and 27.
		for _, alias := range []string{"child", "parent", "tv_parent", "tv_series"} {
			columns = strings.ReplaceAll(columns, ordinaryItemSQL(alias), "true")
		}
		if strings.Contains(columns, "item_metadata_state") || strings.Contains(columns, "item_intro_state") || strings.Contains(columns, "item_credits_state") {
			t.Fatal("legacy projection still depends on a later metadata or marker table")
		}
		if strings.Contains(columns, "theme_reserved_paths") || strings.Contains(columns, "item_theme_resources") ||
			strings.Contains(columns, "extra_reserved_paths") || strings.Contains(columns, "item_extra_resources") {
			t.Fatal("legacy projection still depends on auxiliary classification tables")
		}
	}
	item, err := scanItem(pool.QueryRow(ctx, "SELECT "+columns+" FROM items i WHERE id = $1", itemID))
	if err != nil {
		t.Fatalf("read unchanged legacy item projection: %v", err)
	}
	return item
}

func TestMetadataMigrationFromThirteenPreservesEveryExistingTableAndProjection(t *testing.T) {
	published, err := database.EmbeddedMigrations()
	if err != nil || len(published) == 0 {
		t.Fatalf("read published migration inventory: %v", err)
	}
	latestVersion := published[len(published)-1].Version
	ctx, pool := metadataMigrationLegacyPool(t)
	actor := metadataEditTestActor(t, ctx, pool, "legacy-metadata-administrator")
	if _, err := pool.Exec(ctx, "UPDATE users SET management_revision = 9007199254740993 WHERE id = $1", actor.User.ID); err != nil {
		t.Fatalf("seed exact large management revision before migration: %v", err)
	}
	allowedRoot := t.TempDir()
	mediaPath := libraryIntegrationFile(t, allowedRoot, "Legacy.mp4", "video:legacy-metadata")
	nfo := `<movie><title>Legacy Movie</title><sorttitle>legacy sort</sorttitle><plot>Legacy overview.</plot><year>2018</year><genre>Legacy Genre</genre></movie>`
	libraryIntegrationFile(t, allowedRoot, "Legacy.nfo", nfo)
	digest := sha256.Sum256([]byte(nfo))
	const libraryID, rootID = "metadata-legacy-library", "metadata-legacy-root"
	if _, err := pool.Exec(ctx, "INSERT INTO libraries (id, name, collection_type) VALUES ($1, 'Legacy metadata library', 'mixed')", libraryID); err != nil {
		t.Fatalf("insert legacy library: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO library_roots (id, library_id, path, allowed_path, relative_path)
		VALUES ($1, $2, $3, $3, '.')`, rootID, libraryID, allowedRoot); err != nil {
		t.Fatalf("insert legacy root: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO items (id, library_id, name, sort_name, type, is_folder)
		VALUES ($1, $1, 'Legacy metadata library', 'legacy metadata library', 'CollectionFolder', true)`, libraryID); err != nil {
		t.Fatalf("insert legacy collection folder: %v", err)
	}
	stamp := time.Date(2025, time.January, 2, 3, 4, 5, 0, time.UTC)
	info := libraryMediaFixture([]byte("video:legacy-metadata"))
	info.DurationTicks = 600 * media.TicksPerSecond
	info.Streams = append(info.Streams, media.Stream{Index: 42, Codec: "subrip", CodecType: "subtitle", Language: "eng", Title: "Legacy external subtitle", IsExternal: true, IsTextSubtitleStream: true})
	encodedMedia, err := json.Marshal(info)
	if err != nil {
		t.Fatalf("encode legacy technical media: %v", err)
	}
	type fixture struct {
		id, name, sortName, kind, parent string
		folder                           bool
		index, parentIndex               int
		source                           []byte
	}
	fixtures := []fixture{
		{id: "metadata-legacy-series", name: "Legacy Series", sortName: "legacy series", kind: "Series", parent: libraryID, folder: true},
		{id: "metadata-legacy-season", name: "Legacy Season", sortName: "legacy season", kind: "Season", parent: "metadata-legacy-series", folder: true, index: 1,
			source: []byte(`{"Kind":"season","Name":"Legacy Season","IndexNumber":null,"Genres":null,"People":null}`)},
		{id: "metadata-legacy-movie", name: "Legacy Movie", sortName: "legacy sort", kind: "Movie", parent: libraryID,
			source: []byte(`{"Kind":"movie","Name":"Legacy Movie","SortName":"legacy sort","Overview":"Legacy overview.","ProductionYear":2018,"ProviderIDs":{"Imdb":"tt1234"},"Genres":["Legacy Genre"],"Tags":null,"Studios":["Legacy Studio"],"People":[{"Name":"Legacy Actor","Role":"Lead","Type":"Actor","SortOrder":0,"OpaqueCredit":{"Id":9007199254740993}}],"InternalExtension":{"LargeInteger":9007199254740993,"NullValue":null}}`)},
		{id: "metadata-legacy-episode", name: "Legacy Episode", sortName: "legacy episode", kind: "Episode", parent: "metadata-legacy-season", index: 2, parentIndex: 1,
			source: []byte(`{"Kind":"episodedetails","Name":"Legacy Episode","IndexNumber":2,"ParentIndexNumber":1,"Genres":null,"Tags":[],"Studios":null,"People":null,"ProviderIDs":null,"OpaqueEpisode":[1,null,"keep"]}`)},
		{id: "metadata-legacy-sql-null", name: "Legacy SQL Null", sortName: "legacy sql null", kind: "Video", parent: libraryID},
		{id: "metadata-legacy-json-null", name: "Legacy JSON Null", sortName: "legacy json null", kind: "Video", parent: libraryID, source: []byte(`null`)},
		{id: "metadata-legacy-array", name: "Legacy Array", sortName: "legacy array", kind: "Video", parent: libraryID, source: []byte(`[{"Opaque":9007199254740993},null]`)},
		{id: "metadata-legacy-scalar", name: "Legacy Scalar", sortName: "legacy scalar", kind: "Video", parent: libraryID, source: []byte(`9007199254740993`)},
	}
	for _, item := range fixtures {
		path := filepath.Join(allowedRoot, item.id)
		if item.id == "metadata-legacy-movie" {
			path = mediaPath
		}
		var mediaValue []byte
		if !item.folder {
			mediaValue = encodedMedia
		}
		if _, err := pool.Exec(ctx, `INSERT INTO items
			(id, library_id, root_id, parent_id, name, sort_name, type, path, relative_path, overview,
			 is_folder, index_number, parent_index_number, media, file_identity, file_size, modified_at,
			 local_metadata, local_metadata_hash, local_metadata_path)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $1, 'Legacy overview.', $9, $10, $11, $12,
			 'legacy-file-identity', 21, $13, $14, $15, 'Legacy.nfo')`,
			item.id, libraryID, rootID, item.parent, item.name, item.sortName, item.kind, path,
			item.folder, item.index, item.parentIndex, mediaValue, stamp, item.source, hex.EncodeToString(digest[:])); err != nil {
			t.Fatalf("insert legacy metadata item %s: %v", item.id, err)
		}
		if _, err := pool.Exec(ctx, "SELECT sync_catalog_item_entities($1, $2::jsonb)", item.id, item.source); err != nil {
			t.Fatalf("seed legacy metadata entities: %v", err)
		}
	}
	if _, err := pool.Exec(ctx, `INSERT INTO item_images
		(item_id, root_id, image_type, image_index, relative_path, file_identity, source_hash, file_size, modified_at, width, height, mime_type)
		VALUES ('metadata-legacy-movie', $1, 'Primary', 0, 'poster.png', 'legacy-image', repeat('b',64), 128, $2, 320, 180, 'image/png')`, rootID, stamp); err != nil {
		t.Fatalf("seed existing image association: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO item_subtitles
		(item_id, root_id, stream_index, relative_path, file_identity, source_hash, file_size, modified_at,
		 change_time_ns, codec, language, title, is_default, mime_type)
		VALUES ('metadata-legacy-movie', $1, 42, 'Legacy.en.srt', 'legacy-subtitle', repeat('c',64), 32,
		 $2, 1, 'srt', 'eng', 'Legacy external subtitle', true, 'application/x-subrip')`, rootID, stamp); err != nil {
		t.Fatalf("seed existing subtitle association: %v", err)
	}
	userDataSeed(t, ctx, pool, actor.User.ID, UserData{ItemID: "metadata-legacy-movie", PlaybackPositionTicks: 150 * media.TicksPerSecond, PlayCount: 7, IsFavorite: true, LastPlayedDate: &stamp})
	if version, err := database.SchemaVersion(ctx, pool); err != nil || version != 13 {
		t.Fatalf("metadata migration did not start from schema thirteen: version = %d, error = %v", version, err)
	}
	tables := metadataMigrationTables(t, ctx, pool)
	before := metadataMigrationSnapshot(t, ctx, pool, tables)
	projectionIDs := []string{"metadata-legacy-movie", "metadata-legacy-episode", "metadata-legacy-season", "metadata-legacy-series", "metadata-legacy-sql-null", "metadata-legacy-json-null"}
	projections := make(map[string]Item, len(projectionIDs))
	for _, id := range projectionIDs {
		projections[id] = metadataMigrationItem(t, ctx, pool, id, true)
	}
	if err := database.Migrate(ctx, pool); err != nil {
		t.Fatalf("upgrade administrator metadata state: %v", err)
	}
	if version, err := database.SchemaVersion(ctx, pool); err != nil || version != latestVersion {
		t.Fatalf("metadata migration version = %d, want %d, error = %v", version, latestVersion, err)
	}
	assertOldTables := func() {
		t.Helper()
		after := metadataMigrationSnapshot(t, ctx, pool, tables)
		for _, table := range tables {
			if after[table] != before[table] {
				t.Errorf("metadata migration rewrote existing table %s", table)
			}
		}
		var boundRoots int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM library_roots WHERE binding_revision IS DISTINCT FROM 1
			OR storage_binding IS NOT NULL OR bound_at IS NOT NULL OR bound_by IS NOT NULL`).Scan(&boundRoots); err != nil || boundRoots != 0 {
			t.Errorf("metadata migration changed historical root binding defaults: count=%d error=%v", boundRoots, err)
		}
		var taskLinkedScans int
		if err := pool.QueryRow(ctx, "SELECT count(*) FROM scan_jobs WHERE task_child_id IS NOT NULL").Scan(&taskLinkedScans); err != nil || taskLinkedScans != 0 {
			t.Errorf("metadata migration attached historical scans to task children: count=%d error=%v", taskLinkedScans, err)
		}
		var dynamicSessions int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM play_sessions WHERE is_dynamic IS DISTINCT FROM false`).Scan(&dynamicSessions); err != nil || dynamicSessions != 0 {
			t.Errorf("metadata migration marked historical playback sessions as dynamic: count=%d error=%v", dynamicSessions, err)
		}
		var activityCount int
		if err := pool.QueryRow(ctx, "SELECT count(*) FROM activity_entries").Scan(&activityCount); err != nil || activityCount != 0 {
			t.Errorf("metadata migration backfilled historical state into activity entries: count=%d error=%v", activityCount, err)
		}
		var userSettingsCount int
		if err := pool.QueryRow(ctx, "SELECT count(*) FROM user_settings").Scan(&userSettingsCount); err != nil || userSettingsCount != 0 {
			t.Errorf("metadata migration populated user settings: count=%d error=%v", userSettingsCount, err)
		}
		var musicSourceCount, groupedCreditCount int
		if err := pool.QueryRow(ctx, `SELECT
			(SELECT count(*) FROM item_metadata_state WHERE music_source IS DISTINCT FROM '{}'::jsonb),
			(SELECT count(*) FROM item_entities WHERE credit_group IS DISTINCT FROM 0)`).Scan(&musicSourceCount, &groupedCreditCount); err != nil || musicSourceCount != 0 || groupedCreditCount != 0 {
			t.Errorf("metadata migration populated historical music sources or grouped credits: sources=%d credits=%d error=%v", musicSourceCount, groupedCreditCount, err)
		}
		var onlineMetadata int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM item_metadata_state
			WHERE online_source IS DISTINCT FROM '{}'::jsonb OR online_type IS DISTINCT FROM '' OR online_base IS NOT NULL`).Scan(&onlineMetadata); err != nil || onlineMetadata != 0 {
			t.Errorf("metadata migration populated online source facts for historical rows: count=%d error=%v", onlineMetadata, err)
		}
		metadataMigrationPhase3Defaults(t, ctx, pool)
		metadataMigrationPlaybackCompatibilityDefaults(t, ctx, pool)
		metadataMigrationEpisodeRosterDefaults(t, ctx, pool)
	}
	assertOldTables()
	for _, id := range projectionIDs {
		want := projections[id]
		if want.Type == "Series" && want.IsFolder {
			// Schema 73 deliberately adds the default to the public projection.
			var values metadata.Metadata
			if want.Metadata != nil {
				values = *want.Metadata
			}
			values.DisplayOrder = "Aired"
			want.Metadata = &values
		}
		if item := metadataMigrationItem(t, ctx, pool, id, false); !reflect.DeepEqual(item, want) {
			t.Errorf("metadata migration changed the legacy catalog projection for %s", id)
		}
	}
	var states, missing, changedProjection, incomplete int
	if err := pool.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM item_metadata_state),
		(SELECT count(*) FROM items i LEFT JOIN item_metadata_state s ON s.item_id = i.id WHERE s.item_id IS NULL),
		(SELECT count(*) FROM items i JOIN item_metadata_state s ON s.item_id = i.id WHERE s.effective IS DISTINCT FROM i.local_metadata),
		(SELECT count(*) FROM items i JOIN item_metadata_state s ON s.item_id = i.id WHERE
			jsonb_typeof(s.automatic) IS DISTINCT FROM 'object' OR s.automatic->>'Name' IS DISTINCT FROM i.name
			OR s.automatic->>'SortName' IS DISTINCT FROM i.sort_name OR s.automatic->>'Overview' IS DISTINCT FROM i.overview
			OR jsonb_typeof(s.automatic->'ProviderIDs') IS DISTINCT FROM 'object'
			OR jsonb_typeof(s.automatic->'Genres') IS DISTINCT FROM 'array' OR jsonb_typeof(s.automatic->'Tags') IS DISTINCT FROM 'array'
			OR jsonb_typeof(s.automatic->'Studios') IS DISTINCT FROM 'array' OR jsonb_typeof(s.automatic->'People') IS DISTINCT FROM 'array')`).Scan(&states, &missing, &changedProjection, &incomplete); err != nil {
		t.Fatalf("inspect metadata state backfill: %v", err)
	}
	if states != len(fixtures)+1 || missing != 0 || changedProjection != 0 || incomplete != 0 {
		t.Errorf("metadata backfill lost source semantics: states = %d, missing = %d, changed effective = %d, incomplete automatic = %d", states, missing, changedProjection, incomplete)
	}
	var managementRevision, opaqueNumber string
	if err := pool.QueryRow(ctx, "SELECT management_revision::text FROM users WHERE id = $1", actor.User.ID).Scan(&managementRevision); err != nil || managementRevision != "9007199254740993" {
		t.Errorf("migration changed the exact management revision: revision = %q, error = %v", managementRevision, err)
	}
	if err := pool.QueryRow(ctx, "SELECT automatic #>> '{InternalExtension,LargeInteger}' FROM item_metadata_state WHERE item_id = 'metadata-legacy-movie'").Scan(&opaqueNumber); err != nil || opaqueNumber != "9007199254740993" {
		t.Errorf("automatic backfill lost opaque integer precision: value = %q, error = %v", opaqueNumber, err)
	}
	newTables := metadataMigrationTables(t, ctx, pool)
	var additions []string
	oldNames := make(map[string]bool, len(tables))
	for _, table := range tables {
		oldNames[table] = true
	}
	for _, table := range newTables {
		if !oldNames[table] {
			additions = append(additions, table)
		}
	}
	sort.Strings(additions)
	taskTables := []string{"task_definitions", "task_occurrences", "task_run_children", "task_run_requests", "task_runs", "task_triggers"}
	expectedAdditions := append([]string{"activity_entries", "application_key_clients", "application_key_devices", "application_keys", "devices", "extra_reserved_paths", "item_extra_resources", "item_metadata_state", "item_theme_resources", "managed_settings"}, taskTables...)
	expectedAdditions = append(expectedAdditions, "theme_owner_ids", "theme_reserved_paths", "user_settings")
	expectedAdditions = append(expectedAdditions, "media_collections", "media_collection_entries", "media_collection_shares",
		"item_provider_sources", "item_provider_images", "item_subtitle_provider_sources", "media_deletion_operations")
	expectedAdditions = append(expectedAdditions, "display_preferences", "artwork_state", "artwork_images", "entity_user_data",
		"task_system_events", "task_system_event_receipts", "item_intro_state")
	expectedAdditions = append(expectedAdditions, "media_operations", "media_operation_cues", "item_owned_subtitles", "item_embedded_artwork")
	expectedAdditions = append(expectedAdditions, "series_episode_rosters", "episode_roster_imports", "expected_episodes")
	expectedAdditions = append(expectedAdditions, "notification_transport", "notification_journal_state", "notification_registrations", "notification_source_events", "notification_deliveries")
	analysisTables := []string{"analysis_settings", "analysis_run_profiles", "analysis_work", "analysis_work_sources", "analysis_feature_cache",
		"analysis_detections", "analysis_detection_sources", "analysis_intro_decisions", "analysis_intro_audit", "analysis_preview_state", "analysis_previews",
		"analysis_credits_detections", "analysis_credits_detection_sources"}
	expectedAdditions = append(expectedAdditions, analysisTables...)
	derivedTables := []string{"item_credits_state", "item_bitmap_subtitles", "item_background_preview_settings",
		"background_preview_queue", "background_preview_requests", "audio_waveform_queue", "audio_waveform_requests",
		"subtitle_timeline_queue", "subtitle_timeline_requests", "dolby_vision_verifications"}
	expectedAdditions = append(expectedAdditions, "background_preview_settings")
	expectedAdditions = append(expectedAdditions, derivedTables...)
	expectedAdditions = append(expectedAdditions, "local_metadata_ingest", "video_seek_ingest", "backup_policy", "backup_policy_runs", "backup_publication_receipts",
		"admin_notification_destinations", "admin_notification_deliveries", "provider_configuration", "server_policy_settings",
		"series_display_orders", "series_display_order_entries", "user_activity", "local_nfo_recovery_sources", "local_nfo_recovery_work",
		"scan_pending_targets", "audio_timing_ingest", "task_event_scope_cursors", "task_event_library_scopes")
	sort.Strings(expectedAdditions)
	if !reflect.DeepEqual(additions, expectedAdditions) {
		t.Errorf("metadata migration created unexpected tables: %+v", additions)
	}
	// Migration creates task storage; this fixture never initializes a registry.
	for _, table := range taskTables {
		var count int
		if err := pool.QueryRow(ctx, "SELECT count(*) FROM "+pgx.Identifier{table}.Sanitize()).Scan(&count); err != nil || count != 0 {
			t.Errorf("metadata migration populated task table %s without registry initialization: count=%d error=%v", table, count, err)
		}
	}
	// Analysis admission is explicit. Upgrading an old catalog creates only
	// its independent default profile, never inferred jobs, evidence or cache.
	for _, table := range analysisTables {
		if table == "analysis_settings" {
			continue
		}
		var count int
		if err := pool.QueryRow(ctx, "SELECT count(*) FROM "+pgx.Identifier{table}.Sanitize()).Scan(&count); err != nil || count != 0 {
			t.Errorf("metadata migration populated analysis table %s without admission: count=%d error=%v", table, count, err)
		}
	}
	// Later derived-media features retain the same explicit-admission boundary.
	for _, table := range derivedTables {
		var count int
		if err := pool.QueryRow(ctx, "SELECT count(*) FROM "+pgx.Identifier{table}.Sanitize()).Scan(&count); err != nil || count != 0 {
			t.Errorf("metadata migration populated derived-media table %s without admission: count=%d error=%v", table, count, err)
		}
	}
	var analysisDefaults bool
	if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM analysis_settings)=1 AND EXISTS(
		SELECT 1 FROM analysis_settings WHERE id=1 AND revision=1 AND publication_epoch=1 AND auto_publish_intros
		AND preview_interval_seconds=10 AND preview_quality=80 AND max_source_bytes=137438953472
		AND max_item_runtime_seconds=1200 AND feature_cache_max_bytes=134217728
		AND intro_skipper_options='{"AnalysisPercent":25,"AnalysisLengthLimit":10,"MinimumIntroDuration":15,"MaximumIntroDuration":120,"MaximumFingerprintPointDifferences":6,"MaximumTimeSkip":3.5,"InvertedIndexShift":2}'::jsonb)`).Scan(&analysisDefaults); err != nil || !analysisDefaults {
		t.Errorf("metadata migration did not preserve the independent initial analysis profile: defaults=%v error=%v", analysisDefaults, err)
	}
	var backgroundDefaults bool
	if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM background_preview_settings)=1 AND EXISTS(
		SELECT 1 FROM background_preview_settings WHERE id=1 AND revision=1 AND duration_seconds=25
		AND max_width=1280 AND video_bitrate=1500000 AND max_item_runtime_seconds=1200 AND updated_at IS NOT NULL)`).
		Scan(&backgroundDefaults); err != nil || !backgroundDefaults {
		t.Errorf("metadata migration did not initialize the independent background-preview profile: defaults=%v error=%v", backgroundDefaults, err)
	}
	var keys, clients int
	if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM application_keys),
		(SELECT count(*) FROM application_key_clients)`).Scan(&keys, &clients); err != nil || keys != 0 || clients != 0 {
		t.Errorf("metadata upgrade created application credentials or clients: keys=%d clients=%d error=%v", keys, clients, err)
	}
	prober := &libraryFixtureProber{}
	store, err := New(pool, prober, []string{allowedRoot})
	if err != nil {
		t.Fatalf("open migrated metadata catalog: %v", err)
	}
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := store.Close(cleanupCtx); err != nil {
			t.Errorf("close migrated metadata catalog: %v", err)
		}
	})
	for _, item := range fixtures {
		detail := metadataEditTestDetail(t, ctx, store, actor, item.id)
		if detail.Automatic.Name != item.name || detail.Automatic.SortName != item.sortName || detail.Effective.Name != item.name || detail.Revision != "1" || len(detail.Overrides) != 0 || len(detail.LockedValues) != 0 {
			t.Errorf("automatic administrator view requires a rescan or changed legacy values: %+v", detail)
		}
	}
	if err := database.Migrate(ctx, pool); err != nil {
		t.Fatalf("repeat metadata migration: %v", err)
	}
	assertOldTables()
	if calls := len(prober.calls()); calls != 0 {
		t.Errorf("metadata migration or startup probed media %d times", calls)
	}
}
