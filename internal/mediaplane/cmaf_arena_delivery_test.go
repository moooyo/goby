package mediaplane

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/compute"
	"github.com/moooyo/goby/internal/kernel/cmaf"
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

type blockingArenaRemuxEngine struct {
	RemuxEngine
	started    chan struct{}
	release    chan struct{}
	payload    []byte
	mu         sync.Mutex
	seenArenas []*segcache.ArenaFile
	calls      atomic.Int32
}

func (e *blockingArenaRemuxEngine) RemuxSegmentToArena(
	ctx context.Context,
	_ RemuxInput,
	req RemuxSegmentRequest,
	arena *segcache.ArenaFile,
) (RemuxSegmentResult, error) {
	e.calls.Add(1)
	e.mu.Lock()
	e.seenArenas = append(e.seenArenas, arena)
	e.mu.Unlock()
	if e.started != nil {
		select {
		case <-e.started:
		default:
			close(e.started)
		}
	}
	if e.release != nil {
		select {
		case <-e.release:
		case <-ctx.Done():
			return RemuxSegmentResult{}, ctx.Err()
		}
	}
	if _, err := arena.File().WriteAt(e.payload, req.ArenaOffset); err != nil {
		return RemuxSegmentResult{}, err
	}
	return RemuxSegmentResult{BytesWritten: int64(len(e.payload))}, nil
}

