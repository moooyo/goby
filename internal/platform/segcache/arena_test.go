package segcache

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/platform/obs"
)

func TestArenaFileRefCountAndWriteRangeTo(t *testing.T) {
	arena, err := NewArenaFile()
	if err != nil {
		t.Fatalf("NewArenaFile: %v", err)
	}
	if got := arena.Refs(); got != 1 {
		t.Fatalf("initial Refs = %d, want 1", got)
	}

	payload := make([]byte, 256<<10)
	if _, err := rand.Read(payload); err != nil {
		t.Fatalf("rand.Read: %v", err)
	}
	if _, err := arena.File().Write(payload); err != nil {
		t.Fatalf("arena Write: %v", err)
	}

	// Concurrent WriteRangeTo on overlapping/disjoint ranges must preserve exact bytes.
	var wg sync.WaitGroup
	ranges := [][2]int64{
		{0, 64 << 10},
		{17, 131071},
		{64 << 10, 128 << 10},
		{192 << 10, 64 << 10},
	}
	for _, rg := range ranges {
		wg.Add(1)
		go func(off, length int64) {
			defer wg.Done()
			var buf bytes.Buffer
			n, werr := arena.WriteRangeTo(&buf, off, length)
			if werr != nil {
				t.Errorf("WriteRangeTo(%d, %d): %v", off, length, werr)
				return
			}
			if n != length {
				t.Errorf("WriteRangeTo(%d, %d) wrote %d", off, length, n)
				return
			}
			if !bytes.Equal(buf.Bytes(), payload[off:off+length]) {
				t.Errorf("WriteRangeTo(%d, %d) byte mismatch", off, length)
			}
		}(rg[0], rg[1])
	}
	wg.Wait()

	if !arena.Acquire() {
		t.Fatal("Acquire failed while live")
	}
	if got := arena.Refs(); got != 2 {
		t.Fatalf("Refs after Acquire = %d, want 2", got)
	}
	if err := arena.Release(); err != nil {
		t.Fatalf("first Release: %v", err)
	}
	if got := arena.Refs(); got != 1 {
		t.Fatalf("Refs after first Release = %d, want 1", got)
	}
	if err := arena.Release(); err != nil {
		t.Fatalf("final Release: %v", err)
	}
	if got := arena.Refs(); got != 0 {
		t.Fatalf("Refs after final Release = %d, want 0", got)
	}
	// Extra Release and post-close Acquire must be safe no-ops.
	if err := arena.Release(); err != nil {
		t.Fatalf("extra Release: %v", err)
	}
	if arena.Acquire() {
		t.Fatal("Acquire succeeded after Refs reached 0")
	}
}

func TestRingStoreArenaSegmentPutOpenWriteToEvictionAndSpill(t *testing.T) {
	ctx := context.Background()
	spillDir := t.TempDir()
	// Budget holds 2 segments of 128 KiB each; inserting a 3rd evicts and spills the oldest.
	store, err := NewRingStoreWithConfig(Config{
		MaxBytes:      256 << 10,
		SpillDir:      spillDir,
		MaxSpillBytes: 2 << 20,
	})
	if err != nil {
		t.Fatalf("NewRingStoreWithConfig: %v", err)
	}
	defer store.Close()

	arena, err := NewArenaFile()
	if err != nil {
		t.Fatalf("NewArenaFile: %v", err)
	}

	seg0 := bytes.Repeat([]byte("A0123456"), 16<<10) // 128 KiB
	seg1 := bytes.Repeat([]byte("B7654321"), 16<<10) // 128 KiB
	if _, err := arena.File().Write(seg0); err != nil {
		t.Fatalf("write seg0: %v", err)
	}
	if _, err := arena.File().Write(seg1); err != nil {
		t.Fatalf("write seg1: %v", err)
	}

	k0 := SegmentKey{AssetID: 10, MediaRevision: 1, ProfileHash: "p1", Track: "video", Index: 0}
	k1 := SegmentKey{AssetID: 10, MediaRevision: 1, ProfileHash: "p1", Track: "video", Index: 1}
	k2 := SegmentKey{AssetID: 10, MediaRevision: 1, ProfileHash: "p1", Track: "video", Index: 2}

	if err := store.PutArenaSegment(ctx, k0, arena, 0, int64(len(seg0))); err != nil {
		t.Fatalf("PutArenaSegment(k0): %v", err)
	}
	if !store.Resident(k0) {
		t.Fatal("expected arena-backed k0 to report Resident=true")
	}

	// OpenSegment on k0 must return an Arena-backed handle with exact WriteTo parity.
	h0, err := store.OpenSegment(ctx, k0)
	if err != nil {
		t.Fatalf("OpenSegment(k0): %v", err)
	}
	if !h0.IsArenaBacked() || h0.Len() != int64(len(seg0)) {
		t.Fatalf("h0 arena=%v len=%d, want true %d", h0.IsArenaBacked(), h0.Len(), len(seg0))
	}
	var out0 bytes.Buffer
	if _, err := h0.WriteTo(&out0); err != nil {
		t.Fatalf("h0.WriteTo: %v", err)
	}
	if err := h0.Close(); err != nil {
		t.Fatalf("h0.Close: %v", err)
	}
	if !bytes.Equal(out0.Bytes(), seg0) {
		t.Fatal("h0.WriteTo bytes mismatch")
	}

	// Put k1 AFTER touching k0 so k0 has a strictly older touchSeq than k1 across shards.
	if err := store.PutArenaSegment(ctx, k1, arena, int64(len(seg0)), int64(len(seg1))); err != nil {
		t.Fatalf("PutArenaSegment(k1): %v", err)
	}
	// Producer drops its own ref; RingStore owns 2 refs (k0 and k1).
	if err := arena.Release(); err != nil {
		t.Fatalf("producer Release: %v", err)
	}
	if got := arena.Refs(); got != 2 {
		t.Fatalf("arena Refs after 2 puts = %d, want 2", got)
	}
	if !store.Resident(k1) {
		t.Fatal("expected arena-backed k1 to report Resident=true")
	}

	// Fallback Store.Get must materialize exact bytes for Arena-backed entries too.
	got1, err := store.Get(ctx, k1)
	if err != nil {
		t.Fatalf("Get(k1): %v", err)
	}
	if !bytes.Equal(got1, seg1) {
		t.Fatal("Get(k1) bytes mismatch")
	}

	// Insert k2 (128 KiB) to evict k0 (strictly oldest) to NVMe spill!
	seg2 := bytes.Repeat([]byte("C9999999"), 16<<10)
	if err := store.Put(ctx, k2, seg2); err != nil {
		t.Fatalf("Put(k2): %v", err)
	}
	if err := store.WaitSpills(ctx); err != nil {
		t.Fatalf("WaitSpills: %v", err)
	}
	// k0 spilled to NVMe and released its arena ref; only k1 holds arena now.
	if got := arena.Refs(); got != 1 {
		t.Fatalf("arena Refs after spilling k0 = %d, want 1", got)
	}

	// OpenSegment on spilled k0 must return an NVMe file-backed handle with exact bytes.
	h0Spill, err := store.OpenSegment(ctx, k0)
	if err != nil {
		t.Fatalf("OpenSegment(spilled k0): %v", err)
	}
	if !h0Spill.IsFileBacked() || h0Spill.IsArenaBacked() {
		t.Fatalf("spilled handle file=%v arena=%v, want true false", h0Spill.IsFileBacked(), h0Spill.IsArenaBacked())
	}
	var spillOut bytes.Buffer
	if _, err := h0Spill.WriteTo(&spillOut); err != nil {
		t.Fatalf("spilled WriteTo: %v", err)
	}
	if err := h0Spill.Close(); err != nil {
		t.Fatalf("spilled Close: %v", err)
	}
	if !bytes.Equal(spillOut.Bytes(), seg0) {
		t.Fatal("spilled k0 WriteTo bytes mismatch")
	}

	// DeletePrefix removes k1 (and k0, k2) and must drop arena refcount to 0!
	if err := store.DeletePrefix(ctx, 10, 1); err != nil {
		t.Fatalf("DeletePrefix: %v", err)
	}
	if got := arena.Refs(); got != 0 {
		t.Fatalf("arena Refs after DeletePrefix = %d, want 0", got)
	}
}

