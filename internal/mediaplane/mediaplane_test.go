package mediaplane

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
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

	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/playback"
	"github.com/moooyo/goby/internal/kernel/bif"
	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/mediaframe"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/segcache"
	"github.com/moooyo/goby/internal/platform/storage"
)

// Compile-time check that *identity.RevocationCache satisfies RevocationChecker.
var _ RevocationChecker = (*identity.RevocationCache)(nil)

type mapAssetResolver struct {
	mu      sync.RWMutex
	assets  map[int64]AssetMeta
	backend storage.Backend
}

func (r *mapAssetResolver) ResolveAsset(_ context.Context, assetID int64) (AssetMeta, storage.Backend, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	m, ok := r.assets[assetID]
	if !ok {
		return AssetMeta{}, nil, ErrAssetNotFound
	}
	return m, r.backend, nil
}

type mockTranscodeProvider struct {
	mu       sync.Mutex
	calls    []TranscodeRequest
	failWith error
	nodeTag  string
}

func (m *mockTranscodeProvider) EnsureSegment(_ context.Context, req TranscodeRequest) ([]byte, error) {
	m.mu.Lock()
	m.calls = append(m.calls, req)
	fail := m.failWith
	tag := m.nodeTag
	m.mu.Unlock()

	if fail != nil {
		return nil, fail
	}
	return []byte(fmt.Sprintf("%s|%s|%s|%s|seg=%d|start=%d|dur=%d",
		tag, req.Mode, req.ProfileHash, req.Track, req.SegmentIndex, req.StartMS, req.DurationMS)), nil
}

func (m *mockTranscodeProvider) ServeProgressive(_ context.Context, w http.ResponseWriter, _ *http.Request, req ProgressiveRequest) error {
	w.Header().Set("Content-Type", "video/mp4")
	w.WriteHeader(http.StatusOK)
	_, err := fmt.Fprintf(w, "progressive:%s:%d", req.ProfileHash, req.StartMS)
	return err
}

func (m *mockTranscodeProvider) callCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.calls)
}

func (m *mockTranscodeProvider) snapshotCalls() []TranscodeRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]TranscodeRequest, len(m.calls))
	copy(out, m.calls)
	return out
}

func newTestSigner(t *testing.T) *ticket.Signer {
	t.Helper()
	signer, err := ticket.NewSigner(ticket.KeyRing{
		ActiveEpoch: 1,
		Keys: map[uint32][]byte{
			1: []byte("0123456789abcdef0123456789abcdef"),
		},
	})
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	return signer
}

func TestStatelessTicketVerificationAndRevocation(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	memStore, err := storage.NewMemoryBackendFromMap(map[string][]byte{
		"movies/demo.mp4": []byte("0123456789abcdefghijklmnopqrstuvwxyz"),
	})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	defer func() { _ = memStore.Close() }()

	revCache := identity.NewRevocationCache()
	svc, err := NewService(Config{
		Signer:      newTestSigner(t),
		Revocations: revCache,
		Assets: &mapAssetResolver{
			assets: map[int64]AssetMeta{
				42: {
					AssetID:       42,
					LibraryID:     1,
					RelPath:       "movies/demo.mp4",
					FileSize:      36,
					Container:     "mp4",
					DurationMS:    8000,
					MediaRevision: 1,
				},
			},
			backend: memStore,
		},
		Now: clock,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	handler := svc.Handler()

	tok, prefix, err := svc.MintAssetTicket(ticket.Claims{
		UserID:        10,
		SessionID:     500,
		AssetID:       42,
		MediaRevision: 1,
		PolicyVersion: 2,
		AllowDirect:   true,
	}, 10*time.Minute)
	if err != nil {
		t.Fatalf("MintAssetTicket: %v", err)
	}
	if prefix != "/media/v1/assets/42/" {
		t.Fatalf("unexpected prefix %q", prefix)
	}

	// 1. Valid ticket passes.
	req := httptest.NewRequest(http.MethodGet, "/media/v1/assets/42/direct?ticket="+tok, nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d (%s)", rec.Code, rec.Body.String())
	}

	// 2. Missing ticket -> 401.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/media/v1/assets/42/direct", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for missing ticket, got %d", rec.Code)
	}

	// 3. Scope mismatch (different asset path) -> 403.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/media/v1/assets/99/direct?ticket="+tok, nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-asset ticket, got %d", rec.Code)
	}

	// 4. Immediate rejection after RevocationCache.Record (session revocation).
	revCache.Record(identity.RevocationEntry{
		Scope:     identity.RevocationSession,
		TargetID:  500,
		ExpiresAt: now.Add(time.Hour),
	})
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/media/v1/assets/42/direct?ticket="+tok, nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 immediately after session revocation, got %d", rec.Code)
	}

	// 5. Mint a fresh session ticket and revoke via policy version bump.
	tok2, _, err := svc.MintAssetTicket(ticket.Claims{
		UserID:        10,
		SessionID:     501,
		AssetID:       42,
		MediaRevision: 1,
		PolicyVersion: 2,
		AllowDirect:   true,
	}, 10*time.Minute)
	if err != nil {
		t.Fatalf("MintAssetTicket #2: %v", err)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/media/v1/assets/42/direct?ticket="+tok2, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK before policy revocation, got %d", rec.Code)
	}
	revCache.Record(identity.RevocationEntry{
		Scope:     identity.RevocationPolicy,
		TargetID:  10,
		MinEpoch:  3,
		ExpiresAt: now.Add(time.Hour),
	})
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/media/v1/assets/42/direct?ticket="+tok2, nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 after policy version revocation, got %d", rec.Code)
	}
}

func TestTier0DirectPlayRange206(t *testing.T) {
	payload := bytes.Repeat([]byte("GOBY-DIRECT-PLAY-CHUNK-"), 64)
	tmpDir := t.TempDir()
	mediaFile := filepath.Join(tmpDir, "movie.mkv")
	if err := os.WriteFile(mediaFile, payload, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	posixBackend, err := storage.NewPOSIXBackend(tmpDir)
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}
	defer func() { _ = posixBackend.Close() }()

	svc, err := NewService(Config{
		Signer: newTestSigner(t),
		Assets: &mapAssetResolver{
			assets: map[int64]AssetMeta{
				7: {
					AssetID:       7,
					LibraryID:     1,
					RelPath:       "movie.mkv",
					FileSize:      int64(len(payload)),
					MtimeNS:       time.Date(2026, 12, 9, 8, 0, 0, 0, time.UTC).UnixNano(),
					Container:     "mkv",
					DurationMS:    120_000,
					MediaRevision: 3,
				},
			},
			backend: posixBackend,
		},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	tok, _, err := svc.MintAssetTicket(ticket.Claims{
		UserID:      1,
		SessionID:   2,
		AssetID:     7,
		AllowDirect: true,
	}, 5*time.Minute)
	if err != nil {
		t.Fatalf("MintAssetTicket: %v", err)
	}

	// HTTP 206 Partial Content via mounted handler.
	req := httptest.NewRequest(http.MethodGet, "/media/v1/assets/7/direct?ticket="+tok, nil)
	req.Header.Set("Range", "bytes=10-49")
	rec := httptest.NewRecorder()
	svc.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusPartialContent {
		t.Fatalf("expected 206 Partial Content, got %d (%s)", rec.Code, rec.Body.String())
	}
	if !bytes.Equal(rec.Body.Bytes(), payload[10:50]) {
		t.Fatalf("range payload mismatch: got %q, want %q", rec.Body.Bytes(), payload[10:50])
	}
	if got := rec.Header().Get("Content-Range"); got != fmt.Sprintf("bytes 10-49/%d", len(payload)) {
		t.Fatalf("unexpected Content-Range %q", got)
	}
	if got := rec.Header().Get("Content-Type"); got != "video/x-matroska" {
		t.Fatalf("unexpected Content-Type %q", got)
	}
	if got := rec.Header().Get("Accept-Ranges"); got != "bytes" {
		t.Fatalf("unexpected Accept-Ranges %q", got)
	}

	// Direct in-process ServeDirect call (used by compat/emby with zero 302 redirects).
	inProcReq := httptest.NewRequest(http.MethodGet, "/emby/Videos/7/stream", nil)
	inProcReq.Header.Set("Range", "bytes=0-15")
	inProcRec := httptest.NewRecorder()
	if err := svc.ServeDirect(context.Background(), inProcRec, inProcReq, 7); err != nil {
		t.Fatalf("ServeDirect in-process: %v", err)
	}
	if inProcRec.Code != http.StatusPartialContent || !bytes.Equal(inProcRec.Body.Bytes(), payload[:16]) {
		t.Fatalf("in-process ServeDirect failed: status=%d body=%q", inProcRec.Code, inProcRec.Body.Bytes())
	}
}

func TestTier1PureGoCMAFRemuxZeroFFmpeg(t *testing.T) {
	mp4Bytes := buildSyntheticAVMP4()
	memStore, err := storage.NewMemoryBackendFromMap(map[string][]byte{
		"shows/ep01.mp4": mp4Bytes,
	})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	defer func() { _ = memStore.Close() }()

	segStore, err := segcache.NewRingStore(32<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}

	// Transcoder is intentionally nil to prove Tier 1 runs 100% pure-Go with zero FFmpeg.
	svc, err := NewService(Config{
		Signer:       newTestSigner(t),
		Segments:     segStore,
		IndexBuilder: testGoMediaIndexBuilder{},
		Assets: &mapAssetResolver{
			assets: map[int64]AssetMeta{
				101: {
					AssetID:       101,
					LibraryID:     2,
					RelPath:       "shows/ep01.mp4",
					FileSize:      int64(len(mp4Bytes)),
					Container:     "mp4",
					DurationMS:    8000,
					MediaRevision: 1,
					AudioTracks: []TrackMeta{
						{Index: 1, Codec: "aac", Language: "eng", Title: "English Stereo", Channels: 2, IsDefault: true},
					},
				},
			},
			backend: memStore,
		},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	handler := svc.Handler()

	tok, _, err := svc.MintAssetTicket(ticket.Claims{
		UserID:        1,
		SessionID:     11,
		AssetID:       101,
		MediaRevision: 1,
	}, 10*time.Minute)
	if err != nil {
		t.Fatalf("MintAssetTicket: %v", err)
	}

	// 1. Master playlist.
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/media/v1/assets/101/remux/master.m3u8?ticket="+tok, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("master.m3u8 failed: %d %s", rec.Code, rec.Body.String())
	}
	master := rec.Body.String()
	for _, want := range []string{
		"#EXTM3U",
		"#EXT-X-VERSION:7",
		`CODECS="avc1.640028,mp4a.40.2"`,
		"video/main.m3u8?ticket=" + tok,
		"audio-1/main.m3u8?ticket=" + tok,
	} {
		if !strings.Contains(master, want) {
			t.Fatalf("master.m3u8 missing %q:\n%s", want, master)
		}
	}

	// 2. Video media playlist.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/media/v1/assets/101/remux/video/main.m3u8?ticket="+tok, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("video/main.m3u8 failed: %d %s", rec.Code, rec.Body.String())
	}
	vpl := rec.Body.String()
	for _, want := range []string{
		`#EXT-X-MAP:URI="init.mp4?ticket=` + tok + `"`,
		"seg/0.m4s?ticket=" + tok,
		"seg/1.m4s?ticket=" + tok,
		"#EXT-X-ENDLIST",
	} {
		if !strings.Contains(vpl, want) {
			t.Fatalf("video/main.m3u8 missing %q:\n%s", want, vpl)
		}
	}

	// 3. Video init.mp4.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/media/v1/assets/101/remux/video/init.mp4?ticket="+tok, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("video/init.mp4 failed: %d %s", rec.Code, rec.Body.String())
	}
	initBytes := rec.Body.Bytes()
	if !hasTopLevelMP4Box(initBytes, "ftyp") || !hasTopLevelMP4Box(initBytes, "moov") {
		t.Fatalf("video/init.mp4 missing ftyp/moov boxes (len=%d)", len(initBytes))
	}
	if got := rec.Header().Get("Cache-Control"); got != cacheControlImmutable {
		t.Fatalf("unexpected Cache-Control %q", got)
	}

	// 4. Video seg/0.m4s.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/media/v1/assets/101/remux/video/seg/0.m4s?ticket="+tok, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("video/seg/0.m4s failed: %d %s", rec.Code, rec.Body.String())
	}
	seg0 := rec.Body.Bytes()
	if !hasTopLevelMP4Box(seg0, "styp") || !hasTopLevelMP4Box(seg0, "moof") || !hasTopLevelMP4Box(seg0, "mdat") {
		t.Fatalf("video/seg/0.m4s missing styp/moof/mdat boxes (len=%d)", len(seg0))
	}

	// 5. Audio init.mp4 and seg/0.m4s + verify warm segcache hit.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/media/v1/assets/101/remux/audio-1/init.mp4?ticket="+tok, nil))
	if rec.Code != http.StatusOK || !hasTopLevelMP4Box(rec.Body.Bytes(), "moov") {
		t.Fatalf("audio-1/init.mp4 failed: status=%d len=%d", rec.Code, rec.Body.Len())
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/media/v1/assets/101/remux/audio-1/seg/0.m4s?ticket="+tok, nil))
	if rec.Code != http.StatusOK || !hasTopLevelMP4Box(rec.Body.Bytes(), "moof") {
		t.Fatalf("audio-1/seg/0.m4s failed: status=%d len=%d", rec.Code, rec.Body.Len())
	}

	// Repeat video seg/0.m4s to confirm cache hit counter increases.
	hitsBefore := segStore.Stats().Hits
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/media/v1/assets/101/remux/video/seg/0.m4s?ticket="+tok, nil))
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), seg0) {
		t.Fatalf("cached video/seg/0.m4s mismatch")
	}
	if segStore.Stats().Hits <= hitsBefore {
		t.Fatalf("expected segcache hit on second video/seg/0.m4s fetch")
	}
}

func TestTier2DemuxedHybridPureGoVideoAndTranscodedAudioOnly(t *testing.T) {
	mp4Bytes := buildSyntheticAVMP4()
	memStore, err := storage.NewMemoryBackendFromMap(map[string][]byte{
		"movies/bluray.mp4": mp4Bytes,
	})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	defer func() { _ = memStore.Close() }()

	mockTC := &mockTranscodeProvider{nodeTag: "node1"}
	svc, err := NewService(Config{
		Signer:       newTestSigner(t),
		Transcoder:   mockTC,
		IndexBuilder: testGoMediaIndexBuilder{},
		Assets: &mapAssetResolver{
			assets: map[int64]AssetMeta{
				202: {
					AssetID:       202,
					LibraryID:     1,
					RelPath:       "movies/bluray.mp4",
					FileSize:      int64(len(mp4Bytes)),
					Container:     "mp4",
					DurationMS:    8000,
					MediaRevision: 2,
					AudioTracks: []TrackMeta{
						// TrueHD is incompatible with browser/CMAF -> Tier 2 audio-only transcode.
						{Index: 1, Codec: "truehd", Language: "eng", Title: "TrueHD 7.1", Channels: 8, IsDefault: true},
					},
				},
			},
			backend: memStore,
		},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	handler := svc.Handler()

	tok, _, err := svc.MintAssetTicket(ticket.Claims{
		UserID:         9,
		SessionID:      99,
		AssetID:        202,
		MediaRevision:  2,
		AllowTranscode: true,
	}, 10*time.Minute)
	if err != nil {
		t.Fatalf("MintAssetTicket: %v", err)
	}

	const profile = "hybrid-aac-2ch"

	// 1. Hybrid master.m3u8 points video to Tier 1 Pure-Go remux and audio to Tier 2 hybrid audio.
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/media/v1/assets/202/hybrid/"+profile+"/master.m3u8?ticket="+tok, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("hybrid master.m3u8 failed: %d %s", rec.Code, rec.Body.String())
	}
	master := rec.Body.String()
	wantVideoURI := "/media/v1/assets/202/remux/video/main.m3u8?ticket=" + tok
	wantAudioURI := "audio/audio-1/main.m3u8?ticket=" + tok
	if !strings.Contains(master, wantVideoURI) || !strings.Contains(master, wantAudioURI) {
		t.Fatalf("hybrid master.m3u8 missing expected URIs:\n%s", master)
	}

	// 2. Fetch video playlist, init, and seg0 -> MUST NOT invoke TranscodeProvider!
	for _, u := range []string{
		wantVideoURI,
		"/media/v1/assets/202/remux/video/init.mp4?ticket=" + tok,
		"/media/v1/assets/202/remux/video/seg/0.m4s?ticket=" + tok,
	} {
		rec = httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, u, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s failed: %d %s", u, rec.Code, rec.Body.String())
		}
	}
	if got := mockTC.callCount(); got != 0 {
		t.Fatalf("expected 0 TranscodeProvider calls for Tier 2 pure-Go video path, got %d", got)
	}

	// 3. Fetch hybrid audio playlist -> 0ms deterministic 4s grid, still 0 TranscodeProvider calls.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/media/v1/assets/202/hybrid/"+profile+"/audio/audio-1/main.m3u8?ticket="+tok, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("hybrid audio playlist failed: %d %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "#EXTINF:4.000,\nseg/0.m4s?ticket="+tok) {
		t.Fatalf("unexpected hybrid audio playlist:\n%s", rec.Body.String())
	}
	if mockTC.callCount() != 0 {
		t.Fatalf("playlist generation should not invoke TranscodeProvider")
	}

	// 4. Fetch hybrid audio init.mp4 and seg/0.m4s -> invokes TranscodeProvider with mode=audio_cmaf.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/media/v1/assets/202/hybrid/"+profile+"/audio/audio-1/init.mp4?ticket="+tok, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("hybrid audio init.mp4 failed: %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/media/v1/assets/202/hybrid/"+profile+"/audio/audio-1/seg/0.m4s?ticket="+tok, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("hybrid audio seg/0.m4s failed: %d %s", rec.Code, rec.Body.String())
	}

	calls := mockTC.snapshotCalls()
	if len(calls) != 2 {
		t.Fatalf("expected 2 TranscodeProvider calls (init + seg0), got %d", len(calls))
	}
	if calls[0].Mode != TranscodeModeAudioCMAF || calls[0].SegmentIndex != -1 || calls[0].AudioTrackIdx != 1 {
		t.Fatalf("unexpected init TranscodeRequest: %+v", calls[0])
	}
	if calls[1].Mode != TranscodeModeAudioCMAF || calls[1].SegmentIndex != 0 || calls[1].AudioTrackIdx != 1 || calls[1].StartMS != 0 || calls[1].DurationMS != 4000 {
		t.Fatalf("unexpected seg0 TranscodeRequest: %+v", calls[1])
	}

	// 5. Second fetch of seg/0.m4s hits segcache (no extra TranscodeProvider call).
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/media/v1/assets/202/hybrid/"+profile+"/audio/audio-1/seg/0.m4s?ticket="+tok, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("cached hybrid audio seg/0.m4s failed: %d", rec.Code)
	}
	if mockTC.callCount() != 2 {
		t.Fatalf("expected segcache hit with 2 total calls, got %d", mockTC.callCount())
	}
}

