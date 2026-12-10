package plex_test

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/compat/plex"
	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/mediaplane"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/storage"
)

func makePlexTestPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, color.RGBA{
				R: uint8((x * 255) / max(w, 1)),
				G: uint8((y * 255) / max(h, 1)),
				B: 200,
				A: 255,
			})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

type p4PlexEnv struct {
	adapter          *plex.Adapter
	handler          http.Handler
	aliceToken       string
	aliceSessionID   int64
	restrictedToken  string
	releasedMu       sync.Mutex
	releasedSessions []int64
}

func newP4PlexEnv(t *testing.T) *p4PlexEnv {
	t.Helper()
	ctx := context.Background()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	idRepo := identity.NewMemoryRepository()
	idSvc := identity.NewService(idRepo, nil, identity.WithBcryptCost(4), identity.WithClock(clock))
	t.Cleanup(func() { _ = idSvc.Close() })

	allowTC := true
	if _, err := idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username:         "alice",
		Password:         "pass123",
		Role:             identity.RoleUser,
		AllowTranscode:   &allowTC,
		AllowedLibraries: []int64{1, 2},
	}); err != nil {
		t.Fatalf("CreateUser alice: %v", err)
	}
	if _, err := idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username:         "restricted",
		Password:         "pass123",
		Role:             identity.RoleUser,
		AllowTranscode:   &allowTC,
		AllowedLibraries: []int64{1},
	}); err != nil {
		t.Fatalf("CreateUser restricted: %v", err)
	}

	aliceTok, aliceP, err := idSvc.Authenticate(ctx, "alice", "pass123", "Plex iOS", "dev-1", "plex", 0)
	if err != nil {
		t.Fatalf("auth alice: %v", err)
	}
	restrictedTok, _, err := idSvc.Authenticate(ctx, "restricted", "pass123", "Plex Web", "dev-2", "plex", 0)
	if err != nil {
		t.Fatalf("auth restricted: %v", err)
	}

	blobStore := blob.NewMemoryStore(blob.WithClock(clock))
	posterKey, _, err := blobStore.Put(ctx, bytes.NewReader(makePlexTestPNG(t, 800, 600)))
	if err != nil {
		t.Fatalf("put poster: %v", err)
	}
	artKey, _, err := blobStore.Put(ctx, bytes.NewReader(makePlexTestPNG(t, 1200, 600)))
	if err != nil {
		t.Fatalf("put art: %v", err)
	}
	subSRT := "1\n00:00:01,000 --> 00:00:03,500\nHello Plex subtitle!\n"
	subKey, _, err := blobStore.Put(ctx, strings.NewReader(subSRT))
	if err != nil {
		t.Fatalf("put subtitle: %v", err)
	}

	movie := catalog.ItemSummary{
		ID: 101, LibraryID: 1, Kind: catalog.KindMovie,
		Title: "Blade Runner 2049", SortTitle: "Blade Runner 2049", ReleaseYear: 2017,
		AddedAtUnix: 1700000500000, DurationMS: 9840000, PosterBlobKey: posterKey, BackdropBlobKey: artKey,
	}
	series := catalog.ItemSummary{
		ID: 201, LibraryID: 2, Kind: catalog.KindSeries,
		Title: "Severance", SortTitle: "Severance", ReleaseYear: 2022,
		AddedAtUnix: 1700000400000, PosterBlobKey: posterKey,
	}
	s1 := catalog.ItemSummary{
		ID: 202, LibraryID: 2, Kind: catalog.KindSeason,
		Title: "Season 1", SortTitle: "Season 1", ParentID: 201, SeriesID: 201, GroupNum: 1,
	}
	s2 := catalog.ItemSummary{
		ID: 203, LibraryID: 2, Kind: catalog.KindSeason,
		Title: "Season 2", SortTitle: "Season 2", ParentID: 201, SeriesID: 201, GroupNum: 2,
	}
	ep1 := catalog.ItemSummary{
		ID: 211, LibraryID: 2, Kind: catalog.KindEpisode,
		Title: "Good News About Hell", SortTitle: "Good News About Hell", ParentID: 202, SeriesID: 201,
		GroupNum: 1, ItemNum: 1, DurationMS: 3400000, AddedAtUnix: 1700000300000,
	}
	ep2 := catalog.ItemSummary{
		ID: 212, LibraryID: 2, Kind: catalog.KindEpisode,
		Title: "Half Loop", SortTitle: "Half Loop", ParentID: 202, SeriesID: 201,
		GroupNum: 1, ItemNum: 2, DurationMS: 3300000, AddedAtUnix: 1700000350000,
	}
	ep3 := catalog.ItemSummary{
		ID: 213, LibraryID: 2, Kind: catalog.KindEpisode,
		Title: "Hello, Ms. Cobel", SortTitle: "Hello, Ms. Cobel", ParentID: 203, SeriesID: 201,
		GroupNum: 2, ItemNum: 1, DurationMS: 3200000, AddedAtUnix: 1700000600000,
	}

	catRepo := &testCatalogRepo{
		libs: []catalog.LibraryView{
			{ID: 1, Name: "Movies", Kind: catalog.LibraryKindMovie, ItemCount: 1},
			{ID: 2, Name: "TV Shows", Kind: catalog.LibraryKindTV, ItemCount: 6},
		},
		shards: map[int64]catalog.LibraryShardData{
			1: {
				Library: catalog.LibraryView{ID: 1, Name: "Movies", Kind: catalog.LibraryKindMovie, ItemCount: 1},
				Items:   []catalog.ItemSummary{movie},
			},
			2: {
				Library: catalog.LibraryView{ID: 2, Name: "TV Shows", Kind: catalog.LibraryKindTV, ItemCount: 6},
				Items:   []catalog.ItemSummary{series, s1, s2, ep1, ep2, ep3},
			},
		},
		details: map[int64]*catalog.ItemDetail{
			101: {
				ItemSummary: movie,
				Versions: []catalog.MediaVersion{{
					ID: 1001, ItemID: 101, Label: "4K HEVC", IsDefault: true,
					Assets: []catalog.MediaAsset{{
						ID: 5001, VersionID: 1001, LibraryID: 1, Container: "mkv", DurationMS: 9840000, BitrateBPS: 15_000_000,
						Streams: []catalog.MediaStream{
							{AssetID: 5001, StreamIndex: 0, Kind: "video", Codec: "hevc", Width: 3840, Height: 2160, BitDepth: 10, ColorTransfer: "smpte2084"},
							{AssetID: 5001, StreamIndex: 1, Kind: "audio", Codec: "eac3", Channels: 6, IsDefault: true},
							{AssetID: 5001, StreamIndex: 2, Kind: "subtitle", Codec: "srt", Language: "en", Title: "English", IsExternal: true, BlobKey: subKey},
						},
					}},
				}},
			},
			211: {
				ItemSummary: ep1,
				Versions: []catalog.MediaVersion{{
					ID: 2001, ItemID: 211, Label: "1080p", IsDefault: true,
					Assets: []catalog.MediaAsset{{
						ID: 5002, VersionID: 2001, LibraryID: 2, Container: "mp4", DurationMS: 3400000, BitrateBPS: 8_000_000,
						Streams: []catalog.MediaStream{
							{AssetID: 5002, StreamIndex: 0, Kind: "video", Codec: "h264", Width: 1920, Height: 1080, BitDepth: 8},
							{AssetID: 5002, StreamIndex: 1, Kind: "audio", Codec: "aac", Channels: 2, IsDefault: true},
							{AssetID: 5002, StreamIndex: 2, Kind: "subtitle", Codec: "srt", Language: "en", IsExternal: true, BlobKey: subKey},
						},
					}},
				}},
			},
		},
		states: map[int64]map[int64]catalog.UserItemSummary{
			aliceP.User.ID: {
				101: {PositionMS: 1200000, LastPlayedUnix: 1700000900000},
				211: {Watched: true, PlayCount: 1, LastPlayedUnix: 1700000800000},
			},
		},
	}

	catSvc := catalog.NewService(catalog.NewIndex(catalog.DefaultIndexConfig()), catRepo)
	if err := catSvc.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}
	psSvc := playstate.NewService(playstate.NewMemoryStore(), nil, playstate.Config{
		NodeID:        "node-p4",
		FlushInterval: time.Hour,
		ActiveTTL:     5 * time.Minute,
	})

	signer, err := ticket.NewSigner(ticket.KeyRing{
		ActiveEpoch: 1,
		Keys: map[uint32][]byte{
			1: []byte("0123456789abcdef0123456789abcdef"),
		},
	})
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	backend, err := storage.NewMemoryBackendFromMap(map[string][]byte{
		"br2049.mkv": []byte("dummy-mkv"),
		"s01e01.mp4": []byte("dummy-mp4"),
	})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	t.Cleanup(func() { _ = backend.Close() })
	resolver := &testAssetResolver{
		assets: map[int64]mediaplane.AssetMeta{
			5001: {AssetID: 5001, ItemID: 101, LibraryID: 1, RelPath: "br2049.mkv", Container: "mkv"},
			5002: {AssetID: 5002, ItemID: 211, LibraryID: 2, RelPath: "s01e01.mp4", Container: "mp4"},
		},
		backend: backend,
	}
	mpSvc, err := mediaplane.NewService(mediaplane.Config{
		Signer: signer, Assets: resolver, Blobs: blobStore, Transcoder: testTranscoder{}, Now: clock,
	})
	if err != nil {
		t.Fatalf("mediaplane.NewService: %v", err)
	}

	env := &p4PlexEnv{
		aliceToken:      aliceTok,
		aliceSessionID:  aliceP.SessionID,
		restrictedToken: restrictedTok,
	}

	adapter := plex.NewAdapter(plex.Config{
		Identity:   idSvc,
		Catalog:    catSvc,
		Playstate:  psSvc,
		MediaPlane: mpSvc,
		ReleaseSession: func(sessionID int64) {
			env.releasedMu.Lock()
			env.releasedSessions = append(env.releasedSessions, sessionID)
			env.releasedMu.Unlock()
		},
		Now: clock,
	})
	env.adapter = adapter
	env.handler = adapter.Handler()
	return env
}

