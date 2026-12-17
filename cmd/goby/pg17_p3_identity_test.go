package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	adminapi "github.com/moooyo/goby/internal/api/admin"
	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/ingest"
	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/core/metadata"
	"github.com/moooyo/goby/internal/kernel/metacodec"
	"github.com/moooyo/goby/internal/kernel/probe"
	"github.com/moooyo/goby/internal/platform/pg"
	"github.com/moooyo/goby/internal/platform/storage"
	"github.com/moooyo/goby/internal/testutil"
)

type pg17StaticProber struct{}

func (pg17StaticProber) Probe(_ context.Context, _ storage.Backend, _ string) (probe.AssetFacts, error) {
	return probe.AssetFacts{
		Container:   "mp4",
		DurationMS:  4000,
		ProbeSource: probe.SourceRust,
		Streams: []probe.StreamFacts{
			{Index: 0, Kind: probe.KindVideo, Codec: "h264", Width: 1920, Height: 1080, IsDefault: true},
		},
	}, nil
}

// TestPG17PlayableSegmentsAndIdentityGraph verifies P3-2 end-to-end against real PostgreSQL 17:
//  1. Idempotent migrations v1..v4 (playable_segments + catalog_item_external_ids).
//  2. Multi-episode S01E01-E02.mp4 ingest -> 2 episode items, 1 physical media_assets row,
//     2 non-overlapping playable_segments slices, and playable asset hydration on BOTH episodes.
//  3. External-ID normalization & lookup via catalog_item_external_ids.
//  4. Transactional lossless POST /admin/v1/items/merge (versions, user_item_state, collections, external IDs, CQRS).
//  5. Transactional lossless POST /admin/v1/items/{id}/split (new item, default version preservation, copied playstates).
//  6. Event-driven POST /admin/v1/webhooks/ingest (native, Radarr, Sonarr file deltas).
func TestPG17PlayableSegmentsAndIdentityGraph(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	// 1. Open isolated DB and verify migrations v1..v4 run idempotently twice.
	pool, dbURL := testutil.OpenCleanRoomDBURL(t)
	if err := pg.Migrate(ctx, pool); err != nil {
		t.Fatalf("second idempotent pg.Migrate: %v", err)
	}

	var maxVer int
	if err := pool.QueryRow(ctx, `SELECT MAX(version) FROM goby_schema_migrations`).Scan(&maxVer); err != nil {
		t.Fatalf("query max migration version: %v", err)
	}
	if maxVer < 1 {
		t.Fatalf("expected migration version >= 1, got %d", maxVer)
	}

	// Prepare local synthetic media directories (strictly local temp dirs, never NAS).
	tvRoot := t.TempDir()
	movieRoot := t.TempDir()
	blobDir := t.TempDir()

	seasonDir := filepath.Join(tvRoot, "Arcane", "Season 01")
	if err := os.MkdirAll(seasonDir, 0o755); err != nil {
		t.Fatalf("mkdir tv season dir: %v", err)
	}
	mp4Bytes := buildSyntheticMP4(t)
	multiEpFile := filepath.Join(seasonDir, "Arcane.S01E01-E02.mp4")
	if err := os.WriteFile(multiEpFile, mp4Bytes, 0o644); err != nil {
		t.Fatalf("write multi-episode fixture: %v", err)
	}

	// Create TV and Movie libraries in PG.
	var tvLibID, movieLibID int64
	if err := pool.QueryRow(ctx, `
		INSERT INTO libraries (name, kind, storage_uri)
		VALUES ('TV Shows', 'tv', $1)
		RETURNING id`, tvRoot).Scan(&tvLibID); err != nil {
		t.Fatalf("insert tv library: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO libraries (name, kind, storage_uri)
		VALUES ('Movies', 'movie', $1)
		RETURNING id`, movieRoot).Scan(&movieLibID); err != nil {
		t.Fatalf("insert movie library: %v", err)
	}

	// 2. Scan synthetic multi-episode S01E01-E02.mp4 with real ingest.Scanner + ingest.PGRepository.
	tvBackend, err := storage.NewPOSIXBackend(tvRoot)
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}
	defer func() { _ = tvBackend.Close() }()

	ingestRepo := ingest.NewPGRepository(pool)
	scanner := ingest.NewScanner(ingestRepo, nil, pg17StaticProber{}, ingest.ScannerConfig{Workers: 2, BatchSize: 16, SyncProbe: true})
	scanStats, err := scanner.ScanLibrary(ctx, ingest.LibraryTarget{
		LibraryID: tvLibID,
		Kind:      ingest.LibraryKindTV,
		Backend:   tvBackend,
	})
	if err != nil {
		t.Fatalf("ScanLibrary multi-episode: %v", err)
	}
	if scanStats.Upserted != 1 {
		t.Fatalf("scanStats.Upserted = %d, want 1", scanStats.Upserted)
	}

	// Verify 2 independent episode items, 1 physical media_assets row, 2 playable_segments slices.
	rows, err := pool.Query(ctx, `
		SELECT id, canonical_key, title
		FROM catalog_items
		WHERE library_id = $1 AND kind = 'episode'
		ORDER BY canonical_key ASC`, tvLibID)
	if err != nil {
		t.Fatalf("query episode items: %v", err)
	}
	type epRow struct {
		id    int64
		key   string
		title string
	}
	var episodes []epRow
	for rows.Next() {
		var er epRow
		if err := rows.Scan(&er.id, &er.key, &er.title); err != nil {
			rows.Close()
			t.Fatalf("scan episode: %v", err)
		}
		episodes = append(episodes, er)
	}
	rows.Close()
	if len(episodes) != 2 {
		t.Fatalf("expected 2 episode items for S01E01-E02, got %d (%+v)", len(episodes), episodes)
	}

	var assetCount, segCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM media_assets WHERE library_id = $1`, tvLibID).Scan(&assetCount); err != nil {
		t.Fatalf("count media_assets: %v", err)
	}
	if assetCount != 1 {
		t.Fatalf("expected 1 physical media_assets row, got %d", assetCount)
	}
	if err := pool.QueryRow(ctx, `
		SELECT count(*)
		FROM playable_segments ps
		JOIN media_assets ma ON ma.id = ps.asset_id
		WHERE ma.library_id = $1`, tvLibID).Scan(&segCount); err != nil {
		t.Fatalf("count playable_segments: %v", err)
	}
	if segCount != 2 {
		t.Fatalf("expected 2 playable_segments rows, got %d", segCount)
	}

	// Verify BOTH episodes hydrate playable assets and non-overlapping segments via catalog.Service.GetDetail.
	catRepo := catalog.NewPGRepository(pool)
	catSvc := catalog.NewService(catRepo)
	if err := catSvc.RefreshLibrary(ctx, tvLibID); err != nil {
		t.Fatalf("RefreshLibrary(tv): %v", err)
	}
	allAccess := catalog.UserAccess{UserID: 1, AllLibraries: true}
	ep1Detail, err := catSvc.GetDetail(ctx, allAccess, episodes[0].id)
	if err != nil {
		t.Fatalf("GetDetail ep1: %v", err)
	}
	ep2Detail, err := catSvc.GetDetail(ctx, allAccess, episodes[1].id)
	if err != nil {
		t.Fatalf("GetDetail ep2: %v", err)
	}
	if len(ep1Detail.Versions) != 1 || len(ep1Detail.Versions[0].Assets) != 1 || len(ep1Detail.Versions[0].Segments) != 1 {
		t.Fatalf("ep1 missing hydrated asset/segment: %+v", ep1Detail.Versions)
	}
	if len(ep2Detail.Versions) != 1 || len(ep2Detail.Versions[0].Assets) != 1 || len(ep2Detail.Versions[0].Segments) != 1 {
		t.Fatalf("ep2 missing hydrated shared asset/segment: %+v", ep2Detail.Versions)
	}
	if ep1Detail.Versions[0].Assets[0].ID != ep2Detail.Versions[0].Assets[0].ID {
		t.Fatalf("expected both episodes to reference shared physical asset_id: ep1=%d ep2=%d",
			ep1Detail.Versions[0].Assets[0].ID, ep2Detail.Versions[0].Assets[0].ID)
	}
	seg1 := ep1Detail.Versions[0].Segments[0]
	seg2 := ep2Detail.Versions[0].Segments[0]
	if seg1.StartMS != 0 || seg1.EndMS <= seg1.StartMS || seg2.StartMS != seg1.EndMS || seg2.EndMS <= seg2.StartMS {
		t.Fatalf("expected contiguous non-overlapping segments, got seg1=%+v seg2=%+v", seg1, seg2)
	}

	// 3. Seed duplicate movie items + distinct watch states + collection entry + external IDs.
	movieDir1 := filepath.Join(movieRoot, "Blade Runner (1982)")
	movieDir2 := filepath.Join(movieRoot, "Blade Runner Duplicate (1982)")
	_ = os.MkdirAll(movieDir1, 0o755)
	_ = os.MkdirAll(movieDir2, 0o755)
	_ = os.WriteFile(filepath.Join(movieDir1, "Blade Runner (1982).mp4"), mp4Bytes, 0o644)
	_ = os.WriteFile(filepath.Join(movieDir2, "Blade Runner Duplicate (1982).mp4"), mp4Bytes, 0o644)

	movieBackend, err := storage.NewPOSIXBackend(movieRoot)
	if err != nil {
		t.Fatalf("NewPOSIXBackend movies: %v", err)
	}
	defer func() { _ = movieBackend.Close() }()
	if _, err := scanner.ScanLibrary(ctx, ingest.LibraryTarget{
		LibraryID: movieLibID,
		Kind:      ingest.LibraryKindMovie,
		Backend:   movieBackend,
	}); err != nil {
		t.Fatalf("ScanLibrary movies: %v", err)
	}

	var targetMovieID, sourceMovieID int64
	if err := pool.QueryRow(ctx, `SELECT id FROM catalog_items WHERE library_id = $1 AND title = 'Blade Runner'`, movieLibID).Scan(&targetMovieID); err != nil {
		t.Fatalf("query target movie: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT id FROM catalog_items WHERE library_id = $1 AND title = 'Blade Runner Duplicate'`, movieLibID).Scan(&sourceMovieID); err != nil {
		t.Fatalf("query source movie: %v", err)
	}

	// Sync external IDs via metadata.PGRepository.Save and verify FindItemsByExternalID.
	metaRepo := metadata.NewPGRepository(pool)
	if _, err := metaRepo.Save(ctx, targetMovieID, metacodec.CanonicalMetadata{
		Version:     1,
		Title:       "Blade Runner",
		ExternalIDs: map[string]string{"TMDB": "78"},
	}, nil); err != nil {
		t.Fatalf("save target metadata: %v", err)
	}
	if _, err := metaRepo.Save(ctx, sourceMovieID, metacodec.CanonicalMetadata{
		Version:     1,
		Title:       "Blade Runner Duplicate",
		ExternalIDs: map[string]string{"TMDB": "78", "IMDb": "tt0083658"},
	}, nil); err != nil {
		t.Fatalf("save source metadata: %v", err)
	}
	extMatches, err := catSvc.FindItemsByExternalID(ctx, movieLibID, "tmdb", "78")
	if err != nil {
		t.Fatalf("FindItemsByExternalID: %v", err)
	}
	if len(extMatches) != 2 {
		t.Fatalf("expected 2 items for tmdb=78, got %v", extMatches)
	}

	// Create admin user + viewer user, seed watch states and a collection entry on sourceMovieID.
	adminHash, _ := bcrypt.GenerateFromPassword([]byte("admin-pass-123"), bcrypt.MinCost)
	var adminUserID, viewerUserID int64
	if err := pool.QueryRow(ctx, `
		INSERT INTO users (username, password_hash, role)
		VALUES ('p3admin', $1, 'admin')
		RETURNING id`, string(adminHash)).Scan(&adminUserID); err != nil {
		t.Fatalf("insert admin user: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO users (username, password_hash, role)
		VALUES ('p3viewer', $1, 'user')
		RETURNING id`, string(adminHash)).Scan(&viewerUserID); err != nil {
		t.Fatalf("insert viewer user: %v", err)
	}
	_, _ = pool.Exec(ctx, `INSERT INTO user_library_grants (user_id, library_id) VALUES ($1, $2), ($1, $3)`, viewerUserID, tvLibID, movieLibID)

	tOlder := time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC)
	tNewer := time.Date(2026, 2, 20, 18, 30, 0, 0, time.UTC)
	// Viewer watched target earlier (watched=true, play_count=1) and partially watched source more recently (favorite=true, pos=45000, play_count=2).
	if _, err := pool.Exec(ctx, `
		INSERT INTO user_item_state (user_id, item_id, watched, position_ms, play_count, favorite, last_played_at)
		VALUES
			($1, $2, TRUE,  0,     1, FALSE, $4),
			($1, $3, FALSE, 45000, 2, TRUE,  $5)`,
		viewerUserID, targetMovieID, sourceMovieID, tOlder, tNewer); err != nil {
		t.Fatalf("seed user_item_state: %v", err)
	}
	var collID int64
	if err := pool.QueryRow(ctx, `
		INSERT INTO collections (kind, owner_user_id, visibility, title, sort_title)
		VALUES ('playlist', $1, 'private', 'Sci-Fi Classics', 'Sci-Fi Classics')
		RETURNING id`, viewerUserID).Scan(&collID); err != nil {
		t.Fatalf("insert collection: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO collection_entries (collection_id, item_id, position)
		VALUES ($1, $2, 0)`, collID, sourceMovieID); err != nil {
		t.Fatalf("insert collection entry: %v", err)
	}

	// Boot a real PG-backed Node to exercise Admin API HTTP routes end-to-end.
	node, err := NewPGNode(ctx, Config{
		NodeID:             "pg-p3-node",
		ListenAddr:         "127.0.0.1:0",
		DatabaseURL:        dbURL,
		TicketSecret:       strings.Repeat("t", 32),
		WebhookToken:       "p3-webhook-secret",
		MediaRoot:          movieRoot,
		BlobDir:            blobDir,
		SegCacheMaxMB:      16,
		PGForegroundConns:  4,
		PGBackgroundConns:  4,
	})
	if err != nil {
		t.Fatalf("NewPGNode: %v", err)
	}
	defer func() { _ = node.Close(ctx) }()
	if err := node.catalog.RefreshAll(ctx); err != nil {
		t.Fatalf("node.catalog.RefreshAll: %v", err)
	}

	srv := httptest.NewServer(node.Handler())
	defer srv.Close()
	client := srv.Client()

	var loginResp struct {
		AccessToken string `json:"access_token"`
	}
	doJSON(t, client, http.MethodPost, srv.URL+"/api/v1/auth/login", "", map[string]any{
		"username":    "p3admin",
		"password":    "admin-pass-123",
		"client_name": "p3-test",
		"device_id":   "dev-p3",
	}, http.StatusOK, &loginResp)

	// 4. POST /admin/v1/items/merge -> verify lossless merge across versions, playstates, collections, external IDs, and CQRS.
	var mergeRes adminapi.MergeItemsResult
	doJSON(t, client, http.MethodPost, srv.URL+"/admin/v1/items/merge", loginResp.AccessToken, adminapi.MergeItemsRequest{
		TargetItemID:  targetMovieID,
		SourceItemIDs: []int64{sourceMovieID},
	}, http.StatusOK, &mergeRes)
	if mergeRes.TargetItemID != targetMovieID || mergeRes.MovedVersions != 1 || mergeRes.MergedPlaystates != 1 || mergeRes.LibraryID != movieLibID {
		t.Fatalf("unexpected merge result: %+v", mergeRes)
	}

	// Verify source deleted, target has 2 versions with unique labels, collection re-pointed, external IDs unioned.
	var srcExists bool
	_ = pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM catalog_items WHERE id = $1)`, sourceMovieID).Scan(&srcExists)
	if srcExists {
		t.Fatal("expected merged source catalog_item to be deleted")
	}

	mergedDetail, err := node.catalog.GetDetail(ctx, catalog.UserAccess{UserID: viewerUserID, AllLibraries: true}, targetMovieID)
	if err != nil {
		t.Fatalf("GetDetail after merge: %v", err)
	}
	if len(mergedDetail.Versions) != 2 {
		t.Fatalf("expected 2 versions on merged target, got %d (%+v)", len(mergedDetail.Versions), mergedDetail.Versions)
	}
	if mergedDetail.Versions[0].Label == mergedDetail.Versions[1].Label {
		t.Fatalf("expected collision-free version labels after merge, got %+v", mergedDetail.Versions)
	}
	if !mergedDetail.UserState.Watched || !mergedDetail.UserState.Favorite || mergedDetail.UserState.PlayCount != 3 || mergedDetail.UserState.PositionMS != 0 {
		t.Fatalf("unexpected lossless merged UserState: %+v", mergedDetail.UserState)
	}
	if mergedDetail.ExternalIDs["imdb"] != "tt0083658" {
		t.Fatalf("expected unioned imdb external id in merged catalog_metadata.external_ids, got %+v", mergedDetail.ExternalIDs)
	}

	var collHasTarget bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM collection_entries WHERE collection_id = $1 AND item_id = $2)`, collID, targetMovieID).Scan(&collHasTarget); err != nil || !collHasTarget {
		t.Fatalf("expected collection_entries to re-point onto target %d (exists=%v err=%v)", targetMovieID, collHasTarget, err)
	}
	imdbMatches, err := node.catalog.FindItemsByExternalID(ctx, movieLibID, "imdb", "tt0083658")
	if err != nil || len(imdbMatches) != 1 || imdbMatches[0] != targetMovieID {
		t.Fatalf("expected unioned imdb external id on target %d, got %v err=%v", targetMovieID, imdbMatches, err)
	}

	// 5. POST /admin/v1/items/{id}/split -> verify new item, moved version, default version intact, copied playstate.
	var splitVersionID int64
	for _, v := range mergedDetail.Versions {
		if !v.IsDefault {
			splitVersionID = v.ID
			break
		}
	}
	if splitVersionID == 0 {
		t.Fatalf("could not locate non-default version to split: %+v", mergedDetail.Versions)
	}
	var splitRes adminapi.SplitVersionResult
	doJSON(t, client, http.MethodPost, fmt.Sprintf("%s/admin/v1/items/%d/split", srv.URL, targetMovieID), loginResp.AccessToken, adminapi.SplitVersionRequest{
		VersionID: splitVersionID,
		Title:     "Blade Runner (Final Cut)",
	}, http.StatusCreated, &splitRes)
	if splitRes.SourceItemID != targetMovieID || splitRes.NewItemID <= 0 || splitRes.MovedVersionID != splitVersionID || splitRes.CopiedPlaystates != 1 {
		t.Fatalf("unexpected split result: %+v", splitRes)
	}

	splitDetail, err := node.catalog.GetDetail(ctx, catalog.UserAccess{UserID: viewerUserID, AllLibraries: true}, splitRes.NewItemID)
	if err != nil {
		t.Fatalf("GetDetail split item: %v", err)
	}
	if splitDetail.Title != "Blade Runner (Final Cut)" || len(splitDetail.Versions) != 1 || !splitDetail.Versions[0].IsDefault {
		t.Fatalf("unexpected split item detail: %+v", splitDetail)
	}
	if !splitDetail.UserState.Watched || !splitDetail.UserState.Favorite || splitDetail.UserState.PlayCount != 3 || splitDetail.UserState.PositionMS != 0 {
		t.Fatalf("expected losslessly copied UserState on split item, got %+v", splitDetail.UserState)
	}
	if splitDetail.ExternalIDs["imdb"] != "tt0083658" {
		t.Fatalf("expected copied imdb external id on split item metadata, got %+v", splitDetail.ExternalIDs)
	}

	origAfterSplit, err := node.catalog.GetDetail(ctx, catalog.UserAccess{UserID: viewerUserID, AllLibraries: true}, targetMovieID)
	if err != nil {
		t.Fatalf("GetDetail original after split: %v", err)
	}
	if len(origAfterSplit.Versions) != 1 || !origAfterSplit.Versions[0].IsDefault {
		t.Fatalf("expected original item to retain 1 default version, got %+v", origAfterSplit.Versions)
	}

	// 6. POST /admin/v1/webhooks/ingest -> native, Radarr, and Sonarr payloads enqueue file deltas in PG.
	var nativeResp adminapi.WebhookIngestResponse
	doJSON(t, client, http.MethodPost, srv.URL+"/admin/v1/webhooks/ingest", "p3-webhook-secret", map[string]any{
		"library_id": movieLibID,
		"paths":      []string{"Blade Runner (1982)/Blade Runner (1982).mp4"},
	}, http.StatusAccepted, &nativeResp)
	if nativeResp.LibraryID != movieLibID || nativeResp.JobsEnqueued != 1 || len(nativeResp.Prefixes) != 1 || nativeResp.Prefixes[0] != "Blade Runner (1982)" {
		t.Fatalf("unexpected native webhook response: %+v", nativeResp)
	}

	var radarrResp adminapi.WebhookIngestResponse
	doJSON(t, client, http.MethodPost, srv.URL+"/admin/v1/webhooks/ingest", "p3-webhook-secret", map[string]any{
		"eventType": "Download",
		"movie":     map[string]any{"folderPath": filepath.Join(movieRoot, "Dune (2021)")},
		"movieFile": map[string]any{"relativePath": "Dune (2021).mkv"},
	}, http.StatusAccepted, &radarrResp)
	if radarrResp.LibraryID != movieLibID || radarrResp.JobsEnqueued != 1 || len(radarrResp.Prefixes) != 1 || radarrResp.Prefixes[0] != "Dune (2021)" {
		t.Fatalf("unexpected radarr webhook response: %+v", radarrResp)
	}

	var sonarrResp adminapi.WebhookIngestResponse
	doJSON(t, client, http.MethodPost, srv.URL+"/admin/v1/webhooks/ingest", "p3-webhook-secret", map[string]any{
		"eventType":   "Download",
		"series":      map[string]any{"path": filepath.Join(tvRoot, "Arcane")},
		"episodeFile": map[string]any{"relativePath": "Season 01/Arcane.S01E01-E02.mp4"},
	}, http.StatusAccepted, &sonarrResp)
	if sonarrResp.LibraryID != tvLibID || sonarrResp.JobsEnqueued != 1 || len(sonarrResp.Prefixes) != 1 || sonarrResp.Prefixes[0] != "Arcane/Season 01" {
		t.Fatalf("unexpected sonarr webhook response: %+v", sonarrResp)
	}

	// The API reports affected directories, but each job must retain the exact file path.
	jRows, err := pool.Query(ctx, `SELECT payload FROM jobs WHERE kind = $1`, jobs.KindLibraryScan)
	if err != nil {
		t.Fatalf("query pg jobs: %v", err)
	}
	defer jRows.Close()

	wantChanges := map[string]int64{
		"Blade Runner (1982)/Blade Runner (1982).mp4": movieLibID,
		"Dune (2021)/Dune (2021).mkv":                 movieLibID,
		"Arcane/Season 01/Arcane.S01E01-E02.mp4":      tvLibID,
	}
	for jRows.Next() {
		var rawPayload []byte
		if err := jRows.Scan(&rawPayload); err != nil {
			t.Fatalf("scan job row: %v", err)
		}
		var jp struct {
			LibraryID    int64    `json:"library_id"`
			Prefix       string   `json:"prefix"`
			ChangedPaths []string `json:"changed_paths"`
			DeletedPaths []string `json:"deleted_paths"`
		}
		if err := json.Unmarshal(rawPayload, &jp); err != nil {
			t.Fatalf("unmarshal pg job payload: %v", err)
		}
		if jp.Prefix != "" || len(jp.ChangedPaths) != 1 || len(jp.DeletedPaths) != 0 || jp.LibraryID <= 0 || wantChanges[jp.ChangedPaths[0]] != jp.LibraryID {
			t.Fatalf("unexpected targeted PG scan job: %s", rawPayload)
		}
		delete(wantChanges, jp.ChangedPaths[0])
	}
	if err := jRows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(wantChanges) != 0 {
		t.Fatalf("missing targeted PG scan jobs for %v", wantChanges)
	}
}
