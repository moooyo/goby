package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	adminapi "github.com/moooyo/goby/internal/api/admin"
	apiv1 "github.com/moooyo/goby/internal/api/v1"
	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/catalog/catalogtest"
	"github.com/moooyo/goby/internal/core/compute"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/ingest"
	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/core/metadata"
	"github.com/moooyo/goby/internal/core/playback"
	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/cmaf/cmaftest"
	"github.com/moooyo/goby/internal/kernel/idcodec"
	"github.com/moooyo/goby/internal/kernel/mediaframe"
	"github.com/moooyo/goby/internal/kernel/metacodec"
	"github.com/moooyo/goby/internal/mediaplane"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/bus"
	"github.com/moooyo/goby/internal/platform/storage"
	"golang.org/x/crypto/bcrypt"
)

const testTicketSecret = "goby-clean-room-m5-cluster-ticket-secret-32b!"

// =============================================================================
// Test 1: Zero-Compat Native Loop
// =============================================================================

func TestZeroCompatNativeLoop(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// Create local read-only media root and blob CAS strictly under t.TempDir() (zero NAS).
	mediaRoot := t.TempDir()
	blobDir := t.TempDir()
	mp4Bytes := buildSyntheticAVMP4()
	movieRelPath := "Movies/Inception (2010)/Inception (2010).mp4"
	movieAbsPath := filepath.Join(mediaRoot, filepath.FromSlash(movieRelPath))
	if err := os.MkdirAll(filepath.Dir(movieAbsPath), 0o750); err != nil {
		t.Fatalf("mkdir movie dir: %v", err)
	}
	if err := os.WriteFile(movieAbsPath, mp4Bytes, 0o640); err != nil {
		t.Fatalf("write synthetic mp4: %v", err)
	}

	posixBackend, err := storage.NewPOSIXBackend(mediaRoot)
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}
	defer func() { _ = posixBackend.Close() }()

	localBlobs, err := blob.NewLocalCAS(blobDir)
	if err != nil {
		t.Fatalf("NewLocalCAS: %v", err)
	}

	idRepo := identity.NewMemoryRepository()
	psStore := playstate.NewMemoryStore()
	metaRepo := metadata.NewMemoryRepository()
	catStore := newMemCatalogStore(psStore, metaRepo)
	catStore.AddLibrary(catalog.LibraryView{
		ID:              1,
		Name:            "Movies",
		Kind:            catalog.LibraryKindMovie,
		DefaultOrdering: catalog.OrderingAired,
	}, posixBackend)

	eventBus := bus.NewMemoryBus("node-native")
	defer func() { _ = eventBus.Close() }()

	node, err := NewNode(Config{
		NodeID:        "node-native",
		ListenAddr:    "", // served via httptest.NewServer
		EnableEmby:    false,
		TicketSecret:  testTicketSecret,
		SegCacheMaxMB: 32,
	}, Dependencies{
		Bus:                   eventBus,
		Blobs:                 localBlobs,
		IdentityRepo:          idRepo,
		IdentityOpts:          []identity.Option{identity.WithBcryptCost(bcrypt.MinCost)},
		CatalogRepo:           catStore,
		PlaystateStore:        psStore,
		MetadataRepo:          metaRepo,
		IngestRepo:            catStore,
		JobQueue:              jobs.NewMemoryQueue(),
		AssetResolver:         catStore,
		MediaIndexBuilder:     testGoMediaIndexBuilder{},
		LibraryTargetResolver: catStore.LibraryTarget,
		JobsConfig: jobs.RunnerConfig{
			NodeID:           "node-native",
			Concurrency:      2,
			LeaseDuration:    5 * time.Second,
			FallbackInterval: 50 * time.Millisecond,
		},
		PlaystateConfig: playstate.Config{
			NodeID:        "node-native",
			FlushInterval: 100 * time.Millisecond,
		},
	})
	if err != nil {
		t.Fatalf("NewNode: %v", err)
	}

	// Bootstrap initial admin user directly via identity service.
	if _, err := node.Identity().CreateUser(ctx, identity.CreateUserInput{
		Username: "admin",
		Password: "admin-password",
		Role:     identity.RoleAdmin,
	}); err != nil {
		t.Fatalf("CreateUser admin: %v", err)
	}

	if err := node.Start(ctx); err != nil {
		t.Fatalf("node.Start: %v", err)
	}
	defer func() { _ = node.Close(context.Background()) }()

	srv := httptest.NewServer(node.Handler())
	defer srv.Close()
	client := newNoRedirectClient()

	// Health check works unauthenticated.
	resp := mustDoReq(t, client, http.MethodGet, srv.URL+"/healthz", "", nil)
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()

	// Emby routes must NOT be mounted when EnableEmby=false.
	resp = mustDoReq(t, client, http.MethodGet, srv.URL+"/emby/System/Info/Public", "", nil)
	assertStatus(t, resp, http.StatusNotFound)
	resp.Body.Close()

	// 1. Admin login.
	var adminLogin apiv1.LoginResponse
	doJSON(t, client, http.MethodPost, srv.URL+"/api/v1/auth/login", "", map[string]any{
		"username":    "admin",
		"password":    "admin-password",
		"client_name": "AdminWeb",
		"device_id":   "admin-dev-1",
	}, http.StatusOK, &adminLogin)
	if adminLogin.AccessToken == "" {
		t.Fatal("expected non-empty admin access token")
	}

	// 2. Admin creates regular user with explicit library 1 grant.
	var createdUser identity.User
	doJSON(t, client, http.MethodPost, srv.URL+"/admin/v1/users", adminLogin.AccessToken, map[string]any{
		"username":          "alice",
		"password":          "alice-password",
		"role":              "user",
		"allowed_libraries": []int64{1},
	}, http.StatusCreated, &createdUser)
	if createdUser.ID <= 0 || createdUser.Username != "alice" {
		t.Fatalf("unexpected created user: %+v", createdUser)
	}

	// 3. Admin triggers library scan job -> jobs.Runner claims KindLibraryScan -> ingest.Scanner
	//    probes the synthetic MP4 via POSIXBackend -> publishes TopicCatalogWakeup -> CQRS shard refreshes!
	var scanResp adminapi.ScanLibraryResponse
	doJSON(t, client, http.MethodPost, srv.URL+"/admin/v1/libraries/1/scan", adminLogin.AccessToken, map[string]any{
		"force": false,
	}, http.StatusAccepted, &scanResp)
	if !scanResp.Enqueued || scanResp.Kind != jobs.KindLibraryScan {
		t.Fatalf("unexpected scan response: %+v", scanResp)
	}

	// 4. Alice logs in and polls /api/v1/home until the async scan completes and refreshes CQRS.
	var aliceLogin apiv1.LoginResponse
	doJSON(t, client, http.MethodPost, srv.URL+"/api/v1/auth/login", "", map[string]any{
		"username":    "alice",
		"password":    "alice-password",
		"client_name": "GobyWeb",
		"device_id":   "alice-dev-1",
	}, http.StatusOK, &aliceLogin)

	var home catalog.HomeResult
	waitUntil(t, 5*time.Second, func() bool {
		var candidate catalog.HomeResult
		resp := mustDoReq(t, client, http.MethodGet, srv.URL+"/api/v1/home", aliceLogin.AccessToken, nil)
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return false
		}
		if err := json.NewDecoder(resp.Body).Decode(&candidate); err != nil {
			return false
		}
		if len(candidate.Latest) > 0 {
			home = candidate
			return true
		}
		return false
	})

	if len(home.Views) != 1 || home.Views[0].Name != "Movies" {
		t.Fatalf("expected Movies view in home, got %+v", home.Views)
	}
	movie := home.Latest[0]
	if movie.Kind != catalog.KindMovie || !strings.Contains(movie.Title, "Inception") {
		t.Fatalf("unexpected scanned movie: %+v", movie)
	}

	// 5a. 1-RTT playback session: Tier 1 Pure-Go CMAF Remux.
	var cmafSess apiv1.PlaybackSessionResponse
	doJSON(t, client, http.MethodPost, srv.URL+"/api/v1/playback/sessions", aliceLogin.AccessToken, map[string]any{
		"item_id": movie.ID,
		"client": map[string]any{
			"containers":      []string{"mp4"},
			"video_codecs":    []string{"h264"},
			"audio_codecs":    []string{"aac"},
			"prefer_cmaf_hls": true,
		},
	}, http.StatusOK, &cmafSess)
	if cmafSess.Tier != playback.TierCMAFRemux {
		t.Fatalf("expected tier %q, got %q", playback.TierCMAFRemux, cmafSess.Tier)
	}
	if !strings.Contains(cmafSess.StreamURL, "/media/v1/assets/") || !strings.Contains(cmafSess.StreamURL, "ticket=") {
		t.Fatalf("unexpected CMAF stream URL: %q", cmafSess.StreamURL)
	}

	// Fetch master.m3u8, video/main.m3u8, video/init.mp4, video/seg/0.m4s, audio init & seg.
	masterBody := fetchBytes(t, client, srv.URL+cmafSess.StreamURL, http.StatusOK)
	if !strings.Contains(string(masterBody), "video/main.m3u8?ticket=") {
		t.Fatalf("unexpected master playlist:\n%s", string(masterBody))
	}
	assetBase := fmt.Sprintf("%s/media/v1/assets/%d/remux", srv.URL, cmafSess.AssetID)
	tq := "?ticket=" + cmafSess.Ticket

	vPlaylist := fetchBytes(t, client, assetBase+"/video/main.m3u8"+tq, http.StatusOK)
	if !strings.Contains(string(vPlaylist), "#EXT-X-MAP:URI=\"init.mp4?ticket=") {
		t.Fatalf("unexpected video playlist:\n%s", string(vPlaylist))
	}
	vInit := fetchBytes(t, client, assetBase+"/video/init.mp4"+tq, http.StatusOK)
	if !hasTopLevelMP4Box(vInit, "ftyp") || !hasTopLevelMP4Box(vInit, "moov") {
		t.Fatalf("video init.mp4 missing ftyp/moov boxes (len=%d)", len(vInit))
	}
	vSeg0 := fetchBytes(t, client, assetBase+"/video/seg/0.m4s"+tq, http.StatusOK)
	if !hasTopLevelMP4Box(vSeg0, "moof") || !hasTopLevelMP4Box(vSeg0, "mdat") {
		t.Fatalf("video seg/0.m4s missing moof/mdat boxes (len=%d)", len(vSeg0))
	}

	// 5b. 1-RTT playback session: Tier 0 Direct Play (full + Range 206).
	var directSess apiv1.PlaybackSessionResponse
	doJSON(t, client, http.MethodPost, srv.URL+"/api/v1/playback/sessions", aliceLogin.AccessToken, map[string]any{
		"item_id": movie.ID,
		"client": map[string]any{
			"containers":   []string{"mp4"},
			"video_codecs": []string{"h264"},
			"audio_codecs": []string{"aac"},
		},
	}, http.StatusOK, &directSess)
	if directSess.Tier != playback.TierDirectPlay {
		t.Fatalf("expected tier %q, got %q", playback.TierDirectPlay, directSess.Tier)
	}
	directBody := fetchBytes(t, client, srv.URL+directSess.StreamURL, http.StatusOK)
	if !bytes.Equal(directBody, mp4Bytes) {
		t.Fatalf("direct play bytes mismatch: got %d want %d", len(directBody), len(mp4Bytes))
	}
	rangeReq, _ := http.NewRequest(http.MethodGet, srv.URL+directSess.StreamURL, nil)
	rangeReq.Header.Set("Range", "bytes=0-15")
	rangeResp, err := client.Do(rangeReq)
	if err != nil {
		t.Fatalf("range request: %v", err)
	}
	rangeBody, _ := io.ReadAll(rangeResp.Body)
	rangeResp.Body.Close()
	if rangeResp.StatusCode != http.StatusPartialContent || !bytes.Equal(rangeBody, mp4Bytes[:16]) {
		t.Fatalf("expected 206 with first 16 bytes, got status=%d len=%d", rangeResp.StatusCode, len(rangeBody))
	}

	// 6. Write-Through Read-Your-Writes: /api/v1/playback/progress -> immediate /api/v1/home Resume.
	resp = mustDoReq(t, client, http.MethodPost, srv.URL+"/api/v1/playback/progress", aliceLogin.AccessToken, map[string]any{
		"playback_id": directSess.PlaybackID, "intent_revision": directSess.IntentRevision, "plan_revision": directSess.PlanRevision, "event_seq": 1, "presented": true,
		"item_id":     movie.ID,
		"asset_id":    directSess.AssetID,
		"tier":        "direct_play",
		"position_ms": 3500,
	})
	assertStatus(t, resp, http.StatusNoContent)
	resp.Body.Close()

	var homeAfterProgress catalog.HomeResult
	doJSON(t, client, http.MethodGet, srv.URL+"/api/v1/home", aliceLogin.AccessToken, nil, http.StatusOK, &homeAfterProgress)
	if len(homeAfterProgress.Resume) != 1 || homeAfterProgress.Resume[0].ID != movie.ID || homeAfterProgress.Resume[0].UserState.PositionMS != 3500 {
		t.Fatalf("expected immediate Resume RYW at 3500ms, got %+v", homeAfterProgress.Resume)
	}

	// /api/v1/playback/stop at >=90% marks watched immediately and clears Resume.
	var stopState apiv1.PlaystateResponse
	doJSON(t, client, http.MethodPost, srv.URL+"/api/v1/playback/stop", aliceLogin.AccessToken, map[string]any{
		"playback_id": directSess.PlaybackID, "intent_revision": directSess.IntentRevision, "plan_revision": directSess.PlanRevision, "event_seq": 2, "presented": true, "terminal_op_id": "test-stop", "reason": "normal",
		"item_id":     movie.ID,
		"position_ms": 7600,
		"duration_ms": 8000,
	}, http.StatusOK, &stopState)
	if !stopState.Watched || stopState.PlayCount != 1 {
		t.Fatalf("expected watched=true play_count=1 after stop, got %+v", stopState)
	}

	var homeAfterStop catalog.HomeResult
	doJSON(t, client, http.MethodGet, srv.URL+"/api/v1/home", aliceLogin.AccessToken, nil, http.StatusOK, &homeAfterStop)
	if len(homeAfterStop.Resume) != 0 {
		t.Fatalf("expected empty Resume after completion stop, got %+v", homeAfterStop.Resume)
	}
	var itemAfterStop catalog.ItemDetail
	doJSON(t, client, http.MethodGet, fmt.Sprintf("%s/api/v1/items/%d", srv.URL, movie.ID), aliceLogin.AccessToken, nil, http.StatusOK, &itemAfterStop)
	if !itemAfterStop.UserState.Watched || itemAfterStop.UserState.PlayCount != 1 {
		t.Fatalf("expected watched detail RYW, got %+v", itemAfterStop.UserState)
	}

	// 7. Admin manual metadata edit + field lock + codec export (goby, emby_nfo, plex).
	metaURL := fmt.Sprintf("%s/admin/v1/items/%d/metadata", srv.URL, movie.ID)
	var updatedMeta adminapi.MetadataDocument
	doJSON(t, client, http.MethodPut, metaURL, adminLogin.AccessToken, adminapi.UpdateMetadataRequest{
		Metadata: metacodec.CanonicalMetadata{
			Format:      metacodec.FormatTag,
			Version:     metacodec.FormatVersion,
			Kind:        "movie",
			Title:       "Inception: Director's Cut",
			Overview:    "A thief enters shared dreams to plant an idea.",
			ReleaseYear: 2010,
			Genres:      []string{"Sci-Fi", "Thriller"},
		},
		LockFields: []string{"title", "overview"},
	}, http.StatusOK, &updatedMeta)
	if updatedMeta.Metadata.Title != "Inception: Director's Cut" {
		t.Fatalf("unexpected updated metadata title: %q", updatedMeta.Metadata.Title)
	}

	// Subsequent import must NOT overwrite locked title/overview, while updating unlocked tagline.
	incomingJSON := `{"format":"goby.meta.v1","version":1,"kind":"movie","title":"Overwritten Title","overview":"Overwritten Overview","tagline":"Your mind is the scene of the crime."}`
	importReq, _ := http.NewRequest(http.MethodPost, metaURL+"/import?format=goby", strings.NewReader(incomingJSON))
	importReq.Header.Set("Authorization", "Bearer "+adminLogin.AccessToken)
	importResp, err := client.Do(importReq)
	if err != nil {
		t.Fatalf("import metadata: %v", err)
	}
	defer importResp.Body.Close()
	if importResp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(importResp.Body)
		t.Fatalf("import metadata status=%d body=%s", importResp.StatusCode, string(body))
	}
	var afterImport adminapi.MetadataDocument
	if err := json.NewDecoder(importResp.Body).Decode(&afterImport); err != nil {
		t.Fatalf("decode import response: %v", err)
	}
	if afterImport.Metadata.Title != "Inception: Director's Cut" || afterImport.Metadata.Overview != "A thief enters shared dreams to plant an idea." {
		t.Fatalf("locked fields were overwritten on import: %+v", afterImport.Metadata)
	}
	if afterImport.Metadata.Tagline != "Your mind is the scene of the crime." {
		t.Fatalf("unlocked tagline was not updated on import: %+v", afterImport.Metadata)
	}

	// Export in all three formats: goby, emby_nfo, plex.
	for _, tc := range []struct {
		format       string
		wantContains string
		validate     func(t *testing.T, raw []byte)
	}{
		{
			format:       "goby",
			wantContains: "Inception: Director's Cut",
			validate: func(t *testing.T, raw []byte) {
				var doc metacodec.CanonicalMetadata
				if err := json.Unmarshal(raw, &doc); err != nil {
					t.Fatalf("goby export invalid JSON: %v\n%s", err, string(raw))
				}
				if doc.Format != metacodec.FormatTag || doc.Title != "Inception: Director's Cut" {
					t.Fatalf("unexpected goby export doc: %+v", doc)
				}
			},
		},
		{
			format:       "emby_nfo",
			wantContains: "Inception: Director",
			validate: func(t *testing.T, raw []byte) {
				var probeXML struct {
					XMLName xml.Name
					Title   string `xml:"title"`
					Plot    string `xml:"plot"`
				}
				if err := xml.Unmarshal(raw, &probeXML); err != nil {
					t.Fatalf("emby_nfo export invalid XML: %v\n%s", err, string(raw))
				}
				if probeXML.Title != "Inception: Director's Cut" {
					t.Fatalf("unexpected emby_nfo title: %q", probeXML.Title)
				}
			},
		},
		{
			format:       "plex",
			wantContains: "MediaContainer",
			validate: func(t *testing.T, raw []byte) {
				var env struct {
					MediaContainer struct {
						Size     int `json:"size"`
						Metadata []struct {
							Title   string `json:"title"`
							Summary string `json:"summary"`
						} `json:"Metadata"`
					} `json:"MediaContainer"`
				}
				if err := json.Unmarshal(raw, &env); err != nil {
					t.Fatalf("plex export invalid JSON: %v\n%s", err, string(raw))
				}
				if len(env.MediaContainer.Metadata) != 1 || env.MediaContainer.Metadata[0].Title != "Inception: Director's Cut" {
					t.Fatalf("unexpected plex export payload: %s", string(raw))
				}
			},
		},
	} {
		expResp := mustDoReq(t, client, http.MethodGet, metaURL+"/export?format="+tc.format, adminLogin.AccessToken, nil)
		body, _ := io.ReadAll(expResp.Body)
		expResp.Body.Close()
		if expResp.StatusCode != http.StatusOK {
			t.Fatalf("export format=%s status=%d body=%s", tc.format, expResp.StatusCode, string(body))
		}
		if !strings.Contains(string(body), tc.wantContains) {
			t.Fatalf("export format=%s missing %q:\n%s", tc.format, tc.wantContains, string(body))
		}
		tc.validate(t, body)
	}
}