func TestPlexRecentlyAddedOnDeckAndAllLeaves(t *testing.T) {
	env := newP4PlexEnv(t)

	// 1. GET /library/recentlyAdded (JSON + type filter).
	req := httptest.NewRequest(http.MethodGet, "/library/recentlyAdded?type=1", nil)
	req.Header.Set("X-Plex-Token", env.aliceToken)
	req.Header.Set("Accept", "application/json")
	rec := httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/library/recentlyAdded status=%d: %s", rec.Code, rec.Body.String())
	}
	var raEnv struct {
		MediaContainer plex.MediaContainer `json:"MediaContainer"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &raEnv); err != nil {
		t.Fatalf("unmarshal recentlyAdded: %v", err)
	}
	if raEnv.MediaContainer.Size != 1 || raEnv.MediaContainer.Metadata[0].RatingKey != "101" {
		t.Fatalf("unexpected recentlyAdded movies: %+v", raEnv.MediaContainer)
	}

	// 2. GET /library/onDeck (contains in-progress movie 101 and NextUp ep 212).
	req = httptest.NewRequest(http.MethodGet, "/library/onDeck", nil)
	req.Header.Set("X-Plex-Token", env.aliceToken)
	req.Header.Set("Accept", "application/json")
	rec = httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/library/onDeck status=%d: %s", rec.Code, rec.Body.String())
	}
	var odEnv struct {
		MediaContainer plex.MediaContainer `json:"MediaContainer"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &odEnv); err != nil {
		t.Fatalf("unmarshal onDeck: %v", err)
	}
	if odEnv.MediaContainer.Size != 2 || odEnv.MediaContainer.Metadata[0].RatingKey != "101" || odEnv.MediaContainer.Metadata[1].RatingKey != "212" {
		t.Fatalf("expected onDeck [101, 212], got %+v", odEnv.MediaContainer.Metadata)
	}

	// 3. GET /library/metadata/{seriesId}/allLeaves returns all 3 episodes across 2 seasons.
	req = httptest.NewRequest(http.MethodGet, "/library/metadata/201/allLeaves", nil)
	req.Header.Set("X-Plex-Token", env.aliceToken)
	req.Header.Set("Accept", "application/json")
	rec = httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/allLeaves status=%d: %s", rec.Code, rec.Body.String())
	}
	var leavesEnv struct {
		MediaContainer plex.MediaContainer `json:"MediaContainer"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &leavesEnv); err != nil {
		t.Fatalf("unmarshal allLeaves: %v", err)
	}
	if leavesEnv.MediaContainer.Size != 3 || leavesEnv.MediaContainer.ViewGroup != "episode" {
		t.Fatalf("expected 3 episode leaves, got %+v", leavesEnv.MediaContainer)
	}
	if leavesEnv.MediaContainer.Metadata[0].GrandparentTitle != "Severance" {
		t.Fatalf("expected GrandparentTitle=Severance, got %q", leavesEnv.MediaContainer.Metadata[0].GrandparentTitle)
	}

	// Restricted user cannot access series 201 (lib 2).
	req = httptest.NewRequest(http.MethodGet, "/library/metadata/201/allLeaves", nil)
	req.Header.Set("X-Plex-Token", env.restrictedToken)
	rec = httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for restricted allLeaves, got %d", rec.Code)
	}
}

func TestPlexSubtitleStreamKeyDeliveryAndRBAC(t *testing.T) {
	env := newP4PlexEnv(t)

	// 1. Metadata populates key="/library/streams/5001/2" on subtitle stream.
	req := httptest.NewRequest(http.MethodGet, "/library/metadata/101", nil)
	req.Header.Set("X-Plex-Token", env.aliceToken)
	req.Header.Set("Accept", "application/json")
	rec := httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("metadata 101 status=%d", rec.Code)
	}
	var mdEnv struct {
		MediaContainer plex.MediaContainer `json:"MediaContainer"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &mdEnv); err != nil {
		t.Fatalf("unmarshal metadata: %v", err)
	}
	streams := mdEnv.MediaContainer.Metadata[0].Media[0].Part[0].Stream
	subKey := ""
	for _, st := range streams {
		if st.StreamType == 3 {
			subKey = st.Key
		} else if st.Key != "" {
			t.Fatalf("non-subtitle stream should not have key, got %+v", st)
		}
	}
	if subKey != "/library/streams/5001/2" {
		t.Fatalf("expected subtitle key '/library/streams/5001/2', got %q", subKey)
	}

	// 2. Fetch external subtitle via /library/streams/5001/2.
	req = httptest.NewRequest(http.MethodGet, subKey, nil)
	req.Header.Set("X-Plex-Token", env.aliceToken)
	rec = httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s status=%d: %s", subKey, rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "Hello Plex subtitle!") {
		t.Fatalf("unexpected subtitle body: %q", rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "x-subrip") {
		t.Fatalf("expected x-subrip content-type, got %q", ct)
	}

	// 3. Optional format=vtt conversion works cleanly.
	req = httptest.NewRequest(http.MethodGet, subKey+"?format=vtt", nil)
	req.Header.Set("X-Plex-Token", env.aliceToken)
	rec = httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Body.String(), "WEBVTT\n\n") {
		t.Fatalf("expected WebVTT conversion, got status=%d body=%q", rec.Code, rec.Body.String())
	}

	// 4. Restricted user cannot fetch subtitle from library 2 asset 5002.
	req = httptest.NewRequest(http.MethodGet, "/library/streams/5002/2", nil)
	req.Header.Set("X-Plex-Token", env.restrictedToken)
	rec = httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for restricted subtitle stream, got %d", rec.Code)
	}
}