func TestArenaOpenAndWriteToAvoidsFullSegmentHeapAlloc(t *testing.T) {
	ctx := context.Background()
	const segSize = 2 << 20 // 2 MiB
	store, err := NewRingStore(16<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	defer store.Close()

	arena, err := NewArenaFile()
	if err != nil {
		t.Fatalf("NewArenaFile: %v", err)
	}
	defer arena.Release()
	if _, err := arena.File().Write(bytes.Repeat([]byte("Z"), segSize)); err != nil {
		t.Fatalf("write arena: %v", err)
	}

	k := SegmentKey{AssetID: 42, MediaRevision: 1, ProfileHash: "1080p", Track: "video", Index: 0}
	if err := store.PutArenaSegment(ctx, k, arena, 0, segSize); err != nil {
		t.Fatalf("PutArenaSegment: %v", err)
	}

	// Warm sync.Pool before measuring.
	hWarm, err := store.OpenSegment(ctx, k)
	if err != nil {
		t.Fatalf("OpenSegment warmup: %v", err)
	}
	_, _ = hWarm.WriteTo(io.Discard)
	_ = hWarm.Close()

	allocs := testing.AllocsPerRun(50, func() {
		h, oerr := store.OpenSegment(ctx, k)
		if oerr != nil {
			t.Fatalf("OpenSegment: %v", oerr)
		}
		n, werr := h.WriteTo(io.Discard)
		if werr != nil || n != segSize {
			t.Fatalf("WriteTo: n=%d err=%v", n, werr)
		}
		_ = h.Close()
	})
	if allocs > 10 {
		t.Fatalf("OpenSegment+WriteTo(2MiB) allocs/op = %.1f, want <= 10 (zero full-segment heap alloc)", allocs)
	}
}

func TestArenaWriteRangeToTCPConnAndEvictionPunchRace(t *testing.T) {
	ctx := context.Background()
	arena, err := NewArenaFile()
	if err != nil {
		t.Fatalf("NewArenaFile: %v", err)
	}

	const sliceLen = 64 << 10
	seg0 := make([]byte, sliceLen)
	seg1 := make([]byte, sliceLen)
	if _, err := rand.Read(seg0); err != nil {
		t.Fatalf("rand.Read(seg0): %v", err)
	}
	if _, err := rand.Read(seg1); err != nil {
		t.Fatalf("rand.Read(seg1): %v", err)
	}
	if _, err := arena.File().Write(seg0); err != nil {
		t.Fatalf("write seg0: %v", err)
	}
	if _, err := arena.File().Write(seg1); err != nil {
		t.Fatalf("write seg1: %v", err)
	}

	// Verify concurrent WriteRangeTo over real TCP sockets (exercises direct
	// offset syscall.Sendfile on Linux). Pair each dial/accept before spawning
	// concurrent transfers so sockets are matched deterministically.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	defer ln.Close()

	type tcpPair struct {
		cli      net.Conn
		srv      net.Conn
		off      int64
		expected []byte
	}
	pairs := make([]tcpPair, 0, 2)
	for idx, want := range [][]byte{seg0, seg1} {
		cli, derr := net.Dial("tcp", ln.Addr().String())
		if derr != nil {
			t.Fatalf("net.Dial: %v", derr)
		}
		srv, aerr := ln.Accept()
		if aerr != nil {
			_ = cli.Close()
			t.Fatalf("Accept: %v", aerr)
		}
		pairs = append(pairs, tcpPair{
			cli:      cli,
			srv:      srv,
			off:      int64(idx) * sliceLen,
			expected: want,
		})
	}

	var wg sync.WaitGroup
	for _, p := range pairs {
		wg.Add(1)
		go func(tp tcpPair) {
			defer wg.Done()
			defer tp.cli.Close()

			readDone := make(chan []byte, 1)
			go func() {
				got, _ := io.ReadAll(tp.cli)
				readDone <- got
			}()

			n, werr := arena.WriteRangeTo(tp.srv, tp.off, int64(len(tp.expected)))
			_ = tp.srv.Close()
			if werr != nil || n != int64(len(tp.expected)) {
				t.Errorf("WriteRangeTo(TCP, off=%d) = (%d, %v), want %d", tp.off, n, werr, len(tp.expected))
				return
			}
			got := <-readDone
			if !bytes.Equal(got, tp.expected) {
				t.Errorf("WriteRangeTo(TCP, off=%d) payload mismatch (got %d bytes)", tp.off, len(got))
			}
		}(p)
	}
	wg.Wait()

	// Evict seg0 while an active SegmentHandle reader is still open; reader must
	// observe intact bytes and PunchHole must only run after the reader closes.
	store, err := NewRingStore(sliceLen, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	defer store.Close()

	k0 := SegmentKey{AssetID: 88, MediaRevision: 1, ProfileHash: "p1", Track: "video", Index: 0}
	k1 := SegmentKey{AssetID: 88, MediaRevision: 1, ProfileHash: "p1", Track: "video", Index: 1}
	if err := store.PutArenaSegment(ctx, k0, arena, 0, sliceLen); err != nil {
		t.Fatalf("PutArenaSegment(k0): %v", err)
	}
	h0, err := store.OpenSegment(ctx, k0)
	if err != nil {
		t.Fatalf("OpenSegment(k0): %v", err)
	}

	// Evict k0 while h0 is still open.
	if err := store.PutArenaSegment(ctx, k1, arena, sliceLen, sliceLen); err != nil {
		t.Fatalf("PutArenaSegment(k1): %v", err)
	}
	if err := arena.Release(); err != nil {
		t.Fatalf("producer Release: %v", err)
	}

	// Reader must still read exact seg0 bytes even after eviction!
	var out0 bytes.Buffer
	if _, err := h0.WriteTo(&out0); err != nil {
		t.Fatalf("h0.WriteTo after eviction: %v", err)
	}
	if !bytes.Equal(out0.Bytes(), seg0) {
		t.Fatal("h0 bytes corrupted by premature hole punch while reader active")
	}
	if err := h0.Close(); err != nil {
		t.Fatalf("h0.Close: %v", err)
	}

	// Adjacent seg1 must remain completely intact after seg0 hole punch.
	got1, err := store.Get(ctx, k1)
	if err != nil {
		t.Fatalf("Get(k1) after k0 punch: %v", err)
	}
	if !bytes.Equal(got1, seg1) {
		t.Fatal("adjacent seg1 bytes corrupted by seg0 hole punch")
	}
	if got := arena.Refs(); got != 1 {
		t.Fatalf("arena Refs = %d, want 1 (only k1)", got)
	}
}

func TestArenaWriteRangeToHTTPServerWithStatusResponseWriter(t *testing.T) {
	arena, err := NewArenaFile()
	if err != nil {
		t.Fatalf("NewArenaFile: %v", err)
	}
	defer arena.Release()

	const totalSize = 512 << 10
	payload := make([]byte, totalSize)
	if _, err := rand.Read(payload); err != nil {
		t.Fatalf("rand.Read: %v", err)
	}
	if _, err := arena.File().Write(payload); err != nil {
		t.Fatalf("arena Write: %v", err)
	}

	// Verify SegmentHandle.ReadAt reads small prefixes without mutating arena cursor.
	h, err := NewArenaHandle(arena, 123, 64)
	if err != nil {
		t.Fatalf("NewArenaHandle: %v", err)
	}
	var prefix [12]byte
	pn, perr := h.ReadAt(prefix[:], 0)
	if perr != nil || pn != 12 || !bytes.Equal(prefix[:], payload[123:135]) {
		t.Fatalf("ReadAt prefix = (%d, %v), want 12 matching bytes", pn, perr)
	}
	_ = h.Close()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rw := obs.NewStatusResponseWriter(w)
		off, _ := strconv.ParseInt(r.URL.Query().Get("off"), 10, 64)
		length, _ := strconv.ParseInt(r.URL.Query().Get("len"), 10, 64)
		rw.Header().Set("Content-Type", "application/octet-stream")
		rw.Header().Set("Content-Length", strconv.FormatInt(length, 10))
		rw.WriteHeader(http.StatusOK)
		n, werr := arena.WriteRangeTo(rw, off, length)
		if werr != nil || n != length {
			t.Errorf("WriteRangeTo(off=%d, len=%d) = (%d, %v)", off, length, n, werr)
			return
		}
		if rw.Bytes() != length {
			t.Errorf("StatusResponseWriter.Bytes() = %d, want %d", rw.Bytes(), length)
		}
	}))
	defer srv.Close()

	ranges := [][2]int64{
		{0, 128 << 10},
		{37, 96 << 10},
		{128 << 10, 192 << 10},
		{256 << 10, 128 << 10},
		{320 << 10, 192 << 10},
		{4097, 65535},
	}

	client := srv.Client()
	var wg sync.WaitGroup
	for round := range 4 {
		for _, rg := range ranges {
			wg.Add(1)
			go func(round int, off, length int64) {
				defer wg.Done()
				resp, gerr := client.Get(fmt.Sprintf("%s/?off=%d&len=%d", srv.URL, off, length))
				if gerr != nil {
					t.Errorf("round %d GET(%d,%d): %v", round, off, length, gerr)
					return
				}
				defer resp.Body.Close()
				body, rerr := io.ReadAll(resp.Body)
				if rerr != nil {
					t.Errorf("round %d ReadAll(%d,%d): %v", round, off, length, rerr)
					return
				}
				if resp.StatusCode != http.StatusOK {
					t.Errorf("round %d status(%d,%d) = %d", round, off, length, resp.StatusCode)
					return
				}
				if !bytes.Equal(body, payload[off:off+length]) {
					t.Errorf("round %d payload mismatch for range [%d, %d): got %d bytes", round, off, off+length, len(body))
				}
			}(round, rg[0], rg[1])
		}
	}
	wg.Wait()
}