// =============================================================================
// Test 2: Two-Node Homogeneous HA + Non-Sticky L7 Streaming + Instant Revocation
// =============================================================================

func TestEmbyFirstClassAndPlexCoexistence(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// Deterministic mutable clock so Resume vs NextUp LastPlayedUnix ordering is exact.
	var clockMu sync.Mutex
	curTime := time.Date(2026, 12, 9, 18, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curTime
	}
	advanceClock := func(d time.Duration) {
		clockMu.Lock()
		curTime = curTime.Add(d)
		clockMu.Unlock()
	}

	mp4Bytes := buildSyntheticAVMP4()
	memMedia, err := storage.NewMemoryBackendFromMap(map[string][]byte{
		"Movies/Blade Runner (1982)/Blade Runner (1982).mp4": mp4Bytes,
		"TV/Andor/Season 01/Andor - S01E01.mp4":              mp4Bytes,
		"TV/Andor/Season 01/Andor - S01E02.mp4":              mp4Bytes,
	})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	defer func() { _ = memMedia.Close() }()

	idRepo := identity.NewMemoryRepository()
	psStore := playstate.NewMemoryStore()
	metaRepo := metadata.NewMemoryRepository()
	catStore := newMemCatalogStore(psStore, metaRepo)
	catStore.AddLibrary(catalog.LibraryView{
		ID:              1,
		Name:            "Mixed Library",
		Kind:            catalog.LibraryKindMixed,
		DefaultOrdering: catalog.OrderingAired,
	}, memMedia)

	movieID, _ := catStore.SeedMovie(1, "Blade Runner", 1982, "Movies/Blade Runner (1982)/Blade Runner (1982).mp4", mp4Bytes)
	_, _, ep1ID, ep1AssetID, ep2ID, _ := catStore.SeedSeriesTwoEpisodes(
		1,
		"Andor",
		"TV/Andor/Season 01/Andor - S01E01.mp4",
		"TV/Andor/Season 01/Andor - S01E02.mp4",
		mp4Bytes,
	)
	_ = ep1AssetID

	node, err := NewNode(Config{
		NodeID:        "node-coexist",
		ListenAddr:    "",
		EnableEmby:    true,
		TicketSecret:  testTicketSecret,
		SegCacheMaxMB: 32,
	}, Dependencies{
		Now:            nowFn,
		IdentityRepo:   idRepo,
		IdentityOpts:   []identity.Option{identity.WithBcryptCost(bcrypt.MinCost)},
		CatalogRepo:    catStore,
		PlaystateStore: psStore,
		MetadataRepo:   metaRepo,
		IngestRepo:     catStore,
		JobQueue:       jobs.NewMemoryQueue(),
		AssetResolver:  catStore,
	})
	if err != nil {
		t.Fatalf("NewNode: %v", err)
	}

	if _, err := node.Identity().CreateUser(ctx, identity.CreateUserInput{
		Username:         "carol",
		Password:         "carol-password",
		Role:             identity.RoleUser,
		AllowedLibraries: []int64{1},
	}); err != nil {
		t.Fatalf("create carol: %v", err)
	}

	if err := node.Start(ctx); err != nil {
		t.Fatalf("node.Start: %v", err)
	}
	defer func() { _ = node.Close(context.Background()) }()

	embySrv := httptest.NewServer(node.Handler())
	defer embySrv.Close()

	// Strict client that FAILS on any HTTP 3xx redirect (proving zero-302 in-process delivery).
	client := newNoRedirectClient()

	// 1. Emby client logs in via /emby/Users/AuthenticateByName.
	var embyAuth struct {
		AccessToken string `json:"AccessToken"`
		User        struct {
			ID   string `json:"Id"`
			Name string `json:"Name"`
		} `json:"User"`
	}
	authReq, _ := http.NewRequest(http.MethodPost, embySrv.URL+"/emby/Users/AuthenticateByName",
		strings.NewReader(`{"Username":"carol","Pw":"carol-password"}`))
	authReq.Header.Set("Content-Type", "application/json")
	authReq.Header.Set("X-Emby-Authorization", `MediaBrowser Client="EmbyWeb", Device="Browser", DeviceId="emby-dev-1", Version="4.8"`)
	authResp, err := client.Do(authReq)
	if err != nil {
		t.Fatalf("emby auth: %v", err)
	}
	assertStatus(t, authResp, http.StatusOK)
	if err := json.NewDecoder(authResp.Body).Decode(&embyAuth); err != nil {
		t.Fatalf("decode emby auth: %v", err)
	}
	authResp.Body.Close()
	if embyAuth.AccessToken == "" || embyAuth.User.ID == "" {
		t.Fatalf("invalid emby auth response: %+v", embyAuth)
	}

	ep1Hex := idcodec.EncodeHex32(ep1ID)
	ep2Hex := idcodec.EncodeHex32(ep2ID)
	movieHex := idcodec.EncodeHex32(movieID)

	// 2. Emby PlaybackInfo on Episode 1.
	pbReq, _ := http.NewRequest(http.MethodPost, embySrv.URL+"/emby/Items/"+ep1Hex+"/PlaybackInfo",
		strings.NewReader(`{"EnableDirectPlay":true}`))
	pbReq.Header.Set("Content-Type", "application/json")
	pbReq.Header.Set("X-Emby-Token", embyAuth.AccessToken)
	pbResp, err := client.Do(pbReq)
	if err != nil {
		t.Fatalf("emby PlaybackInfo: %v", err)
	}
	assertStatus(t, pbResp, http.StatusOK)
	var pbInfo struct {
		MediaSources []struct {
			ID                 string `json:"Id"`
			SupportsDirectPlay bool   `json:"SupportsDirectPlay"`
			DirectStreamURL    string `json:"DirectStreamUrl"`
		} `json:"MediaSources"`
	}
	if err := json.NewDecoder(pbResp.Body).Decode(&pbInfo); err != nil {
		t.Fatalf("decode PlaybackInfo: %v", err)
	}
	pbResp.Body.Close()
	if len(pbInfo.MediaSources) != 1 || !pbInfo.MediaSources[0].SupportsDirectPlay {
		t.Fatalf("unexpected Emby PlaybackInfo MediaSources: %+v", pbInfo.MediaSources)
	}

	// 3. Emby streams Episode 1 in-process with ZERO 302 redirect.
	streamReq, _ := http.NewRequest(http.MethodGet, embySrv.URL+"/emby/Videos/"+ep1Hex+"/stream?api_key="+embyAuth.AccessToken, nil)
	streamResp, err := client.Do(streamReq)
	if err != nil {
		t.Fatalf("emby stream (possible 302 redirect?): %v", err)
	}
	streamBytes, _ := io.ReadAll(streamResp.Body)
	streamResp.Body.Close()
	if streamResp.StatusCode != http.StatusOK || !bytes.Equal(streamBytes, mp4Bytes) {
		t.Fatalf("expected 200 and exact MP4 bytes from Emby in-process stream, got status=%d len=%d", streamResp.StatusCode, len(streamBytes))
	}

	// 4. At t0: Emby reports Progress on Blade Runner (4000ms = 40,000,000 ticks).
	embyPost(t, client, embySrv.URL+"/emby/Sessions/Playing/Progress", embyAuth.AccessToken, map[string]any{
		"ItemId":        movieHex,
		"PositionTicks": int64(4000) * 10_000,
		"PlayMethod":    "DirectPlay",
	}, http.StatusNoContent)

	// 5. At t0+10s: Emby reports Stopped on Andor S01E01 at 7600ms (>=90% of 8000ms -> marks watched, promotes S01E02 to NextUp).
	advanceClock(10 * time.Second)
	embyPost(t, client, embySrv.URL+"/emby/Sessions/Playing/Stopped", embyAuth.AccessToken, map[string]any{
		"ItemId":        ep1Hex,
		"PositionTicks": int64(7600) * 10_000,
	}, http.StatusNoContent)

	// 6. Emby Resume & NextUp reflect Read-Your-Writes immediately.
	type embyItemList struct {
		Items []struct {
			ID   string `json:"Id"`
			Name string `json:"Name"`
		} `json:"Items"`
	}
	var embyResume, embyNextUp embyItemList
	embyGetJSON(t, client, embySrv.URL+"/emby/Users/"+embyAuth.User.ID+"/Items/Resume", embyAuth.AccessToken, &embyResume)
	if len(embyResume.Items) != 1 || embyResume.Items[0].ID != movieHex {
		t.Fatalf("expected Emby Resume=[Blade Runner (%s)], got %+v", movieHex, embyResume.Items)
	}

	embyGetJSON(t, client, embySrv.URL+"/emby/Shows/NextUp?UserId="+embyAuth.User.ID, embyAuth.AccessToken, &embyNextUp)
	if len(embyNextUp.Items) != 1 || embyNextUp.Items[0].ID != ep2Hex {
		t.Fatalf("expected Emby NextUp=[Andor S01E02 (%s)], got %+v", ep2Hex, embyNextUp.Items)
	}
}

