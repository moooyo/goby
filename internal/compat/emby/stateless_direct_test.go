package emby

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/crypto/bcrypt"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/collections"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/mediaplane"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/segcache"
	"github.com/moooyo/goby/internal/platform/storage"
	"github.com/moooyo/goby/internal/testutil"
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
	baseRepo := (&testCatalogRepo{
		shards: map[int64]testLibraryData{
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
	}).initPG(t)
	catRepo := &countingStateCatalogRepo{testCatalogRepo: baseRepo}
	catSvc := catalog.NewService(catRepo)
	if err := catSvc.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}

	idSvc := identity.NewService(identity.NewPGRepository(baseRepo.pool), identity.WithBcryptCost(4), identity.WithClock(clock))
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
		CustomBlobs:         blobStore,
		DerivedBlobs:        blobStore,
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
	h := mountEmbyAndMedia(adapter.Handler(), mpSvc.Handler())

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
	pbReq := httptest.NewRequest(http.MethodPost, "/emby/Items/"+EncodeHex32(itemID)+"/PlaybackInfo", bytes.NewReader(pbBody))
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

type countingGetBlobStore struct {
	blob.Store
	getCalls atomic.Int64
}

func (c *countingGetBlobStore) Get(ctx context.Context, key string) (io.ReadCloser, int64, error) {
	c.getCalls.Add(1)
	return c.Store.Get(ctx, key)
}