func BenchmarkRingStorePutAndGetBytes_2MiB(b *testing.B) {
	ctx := context.Background()
	const segSize = 2 << 20
	payload := bytes.Repeat([]byte{0x5A}, segSize)
	store, err := NewRingStore(64<<20, "")
	if err != nil {
		b.Fatal(err)
	}
	defer store.Close()

	k := SegmentKey{AssetID: 1, MediaRevision: 1, ProfileHash: "1080p", Track: "video", Index: 0}
	b.SetBytes(segSize)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := store.Put(ctx, k, payload); err != nil {
			b.Fatal(err)
		}
		got, err := store.Get(ctx, k)
		if err != nil {
			b.Fatal(err)
		}
		if _, err := io.Discard.Write(got); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkRingStorePutAndOpenArena_2MiB(b *testing.B) {
	ctx := context.Background()
	const segSize = 2 << 20
	store, err := NewRingStore(64<<20, "")
	if err != nil {
		b.Fatal(err)
	}
	defer store.Close()

	arena, err := NewArenaFile()
	if err != nil {
		b.Fatal(err)
	}
	defer arena.Release()
	if _, err := arena.File().Write(bytes.Repeat([]byte{0x5A}, segSize)); err != nil {
		b.Fatal(err)
	}

	k := SegmentKey{AssetID: 1, MediaRevision: 1, ProfileHash: "1080p", Track: "video", Index: 0}
	b.SetBytes(segSize)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := store.PutArenaSegment(ctx, k, arena, 0, segSize); err != nil {
			b.Fatal(err)
		}
		h, err := store.OpenSegment(ctx, k)
		if err != nil {
			b.Fatal(err)
		}
		if _, err := h.WriteTo(io.Discard); err != nil {
			b.Fatal(err)
		}
		_ = h.Close()
	}
}

