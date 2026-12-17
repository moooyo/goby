package emby

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/catalog"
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
	mpSvc, err := mediaplane.NewService(mediaplane.Config{Signer: signer, Now: clock})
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

	// 1. Explicit IsPlayback=false detail-page probe consumes 0 concurrency slots.
	if rec := callPlaybackInfo(itemAHex, "IsPlayback=false", dev1, `{}`); rec.Code != http.StatusOK {
		t.Fatalf("IsPlayback=false probe status=%d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	if got := psSvc.ActiveCountForUser(user.ID, now); got != 0 {
		t.Fatalf("IsPlayback=false consumed %d slots, want 0", got)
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
}
