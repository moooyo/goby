package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	adminapi "github.com/moooyo/goby/internal/api/admin"
	apiv1 "github.com/moooyo/goby/internal/api/v1"
	"github.com/moooyo/goby/internal/core/catalog"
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
	"github.com/moooyo/goby/internal/platform/pg/pgtest"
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

	pool := pgtest.Open(t)
	idRepo := identity.NewPGRepository(pool)
	psStore := playstate.NewPGStore(pool)
	metaRepo := metadata.NewPGRepository(pool)
	catStore := newPGTestCatalogStore(t, pool, metaRepo)
	catStore.AddLibrary(catalog.LibraryView{
		ID:              1,
		Name:            "Movies",
		Kind:            catalog.LibraryKindMovie,
		DefaultOrdering: catalog.OrderingAired,
	}, posixBackend)

	node, err := NewNode(Config{
		NodeID:        "node-native",
		ListenAddr:    "", // served via httptest.NewServer
		EnableEmby:    false,
		TicketSecret:  testTicketSecret,
		SegCacheMaxMB: 32,
	}, Dependencies{
		Blobs:                 localBlobs,
		IdentityRepo:          idRepo,
		IdentityOpts:          []identity.Option{identity.WithBcryptCost(bcrypt.MinCost)},
		CatalogRepo:           catStore,
		PlaystateStore:        psStore,
		MetadataRepo:          metaRepo,
		IngestRepo:            catStore,
		JobQueue:              jobs.NewPGQueue(pool),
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

	// 7. Admin manual metadata edit + field lock + emby_nfo import.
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

	// Subsequent .nfo import must NOT overwrite locked title/overview, while updating unlocked tagline.
	incomingNFO := `<movie><title>Overwritten Title</title><plot>Overwritten Overview</plot><tagline>Your mind is the scene of the crime.</tagline></movie>`
	importReq, _ := http.NewRequest(http.MethodPost, metaURL+"/import?format=emby_nfo", strings.NewReader(incomingNFO))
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
}

// =============================================================================
// Test 2: Single-Node Emby First-Class Streaming, Playstate & Read-Your-Writes
// =============================================================================

func TestSingleNodeEmbyFirstClassPlayback(t *testing.T) {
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

	pool := pgtest.Open(t)
	idRepo := identity.NewPGRepository(pool)
	psStore := playstate.NewPGStore(pool)
	metaRepo := metadata.NewPGRepository(pool)
	catStore := newPGTestCatalogStore(t, pool, metaRepo)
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
		JobQueue:       jobs.NewPGQueue(pool),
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
// Single-Node E2E Test Fixtures
// =============================================================================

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

// pgTestCatalogStore wraps real PostgreSQL 17 catalog, ingest, and metadata
// repositories plus in-process storage backends for single-node E2E tests.
type pgTestCatalogStore struct {
	*pgTestCatalogFallback
	*ingest.PGRepository

	t        testing.TB
	pool     *pgxpool.Pool
	metaRepo *metadata.PGRepository
	mu       sync.RWMutex
	backends map[int64]storage.Backend
}

func newPGTestCatalogStore(t testing.TB, pool *pgxpool.Pool, meta *metadata.PGRepository) *pgTestCatalogStore {
	t.Helper()
	return &pgTestCatalogStore{
		pgTestCatalogFallback: newPGTestCatalogFallback(pool),
		PGRepository:          ingest.NewPGRepository(pool),
		t:                     t,
		pool:                  pool,
		metaRepo:              meta,
		backends:              make(map[int64]storage.Backend),
	}
}

func (s *pgTestCatalogStore) AddLibrary(lib catalog.LibraryView, backend storage.Backend) {
	s.t.Helper()
	scheme := string(lib.DefaultOrdering)
	if scheme == "" {
		scheme = "aired"
	}
	kind := string(lib.Kind)
	if kind == "" {
		kind = "mixed"
	}
	if _, err := s.pool.Exec(context.Background(), `
		INSERT INTO libraries (id, name, kind, storage_uri, default_ordering_scheme)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (id) DO UPDATE SET
			name = EXCLUDED.name,
			kind = EXCLUDED.kind,
			default_ordering_scheme = EXCLUDED.default_ordering_scheme`,
		lib.ID, lib.Name, kind, fmt.Sprintf("/media/lib-%d", lib.ID), scheme,
	); err != nil {
		s.t.Fatalf("AddLibrary(%d): %v", lib.ID, err)
	}
	pgtest.SyncTableSequence(s.t, s.pool, "libraries")
	s.mu.Lock()
	s.backends[lib.ID] = backend
	s.mu.Unlock()
}

func (s *pgTestCatalogStore) LibraryTarget(ctx context.Context, libraryID int64) (ingest.LibraryTarget, error) {
	var kind string
	err := s.pool.QueryRow(ctx, `SELECT kind FROM libraries WHERE id = $1 AND deleted_at IS NULL`, libraryID).Scan(&kind)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ingest.LibraryTarget{}, catalog.ErrNotFound
		}
		return ingest.LibraryTarget{}, err
	}
	s.mu.RLock()
	backend := s.backends[libraryID]
	s.mu.RUnlock()
	return ingest.LibraryTarget{
		LibraryID: libraryID,
		Kind:      kind,
		Backend:   backend,
	}, nil
}

