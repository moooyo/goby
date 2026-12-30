package metadata

import (
	"bytes"
	"context"
	"io"
	"sync"
	"testing"

	"github.com/moooyo/goby/internal/kernel/metacodec"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/pg/pgtest"
	"github.com/moooyo/goby/internal/platform/storage"
)

type boundedTrackingBackend struct {
	mu    sync.Mutex
	files map[string][]byte
	calls []struct {
		rel    string
		offset int64
		length int64
	}
}

type nopMetaReaderAtCloser struct {
	*bytes.Reader
}

func (nopMetaReaderAtCloser) Close() error { return nil }

func (b *boundedTrackingBackend) Stat(_ context.Context, relPath string) (storage.FileEntry, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	raw, ok := b.files[relPath]
	if !ok {
		return storage.FileEntry{}, storage.ErrNotFound
	}
	return storage.FileEntry{RelPath: relPath, Size: int64(len(raw)), MtimeNS: 1}, nil
}

func (b *boundedTrackingBackend) OpenRange(_ context.Context, relPath string, offset, length int64) (io.ReadCloser, error) {
	b.mu.Lock()
	b.calls = append(b.calls, struct {
		rel    string
		offset int64
		length int64
	}{rel: relPath, offset: offset, length: length})
	raw, ok := b.files[relPath]
	b.mu.Unlock()
	if !ok {
		return nil, storage.ErrNotFound
	}
	end := int64(len(raw))
	if length > 0 && offset+length < end {
		end = offset + length
	}
	return io.NopCloser(bytes.NewReader(raw[offset:end])), nil
}

func (b *boundedTrackingBackend) OpenReaderAt(_ context.Context, relPath string) (storage.ReaderAtCloser, int64, error) {
	b.mu.Lock()
	raw, ok := b.files[relPath]
	b.mu.Unlock()
	if !ok {
		return nil, 0, storage.ErrNotFound
	}
	return nopMetaReaderAtCloser{bytes.NewReader(raw)}, int64(len(raw)), nil
}

func (b *boundedTrackingBackend) Walk(context.Context, string, string, int) (storage.WalkPage, error) {
	return storage.WalkPage{}, nil
}

func (b *boundedTrackingBackend) Close() error { return nil }

func (b *boundedTrackingBackend) resetCalls() {
	b.mu.Lock()
	b.calls = nil
	b.mu.Unlock()
}

type optStubProvider struct {
	name    string
	fetchFn func(context.Context, ProviderMetadataRequest) (metacodec.CanonicalMetadata, error)
}

func (p *optStubProvider) Name() string { return p.name }

func (p *optStubProvider) Search(context.Context, ProviderSearchRequest) ([]ProviderCandidate, error) {
	return nil, nil
}

func (p *optStubProvider) Fetch(ctx context.Context, req ProviderMetadataRequest) (metacodec.CanonicalMetadata, error) {
	return p.fetchFn(ctx, req)
}

type scrapePrecheckOnlyRepo struct {
	*memMetadataRepo
	getCalls         int
	parentIDCalls    int
	precheckCalls    int
	precheckResponse ScrapePrecheck
}

func (r *scrapePrecheckOnlyRepo) Get(ctx context.Context, itemID int64) (StoredMetadata, error) {
	r.getCalls++
	return r.memMetadataRepo.Get(ctx, itemID)
}

func (r *scrapePrecheckOnlyRepo) GetParentSeriesExternalIDs(context.Context, int64) (map[string]string, error) {
	r.parentIDCalls++
	return nil, nil
}

func (r *scrapePrecheckOnlyRepo) GetScrapePrecheck(context.Context, int64) (ScrapePrecheck, error) {
	r.precheckCalls++
	return r.precheckResponse, nil
}

