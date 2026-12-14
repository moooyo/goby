package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/catalog/catalogtest"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/ingest"
	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/core/media"
	"github.com/moooyo/goby/internal/core/metadata"
	"github.com/moooyo/goby/internal/kernel/idcodec"
	"github.com/moooyo/goby/internal/kernel/metacodec"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/bus"
	"github.com/moooyo/goby/internal/platform/storage"
)

type memSubtitleCatalogFixture struct {
	mu       sync.RWMutex
	library  catalog.LibraryView
	item     catalog.ItemDetail
	metaRepo *metadata.MemoryRepository
}

func (f *memSubtitleCatalogFixture) ListLibraries(context.Context) ([]catalog.LibraryView, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return []catalog.LibraryView{f.library}, nil
}

func (f *memSubtitleCatalogFixture) summaryLocked() catalog.ItemSummary {
	title := f.item.Title
	poster := f.item.PosterBlobKey
	if stored, err := f.metaRepo.Get(context.Background(), f.item.ID); err == nil {
		if stored.Canonical.Title != "" {
			title = stored.Canonical.Title
		}
		if stored.Canonical.Artwork["poster"] != "" {
			poster = stored.Canonical.Artwork["poster"]
		}
	}
	return catalog.ItemSummary{
		ID:            f.item.ID,
		LibraryID:     f.library.ID,
		Kind:          f.item.Kind,
		Title:         title,
		SortTitle:     strings.ToLower(title),
		ReleaseYear:   f.item.ReleaseYear,
		DurationMS:    f.item.DurationMS,
		PosterBlobKey: poster,
	}
}

func (f *memSubtitleCatalogFixture) GetItemDetail(_ context.Context, itemID int64) (*catalog.ItemDetail, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	if itemID != f.item.ID {
		return nil, catalog.ErrNotFound
	}
	cp := f.item
	cp.Versions = make([]catalog.MediaVersion, len(f.item.Versions))
	for vi, v := range f.item.Versions {
		vCopy := v
		vCopy.Assets = make([]catalog.MediaAsset, len(v.Assets))
		for ai, a := range v.Assets {
			aCopy := a
			aCopy.Streams = append([]catalog.MediaStream(nil), a.Streams...)
			vCopy.Assets[ai] = aCopy
		}
		cp.Versions[vi] = vCopy
	}
	if stored, err := f.metaRepo.Get(context.Background(), itemID); err == nil {
		if stored.Canonical.Title != "" {
			cp.Title = stored.Canonical.Title
		}
		if stored.Canonical.Overview != "" {
			cp.Overview = stored.Canonical.Overview
		}
		if stored.Canonical.Artwork["poster"] != "" {
			cp.PosterBlobKey = stored.Canonical.Artwork["poster"]
		}
	}
	return &cp, nil
}

func (f *memSubtitleCatalogFixture) QueryLongTail(context.Context, catalog.UserAccess, catalog.LongTailFilter) ([]catalog.ItemSummary, int, error) {
	return nil, 0, nil
}

func (f *memSubtitleCatalogFixture) QueryLibraryFallback(_ context.Context, access catalog.UserAccess, libraryID int64, kind catalog.ItemKind, sortBy catalog.SortField, desc bool, offset, limit int) ([]catalog.ItemSummary, int, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	if libraryID != f.library.ID {
		return nil, 0, nil
	}
	items, total := catalogtest.QueryLibrary([]catalog.ItemSummary{f.summaryLocked()}, nil, access, kind, sortBy, desc, offset, limit)
	return items, total, nil
}

func (f *memSubtitleCatalogFixture) QueryHomeFallback(_ context.Context, access catalog.UserAccess, libraryIDs []int64, limit int) ([]catalog.ItemSummary, []catalog.ItemSummary, []catalog.ItemSummary, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	byLib := map[int64][]catalog.ItemSummary{f.library.ID: {f.summaryLocked()}}
	resume, nextUp, latest := catalogtest.QueryHome(byLib, nil, access, libraryIDs, limit)
	return resume, nextUp, latest, nil
}

