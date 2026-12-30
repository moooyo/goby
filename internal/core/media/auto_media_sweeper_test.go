package media_test

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/ingest"
	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/core/media"
	"github.com/moooyo/goby/internal/core/metadata"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/pg/pgtest"
	"github.com/moooyo/goby/internal/platform/storage"
)

func encodeTestJPEG(t *testing.T, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 16, 16))
	for y := range 16 {
		for x := range 16 {
			img.Set(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatalf("encode jpeg: %v", err)
	}
	return buf.Bytes()
}

type stubAutoMediaRepo struct {
	mu              sync.Mutex
	posterQueue     []media.PendingAutoMediaAsset
	previewQueue    []media.PendingAutoMediaAsset
	markedPoster    map[int64]int32
	markedPreview   map[int64]int32
	failedPoster    map[int64]time.Duration
	failedPreview   map[int64]time.Duration
	curatedItems    map[int64]bool
	generatedByItem map[int64]string
	order           []string
}

func newStubAutoMediaRepo() *stubAutoMediaRepo {
	return &stubAutoMediaRepo{
		markedPoster:    make(map[int64]int32),
		markedPreview:   make(map[int64]int32),
		failedPoster:    make(map[int64]time.Duration),
		failedPreview:   make(map[int64]time.Duration),
		curatedItems:    make(map[int64]bool),
		generatedByItem: make(map[int64]string),
	}
}

func (r *stubAutoMediaRepo) ClaimPendingAutoPosterAssets(_ context.Context, afterID int64, _ int, _ bool) ([]media.PendingAutoMediaAsset, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []media.PendingAutoMediaAsset
	for _, a := range r.posterQueue {
		if a.AssetID > afterID && r.markedPoster[a.AssetID] < a.MediaRevision {
			if _, failed := r.failedPoster[a.AssetID]; !failed {
				out = append(out, a)
			}
		}
	}
	return out, nil
}

func (r *stubAutoMediaRepo) MarkAutoPosterRevision(_ context.Context, assetID int64, rev int32) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.markedPoster[assetID] = rev
	return nil
}

func (r *stubAutoMediaRepo) RecordAutoPosterFailure(_ context.Context, assetID int64, _ int32, retryAfter time.Duration) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.failedPoster[assetID] = retryAfter
	return nil
}

func (r *stubAutoMediaRepo) ClaimPendingAutoPreviewAssets(_ context.Context, afterID int64, _ int) ([]media.PendingAutoMediaAsset, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []media.PendingAutoMediaAsset
	for _, a := range r.previewQueue {
		if a.AssetID > afterID && r.markedPreview[a.AssetID] < a.MediaRevision {
			if _, failed := r.failedPreview[a.AssetID]; !failed {
				out = append(out, a)
			}
		}
	}
	return out, nil
}

func (r *stubAutoMediaRepo) MarkAutoPreviewRevision(_ context.Context, assetID int64, rev int32) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.markedPreview[assetID] = rev
	return nil
}

func (r *stubAutoMediaRepo) RecordAutoPreviewFailure(_ context.Context, assetID int64, _ int32, retryAfter time.Duration) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.failedPreview[assetID] = retryAfter
	return nil
}

func (r *stubAutoMediaRepo) ItemBackgroundPreviewState(_ context.Context, itemID int64) (bool, bool, int32, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.curatedItems[itemID], r.generatedByItem[itemID] != "", 1, nil
}

func (r *stubAutoMediaRepo) UpsertGeneratedStagePreview(_ context.Context, _, itemID int64, blobKey string, _ int64, _ int32, onlyIfAbsent bool) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.curatedItems[itemID] {
		return false, nil
	}
	if onlyIfAbsent && r.generatedByItem[itemID] != "" {
		return false, nil
	}
	r.generatedByItem[itemID] = blobKey
	return true, nil
}

func (r *stubAutoMediaRepo) ResetLibraryAutoMedia(_ context.Context, _ int64, posters, previews, _ bool) (int, int, error) {
	p, v := 0, 0
	if posters {
		p = len(r.posterQueue)
	}
	if previews {
		v = len(r.previewQueue)
	}
	return p, v, nil
}

type stubArtworkWriter struct {
	mu       sync.Mutex
	store    blob.Store
	needs    map[int64]bool
	bound    map[int64]string
	replace  map[int64]bool
}

func (w *stubArtworkWriter) StoreGeneratedArtwork(ctx context.Context, data []byte) (string, error) {
	key, _, err := w.store.Put(ctx, bytes.NewReader(data))
	return key, err
}