func fillSyntheticBatchDefaults(batch ingest.IngestBatch) ingest.IngestBatch {
	cp := batch
	cp.Assets = append([]ingest.ScannedAsset(nil), batch.Assets...)
	for i := range cp.Assets {
		if cp.Assets[i].Facts.DurationMS <= 0 {
			cp.Assets[i].Facts.DurationMS = 8000
		}
		if cp.Assets[i].Facts.Container == "" {
			cp.Assets[i].Facts.Container = ingest.ContainerHint(cp.Assets[i].RelPath)
		}
	}
	return cp
}

func (s *pgTestCatalogStore) UpsertBatch(ctx context.Context, libraryID int64, batch ingest.IngestBatch) ([]ingest.UpsertedRecord, error) {
	recs, err := s.PGRepository.UpsertBatch(ctx, libraryID, fillSyntheticBatchDefaults(batch))
	if err == nil {
		s.pgTestCatalogFallback.PGRepository.InvalidateHomeLatest(libraryID)
	}
	return recs, err
}

func (s *pgTestCatalogStore) UpsertBatchWithQueue(
	ctx context.Context,
	libraryID int64,
	batch ingest.IngestBatch,
	queue jobs.Queue,
	buildJobs func(records []ingest.UpsertedRecord) []jobs.EnqueueRequest,
) ([]ingest.UpsertedRecord, int, error) {
	recs, enqueued, err := s.PGRepository.UpsertBatchWithQueue(ctx, libraryID, fillSyntheticBatchDefaults(batch), queue, buildJobs)
	if err == nil {
		s.pgTestCatalogFallback.PGRepository.InvalidateHomeLatest(libraryID)
	}
	return recs, enqueued, err
}

func (s *pgTestCatalogStore) insertMP4Asset(ctx context.Context, itemID, libraryID int64, relPath string, size int64) (verID, assetID int64) {
	s.t.Helper()
	if err := s.pool.QueryRow(ctx, `
		INSERT INTO media_versions (item_id, label, is_default)
		VALUES ($1, 'default', TRUE)
		RETURNING id`, itemID).Scan(&verID); err != nil {
		s.t.Fatalf("insert media_version: %v", err)
	}
	if err := s.pool.QueryRow(ctx, `
		INSERT INTO media_assets (
			version_id, part_index, library_id, rel_path, file_size, mtime_ns,
			container, duration_ms, bitrate_bps, media_revision, status, probe_source
		) VALUES ($1, 0, $2, $3, $4, 1, 'mp4', 8000, 2000000, 1, 'active', 'rust')
		RETURNING id`, verID, libraryID, relPath, size).Scan(&assetID); err != nil {
		s.t.Fatalf("insert media_asset: %v", err)
	}
	if _, err := s.pool.Exec(ctx, `
		INSERT INTO media_streams (asset_id, stream_index, kind, codec, width, height, bit_depth, is_default)
		VALUES ($1, 0, 'video', 'h264', 1280, 720, 8, TRUE),
		       ($1, 1, 'audio', 'aac', 0, 0, 0, TRUE)`, assetID); err != nil {
		s.t.Fatalf("insert media_streams: %v", err)
	}
	if _, err := s.pool.Exec(ctx, `
		UPDATE media_streams SET channels = 2, sample_rate = 48000, language = 'eng'
		WHERE asset_id = $1 AND stream_index = 1`, assetID); err != nil {
		s.t.Fatalf("update audio stream: %v", err)
	}
	return verID, assetID
}