func TestTier3MultiReplicaNonStickySharedSegCacheAndPool503(t *testing.T) {
	memStore, err := storage.NewMemoryBackendFromMap(map[string][]byte{
		"movies/4k-hdr.mkv": []byte("synthetic-source-bytes"),
	})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	defer func() { _ = memStore.Close() }()

	// Shared cluster substrates: same signing key ring, same shared segcache.Store, same asset catalog.
	signer := newTestSigner(t)
	sharedSegCache, err := segcache.NewRingStore(32<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	resolver := &mapAssetResolver{
		assets: map[int64]AssetMeta{
			303: {
				AssetID:       303,
				LibraryID:     1,
				RelPath:       "movies/4k-hdr.mkv",
				FileSize:      22,
				Container:     "mkv",
				DurationMS:    10_000, // 4s + 4s + 2s => 3 deterministic grid segments (0, 1, 2)
				MediaRevision: 5,
				AudioTracks: []TrackMeta{
					{Index: 1, Codec: "dts", Language: "eng", Channels: 6, IsDefault: true},
				},
			},
		},
		backend: memStore,
	}

	tcNodeA := &mockTranscodeProvider{nodeTag: "node-A"}
	tcNodeB := &mockTranscodeProvider{nodeTag: "node-B"}

	nodeA, err := NewService(Config{
		Signer:     signer,
		Assets:     resolver,
		Segments:   sharedSegCache,
		Transcoder: tcNodeA,
	})
	if err != nil {
		t.Fatalf("NewService nodeA: %v", err)
	}
	nodeB, err := NewService(Config{
		Signer:     signer,
		Assets:     resolver,
		Segments:   sharedSegCache,
		Transcoder: tcNodeB,
	})
	if err != nil {
		t.Fatalf("NewService nodeB: %v", err)
	}

	handlerA := nodeA.Handler()
	handlerB := nodeB.Handler()

	// Mint ticket on Node A; use it seamlessly across Node A and Node B (non-sticky L7 LB).
	tok, _, err := nodeA.MintAssetTicket(ticket.Claims{
		UserID:         77,
		SessionID:      888,
		AssetID:        303,
		MediaRevision:  5,
		AllowTranscode: true,
	}, 10*time.Minute)
	if err != nil {
		t.Fatalf("MintAssetTicket: %v", err)
	}

	const profile = "1080p-8m-a1b2c3"

	// 1. Deterministic 0ms 4s-grid playlist generated identically on Node A and Node B.
	recA := httptest.NewRecorder()
	handlerA.ServeHTTP(recA, httptest.NewRequest(http.MethodGet, "/media/v1/assets/303/transcode/"+profile+"/main.m3u8?ticket="+tok, nil))
	recB := httptest.NewRecorder()
	handlerB.ServeHTTP(recB, httptest.NewRequest(http.MethodGet, "/media/v1/assets/303/transcode/"+profile+"/main.m3u8?ticket="+tok, nil))
	if recA.Code != http.StatusOK || recB.Code != http.StatusOK {
		t.Fatalf("playlist failed: A=%d B=%d", recA.Code, recB.Code)
	}
	if recA.Body.String() != recB.Body.String() {
		t.Fatalf("playlists differ across replicas:\nA:\n%s\nB:\n%s", recA.Body.String(), recB.Body.String())
	}
	for _, want := range []string{
		"#EXT-X-TARGETDURATION:4",
		`#EXT-X-MAP:URI="init.mp4?ticket=` + tok + `"`,
		"#EXTINF:4.000,\nseg/0.m4s?ticket=" + tok,
		"#EXTINF:4.000,\nseg/1.m4s?ticket=" + tok,
		"#EXTINF:2.000,\nseg/2.m4s?ticket=" + tok,
		"#EXT-X-ENDLIST",
	} {
		if !strings.Contains(recA.Body.String(), want) {
			t.Fatalf("transcode playlist missing %q:\n%s", want, recA.Body.String())
		}
	}

	// 2. Node A computes init.mp4 and seg/0.m4s -> Node B serves both from shared segcache with ZERO compute calls and ZERO 404.
	for _, path := range []string{
		"/media/v1/assets/303/transcode/" + profile + "/init.mp4?ticket=" + tok,
		"/media/v1/assets/303/transcode/" + profile + "/seg/0.m4s?ticket=" + tok,
	} {
		rA := httptest.NewRecorder()
		handlerA.ServeHTTP(rA, httptest.NewRequest(http.MethodGet, path, nil))
		if rA.Code != http.StatusOK {
			t.Fatalf("Node A GET %s failed: %d %s", path, rA.Code, rA.Body.String())
		}
		rB := httptest.NewRecorder()
		handlerB.ServeHTTP(rB, httptest.NewRequest(http.MethodGet, path, nil))
		if rB.Code != http.StatusOK {
			t.Fatalf("Node B GET %s failed (non-sticky replica must never 404): %d", path, rB.Code)
		}
		if !bytes.Equal(rA.Body.Bytes(), rB.Body.Bytes()) {
			t.Fatalf("replica bytes mismatch for %s: A=%q B=%q", path, rA.Body.String(), rB.Body.String())
		}
	}
	if tcNodeA.callCount() != 2 || tcNodeB.callCount() != 0 {
		t.Fatalf("expected Node A=2, Node B=0 compute calls, got A=%d B=%d", tcNodeA.callCount(), tcNodeB.callCount())
	}

	// 3. Node B computes seg/2.m4s (tail 2000ms) -> Node A serves it from shared segcache with ZERO compute calls.
	seg2URL := "/media/v1/assets/303/transcode/" + profile + "/seg/2.m4s?ticket=" + tok
	rB := httptest.NewRecorder()
	handlerB.ServeHTTP(rB, httptest.NewRequest(http.MethodGet, seg2URL, nil))
	if rB.Code != http.StatusOK {
		t.Fatalf("Node B seg/2.m4s failed: %d", rB.Code)
	}
	if !strings.Contains(rB.Body.String(), "node-B|window_cmaf|"+profile+"|video|seg=2|start=8000|dur=2000") {
		t.Fatalf("unexpected seg/2.m4s payload: %q", rB.Body.String())
	}
	rA := httptest.NewRecorder()
	handlerA.ServeHTTP(rA, httptest.NewRequest(http.MethodGet, seg2URL, nil))
	if rA.Code != http.StatusOK || !bytes.Equal(rA.Body.Bytes(), rB.Body.Bytes()) {
		t.Fatalf("Node A cached seg/2.m4s failed: code=%d body=%q", rA.Code, rA.Body.String())
	}
	if tcNodeA.callCount() != 2 || tcNodeB.callCount() != 1 {
		t.Fatalf("expected Node A=2, Node B=1 compute calls, got A=%d B=%d", tcNodeA.callCount(), tcNodeB.callCount())
	}

	// 4. Out-of-range segment index returns 404.
	rOOB := httptest.NewRecorder()
	handlerA.ServeHTTP(rOOB, httptest.NewRequest(http.MethodGet, "/media/v1/assets/303/transcode/"+profile+"/seg/3.m4s?ticket="+tok, nil))
	if rOOB.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for out-of-range seg/3.m4s, got %d", rOOB.Code)
	}

	// 5. Pool exhaustion maps cleanly to HTTP 503 with Retry-After: 2.
	tcNodeA.mu.Lock()
	tcNodeA.failWith = fmt.Errorf("gpu slots full: %w", ErrPoolExhausted)
	tcNodeA.mu.Unlock()
	r503 := httptest.NewRecorder()
	handlerA.ServeHTTP(r503, httptest.NewRequest(http.MethodGet, "/media/v1/assets/303/transcode/"+profile+"/seg/1.m4s?ticket="+tok, nil))
	if r503.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 Service Unavailable on pool exhaustion, got %d", r503.Code)
	}
	if got := r503.Header().Get("Retry-After"); got != "2" {
		t.Fatalf("expected Retry-After: 2, got %q", got)
	}
}

func TestBlobServingImmutableAnd304NotModified(t *testing.T) {
	blobStore := blob.NewMemoryStore()
	vttPayload := []byte("WEBVTT\n\n00:00:01.000 --> 00:00:03.000\nHello clean-room Goby!\n")
	blobKey, _, err := blobStore.Put(context.Background(), bytes.NewReader(vttPayload))
	if err != nil {
		t.Fatalf("blobStore.Put: %v", err)
	}

	svc, err := NewService(Config{
		Signer: newTestSigner(t),
		Blobs:  blobStore,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	handler := svc.Handler()

	tok, _, err := svc.MintScopedBlobTicket(ticket.BlobClaims{
		UserID:    5,
		SessionID: 55,
		BlobKey:   blobKey,
		Scope:     ticket.BlobScopeRaw,
	}, 10*time.Minute)
	if err != nil {
		t.Fatalf("MintScopedBlobTicket: %v", err)
	}
	if !strings.HasPrefix(tok, "b1.") {
		t.Fatalf("unexpected scoped blob token %q", tok)
	}

	// 1. First GET returns 200 OK with immutable Cache-Control, ETag, and WebVTT Content-Type.
	url := "/media/v1/blobs/" + blobKey + "?ticket=" + tok
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, url, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK for blob, got %d (%s)", rec.Code, rec.Body.String())
	}
	if !bytes.Equal(rec.Body.Bytes(), vttPayload) {
		t.Fatalf("blob body mismatch: got %q", rec.Body.String())
	}
	wantETag := `"` + blobKey + `"`
	if got := rec.Header().Get("ETag"); got != wantETag {
		t.Fatalf("expected ETag %q, got %q", wantETag, got)
	}
	if got := rec.Header().Get("Cache-Control"); got != cacheControlImmutable {
		t.Fatalf("expected Cache-Control %q, got %q", cacheControlImmutable, got)
	}
	if got := rec.Header().Get("Content-Type"); got != "text/vtt; charset=utf-8" {
		t.Fatalf("expected WebVTT Content-Type, got %q", got)
	}

	// 2. Conditional GET with matching If-None-Match returns 304 Not Modified with empty body.
	condReq := httptest.NewRequest(http.MethodGet, url, nil)
	condReq.Header.Set("If-None-Match", wantETag)
	rec304 := httptest.NewRecorder()
	handler.ServeHTTP(rec304, condReq)
	if rec304.Code != http.StatusNotModified {
		t.Fatalf("expected 304 Not Modified, got %d", rec304.Code)
	}
	if rec304.Body.Len() != 0 {
		t.Fatalf("expected empty body on 304, got %d bytes", rec304.Body.Len())
	}
	if got := rec304.Header().Get("Cache-Control"); got != cacheControlImmutable {
		t.Fatalf("expected immutable Cache-Control on 304, got %q", got)
	}

	// 3. Replaying blobKey's ticket against another key -> 403 Forbidden.
	missingKey := strings.Repeat("0", 64)
	recCross := httptest.NewRecorder()
	handler.ServeHTTP(recCross, httptest.NewRequest(http.MethodGet, "/media/v1/blobs/"+missingKey+"?ticket="+tok, nil))
	if recCross.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-blob ticket replay, got %d", recCross.Code)
	}

	// 4. Scoped ticket for missing valid SHA-256 key -> 404; scoped ticket for malformed key -> 400.
	missingTok, _, err := svc.MintScopedBlobTicket(ticket.BlobClaims{
		UserID:    5,
		SessionID: 55,
		BlobKey:   missingKey,
		Scope:     ticket.BlobScopeRaw,
	}, 10*time.Minute)
	if err != nil {
		t.Fatalf("MintScopedBlobTicket(missing): %v", err)
	}
	rec404 := httptest.NewRecorder()
	handler.ServeHTTP(rec404, httptest.NewRequest(http.MethodGet, "/media/v1/blobs/"+missingKey+"?ticket="+missingTok, nil))
	if rec404.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for missing blob, got %d", rec404.Code)
	}

	badKeyTok, _, err := svc.MintScopedBlobTicket(ticket.BlobClaims{
		UserID:    5,
		SessionID: 55,
		BlobKey:   "not-a-sha256",
		Scope:     ticket.BlobScopeRaw,
	}, 10*time.Minute)
	if err != nil {
		t.Fatalf("MintScopedBlobTicket(badKey): %v", err)
	}
	rec400 := httptest.NewRecorder()
	handler.ServeHTTP(rec400, httptest.NewRequest(http.MethodGet, "/media/v1/blobs/not-a-sha256?ticket="+badKeyTok, nil))
	if rec400.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid blob key, got %d", rec400.Code)
	}
}