// =============================================================================
// Test 4: Homogeneous Distributed Job Claiming (Exactly-Once, Zero Leader Lock)
// =============================================================================

type countingIngestRepo struct {
	onLoad func(libraryID int64)
}

func (r *countingIngestRepo) LoadExistingAssetsPage(_ context.Context, libraryID int64, prefix, after string, limit int) (ingest.ExistingAssetPage, error) {
	if r.onLoad != nil {
		r.onLoad(libraryID)
	}
	return ingest.ExistingAssetPage{Done: true}, nil
}

func (r *countingIngestRepo) UpsertBatch(_ context.Context, _ int64, _ ingest.IngestBatch) ([]ingest.UpsertedRecord, error) {
	return nil, nil
}

func (r *countingIngestRepo) MarkMissing(_ context.Context, _ int64, _ []string) (int, error) {
	return 0, nil
}

type blockingRunner struct {
	block chan struct{}
}

func (r *blockingRunner) RunStreamFrames(ctx context.Context, _ compute.SegmentRequest, _ func(int, mediaframe.Header, []byte, bool) error) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-r.block:
		return nil
	}
}

// memCatalogStore is a thread-safe in-memory repository implementing
// ingest.Repository, catalog.Repository, and mediaplane.AssetResolver for HA tests.
type memCatalogStore struct {
	mu             sync.RWMutex
	nextItemID     int64
	nextVersionID  int64
	nextAssetID    int64
	libraries      map[int64]catalog.LibraryView
	backends       map[int64]storage.Backend
	items          map[int64]catalog.ItemDetail
	itemByKey      map[string]int64
	assets         map[int64]catalog.MediaAsset
	assetByLibPath map[string]int64
	playstateStore *playstate.MemoryStore
	metaRepo       *metadata.MemoryRepository
}