func (s *pgTestCatalogStore) SeedMovie(libraryID int64, title string, year int16, relPath string, raw []byte) (itemID, assetID int64) {
	s.t.Helper()
	ctx := context.Background()
	if err := s.pool.QueryRow(ctx, `
		INSERT INTO catalog_items (library_id, kind, title, sort_title, release_year)
		VALUES ($1, 'movie', $2, $3, NULLIF($4::smallint, 0))
		RETURNING id`, libraryID, title, title, year).Scan(&itemID); err != nil {
		s.t.Fatalf("SeedMovie insert item: %v", err)
	}
	if _, err := s.pool.Exec(ctx, `
		INSERT INTO library_item_counts (library_id, kind, item_count)
		VALUES ($1, 'movie', 1)
		ON CONFLICT (library_id, kind) DO UPDATE SET item_count = library_item_counts.item_count + 1`, libraryID); err != nil {
		s.t.Fatalf("SeedMovie count: %v", err)
	}
	_, assetID = s.insertMP4Asset(ctx, itemID, libraryID, relPath, int64(len(raw)))
	if s.metaRepo != nil {
		if _, err := s.metaRepo.Save(ctx, itemID, metacodec.CanonicalMetadata{
			Kind:        "movie",
			Title:       title,
			ReleaseYear: int(year),
		}, nil); err != nil {
			s.t.Fatalf("SeedMovie metadata: %v", err)
		}
	}
	s.pgTestCatalogFallback.PGRepository.InvalidateHomeLatest(libraryID)
	return itemID, assetID
}

