package compute

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/kernel/helperwire"
	"github.com/moooyo/goby/internal/kernel/hwspec"
	"github.com/moooyo/goby/internal/kernel/mediaframe"
	"github.com/moooyo/goby/internal/platform/segcache"
)

const envArenaMockHelper = "GOBY_TEST_ARENA_MOCK_HELPER"

// TestComputeArenaMockHelperSubprocess emulates a resident Rust worker writing
// CMAF INIT and multi-part segments into the SCM_RIGHTS "arena" FD and emitting
// 40-byte FlagArenaOffset descriptors over the "out" pipe.
func TestComputeArenaMockHelperSubprocess(t *testing.T) {
	if os.Getenv(envArenaMockHelper) != "1" {
		return
	}
	conn, err := helperwire.OpenInheritedConn()
	if err != nil {
		os.Exit(2)
	}
	defer conn.Close()

	hello, fds, err := conn.RecvMessage()
	for _, f := range fds {
		_ = f.Close()
	}
	if err != nil || hello.Op != helperwire.OpHello {
		os.Exit(3)
	}
	_ = conn.Send(helperwire.Message{
		Op:            helperwire.OpReady,
		PID:           os.Getpid(),
		HWBackend:     hello.HWBackend,
		HWContextWarm: false,
		SupportedJobs: []string{helperwire.JobKindTranscode},
	})

	for {
		msg, rxFDs, rerr := conn.RecvMessage()
		if rerr != nil {
			for _, f := range rxFDs {
				_ = f.Close()
			}
			os.Exit(0)
		}
		if msg.Op == helperwire.OpShutdown {
			for _, f := range rxFDs {
				_ = f.Close()
			}
			os.Exit(0)
		}
		if msg.Op != helperwire.OpRun {
			for _, f := range rxFDs {
				_ = f.Close()
			}
			continue
		}

		var outFD, arenaFD *os.File
		for i, role := range msg.FDs {
			if i >= len(rxFDs) {
				break
			}
			switch role {
			case helperwire.FDRoleOut:
				outFD = rxFDs[i]
			case helperwire.FDRoleArena:
				arenaFD = rxFDs[i]
			default:
				_ = rxFDs[i].Close()
			}
		}

		var job helperwire.JobStartPayload
		_ = json.Unmarshal(msg.Spec, &job)

		if outFD != nil && arenaFD != nil {
			fw := mediaframe.NewWriter(outFD)
			var arenaOff uint64
			writeArena := func(hdr mediaframe.Header, payload []byte) {
				_, _ = arenaFD.Write(payload)
				_ = fw.WriteArenaFrame(hdr, uint32(len(payload)), arenaOff)
				arenaOff += uint64(len(payload))
			}

			// INIT segment
			writeArena(mediaframe.Header{
				Type:      mediaframe.TypeInit,
				Flags:     mediaframe.FlagVideo,
				SegIndex:  mediaframe.NoSegment,
				PartIndex: mediaframe.NoPart,
			}, []byte("ARENA-INIT-MOOV"))

			// Segment startSeg: 3 progressive parts (contiguously written to arena)
			seg0 := uint32(job.StartSegment)
			parts0 := [][]byte{
				bytes.Repeat([]byte("P0-"), 1024),
				bytes.Repeat([]byte("P1-"), 1024),
				bytes.Repeat([]byte("P2-"), 1024),
			}
			for pi, p := range parts0 {
				flags := mediaframe.FlagVideo
				if pi == 0 {
					flags |= mediaframe.FlagIDR
				}
				writeArena(mediaframe.Header{
					Type:       mediaframe.TypePart,
					Flags:      flags,
					SegIndex:   seg0,
					PartIndex:  uint16(pi),
					StartUS:    int64(seg0)*4_000_000 + int64(pi)*500_000,
					DurationUS: 500_000,
				}, p)
				time.Sleep(15 * time.Millisecond)
			}
			_ = fw.WriteFrame(mediaframe.Header{
				Type:       mediaframe.TypeSegDone,
				Flags:      mediaframe.FlagVideo,
				SegIndex:   seg0,
				PartIndex:  mediaframe.NoPart,
				StartUS:    int64(seg0) * 4_000_000,
				DurationUS: 4_000_000,
			}, nil)

			// Segment startSeg+1: 2 contiguous parts
			seg1 := seg0 + 1
			for pi, tag := range [][]byte{[]byte("S1-P0-DATA"), []byte("S1-P1-DATA")} {
				flags := mediaframe.FlagVideo
				if pi == 0 {
					flags |= mediaframe.FlagIDR
				}
				writeArena(mediaframe.Header{
					Type:       mediaframe.TypePart,
					Flags:      flags,
					SegIndex:   seg1,
					PartIndex:  uint16(pi),
					StartUS:    int64(seg1)*4_000_000 + int64(pi)*500_000,
					DurationUS: 500_000,
				}, tag)
			}
			_ = fw.WriteFrame(mediaframe.Header{
				Type:       mediaframe.TypeSegDone,
				Flags:      mediaframe.FlagVideo,
				SegIndex:   seg1,
				PartIndex:  mediaframe.NoPart,
				StartUS:    int64(seg1) * 4_000_000,
				DurationUS: 4_000_000,
			}, nil)
			_ = fw.WriteFrame(mediaframe.Header{
				Type:      mediaframe.TypeEOS,
				Flags:     mediaframe.FlagVideo | mediaframe.FlagFinalPart,
				SegIndex:  mediaframe.NoSegment,
				PartIndex: mediaframe.NoPart,
			}, nil)
		}
		if outFD != nil {
			_ = outFD.Close()
		}
		if arenaFD != nil {
			_ = arenaFD.Close()
		}
		_ = conn.Send(helperwire.Message{Op: helperwire.OpDone, ID: msg.ID, JobID: job.JobID, Frames: 5})
	}
}