func newMemCatalogStore(ps *playstate.MemoryStore, meta *metadata.MemoryRepository) *memCatalogStore {
	return &memCatalogStore{
		libraries:      make(map[int64]catalog.LibraryView),
		backends:       make(map[int64]storage.Backend),
		items:          make(map[int64]catalog.ItemDetail),
		itemByKey:      make(map[string]int64),
		assets:         make(map[int64]catalog.MediaAsset),
		assetByLibPath: make(map[string]int64),
		playstateStore: ps,
		metaRepo:       meta,
	}
}

func (s *memCatalogStore) AddLibrary(lib catalog.LibraryView, backend storage.Backend) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.libraries[lib.ID] = lib
	s.backends[lib.ID] = backend
}

func (s *memCatalogStore) LibraryTarget(_ context.Context, libraryID int64) (ingest.LibraryTarget, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	lib, ok := s.libraries[libraryID]
	if !ok {
		return ingest.LibraryTarget{}, catalog.ErrNotFound
	}
	return ingest.LibraryTarget{
		LibraryID: lib.ID,
		Kind:      string(lib.Kind),
		Backend:   s.backends[lib.ID],
	}, nil
}

func (s *memCatalogStore) SeedMovie(libraryID int64, title string, year int16, relPath string, raw []byte) (itemID, assetID int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextItemID++
	itemID = s.nextItemID
	s.nextVersionID++
	verID := s.nextVersionID
	s.nextAssetID++
	assetID = s.nextAssetID

	asset := makeTestMP4Asset(assetID, verID, libraryID, relPath, int64(len(raw)))
	detail := catalog.ItemDetail{
		ItemSummary: catalog.ItemSummary{
			ID:          itemID,
			LibraryID:   libraryID,
			Kind:        catalog.KindMovie,
			Title:       title,
			SortTitle:   title,
			ReleaseYear: year,
			AddedAtUnix: time.Now().UTC().UnixMilli(),
			DurationMS:  8000,
		},
		Versions: []catalog.MediaVersion{
			{ID: verID, ItemID: itemID, Label: "default", IsDefault: true, Assets: []catalog.MediaAsset{asset}},
		},
	}
	s.items[itemID] = detail
	s.assets[assetID] = asset
	s.assetByLibPath[fmt.Sprintf("%d:%s", libraryID, relPath)] = assetID
	if s.metaRepo != nil {
		s.metaRepo.SetItemLibrary(itemID, libraryID)
		_, _ = s.metaRepo.Save(context.Background(), itemID, metacodec.CanonicalMetadata{
			Kind:        "movie",
			Title:       title,
			ReleaseYear: int(year),
		}, nil)
	}
	return itemID, assetID
}

