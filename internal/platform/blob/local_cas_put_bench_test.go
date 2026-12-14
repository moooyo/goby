package blob_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"testing"

	"github.com/moooyo/goby/internal/platform/blob"
)

func deterministicPayload(size int, seed uint64) []byte {
	buf := make([]byte, size)
	x := seed + 0x9e3779b97f4a7c15
	for i := 0; i < len(buf); i += 8 {
		// SplitMix64 step for deterministic non-trivial content.
		x += 0x9e3779b97f4a7c15
		z := x
		z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9
		z = (z ^ (z >> 27)) * 0x94d049bb133111eb
		z ^= z >> 31
		var tmp [8]byte
		binary.LittleEndian.PutUint64(tmp[:], z)
		copy(buf[i:], tmp[:])
	}
	return buf
}

func BenchmarkLocalCASPutDuplicateBytesReader(b *testing.B) {
	sizes := []struct {
		name string
		size int
	}{
		{name: "subtitle_64KiB", size: 64 << 10},
		{name: "font_512KiB", size: 512 << 10},
		{name: "bif_2MiB", size: 2 << 20},
	}

	ctx := context.Background()
	for _, tc := range sizes {
		b.Run(tc.name, func(b *testing.B) {
			cas, err := blob.NewLocalCAS(b.TempDir())
			if err != nil {
				b.Fatalf("NewLocalCAS: %v", err)
			}
			payload := deterministicPayload(tc.size, uint64(tc.size))
			wantKey, wantSize, err := cas.Put(ctx, bytes.NewReader(payload))
			if err != nil {
				b.Fatalf("seed Put: %v", err)
			}

			b.ReportAllocs()
			b.SetBytes(int64(tc.size))
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				key, size, err := cas.Put(ctx, bytes.NewReader(payload))
				if err != nil {
					b.Fatalf("Put: %v", err)
				}
				if key != wantKey || size != wantSize {
					b.Fatalf("Put = (%q, %d), want (%q, %d)", key, size, wantKey, wantSize)
				}
			}
		})
	}
}

func BenchmarkLocalCASPutNewBytesReader(b *testing.B) {
	sizes := []struct {
		name string
		size int
	}{
		{name: "subtitle_64KiB", size: 64 << 10},
		{name: "font_512KiB", size: 512 << 10},
	}

	ctx := context.Background()
	for _, tc := range sizes {
		b.Run(tc.name, func(b *testing.B) {
			cas, err := blob.NewLocalCAS(b.TempDir())
			if err != nil {
				b.Fatalf("NewLocalCAS: %v", err)
			}
			payload := deterministicPayload(tc.size, uint64(tc.size)+505)

			b.ReportAllocs()
			b.SetBytes(int64(tc.size))
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				binary.LittleEndian.PutUint64(payload[:8], uint64(i+1))
				_, size, err := cas.Put(ctx, bytes.NewReader(payload))
				if err != nil {
					b.Fatalf("Put: %v", err)
				}
				if size != int64(tc.size) {
					b.Fatalf("Put size = %d, want %d", size, tc.size)
				}
			}
		})
	}
}

func BenchmarkLocalCASPutDuplicateStream(b *testing.B) {
	const size = 64 << 10
	ctx := context.Background()

	cas, err := blob.NewLocalCAS(b.TempDir())
	if err != nil {
		b.Fatalf("NewLocalCAS: %v", err)
	}
	payload := deterministicPayload(size, 707)
	wantKey, wantSize, err := cas.Put(ctx, bytes.NewReader(payload))
	if err != nil {
		b.Fatalf("seed Put: %v", err)
	}

	b.ReportAllocs()
	b.SetBytes(int64(size))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		key, size, err := cas.Put(ctx, struct{ io.Reader }{bytes.NewReader(payload)})
		if err != nil {
			b.Fatalf("Put: %v", err)
		}
		if key != wantKey || size != wantSize {
			b.Fatalf("Put = (%q, %d), want (%q, %d)", key, size, wantKey, wantSize)
		}
	}
}

// BenchmarkLocalCASPutSeasonEpisodeWorkload models ingesting one episode in a
// multi-episode series: 1 unique 64 KiB subtitle + 6 shared 256 KiB embedded
// fonts + 1 shared 512 KiB BIF/attachment, all submitted via bytes.NewReader.
func BenchmarkLocalCASPutSeasonEpisodeWorkload(b *testing.B) {
	ctx := context.Background()
	cas, err := blob.NewLocalCAS(b.TempDir())
	if err != nil {
		b.Fatalf("NewLocalCAS: %v", err)
	}

	const (
		subSize   = 64 << 10
		fontSize  = 256 << 10
		fontCount = 6
		bifSize   = 512 << 10
	)
	subPayload := deterministicPayload(subSize, 1001)
	fonts := make([][]byte, fontCount)
	for i := range fonts {
		fonts[i] = deterministicPayload(fontSize, uint64(2000+i))
		if _, _, err := cas.Put(ctx, bytes.NewReader(fonts[i])); err != nil {
			b.Fatalf("seed font %d: %v", i, err)
		}
	}
	bifPayload := deterministicPayload(bifSize, 3001)
	if _, _, err := cas.Put(ctx, bytes.NewReader(bifPayload)); err != nil {
		b.Fatalf("seed bif: %v", err)
	}

	totalBytes := int64(subSize + fontCount*fontSize + bifSize)
	b.ReportAllocs()
	b.SetBytes(totalBytes)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		binary.LittleEndian.PutUint64(subPayload[:8], uint64(i+1))
		if _, _, err := cas.Put(ctx, bytes.NewReader(subPayload)); err != nil {
			b.Fatalf("Put unique subtitle: %v", err)
		}
		for _, font := range fonts {
			if _, _, err := cas.Put(ctx, bytes.NewReader(font)); err != nil {
				b.Fatalf("Put shared font: %v", err)
			}
		}
		if _, _, err := cas.Put(ctx, bytes.NewReader(bifPayload)); err != nil {
			b.Fatalf("Put shared bif: %v", err)
		}
	}
}