func TestIndexCacheConcurrentSingleflight(t *testing.T) {
	mp4Bytes := buildSyntheticAVMP4()
	var openCount atomic.Int64
	memStore, err := storage.NewMemoryBackendFromMap(map[string][]byte{
		"video.mp4": mp4Bytes,
	})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	defer func() { _ = memStore.Close() }()

	countingBackend := &countingReaderAtBackend{Backend: memStore, opens: &openCount}
	svc, err := NewService(Config{
		Signer:       newTestSigner(t),
		IndexBuilder: testGoMediaIndexBuilder{},
		Assets: &mapAssetResolver{
			assets: map[int64]AssetMeta{
				55: {
					AssetID:       55,
					LibraryID:     1,
					RelPath:       "video.mp4",
					FileSize:      int64(len(mp4Bytes)),
					Container:     "mp4",
					DurationMS:    8000,
					MediaRevision: 1,
					AudioTracks:   []TrackMeta{{Index: 1, Codec: "aac", Channels: 2, IsDefault: true}},
				},
			},
			backend: countingBackend,
		},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/media/v1/assets/55/remux/master.m3u8", nil)
			if err := svc.ServeRemuxMaster(context.Background(), rec, req, 55, ""); err != nil {
				errs <- err
				return
			}
			if rec.Code != http.StatusOK {
				errs <- fmt.Errorf("unexpected status %d", rec.Code)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Fatalf("concurrent ServeRemuxMaster error: %v", e)
	}
	if opens := openCount.Load(); opens != 1 {
		t.Fatalf("expected singleflight index load to open file once, opened %d times", opens)
	}
}

type countingReaderAtBackend struct {
	storage.Backend
	opens *atomic.Int64
}

func (c *countingReaderAtBackend) OpenReaderAt(ctx context.Context, relPath string) (storage.ReaderAtCloser, int64, error) {
	c.opens.Add(1)
	return c.Backend.OpenReaderAt(ctx, relPath)
}

// --- Synthetic MP4 fixture helpers (stdlib only, zero FFmpeg) ---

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

// buildSyntheticAVMP4 constructs a valid non-fragmented MP4 with:
//   - Track 0: H.264 video (1280x720, 8 seconds, 2 keyframe GOPs at 0s and 4s)
//   - Track 1: AAC-LC stereo audio (48kHz, 8 seconds)
func buildSyntheticAVMP4() []byte {
	// 8 video frames @ 1fps (timescale 1000, delta 1000ms each) with sync frames at 1 and 5 (0s and 4s).
	videoSamples := make([][]byte, 8)
	for i := range videoSamples {
		nalType := byte(0x41) // non-IDR slice
		if i == 0 || i == 4 {
			nalType = 0x65 // IDR slice
		}
		nal := []byte{nalType, 0x88, 0x84, byte(i), 0xAA, 0xBB}
		sample := make([]byte, 4+len(nal))
		binary.BigEndian.PutUint32(sample[0:4], uint32(len(nal)))
		copy(sample[4:], nal)
		videoSamples[i] = sample
	}

	// 8 audio frames @ 1s each (timescale 48000, delta 48000) for clean deterministic timing.
	audioSamples := make([][]byte, 8)
	for i := range audioSamples {
		audioSamples[i] = []byte{0x21, 0x10, 0x04, 0x60, 0x8C, 0x1C, byte(i), 0x55}
	}

	avcC := makeSampleAVCC()
	esds := makeSampleESDS(2, 3, 2) // AAC-LC, 48kHz (idx=3), stereo (2ch)

	type trackDef struct {
		handler    string
		fourCC     string
		timescale  uint32
		delta      uint32
		width      uint16
		height     uint16
		channels   uint16
		sampleRate uint32
		lang       string
		cfgType    string
		cfgPayload []byte
		samples    [][]byte
		stss       []uint32
	}

	tracks := []trackDef{
		{
			handler:    "vide",
			fourCC:     "avc1",
			timescale:  1000,
			delta:      1000,
			width:      1280,
			height:     720,
			lang:       "und",
			cfgType:    "avcC",
			cfgPayload: avcC,
			samples:    videoSamples,
			stss:       []uint32{1, 5},
		},
		{
			handler:    "soun",
			fourCC:     "mp4a",
			timescale:  48000,
			delta:      48000,
			channels:   2,
			sampleRate: 48000,
			lang:       "eng",
			cfgType:    "esds",
			cfgPayload: esds,
			samples:    audioSamples,
		},
	}

	var ftypBuf bytes.Buffer
	writeMP4Box(&ftypBuf, "ftyp", func(b *bytes.Buffer) {
		b.WriteString("isom")
		_ = binary.Write(b, binary.BigEndian, uint32(0))
		b.WriteString("isom")
	})
	ftypBytes := ftypBuf.Bytes()

	mdatBase := len(ftypBytes) + 8
	var mdatPayload []byte
	chunkOffsets := make([][]uint32, len(tracks))
	for ti, tr := range tracks {
		offs := make([]uint32, len(tr.samples))
		for si, s := range tr.samples {
			offs[si] = uint32(mdatBase + len(mdatPayload))
			mdatPayload = append(mdatPayload, s...)
		}
		chunkOffsets[ti] = offs
	}

	var out bytes.Buffer
	out.Write(ftypBytes)
	writeMP4Box(&out, "mdat", func(b *bytes.Buffer) {
		b.Write(mdatPayload)
	})

	identityMatrix := []byte{
		0x00, 0x01, 0x00, 0x00, 0, 0, 0, 0, 0, 0, 0, 0,
		0, 0, 0, 0, 0x00, 0x01, 0x00, 0x00, 0, 0, 0, 0,
		0, 0, 0, 0, 0, 0, 0, 0, 0x40, 0x00, 0x00, 0x00,
	}

	writeMP4Box(&out, "moov", func(moov *bytes.Buffer) {
		writeMP4FullBox(moov, "mvhd", 0, 0, func(b *bytes.Buffer) {
			_ = binary.Write(b, binary.BigEndian, uint32(0))
			_ = binary.Write(b, binary.BigEndian, uint32(0))
			_ = binary.Write(b, binary.BigEndian, uint32(1000)) // timescale
			_ = binary.Write(b, binary.BigEndian, uint32(8000)) // duration 8s
			_ = binary.Write(b, binary.BigEndian, int32(0x00010000))
			_ = binary.Write(b, binary.BigEndian, int16(0x0100))
			b.Write(make([]byte, 10))
			b.Write(identityMatrix)
			b.Write(make([]byte, 24))
			_ = binary.Write(b, binary.BigEndian, uint32(len(tracks)+1))
		})

		for ti, tr := range tracks {
			writeMP4Box(moov, "trak", func(trak *bytes.Buffer) {
				writeMP4FullBox(trak, "tkhd", 0, 3, func(b *bytes.Buffer) {
					_ = binary.Write(b, binary.BigEndian, uint32(0))
					_ = binary.Write(b, binary.BigEndian, uint32(0))
					_ = binary.Write(b, binary.BigEndian, uint32(ti+1))
					_ = binary.Write(b, binary.BigEndian, uint32(0))
					_ = binary.Write(b, binary.BigEndian, uint32(8000))
					b.Write(make([]byte, 8))
					_ = binary.Write(b, binary.BigEndian, int16(0))
					_ = binary.Write(b, binary.BigEndian, int16(0))
					_ = binary.Write(b, binary.BigEndian, int16(0))
					_ = binary.Write(b, binary.BigEndian, uint16(0))
					b.Write(identityMatrix)
					_ = binary.Write(b, binary.BigEndian, uint32(tr.width)<<16)
					_ = binary.Write(b, binary.BigEndian, uint32(tr.height)<<16)
				})

				writeMP4Box(trak, "mdia", func(mdia *bytes.Buffer) {
					writeMP4FullBox(mdia, "mdhd", 0, 0, func(b *bytes.Buffer) {
						_ = binary.Write(b, binary.BigEndian, uint32(0))
						_ = binary.Write(b, binary.BigEndian, uint32(0))
						_ = binary.Write(b, binary.BigEndian, tr.timescale)
						_ = binary.Write(b, binary.BigEndian, uint32(len(tr.samples))*tr.delta)
						_ = binary.Write(b, binary.BigEndian, encodeLang(tr.lang))
						_ = binary.Write(b, binary.BigEndian, uint16(0))
					})

					writeMP4FullBox(mdia, "hdlr", 0, 0, func(b *bytes.Buffer) {
						_ = binary.Write(b, binary.BigEndian, uint32(0))
						b.WriteString(tr.handler)
						b.Write(make([]byte, 12))
						b.WriteByte(0)
					})

					writeMP4Box(mdia, "minf", func(minf *bytes.Buffer) {
						writeMP4Box(minf, "stbl", func(stbl *bytes.Buffer) {
							writeMP4FullBox(stbl, "stsd", 0, 0, func(b *bytes.Buffer) {
								_ = binary.Write(b, binary.BigEndian, uint32(1))
								writeMP4Box(b, tr.fourCC, func(se *bytes.Buffer) {
									if tr.handler == "vide" {
										se.Write(make([]byte, 6))
										_ = binary.Write(se, binary.BigEndian, uint16(1))
										se.Write(make([]byte, 16))
										_ = binary.Write(se, binary.BigEndian, tr.width)
										_ = binary.Write(se, binary.BigEndian, tr.height)
										_ = binary.Write(se, binary.BigEndian, uint32(0x00480000))
										_ = binary.Write(se, binary.BigEndian, uint32(0x00480000))
										_ = binary.Write(se, binary.BigEndian, uint32(0))
										_ = binary.Write(se, binary.BigEndian, uint16(1))
										se.Write(make([]byte, 32))
										_ = binary.Write(se, binary.BigEndian, uint16(0x0018))
										_ = binary.Write(se, binary.BigEndian, uint16(0xFFFF))
									} else {
										se.Write(make([]byte, 6))
										_ = binary.Write(se, binary.BigEndian, uint16(1))
										se.Write(make([]byte, 8))
										_ = binary.Write(se, binary.BigEndian, tr.channels)
										_ = binary.Write(se, binary.BigEndian, uint16(16))
										_ = binary.Write(se, binary.BigEndian, uint16(0))
										_ = binary.Write(se, binary.BigEndian, uint16(0))
										_ = binary.Write(se, binary.BigEndian, tr.sampleRate<<16)
									}
									writeMP4Box(se, tr.cfgType, func(cb *bytes.Buffer) {
										cb.Write(tr.cfgPayload)
									})
								})
							})

							writeMP4FullBox(stbl, "stts", 0, 0, func(b *bytes.Buffer) {
								_ = binary.Write(b, binary.BigEndian, uint32(1))
								_ = binary.Write(b, binary.BigEndian, uint32(len(tr.samples)))
								_ = binary.Write(b, binary.BigEndian, tr.delta)
							})

							if len(tr.stss) > 0 {
								writeMP4FullBox(stbl, "stss", 0, 0, func(b *bytes.Buffer) {
									_ = binary.Write(b, binary.BigEndian, uint32(len(tr.stss)))
									for _, idx := range tr.stss {
										_ = binary.Write(b, binary.BigEndian, idx)
									}
								})
							}

							writeMP4FullBox(stbl, "stsc", 0, 0, func(b *bytes.Buffer) {
								_ = binary.Write(b, binary.BigEndian, uint32(1))
								_ = binary.Write(b, binary.BigEndian, uint32(1))
								_ = binary.Write(b, binary.BigEndian, uint32(1))
								_ = binary.Write(b, binary.BigEndian, uint32(1))
							})

							writeMP4FullBox(stbl, "stsz", 0, 0, func(b *bytes.Buffer) {
								_ = binary.Write(b, binary.BigEndian, uint32(0))
								_ = binary.Write(b, binary.BigEndian, uint32(len(tr.samples)))
								for _, s := range tr.samples {
									_ = binary.Write(b, binary.BigEndian, uint32(len(s)))
								}
							})

							writeMP4FullBox(stbl, "stco", 0, 0, func(b *bytes.Buffer) {
								_ = binary.Write(b, binary.BigEndian, uint32(len(chunkOffsets[ti])))
								for _, off := range chunkOffsets[ti] {
									_ = binary.Write(b, binary.BigEndian, off)
								}
							})
						})
					})
				})
			})
		}
	})

	return out.Bytes()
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

func makeSampleESDS(aot, srIdx, ch int) []byte {
	asc := []byte{
		byte(aot<<3) | byte((srIdx>>1)&0x07),
		byte((srIdx&1)<<7) | byte((ch&0x0F)<<3),
	}
	// FullBox version/flags (4 zero bytes) + ES_Descriptor wrapping DecoderConfigDescriptor + DecoderSpecificInfo.
	return []byte{
		0, 0, 0, 0,
		0x03, 0x19, 0x00, 0x02, 0x00,
		0x04, 0x11, 0x40, 0x15, 0x00, 0x00, 0x00,
		0x00, 0x01, 0xF4, 0x00, 0x00, 0x01, 0xF4, 0x00,
		0x05, 0x02, asc[0], asc[1],
		0x06, 0x01, 0x02,
	}
}

func writeMP4Box(dst *bytes.Buffer, typ string, bodyFn func(*bytes.Buffer)) {
	var body bytes.Buffer
	bodyFn(&body)
	_ = binary.Write(dst, binary.BigEndian, uint32(8+body.Len()))
	dst.WriteString(typ)
	dst.Write(body.Bytes())
}

func writeMP4FullBox(dst *bytes.Buffer, typ string, version byte, flags uint32, bodyFn func(*bytes.Buffer)) {
	writeMP4Box(dst, typ, func(b *bytes.Buffer) {
		vf := (uint32(version) << 24) | (flags & 0x00FFFFFF)
		_ = binary.Write(b, binary.BigEndian, vf)
		bodyFn(b)
	})
}

func encodeLang(lang string) uint16 {
	if len(lang) != 3 {
		lang = "und"
	}
	return uint16((lang[0]-0x60)&0x1F)<<10 | uint16((lang[1]-0x60)&0x1F)<<5 | uint16((lang[2]-0x60)&0x1F)
}

func TestWriteErrorCustomPoolExhaustedInterface(t *testing.T) {
	rec := httptest.NewRecorder()
	writeError(rec, customRetryErr{})
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503, got %d", rec.Code)
	}
	if got := rec.Header().Get("Retry-After"); got != "5" {
		t.Fatalf("expected Retry-After: 5, got %q", got)
	}
	if !errors.Is(ErrPoolExhausted, ErrPoolExhausted) {
		t.Fatal("sentinel check failed")
	}
}

type customRetryErr struct{}

func (customRetryErr) Error() string          { return "busy" }
func (customRetryErr) PoolExhausted() bool    { return true }
func (customRetryErr) RetryAfterSeconds() int { return 5 }

type customPreemptedErr struct{}

func (customPreemptedErr) Error() string          { return "preempted" }
func (customPreemptedErr) RequestPreempted() bool { return true }

type customStreamIdleErr struct{}

func (customStreamIdleErr) Error() string    { return "idle" }
func (customStreamIdleErr) StreamIdle() bool { return true }

type customWorkerUnavailableErr struct{}

func (customWorkerUnavailableErr) Error() string           { return "no worker" }
func (customWorkerUnavailableErr) WorkerUnavailable() bool { return true }

func TestWriteErrorComputeSentinelAndInterfaceMapping(t *testing.T) {
	cases := []struct {
		name           string
		err            error
		wantStatus     int
		wantRetryAfter string
	}{
		{name: "sentinel_preempted", err: ErrRequestPreempted, wantStatus: http.StatusConflict},
		{name: "iface_preempted", err: fmt.Errorf("wrapped: %w", customPreemptedErr{}), wantStatus: http.StatusConflict},
		{name: "sentinel_stream_idle", err: ErrStreamIdle, wantStatus: http.StatusGatewayTimeout},
		{name: "iface_stream_idle", err: fmt.Errorf("wrapped: %w", customStreamIdleErr{}), wantStatus: http.StatusGatewayTimeout},
		{name: "sentinel_worker_unavailable", err: ErrWorkerUnavailable, wantStatus: http.StatusServiceUnavailable, wantRetryAfter: "2"},
		{name: "iface_worker_unavailable", err: fmt.Errorf("wrapped: %w", customWorkerUnavailableErr{}), wantStatus: http.StatusServiceUnavailable, wantRetryAfter: "2"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			writeError(rec, tc.err)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body=%q)", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if tc.wantRetryAfter != "" && rec.Header().Get("Retry-After") != tc.wantRetryAfter {
				t.Fatalf("Retry-After = %q, want %q", rec.Header().Get("Retry-After"), tc.wantRetryAfter)
			}
		})
	}
}

func TestServeHybridMasterSubpathAndPrefixResolution(t *testing.T) {
	mp4Bytes := buildSyntheticAVMP4()
	memStore, err := storage.NewMemoryBackendFromMap(map[string][]byte{
		"movies/demo.mp4": mp4Bytes,
	})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	defer func() { _ = memStore.Close() }()

	svc, err := NewService(Config{
		Signer:       newTestSigner(t),
		IndexBuilder: testGoMediaIndexBuilder{},
		Assets: &mapAssetResolver{
			assets: map[int64]AssetMeta{
				202: {
					AssetID:       202,
					LibraryID:     1,
					RelPath:       "movies/demo.mp4",
					FileSize:      int64(len(mp4Bytes)),
					Container:     "mp4",
					DurationMS:    8000,
					MediaRevision: 1,
					AudioTracks:   []TrackMeta{{Index: 1, Codec: "truehd", Channels: 6, IsDefault: true}},
				},
			},
			backend: memStore,
		},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	const profile = "hybrid-aac-2ch"
	const rawQuery = "ticket=tok123"

	cases := []struct {
		name            string
		reqPath         string
		forwardedPrefix string
		wantVideoURI    string
		forbidSubstr    string
	}{
		{
			name:         "reverse_proxy_subpath",
			reqPath:      "/proxy/goby/media/v1/assets/202/hybrid/" + profile + "/master.m3u8",
			wantVideoURI: "/proxy/goby/media/v1/assets/202/remux/video/main.m3u8?ticket=tok123",
		},
		{
			name:            "x_forwarded_prefix",
			reqPath:         "/media/v1/assets/202/hybrid/" + profile + "/master.m3u8",
			forwardedPrefix: "/goby",
			wantVideoURI:    "/goby/media/v1/assets/202/remux/video/main.m3u8?ticket=tok123",
		},
		{
			name:         "emby_mount_no_hardcoded_media_v1",
			reqPath:      "/emby/assets/202/hybrid/" + profile + "/master.m3u8",
			wantVideoURI: "/emby/assets/202/remux/video/main.m3u8?ticket=tok123",
			forbidSubstr: "/media/v1/",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tc.reqPath+"?"+rawQuery, nil)
			if tc.forwardedPrefix != "" {
				req.Header.Set("X-Forwarded-Prefix", tc.forwardedPrefix)
			}
			rec := httptest.NewRecorder()
			if err := svc.ServeHybridMaster(context.Background(), rec, req, 202, profile, rawQuery); err != nil {
				t.Fatalf("ServeHybridMaster: %v", err)
			}
			body := rec.Body.String()
			if !strings.Contains(body, tc.wantVideoURI) {
				t.Fatalf("expected video URI %q in master playlist:\n%s", tc.wantVideoURI, body)
			}
			if tc.forbidSubstr != "" && strings.Contains(body, tc.forbidSubstr) {
				t.Fatalf("master playlist must not contain hardcoded %q:\n%s", tc.forbidSubstr, body)
			}
		})
	}
}

func TestTranscodeSpecStatelessDecodeAndPropagation(t *testing.T) {
	// 1. Stateless multi-node propagation into Tier 2 (ServeHybridAudioSegment) and Tier 3 (ServeTranscodeSegment).
	memStore, err := storage.NewMemoryBackendFromMap(map[string][]byte{
		"movies/scope.mkv": []byte("exotic-unindexable-bytes"),
	})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	defer func() { _ = memStore.Close() }()

	mockTC := &mockTranscodeProvider{nodeTag: "spec-node-b"}
	svc, err := NewService(Config{
		Signer:     newTestSigner(t),
		Transcoder: mockTC,
		Assets: &mapAssetResolver{
			assets: map[int64]AssetMeta{
				404: {
					AssetID:       404,
					LibraryID:     1,
					RelPath:       "movies/scope.mkv",
					FileSize:      24,
					Container:     "mkv",
					DurationMS:    12_000,
					MediaRevision: 1,
					AudioTracks: []TrackMeta{
						{Index: 1, Codec: "eac3", Channels: 6, IsDefault: true},
						{Index: 2, Codec: "aac", Channels: 2, IsDefault: false},
					},
					Subtitles: []SubtitleMeta{
						{Index: 3, Codec: "pgs", IsExternal: false},
					},
				},
			},
			backend: memStore,
		},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	// Simulate Node A encoding canonical profile tokens and Node B (fresh svc with zero local cache) serving segments.
	tier3Spec := TranscodeSpec{
		VideoCodec:       "h264",
		AudioCodec:       "aac",
		TargetWidth:      1920,
		TargetHeight:     800,
		VideoBitrateBPS:  8_000_000,
		AudioChannels:    2,
		TargetBitDepth:   8,
		ToneMapSDR:       true,
		SelectedAudioIdx: 2,
		BurnSubtitleIdx:  3,
	}
	tier3Profile := playback.EncodeProfileToken(playback.ProfileSpec{
		Label:            "1080p-8m",
		VideoCodec:       tier3Spec.VideoCodec,
		AudioCodec:       tier3Spec.AudioCodec,
		TargetWidth:      tier3Spec.TargetWidth,
		TargetHeight:     tier3Spec.TargetHeight,
		VideoBitrateBPS:  tier3Spec.VideoBitrateBPS,
		AudioChannels:    tier3Spec.AudioChannels,
		TargetBitDepth:   tier3Spec.TargetBitDepth,
		ToneMapSDR:       tier3Spec.ToneMapSDR,
		SelectedAudioIdx: tier3Spec.SelectedAudioIdx,
		BurnSubtitleIdx:  tier3Spec.BurnSubtitleIdx,
	})

	tier2Spec := TranscodeSpec{
		VideoCodec:       "h264",
		AudioCodec:       "opus",
		TargetWidth:      1920,
		TargetHeight:     800,
		AudioChannels:    2,
		TargetBitDepth:   8,
		SelectedAudioIdx: 1,
		BurnSubtitleIdx:  -1,
	}
	tier2Profile := playback.EncodeProfileToken(playback.ProfileSpec{
		Label:            "hybrid",
		VideoCodec:       tier2Spec.VideoCodec,
		AudioCodec:       tier2Spec.AudioCodec,
		TargetWidth:      tier2Spec.TargetWidth,
		TargetHeight:     tier2Spec.TargetHeight,
		AudioChannels:    tier2Spec.AudioChannels,
		TargetBitDepth:   tier2Spec.TargetBitDepth,
		SelectedAudioIdx: tier2Spec.SelectedAudioIdx,
		BurnSubtitleIdx:  tier2Spec.BurnSubtitleIdx,
	})

	// Concurrent Lookup race stress check.
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 32 {
				got, ok := svc.LookupTranscodeSpec(tier3Profile)
				if !ok || got != tier3Spec {
					t.Errorf("concurrent LookupTranscodeSpec mismatch: got (%+v, %v)", got, ok)
				}
			}
		}()
	}
	wg.Wait()

	claims := ticket.Claims{UserID: 1, SessionID: 10, AssetID: 404, MediaRevision: 1, AllowTranscode: true}

	rec := httptest.NewRecorder()
	if err := svc.ServeTranscodeSegment(context.Background(), rec, httptest.NewRequest(http.MethodGet, "/", nil), claims, 404, tier3Profile, 0); err != nil {
		t.Fatalf("ServeTranscodeSegment: %v", err)
	}

	rec = httptest.NewRecorder()
	if err := svc.ServeHybridAudioSegment(context.Background(), rec, httptest.NewRequest(http.MethodGet, "/", nil), claims, 404, tier2Profile, "audio-1", 0); err != nil {
		t.Fatalf("ServeHybridAudioSegment: %v", err)
	}

	calls := mockTC.snapshotCalls()
	if len(calls) != 2 {
		t.Fatalf("expected 2 transcode calls, got %d", len(calls))
	}
	wantTier3VideoSpec := tier3Spec
	wantTier3VideoSpec.AudioCodec = ""
	wantTier3VideoSpec.AudioChannels = 0
	wantTier3VideoSpec.SelectedAudioIdx = -1
	if calls[0].Spec == nil || *calls[0].Spec != wantTier3VideoSpec {
		t.Fatalf("Tier 3 video-only TranscodeRequest.Spec mismatch: got %+v, want %+v", calls[0].Spec, wantTier3VideoSpec)
	}
	if calls[0].AudioTrackIdx != -1 || calls[0].Track != "video" {
		t.Fatalf("expected Tier 3 decoupled video-only (Track=video, AudioTrackIdx=-1), got Track=%q AudioTrackIdx=%d", calls[0].Track, calls[0].AudioTrackIdx)
	}
	if calls[1].Spec == nil || *calls[1].Spec != tier2Spec {
		t.Fatalf("Tier 2 TranscodeRequest.Spec mismatch: got %+v, want %+v", calls[1].Spec, tier2Spec)
	}
}