func (s *memCatalogStore) SeedSeriesTwoEpisodes(
	libraryID int64,
	seriesTitle string,
	ep1Path, ep2Path string,
	raw []byte,
) (seriesID, seasonID, ep1ID, ep1AssetID, ep2ID, ep2AssetID int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	nowMS := time.Now().UTC().UnixMilli()

	s.nextItemID++
	seriesID = s.nextItemID
	s.items[seriesID] = catalog.ItemDetail{
		ItemSummary: catalog.ItemSummary{
			ID:          seriesID,
			LibraryID:   libraryID,
			Kind:        catalog.KindSeries,
			Title:       seriesTitle,
			SortTitle:   seriesTitle,
			AddedAtUnix: nowMS,
		},
	}

	s.nextItemID++
	seasonID = s.nextItemID
	s.items[seasonID] = catalog.ItemDetail{
		ItemSummary: catalog.ItemSummary{
			ID:          seasonID,
			LibraryID:   libraryID,
			Kind:        catalog.KindSeason,
			Title:       "Season 1",
			SortTitle:   "Season 0001",
			SeriesID:    seriesID,
			ParentID:    seriesID,
			GroupNum:    1,
			ItemNum:     1,
			AddedAtUnix: nowMS,
		},
	}

	addEp := func(num int32, title, relPath string) (int64, int64) {
		s.nextItemID++
		eID := s.nextItemID
		s.nextVersionID++
		vID := s.nextVersionID
		s.nextAssetID++
		aID := s.nextAssetID
		asset := makeTestMP4Asset(aID, vID, libraryID, relPath, int64(len(raw)))
		s.items[eID] = catalog.ItemDetail{
			ItemSummary: catalog.ItemSummary{
				ID:          eID,
				LibraryID:   libraryID,
				Kind:        catalog.KindEpisode,
				Title:       title,
				SortTitle:   title,
				SeriesID:    seriesID,
				ParentID:    seasonID,
				GroupNum:    1,
				ItemNum:     num,
				DurationMS:  8000,
				AddedAtUnix: nowMS + int64(num),
			},
			Versions: []catalog.MediaVersion{
				{ID: vID, ItemID: eID, Label: "default", IsDefault: true, Assets: []catalog.MediaAsset{asset}},
			},
		}
		s.assets[aID] = asset
		s.assetByLibPath[fmt.Sprintf("%d:%s", libraryID, relPath)] = aID
		return eID, aID
	}

	ep1ID, ep1AssetID = addEp(1, "Kassa", ep1Path)
	ep2ID, ep2AssetID = addEp(2, "That Would Be Me", ep2Path)
	return seriesID, seasonID, ep1ID, ep1AssetID, ep2ID, ep2AssetID
}