func BenchmarkRingStoreSpillOpenWriteTo_2MiB(b *testing.B) {
	ctx := context.Background()
	const segSize = 2 << 20
	store, err := NewRingStoreWithConfig(Config{
		MaxBytes:      segSize,
		SpillDir:      b.TempDir(),
		MaxSpillBytes: 16 << 20,
	})
	if err != nil {
		b.Fatal(err)
	}
	defer store.Close()

	k0 := SegmentKey{AssetID: 1, MediaRevision: 1, ProfileHash: "1080p", Track: "video", Index: 0}
	k1 := SegmentKey{AssetID: 1, MediaRevision: 1, ProfileHash: "1080p", Track: "video", Index: 1}
	payload := bytes.Repeat([]byte{0x3C}, segSize)
	if err := store.Put(ctx, k0, payload); err != nil {
		b.Fatal(err)
	}
	if err := store.Put(ctx, k1, payload); err != nil {
		b.Fatal(err)
	}
	if err := store.WaitSpills(ctx); err != nil {
		b.Fatal(err)
	}

	b.Run("OpenSegment_WriteTo", func(b *testing.B) {
		b.SetBytes(segSize)
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			h, err := store.OpenSegment(ctx, k0)
			if err != nil {
				b.Fatal(err)
			}
			if _, err := h.WriteTo(io.Discard); err != nil {
				b.Fatal(err)
			}
			_ = h.Close()
		}
	})

	b.Run("Get_ReadFile", func(b *testing.B) {
		b.SetBytes(segSize)
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			got, err := store.Get(ctx, k0)
			if err != nil {
				b.Fatal(err)
			}
			if _, err := io.Discard.Write(got); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func TestManagedArenaPoolRotation(t *testing.T) {
	pool := newManagedArenaPool(128 << 10)
	pool.rotateBytes = 96 << 10 // force rotation after 2 x 48 KiB allocations

	p0 := make([]byte, (48<<10)+17) // unaligned length to verify page-aligned reservation
	p1 := make([]byte, (48<<10)+31)
	p2 := make([]byte, (48<<10)+5)
	_, _ = rand.Read(p0)
	_, _ = rand.Read(p1)
	_, _ = rand.Read(p2)

	sl0, err := pool.writeBytes(p0)
	if err != nil {
		t.Fatalf("writeBytes(p0): %v", err)
	}
	if sl0.offset%pool.pageSize != 0 || sl0.punchLen%pool.pageSize != 0 || sl0.punchLen < sl0.length {
		t.Fatalf("sl0 alignment invalid: off=%d len=%d punchLen=%d page=%d", sl0.offset, sl0.length, sl0.punchLen, pool.pageSize)
	}
	sl1, err := pool.writeBytes(p1)
	if err != nil {
		t.Fatalf("writeBytes(p1): %v", err)
	}
	if sl1.arena == sl0.arena {
		t.Fatal("expected rotation to fresh ArenaFile once offset+alignedLen > rotateBytes")
	}
	sl2, err := pool.writeBytes(p2)
	if err != nil {
		t.Fatalf("writeBytes(p2): %v", err)
	}

	for idx, tc := range []struct {
		sl   *arenaSlice
		want []byte
	}{{sl0, p0}, {sl1, p1}, {sl2, p2}} {
		got, rerr := tc.sl.arena.ReadRange(tc.sl.offset, tc.sl.length)
		if rerr != nil || !bytes.Equal(got, tc.want) {
			t.Fatalf("slice %d mismatch: err=%v len=%d want=%d", idx, rerr, len(got), len(tc.want))
		}
	}

	a0, a1, a2 := sl0.arena, sl1.arena, sl2.arena
	pool.close()
	_ = sl0.releaseEntry(true)
	_ = sl1.releaseEntry(true)
	_ = sl2.releaseEntry(true)
	if a0.Refs() != 0 || a1.Refs() != 0 || a2.Refs() != 0 {
		t.Fatalf("arena ref leak after pool.close + releaseEntry: refs=(%d,%d,%d)", a0.Refs(), a1.Refs(), a2.Refs())
	}
}

func TestRingStorePutLargeSegmentManagedArenaAndOpenOrCompute(t *testing.T) {
	ctx := context.Background()
	store, err := NewRingStore(8<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	defer store.Close()

	payload := make([]byte, 128<<10) // >= 32 KiB managedArenaThreshold
	_, _ = rand.Read(payload)

	kPut := SegmentKey{AssetID: 501, MediaRevision: 1, ProfileHash: "cmaf-remux", Track: "video", Index: 0}
	if err := store.Put(ctx, kPut, payload); err != nil {
		t.Fatalf("Put: %v", err)
	}
	hPut, err := store.OpenSegment(ctx, kPut)
	if err != nil {
		t.Fatalf("OpenSegment(kPut): %v", err)
	}
	defer hPut.Close()
	if arenaSupportsManagedZeroCopy() && !hPut.IsArenaBacked() {
		t.Fatal("expected >= 32 KiB Put segment on Linux to be backed by managed memfd ArenaFile")
	}
	var outPut bytes.Buffer
	if _, err := hPut.WriteTo(&outPut); err != nil || !bytes.Equal(outPut.Bytes(), payload) {
		t.Fatalf("hPut WriteTo mismatch: err=%v len=%d", err, outPut.Len())
	}

	// OpenOrCompute: cold miss computes once, coalesced followers do not double-count hits,
	// and subsequent warm hit serves zero-copy handle with exactly 1 hit increment.
	kComp := SegmentKey{AssetID: 501, MediaRevision: 1, ProfileHash: "cmaf-remux", Track: "video", Index: 2}
	hitsBefore := store.Stats().Hits
	gate := make(chan struct{})
	started := make(chan struct{})
	var calls atomic.Int32
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			h, _, oerr := OpenOrCompute(ctx, store, kComp, func(context.Context) ([]byte, error) {
				if calls.Add(1) == 1 {
					close(started)
				}
				<-gate
				return payload, nil
			})
			if oerr != nil {
				errs <- oerr
				return
			}
			defer h.Close()
			got, berr := h.Bytes()
			if berr != nil || !bytes.Equal(got, payload) {
				errs <- io.ErrUnexpectedEOF
			}
		}()
	}
	<-started
	time.Sleep(10 * time.Millisecond)
	close(gate)
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Fatalf("concurrent OpenOrCompute: %v", e)
	}
	if calls.Load() != 1 {
		t.Fatalf("cold OpenOrCompute calls = %d, want 1", calls.Load())
	}
	if gotHits := store.Stats().Hits - hitsBefore; gotHits != 0 {
		t.Fatalf("coalesced cold OpenOrCompute recorded %d spurious hits, want 0", gotHits)
	}

	hHit, hit, err := OpenOrCompute(ctx, store, kComp, func(context.Context) ([]byte, error) {
		calls.Add(1)
		return nil, io.ErrUnexpectedEOF
	})
	if err != nil || !hit || calls.Load() != 1 {
		t.Fatalf("warm OpenOrCompute: hit=%v calls=%d err=%v", hit, calls.Load(), err)
	}
	if gotHits := store.Stats().Hits - hitsBefore; gotHits != 1 {
		t.Fatalf("warm OpenOrCompute recorded %d hits, want 1", gotHits)
	}
	if arenaSupportsManagedZeroCopy() && !hHit.IsArenaBacked() {
		t.Fatal("expected warm OpenOrCompute hit on Linux to be Arena-backed")
	}
	var outHit bytes.Buffer
	if _, err := hHit.WriteTo(&outHit); err != nil || !bytes.Equal(outHit.Bytes(), payload) {
		t.Fatalf("warm OpenOrCompute WriteTo mismatch: err=%v", err)
	}
	if err := hHit.Close(); err != nil {
		t.Fatalf("hHit.Close: %v", err)
	}
}

