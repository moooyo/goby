package emby

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/playback"
	"github.com/moooyo/goby/internal/kernel/idcodec"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/mediaplane"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/storage"
)

type stubIdentityRepo struct {
	identity.Repository
	users         map[int64]identity.User
	sessions      map[string]identity.Session
	getUserCalls  atomic.Int64
	resolveCalls  atomic.Int64
}

func (r *stubIdentityRepo) GetUser(_ context.Context, userID int64) (identity.User, error) {
	r.getUserCalls.Add(1)
	u, ok := r.users[userID]
	if !ok {
		return identity.User{}, identity.ErrNotFound
	}
	return u, nil
}

func (r *stubIdentityRepo) GetSessionByTokenHash(_ context.Context, tokenHash []byte) (identity.Session, identity.User, error) {
	r.resolveCalls.Add(1)
	sess, ok := r.sessions[string(tokenHash)]
	if !ok {
		return identity.Session{}, identity.User{}, identity.ErrUnauthorized
	}
	u, ok := r.users[sess.UserID]
	if !ok {
		return identity.Session{}, identity.User{}, identity.ErrUnauthorized
	}
	return sess, u, nil
}

func (r *stubIdentityRepo) TouchSession(_ context.Context, _ int64, _ time.Time) error { return nil }

type stubCatalogRepo struct {
	libs            []catalog.LibraryView
	items           map[int64]catalog.ItemSummary
	details         map[int64]*catalog.ItemDetail
	detailCalls     atomic.Int64
	summaryCalls    atomic.Int64
	longTailCalls   atomic.Int64
	browseLibCalls  atomic.Int64
	seenAllLibs     atomic.Bool
	lastLongTail    catalog.LongTailFilter
	mu              sync.Mutex
}

func (r *stubCatalogRepo) ListLibraries(_ context.Context) ([]catalog.LibraryView, error) {
	return r.libs, nil
}

func (r *stubCatalogRepo) GetItemDetail(_ context.Context, itemID int64) (*catalog.ItemDetail, error) {
	r.detailCalls.Add(1)
	det, ok := r.details[itemID]
	if !ok {
		return nil, catalog.ErrNotFound
	}
	cp := *det
	return &cp, nil
}

func (r *stubCatalogRepo) QueryItemSummaryFallback(_ context.Context, access catalog.UserAccess, itemID int64) (catalog.ItemSummary, error) {
	r.summaryCalls.Add(1)
	if access.AllLibraries {
		r.seenAllLibs.Store(true)
	}
	sum, ok := r.items[itemID]
	if !ok {
		return catalog.ItemSummary{}, catalog.ErrNotFound
	}
	if !access.AllowsItem(&sum) {
		return catalog.ItemSummary{}, catalog.ErrForbidden
	}
	return sum, nil
}

func (r *stubCatalogRepo) QuerySeriesDrillDownFallback(_ context.Context, _ catalog.UserAccess, _, _ int64) ([]catalog.ItemSummary, error) {
	return nil, nil
}

func (r *stubCatalogRepo) SupportsLongTail() bool { return true }

func (r *stubCatalogRepo) QueryLongTail(_ context.Context, access catalog.UserAccess, filter catalog.LongTailFilter) ([]catalog.ItemSummary, int, error) {
	r.longTailCalls.Add(1)
	r.mu.Lock()
	r.lastLongTail = filter
	r.mu.Unlock()
	var out []catalog.ItemSummary
	for _, it := range r.items {
		if !access.AllowsItem(&it) {
			continue
		}
		if len(filter.LibraryIDs) > 0 {
			ok := false
			for _, libID := range filter.LibraryIDs {
				if it.LibraryID == libID {
					ok = true
					break
				}
			}
			if !ok {
				continue
			}
		}
		if len(filter.Years) > 0 {
			ok := false
			for _, y := range filter.Years {
				if it.ReleaseYear == y {
					ok = true
					break
				}
			}
			if !ok {
				continue
			}
		}
		out = append(out, it)
	}
	return out, len(out), nil
}

func (r *stubCatalogRepo) QueryLibraryFallback(_ context.Context, _ catalog.UserAccess, _ int64, _ catalog.ItemKind, _ catalog.SortField, _ bool, _, _ int) ([]catalog.ItemSummary, int, error) {
	r.browseLibCalls.Add(1)
	return nil, 0, nil
}