func TestRunScraperUsesSingleQueryScrapePrecheckReader(t *testing.T) {
	base := &memMetadataRepo{items: make(map[int64]StoredMetadata)}
	_, _ = base.Save(context.Background(), 202, metacodec.CanonicalMetadata{
		Kind:  metacodec.KindEpisode,
		Title: "Episode 1",
	}, nil)
	repo := &scrapePrecheckOnlyRepo{
		memMetadataRepo: base,
		precheckResponse: ScrapePrecheck{
			Kind:              metacodec.KindEpisode,
			Title:             "Episode 1",
			ExternalIDs:       map[string]string{"tvdb": "999"},
			ParentExternalIDs: map[string]string{"tmdb": "83867", "imdb": "tt9253284"},
		},
	}

	var gotReq ProviderMetadataRequest
	prov := &optStubProvider{
		name: "tmdb",
		fetchFn: func(_ context.Context, req ProviderMetadataRequest) (metacodec.CanonicalMetadata, error) {
			gotReq = req
			return metacodec.CanonicalMetadata{
				Kind:  metacodec.KindEpisode,
				Title: "Kassa",
			}, nil
		},
	}
	svc := NewService(repo, nil, nil)
	svc.RegisterProvider(prov)

	stored, err := svc.RunScraper(context.Background(), 202, "tmdb", ScrapeRequest{
		Kind:          metacodec.KindEpisode,
		SeasonNumber:  1,
		EpisodeNumber: 1,
	})
	if err != nil {
		t.Fatalf("RunScraper: %v", err)
	}
	if stored.Canonical.Title != "Kassa" {
		t.Fatalf("title = %q, want Kassa", stored.Canonical.Title)
	}
	if repo.precheckCalls != 1 {
		t.Fatalf("GetScrapePrecheck calls = %d, want 1", repo.precheckCalls)
	}
	if repo.getCalls != 0 || repo.parentIDCalls != 0 {
		t.Fatalf("expected 0 Get / 0 GetParentSeriesExternalIDs calls, got get=%d parent=%d", repo.getCalls, repo.parentIDCalls)
	}
	if gotReq.ExternalIDs["tmdb_series"] != "83867" || gotReq.ExternalIDs["imdb"] != "tt9253284" {
		t.Fatalf("parent external IDs not propagated from ScrapePrecheck: %+v", gotReq.ExternalIDs)
	}
}

func TestImportSidecarBoundedRangeAndOversizedStampPreSkip(t *testing.T) {
	nfo := []byte(`<movie><title>Bounded Film</title></movie>`)
	poster := append([]byte{0xFF, 0xD8, 0xFF, 0xE0}, bytes.Repeat([]byte("j"), 32)...)

	be := &boundedTrackingBackend{
		files: map[string][]byte{
			"Film/movie.nfo":  nfo,
			"Film/poster.jpg": poster,
		},
	}
	repo := &memMetadataRepo{items: make(map[int64]StoredMetadata)}
	_, _ = repo.Save(context.Background(), 10, metacodec.CanonicalMetadata{Kind: metacodec.KindMovie, Title: "Init"}, nil)
	svc := NewService(repo, blob.NewMemoryStore(), nil)

	_, err := svc.ImportSidecarWithHints(context.Background(), 10, be, "Film/film.mkv", SidecarHints{
		Known:         true,
		MetadataPaths: []string{"Film/movie.nfo"},
		PosterPaths:   []string{"Film/poster.jpg"},
		FileStamps: map[string]SidecarFileStamp{
			"Film/movie.nfo":  {Size: int64(len(nfo)), MtimeNS: 100},
			"Film/poster.jpg": {Size: int64(len(poster)), MtimeNS: 100},
		},
	})
	if err != nil {
		t.Fatalf("ImportSidecarWithHints: %v", err)
	}
	if len(be.calls) != 2 {
		t.Fatalf("calls = %+v, want 2", be.calls)
	}
	if be.calls[0].length != maxSidecarNFOBytes+1 {
		t.Fatalf("NFO OpenRange length = %d, want %d", be.calls[0].length, maxSidecarNFOBytes+1)
	}
	if be.calls[1].length != maxArtworkBytes+1 {
		t.Fatalf("artwork OpenRange length = %d, want %d", be.calls[1].length, maxArtworkBytes+1)
	}

	// Oversized stamped artwork must fail before calling OpenRange at all.
	be.resetCalls()
	_, err = svc.ImportSidecarWithHints(context.Background(), 10, be, "Film/film.mkv", SidecarHints{
		Known:       true,
		PosterPaths: []string{"Film/poster.jpg"},
		FileStamps: map[string]SidecarFileStamp{
			"Film/poster.jpg": {Size: maxArtworkBytes + 1, MtimeNS: 200},
		},
	})
	if err == nil {
		t.Fatal("expected oversized artwork error")
	}
	if len(be.calls) != 0 {
		t.Fatalf("oversized stamped artwork must not call OpenRange, got %+v", be.calls)
	}
}

