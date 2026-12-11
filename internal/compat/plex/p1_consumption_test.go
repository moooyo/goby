package plex_test

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/compat/plex"
	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/mediaplane"
	"github.com/moooyo/goby/internal/platform/storage"
)

func TestPlexP1ConsumptionGapsAndMaxActiveSessions(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 11, 15, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }

	idSvc := identity.NewService(identity.NewMemoryRepository(), nil,
		identity.WithBcryptCost(4),
		identity.WithClock(nowFn),
	)
	defer idSvc.Close()

	u, err := idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username:          "plexuser",
		Password:          "pw",
		Role:              identity.RoleUser,
		AllowedLibraries:  []int64{1, 2},
		MaxActiveSessions: 1,
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	tok1, sess1, err := idSvc.Authenticate(ctx, "plexuser", "pw", "Infuse", "dev-1", "plex", 0)
	if err != nil {
		t.Fatalf("Authenticate #1: %v", err)
	}
	tok2, _, err := idSvc.Authenticate(ctx, "plexuser", "pw", "Kodi", "dev-2", "plex", 0)
	if err != nil {
		t.Fatalf("Authenticate #2: %v", err)
	}

	mediaDir := t.TempDir()
	mkvBytes := []byte("MKV-DIRECT-PLAY-PAYLOAD-0123456789ABCDEF")
	if err := os.WriteFile(filepath.Join(mediaDir, "film.mkv"), mkvBytes, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	backend, err := storage.NewPOSIXBackend(mediaDir)
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}

	movieOld := catalog.ItemSummary{
		ID: 101, LibraryID: 1, Kind: catalog.KindMovie,
		Title: "Older Film", SortTitle: "Older Film",
		DurationMS: 6_000_000, AddedAtUnix: now.Add(-48 * time.Hour).UnixMilli(),
	}
	movieNew := catalog.ItemSummary{
		ID: 102, LibraryID: 1, Kind: catalog.KindMovie,
		Title: "Newest Film", SortTitle: "Newest Film",
		DurationMS: 7_200_000, AddedAtUnix: now.Add(-1 * time.Hour).UnixMilli(),
	}
	album := catalog.ItemSummary{
		ID: 200, LibraryID: 2, Kind: catalog.KindAlbum,
		Title: "Discovery", SortTitle: "Discovery",
		ReleaseYear: 2001, AddedAtUnix: now.Add(-2 * time.Hour).UnixMilli(),
	}
	track1 := catalog.ItemSummary{
		ID: 201, LibraryID: 2, Kind: catalog.KindTrack,
		Title: "One More Time", SortTitle: "01",
		ParentID: 200, GroupNum: 1, ItemNum: 1,
		DurationMS: 320_000, AddedAtUnix: now.UnixMilli(),
	}
	track2 := catalog.ItemSummary{
		ID: 202, LibraryID: 2, Kind: catalog.KindTrack,
		Title: "Aerodynamic", SortTitle: "02",
		ParentID: 200, GroupNum: 1, ItemNum: 2,
		DurationMS: 212_000, AddedAtUnix: now.UnixMilli(),
	}
	secretMovie := catalog.ItemSummary{
		ID: 301, LibraryID: 3, Kind: catalog.KindMovie,
		Title: "Restricted Film", SortTitle: "Restricted Film",
		DurationMS: 5_000_000, AddedAtUnix: now.UnixMilli(),
	}

	catRepo := &testCatalogRepo{
		libs: []catalog.LibraryView{
			{ID: 1, Name: "Movies", Kind: catalog.LibraryKindMovie, ItemCount: 2},
			{ID: 2, Name: "Music", Kind: catalog.LibraryKindMusic, ItemCount: 3},
			{ID: 3, Name: "Private", Kind: catalog.LibraryKindMovie, ItemCount: 1},
		},
		shards: map[int64]catalog.LibraryShardData{
			1: {
				Library: catalog.LibraryView{ID: 1, Name: "Movies", Kind: catalog.LibraryKindMovie, ItemCount: 2},
				Items:   []catalog.ItemSummary{movieOld, movieNew},
			},
			2: {
				Library: catalog.LibraryView{ID: 2, Name: "Music", Kind: catalog.LibraryKindMusic, ItemCount: 3},
				Items:   []catalog.ItemSummary{album, track1, track2},
			},
			3: {
				Library: catalog.LibraryView{ID: 3, Name: "Private", Kind: catalog.LibraryKindMovie, ItemCount: 1},
				Items:   []catalog.ItemSummary{secretMovie},
			},
		},
		details: map[int64]*catalog.ItemDetail{
			102: {
				ItemSummary: movieNew,
				Versions: []catalog.MediaVersion{{
					ID: 10, ItemID: 102, Label: "1080p", IsDefault: true,
					Assets: []catalog.MediaAsset{{
						ID: 9500, VersionID: 10, LibraryID: 1, RelPath: "film.mkv",
						FileSize: int64(len(mkvBytes)), Container: "mkv", DurationMS: 7_200_000, BitrateBPS: 8_000_000, Status: "active",
						Streams: []catalog.MediaStream{
							{AssetID: 9500, StreamIndex: 0, Kind: "video", Codec: "h264", Width: 1920, Height: 1080},
							{AssetID: 9500, StreamIndex: 1, Kind: "audio", Codec: "aac", Channels: 2, IsDefault: true},
						},
					}},
				}},
			},
		},
		states: map[int64]map[int64]catalog.UserItemSummary{
			u.ID: {
				101: {PositionMS: 120_000, LastPlayedUnix: now.Add(-10 * time.Minute).UnixMilli()},
				201: {PositionMS: 30_000, LastPlayedUnix: now.Add(-5 * time.Minute).UnixMilli()},
			},
		},
	}

	catSvc := catalog.NewService(catalog.NewIndex(catalog.DefaultIndexConfig()), catRepo)
	if err := catSvc.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}

	psSvc := playstate.NewService(playstate.NewMemoryStore(), nil, playstate.Config{NodeID: "plex-p1"})
	signer, err := ticket.NewSigner(ticket.KeyRing{
		ActiveEpoch: 1,
		Keys:        map[uint32][]byte{1: bytes.Repeat([]byte("p"), 32)},
	})
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	mpSvc, err := mediaplane.NewService(mediaplane.Config{
		Signer: signer,
		Assets: &testAssetResolver{
			backend: backend,
			assets: map[int64]mediaplane.AssetMeta{
				9500: {
					AssetID: 9500, ItemID: 102, LibraryID: 1, RelPath: "film.mkv",
					FileSize: int64(len(mkvBytes)), Container: "mkv", DurationMS: 7_200_000,
					ContentType: "video/x-matroska",
					Video:       &mediaplane.VideoTrackMeta{Index: 0, Codec: "h264", Width: 1920, Height: 1080},
					AudioTracks: []mediaplane.TrackMeta{{Index: 1, Codec: "aac", Channels: 2, IsDefault: true}},
				},
			},
		},
		Now: nowFn,
	})
	if err != nil {
		t.Fatalf("mediaplane.NewService: %v", err)
	}

	adapter := plex.NewAdapter(plex.Config{
		Identity:   idSvc,
		Catalog:    catSvc,
		Playstate:  psSvc,
		MediaPlane: mpSvc,
		Now:        nowFn,
	})
	h := adapter.Handler()

	doReq := func(method, path, tok string, acceptJSON bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set("X-Plex-Token", tok)
		if acceptJSON {
			req.Header.Set("Accept", "application/json")
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// 1. /library/parts/{assetId}/file.mkv, /file.mp4, and /{partId}/file.mkv all succeed!
	for _, p := range []string{
		"/library/parts/9500/file",
		"/library/parts/9500/file.mkv",
		"/library/parts/9500/file.mp4",
		"/library/parts/9500/1/file.mkv",
	} {
		rec := doReq(http.MethodGet, p, tok1, false)
		if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), mkvBytes) {
			t.Fatalf("GET %s status=%d body=%q", p, rec.Code, rec.Body.String())
		}
	}
	if badRec := doReq(http.MethodGet, "/library/parts/9500/notfile.mkv", tok1, false); badRec.Code != http.StatusNotFound {
		t.Fatalf("unexpected filename status=%d, want 404", badRec.Code)
	}

	// 2. KindAlbum drill-down via /library/metadata/{albumId}/children returns tracks in XML and JSON.
	albumJSON := doReq(http.MethodGet, "/library/metadata/200/children", tok1, true)
	if albumJSON.Code != http.StatusOK {
		t.Fatalf("album children JSON status=%d body=%s", albumJSON.Code, albumJSON.Body.String())
	}
	var env struct {
		MediaContainer plex.MediaContainer `json:"MediaContainer"`
	}
	if err := json.Unmarshal(albumJSON.Body.Bytes(), &env); err != nil {
		t.Fatalf("unmarshal album children: %v", err)
	}
	mc := env.MediaContainer
	if mc.ViewGroup != "track" || mc.Size != 2 || len(mc.Metadata) != 2 ||
		mc.Metadata[0].Title != "One More Time" || mc.Metadata[1].Title != "Aerodynamic" {
		t.Fatalf("unexpected album children container: %+v", mc)
	}

	albumXML := doReq(http.MethodGet, "/library/metadata/200/children", tok1, false)
	if albumXML.Code != http.StatusOK || !strings.Contains(albumXML.Body.String(), "<Track ") {
		t.Fatalf("album children XML status=%d body=%s", albumXML.Code, albumXML.Body.String())
	}
	var xmlCheck struct {
		XMLName xml.Name `xml:"MediaContainer"`
		Tracks  []struct {
			Title string `xml:"title,attr"`
		} `xml:"Track"`
	}
	if err := xml.Unmarshal(albumXML.Body.Bytes(), &xmlCheck); err != nil || len(xmlCheck.Tracks) != 2 {
		t.Fatalf("unmarshal album children XML err=%v tracks=%+v", err, xmlCheck.Tracks)
	}

	// 3. Section-scoped /library/sections/{id}/recentlyAdded and /onDeck.
	raRec := doReq(http.MethodGet, "/library/sections/1/recentlyAdded", tok1, true)
	if raRec.Code != http.StatusOK {
		t.Fatalf("section recentlyAdded status=%d body=%s", raRec.Code, raRec.Body.String())
	}
	var raEnv struct {
		MediaContainer plex.MediaContainer `json:"MediaContainer"`
	}
	_ = json.Unmarshal(raRec.Body.Bytes(), &raEnv)
	if raEnv.MediaContainer.LibrarySectionID != 1 || raEnv.MediaContainer.Size != 2 || raEnv.MediaContainer.Metadata[0].Title != "Newest Film" {
		t.Fatalf("unexpected section recentlyAdded: %+v", raEnv.MediaContainer)
	}

	odRec := doReq(http.MethodGet, "/library/sections/1/onDeck", tok1, true)
	if odRec.Code != http.StatusOK {
		t.Fatalf("section onDeck status=%d body=%s", odRec.Code, odRec.Body.String())
	}
	var odEnv struct {
		MediaContainer plex.MediaContainer `json:"MediaContainer"`
	}
	_ = json.Unmarshal(odRec.Body.Bytes(), &odEnv)
	if odEnv.MediaContainer.LibrarySectionID != 1 || odEnv.MediaContainer.Size != 1 || odEnv.MediaContainer.Metadata[0].RatingKey != "101" {
		t.Fatalf("unexpected section onDeck: %+v", odEnv.MediaContainer)
	}

	// Unauthorized section 3 must return 403.
	if rec := doReq(http.MethodGet, "/library/sections/3/recentlyAdded", tok1, true); rec.Code != http.StatusForbidden {
		t.Fatalf("unauthorized section recentlyAdded status=%d, want 403", rec.Code)
	}
	if rec := doReq(http.MethodGet, "/library/sections/3/onDeck", tok1, true); rec.Code != http.StatusForbidden {
		t.Fatalf("unauthorized section onDeck status=%d, want 403", rec.Code)
	}

	// 4. Universal Transcode and direct part file enforce MaxActiveSessions=1.
	psSvc.ReportHeartbeat(ctx, playstate.ActiveStream{
		SessionID: sess1.SessionID,
		UserID:    u.ID,
		ItemID:    102,
		AssetID:   9500,
		Tier:      "plex",
	}, now)

	// Same active session can still access /library/parts/9500/file.mkv.
	if samePart := doReq(http.MethodGet, "/library/parts/9500/file.mkv", tok1, false); samePart.Code != http.StatusOK {
		t.Fatalf("same-session part status=%d, want 200", samePart.Code)
	}

	// Second concurrent session gets 429 + Retry-After on Universal Transcode start AND part file.
	utLimit := doReq(http.MethodGet, "/video/:/transcode/universal/start.m3u8?path=/library/metadata/102", tok2, false)
	if utLimit.Code != http.StatusTooManyRequests || utLimit.Header().Get("Retry-After") == "" {
		t.Fatalf("second-session universal transcode status=%d retry=%q, want 429", utLimit.Code, utLimit.Header().Get("Retry-After"))
	}
	partLimit := doReq(http.MethodGet, "/library/parts/9500/file.mkv", tok2, false)
	if partLimit.Code != http.StatusTooManyRequests || partLimit.Header().Get("Retry-After") == "" {
		t.Fatalf("second-session part file status=%d retry=%q, want 429", partLimit.Code, partLimit.Header().Get("Retry-After"))
	}
}
