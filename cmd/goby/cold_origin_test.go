package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	adminapi "github.com/moooyo/goby/internal/api/admin"
	"github.com/moooyo/goby/internal/compat/emby"
	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/ingest"
	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/core/media"
	"github.com/moooyo/goby/internal/core/metadata"
	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/kernel/metacodec"
	"github.com/moooyo/goby/internal/kernel/probe"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/pg"
	"github.com/moooyo/goby/internal/platform/pg/pgtest"
	"github.com/moooyo/goby/internal/platform/storage"
)

// denyAllOriginBackend fails the test if ANY media storage I/O method is invoked.
type denyAllOriginBackend struct {
	t     *testing.T
	calls atomic.Int64
}

func (d *denyAllOriginBackend) record(op, relPath string) error {
	d.calls.Add(1)
	d.t.Errorf("unexpected cold-origin storage call %s(%q) during non-playback steady state", op, relPath)
	return fmt.Errorf("cold origin denied: %s(%q)", op, relPath)
}

func (d *denyAllOriginBackend) Walk(_ context.Context, prefix, _ string, _ int) (storage.WalkPage, error) {
	return storage.WalkPage{}, d.record("Walk", prefix)
}

func (d *denyAllOriginBackend) Stat(_ context.Context, relPath string) (storage.FileEntry, error) {
	return storage.FileEntry{}, d.record("Stat", relPath)
}

func (d *denyAllOriginBackend) OpenRange(_ context.Context, relPath string, _, _ int64) (io.ReadCloser, error) {
	return nil, d.record("OpenRange", relPath)
}

func (d *denyAllOriginBackend) OpenReaderAt(_ context.Context, relPath string) (storage.ReaderAtCloser, int64, error) {
	return nil, 0, d.record("OpenReaderAt", relPath)
}

func (d *denyAllOriginBackend) Close() error { return nil }

// denyBackendOpener implements storage.BackendOpener for the real
// media.NewPGAssetResolver so every interface method (ResolveAssetMeta,
// ResolveDirectMeta, BackendForLibrary, BackendForURI, ResolveAsset) exercises
// production PG wiring while failing immediately if any route opens a backend.
type denyBackendOpener struct {
	t            *testing.T
	origin       *denyAllOriginBackend
	backendOpens atomic.Int64
}

var _ storage.BackendOpener = (*denyBackendOpener)(nil)

func (o *denyBackendOpener) BackendForURI(uri string) (storage.Backend, error) {
	o.backendOpens.Add(1)
	o.t.Errorf("unexpected BackendForURI(%q) during non-playback steady state", uri)
	return o.origin, nil
}

type coldOriginCatalogRepo struct {
	catalog.UnimplementedRepository
	mu       sync.RWMutex
	lib      catalog.LibraryView
	items    map[int64]*catalog.ItemDetail
	metaRepo metadata.Repository
}

func (r *coldOriginCatalogRepo) ListLibraries(context.Context) ([]catalog.LibraryView, error) {
	return []catalog.LibraryView{r.lib}, nil
}

func (r *coldOriginCatalogRepo) LoadLibraryItems(context.Context, int64) ([]catalog.ItemSummary, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]catalog.ItemSummary, 0, len(r.items))
	for _, d := range r.items {
		out = append(out, d.ItemSummary)
	}
	return out, nil
}

func (r *coldOriginCatalogRepo) LoadItemsByIDs(_ context.Context, _ int64, ids []int64) ([]catalog.ItemSummary, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]catalog.ItemSummary, 0, len(ids))
	for _, id := range ids {
		if d, ok := r.items[id]; ok {
			out = append(out, d.ItemSummary)
		}
	}
	return out, nil
}

func (r *coldOriginCatalogRepo) GetItemDetail(_ context.Context, itemID int64) (*catalog.ItemDetail, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	d, ok := r.items[itemID]
	if !ok {
		return nil, catalog.ErrNotFound
	}
	cp := *d
	if r.metaRepo != nil {
		if stored, err := r.metaRepo.Get(context.Background(), itemID); err == nil {
			if stored.Canonical.Title != "" {
				cp.Title = stored.Canonical.Title
			}
			cp.Overview = stored.Canonical.Overview
		}
	}
	return &cp, nil
}