func (s *pgTestCatalogStore) SeedSeriesTwoEpisodes(
	libraryID int64,
	seriesTitle string,
	ep1Path, ep2Path string,
	raw []byte,
) (seriesID, seasonID, ep1ID, ep1AssetID, ep2ID, ep2AssetID int64) {
	s.t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()

	if err := s.pool.QueryRow(ctx, `
		INSERT INTO catalog_items (library_id, kind, title, sort_title, added_at)
		VALUES ($1, 'series', $2, $3, $4)
		RETURNING id`, libraryID, seriesTitle, seriesTitle, now).Scan(&seriesID); err != nil {
		s.t.Fatalf("SeedSeries insert series: %v", err)
	}
	if err := s.pool.QueryRow(ctx, `
		INSERT INTO catalog_items (library_id, kind, title, sort_title, added_at)
		VALUES ($1, 'season', 'Season 1', 'Season 0001', $2)
		RETURNING id`, libraryID, now).Scan(&seasonID); err != nil {
		s.t.Fatalf("SeedSeries insert season: %v", err)
	}
	if _, err := s.pool.Exec(ctx, `
		INSERT INTO catalog_orderings (item_id, scheme, parent_id, series_id, group_num, item_num)
		VALUES ($1, 'aired', $2, $2, 1, 1)`, seasonID, seriesID); err != nil {
		s.t.Fatalf("SeedSeries season ordering: %v", err)
	}

	addEp := func(num int32, title, relPath string) (int64, int64) {
		var eID int64
		if err := s.pool.QueryRow(ctx, `
			INSERT INTO catalog_items (library_id, kind, title, sort_title, added_at)
			VALUES ($1, 'episode', $2, $3, $4)
			RETURNING id`, libraryID, title, title, now.Add(time.Duration(num)*time.Millisecond)).Scan(&eID); err != nil {
			s.t.Fatalf("SeedSeries insert ep %d: %v", num, err)
		}
		if _, err := s.pool.Exec(ctx, `
			INSERT INTO catalog_orderings (item_id, scheme, parent_id, series_id, group_num, item_num)
			VALUES ($1, 'aired', $2, $3, 1, $4)`, eID, seasonID, seriesID, num); err != nil {
			s.t.Fatalf("SeedSeries ep %d ordering: %v", num, err)
		}
		_, aID := s.insertMP4Asset(ctx, eID, libraryID, relPath, int64(len(raw)))
		return eID, aID
	}

	ep1ID, ep1AssetID = addEp(1, "Kassa", ep1Path)
	ep2ID, ep2AssetID = addEp(2, "That Would Be Me", ep2Path)

	for _, kv := range []struct {
		kind string
		cnt  int
	}{{"series", 1}, {"season", 1}, {"episode", 2}} {
		if _, err := s.pool.Exec(ctx, `
			INSERT INTO library_item_counts (library_id, kind, item_count)
			VALUES ($1, $2, $3)
			ON CONFLICT (library_id, kind) DO UPDATE SET item_count = library_item_counts.item_count + $3`,
			libraryID, kv.kind, kv.cnt); err != nil {
			s.t.Fatalf("SeedSeries count %s: %v", kv.kind, err)
		}
	}
	if _, err := s.pool.Exec(ctx, `
		INSERT INTO container_item_counts (container_id, scheme, total_count, max_parental_rating)
		VALUES ($1, 'aired', 2, 0), ($2, 'aired', 2, 0)
		ON CONFLICT (container_id, scheme) DO UPDATE SET total_count = EXCLUDED.total_count`,
		seriesID, seasonID); err != nil {
		s.t.Fatalf("SeedSeries container_item_counts: %v", err)
	}
	s.pgTestCatalogFallback.PGRepository.InvalidateHomeLatest(libraryID)
	return seriesID, seasonID, ep1ID, ep1AssetID, ep2ID, ep2AssetID
}

func (s *pgTestCatalogStore) ResolveAsset(ctx context.Context, assetID int64) (mediaplane.AssetMeta, storage.Backend, error) {
	var meta mediaplane.AssetMeta
	err := s.pool.QueryRow(ctx, `
		SELECT
			ma.id, COALESCE(mv.item_id, 0), ma.library_id, ma.rel_path,
			ma.file_size, ma.mtime_ns, ma.container, ma.duration_ms, ma.media_revision
		FROM media_assets ma
		LEFT JOIN media_versions mv ON mv.id = ma.version_id
		WHERE ma.id = $1`, assetID).Scan(
		&meta.AssetID, &meta.ItemID, &meta.LibraryID, &meta.RelPath,
		&meta.FileSize, &meta.MtimeNS, &meta.Container, &meta.DurationMS, &meta.MediaRevision,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return mediaplane.AssetMeta{}, nil, mediaplane.ErrAssetNotFound
		}
		return mediaplane.AssetMeta{}, nil, err
	}
	rows, err := s.pool.Query(ctx, `
		SELECT stream_index, codec, language, title, channels, is_default
		FROM media_streams
		WHERE asset_id = $1 AND kind = 'audio'
		ORDER BY stream_index ASC`, assetID)
	if err != nil {
		return mediaplane.AssetMeta{}, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var tr mediaplane.TrackMeta
		if err := rows.Scan(&tr.Index, &tr.Codec, &tr.Language, &tr.Title, &tr.Channels, &tr.IsDefault); err != nil {
			return mediaplane.AssetMeta{}, nil, err
		}
		meta.AudioTracks = append(meta.AudioTracks, tr)
	}
	s.mu.RLock()
	backend := s.backends[meta.LibraryID]
	s.mu.RUnlock()
	return meta, backend, nil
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