func TestArenaZeroCopyEndToEndProgressiveAndFanout(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv(envArenaMockHelper, "1")

	pool := gpupool.New(gpupool.Config{
		HelperBin:      os.Args[0],
		HelperArgs:     []string{"-test.run=^TestComputeArenaMockHelperSubprocess$", "--"},
		PoolSize:       2,
		StartupTimeout: 5 * time.Second,
		CancelTimeout:  time.Second,
		AcquireWait:    2 * time.Second,
		CacheDir:       filepath.Join(tmpDir, "cache"),
		Hardware:       hwspec.HardwareMatrix{Backend: hwspec.BackendSoftware},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := pool.Start(ctx); err != nil {
		t.Fatalf("pool.Start: %v", err)
	}
	defer pool.Close(context.Background())

	cache, err := segcache.NewRingStore(16<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	defer cache.Close()

	runner := &HelperPoolRunner{
		Pool:          pool,
		Hardware:      hwspec.HardwareMatrix{Backend: hwspec.BackendSoftware},
		BatchSegments: 2,
	}
	sched, err := NewScheduler(runner, cache, SchedulerConfig{
		MaxPoolSlots:  2,
		BatchSegments: 2,
	})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	defer sched.Close()

	makeReq := func(sessionID int64, segIdx int) SegmentRequest {
		return SegmentRequest{
			SessionID:      sessionID,
			AssetID:        77,
			MediaRevision:  1,
			ProfileHash:    "1080p-h264",
			Track:          "video",
			SegmentIndex:   segIdx,
			GridDurationMS: 4000,
			Mode:           ModeWindowCMAF,
			WindowSpec: &hwspec.WindowTranscodeSpec{
				Input:          "/tmp/fake-arena-input.mp4",
				GridDurationMS: 4000,
				VideoCodec:     "h264",
				TargetWidth:    1920,
				TargetHeight:   1080,
				Hardware:       hwspec.HardwareMatrix{Backend: hwspec.BackendSoftware},
			},
		}
	}

	wantSeg0 := bytes.Join([][]byte{
		bytes.Repeat([]byte("P0-"), 1024),
		bytes.Repeat([]byte("P1-"), 1024),
		bytes.Repeat([]byte("P2-"), 1024),
	}, nil)

	// Launch two concurrent subscribers (progressive StreamSegmentHandles + FetchSegment)
	// so multi-subscriber fanout exercises zero-copy Arena sharing under -race.
	var (
		wg             sync.WaitGroup
		subABuf        bytes.Buffer
		subAParts      int
		subAArenaParts int
		subAErr        error
		subBBytes      []byte
		subBErr        error
	)

	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _, subAErr = sched.StreamSegmentHandles(ctx, makeReq(1, 0), func(hdr mediaframe.Header, part *segcache.SegmentHandle) error {
			subAParts++
			if part.IsArenaBacked() {
				subAArenaParts++
			}
			if hdr.IsArenaOffset() {
				return errors.New("FlagArenaOffset leaked into downstream Header")
			}
			_, werr := part.WriteTo(&subABuf)
			return werr
		})
	}()
	go func() {
		defer wg.Done()
		time.Sleep(5 * time.Millisecond)
		subBBytes, subBErr = sched.FetchSegment(ctx, makeReq(2, 0))
	}()
	wg.Wait()

	if subAErr != nil {
		t.Fatalf("subA StreamSegmentHandles: %v", subAErr)
	}
	if subBErr != nil {
		t.Fatalf("subB FetchSegment: %v", subBErr)
	}
	if !bytes.Equal(subABuf.Bytes(), wantSeg0) {
		t.Fatalf("subA got %d bytes, want %d", subABuf.Len(), len(wantSeg0))
	}
	if !bytes.Equal(subBBytes, wantSeg0) {
		t.Fatalf("subB got %d bytes, want %d", len(subBBytes), len(wantSeg0))
	}
	if subAParts != 3 || subAArenaParts != 3 {
		t.Fatalf("subA parts=%d arenaParts=%d, want 3/3 progressive zero-copy parts", subAParts, subAArenaParts)
	}

	// Verify init.mp4 (segIdx == -1) was copied out of the shared ArenaFile via
	// PutOwned so a tiny init segment never pins a multi-segment memfd batch.
	hInit, err := cache.OpenSegment(ctx, makeReq(1, 0).CacheKey(-1))
	if err != nil {
		t.Fatalf("cache.OpenSegment(init): %v", err)
	}
	defer hInit.Close()
	if hInit.IsArenaBacked() {
		t.Fatal("expected init.mp4 (segIdx=-1) to be copied out via PutOwned rather than pinning ArenaFile")
	}
	initBytes, err := hInit.Bytes()
	if err != nil || string(initBytes) != "ARENA-INIT-MOOV" {
		t.Fatalf("cached init.mp4 = (%q, %v), want ARENA-INIT-MOOV", string(initBytes), err)
	}

	// Verify seg 0 was committed to segcache as ONE contiguous zero-copy Arena entry!
	hCached, err := cache.OpenSegment(ctx, makeReq(1, 0).CacheKey(0))
	if err != nil {
		t.Fatalf("cache.OpenSegment(seg0): %v", err)
	}
	defer hCached.Close()
	if !hCached.IsArenaBacked() {
		t.Fatal("expected seg0 in segcache to be Arena-backed (zero-copy PutArenaSegment)")
	}
	var cachedOut bytes.Buffer
	if _, err := hCached.WriteTo(&cachedOut); err != nil {
		t.Fatalf("hCached.WriteTo: %v", err)
	}
	if !bytes.Equal(cachedOut.Bytes(), wantSeg0) {
		t.Fatal("cached Arena seg0 bytes mismatch")
	}

	// Verify warm cache hit via StreamSegmentHandles delivers Arena-backed handle with FlagCached.
	var (
		warmBuf   bytes.Buffer
		warmArena bool
		warmFlags uint8
	)
	fromCache, wrote, err := sched.StreamSegmentHandles(ctx, makeReq(3, 0), func(hdr mediaframe.Header, part *segcache.SegmentHandle) error {
		warmArena = part.IsArenaBacked()
		warmFlags = hdr.Flags
		_, werr := part.WriteTo(&warmBuf)
		return werr
	})
	if err != nil {
		t.Fatalf("warm StreamSegmentHandles: %v", err)
	}
	if !fromCache || wrote != len(wantSeg0) || !warmArena || warmFlags&mediaframe.FlagCached == 0 {
		t.Fatalf("warm hit: fromCache=%v wrote=%d arena=%v flags=%x", fromCache, wrote, warmArena, warmFlags)
	}
	if !bytes.Equal(warmBuf.Bytes(), wantSeg0) {
		t.Fatal("warm hit bytes mismatch")
	}
}

type gatedArenaTestRunner struct {
	arena      *segcache.ArenaFile
	part0Sent  chan struct{}
	allowPart1 chan struct{}
}

func (r *gatedArenaTestRunner) RunStreamFrames(_ context.Context, _ SegmentRequest, _ func(int, mediaframe.Header, []byte, bool) error) error {
	return errors.New("expected RunStreamArenaFrames to be called")
}

func (r *gatedArenaTestRunner) RunStreamArenaFrames(ctx context.Context, req SegmentRequest, emit func(int, StreamPart, bool) error) error {
	defer r.arena.Release()
	if err := emit(req.SegmentIndex, StreamPart{
		Header: mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagVideo | mediaframe.FlagIDR, SegIndex: uint32(req.SegmentIndex)},
		Arena:  r.arena,
		Offset: 0,
		Length: 8,
	}, false); err != nil {
		return err
	}
	close(r.part0Sent)
	select {
	case <-r.allowPart1:
	case <-ctx.Done():
		return ctx.Err()
	}
	return emit(req.SegmentIndex, StreamPart{
		Header: mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagVideo | mediaframe.FlagFinalPart, SegIndex: uint32(req.SegmentIndex)},
		Arena:  r.arena,
		Offset: 8,
		Length: 8,
	}, true)
}