func (w *stubArtworkWriter) NeedsGeneratedArtwork(_ context.Context, itemID int64, _ bool) (bool, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.needs[itemID], nil
}

func (w *stubArtworkWriter) BindGeneratedArtworkBlob(_ context.Context, itemID int64, blobKey string, allowReplaceAuto bool) (bool, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.bound[itemID] = blobKey
	w.replace[itemID] = allowReplaceAuto
	w.needs[itemID] = false
	return true, nil
}

func TestAutoMediaSweeperOrderingPropagationCuratedSkipAndPermanentErrors(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	mem := storage.NewMemoryBackend()
	defer mem.Close()
	derivedBlobs := blob.NewMemoryStore()
	artBlobs := blob.NewMemoryStore()

	repo := newStubAutoMediaRepo()
	repo.curatedItems[202] = true // curated background clip must skip encoding

	epAsset := media.PendingAutoMediaAsset{
		AssetID:        1,
		LibraryID:      10,
		LibraryKind:    "tv",
		ItemID:         201,
		ItemKind:       "episode",
		ParentID:       301,
		SeriesID:       401,
		RelPath:        "Show/S01E01.mp4",
		MediaRevision:  1,
		HasVideoStream: true,
	}
	curatedAsset := media.PendingAutoMediaAsset{
		AssetID:        2,
		LibraryID:      10,
		LibraryKind:    "movie",
		ItemID:         202,
		ItemKind:       "movie",
		RelPath:        "Movie/curated.mp4",
		MediaRevision:  1,
		HasVideoStream: true,
	}
	audioOnly := media.PendingAutoMediaAsset{
		AssetID:        3,
		LibraryID:      10,
		LibraryKind:    "mixed",
		ItemID:         203,
		ItemKind:       "track",
		RelPath:        "Audio/song.flac",
		MediaRevision:  1,
		HasVideoStream: false,
	}
	corruptAsset := media.PendingAutoMediaAsset{
		AssetID:        4,
		LibraryID:      10,
		LibraryKind:    "movie",
		ItemID:         204,
		ItemKind:       "movie",
		RelPath:        "Movie/broken.mp4",
		MediaRevision:  1,
		HasVideoStream: true,
	}
	repo.posterQueue = []media.PendingAutoMediaAsset{epAsset, audioOnly, corruptAsset}
	repo.previewQueue = []media.PendingAutoMediaAsset{epAsset, curatedAsset, audioOnly}

	artWriter := &stubArtworkWriter{
		store:   artBlobs,
		needs:   map[int64]bool{201: true, 301: true, 401: true, 204: true},
		bound:   make(map[int64]string),
		replace: make(map[int64]bool),
	}

	var pressure atomic.Bool
	pressure.Store(true)
	var captureCalls, previewCalls atomic.Int32
	var eventsMu sync.Mutex
	var events []string
	recordEvent := func(e string) {
		eventsMu.Lock()
		events = append(events, e)
		eventsMu.Unlock()
	}

	jpegData := encodeTestJPEG(t, color.RGBA{R: 200, G: 120, B: 60, A: 255})

	sweeper := media.NewAutoMediaSweeper(repo, media.AutoMediaSweeperConfig{
		PosterConcurrency:  1,
		PreviewConcurrency: 1,
		FallbackInterval:   time.Hour,
		PlaybackPressure:   pressure.Load,
		DerivedBlobs:       derivedBlobs,
		Artwork:            artWriter,
		TargetResolver: func(context.Context, int64) (ingest.LibraryTarget, error) {
			return ingest.LibraryTarget{LibraryID: 10, Kind: "movie", Backend: mem}, nil
		},
		CapturePosterFn: func(_ context.Context, _ storage.Backend, a media.PendingAutoMediaAsset) ([]byte, error) {
			captureCalls.Add(1)
			recordEvent("poster:" + a.RelPath)
			if a.AssetID == 4 {
				return nil, jobs.PermanentError(errors.New("corrupt stream"))
			}
			return jpegData, nil
		},
		BuildPreviewClipFn: func(_ context.Context, _ storage.Backend, a media.PendingAutoMediaAsset) ([]byte, error) {
			previewCalls.Add(1)
			recordEvent("preview:" + a.RelPath)
			return []byte("fake-faststart-mp4-bytes"), nil
		},
	})

	sweeper.Start(ctx)
	defer sweeper.Stop()

	// While playback pressure is active, zero jobs may run.
	time.Sleep(80 * time.Millisecond)
	if captureCalls.Load() != 0 || previewCalls.Load() != 0 {
		t.Fatalf("expected sweeper to pause under playback pressure, got capture=%d preview=%d", captureCalls.Load(), previewCalls.Load())
	}

	// Release pressure and wait for sweep to drain.
	pressure.Store(false)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		repo.mu.Lock()
		done := repo.markedPoster[1] == 1 && repo.markedPoster[3] == 1 &&
			repo.failedPoster[4] == jobs.NoRetry &&
			repo.markedPreview[1] == 1 && repo.markedPreview[2] == 1 && repo.markedPreview[3] == 1
		repo.mu.Unlock()
		if done {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	// Verify posters ran ahead of previews.
	eventsMu.Lock()
	gotEvents := append([]string(nil), events...)
	eventsMu.Unlock()
	if len(gotEvents) != 3 || gotEvents[0] != "poster:Show/S01E01.mp4" || gotEvents[1] != "poster:Movie/broken.mp4" || gotEvents[2] != "preview:Show/S01E01.mp4" {
		t.Fatalf("unexpected execution order (curated & audio-only must skip I/O): %v", gotEvents)
	}

	// Verify episode poster propagated single blobKey to season (301) and series (401).
	artWriter.mu.Lock()
	epKey := artWriter.bound[201]
	seasonKey := artWriter.bound[301]
	seriesKey := artWriter.bound[401]
	epReplace := artWriter.replace[201]
	seriesReplace := artWriter.replace[401]
	artWriter.mu.Unlock()
	if epKey == "" || seasonKey != epKey || seriesKey != epKey {
		t.Fatalf("expected shared poster blob across episode/season/series, got ep=%q season=%q series=%q", epKey, seasonKey, seriesKey)
	}
	if !epReplace || seriesReplace {
		t.Fatalf("expected allowReplaceAuto=true for episode (%v) and false for parent series (%v)", epReplace, seriesReplace)
	}

	// Verify episode preview propagated to parent series (401) and never overwrote curated (202).
	repo.mu.Lock()
	epPreview := repo.generatedByItem[201]
	seriesPreview := repo.generatedByItem[401]
	curatedPreview := repo.generatedByItem[202]
	repo.mu.Unlock()
	if epPreview == "" || seriesPreview != epPreview {
		t.Fatalf("expected shared generated preview across episode/series, got ep=%q series=%q", epPreview, seriesPreview)
	}
	if curatedPreview != "" {
		t.Fatalf("curated item 202 must never be overwritten, got %q", curatedPreview)
	}
}

func TestPG17AutoMediaSchemaArtworkAndSweeperStore(t *testing.T) {
	pool := pgtest.Open(t)
	ctx := context.Background()

	catRepo := catalog.NewPGRepository(pool)
	mediaStore := media.NewPGMediaStore(pool)
	metaRepo := metadata.NewPGRepository(pool)
	artBlobs := blob.NewMemoryStore()
	customBlobs := blob.NewMemoryStore()
	metaSvc := metadata.NewService(metaRepo, customBlobs, metadata.WithImportedArtwork(artBlobs))

	// 1. Create movie library with toggles disabled, then enable via UpdateLibraryRecord;
	//    music library must always force auto flags false.
	movieLib, err := catRepo.CreateLibraryRecord(ctx, catalog.CreateLibraryRecordParams{
		Name:               "Personal Videos",
		Kind:               "movie",
		StorageURI:         "/media/personal",
		AutoPosterEnabled:  false,
		AutoPreviewEnabled: false,
	})
	if err != nil {
		t.Fatalf("CreateLibraryRecord(movie): %v", err)
	}
	if movieLib.AutoPosterEnabled || movieLib.AutoPreviewEnabled {
		t.Fatalf("expected false flags on create, got %+v", movieLib)
	}

	musicLib, err := catRepo.CreateLibraryRecord(ctx, catalog.CreateLibraryRecordParams{
		Name:               "Music",
		Kind:               "music",
		StorageURI:         "/media/music",
		AutoPosterEnabled:  true,
		AutoPreviewEnabled: true,
	})
	if err != nil {
		t.Fatalf("CreateLibraryRecord(music): %v", err)
	}
	if musicLib.AutoPosterEnabled || musicLib.AutoPreviewEnabled {
		t.Fatalf("music library must force auto flags false, got %+v", musicLib)
	}

	// Seed one probed video movie asset and one scrape-pending movie asset.
	var item1ID, item2ID, ver1ID, ver2ID, asset1ID, asset2ID int64
	if err := pool.QueryRow(ctx, `
		INSERT INTO catalog_items (library_id, kind, canonical_key, title, sort_title, metadata_scrape_pending)
		VALUES ($1, 'movie', 'movie:clip-1', 'Clip One', 'clip one', FALSE)
		RETURNING id`, movieLib.ID).Scan(&item1ID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO catalog_items (library_id, kind, canonical_key, title, sort_title, metadata_scrape_pending)
		VALUES ($1, 'movie', 'movie:clip-2', 'Clip Two', 'clip two', TRUE)
		RETURNING id`, movieLib.ID).Scan(&item2ID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO media_versions (item_id, label, is_default) VALUES ($1, 'Default', TRUE) RETURNING id`, item1ID).Scan(&ver1ID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO media_versions (item_id, label, is_default) VALUES ($1, 'Default', TRUE) RETURNING id`, item2ID).Scan(&ver2ID); err != nil {
		t.Fatal(err)
	}
	videoStreams := `[{"stream_index":0,"kind":"video","codec":"h264","width":1920,"height":1080}]`
	if err := pool.QueryRow(ctx, `
		INSERT INTO media_assets (library_id, rel_path, file_size, mtime_ns, status, probe_source, duration_ms, streams)
		VALUES ($1, 'clip1.mp4', 1024, 1, 'active', 'rust', 60000, $2::jsonb)
		RETURNING id`, movieLib.ID, videoStreams).Scan(&asset1ID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO media_assets (library_id, rel_path, file_size, mtime_ns, status, probe_source, duration_ms, streams)
		VALUES ($1, 'clip2.mp4', 1024, 1, 'active', 'rust', 60000, $2::jsonb)
		RETURNING id`, movieLib.ID, videoStreams).Scan(&asset2ID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO playable_segments (version_id, part_index, asset_id) VALUES ($1, 0, $2), ($3, 0, $4)`, ver1ID, asset1ID, ver2ID, asset2ID); err != nil {
		t.Fatal(err)
	}

	// Disabled library yields zero claimed assets and ResetLibraryAutoMedia returns ErrAutoMediaDisabled.
	if claimed, err := mediaStore.ClaimPendingAutoPosterAssets(ctx, 0, 10, false); err != nil || len(claimed) != 0 {
		t.Fatalf("disabled library claim = (%d, %v), want 0", len(claimed), err)
	}
	if _, _, err := mediaStore.ResetLibraryAutoMedia(ctx, movieLib.ID, true, false, false); !errors.Is(err, media.ErrAutoMediaDisabled) {
		t.Fatalf("expected ErrAutoMediaDisabled, got %v", err)
	}
	if _, _, err := mediaStore.ResetLibraryAutoMedia(ctx, musicLib.ID, true, false, false); !errors.Is(err, media.ErrAutoMediaNotApplicable) {
		t.Fatalf("expected ErrAutoMediaNotApplicable for music, got %v", err)
	}

	// Enable both toggles on movieLib.
	tVal := true
	updatedLib, err := catRepo.UpdateLibraryRecord(ctx, movieLib.ID, catalog.UpdateLibraryRecordParams{
		AutoPosterEnabled:  &tVal,
		AutoPreviewEnabled: &tVal,
	})
	if err != nil || !updatedLib.AutoPosterEnabled || !updatedLib.AutoPreviewEnabled {
		t.Fatalf("UpdateLibraryRecord enable: (%+v, %v)", updatedLib, err)
	}

	// waitForScrape=true must claim only asset1 (item2 still scrape pending); waitForScrape=false claims both.
	claimedWait, err := mediaStore.ClaimPendingAutoPosterAssets(ctx, 0, 10, true)
	if err != nil || len(claimedWait) != 1 || claimedWait[0].AssetID != asset1ID || !claimedWait[0].HasVideoStream {
		t.Fatalf("ClaimPendingAutoPosterAssets(waitForScrape=true) = (%+v, %v)", claimedWait, err)
	}
	claimedAll, err := mediaStore.ClaimPendingAutoPosterAssets(ctx, 0, 10, false)
	if err != nil || len(claimedAll) != 2 {
		t.Fatalf("ClaimPendingAutoPosterAssets(waitForScrape=false) = (%d, %v), want 2", len(claimedAll), err)
	}

	// 2. Test generated artwork semantics: dual slot binding, non-locking, no extra leak,
	//    real upload overrides and protects slot, manual delete locks artwork.
	key1, err := metaSvc.StoreGeneratedArtwork(ctx, encodeTestJPEG(t, color.RGBA{R: 10, G: 100, B: 200, A: 255}))
	if err != nil {
		t.Fatalf("StoreGeneratedArtwork #1: %v", err)
	}
	changed, err := metaSvc.BindGeneratedArtworkBlob(ctx, item1ID, key1, true)
	if err != nil || !changed {
		t.Fatalf("BindGeneratedArtworkBlob #1 = (%v, %v), want true", changed, err)
	}
	stored, err := metaSvc.Get(ctx, item1ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Canonical.Artwork["poster"] != key1 || stored.Canonical.Artwork["backdrop"] != key1 {
		t.Fatalf("expected single blobKey bound to both poster+backdrop, got %+v", stored.Canonical.Artwork)
	}
	if len(stored.LockedFields) != 0 {
		t.Fatalf("auto poster must never lock artwork, got locked=%v", stored.LockedFields)
	}
	if _, leaked := stored.Canonical.Extra["_auto_artwork_slots"]; leaked {
		t.Fatalf("_auto_artwork_slots must not leak into Canonical.Extra: %+v", stored.Canonical.Extra)
	}

	// Replacing prior auto-poster with a newer frame works when allowReplaceAuto=true.
	key2, err := metaSvc.StoreGeneratedArtwork(ctx, encodeTestJPEG(t, color.RGBA{R: 40, G: 200, B: 80, A: 255}))
	if err != nil {
		t.Fatal(err)
	}
	if changed, err := metaSvc.BindGeneratedArtworkBlob(ctx, item1ID, key2, true); err != nil || !changed {
		t.Fatalf("replace prior auto artwork = (%v, %v), want true", changed, err)
	}

	// Manual upload locks artwork and must never be overwritten by auto poster.
	realJPEG := encodeTestJPEG(t, color.RGBA{R: 250, G: 20, B: 20, A: 255})
	if _, err := metaSvc.UploadArtwork(ctx, item1ID, "poster", realJPEG); err != nil {
		t.Fatalf("UploadArtwork: %v", err)
	}
	if needs, err := metaSvc.NeedsGeneratedArtwork(ctx, item1ID, true); err != nil || needs {
		t.Fatalf("locked item must not need generated artwork: (%v, %v)", needs, err)
	}
	if changed, err := metaSvc.BindGeneratedArtworkBlob(ctx, item1ID, key1, true); err != nil || changed {
		t.Fatalf("locked item must not be overwritten: (%v, %v)", changed, err)
	}

	// 3. Test generated stage preview upsert & curated protection.
	genPreviewKey := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	curPreviewKey := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	if updated, err := mediaStore.UpsertGeneratedStagePreview(ctx, movieLib.ID, item1ID, genPreviewKey, 12345, 1, false); err != nil || !updated {
		t.Fatalf("UpsertGeneratedStagePreview = (%v, %v), want true", updated, err)
	}
	hasCur, hasGen, rev, err := mediaStore.ItemBackgroundPreviewState(ctx, item1ID)
	if err != nil || hasCur || !hasGen || rev != 1 {
		t.Fatalf("ItemBackgroundPreviewState = (cur=%v gen=%v rev=%d err=%v)", hasCur, hasGen, rev, err)
	}
	// Replace with curated clip; subsequent generated upsert must refuse to overwrite.
	if _, err := pool.Exec(ctx, `UPDATE catalog_items SET stage_previews = $2::jsonb WHERE id = $1`,
		item1ID, `[{"slug":"background","blob_key":"`+curPreviewKey+`","size":999}]`); err != nil {
		t.Fatal(err)
	}
	if updated, err := mediaStore.UpsertGeneratedStagePreview(ctx, movieLib.ID, item1ID, genPreviewKey, 12345, 2, false); err != nil || updated {
		t.Fatalf("generated preview must not overwrite curated clip: (%v, %v)", updated, err)
	}

	// Mark revisions complete, then verify ResetLibraryAutoMedia(force=true) resets both assets.
	_ = mediaStore.MarkAutoPosterRevision(ctx, asset1ID, 1)
	_ = mediaStore.MarkAutoPreviewRevision(ctx, asset1ID, 1)
	pReset, vReset, err := mediaStore.ResetLibraryAutoMedia(ctx, movieLib.ID, true, true, true)
	if err != nil || pReset != 2 || vReset != 2 {
		t.Fatalf("ResetLibraryAutoMedia(force=true) = (%d, %d, %v), want (2, 2, nil)", pReset, vReset, err)
	}
}
