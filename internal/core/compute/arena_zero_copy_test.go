package compute

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/kernel/hwspec"
	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/kernel/helperwire"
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