// QueryLongTail and QueryLibrary implement catalog.Repository grid paths
// so steady-state browse routes succeed without an attached search engine.
func (r *coldOriginCatalogRepo) QueryLongTail(context.Context, catalog.UserAccess, catalog.LongTailFilter) ([]catalog.ItemSummary, int, error) {
	return nil, 0, nil
}

func (r *coldOriginCatalogRepo) QueryLibrary(context.Context, catalog.UserAccess, int64, catalog.ItemKind, catalog.SortField, bool, int, int) ([]catalog.ItemSummary, int, error) {
	return nil, 0, nil
}

func (r *coldOriginCatalogRepo) QuerySearchFallback(_ context.Context, _ catalog.UserAccess, _ []int64, query string, _ []catalog.ItemKind, _ int) ([]catalog.ItemSummary, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	q := strings.ToLower(strings.TrimSpace(query))
	var out []catalog.ItemSummary
	for _, d := range r.items {
		if q == "" || strings.Contains(strings.ToLower(d.Title), q) {
			out = append(out, d.ItemSummary)
		}
	}
	return out, nil
}

type coldOriginLibraryStore struct {
	mu   sync.Mutex
	next int64
	recs []catalog.LibraryAdminRecord
}

func (s *coldOriginLibraryStore) ListLibraryAdminRecords(context.Context) ([]catalog.LibraryAdminRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]catalog.LibraryAdminRecord(nil), s.recs...), nil
}

func (s *coldOriginLibraryStore) CreateLibraryRecord(_ context.Context, params catalog.CreateLibraryRecordParams) (catalog.LibraryAdminRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.next++
	rec := catalog.LibraryAdminRecord{
		ID:                 s.next,
		Name:               params.Name,
		Kind:               params.Kind,
		StorageURI:         params.StorageURI,
		AutoPosterEnabled:  params.AutoPosterEnabled,
		AutoPreviewEnabled: params.AutoPreviewEnabled,
	}
	s.recs = append(s.recs, rec)
	return rec, nil
}

func (s *coldOriginLibraryStore) UpdateLibraryRecord(context.Context, int64, catalog.UpdateLibraryRecordParams) (catalog.LibraryAdminRecord, error) {
	return catalog.LibraryAdminRecord{}, catalog.ErrLibraryNotFound
}

func (s *coldOriginLibraryStore) DeleteLibraryRecord(context.Context, int64) error {
	return catalog.ErrLibraryNotFound
}