func TestDemuxWindowReaderBoundedGOPStream(t *testing.T) {
	// Build a 16-second (4 GOP x 4s) MP4 with substantial payloads so a single 4s
	// window is provably much smaller than the full file.
	mp4Bytes := buildMultiGOPSyntheticAVMP4(4, 4, 4096, 512)
	memStore, err := storage.NewMemoryBackendFromMap(map[string][]byte{
		"movies/4gop.mp4":   mp4Bytes,
		"movies/exotic.avi": bytes.Repeat([]byte("RIFF-AVI-EXOTIC-"), 64),
	})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	defer func() { _ = memStore.Close() }()

	mockTC := &mockTranscodeProvider{nodeTag: "demux-node"}
	svc, err := NewService(Config{
		Signer:       newTestSigner(t),
		Transcoder:   mockTC,
		IndexBuilder: testGoMediaIndexBuilder{},
		Assets: &mapAssetResolver{
			assets: map[int64]AssetMeta{
				501: {
					AssetID:       501,
					LibraryID:     1,
					RelPath:       "movies/4gop.mp4",
					FileSize:      int64(len(mp4Bytes)),
					Container:     "mp4",
					DurationMS:    16_000,
					MediaRevision: 1,
					AudioTracks:   []TrackMeta{{Index: 1, Codec: "aac", Language: "eng", Channels: 2, IsDefault: true}},
					Subtitles:     []SubtitleMeta{{Index: 2, Codec: "pgs", IsExternal: false}},
				},
				502: {
					AssetID:       502,
					LibraryID:     1,
					RelPath:       "movies/4gop.mp4",
					FileSize:      int64(len(mp4Bytes)),
					Container:     "mp4",
					DurationMS:    16_000,
					MediaRevision: 1,
					// Non-CMAF audio codec -> must NOT attach DemuxWindowReader!
					AudioTracks: []TrackMeta{{Index: 1, Codec: "truehd", Language: "eng", Channels: 8, IsDefault: true}},
				},
				503: {
					AssetID:       503,
					LibraryID:     1,
					RelPath:       "movies/exotic.avi",
					FileSize:      1024,
					Container:     "avi",
					DurationMS:    16_000,
					MediaRevision: 1,
					AudioTracks:   []TrackMeta{{Index: 1, Codec: "mp3", Channels: 2, IsDefault: true}},
				},
			},
			backend: memStore,
		},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	claims := ticket.Claims{UserID: 1, SessionID: 1, AssetID: 501, MediaRevision: 1, AllowTranscode: true}

	// 1. Tier 3 indexable MP4 -> DemuxWindowReader attached, streams bounded muxed fMP4 for [8000, 12000).
	rec := httptest.NewRecorder()
	if err := svc.ServeTranscodeSegment(context.Background(), rec, httptest.NewRequest(http.MethodGet, "/", nil), claims, 501, "1080p-8m-h264-aac-111111", 2); err != nil {
		t.Fatalf("ServeTranscodeSegment (indexable): %v", err)
	}
	calls := mockTC.snapshotCalls()
	if len(calls) != 1 {
		t.Fatalf("expected 1 call, got %d", len(calls))
	}
	if calls[0].DemuxWindowReader == nil || calls[0].DemuxInputFormat != "mp4" {
		t.Fatalf("expected DemuxWindowReader + DemuxInputFormat=mp4 for indexable MP4, got reader=%v fmt=%q", calls[0].DemuxWindowReader != nil, calls[0].DemuxInputFormat)
	}

	rc, preRollMS, err := calls[0].DemuxWindowReader(context.Background(), 8000, 4000)
	if err != nil {
		t.Fatalf("DemuxWindowReader [8000, 4000): %v", err)
	}
	if preRollMS != 0 {
		t.Fatalf("expected preRollMS=0 on GOP boundary 8000ms, got %d", preRollMS)
	}
	muxedWindow, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		t.Fatalf("ReadAll muxed window: %v", err)
	}

	// Verify mid-GOP startMS computes exact positive PreRollMS = startMS - selected[0].StartMS.
	midRC, midPreRollMS, err := calls[0].DemuxWindowReader(context.Background(), 9500, 4000)
	if err != nil {
		t.Fatalf("DemuxWindowReader [9500, 4000): %v", err)
	}
	_, _ = io.ReadAll(midRC)
	_ = midRC.Close()
	if midPreRollMS != 1500 {
		t.Fatalf("expected mid-GOP preRollMS=1500 (9500 - 8000), got %d", midPreRollMS)
	}

	boxes := collectTopLevelMP4Boxes(muxedWindow)
	if boxes["ftyp"] != 1 || boxes["moov"] != 1 || boxes["styp"] != 1 || boxes["moof"] != 1 || boxes["mdat"] != 1 {
		t.Fatalf("expected 1x ftyp/moov/styp/moof/mdat for single GOP window, got boxes=%v (len=%d)", boxes, len(muxedWindow))
	}
	if traks := countChildMP4Boxes(extractFirstTopLevelBox(muxedWindow, "moov"), "trak"); traks != 1 {
		t.Fatalf("expected 1 trak box (decoupled video-only) in Tier 3 init moov, got %d", traks)
	}
	if len(muxedWindow) >= len(mp4Bytes)/2 {
		t.Fatalf("expected bounded 1-GOP window (%d bytes) to be < half of full 4-GOP file (%d bytes)", len(muxedWindow), len(mp4Bytes))
	}
	if tfdt, ok := firstTFDTBaseDecodeTime(extractFirstTopLevelBox(muxedWindow, "moof")); !ok || tfdt != 8000 {
		t.Fatalf("expected first moof tfdt=8000ms for [8000,12000) window, got (%d, %v)", tfdt, ok)
	}

	// 2. Tier 2 indexable audio -> DemuxWindowReader produces 1-track audio fMP4 covering only [8000, 12000).
	rec = httptest.NewRecorder()
	if err := svc.ServeHybridAudioSegment(context.Background(), rec, httptest.NewRequest(http.MethodGet, "/", nil), claims, 501, "hybrid-h264-opus-222222", "audio-1", 2); err != nil {
		t.Fatalf("ServeHybridAudioSegment (indexable): %v", err)
	}
	calls = mockTC.snapshotCalls()
	audioReq := calls[len(calls)-1]
	if audioReq.DemuxWindowReader == nil || audioReq.DemuxInputFormat != "mp4" {
		t.Fatalf("expected audio DemuxWindowReader + mp4 format, got reader=%v fmt=%q", audioReq.DemuxWindowReader != nil, audioReq.DemuxInputFormat)
	}
	arc, audioPreRollMS, err := audioReq.DemuxWindowReader(context.Background(), 8000, 4000)
	if err != nil {
		t.Fatalf("audio DemuxWindowReader: %v", err)
	}
	if audioPreRollMS != 0 {
		t.Fatalf("expected audio preRollMS=0 on GOP boundary 8000ms, got %d", audioPreRollMS)
	}
	audioWindow, err := io.ReadAll(arc)
	_ = arc.Close()
	if err != nil {
		t.Fatalf("ReadAll audio window: %v", err)
	}
	audioBoxes := collectTopLevelMP4Boxes(audioWindow)
	if audioBoxes["ftyp"] != 1 || audioBoxes["moov"] != 1 || audioBoxes["moof"] != 1 {
		t.Fatalf("unexpected audio fMP4 boxes: %v", audioBoxes)
	}
	if traks := countChildMP4Boxes(extractFirstTopLevelBox(audioWindow, "moov"), "trak"); traks != 1 {
		t.Fatalf("expected 1 audio trak in Tier 2 init moov, got %d", traks)
	}
	if len(audioWindow) >= len(mp4Bytes)/4 {
		t.Fatalf("expected audio-only 1-GOP window (%d bytes) to be far smaller than full file (%d bytes)", len(audioWindow), len(mp4Bytes))
	}

	// 3. Non-CMAF audio (TrueHD) on an MP4: decoupled Tier 3 video-only STILL uses
	// Demux-at-Edge fMP4 video windowing, while Tier 2 audio-only falls back cleanly
	// (DemuxWindowReader == nil) because TrueHD is not CMAF-muxable.
	claims502 := ticket.Claims{UserID: 1, SessionID: 1, AssetID: 502, MediaRevision: 1, AllowTranscode: true}
	rec = httptest.NewRecorder()
	if err := svc.ServeTranscodeSegment(context.Background(), rec, httptest.NewRequest(http.MethodGet, "/", nil), claims502, 502, "1080p-8m-h264-aac-333333", 0); err != nil {
		t.Fatalf("ServeTranscodeSegment (truehd video-only): %v", err)
	}
	if last := mockTC.snapshotCalls()[len(mockTC.snapshotCalls())-1]; last.DemuxWindowReader == nil || last.DemuxInputFormat != "mp4" {
		t.Fatalf("expected decoupled video-only DemuxWindowReader for MP4 with TrueHD audio, got reader=%v fmt=%q", last.DemuxWindowReader != nil, last.DemuxInputFormat)
	}
	rec = httptest.NewRecorder()
	if err := svc.ServeHybridAudioSegment(context.Background(), rec, httptest.NewRequest(http.MethodGet, "/", nil), claims502, 502, "audio-aac-c2-an", "audio-1", 0); err != nil {
		t.Fatalf("ServeHybridAudioSegment (truehd): %v", err)
	}
	if last := mockTC.snapshotCalls()[len(mockTC.snapshotCalls())-1]; last.DemuxWindowReader != nil || last.DemuxInputFormat != "" {
		t.Fatalf("expected nil DemuxWindowReader for non-CMAF TrueHD audio track, got reader=%v fmt=%q", last.DemuxWindowReader != nil, last.DemuxInputFormat)
	}

	// 4. Embedded subtitle burn-in -> DemuxWindowReader must be nil so FFmpeg can read embedded subtitle stream.
	burnProfile := playback.EncodeProfileToken(playback.ProfileSpec{
		Label:            "720p-3m",
		VideoCodec:       "h264",
		AudioCodec:       "aac",
		TargetWidth:      1280,
		TargetHeight:     720,
		VideoBitrateBPS:  3_000_000,
		AudioChannels:    2,
		TargetBitDepth:   8,
		SelectedAudioIdx: 1,
		BurnSubtitleIdx:  2,
	})
	rec = httptest.NewRecorder()
	if err := svc.ServeTranscodeSegment(context.Background(), rec, httptest.NewRequest(http.MethodGet, "/", nil), claims, 501, burnProfile, 0); err != nil {
		t.Fatalf("ServeTranscodeSegment (burn-in): %v", err)
	}
	if last := mockTC.snapshotCalls()[len(mockTC.snapshotCalls())-1]; last.DemuxWindowReader != nil || last.DemuxInputFormat != "" {
		t.Fatalf("expected nil DemuxWindowReader for embedded subtitle burn-in, got reader=%v fmt=%q", last.DemuxWindowReader != nil, last.DemuxInputFormat)
	}

	// 5. Exotic container (.avi) -> DemuxWindowReader must be nil.
	claims503 := ticket.Claims{UserID: 1, SessionID: 1, AssetID: 503, MediaRevision: 1, AllowTranscode: true}
	rec = httptest.NewRecorder()
	if err := svc.ServeTranscodeSegment(context.Background(), rec, httptest.NewRequest(http.MethodGet, "/", nil), claims503, 503, "1080p-8m-h264-aac-444444", 0); err != nil {
		t.Fatalf("ServeTranscodeSegment (avi): %v", err)
	}
	if last := mockTC.snapshotCalls()[len(mockTC.snapshotCalls())-1]; last.DemuxWindowReader != nil || last.DemuxInputFormat != "" {
		t.Fatalf("expected nil DemuxWindowReader for exotic AVI container, got reader=%v fmt=%q", last.DemuxWindowReader != nil, last.DemuxInputFormat)
	}

	// 6. Direct openDemuxWindowStream cancellation safety check.
	cancelCtx, cancel := context.WithCancel(context.Background())
	streamRC, _, err := svc.openDemuxWindowStream(cancelCtx, AssetMeta{
		AssetID:       501,
		RelPath:       "movies/4gop.mp4",
		Container:     "mp4",
		DurationMS:    16_000,
		MediaRevision: 1,
		AudioTracks:   []TrackMeta{{Index: 1, Codec: "aac", Channels: 2, IsDefault: true}},
	}, memStore, 1, 0, 16_000)
	if err != nil {
		t.Fatalf("openDemuxWindowStream: %v", err)
	}
	cancel()
	_, _ = io.ReadAll(streamRC)
	_ = streamRC.Close()
}

func buildMultiGOPSyntheticAVMP4(numGOPs, framesPerGOP, videoPayloadBytes, audioPayloadBytes int) []byte {
	totalFrames := numGOPs * framesPerGOP
	videoSamples := make([][]byte, totalFrames)
	stss := make([]uint32, 0, numGOPs)
	for i := range totalFrames {
		nalType := byte(0x41)
		if i%framesPerGOP == 0 {
			nalType = 0x65
			stss = append(stss, uint32(i+1))
		}
		nal := make([]byte, max(6, videoPayloadBytes))
		nal[0] = nalType
		nal[1] = 0x88
		nal[2] = byte(i)
		sample := make([]byte, 4+len(nal))
		binary.BigEndian.PutUint32(sample[0:4], uint32(len(nal)))
		copy(sample[4:], nal)
		videoSamples[i] = sample
	}

	audioSamples := make([][]byte, totalFrames)
	for i := range totalFrames {
		s := make([]byte, max(8, audioPayloadBytes))
		s[0] = 0x21
		s[1] = 0x10
		s[2] = byte(i)
		audioSamples[i] = s
	}

	avcC := makeSampleAVCC()
	esds := makeSampleESDS(2, 3, 2)

	type trackDef struct {
		handler    string
		fourCC     string
		timescale  uint32
		delta      uint32
		width      uint16
		height     uint16
		channels   uint16
		sampleRate uint32
		lang       string
		cfgType    string
		cfgPayload []byte
		samples    [][]byte
		stss       []uint32
	}
	tracks := []trackDef{
		{
			handler: "vide", fourCC: "avc1", timescale: 1000, delta: 1000,
			width: 1280, height: 720, lang: "und",
			cfgType: "avcC", cfgPayload: avcC, samples: videoSamples, stss: stss,
		},
		{
			handler: "soun", fourCC: "mp4a", timescale: 48000, delta: 48000,
			channels: 2, sampleRate: 48000, lang: "eng",
			cfgType: "esds", cfgPayload: esds, samples: audioSamples,
		},
	}

	var ftypBuf bytes.Buffer
	writeMP4Box(&ftypBuf, "ftyp", func(b *bytes.Buffer) {
		b.WriteString("isom")
		_ = binary.Write(b, binary.BigEndian, uint32(0))
		b.WriteString("isom")
	})
	ftypBytes := ftypBuf.Bytes()

	mdatBase := len(ftypBytes) + 8
	var mdatPayload []byte
	chunkOffsets := make([][]uint32, len(tracks))
	for ti, tr := range tracks {
		offs := make([]uint32, len(tr.samples))
		for si, s := range tr.samples {
			offs[si] = uint32(mdatBase + len(mdatPayload))
			mdatPayload = append(mdatPayload, s...)
		}
		chunkOffsets[ti] = offs
	}

	var out bytes.Buffer
	out.Write(ftypBytes)
	writeMP4Box(&out, "mdat", func(b *bytes.Buffer) { b.Write(mdatPayload) })

	identityMatrix := []byte{
		0x00, 0x01, 0x00, 0x00, 0, 0, 0, 0, 0, 0, 0, 0,
		0, 0, 0, 0, 0x00, 0x01, 0x00, 0x00, 0, 0, 0, 0,
		0, 0, 0, 0, 0, 0, 0, 0, 0x40, 0x00, 0x00, 0x00,
	}
	durMS := uint32(totalFrames * 1000)

	writeMP4Box(&out, "moov", func(moov *bytes.Buffer) {
		writeMP4FullBox(moov, "mvhd", 0, 0, func(b *bytes.Buffer) {
			_ = binary.Write(b, binary.BigEndian, uint32(0))
			_ = binary.Write(b, binary.BigEndian, uint32(0))
			_ = binary.Write(b, binary.BigEndian, uint32(1000))
			_ = binary.Write(b, binary.BigEndian, durMS)
			_ = binary.Write(b, binary.BigEndian, int32(0x00010000))
			_ = binary.Write(b, binary.BigEndian, int16(0x0100))
			b.Write(make([]byte, 10))
			b.Write(identityMatrix)
			b.Write(make([]byte, 24))
			_ = binary.Write(b, binary.BigEndian, uint32(len(tracks)+1))
		})
		for ti, tr := range tracks {
			writeMP4Box(moov, "trak", func(trak *bytes.Buffer) {
				writeMP4FullBox(trak, "tkhd", 0, 3, func(b *bytes.Buffer) {
					_ = binary.Write(b, binary.BigEndian, uint32(0))
					_ = binary.Write(b, binary.BigEndian, uint32(0))
					_ = binary.Write(b, binary.BigEndian, uint32(ti+1))
					_ = binary.Write(b, binary.BigEndian, uint32(0))
					_ = binary.Write(b, binary.BigEndian, durMS)
					b.Write(make([]byte, 8))
					_ = binary.Write(b, binary.BigEndian, int16(0))
					_ = binary.Write(b, binary.BigEndian, int16(0))
					_ = binary.Write(b, binary.BigEndian, int16(0))
					_ = binary.Write(b, binary.BigEndian, uint16(0))
					b.Write(identityMatrix)
					_ = binary.Write(b, binary.BigEndian, uint32(tr.width)<<16)
					_ = binary.Write(b, binary.BigEndian, uint32(tr.height)<<16)
				})
				writeMP4Box(trak, "mdia", func(mdia *bytes.Buffer) {
					writeMP4FullBox(mdia, "mdhd", 0, 0, func(b *bytes.Buffer) {
						_ = binary.Write(b, binary.BigEndian, uint32(0))
						_ = binary.Write(b, binary.BigEndian, uint32(0))
						_ = binary.Write(b, binary.BigEndian, tr.timescale)
						_ = binary.Write(b, binary.BigEndian, uint32(len(tr.samples))*tr.delta)
						_ = binary.Write(b, binary.BigEndian, encodeLang(tr.lang))
						_ = binary.Write(b, binary.BigEndian, uint16(0))
					})
					writeMP4FullBox(mdia, "hdlr", 0, 0, func(b *bytes.Buffer) {
						_ = binary.Write(b, binary.BigEndian, uint32(0))
						b.WriteString(tr.handler)
						b.Write(make([]byte, 12))
						b.WriteByte(0)
					})
					writeMP4Box(mdia, "minf", func(minf *bytes.Buffer) {
						writeMP4Box(minf, "stbl", func(stbl *bytes.Buffer) {
							writeMP4FullBox(stbl, "stsd", 0, 0, func(b *bytes.Buffer) {
								_ = binary.Write(b, binary.BigEndian, uint32(1))
								writeMP4Box(b, tr.fourCC, func(se *bytes.Buffer) {
									if tr.handler == "vide" {
										se.Write(make([]byte, 6))
										_ = binary.Write(se, binary.BigEndian, uint16(1))
										se.Write(make([]byte, 16))
										_ = binary.Write(se, binary.BigEndian, tr.width)
										_ = binary.Write(se, binary.BigEndian, tr.height)
										_ = binary.Write(se, binary.BigEndian, uint32(0x00480000))
										_ = binary.Write(se, binary.BigEndian, uint32(0x00480000))
										_ = binary.Write(se, binary.BigEndian, uint32(0))
										_ = binary.Write(se, binary.BigEndian, uint16(1))
										se.Write(make([]byte, 32))
										_ = binary.Write(se, binary.BigEndian, uint16(0x0018))
										_ = binary.Write(se, binary.BigEndian, uint16(0xFFFF))
									} else {
										se.Write(make([]byte, 6))
										_ = binary.Write(se, binary.BigEndian, uint16(1))
										se.Write(make([]byte, 8))
										_ = binary.Write(se, binary.BigEndian, tr.channels)
										_ = binary.Write(se, binary.BigEndian, uint16(16))
										_ = binary.Write(se, binary.BigEndian, uint16(0))
										_ = binary.Write(se, binary.BigEndian, uint16(0))
										_ = binary.Write(se, binary.BigEndian, tr.sampleRate<<16)
									}
									writeMP4Box(se, tr.cfgType, func(cb *bytes.Buffer) { cb.Write(tr.cfgPayload) })
								})
							})
							writeMP4FullBox(stbl, "stts", 0, 0, func(b *bytes.Buffer) {
								_ = binary.Write(b, binary.BigEndian, uint32(1))
								_ = binary.Write(b, binary.BigEndian, uint32(len(tr.samples)))
								_ = binary.Write(b, binary.BigEndian, tr.delta)
							})
							if len(tr.stss) > 0 {
								writeMP4FullBox(stbl, "stss", 0, 0, func(b *bytes.Buffer) {
									_ = binary.Write(b, binary.BigEndian, uint32(len(tr.stss)))
									for _, idx := range tr.stss {
										_ = binary.Write(b, binary.BigEndian, idx)
									}
								})
							}
							writeMP4FullBox(stbl, "stsc", 0, 0, func(b *bytes.Buffer) {
								_ = binary.Write(b, binary.BigEndian, uint32(1))
								_ = binary.Write(b, binary.BigEndian, uint32(1))
								_ = binary.Write(b, binary.BigEndian, uint32(1))
								_ = binary.Write(b, binary.BigEndian, uint32(1))
							})
							writeMP4FullBox(stbl, "stsz", 0, 0, func(b *bytes.Buffer) {
								_ = binary.Write(b, binary.BigEndian, uint32(0))
								_ = binary.Write(b, binary.BigEndian, uint32(len(tr.samples)))
								for _, s := range tr.samples {
									_ = binary.Write(b, binary.BigEndian, uint32(len(s)))
								}
							})
							writeMP4FullBox(stbl, "stco", 0, 0, func(b *bytes.Buffer) {
								_ = binary.Write(b, binary.BigEndian, uint32(len(chunkOffsets[ti])))
								for _, off := range chunkOffsets[ti] {
									_ = binary.Write(b, binary.BigEndian, off)
								}
							})
						})
					})
				})
			})
		}
	})

	return out.Bytes()
}

func collectTopLevelMP4Boxes(data []byte) map[string]int {
	counts := make(map[string]int)
	off := 0
	for off+8 <= len(data) {
		sz := int(binary.BigEndian.Uint32(data[off : off+4]))
		typ := string(data[off+4 : off+8])
		if sz < 8 || off+sz > len(data) {
			break
		}
		counts[typ]++
		off += sz
	}
	return counts
}

func extractFirstTopLevelBox(data []byte, boxType string) []byte {
	off := 0
	for off+8 <= len(data) {
		sz := int(binary.BigEndian.Uint32(data[off : off+4]))
		typ := string(data[off+4 : off+8])
		if sz < 8 || off+sz > len(data) {
			break
		}
		if typ == boxType {
			return data[off+8 : off+sz]
		}
		off += sz
	}
	return nil
}

func countChildMP4Boxes(containerPayload []byte, boxType string) int {
	n := 0
	off := 0
	for off+8 <= len(containerPayload) {
		sz := int(binary.BigEndian.Uint32(containerPayload[off : off+4]))
		typ := string(containerPayload[off+4 : off+8])
		if sz < 8 || off+sz > len(containerPayload) {
			break
		}
		if typ == boxType {
			n++
		}
		off += sz
	}
	return n
}

func firstTFDTBaseDecodeTime(moofPayload []byte) (uint64, bool) {
	traf := extractFirstTopLevelBox(moofPayload, "traf")
	if len(traf) == 0 {
		return 0, false
	}
	tfdt := extractFirstTopLevelBox(traf, "tfdt")
	if len(tfdt) < 8 {
		return 0, false
	}
	version := tfdt[0]
	if version == 1 && len(tfdt) >= 12 {
		return binary.BigEndian.Uint64(tfdt[4:12]), true
	}
	return uint64(binary.BigEndian.Uint32(tfdt[4:8])), true
}

// buildVariableGOPSyntheticAVMP4 constructs a valid MP4 with variable natural-GOP
// durations (in milliseconds, one 1000ms video sample per second, keyframes at the
// start of each GOP) so Tier 1 video and Tier 2 hybrid audio playlist/schedule
// alignment can be asserted against non-4.0s boundaries.
func buildVariableGOPSyntheticAVMP4(gopDurationsSec []int) []byte {
	totalFrames := 0
	var stss []uint32
	for _, gopSec := range gopDurationsSec {
		stss = append(stss, uint32(totalFrames+1))
		totalFrames += gopSec
	}

	videoSamples := make([][]byte, totalFrames)
	syncSet := make(map[int]bool, len(stss))
	for _, s := range stss {
		syncSet[int(s-1)] = true
	}
	for i := range totalFrames {
		nalType := byte(0x41)
		if syncSet[i] {
			nalType = 0x65
		}
		nal := []byte{nalType, 0x88, byte(i), 0x11, 0x22, 0x33}
		sample := make([]byte, 4+len(nal))
		binary.BigEndian.PutUint32(sample[0:4], uint32(len(nal)))
		copy(sample[4:], nal)
		videoSamples[i] = sample
	}

	audioSamples := make([][]byte, totalFrames)
	for i := range totalFrames {
		audioSamples[i] = []byte{0x21, 0x10, byte(i), 0x00, 0xaa, 0xbb, 0xcc, 0xdd}
	}

	avcC := makeSampleAVCC()
	esds := makeSampleESDS(2, 3, 2)

	type trackDef struct {
		handler    string
		fourCC     string
		timescale  uint32
		delta      uint32
		width      uint16
		height     uint16
		channels   uint16
		sampleRate uint32
		lang       string
		cfgType    string
		cfgPayload []byte
		samples    [][]byte
		stss       []uint32
	}
	tracks := []trackDef{
		{
			handler: "vide", fourCC: "avc1", timescale: 1000, delta: 1000,
			width: 1280, height: 720, lang: "und",
			cfgType: "avcC", cfgPayload: avcC, samples: videoSamples, stss: stss,
		},
		{
			handler: "soun", fourCC: "mp4a", timescale: 48000, delta: 48000,
			channels: 2, sampleRate: 48000, lang: "eng",
			cfgType: "esds", cfgPayload: esds, samples: audioSamples,
		},
	}

	var ftypBuf bytes.Buffer
	writeMP4Box(&ftypBuf, "ftyp", func(b *bytes.Buffer) {
		b.WriteString("isom")
		_ = binary.Write(b, binary.BigEndian, uint32(0))
		b.WriteString("isom")
	})
	ftypBytes := ftypBuf.Bytes()

	mdatBase := len(ftypBytes) + 8
	var mdatPayload []byte
	chunkOffsets := make([][]uint32, len(tracks))
	for ti, tr := range tracks {
		offs := make([]uint32, len(tr.samples))
		for si, s := range tr.samples {
			offs[si] = uint32(mdatBase + len(mdatPayload))
			mdatPayload = append(mdatPayload, s...)
		}
		chunkOffsets[ti] = offs
	}

	var out bytes.Buffer
	out.Write(ftypBytes)
	writeMP4Box(&out, "mdat", func(b *bytes.Buffer) {
		b.Write(mdatPayload)
	})
	writeMP4Box(&out, "moov", func(moov *bytes.Buffer) {
		writeMP4FullBox(moov, "mvhd", 0, 0, func(b *bytes.Buffer) {
			_ = binary.Write(b, binary.BigEndian, uint32(0))
			_ = binary.Write(b, binary.BigEndian, uint32(0))
			_ = binary.Write(b, binary.BigEndian, uint32(1000))
			_ = binary.Write(b, binary.BigEndian, uint32(totalFrames*1000))
			_ = binary.Write(b, binary.BigEndian, uint32(0x00010000))
			_ = binary.Write(b, binary.BigEndian, uint16(0x0100))
			b.Write(make([]byte, 10))
			b.Write([]byte{
				0, 1, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0,
				0, 0, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0,
				0, 0, 0, 0, 0, 0, 0, 0, 0x40, 0, 0, 0,
			})
			b.Write(make([]byte, 24))
			_ = binary.Write(b, binary.BigEndian, uint32(len(tracks)+1))
		})

		for ti, tr := range tracks {
			writeMP4Box(moov, "trak", func(trak *bytes.Buffer) {
				writeMP4FullBox(trak, "tkhd", 0, 3, func(b *bytes.Buffer) {
					_ = binary.Write(b, binary.BigEndian, uint32(0))
					_ = binary.Write(b, binary.BigEndian, uint32(0))
					_ = binary.Write(b, binary.BigEndian, uint32(ti+1))
					_ = binary.Write(b, binary.BigEndian, uint32(0))
					_ = binary.Write(b, binary.BigEndian, uint32(totalFrames*1000))
					b.Write(make([]byte, 8))
					_ = binary.Write(b, binary.BigEndian, uint16(0))
					_ = binary.Write(b, binary.BigEndian, uint16(0))
					if tr.handler == "soun" {
						_ = binary.Write(b, binary.BigEndian, uint16(0x0100))
					} else {
						_ = binary.Write(b, binary.BigEndian, uint16(0))
					}
					_ = binary.Write(b, binary.BigEndian, uint16(0))
					b.Write([]byte{
						0, 1, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0,
						0, 0, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0,
						0, 0, 0, 0, 0, 0, 0, 0, 0x40, 0, 0, 0,
					})
					_ = binary.Write(b, binary.BigEndian, uint32(tr.width)<<16)
					_ = binary.Write(b, binary.BigEndian, uint32(tr.height)<<16)
				})
				writeMP4Box(trak, "mdia", func(mdia *bytes.Buffer) {
					writeMP4FullBox(mdia, "mdhd", 0, 0, func(b *bytes.Buffer) {
						_ = binary.Write(b, binary.BigEndian, uint32(0))
						_ = binary.Write(b, binary.BigEndian, uint32(0))
						_ = binary.Write(b, binary.BigEndian, tr.timescale)
						_ = binary.Write(b, binary.BigEndian, uint32(len(tr.samples))*tr.delta)
						_ = binary.Write(b, binary.BigEndian, encodeLang(tr.lang))
						_ = binary.Write(b, binary.BigEndian, uint16(0))
					})
					writeMP4FullBox(mdia, "hdlr", 0, 0, func(b *bytes.Buffer) {
						_ = binary.Write(b, binary.BigEndian, uint32(0))
						b.WriteString(tr.handler)
						b.Write(make([]byte, 12))
						b.WriteByte(0)
					})
					writeMP4Box(mdia, "minf", func(minf *bytes.Buffer) {
						writeMP4Box(minf, "stbl", func(stbl *bytes.Buffer) {
							writeMP4FullBox(stbl, "stsd", 0, 0, func(b *bytes.Buffer) {
								_ = binary.Write(b, binary.BigEndian, uint32(1))
								writeMP4Box(b, tr.fourCC, func(se *bytes.Buffer) {
									if tr.handler == "vide" {
										se.Write(make([]byte, 6))
										_ = binary.Write(se, binary.BigEndian, uint16(1))
										se.Write(make([]byte, 16))
										_ = binary.Write(se, binary.BigEndian, tr.width)
										_ = binary.Write(se, binary.BigEndian, tr.height)
										_ = binary.Write(se, binary.BigEndian, uint32(0x00480000))
										_ = binary.Write(se, binary.BigEndian, uint32(0x00480000))
										_ = binary.Write(se, binary.BigEndian, uint32(0))
										_ = binary.Write(se, binary.BigEndian, uint16(1))
										se.Write(make([]byte, 32))
										_ = binary.Write(se, binary.BigEndian, uint16(0x0018))
										_ = binary.Write(se, binary.BigEndian, uint16(0xFFFF))
									} else {
										se.Write(make([]byte, 6))
										_ = binary.Write(se, binary.BigEndian, uint16(1))
										se.Write(make([]byte, 8))
										_ = binary.Write(se, binary.BigEndian, tr.channels)
										_ = binary.Write(se, binary.BigEndian, uint16(16))
										_ = binary.Write(se, binary.BigEndian, uint16(0))
										_ = binary.Write(se, binary.BigEndian, uint16(0))
										_ = binary.Write(se, binary.BigEndian, tr.sampleRate<<16)
									}
									writeMP4Box(se, tr.cfgType, func(cb *bytes.Buffer) { cb.Write(tr.cfgPayload) })
								})
							})
							writeMP4FullBox(stbl, "stts", 0, 0, func(b *bytes.Buffer) {
								_ = binary.Write(b, binary.BigEndian, uint32(1))
								_ = binary.Write(b, binary.BigEndian, uint32(len(tr.samples)))
								_ = binary.Write(b, binary.BigEndian, tr.delta)
							})
							if len(tr.stss) > 0 {
								writeMP4FullBox(stbl, "stss", 0, 0, func(b *bytes.Buffer) {
									_ = binary.Write(b, binary.BigEndian, uint32(len(tr.stss)))
									for _, idx := range tr.stss {
										_ = binary.Write(b, binary.BigEndian, idx)
									}
								})
							}
							writeMP4FullBox(stbl, "stsc", 0, 0, func(b *bytes.Buffer) {
								_ = binary.Write(b, binary.BigEndian, uint32(1))
								_ = binary.Write(b, binary.BigEndian, uint32(1))
								_ = binary.Write(b, binary.BigEndian, uint32(1))
								_ = binary.Write(b, binary.BigEndian, uint32(1))
							})
							writeMP4FullBox(stbl, "stsz", 0, 0, func(b *bytes.Buffer) {
								_ = binary.Write(b, binary.BigEndian, uint32(0))
								_ = binary.Write(b, binary.BigEndian, uint32(len(tr.samples)))
								for _, s := range tr.samples {
									_ = binary.Write(b, binary.BigEndian, uint32(len(s)))
								}
							})
							writeMP4FullBox(stbl, "stco", 0, 0, func(b *bytes.Buffer) {
								_ = binary.Write(b, binary.BigEndian, uint32(len(chunkOffsets[ti])))
								for _, off := range chunkOffsets[ti] {
									_ = binary.Write(b, binary.BigEndian, off)
								}
							})
						})
					})
				})
			})
		}
	})
	return out.Bytes()
}

func extractExtInfLines(playlist string) []string {
	var out []string
	for _, line := range strings.Split(playlist, "\n") {
		if strings.HasPrefix(line, "#EXTINF:") {
			out = append(out, line)
		}
	}
	return out
}

func TestTier2HybridAudioNaturalGOPPlaylistAndScheduleAlignment(t *testing.T) {
	// Variable natural GOPs: 5s, 6s, 3s = 14s total (distinct from a 4.0s fixed grid!).
	mp4Bytes := buildVariableGOPSyntheticAVMP4([]int{5, 6, 3})
	memStore, err := storage.NewMemoryBackendFromMap(map[string][]byte{
		"movies/vargop.mp4": mp4Bytes,
		"movies/exotic.avi": []byte("RIFF\x00\x00\x00\x00AVI "),
	})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	defer func() { _ = memStore.Close() }()

	mockTC := &mockTranscodeProvider{nodeTag: "align-node"}
	svc, err := NewService(Config{
		Signer:       newTestSigner(t),
		Transcoder:   mockTC,
		IndexBuilder: testGoMediaIndexBuilder{},
		Assets: &mapAssetResolver{
			assets: map[int64]AssetMeta{
				601: {
					AssetID:       601,
					LibraryID:     1,
					RelPath:       "movies/vargop.mp4",
					FileSize:      int64(len(mp4Bytes)),
					Container:     "mp4",
					DurationMS:    14_000,
					MediaRevision: 1,
					AudioTracks: []TrackMeta{
						{Index: 1, Codec: "truehd", Language: "eng", Channels: 8, IsDefault: true},
					},
				},
				602: {
					AssetID:       602,
					LibraryID:     1,
					RelPath:       "movies/exotic.avi",
					FileSize:      12,
					Container:     "avi",
					DurationMS:    10_000,
					MediaRevision: 1,
					AudioTracks: []TrackMeta{
						{Index: 1, Codec: "ac3", Language: "eng", Channels: 6, IsDefault: true},
					},
				},
			},
			backend: memStore,
		},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	const profile = "hybrid-aac-2ch"

	// 1. Compare Tier 1 video playlist vs Tier 2 hybrid audio playlist:
	//    must emit IDENTICAL #EXTINF segment count and durations (5s, 6s, 3s).
	videoRec := httptest.NewRecorder()
	if err := svc.ServeRemuxPlaylist(context.Background(), videoRec, httptest.NewRequest(http.MethodGet, "/", nil), 601, "video", "ticket=tok1"); err != nil {
		t.Fatalf("ServeRemuxPlaylist: %v", err)
	}
	audioRec := httptest.NewRecorder()
	if err := svc.ServeHybridAudioPlaylist(context.Background(), audioRec, httptest.NewRequest(http.MethodGet, "/", nil), 601, profile, "audio-1", "ticket=tok1"); err != nil {
		t.Fatalf("ServeHybridAudioPlaylist: %v", err)
	}

	videoExtInf := extractExtInfLines(videoRec.Body.String())
	audioExtInf := extractExtInfLines(audioRec.Body.String())
	if len(videoExtInf) != 3 || len(audioExtInf) != 3 {
		t.Fatalf("expected 3 segments in both playlists, got video=%v audio=%v", videoExtInf, audioExtInf)
	}
	for i := range videoExtInf {
		if videoExtInf[i] != audioExtInf[i] {
			t.Fatalf("playlist mismatch at seg %d: video=%q audio=%q", i, videoExtInf[i], audioExtInf[i])
		}
	}
	if audioExtInf[0] != "#EXTINF:5.000," || audioExtInf[1] != "#EXTINF:6.000," || audioExtInf[2] != "#EXTINF:3.000," {
		t.Fatalf("unexpected natural-GOP EXTINF lines: %v", audioExtInf)
	}

	// 2. ServeHybridAudioSegment attaches exact natural-GOP SegmentSchedule + StartMS/DurationMS.
	claims := ticket.Claims{UserID: 7, SessionID: 77, AssetID: 601, MediaRevision: 1, AllowTranscode: true}
	rec := httptest.NewRecorder()
	if err := svc.ServeHybridAudioSegment(context.Background(), rec, httptest.NewRequest(http.MethodGet, "/", nil), claims, 601, profile, "audio-1", 1); err != nil {
		t.Fatalf("ServeHybridAudioSegment(seg=1): %v", err)
	}
	calls := mockTC.snapshotCalls()
	if len(calls) != 1 {
		t.Fatalf("expected 1 transcoder call, got %d", len(calls))
	}
	gotReq := calls[0]
	if gotReq.StartMS != 5000 || gotReq.DurationMS != 6000 {
		t.Fatalf("seg 1 StartMS/DurationMS = (%d, %d), want (5000, 6000)", gotReq.StartMS, gotReq.DurationMS)
	}
	if len(gotReq.SegmentSchedule) != 3 ||
		gotReq.SegmentSchedule[0].StartMS != 0 || gotReq.SegmentSchedule[0].EndMS != 5000 ||
		gotReq.SegmentSchedule[1].StartMS != 5000 || gotReq.SegmentSchedule[1].EndMS != 11000 ||
		gotReq.SegmentSchedule[2].StartMS != 11000 || gotReq.SegmentSchedule[2].EndMS != 14000 {
		t.Fatalf("unexpected TranscodeRequest.SegmentSchedule: %+v", gotReq.SegmentSchedule)
	}

	// 3. Init segment (-1) sets StartMS=0, DurationMS=0 and still attaches SegmentSchedule.
	rec = httptest.NewRecorder()
	if err := svc.ServeHybridAudioSegment(context.Background(), rec, httptest.NewRequest(http.MethodGet, "/", nil), claims, 601, profile, "audio-1", -1); err != nil {
		t.Fatalf("ServeHybridAudioSegment(init): %v", err)
	}
	initReq := mockTC.snapshotCalls()[1]
	if initReq.StartMS != 0 || initReq.DurationMS != 0 || len(initReq.SegmentSchedule) != 3 {
		t.Fatalf("init req unexpected: start=%d dur=%d schedLen=%d", initReq.StartMS, initReq.DurationMS, len(initReq.SegmentSchedule))
	}

	// 4. Out-of-range segment index returns ErrInvalidSegment.
	rec = httptest.NewRecorder()
	if err := svc.ServeHybridAudioSegment(context.Background(), rec, httptest.NewRequest(http.MethodGet, "/", nil), claims, 601, profile, "audio-1", 3); !errors.Is(err, ErrInvalidSegment) {
		t.Fatalf("expected ErrInvalidSegment for segIndex=3, got %v", err)
	}

	// 5. Non-CMAF-indexable container falls back cleanly to 4s fixed-grid playlist.
	aviRec := httptest.NewRecorder()
	if err := svc.ServeHybridAudioPlaylist(context.Background(), aviRec, httptest.NewRequest(http.MethodGet, "/", nil), 602, profile, "audio-1", "ticket=tok2"); err != nil {
		t.Fatalf("ServeHybridAudioPlaylist (avi fallback): %v", err)
	}
	aviExtInf := extractExtInfLines(aviRec.Body.String())
	if len(aviExtInf) != 3 || aviExtInf[0] != "#EXTINF:4.000," || aviExtInf[1] != "#EXTINF:4.000," || aviExtInf[2] != "#EXTINF:2.000," {
		t.Fatalf("expected fixed-grid fallback for non-indexable AVI, got %v", aviExtInf)
	}
}

type parsedMasterVariant struct {
	streamInf string
	uri       string
}

func parseMasterVariants(playlist string) []parsedMasterVariant {
	lines := strings.Split(playlist, "\n")
	var out []parsedMasterVariant
	for i := 0; i < len(lines); i++ {
		if strings.HasPrefix(lines[i], "#EXT-X-STREAM-INF:") && i+1 < len(lines) {
			out = append(out, parsedMasterVariant{
				streamInf: lines[i],
				uri:       strings.TrimSpace(lines[i+1]),
			})
		}
	}
	return out
}

func TestServeTranscodeMasterMultiRungABRLadder(t *testing.T) {
	memStore, err := storage.NewMemoryBackendFromMap(map[string][]byte{
		"movies/scope.mkv": []byte("synthetic-scope-media"),
	})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	defer func() { _ = memStore.Close() }()

	svc, err := NewService(Config{
		Signer: newTestSigner(t),
		Assets: &mapAssetResolver{
			assets: map[int64]AssetMeta{
				701: {
					AssetID:       701,
					LibraryID:     1,
					RelPath:       "movies/scope.mkv",
					FileSize:      21,
					Container:     "mkv",
					DurationMS:    12_000,
					MediaRevision: 1,
					Video:         &VideoTrackMeta{Index: 0, Codec: "hevc", Width: 3840, Height: 1600, BitDepth: 10},
					AudioTracks: []TrackMeta{
						{Index: 1, Codec: "aac", Language: "eng", Channels: 2, IsDefault: true},
						{Index: 2, Codec: "eac3", Language: "jpn", Channels: 6},
					},
				},
			},
			backend: memStore,
		},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	tok, _, err := svc.MintAssetTicket(ticket.Claims{
		UserID:         11,
		SessionID:      22,
		AssetID:        701,
		MediaRevision:  1,
		AllowTranscode: true,
	}, 10*time.Minute)
	if err != nil {
		t.Fatalf("MintAssetTicket: %v", err)
	}

	primarySpec := playback.ProfileSpec{
		Label:            "1080p-8m",
		VideoCodec:       "hevc",
		AudioCodec:       "opus",
		TargetWidth:      1920,
		TargetHeight:     800,
		VideoBitrateBPS:  8_000_000,
		AudioChannels:    6,
		TargetBitDepth:   10,
		ToneMapSDR:       true,
		SelectedAudioIdx: 2,
		BurnSubtitleIdx:  -1,
	}
	primaryProfile := playback.EncodeProfileToken(primarySpec)

	handler := svc.Handler()
	reqURL := fmt.Sprintf("/media/v1/assets/701/transcode/%s/master.m3u8?ticket=%s", primaryProfile, tok)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, reqURL, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET master.m3u8 status = %d, body = %s", rec.Code, rec.Body.String())
	}

	body := rec.Body.String()
	if strings.Contains(body, "..") {
		t.Fatalf("master playlist must not contain '..' path segments:\n%s", body)
	}

	variants := parseMasterVariants(body)
	if len(variants) != 4 {
		t.Fatalf("expected 4 ABR variants (primary + 1080p-4m, 720p-3m, 480p-1500k), got %d:\n%s", len(variants), body)
	}

	wantPrimaryCodecs := `CODECS="hvc1.2.4.L120.B0,opus"`

	// Variant 0 must be the planned primary rendition at relative "video/main.m3u8".
	if !strings.Contains(variants[0].streamInf, "BANDWIDTH=8000000") ||
		!strings.Contains(variants[0].streamInf, "RESOLUTION=1920x800") ||
		!strings.Contains(variants[0].streamInf, wantPrimaryCodecs) ||
		!strings.Contains(variants[0].streamInf, `AUDIO="audio"`) {
		t.Fatalf("unexpected primary STREAM-INF: %s", variants[0].streamInf)
	}
	if variants[0].uri != "video/main.m3u8?ticket="+tok {
		t.Fatalf("unexpected primary URI: %q", variants[0].uri)
	}

	wantLower := []struct {
		rungToken  string
		wantCodecs string
		bps        int64
		width      int
		height     int
	}{
		{
			rungToken:  "1080p-hevc-none-1920x800-b4000-c0-d10-tm1-an-sn",
			wantCodecs: `CODECS="hvc1.2.4.L120.B0,opus"`,
			bps:        4_000_000,
			width:      1920,
			height:     800,
		},
		{
			rungToken:  "720p-hevc-none-1280x534-b3000-c0-d10-tm1-an-sn",
			wantCodecs: `CODECS="hvc1.2.4.L93.B0,opus"`,
			bps:        3_000_000,
			width:      1280,
			height:     534,
		},
		{
			rungToken:  "480p-hevc-none-854x356-b1500-c0-d10-tm1-an-sn",
			wantCodecs: `CODECS="hvc1.2.4.L90.B0,opus"`,
			bps:        1_500_000,
			width:      854,
			height:     356,
		},
	}

	for i, want := range wantLower {
		v := variants[i+1]
		wantBW := fmt.Sprintf("BANDWIDTH=%d", want.bps)
		wantRes := fmt.Sprintf("RESOLUTION=%dx%d", want.width, want.height)
		if !strings.Contains(v.streamInf, wantBW) ||
			!strings.Contains(v.streamInf, wantRes) ||
			!strings.Contains(v.streamInf, want.wantCodecs) {
			t.Fatalf("variant %d STREAM-INF = %q, want %s %s %s", i+1, v.streamInf, wantBW, wantRes, want.wantCodecs)
		}
		pathPart, queryPart, ok := strings.Cut(v.uri, "?")
		if !ok || queryPart != "ticket="+tok {
			t.Fatalf("variant %d URI %q missing expected ticket query", i+1, v.uri)
		}
		rest, ok := strings.CutPrefix(pathPart, "/media/v1/assets/701/transcode/")
		if !ok {
			t.Fatalf("variant %d URI %q missing expected asset prefix", i+1, v.uri)
		}
		rungProfile, ok := strings.CutSuffix(rest, "/video/main.m3u8")
		if !ok || rungProfile != want.rungToken {
			t.Fatalf("variant %d rungProfile = %q, want %q", i+1, rungProfile, want.rungToken)
		}
		if !isValidProfileHash(rungProfile) {
			t.Fatalf("variant %d rungProfile %q fails isValidProfileHash", i+1, rungProfile)
		}

		// Verify stateless LookupTranscodeSpec on any node decodes exact video-only aspect-ratio & codec settings.
		regSpec, found := svc.LookupTranscodeSpec(rungProfile)
		if !found {
			t.Fatalf("expected stateless TranscodeSpec decode for %q", rungProfile)
		}
		if regSpec.VideoCodec != "hevc" || regSpec.AudioCodec != "" ||
			regSpec.TargetWidth != want.width || regSpec.TargetHeight != want.height ||
			regSpec.VideoBitrateBPS != want.bps || regSpec.AudioChannels != 0 ||
			regSpec.TargetBitDepth != 10 || !regSpec.ToneMapSDR ||
			regSpec.SelectedAudioIdx != -1 || regSpec.BurnSubtitleIdx != -1 {
			t.Fatalf("unexpected stateless TranscodeSpec for %q: %+v", rungProfile, regSpec)
		}

		// Verify sibling variant playlist is immediately servable with the same asset ticket.
		subRec := httptest.NewRecorder()
		handler.ServeHTTP(subRec, httptest.NewRequest(http.MethodGet, v.uri, nil))
		if subRec.Code != http.StatusOK {
			t.Fatalf("GET sibling ABR playlist %q status = %d, body = %s", v.uri, subRec.Code, subRec.Body.String())
		}
		if !strings.Contains(subRec.Body.String(), "seg/0.m4s") {
			t.Fatalf("sibling ABR playlist %q missing segments:\n%s", v.uri, subRec.Body.String())
		}
	}
}

func TestServeTranscodeMasterSingleVariantForBurnInAndLowestRung(t *testing.T) {
	memStore, err := storage.NewMemoryBackendFromMap(map[string][]byte{
		"movies/demo.mkv": []byte("synthetic-demo-media"),
	})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	defer func() { _ = memStore.Close() }()

	svc, err := NewService(Config{
		Signer: newTestSigner(t),
		Assets: &mapAssetResolver{
			assets: map[int64]AssetMeta{
				702: {
					AssetID:       702,
					LibraryID:     1,
					RelPath:       "movies/demo.mkv",
					FileSize:      20,
					Container:     "mkv",
					DurationMS:    10_000,
					MediaRevision: 1,
					AudioTracks:   []TrackMeta{{Index: 1, Codec: "aac", Channels: 2, IsDefault: true}},
				},
			},
			backend: memStore,
		},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	t.Run("burn_in_subtitle_emits_single_variant", func(t *testing.T) {
		burnProfile := playback.EncodeProfileToken(playback.ProfileSpec{
			Label:            "1080p-8m",
			VideoCodec:       "h264",
			AudioCodec:       "aac",
			TargetWidth:      1920,
			TargetHeight:     1080,
			VideoBitrateBPS:  8_000_000,
			AudioChannels:    2,
			TargetBitDepth:   8,
			SelectedAudioIdx: 1,
			BurnSubtitleIdx:  3,
		})

		req := httptest.NewRequest(http.MethodGet, "/media/v1/assets/702/transcode/"+burnProfile+"/master.m3u8?ticket=tok1", nil)
		rec := httptest.NewRecorder()
		if err := svc.ServeTranscodeMaster(context.Background(), rec, req, 702, burnProfile, "ticket=tok1"); err != nil {
			t.Fatalf("ServeTranscodeMaster: %v", err)
		}
		variants := parseMasterVariants(rec.Body.String())
		if len(variants) != 1 {
			t.Fatalf("expected 1 variant when BurnSubtitleIdx >= 0, got %d:\n%s", len(variants), rec.Body.String())
		}
		if variants[0].uri != "video/main.m3u8?ticket=tok1" {
			t.Fatalf("unexpected primary URI: %q", variants[0].uri)
		}
	})

	t.Run("lowest_rung_emits_single_variant", func(t *testing.T) {
		lowProfile := playback.EncodeProfileToken(playback.ProfileSpec{
			Label:            "480p-1500k",
			VideoCodec:       "h264",
			AudioCodec:       "aac",
			TargetWidth:      854,
			TargetHeight:     480,
			VideoBitrateBPS:  1_500_000,
			AudioChannels:    2,
			TargetBitDepth:   8,
			SelectedAudioIdx: 1,
			BurnSubtitleIdx:  -1,
		})

		req := httptest.NewRequest(http.MethodGet, "/media/v1/assets/702/transcode/"+lowProfile+"/master.m3u8?ticket=tok2", nil)
		rec := httptest.NewRecorder()
		if err := svc.ServeTranscodeMaster(context.Background(), rec, req, 702, lowProfile, "ticket=tok2"); err != nil {
			t.Fatalf("ServeTranscodeMaster: %v", err)
		}
		variants := parseMasterVariants(rec.Body.String())
		if len(variants) != 1 {
			t.Fatalf("expected 1 variant for 480p/1.5M primary, got %d:\n%s", len(variants), rec.Body.String())
		}
		if variants[0].uri != "video/main.m3u8?ticket=tok2" {
			t.Fatalf("unexpected primary URI: %q", variants[0].uri)
		}
	})
}

func TestServeTranscodeMasterABRForwardedPrefixAndSubpath(t *testing.T) {
	memStore, err := storage.NewMemoryBackendFromMap(map[string][]byte{
		"movies/demo.mkv": []byte("synthetic-demo-media"),
	})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	defer func() { _ = memStore.Close() }()

	svc, err := NewService(Config{
		Signer: newTestSigner(t),
		Assets: &mapAssetResolver{
			assets: map[int64]AssetMeta{
				703: {
					AssetID:       703,
					LibraryID:     1,
					RelPath:       "movies/demo.mkv",
					FileSize:      20,
					Container:     "mkv",
					DurationMS:    10_000,
					MediaRevision: 1,
					AudioTracks:   []TrackMeta{{Index: 1, Codec: "aac", Channels: 2, IsDefault: true}},
				},
			},
			backend: memStore,
		},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	profile := playback.EncodeProfileToken(playback.ProfileSpec{
		Label:            "1080p-8m",
		VideoCodec:       "h264",
		AudioCodec:       "aac",
		TargetWidth:      1920,
		TargetHeight:     1080,
		VideoBitrateBPS:  8_000_000,
		AudioChannels:    2,
		TargetBitDepth:   8,
		SelectedAudioIdx: 1,
		BurnSubtitleIdx:  -1,
	})

	cases := []struct {
		name            string
		reqPath         string
		forwardedPrefix string
		wantSiblingBase string
	}{
		{
			name:            "x_forwarded_prefix",
			reqPath:         "/media/v1/assets/703/transcode/" + profile + "/master.m3u8",
			forwardedPrefix: "/goby",
			wantSiblingBase: "/goby/media/v1/assets/703/transcode/",
		},
		{
			name:            "reverse_proxy_subpath",
			reqPath:         "/proxy/goby/media/v1/assets/703/transcode/" + profile + "/master.m3u8",
			wantSiblingBase: "/proxy/goby/media/v1/assets/703/transcode/",
		},
		{
			name:            "x_forwarded_prefix_not_duplicated",
			reqPath:         "/goby/media/v1/assets/703/transcode/" + profile + "/master.m3u8",
			forwardedPrefix: "/goby",
			wantSiblingBase: "/goby/media/v1/assets/703/transcode/",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tc.reqPath+"?ticket=tok99", nil)
			if tc.forwardedPrefix != "" {
				req.Header.Set("X-Forwarded-Prefix", tc.forwardedPrefix)
			}
			rec := httptest.NewRecorder()
			if err := svc.ServeTranscodeMaster(context.Background(), rec, req, 703, profile, "ticket=tok99"); err != nil {
				t.Fatalf("ServeTranscodeMaster: %v", err)
			}
			body := rec.Body.String()
			if strings.Contains(body, "..") {
				t.Fatalf("playlist must not contain '..':\n%s", body)
			}
			variants := parseMasterVariants(body)
			if len(variants) != 4 {
				t.Fatalf("expected 4 variants, got %d:\n%s", len(variants), body)
			}
			if variants[0].uri != "video/main.m3u8?ticket=tok99" {
				t.Fatalf("expected primary relative URI, got %q", variants[0].uri)
			}
			for i := 1; i < len(variants); i++ {
				if !strings.HasPrefix(variants[i].uri, tc.wantSiblingBase) {
					t.Fatalf("variant %d URI = %q, want prefix %q", i, variants[i].uri, tc.wantSiblingBase)
				}
				if strings.HasPrefix(variants[i].uri, "/goby/goby/") {
					t.Fatalf("variant %d URI duplicated forwarded prefix: %q", i, variants[i].uri)
				}
				if !strings.HasSuffix(variants[i].uri, "/video/main.m3u8?ticket=tok99") {
					t.Fatalf("variant %d URI missing video/main.m3u8?ticket=tok99: %q", i, variants[i].uri)
				}
			}
		})
	}
}

func TestServeTranscodeMasterABRRungsMatchPlaybackPlanAndPerRungCodecs(t *testing.T) {
	memStore, err := storage.NewMemoryBackendFromMap(map[string][]byte{
		"movies/4k-scope.mkv": []byte("synthetic-4k-scope"),
	})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	defer func() { _ = memStore.Close() }()

	svc, err := NewService(Config{
		Signer: newTestSigner(t),
		Assets: &mapAssetResolver{
			assets: map[int64]AssetMeta{
				710: {
					AssetID:       710,
					LibraryID:     1,
					RelPath:       "movies/4k-scope.mkv",
					FileSize:      18,
					Container:     "mkv",
					DurationMS:    60_000,
					MediaRevision: 1,
					Video:         &VideoTrackMeta{Index: 0, Codec: "hevc", Width: 3840, Height: 1600, BitDepth: 10},
					AudioTracks:   []TrackMeta{{Index: 1, Codec: "truehd", Channels: 8, IsDefault: true}},
				},
			},
			backend: memStore,
		},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	assetDesc := playback.AssetDescriptor{
		AssetID:       710,
		MediaRevision: 1,
		Container:     "mkv",
		DurationMS:    60_000,
		BitrateBPS:    50_000_000,
		Video:         &playback.VideoStream{Index: 0, Codec: "hevc", Width: 3840, Height: 1600, BitDepth: 10, HDR: true},
		AudioStreams:  []playback.AudioStream{{Index: 1, Codec: "truehd", Channels: 8, IsDefault: true}},
	}

	// User A starts at 2160p H.264 8-bit SDR tone-map -> ServeTranscodeMaster emits 1080p-8m, 1080p-4m, 720p-3m, 480p-1500k.
	plan2160, err := playback.Plan(playback.PlanRequest{
		Asset: assetDesc,
		Client: playback.ClientCapability{
			Containers:       []string{"mp4"},
			VideoCodecs:      []string{"h264"},
			AudioCodecs:      []string{"aac"},
			MaxWidth:         3840,
			MaxHeight:        2160,
			MaxBitrateBPS:    25_000_000,
			MaxAudioChannels: 2,
		},
		AllowTranscode: true,
	})
	if err != nil || plan2160.Tier != playback.TierWindowTranscode {
		t.Fatalf("plan2160 = (%+v, %v)", plan2160, err)
	}

	// User B starts directly capped at 720p/3M -> MUST match the EXACT 720p ABR rung token from User A's master.m3u8!
	plan720, err := playback.Plan(playback.PlanRequest{
		Asset: assetDesc,
		Client: playback.ClientCapability{
			Containers:       []string{"mp4"},
			VideoCodecs:      []string{"h264"},
			AudioCodecs:      []string{"aac"},
			MaxWidth:         1280,
			MaxHeight:        720,
			MaxBitrateBPS:    3_000_000,
			MaxAudioChannels: 2,
		},
		AllowTranscode: true,
	})
	if err != nil || plan720.Tier != playback.TierWindowTranscode {
		t.Fatalf("plan720 = (%+v, %v)", plan720, err)
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/media/v1/assets/710/transcode/"+plan2160.ProfileHash+"/master.m3u8?ticket=tok1", nil)
	if err := svc.ServeTranscodeMaster(context.Background(), rec, req, 710, plan2160.ProfileHash, "ticket=tok1"); err != nil {
		t.Fatalf("ServeTranscodeMaster: %v", err)
	}
	variants := parseMasterVariants(rec.Body.String())
	if len(variants) != 5 {
		t.Fatalf("expected 5 ABR variants (2160p + 4 lower rungs), got %d:\n%s", len(variants), rec.Body.String())
	}

	// Verify per-rung H.264 RFC 6381 levels: 4K=5.1 (33), 1080p=4.0 (28), 720p=3.1 (1F), 480p=3.0 (1E).
	wantH264Codecs := []string{
		`CODECS="avc1.640033,mp4a.40.2"`,
		`CODECS="avc1.640028,mp4a.40.2"`,
		`CODECS="avc1.640028,mp4a.40.2"`,
		`CODECS="avc1.64001F,mp4a.40.2"`,
		`CODECS="avc1.64001E,mp4a.40.2"`,
	}
	for i, want := range wantH264Codecs {
		if !strings.Contains(variants[i].streamInf, want) {
			t.Fatalf("variant %d STREAM-INF = %q, want %s", i, variants[i].streamInf, want)
		}
	}

	// Verify 720p ABR rung URI contains plan720.ProfileHash verbatim for cross-user segcache sharing!
	want720URI := fmt.Sprintf("/media/v1/assets/710/transcode/%s/video/main.m3u8?ticket=tok1", plan720.ProfileHash)
	if variants[3].uri != want720URI {
		t.Fatalf("720p ABR rung URI = %q, want %q (must match playback.Plan)", variants[3].uri, want720URI)
	}

	// Verify AV1 per-rung RFC 6381 levels across 4K, 1080p, 720p, 480p.
	if got := buildTranscodeRFC6381Codecs("av1", "opus", 3840, 2160, 10, true); got != "av01.0.12M.10,opus" {
		t.Fatalf("4K AV1 10-bit CODECS = %q, want av01.0.12M.10,opus", got)
	}
	if got := buildTranscodeRFC6381Codecs("av1", "aac", 1920, 1080, 8, true); got != "av01.0.08M.08,mp4a.40.2" {
		t.Fatalf("1080p AV1 8-bit CODECS = %q, want av01.0.08M.08,mp4a.40.2", got)
	}
	if got := buildTranscodeRFC6381Codecs("av1", "aac", 1280, 720, 8, false); got != "av01.0.05M.08" {
		t.Fatalf("720p AV1 video-only CODECS = %q, want av01.0.05M.08", got)
	}
	if got := buildTranscodeRFC6381Codecs("av1", "aac", 854, 480, 8, false); got != "av01.0.04M.08" {
		t.Fatalf("480p AV1 video-only CODECS = %q, want av01.0.04M.08", got)
	}
}

func TestResolveVideoTrackIndexPrefersAssetVideoIndex(t *testing.T) {
	// Video at track index 2 (e.g. audio at 0, cover art at 1) must be honored directly.
	asset := AssetMeta{
		Video:       &VideoTrackMeta{Index: 2, Codec: "h264"},
		AudioTracks: []TrackMeta{{Index: 0, Codec: "aac"}},
		Subtitles:   []SubtitleMeta{{Index: 3, Codec: "srt"}},
	}
	if got := resolveVideoTrackIndex(asset); got != 2 {
		t.Fatalf("resolveVideoTrackIndex = %d, want 2", got)
	}

	// Fallback when AssetMeta.Video is nil scans for first unused index.
	noVideoMeta := AssetMeta{
		AudioTracks: []TrackMeta{{Index: 0, Codec: "aac"}},
		Subtitles:   []SubtitleMeta{{Index: 1, Codec: "srt"}},
	}
	if got := resolveVideoTrackIndex(noVideoMeta); got != 2 {
		t.Fatalf("resolveVideoTrackIndex(nil Video) = %d, want 2", got)
	}
}

func TestTier1AndTier2RuntimeFallbackOnErrUnsupported(t *testing.T) {
	// Exotic/corrupt MKV bytes trigger cmaf.ErrUnsupported during pure-Go CMAF indexing.
	memStore, err := storage.NewMemoryBackendFromMap(map[string][]byte{
		"movies/no-cues.mkv": []byte("not-a-valid-cmaf-indexable-container-payload"),
	})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	defer func() { _ = memStore.Close() }()

	asset := AssetMeta{
		AssetID:       720,
		LibraryID:     1,
		RelPath:       "movies/no-cues.mkv",
		FileSize:      44,
		Container:     "mkv",
		DurationMS:    10_000,
		MediaRevision: 1,
		Video:         &VideoTrackMeta{Index: 0, Codec: "hevc", Width: 1920, Height: 800, BitDepth: 10, ColorTransfer: "smpte2084"},
		AudioTracks:   []TrackMeta{{Index: 1, Codec: "truehd", Channels: 8, IsDefault: true}},
	}
	resolver := &mapAssetResolver{
		assets:  map[int64]AssetMeta{720: asset},
		backend: memStore,
	}

	// 1. With Transcoder == nil: Tier 1 & Tier 2 must return cmaf.ErrUnsupported (HTTP 422).
	svcNoTC, err := NewService(Config{
		Signer:         newTestSigner(t),
		Assets:         resolver,
		GridDurationMS: 2000,
	})
	if err != nil {
		t.Fatalf("NewService(noTC): %v", err)
	}
	tokNoTC, _, err := svcNoTC.MintAssetTicket(ticket.Claims{UserID: 1, SessionID: 1, AssetID: 720, MediaRevision: 1, AllowTranscode: true}, 5*time.Minute)
	if err != nil {
		t.Fatalf("MintAssetTicket(noTC): %v", err)
	}
	hNoTC := svcNoTC.Handler()
	for _, p := range []string{
		fmt.Sprintf("/media/v1/assets/720/remux/master.m3u8?ticket=%s", tokNoTC),
		fmt.Sprintf("/media/v1/assets/720/remux/video/main.m3u8?ticket=%s", tokNoTC),
		fmt.Sprintf("/media/v1/assets/720/hybrid/hybrid-hevc-aac-1920x800-b0-c2-d10-tm0-a1-sn/master.m3u8?ticket=%s", tokNoTC),
		fmt.Sprintf("/media/v1/assets/720/hybrid/hybrid-hevc-aac-1920x800-b0-c2-d10-tm0-a1-sn/audio/audio-1/main.m3u8?ticket=%s", tokNoTC),
	} {
		rec := httptest.NewRecorder()
		hNoTC.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("GET %s without transcoder: status=%d, want 422 (body=%s)", p, rec.Code, rec.Body.String())
		}
	}
	if err := svcNoTC.ServeRemuxPlaylist(context.Background(), httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil), 720, "video", "ticket=t"); !errors.Is(err, cmaf.ErrUnsupported) {
		t.Fatalf("ServeRemuxPlaylist without transcoder: err=%v, want cmaf.ErrUnsupported", err)
	}

	// 2. With Transcoder != nil: Tier 1 master/playlist & Tier 2 master seamlessly fall back to Tier 3
	//    and all emitted /media/v1/assets/720/transcode/... URLs authorize cleanly with the SAME ticket.
	mockTC := &mockTranscodeProvider{nodeTag: "fallback-node"}
	svcTC, err := NewService(Config{
		Signer:         newTestSigner(t),
		Assets:         resolver,
		Transcoder:     mockTC,
		GridDurationMS: 2000,
	})
	if err != nil {
		t.Fatalf("NewService(withTC): %v", err)
	}
	tok, _, err := svcTC.MintAssetTicket(ticket.Claims{UserID: 1, SessionID: 2, AssetID: 720, MediaRevision: 1, AllowTranscode: true}, 5*time.Minute)
	if err != nil {
		t.Fatalf("MintAssetTicket: %v", err)
	}
	hTC := svcTC.Handler()

	// 2a. Tier 1 remux/master.m3u8 -> Tier 3 master.m3u8 -> follow variant URI -> follow seg/0.m4s (all HTTP 200!).
	remuxMasterRec := httptest.NewRecorder()
	hTC.ServeHTTP(remuxMasterRec, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/media/v1/assets/720/remux/master.m3u8?ticket=%s", tok), nil))
	if remuxMasterRec.Code != http.StatusOK {
		t.Fatalf("GET remux/master.m3u8 fallback status=%d body=%s", remuxMasterRec.Code, remuxMasterRec.Body.String())
	}
	if remuxMasterRec.Header().Get("X-Goby-Fallback-Tier") != string(playback.TierWindowTranscode) {
		t.Fatalf("expected X-Goby-Fallback-Tier=window_transcode, got %q", remuxMasterRec.Header().Get("X-Goby-Fallback-Tier"))
	}
	variants := parseMasterVariants(remuxMasterRec.Body.String())
	if len(variants) == 0 || !strings.HasPrefix(variants[0].uri, "/media/v1/assets/720/transcode/") {
		t.Fatalf("expected Tier 3 fallback master variant under /media/v1/assets/720/transcode/, got %+v", variants)
	}
	// Follow the primary fallback variant playlist using the exact same ticket.
	varRec := httptest.NewRecorder()
	hTC.ServeHTTP(varRec, httptest.NewRequest(http.MethodGet, variants[0].uri, nil))
	if varRec.Code != http.StatusOK || !strings.Contains(varRec.Body.String(), "#EXT-X-TARGETDURATION:2") {
		t.Fatalf("GET fallback variant %q status=%d body=%s", variants[0].uri, varRec.Code, varRec.Body.String())
	}

	// 2b. Tier 1 remux/video/main.m3u8 -> Tier 3 deterministic-grid playlist with absolute transcode init/seg URIs.
	remuxPlRec := httptest.NewRecorder()
	hTC.ServeHTTP(remuxPlRec, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/media/v1/assets/720/remux/video/main.m3u8?ticket=%s", tok), nil))
	if remuxPlRec.Code != http.StatusOK {
		t.Fatalf("GET remux/video/main.m3u8 fallback status=%d body=%s", remuxPlRec.Code, remuxPlRec.Body.String())
	}
	plBody := remuxPlRec.Body.String()
	if !strings.Contains(plBody, "/media/v1/assets/720/transcode/") || !strings.Contains(plBody, "#EXT-X-TARGETDURATION:2") {
		t.Fatalf("unexpected fallback remux playlist:\n%s", plBody)
	}
	// Extract first segment URI and verify it authorizes and serves HTTP 200 via the same ticket!
	var firstSegURI string
	for line := range strings.SplitSeq(plBody, "\n") {
		if strings.HasPrefix(line, "/media/v1/assets/720/transcode/") && strings.Contains(line, "/seg/0.m4s") {
			firstSegURI = strings.TrimSpace(line)
			break
		}
	}
	if firstSegURI == "" {
		t.Fatalf("fallback remux playlist missing seg/0.m4s URI:\n%s", plBody)
	}
	segRec := httptest.NewRecorder()
	hTC.ServeHTTP(segRec, httptest.NewRequest(http.MethodGet, firstSegURI, nil))
	if segRec.Code != http.StatusOK {
		t.Fatalf("GET fallback segment %q status=%d body=%s", firstSegURI, segRec.Code, segRec.Body.String())
	}

	// 2c. Tier 2 hybrid/{profile}/master.m3u8 -> Tier 3 master preserving opus audio codec from hybrid profile.
	hybridProfile := playback.EncodeProfileToken(playback.ProfileSpec{
		Label:            "hybrid",
		VideoCodec:       "hevc",
		AudioCodec:       "opus",
		TargetWidth:      1920,
		TargetHeight:     800,
		AudioChannels:    2,
		TargetBitDepth:   10,
		SelectedAudioIdx: 1,
		BurnSubtitleIdx:  -1,
	})
	hybRec := httptest.NewRecorder()
	hTC.ServeHTTP(hybRec, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/media/v1/assets/720/hybrid/%s/master.m3u8?ticket=%s", hybridProfile, tok), nil))
	if hybRec.Code != http.StatusOK {
		t.Fatalf("GET hybrid master fallback status=%d body=%s", hybRec.Code, hybRec.Body.String())
	}
	hybBody := hybRec.Body.String()
	hybVariants := parseMasterVariants(hybBody)
	if len(hybVariants) == 0 || !strings.Contains(hybVariants[0].uri, "-h264-none-1920x800-") || !strings.Contains(hybBody, "audio-opus-c2-an") || !strings.Contains(hybVariants[0].streamInf, "opus") {
		t.Fatalf("expected hybrid fallback to preserve opus audio and 1920x800 aspect ratio, got body:\n%s", hybBody)
	}
}

type countingSegStore struct {
	segcache.Store
	mu           sync.Mutex
	putCounts    map[segcache.SegmentKey]int
	getOrCompute int
}

func newCountingSegStore(t *testing.T) *countingSegStore {
	t.Helper()
	ring, err := segcache.NewRingStore(8<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	return &countingSegStore{
		Store:     ring,
		putCounts: make(map[segcache.SegmentKey]int),
	}
}

func (c *countingSegStore) Put(ctx context.Context, key segcache.SegmentKey, data []byte) error {
	c.mu.Lock()
	c.putCounts[key]++
	c.mu.Unlock()
	return c.Store.Put(ctx, key, data)
}

func (c *countingSegStore) GetOrCompute(ctx context.Context, key segcache.SegmentKey, compute func(context.Context) ([]byte, error)) ([]byte, error) {
	c.mu.Lock()
	c.getOrCompute++
	c.mu.Unlock()
	return c.Store.GetOrCompute(ctx, key, func(cctx context.Context) ([]byte, error) {
		data, err := compute(cctx)
		if err == nil && len(data) > 0 {
			c.mu.Lock()
			c.putCounts[key]++
			c.mu.Unlock()
		}
		return data, err
	})
}

func (c *countingSegStore) countFor(key segcache.SegmentKey) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.putCounts[key]
}

type selfCachingTranscoder struct {
	cache segcache.Store
	calls atomic.Int64
}

func (m *selfCachingTranscoder) CachesSegments() bool { return true }

func (m *selfCachingTranscoder) EnsureSegment(ctx context.Context, req TranscodeRequest) ([]byte, error) {
	m.calls.Add(1)
	data := []byte(fmt.Sprintf("self-cached:%s:%s:%d", req.Mode, req.Track, req.SegmentIndex))
	key := segcache.SegmentKey{
		AssetID:       req.Asset.AssetID,
		MediaRevision: req.Asset.MediaRevision,
		ProfileHash:   req.ProfileHash,
		Track:         req.Track,
		Index:         req.SegmentIndex,
	}
	if err := m.cache.Put(ctx, key, data); err != nil {
		return nil, err
	}
	return data, nil
}

func (m *selfCachingTranscoder) ServeProgressive(_ context.Context, w http.ResponseWriter, _ *http.Request, _ ProgressiveRequest) error {
	w.WriteHeader(http.StatusOK)
	return nil
}

func TestSelfCachingTranscoderSinglePutZeroDoubleUpload(t *testing.T) {
	memStore, err := storage.NewMemoryBackendFromMap(map[string][]byte{
		"movies/test.ts": []byte("dummy-mpegts-payload"),
	})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	defer func() { _ = memStore.Close() }()

	segStore := newCountingSegStore(t)
	tc := &selfCachingTranscoder{cache: segStore}
	svc, err := NewService(Config{
		Signer:   newTestSigner(t),
		Segments: segStore,
		Assets: &mapAssetResolver{
			assets: map[int64]AssetMeta{
				88: {
					AssetID:       88,
					LibraryID:     1,
					RelPath:       "movies/test.ts",
					FileSize:      20,
					Container:     "mpegts",
					DurationMS:    16000,
					MediaRevision: 1,
					AudioTracks:   []TrackMeta{{Index: 1, Codec: "dts", Channels: 6}},
				},
			},
			backend: memStore,
		},
		Transcoder:     tc,
		GridDurationMS: 4000,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	tok, _, err := svc.MintAssetTicket(ticket.Claims{
		UserID:         1,
		SessionID:      77,
		AssetID:        88,
		MediaRevision:  1,
		AllowTranscode: true,
	}, time.Hour)
	if err != nil {
		t.Fatalf("MintAssetTicket: %v", err)
	}
	h := svc.Handler()

	// 1. Tier 3 window_cmaf init.mp4 and seg/0.m4s: each must trigger exactly ONE Put!
	for _, path := range []string{
		fmt.Sprintf("/media/v1/assets/88/transcode/1080p-h264/init.mp4?ticket=%s", tok),
		fmt.Sprintf("/media/v1/assets/88/transcode/1080p-h264/seg/0.m4s?ticket=%s", tok),
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status=%d body=%s", path, rec.Code, rec.Body.String())
		}
		// Repeat request must hit segcache.Get directly without calling EnsureSegment again.
		rec2 := httptest.NewRecorder()
		h.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, path, nil))
		if rec2.Code != http.StatusOK || rec2.Body.String() != rec.Body.String() {
			t.Fatalf("repeat GET %s status=%d body=%q want %q", path, rec2.Code, rec2.Body.String(), rec.Body.String())
		}
	}

	// 2. Tier 2 audio_cmaf init.mp4 and seg/0.m4s: each must trigger exactly ONE Put!
	for _, path := range []string{
		fmt.Sprintf("/media/v1/assets/88/hybrid/hybrid-aac/audio/audio-1/init.mp4?ticket=%s", tok),
		fmt.Sprintf("/media/v1/assets/88/hybrid/hybrid-aac/audio/audio-1/seg/0.m4s?ticket=%s", tok),
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status=%d body=%s", path, rec.Code, rec.Body.String())
		}
		rec2 := httptest.NewRecorder()
		h.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, path, nil))
		if rec2.Code != http.StatusOK || rec2.Body.String() != rec.Body.String() {
			t.Fatalf("repeat GET %s status=%d body=%q want %q", path, rec2.Code, rec2.Body.String(), rec.Body.String())
		}
	}

	if tc.calls.Load() != 4 {
		t.Fatalf("expected 4 EnsureSegment calls (2 window + 2 hybrid audio), got %d", tc.calls.Load())
	}
	segStore.mu.Lock()
	goc := segStore.getOrCompute
	segStore.mu.Unlock()
	if goc != 0 {
		t.Fatalf("expected 0 GetOrCompute calls when CachesSegments()==true, got %d", goc)
	}
	for _, k := range []segcache.SegmentKey{
		{AssetID: 88, MediaRevision: 1, ProfileHash: "1080p-h264", Track: "video", Index: -1},
		{AssetID: 88, MediaRevision: 1, ProfileHash: "1080p-h264", Track: "video", Index: 0},
		{AssetID: 88, MediaRevision: 1, ProfileHash: "hybrid-aac", Track: "audio-1", Index: -1},
		{AssetID: 88, MediaRevision: 1, ProfileHash: "hybrid-aac", Track: "audio-1", Index: 0},
	} {
		if got := segStore.countFor(k); got != 1 {
			t.Fatalf("expected Put count == 1 for %+v (no double-Put), got %d", k, got)
		}
	}
}

type stubProgressiveTranscoder struct {
	streamFn func(ctx context.Context, req TranscodeRequest, writeChunk func([]byte) error) (bool, error)
}

func (s *stubProgressiveTranscoder) EnsureSegment(_ context.Context, _ TranscodeRequest) ([]byte, error) {
	return []byte("fallback-full"), nil
}

func (s *stubProgressiveTranscoder) ServeProgressive(_ context.Context, _ http.ResponseWriter, _ *http.Request, _ ProgressiveRequest) error {
	return nil
}

func (s *stubProgressiveTranscoder) StreamSegmentFrames(ctx context.Context, req TranscodeRequest, writePart func(mediaframe.Header, []byte) error) (bool, error) {
	partIdx := uint16(0)
	return s.streamFn(ctx, req, func(chunk []byte) error {
		flags := mediaframe.FlagVideo
		if partIdx == 0 {
			flags |= mediaframe.FlagIDR
		}
		hdr := mediaframe.Header{
			Type:      mediaframe.TypePart,
			Flags:     flags,
			SegIndex:  uint32(req.SegmentIndex),
			PartIndex: partIdx,
		}
		partIdx++
		return writePart(hdr, chunk)
	})
}

func TestColdProgressiveStreamNoStoreAndAbortOnTruncation(t *testing.T) {
	tmpDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmpDir, "movie.mkv"), []byte("dummy"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	memStore, err := storage.NewPOSIXBackend(tmpDir)
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}
	defer func() { _ = memStore.Close() }()
	segStore, err := segcache.NewRingStore(4<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}

	var failMidStream atomic.Bool
	tc := &stubProgressiveTranscoder{
		streamFn: func(_ context.Context, _ TranscodeRequest, writeChunk func([]byte) error) (bool, error) {
			if err := writeChunk([]byte("chunk-0-")); err != nil {
				return false, err
			}
			if failMidStream.Load() {
				return false, io.ErrUnexpectedEOF
			}
			if err := writeChunk([]byte("chunk-1")); err != nil {
				return false, err
			}
			return false, nil
		},
	}

	svc, err := NewService(Config{
		Signer: newTestSigner(t),
		Assets: &mapAssetResolver{
			assets: map[int64]AssetMeta{
				901: {AssetID: 901, RelPath: "movie.mkv", Container: "mkv", DurationMS: 12_000, MediaRevision: 1},
			},
			backend: memStore,
		},
		Segments:       segStore,
		Transcoder:     tc,
		GridDurationMS: 4000,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	tok, _, err := svc.MintAssetTicket(ticket.Claims{
		UserID:         1,
		SessionID:      1,
		AssetID:        901,
		MediaRevision:  1,
		AllowTranscode: true,
	}, 5*time.Minute)
	if err != nil {
		t.Fatalf("MintAssetTicket: %v", err)
	}

	srv := httptest.NewServer(svc.Handler())
	defer srv.Close()

	// 1. Mid-stream truncation after headers written MUST abort the HTTP connection
	// (no clean chunked 0\r\n\r\n EOF), send Cache-Control: no-store, and NOT poison segcache.
	failMidStream.Store(true)
	resp, err := srv.Client().Get(fmt.Sprintf("%s/media/v1/assets/901/transcode/1080p-h264/seg/0.m4s?ticket=%s", srv.URL, tok))
	if err != nil {
		t.Fatalf("GET truncated seg0: %v", err)
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "no-store" || strings.Contains(cc, "immutable") {
		t.Fatalf("cold streaming Cache-Control = %q, want no-store (never immutable)", cc)
	}
	_, readErr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if readErr == nil {
		t.Fatal("expected HTTP read error on aborted truncated stream, got clean EOF")
	}
	key0 := segcache.SegmentKey{AssetID: 901, MediaRevision: 1, ProfileHash: "1080p-h264", Track: "video", Index: 0}
	if _, cacheErr := segStore.Get(context.Background(), key0); !errors.Is(cacheErr, segcache.ErrNotFound) {
		t.Fatalf("truncated segment poisoned segcache: err=%v", cacheErr)
	}

	// 2. Clean cold progressive stream sends Cache-Control: no-store and populates segcache.
	failMidStream.Store(false)
	resp2, err := srv.Client().Get(fmt.Sprintf("%s/media/v1/assets/901/transcode/1080p-h264/seg/0.m4s?ticket=%s", srv.URL, tok))
	if err != nil {
		t.Fatalf("GET clean cold seg0: %v", err)
	}
	body2, readErr2 := io.ReadAll(resp2.Body)
	_ = resp2.Body.Close()
	if readErr2 != nil || resp2.StatusCode != http.StatusOK || string(body2) != "chunk-0-chunk-1" {
		t.Fatalf("cold seg0 = (%d, %q, %v)", resp2.StatusCode, string(body2), readErr2)
	}
	if cc := resp2.Header.Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("cold progressive Cache-Control = %q, want no-store", cc)
	}

	// 3. Subsequent warm segcache hit serves exact Content-Length + Cache-Control: immutable.
	resp3, err := srv.Client().Get(fmt.Sprintf("%s/media/v1/assets/901/transcode/1080p-h264/seg/0.m4s?ticket=%s", srv.URL, tok))
	if err != nil {
		t.Fatalf("GET warm seg0: %v", err)
	}
	body3, readErr3 := io.ReadAll(resp3.Body)
	_ = resp3.Body.Close()
	if readErr3 != nil || resp3.StatusCode != http.StatusOK || string(body3) != "chunk-0-chunk-1" {
		t.Fatalf("warm seg0 = (%d, %q, %v)", resp3.StatusCode, string(body3), readErr3)
	}
	if cc := resp3.Header.Get("Cache-Control"); cc != cacheControlImmutable {
		t.Fatalf("warm hit Cache-Control = %q, want %q", cc, cacheControlImmutable)
	}
	if cl := resp3.Header.Get("Content-Length"); cl != fmt.Sprintf("%d", len("chunk-0-chunk-1")) {
		t.Fatalf("warm hit Content-Length = %q, want %d", cl, len("chunk-0-chunk-1"))
	}
}

func TestAssetTicketGrantEnforcementAndStaleRevisionRejection(t *testing.T) {
	tmpDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmpDir, "movie.mkv"), []byte("direct-movie-payload"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	memStore, err := storage.NewPOSIXBackend(tmpDir)
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}
	defer func() { _ = memStore.Close() }()
	resolver := &mapAssetResolver{
		assets: map[int64]AssetMeta{
			950: {
				AssetID:       950,
				RelPath:       "movie.mkv",
				Container:     "mkv",
				DurationMS:    16_000,
				MediaRevision: 2,
			},
		},
		backend: memStore,
	}
	svc, err := NewService(Config{
		Signer:         newTestSigner(t),
		Assets:         resolver,
		Transcoder:     &mockTranscodeProvider{nodeTag: "grant-test"},
		GridDurationMS: 4000,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	h := svc.Handler()

	profile4M := playback.EncodeProfileToken(playback.ProfileSpec{
		Label: "1080p-4m", VideoCodec: "h264", AudioCodec: "aac",
		TargetWidth: 1920, TargetHeight: 1080, VideoBitrateBPS: 4_000_000,
		AudioChannels: 2, TargetBitDepth: 8, SelectedAudioIdx: 1, BurnSubtitleIdx: -1,
	})
	profile720 := playback.EncodeProfileToken(playback.ProfileSpec{
		Label: "720p-3m", VideoCodec: "h264", AudioCodec: "aac",
		TargetWidth: 1280, TargetHeight: 720, VideoBitrateBPS: 3_000_000,
		AudioChannels: 2, TargetBitDepth: 8, SelectedAudioIdx: 1, BurnSubtitleIdx: -1,
	})
	profile20M := playback.EncodeProfileToken(playback.ProfileSpec{
		Label: "2160p-20m", VideoCodec: "hevc", AudioCodec: "aac",
		TargetWidth: 3840, TargetHeight: 2160, VideoBitrateBPS: 20_000_000,
		AudioChannels: 2, TargetBitDepth: 10, SelectedAudioIdx: 1, BurnSubtitleIdx: -1,
	})
	profile8M := playback.EncodeProfileToken(playback.ProfileSpec{
		Label: "1080p-8m", VideoCodec: "h264", AudioCodec: "aac",
		TargetWidth: 1920, TargetHeight: 1080, VideoBitrateBPS: 8_000_000,
		AudioChannels: 2, TargetBitDepth: 8, SelectedAudioIdx: 1, BurnSubtitleIdx: -1,
	})

	// 1. Direct-only ticket cannot invoke /transcode or /hybrid.
	directTok, _, err := svc.MintAssetTicket(ticket.Claims{
		UserID: 1, SessionID: 1, AssetID: 950, MediaRevision: 2,
		AllowDirect: true, AllowTranscode: false,
	}, 5*time.Minute)
	if err != nil {
		t.Fatalf("MintAssetTicket(direct): %v", err)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/media/v1/assets/950/direct?ticket="+directTok, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("direct ticket /direct status=%d, want 200", rec.Code)
	}
	for _, p := range []string{
		"/media/v1/assets/950/transcode/" + profile4M + "/seg/0.m4s?ticket=" + directTok,
		"/media/v1/assets/950/hybrid/" + profile4M + "/master.m3u8?ticket=" + directTok,
	} {
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		if rec.Code != http.StatusForbidden {
			t.Fatalf("direct-only ticket %s status=%d, want 403", p, rec.Code)
		}
	}

	// 2. Ladder-bounded transcode ticket (1080p, 4Mbps, AllowDirect=false):
	//    - /direct -> 403
	//    - 1080p-4m and 720p-3m -> 200
	//    - 1080p-8m (bitrate bypass), 2160p-20m (width+bitrate bypass), non-canonical, and out-of-bounds token -> 403
	tcTok, _, err := svc.MintAssetTicket(ticket.Claims{
		UserID: 1, SessionID: 2, AssetID: 950, MediaRevision: 2,
		AllowDirect: false, AllowTranscode: true,
		MaxVideoWidth: 1920, MaxVideoHeight: 1080, MaxBitrateBPS: 4_000_000,
	}, 5*time.Minute)
	if err != nil {
		t.Fatalf("MintAssetTicket(tc): %v", err)
	}
	for _, okPath := range []string{
		"/media/v1/assets/950/transcode/" + profile4M + "/seg/0.m4s?ticket=" + tcTok,
		"/media/v1/assets/950/transcode/" + profile720 + "/seg/0.m4s?ticket=" + tcTok,
	} {
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, okPath, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("in-grant %s status=%d, want 200 (body=%s)", okPath, rec.Code, rec.Body.String())
		}
	}
	for _, badPath := range []string{
		"/media/v1/assets/950/direct?ticket=" + tcTok,
		"/media/v1/assets/950/transcode/" + profile8M + "/seg/0.m4s?ticket=" + tcTok,
		"/media/v1/assets/950/transcode/" + profile20M + "/seg/0.m4s?ticket=" + tcTok,
		"/media/v1/assets/950/transcode/custom-forged-profile/seg/0.m4s?ticket=" + tcTok,
		"/media/v1/assets/950/transcode/8k-h264-aac-16384x16384-b500000-c32-d12-tm0-a1-sn/seg/0.m4s?ticket=" + tcTok,
	} {
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, badPath, nil))
		if rec.Code != http.StatusForbidden {
			t.Fatalf("out-of-grant %s status=%d, want 403", badPath, rec.Code)
		}
	}

	// 3. Exact AllowedProfile lock rejects even lower rungs.
	lockedTok, _, err := svc.MintAssetTicket(ticket.Claims{
		UserID: 1, SessionID: 3, AssetID: 950, MediaRevision: 2,
		AllowTranscode: true, AllowedProfile: profile4M,
	}, 5*time.Minute)
	if err != nil {
		t.Fatalf("MintAssetTicket(locked): %v", err)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/media/v1/assets/950/transcode/"+profile4M+"/seg/0.m4s?ticket="+lockedTok, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("AllowedProfile exact match status=%d, want 200", rec.Code)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/media/v1/assets/950/transcode/"+profile720+"/seg/0.m4s?ticket="+lockedTok, nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("AllowedProfile mismatch status=%d, want 403", rec.Code)
	}

	// 4. Stale MediaRevision (ticket=1 vs asset=2) -> 403 Forbidden across all routes.
	staleTok, _, err := svc.MintAssetTicket(ticket.Claims{
		UserID: 1, SessionID: 4, AssetID: 950, MediaRevision: 1,
		AllowDirect: true, AllowTranscode: true,
	}, 5*time.Minute)
	if err != nil {
		t.Fatalf("MintAssetTicket(stale): %v", err)
	}
	for _, p := range []string{
		"/media/v1/assets/950/direct?ticket=" + staleTok,
		"/media/v1/assets/950/transcode/" + profile4M + "/seg/0.m4s?ticket=" + staleTok,
		"/media/v1/assets/950/hybrid/" + profile4M + "/master.m3u8?ticket=" + staleTok,
	} {
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		if rec.Code != http.StatusForbidden {
			t.Fatalf("stale MediaRevision %s status=%d, want 403", p, rec.Code)
		}
	}
}

func TestServeTrickplayBIF(t *testing.T) {
	ctx := context.Background()
	signer := newTestSigner(t)
	blobs := blob.NewMemoryStore()
	memBackend := storage.NewMemoryBackend()

	var bifBuf bytes.Buffer
	if err := bif.Encode(&bifBuf, 10_000, [][]byte{
		{0xFF, 0xD8, 0xFF, 0xE0, 0x01, 0xFF, 0xD9},
		{0xFF, 0xD8, 0xFF, 0xE0, 0x02, 0xFF, 0xD9},
	}); err != nil {
		t.Fatalf("bif.Encode: %v", err)
	}
	bifKey, _, err := blobs.Put(ctx, bytes.NewReader(bifBuf.Bytes()))
	if err != nil {
		t.Fatalf("blobs.Put: %v", err)
	}

	resolver := &mapAssetResolver{
		backend: memBackend,
		assets: map[int64]AssetMeta{
			101: {
				AssetID:       101,
				ItemID:        10,
				LibraryID:     1,
				RelPath:       "Movies/WithBIF.mkv",
				MediaRevision: 1,
				Attachments: []AttachmentMeta{
					{Filename: TrickplayBIFFilename, MimeType: ContentTypeBIF, BlobKey: bifKey},
				},
			},
			102: {
				AssetID:       102,
				ItemID:        11,
				LibraryID:     1,
				RelPath:       "Movies/WithoutBIF.mkv",
				MediaRevision: 1,
			},
		},
	}

	svc, err := NewService(Config{
		Signer: signer,
		Assets: resolver,
		Blobs:  blobs,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	h := svc.Handler()

	// 1. Missing ticket -> 401 Unauthorized.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/media/v1/assets/101/trickplay.bif", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("no-ticket status = %d, want 401", rec.Code)
	}

	// 2. Valid asset ticket serves immutable application/x-bif payload.
	tok101, _, err := svc.MintAssetTicket(ticket.Claims{
		UserID: 1, SessionID: 10, AssetID: 101, MediaRevision: 1,
	}, 5*time.Minute)
	if err != nil {
		t.Fatalf("MintAssetTicket(101): %v", err)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/media/v1/assets/101/trickplay.bif?ticket="+tok101, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("trickplay.bif status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	if gotCT := rec.Header().Get("Content-Type"); gotCT != ContentTypeBIF {
		t.Fatalf("Content-Type = %q, want %q", gotCT, ContentTypeBIF)
	}
	if gotCC := rec.Header().Get("Cache-Control"); gotCC != cacheControlImmutable {
		t.Fatalf("Cache-Control = %q, want %q", gotCC, cacheControlImmutable)
	}
	if !bytes.Equal(rec.Body.Bytes(), bifBuf.Bytes()) {
		t.Fatalf("served BIF bytes differ from stored BIF")
	}

	// ETag conditional request -> 304 Not Modified.
	etag := rec.Header().Get("ETag")
	req304 := httptest.NewRequest(http.MethodGet, "/media/v1/assets/101/trickplay.bif?ticket="+tok101, nil)
	req304.Header.Set("If-None-Match", etag)
	rec304 := httptest.NewRecorder()
	h.ServeHTTP(rec304, req304)
	if rec304.Code != http.StatusNotModified {
		t.Fatalf("conditional GET status = %d, want 304", rec304.Code)
	}

	// 3. Asset without trickplay.bif attachment -> 404 Not Found.
	tok102, _, err := svc.MintAssetTicket(ticket.Claims{
		UserID: 1, SessionID: 11, AssetID: 102, MediaRevision: 1,
	}, 5*time.Minute)
	if err != nil {
		t.Fatalf("MintAssetTicket(102): %v", err)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/media/v1/assets/102/trickplay.bif?ticket="+tok102, nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("absent trickplay.bif status = %d, want 404", rec.Code)
	}

	// 4. Cross-asset ticket rejected with 403 Forbidden.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/media/v1/assets/101/trickplay.bif?ticket="+tok102, nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-asset ticket status = %d, want 403", rec.Code)
	}
}
