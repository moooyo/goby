//go:build e2e

package e2e_test

import (
	"bytes"
	"context"
	"image/jpeg"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/media"
	"github.com/moooyo/goby/internal/kernel/bif"
	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/kernel/helperwire"
	"github.com/moooyo/goby/internal/platform/storage"
)

// Run on the disposable media-plane fixture root with two independent CPU
// helper builds. Compare artifacts, not just job success or output counts.
func TestDerivedMediaHelperParity(t *testing.T) {
	dir, before, after := os.Getenv("GOBY_COST_FIXTURES"), os.Getenv("GOBY_COST_BASE_CPU_HELPER"), os.Getenv("GOBY_CPU_HELPER_BIN")
	if dir == "" || before == "" || after == "" {
		t.Skip("requires local fixture root and reference/candidate CPU helpers")
	}
	if before == after {
		t.Fatal("expected independent helper builds")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	backend, err := storage.NewPOSIXBackend(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer backend.Close()
	start := func(bin string) *gpupool.Pool {
		t.Helper()
		pool := gpupool.New(gpupool.Config{HelperBin: bin, Lane: helperwire.LaneBackground, PoolSize: 1})
		if err := pool.Start(ctx); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = pool.Close(context.Background()) })
		return pool
	}
	old, newPool := start(before), start(after)
	for _, tc := range []struct{ codec, ext string }{{"srt", "mkv"}, {"webvtt", "mkv"}, {"mov_text", "mp4"}} {
		t.Run(tc.codec, func(t *testing.T) {
			root := t.TempDir()
			name := "subtitle." + tc.ext
			cmd := exec.CommandContext(ctx, "ffmpeg", "-nostdin", "-loglevel", "error", "-xerror", "-i", filepath.Join(dir, "sample.mp4"), "-i", filepath.Join(dir, "demo.srt"), "-map", "0", "-map", "1", "-c", "copy", "-c:s", tc.codec, filepath.Join(root, name))
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("build %s: %v: %s", tc.codec, err, out)
			}
			local, err := storage.NewPOSIXBackend(root)
			if err != nil {
				t.Fatal(err)
			}
			defer local.Close()
			a, _, err := media.RunExtractSubtitles(ctx, old, nil, local, name, []int{2}, false)
			if err != nil {
				t.Fatal(err)
			}
			b, _, err := media.RunExtractSubtitles(ctx, newPool, nil, local, name, []int{2}, false)
			if err != nil {
				t.Fatal(err)
			}
			if len(a) != 1 || !bytes.Contains(a[0].Data, []byte("Synthetic captions")) || !reflect.DeepEqual(a, b) {
				t.Fatalf("%s extraction differed", tc.codec)
			}
		})
	}
	for _, name := range []string{"sample.mp4", "sample.mkv", "long.mp4", "sparse/High Offset (2025).mp4"} {
		t.Run(filepath.Base(name), func(t *testing.T) {
			if name == "sample.mkv" {
				for _, indices := range [][]int{{2}, {2, 2}, {2, 999}, nil} {
					a, f, err := media.RunExtractSubtitles(ctx, old, nil, backend, name, indices, true)
					if err != nil {
						t.Fatal(err)
					}
					b, g, err := media.RunExtractSubtitles(ctx, newPool, nil, backend, name, indices, true)
					if err != nil {
						t.Fatal(err)
					}
					if len(f) != 1 || (len(indices) > 0 && (len(a) != 1 || !bytes.Contains(a[0].Data, []byte("Synthetic captions")))) || !reflect.DeepEqual(a, b) || !reflect.DeepEqual(f, g) {
						t.Fatalf("subtitle or font mismatch for indices %v", indices)
					}
				}
			}
			for _, interval := range []int64{3000, 10000} {
				a, err := media.RunBuildBIF(ctx, old, nil, backend, name, interval, 320)
				if err != nil {
					t.Fatal(err)
				}
				b, err := media.RunBuildBIF(ctx, newPool, nil, backend, name, interval, 320)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(a, b) {
					t.Fatalf("BIF mismatch at %d ms: %d vs %d bytes", interval, len(a), len(b))
				}
				archive, err := bif.Decode(bytes.NewReader(b))
				if err != nil || len(archive.Frames) == 0 {
					t.Fatalf("invalid BIF: %v", err)
				}
				for _, frame := range archive.Frames {
					if _, err := jpeg.Decode(bytes.NewReader(frame.Data)); err != nil {
						t.Fatal(err)
					}
				}
				t.Logf("interval_ms=%d frames=%d bytes=%d", interval, len(archive.Frames), len(b))
			}
		})
	}
}