// TestSteadyStateZeroColdOriginAccess verifies the cold-origin invariant end to
// end: after ingest completes, starting the node, browsing via API v1 & Emby
// (including items with pending probes), serving artwork/resized images/BIF/
// subtitles/fonts/L2-indexed manifests, creating libraries, editing metadata,
// running online metadata_scrape, exporting metadata archives, scraping
// Prometheus metrics, and running BlobGC perform ZERO media storage accesses.
func TestSteadyStateZeroColdOriginAccess(t *testing.T) {
	ctx := context.Background()

	// Encode a valid 16x16 JPEG poster for BlobStore + ImageService resize test.
	img := image.NewRGBA(image.Rect(0, 0, 16, 16))
	for y := range 16 {
		for x := range 16 {
			img.Set(x, y, color.RGBA{R: 40, G: 120, B: 200, A: 255})
		}
	}
	var jpgBuf bytes.Buffer
	if err := jpeg.Encode(&jpgBuf, img, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatalf("encode jpeg: %v", err)
	}

	memBlobs := blob.NewMemoryStore()
	posterKey, _, err := memBlobs.Put(ctx, bytes.NewReader(jpgBuf.Bytes()))
	if err != nil {
		t.Fatalf("put poster blob: %v", err)
	}
	bifKey, _, err := memBlobs.Put(ctx, bytes.NewReader([]byte("\x89BIF\r\n\x1a\nfake-bif-payload")))
	if err != nil {
		t.Fatalf("put bif blob: %v", err)
	}
	subKey, _, err := memBlobs.Put(ctx, bytes.NewReader([]byte("WEBVTT\n\n00:00:01.000 --> 00:00:03.000\nCold origin stays asleep.\n")))
	if err != nil {
		t.Fatalf("put subtitle blob: %v", err)
	}
	fontKey, _, err := memBlobs.Put(ctx, bytes.NewReader([]byte("OTTO-fake-font-bytes")))
	if err != nil {
		t.Fatalf("put font blob: %v", err)
	}
	themeVideoBytes := []byte("fake-mp4-stage-preview-bytes")
	themeVideoKey, _, err := memBlobs.Put(ctx, bytes.NewReader(themeVideoBytes))
	if err != nil {
		t.Fatalf("put stage preview blob: %v", err)
	}
	stagePreviewMtime := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC).UnixNano()
	stagePreviews101 := []catalog.StagePreviewRecord{{
		Slug:    "theme-video",
		BlobKey: themeVideoKey,
		Size:    int64(len(themeVideoBytes)),
		MtimeNS: stagePreviewMtime,
	}}
	violationsBefore := storage.ColdOriginViolations()

	// Mock TMDB server for pure online metadata_scrape.
	var tmdbHits atomic.Int32
	tmdbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tmdbHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "/search/movie"):
			_, _ = w.Write([]byte(`{"results":[{"id":27205,"title":"Inception","release_date":"2010-07-16"}]}`))
		case strings.Contains(r.URL.Path, "/movie/27205"):
			_, _ = w.Write([]byte(`{"id":27205,"title":"Inception","overview":"Scraped without touching NAS","release_date":"2010-07-16","runtime":148}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer tmdbSrv.Close()

	pool := pgtest.Open(t)
	pgtest.SeedLibrary(t, pool, 1, "Movies", "movie", "file:///unmounted-nas/movies")
	pgtest.SeedItem(t, pool, 101, 1, "movie", "Inception")
	pgtest.SeedItem(t, pool, 102, 1, "movie", "Pending Movie")

	spRaw, err := json.Marshal(stagePreviews101)
	if err != nil {
		t.Fatalf("marshal stage previews: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE catalog_items SET stage_previews = $2::jsonb WHERE id = $1`, int64(101), string(spRaw)); err != nil {
		t.Fatalf("seed stage_previews: %v", err)
	}
	streams1001, err := pg.EncodeAssetStreams([]pg.AssetStreamJSON{
		{StreamIndex: 0, Kind: "video", Codec: "h264", Width: 1920, Height: 1080},
		{StreamIndex: 2, Kind: "subtitle", Codec: "webvtt", Language: "en", IsExternal: true, BlobKey: subKey},
	})
	if err != nil {
		t.Fatalf("encode streams: %v", err)
	}
	atts1001, err := pg.EncodeAssetAttachments([]pg.AssetAttachmentJSON{
		{Filename: media.TrickplayBIFFilename, MimeType: media.ContentTypeBIF, BlobKey: bifKey},
		{Filename: "DemoFont.otf", MimeType: "font/otf", BlobKey: fontKey},
	})
	if err != nil {
		t.Fatalf("encode attachments: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO media_assets (id, library_id, rel_path, file_size, mtime_ns, container, duration_ms, media_revision, status, probe_source, streams, attachments)
		VALUES
			(1001, 1, 'Inception (2010)/Inception.mp4', $1, 1000, 'mp4', 60000, 1, 'active', 'rust', $2::jsonb, $3::jsonb),
			(1002, 1, 'Pending (2025)/Pending.mkv', $1, 1000, 'mkv', 0, 1, 'active', 'pending', '[]'::jsonb, '[]'::jsonb)`,
		int64(1<<20), streams1001, atts1001,
	); err != nil {
		t.Fatalf("seed media_assets: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO media_versions (id, item_id, label, is_default, duration_ms, primary_asset_id)
		VALUES (10, 101, '4K', true, 60000, 1001), (11, 102, 'default', true, 0, 1002)`); err != nil {
		t.Fatalf("seed media_versions: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO playable_segments (version_id, part_index, asset_id, start_ms, end_ms)
		VALUES (10, 0, 1001, 0, 60000), (11, 0, 1002, 0, 0)`); err != nil {
		t.Fatalf("seed playable_segments: %v", err)
	}

	metaRepo := metadata.NewPGRepository(pool)
	if _, err := metaRepo.Save(ctx, 101, metacodec.CanonicalMetadata{
		Kind:        "movie",
		Title:       "Inception",
		ReleaseYear: 2010,
		Artwork:     map[string]string{"poster": posterKey},
	}, nil); err != nil {
		t.Fatalf("seed metadata repo: %v", err)
	}

	catRepo := &coldOriginCatalogRepo{
		lib:      catalog.LibraryView{ID: 1, Name: "Movies", Kind: "movie", ItemCount: 2},
		metaRepo: metaRepo,
		items: map[int64]*catalog.ItemDetail{
			101: {
				ItemSummary: catalog.ItemSummary{
					ID:            101,
					LibraryID:     1,
					Kind:          catalog.KindMovie,
					Title:         "Inception",
					SortTitle:     "inception",
					ReleaseYear:   2010,
					DurationMS:    60_000,
					PosterBlobKey: posterKey,
				},
				StagePreviews: stagePreviews101,
				Versions: []catalog.MediaVersion{{
					ID:        10,
					ItemID:    101,
					Label:     "4K",
					IsDefault: true,
					Assets: []catalog.MediaAsset{{
						ID:            1001,
						VersionID:     10,
						LibraryID:     1,
						RelPath:       "Inception (2010)/Inception.mp4",
						Container:     "mp4",
						DurationMS:    60_000,
						MediaRevision: 1,
						Status:        "active",
						ProbeSource:   probe.SourceRust,
						Streams: []catalog.MediaStream{
							{AssetID: 1001, StreamIndex: 0, Kind: "video", Codec: "h264", Width: 1920, Height: 1080},
							{AssetID: 1001, StreamIndex: 2, Kind: "subtitle", Codec: "webvtt", Language: "en", IsExternal: true, BlobKey: subKey},
						},
					}},
				}},
			},
			102: {
				ItemSummary: catalog.ItemSummary{
					ID:          102,
					LibraryID:   1,
					Kind:        catalog.KindMovie,
					Title:       "Pending Movie",
					SortTitle:   "pending movie",
					ReleaseYear: 2025,
				},
				Versions: []catalog.MediaVersion{{
					ID:        11,
					ItemID:    102,
					Label:     "default",
					IsDefault: true,
					Assets: []catalog.MediaAsset{{
						ID:            1002,
						VersionID:     11,
						LibraryID:     1,
						RelPath:       "Pending (2025)/Pending.mkv",
						Container:     "mkv",
						MediaRevision: 1,
						Status:        "active",
						ProbeSource:   probe.SourcePending,
					}},
				}},
			},
		},
	}

	origin := &denyAllOriginBackend{t: t}
	denyOpener := &denyBackendOpener{t: t, origin: origin}
	assetResolver := media.NewPGAssetResolver(pool, denyOpener)

	memQueue := jobs.NewPGQueue(pool)
	libStore := &coldOriginLibraryStore{next: 1}
	libAdmin := adminapi.NewLibraryAdmin(libStore, nil, "/nonexistent-nas-mount")

	node, err := NewNode(Config{
		NodeID:           "node-cold-origin",
		EnableEmby:       true,
		TicketSecret:     strings.Repeat("k", 32),
		MetricsToken:     "metrics-secret-token",
		MediaRoot:        "/nonexistent-nas-mount",
		TMDBAPIKey:       "tmdb-key",
		TMDBBaseURL:      tmdbSrv.URL,
		TMDBImageBaseURL: tmdbSrv.URL + "/img",
	}, Dependencies{
		Blobs:          memBlobs,
		IdentityRepo:   identity.NewPGRepository(pool),
		IdentityOpts:   []identity.Option{identity.WithBcryptCost(bcrypt.MinCost)},
		PlaystateStore: playstate.NewPGStore(pool),
		CatalogRepo:    catRepo,
		MetadataRepo:   metaRepo,
		JobQueue:       memQueue,
		AssetResolver:  assetResolver,
		LibraryAdmin:   libAdmin,
		LibraryTargetResolver: func(_ context.Context, libID int64) (ingest.LibraryTarget, error) {
			t.Errorf("unexpected LibraryTargetResolver(%d) call during non-playback steady state", libID)
			return ingest.LibraryTarget{LibraryID: libID, Kind: "movie", Backend: origin}, nil
		},
		JobsConfig: jobs.RunnerConfig{
			NodeID:           "node-cold-origin",
			Concurrency:      2,
			LeaseDuration:    5 * time.Second,
			FallbackInterval: 20 * time.Millisecond,
		},
	})
	if err != nil {
		t.Fatalf("NewNode: %v", err)
	}
	if err := node.Start(ctx); err != nil {
		t.Fatalf("node.Start: %v", err)
	}
	defer func() { _ = node.Close(context.Background()) }()

	adminUser, err := node.Identity().CreateUser(ctx, identity.CreateUserInput{
		Username:      "admin",
		Password:      "AdminPassword123!",
		Role:          identity.RoleAdmin,
		AllowDownload: true,
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	tok, principal, err := node.Identity().Authenticate(ctx, "admin", "AdminPassword123!", "cold-origin-test", "dev-1", identity.DefaultProtocol, time.Hour)
	if err != nil {
		t.Fatalf("Authenticate: %v", err)
	}

	doHTTP := func(method, path string, body string, extraHeaders map[string]string) *httptest.ResponseRecorder {
		t.Helper()
		var rdr io.Reader
		if body != "" {
			rdr = strings.NewReader(body)
		}
		req := httptest.NewRequest(method, path, rdr)
		req.Header.Set("Authorization", "Bearer "+tok)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		for k, v := range extraHeaders {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		node.primaryHandler.ServeHTTP(rec, req)
		return rec
	}

	// 1. Native API v1 browse, search, settled detail, pending detail, stage previews, timeline, and download URL signing.
	for _, p := range []string{
		"/api/v1/home",
		"/admin/v1/libraries",
		"/api/v1/libraries/1/items",
		"/api/v1/search?q=Inception",
		"/api/v1/items/101",
		"/api/v1/items/102",
		"/api/v1/items/102/stage-previews",
		"/api/v1/items/101/media-timeline?version_id=10&asset_id=1001",
		"/api/v1/items/101/download",
	} {
		if rec := doHTTP(http.MethodGet, p, "", nil); rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d: %s", p, rec.Code, rec.Body.String())
		}
	}
	spRec := doHTTP(http.MethodGet, "/api/v1/items/101/stage-previews", "", nil)
	if spRec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/items/101/stage-previews = %d: %s", spRec.Code, spRec.Body.String())
	}
	var spResp struct {
		Sources []struct {
			Kind string `json:"kind"`
			MIME string `json:"mime"`
			URL  string `json:"url"`
		} `json:"sources"`
	}
	if err := json.Unmarshal(spRec.Body.Bytes(), &spResp); err != nil {
		t.Fatalf("decode stage-previews: %v", err)
	}
	if len(spResp.Sources) != 1 || spResp.Sources[0].Kind != "theme" || spResp.Sources[0].MIME != "video/mp4" || spResp.Sources[0].URL == "" {
		t.Fatalf("unexpected stage-previews payload: %s", spRec.Body.String())
	}
	if rec := doHTTP(http.MethodGet, spResp.Sources[0].URL, "", nil); rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), themeVideoBytes) {
		t.Fatalf("GET stage preview full = %d body=%q", rec.Code, rec.Body.String())
	}
	if rec := doHTTP(http.MethodGet, spResp.Sources[0].URL, "", map[string]string{"Range": "bytes=0-4"}); rec.Code != http.StatusPartialContent || rec.Body.String() != "fake-" {
		t.Fatalf("GET stage preview range = %d body=%q", rec.Code, rec.Body.String())
	}

	// 2. Emby browse, detail (settled + pending), and PlaybackInfo?IsPlayback=false on pending item.
	uidHex := emby.EncodeHex32(adminUser.ID)
	embyHdr := map[string]string{"X-Emby-Token": tok}
	for _, p := range []string{
		"/emby/Users/" + uidHex + "/Views",
		"/emby/Users/" + uidHex + "/Items",
		"/emby/Users/" + uidHex + "/Items/" + emby.EncodeHex32(101),
		"/emby/Users/" + uidHex + "/Items/" + emby.EncodeHex32(102),
	} {
		if rec := doHTTP(http.MethodGet, p, "", embyHdr); rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d: %s", p, rec.Code, rec.Body.String())
		}
	}
	if rec := doHTTP(http.MethodPost, "/emby/Items/"+emby.EncodeHex32(102)+"/PlaybackInfo?IsPlayback=false", `{}`, embyHdr); rec.Code != http.StatusOK {
		t.Fatalf("POST Emby PlaybackInfo?IsPlayback=false = %d: %s", rec.Code, rec.Body.String())
	}

	// 3. MediaPlane pure hot-plane routes: Blob, Image resize, BIF, HLS subtitle, ASS font.
	blobClaims := ticket.BlobClaims{UserID: adminUser.ID, SessionID: principal.SessionID, PolicyVersion: adminUser.PolicyVersion, AuthGen: adminUser.AuthGen}
	blobURL, err := node.MediaPlane().SignedBlobURL(posterKey, blobClaims, time.Hour)
	if err != nil {
		t.Fatalf("SignedBlobURL: %v", err)
	}
	imgURL, err := node.MediaPlane().SignedImageURL(posterKey, 240, 0, 85, blobClaims, time.Hour)
	if err != nil {
		t.Fatalf("SignedImageURL: %v", err)
	}
	assetTok, _, err := node.MediaPlane().MintAssetTicket(ticket.Claims{
		UserID:        adminUser.ID,
		SessionID:     principal.SessionID,
		AssetID:       1001,
		MediaRevision: 1,
		PolicyVersion: adminUser.PolicyVersion,
		AuthGen:       adminUser.AuthGen,
		AllowDirect:   true,
	}, time.Hour)
	if err != nil {
		t.Fatalf("MintAssetTicket: %v", err)
	}
	q := "?" + ticket.QueryParam + "=" + assetTok
	for _, p := range []string{
		blobURL,
		imgURL,
		"/media/v1/assets/1001/trickplay.bif" + q,
		"/media/v1/assets/1001/sub/2/main.m3u8" + q,
		"/media/v1/assets/1001/sub/2/sub.vtt" + q,
		"/media/v1/assets/1001/sub/2/fonts/" + fontKey + q,
	} {
		if rec := doHTTP(http.MethodGet, p, "", nil); rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d: %s", p, rec.Code, rec.Body.String())
		}
	}

	// 4. Admin operations: create library on unmounted path, edit metadata, scrape metrics.
	if rec := doHTTP(http.MethodPost, "/admin/v1/libraries", `{"name":"Offline Archive","kind":"movie","storage_uri":"offline/movies"}`, nil); rec.Code != http.StatusCreated {
		t.Fatalf("POST /admin/v1/libraries = %d: %s", rec.Code, rec.Body.String())
	}
	if rec := doHTTP(http.MethodPut, "/admin/v1/items/101/metadata", `{"metadata":{"kind":"movie","title":"Inception","release_year":2010,"overview":"Edited locally"}}`, nil); rec.Code != http.StatusOK {
		t.Fatalf("PUT metadata = %d: %s", rec.Code, rec.Body.String())
	}
	metricsRec := doHTTP(http.MethodGet, "/admin/v1/metrics", "", nil)
	if metricsRec.Code != http.StatusOK ||
		!strings.Contains(metricsRec.Body.String(), "goby_storage_posix_root_opens_total") ||
		!strings.Contains(metricsRec.Body.String(), "goby_storage_cold_origin_violations_total") {
		t.Fatalf("GET /admin/v1/metrics = %d, missing cold-origin storage metrics", metricsRec.Code)
	}

	// 5. Background jobs: pure online KindMetadataScrape.
	if _, _, err := node.Jobs().Enqueue(ctx, jobs.EnqueueRequest{
		Kind:        jobs.KindMetadataScrape,
		ResourceKey: "rescrape:item:101",
		Payload: ingest.MetadataImportPayload{
			LibraryID:         1,
			ItemID:            101,
			Kind:              "movie",
			RelPath:           "Inception (2010)/Inception.mp4",
			SidecarHintsKnown: true,
			ReleaseYear:       2010,
		},
	}); err != nil {
		t.Fatalf("enqueue metadata_scrape: %v", err)
	}

	// Wait for all background jobs to finish cleanly.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		queued, running, failed, _ := memQueue.CountByState(ctx)
		if failed > 0 {
			list, _ := memQueue.ListRecent(ctx, 10, jobs.StateFailed, "")
			raw, _ := json.Marshal(list)
			t.Fatalf("unexpected failed jobs: %s", string(raw))
		}
		if queued == 0 && running == 0 && tmdbHits.Load() > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if tmdbHits.Load() == 0 {
		t.Fatal("expected KindMetadataScrape job to execute against mock TMDB")
	}

	// Hard invariant assertions: ZERO cold-origin backend opens, ZERO storage I/O calls, ZERO context violations.
	if got := denyOpener.backendOpens.Load(); got != 0 {
		t.Fatalf("expected 0 BackendForURI opens during steady state, got %d", got)
	}
	if got := origin.calls.Load(); got != 0 {
		t.Fatalf("expected 0 cold-origin storage I/O calls during steady state, got %d", got)
	}
	if got := storage.ColdOriginViolations() - violationsBefore; got != 0 {
		t.Fatalf("expected 0 cold-origin context violations during steady state, got %d", got)
	}
}
