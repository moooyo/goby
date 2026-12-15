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
	"sync"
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
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/pg/pgtest"
	"github.com/moooyo/goby/internal/platform/storage"
	"golang.org/x/crypto/bcrypt"
)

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

func (s *splitBlobSubStore) ReplaceExternalSubtitles(_ context.Context, _ int64, subs []media.ExternalSubtitleRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.subs = append([]media.ExternalSubtitleRecord(nil), subs...)
	return nil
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
	customBlobs := blob.NewMemoryStore()
	derivedBlobs, err := blob.NewLocalCAS(derivedDir)
	if err != nil {
		t.Fatalf("NewLocalCAS: %v", err)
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

	// Also seed a derived image in derivedBlobs to verify /media/v1/images/{key} fallback.
	derivedPNG := makeSplitTestPNG(t, color.RGBA{R: 30, G: 140, B: 230, A: 255})
	derivedImgKey, _, err := derivedBlobs.Put(ctx, bytes.NewReader(derivedPNG))
	if err != nil {
		t.Fatalf("derivedBlobs.Put(derivedPNG): %v", err)
	}

	// 4. Mediaplane serves BOTH custom and derived blobs seamlessly via /media/v1/blobs/{key} and /media/v1/images/{key}.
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

	customSubURL, err := node.MediaPlane().SignedBlobURL(customSubKey, claims, time.Minute)
	if err != nil {
		t.Fatalf("SignedBlobURL(customSub): %v", err)
	}
	assertFetch("custom-subtitle-blob", customSubURL, customSubBody)

	derivedSubURL, err := node.MediaPlane().SignedBlobURL(derivedSubKey, claims, time.Minute)
	if err != nil {
		t.Fatalf("SignedBlobURL(derivedSub): %v", err)
	}
	assertFetch("derived-subtitle-blob", derivedSubURL, nil)

	derivedImgURL, err := node.MediaPlane().SignedImageURL(derivedImgKey, 64, 0, 85, claims, time.Minute)
	if err != nil {
		t.Fatalf("SignedImageURL(derivedImg): %v", err)
	}
	assertFetch("derived-image-fallback", derivedImgURL, nil)

	// 5. Deleting disposable derived blobs leaves custom curated assets intact and servable.
	if err := derivedBlobs.Delete(ctx, derivedSubKey); err != nil {
		t.Fatalf("derivedBlobs.Delete: %v", err)
	}
	resp, err := client.Get(srv.URL + derivedSubURL)
	if err != nil {
		t.Fatalf("GET deleted derivedSub: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("GET deleted derivedSub status = %d, want 404", resp.StatusCode)
	}
	assertFetch("custom-poster-survives-derived-wipe", posterBlobURL, posterPNG)
	assertFetch("custom-sub-survives-derived-wipe", customSubURL, customSubBody)
}