type stubDirectAssetResolver struct {
	backend storage.Backend
	assets  map[int64]mediaplane.AssetMeta
}

func (r *stubDirectAssetResolver) ResolveAsset(_ context.Context, assetID int64) (mediaplane.AssetMeta, storage.Backend, error) {
	meta, ok := r.assets[assetID]
	if !ok {
		return mediaplane.AssetMeta{}, nil, mediaplane.ErrAssetNotFound
	}
	return meta, r.backend, nil
}

func TestEmbyB4PreAuthTicketVerificationZeroCatalogCalls(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1_730_000_000, 0).UTC()

	blobStore := blob.NewMemoryStore()
	posterBytes := []byte("\xff\xd8\xff\xe0poster-a")
	posterAKey, _, err := blobStore.Put(ctx, bytes.NewReader(posterBytes))
	if err != nil {
		t.Fatalf("put poster A: %v", err)
	}
	posterBKey, _, err := blobStore.Put(ctx, bytes.NewReader([]byte("\xff\xd8\xff\xe0poster-b")))
	if err != nil {
		t.Fatalf("put poster B: %v", err)
	}
	subBytes := []byte("WEBVTT\n\n00:00:01.000 --> 00:00:02.000\nHello\n")
	subAKey, _, err := blobStore.Put(ctx, bytes.NewReader(subBytes))
	if err != nil {
		t.Fatalf("put sub A: %v", err)
	}
	subBKey, _, err := blobStore.Put(ctx, bytes.NewReader([]byte("WEBVTT\n\n00:00:01.000 --> 00:00:02.000\nPrivate\n")))
	if err != nil {
		t.Fatalf("put sub B: %v", err)
	}

	const (
		userID   int64 = 11
		itemAID  int64 = 101
		itemBID  int64 = 102
		assetAID int64 = 201
		assetBID int64 = 202
	)
	catRepo := &stubCatalogRepo{
		libs: []catalog.LibraryView{
			{ID: 1, Name: "Public", Kind: catalog.LibraryKindMovie},
			{ID: 2, Name: "Private", Kind: catalog.LibraryKindMovie},
		},
		items: map[int64]catalog.ItemSummary{
			itemAID: {ID: itemAID, LibraryID: 1, Kind: catalog.KindMovie, Title: "Allowed Movie", PosterBlobKey: posterAKey},
			itemBID: {ID: itemBID, LibraryID: 2, Kind: catalog.KindMovie, Title: "Forbidden Movie", PosterBlobKey: posterBKey},
		},
		details: map[int64]*catalog.ItemDetail{
			itemAID: {
				ItemSummary: catalog.ItemSummary{ID: itemAID, LibraryID: 1, Kind: catalog.KindMovie, Title: "Allowed Movie", PosterBlobKey: posterAKey},
				Versions: []catalog.MediaVersion{{
					ID: 1,
					Assets: []catalog.MediaAsset{{
						ID: assetAID,
						Streams: []catalog.MediaStream{{
							Kind: "subtitle", StreamIndex: 2, Codec: "vtt", BlobKey: subAKey,
						}},
					}},
				}},
			},
			itemBID: {
				ItemSummary: catalog.ItemSummary{ID: itemBID, LibraryID: 2, Kind: catalog.KindMovie, Title: "Forbidden Movie", PosterBlobKey: posterBKey},
				Versions: []catalog.MediaVersion{{
					ID: 2,
					Assets: []catalog.MediaAsset{{
						ID: assetBID,
						Streams: []catalog.MediaStream{{
							Kind: "subtitle", StreamIndex: 2, Codec: "vtt", BlobKey: subBKey,
						}},
					}},
				}},
			},
		},
	}
	catSvc := catalog.NewService(nil, catRepo)

	idRepo := &stubIdentityRepo{
		users: map[int64]identity.User{
			userID: {
				ID:               userID,
				Username:         "viewer",
				Role:             identity.RoleUser,
				AllowedLibraries: []int64{1},
				PolicyVersion:    2,
				AuthGen:          1,
			},
		},
		sessions: map[string]identity.Session{},
	}
	idSvc := identity.NewService(idRepo, identity.WithClock(func() time.Time { return now }))
	defer func() { _ = idSvc.Close() }()

	ring, err := ticket.ParseKeyRing("", strings.Repeat("b", 32))
	if err != nil {
		t.Fatalf("ParseKeyRing: %v", err)
	}
	signer, err := ticket.NewSigner(ring)
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	mpSvc, err := mediaplane.NewService(mediaplane.Config{
		Signer:       signer,
		CustomBlobs:  blobStore,
		DerivedBlobs: blobStore,
		Now:          func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("mediaplane.NewService: %v", err)
	}

	adapter := NewAdapter(Config{
		Identity:   idSvc,
		Catalog:    catSvc,
		MediaPlane: mpSvc,
		Now:        func() time.Time { return now },
	})
	h := adapter.Handler()

	itemAHex := idcodec.EncodeHex32(itemAID)
	itemBHex := idcodec.EncodeHex32(itemBID)
	assetAHex := idcodec.EncodeHex32(assetAID)
	assetBHex := idcodec.EncodeHex32(assetBID)

	// Mint a valid t1 ticket and tamper with its MAC byte.
	validSubT1, _, err := mpSvc.MintAssetTicket(ticket.Claims{
		UserID:        userID,
		SessionID:     5,
		AssetID:       assetAID,
		PolicyVersion: 2,
		AuthGen:       1,
		AllowedPrefix: fmt.Sprintf("/emby/videos/%s/%s/subtitles/2/", itemAHex, assetAHex),
	}, time.Hour)
	if err != nil {
		t.Fatalf("MintAssetTicket(sub): %v", err)
	}
	tamperedT1 := validSubT1[:len(validSubT1)-1] + "A"
	if tamperedT1 == validSubT1 {
		tamperedT1 = validSubT1[:len(validSubT1)-1] + "B"
	}

	// Well-formed 8-field forged b1 tickets (valid epoch, future expiry, matching 8-char prefix, fake 22-char MAC).
	forgedSubB1 := fmt.Sprintf("b1.1.%d.5.2.1.%d.%s.AAAAAAAAAAAAAAAAAAAAAA", userID, now.Add(time.Hour).Unix(), subAKey[:8])
	forgedPosterB1 := fmt.Sprintf("b1.1.%d.5.2.1.%d.%s.AAAAAAAAAAAAAAAAAAAAAA", userID, now.Add(time.Hour).Unix(), posterAKey[:8])

	badRequests := []string{
		fmt.Sprintf("/emby/Videos/%s/%s/Subtitles/2/Stream.vtt?ticket=%s", itemAHex, assetAHex, forgedSubB1),
		fmt.Sprintf("/emby/Videos/%s/%s/Subtitles/2/Stream.vtt?tag=%s&ticket=%s", itemAHex, assetAHex, subAKey, forgedSubB1),
		fmt.Sprintf("/emby/Videos/%s/%s/Subtitles/2/Stream.vtt?ticket=%s", itemAHex, assetAHex, tamperedT1),
		fmt.Sprintf("/emby/Items/%s/Images/Primary?ticket=%s", itemAHex, forgedPosterB1),
		fmt.Sprintf("/emby/Items/%s/Images/Primary?tag=%s&ticket=%s", itemAHex, posterAKey, forgedPosterB1),
		fmt.Sprintf("/emby/Items/%s/Images/Primary?ticket=%s", itemAHex, tamperedT1),
	}

	for _, target := range badRequests {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("GET %s status = %d, want 401", target, rec.Code)
		}
	}

	if got := catRepo.detailCalls.Load(); got != 0 {
		t.Fatalf("tampered/forged tickets triggered %d catalog.GetItemDetail calls, want 0", got)
	}
	if got := catRepo.summaryCalls.Load(); got != 0 {
		t.Fatalf("tampered/forged tickets triggered %d catalog.QueryItemSummaryFallback calls, want 0", got)
	}
	if got := idRepo.getUserCalls.Load(); got != 0 {
		t.Fatalf("tampered/forged tickets triggered %d identity.GetUser calls, want 0", got)
	}

	// Valid path-scoped t1 subtitle ticket succeeds on Item A and rejects replay on Item B with 0 extra catalog calls.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/emby/Videos/%s/%s/Subtitles/2/Stream.vtt?ticket=%s", itemAHex, assetAHex, validSubT1), nil))
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), subBytes) {
		t.Fatalf("valid t1 subtitle request = (%d, %q), want (200, subBytes)", rec.Code, rec.Body.String())
	}
	detailsBeforeReplay := catRepo.detailCalls.Load()
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/emby/Videos/%s/%s/Subtitles/2/Stream.vtt?ticket=%s", itemBHex, assetBHex, validSubT1), nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("replayed t1 subtitle ticket status = %d, want 403", rec.Code)
	}
	if catRepo.detailCalls.Load() != detailsBeforeReplay {
		t.Fatalf("replayed t1 subtitle ticket touched catalog")
	}

	// Valid b1 image ticket with ?tag=<blobKey> succeeds on Item A (never using AllLibraries: true) and rejects Item B with 403.
	validPosterB1, _, err := mpSvc.MintScopedBlobTicket(ticket.BlobClaims{
		UserID:        userID,
		SessionID:     5,
		PolicyVersion: 2,
		AuthGen:       1,
		BlobKey:       posterAKey,
	}, time.Hour)
	if err != nil {
		t.Fatalf("MintScopedBlobTicket: %v", err)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/emby/Items/%s/Images/Primary?tag=%s&ticket=%s", itemAHex, posterAKey, validPosterB1), nil))
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), posterBytes) {
		t.Fatalf("valid b1 image request = (%d, %q), want (200, posterBytes)", rec.Code, rec.Body.String())
	}
	if catRepo.seenAllLibs.Load() {
		t.Fatal("ticketed image request called catalog with AllLibraries: true")
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/emby/Items/%s/Images/Primary?tag=%s&ticket=%s", itemBHex, posterAKey, validPosterB1), nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("replayed b1 image ticket on forbidden Item B status = %d, want 403", rec.Code)
	}
}

