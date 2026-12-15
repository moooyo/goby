package mediaplane

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/compute"
	"github.com/moooyo/goby/internal/kernel/mediaframe"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/platform/segcache"
	"github.com/moooyo/goby/internal/platform/storage"
)

type stubArenaComputeRunner struct {
	parts [][]byte
}

func (r *stubArenaComputeRunner) RunStreamFrames(_ context.Context, _ compute.SegmentRequest, _ func(int, mediaframe.Header, []byte, bool) error) error {
	return errors.New("expected RunStreamArenaFrames")
}

func (r *stubArenaComputeRunner) RunStreamArenaFrames(_ context.Context, req compute.SegmentRequest, emit func(int, compute.StreamPart, bool) error) error {
	arena, err := segcache.NewArenaFile()
	if err != nil {
		return err
	}
	defer arena.Release()

	var off int64
	for i, p := range r.parts {
		if _, err := arena.File().Write(p); err != nil {
			return err
		}
		isFinal := i == len(r.parts)-1
		flags := mediaframe.FlagVideo
		if i == 0 {
			flags |= mediaframe.FlagIDR
		}
		if isFinal {
			flags |= mediaframe.FlagFinalPart
		}
		if err := emit(req.SegmentIndex, compute.StreamPart{
			Header: mediaframe.Header{
				Type:       mediaframe.TypePart,
				Flags:      flags,
				SegIndex:   uint32(req.SegmentIndex),
				PartIndex:  uint16(i),
				PayloadLen: uint32(len(p)),
			},
			Arena:  arena,
			Offset: off,
			Length: int64(len(p)),
		}, isFinal); err != nil {
			return err
		}
		off += int64(len(p))
	}
	return nil
}