func TestEmbyTicketMediaAuthZeroGetUserAndCachedSubtitleDelivery(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1_730_000_000, 0).UTC()
	clock := func() time.Time { return now }

	rawStore := blob.NewMemoryStore(blob.WithClock(clock))
	posterBytes := []byte("\xff\xd8\xff\xe0stateless-poster")
	posterKey, _, err := rawStore.Put(ctx, bytes.NewReader(posterBytes))
	if err != nil {
		t.Fatalf("put poster: %v", err)
	}
	subSRT := []byte("1\n00:00:10,000 --> 00:00:12,000\nCached subtitle\n")
	subKey, _, err := rawStore.Put(ctx, bytes.NewReader(subSRT))
	if err != nil {
		t.Fatalf("put sub: %v", err)
	}
	var bifBuf bytes.Buffer
	if err := testutil.EncodeBIF(&bifBuf, 10_000, [][]byte{{0xFF, 0xD8, 0xFF, 0xD9}}); err != nil {
		t.Fatalf("testutil.EncodeBIF: %v", err)
	}
	bifBytes := bifBuf.Bytes()
	bifKey, _, err := rawStore.Put(ctx, bytes.NewReader(bifBytes))
	if err != nil {
		t.Fatalf("put bif: %v", err)
	}
	blobStore := &countingGetBlobStore{Store: rawStore}

	memBackend, err := storage.NewMemoryBackendFromMap(map[string][]byte{
		"Movies/Dune.mkv": []byte("movie"),
	})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	t.Cleanup(func() { _ = memBackend.Close() })

	const (
		userID  int64 = 42
		sessID  int64 = 99
		itemID  int64 = 301
		assetID int64 = 7001
		embyTok       = "stateless-emby-token"
	)
	movie := catalog.ItemSummary{
		ID:            itemID,
		LibraryID:     1,
		Kind:          catalog.KindMovie,
		Title:         "Dune",
		SortTitle:     "Dune",
		PosterBlobKey: posterKey,
	}
	catRepo := &stubCatalogRepo{
		libs: []catalog.LibraryView{{ID: 1, Name: "Movies", Kind: catalog.LibraryKindMovie, ItemCount: 1}},
		items: map[int64]catalog.ItemSummary{
			itemID: movie,
		},
		details: map[int64]*catalog.ItemDetail{
			itemID: {
				ItemSummary: movie,
				Versions: []catalog.MediaVersion{{
					ID: 2001, ItemID: itemID, Label: "1080p", IsDefault: true,
					Assets: []catalog.MediaAsset{{
						ID: assetID, VersionID: 2001, LibraryID: 1, RelPath: "Movies/Dune.mkv", Container: "mkv", DurationMS: 120_000, Status: "active",
						Streams: []catalog.MediaStream{
							{AssetID: assetID, StreamIndex: 0, Kind: "video", Codec: "h264", Width: 1920, Height: 1080},
							{AssetID: assetID, StreamIndex: 2, Kind: "subtitle", Codec: "srt", Language: "eng", BlobKey: subKey},
						},
					}},
				}},
			},
		},
	}
	catSvc := catalog.NewService(catRepo)

	user := identity.User{
		ID:               userID,
		Username:         "edgeviewer",
		Role:             identity.RoleUser,
		AllowTranscode:   true,
		AllowedLibraries: []int64{1},
		PolicyVersion:    2,
		AuthGen:          1,
	}
	tokHash := sha256.Sum256([]byte(embyTok))
	idRepo := &stubIdentityRepo{
		users: map[int64]identity.User{userID: user},
		sessions: map[string]identity.Session{
			string(tokHash[:]): {
				ID:        sessID,
				UserID:    userID,
				Protocol:  "emby",
				ExpiresAt: now.Add(time.Hour),
			},
		},
	}
	idSvc := identity.NewService(idRepo, identity.WithClock(clock))
	t.Cleanup(func() { _ = idSvc.Close() })

	ring, err := ticket.ParseKeyRing("", strings.Repeat("f", 32))
	if err != nil {
		t.Fatalf("ParseKeyRing: %v", err)
	}
	signer, err := ticket.NewSigner(ring)
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	segStore, err := segcache.NewRingStore(4<<20, "")
	if err != nil {
		t.Fatalf("segcache.NewRingStore: %v", err)
	}
	t.Cleanup(func() { _ = segStore.Close() })

	mpSvc, err := mediaplane.NewService(mediaplane.Config{
		Signer:       signer,
		Revocations:  idSvc.RevocationCache(),
		Segments:     segStore,
		CustomBlobs:  blobStore,
		DerivedBlobs: blobStore,
		Assets: &testAssetResolver{
			assets: map[int64]mediaplane.AssetMeta{
				assetID: {
					AssetID: assetID, ItemID: itemID, LibraryID: 1, RelPath: "Movies/Dune.mkv", Container: "mkv",
					Attachments: []mediaplane.AttachmentMeta{
						{Filename: mediaplane.TrickplayBIFFilename, MimeType: mediaplane.ContentTypeBIF, BlobKey: bifKey},
					},
				},
			},
			backend: memBackend,
		},
		Now: clock,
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

	// Warm access via standard authenticated PlaybackInfo call (normal Emby client startup).
	itemHex := EncodeHex32(itemID)
	assetHex := EncodeHex32(assetID)
	pbRec := httptest.NewRecorder()
	pbReq := httptest.NewRequest(http.MethodPost, "/emby/Items/"+itemHex+"/PlaybackInfo", bytes.NewReader([]byte(`{}`)))
	pbReq.Header.Set("X-Emby-Token", embyTok)
	h.ServeHTTP(pbRec, pbReq)
	if pbRec.Code != http.StatusOK {
		t.Fatalf("PlaybackInfo status = %d, want 200 (body=%s)", pbRec.Code, pbRec.Body.String())
	}

	posterB1, _, err := mpSvc.MintScopedBlobTicket(ticket.BlobClaims{
		UserID: user.ID, SessionID: sessID, PolicyVersion: user.PolicyVersion, AuthGen: user.AuthGen, BlobKey: posterKey,
	}, time.Hour)
	if err != nil {
		t.Fatalf("MintScopedBlobTicket: %v", err)
	}
	subT1, _, err := mpSvc.MintAssetTicket(ticket.Claims{
		UserID: user.ID, SessionID: sessID, AssetID: assetID, PolicyVersion: user.PolicyVersion, AuthGen: user.AuthGen,
		AllowedPrefix: fmt.Sprintf("/emby/videos/%s/%s/subtitles/2/", itemHex, assetHex),
	}, time.Hour)
	if err != nil {
		t.Fatalf("MintAssetTicket(sub): %v", err)
	}
	bifT1, _, err := mpSvc.MintAssetTicket(ticket.Claims{
		UserID: user.ID, SessionID: sessID, AssetID: assetID, PolicyVersion: user.PolicyVersion, AuthGen: user.AuthGen,
		AllowedPrefix: "/emby/videos/",
	}, time.Hour)
	if err != nil {
		t.Fatalf("MintAssetTicket(bif): %v", err)
	}

	getUserBefore := idRepo.getUserCalls.Load()

	// 1. Repeated ticketed image, subtitle (including startPosTicks offset), and BIF requests execute ZERO GetUser calls.
	for i := 0; i < 3; i++ {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/emby/Items/%s/Images/Primary?tag=%s&ticket=%s", itemHex, posterKey, posterB1), nil))
		if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), posterBytes) {
			t.Fatalf("image[%d] status=%d len=%d", i, rec.Code, rec.Body.Len())
		}
	}

	subGetsBefore := blobStore.getCalls.Load()
	for i := 0; i < 3; i++ {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/emby/Videos/%s/%s/Subtitles/2/Stream.vtt?ticket=%s", itemHex, assetHex, subT1), nil))
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "00:00:10.000 --> 00:00:12.000") {
			t.Fatalf("subtitle[%d] status=%d body=%q", i, rec.Code, rec.Body.String())
		}
	}
	// Shifted subtitle (5s = 50_000_000 ticks) reuses cached base conversion without reopening blob!
	shiftRec := httptest.NewRecorder()
	h.ServeHTTP(shiftRec, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/emby/Videos/%s/%s/Subtitles/2/50000000/Stream.vtt?ticket=%s", itemHex, assetHex, subT1), nil))
	if shiftRec.Code != http.StatusOK || !strings.Contains(shiftRec.Body.String(), "00:00:05.000 --> 00:00:07.000") {
		t.Fatalf("shifted subtitle status=%d body=%q", shiftRec.Code, shiftRec.Body.String())
	}
	if subGets := blobStore.getCalls.Load() - subGetsBefore; subGets != 1 {
		t.Fatalf("subtitle blob Get calls across 4 requests = %d, want 1 (cached in mediaplane segcache)", subGets)
	}

	bifRec := httptest.NewRecorder()
	h.ServeHTTP(bifRec, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/emby/Videos/%s/Trickplay/320/0.bif?ticket=%s", itemHex, bifT1), nil))
	if bifRec.Code != http.StatusOK || !bytes.Equal(bifRec.Body.Bytes(), bifBytes) {
		t.Fatalf("bif status=%d len=%d", bifRec.Code, bifRec.Body.Len())
	}

	if delta := idRepo.getUserCalls.Load() - getUserBefore; delta != 0 {
		t.Fatalf("ticketed image/subtitle/BIF requests executed %d identity.GetUser calls, want 0", delta)
	}
	if catRepo.seenAllLibs.Load() {
		t.Fatal("ticketed requests must never bypass library RBAC via AllLibraries: true")
	}

	// 2. Policy bump and user disable immediately revoke existing tickets via RevocationCache with ZERO GetUser calls.
	getUserBeforeRevoke := idRepo.getUserCalls.Load()
	idSvc.RevocationCache().ApplyUserAuthState(identity.UserAuthState{
		UserID:        user.ID,
		AuthGen:       user.AuthGen + 1,
		PolicyVersion: user.PolicyVersion + 1,
	})
	revRec := httptest.NewRecorder()
	h.ServeHTTP(revRec, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/emby/Items/%s/Images/Primary?tag=%s&ticket=%s", itemHex, posterKey, posterB1), nil))
	if revRec.Code != http.StatusUnauthorized {
		t.Fatalf("stale policy ticket status = %d, want 401", revRec.Code)
	}
	idSvc.RevocationCache().ApplyUserAuthState(identity.UserAuthState{
		UserID:        user.ID,
		AuthGen:       user.AuthGen + 2,
		PolicyVersion: user.PolicyVersion + 1,
		Disabled:      true,
	})
	disRec := httptest.NewRecorder()
	h.ServeHTTP(disRec, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/emby/Videos/%s/%s/Subtitles/2/Stream.vtt?ticket=%s", itemHex, assetHex, subT1), nil))
	if disRec.Code != http.StatusUnauthorized {
		t.Fatalf("disabled user ticket status = %d, want 401", disRec.Code)
	}
	if delta := idRepo.getUserCalls.Load() - getUserBeforeRevoke; delta != 0 {
		t.Fatalf("revocation checks executed %d identity.GetUser calls, want 0", delta)
	}
}

func TestEmbyPlaybackInfoProbeAndSameSessionConcurrency(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1_730_000_000, 0).UTC()
	clock := func() time.Time { return now }

	const (
		itemAID  int64 = 301
		itemBID  int64 = 302
		assetAID int64 = 6001
		assetBID int64 = 6002
	)
	mkDetail := func(itemID, assetID int64, title string) *catalog.ItemDetail {
		return &catalog.ItemDetail{
			ItemSummary: catalog.ItemSummary{ID: itemID, LibraryID: 3, Kind: catalog.KindMovie, Title: title, SortTitle: title, DurationMS: 120_000},
			Versions: []catalog.MediaVersion{{
				ID: itemID * 10, ItemID: itemID, Label: "1080p", IsDefault: true,
				Assets: []catalog.MediaAsset{{
					ID: assetID, VersionID: itemID * 10, LibraryID: 3, RelPath: "Movies/" + title + ".mp4", FileSize: 4096,
					Container: "mp4", DurationMS: 120_000, MediaRevision: 1, Status: "active",
					Streams: []catalog.MediaStream{
						{AssetID: assetID, Kind: "video", StreamIndex: 0, Codec: "h264", Width: 1920, Height: 1080, BitDepth: 8},
						{AssetID: assetID, Kind: "audio", StreamIndex: 1, Codec: "aac", Channels: 2, Language: "eng", IsDefault: true},
					},
				}},
			}},
		}
	}
	catSvc := catalog.NewService(&deliveryDetailRepo{
		details: map[int64]*catalog.ItemDetail{
			itemAID: mkDetail(itemAID, assetAID, "MovieA"),
			itemBID: mkDetail(itemBID, assetBID, "MovieB"),
		},
	})
	_ = ctx

	user := identity.User{
		ID:                42,
		Username:          "solo",
		Role:              identity.RoleUser,
		AllowedLibraries:  []int64{3},
		MaxActiveSessions: 1,
		AllowTranscode:    true,
	}
	dev1 := identity.Principal{User: user, SessionID: 1001, ClientName: "Infuse", DeviceID: "dev-1"}
	dev2 := identity.Principal{User: user, SessionID: 1002, ClientName: "AppleTV", DeviceID: "dev-2"}

	psSvc := playstate.NewService(nil, playstate.Config{NodeID: "emby-f9c"})
	signer, err := ticket.NewSigner(ticket.KeyRing{
		ActiveEpoch: 1,
		Keys:        map[uint32][]byte{1: bytes.Repeat([]byte("e"), 32)},
	})
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	memBackend, err := storage.NewMemoryBackendFromMap(map[string][]byte{
		"Movies/MovieA.mp4": bytes.Repeat([]byte("A"), 256),
		"Movies/MovieB.mp4": bytes.Repeat([]byte("B"), 256),
	})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	assetResolver := &embyStatelessDirectResolver{
		backend: memBackend,
		metas: map[int64]mediaplane.AssetMeta{
			assetAID: {AssetID: assetAID, LibraryID: 3, RelPath: "Movies/MovieA.mp4", FileSize: 256, Container: "mp4", DurationMS: 120_000, MediaRevision: 1},
			assetBID: {AssetID: assetBID, LibraryID: 3, RelPath: "Movies/MovieB.mp4", FileSize: 256, Container: "mp4", DurationMS: 120_000, MediaRevision: 1},
		},
	}
	mpSvc, err := mediaplane.NewService(mediaplane.Config{Signer: signer, Assets: assetResolver, Now: clock})
	if err != nil {
		t.Fatalf("mediaplane.NewService: %v", err)
	}
	t.Cleanup(func() { _ = mpSvc.Close() })

	adapter := NewAdapter(Config{
		Catalog:    catSvc,
		Playstate:  psSvc,
		MediaPlane: mpSvc,
		Now:        clock,
	})
	t.Cleanup(func() { _ = adapter.Close() })

	callPlaybackInfo := func(itemHex, rawQuery string, p identity.Principal, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		target := "/emby/Items/" + itemHex + "/PlaybackInfo"
		if rawQuery != "" {
			target += "?" + rawQuery
		}
		req := httptest.NewRequest(http.MethodPost, target, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.SetPathValue("itemId", itemHex)
		req = req.WithContext(withPrincipal(req.Context(), p))
		adapter.handlePlaybackInfo(rec, req)
		return rec
	}

	callPlaying := func(p identity.Principal, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/emby/Sessions/Playing", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(withPrincipal(req.Context(), p))
		adapter.handlePlaybackHeartbeat(rec, req)
		return rec
	}

	itemAHex := EncodeHex32(itemAID)
	itemBHex := EncodeHex32(itemBID)

	// 1. Explicit IsPlayback=false detail-page probe consumes 0 concurrency slots
	//    and MUST NOT mint live media tickets or populate DirectStreamUrl/TranscodingUrl.
	recProbe := callPlaybackInfo(itemAHex, "IsPlayback=false", dev1, `{}`)
	if recProbe.Code != http.StatusOK {
		t.Fatalf("IsPlayback=false probe status=%d, want 200 (body=%s)", recProbe.Code, recProbe.Body.String())
	}
	if got := psSvc.ActiveCountForUser(user.ID, now); got != 0 {
		t.Fatalf("IsPlayback=false consumed %d slots, want 0", got)
	}
	var pbProbe playbackInfoResponse
	if err := json.Unmarshal(recProbe.Body.Bytes(), &pbProbe); err != nil {
		t.Fatalf("decode pbProbe: %v", err)
	}
	if len(pbProbe.MediaSources) != 1 || !pbProbe.MediaSources[0].SupportsDirectPlay {
		t.Fatalf("IsPlayback=false must still return stream capability metadata: %+v", pbProbe)
	}
	if pbProbe.MediaSources[0].DirectStreamURL != "" || pbProbe.MediaSources[0].TranscodingURL != "" {
		t.Fatalf("IsPlayback=false must NOT populate DirectStreamUrl/TranscodingUrl: %+v", pbProbe.MediaSources[0])
	}
	if strings.Contains(recProbe.Body.String(), "ticket=") {
		t.Fatalf("IsPlayback=false must NOT emit live tickets: %s", recProbe.Body.String())
	}

	// 2. Repeated PlaybackInfo calls from dev-1 across items & track re-probes
	// release superseded unpresented probes instead of returning 429.
	for _, target := range []string{itemAHex, itemBHex, itemAHex} {
		if rec := callPlaybackInfo(target, "", dev1, `{}`); rec.Code != http.StatusOK {
			t.Fatalf("same-session PlaybackInfo(%s) status=%d, want 200 (body=%s)", target, rec.Code, rec.Body.String())
		}
	}
	if got := psSvc.ActiveCountForUser(user.ID, now); got != 1 {
		t.Fatalf("active count after same-session re-probes = %d, want 1", got)
	}

	// 3. Start playing on dev-1, then re-probe same item -> renegotiates existing PlaySessionId (200 OK).
	recPlayStart := callPlaybackInfo(itemAHex, "", dev1, `{}`)
	if recPlayStart.Code != http.StatusOK {
		t.Fatalf("PlaybackInfo before play status=%d, want 200", recPlayStart.Code)
	}
	var pbStart playbackInfoResponse
	if err := json.Unmarshal(recPlayStart.Body.Bytes(), &pbStart); err != nil {
		t.Fatalf("decode pbStart: %v", err)
	}
	if len(pbStart.MediaSources) != 1 || !strings.Contains(pbStart.MediaSources[0].DirectStreamURL, "ticket=") {
		t.Fatalf("non-probe PlaybackInfo must populate signed DirectStreamUrl: %+v", pbStart.MediaSources)
	}
	if rec := callPlaying(dev1, fmt.Sprintf(`{"ItemId":%q,"PlaySessionId":%q,"PlayMethod":"DirectPlay"}`, itemAHex, pbStart.PlaySessionID)); rec.Code != http.StatusNoContent {
		t.Fatalf("Sessions/Playing status=%d, want 204 (body=%s)", rec.Code, rec.Body.String())
	}
	recReneg := callPlaybackInfo(itemAHex, "", dev1, `{}`)
	if recReneg.Code != http.StatusOK {
		t.Fatalf("mid-playback renegotiation PlaybackInfo status=%d, want 200 (body=%s)", recReneg.Code, recReneg.Body.String())
	}
	var pbReneg playbackInfoResponse
	if err := json.Unmarshal(recReneg.Body.Bytes(), &pbReneg); err != nil {
		t.Fatalf("decode pbReneg: %v", err)
	}
	if pbReneg.PlaySessionID != pbStart.PlaySessionID {
		t.Fatalf("renegotiated PlaySessionID = %q, want reused %q", pbReneg.PlaySessionID, pbStart.PlaySessionID)
	}

	// 4. Different device (dev-2) is still strictly blocked with 429 + Retry-After.
	recOther := callPlaybackInfo(itemAHex, "", dev2, `{}`)
	if recOther.Code != http.StatusTooManyRequests || recOther.Header().Get("Retry-After") == "" {
		t.Fatalf("second-device PlaybackInfo status=%d retry=%q, want 429", recOther.Code, recOther.Header().Get("Retry-After"))
	}

	// 5. Direct stream endpoints (/Videos/{id}/stream, /original, /Audio/{id}/stream)
	//    must ALSO enforce MaxActiveSessions against dev-2 while allowing dev-1.
	for _, tc := range []struct {
		streamFile string
		isAudio    bool
	}{
		{"stream.mp4", false},
		{"original.mp4", false},
		{"stream", true},
	} {
		req2 := httptest.NewRequest(http.MethodGet, "/emby/Videos/"+itemAHex+"/"+tc.streamFile+"?Static=true", nil)
		req2.SetPathValue("itemId", itemAHex)
		req2.SetPathValue("streamFile", tc.streamFile)
		req2 = req2.WithContext(withPrincipal(req2.Context(), dev2))
		rec2 := httptest.NewRecorder()
		adapter.serveDirectStream(rec2, req2, tc.isAudio)
		if rec2.Code != http.StatusTooManyRequests || rec2.Header().Get("Retry-After") == "" {
			t.Fatalf("dev-2 serveDirectStream(%s, audio=%v) status=%d retry=%q, want 429", tc.streamFile, tc.isAudio, rec2.Code, rec2.Header().Get("Retry-After"))
		}
	}

	// dev-1 already holds the active slot for itemA -> direct stream for itemA succeeds and keeps dev-1's slot intact,
	// while streaming a DIFFERENT item (itemB) on the same login session must still hit 429 MaxActiveSessions!
	req1Other := httptest.NewRequest(http.MethodGet, "/emby/Videos/"+itemBHex+"/stream.mp4?Static=true", nil)
	req1Other.SetPathValue("itemId", itemBHex)
	req1Other.SetPathValue("streamFile", "stream.mp4")
	req1Other = req1Other.WithContext(withPrincipal(req1Other.Context(), dev1))
	rec1Other := httptest.NewRecorder()
	adapter.serveDirectStream(rec1Other, req1Other, false)
	if rec1Other.Code != http.StatusTooManyRequests || rec1Other.Header().Get("Retry-After") == "" {
		t.Fatalf("dev-1 serveDirectStream(different itemB) status=%d retry=%q, want 429", rec1Other.Code, rec1Other.Header().Get("Retry-After"))
	}

	req1 := httptest.NewRequest(http.MethodGet, "/emby/Videos/"+itemAHex+"/stream.mp4?Static=true", nil)
	req1.SetPathValue("itemId", itemAHex)
	req1.SetPathValue("streamFile", "stream.mp4")
	req1 = req1.WithContext(withPrincipal(req1.Context(), dev1))
	rec1 := httptest.NewRecorder()
	adapter.serveDirectStream(rec1, req1, false)
	if rec1.Code != http.StatusOK || rec1.Body.Len() != 256 {
		t.Fatalf("dev-1 serveDirectStream status=%d len=%d, want 200 len=256", rec1.Code, rec1.Body.Len())
	}
	if got := psSvc.ActiveCountForUser(user.ID, now); got != 1 {
		t.Fatalf("dev-1 direct stream must preserve existing active slot, got count=%d", got)
	}

	// Once dev-1's slot is released, standalone dev-2 direct stream succeeds and releases its ephemeral slot on completion.
	psSvc.ClearActiveStreamsByAuthSession(ctx, dev1.SessionID)
	req2OK := httptest.NewRequest(http.MethodGet, "/emby/Videos/"+itemAHex+"/original.mp4?Static=true", nil)
	req2OK.SetPathValue("itemId", itemAHex)
	req2OK.SetPathValue("streamFile", "original.mp4")
	req2OK = req2OK.WithContext(withPrincipal(req2OK.Context(), dev2))
	rec2OK := httptest.NewRecorder()
	adapter.serveDirectStream(rec2OK, req2OK, false)
	if rec2OK.Code != http.StatusOK || rec2OK.Body.Len() != 256 {
		t.Fatalf("dev-2 standalone direct stream status=%d len=%d, want 200 len=256", rec2OK.Code, rec2OK.Body.Len())
	}
	if got := psSvc.ActiveCountForUser(user.ID, now); got != 0 {
		t.Fatalf("standalone direct stream leaked ephemeral concurrency slot: count=%d, want 0", got)
	}
}

type embyStatelessDirectResolver struct {
	backend storage.Backend
	metas   map[int64]mediaplane.AssetMeta
}

func (r *embyStatelessDirectResolver) ResolveAsset(_ context.Context, assetID int64) (mediaplane.AssetMeta, storage.Backend, error) {
	m, ok := r.metas[assetID]
	if !ok {
		return mediaplane.AssetMeta{}, nil, mediaplane.ErrAssetNotFound
	}
	return m, r.backend, nil
}

func (r *embyStatelessDirectResolver) ResolveDirectMeta(_ context.Context, assetID int64) (mediaplane.AssetMeta, error) {
	m, ok := r.metas[assetID]
	if !ok {
		return mediaplane.AssetMeta{}, mediaplane.ErrAssetNotFound
	}
	return m, nil
}

func (r *embyStatelessDirectResolver) BackendForURI(string) (storage.Backend, error) {
	return r.backend, nil
}

func (r *embyStatelessDirectResolver) BackendForLibrary(context.Context, int64) (storage.Backend, error) {
	return r.backend, nil
}

type memEmbyAuthRepo struct {
	identity.Repository
	mu         sync.Mutex
	nextUserID int64
	nextSessID int64
	users      map[int64]identity.User
	sessions   map[string]identity.Session
	getUserErr error
}

func newMemEmbyAuthRepo() *memEmbyAuthRepo {
	return &memEmbyAuthRepo{
		users:    make(map[int64]identity.User),
		sessions: make(map[string]identity.Session),
	}
}

func (r *memEmbyAuthRepo) CreateUser(_ context.Context, u identity.User) (identity.User, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.nextUserID++
	u.ID = r.nextUserID
	r.users[u.ID] = u.Clone()
	return u.Clone(), nil
}

func (r *memEmbyAuthRepo) GetUser(_ context.Context, id int64) (identity.User, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.getUserErr != nil {
		return identity.User{}, r.getUserErr
	}
	u, ok := r.users[id]
	if !ok {
		return identity.User{}, identity.ErrNotFound
	}
	return u.Clone(), nil
}

func (r *memEmbyAuthRepo) GetUserByUsername(_ context.Context, username string) (identity.User, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, u := range r.users {
		if u.Username == username {
			return u.Clone(), nil
		}
	}
	return identity.User{}, identity.ErrNotFound
}

func (r *memEmbyAuthRepo) CreateSession(_ context.Context, s identity.Session, tokenHash []byte) (identity.Session, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if s.ExpectedAuthGen > 0 {
		u, ok := r.users[s.UserID]
		if !ok {
			return identity.Session{}, identity.ErrUnauthorized
		}
		if u.Disabled {
			return identity.Session{}, identity.ErrDisabled
		}
		if u.AuthGen != s.ExpectedAuthGen {
			return identity.Session{}, identity.ErrUnauthorized
		}
	}
	r.nextSessID++
	s.ID = r.nextSessID
	r.sessions[string(tokenHash)] = s
	return s, nil
}

func (r *memEmbyAuthRepo) GetSessionByTokenHash(_ context.Context, tokenHash []byte) (identity.Session, identity.User, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s, ok := r.sessions[string(tokenHash)]
	if !ok {
		return identity.Session{}, identity.User{}, identity.ErrNotFound
	}
	u, ok := r.users[s.UserID]
	if !ok {
		return identity.Session{}, identity.User{}, identity.ErrNotFound
	}
	return s, u.Clone(), nil
}

func (r *memEmbyAuthRepo) TouchSession(_ context.Context, _ int64, _ time.Time) error { return nil }

func (r *memEmbyAuthRepo) RevokeSession(_ context.Context, sessionID int64, revokedAt time.Time) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for k, s := range r.sessions {
		if s.ID == sessionID {
			t := revokedAt
			s.RevokedAt = &t
			r.sessions[k] = s
			return s.UserID, nil
		}
	}
	return 0, identity.ErrNotFound
}

type memEmbyColRepo struct {
	mu      sync.Mutex
	nextID  int64
	details map[int64]collections.CollectionDetail
}

func newMemEmbyColRepo() *memEmbyColRepo {
	return &memEmbyColRepo{details: make(map[int64]collections.CollectionDetail)}
}

func (r *memEmbyColRepo) Create(_ context.Context, col collections.Collection, itemIDs []int64) (collections.Collection, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.nextID++
	col.ID = r.nextID
	entries := make([]collections.Entry, len(itemIDs))
	for i, id := range itemIDs {
		entries[i] = collections.Entry{CollectionID: col.ID, ItemID: id, Position: i, AddedAt: col.CreatedAt}
	}
	r.details[col.ID] = collections.CollectionDetail{Collection: col, Entries: entries}
	return col, nil
}

func (r *memEmbyColRepo) GetDetail(_ context.Context, id int64) (collections.CollectionDetail, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	d, ok := r.details[id]
	if !ok {
		return collections.CollectionDetail{}, collections.ErrNotFound
	}
	return d, nil
}

func (r *memEmbyColRepo) ListAccessible(_ context.Context, _ collections.Actor, _ collections.ListFilter) ([]collections.Collection, int, error) {
	return nil, 0, nil
}
func (r *memEmbyColRepo) Update(_ context.Context, col collections.Collection) (collections.Collection, error) {
	return col, nil
}
func (r *memEmbyColRepo) Delete(_ context.Context, _ int64) error { return nil }
func (r *memEmbyColRepo) AddItems(_ context.Context, id int64, _ []int64, _ time.Time) (collections.CollectionDetail, error) {
	return r.GetDetail(context.Background(), id)
}
func (r *memEmbyColRepo) RemoveItems(_ context.Context, id int64, _ []int64, _ time.Time) (collections.CollectionDetail, error) {
	return r.GetDetail(context.Background(), id)
}
func (r *memEmbyColRepo) ReorderItems(_ context.Context, id int64, _ []int64, _ time.Time) (collections.CollectionDetail, error) {
	return r.GetDetail(context.Background(), id)
}
func (r *memEmbyColRepo) SetShare(_ context.Context, _, _ int64, _ bool, _ time.Time) error { return nil }
func (r *memEmbyColRepo) RemoveShare(_ context.Context, _, _ int64, _ time.Time) error      { return nil }

type errBatchCatalogRepo struct {
	catalog.UnimplementedRepository
	err                 error
	lastHomeLatestLimit int
}

func (e *errBatchCatalogRepo) ListLibraries(context.Context) ([]catalog.LibraryView, error) {
	return []catalog.LibraryView{{ID: 1, Name: "Movies", Kind: catalog.LibraryKindMovie}}, nil
}

func (e *errBatchCatalogRepo) QueryHomeLatest(_ context.Context, _ catalog.UserAccess, _ []int64, limit int) ([]catalog.ItemSummary, error) {
	e.lastHomeLatestLimit = limit
	return nil, nil
}

func (e *errBatchCatalogRepo) QueryItemSummary(context.Context, catalog.UserAccess, int64) (catalog.ItemSummary, error) {
	return catalog.ItemSummary{}, catalog.ErrNotFound
}

func (e *errBatchCatalogRepo) QueryItemSummaries(context.Context, catalog.UserAccess, []int64) (map[int64]catalog.ItemSummary, error) {
	return nil, e.err
}

func makeSmallPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 16, 16))
	for y := 0; y < 16; y++ {
		for x := 0; x < 16; x++ {
			img.Set(x, y, color.RGBA{R: 10, G: 120, B: 220, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

func TestEmbyPaginationClampingAndIdsCap(t *testing.T) {
	start, limit := parsePageParams(url.Values{
		"StartIndex": {"999999999"},
		"Limit":      {"999999"},
	}, 50)
	if start != maxEmbyStartIndex || limit != maxEmbyPageLimit {
		t.Fatalf("parsePageParams clamped = (%d, %d), want (%d, %d)", start, limit, maxEmbyStartIndex, maxEmbyPageLimit)
	}

	startNeg, limitZero := parsePageParams(url.Values{
		"StartIndex": {"-5"},
		"Limit":      {"0"},
	}, 25)
	if startNeg != 0 || limitZero != 25 {
		t.Fatalf("parsePageParams defaults = (%d, %d), want (0, 25)", startNeg, limitZero)
	}

	// Ids filter > 500 rejected.
	ids := make([]string, maxEmbyIDsFilter+1)
	for i := range ids {
		ids[i] = fmt.Sprintf("%d", i+1)
	}
	req := httptest.NewRequest(http.MethodGet, "/emby/Items?Ids="+strings.Join(ids, ","), nil)
	if _, err := parseItemListFilter(req); err == nil {
		t.Fatal("expected parseItemListFilter to reject >500 Ids")
	}
}

func TestEmbyCollectionImageErrorPropagationSessionsAndAuthGuards(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	clock := func() time.Time { return now }

	authRepo := newMemEmbyAuthRepo()
	idSvc := identity.NewService(authRepo, identity.WithBcryptCost(bcrypt.MinCost), identity.WithClock(clock))
	defer idSvc.Close()

	adminUser, _ := idSvc.CreateUser(ctx, identity.CreateUserInput{Username: "admin", Password: "secret", Role: identity.RoleAdmin})
	aliceUser, _ := idSvc.CreateUser(ctx, identity.CreateUserInput{Username: "alice", Password: "secret", Role: identity.RoleUser, AllowedLibraries: []int64{1}})
	bobUser, _ := idSvc.CreateUser(ctx, identity.CreateUserInput{Username: "bob", Password: "secret", Role: identity.RoleUser, AllowedLibraries: []int64{1}})

	adminTok, adminP, _ := idSvc.Authenticate(ctx, "admin", "secret", "AdminApp", "dev-admin", "emby", time.Hour)
	aliceTok, aliceP1, _ := idSvc.Authenticate(ctx, "alice", "secret", "AppleTV", "dev-atv", "emby", time.Hour)
	_, aliceP2, _ := idSvc.Authenticate(ctx, "alice", "secret", "iPhone", "dev-ios", "emby", time.Hour)
	bobTok, _, _ := idSvc.Authenticate(ctx, "bob", "secret", "BobApp", "dev-bob", "emby", time.Hour)

	blobStore := blob.NewMemoryStore()
	posterKey, _, err := blobStore.Put(ctx, bytes.NewReader(makeSmallPNG(t)))
	if err != nil {
		t.Fatalf("put poster blob: %v", err)
	}
	signer, _ := ticket.NewSigner(ticket.KeyRing{ActiveEpoch: 1, Keys: map[uint32][]byte{1: bytes.Repeat([]byte("m"), 32)}})
	mpSvc, err := mediaplane.NewService(mediaplane.Config{Signer: signer, CustomBlobs: blobStore, Now: clock})
	if err != nil {
		t.Fatalf("mediaplane.NewService: %v", err)
	}
	defer func() { _ = mpSvc.Close() }()

	colSvc := collections.NewService(newMemEmbyColRepo())
	col, err := colSvc.Create(ctx, collections.Actor{UserID: aliceUser.ID}, collections.CreateInput{
		Kind:          collections.KindBoxSet,
		Visibility:    collections.VisibilityPrivate,
		Title:         "Alice BoxSet",
		PosterBlobKey: posterKey,
		ItemIDs:       []int64{101},
	})
	if err != nil {
		t.Fatalf("create collection: %v", err)
	}
	colHex := encodeEmbyCollectionID(col.ID)

	psSvc := playstate.NewService(nil, playstate.Config{NodeID: "emby-sessions"})
	_, _ = psSvc.AdmitPlayback(ctx, playstate.AdmitPlaybackRequest{
		PlaybackID: 5001, AuthSessionID: aliceP1.SessionID, UserID: aliceUser.ID, ItemID: 101, AssetID: 1001, Tier: "direct_play", Now: now,
	})
	_ = psSvc.ReportPlaybackProgress(ctx, playstate.PlaybackProgressReport{
		PlaybackID: 5001, AuthSessionID: aliceP1.SessionID, UserID: aliceUser.ID, ItemID: 101, Presented: true, PositionMS: 1000, Now: now,
	})
	_, _ = psSvc.AdmitPlayback(ctx, playstate.AdmitPlaybackRequest{
		PlaybackID: 5002, AuthSessionID: aliceP2.SessionID, UserID: aliceUser.ID, ItemID: 102, AssetID: 1002, Tier: "direct_play", Now: now,
	})
	_ = psSvc.ReportPlaybackProgress(ctx, playstate.PlaybackProgressReport{
		PlaybackID: 5002, AuthSessionID: aliceP2.SessionID, UserID: aliceUser.ID, ItemID: 102, Presented: true, PositionMS: 2000, Now: now,
	})

	catErrRepo := &errBatchCatalogRepo{err: errors.New("pg: query summaries broken")}
	catErrSvc := catalog.NewService(catErrRepo)
	adapter := NewAdapter(Config{
		Identity:    idSvc,
		Catalog:     catErrSvc,
		Collections: colSvc,
		Playstate:   psSvc,
		MediaPlane:  mpSvc,
		Now:         clock,
	})
	defer func() { _ = adapter.Close() }()
	h := adapter.Handler()

	// 1. Collection poster image works for owner (200), forbidden for bob (403), 404 for unsupported type.
	reqImg := httptest.NewRequest(http.MethodGet, "/emby/Items/"+colHex+"/Images/Primary", nil)
	reqImg.Header.Set("X-Emby-Token", aliceTok)
	recImg := httptest.NewRecorder()
	h.ServeHTTP(recImg, reqImg)
	if recImg.Code != http.StatusOK || !strings.HasPrefix(recImg.Header().Get("Content-Type"), "image/") || recImg.Body.Len() == 0 {
		t.Fatalf("collection poster GET status=%d ct=%q len=%d body=%s", recImg.Code, recImg.Header().Get("Content-Type"), recImg.Body.Len(), recImg.Body.String())
	}

	reqBobImg := httptest.NewRequest(http.MethodGet, "/emby/Items/"+colHex+"/Images/Primary", nil)
	reqBobImg.Header.Set("X-Emby-Token", bobTok)
	recBobImg := httptest.NewRecorder()
	h.ServeHTTP(recBobImg, reqBobImg)
	if recBobImg.Code != http.StatusForbidden {
		t.Fatalf("bob private collection poster status=%d, want 403", recBobImg.Code)
	}

	reqBadType := httptest.NewRequest(http.MethodGet, "/emby/Items/"+colHex+"/Images/Backdrop", nil)
	reqBadType.Header.Set("X-Emby-Token", aliceTok)
	recBadType := httptest.NewRecorder()
	h.ServeHTTP(recBadType, reqBadType)
	if recBadType.Code != http.StatusNotFound {
		t.Fatalf("collection unsupported image type status=%d, want 404", recBadType.Code)
	}

	// 2. Collection hydration DB error returns 500 instead of 200 OK with empty items.
	reqChildren := httptest.NewRequest(http.MethodGet, "/emby/Users/"+EncodeHex32(aliceUser.ID)+"/Items?ParentId="+colHex, nil)
	reqChildren.Header.Set("X-Emby-Token", aliceTok)
	recChildren := httptest.NewRecorder()
	h.ServeHTTP(recChildren, reqChildren)
	if recChildren.Code != http.StatusInternalServerError {
		t.Fatalf("collection hydration DB error status=%d, want 500 (body=%s)", recChildren.Code, recChildren.Body.String())
	}

	// 3. GET /emby/Sessions matches SessionID (not UserID) so sibling device doesn't inherit caller's Client/DeviceID.
	reqSess := httptest.NewRequest(http.MethodGet, "/emby/Sessions", nil)
	reqSess.Header.Set("X-Emby-Token", aliceTok)
	recSess := httptest.NewRecorder()
	h.ServeHTTP(recSess, reqSess)
	if recSess.Code != http.StatusOK {
		t.Fatalf("GET /emby/Sessions status=%d body=%s", recSess.Code, recSess.Body.String())
	}
	var sessions []sessionInfoDto
	if err := json.Unmarshal(recSess.Body.Bytes(), &sessions); err != nil {
		t.Fatalf("decode sessions: %v", err)
	}
	if len(sessions) != 2 {
		t.Fatalf("sessions len = %d, want 2", len(sessions))
	}
	sess1Hex := EncodeHex32(aliceP1.SessionID)
	sess2Hex := EncodeHex32(aliceP2.SessionID)
	for _, s := range sessions {
		if s.ID == sess1Hex {
			if s.Client != "AppleTV" || s.DeviceID != "dev-atv" {
				t.Fatalf("caller session missing Client/DeviceID: %+v", s)
			}
		} else if s.ID == sess2Hex {
			if s.Client != "" || s.DeviceID != "" {
				t.Fatalf("sibling session must NOT inherit caller's Client/DeviceID: %+v", s)
			}
		}
	}

	// 4. resolveUserAccess returns 404 (missing user) and 500 (DB error) instead of admin AllLibraries fallback.
	_, _, st404, _ := adapter.resolveUserAccess(ctx, adminP, EncodeHex32(99999))
	if st404 != http.StatusNotFound {
		t.Fatalf("admin resolveUserAccess(missing user) status=%d, want 404", st404)
	}
	authRepo.getUserErr = errors.New("pg: transient error")
	_, _, st500, _ := adapter.resolveUserAccess(ctx, adminP, EncodeHex32(bobUser.ID))
	if st500 != http.StatusInternalServerError {
		t.Fatalf("admin resolveUserAccess(db error) status=%d, want 500", st500)
	}
	authRepo.getUserErr = nil
	_ = adminUser
	_ = adminTok

	// 5. authorizeEmbyMediaRequest guards nil mediaPlane without panicking (503).
	nilMPAdapter := NewAdapter(Config{Identity: idSvc, Now: clock})
	defer func() { _ = nilMPAdapter.Close() }()
	for _, q := range []string{"ticket=b1.fake&tag=abc", "ticket=t1.fake"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/emby/Items/1/Images/Primary?"+q, nil)
		_, ok := nilMPAdapter.authorizeEmbyMediaRequest(rec, req, embyMediaAuthOptions{AllowBlobTicket: true})
		if ok || rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("nil mediaPlane authorize(%s) = (ok=%v, status=%d), want (false, 503)", q, ok, rec.Code)
		}
	}

	// 6. Filtered /Items/Latest keeps fetchLimit <= 100 when limit <= 100 so homeCache is hit.
	for _, tc := range []struct {
		limit int
		want  int
	}{
		{16, 64},
		{25, 100},
		{40, 0}, // Cache hit on the limit=100 homeCache entry populated by Limit=25!
	} {
		catErrRepo.lastHomeLatestLimit = 0
		reqLatest := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/emby/Users/%s/Items/Latest?IncludeItemTypes=Movie&Limit=%d", EncodeHex32(aliceUser.ID), tc.limit), nil)
		reqLatest.Header.Set("X-Emby-Token", aliceTok)
		recLatest := httptest.NewRecorder()
		h.ServeHTTP(recLatest, reqLatest)
		if recLatest.Code != http.StatusOK {
			t.Fatalf("Latest Limit=%d status=%d, want 200 (body=%s)", tc.limit, recLatest.Code, recLatest.Body.String())
		}
		if catErrRepo.lastHomeLatestLimit != tc.want {
			t.Fatalf("Latest Limit=%d fetchLimit=%d, want %d", tc.limit, catErrRepo.lastHomeLatestLimit, tc.want)
		}
	}
}

func TestEmbyWebSocketLimitsRevocationAndExpiry(t *testing.T) {
	ctx := context.Background()
	nowFn := func() time.Time { return time.Now().UTC() }

	authRepo := newMemEmbyAuthRepo()
	idSvc := identity.NewService(authRepo, identity.WithBcryptCost(bcrypt.MinCost), identity.WithClock(nowFn))
	defer idSvc.Close()

	_, _ = idSvc.CreateUser(ctx, identity.CreateUserInput{Username: "alice", Password: "secret", Role: identity.RoleUser})
	tok1, p1, err := idSvc.Authenticate(ctx, "alice", "secret", "Emby1", "dev-1", "emby", time.Hour)
	if err != nil {
		t.Fatalf("auth 1: %v", err)
	}
	tok2, _, err := idSvc.Authenticate(ctx, "alice", "secret", "Emby2", "dev-2", "emby", time.Hour)
	if err != nil {
		t.Fatalf("auth 2: %v", err)
	}

	adapter := NewAdapter(Config{Identity: idSvc, Now: nowFn})
	defer func() { _ = adapter.Close() }()

	srv := httptest.NewServer(adapter.Handler())
	defer srv.Close()
	wsBase := "ws" + strings.TrimPrefix(srv.URL, "http")

	dial := func(tok string) (*websocket.Conn, *http.Response, error) {
		dCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		return websocket.Dial(dCtx, wsBase+"/embywebsocket", &websocket.DialOptions{
			HTTPHeader: http.Header{"X-Emby-Token": []string{tok}},
		})
	}

	// 1. Revoking session 1 tears down session 1's WebSocket via OnRevocation while session 2 stays open.
	c1, _, err := dial(tok1)
	if err != nil {
		t.Fatalf("dial c1: %v", err)
	}
	defer func() { _ = c1.CloseNow() }()
	c2, _, err := dial(tok2)
	if err != nil {
		t.Fatalf("dial c2: %v", err)
	}
	defer func() { _ = c2.CloseNow() }()

	c1Closed := make(chan error, 1)
	go func() {
		_, _, rErr := c1.Read(ctx)
		c1Closed <- rErr
	}()

	if err := idSvc.RevokeSession(ctx, p1.SessionID); err != nil {
		t.Fatalf("RevokeSession: %v", err)
	}
	select {
	case <-c1Closed:
	case <-time.After(2 * time.Second):
		t.Fatal("expected c1 WebSocket to close immediately on session revocation")
	}

	// Session 2 still responds to KeepAlive.
	kaCtx, kaCancel := context.WithTimeout(ctx, 2*time.Second)
	defer kaCancel()
	if err := c2.Write(kaCtx, websocket.MessageText, []byte(`{"MessageType":"KeepAlive","MessageId":"m1"}`)); err != nil {
		t.Fatalf("c2 write KeepAlive: %v", err)
	}
	if _, msg, err := c2.Read(kaCtx); err != nil || !strings.Contains(string(msg), "KeepAlive") {
		t.Fatalf("c2 KeepAlive reply = (%q, %v)", string(msg), err)
	}

	// 1b. P1-7 TOCTOU guard: a session revoked in RevocationCache before handleWebSocket
	//     must be rejected with 401 immediately after register() and before websocket.Accept,
	//     leaving no leaked entry in wsHub.
	revRec := httptest.NewRecorder()
	revReq := httptest.NewRequest(http.MethodGet, "/embywebsocket", nil)
	revReq.Header.Set("Upgrade", "websocket")
	revReq = revReq.WithContext(withPrincipal(revReq.Context(), identity.Principal{
		User:      p1.User,
		SessionID: p1.SessionID,
		ExpiresAt: time.Now().UTC().Add(time.Hour),
	}))
	adapter.handleWebSocket(revRec, revReq)
	if revRec.Code != http.StatusUnauthorized {
		t.Fatalf("revoked WS principal status = %d, want 401", revRec.Code)
	}
	adapter.wsHub.mu.Lock()
	leakedP1 := len(adapter.wsHub.bySession[p1.SessionID])
	adapter.wsHub.mu.Unlock()
	if leakedP1 != 0 {
		t.Fatalf("revoked WS left %d leaked hub entries for session %d", leakedP1, p1.SessionID)
	}

	// 2. Per-user cap (16): open 15 more connections on tok2 (total 16), 17th must return 429.
	extra := make([]*websocket.Conn, 0, maxEmbyWSClientsPerUser-1)
	for i := 0; i < maxEmbyWSClientsPerUser-1; i++ {
		c, _, err := dial(tok2)
		if err != nil {
			t.Fatalf("dial extra %d: %v", i, err)
		}
		extra = append(extra, c)
	}
	defer func() {
		for _, c := range extra {
			_ = c.CloseNow()
		}
	}()

	_, resp17, err := dial(tok2)
	if err == nil || resp17 == nil || resp17.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("17th WebSocket dial = (resp=%v, err=%v), want 429", resp17, err)
	}

	// 3. Expired principal.ExpiresAt is rejected immediately with 401.
	expRec := httptest.NewRecorder()
	expReq := httptest.NewRequest(http.MethodGet, "/embywebsocket", nil)
	expReq.Header.Set("Upgrade", "websocket")
	expReq = expReq.WithContext(withPrincipal(expReq.Context(), identity.Principal{
		User:      identity.User{ID: 99, Username: "exp", Role: identity.RoleUser},
		SessionID: 999,
		ExpiresAt: time.Now().UTC().Add(-time.Second),
	}))
	adapter.handleWebSocket(expRec, expReq)
	if expRec.Code != http.StatusUnauthorized {
		t.Fatalf("expired WS principal status = %d, want 401", expRec.Code)
	}
}

func TestEmbyHeartbeatRecoveryUUIDPlaySessionAndImageFormatCI(t *testing.T) {
	ctx := context.Background()
	cur := time.Date(2026, 12, 25, 15, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return cur }

	const (
		itemID  int64 = 701
		assetID int64 = 7001
	)
	catRepo := (&testCatalogRepo{
		shards: map[int64]testLibraryData{
			1: {
				Library: catalog.LibraryView{ID: 1, Name: "Movies", Kind: catalog.LibraryKindMovie, ItemCount: 1},
				Items: []catalog.ItemSummary{{
					ID: itemID, LibraryID: 1, Kind: catalog.KindMovie, Title: "Recovery Test", SortTitle: "Recovery Test",
					DurationMS: 1_000_000, AddedAtUnix: cur.UnixMilli(),
				}},
			},
		},
		details: map[int64]*catalog.ItemDetail{
			itemID: {
				ItemSummary: catalog.ItemSummary{
					ID: itemID, LibraryID: 1, Kind: catalog.KindMovie, Title: "Recovery Test", SortTitle: "Recovery Test",
					DurationMS: 1_000_000, AddedAtUnix: cur.UnixMilli(),
				},
				Versions: []catalog.MediaVersion{{
					ID: 71, ItemID: itemID, Label: "1080p", IsDefault: true,
					Assets: []catalog.MediaAsset{{
						ID: assetID, VersionID: 71, LibraryID: 1, RelPath: "movie.mp4", Container: "mp4",
						DurationMS: 1_000_000, BitrateBPS: 4_000_000, Status: "active",
						Streams: []catalog.MediaStream{
							{AssetID: assetID, StreamIndex: 0, Kind: "video", Codec: "h264", Width: 1920, Height: 1080, BitDepth: 8},
							{AssetID: assetID, StreamIndex: 1, Kind: "audio", Codec: "aac", Channels: 2, IsDefault: true},
						},
					}},
				}},
			},
		},
	}).initPG(t)
	catSvc := catalog.NewService(catRepo)

	idSvc := identity.NewService(identity.NewPGRepository(catRepo.pool), identity.WithBcryptCost(bcrypt.MinCost), identity.WithClock(nowFn))
	defer idSvc.Close()

	user, err := idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username:          "recoverer",
		Password:          "secret-pass",
		Role:              identity.RoleUser,
		AllowedLibraries:  []int64{1},
		MaxActiveSessions: 1,
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	tok, _, err := idSvc.Authenticate(ctx, "recoverer", "secret-pass", "Infuse", "dev-1", "emby", time.Hour)
	if err != nil {
		t.Fatalf("Authenticate: %v", err)
	}

	psStore := playstate.NewPGStore(catRepo.pool)
	psSvc := playstate.NewService(psStore, playstate.Config{
		NodeID:        "node-recover",
		FlushInterval: time.Hour,
		ActiveTTL:     90 * time.Second,
	})
	ring, err := ticket.ParseKeyRing("", strings.Repeat("r", 32))
	if err != nil {
		t.Fatalf("ParseKeyRing: %v", err)
	}
	signer, err := ticket.NewSigner(ring)
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	mpSvc, err := mediaplane.NewService(mediaplane.Config{Signer: signer, Now: nowFn})
	if err != nil {
		t.Fatalf("mediaplane: %v", err)
	}

	adapter := NewAdapter(Config{
		Identity:   idSvc,
		Catalog:    catSvc,
		Playstate:  psSvc,
		MediaPlane: mpSvc,
		Now:        nowFn,
	})
	defer func() { _ = adapter.Close() }()
	h := adapter.Handler()

	post := func(path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Emby-Token", tok)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	itemHex := EncodeHex32(itemID)
	assetHex := EncodeHex32(assetID)

	// 1. IsPlayback=false probe followed by Playing + Stopped recovers cleanly (204, not 409) and saves position.
	probeRec := post("/emby/Items/"+itemHex+"/PlaybackInfo?IsPlayback=false", `{}`)
	if probeRec.Code != http.StatusOK {
		t.Fatalf("IsPlayback=false status=%d body=%s", probeRec.Code, probeRec.Body.String())
	}
	var pbProbe playbackInfoResponse
	if err := json.Unmarshal(probeRec.Body.Bytes(), &pbProbe); err != nil {
		t.Fatalf("decode pbProbe: %v", err)
	}
	if rec := post("/emby/Sessions/Playing", fmt.Sprintf(`{"ItemId":%q,"MediaSourceId":%q,"PlaySessionId":%q,"PositionTicks":1200000000,"PlayMethod":"DirectPlay"}`, itemHex, assetHex, pbProbe.PlaySessionID)); rec.Code != http.StatusNoContent {
		t.Fatalf("Playing after IsPlayback=false status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := post("/emby/Sessions/Playing/Stopped", fmt.Sprintf(`{"ItemId":%q,"MediaSourceId":%q,"PlaySessionId":%q,"PositionTicks":2400000000,"PlayMethod":"DirectPlay"}`, itemHex, assetHex, pbProbe.PlaySessionID)); rec.Code != http.StatusNoContent {
		t.Fatalf("Stopped after IsPlayback=false status=%d, want 204 (body=%s)", rec.Code, rec.Body.String())
	}
	st, found, err := psStore.Get(ctx, user.ID, itemID)
	if err != nil || !found || st.PositionMS != 240_000 {
		t.Fatalf("persisted state after IsPlayback=false recovery = (%+v, found=%v, err=%v), want PositionMS=240000", st, found, err)
	}

	// 2. Planned probe evicted after >90s idle still recovers on Playing -> Stopped.
	planRec := post("/emby/Items/"+itemHex+"/PlaybackInfo", `{}`)
	if planRec.Code != http.StatusOK {
		t.Fatalf("PlaybackInfo status=%d", planRec.Code)
	}
	var pbPlan playbackInfoResponse
	_ = json.Unmarshal(planRec.Body.Bytes(), &pbPlan)
	cur = cur.Add(2 * time.Minute) // exceeds ActiveTTL=90s
	if rec := post("/emby/Sessions/Playing", fmt.Sprintf(`{"ItemId":%q,"MediaSourceId":%q,"PlaySessionId":%q,"PositionTicks":3000000000,"PlayMethod":"DirectPlay"}`, itemHex, assetHex, pbPlan.PlaySessionID)); rec.Code != http.StatusNoContent {
		t.Fatalf("Playing after >90s idle status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := post("/emby/Sessions/Playing/Stopped", fmt.Sprintf(`{"ItemId":%q,"MediaSourceId":%q,"PlaySessionId":%q,"PositionTicks":3600000000,"PlayMethod":"DirectPlay"}`, itemHex, assetHex, pbPlan.PlaySessionID)); rec.Code != http.StatusNoContent {
		t.Fatalf("Stopped after >90s idle status=%d, want 204 (body=%s)", rec.Code, rec.Body.String())
	}
	st, found, err = psStore.Get(ctx, user.ID, itemID)
	if err != nil || !found || st.PositionMS != 360_000 {
		t.Fatalf("persisted state after >90s recovery = (%+v, found=%v, err=%v), want PositionMS=360000", st, found, err)
	}

	// 3. Third-party standard UUID PlaySessionId works across Playing -> Progress -> Stopped.
	const thirdPartyUUID = "550e8400-e29b-41d4-a716-446655440000"
	if rec := post("/emby/Sessions/Playing", fmt.Sprintf(`{"ItemId":%q,"MediaSourceId":%q,"PlaySessionId":%q,"PositionTicks":4000000000,"PlayMethod":"DirectPlay"}`, itemHex, assetHex, thirdPartyUUID)); rec.Code != http.StatusNoContent {
		t.Fatalf("UUID Playing status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := post("/emby/Sessions/Playing/Progress", fmt.Sprintf(`{"ItemId":%q,"MediaSourceId":%q,"PlaySessionId":%q,"PositionTicks":4500000000,"PlayMethod":"DirectPlay"}`, itemHex, assetHex, thirdPartyUUID)); rec.Code != http.StatusNoContent {
		t.Fatalf("UUID Progress status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := post("/emby/Sessions/Playing/Stopped", fmt.Sprintf(`{"ItemId":%q,"MediaSourceId":%q,"PlaySessionId":%q,"PositionTicks":5000000000,"PlayMethod":"DirectPlay"}`, itemHex, assetHex, thirdPartyUUID)); rec.Code != http.StatusNoContent {
		t.Fatalf("UUID Stopped status=%d, want 204 (body=%s)", rec.Code, rec.Body.String())
	}
	st, found, err = psStore.Get(ctx, user.ID, itemID)
	if err != nil || !found || st.PositionMS != 500_000 {
		t.Fatalf("persisted state after UUID PlaySessionId = (%+v, found=%v, err=%v), want PositionMS=500000", st, found, err)
	}

	// 4. parseImageRequest handles case-insensitive Format query parameter (?Format=webp).
	imgReq := parseImageRequest(httptest.NewRequest(http.MethodGet, "/emby/Items/1/Images/Primary?Format=webp&MaxWidth=320", nil), "blob-1")
	if imgReq.Format != "webp" || imgReq.MaxWidth != 320 {
		t.Fatalf("parseImageRequest(?Format=webp) = %+v, want Format=webp MaxWidth=320", imgReq)
	}
	imgReqExact := parseImageRequest(httptest.NewRequest(http.MethodGet, "/emby/Items/1/Images/Primary?Format=jpeg&format=webp", nil), "blob-1")
	if imgReqExact.Format != "webp" {
		t.Fatalf("parseImageRequest exact format priority = %q, want webp", imgReqExact.Format)
	}
}
