package mediaplane

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/platform/segcache"
	"github.com/moooyo/goby/internal/platform/storage"
)

func TestDirectRangeSmoothSizingNo128KiBCliff(t *testing.T) {
	t.Parallel()

	const size = int64(40<<30) + 777
	svc, o := newDirectOrigin(t, size)

	cases := []struct {
		name           string
		reqLen         int64
		wantOriginByte int64
	}{
		{name: "64KiB", reqLen: 64 << 10, wantOriginByte: 64 << 10},
		{name: "128KiB", reqLen: 128 << 10, wantOriginByte: 128 << 10},
		{name: "129KiB_no_cliff", reqLen: 129 << 10, wantOriginByte: 192 << 10},
		{name: "256KiB", reqLen: 256 << 10, wantOriginByte: 256 << 10},
		{name: "512KiB", reqLen: 512 << 10, wantOriginByte: 512 << 10},
	}

	for i, tc := range cases {
		// Space offsets far apart (64 MiB stride, aligned to 64 KiB) so each is an isolated random probe.
		off := int64(8<<30) + int64(i+1)*(64<<20)
		beforeGETs := o.gets.Load()
		beforeBytes := o.transferred.Load()
		span := fmt.Sprintf("bytes=%d-%d", off, off+tc.reqLen-1)
		o.check(t, directRead(t, svc, http.MethodGet, span, ""), off, tc.reqLen)
		gotGETs := o.gets.Load() - beforeGETs
		gotBytes := o.transferred.Load() - beforeBytes
		if gotGETs != 1 || gotBytes != tc.wantOriginByte {
			t.Fatalf("%s: origin GETs=%d bytes=%d, want GETs=1 bytes=%d",
				tc.name, gotGETs, gotBytes, tc.wantOriginByte)
		}
	}

	// Verify small probe followed by larger overlapping range reuses the cached prefix
	// with zero duplicate bytes fetched from origin.
	base := int64(20 << 30)
	beforeGETs := o.gets.Load()
	beforeBytes := o.transferred.Load()
	o.check(t, directRead(t, svc, http.MethodGet, fmt.Sprintf("bytes=%d-%d", base, base+(64<<10)-1), ""), base, 64<<10)
	o.check(t, directRead(t, svc, http.MethodGet, fmt.Sprintf("bytes=%d-%d", base, base+(256<<10)-1), ""), base, 256<<10)
	if gotGETs, gotBytes := o.gets.Load()-beforeGETs, o.transferred.Load()-beforeBytes; gotGETs != 2 || gotBytes != 256<<10 {
		t.Fatalf("overlapping probe->range fetched GETs=%d bytes=%d, want GETs=2 bytes=%d (no duplicate prefix)",
			gotGETs, gotBytes, 256<<10)
	}
}

func TestDirectRangeAdaptiveSequentialRampVsRandom(t *testing.T) {
	t.Parallel()

	const size = int64(40 << 30)
	svc, o := newDirectOrigin(t, size)

	// 1. Random 129 KiB ranges separated by 32 MiB stay tight (192 KiB each, no over-read).
	const randomCount = 12
	for i := range randomCount {
		off := int64(4<<30) + int64(i)*(32<<20)
		o.check(t, directRead(t, svc, http.MethodGet, fmt.Sprintf("bytes=%d-%d", off, off+(129<<10)-1), ""), off, 129<<10)
	}
	if o.gets.Load() != randomCount || o.transferred.Load() != randomCount*(192<<10) {
		t.Fatalf("random 129 KiB ranges: GETs=%d bytes=%d, want %d/%d",
			o.gets.Load(), o.transferred.Load(), randomCount, randomCount*(192<<10))
	}

	// 2. Sequential 128 KiB ranges across 8 MiB (64 HTTP GETs) adaptively ramp
	// read-ahead up to 2 MiB extents, collapsing origin GETs dramatically.
	seqBase := int64(16 << 30)
	const (
		step      = int64(128 << 10)
		seqChunks = 64 // 8 MiB total
	)
	beforeGETs := o.gets.Load()
	beforeBytes := o.transferred.Load()
	for i := range seqChunks {
		off := seqBase + int64(i)*step
		o.check(t, directRead(t, svc, http.MethodGet, fmt.Sprintf("bytes=%d-%d", off, off+step-1), ""), off, step)
	}
	seqGETs := o.gets.Load() - beforeGETs
	seqBytes := o.transferred.Load() - beforeBytes
	if seqGETs > 10 {
		t.Fatalf("sequential 128 KiB ramp issued %d origin GETs for 64 requests, want <= 10", seqGETs)
	}
	if seqBytes > 10<<20 {
		t.Fatalf("sequential 8 MiB ramp transferred %d origin bytes, want <= 10 MiB", seqBytes)
	}
}