func TestPG17PersistentSidecarArtworkStampSurvivesRestartAndScrapePrecheck(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.Open(t)
	pgtest.SeedItem(t, pool, 3000, 1, "series", "Andor")
	pgtest.SeedItem(t, pool, 3001, 1, "episode", "Kassa")
	if _, err := pool.Exec(ctx, `
		INSERT INTO catalog_orderings (item_id, scheme, series_id, group_num, item_num)
		VALUES (3001, 'aired', 3000, 1, 1)`); err != nil {
		t.Fatalf("seed ordering: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO catalog_item_external_ids (item_id, provider, ext_id)
		VALUES (3000, 'tmdb', '83867'), (3001, 'tvdb', '555')`); err != nil {
		t.Fatalf("seed external_ids: %v", err)
	}

	repo := NewPGRepository(pool)
	artBlobs := blob.NewMemoryStore()

	// 1. Verify GetScrapePrecheck returns item + parent series external IDs in 1 query.
	pre, err := repo.GetScrapePrecheck(ctx, 3001)
	if err != nil {
		t.Fatalf("GetScrapePrecheck: %v", err)
	}
	if pre.ExternalIDs["tvdb"] != "555" || pre.ParentExternalIDs["tmdb"] != "83867" {
		t.Fatalf("GetScrapePrecheck = %+v", pre)
	}

	// 2. First sidecar import populates both NFO and poster.jpg, persisting _sidecar_artwork_stamps.
	nfoV1 := []byte(`<episodedetails><title>Kassa v1</title></episodedetails>`)
	poster := append([]byte{0xFF, 0xD8, 0xFF, 0xE0}, bytes.Repeat([]byte("p"), 64)...)
	be := &boundedTrackingBackend{
		files: map[string][]byte{
			"Show/S01E01.nfo": nfoV1,
			"Show/poster.jpg": poster,
		},
	}
	svc1 := NewService(repo, artBlobs, nil)
	stored1, err := svc1.ImportSidecarWithHints(ctx, 3001, be, "Show/S01E01.mkv", SidecarHints{
		Known:         true,
		MetadataPaths: []string{"Show/S01E01.nfo"},
		PosterPaths:   []string{"Show/poster.jpg"},
		FileStamps: map[string]SidecarFileStamp{
			"Show/S01E01.nfo": {Size: int64(len(nfoV1)), MtimeNS: 1000},
			"Show/poster.jpg": {Size: int64(len(poster)), MtimeNS: 2000},
		},
	})
	if err != nil {
		t.Fatalf("first ImportSidecarWithHints: %v", err)
	}
	if stored1.Canonical.Artwork["poster"] == "" {
		t.Fatal("expected poster blob key persisted")
	}
	// Internal _sidecar_artwork_stamps must NEVER leak into public Canonical.Extra.
	if _, leaked := stored1.Canonical.Extra[extraSidecarArtworkStampsKey]; leaked {
		t.Fatalf("_sidecar_artwork_stamps leaked into Canonical.Extra: %+v", stored1.Canonical.Extra)
	}

	// 3. Simulate server restart (brand-new Service with cold RAM caches) + editing ONLY .nfo.
	//    Unchanged poster.jpg must be reused from persistent PG stamp + local CAS Stat
	//    with ZERO OpenRange calls on poster.jpg!
	nfoV2 := []byte(`<episodedetails><title>Kassa v2</title></episodedetails>`)
	be.files["Show/S01E01.nfo"] = nfoV2
	be.resetCalls()

	svc2 := NewService(repo, artBlobs, nil)
	stored2, err := svc2.ImportSidecarWithHints(ctx, 3001, be, "Show/S01E01.mkv", SidecarHints{
		Known:         true,
		MetadataPaths: []string{"Show/S01E01.nfo"},
		PosterPaths:   []string{"Show/poster.jpg"},
		FileStamps: map[string]SidecarFileStamp{
			"Show/S01E01.nfo": {Size: int64(len(nfoV2)), MtimeNS: 3000},
			"Show/poster.jpg": {Size: int64(len(poster)), MtimeNS: 2000},
		},
	})
	if err != nil {
		t.Fatalf("restarted ImportSidecarWithHints: %v", err)
	}
	if stored2.Canonical.Title != "Kassa v2" || stored2.Canonical.Artwork["poster"] != stored1.Canonical.Artwork["poster"] {
		t.Fatalf("restarted import mismatch: title=%q poster=%q", stored2.Canonical.Title, stored2.Canonical.Artwork["poster"])
	}
	for _, call := range be.calls {
		if call.rel == "Show/poster.jpg" {
			t.Fatalf("unchanged poster.jpg was re-read from cold storage after restart: %+v", be.calls)
		}
	}
	if len(be.calls) != 1 || be.calls[0].rel != "Show/S01E01.nfo" {
		t.Fatalf("expected only NFO read after restart, got %+v", be.calls)
	}
}