func TestArenaRefCountReleasedOnCancelWhileSubscriberReading(t *testing.T) {
	arena, err := segcache.NewArenaFile()
	if err != nil {
		t.Fatalf("NewArenaFile: %v", err)
	}
	if _, err := arena.File().Write([]byte("PART0000PART1111")); err != nil {
		t.Fatalf("arena write: %v", err)
	}

	cache, err := segcache.NewRingStore(1<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	defer cache.Close()

	runner := &gatedArenaTestRunner{
		arena:      arena,
		part0Sent:  make(chan struct{}),
		allowPart1: make(chan struct{}),
	}
	sched, err := NewScheduler(runner, cache, SchedulerConfig{MaxPoolSlots: 2})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	defer sched.Close()

	inCallback := make(chan struct{})
	releaseCallback := make(chan struct{})
	subDone := make(chan error, 1)

	req := SegmentRequest{
		SessionID:      10,
		AssetID:        55,
		MediaRevision:  1,
		ProfileHash:    "720p",
		Track:          "video",
		SegmentIndex:   0,
		GridDurationMS: 4000,
		Mode:           ModeWindowCMAF,
	}

	go func() {
		_, _, serr := sched.StreamSegmentHandles(context.Background(), req, func(_ mediaframe.Header, part *segcache.SegmentHandle) error {
			close(inCallback)
			<-releaseCallback
			// Must STILL be readable safely even though producer was already canceled!
			var b bytes.Buffer
			if _, werr := part.WriteTo(&b); werr != nil {
				return werr
			}
			if b.String() != "PART0000" {
				return errors.New("unexpected part0 bytes: " + b.String())
			}
			return nil
		})
		subDone <- serr
	}()

	<-inCallback
	// Cancel the session while subscriber is still inside WriteTo callback.
	sched.ReleaseSession(10)
	// Arena must still have >= 1 live ref while subscriber is mid-read.
	if refs := arena.Refs(); refs <= 0 {
		t.Fatalf("arena Refs dropped to %d while subscriber still reading", refs)
	}

	close(releaseCallback)
	<-subDone

	// Once subscriber exits and producer has exited, arena refcount must hit 0!
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if arena.Refs() == 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("arena Refs = %d after cancel and subscriber exit, want 0", arena.Refs())
}

func TestActiveStreamPrunesSupersededOpSeekArenasBeforeFinish(t *testing.T) {
	a0, err := segcache.NewArenaFile()
	if err != nil {
		t.Fatalf("NewArenaFile(0): %v", err)
	}
	defer a0.Release()
	a1, err := segcache.NewArenaFile()
	if err != nil {
		t.Fatalf("NewArenaFile(1): %v", err)
	}
	defer a1.Release()

	st := newActiveStream(context.Background(), 1, streamIdentity{assetID: 1, profileHash: "p1", track: "video"}, 0)
	defer st.cancel()

	// Epoch 0: retain a0 and enter reader0.
	r0 := st.enterReader()
	if r0 != 0 {
		t.Fatalf("r0 epoch = %d, want 0", r0)
	}
	if !st.retainArena(a0, 0) {
		t.Fatal("retainArena(a0, 0) returned false")
	}
	if got := a0.Refs(); got != 2 {
		t.Fatalf("a0 Refs after retain = %d, want 2", got)
	}

	// OpSeek to epoch 1 while reader0 is still reading epoch 0 -> a0 must stay retained until r0 leaves!
	ep1, pruned := st.prepareInPlaceSeek(10, 4, true, false, false, 2)
	releaseRetainedArenas(pruned)
	if ep1 != 1 || len(pruned) != 0 || a0.Refs() != 2 {
		t.Fatalf("while r0 active: ep1=%d pruned=%d a0.Refs=%d, want (1, 0, 2)", ep1, len(pruned), a0.Refs())
	}

	// New reader1 enters epoch 1 and a1 is retained on epoch 1.
	r1 := st.enterReader()
	if r1 != 1 {
		t.Fatalf("r1 epoch = %d, want 1", r1)
	}
	if !st.retainArena(a1, 1) {
		t.Fatal("retainArena(a1, 1) returned false")
	}
	// Stale pre-seek arena retain for epoch 0 must be rejected.
	if st.retainArena(a0, 0) {
		t.Fatal("stale retainArena(a0, 0) succeeded after seek to epoch 1")
	}

	// Once reader0 drains (even though reader1 is STILL active and st.finished == false!),
	// a0 MUST be pruned, unpinned, and released immediately!
	st.leaveReader(r0)
	if got := a0.Refs(); got != 1 {
		t.Fatalf("a0 Refs after r0 drained = %d, want 1 (released by activeStream before finish)", got)
	}
	if got := a1.Refs(); got != 2 {
		t.Fatalf("a1 Refs while r1 active = %d, want 2", got)
	}

	// Reader1 drains, then OpSeek to epoch 2 -> a1 has zero readers and is returned immediately by prepareInPlaceSeek!
	st.leaveReader(r1)
	ep2, pruned2 := st.prepareInPlaceSeek(20, 4, true, false, true, 3)
	releaseRetainedArenas(pruned2)
	if ep2 != 2 || len(pruned2) != 1 || a1.Refs() != 1 {
		t.Fatalf("epoch 2 prune: ep2=%d pruned=%d a1.Refs=%d, want (2, 1, 1)", ep2, len(pruned2), a1.Refs())
	}
	if !st.seekByTime.Load() || st.intentRev.Load() != 3 {
		t.Fatalf("seek state = (seekByTime=%v, intentRev=%d), want (true, 3)", st.seekByTime.Load(), st.intentRev.Load())
	}
}

type mockSeekableBatchRunner struct {
	mu      sync.Mutex
	seekCh  chan helperwire.SeekSpec
	started chan struct{}
}

func (r *mockSeekableBatchRunner) BatchSize() int { return 4 }

func (r *mockSeekableBatchRunner) RunStreamFrames(_ context.Context, _ SegmentRequest, _ func(int, mediaframe.Header, []byte, bool) error) error {
	return errors.New("expected RunSeekableStreamWithHandle")
}

func (r *mockSeekableBatchRunner) SendSeek(spec helperwire.SeekSpec) error {
	r.seekCh <- spec
	return nil
}

func (r *mockSeekableBatchRunner) RunSeekableStreamWithHandle(
	ctx context.Context,
	req SegmentRequest,
	handle *gpupool.Handle,
	onLiveSeek func(LiveSeekController),
	emit func(int, StreamPart, bool) error,
) (*gpupool.Handle, error) {
	if onLiveSeek != nil {
		onLiveSeek(r)
		defer onLiveSeek(nil)
	}
	emitSeg := func(epoch uint32, segIdx int) error {
		return emit(segIdx, StreamPart{
			Header: mediaframe.Header{
				Type:        mediaframe.TypePart,
				Flags:       mediaframe.FlagVideo | mediaframe.FlagIDR | mediaframe.FlagFinalPart,
				StreamEpoch: epoch,
				SegIndex:    uint32(segIdx),
			},
			Data: []byte("SEG-PAYLOAD"),
		}, true)
	}
	if err := emitSeg(0, req.SegmentIndex); err != nil {
		return handle, err
	}
	select {
	case <-r.started:
	default:
		close(r.started)
	}
	for {
		select {
		case <-ctx.Done():
			return handle, ctx.Err()
		case spec := <-r.seekCh:
			if err := emitSeg(uint32(spec.SeekEpoch), spec.StartSeg); err != nil {
				return handle, err
			}
		}
	}
}

func TestInPlaceOpSeekUpdatesBatchWindowIntentRevAndSeekByTime(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	cache, err := segcache.NewRingStore(8<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	defer cache.Close()

	runner := &mockSeekableBatchRunner{
		seekCh:  make(chan helperwire.SeekSpec, 8),
		started: make(chan struct{}),
	}
	sched, err := NewScheduler(runner, cache, SchedulerConfig{
		MaxPoolSlots:    2,
		BatchSegments:   4,
		SeekBurstWindow: -1,
		IdleTimeout:     -1,
	})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	defer sched.Close()

	makeReq := func(seg int, seekByTime bool, rev int64) SegmentRequest {
		return SegmentRequest{
			SessionID:       77,
			IntentRevision:  rev,
			SeekByTime:      seekByTime,
			AssetID:         301,
			MediaRevision:   1,
			ProfileHash:     "1080p",
			Track:           "video",
			SegmentIndex:    seg,
			GridDurationMS:  4000,
			TotalDurationMS: 400_000,
			Mode:            ModeWindowCMAF,
		}
	}

	// 1. Initial start at seg=0, rev=1, SeekByTime=false -> batch window (start=0, len=4, rev=1).
	if _, err := sched.FetchSegment(ctx, makeReq(0, false, 1)); err != nil {
		t.Fatalf("FetchSegment(0, rev=1): %v", err)
	}
	<-runner.started
	k := sessionStreamKey{sessionID: 77, streamKey: streamIdentityFor(makeReq(0, false, 1))}

	// Advance bt.intentRev to 5 (simulating a newer intent seen before OpSeek emit).
	// 2. In-place OpSeek to seg=20, rev=5, SeekByTime=false -> MUST update batchStart=20, intentRev=5!
	if _, err := sched.FetchSegment(ctx, makeReq(20, false, 5)); err != nil {
		t.Fatalf("FetchSegment(20, rev=5): %v", err)
	}
	sched.mu.RLock()
	bt := sched.sessionBatches[k]
	gotStart, gotLen, gotRev := bt.batchStart, bt.batchLen, bt.intentRev
	sched.mu.RUnlock()
	if gotStart != 20 || gotLen != 4 || gotRev != 5 {
		t.Fatalf("after OpSeek(20, rev=5): batch=(%d, %d, rev=%d), want (20, 4, rev=5)", gotStart, gotLen, gotRev)
	}
	if st := sched.Stats(); st.InPlaceSeeks < 1 {
		t.Fatalf("expected InPlaceSeeks >= 1, got %d", st.InPlaceSeeks)
	}

	// 3. Prime first jump (seg=30, SeekByTime=true, rev=6), then repeated SeekByTime jump (seg=40, SeekByTime=true, rev=7).
	//    Repeated SeekByTime clamps MaxBatchSegments=1 and keeps SeekByTime=true, so it MUST NOT overwrite batchLen with 1!
	if _, err := sched.FetchSegment(ctx, makeReq(30, true, 6)); err != nil {
		t.Fatalf("FetchSegment(30, SeekByTime=true, rev=6): %v", err)
	}
	if _, err := sched.FetchSegment(ctx, makeReq(40, true, 7)); err != nil {
		t.Fatalf("FetchSegment(40, SeekByTime=true, rev=7): %v", err)
	}
	sched.mu.RLock()
	bt = sched.sessionBatches[k]
	if bt != nil && bt.batchLen == 1 {
		sched.mu.RUnlock()
		t.Fatalf("repeated SeekByTime OpSeek wrongly recorded 1-segment batch window: %+v", bt)
	}
	sched.mu.RUnlock()

	// 4. Subsequent normal numbered OpSeek to seg=50, rev=8 -> MUST record batchStart=50, batchLen=4, rev=8!
	if _, err := sched.FetchSegment(ctx, makeReq(50, false, 8)); err != nil {
		t.Fatalf("FetchSegment(50, rev=8): %v", err)
	}
	sched.mu.RLock()
	bt = sched.sessionBatches[k]
	gotStart, gotLen, gotRev = bt.batchStart, bt.batchLen, bt.intentRev
	sched.mu.RUnlock()
	if gotStart != 50 || gotLen != 4 || gotRev != 8 {
		t.Fatalf("after OpSeek(50, rev=8): batch=(%d, %d, rev=%d), want (50, 4, rev=8)", gotStart, gotLen, gotRev)
	}
}

func TestDedicatedAudioPoolSeekContentionNoSpuriousPoolBusy(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// Real 1-slot gpupool.Pool as AudioPool so any audioSem / pinnedHandle desync
	// immediately triggers a deadlock or spurious gpupool.ErrPoolBusy!
	audioPool := gpupool.New(gpupool.Config{
		HelperBin:      os.Args[0],
		HelperArgs:     []string{"-test.run=^TestComputeArenaMockHelperSubprocess$"},
		PoolSize:       1,
		MinWarmProcs:   1,
		AcquireWait:    300 * time.Millisecond,
		StartupTimeout: 5 * time.Second,
		CancelTimeout:  250 * time.Millisecond,
		Hardware:       hwspec.HardwareMatrix{Backend: hwspec.BackendSoftware},
	})
	t.Setenv(envArenaMockHelper, "1")
	if err := audioPool.Start(ctx); err != nil {
		t.Fatalf("audioPool.Start: %v", err)
	}
	defer func() { _ = audioPool.Close(context.Background()) }()

	cache, err := segcache.NewRingStore(8<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	defer cache.Close()

	runner := &HelperPoolRunner{
		Pool:          audioPool,
		AudioPool:     audioPool,
		Hardware:      hwspec.HardwareMatrix{Backend: hwspec.BackendSoftware},
		BatchSegments: 2,
	}
	sched, err := NewScheduler(runner, cache, SchedulerConfig{
		MaxPoolSlots: 2,
		QueueTimeout: 4 * time.Second,
		IdleTimeout:  -1,
	})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	defer sched.Close()

	makeAudioReq := func(sessionID int64, assetID int64, seg int, rev int64) SegmentRequest {
		return SegmentRequest{
			SessionID:       sessionID,
			IntentRevision:  rev,
			AssetID:         assetID,
			MediaRevision:   1,
			ProfileHash:     "audio-aac-2ch",
			Track:           "audio-0",
			SegmentIndex:    seg,
			GridDurationMS:  4000,
			TotalDurationMS: 400_000,
			Mode:            ModeAudioCMAF,
			AudioSpec: &hwspec.AudioTranscodeSpec{
				Input:             "/tmp/fake-audio.mkv",
				AudioStreamIndex:  0,
				AudioCodec:        "aac",
				Channels:          2,
				StartMS:           int64(seg) * 4000,
				SegmentDurationMS: 4000,
			},
		}
	}

	// Session 1 fires overlapping rapid seeks (so finishStream hits the exact
	// retainSlot + pinnedHandle handoff branch!) while Session 2 concurrently
	// competes for the 1-slot dedicated AudioPool.
	var wg sync.WaitGroup
	errCh := make(chan error, 32)

	wg.Add(1)
	go func() {
		defer wg.Done()
		var seekWG sync.WaitGroup
		for i := range 8 {
			seekWG.Add(1)
			go func(step int) {
				defer seekWG.Done()
				req := makeAudioReq(101, 601, step*10, int64(step+1))
				_, ferr := sched.FetchSegment(ctx, req)
				if ferr != nil && !errors.Is(ferr, ErrPreempted) {
					errCh <- ferr
				}
			}(i)
			time.Sleep(15 * time.Millisecond)
		}
		seekWG.Wait()
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := range 4 {
			req := makeAudioReq(202, 602, i*10, int64(i+1))
			if _, ferr := sched.FetchSegment(ctx, req); ferr != nil {
				errCh <- ferr
				return
			}
		}
	}()

	wg.Wait()
	close(errCh)
	for ferr := range errCh {
		t.Fatalf("unexpected audio seek contention error (possible audioSem/pinnedHandle desync): %v", ferr)
	}
	if st := sched.Stats(); st.PoolBusyRejects != 0 {
		t.Fatalf("PoolBusyRejects = %d, want 0", st.PoolBusyRejects)
	}
}

// outOfOrderSeekController simulates two concurrent in-place OpSeek calls where
// epoch 1 is delayed in flight until after epoch 2 succeeds, then epoch 1 fails.
type outOfOrderSeekController struct {
	mu           sync.Mutex
	activeEpoch  uint64
	epoch1Paused chan struct{}
	releaseEp1   chan struct{}
	seekCh       chan helperwire.SeekSpec
	streamKilled atomic.Bool
}

func (c *outOfOrderSeekController) SendSeek(spec helperwire.SeekSpec) error {
	if spec.SeekEpoch == 1 {
		close(c.epoch1Paused)
		<-c.releaseEp1
	}
	c.mu.Lock()
	if spec.SeekEpoch <= c.activeEpoch {
		c.mu.Unlock()
		return ErrStaleSeekEpoch
	}
	c.activeEpoch = spec.SeekEpoch
	c.mu.Unlock()
	c.seekCh <- spec
	return nil
}

type outOfOrderSeekRunner struct {
	ctrl    *outOfOrderSeekController
	started chan struct{}
}

func (r *outOfOrderSeekRunner) BatchSize() int { return 4 }

func (r *outOfOrderSeekRunner) RunStreamFrames(_ context.Context, _ SegmentRequest, _ func(int, mediaframe.Header, []byte, bool) error) error {
	return errors.New("expected RunSeekableStreamWithHandle")
}

func (r *outOfOrderSeekRunner) RunSeekableStreamWithHandle(
	ctx context.Context,
	req SegmentRequest,
	handle *gpupool.Handle,
	onLiveSeek func(LiveSeekController),
	emit func(int, StreamPart, bool) error,
) (*gpupool.Handle, error) {
	if onLiveSeek != nil {
		onLiveSeek(r.ctrl)
		defer onLiveSeek(nil)
	}
	emitSeg := func(epoch uint32, segIdx int) error {
		return emit(segIdx, StreamPart{
			Header: mediaframe.Header{
				Type:        mediaframe.TypePart,
				Flags:       mediaframe.FlagVideo | mediaframe.FlagIDR | mediaframe.FlagFinalPart,
				StreamEpoch: epoch,
				SegIndex:    uint32(segIdx),
			},
			Data: []byte("OK-SEG"),
		}, true)
	}
	if err := emitSeg(0, req.SegmentIndex); err != nil {
		return handle, err
	}
	select {
	case <-r.started:
	default:
		close(r.started)
	}
	for {
		select {
		case <-ctx.Done():
			r.ctrl.streamKilled.Store(true)
			return handle, ctx.Err()
		case spec := <-r.ctrl.seekCh:
			if err := emitSeg(uint32(spec.SeekEpoch), spec.StartSeg); err != nil {
				return handle, err
			}
		}
	}
}

func TestConcurrentInPlaceOpSeekOrderingAndErrorIsolation(t *testing.T) {
	t.Run("helperLiveSeekController_monotonic_epoch", func(t *testing.T) {
		initArena, err := segcache.NewArenaFile()
		if err != nil {
			t.Fatalf("NewArenaFile: %v", err)
		}
		ctrl := newHelperLiveSeekController(nil, initArena, 4)
		defer ctrl.close()

		// Epoch 0 is <= activeEpoch (0) -> rejected before touching handle or allocating arena.
		if err := ctrl.SendSeek(helperwire.SeekSpec{SeekEpoch: 0, StartSeg: 5}); !errors.Is(err, ErrStaleSeekEpoch) {
			t.Fatalf("SendSeek(epoch=0) = %v, want ErrStaleSeekEpoch", err)
		}

		// Simulate activeEpoch already at 3; stale epochs 1, 2, 3 must all reject with
		// ErrStaleSeekEpoch without mutating activeEpoch or allocating arenas.
		ctrl.mu.Lock()
		ctrl.activeEpoch = 3
		ctrl.mu.Unlock()

		var wg sync.WaitGroup
		for _, ep := range []uint64{1, 2, 3, 2, 1} {
			wg.Add(1)
			go func(epoch uint64) {
				defer wg.Done()
				if serr := ctrl.SendSeek(helperwire.SeekSpec{SeekEpoch: epoch, StartSeg: 10}); !errors.Is(serr, ErrStaleSeekEpoch) {
					t.Errorf("SendSeek(stale epoch=%d) = %v, want ErrStaleSeekEpoch", epoch, serr)
				}
			}(ep)
		}
		wg.Wait()

		gotEpoch, _ := ctrl.state()
		if gotEpoch != 3 {
			t.Fatalf("activeEpoch regressed to %d, want 3", gotEpoch)
		}
		if ctrl.arenaForEpoch(1) != nil || ctrl.arenaForEpoch(2) != nil {
			t.Fatal("stale SendSeek unexpectedly allocated arena")
		}
	})

	t.Run("stale_seek_error_never_kills_newer_live_stream", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		cache, err := segcache.NewRingStore(8<<20, "")
		if err != nil {
			t.Fatalf("NewRingStore: %v", err)
		}
		defer cache.Close()

		ctrl := &outOfOrderSeekController{
			epoch1Paused: make(chan struct{}),
			releaseEp1:   make(chan struct{}),
			seekCh:       make(chan helperwire.SeekSpec, 4),
		}
		runner := &outOfOrderSeekRunner{
			ctrl:    ctrl,
			started: make(chan struct{}),
		}
		sched, err := NewScheduler(runner, cache, SchedulerConfig{
			MaxPoolSlots:    2,
			BatchSegments:   4,
			SeekBurstWindow: -1,
			IdleTimeout:     -1,
		})
		if err != nil {
			t.Fatalf("NewScheduler: %v", err)
		}
		defer sched.Close()

		makeReq := func(seg int, rev int64) SegmentRequest {
			return SegmentRequest{
				SessionID:       88,
				IntentRevision:  rev,
				AssetID:         401,
				MediaRevision:   1,
				ProfileHash:     "1080p",
				Track:           "video",
				SegmentIndex:    seg,
				GridDurationMS:  4000,
				TotalDurationMS: 400_000,
				Mode:            ModeWindowCMAF,
			}
		}

		if _, err := sched.FetchSegment(ctx, makeReq(0, 1)); err != nil {
			t.Fatalf("initial FetchSegment(0): %v", err)
		}
		<-runner.started

		// Launch seek 1 (epoch 1) which pauses right before SendSeek.
		seek1Err := make(chan error, 1)
		go func() {
			_, ferr := sched.FetchSegment(ctx, makeReq(20, 2))
			seek1Err <- ferr
		}()
		<-ctrl.epoch1Paused

		// Launch newer seek 2 (epoch 2) -> completes cleanly via in-place OpSeek!
		got2, err := sched.FetchSegment(ctx, makeReq(40, 3))
		if err != nil || string(got2) != "OK-SEG" {
			t.Fatalf("newer seek 2 failed: (%q, %v)", string(got2), err)
		}

		// Now unblock stale seek 1 -> gets ErrStaleSeekEpoch -> returns ErrPreempted WITHOUT killing live stream!
		close(ctrl.releaseEp1)
		if err := <-seek1Err; !errors.Is(err, ErrPreempted) {
			t.Fatalf("stale seek 1 err = %v, want ErrPreempted", err)
		}
		if ctrl.streamKilled.Load() {
			t.Fatal("stale seek 1 error killed the newer live seek stream")
		}

		// Verify live stream is STILL healthy and handles seek 3 in place!
		beforeSeeks := sched.Stats().InPlaceSeeks
		if _, err := sched.FetchSegment(ctx, makeReq(60, 4)); err != nil {
			t.Fatalf("subsequent seek 3 after stale seek error failed: %v", err)
		}
		if sched.Stats().InPlaceSeeks <= beforeSeeks {
			t.Fatalf("expected seek 3 to reuse live stream in-place (before=%d after=%d)", beforeSeeks, sched.Stats().InPlaceSeeks)
		}
	})
}

type dedicatedAudioPrefetchRunner struct {
	audioSlots   int
	videoBlock   chan struct{}
	videoStarted chan struct{}
	audioEmitted chan int
}

func (r *dedicatedAudioPrefetchRunner) DedicatedAudioSlots() int { return r.audioSlots }
func (r *dedicatedAudioPrefetchRunner) BatchSize() int           { return 4 }

func (r *dedicatedAudioPrefetchRunner) RunStreamFrames(ctx context.Context, req SegmentRequest, emit func(int, mediaframe.Header, []byte, bool) error) error {
	if req.Mode == ModeWindowCMAF {
		select {
		case <-r.videoStarted:
		default:
			close(r.videoStarted)
		}
		select {
		case <-r.videoBlock:
		case <-ctx.Done():
			return ctx.Err()
		}
		return emit(req.SegmentIndex, mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagFinalPart, SegIndex: uint32(req.SegmentIndex)}, []byte("VID"), true)
	}
	batch := 4
	if req.MaxBatchSegments > 0 && req.MaxBatchSegments < batch {
		batch = req.MaxBatchSegments
	}
	for i := range batch {
		idx := req.SegmentIndex + i
		if err := emit(idx, mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagFinalPart, SegIndex: uint32(idx)}, []byte("AUD"), true); err != nil {
			return err
		}
		select {
		case r.audioEmitted <- idx:
		default:
		}
	}
	return nil
}

