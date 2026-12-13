package emby

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/catalog/catalogtest"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/playback"
	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/kernel/idcodec"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/mediaplane"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/storage"
)

type p1EntityCatalogRepo struct {
	*testCatalogRepo
	entities map[int64]catalog.EntitySummary
}

func (r *p1EntityCatalogRepo) GetEntity(_ context.Context, entityID int64) (catalog.EntitySummary, error) {
	ent, ok := r.entities[entityID]
	if !ok {
		return catalog.EntitySummary{}, catalog.ErrNotFound
	}
	return ent, nil
}

func (r *p1EntityCatalogRepo) ListEntities(_ context.Context, _ catalog.UserAccess, kind string, limit, offset int) ([]catalog.EntitySummary, int, error) {
	var all []catalog.EntitySummary
	for _, ent := range r.entities {
		if kind == "" || strings.EqualFold(ent.Kind, kind) {
			all = append(all, ent)
		}
	}
	total := len(all)
	if offset >= total {
		return nil, total, nil
	}
	end := min(offset+limit, total)
	return all[offset:end], total, nil
}

type p1ProgressiveTranscoder struct {
	mu       sync.Mutex
	calls    int
	lastReq  mediaplane.ProgressiveRequest
	response []byte
}

func (p *p1ProgressiveTranscoder) EnsureSegment(_ context.Context, _ mediaplane.TranscodeRequest) ([]byte, error) {
	return nil, mediaplane.ErrNoTranscoder
}

func (p *p1ProgressiveTranscoder) ServeProgressive(_ context.Context, w http.ResponseWriter, _ *http.Request, req mediaplane.ProgressiveRequest) error {
	p.mu.Lock()
	p.calls++
	p.lastReq = req
	resp := p.response
	p.mu.Unlock()
	w.Header().Set("Content-Type", "video/mp4")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(resp)
	return nil
}

func encodeTestPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	for y := 0; y < 4; y++ {
		for x := 0; x < 4; x++ {
			img.Set(x, y, color.RGBA{R: 120, G: 180, B: 240, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

func TestEmbyP1ConsumptionGapsAndMaxActiveSessions(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 11, 14, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }

	// Identity with MaxActiveSessions=1 (for concurrency enforcement test).
	idSvc := identity.NewService(identity.NewMemoryRepository(), nil,
		identity.WithBcryptCost(4),
		identity.WithClock(nowFn),
	)
	defer idSvc.Close()

	u, err := idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username:          "listener",
		Password:          "secret-pw",
		Role:              identity.RoleUser,
		AllowedLibraries:  []int64{1, 2},
		MaxActiveSessions: 1,
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	tok1, sess1, err := idSvc.Authenticate(ctx, "listener", "secret-pw", "Web", "dev-1", "emby", 0)
	if err != nil {
		t.Fatalf("Authenticate #1: %v", err)
	}
	// Second login must succeed even though MaxActiveSessions=1 (enforced on playback, not login).
	tok2, _, err := idSvc.Authenticate(ctx, "listener", "secret-pw", "TV", "dev-2", "emby", 0)
	if err != nil {
		t.Fatalf("Authenticate #2 should succeed: %v", err)
	}

	// Blob store with actor portrait PNG.
	blobStore := blob.NewMemoryStore()
	portraitPNG := encodeTestPNG(t)
	portraitKey, _, err := blobStore.Put(ctx, bytes.NewReader(portraitPNG))
	if err != nil {
		t.Fatalf("blob Put: %v", err)
	}

	// Storage backend with a movie file and a FLAC audio track.
	mediaDir := t.TempDir()
	backend, err := storage.NewPOSIXBackend(mediaDir)
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}
	movieBytes := []byte("DIRECT-MOVIE-BYTES-0123456789")
	audioBytes := []byte("FLAC-AUDIO-TRACK-BYTES-9876543210")
	writeFile := func(name string, data []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(mediaDir, name), data, 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	writeFile("movie.mp4", movieBytes)
	writeFile("track01.flac", audioBytes)

	// Catalog with Movies library (1) and Music library (2) containing an album + 2 tracks.
	movieSum := catalog.ItemSummary{
		ID:          100,
		LibraryID:   1,
		Kind:        catalog.KindMovie,
		Title:       "Interstellar",
		SortTitle:   "Interstellar",
		ReleaseYear: 2014,
		DurationMS:  10_140_000,
		AddedAtUnix: now.UnixMilli(),
		Tags:        []string{"IMAX"},
	}
	albumSum := catalog.ItemSummary{
		ID:          200,
		LibraryID:   2,
		Kind:        catalog.KindAlbum,
		Title:       "Random Access Memories",
		SortTitle:   "Random Access Memories",
		ReleaseYear: 2013,
		AddedAtUnix: now.UnixMilli(),
	}
	track1Sum := catalog.ItemSummary{
		ID:          201,
		LibraryID:   2,
		Kind:        catalog.KindTrack,
		Title:       "Give Life Back to Music",
		SortTitle:   "01",
		ParentID:    200,
		GroupNum:    1,
		ItemNum:     1,
		DurationMS:  274_000,
		AddedAtUnix: now.UnixMilli(),
	}
	track2Sum := catalog.ItemSummary{
		ID:          202,
		LibraryID:   2,
		Kind:        catalog.KindTrack,
		Title:       "Instant Crush",
		SortTitle:   "02",
		ParentID:    200,
		GroupNum:    1,
		ItemNum:     2,
		DurationMS:  337_000,
		AddedAtUnix: now.UnixMilli(),
	}

	baseRepo := &testCatalogRepo{
		shards: map[int64]catalogtest.LibraryData{
			1: {
				Library: catalog.LibraryView{ID: 1, Name: "Movies", Kind: catalog.LibraryKindMovie, ItemCount: 1},
				Items:   []catalog.ItemSummary{movieSum},
			},
			2: {
				Library: catalog.LibraryView{ID: 2, Name: "Music", Kind: catalog.LibraryKindMusic, ItemCount: 3},
				Items:   []catalog.ItemSummary{albumSum, track1Sum, track2Sum},
			},
		},
		details: map[int64]*catalog.ItemDetail{
			100: {
				ItemSummary: movieSum,
				Genres:      []string{"Sci-Fi", "Drama"},
				Versions: []catalog.MediaVersion{{
					ID: 1, ItemID: 100, Label: "1080p", IsDefault: true,
					Assets: []catalog.MediaAsset{{
						ID: 500, VersionID: 1, LibraryID: 1, RelPath: "movie.mp4",
						FileSize: int64(len(movieBytes)), Container: "mp4", DurationMS: 10_140_000, BitrateBPS: 8_000_000, Status: "active",
						Streams: []catalog.MediaStream{
							{AssetID: 500, StreamIndex: 0, Kind: "video", Codec: "h264", Width: 1920, Height: 1080},
							{AssetID: 500, StreamIndex: 1, Kind: "audio", Codec: "aac", Channels: 2, IsDefault: true},
						},
					}},
				}},
			},
			201: {
				ItemSummary: track1Sum,
				Versions: []catalog.MediaVersion{{
					ID: 2, ItemID: 201, Label: "FLAC", IsDefault: true,
					Assets: []catalog.MediaAsset{{
						ID: 601, VersionID: 2, LibraryID: 2, RelPath: "track01.flac",
						FileSize: int64(len(audioBytes)), Container: "flac", DurationMS: 274_000, BitrateBPS: 1_000_000, Status: "active",
						Streams: []catalog.MediaStream{
							{AssetID: 601, StreamIndex: 0, Kind: "audio", Codec: "flac", Channels: 2, IsDefault: true},
						},
					}},
				}},
			},
		},
	}
	catRepo := &p1EntityCatalogRepo{
		testCatalogRepo: baseRepo,
		entities: map[int64]catalog.EntitySummary{
			9001: {ID: 9001, Kind: "person", Name: "Matthew McConaughey", ImageBlobKey: portraitKey, ItemCount: 1},
			9002: {ID: 9002, Kind: "genre", Name: "Sci-Fi", ItemCount: 1},
			9003: {ID: 9003, Kind: "studio", Name: "Paramount Pictures", ItemCount: 1},
		},
	}
	catSvc := catalog.NewService(catalog.NewIndex(catalog.DefaultIndexConfig()), catRepo)
	if err := catSvc.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}

	psSvc := playstate.NewService(playstate.NewMemoryStore(), nil, playstate.Config{NodeID: "emby-p1"})

	signer, err := ticket.NewSigner(ticket.KeyRing{
		ActiveEpoch: 1,
		Keys:        map[uint32][]byte{1: bytes.Repeat([]byte("k"), 32)},
	})
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	progTranscoder := &p1ProgressiveTranscoder{response: []byte("PROGRESSIVE-MP4-STREAM")}
	mpSvc, err := mediaplane.NewService(mediaplane.Config{
		Signer: signer,
		Assets: &testAssetResolver{
			backend: backend,
			assets: map[int64]mediaplane.AssetMeta{
				500: {AssetID: 500, ItemID: 100, LibraryID: 1, RelPath: "movie.mp4", FileSize: int64(len(movieBytes)), Container: "mp4", ContentType: "video/mp4"},
				601: {AssetID: 601, ItemID: 201, LibraryID: 2, RelPath: "track01.flac", FileSize: int64(len(audioBytes)), Container: "flac", ContentType: "audio/flac"},
			},
		},
		Blobs:      blobStore,
		Transcoder: progTranscoder,
		Now:        nowFn,
	})
	if err != nil {
		t.Fatalf("mediaplane.NewService: %v", err)
	}

	limiter := identity.NewLoginRateLimiter(identity.LoginRateLimiterConfig{
		MaxFailuresPerPair: 3,
		FailureWindow:      2 * time.Minute,
		MaxFailuresPerIP:   10,
		IPFailureWindow:    2 * time.Minute,
		Now:                nowFn,
	})
	adapter := NewAdapter(Config{
		Identity:         idSvc,
		LoginRateLimiter: limiter,
		Catalog:          catSvc,
		Playstate:        psSvc,
		MediaPlane:       mpSvc,
		Blobs:            blobStore,
		Now:              nowFn,
	})
	h := adapter.Handler()

	doReq := func(method, path, tok string, body any) *httptest.ResponseRecorder {
		var rdr *bytes.Reader
		if body != nil {
			raw, _ := json.Marshal(body)
			rdr = bytes.NewReader(raw)
		} else {
			rdr = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(method, path, rdr)
		req.RemoteAddr = "198.51.100.55:4444"
		if tok != "" {
			req.Header.Set("X-Emby-Token", tok)
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// 1. Video stream: default / Static=true uses ServeDirect; Static=false invokes ServeProgressive with StartTimeTicks -> StartMS.
	movieHex := idcodec.EncodeHex32(100)
	directRec := doReq(http.MethodGet, "/emby/Videos/"+movieHex+"/stream.mp4?Static=true", tok1, nil)
	if directRec.Code != http.StatusOK || !bytes.Equal(directRec.Body.Bytes(), movieBytes) {
		t.Fatalf("Static=true stream status=%d body=%q", directRec.Code, directRec.Body.String())
	}
	if progTranscoder.calls != 0 {
		t.Fatalf("expected 0 progressive calls for Static=true, got %d", progTranscoder.calls)
	}

	progRec := doReq(http.MethodGet, "/emby/Videos/"+movieHex+"/stream.mp4?Static=false&StartTimeTicks=150000000&VideoCodec=h264&AudioCodec=aac&MaxStreamingBitrate=4000000&AudioStreamIndex=1", tok1, nil)
	if progRec.Code != http.StatusOK || progRec.Body.String() != "PROGRESSIVE-MP4-STREAM" {
		t.Fatalf("Static=false progressive status=%d body=%q", progRec.Code, progRec.Body.String())
	}
	if progTranscoder.calls != 1 {
		t.Fatalf("expected 1 progressive call, got %d", progTranscoder.calls)
	}
	if progTranscoder.lastReq.StartMS != 15_000 || progTranscoder.lastReq.Container != "mp4" || progTranscoder.lastReq.AudioTrackIdx != 1 {
		t.Fatalf("unexpected ProgressiveRequest: %+v", progTranscoder.lastReq)
	}
	decoded, ok := playback.DecodeProfileToken(progTranscoder.lastReq.ProfileHash)
	if !ok || decoded.VideoCodec != "h264" || decoded.AudioCodec != "aac" || decoded.VideoBitrateBPS != 4_000_000 {
		t.Fatalf("unexpected decoded ProfileHash %q: %+v (ok=%v)", progTranscoder.lastReq.ProfileHash, decoded, ok)
	}

	// 2. Audio routes: /stream, /stream.flac, /universal all stream direct audio bytes.
	trackHex := idcodec.EncodeHex32(201)
	for _, p := range []string{
		"/emby/Audio/" + trackHex + "/stream",
		"/emby/Audio/" + trackHex + "/stream.flac",
		"/emby/Audio/" + trackHex + "/universal",
	} {
		rec := doReq(http.MethodGet, p, tok1, nil)
		if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), audioBytes) {
			t.Fatalf("GET %s status=%d body=%q", p, rec.Code, rec.Body.String())
		}
	}

	// 3. KindAlbum drill-down returns ordered tracks.
	userHex := idcodec.EncodeHex32(u.ID)
	albumHex := idcodec.EncodeHex32(200)
	albumRec := doReq(http.MethodGet, "/emby/Users/"+userHex+"/Items?ParentId="+albumHex, tok1, nil)
	if albumRec.Code != http.StatusOK {
		t.Fatalf("album drill-down status=%d body=%s", albumRec.Code, albumRec.Body.String())
	}
	var albumItems itemsResultDto
	if err := json.Unmarshal(albumRec.Body.Bytes(), &albumItems); err != nil {
		t.Fatalf("unmarshal album tracks: %v", err)
	}
	if albumItems.TotalRecordCount != 2 || len(albumItems.Items) != 2 ||
		albumItems.Items[0].Name != "Give Life Back to Music" || albumItems.Items[1].Name != "Instant Crush" {
		t.Fatalf("unexpected album drill-down items: %+v", albumItems)
	}

	// 4. Actor portrait serves entity ImageBlobKey instead of 404.
	personHex := idcodec.EncodeHex32(9001)
	imgRec := doReq(http.MethodGet, "/emby/Items/"+personHex+"/Images/Primary", tok1, nil)
	if imgRec.Code != http.StatusOK || !strings.HasPrefix(imgRec.Header().Get("Content-Type"), "image/") || len(imgRec.Body.Bytes()) == 0 {
		t.Fatalf("actor portrait status=%d ct=%q len=%d body=%s", imgRec.Code, imgRec.Header().Get("Content-Type"), imgRec.Body.Len(), imgRec.Body.String())
	}

	// 5. Missing Emby consumption routes: /Users/Me, /Genres, /Persons, /Studios, /Items/Filters.
	meRec := doReq(http.MethodGet, "/emby/Users/Me", tok1, nil)
	if meRec.Code != http.StatusOK {
		t.Fatalf("GET /emby/Users/Me status=%d body=%s", meRec.Code, meRec.Body.String())
	}
	var meDTO embyUserDto
	_ = json.Unmarshal(meRec.Body.Bytes(), &meDTO)
	if meDTO.Name != "listener" || meDTO.ID != userHex {
		t.Fatalf("unexpected /Users/Me DTO: %+v", meDTO)
	}

	for _, tc := range []struct {
		path     string
		wantType string
		wantName string
	}{
		{"/emby/Genres", "Genre", "Sci-Fi"},
		{"/emby/Persons", "Person", "Matthew McConaughey"},
		{"/emby/Studios", "Studio", "Paramount Pictures"},
	} {
		rec := doReq(http.MethodGet, tc.path, tok1, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status=%d body=%s", tc.path, rec.Code, rec.Body.String())
		}
		var res itemsResultDto
		if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
			t.Fatalf("unmarshal %s: %v", tc.path, err)
		}
		if res.TotalRecordCount != 1 || len(res.Items) != 1 || res.Items[0].Type != tc.wantType || res.Items[0].Name != tc.wantName {
			t.Fatalf("GET %s unexpected result: %+v", tc.path, res)
		}
	}

	filtersRec := doReq(http.MethodGet, "/emby/Items/Filters", tok1, nil)
	if filtersRec.Code != http.StatusOK {
		t.Fatalf("GET /emby/Items/Filters status=%d body=%s", filtersRec.Code, filtersRec.Body.String())
	}
	var filtersDTO queryFiltersLegacyDto
	if err := json.Unmarshal(filtersRec.Body.Bytes(), &filtersDTO); err != nil {
		t.Fatalf("unmarshal /Items/Filters: %v", err)
	}
	if len(filtersDTO.Genres) != 1 || filtersDTO.Genres[0] != "Sci-Fi" ||
		len(filtersDTO.Years) != 2 || filtersDTO.Years[0] != 2014 || filtersDTO.Years[1] != 2013 {
		t.Fatalf("unexpected /Items/Filters DTO: %+v", filtersDTO)
	}

	// 6. PlaybackInfo enforces MaxActiveSessions=1 via playstate.ActiveCountForUser.
	psSvc.ReportHeartbeat(ctx, playstate.ActiveStream{
		SessionID: sess1.SessionID,
		UserID:    u.ID,
		ItemID:    100,
		AssetID:   500,
		Tier:      "direct_play",
	}, now)

	// Same active session can re-negotiate PlaybackInfo.
	if recSame := doReq(http.MethodPost, "/emby/Items/"+movieHex+"/PlaybackInfo", tok1, map[string]any{}); recSame.Code != http.StatusOK {
		t.Fatalf("same-session PlaybackInfo status=%d, want 200 (body=%s)", recSame.Code, recSame.Body.String())
	}
	// Second concurrent session is blocked with 429 + Retry-After.
	recLimit := doReq(http.MethodPost, "/emby/Items/"+movieHex+"/PlaybackInfo", tok2, map[string]any{})
	if recLimit.Code != http.StatusTooManyRequests || recLimit.Header().Get("Retry-After") == "" {
		t.Fatalf("second-session PlaybackInfo status=%d retry=%q, want 429", recLimit.Code, recLimit.Header().Get("Retry-After"))
	}

	// 7. Emby AuthenticateByName enforces LoginRateLimiter (429 + Retry-After).
	for i := 0; i < 3; i++ {
		if rec := doReq(http.MethodPost, "/emby/Users/AuthenticateByName", "", map[string]string{"Username": "listener", "Pw": "bad-pw"}); rec.Code != http.StatusUnauthorized {
			t.Fatalf("emby bad login #%d status=%d, want 401", i+1, rec.Code)
		}
	}
	recRL := doReq(http.MethodPost, "/emby/Users/AuthenticateByName", "", map[string]string{"Username": "listener", "Pw": "secret-pw"})
	if recRL.Code != http.StatusTooManyRequests {
		t.Fatalf("emby rate-limited login status=%d, want 429 (body=%s)", recRL.Code, recRL.Body.String())
	}
	if secs, err := strconv.Atoi(recRL.Header().Get("Retry-After")); err != nil || secs <= 0 {
		t.Fatalf("emby Retry-After invalid: %q", recRL.Header().Get("Retry-After"))
	}
}
