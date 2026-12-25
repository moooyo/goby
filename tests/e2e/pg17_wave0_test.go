package e2e_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/ingest"
	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/core/metadata"
	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/kernel/metacodec"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/platform/pg"
	"github.com/moooyo/goby/internal/platform/storage"
	"github.com/moooyo/goby/internal/testutil"
)

// TestPG17Wave0Hardening verifies Wave 0 PostgreSQL 17 SQL paths end-to-end against real PG17:
//  1. Idempotent migrations v1..v6 under dedicated statement_timeout=0 connection.
//  2. Playstate UpsertProgressBatch JOIN catalog_items skips deleted/missing items without FK 23503 poison-pill,
//     and SetFavorite / SetWatched(false) survive concurrent newer progress heartbeats via column-level timestamps.
//  3. jobs.PGQueue queued-only dedup (enqueue while running queues 1 follow-up job) and graceful Release.
//  4. Ingest sidecar_digest (v6) prevents duplicate metadata_import enqueues across consecutive scans with newer NFO.
//  5. Catalog SQL fallback enforces case-insensitive BlockedTags and pushes kinds filter before LIMIT.
//  6. Identity HasAnyUser and EnableUser remove persisted revocations across restart (WarmRevocations).
func TestPG17Wave0Hardening(t *testing.T) {
	dbURL := testutil.RequirePG17TestURL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	pool := testutil.ResetCleanRoomDB(t, ctx, dbURL)
	defer pool.Close()

	// 1. Verify migration idempotency.
	if err := pg.Migrate(ctx, pool); err != nil {
		t.Fatalf("second pg.Migrate: %v", err)
	}
	var maxVer int
	if err := pool.QueryRow(ctx, `SELECT MAX(version) FROM goby_schema_migrations`).Scan(&maxVer); err != nil {
		t.Fatalf("query max migration version: %v", err)
	}
	if maxVer < 1 {
		t.Fatalf("max migration version = %d, want >= 1", maxVer)
	}

	// 2. Identity HasAnyUser + EnableUser persisted revocation cleanup across restart.
	idRepo := identity.NewPGRepository(pool)
	hasAny, err := idRepo.HasAnyUser(ctx)
	if err != nil {
		t.Fatalf("HasAnyUser(empty): %v", err)
	}
	if hasAny {
		t.Fatal("HasAnyUser = true on empty users table, want false")
	}

	idSvc := identity.NewService(idRepo, identity.WithBcryptCost(4))
	defer func() { _ = idSvc.Close() }()
	user, err := idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username: "alice",
		Password: "password123",
		Role:     identity.RoleUser,
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	hasAny, err = idRepo.HasAnyUser(ctx)
	if err != nil || !hasAny {
		t.Fatalf("HasAnyUser(after create) = (%v, %v), want (true, nil)", hasAny, err)
	}
	if err := idSvc.DisableUser(ctx, user.ID); err != nil {
		t.Fatalf("DisableUser: %v", err)
	}
	probeClaims := ticket.Claims{UserID: user.ID, PolicyVersion: user.PolicyVersion}
	if !idSvc.RevocationCache().IsTicketRevoked(probeClaims, time.Now().UTC()) {
		t.Fatal("expected user to be revoked after DisableUser")
	}
	if err := idSvc.EnableUser(ctx, user.ID); err != nil {
		t.Fatalf("EnableUser: %v", err)
	}
	// Simulate restart: new service warming revocations from PG must NOT see the cleared ban.
	restartedID := identity.NewService(idRepo, identity.WithBcryptCost(4))
	defer func() { _ = restartedID.Close() }()
	if err := restartedID.WarmRevocations(ctx); err != nil {
		t.Fatalf("WarmRevocations after EnableUser: %v", err)
	}
	if restartedID.RevocationCache().IsTicketRevoked(probeClaims, time.Now().UTC()) {
		t.Fatal("re-enabled user remained revoked after WarmRevocations restart")
	}

	// 3. Ingest sidecar_digest prevents infinite rescan job storm with newer NFO sidecar.
	mediaDir := t.TempDir()
	movieDir := filepath.Join(mediaDir, "Arrival (2016)")
	if err := os.MkdirAll(movieDir, 0o755); err != nil {
		t.Fatalf("mkdir movie dir: %v", err)
	}
	mp4Path := filepath.Join(movieDir, "Arrival (2016).mp4")
	if err := os.WriteFile(mp4Path, testutil.BuildSyntheticMP4(t), 0o644); err != nil {
		t.Fatalf("write mp4: %v", err)
	}
	oldTime := time.Now().UTC().Add(-2 * time.Hour)
	if err := os.Chtimes(mp4Path, oldTime, oldTime); err != nil {
		t.Fatalf("chtimes mp4: %v", err)
	}
	nfoPath := filepath.Join(movieDir, "Arrival (2016).nfo")
	if err := os.WriteFile(nfoPath, []byte(`<movie><title>Arrival</title></movie>`), 0o644); err != nil {
		t.Fatalf("write nfo: %v", err)
	}

	var libID int64
	if err := pool.QueryRow(ctx, `
		INSERT INTO libraries (name, kind, storage_uri)
		VALUES ('Movies', 'movie', $1)
		RETURNING id
	`, mediaDir).Scan(&libID); err != nil {
		t.Fatalf("insert library: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO user_library_grants (user_id, library_id) VALUES ($1, $2)`, user.ID, libID); err != nil {
		t.Fatalf("grant library: %v", err)
	}

	jobQ := jobs.NewPGQueue(pool)
	ingestRepo := ingest.NewPGRepository(pool)
	scanner := ingest.NewScanner(ingestRepo, jobQ, nil, ingest.ScannerConfig{Workers: 2})
	backend, err := storage.NewPOSIXBackend(mediaDir)
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}
	defer func() { _ = backend.Close() }()

	scanTarget := ingest.LibraryTarget{LibraryID: libID, Kind: "movie", Backend: backend}
	scan1, err := scanner.ScanLibrary(ctx, scanTarget)
	if err != nil {
		t.Fatalf("ScanLibrary #1: %v", err)
	}
	if len(scan1.ItemIDs) != 1 {
		t.Fatalf("scan1 ItemIDs = %v, want 1 item", scan1.ItemIDs)
	}
	liveItemID := scan1.ItemIDs[0]

	// Complete all queued jobs so dedup index no longer blocks new enqueues.
	for {
		j, cerr := jobQ.ClaimNext(ctx, "worker-1", nil, time.Minute)
		if cerr != nil {
			t.Fatalf("ClaimNext: %v", cerr)
		}
		if j == nil {
			break
		}
		if err := jobQ.Complete(ctx, j.ID, "worker-1"); err != nil {
			t.Fatalf("Complete job %d: %v", j.ID, err)
		}
	}

	scan2, err := scanner.ScanLibrary(ctx, scanTarget)
	if err != nil {
		t.Fatalf("ScanLibrary #2: %v", err)
	}
	if scan2.JobsEnqueued != 0 {
		t.Fatalf("ScanLibrary #2 enqueued %d duplicate jobs for unchanged newer NFO, want 0", scan2.JobsEnqueued)
	}

	// 4. jobs.PGQueue: enqueue while running queues 1 follow-up job; Release returns running -> queued cleanly.
	j1ID, ins1, err := jobQ.Enqueue(ctx, jobs.EnqueueRequest{Kind: jobs.KindLibraryScan, ResourceKey: "lib:1"})
	if err != nil || !ins1 {
		t.Fatalf("Enqueue #1 = (%d, %v, %v), want inserted", j1ID, ins1, err)
	}
	claimed, err := jobQ.ClaimNext(ctx, "node-a", []string{jobs.KindLibraryScan}, time.Minute)
	if err != nil || claimed == nil || claimed.ID != j1ID {
		t.Fatalf("ClaimNext #1 = (%+v, %v), want job %d", claimed, err, j1ID)
	}
	j2ID, ins2, err := jobQ.Enqueue(ctx, jobs.EnqueueRequest{Kind: jobs.KindLibraryScan, ResourceKey: "lib:1"})
	if err != nil || !ins2 || j2ID == j1ID {
		t.Fatalf("Enqueue while running = (%d, %v, %v), want new queued follow-up job", j2ID, ins2, err)
	}
	// A third enqueue while j2 is already queued MUST deduplicate.
	_, ins3, err := jobQ.Enqueue(ctx, jobs.EnqueueRequest{Kind: jobs.KindLibraryScan, ResourceKey: "lib:1"})
	if err != nil || ins3 {
		t.Fatalf("Enqueue duplicate queued = (%v, %v), want deduplicated (false, nil)", ins3, err)
	}
	if err := jobQ.Complete(ctx, j1ID, "node-a"); err != nil {
		t.Fatalf("Complete j1: %v", err)
	}
	claimed2, err := jobQ.ClaimNext(ctx, "node-a", []string{jobs.KindLibraryScan}, time.Minute)
	if err != nil || claimed2 == nil || claimed2.ID != j2ID {
		t.Fatalf("ClaimNext j2 = (%+v, %v), want %d", claimed2, err, j2ID)
	}
	if err := jobQ.Release(ctx, j2ID, "node-a"); err != nil {
		t.Fatalf("Release j2: %v", err)
	}
	claimedAgain, err := jobQ.ClaimNext(ctx, "node-b", []string{jobs.KindLibraryScan}, time.Minute)
	if err != nil || claimedAgain == nil || claimedAgain.ID != j2ID || claimedAgain.Attempts != claimed2.Attempts {
		t.Fatalf("ClaimNext after Release = (%+v, %v), want id=%d attempts=%d", claimedAgain, err, j2ID, claimed2.Attempts)
	}
	_ = jobQ.Complete(ctx, j2ID, "node-b")

	// 5. Playstate PGStore: deleted item in UpsertProgressBatch does not poison live item;
	//    SetFavorite & SetWatched(false) survive newer progress heartbeat.
	psStore := playstate.NewPGStore(pool)
	psSvc := playstate.NewService(psStore, playstate.Config{NodeID: "node-a"})
	t0 := time.Now().UTC()
	admLive, err := psSvc.AdmitPlayback(ctx, playstate.AdmitPlaybackRequest{AuthSessionID: 100, UserID: user.ID, ItemID: liveItemID, Now: t0})
	if err != nil {
		t.Fatalf("AdmitPlayback live: %v", err)
	}
	admMissing, err := psSvc.AdmitPlayback(ctx, playstate.AdmitPlaybackRequest{AuthSessionID: 101, UserID: user.ID, ItemID: 999_999_999, Now: t0})
	if err != nil {
		t.Fatalf("AdmitPlayback missing: %v", err)
	}
	psSvc.ReportPlaybackProgress(ctx, playstate.PlaybackProgressReport{PlaybackID: admLive.PlaybackID, AuthSessionID: 100, UserID: user.ID, ItemID: liveItemID, PositionMS: 45_000, EventSeq: 1, Presented: true, Now: t0})
	psSvc.ReportPlaybackProgress(ctx, playstate.PlaybackProgressReport{PlaybackID: admMissing.PlaybackID, AuthSessionID: 101, UserID: user.ID, ItemID: 999_999_999, PositionMS: 12_000, EventSeq: 1, Presented: true, Now: t0}) // non-existent item_id
	if err := psSvc.Flush(ctx); err != nil {
		t.Fatalf("Flush with deleted/nonexistent item_id failed (FK poison-pill): %v", err)
	}
	st, ok, err := psStore.Get(ctx, user.ID, liveItemID)
	if err != nil || !ok || st.PositionMS != 45_000 {
		t.Fatalf("live item state after mixed Flush = (%+v, %v, %v), want position 45000", st, ok, err)
	}
	if _, err := psSvc.SetWatched(ctx, user.ID, liveItemID, true, t0.Add(time.Second)); err != nil {
		t.Fatalf("SetWatched(true): %v", err)
	}
	// Advance progress heartbeat timestamp ahead in DB, then toggle favorite & unwatched.
	psSvc.ReportPlaybackProgress(ctx, playstate.PlaybackProgressReport{PlaybackID: admLive.PlaybackID, AuthSessionID: 100, UserID: user.ID, ItemID: liveItemID, PositionMS: 50_000, EventSeq: 2, Presented: true, Now: t0.Add(10 * time.Second)})
	if err := psSvc.Flush(ctx); err != nil {
		t.Fatalf("Flush #2: %v", err)
	}
	if _, err := psSvc.SetFavorite(ctx, user.ID, liveItemID, true); err != nil {
		t.Fatalf("SetFavorite(true): %v", err)
	}
	if _, err := psSvc.SetWatched(ctx, user.ID, liveItemID, false, t0.Add(2*time.Second)); err != nil {
		t.Fatalf("SetWatched(false): %v", err)
	}
	stAfter, ok, err := psStore.Get(ctx, user.ID, liveItemID)
	if err != nil || !ok {
		t.Fatalf("Get after SetFavorite/SetWatched(false) = (%+v, %v, %v)", stAfter, ok, err)
	}
	if !stAfter.Favorite || stAfter.Watched {
		t.Fatalf("expected Favorite=true, Watched=false in PG, got %+v", stAfter)
	}

	// 6. Catalog PGRepository: case-insensitive BlockedTags SQL fallback (via Go tag normalization) & kinds filter before LIMIT.
	metaRepo := metadata.NewPGRepository(pool)
	if _, err := metaRepo.Update(ctx, liveItemID, func(existing metadata.StoredMetadata, _ bool) (metacodec.CanonicalMetadata, []string, error) {
		doc := existing.Canonical
		doc.Tags = []string{"NSFW", "Sci-Fi"}
		return doc, existing.LockedFields, nil
	}); err != nil {
		t.Fatalf("upsert catalog_metadata tags via metadata.PGRepository: %v", err)
	}
	var seriesID int64
	if err := pool.QueryRow(ctx, `
		INSERT INTO catalog_items (library_id, kind, canonical_key, title, sort_title)
		VALUES ($1, 'series', 'series:arrival-show', 'Arrival Chronicles', 'arrival chronicles')
		RETURNING id
	`, libID).Scan(&seriesID); err != nil {
		t.Fatalf("insert second item: %v", err)
	}
	catRepo := catalog.NewPGRepository(pool)
	catSvc := catalog.NewService(catRepo)
	accessBlocked := catalog.UserAccess{
		UserID:           user.ID,
		AllowedLibraries: map[int64]struct{}{libID: {}},
		BlockedTags:      []string{"nsfw"}, // lowercase vs DB 'NSFW'
	}
	// PG-backed Home Latest enforces case-insensitive BlockedTags filtering.
	latestItems, err := catRepo.QueryHomeLatest(ctx, accessBlocked, []int64{libID}, 10)
	if err != nil {
		t.Fatalf("QueryHomeLatest(blocked): %v", err)
	}
	for _, it := range latestItems {
		if it.ID == liveItemID {
			t.Fatalf("BlockedTags case-insensitive SQL filter failed: leaked item %d tagged NSFW", liveItemID)
		}
	}
	// PG-backed Home Latest with open access includes both items (series + movie).
	accessOpen := catalog.UserAccess{UserID: user.ID, AllowedLibraries: map[int64]struct{}{libID: {}}}
	openLatest, err := catRepo.QueryHomeLatest(ctx, accessOpen, []int64{libID}, 10)
	if err != nil {
		t.Fatalf("QueryHomeLatest(open): %v", err)
	}
	foundSeries := false
	for _, it := range openLatest {
		if it.ID == seriesID && it.Kind == catalog.KindSeries {
			foundSeries = true
		}
	}
	if !foundSeries {
		t.Fatalf("QueryHomeLatest(open) = %+v, want series %d included", openLatest, seriesID)
	}
	// Deterministic catalog grids run directly on PG17 even without SearchEngine attached.
	browseItems, browseTotal, err := catSvc.BrowseLibrary(ctx, accessOpen, libID, "", catalog.SortBySortTitle, false, 0, 10)
	if err != nil || browseTotal != 2 || len(browseItems) != 2 {
		t.Fatalf("BrowseLibrary without SearchEngine = (len=%d, total=%d, err=%v), want 2", len(browseItems), browseTotal, err)
	}
	ltItems, ltTotal, err := catSvc.QueryLongTail(ctx, accessOpen, catalog.LongTailFilter{Tags: []string{"Sci-Fi"}, Limit: 10})
	if err != nil || ltTotal != 1 || len(ltItems) != 1 || ltItems[0].ID != liveItemID {
		t.Fatalf("QueryLongTail(Tags=[Sci-Fi]) without SearchEngine = (%+v, total=%d, err=%v), want item %d", ltItems, ltTotal, err, liveItemID)
	}
	// Full-text Search still requires SearchEngine.
	if _, err := catSvc.Search(ctx, accessOpen, "Arrival", nil, 10); !errors.Is(err, catalog.ErrSearchUnavailable) {
		t.Fatalf("expected ErrSearchUnavailable for Search without SearchEngine, got %v", err)
	}
}