func TestPlexUniversalTranscodePingStopAndPhotoTranscode(t *testing.T) {
	env := newP4PlexEnv(t)

	// 1. Ping keep-alive.
	req := httptest.NewRequest(http.MethodGet, "/video/:/transcode/universal/ping?session=abc", nil)
	req.Header.Set("X-Plex-Token", env.aliceToken)
	rec := httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("universal/ping status=%d", rec.Code)
	}

	// 2. Stop invokes ReleaseSession.
	req = httptest.NewRequest(http.MethodGet, "/video/:/transcode/universal/stop?session=abc", nil)
	req.Header.Set("X-Plex-Token", env.aliceToken)
	rec = httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("universal/stop status=%d", rec.Code)
	}
	env.releasedMu.Lock()
	gotReleased := append([]int64(nil), env.releasedSessions...)
	env.releasedMu.Unlock()
	if len(gotReleased) != 1 || gotReleased[0] != env.aliceSessionID {
		t.Fatalf("expected ReleaseSession(%d), got %v", env.aliceSessionID, gotReleased)
	}

	// 3. /photo/:/transcode downscales 800x600 poster with width=200&height=200 (quantized to canonical 240 bucket -> 240x180 JPEG).
	photoURL := "/photo/:/transcode?width=200&height=200&url=" + url.QueryEscape("/library/metadata/101/thumb/1700000")
	req = httptest.NewRequest(http.MethodGet, photoURL, nil)
	req.Header.Set("X-Plex-Token", env.aliceToken)
	rec = httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/photo/:/transcode status=%d: %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "image/jpeg" {
		t.Fatalf("expected image/jpeg, got %q", ct)
	}
	img, err := jpeg.Decode(bytes.NewReader(rec.Body.Bytes()))
	if err != nil {
		t.Fatalf("jpeg.Decode: %v", err)
	}
	if img.Bounds().Dx() != 240 || img.Bounds().Dy() != 180 {
		t.Fatalf("expected 240x180 (quantized bucket), got %dx%d", img.Bounds().Dx(), img.Bounds().Dy())
	}

	// 4. /photo/:/transcode rejects SSRF / non-metadata URLs with 400.
	req = httptest.NewRequest(http.MethodGet, "/photo/:/transcode?width=200&url="+url.QueryEscape("http://169.254.169.254/latest/meta-data"), nil)
	req.Header.Set("X-Plex-Token", env.aliceToken)
	rec = httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid photo url, got %d", rec.Code)
	}

	// 5. /photo/:/transcode enforces RBAC (403 on restricted library item 201).
	req = httptest.NewRequest(http.MethodGet, "/photo/:/transcode?width=200&url="+url.QueryEscape("/library/metadata/201/thumb"), nil)
	req.Header.Set("X-Plex-Token", env.restrictedToken)
	rec = httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for restricted photo transcode, got %d", rec.Code)
	}
}

