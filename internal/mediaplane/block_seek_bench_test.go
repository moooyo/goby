package mediaplane

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/moooyo/goby/internal/platform/storage"
)

// syntheticLargeFileBackend serves a deterministic multi-GiB virtual file from
// a small non-power-of-two tile so uint32 offset truncation or cross-block
// assembly bugs fail byte verification immediately with < 3 MiB test memory.
type syntheticLargeFileBackend struct {
	tile      []byte
	size      int64
	openCalls atomic.Int64
	readBytes atomic.Int64
	chunkStep int // when > 0, each Read() returns at most chunkStep bytes
	onRead    func(ctx context.Context, offset int64, delivered int) error
}

func newSyntheticLargeFileBackend(size int64) *syntheticLargeFileBackend {
	tile := make([]byte, (2<<20)+13)
	for i := range tile {
		tile[i] = byte((i*29 + i/251) ^ (i >> 9))
	}
	return &syntheticLargeFileBackend{tile: tile, size: size}
}

func (b *syntheticLargeFileBackend) fillPattern(dst []byte, off int64) int {
	if off >= b.size || len(dst) == 0 {
		return 0
	}
	want := min(int64(len(dst)), b.size-off)
	var written int64
	tlen := int64(len(b.tile))
	for written < want {
		pos := (off + written) % tlen
		n := copy(dst[written:want], b.tile[pos:])
		written += int64(n)
	}
	return int(written)
}

func (b *syntheticLargeFileBackend) verify(t testing.TB, got []byte, off int64) {
	t.Helper()
	tlen := int64(len(b.tile))
	cur := off
	rem := got
	for len(rem) > 0 {
		pos := cur % tlen
		part := b.tile[pos:]
		n := min(len(part), len(rem))
		if !bytes.Equal(rem[:n], part[:n]) {
			t.Fatalf("byte mismatch at offset %d (got[0]=0x%02x want[0]=0x%02x)", cur, rem[0], part[0])
		}
		cur += int64(n)
		rem = rem[n:]
	}
}

func (b *syntheticLargeFileBackend) Walk(context.Context, string, string, int) (storage.WalkPage, error) {
	return storage.WalkPage{}, nil
}

func (b *syntheticLargeFileBackend) Stat(_ context.Context, relPath string) (storage.FileEntry, error) {
	return storage.FileEntry{RelPath: relPath, Size: b.size, MtimeNS: 1}, nil
}

func (b *syntheticLargeFileBackend) OpenRange(ctx context.Context, _ string, offset, length int64) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	b.openCalls.Add(1)
	if offset >= b.size {
		return io.NopCloser(bytes.NewReader(nil)), nil
	}
	rem := b.size - offset
	if length > 0 && length < rem {
		rem = length
	}
	return &syntheticRangeStream{
		ctx:     ctx,
		backend: b,
		off:     offset,
		rem:     rem,
		closed:  make(chan struct{}),
	}, nil
}

func (b *syntheticLargeFileBackend) OpenReaderAt(ctx context.Context, _ string) (storage.ReaderAtCloser, int64, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	b.openCalls.Add(1)
	return &syntheticLargeReaderAt{backend: b}, b.size, nil
}

func (b *syntheticLargeFileBackend) Close() error { return nil }

type syntheticLargeReaderAt struct {
	backend *syntheticLargeFileBackend
}

