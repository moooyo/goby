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
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/playback"
	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/mediaplane"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/storage"
)

type p1EntityCatalogRepo struct {
	*testCatalogRepo
	entities map[int64]catalog.EntitySummary
	// optional per-entity library ID for RBAC verification; 0 means visible to any library.
	entityLib map[int64]int64
}

func (r *p1EntityCatalogRepo) GetEntity(_ context.Context, access catalog.UserAccess, entityID int64) (catalog.EntitySummary, error) {
	ent, ok := r.entities[entityID]
	if !ok {
		return catalog.EntitySummary{}, catalog.ErrNotFound
	}
	if libID := r.entityLib[entityID]; libID > 0 && !access.AllowsLibrary(libID) {
		return catalog.EntitySummary{}, catalog.ErrNotFound
	}
	return ent, nil
}

func (r *p1EntityCatalogRepo) ListEntities(ctx context.Context, access catalog.UserAccess, kind string, limit, offset int) ([]catalog.EntitySummary, int, error) {
	return r.ListEntitiesFiltered(ctx, access, kind, "", "", limit, offset)
}

func (r *p1EntityCatalogRepo) ListEntitiesFiltered(_ context.Context, access catalog.UserAccess, kind, searchTerm, nameStartsWith string, limit, offset int) ([]catalog.EntitySummary, int, error) {
	searchLower := strings.ToLower(strings.TrimSpace(searchTerm))
	prefixLower := strings.ToLower(strings.TrimSpace(nameStartsWith))
	var all []catalog.EntitySummary
	for _, ent := range r.entities {
		if libID := r.entityLib[ent.ID]; libID > 0 && !access.AllowsLibrary(libID) {
			continue
		}
		if kind != "" && !strings.EqualFold(ent.Kind, kind) {
			continue
		}
		lowerName := strings.ToLower(ent.Name)
		if searchLower != "" && !strings.Contains(lowerName, searchLower) {
			continue
		}
		if prefixLower != "" && !strings.HasPrefix(lowerName, prefixLower) {
			continue
		}
		all = append(all, ent)
	}
	total := len(all)
	if offset >= total {
		return nil, total, nil
	}
	end := min(offset+limit, total)
	return all[offset:end], total, nil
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

	baseRepo := (&testCatalogRepo{
		shards: map[int64]testLibraryData{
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
	}).initPG(t)
	catRepo := &p1EntityCatalogRepo{
		testCatalogRepo: baseRepo,
		entities: map[int64]catalog.EntitySummary{
			9001: {ID: 9001, Kind: "person", Name: "Matthew McConaughey", ImageBlobKey: portraitKey, ItemCount: 1},
			9002: {ID: 9002, Kind: "genre", Name: "Sci-Fi", ItemCount: 1},
			9003: {ID: 9003, Kind: "studio", Name: "Paramount Pictures", ItemCount: 1},
		},
	}
	catSvc := catalog.NewService(catRepo)
	if err := catSvc.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}

	// Identity with MaxActiveSessions=1 (for concurrency enforcement test).
	idSvc := identity.NewService(identity.NewPGRepository(baseRepo.pool),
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

	psSvc := playstate.NewService(playstate.NewPGStore(baseRepo.pool), playstate.Config{NodeID: "emby-p1"})

	signer, err := ticket.NewSigner(ticket.KeyRing{
		ActiveEpoch: 1,
		Keys:        map[uint32][]byte{1: bytes.Repeat([]byte("k"), 32)},
	})
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	mpSvc, err := mediaplane.NewService(mediaplane.Config{
		Signer: signer,
		Assets: &testAssetResolver{
			backend: backend,
			assets: map[int64]mediaplane.AssetMeta{
				500: {AssetID: 500, ItemID: 100, LibraryID: 1, RelPath: "movie.mp4", FileSize: int64(len(movieBytes)), Container: "mp4", ContentType: "video/mp4"},
				601: {AssetID: 601, ItemID: 201, LibraryID: 2, RelPath: "track01.flac", FileSize: int64(len(audioBytes)), Container: "flac", ContentType: "audio/flac"},
			},
		},
		CustomBlobs:  blobStore,
		DerivedBlobs: blobStore,
		Now:          nowFn,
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

	// 1. Video stream: default / Static=true uses ServeDirect; Static=false returns 501 (use HLS transcoding).
	movieHex := EncodeHex32(100)
	directRec := doReq(http.MethodGet, "/emby/Videos/"+movieHex+"/stream.mp4?Static=true", tok1, nil)
	if directRec.Code != http.StatusOK || !bytes.Equal(directRec.Body.Bytes(), movieBytes) {
		t.Fatalf("Static=true stream status=%d body=%q", directRec.Code, directRec.Body.String())
	}

	progRec := doReq(http.MethodGet, "/emby/Videos/"+movieHex+"/stream.mp4?Static=false&StartTimeTicks=150000000&VideoCodec=h264&AudioCodec=aac&MaxStreamingBitrate=4000000&AudioStreamIndex=1", tok1, nil)
	if progRec.Code != http.StatusNotImplemented {
		t.Fatalf("Static=false video stream status=%d, want 501 (body=%q)", progRec.Code, progRec.Body.String())
	}

	// 2. Audio routes: /stream, /stream.flac, /universal stream direct audio bytes; Static=false returns 501.
	trackHex := EncodeHex32(201)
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
	audioProgRec := doReq(http.MethodGet, "/emby/Audio/"+trackHex+"/stream.flac?Static=false", tok1, nil)
	if audioProgRec.Code != http.StatusNotImplemented {
		t.Fatalf("Static=false audio stream status=%d, want 501 (body=%q)", audioProgRec.Code, audioProgRec.Body.String())
	}

	// 3. KindAlbum drill-down returns ordered tracks.
	userHex := EncodeHex32(u.ID)
	albumHex := EncodeHex32(200)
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

	// 4. Actor portrait serves entity ImageBlobKey via disjoint entity hex32 ID instead of 404,
	//    and enforces RBAC against users without access to the entity's library.
	personHex := EncodeEntityID(9001)
	imgRec := doReq(http.MethodGet, "/emby/Items/"+personHex+"/Images/Primary", tok1, nil)
	if imgRec.Code != http.StatusOK || !strings.HasPrefix(imgRec.Header().Get("Content-Type"), "image/") || len(imgRec.Body.Bytes()) == 0 {
		t.Fatalf("actor portrait status=%d ct=%q len=%d body=%s", imgRec.Code, imgRec.Header().Get("Content-Type"), imgRec.Body.Len(), imgRec.Body.String())
	}
	catRepo.entityLib = map[int64]int64{9001: 99} // library 99 not granted to listener
	deniedImgRec := doReq(http.MethodGet, "/emby/Items/"+personHex+"/Images/Primary", tok1, nil)
	if deniedImgRec.Code != http.StatusNotFound {
		t.Fatalf("unauthorized entity portrait status=%d, want 404 (body=%s)", deniedImgRec.Code, deniedImgRec.Body.String())
	}
	catRepo.entityLib = nil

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
		if _, isEnt := DecodeEntityID(res.Items[0].ID); !isEnt {
			t.Fatalf("GET %s returned non-entity ID %q", tc.path, res.Items[0].ID)
		}
	}
	filteredPersonsRec := doReq(http.MethodGet, "/emby/Persons?SearchTerm=matthew&NameStartsWith=m", tok1, nil)
	if filteredPersonsRec.Code != http.StatusOK {
		t.Fatalf("GET filtered /emby/Persons status=%d body=%s", filteredPersonsRec.Code, filteredPersonsRec.Body.String())
	}
	var filteredPersons itemsResultDto
	if err := json.Unmarshal(filteredPersonsRec.Body.Bytes(), &filteredPersons); err != nil {
		t.Fatalf("unmarshal filtered /emby/Persons: %v", err)
	}
	if filteredPersons.TotalRecordCount != 1 || len(filteredPersons.Items) != 1 || filteredPersons.Items[0].ID != personHex {
		t.Fatalf("GET filtered /emby/Persons unexpected result: %+v", filteredPersons)
	}

	filtersRec := doReq(http.MethodGet, "/emby/Items/Filters", tok1, nil)
	if filtersRec.Code != http.StatusOK {
		t.Fatalf("GET /emby/Items/Filters status=%d body=%s", filtersRec.Code, filtersRec.Body.String())
	}
	var filtersDTO queryFiltersLegacyDto
	if err := json.Unmarshal(filtersRec.Body.Bytes(), &filtersDTO); err != nil {
		t.Fatalf("unmarshal /Items/Filters: %v", err)
	}
	if len(filtersDTO.Genres) != 2 || !strings.EqualFold(filtersDTO.Genres[0], "Drama") || !strings.EqualFold(filtersDTO.Genres[1], "Sci-Fi") ||
		len(filtersDTO.Years) != 2 || filtersDTO.Years[0] != 2014 || filtersDTO.Years[1] != 2013 {
		t.Fatalf("unexpected /Items/Filters DTO: %+v", filtersDTO)
	}

	// 6. PlaybackInfo enforces MaxActiveSessions=1 without over-admitting probes or same-device retries.
	_ = sess1
	// 6a. Detail-page probe (IsPlayback=false) must NOT consume a concurrency slot.
	if recProbe := doReq(http.MethodPost, "/emby/Items/"+movieHex+"/PlaybackInfo?IsPlayback=false", tok1, map[string]any{}); recProbe.Code != http.StatusOK {
		t.Fatalf("detail-page probe PlaybackInfo status=%d, want 200 (body=%s)", recProbe.Code, recProbe.Body.String())
	}
	if got := psSvc.ActiveCountForUser(u.ID, nowFn()); got != 0 {
		t.Fatalf("IsPlayback=false probe consumed %d concurrency slots, want 0", got)
	}
	// 6b. Repeated PlaybackInfo calls from the same auth session (tok1) replace superseded
	// unpresented probes instead of tripping 429 concurrency_limit.
	recFirst := doReq(http.MethodPost, "/emby/Items/"+movieHex+"/PlaybackInfo", tok1, map[string]any{})
	if recFirst.Code != http.StatusOK {
		t.Fatalf("first-session PlaybackInfo status=%d, want 200 (body=%s)", recFirst.Code, recFirst.Body.String())
	}
	recReprobe := doReq(http.MethodPost, "/emby/Items/"+movieHex+"/PlaybackInfo", tok1, map[string]any{})
	if recReprobe.Code != http.StatusOK {
		t.Fatalf("same-session re-probe PlaybackInfo status=%d, want 200 (body=%s)", recReprobe.Code, recReprobe.Body.String())
	}
	var pbReprobe playbackInfoResponse
	if err := json.Unmarshal(recReprobe.Body.Bytes(), &pbReprobe); err != nil {
		t.Fatalf("decode reprobe PlaybackInfo: %v", err)
	}
	// 6c. Once playing (Sessions/Playing), same-device PlaybackInfo renegotiates cleanly (200 OK).
	if recPlay := doReq(http.MethodPost, "/emby/Sessions/Playing", tok1, map[string]any{
		"ItemId":        movieHex,
		"PlaySessionId": pbReprobe.PlaySessionID,
		"PlayMethod":    "DirectPlay",
	}); recPlay.Code != http.StatusNoContent {
		t.Fatalf("Sessions/Playing status=%d, want 204 (body=%s)", recPlay.Code, recPlay.Body.String())
	}
	recReneg := doReq(http.MethodPost, "/emby/Items/"+movieHex+"/PlaybackInfo", tok1, map[string]any{})
	if recReneg.Code != http.StatusOK {
		t.Fatalf("same-session mid-playback renegotiation PlaybackInfo status=%d, want 200 (body=%s)", recReneg.Code, recReneg.Body.String())
	}
	// 6d. Second concurrent session (different device / tok2) is still blocked with 429 + Retry-After.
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

type v13MemEntityCatalogRepo struct {
	*stubCatalogRepo
	entities map[int64]catalog.EntitySummary
}

func (r *v13MemEntityCatalogRepo) GetEntity(_ context.Context, _ catalog.UserAccess, entityID int64) (catalog.EntitySummary, error) {
	ent, ok := r.entities[entityID]
	if !ok {
		return catalog.EntitySummary{}, catalog.ErrNotFound
	}
	return ent, nil
}

func (r *v13MemEntityCatalogRepo) ListEntities(_ context.Context, _ catalog.UserAccess, _ string, _, _ int) ([]catalog.EntitySummary, int, error) {
	return nil, 0, nil
}

var _ catalog.EntityRepository = (*v13MemEntityCatalogRepo)(nil)

func TestV13EmbyQuotaBitrateProbeOnlyEntityParentAndSessionsScoping(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 25, 19, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }

	tmpDir := t.TempDir()
	mediaPath := filepath.Join(tmpDir, "big.mp4")
	if err := os.WriteFile(mediaPath, bytes.Repeat([]byte("A"), 4096), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}

	const (
		libID   int64 = 1
		item1ID int64 = 801
		item2ID int64 = 802
		asset1  int64 = 8001
		asset2  int64 = 8002
		entID   int64 = 77
	)
	baseRepo := &stubCatalogRepo{
		libs: []catalog.LibraryView{{ID: libID, Name: "Movies", Kind: catalog.LibraryKindMovie, ItemCount: 2}},
		items: map[int64]catalog.ItemSummary{
			item1ID: {ID: item1ID, LibraryID: libID, Kind: catalog.KindMovie, Title: "High Bitrate", SortTitle: "High Bitrate", DurationMS: 600_000},
			item2ID: {ID: item2ID, LibraryID: libID, Kind: catalog.KindMovie, Title: "Low Bitrate", SortTitle: "Low Bitrate", DurationMS: 600_000},
		},
		details: map[int64]*catalog.ItemDetail{
			item1ID: {
				ItemSummary: catalog.ItemSummary{ID: item1ID, LibraryID: libID, Kind: catalog.KindMovie, Title: "High Bitrate", DurationMS: 600_000},
				Versions: []catalog.MediaVersion{{
					ID: 1, ItemID: item1ID, IsDefault: true,
					Assets: []catalog.MediaAsset{{
						ID: asset1, RelPath: "big.mp4", Container: "mp4", FileSize: 4096,
						DurationMS: 600_000, BitrateBPS: 20_000_000, Status: "active", MediaRevision: 1,
						Streams: []catalog.MediaStream{
							{StreamIndex: 0, Kind: "video", Codec: "h264", Width: 1920, Height: 1080, BitDepth: 8},
							{StreamIndex: 1, Kind: "audio", Codec: "aac", Channels: 2, IsDefault: true},
						},
					}},
				}},
			},
			item2ID: {
				ItemSummary: catalog.ItemSummary{ID: item2ID, LibraryID: libID, Kind: catalog.KindMovie, Title: "Low Bitrate", DurationMS: 600_000},
				Versions: []catalog.MediaVersion{{
					ID: 2, ItemID: item2ID, IsDefault: true,
					Assets: []catalog.MediaAsset{{
						ID: asset2, RelPath: "big.mp4", Container: "mp4", FileSize: 4096,
						DurationMS: 600_000, BitrateBPS: 2_000_000, Status: "active", MediaRevision: 1,
						Streams: []catalog.MediaStream{
							{StreamIndex: 0, Kind: "video", Codec: "h264", Width: 1920, Height: 1080, BitDepth: 8},
							{StreamIndex: 1, Kind: "audio", Codec: "aac", Channels: 2, IsDefault: true},
						},
					}},
				}},
			},
		},
	}
	catRepo := &v13MemEntityCatalogRepo{
		stubCatalogRepo: baseRepo,
		entities: map[int64]catalog.EntitySummary{
			entID: {ID: entID, Kind: "genre", Name: "Sci-Fi", ItemCount: 1},
		},
	}
	catSvc := catalog.NewService(catRepo)

	idRepo := newMemEmbyAuthRepo()
	idSvc := identity.NewService(idRepo, identity.WithBcryptCost(4), identity.WithClock(nowFn))
	defer idSvc.Close()

	cappedUser, err := idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username: "capped", Password: "secret-password", Role: identity.RoleUser,
		AllowedLibraries: []int64{libID}, MaxActiveSessions: 1, MaxBitrateBPS: 5_000_000, AllowDownload: false,
	})
	if err != nil {
		t.Fatalf("CreateUser capped: %v", err)
	}
	dlUser, err := idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username: "downloader", Password: "secret-password", Role: identity.RoleUser,
		AllowedLibraries: []int64{libID}, MaxActiveSessions: 2, MaxBitrateBPS: 5_000_000, AllowDownload: true,
	})
	if err != nil {
		t.Fatalf("CreateUser downloader: %v", err)
	}
	adminUser, err := idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username: "boss", Password: "secret-password", Role: identity.RoleAdmin,
	})
	if err != nil {
		t.Fatalf("CreateUser admin: %v", err)
	}

	cappedTok1, _, _ := idSvc.Authenticate(ctx, "capped", "secret-password", "TV1", "d1", "emby", time.Hour)
	cappedTok2, _, _ := idSvc.Authenticate(ctx, "capped", "secret-password", "TV2", "d2", "emby", time.Hour)
	dlTok, _, _ := idSvc.Authenticate(ctx, "downloader", "secret-password", "Infuse", "d3", "emby", time.Hour)
	adminTok, _, _ := idSvc.Authenticate(ctx, "boss", "secret-password", "Admin", "d4", "emby", time.Hour)
	_ = dlUser
	_ = adminUser

	psSvc := playstate.NewService(nil, playstate.Config{NodeID: "n1", ActiveTTL: 90 * time.Second, FlushInterval: time.Hour, Now: nowFn})
	backend, err := storage.NewPOSIXBackend(tmpDir)
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}
	signer, err := ticket.NewSigner(ticket.KeyRing{ActiveEpoch: 1, Keys: map[uint32][]byte{1: []byte("0123456789abcdef0123456789abcdef")}})
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	mpSvc, err := mediaplane.NewService(mediaplane.Config{
		Signer:      signer,
		Revocations: idSvc.RevocationCache(),
		Now:         nowFn,
		Assets: &testAssetResolver{
			backend: backend,
			assets: map[int64]mediaplane.AssetMeta{
				asset1: {AssetID: asset1, ItemID: item1ID, LibraryID: libID, RelPath: "big.mp4", Container: "mp4", ContentType: "video/mp4", FileSize: 4096, MediaRevision: 1},
				asset2: {AssetID: asset2, ItemID: item2ID, LibraryID: libID, RelPath: "big.mp4", Container: "mp4", ContentType: "video/mp4", FileSize: 4096, MediaRevision: 1},
			},
		},
	})
	if err != nil {
		t.Fatalf("mediaplane: %v", err)
	}
	diag := playback.NewDecisionLog(16)
	adapter := NewAdapter(Config{
		Identity: idSvc, Catalog: catSvc, Playstate: psSvc, MediaPlane: mpSvc, Diagnostics: diag, Now: nowFn,
	})
	defer func() { _ = adapter.Close() }()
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
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if tok != "" {
			req.Header.Set("X-Emby-Token", tok)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	item1Hex := EncodeHex32(item1ID)
	item2Hex := EncodeHex32(item2ID)

	// 1. OPT-4: PlaybackInfo?IsPlayback=false sets ProbeOnly=true -> zero diagnostics recorded & empty URLs/tickets.
	probeRec := doReq(http.MethodPost, "/emby/Items/"+item2Hex+"/PlaybackInfo?IsPlayback=false", cappedTok1, map[string]any{})
	if probeRec.Code != http.StatusOK {
		t.Fatalf("IsPlayback=false status=%d body=%s", probeRec.Code, probeRec.Body.String())
	}
	if got := len(diag.Recent(16)); got != 0 {
		t.Fatalf("IsPlayback=false recorded %d diagnostics entries, want 0", got)
	}

	// 2. P1-4: serveDirectStream enforces MaxBitrateBPS for non-download users on both /stream and /original.
	if rec := doReq(http.MethodGet, "/emby/Videos/"+item1Hex+"/stream?Static=true", cappedTok1, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("high-bitrate /stream without AllowDownload status=%d, want 403", rec.Code)
	}
	if rec := doReq(http.MethodGet, "/emby/Videos/"+item1Hex+"/original", cappedTok1, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("high-bitrate /original without AllowDownload status=%d, want 403", rec.Code)
	}
	if rec := doReq(http.MethodGet, "/emby/Videos/"+item1Hex+"/original", dlTok, nil); rec.Code != http.StatusOK {
		t.Fatalf("high-bitrate /original with AllowDownload=true status=%d, want 200", rec.Code)
	}
	if rec := doReq(http.MethodGet, "/emby/Videos/"+item2Hex+"/stream?Static=true", cappedTok1, nil); rec.Code != http.StatusOK {
		t.Fatalf("within-cap /stream status=%d, want 200", rec.Code)
	}

	// 3. P1-2: Omitted PlaySessionId heartbeat enforces MaxActiveSessions=1 (429 + Retry-After: 5),
	//    while /Sessions/Playing/Stopped still commits with 204.
	if rec := doReq(http.MethodPost, "/emby/Sessions/Playing", cappedTok1, map[string]any{
		"ItemId": item2Hex, "PlayMethod": "DirectPlay", "PositionTicks": 100_000_000,
	}); rec.Code != http.StatusNoContent {
		t.Fatalf("first omitted-PlaySessionId Playing status=%d, want 204", rec.Code)
	}
	if rec := doReq(http.MethodPost, "/emby/Sessions/Playing", cappedTok2, map[string]any{
		"ItemId": item1Hex, "PlayMethod": "DirectPlay", "PositionTicks": 100_000_000,
	}); rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") != "5" {
		t.Fatalf("second device omitted-PlaySessionId Playing status=%d retry=%q, want 429 Retry-After:5", rec.Code, rec.Header().Get("Retry-After"))
	}
	// Terminal stop without PlaySessionId must bypass quota and succeed (204).
	if rec := doReq(http.MethodPost, "/emby/Sessions/Playing/Stopped", cappedTok2, map[string]any{
		"ItemId": item1Hex, "PlayMethod": "DirectPlay", "PositionTicks": 100_000_000,
	}); rec.Code != http.StatusNoContent {
		t.Fatalf("omitted-PlaySessionId Stopped at quota status=%d, want 204", rec.Code)
	}

	// 4. OPT-2: /emby/Sessions scopes non-admin to own shard while admin sees all users.
	if rec := doReq(http.MethodPost, "/emby/Sessions/Playing", dlTok, map[string]any{
		"ItemId": item2Hex, "PlayMethod": "DirectPlay", "PositionTicks": 200_000_000,
	}); rec.Code != http.StatusNoContent {
		t.Fatalf("dlUser Playing status=%d, want 204", rec.Code)
	}
	var userSessions []sessionInfoDto
	userSessRec := doReq(http.MethodGet, "/emby/Sessions", cappedTok1, nil)
	if userSessRec.Code != http.StatusOK || json.Unmarshal(userSessRec.Body.Bytes(), &userSessions) != nil || len(userSessions) != 1 || userSessions[0].UserID != EncodeHex32(cappedUser.ID) {
		t.Fatalf("non-admin /emby/Sessions = (code=%d, %+v), want 1 own session", userSessRec.Code, userSessions)
	}
	var adminSessions []sessionInfoDto
	adminSessRec := doReq(http.MethodGet, "/emby/Sessions", adminTok, nil)
	if adminSessRec.Code != http.StatusOK || json.Unmarshal(adminSessRec.Body.Bytes(), &adminSessions) != nil || len(adminSessions) != 2 {
		t.Fatalf("admin /emby/Sessions = (code=%d, %+v), want 2 sessions", adminSessRec.Code, adminSessions)
	}

	// 5. P2-11: ParentId=<entityHex32> routes through GetEntity and sets LongTailFilter.EntityID/EntityKind
	//    even for a single-library non-admin user!
	entHex := EncodeEntityID(entID)
	beforeLongTail := baseRepo.longTailCalls.Load()
	entItemsRec := doReq(http.MethodGet, "/emby/Users/"+EncodeHex32(cappedUser.ID)+"/Items?ParentId="+entHex, cappedTok1, nil)
	if entItemsRec.Code != http.StatusOK {
		t.Fatalf("ParentId=<entityHex32> status=%d body=%s", entItemsRec.Code, entItemsRec.Body.String())
	}
	baseRepo.mu.Lock()
	gotFilter := baseRepo.lastLongTail
	baseRepo.mu.Unlock()
	if calls := baseRepo.longTailCalls.Load() - beforeLongTail; calls != 1 || gotFilter.EntityID != entID || gotFilter.EntityKind != "genre" {
		t.Fatalf("ParentId=<entityHex32> filter = (calls=%d, EntityID=%d, EntityKind=%q), want (1, %d, genre)",
			calls, gotFilter.EntityID, gotFilter.EntityKind, entID)
	}
	// Missing entity returns 404 (not 400).
	missingEntRec := doReq(http.MethodGet, "/emby/Users/"+EncodeHex32(cappedUser.ID)+"/Items?ParentId="+EncodeEntityID(99999), cappedTok1, nil)
	if missingEntRec.Code != http.StatusNotFound {
		t.Fatalf("unknown ParentId=<entityHex32> status=%d, want 404", missingEntRec.Code)
	}
}