func TestEmbyQueryLongTailAndMediaMetricsUnification(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1_730_000_000, 0).UTC()

	blobStore := blob.NewMemoryStore()
	posterBytes := []byte("\xff\xd8\xff\xe0poster-metric")
	posterKey, _, err := blobStore.Put(ctx, bytes.NewReader(posterBytes))
	if err != nil {
		t.Fatalf("put poster: %v", err)
	}

	mediaDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(mediaDir, "movie.mp4"), []byte("0123456789abcdef"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	backend, err := storage.NewPOSIXBackend(mediaDir)
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}

	const (
		userID  int64 = 21
		sessID  int64 = 31
		itemID  int64 = 301
		assetID int64 = 401
		rawTok        = "emby-test-token-metrics"
	)
	tokHash := sha256.Sum256([]byte(rawTok))

	catRepo := &stubCatalogRepo{
		libs: []catalog.LibraryView{{ID: 1, Name: "Movies", Kind: catalog.LibraryKindMovie}},
		items: map[int64]catalog.ItemSummary{
			itemID: {
				ID:            itemID,
				LibraryID:     1,
				Kind:          catalog.KindMovie,
				Title:         "Action 2025",
				ReleaseYear:   2025,
				PosterBlobKey: posterKey,
			},
		},
		details: map[int64]*catalog.ItemDetail{
			itemID: {
				ItemSummary: catalog.ItemSummary{
					ID:            itemID,
					LibraryID:     1,
					Kind:          catalog.KindMovie,
					Title:         "Action 2025",
					ReleaseYear:   2025,
					PosterBlobKey: posterKey,
				},
				Genres: []string{"Action"},
				Versions: []catalog.MediaVersion{{
					ID:        1,
					IsDefault: true,
					Assets: []catalog.MediaAsset{{
						ID:        assetID,
						LibraryID: 1,
						RelPath:   "movie.mp4",
						FileSize:  16,
						Container: "mp4",
					}},
				}},
			},
		},
	}
	catSvc := catalog.NewService(nil, catRepo)

	idRepo := &stubIdentityRepo{
		users: map[int64]identity.User{
			userID: {
				ID:               userID,
				Username:         "viewer",
				Role:             identity.RoleUser,
				AllowedLibraries: []int64{1},
				AllowDownload:    true,
			},
		},
		sessions: map[string]identity.Session{
			string(tokHash[:]): {
				ID:        sessID,
				UserID:    userID,
				Protocol:  "emby",
				ExpiresAt: now.Add(time.Hour),
			},
		},
	}
	idSvc := identity.NewService(idRepo, identity.WithClock(func() time.Time { return now }))
	defer func() { _ = idSvc.Close() }()

	ring, err := ticket.ParseKeyRing("", strings.Repeat("m", 32))
	if err != nil {
		t.Fatalf("ParseKeyRing: %v", err)
	}
	signer, err := ticket.NewSigner(ring)
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	mpSvc, err := mediaplane.NewService(mediaplane.Config{
		Signer:       signer,
		Assets:       &stubDirectAssetResolver{backend: backend, assets: map[int64]mediaplane.AssetMeta{assetID: {AssetID: assetID, LibraryID: 1, RelPath: "movie.mp4", FileSize: 16, Container: "mp4"}}},
		CustomBlobs:  blobStore,
		DerivedBlobs: blobStore,
		Now:          func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("mediaplane.NewService: %v", err)
	}

	type metricSample struct {
		method          string
		status          int
		recordHistogram bool
	}
	var (
		mu      sync.Mutex
		samples []metricSample
	)
	diag := playback.NewDecisionLog(8)
	diag.Record(playback.DecisionTrace{
		PlaybackID: sessID,
		AssetID:    assetID,
		Tier:       playback.TierDirectPlay,
	})

	adapter := NewAdapter(Config{
		Identity:    idSvc,
		Catalog:     catSvc,
		MediaPlane:  mpSvc,
		Diagnostics: diag,
		ObserveMediaRequest: func(method string, status int, _ time.Duration, recordHistogram bool) {
			mu.Lock()
			samples = append(samples, metricSample{method: method, status: status, recordHistogram: recordHistogram})
			mu.Unlock()
		},
		Now: func() time.Time { return now },
	})
	h := adapter.Handler()

	userHex := idcodec.EncodeHex32(userID)
	libHex := idcodec.EncodeHex32(1)
	itemHex := idcodec.EncodeHex32(itemID)

	// 1. Filtered library browse delegates directly to catalog.QueryLongTail (0 BrowseLibrary scans).
	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/emby/Users/%s/Items?ParentId=%s&Genres=Action&Years=2025", userHex, libHex), nil)
	req.Header.Set("X-Emby-Token", rawTok)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("filtered Items status = %d: %s", rec.Code, rec.Body.String())
	}
	var res itemsResultDto
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatalf("unmarshal Items: %v", err)
	}
	if res.TotalRecordCount != 1 || catRepo.longTailCalls.Load() != 1 || catRepo.browseLibCalls.Load() != 0 {
		t.Fatalf("expected 1 QueryLongTail call & 0 BrowseLibrary calls, got total=%d longTail=%d browseLib=%d",
			res.TotalRecordCount, catRepo.longTailCalls.Load(), catRepo.browseLibCalls.Load())
	}

	// 2. Direct stream and Image calls emit unified media metrics + playback diagnostics.
	streamReq := httptest.NewRequest(http.MethodGet, "/emby/Videos/"+itemHex+"/stream.mp4?Static=true", nil)
	streamReq.Header.Set("X-Emby-Token", rawTok)
	streamRec := httptest.NewRecorder()
	h.ServeHTTP(streamRec, streamReq)
	if streamRec.Code != http.StatusOK || streamRec.Body.String() != "0123456789abcdef" {
		t.Fatalf("direct stream = (%d, %q), want (200, 16 bytes)", streamRec.Code, streamRec.Body.String())
	}

	imgReq := httptest.NewRequest(http.MethodGet, "/emby/Items/"+itemHex+"/Images/Primary", nil)
	imgReq.Header.Set("X-Emby-Token", rawTok)
	imgRec := httptest.NewRecorder()
	h.ServeHTTP(imgRec, imgReq)
	if imgRec.Code != http.StatusOK || !bytes.Equal(imgRec.Body.Bytes(), posterBytes) {
		t.Fatalf("image = (%d, len=%d), want (200, %d)", imgRec.Code, imgRec.Body.Len(), len(posterBytes))
	}

	mu.Lock()
	gotSamples := append([]metricSample(nil), samples...)
	mu.Unlock()
	if len(gotSamples) != 2 {
		t.Fatalf("observed %d media metric samples, want 2: %+v", len(gotSamples), gotSamples)
	}
	if gotSamples[0] != (metricSample{method: http.MethodGet, status: http.StatusOK, recordHistogram: false}) {
		t.Fatalf("direct stream sample = %+v, want {GET 200 false}", gotSamples[0])
	}
	if gotSamples[1] != (metricSample{method: http.MethodGet, status: http.StatusOK, recordHistogram: true}) {
		t.Fatalf("image sample = %+v, want {GET 200 true}", gotSamples[1])
	}
	recent := diag.Recent(1)
	if len(recent) != 1 || recent[0].VideoRoute != "file" {
		t.Fatalf("expected diagnostics VideoRoute=file, got %+v", recent)
	}
}