func TestModeAudioCMAFPrefetchUsesDedicatedAudioPoolNotVideoSlots(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	cache, err := segcache.NewRingStore(8<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	defer cache.Close()

	runner := &dedicatedAudioPrefetchRunner{
		audioSlots:   2,
		videoBlock:   make(chan struct{}),
		videoStarted: make(chan struct{}),
		audioEmitted: make(chan int, 32),
	}
	sched, err := NewScheduler(runner, cache, SchedulerConfig{
		MaxPoolSlots:  1, // 1 GPU video slot total
		BatchSegments: 4,
		QueueTimeout:  3 * time.Second,
		IdleTimeout:   -1,
	})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	defer func() {
		close(runner.videoBlock)
		_ = sched.Close()
	}()

	// 1. Saturate the single GPU video slot AND enqueue a foreground video waiter.
	vidReq := func(sessID int64, assetID int64) SegmentRequest {
		return SegmentRequest{
			SessionID:       sessID,
			AssetID:         assetID,
			MediaRevision:   1,
			ProfileHash:     "1080p",
			Track:           "video",
			SegmentIndex:    0,
			GridDurationMS:  4000,
			TotalDurationMS: 120_000,
			Mode:            ModeWindowCMAF,
		}
	}
	go func() { _, _ = sched.FetchSegment(ctx, vidReq(1, 501)) }()
	<-runner.videoStarted
	go func() { _, _ = sched.FetchSegment(ctx, vidReq(2, 502)) }()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && sched.Stats().ForegroundWaiters == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	if sched.Stats().ForegroundWaiters == 0 {
		t.Fatal("expected foreground video waiter queued on saturated GPU pool")
	}

	// 2. Run ModeAudioCMAF batch 0..3 and trigger warm-hit 50% watermark prefetch at seg 2!
	audioReq := func(seg int) SegmentRequest {
		return SegmentRequest{
			SessionID:       3,
			AssetID:         503,
			MediaRevision:   1,
			ProfileHash:     "audio-aac-c2",
			Track:           "audio-1",
			SegmentIndex:    seg,
			GridDurationMS:  4000,
			TotalDurationMS: 120_000,
			Mode:            ModeAudioCMAF,
		}
	}
	if _, err := sched.FetchSegment(ctx, audioReq(0)); err != nil {
		t.Fatalf("FetchSegment(audio 0): %v", err)
	}
	// Wait for batch 0..3 to populate segcache, then hit seg 2 (50% watermark) while GPU slots are 100% saturated + queued!
	seg2Key := audioReq(2).CacheKey(2)
	for time.Now().Before(deadline) && !cache.Resident(seg2Key) {
		time.Sleep(5 * time.Millisecond)
	}
	var lazyBuilds atomic.Int32
	sched.ObserveCachedSegmentWithPrefetch(audioReq(1), func(context.Context) (SegmentRequest, error) {
		lazyBuilds.Add(1)
		return audioReq(1), nil
	})
	if lazyBuilds.Load() != 0 {
		t.Fatalf("below-watermark warm hit invoked lazy builder %d times, want 0", lazyBuilds.Load())
	}

	sched.ObserveCachedSegmentWithPrefetch(audioReq(2), func(context.Context) (SegmentRequest, error) {
		lazyBuilds.Add(1)
		return audioReq(2), nil
	})

	// Audio prefetch of seg 4 MUST succeed despite saturated GPU video pool + queued video waiter!
	seg4Key := audioReq(4).CacheKey(4)
	pfDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(pfDeadline) && !cache.Resident(seg4Key) {
		time.Sleep(5 * time.Millisecond)
	}
	if !cache.Resident(seg4Key) {
		t.Fatalf("expected ModeAudioCMAF 50%% watermark prefetch to populate seg 4 via audioSem while GPU video slots busy; stats=%+v", sched.Stats())
	}
	if lazyBuilds.Load() != 1 {
		t.Fatalf("expected lazy builder invoked once at 50%% watermark, got %d", lazyBuilds.Load())
	}
	if st := sched.Stats(); st.BackgroundUsedSlots != 0 {
		t.Fatalf("audio prefetch polluted GPU BackgroundUsedSlots=%d, want 0", st.BackgroundUsedSlots)
	}
}

func TestSmallAndAudioTranscodeArenasCompactAndReleaseTransientFD(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	cache, err := segcache.NewRingStore(8<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	defer cache.Close()

	var (
		mu      sync.Mutex
		created []*segcache.ArenaFile
	)
	runner := &compactArenaTestRunner{
		onArena: func(a *segcache.ArenaFile) {
			mu.Lock()
			created = append(created, a)
			mu.Unlock()
		},
	}
	sched, err := NewScheduler(runner, cache, SchedulerConfig{
		MaxPoolSlots:  2,
		BatchSegments: 1,
		IdleTimeout:   -1,
	})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	defer sched.Close()

	for i := range 6 {
		req := SegmentRequest{
			SessionID:       int64(900 + i),
			AssetID:         700,
			MediaRevision:   1,
			ProfileHash:     "audio-aac-c2",
			Track:           "audio-0",
			SegmentIndex:    i,
			GridDurationMS:  4000,
			TotalDurationMS: 60_000,
			Mode:            ModeAudioCMAF,
		}
		if _, err := sched.FetchSegment(ctx, req); err != nil {
			t.Fatalf("FetchSegment(%d): %v", i, err)
		}
	}

	// Wait briefly for all single-segment streams to finish and release their transient ArenaFiles.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		allReleased := true
		mu.Lock()
		for _, a := range created {
			if a.Refs() != 0 {
				allReleased = false
				break
			}
		}
		mu.Unlock()
		if allReleased {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(created) != 6 {
		t.Fatalf("created %d transient arenas, want 6", len(created))
	}
	for i, a := range created {
		if refs := a.Refs(); refs != 0 {
			t.Fatalf("transient worker ArenaFile %d leaked refs=%d in RingStore (want 0)", i, refs)
		}
	}
}

type compactArenaTestRunner struct {
	onArena func(*segcache.ArenaFile)
}

func (r *compactArenaTestRunner) RunStreamFrames(_ context.Context, _ SegmentRequest, _ func(int, mediaframe.Header, []byte, bool) error) error {
	return errors.New("expected RunStreamArenaFrames")
}

func (r *compactArenaTestRunner) RunStreamArenaFrames(_ context.Context, req SegmentRequest, emit func(int, StreamPart, bool) error) error {
	a, err := segcache.NewArenaFile()
	if err != nil {
		return err
	}
	defer a.Release()
	if r.onArena != nil {
		r.onArena(a)
	}
	payload := bytes.Repeat([]byte("AUD-COMPACT-"), 4096) // 48 KiB
	if _, err := a.File().WriteAt(payload, 0); err != nil {
		return err
	}
	return emit(req.SegmentIndex, StreamPart{
		Header: mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagFinalPart, SegIndex: uint32(req.SegmentIndex)},
		Arena:  a,
		Offset: 0,
		Length: int64(len(payload)),
	}, true)
}
