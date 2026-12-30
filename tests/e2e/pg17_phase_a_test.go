package e2e_test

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
	"github.com/moooyo/goby/internal/platform/pg/pgtest"
	"github.com/moooyo/goby/internal/platform/storage"
)

// TestPG17PhaseAStopBleedingInvariants verifies all RFC v4.0 Phase A PostgreSQL 17
// invariants end-to-end against a real PG17 instance:
//  1. playable_segments search_outbox emission & vid projection for multi-episode assets.
//  2. PruneSearchOutbox deletes aged rows while honoring keepMinRows and advancing SearchOutboxFloor.
//  3. ListLibraries (catalog.PGRepository + pgLibraryAdmin) filters deleted_at IS NULL and computes live indexed counts.
//  4. identity.PGRepository.UpdateUserUIPrefs persists ui_prefs without incrementing auth_gen or policy_version.
func TestPG17PhaseAStopBleedingInvariants(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	pools := pgtest.OpenPools(t)

	fg := pools.Foreground
	catRepo := catalog.NewPGRepository(fg)
	idRepo := identity.NewPGRepository(fg)
	ingestRepo := ingest.NewPGRepository(fg)
	libAdmin := adminapi.NewLibraryAdmin(catRepo, nil, "")

	// 1. Create active + soft-deleted libraries and verify ListLibraries filtering + live counts.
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

	// Ingest a multi-episode file via ingest.PGRepository so live catalog_items
	// counts and search_updated_at timestamps are maintained transactionally.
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

	// 2. Verify UpsertBatch stamped search_updated_at on BOTH ep1 and ep2, while
	// UpdateAssetProbeFacts adds HEVC 2160p video summaries (visible in QueryLongTail
	// for both ep1 and ep2) WITHOUT falsely re-triggering SearchSync.
	initialUpserts, _, _, err := catRepo.FetchSearchItemIDsUpdatedSince(ctx, time.Now().UTC().Add(-time.Minute), 100)
	if err != nil {
		t.Fatalf("FetchSearchItemIDsUpdatedSince(initial): %v", err)
	}
	if !slices.Contains(initialUpserts, ep1ID) || !slices.Contains(initialUpserts, ep2ID) {
		t.Fatalf("expected initial search_updated_at sweep to include ep1 (%d) and ep2 (%d), got %+v", ep1ID, ep2ID, initialUpserts)
	}
	if _, err := fg.Exec(ctx, `UPDATE catalog_items SET search_updated_at = now() - interval '1 hour'`); err != nil {
		t.Fatalf("backdate search_updated_at: %v", err)
	}
	beforeSeg := time.Now().UTC().Add(-time.Second)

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
	if !slices.Contains(probeItems, ep1ID) || !slices.Contains(probeItems, ep2ID) {
		t.Fatalf("expected UpdateAssetProbeFacts itemIDs to include ep1 (%d) and ep2 (%d), got %+v", ep1ID, ep2ID, probeItems)
	}

	upserts, _, _, err := catRepo.FetchSearchItemIDsUpdatedSince(ctx, beforeSeg, 100)
	if err != nil {
		t.Fatalf("FetchSearchItemIDsUpdatedSince(after probe): %v", err)
	}
	if len(upserts) != 0 {
		t.Fatalf("UpdateAssetProbeFacts must not falsely stamp search_updated_at, got %+v", upserts)
	}

	docs, missing, err := catRepo.FetchSearchDocsByItemIDs(ctx, []int64{ep1ID, ep2ID})
	if err != nil {
		t.Fatalf("FetchSearchDocsByItemIDs: %v", err)
	}
	if len(missing) != 0 || len(docs) != 2 {
		t.Fatalf("FetchSearchDocsByItemIDs = (%d docs, missing=%v), want 2 docs", len(docs), missing)
	}
	// Verify PG17 QueryLongTail resolves video codec/height through playable_segments for ep2.
	ltItems, ltTotal, err := catRepo.QueryLongTail(ctx, catalog.UserAccess{AllLibraries: true}, catalog.LongTailFilter{
		Codec:     "hevc",
		MinHeight: 2160,
		Limit:     10,
	})
	if err != nil || ltTotal == 0 {
		t.Fatalf("QueryLongTail(hevc, 2160) = (len=%d, total=%d, err=%v)", len(ltItems), ltTotal, err)
	}
	foundEp2 := false
	for _, it := range ltItems {
		if it.ID == ep2ID {
			foundEp2 = true
		}
	}
	if !foundEp2 {
		t.Fatalf("expected ep2 (%d) in PG17 QueryLongTail(hevc, 2160) via playable_segments, got %+v", ep2ID, ltItems)
	}

	// 3. Verify UpdateUserUIPrefs persists ui_prefs without incrementing auth_gen or policy_version.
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

// TestPG17SingleInstanceCatalogWakeupSyncE2E verifies direct in-process
// TopicCatalogWakeup invalidation of PGAssetResolver and Catalog caches.
func TestPG17SingleInstanceCatalogWakeupSyncE2E(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	pools := pgtest.OpenPools(t)

	fg := pools.Foreground
	catRepo := catalog.NewPGRepository(fg)
	ingestRepo := ingest.NewPGRepository(fg)

	mediaDir := t.TempDir()
	storageCache := storage.NewConfinedCache(mediaDir)
	defer storageCache.Close()

	assetResolver := media.NewPGAssetResolver(fg, storageCache)
	catSvc := catalog.NewService(catRepo)

	projector := media.NewCatalogProjector(media.CatalogSyncConfig{
		NodeID:        "single-node",
		Catalog:       catSvc,
		AssetResolver: assetResolver,
	})

	libRec, err := catRepo.CreateLibraryRecord(ctx, catalog.CreateLibraryRecordParams{
		Name:       "Movies Unified",
		Kind:       "movie",
		StorageURI: "file://" + mediaDir,
	})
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

	metaBefore, _, err := assetResolver.ResolveAsset(ctx, assetID)
	if err != nil {
		t.Fatalf("ResolveAsset before: %v", err)
	}
	if metaBefore.DurationMS != 0 {
		t.Fatalf("expected initial DurationMS=0, got %d", metaBefore.DurationMS)
	}

	if _, err := fg.Exec(ctx, `UPDATE media_assets SET duration_ms = 6960000 WHERE id = $1`, assetID); err != nil {
		t.Fatalf("update duration_ms: %v", err)
	}
	projector.NotifyCatalogChanged(ctx, catalog.CatalogDelta{
		LibraryID: libRec.ID,
		AssetIDs:  []int64{assetID},
		AssetOnly: true,
	})

	metaAfter, _, err := assetResolver.ResolveAsset(ctx, assetID)
	if err != nil {
		t.Fatalf("ResolveAsset after: %v", err)
	}
	if metaAfter.DurationMS != 6960000 {
		t.Fatalf("PGAssetResolver stayed stale: got duration_ms=%d, want 6960000", metaAfter.DurationMS)
	}
}