func makeTestMP4Asset(assetID, verID, libID int64, relPath string, size int64) catalog.MediaAsset {
	return catalog.MediaAsset{
		ID:            assetID,
		VersionID:     verID,
		PartIndex:     0,
		LibraryID:     libID,
		RelPath:       relPath,
		FileSize:      size,
		Container:     "mp4",
		DurationMS:    8000,
		BitrateBPS:    2_000_000,
		MediaRevision: 1,
		Status:        "active",
		ProbeSource:   "native",
		Streams: []catalog.MediaStream{
			{AssetID: assetID, StreamIndex: 0, Kind: "video", Codec: "h264", Width: 1280, Height: 720, BitDepth: 8, IsDefault: true},
			{AssetID: assetID, StreamIndex: 1, Kind: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, Language: "eng", IsDefault: true},
		},
	}
}

// ingest.Repository implementation

func (s *memCatalogStore) LoadExistingAssetsPage(_ context.Context, libraryID int64, prefix, after string, limit int) (ingest.ExistingAssetPage, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []ingest.ExistingAsset
	for _, a := range s.assets {
		if a.LibraryID == libraryID && a.Status == "active" && a.RelPath > after && (prefix == "" || a.RelPath == prefix || strings.HasPrefix(a.RelPath, prefix+"/")) {
			out = append(out, ingest.ExistingAsset{
				AssetID:       a.ID,
				RelPath:       a.RelPath,
				FileSize:      a.FileSize,
				MtimeNS:       a.MtimeNS,
				MediaRevision: a.MediaRevision,
			})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].RelPath < out[j].RelPath })
	return ingest.ExistingAssetPage{Assets: out[:min(len(out), limit)], Done: len(out) <= limit}, nil
}

func (s *memCatalogStore) UpsertBatch(_ context.Context, libraryID int64, batch ingest.IngestBatch) ([]ingest.UpsertedRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	records := make([]ingest.UpsertedRecord, 0, len(batch.Assets))
	for _, scanned := range batch.Assets {
		key := fmt.Sprintf("lib:%d:%s", libraryID, scanned.Parsed.CanonicalKey)
		itemID, exists := s.itemByKey[key]
		if !exists {
			s.nextItemID++
			itemID = s.nextItemID
			s.itemByKey[key] = itemID
		}
		s.nextVersionID++
		verID := s.nextVersionID

		libPathKey := fmt.Sprintf("%d:%s", libraryID, scanned.RelPath)
		assetID, hasAsset := s.assetByLibPath[libPathKey]
		if !hasAsset {
			s.nextAssetID++
			assetID = s.nextAssetID
			s.assetByLibPath[libPathKey] = assetID
		}

		durMS := scanned.Facts.DurationMS
		if durMS <= 0 {
			durMS = 8000
		}
		streams := make([]catalog.MediaStream, 0, len(scanned.Facts.Streams))
		for i, st := range scanned.Facts.Streams {
			idx := st.Index
			if idx < 0 {
				idx = i
			}
			streams = append(streams, catalog.MediaStream{
				AssetID:       assetID,
				StreamIndex:   int32(idx),
				Kind:          st.Kind,
				Codec:         st.Codec,
				Profile:       st.Profile,
				BitDepth:      int16(st.BitDepth),
				Width:         int32(st.Width),
				Height:        int32(st.Height),
				Channels:      int16(st.Channels),
				SampleRate:    int32(st.SampleRate),
				Language:      st.Language,
				Title:         st.Title,
				IsDefault:     st.IsDefault,
				IsForced:      st.IsForced,
				ColorSpace:    st.ColorSpace,
				ColorTransfer: st.ColorTransfer,
			})
		}
		container := scanned.Facts.Container
		if container == "" {
			container = ingest.ContainerHint(scanned.RelPath)
		}
		rev := scanned.MediaRevision
		if rev < 1 {
			rev = 1
		}
		asset := catalog.MediaAsset{
			ID:            assetID,
			VersionID:     verID,
			PartIndex:     int32(scanned.Parsed.PartIndex),
			LibraryID:     libraryID,
			RelPath:       scanned.RelPath,
			FileSize:      scanned.FileSize,
			MtimeNS:       scanned.MtimeNS,
			Fingerprint:   scanned.Fingerprint,
			Container:     container,
			DurationMS:    durMS,
			BitrateBPS:    scanned.Facts.BitrateBPS,
			MediaRevision: rev,
			Status:        "active",
			ProbeSource:   scanned.Facts.ProbeSource,
			Streams:       streams,
		}
		s.assets[assetID] = asset

		kind := catalog.ItemKind(scanned.Parsed.Kind)
		if kind == "" {
			kind = catalog.KindMovie
		}
		title := scanned.Parsed.Title
		if title == "" {
			title = scanned.RelPath
		}
		sortTitle := scanned.Parsed.SortTitle
		if sortTitle == "" {
			sortTitle = title
		}

		s.items[itemID] = catalog.ItemDetail{
			ItemSummary: catalog.ItemSummary{
				ID:          itemID,
				LibraryID:   libraryID,
				Kind:        kind,
				Title:       title,
				SortTitle:   sortTitle,
				ReleaseYear: scanned.Parsed.ReleaseYear,
				AddedAtUnix: time.Now().UTC().UnixMilli(),
				DurationMS:  durMS,
			},
			Versions: []catalog.MediaVersion{
				{ID: verID, ItemID: itemID, Label: "default", IsDefault: true, Assets: []catalog.MediaAsset{asset}},
			},
		}

		if s.metaRepo != nil {
			s.metaRepo.SetItemLibrary(itemID, libraryID)
			if _, err := s.metaRepo.Get(context.Background(), itemID); errors.Is(err, metadata.ErrNotFound) {
				_, _ = s.metaRepo.Save(context.Background(), itemID, metacodec.CanonicalMetadata{
					Kind:        string(kind),
					Title:       title,
					ReleaseYear: int(scanned.Parsed.ReleaseYear),
				}, nil)
			}
		}

		records = append(records, ingest.UpsertedRecord{
			ItemID:        itemID,
			VersionID:     verID,
			AssetID:       assetID,
			RelPath:       scanned.RelPath,
			MediaRevision: rev,
		})
	}
	return records, nil
}