func TestRingStoreStatsPopulateL2SpillMetrics(t *testing.T) {
	ctx := context.Background()
	store, err := NewRingStore(128<<10, t.TempDir())
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	defer store.Close()

	seg0 := bytes.Repeat([]byte("A"), 80<<10)
	seg1 := bytes.Repeat([]byte("B"), 80<<10)
	k0 := SegmentKey{AssetID: 601, MediaRevision: 1, ProfileHash: "1080p", Track: "video", Index: 0}
	k1 := SegmentKey{AssetID: 601, MediaRevision: 1, ProfileHash: "1080p", Track: "video", Index: 1}

	if err := store.Put(ctx, k0, seg0); err != nil {
		t.Fatalf("Put(k0): %v", err)
	}
	if err := store.Put(ctx, k1, seg1); err != nil {
		t.Fatalf("Put(k1): %v", err)
	}
	if err := store.WaitSpills(ctx); err != nil {
		t.Fatalf("WaitSpills: %v", err)
	}

	st := store.Stats()
	if st.L2Writes != 1 || st.SpillFiles != 1 {
		t.Fatalf("after spill: L2Writes=%d SpillFiles=%d, want (1, 1)", st.L2Writes, st.SpillFiles)
	}
	if st.L2Hits != 0 {
		t.Fatalf("before spill read: L2Hits=%d, want 0", st.L2Hits)
	}

	h, err := store.OpenSegment(ctx, k0)
	if err != nil {
		t.Fatalf("OpenSegment(spilled k0): %v", err)
	}
	got, err := h.Bytes()
	_ = h.Close()
	if err != nil || !bytes.Equal(got, seg0) {
		t.Fatalf("spilled k0 mismatch: err=%v len=%d", err, len(got))
	}
	if st := store.Stats(); st.L2Hits != 1 {
		t.Fatalf("after spill read: L2Hits=%d, want 1", st.L2Hits)
	}
}

func TestSegmentHandleReadAtEOFContract(t *testing.T) {
	payload := []byte("0123456789abcdef") // 16 bytes
	prefix := []byte("PREFIX")
	suffix := []byte("SUFFIX")

	arena, err := NewArenaFile()
	if err != nil {
		t.Fatalf("NewArenaFile: %v", err)
	}
	defer arena.Release()
	if _, err := arena.File().Write(append(append(append([]byte(nil), prefix...), payload...), suffix...)); err != nil {
		t.Fatalf("arena write: %v", err)
	}
	arenaHandle, err := NewArenaHandle(arena, int64(len(prefix)), int64(len(payload)))
	if err != nil {
		t.Fatalf("NewArenaHandle: %v", err)
	}
	defer arenaHandle.Close()

	spillPath := filepath.Join(t.TempDir(), "spill.seg")
	if err := os.WriteFile(spillPath, append(append(append([]byte(nil), prefix...), payload...), suffix...), 0o600); err != nil {
		t.Fatalf("os.WriteFile: %v", err)
	}
	spillFile, err := os.Open(spillPath)
	if err != nil {
		t.Fatalf("os.Open: %v", err)
	}
	fileHandle := &SegmentHandle{
		file:   spillFile,
		offset: int64(len(prefix)),
		length: int64(len(payload)),
	}
	defer fileHandle.Close()

	handles := []struct {
		name string
		h    *SegmentHandle
	}{
		{"memory", NewBytesHandle(payload)},
		{"arena", arenaHandle},
		{"file", fileHandle},
	}

	for _, tc := range handles {
		t.Run(tc.name, func(t *testing.T) {
			// Empty slice read returns (0, nil).
			if n, err := tc.h.ReadAt(nil, 0); n != 0 || err != nil {
				t.Fatalf("ReadAt(nil, 0) = (%d, %v), want (0, nil)", n, err)
			}

			// Full middle read returns (len(buf), nil).
			buf := make([]byte, 6)
			n, err := tc.h.ReadAt(buf, 4)
			if err != nil || n != 6 || !bytes.Equal(buf, payload[4:10]) {
				t.Fatalf("full middle ReadAt = (%d, %q, %v), want (6, %q, nil)", n, buf, err, payload[4:10])
			}

			// Exact-tail read (off + len == length) returns (len(buf), nil).
			exact := make([]byte, 6)
			n, err = tc.h.ReadAt(exact, 10)
			if err != nil || n != 6 || !bytes.Equal(exact, payload[10:16]) {
				t.Fatalf("exact tail ReadAt = (%d, %q, %v), want (6, %q, nil)", n, exact, err, payload[10:16])
			}

			// Short tail read (off + len > length) MUST return (rem, io.EOF)
			// and never bleed into trailing bytes outside [offset, offset+length).
			tail := bytes.Repeat([]byte{'X'}, 10)
			n, err = tc.h.ReadAt(tail, 12)
			if !errors.Is(err, io.EOF) || n != 4 || !bytes.Equal(tail[:4], payload[12:16]) || !bytes.Equal(tail[4:], bytes.Repeat([]byte{'X'}, 6)) {
				t.Fatalf("short tail ReadAt = (%d, %q, %v), want (4, %q+XXXXXX, io.EOF)", n, tail, err, payload[12:16])
			}

			// off == length, off > length, and off < 0 return (0, io.EOF).
			for _, off := range []int64{int64(len(payload)), int64(len(payload)) + 5, -1} {
				n, err = tc.h.ReadAt(buf, off)
				if !errors.Is(err, io.EOF) || n != 0 {
					t.Fatalf("ReadAt(off=%d) = (%d, %v), want (0, io.EOF)", off, n, err)
				}
			}
		})
	}
}

type fakeH2ResponseWriter struct {
	httptest.ResponseRecorder
}

func (*fakeH2ResponseWriter) Push(string, *http.PushOptions) error { return http.ErrNotSupported }

type fakePlainReaderFromRW struct {
	httptest.ResponseRecorder
}

func (f *fakePlainReaderFromRW) ReadFrom(r io.Reader) (int64, error) {
	return io.Copy(&f.ResponseRecorder, r)
}

func TestCanUseReaderFromSendfile(t *testing.T) {
	if canUseReaderFromSendfile(nil) {
		t.Fatal("nil writer must not use sendfile")
	}
	if canUseReaderFromSendfile(io.Discard) {
		t.Fatal("io.Discard must not use sendfile")
	}
	if canUseReaderFromSendfile(&tls.Conn{}) {
		t.Fatal("*tls.Conn must not use sendfile")
	}
	if canUseReaderFromSendfile(httptest.NewRecorder()) {
		t.Fatal("ResponseRecorder without ReaderFrom must not use sendfile")
	}
	// Middleware StatusResponseWriter wrapping HTTP/2 ResponseWriter (implements http.Pusher, not io.ReaderFrom).
	h2Wrapped := obs.NewStatusResponseWriter(&fakeH2ResponseWriter{})
	if canUseReaderFromSendfile(h2Wrapped) {
		t.Fatal("wrapped HTTP/2 writer must skip /proc/self/fd sendfile")
	}
	// Middleware StatusResponseWriter wrapping ResponseRecorder (non-ReaderFrom base).
	recWrapped := obs.NewStatusResponseWriter(httptest.NewRecorder())
	if canUseReaderFromSendfile(recWrapped) {
		t.Fatal("wrapped non-ReaderFrom writer must skip /proc/self/fd sendfile")
	}
	// Middleware StatusResponseWriter wrapping plain HTTP/1.1 ReaderFrom base.
	plainWrapped := obs.NewStatusResponseWriter(&fakePlainReaderFromRW{})
	if !canUseReaderFromSendfile(plainWrapped) {
		t.Fatal("wrapped plain HTTP/1.1 ReaderFrom writer must allow sendfile")
	}
}

