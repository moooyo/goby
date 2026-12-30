package ingest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/platform/storage"
)

type fpCountingReaderAt struct {
	inner *bytes.Reader
	reads atomic.Int64
}

func (c *fpCountingReaderAt) ReadAt(p []byte, off int64) (int, error) {
	c.reads.Add(1)
	return c.inner.ReadAt(p, off)
}

func (c *fpCountingReaderAt) Close() error { return nil }

// referenceComputeFingerprint implements the original 3-window ReaderAt algorithm
// so tests can verify byte-for-byte SHA-256 parity across all boundary sizes.
func referenceComputeFingerprint(data []byte) string {
	size := int64(len(data))
	h := sha256.New()
	var sizeBuf [8]byte
	binary.BigEndian.PutUint64(sizeBuf[:], uint64(size))
	_, _ = h.Write(sizeBuf[:])

	if size > 0 {
		winSize := min(size, int64(FingerprintWindowBytes))
		_, _ = h.Write(data[:winSize])
		if size > 2*FingerprintWindowBytes {
			midOff := size/2 - FingerprintWindowBytes/2
			_, _ = h.Write(data[midOff : midOff+FingerprintWindowBytes])
		}
		if size > FingerprintWindowBytes {
			tailOff := size - FingerprintWindowBytes
			_, _ = h.Write(data[tailOff : tailOff+FingerprintWindowBytes])
		}
	}

	var sum [sha256.Size]byte
	h.Sum(sum[:0])
	return fingerprintPrefix + hex.EncodeToString(sum[:16])
}

func deterministicPayload(n int) []byte {
	buf := make([]byte, n)
	var x uint64 = 0x9e3779b97f4a7c15
	for i := range buf {
		x ^= x << 13
		x ^= x >> 7
		x ^= x << 17
		buf[i] = byte(x)
	}
	return buf
}

func TestComputeFingerprintSingleReadParityAndReadCounts(t *testing.T) {
	const win = FingerprintWindowBytes
	cases := []struct {
		name      string
		size      int
		wantReads int64
	}{
		{"zero", 0, 0},
		{"small_100B", 100, 1},
		{"exact_64KiB", win, 1},
		{"just_over_64KiB", win + 1, 1},
		{"exact_128KiB", 2 * win, 1},
		{"exact_192KiB", 3 * win, 1},
		{"just_over_192KiB", 3*win + 1, 3},
		{"large_512KiB", 512 << 10, 3},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			data := deterministicPayload(tc.size)
			want := referenceComputeFingerprint(data)

			cra := &fpCountingReaderAt{inner: bytes.NewReader(data)}
			var ra io.ReaderAt = cra
			if tc.size == 0 {
				// Zero-byte files must succeed even with a nil ReaderAt and 0 ReadAt calls.
				fpNil, err := ComputeFingerprint(nil, 0)
				if err != nil {
					t.Fatalf("ComputeFingerprint(nil, 0): %v", err)
				}
				if fpNil != want {
					t.Fatalf("ComputeFingerprint(nil, 0) = %q, want %q", fpNil, want)
				}
			}

			got, err := ComputeFingerprint(ra, int64(tc.size))
			if err != nil {
				t.Fatalf("ComputeFingerprint(size=%d): %v", tc.size, err)
			}
			if got != want {
				t.Fatalf("ComputeFingerprint(size=%d) = %q, want %q", tc.size, got, want)
			}
			if reads := cra.reads.Load(); reads != tc.wantReads {
				t.Fatalf("ReadAt calls for size=%d: got %d, want %d", tc.size, reads, tc.wantReads)
			}
		})
	}
}

type sizedOpenCountingBackend struct {
	storage.Backend
	openCalls      atomic.Int64
	sizedOpenCalls atomic.Int64
}

func (b *sizedOpenCountingBackend) OpenReaderAt(ctx context.Context, relPath string) (storage.ReaderAtCloser, int64, error) {
	b.openCalls.Add(1)
	return b.Backend.OpenReaderAt(ctx, relPath)
}

func (b *sizedOpenCountingBackend) OpenReaderAtWithSize(ctx context.Context, relPath string, size int64) (storage.ReaderAtCloser, error) {
	b.sizedOpenCalls.Add(1)
	ra, _, err := b.Backend.OpenReaderAt(ctx, relPath)
	return ra, err
}

func TestScannerFingerprintUsesKnownSizeAndSkipsEmptyOpen(t *testing.T) {
	ctx := context.Background()
	mem := storage.NewMemoryBackend()
	t0 := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC).UnixNano()

	_ = mem.Put("Movies/Empty (2024).mkv", nil, t0, "")
	_ = mem.Put("Movies/Normal (2024).mkv", deterministicPayload(96<<10), t0, "")

	cb := &sizedOpenCountingBackend{Backend: mem}
	repo := newMemoryRepo()
	scanner := NewScanner(repo, nil, nil, ScannerConfig{Workers: 2, BatchSize: 8})

	stats, err := scanner.ScanLibrary(ctx, LibraryTarget{
		LibraryID: 1,
		Kind:      LibraryKindMovie,
		Backend:   cb,
	})
	if err != nil {
		t.Fatalf("ScanLibrary: %v", err)
	}
	if stats.Upserted != 2 {
		t.Fatalf("Upserted = %d, want 2", stats.Upserted)
	}
	if cb.openCalls.Load() != 0 {
		t.Fatalf("expected 0 unsized OpenReaderAt calls, got %d", cb.openCalls.Load())
	}
	if cb.sizedOpenCalls.Load() != 1 {
		t.Fatalf("expected exactly 1 OpenReaderAtWithSize call (non-empty file only), got %d", cb.sizedOpenCalls.Load())
	}
	emptyAsset := repo.assetsByLibPath["1:Movies/Empty (2024).mkv"]
	wantEmptyFP := referenceComputeFingerprint(nil)
	if emptyAsset == nil || emptyAsset.Fingerprint != wantEmptyFP {
		t.Fatalf("empty asset fingerprint = %+v, want %q", emptyAsset, wantEmptyFP)
	}
}