func (r *syntheticLargeReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if off >= r.backend.size {
		return 0, io.EOF
	}
	n := r.backend.fillPattern(p, off)
	r.backend.readBytes.Add(int64(n))
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (r *syntheticLargeReaderAt) Close() error { return nil }

type syntheticRangeStream struct {
	ctx       context.Context
	backend   *syntheticLargeFileBackend
	off       int64
	rem       int64
	delivered int
	closeOnce sync.Once
	closed    chan struct{}
}

func (s *syntheticRangeStream) Read(p []byte) (int, error) {
	select {
	case <-s.closed:
		return 0, errors.New("stream closed")
	default:
	}
	if s.rem <= 0 {
		return 0, io.EOF
	}
	if s.backend.onRead != nil {
		if err := s.backend.onRead(s.ctx, s.off, s.delivered); err != nil {
			return 0, err
		}
		select {
		case <-s.closed:
			return 0, errors.New("stream closed")
		default:
		}
	}
	limit := min(int64(len(p)), s.rem)
	if s.backend.chunkStep > 0 && limit > int64(s.backend.chunkStep) {
		limit = int64(s.backend.chunkStep)
	}
	n := s.backend.fillPattern(p[:limit], s.off)
	s.off += int64(n)
	s.rem -= int64(n)
	s.delivered += n
	s.backend.readBytes.Add(int64(n))
	if s.rem == 0 {
		return n, io.EOF
	}
	return n, nil
}

func (s *syntheticRangeStream) Close() error {
	s.closeOnce.Do(func() { close(s.closed) })
	return nil
}

// BenchmarkBlockCacheLargeOffsetContinuousSeek measures reproducible large-offset
// (64 GiB) continuous seek throughput, allocations, and origin I/O under warm
// per-reader locality, cold multi-block parallel seeks, and mid-read cancellations.
func BenchmarkBlockCacheLargeOffsetContinuousSeek(b *testing.B) {
	const (
		fileSize  = int64(64 << 30)
		blockSize = int64(2 << 20)
		maxBytes  = 16 << 20
	)

	b.Run("WarmSameBlockRepeatedReads", func(b *testing.B) {
		backend := newSyntheticLargeFileBackend(fileSize)
		cache := NewBlockReadAheadCache(blockSize, maxBytes)
		defer func() { _ = cache.Close() }()

		const off = int64(40<<30) + 16384
		warmRA := cache.WrapReaderAt(context.Background(), 1, 1, fileSize, backend, "64g.mkv")
		// Warm the entire measured span, independent of the origin page size.
		if _, err := warmRA.ReadSpan(off, 256*4096); err != nil {
			b.Fatal(err)
		}
		_ = warmRA.Close()

		b.SetBytes(4096)
		b.ReportAllocs()
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			ra := cache.WrapReaderAt(context.Background(), 1, 1, fileSize, backend, "64g.mkv")
			defer func() { _ = ra.Close() }()
			buf := make([]byte, 4096)
			for i := 0; pb.Next(); i++ {
				cur := off + int64((i%256)*4096)
				if _, err := ra.ReadAt(buf, cur); err != nil {
					b.Error(err)
					return
				}
			}
		})
	})

	b.Run("ParallelLargeOffsetColdSeek64GiB", func(b *testing.B) {
		backend := newSyntheticLargeFileBackend(fileSize)
		cache := NewBlockReadAheadCache(256<<10, 4<<20)
		defer func() { _ = cache.Close() }()

		var seq atomic.Int64
		const readLen = 32 << 10
		b.SetBytes(readLen)
		b.ReportAllocs()
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			ra := cache.WrapReaderAt(context.Background(), 2, 1, fileSize, backend, "64g.mkv")
			defer func() { _ = ra.Close() }()
			buf := make([]byte, readLen)
			for pb.Next() {
				step := seq.Add(1)
				blk := (step * 997) % 65536
				off := int64(32<<30) + blk*(256<<10) + 4096
				if _, err := ra.ReadAt(buf, off); err != nil {
					b.Error(err)
					return
				}
			}
		})
		b.StopTimer()
		st := cache.Stats()
		b.ReportMetric(float64(backend.readBytes.Load())/float64(max(1, b.N)), "origin-B/op")
		b.ReportMetric(float64(st.Evictions)/float64(max(1, b.N)), "evict/op")
	})

	b.Run("AbortedMidBlockSeeks", func(b *testing.B) {
		const chunkStep = 16 << 10
		base := newSyntheticLargeFileBackend(fileSize)
		cache := NewBlockReadAheadCache(blockSize, maxBytes)
		defer func() { _ = cache.Close() }()

		b.ReportAllocs()
		b.ResetTimer()
		for i := range b.N {
			ctx, cancel := context.WithCancel(context.Background())
			iterBackend := &syntheticLargeFileBackend{
				tile:      base.tile,
				size:      fileSize,
				chunkStep: chunkStep,
				onRead: func(_ context.Context, _ int64, delivered int) error {
					if delivered >= chunkStep {
						cancel()
						return context.Canceled
					}
					return nil
				},
			}
			ra := cache.WrapReaderAt(ctx, 3, 1, fileSize, iterBackend, "64g.mkv")
			off := int64(40<<30) + int64(i%4096)*blockSize
			var buf [4096]byte
			_, err := ra.ReadAt(buf[:], off)
			cancel()
			_ = ra.Close()
			base.readBytes.Add(iterBackend.readBytes.Load())
			if !errors.Is(err, context.Canceled) {
				b.Fatalf("expected context.Canceled, got %v", err)
			}
		}
		b.StopTimer()
		b.ReportMetric(float64(base.readBytes.Load())/float64(max(1, b.N)), "origin-B/op")
		b.ReportMetric(float64(cache.Stats().Entries), "lru-entries")
	})
}