func TestServeRemuxSingleflightInitiatorCancelNoRaceOrArenaLeak(t *testing.T) {
	mp4Bytes := buildMultiGOPSyntheticAVMP4(2, 4, 2048, 512)
	mem, err := storage.NewMemoryBackendFromMap(map[string][]byte{"movies/sf.mp4": mp4Bytes})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	defer mem.Close()

	asset := AssetMeta{
		AssetID:       902,
		LibraryID:     1,
		RelPath:       "movies/sf.mp4",
		FileSize:      int64(len(mp4Bytes)),
		Container:     "mp4",
		DurationMS:    8000,
		MediaRevision: 1,
		Video:         &VideoTrackMeta{Index: 0, Codec: "h264", Width: 1280, Height: 720},
		AudioTracks:   []TrackMeta{{Index: 1, Codec: "aac", Channels: 2, IsDefault: true}},
	}

	t.Run("multi_user_initiator_cancel_with_concurrent_waiter", func(t *testing.T) {
		cache, err := segcache.NewRingStore(8<<20, "")
		if err != nil {
			t.Fatalf("NewRingStore: %v", err)
		}
		defer cache.Close()

		payload := bytes.Repeat([]byte("REMUX-SEG0-DATA!"), 4096) // 64 KiB
		eng := &blockingArenaRemuxEngine{
			RemuxEngine: newTestRemuxEngine(),
			started:     make(chan struct{}),
			release:     make(chan struct{}),
			payload:     payload,
		}
		svc, err := NewService(Config{
			Signer:      newTestSigner(t),
			Assets:      &mapAssetResolver{assets: map[int64]AssetMeta{asset.AssetID: asset}, backend: mem},
			Segments:    cache,
			RemuxEngine: eng,
		})
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		defer svc.Close()

		// Warm index outside the flight so both callers contend cleanly on remuxFlights.
		if _, err := svc.getOrLoadIndex(context.Background(), asset); err != nil {
			t.Fatalf("getOrLoadIndex: %v", err)
		}

		initCtx, initCancel := context.WithCancel(context.Background())
		initDone := make(chan error, 1)
		go func() {
			rec := httptest.NewRecorder()
			req := httptest.NewRequestWithContext(initCtx, http.MethodGet, "/media/v1/assets/902/remux/video/seg/0.m4s", nil)
			initDone <- svc.ServeRemuxSegment(initCtx, rec, req, 902, "video", 0)
		}()

		<-eng.started

		// Waiter joins the exact same singleflight key while initiator is blocked inside RemuxSegmentToArena.
		waiterDone := make(chan error, 1)
		waiterRec := httptest.NewRecorder()
		go func() {
			req := httptest.NewRequest(http.MethodGet, "/media/v1/assets/902/remux/video/seg/0.m4s", nil)
			waiterDone <- svc.ServeRemuxSegment(context.Background(), waiterRec, req, 902, "video", 0)
		}()

		// Give waiter time to join remuxFlights.
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) && svc.remuxFlights.Coalesced() == 0 {
			time.Sleep(2 * time.Millisecond)
		}
		if svc.remuxFlights.Coalesced() == 0 {
			close(eng.release)
			t.Fatal("waiter did not coalesce onto initiator flight")
		}

		// Cancel initiator while waiter keeps flightCtx alive, then release the remux worker!
		initCancel()
		if err := <-initDone; !errors.Is(err, context.Canceled) {
			close(eng.release)
			t.Fatalf("initiator err = %v, want context.Canceled", err)
		}
		close(eng.release)

		if err := <-waiterDone; err != nil {
			t.Fatalf("waiter failed after initiator cancel: %v", err)
		}
		if waiterRec.Code != http.StatusOK || !bytes.Equal(waiterRec.Body.Bytes(), payload) {
			t.Fatalf("waiter response status=%d len=%d, want 200 len=%d", waiterRec.Code, waiterRec.Body.Len(), len(payload))
		}
		if got := eng.calls.Load(); got != 1 {
			t.Fatalf("RemuxSegmentToArena calls = %d, want 1", got)
		}

		// Delete cached segment + close cache: the shared ArenaFile MUST drop to 0 refs
		// (proving initiator's winnerHandle was closed exactly once with zero leak!).
		if err := cache.DeletePrefix(context.Background(), asset.AssetID, asset.MediaRevision); err != nil {
			t.Fatalf("DeletePrefix: %v", err)
		}
		_ = cache.Close()

		eng.mu.Lock()
		arenas := append([]*segcache.ArenaFile(nil), eng.seenArenas...)
		eng.mu.Unlock()
		for i, a := range arenas {
			if refs := a.Refs(); refs != 0 {
				t.Fatalf("arena[%d] leaked %d refs after initiator cancel + cache close", i, refs)
			}
		}
	})

	t.Run("single_user_cancel_racing_commit_and_open", func(t *testing.T) {
		cache, err := segcache.NewRingStore(8<<20, "")
		if err != nil {
			t.Fatalf("NewRingStore: %v", err)
		}

		payload := bytes.Repeat([]byte("RACE"), 8192) // 32 KiB
		eng := &blockingArenaRemuxEngine{
			RemuxEngine: newTestRemuxEngine(),
			payload:     payload,
		}
		svc, err := NewService(Config{
			Signer:      newTestSigner(t),
			Assets:      &mapAssetResolver{assets: map[int64]AssetMeta{asset.AssetID: asset}, backend: mem},
			Segments:    cache,
			RemuxEngine: eng,
		})
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		defer svc.Close()

		cached, err := svc.getOrLoadIndex(context.Background(), asset)
		if err != nil {
			t.Fatalf("getOrLoadIndex: %v", err)
		}
		_ = cmaf.SegmentSpec{} // ensure cmaf import used if needed
		for i := range 20 {
			ctx, cancel := context.WithCancel(context.Background())
			p := remuxStreamParams{
				asset:          asset,
				cached:         cached,
				key:            segcache.SegmentKey{AssetID: asset.AssetID, MediaRevision: asset.MediaRevision, ProfileHash: "cmaf-remux", Track: "video", Index: i},
				streamIdx:      cached.index.VideoTrackIdx,
				segSpec:        cached.segments[0],
				physicalIdx:    0,
				segIndex:       0,
				segCount:       len(cached.segments),
				contentType:    contentTypeISOSegment,
				cacheControl:   cacheControlImmutable,
				admissionLimit: 1 << 20,
			}
			var wg sync.WaitGroup
			wg.Add(1)
			go func() {
				defer wg.Done()
				cancel()
			}()
			rec := httptest.NewRecorder()
			req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/media/v1/assets/902/remux/video/seg/0.m4s", nil)
			_ = svc.serveRemuxSegmentWithEngine(ctx, rec, req, p)
			wg.Wait()
		}

		_ = cache.Close()
		deadline := time.Now().Add(2 * time.Second)
		for {
			eng.mu.Lock()
			arenas := append([]*segcache.ArenaFile(nil), eng.seenArenas...)
			eng.mu.Unlock()
			leaked := -1
			for i, a := range arenas {
				if a.Refs() != 0 {
					leaked = i
					break
				}
			}
			if leaked < 0 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("arena[%d] leaked %d refs after single-user cancel race", leaked, arenas[leaked].Refs())
			}
			time.Sleep(5 * time.Millisecond)
		}
	})
}
