package mediaplane

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/kernel/mediaframe"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/platform/segcache"
	"github.com/moooyo/goby/internal/platform/storage"
)

func buildSyntheticMOOFMDAT(seq uint32, payload []byte) []byte {
	// mfhd(16) inside moof + mdat
	mfhd := make([]byte, 16)
	binary.BigEndian.PutUint32(mfhd[0:4], 16)
	copy(mfhd[4:8], "mfhd")
	binary.BigEndian.PutUint32(mfhd[12:16], seq)

	moof := make([]byte, 8+len(mfhd))
	binary.BigEndian.PutUint32(moof[0:4], uint32(len(moof)))
	copy(moof[4:8], "moof")
	copy(moof[8:], mfhd)

	mdat := make([]byte, 8+len(payload))
	binary.BigEndian.PutUint32(mdat[0:4], uint32(len(mdat)))
	copy(mdat[4:8], "mdat")
	copy(mdat[8:], payload)

	return append(moof, mdat...)
}

func TestLLHLSPartDeliveryBlockingReloadAndLegacyFallback(t *testing.T) {
	tmpDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmpDir, "movie.mkv"), []byte("dummy"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	posixStore, err := storage.NewPOSIXBackend(tmpDir)
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}
	defer func() { _ = posixStore.Close() }()

	segStore, err := segcache.NewRingStore(8<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}

	part0Bytes := buildSyntheticMOOFMDAT(1, []byte("part-0-idr-500ms-payload"))
	part1Bytes := buildSyntheticMOOFMDAT(2, []byte("part-1-500ms-payload"))
	releasePart1 := make(chan struct{})
	releaseFinish := make(chan struct{})
	part0Emitted := make(chan struct{})
	var streamCalls atomic.Int32

	tc := &stubProgressiveTranscoder{
		streamFn: func(_ context.Context, req TranscodeRequest, writeChunk func([]byte) error) (bool, error) {
			streamCalls.Add(1)
			if req.SegmentIndex != 0 {
				return false, writeChunk(buildSyntheticMOOFMDAT(uint32(req.SegmentIndex*64+1), []byte("later-seg")))
			}
			if err := writeChunk(part0Bytes); err != nil {
				return false, err
			}
			close(part0Emitted)
			<-releasePart1
			if err := writeChunk(part1Bytes); err != nil {
				return false, err
			}
			<-releaseFinish
			return false, nil
		},
	}

	svc, err := NewService(Config{
		Signer: newTestSigner(t),
		Assets: &mapAssetResolver{
			assets: map[int64]AssetMeta{
				950: {AssetID: 950, RelPath: "movie.mkv", Container: "mkv", DurationMS: 8_000, MediaRevision: 1},
			},
			backend: posixStore,
		},
		Segments:          segStore,
		Transcoder:        tc,
		GridDurationMS:    4_000,
		LLHLSBlockTimeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	tok, _, err := svc.MintAssetTicket(ticket.Claims{
		UserID:         1,
		SessionID:      1,
		AssetID:        950,
		MediaRevision:  1,
		AllowTranscode: true,
	}, 5*time.Minute)
	if err != nil {
		t.Fatalf("MintAssetTicket: %v", err)
	}

	srv := httptest.NewServer(svc.Handler())
	defer srv.Close()

	// 1. Legacy non-LL-HLS client still receives standard VOD fixed-grid playlist.
	legacyResp, err := srv.Client().Get(fmt.Sprintf("%s/media/v1/assets/950/transcode/1080p-h264/video/main.m3u8?ticket=%s", srv.URL, tok))
	if err != nil {
		t.Fatalf("GET legacy playlist: %v", err)
	}
	legacyBody, _ := io.ReadAll(legacyResp.Body)
	_ = legacyResp.Body.Close()
	if legacyResp.StatusCode != http.StatusOK {
		t.Fatalf("legacy playlist status = %d, want 200", legacyResp.StatusCode)
	}
	if !strings.Contains(string(legacyBody), "#EXT-X-PLAYLIST-TYPE:VOD") ||
		!strings.Contains(string(legacyBody), "#EXT-X-ENDLIST") ||
		strings.Contains(string(legacyBody), "#EXT-X-PART") {
		t.Fatalf("unexpected legacy playlist:\n%s", string(legacyBody))
	}

	// 2. Cold LL-HLS playlist (?ll=1) emits SERVER-CONTROL, PART-INF, and PRELOAD-HINT for seg/0.0.m4s.
	coldLLResp, err := srv.Client().Get(fmt.Sprintf("%s/media/v1/assets/950/transcode/1080p-h264/video/main.m3u8?ll=1&ticket=%s", srv.URL, tok))
	if err != nil {
		t.Fatalf("GET cold LL-HLS playlist: %v", err)
	}
	coldLLBody, _ := io.ReadAll(coldLLResp.Body)
	_ = coldLLResp.Body.Close()
	if coldLLResp.StatusCode != http.StatusOK {
		t.Fatalf("cold LL-HLS status = %d, want 200", coldLLResp.StatusCode)
	}
	coldStr := string(coldLLBody)
	for _, want := range []string{
		"#EXT-X-SERVER-CONTROL:CAN-BLOCK-RELOAD=YES,PART-HOLD-BACK=1.500",
		"#EXT-X-PART-INF:PART-TARGET=0.500",
		fmt.Sprintf(`#EXT-X-PRELOAD-HINT:TYPE=PART,URI="seg/0.0.m4s?ticket=%s"`, tok),
	} {
		if !strings.Contains(coldStr, want) {
			t.Fatalf("cold LL-HLS playlist missing %q:\n%s", want, coldStr)
		}
	}

	// 3. Request seg/0.0.m4s -> triggers progressive producer and returns part 0 atomically
	// with exact Content-Length and Cache-Control: public, max-age=31536000, immutable.
	p0Resp, err := srv.Client().Get(fmt.Sprintf("%s/media/v1/assets/950/transcode/1080p-h264/seg/0.0.m4s?ticket=%s", srv.URL, tok))
	if err != nil {
		t.Fatalf("GET seg/0.0.m4s: %v", err)
	}
	p0Body, _ := io.ReadAll(p0Resp.Body)
	_ = p0Resp.Body.Close()
	if p0Resp.StatusCode != http.StatusOK {
		t.Fatalf("seg/0.0.m4s status = %d, want 200", p0Resp.StatusCode)
	}
	if !bytes.Equal(p0Body, part0Bytes) {
		t.Fatalf("seg/0.0.m4s body mismatch: got %d bytes, want %d bytes", len(p0Body), len(part0Bytes))
	}
	if cc := p0Resp.Header.Get("Cache-Control"); cc != cacheControlImmutable {
		t.Fatalf("seg/0.0.m4s Cache-Control = %q, want %q", cc, cacheControlImmutable)
	}
	if cl := p0Resp.Header.Get("Content-Length"); cl != fmt.Sprintf("%d", len(part0Bytes)) {
		t.Fatalf("seg/0.0.m4s Content-Length = %q, want %d", cl, len(part0Bytes))
	}
	// Verify atomic segcache entry exists under part:0:0.
	if cachedP0, cerr := segStore.Get(context.Background(), segcache.SegmentKey{
		AssetID:       950,
		MediaRevision: 1,
		ProfileHash:   "1080p-h264",
		Track:         "part:0:0",
		Index:         0,
	}); cerr != nil || !bytes.Equal(cachedP0, part0Bytes) {
		t.Fatalf("expected atomic segcache entry part:0:0, got err=%v len=%d", cerr, len(cachedP0))
	}

	<-part0Emitted

	// 4. Blocking reload for _HLS_msn=0&_HLS_part=1 waits until part 1 lands, then wakes immediately!
	reloadDone := make(chan struct {
		status int
		body   string
		err    error
	}, 1)
	go func() {
		resp, gerr := srv.Client().Get(fmt.Sprintf("%s/media/v1/assets/950/transcode/1080p-h264/video/main.m3u8?_HLS_msn=0&_HLS_part=1&ticket=%s", srv.URL, tok))
		if gerr != nil {
			reloadDone <- struct {
				status int
				body   string
				err    error
			}{err: gerr}
			return
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		reloadDone <- struct {
			status int
			body   string
			err    error
		}{status: resp.StatusCode, body: string(b)}
	}()

	// Verify blocking reload does not return before part 1 is released.
	select {
	case res := <-reloadDone:
		t.Fatalf("blocking reload returned prematurely before part 1 landed: status=%d body=\n%s", res.status, res.body)
	case <-time.After(40 * time.Millisecond):
	}

	// Release part 1 -> blocking reload must wake promptly!
	close(releasePart1)
	var reloadRes struct {
		status int
		body   string
		err    error
	}
	select {
	case reloadRes = <-reloadDone:
	case <-time.After(1 * time.Second):
		t.Fatal("blocking reload did not wake after part 1 landed")
	}
	if reloadRes.err != nil || reloadRes.status != http.StatusOK {
		t.Fatalf("blocking reload failed: status=%d err=%v", reloadRes.status, reloadRes.err)
	}
	for _, want := range []string{
		fmt.Sprintf(`#EXT-X-PART:DURATION=0.500,URI="seg/0.0.m4s?ticket=%s",INDEPENDENT=YES`, tok),
		fmt.Sprintf(`#EXT-X-PART:DURATION=0.500,URI="seg/0.1.m4s?ticket=%s"`, tok),
		fmt.Sprintf(`#EXT-X-PRELOAD-HINT:TYPE=PART,URI="seg/0.2.m4s?ticket=%s"`, tok),
	} {
		if !strings.Contains(reloadRes.body, want) {
			t.Fatalf("blocking reload playlist missing %q:\n%s", want, reloadRes.body)
		}
	}

	// Fetch part 1 over /video/seg/0.1.m4s and verify exact Content-Length + immutable.
	p1Resp, err := srv.Client().Get(fmt.Sprintf("%s/media/v1/assets/950/transcode/1080p-h264/video/seg/0.1.m4s?ticket=%s", srv.URL, tok))
	if err != nil {
		t.Fatalf("GET video/seg/0.1.m4s: %v", err)
	}
	p1Body, _ := io.ReadAll(p1Resp.Body)
	_ = p1Resp.Body.Close()
	if p1Resp.StatusCode != http.StatusOK || !bytes.Equal(p1Body, part1Bytes) {
		t.Fatalf("video/seg/0.1.m4s = (%d, %d bytes), want (200, %d bytes)", p1Resp.StatusCode, len(p1Body), len(part1Bytes))
	}
	if cc := p1Resp.Header.Get("Cache-Control"); cc != cacheControlImmutable {
		t.Fatalf("video/seg/0.1.m4s Cache-Control = %q, want %q", cc, cacheControlImmutable)
	}
	if cl := p1Resp.Header.Get("Content-Length"); cl != fmt.Sprintf("%d", len(part1Bytes)) {
		t.Fatalf("video/seg/0.1.m4s Content-Length = %q, want %d", cl, len(part1Bytes))
	}

	// 5. Complete parent seg 0 -> blocking reload for _HLS_msn=0 (parent completion) wakes
	// and emits parent #EXTINF + seg/0.m4s plus PRELOAD-HINT for seg/1.0.m4s.
	close(releaseFinish)
	parentResp, err := srv.Client().Get(fmt.Sprintf("%s/media/v1/assets/950/transcode/1080p-h264/main.m3u8?_HLS_msn=0&ticket=%s", srv.URL, tok))
	if err != nil {
		t.Fatalf("GET completed seg 0 playlist: %v", err)
	}
	parentBody, _ := io.ReadAll(parentResp.Body)
	_ = parentResp.Body.Close()
	if parentResp.StatusCode != http.StatusOK {
		t.Fatalf("completed seg 0 playlist status = %d, want 200", parentResp.StatusCode)
	}
	parentStr := string(parentBody)
	for _, want := range []string{
		"#EXTINF:4.000,\nseg/0.m4s?ticket=" + tok,
		fmt.Sprintf(`#EXT-X-PRELOAD-HINT:TYPE=PART,URI="seg/1.0.m4s?ticket=%s"`, tok),
	} {
		if !strings.Contains(parentStr, want) {
			t.Fatalf("completed seg 0 playlist missing %q:\n%s", want, parentStr)
		}
	}

	// Singleflight check: StreamSegment was called only ONCE for seg 0 across part fetches & reloads.
	if calls := streamCalls.Load(); calls != 1 {
		t.Fatalf("StreamSegment calls = %d, want 1 (singleflight)", calls)
	}

	// Invalid _HLS_part without _HLS_msn returns 400 Bad Request.
	badResp, err := srv.Client().Get(fmt.Sprintf("%s/media/v1/assets/950/transcode/1080p-h264/main.m3u8?_HLS_part=1&ticket=%s", srv.URL, tok))
	if err != nil {
		t.Fatalf("GET invalid _HLS_part: %v", err)
	}
	_ = badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("_HLS_part without _HLS_msn status = %d, want 400", badResp.StatusCode)
	}

	// Out-of-range part index on completed seg 0 returns 404 Not Found.
	oobResp, err := srv.Client().Get(fmt.Sprintf("%s/media/v1/assets/950/transcode/1080p-h264/seg/0.9.m4s?ticket=%s", srv.URL, tok))
	if err != nil {
		t.Fatalf("GET out-of-range part: %v", err)
	}
	_ = oobResp.Body.Close()
	if oobResp.StatusCode != http.StatusNotFound {
		t.Fatalf("out-of-range part status = %d, want 404", oobResp.StatusCode)
	}
}

func TestLLHLSPartFromWarmCachedParentSegment(t *testing.T) {
	tmpDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmpDir, "movie.mkv"), []byte("dummy"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	posixStore, err := storage.NewPOSIXBackend(tmpDir)
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}
	defer func() { _ = posixStore.Close() }()

	segStore, err := segcache.NewRingStore(8<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}

	p0 := buildSyntheticMOOFMDAT(1, []byte("warm-part-0"))
	p1 := buildSyntheticMOOFMDAT(2, []byte("warm-part-1"))
	fullSeg := append(append([]byte(nil), p0...), p1...)
	if err := segStore.Put(context.Background(), segcache.SegmentKey{
		AssetID:       951,
		MediaRevision: 1,
		ProfileHash:   "1080p-h264",
		Track:         "video",
		Index:         0,
	}, fullSeg); err != nil {
		t.Fatalf("segStore.Put: %v", err)
	}

	var transcoderCalls atomic.Int32
	tc := &stubProgressiveTranscoder{
		streamFn: func(_ context.Context, _ TranscodeRequest, _ func([]byte) error) (bool, error) {
			transcoderCalls.Add(1)
			return false, nil
		},
	}

	svc, err := NewService(Config{
		Signer: newTestSigner(t),
		Assets: &mapAssetResolver{
			assets: map[int64]AssetMeta{
				951: {AssetID: 951, RelPath: "movie.mkv", Container: "mkv", DurationMS: 4_000, MediaRevision: 1},
			},
			backend: posixStore,
		},
		Segments:       segStore,
		Transcoder:     tc,
		GridDurationMS: 4_000,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	tok, _, err := svc.MintAssetTicket(ticket.Claims{
		UserID:         1,
		SessionID:      1,
		AssetID:        951,
		MediaRevision:  1,
		AllowTranscode: true,
	}, 5*time.Minute)
	if err != nil {
		t.Fatalf("MintAssetTicket: %v", err)
	}

	srv := httptest.NewServer(svc.Handler())
	defer srv.Close()

	for idx, want := range [][]byte{p0, p1} {
		resp, err := srv.Client().Get(fmt.Sprintf("%s/media/v1/assets/951/transcode/1080p-h264/seg/0.%d.m4s?ticket=%s", srv.URL, idx, tok))
		if err != nil {
			t.Fatalf("GET warm part %d: %v", idx, err)
		}
		got, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !bytes.Equal(got, want) {
			t.Fatalf("warm part %d = (%d, %d bytes), want (200, %d bytes)", idx, resp.StatusCode, len(got), len(want))
		}
		if cc := resp.Header.Get("Cache-Control"); cc != cacheControlImmutable {
			t.Fatalf("warm part %d Cache-Control = %q, want %q", idx, cc, cacheControlImmutable)
		}
		if cl := resp.Header.Get("Content-Length"); cl != fmt.Sprintf("%d", len(want)) {
			t.Fatalf("warm part %d Content-Length = %q, want %d", idx, cl, len(want))
		}
	}

	if transcoderCalls.Load() != 0 {
		t.Fatalf("expected 0 transcoder calls on warm cached parent segment, got %d", transcoderCalls.Load())
	}
}

func TestLLHLSSeekWindowAndPartOwnerAffinity(t *testing.T) {
	// 1. Verify LL-HLS part keys normalize to their parent stream owner track.
	parentKey := segcache.SegmentKey{
		AssetID:       952,
		MediaRevision: 1,
		ProfileHash:   "1080p-h264",
		Track:         "video",
		Index:         3,
	}
	partKey := llhlsPartCacheKey(952, 1, "1080p-h264", "video", 3, 2)
	if got, want := segcache.StreamOwnerKey(partKey), segcache.StreamOwnerKey(parentKey); got != want {
		t.Fatalf("part StreamOwnerKey = %q, want %q", got, want)
	}
	winParent := segcache.SegmentKey{
		AssetID:       952,
		MediaRevision: 1,
		ProfileHash:   "1080p-h264",
		Track:         "video:w1000-5000",
		Index:         3,
	}
	winPart := llhlsPartCacheKey(952, 1, "1080p-h264", "video:w1000-5000", 3, 1)
	if got, want := segcache.StreamOwnerKey(winPart), segcache.StreamOwnerKey(winParent); got != want {
		t.Fatalf("windowed part StreamOwnerKey = %q, want %q", got, want)
	}

	// 2. Seeking directly to _HLS_msn=3&_HLS_part=0 when segments 0..2 are uncached
	// must emit a playlist starting at EXT-X-MEDIA-SEQUENCE:3 containing seg/3.0.m4s
	// instead of breaking at i=0 with zero segments.
	tmpDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmpDir, "seek.mp4"), []byte("dummy"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	posixStore, err := storage.NewPOSIXBackend(tmpDir)
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}
	defer func() { _ = posixStore.Close() }()

	segStore, err := segcache.NewRingStore(4<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	p0 := buildSyntheticMOOFMDAT(1, []byte("seek-part-0"))
	p1 := buildSyntheticMOOFMDAT(2, []byte("seek-part-1"))
	if err := segStore.Put(context.Background(), segcache.SegmentKey{
		AssetID:       952,
		MediaRevision: 1,
		ProfileHash:   "1080p-h264",
		Track:         "video",
		Index:         3,
	}, append(append([]byte(nil), p0...), p1...)); err != nil {
		t.Fatalf("segStore.Put: %v", err)
	}

	svc, err := NewService(Config{
		Signer: newTestSigner(t),
		Assets: &mapAssetResolver{
			assets: map[int64]AssetMeta{
				952: {
					AssetID:       952,
					MediaRevision: 1,
					Container:     "mp4",
					DurationMS:    20_000, // 5 segments on 4s grid
					RelPath:       "seek.mp4",
				},
			},
			backend: posixStore,
		},
		Segments:       segStore,
		GridDurationMS: 4_000,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	tok, _, err := svc.MintAssetTicket(ticket.Claims{
		UserID:         1,
		SessionID:      1,
		AssetID:        952,
		MediaRevision:  1,
		AllowTranscode: true,
	}, 5*time.Minute)
	if err != nil {
		t.Fatalf("MintAssetTicket: %v", err)
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/media/v1/assets/952/transcode/1080p-h264/video/main.m3u8?_HLS_msn=3&_HLS_part=0&ticket="+tok, nil)
	svc.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("seek blocking reload status = %d, want 200 (%s)", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "#EXT-X-MEDIA-SEQUENCE:3") {
		t.Fatalf("expected #EXT-X-MEDIA-SEQUENCE:3 in seek playlist:\n%s", body)
	}
	if !strings.Contains(body, "seg/3.0.m4s") || !strings.Contains(body, "seg/3.m4s") {
		t.Fatalf("expected seg/3.0.m4s and seg/3.m4s in seek playlist:\n%s", body)
	}
	if strings.Contains(body, "seg/0.0.m4s") {
		t.Fatalf("seek playlist must not regress to uncached seg/0.0.m4s:\n%s", body)
	}
}

func buildTimedMOOFMDAT(seq uint32, sampleCount uint32, sampleDurTicks uint32, isKey bool) []byte {
	// mfhd (16)
	mfhd := make([]byte, 16)
	binary.BigEndian.PutUint32(mfhd[0:4], 16)
	copy(mfhd[4:8], "mfhd")
	binary.BigEndian.PutUint32(mfhd[12:16], seq)

	// tfhd with default_sample_duration (0x08) and default_sample_flags (0x20)
	tfhd := make([]byte, 24)
	binary.BigEndian.PutUint32(tfhd[0:4], 24)
	copy(tfhd[4:8], "tfhd")
	tfhd[11] = 0x28 // flags = 0x000008 | 0x000020
	binary.BigEndian.PutUint32(tfhd[12:16], 1)
	binary.BigEndian.PutUint32(tfhd[16:20], sampleDurTicks)
	if isKey {
		binary.BigEndian.PutUint32(tfhd[20:24], 0x02000000) // I-frame sync sample
	} else {
		binary.BigEndian.PutUint32(tfhd[20:24], 0x01010000) // non-sync P-frame
	}

	// trun with sample_count only (uses tfhd default_sample_duration)
	trun := make([]byte, 16)
	binary.BigEndian.PutUint32(trun[0:4], 16)
	copy(trun[4:8], "trun")
	binary.BigEndian.PutUint32(trun[12:16], sampleCount)

	traf := make([]byte, 8+len(tfhd)+len(trun))
	binary.BigEndian.PutUint32(traf[0:4], uint32(len(traf)))
	copy(traf[4:8], "traf")
	copy(traf[8:], tfhd)
	copy(traf[8+len(tfhd):], trun)

	moof := make([]byte, 8+len(mfhd)+len(traf))
	binary.BigEndian.PutUint32(moof[0:4], uint32(len(moof)))
	copy(moof[4:8], "moof")
	copy(moof[8:], mfhd)
	copy(moof[8+len(mfhd):], traf)

	mdat := make([]byte, 12)
	binary.BigEndian.PutUint32(mdat[0:4], 12)
	copy(mdat[4:8], "mdat")
	return append(moof, mdat...)
}

func TestLLHLSPartDurationParses250msFirstChunk(t *testing.T) {
	// 24fps at 90kHz -> 3750 ticks/frame: 6 frames = 250ms, 12 frames = 500ms.
	firstChunk := buildTimedMOOFMDAT(1, 6, 3750, true)
	secondChunk := buildTimedMOOFMDAT(2, 12, 3750, false)
	if got := parseMOOFDurationMS(firstChunk, defaultVideoTimescale); got != 250 {
		t.Fatalf("firstChunk duration = %dms, want 250", got)
	}
	if got := parseMOOFDurationMS(secondChunk, defaultVideoTimescale); got != 500 {
		t.Fatalf("secondChunk duration = %dms, want 500", got)
	}

	st := newLLHLSStream(time.Now())
	svc := &Service{}
	asset := AssetMeta{AssetID: 1, MediaRevision: 1}
	svc.publishLLHLSChunk(context.Background(), st, asset, "1080p", "video", 0, 0, 4000, firstChunk)
	svc.publishLLHLSChunk(context.Background(), st, asset, "1080p", "video", 0, 1, 4000, secondChunk)
	snap, ok := st.segmentState(0)
	if !ok || len(snap.parts) != 2 {
		t.Fatalf("expected 2 published parts, got ok=%v len=%d", ok, len(snap.parts))
	}
	if snap.parts[0].durationMS != 250 || !snap.parts[0].independent {
		t.Fatalf("unexpected part 0 meta: %+v", snap.parts[0])
	}
	if snap.parts[1].durationMS != 500 || snap.parts[1].independent {
		t.Fatalf("unexpected part 1 meta: %+v", snap.parts[1])
	}
}

func TestLLHLSDerivesPartsDirectlyFromSegmentBundleWithoutMOOFReparsing(t *testing.T) {
	tmpDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmpDir, "movie.mkv"), []byte("dummy"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	posixStore, err := storage.NewPOSIXBackend(tmpDir)
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}
	defer func() { _ = posixStore.Close() }()

	segStore, err := segcache.NewRingStore(8<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}

	// Intentionally use opaque non-ISO-BMFF payloads so splitMOOFMDATParts could
	// NEVER split or parse durations — proving LL-HLS reads SegmentBundle PartMeta directly!
	p0 := []byte("opaque-bundle-part-0")
	p1 := []byte("opaque-bundle-part-1")
	var bb mediaframe.BundleBuilder
	bb.AddPart(mediaframe.Header{
		Type: mediaframe.TypePart, Flags: mediaframe.FlagVideo | mediaframe.FlagIDR,
		SegIndex: 0, PartIndex: 0, StartUS: 0, DurationUS: 250_000,
	}, p0)
	bb.AddPart(mediaframe.Header{
		Type: mediaframe.TypePart, Flags: mediaframe.FlagVideo | mediaframe.FlagFinalPart,
		SegIndex: 0, PartIndex: 1, StartUS: 250_000, DurationUS: 500_000,
	}, p1)
	if err := segStore.Put(context.Background(), segcache.SegmentKey{
		AssetID: 955, MediaRevision: 1, ProfileHash: "1080p-h264", Track: "video", Index: 0,
	}, bb.Build()); err != nil {
		t.Fatalf("segStore.Put(bundle): %v", err)
	}

	svc, err := NewService(Config{
		Signer: newTestSigner(t),
		Assets: &mapAssetResolver{
			assets:  map[int64]AssetMeta{955: {AssetID: 955, RelPath: "movie.mkv", Container: "mkv", DurationMS: 4_000, MediaRevision: 1}},
			backend: posixStore,
		},
		Segments:       segStore,
		GridDurationMS: 4_000,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	tok, _, err := svc.MintAssetTicket(ticket.Claims{
		UserID: 1, SessionID: 1, AssetID: 955, MediaRevision: 1, AllowTranscode: true,
	}, 5*time.Minute)
	if err != nil {
		t.Fatalf("MintAssetTicket: %v", err)
	}

	// 1. LL-HLS playlist derives #EXT-X-PART directly from SegmentBundle PartMeta.
	plRec := httptest.NewRecorder()
	svc.Handler().ServeHTTP(plRec, httptest.NewRequest(http.MethodGet, "/media/v1/assets/955/transcode/1080p-h264/video/main.m3u8?ll=1&ticket="+tok, nil))
	if plRec.Code != http.StatusOK {
		t.Fatalf("playlist status = %d", plRec.Code)
	}
	plBody := plRec.Body.String()
	want0 := fmt.Sprintf(`#EXT-X-PART:DURATION=0.250,URI="seg/0.0.m4s?ticket=%s",INDEPENDENT=YES`, tok)
	want1 := fmt.Sprintf(`#EXT-X-PART:DURATION=0.500,URI="seg/0.1.m4s?ticket=%s"`, tok)
	if !strings.Contains(plBody, want0) || !strings.Contains(plBody, want1) || strings.Contains(plBody, want1+",INDEPENDENT=YES") {
		t.Fatalf("unexpected LL-HLS playlist from SegmentBundle:\n%s", plBody)
	}

	// 2. Part endpoints serve zero-copy slices directly from the cached SegmentBundle.
	for idx, want := range [][]byte{p0, p1} {
		rec := httptest.NewRecorder()
		svc.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/media/v1/assets/955/transcode/1080p-h264/seg/0.%d.m4s?ticket=%s", idx, tok), nil))
		if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), want) {
			t.Fatalf("part %d = (%d, %q), want (200, %q)", idx, rec.Code, rec.Body.Bytes(), want)
		}
	}

	// 3. Full segment endpoint strips the SegmentBundle header via mediaframe.RawPayload.
	fullRec := httptest.NewRecorder()
	svc.Handler().ServeHTTP(fullRec, httptest.NewRequest(http.MethodGet, "/media/v1/assets/955/transcode/1080p-h264/video/seg/0.m4s?ticket="+tok, nil))
	wantFull := append(append([]byte(nil), p0...), p1...)
	if fullRec.Code != http.StatusOK || !bytes.Equal(fullRec.Body.Bytes(), wantFull) {
		t.Fatalf("full seg/0.m4s = (%d, %q), want (200, %q)", fullRec.Code, fullRec.Body.Bytes(), wantFull)
	}
}

type mockMFProgressiveTranscoder struct {
	parts []struct {
		hdr  mediaframe.Header
		data []byte
	}
}

func (m *mockMFProgressiveTranscoder) EnsureSegment(_ context.Context, _ TranscodeRequest) ([]byte, error) {
	var out []byte
	for _, p := range m.parts {
		out = append(out, p.data...)
	}
	return out, nil
}

func (m *mockMFProgressiveTranscoder) ServeProgressive(_ context.Context, _ http.ResponseWriter, _ *http.Request, _ ProgressiveRequest) error {
	return ErrNoTranscoder
}

func (m *mockMFProgressiveTranscoder) StreamSegment(_ context.Context, _ TranscodeRequest, writeChunk func([]byte) error) (bool, error) {
	for _, p := range m.parts {
		if err := writeChunk(p.data); err != nil {
			return false, err
		}
	}
	return false, nil
}

func (m *mockMFProgressiveTranscoder) StreamSegmentFrames(_ context.Context, _ TranscodeRequest, writePart func(mediaframe.Header, []byte) error) (bool, error) {
	for _, p := range m.parts {
		if err := writePart(p.hdr, p.data); err != nil {
			return false, err
		}
	}
	return false, nil
}

func TestStandardTranscodeSegmentSkipsLLHLSPartDoubleCaching(t *testing.T) {
	dir := t.TempDir()
	posixStore, err := storage.NewPOSIXBackend(dir)
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}
	defer posixStore.Close()

	segStore, err := segcache.NewRingStore(4<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	defer segStore.Close()

	p0 := []byte("PART0-CMAF")
	p1 := []byte("PART1-CMAF")
	tc := &mockMFProgressiveTranscoder{
		parts: []struct {
			hdr  mediaframe.Header
			data []byte
		}{
			{
				hdr:  mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagVideo | mediaframe.FlagIDR, SegIndex: 0, PartIndex: 0, StartUS: 0, DurationUS: 250_000},
				data: p0,
			},
			{
				hdr:  mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagVideo | mediaframe.FlagFinalPart, SegIndex: 0, PartIndex: 1, StartUS: 250_000, DurationUS: 500_000},
				data: p1,
			},
		},
	}

	svc, err := NewService(Config{
		Signer: newTestSigner(t),
		Assets: &mapAssetResolver{
			assets:  map[int64]AssetMeta{956: {AssetID: 956, RelPath: "movie.mkv", Container: "mkv", DurationMS: 4_000, MediaRevision: 1}},
			backend: posixStore,
		},
		Segments:       segStore,
		Transcoder:     tc,
		GridDurationMS: 4_000,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	tok, _, err := svc.MintAssetTicket(ticket.Claims{
		UserID: 1, SessionID: 1, AssetID: 956, MediaRevision: 1, AllowTranscode: true,
	}, 5*time.Minute)
	if err != nil {
		t.Fatalf("MintAssetTicket: %v", err)
	}

	// Normal Chunked CMAF fetch with zero LL-HLS subscribers must NOT write part:* keys into segcache.
	rec := httptest.NewRecorder()
	svc.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/media/v1/assets/956/transcode/1080p-h264/video/seg/0.m4s?ticket="+tok, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("seg/0.m4s status = %d, want 200", rec.Code)
	}
	for partIdx := 0; partIdx < 2; partIdx++ {
		partKey := llhlsPartCacheKey(956, 1, "1080p-h264", "video", 0, partIdx)
		if _, err := segStore.Get(context.Background(), partKey); err == nil {
			t.Fatalf("unexpected LL-HLS part:%d double-cached during normal Chunked CMAF delivery", partIdx)
		}
	}

	// A late LL-HLS client must still be able to serve parts zero-copy from the cached SegmentBundle parent!
	partRec := httptest.NewRecorder()
	svc.Handler().ServeHTTP(partRec, httptest.NewRequest(http.MethodGet, "/media/v1/assets/956/transcode/1080p-h264/seg/0.1.m4s?ticket="+tok, nil))
	if partRec.Code != http.StatusOK || !bytes.Equal(partRec.Body.Bytes(), p1) {
		t.Fatalf("late LL-HLS part 1 = (%d, %q), want (200, %q)", partRec.Code, partRec.Body.Bytes(), p1)
	}
}