func (f *memSubtitleCatalogFixture) QuerySearchFallback(_ context.Context, access catalog.UserAccess, libraryIDs []int64, query string, kinds []catalog.ItemKind, limit int) ([]catalog.ItemSummary, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	byLib := map[int64][]catalog.ItemSummary{f.library.ID: {f.summaryLocked()}}
	return catalogtest.QuerySearch(byLib, nil, access, libraryIDs, query, kinds, limit), nil
}

func (f *memSubtitleCatalogFixture) QuerySeriesDrillDownFallback(_ context.Context, access catalog.UserAccess, seriesID, seasonID int64) ([]catalog.ItemSummary, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	byLib := map[int64][]catalog.ItemSummary{f.library.ID: {f.summaryLocked()}}
	return catalogtest.QuerySeriesDrillDown(byLib, nil, access, seriesID, seasonID)
}

func (f *memSubtitleCatalogFixture) QueryItemSummaryFallback(_ context.Context, access catalog.UserAccess, itemID int64) (catalog.ItemSummary, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	byLib := map[int64][]catalog.ItemSummary{f.library.ID: {f.summaryLocked()}}
	return catalogtest.QueryItemSummary(byLib, nil, access, itemID)
}

func (f *memSubtitleCatalogFixture) ReplaceExternalSubtitles(_ context.Context, assetID int64, subs []media.ExternalSubtitleRecord) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for vi := range f.item.Versions {
		for ai := range f.item.Versions[vi].Assets {
			if f.item.Versions[vi].Assets[ai].ID != assetID {
				continue
			}
			kept := make([]catalog.MediaStream, 0, len(f.item.Versions[vi].Assets[ai].Streams)+len(subs))
			for _, st := range f.item.Versions[vi].Assets[ai].Streams {
				if !st.IsExternal {
					kept = append(kept, st)
				}
			}
			for i, sub := range subs {
				kept = append(kept, catalog.MediaStream{
					AssetID:     assetID,
					StreamIndex: int32(100 + i),
					Kind:        "subtitle",
					Codec:       sub.Codec,
					Language:    sub.Language,
					Title:       sub.Title,
					IsDefault:   sub.IsDefault,
					IsForced:    sub.IsForced,
					IsExternal:  true,
					BlobKey:     sub.BlobKey,
				})
			}
			f.item.Versions[vi].Assets[ai].Streams = kept
			return nil
		}
	}
	return nil
}

