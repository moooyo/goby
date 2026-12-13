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
	"github.com/moooyo/goby/internal/kernel/probe"
	"github.com/moooyo/goby/internal/platform/pg"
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