func TestSharedArenaLeaseReusesFDAndConcurrentRaceFree(t *testing.T) {
	ctx := context.Background()
	store, err := NewRingStore(2<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	defer store.Close()

	// Sequential writes reuse the exact same ArenaFile across many segments.
	seenArenas := make(map[*ArenaFile]struct{})
	for i := range 32 {
		lease, err := AcquireSharedArena(store)
		if err != nil {
			t.Fatalf("AcquireSharedArena(%d): %v", i, err)
		}
		seenArenas[lease.Arena()] = struct{}{}
		payload := bytes.Repeat([]byte{byte(i + 1)}, 12*1024+13)
		if _, err := lease.Arena().File().WriteAt(payload, lease.Offset()); err != nil {
			lease.Release()
			t.Fatalf("WriteAt(%d): %v", i, err)
		}
		key := SegmentKey{AssetID: 900, MediaRevision: 1, ProfileHash: "cmaf-remux", Track: "video", Index: i}
		h, cached, err := lease.CommitAndOpen(ctx, key, int64(len(payload)), true)
		if err != nil || !cached {
			t.Fatalf("CommitAndOpen(%d): cached=%v err=%v", i, cached, err)
		}
		got, err := h.Bytes()
		if err != nil || !bytes.Equal(got, payload) {
			_ = h.Close()
			t.Fatalf("handle bytes(%d) mismatch: err=%v len=%d", i, err, len(got))
		}
		_ = h.Close()
	}
	if len(seenArenas) != 1 {
		t.Fatalf("expected 32 sequential remux segments to reuse 1 shared ArenaFile, got %d", len(seenArenas))
	}

	// Verify warm OpenSegment reads match exact bytes for every cached segment.
	for i := range 32 {
		key := SegmentKey{AssetID: 900, MediaRevision: 1, ProfileHash: "cmaf-remux", Track: "video", Index: i}
		h, err := OpenSegment(ctx, store, key)
		if err != nil {
			t.Fatalf("OpenSegment(%d): %v", i, err)
		}
		got, err := h.Bytes()
		_ = h.Close()
		want := bytes.Repeat([]byte{byte(i + 1)}, 12*1024+13)
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("cached segment %d mismatch: err=%v len=%d", i, err, len(got))
		}
	}

	// Concurrent writers + readers + evictions under -race.
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for j := range 20 {
				lease, err := AcquireSharedArena(store)
				if err != nil {
					t.Errorf("AcquireSharedArena: %v", err)
					return
				}
				if j%7 == 0 {
					// Simulate aborted/failed write path.
					lease.Release()
					continue
				}
				payload := bytes.Repeat([]byte{byte((worker*31 + j) & 0xFF)}, 8*1024+j)
				if _, err := lease.Arena().File().WriteAt(payload, lease.Offset()); err != nil {
					lease.Release()
					t.Errorf("WriteAt: %v", err)
					return
				}
				key := SegmentKey{AssetID: 901 + int64(worker), MediaRevision: 1, ProfileHash: "cmaf-remux", Track: "video", Index: j}
				h, _, err := lease.CommitAndOpen(ctx, key, int64(len(payload)), j%5 != 0)
				if err != nil {
					t.Errorf("CommitAndOpen: %v", err)
					return
				}
				got, err := h.Bytes()
				_ = h.Close()
				if err != nil || !bytes.Equal(got, payload) {
					t.Errorf("concurrent handle mismatch worker=%d j=%d err=%v", worker, j, err)
					return
				}
			}
		}(g)
	}
	wg.Wait()
}