func TestNodeAutoTMDBFallbackAndExternalSubtitleDeliveryE2E(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// 1. Mock TMDB API + Image CDN locally.
	fakeJPEG := []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00, 0x01, 0x01, 0x00, 0x00, 0x01, 0xFF, 0xD9}
	tmdbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/search/movie":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"results":[{"id":27205,"title":"盗梦空间","original_title":"Inception","release_date":"2010-07-16"}]}`)
		case "/movie/27205":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{
				"id": 27205,
				"title": "盗梦空间",
				"original_title": "Inception",
				"overview": "在潜意识梦境中窃取秘密的高手迎来了植入意念的终极任务。",
				"tagline": "你的大脑就是犯罪现场",
				"release_date": "2010-07-16",
				"vote_average": 8.4,
				"poster_path": "/poster_inception.jpg",
				"backdrop_path": "/backdrop_inception.jpg",
				"genres": [{"name":"科幻"},{"name":"动作"}],
				"production_companies": [{"name":"Warner Bros."}],
				"external_ids": {"imdb_id": "tt1375666"},
				"credits": {
					"cast": [{"name":"Leonardo DiCaprio","character":"Cobb","order":0}],
					"crew": [{"name":"Christopher Nolan","job":"Director","department":"Directing"}]
				}
			}`)
		case "/img/poster_inception.jpg", "/img/backdrop_inception.jpg":
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(fakeJPEG)
		default:
			http.NotFound(w, r)
		}
	}))
	defer tmdbSrv.Close()

	// 2. Prepare local read-only media directory with movie + .zh-CN.forced.srt + .eng.ass (no NFO).
	mediaDir := t.TempDir()
	movieDir := filepath.Join(mediaDir, "Inception (2010)")
	if err := os.MkdirAll(movieDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	mediaRel := "Inception (2010)/Inception (2010).mkv"
	srtRel := "Inception (2010)/Inception (2010).zh-CN.forced.srt"
	assRel := "Inception (2010)/Inception (2010).eng.ass"

	if err := os.WriteFile(filepath.Join(mediaDir, filepath.FromSlash(mediaRel)), []byte("dummy-mkv-bytes"), 0o644); err != nil {
		t.Fatalf("write mkv: %v", err)
	}
	srtContent := "1\r\n00:00:01,250 --> 00:00:04,500\r\n你好，梦境建筑师！\r\n"
	if err := os.WriteFile(filepath.Join(mediaDir, filepath.FromSlash(srtRel)), []byte(srtContent), 0o644); err != nil {
		t.Fatalf("write srt: %v", err)
	}
	assContent := "[Script Info]\nTitle: English\n[Events]\nFormat: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\nDialogue: 0,0:00:02.10,0:00:05.25,Default,,0,0,0,,{\\i1}Wake up!{\\i0}\n"
	if err := os.WriteFile(filepath.Join(mediaDir, filepath.FromSlash(assRel)), []byte(assContent), 0o644); err != nil {
		t.Fatalf("write ass: %v", err)
	}

	posix, err := storage.NewPOSIXBackend(mediaDir)
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}
	defer func() { _ = posix.Close() }()

	metaRepo := metadata.NewMemoryRepository()
	_, err = metaRepo.Save(ctx, 101, metacodec.CanonicalMetadata{
		Kind:        "movie",
		Title:       "Inception",
		ReleaseYear: 2010,
	}, nil)
	if err != nil {
		t.Fatalf("seed metadata repo: %v", err)
	}

	fixture := &memSubtitleCatalogFixture{
		library:  catalog.LibraryView{ID: 1, Name: "Movies", Kind: "movie"},
		metaRepo: metaRepo,
		item: catalog.ItemDetail{
			ItemSummary: catalog.ItemSummary{
				ID:          101,
				LibraryID:   1,
				Kind:        catalog.KindMovie,
				Title:       "Inception",
				SortTitle:   "inception",
				ReleaseYear: 2010,
				DurationMS:  8_880_000,
			},
			Versions: []catalog.MediaVersion{{
				ID:        10,
				ItemID:    101,
				Label:     "default",
				IsDefault: true,
				Assets: []catalog.MediaAsset{{
					ID:            1001,
					VersionID:     10,
					LibraryID:     1,
					RelPath:       mediaRel,
					Container:     "mkv",
					DurationMS:    8_880_000,
					BitrateBPS:    8_000_000,
					MediaRevision: 1,
					Streams: []catalog.MediaStream{
						{AssetID: 1001, StreamIndex: 0, Kind: "video", Codec: "h264", Width: 1920, Height: 1080, BitDepth: 8},
						{AssetID: 1001, StreamIndex: 1, Kind: "audio", Codec: "aac", Channels: 2, Language: "en", IsDefault: true},
					},
				}},
			}},
		},
	}

	memBus := bus.NewMemoryBus("node-e2e")
	defer func() { _ = memBus.Close() }()
	memBlobs := blob.NewMemoryStore()
	memQueue := jobs.NewMemoryQueue()

	node, err := NewNode(Config{
		NodeID:           "node-e2e",
		EnableEmby:       true,
		TicketSecret:     strings.Repeat("s", 32),
		TMDBAPIKey:       "v3-test-key-secret",
		TMDBLanguage:     "zh-CN",
		TMDBBaseURL:      tmdbSrv.URL,
		TMDBImageBaseURL: tmdbSrv.URL + "/img",
	}, Dependencies{
		Bus:                   memBus,
		Blobs:                 memBlobs,
		IdentityOpts:          []identity.Option{identity.WithBcryptCost(bcrypt.MinCost)},
		CatalogRepo:           fixture,
		MetadataRepo:          metaRepo,
		JobQueue:              memQueue,
		ExternalSubtitleStore: fixture,
		LibraryTargetResolver: func(context.Context, int64) (ingest.LibraryTarget, error) {
			return ingest.LibraryTarget{LibraryID: 1, Kind: "movie", Backend: posix}, nil
		},
		JobsConfig: jobs.RunnerConfig{
			NodeID:           "node-e2e",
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

	// Create admin user for Emby auth.
	user, err := node.Identity().CreateUser(ctx, identity.CreateUserInput{
		Username: "viewer",
		Password: "ViewerPass123!",
		Role:     identity.RoleAdmin,
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	// Enqueue both KindMetadataScrape (pure online TMDB scrape, zero disk I/O) and KindSubtitleExtract (sidecar .srt + .ass).
	if _, _, err := memQueue.Enqueue(ctx, jobs.EnqueueRequest{
		Kind:        jobs.KindMetadataScrape,
		ResourceKey: "meta:101",
		Payload: ingest.MetadataImportPayload{
			LibraryID: 1,
			ItemID:    101,
			Kind:      "movie",
			RelPath:   mediaRel,
		},
	}); err != nil {
		t.Fatalf("enqueue metadata_scrape: %v", err)
	}
	if _, _, err := memQueue.Enqueue(ctx, jobs.EnqueueRequest{
		Kind:        jobs.KindSubtitleExtract,
		ResourceKey: "sub:1001",
		Payload: ingest.SubtitleExtractPayload{
			LibraryID:        1,
			AssetID:          1001,
			RelPath:          mediaRel,
			MediaRevision:    1,
			SidecarSubtitles: []string{srtRel, assRel},
		},
	}); err != nil {
		t.Fatalf("enqueue subtitle_extract: %v", err)
	}

	// Wait until both background jobs have populated TMDB metadata and external subtitle streams.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		stored, _ := metaRepo.Get(ctx, 101)
		detail, _ := fixture.GetItemDetail(ctx, 101)
		extSubCount := 0
		if detail != nil {
			for _, st := range detail.Versions[0].Assets[0].Streams {
				if st.IsExternal && st.BlobKey != "" {
					extSubCount++
				}
			}
		}
		if stored.Canonical.Title == "盗梦空间" && stored.Canonical.Artwork["poster"] != "" && extSubCount == 2 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	stored, err := metaRepo.Get(ctx, 101)
	if err != nil {
		t.Fatalf("metaRepo.Get: %v", err)
	}
	if stored.Canonical.Title != "盗梦空间" || stored.Canonical.Artwork["poster"] == "" {
		t.Fatalf("expected TMDB fallback metadata & poster blob, got %+v", stored.Canonical)
	}

	// 3. Exercise real Emby client flow (authenticate -> System/Info -> PlaybackInfo -> Stream.vtt & Stream.ass).
	srv := httptest.NewServer(node.Handler())
	defer srv.Close()

	authResp, err := http.Post(srv.URL+"/emby/Users/AuthenticateByName", "application/json",
		strings.NewReader(`{"Username":"viewer","Pw":"ViewerPass123!"}`))
	if err != nil || authResp.StatusCode != http.StatusOK {
		t.Fatalf("emby auth failed: status=%v err=%v", authResp, err)
	}
	var authBody struct {
		AccessToken string `json:"AccessToken"`
	}
	if err := json.NewDecoder(authResp.Body).Decode(&authBody); err != nil {
		t.Fatalf("decode auth: %v", err)
	}
	_ = authResp.Body.Close()

	// Check Emby PlaybackInfo returns both external subtitles with standard DeliveryUrl.
	itemHex := idcodec.EncodeHex32(101)
	pbReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/emby/Items/"+itemHex+"/PlaybackInfo?UserId="+idcodec.EncodeHex32(user.ID),
		bytes.NewBufferString(`{
			"DeviceProfile": {
				"Name": "Infuse",
				"DirectPlayProfiles": [{"Type":"Video","Container":"mkv","VideoCodec":"h264","AudioCodec":"aac"}],
				"SubtitleProfiles": [{"Format":"vtt","Method":"External"},{"Format":"ass","Method":"External"}]
			}
		}`))
	pbReq.Header.Set("X-Emby-Token", authBody.AccessToken)
	pbResp, err := http.DefaultClient.Do(pbReq)
	if err != nil || pbResp.StatusCode != http.StatusOK {
		t.Fatalf("PlaybackInfo failed: resp=%v err=%v", pbResp, err)
	}
	var pbBody struct {
		MediaSources []struct {
			MediaStreams []struct {
				Type           string `json:"Type"`
				Codec          string `json:"Codec"`
				Language       string `json:"Language"`
				DisplayTitle   string `json:"DisplayTitle"`
				IsForced       bool   `json:"IsForced"`
				IsExternal     bool   `json:"IsExternal"`
				DeliveryMethod string `json:"DeliveryMethod"`
				DeliveryURL    string `json:"DeliveryUrl"`
			} `json:"MediaStreams"`
		} `json:"MediaSources"`
	}
	if err := json.NewDecoder(pbResp.Body).Decode(&pbBody); err != nil {
		t.Fatalf("decode PlaybackInfo: %v", err)
	}
	_ = pbResp.Body.Close()

	if len(pbBody.MediaSources) != 1 {
		t.Fatalf("expected 1 MediaSource, got %d", len(pbBody.MediaSources))
	}

	var vttURL, assURL string
	for _, st := range pbBody.MediaSources[0].MediaStreams {
		if st.Type != "Subtitle" {
			continue
		}
		if !st.IsExternal || st.DeliveryMethod != "External" || st.DeliveryURL == "" || st.DisplayTitle == "" {
			t.Fatalf("incomplete external subtitle stream DTO: %+v", st)
		}
		if st.Language == "zh" && st.IsForced {
			vttURL = st.DeliveryURL
		}
		if st.Codec == "ass" && st.Language == "en" {
			assURL = st.DeliveryURL
		}
	}
	if vttURL == "" || assURL == "" {
		t.Fatalf("missing expected zh forced VTT (%q) or en ASS (%q) subtitle DeliveryUrl; streams=%+v",
			vttURL, assURL, pbBody.MediaSources[0].MediaStreams)
	}

	// Fetch converted SRT -> WebVTT using the signed DeliveryUrl (zero extra headers).
	vttResp, err := http.Get(srv.URL + vttURL)
	if err != nil || vttResp.StatusCode != http.StatusOK {
		t.Fatalf("GET VTT subtitle failed: resp=%v err=%v", vttResp, err)
	}
	vttBytes, _ := io.ReadAll(vttResp.Body)
	_ = vttResp.Body.Close()
	if !strings.Contains(vttResp.Header.Get("Content-Type"), "text/vtt") {
		t.Fatalf("expected text/vtt Content-Type, got %q", vttResp.Header.Get("Content-Type"))
	}
	if !strings.HasPrefix(string(vttBytes), "WEBVTT") || !strings.Contains(string(vttBytes), "00:00:01.250 --> 00:00:04.500") || !strings.Contains(string(vttBytes), "你好，梦境建筑师！") {
		t.Fatalf("unexpected WebVTT payload:\n%s", string(vttBytes))
	}

	// Fetch raw ASS subtitle using the signed DeliveryUrl.
	assResp, err := http.Get(srv.URL + assURL)
	if err != nil || assResp.StatusCode != http.StatusOK {
		t.Fatalf("GET ASS subtitle failed: resp=%v err=%v", assResp, err)
	}
	assBytes, _ := io.ReadAll(assResp.Body)
	_ = assResp.Body.Close()
	if !strings.Contains(string(assBytes), "[Script Info]") || !strings.Contains(string(assBytes), "Wake up!") {
		t.Fatalf("unexpected raw ASS payload:\n%s", string(assBytes))
	}
}