func TestServeTranscodedCMAFSegmentArenaAndSpillZeroCopy(t *testing.T) {
	ctx := context.Background()
	p0 := bytes.Repeat([]byte("M0OF-MDAT-0-"), 2048) // 24 KiB
	p1 := bytes.Repeat([]byte("M0OF-MDAT-1-"), 2048) // 24 KiB
	wantBody := append(append([]byte(nil), p0...), p1...)

	spillDir := t.TempDir()
	// Budget fits 1 segment (48 KiB) so inserting a second segment forces NVMe spill.
	cache, err := segcache.NewRingStoreWithConfig(segcache.Config{
		MaxBytes:      int64(len(wantBody)),
		SpillDir:      spillDir,
		MaxSpillBytes: 4 << 20,
	})
	if err != nil {
		t.Fatalf("NewRingStoreWithConfig: %v", err)
	}
	defer cache.Close()

	sched, err := compute.NewScheduler(&stubArenaComputeRunner{parts: [][]byte{p0, p1}}, cache, compute.SchedulerConfig{
		MaxPoolSlots:  2,
		BatchSegments: 1,
	})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	defer sched.Close()

	adapter := NewTranscodeAdapter(TranscodeAdapterConfig{Scheduler: sched})
	signer, err := ticket.NewSigner(ticket.KeyRing{
		ActiveEpoch: 1,
		Keys:        map[uint32][]byte{1: []byte("0123456789abcdef0123456789abcdef")},
	})
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}

	mem := storage.NewMemoryBackend()
	defer mem.Close()

	asset := AssetMeta{
		AssetID:       901,
		MediaRevision: 1,
		RelPath:       "movie.mkv",
		Container:     "mkv",
		DurationMS:    12000,
		Video:         &VideoTrackMeta{Index: 0, Codec: "h264", Width: 1920, Height: 1080},
	}
	resolver := &mapAssetResolver{backend: mem, assets: map[int64]AssetMeta{901: asset}}

	svc, err := NewService(Config{
		Signer:         signer,
		Assets:         resolver,
		Segments:       cache,
		Transcoder:     adapter,
		GridDurationMS: 4000,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	defer svc.Close()

	tok, _, err := signer.Sign(ticket.Claims{
		AssetID:        901,
		MediaRevision:  1,
		UserID:         1,
		SessionID:      100,
		PlaybackID:     100,
		AllowTranscode: true,
		AllowedPrefix:  "/media/v1/assets/901/",
		AuthGen:        1,
		PolicyVersion:  1,
	}, time.Now(), time.Hour)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	handler := svc.Handler()
	segURL := "/media/v1/assets/901/transcode/720p-h264/seg/0.m4s?ticket=" + tok

	// 1. Cold miss: progressive zero-copy Arena streaming.
	rec1 := httptest.NewRecorder()
	req1 := httptest.NewRequest(http.MethodGet, segURL, nil)
	handler.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusOK {
		t.Fatalf("cold miss status = %d, want 200 (body=%q)", rec1.Code, rec1.Body.String())
	}
	if got := rec1.Header().Get("X-Goby-Cache"); got != "MISS" {
		t.Fatalf("cold miss X-Goby-Cache = %q, want MISS", got)
	}
	if !bytes.Equal(rec1.Body.Bytes(), wantBody) {
		t.Fatalf("cold miss body len=%d, want %d", rec1.Body.Len(), len(wantBody))
	}

	seg0Key := segcache.SegmentKey{
		Timeline:      segcache.Timeline{GridMS: 4000, Natural: false},
		AssetID:       901,
		MediaRevision: 1,
		ProfileHash:   "720p-h264",
		Track:         "video",
		Index:         0,
	}
	hCheck, err := cache.OpenSegment(ctx, seg0Key)
	if err != nil {
		t.Fatalf("OpenSegment(seg0): %v", err)
	}
	if !hCheck.IsArenaBacked() {
		t.Fatal("expected seg0 in cache to be Arena-backed")
	}
	_ = hCheck.Close()

	// 2. Warm Arena hit: served via OpenSegment + WriteTo with exact Content-Length.
	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodGet, segURL, nil)
	handler.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("warm arena hit status = %d, want 200", rec2.Code)
	}
	if got := rec2.Header().Get("X-Goby-Cache"); got != "HIT" {
		t.Fatalf("warm arena hit X-Goby-Cache = %q, want HIT", got)
	}
	if got := rec2.Header().Get("Content-Length"); got != strconv.Itoa(len(wantBody)) {
		t.Fatalf("warm arena hit Content-Length = %q, want %d", got, len(wantBody))
	}
	if !bytes.Equal(rec2.Body.Bytes(), wantBody) {
		t.Fatal("warm arena hit body mismatch")
	}

	// 3. Evict seg0 to NVMe spill by inserting seg1, then verify warm spill hit via OpenSegment + WriteTo!
	seg1Key := seg0Key
	seg1Key.Index = 1
	if err := cache.Put(ctx, seg1Key, bytes.Repeat([]byte("S"), len(wantBody))); err != nil {
		t.Fatalf("Put(seg1): %v", err)
	}
	if err := cache.WaitSpills(ctx); err != nil {
		t.Fatalf("WaitSpills: %v", err)
	}
	hSpillCheck, err := cache.OpenSegment(ctx, seg0Key)
	if err != nil {
		t.Fatalf("OpenSegment(spilled seg0): %v", err)
	}
	if !hSpillCheck.IsFileBacked() {
		t.Fatal("expected evicted seg0 to be NVMe file-backed")
	}
	_ = hSpillCheck.Close()

	rec3 := httptest.NewRecorder()
	req3 := httptest.NewRequest(http.MethodGet, segURL, nil)
	handler.ServeHTTP(rec3, req3)
	if rec3.Code != http.StatusOK {
		t.Fatalf("warm spill hit status = %d, want 200", rec3.Code)
	}
	if got := rec3.Header().Get("X-Goby-Cache"); got != "HIT" {
		t.Fatalf("warm spill hit X-Goby-Cache = %q, want HIT", got)
	}
	if got := rec3.Header().Get("Content-Length"); got != strconv.Itoa(len(wantBody)) {
		t.Fatalf("warm spill hit Content-Length = %q, want %d", got, len(wantBody))
	}
	if !bytes.Equal(rec3.Body.Bytes(), wantBody) {
		t.Fatal("warm spill hit body mismatch")
	}
}