func (s *memCatalogStore) MarkMissing(_ context.Context, libraryID int64, relPaths []string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	marked := 0
	for _, p := range relPaths {
		if id, ok := s.assetByLibPath[fmt.Sprintf("%d:%s", libraryID, p)]; ok {
			a := s.assets[id]
			if a.Status != "missing" {
				a.Status = "missing"
				s.assets[id] = a
				marked++
			}
		}
	}
	return marked, nil
}

// catalog.Repository implementation

func (s *memCatalogStore) ListLibraries(_ context.Context) ([]catalog.LibraryView, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]catalog.LibraryView, 0, len(s.libraries))
	for _, l := range s.libraries {
		cnt := 0
		for _, it := range s.items {
			if it.LibraryID == l.ID {
				cnt++
			}
		}
		l.ItemCount = cnt
		out = append(out, l)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (s *memCatalogStore) itemsByLibLocked() map[int64][]catalog.ItemSummary {
	out := make(map[int64][]catalog.ItemSummary, len(s.libraries))
	for libID := range s.libraries {
		out[libID] = nil
	}
	for _, d := range s.items {
		out[d.LibraryID] = append(out[d.LibraryID], d.ItemSummary)
	}
	return out
}

func (s *memCatalogStore) GetItemDetail(_ context.Context, itemID int64) (*catalog.ItemDetail, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	d, ok := s.items[itemID]
	if !ok {
		return nil, catalog.ErrNotFound
	}
	cp := d
	return &cp, nil
}

func (s *memCatalogStore) QueryLongTail(_ context.Context, _ catalog.UserAccess, _ catalog.LongTailFilter) ([]catalog.ItemSummary, int, error) {
	return nil, 0, nil
}

func (s *memCatalogStore) userStatesLocked(ctx context.Context, userID int64) map[int64]catalog.UserItemSummary {
	if userID == 0 || s.playstateStore == nil {
		return nil
	}
	out := make(map[int64]catalog.UserItemSummary)
	for id := range s.items {
		if st, ok, err := s.playstateStore.Get(ctx, userID, id); err == nil && ok {
			out[id] = catalog.UserItemSummary{
				Watched:        st.Watched,
				PositionMS:     st.PositionMS,
				PlayCount:      st.PlayCount,
				Favorite:       st.Favorite,
				LastPlayedUnix: st.LastPlayedUnix,
			}
		}
	}
	return out
}

func (s *memCatalogStore) QueryLibraryFallback(ctx context.Context, access catalog.UserAccess, libraryID int64, kind catalog.ItemKind, sortBy catalog.SortField, desc bool, offset, limit int) ([]catalog.ItemSummary, int, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if _, ok := s.libraries[libraryID]; !ok {
		return nil, 0, nil
	}
	var libItems []catalog.ItemSummary
	for _, d := range s.items {
		if d.LibraryID == libraryID {
			libItems = append(libItems, d.ItemSummary)
		}
	}
	items, total := catalogtest.QueryLibrary(libItems, s.userStatesLocked(ctx, access.UserID), access, kind, sortBy, desc, offset, limit)
	return items, total, nil
}

func (s *memCatalogStore) QueryHomeFallback(ctx context.Context, access catalog.UserAccess, libraryIDs []int64, limit int) ([]catalog.ItemSummary, []catalog.ItemSummary, []catalog.ItemSummary, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	resume, nextUp, latest := catalogtest.QueryHome(s.itemsByLibLocked(), s.userStatesLocked(ctx, access.UserID), access, libraryIDs, limit)
	return resume, nextUp, latest, nil
}

func (s *memCatalogStore) QuerySearchFallback(ctx context.Context, access catalog.UserAccess, libraryIDs []int64, query string, kinds []catalog.ItemKind, limit int) ([]catalog.ItemSummary, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return catalogtest.QuerySearch(s.itemsByLibLocked(), s.userStatesLocked(ctx, access.UserID), access, libraryIDs, query, kinds, limit), nil
}

func (s *memCatalogStore) QuerySeriesDrillDownFallback(ctx context.Context, access catalog.UserAccess, seriesID, seasonID int64) ([]catalog.ItemSummary, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return catalogtest.QuerySeriesDrillDown(s.itemsByLibLocked(), s.userStatesLocked(ctx, access.UserID), access, seriesID, seasonID)
}

func (s *memCatalogStore) QueryAlbumDrillDownFallback(ctx context.Context, access catalog.UserAccess, albumID int64) ([]catalog.ItemSummary, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return catalogtest.QueryAlbumDrillDown(s.itemsByLibLocked(), s.userStatesLocked(ctx, access.UserID), access, albumID)
}

func (s *memCatalogStore) QueryItemSummaryFallback(ctx context.Context, access catalog.UserAccess, itemID int64) (catalog.ItemSummary, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return catalogtest.QueryItemSummary(s.itemsByLibLocked(), s.userStatesLocked(ctx, access.UserID), access, itemID)
}

func (s *memCatalogStore) LoadUserItemStates(ctx context.Context, userID int64, itemIDs []int64) (map[int64]catalog.UserItemSummary, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return catalogtest.LoadUserItemStates(s.itemsByLibLocked(), s.userStatesLocked(ctx, userID), catalog.UserAccess{UserID: userID, AllLibraries: true}, itemIDs), nil
}

// mediaplane.AssetResolver implementation

func (s *memCatalogStore) ResolveAsset(_ context.Context, assetID int64) (mediaplane.AssetMeta, storage.Backend, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	a, ok := s.assets[assetID]
	if !ok {
		return mediaplane.AssetMeta{}, nil, mediaplane.ErrAssetNotFound
	}
	var owningItemID int64
	for id, detail := range s.items {
		for _, v := range detail.Versions {
			for _, ma := range v.Assets {
				if ma.ID == assetID {
					owningItemID = id
					break
				}
			}
			if owningItemID > 0 {
				break
			}
		}
		if owningItemID > 0 {
			break
		}
	}
	meta := mediaplane.AssetMeta{
		AssetID:       a.ID,
		ItemID:        owningItemID,
		LibraryID:     a.LibraryID,
		RelPath:       a.RelPath,
		FileSize:      a.FileSize,
		MtimeNS:       a.MtimeNS,
		Container:     a.Container,
		DurationMS:    a.DurationMS,
		MediaRevision: a.MediaRevision,
	}
	for _, st := range a.Streams {
		if st.Kind == "audio" {
			meta.AudioTracks = append(meta.AudioTracks, mediaplane.TrackMeta{
				Index:     int(st.StreamIndex),
				Codec:     st.Codec,
				Language:  st.Language,
				Title:     st.Title,
				Channels:  int(st.Channels),
				IsDefault: st.IsDefault,
			})
		}
	}
	return meta, s.backends[a.LibraryID], nil
}

// HTTP & Polling Test Helpers

func newNoRedirectClient() *http.Client {
	return &http.Client{
		Timeout: 10 * time.Second,
		CheckRedirect: func(req *http.Request, _ []*http.Request) error {
			return fmt.Errorf("unexpected HTTP redirect to %s", req.URL.String())
		},
	}
}

func mustNewReq(method, rawURL string) *http.Request {
	req, err := http.NewRequest(method, rawURL, nil)
	if err != nil {
		panic(err)
	}
	return req
}

func mustDoReq(t *testing.T, client *http.Client, method, rawURL, bearerToken string, body any) *http.Response {
	t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, rawURL, reader)
	if err != nil {
		t.Fatalf("new request %s %s: %v", method, rawURL, err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearerToken != "" {
		req.Header.Set("Authorization", "Bearer "+bearerToken)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s failed: %v", method, rawURL, err)
	}
	return resp
}

func doJSON(t *testing.T, client *http.Client, method, rawURL, bearerToken string, body any, wantStatus int, out any) {
	t.Helper()
	resp := mustDoReq(t, client, method, rawURL, bearerToken, body)
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != wantStatus {
		t.Fatalf("%s %s: expected status %d, got %d (body: %s)", method, rawURL, wantStatus, resp.StatusCode, string(raw))
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			t.Fatalf("%s %s: decode response: %v (body: %s)", method, rawURL, err, string(raw))
		}
	}
}

func fetchBytes(t *testing.T, client *http.Client, rawURL string, wantStatus int) []byte {
	t.Helper()
	resp := mustDoReq(t, client, http.MethodGet, rawURL, "", nil)
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != wantStatus {
		t.Fatalf("GET %s: expected status %d, got %d (body: %s)", rawURL, wantStatus, resp.StatusCode, string(raw))
	}
	return raw
}

func assertStatus(t *testing.T, resp *http.Response, want int) {
	t.Helper()
	if resp.StatusCode != want {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("expected status %d, got %d (body: %s)", want, resp.StatusCode, string(body))
	}
}

func embyPost(t *testing.T, client *http.Client, rawURL, token string, body any, wantStatus int) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal emby body: %v", err)
	}
	req, _ := http.NewRequest(http.MethodPost, rawURL, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Emby-Token", token)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", rawURL, err)
	}
	defer resp.Body.Close()
	assertStatus(t, resp, wantStatus)
}