func TestPlexUniversalDecisionCodesAndProfileExtra(t *testing.T) {
	env := newP4PlexEnv(t)

	// 1. Direct Play decision on 1080p MP4 H264 AAC (item 211): XML + JSON codes & Part.decision="directplay".
	req := httptest.NewRequest(http.MethodGet, "/video/:/transcode/universal/decision?path=/library/metadata/211&directPlay=1", nil)
	req.Header.Set("X-Plex-Token", env.aliceToken)
	rec := httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("decision directplay XML status=%d: %s", rec.Code, rec.Body.String())
	}
	xmlBody := rec.Body.String()
	if !strings.Contains(xmlBody, `generalDecisionCode="1000"`) ||
		!strings.Contains(xmlBody, `directPlayDecisionCode="1000"`) ||
		!strings.Contains(xmlBody, `transcodeDecisionCode="1001"`) ||
		!strings.Contains(xmlBody, `decision="directplay"`) {
		t.Fatalf("missing expected XML decision attributes: %s", xmlBody)
	}
	var parsedXML struct {
		GeneralDecisionCode    int `xml:"generalDecisionCode,attr"`
		DirectPlayDecisionCode int `xml:"directPlayDecisionCode,attr"`
		TranscodeDecisionCode  int `xml:"transcodeDecisionCode,attr"`
	}
	if err := xml.Unmarshal(rec.Body.Bytes(), &parsedXML); err != nil {
		t.Fatalf("xml.Unmarshal: %v", err)
	}
	if parsedXML.GeneralDecisionCode != 1000 || parsedXML.DirectPlayDecisionCode != 1000 || parsedXML.TranscodeDecisionCode != 1001 {
		t.Fatalf("unexpected parsed XML decision codes: %+v", parsedXML)
	}

	// 2. Plex Web client normally cannot direct-play 4K 10-bit HDR MKV HEVC+EAC3 (item 101) -> transcode.
	req = httptest.NewRequest(http.MethodGet, "/video/:/transcode/universal/decision?path=/library/metadata/101&directPlay=1", nil)
	req.Header.Set("X-Plex-Token", env.aliceToken)
	req.Header.Set("X-Plex-Platform", "Chrome")
	req.Header.Set("Accept", "application/json")
	rec = httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("decision web transcode status=%d", rec.Code)
	}
	var decEnv struct {
		MediaContainer plex.MediaContainer `json:"MediaContainer"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &decEnv); err != nil {
		t.Fatalf("unmarshal decision JSON: %v", err)
	}
	if decEnv.MediaContainer.GeneralDecisionCode != 1000 ||
		decEnv.MediaContainer.DirectPlayDecisionCode != 3000 ||
		decEnv.MediaContainer.TranscodeDecisionCode != 1001 ||
		decEnv.MediaContainer.Metadata[0].Media[0].Part[0].Decision != "transcode" {
		t.Fatalf("unexpected transcode decision JSON: %+v", decEnv.MediaContainer)
	}

	// 3. X-Plex-Client-Profile-Extra: add-direct-play-profile + add-limitation + append-transcode-target-codec.
	//    Native client with add-direct-play-profile(mkv+hevc+eac3) direct-plays 4K HDR item 101,
	//    then add-limitation(videoCodec=hevc, notMatch video.colorTrc=smpte2084) forces transcode!
	req = httptest.NewRequest(http.MethodGet, "/video/:/transcode/universal/decision?path=/library/metadata/101", nil)
	req.Header.Set("X-Plex-Token", env.aliceToken)
	req.Header.Set("X-Plex-Platform", "tvOS")
	req.Header.Set("X-Plex-Client-Profile-Extra",
		"add-direct-play-profile(type=videoProfile&container=mkv&videoCodec=hevc&audioCodec=eac3)+append-transcode-target-codec(type=videoProfile&context=streaming&protocol=hls&videoCodec=hevc&audioCodec=aac)",
	)
	req.Header.Set("Accept", "application/json")
	rec = httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("decision with add-direct-play-profile status=%d", rec.Code)
	}
	decEnv = struct {
		MediaContainer plex.MediaContainer `json:"MediaContainer"`
	}{}
	if err := json.Unmarshal(rec.Body.Bytes(), &decEnv); err != nil {
		t.Fatalf("unmarshal directplay extra JSON: %v", err)
	}
	if decEnv.MediaContainer.Metadata[0].Media[0].Part[0].Decision != "directplay" {
		t.Fatalf("expected directplay via add-direct-play-profile(mkv+hevc+eac3), got %q (tier=%s)",
			decEnv.MediaContainer.Metadata[0].Media[0].Part[0].Decision, rec.Header().Get("X-Goby-Playback-Tier"))
	}

	// Now add HDR exclusion limitation on hevc -> must transcode!
	req = httptest.NewRequest(http.MethodGet, "/video/:/transcode/universal/decision?path=/library/metadata/101", nil)
	req.Header.Set("X-Plex-Token", env.aliceToken)
	req.Header.Set("X-Plex-Platform", "tvOS")
	req.Header.Set("X-Plex-Client-Profile-Extra",
		"add-direct-play-profile(type=videoProfile&container=mkv&videoCodec=hevc&audioCodec=eac3)+add-limitation(scope=videoCodec&scopeName=hevc&type=notMatch&name=video.colorTrc&value=smpte2084)",
	)
	req.Header.Set("Accept", "application/json")
	rec = httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("decision with HDR limitation status=%d", rec.Code)
	}
	decEnv = struct {
		MediaContainer plex.MediaContainer `json:"MediaContainer"`
	}{}
	if err := json.Unmarshal(rec.Body.Bytes(), &decEnv); err != nil {
		t.Fatalf("unmarshal limited JSON: %v", err)
	}
	if decEnv.MediaContainer.Metadata[0].Media[0].Part[0].Decision != "transcode" {
		t.Fatalf("expected transcode when add-limitation excludes smpte2084 HDR, got %q",
			decEnv.MediaContainer.Metadata[0].Media[0].Part[0].Decision)
	}

	// Verify add-limitation video.width upperBound=1280 forces 1080p h264 (item 211) to transcode!
	req = httptest.NewRequest(http.MethodGet, "/video/:/transcode/universal/decision?path=/library/metadata/211&directPlay=1", nil)
	req.Header.Set("X-Plex-Token", env.aliceToken)
	req.Header.Set("X-Plex-Client-Profile-Extra",
		"add-limitation(scope=videoCodec&scopeName=h264&type=upperBound&name=video.width&value=1280)",
	)
	req.Header.Set("Accept", "application/json")
	rec = httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("decision with width limitation status=%d", rec.Code)
	}
	decEnv = struct {
		MediaContainer plex.MediaContainer `json:"MediaContainer"`
	}{}
	if err := json.Unmarshal(rec.Body.Bytes(), &decEnv); err != nil {
		t.Fatalf("unmarshal width limited JSON: %v", err)
	}
	if decEnv.MediaContainer.Metadata[0].Media[0].Part[0].Decision != "transcode" {
		t.Fatalf("expected transcode when add-limitation caps h264 width to 1280, got %q",
			decEnv.MediaContainer.Metadata[0].Media[0].Part[0].Decision)
	}
}