type trackingOverlapBackend struct {
	*syntheticLargeFileBackend
	mu          sync.Mutex
	curActive   int64
	peakActive  int64
	curBytes    int64
	peakBytes   int64
	ranges      [][2]int64
	onOpenRange func(ctx context.Context, offset, length int64) error
}

func (b *trackingOverlapBackend) OpenRange(ctx context.Context, relPath string, offset, length int64) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	b.mu.Lock()
	b.curActive++
	if b.curActive > b.peakActive {
		b.peakActive = b.curActive
	}
	b.curBytes += length
	if b.curBytes > b.peakBytes {
		b.peakBytes = b.curBytes
	}
	b.ranges = append(b.ranges, [2]int64{offset, length})
	b.mu.Unlock()

	release := func() {
		b.mu.Lock()
		b.curActive--
		b.curBytes -= length
		b.mu.Unlock()
	}

	if b.onOpenRange != nil {
		if err := b.onOpenRange(ctx, offset, length); err != nil {
			release()
			return nil, err
		}
	}
	rc, err := b.syntheticLargeFileBackend.OpenRange(ctx, relPath, offset, length)
	if err != nil {
		release()
		return nil, err
	}
	return &releaseOnCloseReadCloser{ReadCloser: rc, onClose: release}, nil
}

type releaseOnCloseReadCloser struct {
	io.ReadCloser
	once    sync.Once
	onClose func()
}

func (r *releaseOnCloseReadCloser) Close() error {
	err := r.ReadCloser.Close()
	r.once.Do(r.onClose)
	return err
}

