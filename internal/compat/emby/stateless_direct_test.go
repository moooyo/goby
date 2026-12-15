package emby

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/catalog/catalogtest"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/kernel/idcodec"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/mediaplane"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/storage"
)

type embyStatelessSpyResolver struct {
	backends          map[int64]storage.Backend
	resolveAssetCalls atomic.Int64
	resolveMetaCalls  atomic.Int64
	backendLibCalls   atomic.Int64
}

func (r *embyStatelessSpyResolver) ResolveAsset(context.Context, int64) (mediaplane.AssetMeta, storage.Backend, error) {
	r.resolveAssetCalls.Add(1)
	return mediaplane.AssetMeta{}, nil, mediaplane.ErrAssetNotFound
}

func (r *embyStatelessSpyResolver) ResolveDirectMeta(context.Context, int64) (mediaplane.AssetMeta, error) {
	r.resolveMetaCalls.Add(1)
	return mediaplane.AssetMeta{}, mediaplane.ErrAssetNotFound
}

func (r *embyStatelessSpyResolver) BackendForURI(string) (storage.Backend, error) {
	return nil, storage.ErrNotFound
}

func (r *embyStatelessSpyResolver) BackendForLibrary(_ context.Context, libraryID int64) (storage.Backend, error) {
	r.backendLibCalls.Add(1)
	b, ok := r.backends[libraryID]
	if !ok {
		return nil, mediaplane.ErrAssetNotFound
	}
	return b, nil
}

type countingStateCatalogRepo struct {
	*testCatalogRepo
	userStateCalls atomic.Int64
}

func (r *countingStateCatalogRepo) LoadUserItemStates(ctx context.Context, userID int64, itemIDs []int64) (map[int64]catalog.UserItemSummary, error) {
	r.userStateCalls.Add(1)
	return r.testCatalogRepo.LoadUserItemStates(ctx, userID, itemIDs)
}

