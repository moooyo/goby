package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	apiv1 "github.com/moooyo/goby/internal/api/v1"
	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/ingest"
	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/core/media"
	"github.com/moooyo/goby/internal/core/metadata"
	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/kernel/metacodec"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/mediaplane"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/pg/pgtest"
	"github.com/moooyo/goby/internal/platform/storage"
	"golang.org/x/crypto/bcrypt"
)

type countingBlobStore struct {
	inner     blob.Store
	readCalls atomic.Int64
}

func (c *countingBlobStore) Put(ctx context.Context, r io.Reader) (string, int64, error) {
	return c.inner.Put(ctx, r)
}

func (c *countingBlobStore) Get(ctx context.Context, key string) (io.ReadCloser, int64, error) {
	c.readCalls.Add(1)
	return c.inner.Get(ctx, key)
}

func (c *countingBlobStore) Stat(ctx context.Context, key string) (blob.BlobInfo, error) {
	c.readCalls.Add(1)
	return c.inner.Stat(ctx, key)
}

func (c *countingBlobStore) Delete(ctx context.Context, key string) error {
	return c.inner.Delete(ctx, key)
}

func (c *countingBlobStore) Walk(ctx context.Context, fn func(blob.BlobInfo) error) error {
	return c.inner.Walk(ctx, fn)
}

type splitBlobAssetResolver struct {
	backend storage.Backend
	meta    media.AssetMeta
}

func (r *splitBlobAssetResolver) ResolveAsset(_ context.Context, assetID int64) (media.AssetMeta, storage.Backend, error) {
	if assetID != r.meta.AssetID {
		return media.AssetMeta{}, nil, storage.ErrNotFound
	}
	return r.meta, r.backend, nil
}

type splitBlobCuratorStore struct {
	mu      sync.Mutex
	streams []catalog.MediaStream
}

func (s *splitBlobCuratorStore) UpsertManualMarker(_ context.Context, assetID int64, marker catalog.MediaMarker) (catalog.MediaMarker, error) {
	marker.AssetID = assetID
	return marker, nil
}

func (s *splitBlobCuratorStore) DeleteMarker(_ context.Context, _ int64, _ string) error {
	return nil
}

func (s *splitBlobCuratorStore) AddExternalSubtitleStream(_ context.Context, assetID int64, stream catalog.MediaStream) (catalog.MediaStream, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	stream.AssetID = assetID
	stream.StreamIndex = int32(100 + len(s.streams))
	stream.Kind = "subtitle"
	stream.IsExternal = true
	s.streams = append(s.streams, stream)
	return stream, nil
}

type splitBlobSubStore struct {
	mu   sync.Mutex
	subs []media.ExternalSubtitleRecord
}

func (s *splitBlobSubStore) ReplaceSidecarSubtitles(_ context.Context, _ int64, _ int32, _ string, subs []media.ExternalSubtitleRecord) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.subs = append([]media.ExternalSubtitleRecord(nil), subs...)
	return true, nil
}

func (s *splitBlobSubStore) snapshot() []media.ExternalSubtitleRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]media.ExternalSubtitleRecord(nil), s.subs...)
}