func TestArenaFileDeferredPunchFlushesOnUnpinAndClearsOnClose(t *testing.T) {
	ctx := context.Background()
	arena, err := NewArenaFile()
	if err != nil {
		t.Fatalf("NewArenaFile: %v", err)
	}

	const sliceLen = 64 << 10
	seg0 := bytes.Repeat([]byte("A"), sliceLen)
	seg1 := bytes.Repeat([]byte("B"), sliceLen)
	if _, err := arena.File().Write(seg0); err != nil {
		t.Fatalf("write seg0: %v", err)
	}
	if _, err := arena.File().Write(seg1); err != nil {
		t.Fatalf("write seg1: %v", err)
	}

	var (
		punchMu sync.Mutex
		punched []arenaPunchRange
	)
	arena.punchFn = func(f *os.File, off, length int64) error {
		punchMu.Lock()
		punched = append(punched, arenaPunchRange{offset: off, length: length})
		punchMu.Unlock()
		return punchArenaHole(f, off, length)
	}

	// Evict seg0 while producer holds nested PinPunch pins.
	store, err := NewRingStore(sliceLen, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	defer store.Close()

	arena.PinPunch()
	arena.PinPunch()

	k0 := SegmentKey{AssetID: 44, MediaRevision: 1, ProfileHash: "p1", Track: "video", Index: 0}
	k1 := SegmentKey{AssetID: 44, MediaRevision: 1, ProfileHash: "p1", Track: "video", Index: 1}
	if err := store.PutArenaSegment(ctx, k0, arena, 0, sliceLen); err != nil {
		t.Fatalf("PutArenaSegment(k0): %v", err)
	}
	// Inserting k1 evicts k0 while punchPins == 2; k0's arenaSlice sets punched=true and queues the range.
	if err := store.PutArenaSegment(ctx, k1, arena, sliceLen, sliceLen); err != nil {
		t.Fatalf("PutArenaSegment(k1): %v", err)
	}

	punchMu.Lock()
	gotBeforeUnpin := len(punched)
	punchMu.Unlock()
	if gotBeforeUnpin != 0 {
		t.Fatalf("expected 0 punches while pinned, got %d", gotBeforeUnpin)
	}

	// First UnpinPunch leaves punchPins == 1 -> still deferred.
	arena.UnpinPunch()
	punchMu.Lock()
	gotAfterOne := len(punched)
	punchMu.Unlock()
	if gotAfterOne != 0 {
		t.Fatalf("expected 0 punches with 1 pin remaining, got %d", gotAfterOne)
	}

	// Final UnpinPunch drops punchPins == 0 while refs > 0 -> flushes queued k0 range!
	arena.UnpinPunch()
	punchMu.Lock()
	gotRanges := append([]arenaPunchRange(nil), punched...)
	punchMu.Unlock()
	if len(gotRanges) != 1 || gotRanges[0].offset != 0 || gotRanges[0].length != sliceLen {
		t.Fatalf("flushed punch ranges = %+v, want [{offset:0 length:%d}]", gotRanges, sliceLen)
	}

	// Adjacent k1 must remain intact.
	got1, err := store.Get(ctx, k1)
	if err != nil || !bytes.Equal(got1, seg1) {
		t.Fatalf("k1 after deferred k0 punch: err=%v len=%d", err, len(got1))
	}

	// Queue another punch while pinned, then drop all refs -> pendingPunches cleared on close without panic.
	arena.PinPunch()
	if err := store.DeletePrefix(ctx, 44, 1); err != nil {
		t.Fatalf("DeletePrefix: %v", err)
	}
	if err := arena.Release(); err != nil {
		t.Fatalf("final Release: %v", err)
	}
	arena.punchMu.Lock()
	remPending := len(arena.pendingPunches)
	arena.punchMu.Unlock()
	if remPending != 0 {
		t.Fatalf("pendingPunches not cleared on close: %d", remPending)
	}
}

func TestSharedArenaLeaseReleaseReclaimsPartialWrite(t *testing.T) {
	ctx := context.Background()
	store, err := NewRingStore(4<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	defer store.Close()

	// Commit segment 1 into the shared ArenaFile.
	lease1, err := AcquireSharedArena(store)
	if err != nil {
		t.Fatalf("AcquireSharedArena(1): %v", err)
	}
	arena := lease1.Arena()
	seg1 := bytes.Repeat([]byte("S1"), 32<<10) // 64 KiB
	if _, err := arena.File().WriteAt(seg1, lease1.Offset()); err != nil {
		lease1.Release()
		t.Fatalf("WriteAt(seg1): %v", err)
	}
	k1 := SegmentKey{AssetID: 950, MediaRevision: 1, ProfileHash: "cmaf-remux", Track: "video", Index: 0}
	h1, cached, err := lease1.CommitAndOpen(ctx, k1, int64(len(seg1)), true)
	if err != nil || !cached {
		t.Fatalf("CommitAndOpen(1): cached=%v err=%v", cached, err)
	}
	defer h1.Close()

	// Acquire lease 2 reusing the same shared ArenaFile, write 128 KiB partial data, then abort.
	lease2, err := AcquireSharedArena(store)
	if err != nil {
		t.Fatalf("AcquireSharedArena(2): %v", err)
	}
	if lease2.Arena() != arena {
		lease2.Release()
		t.Fatal("expected lease2 to reuse lease1's shared ArenaFile")
	}
	startOff := lease2.Offset()
	partial := bytes.Repeat([]byte("P"), 128<<10)
	if _, err := arena.File().WriteAt(partial, startOff); err != nil {
		lease2.Release()
		t.Fatalf("WriteAt(partial): %v", err)
	}
	fiBefore, err := arena.File().Stat()
	if err != nil || fiBefore.Size() != startOff+int64(len(partial)) {
		lease2.Release()
		t.Fatalf("size before abort = %d (err=%v), want %d", fiBefore.Size(), err, startOff+int64(len(partial)))
	}

	lease2.Release()

	fiAfter, err := arena.File().Stat()
	if err != nil {
		t.Fatalf("Stat after abort: %v", err)
	}
	if fiAfter.Size() != startOff {
		t.Fatalf("size after aborted lease.Release() = %d, want %d (partial write leaked)", fiAfter.Size(), startOff)
	}

	// Committed segment 1 must still read back byte-for-byte intact.
	got1, err := h1.Bytes()
	if err != nil || !bytes.Equal(got1, seg1) {
		t.Fatalf("seg1 corrupted after lease2 abort: err=%v len=%d", err, len(got1))
	}
}

func TestSharedArenaLeaseZeroByteCommitResetsSeekOffset(t *testing.T) {
	ctx := context.Background()
	store, err := NewRingStore(8<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	defer store.Close()

	lease1, err := AcquireSharedArena(store)
	if err != nil {
		t.Fatalf("AcquireSharedArena(1): %v", err)
	}
	arena := lease1.Arena()
	seg1 := bytes.Repeat([]byte("A"), 8<<10)
	if _, err := arena.File().Write(seg1); err != nil {
		lease1.Release()
		t.Fatalf("Write(seg1): %v", err)
	}
	k1 := SegmentKey{AssetID: 951, MediaRevision: 1, ProfileHash: "cmaf-remux", Track: "video", Index: 0}
	h1, cached, err := lease1.CommitAndOpen(ctx, k1, int64(len(seg1)), true)
	if err != nil || !cached {
		t.Fatalf("CommitAndOpen(1): cached=%v err=%v", cached, err)
	}
	defer h1.Close()

	// Lease 2 advances the OS seek offset via Write then aborts with 0 bytesWritten.
	lease2, err := AcquireSharedArena(store)
	if err != nil {
		t.Fatalf("AcquireSharedArena(2): %v", err)
	}
	if lease2.Arena() != arena {
		lease2.Release()
		t.Fatal("expected lease2 to reuse shared ArenaFile")
	}
	startOff := lease2.Offset()
	if _, err := arena.File().Seek(startOff, io.SeekStart); err != nil {
		lease2.Release()
		t.Fatalf("Seek(startOff): %v", err)
	}
	if _, err := arena.File().Write(bytes.Repeat([]byte("X"), 4096)); err != nil {
		lease2.Release()
		t.Fatalf("Write(partial): %v", err)
	}
	k2 := SegmentKey{AssetID: 951, MediaRevision: 1, ProfileHash: "cmaf-remux", Track: "video", Index: 1}
	if _, _, err := lease2.CommitAndOpen(ctx, k2, 0, true); err == nil {
		t.Fatal("expected error for 0-byte CommitAndOpen")
	}

	// Lease 3 reuses the writer; its OS seek offset MUST be rewound to startOff!
	lease3, err := AcquireSharedArena(store)
	if err != nil {
		t.Fatalf("AcquireSharedArena(3): %v", err)
	}
	defer lease3.Release()
	if lease3.Arena() != arena || lease3.Offset() != startOff {
		t.Fatalf("lease3 got arenaSame=%v off=%d, want true %d", lease3.Arena() == arena, lease3.Offset(), startOff)
	}
	curOff, err := arena.File().Seek(0, io.SeekCurrent)
	if err != nil {
		t.Fatalf("Seek(SeekCurrent): %v", err)
	}
	if curOff != startOff {
		t.Fatalf("OS file seek offset after 0-byte CommitAndOpen = %d, want %d", curOff, startOff)
	}
}

func TestPutArenaSegmentCompactReleasesTransientFDAndPreservesZeroCopy(t *testing.T) {
	ctx := context.Background()
	store, err := NewRingStore(8<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	defer store.Close()

	const count = 8
	payloads := make([][]byte, count)
	for i := range count {
		transient, err := NewArenaFile()
		if err != nil {
			t.Fatalf("NewArenaFile(%d): %v", i, err)
		}
		payload := bytes.Repeat([]byte{byte('A' + i)}, 40<<10) // 40 KiB
		payloads[i] = payload
		if _, err := transient.File().WriteAt(payload, 0); err != nil {
			_ = transient.Release()
			t.Fatalf("WriteAt(%d): %v", i, err)
		}
		key := SegmentKey{AssetID: 960, MediaRevision: 1, ProfileHash: "audio-aac-c2", Track: "audio-0", Index: i}
		if err := PutArenaSegmentCompact(ctx, store, key, transient, 0, int64(len(payload))); err != nil {
			_ = transient.Release()
			t.Fatalf("PutArenaSegmentCompact(%d): %v", i, err)
		}
		// RingStore must NOT pin the transient ArenaFile FD!
		if refs := transient.Refs(); refs != 1 {
			_ = transient.Release()
			t.Fatalf("transient(%d) Refs before caller Release = %d, want 1", i, refs)
		}
		if err := transient.Release(); err != nil {
			t.Fatalf("transient(%d) Release: %v", i, err)
		}
		if refs := transient.Refs(); refs != 0 {
			t.Fatalf("transient(%d) Refs after Release = %d, want 0", i, refs)
		}
	}

	// All compacted segments must remain cached, Arena-backed, and byte-exact.
	for i, want := range payloads {
		key := SegmentKey{AssetID: 960, MediaRevision: 1, ProfileHash: "audio-aac-c2", Track: "audio-0", Index: i}
		h, err := store.OpenSegment(ctx, key)
		if err != nil {
			t.Fatalf("OpenSegment(%d): %v", i, err)
		}
		if !h.IsArenaBacked() {
			_ = h.Close()
			t.Fatalf("compacted segment %d expected IsArenaBacked=true", i)
		}
		got, err := h.Bytes()
		_ = h.Close()
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("compacted segment %d mismatch: err=%v len=%d", i, err, len(got))
		}
	}
}

func TestPutArenaSegmentCompactStoresSmallSegmentsInlineAndCopyFileRangeAt(t *testing.T) {
	if managedArenaMaxRotate != 256<<20 {
		t.Fatalf("managedArenaMaxRotate = %d, want %d (256 MiB)", managedArenaMaxRotate, 256<<20)
	}
	ctx := context.Background()
	store, err := NewRingStore(8<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	defer store.Close()

	// Segment strictly below 32 KiB managedArenaThreshold must be stored inline
	// (not Arena-backed) and release the transient ArenaFile FD immediately.
	transient, err := NewArenaFile()
	if err != nil {
		t.Fatalf("NewArenaFile: %v", err)
	}
	smallPayload := make([]byte, 16<<10) // 16 KiB < 32 KiB
	if _, err := rand.Read(smallPayload); err != nil {
		_ = transient.Release()
		t.Fatalf("rand.Read: %v", err)
	}
	if _, err := transient.File().WriteAt(smallPayload, 4096); err != nil {
		_ = transient.Release()
		t.Fatalf("WriteAt: %v", err)
	}

	key := SegmentKey{AssetID: 961, MediaRevision: 1, ProfileHash: "audio-aac-c2", Track: "audio-0", Index: 0}
	if err := PutArenaSegmentCompact(ctx, store, key, transient, 4096, int64(len(smallPayload))); err != nil {
		_ = transient.Release()
		t.Fatalf("PutArenaSegmentCompact(small): %v", err)
	}
	if refs := transient.Refs(); refs != 1 {
		_ = transient.Release()
		t.Fatalf("transient Refs before caller Release = %d, want 1", refs)
	}
	if err := transient.Release(); err != nil {
		t.Fatalf("transient Release: %v", err)
	}
	if refs := transient.Refs(); refs != 0 {
		t.Fatalf("transient Refs after Release = %d, want 0", refs)
	}

	h, err := store.OpenSegment(ctx, key)
	if err != nil {
		t.Fatalf("OpenSegment(small): %v", err)
	}
	defer h.Close()
	if h.IsArenaBacked() {
		t.Fatal("expected < 32 KiB compacted segment to be stored inline (!IsArenaBacked)")
	}
	got, err := h.Bytes()
	if err != nil || !bytes.Equal(got, smallPayload) {
		t.Fatalf("small inline segment mismatch: err=%v len=%d", err, len(got))
	}

	// Verify copyFileRangeAt copies arbitrary offsets and multi-chunk ranges accurately.
	srcArena, err := NewArenaFile()
	if err != nil {
		t.Fatalf("NewArenaFile(src): %v", err)
	}
	defer srcArena.Release()
	dstArena, err := NewArenaFile()
	if err != nil {
		t.Fatalf("NewArenaFile(dst): %v", err)
	}
	defer dstArena.Release()

	srcData := make([]byte, (128<<10)+123)
	if _, err := rand.Read(srcData); err != nil {
		t.Fatalf("rand.Read(srcData): %v", err)
	}
	if _, err := srcArena.File().WriteAt(srcData, 0); err != nil {
		t.Fatalf("src WriteAt: %v", err)
	}
	const (
		srcOff  = 317
		dstOff  = 4096
		copyLen = (96 << 10) + 55
	)
	if err := copyFileRangeAt(dstArena.File(), dstOff, srcArena.File(), srcOff, copyLen); err != nil {
		t.Fatalf("copyFileRangeAt: %v", err)
	}
	copied, err := dstArena.ReadRange(dstOff, copyLen)
	if err != nil || !bytes.Equal(copied, srcData[srcOff:srcOff+copyLen]) {
		t.Fatalf("copyFileRangeAt payload mismatch: err=%v len=%d", err, len(copied))
	}
}

func BenchmarkRingStorePutAndOpenManagedArena_2MiB(b *testing.B) {
	ctx := context.Background()
	const segSize = 2 << 20
	payload := bytes.Repeat([]byte{0x5A}, segSize)
	store, err := NewRingStore(64<<20, "")
	if err != nil {
		b.Fatal(err)
	}
	defer store.Close()

	k := SegmentKey{AssetID: 7, MediaRevision: 1, ProfileHash: "cmaf-remux", Track: "video", Index: 0}
	if err := store.Put(ctx, k, payload); err != nil {
		b.Fatal(err)
	}
	b.SetBytes(segSize)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		h, err := store.OpenSegment(ctx, k)
		if err != nil {
			b.Fatal(err)
		}
		if _, err := h.WriteTo(io.Discard); err != nil {
			b.Fatal(err)
		}
		_ = h.Close()
	}
}

func BenchmarkRingStoreSendfileTCP_2MiB(b *testing.B) {
	ctx := context.Background()
	const segSize = 2 << 20
	payload := bytes.Repeat([]byte{0xA5}, segSize)
	store, err := NewRingStore(64<<20, "")
	if err != nil {
		b.Fatal(err)
	}
	defer store.Close()

	k := SegmentKey{AssetID: 8, MediaRevision: 1, ProfileHash: "cmaf-remux", Track: "video", Index: 0}
	if err := store.Put(ctx, k, payload); err != nil {
		b.Fatal(err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		b.Fatal(err)
	}
	defer ln.Close()

	cli, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		b.Fatal(err)
	}
	srv, err := ln.Accept()
	if err != nil {
		_ = cli.Close()
		b.Fatal(err)
	}
	defer srv.Close()

	drainDone := make(chan struct{})
	go func() {
		defer close(drainDone)
		_, _ = io.Copy(io.Discard, cli)
	}()

	b.SetBytes(segSize)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		h, err := store.OpenSegment(ctx, k)
		if err != nil {
			b.Fatal(err)
		}
		if _, err := h.WriteTo(srv); err != nil {
			b.Fatal(err)
		}
		_ = h.Close()
	}
	b.StopTimer()
	_ = srv.Close()
	<-drainDone
	_ = cli.Close()
}