func TestEmbyPlaybackInfoDirectRangeIsStatelessAndSubtitleSkipsUserState(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1_730_000_000, 0).UTC()
	clock := func() time.Time { return now }

	idSvc := identity.NewService(identity.NewMemoryRepository(), identity.WithBcryptCost(4), identity.WithClock(clock))
	t.Cleanup(func() { _ = idSvc.Close() })

	allowTC := true
	if _, err := idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username:         "viewer",
		Password:         "secret123",
		Role:             identity.RoleUser,
		AllowTranscode:   &allowTC,
		AllowedLibraries: []int64{3},
	}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	embyTok, _, err := idSvc.Authenticate(ctx, "viewer", "secret123", "Infuse", "dev-1", "emby", time.Hour)
	if err != nil {
		t.Fatalf("Authenticate: %v", err)
	}

	payload := bytes.Repeat([]byte("emby-direct-bytes-"), 128)
	backend, err := storage.NewMemoryBackendFromMap(map[string][]byte{
		"Movies/Dune.mp4": payload,
	})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	t.Cleanup(func() { _ = backend.Close() })

	subVTT := []byte("WEBVTT\n\n00:00:01.000 --> 00:00:03.000\nStateless subtitle\n")
	blobStore := blob.NewMemoryStore(blob.WithClock(clock))
	subKey, _, err := blobStore.Put(ctx, bytes.NewReader(subVTT))
	if err != nil {
		t.Fatalf("blobStore.Put: %v", err)
	}

	const (
		itemID  int64 = 101
		assetID int64 = 5001
	)
	movie := catalog.ItemSummary{ID: itemID, LibraryID: 3, Kind: catalog.KindMovie, Title: "Dune", SortTitle: "Dune"}
	baseRepo := &testCatalogRepo{
		shards: map[int64]catalogtest.LibraryData{
			3: {
				Library: catalog.LibraryView{ID: 3, Name: "Movies", Kind: catalog.LibraryKindMovie, ItemCount: 1},
				Items:   []catalog.ItemSummary{movie},
			},
		},
		details: map[int64]*catalog.ItemDetail{
			itemID: {
				ItemSummary: movie,
				Versions: []catalog.MediaVersion{{
					ID: 1001, ItemID: itemID, Label: "1080p", IsDefault: true,
					Assets: []catalog.MediaAsset{{
						ID:            assetID,
						VersionID:     1001,
						LibraryID:     3,
						RelPath:       "Movies/Dune.mp4",
						FileSize:      int64(len(payload)),
						Container:     "mp4",
						DurationMS:    120_000,
						BitrateBPS:    4_000_000,
						MediaRevision: 2,
						Status:        "active",
						ProbeSource:   "rust",
						Streams: []catalog.MediaStream{
							{AssetID: assetID, StreamIndex: 0, Kind: "video", Codec: "h264", Width: 1920, Height: 1080, BitDepth: 8},
							{AssetID: assetID, StreamIndex: 1, Kind: "audio", Codec: "aac", Channels: 2, Language: "eng", IsDefault: true},
							{AssetID: assetID, StreamIndex: 2, Kind: "subtitle", Codec: "vtt", Language: "eng", BlobKey: subKey},
						},
					}},
				}},
			},
		},
	}
	catRepo := &countingStateCatalogRepo{testCatalogRepo: baseRepo}
	catSvc := catalog.NewService(catalog.NewIndex(catalog.DefaultIndexConfig()), catRepo)
	if err := catSvc.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}

	ring, err := ticket.ParseKeyRing("", strings.Repeat("e", 32))
	if err != nil {
		t.Fatalf("ParseKeyRing: %v", err)
	}
	signer, err := ticket.NewSigner(ring)
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	resolver := &embyStatelessSpyResolver{
		backends: map[int64]storage.Backend{3: backend},
	}
	mpSvc, err := mediaplane.NewService(mediaplane.Config{
		Signer:              signer,
		Assets:              resolver,
		Blobs:               blobStore,
		MaxDownloadsPerUser: 3,
		Now:                 clock,
	})
	if err != nil {
		t.Fatalf("mediaplane.NewService: %v", err)
	}
	t.Cleanup(func() { _ = mpSvc.Close() })

	adapter := NewAdapter(Config{
		Identity:   idSvc,
		Catalog:    catSvc,
		MediaPlane: mpSvc,
		Now:        clock,
	})
	t.Cleanup(func() { _ = adapter.Close() })
	h := adapter.Handler()

	// 1. Negotiate via PlaybackInfo -> DirectStreamURL must carry full signed route claims.
	pbBody, _ := json.Marshal(playbackInfoRequest{
		DeviceProfile: &embyDeviceProfile{
			DirectPlayProfiles: []embyDirectPlayProfile{
				{Type: "Video", Container: "mp4", VideoCodec: "h264", AudioCodec: "aac"},
			},
			SubtitleProfiles: []embySubtitleProfile{
				{Format: "vtt", Method: "External"},
			},
		},
	})
	pbReq := httptest.NewRequest(http.MethodPost, "/emby/Items/"+idcodec.EncodeHex32(itemID)+"/PlaybackInfo", bytes.NewReader(pbBody))
	pbReq.Header.Set("X-Emby-Token", embyTok)
	pbReq.Header.Set("Content-Type", "application/json")
	pbRec := httptest.NewRecorder()
	h.ServeHTTP(pbRec, pbReq)
	if pbRec.Code != http.StatusOK {
		t.Fatalf("PlaybackInfo status = %d, want 200 (body=%s)", pbRec.Code, pbRec.Body.String())
	}
	var pb playbackInfoResponse
	if err := json.Unmarshal(pbRec.Body.Bytes(), &pb); err != nil {
		t.Fatalf("unmarshal PlaybackInfo: %v", err)
	}
	if len(pb.MediaSources) != 1 || pb.MediaSources[0].DirectStreamURL == "" {
		t.Fatalf("unexpected MediaSources: %+v", pb.MediaSources)
	}

	directURL := pb.MediaSources[0].DirectStreamURL
	if !strings.HasPrefix(directURL, fmt.Sprintf("/media/v1/assets/%d/direct?ticket=", assetID)) {
		t.Fatalf("DirectStreamURL = %q, want /media/v1/assets/%d/direct?ticket=...", directURL, assetID)
	}
	claims, err := mpSvc.AuthorizeRequest(httptest.NewRequest(http.MethodGet, directURL, nil))
	if err != nil {
		t.Fatalf("AuthorizeRequest(DirectStreamURL): %v", err)
	}
	wantETag := ticket.DirectETag(assetID, 2, int64(len(payload)))
	if !claims.HasDirectRoute(assetID) ||
		claims.LibraryID != 3 ||
		claims.RelPath != "Movies/Dune.mp4" ||
		claims.FileSize != int64(len(payload)) ||
		claims.ETag != wantETag ||
		claims.Container != "mp4" ||
		claims.MediaRevision != 2 {
		t.Fatalf("Emby direct ticket missing route claims: %+v", claims)
	}

	// 2. Serve HTTP Range 206 directly through Emby adapter -> ZERO ResolveAsset / ResolveDirectMeta calls!
	rangeReq := httptest.NewRequest(http.MethodGet, directURL, nil)
	rangeReq.Header.Set("Range", "bytes=64-191")
	rangeRec := httptest.NewRecorder()
	h.ServeHTTP(rangeRec, rangeReq)
	if rangeRec.Code != http.StatusPartialContent {
		t.Fatalf("direct range status = %d, want 206 (body=%s)", rangeRec.Code, rangeRec.Body.String())
	}
	if !bytes.Equal(rangeRec.Body.Bytes(), payload[64:192]) {
		t.Fatalf("direct range body mismatch")
	}
	if rangeRec.Header().Get("ETag") != wantETag {
		t.Fatalf("direct range ETag = %q, want %q", rangeRec.Header().Get("ETag"), wantETag)
	}
	if rangeRec.Header().Get("X-Goby-Parallel-Limit") != "3" {
		t.Fatalf("expected rate-limit header X-Goby-Parallel-Limit=3, got %q", rangeRec.Header().Get("X-Goby-Parallel-Limit"))
	}
	if resolver.resolveAssetCalls.Load() != 0 || resolver.resolveMetaCalls.Load() != 0 || resolver.backendLibCalls.Load() != 1 {
		t.Fatalf("resolver counts: ResolveAsset=%d ResolveDirectMeta=%d BackendForLibrary=%d, want 0/0/1",
			resolver.resolveAssetCalls.Load(), resolver.resolveMetaCalls.Load(), resolver.backendLibCalls.Load())
	}

	// 3. External subtitle fetch uses GetDetailStatic and executes ZERO user-state lookups.
	var subURL string
	for _, st := range pb.MediaSources[0].MediaStreams {
		if st.Type == "Subtitle" && st.DeliveryURL != "" {
			subURL = st.DeliveryURL
		}
	}
	if subURL == "" {
		t.Fatal("missing subtitle DeliveryURL in PlaybackInfo")
	}
	stateBefore := catRepo.userStateCalls.Load()
	for _, tc := range []struct {
		name  string
		url   string
		token string
	}{
		{name: "signed ticket", url: subURL},
		{name: "emby token", url: strings.Split(subURL, "?")[0], token: embyTok},
	} {
		subReq := httptest.NewRequest(http.MethodGet, tc.url, nil)
		if tc.token != "" {
			subReq.Header.Set("X-Emby-Token", tc.token)
		}
		subRec := httptest.NewRecorder()
		h.ServeHTTP(subRec, subReq)
		if subRec.Code != http.StatusOK || !bytes.Equal(subRec.Body.Bytes(), subVTT) {
			t.Fatalf("subtitle (%s) status=%d body=%q", tc.name, subRec.Code, subRec.Body.String())
		}
	}
	if delta := catRepo.userStateCalls.Load() - stateBefore; delta != 0 {
		t.Fatalf("subtitle requests triggered %d LoadUserItemStates calls, want 0", delta)
	}
}