func makeSplitTestPNG(t *testing.T, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 16, 16))
	for y := 0; y < 16; y++ {
		for x := 0; x < 16; x++ {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

func TestPGNodeStoresImportedArtworkOutsideCache(t *testing.T) {
	pool, dsn := pgtest.OpenURL(t)
	ctx := t.Context()
	mediaRoot, state := t.TempDir(), t.TempDir()
	if _, err := pool.Exec(ctx, `INSERT INTO libraries (id, name, kind, storage_uri) VALUES (1, 'Movies', 'movie', $1)`, mediaRoot); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO catalog_items (id, library_id, kind, title, sort_title) VALUES (1, 1, 'movie', 'Film', 'Film')`); err != nil {
		t.Fatal(err)
	}
	artworkDir := filepath.Join(state, "artwork")
	node, err := NewPGNode(ctx, Config{
		DatabaseURL: dsn, TicketSecret: testTicketSecret, MediaRoot: mediaRoot,
		BlobDir: filepath.Join(state, "cache"), ArtworkDir: artworkDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = node.Close(context.Background()) })
	poster := makeSplitTestPNG(t, color.RGBA{R: 80, G: 160, B: 200, A: 255})
	backend, err := storage.NewMemoryBackendFromMap(map[string][]byte{"poster.png": poster})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = backend.Close() })
	imported, err := node.Metadata().ImportSidecarWithHints(ctx, 1, backend, "film.mp4", metadata.SidecarHints{
		Known: true, PosterPaths: []string{"poster.png"},
	})
	if err != nil {
		t.Fatal(err)
	}
	key := imported.Canonical.Artwork["poster"]
	if !blob.IsValidKey(key) {
		t.Fatalf("expected a stored poster, got %q", key)
	}
	if _, err := os.Stat(filepath.Join(artworkDir, key[:2], key[2:4], key)); err != nil {
		t.Fatalf("imported poster missing from the persistent store: %v", err)
	}
	if _, err := node.customBlobs.Stat(ctx, key); !errors.Is(err, blob.ErrNotFound) {
		t.Fatalf("imported poster also present in PG custom store: %v", err)
	}
	if _, err := node.blobs.Stat(ctx, key); !errors.Is(err, blob.ErrNotFound) {
		t.Fatalf("imported poster also present in the disposable cache: %v", err)
	}
	resp := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	if err := node.MediaPlane().ServeImage(ctx, resp, req, mediaplane.ImageRequest{BlobKey: key}); err != nil || !bytes.Equal(resp.Body.Bytes(), poster) {
		t.Fatalf("image route did not serve the imported poster: %v", err)
	}
	if err := node.MediaPlane().ServeBlob(ctx, httptest.NewRecorder(), req, key); !errors.Is(err, mediaplane.ErrBlobNotFound) {
		t.Fatalf("raw custom blob route should not access the imported artwork store: %v", err)
	}
}

func TestNodeSplitBlobPersistenceRouting(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	mediaRoot := t.TempDir()
	derivedDir := t.TempDir()

	// Create a sidecar .srt subtitle on disk so KindSubtitleExtract produces a
	// genuine derived blob through the media SubtitlePipeline.
	sidecarSRT := "1\n00:00:01,000 --> 00:00:03,000\nDerived sidecar subtitle\n"
	if err := os.WriteFile(filepath.Join(mediaRoot, "film.en.srt"), []byte(sidecarSRT), 0o640); err != nil {
		t.Fatalf("write sidecar srt: %v", err)
	}
	posix, err := storage.NewPOSIXBackend(mediaRoot)
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}
	defer func() { _ = posix.Close() }()

	// Distinct stores for custom curated assets vs. disposable local derivatives.
	rawCustomBlobs := blob.NewMemoryStore()
	customBlobs := &countingBlobStore{inner: rawCustomBlobs}
	derivedBlobs, err := blob.NewLocalCAS(derivedDir)
	if err != nil {
		t.Fatalf("NewLocalCAS: %v", err)
	}

	// Pre-seed derived artifacts (BIF, extracted embedded ASS subtitle, embedded TTF font)
	// strictly inside derivedBlobs.
	bifPayload := append([]byte("\x89BIF\r\n\x1a\n"), bytes.Repeat([]byte{0x42}, 32)...)
	bifKey, _, err := derivedBlobs.Put(ctx, bytes.NewReader(bifPayload))
	if err != nil {
		t.Fatalf("derivedBlobs.Put(bif): %v", err)
	}
	embeddedASS := "[Script Info]\nScriptType: v4.00+\n\n[V4+ Styles]\nFormat: Name, Fontname, Fontsize\nStyle: Default,SubFont,20\n\n[Events]\nFormat: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\nDialogue: 0,0:00:01.00,0:00:03.00,Default,,0,0,0,,Embedded derived line\n"
	embeddedSubKey, _, err := derivedBlobs.Put(ctx, strings.NewReader(embeddedASS))
	if err != nil {
		t.Fatalf("derivedBlobs.Put(embeddedASS): %v", err)
	}
	fontPayload := []byte{0x00, 0x01, 0x00, 0x00, 'f', 'o', 'n', 't', 'd', 'a', 't', 'a'}
	fontKey, _, err := derivedBlobs.Put(ctx, bytes.NewReader(fontPayload))
	if err != nil {
		t.Fatalf("derivedBlobs.Put(font): %v", err)
	}

	assetResolver := &splitBlobAssetResolver{
		backend: posix,
		meta: media.AssetMeta{
			AssetID:       501,
			LibraryID:     1,
			RelPath:       "film.mp4",
			Container:     "mp4",
			DurationMS:    60_000,
			MediaRevision: 1,
			Subtitles: []media.SubtitleMeta{
				{Index: 2, Codec: "ass", Language: "en", IsExternal: false, BlobKey: embeddedSubKey},
			},
			Attachments: []media.AttachmentMeta{
				{Filename: mediaplane.TrickplayBIFFilename, MimeType: mediaplane.ContentTypeBIF, BlobKey: bifKey},
				{Filename: "SubFont.ttf", MimeType: "font/ttf", BlobKey: fontKey},
			},
		},
	}

	pool := pgtest.Open(t)
	catFixture := seedPGSubtitleFixture(t, pool,
		catalog.LibraryView{ID: 1, Name: "Movies", Kind: "movie"},
		catalog.ItemDetail{
			ItemSummary: catalog.ItemSummary{
				ID:          101,
				LibraryID:   1,
				Kind:        catalog.KindMovie,
				Title:       "Split Blob Film",
				SortTitle:   "split blob film",
				ReleaseYear: 2026,
				DurationMS:  60_000,
			},
			Versions: []catalog.MediaVersion{{
				ID:        1,
				ItemID:    101,
				Label:     "1080p",
				IsDefault: true,
				Assets: []catalog.MediaAsset{{
					ID:            501,
					VersionID:     1,
					LibraryID:     1,
					RelPath:       "film.mp4",
					Container:     "mp4",
					DurationMS:    60_000,
					MediaRevision: 1,
					Streams: []catalog.MediaStream{
						{AssetID: 501, StreamIndex: 0, Kind: "video", Codec: "h264", Width: 1920, Height: 1080, BitDepth: 8},
						{AssetID: 501, StreamIndex: 1, Kind: "audio", Codec: "aac", Channels: 2, Language: "en", IsDefault: true},
					},
				}},
			}},
		},
	)
	metaRepo := metadata.NewPGRepository(pool)
	if _, err := metaRepo.Save(ctx, 101, metacodec.CanonicalMetadata{
		Kind:        "movie",
		Title:       "Split Blob Film",
		ReleaseYear: 2026,
	}, nil); err != nil {
		t.Fatalf("seed metadata: %v", err)
	}

	curatorStore := &splitBlobCuratorStore{}
	subStore := &splitBlobSubStore{}
	jobQueue := jobs.NewPGQueue(pool)

	node, err := NewNode(Config{
		NodeID:        "node-split-blobs",
		TicketSecret:  testTicketSecret,
		SegCacheMaxMB: 16,
	}, Dependencies{
		CustomBlobs:           customBlobs,
		Blobs:                 derivedBlobs,
		IdentityRepo:          identity.NewPGRepository(pool),
		IdentityOpts:          []identity.Option{identity.WithBcryptCost(bcrypt.MinCost)},
		PlaystateStore:        playstate.NewPGStore(pool),
		CatalogRepo:           catFixture,
		MetadataRepo:          metaRepo,
		CuratorStore:          curatorStore,
		JobQueue:              jobQueue,
		AssetResolver:         assetResolver,
		ExternalSubtitleStore: subStore,
		LibraryTargetResolver: func(context.Context, int64) (ingest.LibraryTarget, error) {
			return ingest.LibraryTarget{LibraryID: 1, Kind: ingest.LibraryKindMovie, Backend: posix}, nil
		},
		JobsConfig: jobs.RunnerConfig{
			NodeID:           "node-split-blobs",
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

	// Create admin user and obtain access token.
	adminUser, err := node.Identity().CreateUser(ctx, identity.CreateUserInput{
		Username: "admin",
		Password: "admin-password",
		Role:     identity.RoleAdmin,
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	srv := httptest.NewServer(node.Handler())
	defer srv.Close()
	client := srv.Client()

	var loginResp apiv1.LoginResponse
	doJSON(t, client, http.MethodPost, srv.URL+"/api/v1/auth/login", "", map[string]any{
		"username":    "admin",
		"password":    "admin-password",
		"client_name": "SplitTest",
		"device_id":   "split-dev-1",
	}, http.StatusOK, &loginResp)

	// 1. Custom artwork uploaded via Admin API (metadataSvc.UploadArtwork) -> customBlobs ONLY.
	posterPNG := makeSplitTestPNG(t, color.RGBA{R: 220, G: 40, B: 60, A: 255})
	artReq, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/admin/v1/items/101/artwork/poster", bytes.NewReader(posterPNG))
	if err != nil {
		t.Fatalf("NewRequest artwork: %v", err)
	}
	artReq.Header.Set("Authorization", "Bearer "+loginResp.AccessToken)
	artReq.Header.Set("Content-Type", "image/png")
	artResp, err := client.Do(artReq)
	if err != nil {
		t.Fatalf("upload artwork: %v", err)
	}
	defer artResp.Body.Close()
	if artResp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(artResp.Body)
		t.Fatalf("POST artwork status = %d, body = %s", artResp.StatusCode, body)
	}
	storedMeta, err := node.Metadata().Get(ctx, 101)
	if err != nil {
		t.Fatalf("Metadata().Get: %v", err)
	}
	posterKey := storedMeta.Canonical.Artwork["poster"]
	if !blob.IsValidKey(posterKey) {
		t.Fatalf("invalid posterKey %q", posterKey)
	}
	if _, err := customBlobs.Stat(ctx, posterKey); err != nil {
		t.Fatalf("expected posterKey in customBlobs: %v", err)
	}
	if _, err := derivedBlobs.Stat(ctx, posterKey); !errors.Is(err, blob.ErrNotFound) {
		t.Fatalf("expected posterKey absent from derivedBlobs, got %v", err)
	}

	// 2. Custom external subtitle uploaded via API v1 (mediaCurator.AddExternalSubtitle) -> customBlobs ONLY.
	customSubBody := []byte("WEBVTT\n\n00:00:01.000 --> 00:00:02.500\nCurated user subtitle\n")
	var uploadedSub catalog.MediaStream
	doJSON(t, client, http.MethodPost, srv.URL+"/api/v1/items/101/subtitles", loginResp.AccessToken, map[string]any{
		"codec":          "vtt",
		"language":       "eng",
		"title":          "Curated EN",
		"is_default":     true,
		"content_base64": base64.StdEncoding.EncodeToString(customSubBody),
	}, http.StatusCreated, &uploadedSub)
	customSubKey := uploadedSub.BlobKey
	if !blob.IsValidKey(customSubKey) {
		t.Fatalf("invalid customSubKey %q", customSubKey)
	}
	if _, err := customBlobs.Stat(ctx, customSubKey); err != nil {
		t.Fatalf("expected customSubKey in customBlobs: %v", err)
	}
	if _, err := derivedBlobs.Stat(ctx, customSubKey); !errors.Is(err, blob.ErrNotFound) {
		t.Fatalf("expected customSubKey absent from derivedBlobs, got %v", err)
	}

	// 3. Derived artifact via KindSubtitleExtract job -> derivedBlobs ONLY.
	if _, _, err := jobQueue.Enqueue(ctx, jobs.EnqueueRequest{
		Kind:        jobs.KindSubtitleExtract,
		ResourceKey: "sub:501",
		Payload: ingest.SubtitleExtractPayload{
			LibraryID:        1,
			ItemID:           101,
			AssetID:          501,
			RelPath:          "film.mp4",
			MediaRevision:    1,
			SidecarSubtitles: []string{"film.en.srt"},
		},
	}); err != nil {
		t.Fatalf("Enqueue KindSubtitleExtract: %v", err)
	}
	node.Jobs().Wake()

	var derivedSubKey string
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		subs := subStore.snapshot()
		if len(subs) > 0 && blob.IsValidKey(subs[0].BlobKey) {
			derivedSubKey = subs[0].BlobKey
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if derivedSubKey == "" {
		t.Fatal("timed out waiting for KindSubtitleExtract to persist derived subtitle blob")
	}
	if _, err := derivedBlobs.Stat(ctx, derivedSubKey); err != nil {
		t.Fatalf("expected derivedSubKey in derivedBlobs: %v", err)
	}
	if _, err := customBlobs.Stat(ctx, derivedSubKey); !errors.Is(err, blob.ErrNotFound) {
		t.Fatalf("expected derivedSubKey absent from customBlobs, got %v", err)
	}

	// Also seed a derived-only PNG in derivedBlobs to verify /media/v1/images/{key}
	// and /media/v1/blobs/{key} read strictly from customBlobs (no fallback).
	derivedPNG := makeSplitTestPNG(t, color.RGBA{R: 30, G: 140, B: 230, A: 255})
	derivedImgKey, _, err := derivedBlobs.Put(ctx, bytes.NewReader(derivedPNG))
	if err != nil {
		t.Fatalf("derivedBlobs.Put(derivedPNG): %v", err)
	}

	// 4. Mediaplane routes custom vs derived reads explicitly with zero LayeredStore fallback.
	claims := ticket.BlobClaims{UserID: adminUser.ID, SessionID: 1, AuthGen: adminUser.AuthGen}

	assertFetch := func(name, signedPath string, wantExact []byte) {
		t.Helper()
		resp, err := client.Get(srv.URL + signedPath)
		if err != nil {
			t.Fatalf("%s GET %s: %v", name, signedPath, err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s GET %s status = %d, body = %s", name, signedPath, resp.StatusCode, body)
		}
		if len(body) == 0 {
			t.Fatalf("%s GET %s returned empty body", name, signedPath)
		}
		if wantExact != nil && !bytes.Equal(body, wantExact) {
			t.Fatalf("%s body mismatch: got %d bytes, want %d bytes", name, len(body), len(wantExact))
		}
	}
	assertStatus := func(name, signedPath string, wantStatus int) {
		t.Helper()
		resp, err := client.Get(srv.URL + signedPath)
		if err != nil {
			t.Fatalf("%s GET %s: %v", name, signedPath, err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != wantStatus {
			body, _ := io.ReadAll(resp.Body)
			t.Fatalf("%s GET %s status = %d, want %d (body=%s)", name, signedPath, resp.StatusCode, wantStatus, body)
		}
	}

	posterImgURL, err := node.MediaPlane().SignedImageURL(posterKey, 64, 0, 85, claims, time.Minute)
	if err != nil {
		t.Fatalf("SignedImageURL(poster): %v", err)
	}
	assertFetch("custom-poster-image", posterImgURL, nil)

	posterBlobURL, err := node.MediaPlane().SignedBlobURL(posterKey, claims, time.Minute)
	if err != nil {
		t.Fatalf("SignedBlobURL(poster): %v", err)
	}
	assertFetch("custom-poster-blob", posterBlobURL, posterPNG)

	customSubURL, err := node.MediaPlane().SignedSubtitleBlobURL(ctx, customSubKey, true, claims, time.Minute)
	if err != nil {
		t.Fatalf("SignedSubtitleBlobURL(customSub): %v", err)
	}
	assertFetch("custom-subtitle-blob", customSubURL, customSubBody)

	// Custom endpoints (/media/v1/blobs/{key} and /media/v1/images/{key}) MUST NOT
	// fall back to derivedBlobs.
	derivedImgCustomURL, err := node.MediaPlane().SignedImageURL(derivedImgKey, 64, 0, 85, claims, time.Minute)
	if err != nil {
		t.Fatalf("SignedImageURL(derivedImg): %v", err)
	}
	assertStatus("derived-image-rejected-on-custom-route", derivedImgCustomURL, http.StatusNotFound)

	derivedSubCustomURL, err := node.MediaPlane().SignedBlobURL(derivedSubKey, claims, time.Minute)
	if err != nil {
		t.Fatalf("SignedBlobURL(derivedSub): %v", err)
	}
	assertStatus("derived-sub-rejected-on-custom-route", derivedSubCustomURL, http.StatusNotFound)

	// Derived artifacts (sidecar subtitle, trickplay.bif, extracted embedded ASS
	// subtitle, embedded font) MUST be served strictly from derivedBlobs without
	// ever touching customBlobs.
	assetTok, _, err := node.MediaPlane().MintAssetTicket(ticket.Claims{
		UserID:        adminUser.ID,
		SessionID:     1,
		AuthGen:       adminUser.AuthGen,
		AssetID:       501,
		MediaRevision: 1,
	}, time.Minute)
	if err != nil {
		t.Fatalf("MintAssetTicket: %v", err)
	}

	customReadsBefore := customBlobs.readCalls.Load()

	derivedSubURL, err := node.MediaPlane().SignedSubtitleBlobURL(ctx, derivedSubKey, true, claims, time.Minute)
	if err != nil {
		t.Fatalf("SignedSubtitleBlobURL(derivedSub): %v", err)
	}
	assertFetch("derived-sidecar-subtitle-blob", derivedSubURL, nil)
	assertFetch("derived-trickplay-bif", "/media/v1/assets/501/trickplay.bif?ticket="+assetTok, bifPayload)
	assertFetch("derived-embedded-sub-vtt", "/media/v1/assets/501/sub/2/sub.vtt?ticket="+assetTok, nil)
	assertFetch("derived-embedded-font", "/media/v1/assets/501/sub/2/fonts/"+fontKey+"?ticket="+assetTok, fontPayload)

	if gotDelta := customBlobs.readCalls.Load() - customReadsBefore; gotDelta != 0 {
		t.Fatalf("derived artifact delivery touched customBlobs %d times, want 0", gotDelta)
	}

	// Ticket scope isolation: replaying a raw custom ticket with ?store=derived must fail.
	assertStatus("custom-ticket-replayed-on-derived-store", posterBlobURL+"&store=derived", http.StatusUnauthorized)

	// 5. Wiping disposable derived blobs leaves custom curated assets intact and servable.
	for _, k := range []string{derivedSubKey, bifKey, embeddedSubKey, fontKey} {
		if err := derivedBlobs.Delete(ctx, k); err != nil {
			t.Fatalf("derivedBlobs.Delete(%s): %v", k, err)
		}
	}
	assertStatus("deleted-derived-sub", derivedSubURL, http.StatusNotFound)
	assertStatus("deleted-derived-bif", "/media/v1/assets/501/trickplay.bif?ticket="+assetTok, http.StatusNotFound)
	assertFetch("custom-poster-image-survives-derived-wipe", posterImgURL, nil)
	assertFetch("custom-poster-blob-survives-derived-wipe", posterBlobURL, posterPNG)
	assertFetch("custom-sub-survives-derived-wipe", customSubURL, customSubBody)
}