func TestBlockCacheOverlappingColdReadCoalescingAndCancel(t *testing.T) {
	t.Parallel()

	const (
		fileSize  = int64(32 << 30)
		blockSize = int64(2 << 20)
		pageSize  = int64(64 << 10)
	)

	t.Run("partial_suffix_and_subset_overlap_zero_duplicate_origin_bytes", func(t *testing.T) {
		t.Parallel()
		startedA := make(chan struct{})
		releaseA := make(chan struct{})
		var onceA sync.Once

		b := &trackingOverlapBackend{
			syntheticLargeFileBackend: newSyntheticLargeFileBackend(fileSize),
			onOpenRange: func(ctx context.Context, offset, _ int64) error {
				if offset == 0 {
					onceA.Do(func() { close(startedA) })
					select {
					case <-releaseA:
					case <-ctx.Done():
						return ctx.Err()
					}
				}
				return nil
			},
		}
		cache := NewBlockReadAheadCache(blockSize, 8<<20)
		defer func() { _ = cache.Close() }()

		var wg sync.WaitGroup
		readCheck := func(off, length int64) {
			defer wg.Done()
			ra := cache.WrapReaderAt(context.Background(), 10, 1, fileSize, b, "overlap.mkv")
			defer func() { _ = ra.Close() }()
			buf := make([]byte, length)
			n, err := ra.ReadAt(buf, off)
			if err != nil || int64(n) != length {
				t.Errorf("ReadAt(%d,%d) = (%d,%v)", off, length, n, err)
				return
			}
			b.verify(t, buf, off)
		}

		// Reader A starts [0, 256 KiB).
		wg.Add(1)
		go readCheck(0, 4*pageSize)
		<-startedA

		// Concurrently: B=[128K, 384K) partial overlap, C=[64K, 192K) subset, D=[0, 256K) identical.
		wg.Add(3)
		go readCheck(2*pageSize, 4*pageSize)
		go readCheck(1*pageSize, 2*pageSize)
		go readCheck(0, 4*pageSize)

		deadline := time.Now().Add(2 * time.Second)
		for cache.flights.Coalesced() < 3 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		if got := cache.flights.Coalesced(); got < 3 {
			t.Fatalf("expected >= 3 coalesced overlapping waiters, got %d", got)
		}
		close(releaseA)
		wg.Wait()

		if got := b.readBytes.Load(); got != 6*pageSize {
			t.Fatalf("overlapping cold reads transferred %d origin bytes, want exact %d (zero overlap)", got, 6*pageSize)
		}
	})

	t.Run("prefix_before_inflight_stops_at_inflight_boundary", func(t *testing.T) {
		t.Parallel()
		startedA := make(chan struct{})
		releaseA := make(chan struct{})
		var onceA sync.Once

		b := &trackingOverlapBackend{
			syntheticLargeFileBackend: newSyntheticLargeFileBackend(fileSize),
			onOpenRange: func(ctx context.Context, offset, _ int64) error {
				if offset == 2*pageSize {
					onceA.Do(func() { close(startedA) })
					select {
					case <-releaseA:
					case <-ctx.Done():
						return ctx.Err()
					}
				}
				return nil
			},
		}
		cache := NewBlockReadAheadCache(blockSize, 8<<20)
		defer func() { _ = cache.Close() }()

		var wg sync.WaitGroup
		// Reader A starts [128K, 384K).
		wg.Add(1)
		go func() {
			defer wg.Done()
			ra := cache.WrapReaderAt(context.Background(), 11, 1, fileSize, b, "prefix.mkv")
			defer func() { _ = ra.Close() }()
			buf := make([]byte, 4*pageSize)
			if n, err := ra.ReadAt(buf, 2*pageSize); err != nil || n != len(buf) {
				t.Errorf("A ReadAt = (%d,%v)", n, err)
				return
			}
			b.verify(t, buf, 2*pageSize)
		}()
		<-startedA

		// Reader B requests [0, 384K): must fetch ONLY [0, 128K) and join A for [128K, 384K).
		wg.Add(1)
		go func() {
			defer wg.Done()
			ra := cache.WrapReaderAt(context.Background(), 11, 1, fileSize, b, "prefix.mkv")
			defer func() { _ = ra.Close() }()
			buf := make([]byte, 6*pageSize)
			if n, err := ra.ReadAt(buf, 0); err != nil || n != len(buf) {
				t.Errorf("B ReadAt = (%d,%v)", n, err)
				return
			}
			b.verify(t, buf, 0)
		}()

		// Wait until B has finished [0, 128K) and joined A on page 2.
		deadline := time.Now().Add(2 * time.Second)
		for cache.flights.Coalesced() == 0 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		if cache.flights.Coalesced() == 0 {
			t.Fatal("expected prefix reader B to join in-flight extent A at page 2")
		}
		close(releaseA)
		wg.Wait()

		if got := b.readBytes.Load(); got != 6*pageSize {
			t.Fatalf("prefix + in-flight transferred %d origin bytes, want exact %d", got, 6*pageSize)
		}
	})

	t.Run("leader_cancel_preserves_overlapping_waiter", func(t *testing.T) {
		t.Parallel()
		started := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once

		b := &trackingOverlapBackend{
			syntheticLargeFileBackend: newSyntheticLargeFileBackend(fileSize),
			onOpenRange: func(ctx context.Context, _, _ int64) error {
				once.Do(func() { close(started) })
				select {
				case <-release:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			},
		}
		cache := NewBlockReadAheadCache(blockSize, 8<<20)
		defer func() { _ = cache.Close() }()

		ctxA, cancelA := context.WithCancel(context.Background())
		errA := make(chan error, 1)
		go func() {
			ra := cache.WrapReaderAt(ctxA, 12, 1, fileSize, b, "cancel.mkv")
			defer func() { _ = ra.Close() }()
			_, err := ra.ReadAt(make([]byte, 4*pageSize), 0)
			errA <- err
		}()
		<-started

		gotB := make([]byte, 2*pageSize)
		errB := make(chan error, 1)
		go func() {
			ra := cache.WrapReaderAt(context.Background(), 12, 1, fileSize, b, "cancel.mkv")
			defer func() { _ = ra.Close() }()
			_, err := ra.ReadAt(gotB, pageSize)
			errB <- err
		}()

		deadline := time.Now().Add(2 * time.Second)
		for cache.flights.Coalesced() == 0 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		cancelA()
		if err := <-errA; !errors.Is(err, context.Canceled) {
			t.Fatalf("leader A err = %v, want context.Canceled", err)
		}
		close(release)
		if err := <-errB; err != nil {
			t.Fatalf("overlapping waiter B failed after leader cancel: %v", err)
		}
		b.verify(t, gotB, pageSize)
	})
}

func TestBlockCacheSLRUPollutionProtectionAndDownloadScan(t *testing.T) {
	t.Parallel()

	const (
		size     = int64(32 << 20)
		cacheCap = int64(2 << 20) // 2 MiB SLRU -> 1.5 MiB protected cap, 0.5 MiB probation
		hotBytes = int64(1 << 20) // 1 MiB hot working set (16 x 64 KiB pages)
	)
	o := &directOrigin{tile: make([]byte, (2<<20)+13), size: size}
	for i := range o.tile {
		o.tile[i] = byte((i * 23) ^ (i >> 7))
	}
	server := httptest.NewServer(o)
	defer server.Close()
	backend, err := storage.NewWebDAVBackend(storage.WebDAVConfig{BaseURL: server.URL, HTTPClient: server.Client()})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = backend.Close() }()

	svc, err := NewService(Config{
		Signer:              newTestSigner(t),
		BlockCacheBlockSize: 2 << 20,
		BlockCacheMaxBytes:  cacheCap,
		Assets: &mapAssetResolver{
			backend: backend,
			assets: map[int64]AssetMeta{
				1: {AssetID: 1, LibraryID: 1, MediaRevision: 1, FileSize: size, RelPath: "movie.mp4"},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = svc.Close() }()

	// Access the 1 MiB hot working set twice so it promotes into SLRU protected segment.
	hotSpan := fmt.Sprintf("bytes=0-%d", hotBytes-1)
	o.check(t, directRead(t, svc, http.MethodGet, hotSpan, ""), 0, hotBytes)
	o.check(t, directRead(t, svc, http.MethodGet, hotSpan, ""), 0, hotBytes)

	stWarm := svc.BlockCache().Stats()
	if stWarm.ProtectedBytes < hotBytes {
		t.Fatalf("expected hot working set promoted to protected >= %d, got %+v", hotBytes, stWarm)
	}

	// 1. Flood with 4 MiB of one-shot cold random probes (mixing 128 KiB and 129 KiB).
	for i := range 24 {
		off := int64(4<<20) + int64(i)*(256<<10)
		reqLen := int64(128 << 10)
		if i%2 == 1 {
			reqLen = 129 << 10
		}
		o.check(t, directRead(t, svc, http.MethodGet, fmt.Sprintf("bytes=%d-%d", off, off+reqLen-1), ""), off, reqLen)
	}

	// 2. Flood with a 4 MiB one-shot ServeDownload range scan.
	dlRec := httptest.NewRecorder()
	dlReq := httptest.NewRequest(http.MethodGet, "/download", nil)
	dlReq.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", 16<<20, (20<<20)-1))
	if err := svc.ServeDownload(t.Context(), dlRec, dlReq, 1); err != nil {
		t.Fatalf("ServeDownload: %v", err)
	}
	o.check(t, dlRec, 16<<20, 4<<20)

	// Re-read the entire 1 MiB hot working set: MUST incur ZERO origin GETs!
	getsBeforeRecheck := o.gets.Load()
	o.check(t, directRead(t, svc, http.MethodGet, hotSpan, ""), 0, hotBytes)
	if extra := o.gets.Load() - getsBeforeRecheck; extra != 0 {
		t.Fatalf("hot working set was polluted/evicted by cold scans: %d extra origin GETs", extra)
	}
	stAfter := svc.BlockCache().Stats()
	if stAfter.UsedBytes > cacheCap || stAfter.ProtectedBytes < hotBytes {
		t.Fatalf("unexpected SLRU stats after cold flood: %+v", stAfter)
	}
}

func TestPrefetchNeverExceedsSmallOriginBudget(t *testing.T) {
	c := NewBlockReadAheadCacheWithOptions(BlockCacheOptions{BlockSize: 2 << 20, MaxInFlightBytes: 1 << 20})
	defer c.Close()
	if got := c.prefetchBudgetLimit(); got > 1<<20 {
		t.Fatalf("prefetch limit %d exceeds in-flight cap", got)
	}
}

func TestBlockCacheForegroundInFlightByteAndRequestLimitsAndIOPressure(t *testing.T) {
	t.Parallel()

	if (*Service)(nil).IOPressure() {
		t.Fatal("nil Service.IOPressure() = true, want false")
	}
	if (*BlockReadAheadCache)(nil).IOPressure() {
		t.Fatal("nil BlockReadAheadCache.IOPressure() = true, want false")
	}

	const fileSize = int64(64 << 30)

	t.Run("enforces_max_foreground_requests_and_pressure_zero_alloc", func(t *testing.T) {
		t.Parallel()
		const maxReqs = 3
		gate := make(chan struct{})
		entered := make(chan struct{}, 16)
		b := &trackingOverlapBackend{
			syntheticLargeFileBackend: newSyntheticLargeFileBackend(fileSize),
			onOpenRange: func(ctx context.Context, _, _ int64) error {
				entered <- struct{}{}
				select {
				case <-gate:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			},
		}
		svc, err := NewService(Config{
			Signer:                          newTestSigner(t),
			BlockCacheBlockSize:             2 << 20,
			BlockCacheMaxBytes:              16 << 20,
			BlockCacheMaxInFlightBytes:      8 << 20,
			BlockCacheMaxForegroundRequests: maxReqs,
			Assets:                          &mapAssetResolver{backend: b},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = svc.Close() }()

		if svc.IOPressure() {
			t.Fatal("idle service reported IOPressure=true")
		}

		const totalReaders = 12
		var (
			wg        sync.WaitGroup
			cancels   = make([]context.CancelFunc, totalReaders)
			canceledN atomic.Int64
			okN       atomic.Int64
		)
		for i := range totalReaders {
			rctx, cancel := context.WithCancel(context.Background())
			cancels[i] = cancel
			wg.Add(1)
			go func(idx int, ctx context.Context) {
				defer wg.Done()
				ra := svc.BlockCache().WrapReaderAt(ctx, 200, 1, fileSize, b, "reqs.mkv")
				defer func() { _ = ra.Close() }()
				off := int64(idx+1) * (16 << 20)
				buf := make([]byte, 64<<10)
				n, rerr := ra.ReadAt(buf, off)
				if errors.Is(rerr, context.Canceled) {
					canceledN.Add(1)
					return
				}
				if rerr != nil || n != len(buf) {
					t.Errorf("reader %d: (%d,%v)", idx, n, rerr)
					return
				}
				b.verify(t, buf, off)
				okN.Add(1)
			}(i, rctx)
		}

		// Wait for all 3 slots to fill and remaining readers to queue.
		for range maxReqs {
			select {
			case <-entered:
			case <-time.After(3 * time.Second):
				t.Fatal("timed out waiting for foreground request slots to fill")
			}
		}
		deadline := time.Now().Add(2 * time.Second)
		for svc.BlockCache().Stats().ForegroundWaiters < totalReaders-maxReqs && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}

		if !svc.IOPressure() {
			t.Fatal("expected Service.IOPressure()=true while foreground requests saturated with waiters")
		}

		// Cancel 4 queued/active readers while gate is closed.
		for i := totalReaders - 4; i < totalReaders; i++ {
			cancels[i]()
		}
		deadline = time.Now().Add(2 * time.Second)
		for canceledN.Load() < 4 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		if canceledN.Load() != 4 {
			t.Fatalf("expected 4 cancelled readers to return promptly, got %d", canceledN.Load())
		}

		close(gate)
		wg.Wait()
		for _, c := range cancels {
			c()
		}

		b.mu.Lock()
		peak := b.peakActive
		b.mu.Unlock()
		if peak > maxReqs {
			t.Fatalf("peak concurrent foreground OpenRange = %d, exceeded limit %d", peak, maxReqs)
		}
		if okN.Load() != totalReaders-4 {
			t.Fatalf("completed readers = %d, want %d", okN.Load(), totalReaders-4)
		}
		st := svc.BlockCache().Stats()
		if st.InFlightBytes != 0 || st.ForegroundInFlight != 0 || st.ForegroundWaiters != 0 || svc.IOPressure() {
			t.Fatalf("budget/pressure leaked after drain: stats=%+v pressure=%v", st, svc.IOPressure())
		}
	})

	t.Run("enforces_max_in_flight_bytes_strictly", func(t *testing.T) {
		t.Parallel()
		const maxInFlight = int64(512 << 10) // 512 KiB strict in-flight ceiling
		const reqLen = int64(256 << 10)      // 256 KiB per reader -> at most 2 concurrent!
		gate := make(chan struct{})
		entered := make(chan struct{}, 16)
		b := &trackingOverlapBackend{
			syntheticLargeFileBackend: newSyntheticLargeFileBackend(fileSize),
			onOpenRange: func(ctx context.Context, _, _ int64) error {
				entered <- struct{}{}
				select {
				case <-gate:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			},
		}
		svc, err := NewService(Config{
			Signer:                          newTestSigner(t),
			BlockCacheBlockSize:             2 << 20,
			BlockCacheMaxBytes:              16 << 20,
			BlockCacheMaxInFlightBytes:      maxInFlight,
			BlockCacheMaxForegroundRequests: 16,
			Assets:                          &mapAssetResolver{backend: b},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = svc.Close() }()

		const readers = 10
		var wg sync.WaitGroup
		for i := range readers {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				ra := svc.BlockCache().WrapReaderAt(context.Background(), 201, 1, fileSize, b, "bytes.mkv")
				defer func() { _ = ra.Close() }()
				off := int64(idx+1) * (16 << 20)
				buf := make([]byte, reqLen)
				n, rerr := ra.ReadAt(buf, off)
				if rerr != nil || n != len(buf) {
					t.Errorf("reader %d: (%d,%v)", idx, n, rerr)
					return
				}
				b.verify(t, buf, off)
			}(i)
		}

		// Exactly 2 x 256 KiB = 512 KiB can enter while gate is held.
		for range 2 {
			select {
			case <-entered:
			case <-time.After(3 * time.Second):
				t.Fatal("timed out waiting for in-flight byte budget to fill")
			}
		}
		deadline := time.Now().Add(2 * time.Second)
		for svc.BlockCache().Stats().ForegroundWaiters < readers-2 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		if !svc.IOPressure() {
			t.Fatal("expected IOPressure=true when in-flight byte budget is full")
		}

		close(gate)
		wg.Wait()

		b.mu.Lock()
		peakBytes := b.peakBytes
		b.mu.Unlock()
		if peakBytes > maxInFlight {
			t.Fatalf("peak concurrent OpenRange bytes = %d, exceeded budget %d", peakBytes, maxInFlight)
		}
		if st := svc.BlockCache().Stats(); st.InFlightBytes != 0 || st.ForegroundInFlight != 0 || st.ForegroundWaiters != 0 || svc.IOPressure() {
			t.Fatalf("state leaked after drain: stats=%+v pressure=%v", st, svc.IOPressure())
		}
	})

	t.Run("background_prefetch_alone_never_triggers_IOPressure", func(t *testing.T) {
		t.Parallel()
		gate := make(chan struct{})
		entered := make(chan struct{}, 4)
		b := &trackingOverlapBackend{
			syntheticLargeFileBackend: newSyntheticLargeFileBackend(fileSize),
			onOpenRange: func(ctx context.Context, _, _ int64) error {
				entered <- struct{}{}
				select {
				case <-gate:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			},
		}
		svc, err := NewService(Config{
			Signer:                          newTestSigner(t),
			BlockCacheBlockSize:             64 << 10,
			BlockCacheMaxBytes:              4 << 20,
			BlockCacheMaxInFlightBytes:      256 << 10,
			BlockCacheMaxForegroundRequests: 4,
			Assets:                          &mapAssetResolver{backend: b},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = svc.Close() }()

		svc.BlockCache().PrefetchRange(context.Background(), 202, 1, fileSize, b, "bg.mkv", 0, 128<<10)
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for background prefetch")
		}
		if svc.IOPressure() {
			t.Fatal("background prefetch alone must not trigger IOPressure=true")
		}
		close(gate)
	})
}

func TestServiceMediaInFlightMemoryBudgetRemuxFallbackAndPressure(t *testing.T) {
	t.Parallel()

	// Build a 2 MiB MP4 segment whose size fits segcache (16 MiB) but exceeds
	// MediaInFlightMaxBytes (1 MiB) -> must fall back to progressive streaming
	// with exact bytes, drop cacheBuf cleanly, and leak 0 reserved bytes.
	ra, idxBlob, durMS := buildVirtualMP4Asset(
		t,
		[]int{16},
		[]uint32{128 << 10}, // 16 * 128 KiB = 2 MiB segment
		[]int64{4_000},
	)
	backend := &virtualFileBackend{
		files: map[string]virtualFileEntry{"movies/budget.mp4": {ra: ra, size: ra.fileSize}},
	}
	ring, err := segcache.NewRingStore(16<<20, "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ring.Close() }()

	signer := newTestSigner(t)
	svc, err := NewService(Config{
		Signer:                signer,
		Segments:              ring,
		MediaInFlightMaxBytes: 1 << 20, // 1 MiB strict in-flight remux memory budget
		IndexBuilder:          &staticIndexBuilder{blobs: map[string][]byte{"movies/budget.mp4": idxBlob}},
		Assets: &mapAssetResolver{
			backend: backend,
			assets: map[int64]AssetMeta{
				770: {
					AssetID:       770,
					RelPath:       "movies/budget.mp4",
					Container:     "mp4",
					FileSize:      ra.fileSize,
					DurationMS:    durMS,
					MediaRevision: 1,
					Video:         &VideoTrackMeta{Index: 0, Codec: "h264", Width: 1920, Height: 1080},
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = svc.Close() }()

	// Verify high-water media memory pressure reports via Service.IOPressure().
	if !svc.mediaInFlight.tryReserve(800 << 10) {
		t.Fatal("expected 800 KiB reservation to succeed inside 1 MiB budget")
	}
	if !svc.IOPressure() {
		t.Fatal("expected Service.IOPressure()=true at 800 KiB / 1 MiB media in-flight memory")
	}
	svc.mediaInFlight.release(800 << 10)
	if svc.IOPressure() {
		t.Fatal("expected Service.IOPressure()=false after releasing media in-flight reservation")
	}

	tok := mintRemuxTestTicket(t, signer, 770, 0, 0)
	rec := httptest.NewRecorder()
	svc.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/media/v1/assets/770/remux/video/seg/0.m4s?ticket="+tok, nil))
	if rec.Code != http.StatusOK || rec.Body.Len() < 2<<20 {
		t.Fatalf("progressive fallback failed: status=%d len=%d", rec.Code, rec.Body.Len())
	}
	if ring.Stats().Entries != 0 {
		t.Fatalf("expected streaming cacheBuf to drop under tight MediaInFlightMaxBytes, got ring=%+v", ring.Stats())
	}
	if got := svc.mediaInFlight.usedBytes(); got != 0 || svc.IOPressure() {
		t.Fatalf("media in-flight memory leaked: used=%d pressure=%v", got, svc.IOPressure())
	}
}

func TestPOSIXDirectPreservesSeekableSendfileAndDownloadPolicy(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	payload := bytes.Repeat([]byte("POSIX-SENDFILE-OK!"), 8192)
	if err := os.WriteFile(filepath.Join(root, "local.mp4"), payload, 0o600); err != nil {
		t.Fatal(err)
	}
	posix, err := storage.NewPOSIXBackend(root)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = posix.Close() }()

	policy, err := playstate.NewBufferingPolicy(t.Context(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer policy.Close()

	svc, err := NewService(Config{
		Signer:          newTestSigner(t),
		BufferingPolicy: policy,
		Assets: &mapAssetResolver{
			backend: posix,
			assets: map[int64]AssetMeta{
				88: {AssetID: 88, LibraryID: 1, MediaRevision: 1, FileSize: int64(len(payload)), RelPath: "local.mp4", Container: "mp4"},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = svc.Close() }()

	tok, _, err := svc.MintAssetTicket(ticket.Claims{
		UserID: 1, SessionID: 1, PlaybackID: 1, AssetID: 88, MediaRevision: 1, AllowDirect: true,
	}, time.Minute)
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, "/media/v1/assets/88/direct?ticket="+tok, nil)
	req.Header.Set("Range", "bytes=100-4195")
	rec := httptest.NewRecorder()
	svc.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusPartialContent || !bytes.Equal(rec.Body.Bytes(), payload[100:4196]) {
		t.Fatalf("POSIX direct range status=%d len=%d", rec.Code, rec.Body.Len())
	}
	if rec.Header().Get(parallelLimitHeader) != "4" {
		t.Fatalf("expected %s=4, got %q", parallelLimitHeader, rec.Header().Get(parallelLimitHeader))
	}
	if entries := svc.BlockCache().Stats().Entries; entries != 0 {
		t.Fatalf("POSIX seekable direct play must bypass BlockReadAheadCache, got %d entries", entries)
	}
}

func TestServiceIOPressureZeroAlloc(t *testing.T) {
	svc, err := NewService(Config{Signer: newTestSigner(t)})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = svc.Close() }()

	if allocs := testing.AllocsPerRun(500, func() { _ = svc.IOPressure() }); allocs != 0 {
		t.Fatalf("Service.IOPressure() allocated %.2f allocs/op, want 0", allocs)
	}
}

func BenchmarkDirectRange128KiBVs129KiBAndSequentialRamp(b *testing.B) {
	const fileSize = int64(64 << 30)

	for _, tc := range []struct {
		name   string
		reqLen int64
		seq    bool
	}{
		{name: "Random_128KiB", reqLen: 128 << 10, seq: false},
		{name: "Random_129KiB", reqLen: 129 << 10, seq: false},
		{name: "Random_256KiB", reqLen: 256 << 10, seq: false},
		{name: "Sequential_128KiB_Ramp", reqLen: 128 << 10, seq: true},
	} {
		b.Run(tc.name, func(b *testing.B) {
			svc, o := newDirectOrigin(b, fileSize)
			b.SetBytes(tc.reqLen)
			b.ReportAllocs()
			b.ResetTimer()
			for i := range b.N {
				var start int64
				if tc.seq {
					start = int64(8<<30) + int64(i)*tc.reqLen
				} else {
					start = int64(8<<30) + int64(i%4096)*(8<<20)
				}
				o.check(b, directRead(b, svc, http.MethodGet, fmt.Sprintf("bytes=%d-%d", start, start+tc.reqLen-1), ""), start, tc.reqLen)
			}
			b.StopTimer()
			b.ReportMetric(float64(o.transferred.Load())/float64(max(1, b.N)), "origin-B/op")
			b.ReportMetric(float64(o.gets.Load())/float64(max(1, b.N)), "GETs/op")
		})
	}
}

func BenchmarkBlockCacheOverlappingColdReads(b *testing.B) {
	const (
		fileSize  = int64(64 << 30)
		blockSize = int64(2 << 20)
		readLen   = int64(192 << 10)
	)
	backend := newSyntheticLargeFileBackend(fileSize)
	cache := NewBlockReadAheadCache(blockSize, 16<<20)
	defer func() { _ = cache.Close() }()

	var wave atomic.Int64
	b.SetBytes(readLen)
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		ra := cache.WrapReaderAt(context.Background(), 300, 1, fileSize, backend, "overlap-bench.mkv")
		defer func() { _ = ra.Close() }()
		buf := make([]byte, readLen)
		for pb.Next() {
			// Group every 4 parallel ops onto staggered overlapping windows in the same 512 KiB region.
			step := wave.Add(1)
			region := (step / 4) % 2048
			stagger := (step % 4) * (64 << 10)
			off := int64(16<<30) + region*(4<<20) + stagger
			if _, err := ra.ReadAt(buf, off); err != nil {
				b.Error(err)
				return
			}
		}
	})
	b.StopTimer()
	b.ReportMetric(float64(backend.readBytes.Load())/float64(max(1, b.N)), "origin-B/op")
	b.ReportMetric(float64(cache.Stats().CoalescedReads)/float64(max(1, b.N)), "coalesced/op")
}

func BenchmarkServiceIOPressure(b *testing.B) {
	signer, err := ticket.NewSigner(ticket.KeyRing{ActiveEpoch: 1, Keys: map[uint32][]byte{1: bytes.Repeat([]byte{1}, 32)}})
	if err != nil {
		b.Fatal(err)
	}
	svc, err := NewService(Config{Signer: signer})
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = svc.Close() }()

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		var sink bool
		for pb.Next() {
			sink = svc.IOPressure()
		}
		_ = sink
	})
}
