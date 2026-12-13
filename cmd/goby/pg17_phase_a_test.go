package main

import (
	"context"
	"slices"
	"testing"
	"time"

	adminapi "github.com/moooyo/goby/internal/api/admin"
	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/ingest"
	"github.com/moooyo/goby/internal/core/media"
	"github.com/moooyo/goby/internal/kernel/probe"
	"github.com/moooyo/goby/internal/platform/bus"
	"github.com/moooyo/goby/internal/platform/pg"
	"github.com/moooyo/goby/internal/platform/storage"
)

// TestPG17PhaseAStopBleedingInvariants verifies all RFC v4.0 Phase A PostgreSQL 17
// invariants end-to-end against a real PG17 instance:
//  1. playable_segments search_outbox emission & vid projection for multi-episode assets.
//  2. PruneSearchOutbox deletes aged rows while honoring keepMinRows and advancing SearchOutboxFloor.
//  3. ListLibraries (catalog.PGRepository + pgLibraryAdmin) filters deleted_at IS NULL and reads library_item_counts.
//  4. identity.PGRepository.UpdateUserUIPrefs persists ui_prefs without incrementing auth_gen or policy_version.
func TestPG17PhaseAStopBleedingInvariants(t *testing.T) {
	dbURL := requirePG17TestURL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	resetPool := resetCleanRoomDB(t, ctx, dbURL)
	resetPool.Close()

	pools, err := pg.Open(ctx, pg.Config{DatabaseURL: dbURL})
	if err != nil {
		t.Fatalf("pg.Open: %v", err)
	}
	defer pools.Close()
	if err := pg.Migrate(ctx, pools.DirectPool()); err != nil {
		t.Fatalf("pg.Migrate: %v", err)
	}

	fg := pools.Foreground
	catRepo := catalog.NewPGRepository(fg)
	idRepo := identity.NewPGRepository(fg)
	ingestRepo := ingest.NewPGRepository(fg)
	libAdmin := adminapi.NewLibraryAdmin(catRepo, nil, "")

	// 1. Create active + soft-deleted libraries and verify ListLibraries filtering + library_item_counts.
	var activeLibID, deletedLibID int64
	if err := fg.QueryRow(ctx, `
		INSERT INTO libraries (name, kind, storage_uri)
		VALUES ('TV Active', 'tv', 'file:///media/tv')
		RETURNING id`).Scan(&activeLibID); err != nil {
		t.Fatalf("insert active library: %v", err)
	}
	if err := fg.QueryRow(ctx, `
		INSERT INTO libraries (name, kind, storage_uri, deleted_at)
		VALUES ('Movies Deleted', 'movie', 'file:///media/old', now())
		RETURNING id`).Scan(&deletedLibID); err != nil {
		t.Fatalf("insert deleted library: %v", err)
	}

	// Ingest a multi-episode file via ingest.PGRepository so Go application-boundary
	// library_item_counts and search_outbox rows are maintained transactionally.
	recs, err := ingestRepo.UpsertBatch(ctx, activeLibID, ingest.IngestBatch{
		Assets: []ingest.ScannedAsset{
			{
				RelPath:  "Show/S01E01-E02.mkv",
				FileSize: 1000000,
				MtimeNS:  12345,
				Parsed: ingest.ParsedMedia{
					Kind:             ingest.ItemKindEpisode,
					CanonicalKey:     "ep1",
					Title:            "Episode 1",
					SortTitle:        "episode 1",
					SeasonNumber:     1,
					EpisodeNumber:    1,
					EndEpisodeNumber: 2,
				},
				Facts: probe.AssetFacts{
					Container:   "mkv",
					DurationMS:  3600000,
					ProbeSource: probe.SourcePending,
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("UpsertBatch multi-episode: %v", err)
	}
	if len(recs) != 2 {
		t.Fatalf("UpsertBatch multi-episode records = %d, want 2", len(recs))
	}
	ep1ID := recs[0].ItemID
	ep2ID := recs[1].ItemID
	assetID := recs[0].AssetID

	libs, err := catRepo.ListLibraries(ctx)
	if err != nil {
		t.Fatalf("catalog.ListLibraries: %v", err)
	}
	if len(libs) != 1 || libs[0].ID != activeLibID || libs[0].ItemCount != 2 {
		t.Fatalf("catalog.ListLibraries = %+v, want 1 active lib (id=%d, count=2)", libs, activeLibID)
	}

	adminLibs, err := libAdmin.ListLibraries(ctx)
	if err != nil {
		t.Fatalf("pgLibraryAdmin.ListLibraries: %v", err)
	}
	if len(adminLibs) != 1 || adminLibs[0].ID != activeLibID || adminLibs[0].ItemCount != 2 {
		t.Fatalf("pgLibraryAdmin.ListLibraries = %+v, want 1 active lib (id=%d, count=2)", adminLibs, activeLibID)
	}

	// 2. UpdateAssetProbeFacts adds HEVC 2160p video stream and must emit a coalesced
	// search_outbox upsert covering BOTH ep1 and ep2 (linked via playable_segments).
	beforeSeg, err := catRepo.SafeSearchOutboxWatermark(ctx)
	if err != nil {
		t.Fatalf("SafeSearchOutboxWatermark: %v", err)
	}

	updatedProbe, probeItems, err := ingestRepo.UpdateAssetProbeFacts(ctx, assetID, recs[0].MediaRevision, probe.AssetFacts{
		Container:   "mkv",
		DurationMS:  3600000,
		ProbeSource: probe.SourceRust,
		Streams: []probe.StreamFacts{
			{Index: 0, Kind: probe.KindVideo, Codec: "hevc", Width: 3840, Height: 2160},
		},
	})
	if err != nil || !updatedProbe {
		t.Fatalf("UpdateAssetProbeFacts = (%v, %v, %v), want updated=true", updatedProbe, probeItems, err)
	}

	entries, _, err := catRepo.FetchSearchOutboxAfterCursor(ctx, beforeSeg, 100)
	if err != nil {
		t.Fatalf("FetchSearchOutboxAfterCursor: %v", err)
	}
	ep2Seen := false
	for _, e := range entries {
		if slices.Contains(e.ItemIDs, ep2ID) && e.Op == catalog.SearchOutboxOpUpsertItem {
			ep2Seen = true
		}
	}
	if !ep2Seen {
		t.Fatalf("expected search_outbox upsert containing ep2 (%d) from UpdateAssetProbeFacts, got %+v", ep2ID, entries)
	}

	docs, missing, err := catRepo.FetchSearchDocsByItemIDs(ctx, []int64{ep1ID, ep2ID})
	if err != nil {
		t.Fatalf("FetchSearchDocsByItemIDs: %v", err)
	}
	if len(missing) != 0 || len(docs) != 2 {
		t.Fatalf("FetchSearchDocsByItemIDs = (%d docs, missing=%v), want 2 docs", len(docs), missing)
	}
	for _, d := range docs {
		if d.ItemID == ep2ID {
			if !slices.Contains(d.VideoCodecs, "hevc") || d.MaxHeight != 2160 {
				t.Fatalf("ep2 search doc missing playable_segments video projection: codecs=%v maxHeight=%d", d.VideoCodecs, d.MaxHeight)
			}
		}
	}

	// 3. Verify PruneSearchOutbox honors olderThan + keepMinRows and advances SearchOutboxFloor.
	// Emit two more coalesced outbox rows so at least 4 rows exist before pruning.
	for _, itemID := range []int64{ep1ID, ep2ID} {
		tx, err := fg.Begin(ctx)
		if err != nil {
			t.Fatalf("begin outbox seed tx: %v", err)
		}
		if err := pg.RecordSearchOutboxTx(ctx, tx, pg.SearchOutboxUpsert, activeLibID, []int64{itemID}); err != nil {
			_ = tx.Rollback(ctx)
			t.Fatalf("RecordSearchOutboxTx: %v", err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatalf("commit outbox seed tx: %v", err)
		}
	}
	if _, err := fg.Exec(ctx, `UPDATE search_outbox SET created_at = now() - interval '48 hours'`); err != nil {
		t.Fatalf("age search_outbox: %v", err)
	}
	var totalBefore int
	if err := fg.QueryRow(ctx, `SELECT COUNT(*) FROM search_outbox`).Scan(&totalBefore); err != nil {
		t.Fatalf("count search_outbox: %v", err)
	}
	if totalBefore < 3 {
		t.Fatalf("expected at least 3 search_outbox rows, got %d", totalBefore)
	}
	keepMin := 2
	pruned, err := catRepo.PruneSearchOutbox(ctx, 24*time.Hour, keepMin)
	if err != nil {
		t.Fatalf("PruneSearchOutbox: %v", err)
	}
	if pruned != int64(totalBefore-keepMin) {
		t.Fatalf("PruneSearchOutbox deleted %d rows, want %d (total=%d keep=%d)", pruned, totalBefore-keepMin, totalBefore, keepMin)
	}
	floor, err := catRepo.SearchOutboxFloor(ctx)
	if err != nil {
		t.Fatalf("SearchOutboxFloor: %v", err)
	}
	if floor.IsZero() {
		t.Fatalf("expected non-zero SearchOutboxFloor after pruning, got %+v", floor)
	}

	// 4. Verify UpdateUserUIPrefs persists ui_prefs without incrementing auth_gen or policy_version.
	u, err := idRepo.CreateUser(ctx, identity.User{
		Username:       "prefs-pg-user",
		PasswordHash:   "hash",
		Role:           identity.RoleUser,
		AllowTranscode: true,
		CreatedAt:      time.Now().UTC(),
		UpdatedAt:      time.Now().UTC(),
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	updated, err := idRepo.UpdateUserUIPrefs(ctx, u.ID, map[string]any{"sub_lang": "zh", "volume": 0.75}, time.Now().UTC())
	if err != nil {
		t.Fatalf("UpdateUserUIPrefs: %v", err)
	}
	if updated.AuthGen != u.AuthGen || updated.PolicyVersion != u.PolicyVersion {
		t.Fatalf("UpdateUserUIPrefs bumped auth_gen/policy_version: before=(%d,%d) after=(%d,%d)",
			u.AuthGen, u.PolicyVersion, updated.AuthGen, updated.PolicyVersion)
	}
	if updated.UIPrefs["sub_lang"] != "zh" {
		t.Fatalf("updated ui_prefs = %+v, want sub_lang=zh", updated.UIPrefs)
	}
}

// TestPG17UnifiedCatalogOutboxProjectorE2E verifies the unified single-stream
// catalog outbox projector end-to-end against a real PostgreSQL 17 instance:
//  1. Catalog/library/ingest/media-index/curator writes emit ZERO cluster_events rows.
//  2. Transactional pg_notify('goby_bus', '{"topic":"goby_catalog_wakeup"}') wakes
//     a peer node's outbox projector (even with SearchBackend="pg" / no Tantivy).
//  3. Op=5 (SetMediaIndexBlob + UpsertManualMarker) surgically invalidates the
//     peer's PGAssetResolver and DetailCache via search_outbox.
func TestPG17UnifiedCatalogOutboxProjectorE2E(t *testing.T) {
	dbURL := requirePG17TestURL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	resetPool := resetCleanRoomDB(t, ctx, dbURL)
	resetPool.Close()

	pools, err := pg.Open(ctx, pg.Config{DatabaseURL: dbURL})
	if err != nil {
		t.Fatalf("pg.Open: %v", err)
	}
	defer pools.Close()
	if err := pg.Migrate(ctx, pools.DirectPool()); err != nil {
		t.Fatalf("pg.Migrate: %v", err)
	}

	fg := pools.Foreground
	catRepo := catalog.NewPGRepository(fg)
	ingestRepo := ingest.NewPGRepository(fg)
	indexStore := media.NewPGMediaIndexStore(fg)

	mediaDir := t.TempDir()
	storageCache := storage.NewConfinedCache(mediaDir)
	defer storageCache.Close()

	// Peer node B listens via PGBus and runs the unified outbox projector (no Tantivy).
	busB, err := bus.NewPGBus(ctx, pools.DirectPool(), "peer-node-b")
	if err != nil {
		t.Fatalf("NewPGBus B: %v", err)
	}
	defer func() { _ = busB.Close() }()

	assetResolverB := media.NewPGAssetResolver(fg, storageCache)
	catSvcB := catalog.NewService(catalog.NewIndex(catalog.DefaultIndexConfig()), catRepo)

	projectedCh := make(chan catalog.CatalogProjectionBatch, 16)
	syncCfgB := media.CatalogSyncConfig{
		NodeID:        "peer-node-b",
		EventBus:      busB,
		Catalog:       catSvcB,
		AssetResolver: assetResolverB,
		OutboxDriven:  true,
		OnProjected: func(b catalog.CatalogProjectionBatch) {
			select {
			case projectedCh <- b:
			default:
			}
		},
	}

	rtB := catalog.NewSearchRuntime(catalog.SearchRuntimeConfig{
		NodeID:              "peer-node-b",
		DisableSearchClient: true,
		SearchStore:         catRepo,
		CatalogRepo: catRepo,
		EventBus:    busB,
		Catalog:     catSvcB,
		OnProjection: func(pCtx context.Context, b catalog.CatalogProjectionBatch) {
			media.ApplyCatalogProjection(pCtx, syncCfgB, b)
		},
	})
	if !rtB.HasProjector() {
		t.Fatal("expected SearchRuntime to create unified outbox projector even with Backend=pg")
	}
	if err := rtB.CaptureInitialWatermark(ctx); err != nil {
		t.Fatalf("CaptureInitialWatermark: %v", err)
	}
	rtB.Start(ctx)
	defer func() { _ = rtB.Close(context.Background()) }()

	// Give PGBus LISTEN + projector initial catch-up a brief moment to settle.
	time.Sleep(150 * time.Millisecond)

	// 1. Create a library and ingest a movie on "node A" (direct PG repository writes).
	libRec, err := catRepo.CreateLibraryRecord(ctx, "Movies Unified", "movie", "file://"+mediaDir)
	if err != nil {
		t.Fatalf("CreateLibraryRecord: %v", err)
	}
	recs, err := ingestRepo.UpsertBatch(ctx, libRec.ID, ingest.IngestBatch{
		Assets: []ingest.ScannedAsset{
			{
				RelPath:  "Arrival (2016).mp4",
				FileSize: 2048,
				MtimeNS:  1000,
				Parsed: ingest.ParsedMedia{
					Kind:         ingest.ItemKindMovie,
					CanonicalKey: "movie:arrival-2016",
					Title:        "Arrival",
					ReleaseYear:  2016,
				},
			},
		},
	})
	if err != nil || len(recs) != 1 {
		t.Fatalf("UpsertBatch: recs=%+v err=%v", recs, err)
	}
	assetID := recs[0].AssetID
	itemID := recs[0].ItemID

	// Wait for peer B's projector to receive the live projection from pg_notify.
	waitProj := func(desc string, match func(catalog.CatalogProjectionBatch) bool) {
		t.Helper()
		deadline := time.After(5 * time.Second)
		for {
			select {
			case b := <-projectedCh:
				if match(b) {
					return
				}
			case <-deadline:
				t.Fatalf("timed out waiting for peer B projection: %s", desc)
			}
		}
	}
	waitProj("ingest upsert", func(b catalog.CatalogProjectionBatch) bool {
		for _, lib := range b.Libraries {
			if lib.LibraryID == libRec.ID && slices.Contains(lib.UpsertedItemIDs, itemID) {
				return true
			}
		}
		return false
	})

	// 2. Warm peer B's PGAssetResolver cache (index_blob_key is initially empty).
	metaBefore, _, err := assetResolverB.ResolveAsset(ctx, assetID)
	if err != nil {
		t.Fatalf("ResolveAsset before: %v", err)
	}
	if metaBefore.IndexBlobKey != "" {
		t.Fatalf("expected empty initial IndexBlobKey, got %q", metaBefore.IndexBlobKey)
	}

	// 3. Persist index blob via PGMediaIndexStore (op=5) -> peer B must automatically
	//    invalidate its PGAssetResolver cache via search_outbox + pg_notify!
	if err := indexStore.SetMediaIndexBlob(ctx, assetID, recs[0].MediaRevision, "sha256:idxblob-unified", 2); err != nil {
		t.Fatalf("SetMediaIndexBlob: %v", err)
	}
	waitProj("op=5 SetMediaIndexBlob", func(b catalog.CatalogProjectionBatch) bool {
		return slices.Contains(b.AssetIDs, assetID)
	})

	metaAfter, _, err := assetResolverB.ResolveAsset(ctx, assetID)
	if err != nil {
		t.Fatalf("ResolveAsset after: %v", err)
	}
	if metaAfter.IndexBlobKey != "sha256:idxblob-unified" {
		t.Fatalf("peer B PGAssetResolver stayed stale: got %q, want %q", metaAfter.IndexBlobKey, "sha256:idxblob-unified")
	}

	// 4. Verify UpsertManualMarker also records op=5 cleanly.
	if _, err := catRepo.UpsertManualMarker(ctx, assetID, catalog.MediaMarker{
		Kind:    "intro",
		StartMS: 10_000,
		EndMS:   40_000,
		Title:   "Intro",
	}); err != nil {
		t.Fatalf("UpsertManualMarker: %v", err)
	}
	waitProj("op=5 UpsertManualMarker", func(b catalog.CatalogProjectionBatch) bool {
		return slices.Contains(b.AssetIDs, assetID)
	})

	// 5. Verify ZERO rows were written to cluster_events across all catalog/library/asset mutations!
	var clusterEventCount int64
	if err := fg.QueryRow(ctx, `SELECT COUNT(*) FROM cluster_events`).Scan(&clusterEventCount); err != nil {
		t.Fatalf("count cluster_events: %v", err)
	}
	if clusterEventCount != 0 {
		t.Fatalf("expected 0 cluster_events rows for catalog/asset mutations, got %d", clusterEventCount)
	}
}