func embyGetJSON(t *testing.T, client *http.Client, rawURL, token string, out any) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, rawURL, nil)
	req.Header.Set("X-Emby-Token", token)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", rawURL, err)
	}
	defer resp.Body.Close()
	assertStatus(t, resp, http.StatusOK)
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		t.Fatalf("decode %s: %v", rawURL, err)
	}
}

func waitUntil(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("condition not satisfied within %s", timeout)
}

// --- Pure-Go Synthetic AV MP4 Fixture Helpers (zero FFmpeg, zero NAS) ---

func hasTopLevelMP4Box(data []byte, boxType string) bool {
	off := 0
	for off+8 <= len(data) {
		sz := int(binary.BigEndian.Uint32(data[off : off+4]))
		typ := string(data[off+4 : off+8])
		if sz < 8 || off+sz > len(data) {
			return false
		}
		if typ == boxType {
			return true
		}
		off += sz
	}
	return false
}

func buildSyntheticAVMP4() []byte {
	videoSamples := make([][]byte, 8)
	for i := range videoSamples {
		nalType := byte(0x41)
		if i == 0 || i == 4 {
			nalType = 0x65 // IDR keyframe at 0s and 4s
		}
		nal := []byte{nalType, 0x88, 0x84, byte(i), 0xAA, 0xBB}
		sample := make([]byte, 4+len(nal))
		binary.BigEndian.PutUint32(sample[0:4], uint32(len(nal)))
		copy(sample[4:], nal)
		videoSamples[i] = sample
	}

	audioSamples := make([][]byte, 8)
	for i := range audioSamples {
		audioSamples[i] = []byte{0x21, 0x10, 0x04, 0x60, 0x8C, 0x1C, byte(i), 0x55}
	}

	data, built := cmaftest.BuildSyntheticMP4Fixture(cmaftest.SyntheticMP4Spec{
		MovieTimescale: 1000,
		MovieDuration:  8000,
		Video: &cmaftest.SyntheticMP4TrackSpec{
			ContainerTrackIndex: 0,
			Config: cmaf.TrackConfig{
				TrackID:       1,
				Codec:         cmaf.CodecH264,
				Timescale:     1000,
				Width:         1280,
				Height:        720,
				Language:      "und",
				CodecConfig:   makeSampleAVCC(),
				NALLengthSize: 4,
			},
			Samples: videoSamples,
			STTS:    []cmaftest.MP4STTSEntry{{Count: 8, Delta: 1000}},
			STSS:    []uint32{1, 5},
		},
		Audios: []cmaftest.SyntheticMP4TrackSpec{
			{
				ContainerTrackIndex: 1,
				Config: cmaf.TrackConfig{
					TrackID:     2,
					Codec:       cmaf.CodecAAC,
					Timescale:   48000,
					SampleRate:  48000,
					Channels:    2,
					SampleSize:  16,
					Language:    "eng",
					CodecConfig: []byte{0x11, 0x90},
				},
				Samples: audioSamples,
				STTS:    []cmaftest.MP4STTSEntry{{Count: 8, Delta: 48000}},
			},
		},
	})
	cmaftest.RegisterFixture(data, built)
	return data
}

func makeSampleAVCC() []byte {
	sps := []byte{0x67, 0x64, 0x00, 0x28, 0xAC, 0xD9, 0x40}
	pps := []byte{0x68, 0xEB, 0xE3, 0xCB, 0x22, 0xC0}
	b := []byte{1, 0x64, 0x00, 0x28, 0xFF, 0xE1}
	b = binary.BigEndian.AppendUint16(b, uint16(len(sps)))
	b = append(b, sps...)
	b = append(b, 1)
	b = binary.BigEndian.AppendUint16(b, uint16(len(pps)))
	b = append(b, pps...)
	return b
}
