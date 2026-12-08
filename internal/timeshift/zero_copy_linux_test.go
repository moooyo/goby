package timeshift

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func zeroCopyPattern(size int) []byte {
	data := make([]byte, size)
	for i := range data {
		data[i] = byte((i*31 + 17) & 0xff)
	}
	return data
}

func zeroCopyTempFile(t *testing.T, dir, pattern string, content []byte) *os.File {
	t.Helper()
	file, err := os.CreateTemp(dir, pattern)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = file.Close() })
	if len(content) > 0 {
		if _, err := file.Write(content); err != nil {
			t.Fatal(err)
		}
	}
	return file
}

func TestCopyFileZeroCopyParityAndInodeIndependence(t *testing.T) {
	sizes := []struct {
		name      string
		size      int
		srcOffset int64
	}{
		{name: "empty", size: 0, srcOffset: 0},
		{name: "small", size: 137, srcOffset: 17},
		{name: "multi_chunk", size: int(zeroCopyChunkBytes) + 65537, srcOffset: 4099},
	}

	for _, tc := range sizes {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			payload := zeroCopyPattern(tc.size)
			src := zeroCopyTempFile(t, dir, "src-", payload)
			dst := zeroCopyTempFile(t, dir, "dst-", nil)

			if _, err := src.Seek(tc.srcOffset, io.SeekStart); err != nil {
				t.Fatal(err)
			}

			copied, err := copyFileZeroCopy(dst, src, int64(len(payload)))
			if err != nil {
				t.Fatalf("copyFileZeroCopy failed: %v", err)
			}
			if copied != int64(len(payload)) {
				t.Fatalf("copied %d bytes, want %d", copied, len(payload))
			}

			afterOffset, err := src.Seek(0, io.SeekCurrent)
			if err != nil || afterOffset != tc.srcOffset {
				t.Fatalf("src offset changed to %d (err=%v), want %d", afterOffset, err, tc.srcOffset)
			}

			srcInfo, err := src.Stat()
			if err != nil {
				t.Fatal(err)
			}
			dstInfo, err := dst.Stat()
			if err != nil {
				t.Fatal(err)
			}
			srcStat, srcOK := srcInfo.Sys().(*syscall.Stat_t)
			dstStat, dstOK := dstInfo.Sys().(*syscall.Stat_t)
			if !srcOK || !dstOK {
				t.Fatal("failed to read syscall.Stat_t")
			}
			if dstStat.Nlink != 1 {
				t.Fatalf("dst nlink = %d, want 1", dstStat.Nlink)
			}
			if srcStat.Ino == dstStat.Ino {
				t.Fatalf("dst reused src inode %d", dstStat.Ino)
			}

			// Mutate src after copy to prove independent storage (including CoW reflink).
			if len(payload) > 0 {
				overwrite := bytes.Repeat([]byte{0xff}, min(4096, len(payload)))
				if _, err := src.WriteAt(overwrite, 0); err != nil {
					t.Fatal(err)
				}
			}

			got, err := os.ReadFile(dst.Name())
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, payload) {
				t.Fatalf("dst content mismatch after src mutation (got %d bytes, want %d)", len(got), len(payload))
			}
		})
	}
}

func TestStorePublishZeroCopyPreservesIsolationAndMode(t *testing.T) {
	store, _ := testStore(t, nil)
	scope := testScope()
	windowID := testWindow(t, store, scope, time.Minute, Variant{ID: "video", Kind: "video", Format: "ts"})

	payload := zeroCopyPattern(256 * 1024)
	src := zeroCopyTempFile(t, t.TempDir(), "segment-", payload)
	if _, err := src.Seek(123, io.SeekStart); err != nil {
		t.Fatal(err)
	}

	snap := testPublish(t, store, scope, windowID, 1, 2, nil, ArtifactInput{VariantID: "video", File: src})
	if offset, err := src.Seek(0, io.SeekCurrent); err != nil || offset != 123 {
		t.Fatalf("Publish modified borrowed src offset: got %d, err=%v", offset, err)
	}

	artifactID := snap.Segments[0].Artifacts[0].ID
	mediaPath := filepath.Join(store.options.Root, windowID, artifactID+".media")

	srcInfo, err := src.Stat()
	if err != nil {
		t.Fatal(err)
	}
	mediaInfo, err := os.Lstat(mediaPath)
	if err != nil {
		t.Fatal(err)
	}
	if mediaInfo.Mode().Perm() != 0600 {
		t.Fatalf("published artifact mode = %o, want 0600", mediaInfo.Mode().Perm())
	}
	srcStat := srcInfo.Sys().(*syscall.Stat_t)
	mediaStat := mediaInfo.Sys().(*syscall.Stat_t)
	if mediaStat.Nlink != 1 {
		t.Fatalf("published artifact nlink = %d, want 1", mediaStat.Nlink)
	}
	if mediaStat.Ino == srcStat.Ino {
		t.Fatalf("published artifact shared inode %d with source", mediaStat.Ino)
	}

	// Mutating source after Publish must never alter the retained timeshift segment.
	if _, err := src.WriteAt(bytes.Repeat([]byte{0xaa}, 4096), 0); err != nil {
		t.Fatal(err)
	}

	handle, err := store.OpenArtifact(context.Background(), scope, windowID, artifactID)
	if err != nil {
		t.Fatal(err)
	}
	defer handle.Close()
	got, err := io.ReadAll(handle)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("published artifact altered or corrupted (got %d bytes, want %d)", len(got), len(payload))
	}
}

func TestCopyFileZeroCopyMaxBytesOverflowRejection(t *testing.T) {
	t.Run("upfront_over_limit", func(t *testing.T) {
		dir := t.TempDir()
		src := zeroCopyTempFile(t, dir, "src-", zeroCopyPattern(1024))
		dst := zeroCopyTempFile(t, dir, "dst-", nil)

		if _, err := copyFileZeroCopy(dst, src, 1023); !errors.Is(err, ErrInvalid) {
			t.Fatalf("got err=%v, want ErrInvalid", err)
		}
		info, err := dst.Stat()
		if err != nil {
			t.Fatal(err)
		}
		if info.Size() != 0 {
			t.Fatalf("upfront rejection wrote %d bytes to dst", info.Size())
		}
	})

	t.Run("ficlone_growth_rejected", func(t *testing.T) {
		dir := t.TempDir()
		src := zeroCopyTempFile(t, dir, "src-", zeroCopyPattern(64))
		dst := zeroCopyTempFile(t, dir, "dst-", nil)

		ops := zeroCopyOps{
			ioctlFileClone: func(destFD, _ int) error {
				_, err := unix.Write(destFD, zeroCopyPattern(65))
				return err
			},
		}
		if _, err := copyFileZeroCopyWithOps(context.Background(), dst, src, 64, ops); !errors.Is(err, ErrInvalid) {
			t.Fatalf("got err=%v, want ErrInvalid", err)
		}
	})

	t.Run("copy_file_range_growth_rejected", func(t *testing.T) {
		dir := t.TempDir()
		src := zeroCopyTempFile(t, dir, "src-", zeroCopyPattern(64))
		dst := zeroCopyTempFile(t, dir, "dst-", nil)

		ops := zeroCopyOps{
			ioctlFileClone: func(_, _ int) error {
				// Grow source after upfront stat, then force fallback to CopyFileRange.
				if _, err := src.WriteAt(zeroCopyPattern(32), 64); err != nil {
					t.Errorf("grow src: %v", err)
				}
				return unix.EOPNOTSUPP
			},
			copyFileRange: unix.CopyFileRange,
		}
		copied, err := copyFileZeroCopyWithOps(context.Background(), dst, src, 64, ops)
		if !errors.Is(err, ErrInvalid) {
			t.Fatalf("got err=%v, want ErrInvalid", err)
		}
		if copied > 65 {
			t.Fatalf("copy_file_range copied %d bytes past bounded ceiling 65", copied)
		}
	})

	t.Run("fallback_copy_n_growth_rejected", func(t *testing.T) {
		dir := t.TempDir()
		src := zeroCopyTempFile(t, dir, "src-", zeroCopyPattern(64))
		dst := zeroCopyTempFile(t, dir, "dst-", nil)

		ops := zeroCopyOps{
			ioctlFileClone: func(_, _ int) error { return unix.EOPNOTSUPP },
			copyFileRange: func(_ int, _ *int64, _ int, _ *int64, _ int, _ int) (int, error) {
				if _, err := src.WriteAt(zeroCopyPattern(32), 64); err != nil {
					t.Errorf("grow src: %v", err)
				}
				return 0, unix.EXDEV
			},
		}
		copied, err := copyFileZeroCopyWithOps(context.Background(), dst, src, 64, ops)
		if !errors.Is(err, ErrInvalid) {
			t.Fatalf("got err=%v, want ErrInvalid", err)
		}
		if copied > 65 {
			t.Fatalf("io.CopyN fallback copied %d bytes past bounded ceiling 65", copied)
		}
	})

	t.Run("negative_max_bytes", func(t *testing.T) {
		dir := t.TempDir()
		src := zeroCopyTempFile(t, dir, "src-", zeroCopyPattern(16))
		dst := zeroCopyTempFile(t, dir, "dst-", nil)
		if _, err := copyFileZeroCopy(dst, src, -1); !errors.Is(err, ErrInvalid) {
			t.Fatalf("got err=%v, want ErrInvalid", err)
		}
	})
}

func TestCopyFileZeroCopyFallbackPaths(t *testing.T) {
	payload := zeroCopyPattern(8192 + 53)

	t.Run("ficlone_errors_fall_back_to_copy_file_range", func(t *testing.T) {
		for _, cloneErr := range []error{unix.EOPNOTSUPP, unix.EXDEV, unix.EINVAL, unix.ENOSYS, unix.ENOTTY} {
			dir := t.TempDir()
			src := zeroCopyTempFile(t, dir, "src-", payload)
			dst := zeroCopyTempFile(t, dir, "dst-", nil)
			if _, err := src.Seek(29, io.SeekStart); err != nil {
				t.Fatal(err)
			}

			cfrCalls := 0
			ops := zeroCopyOps{
				ioctlFileClone: func(_, _ int) error { return cloneErr },
				copyFileRange: func(rfd int, roff *int64, wfd int, woff *int64, length int, flags int) (int, error) {
					cfrCalls++
					return unix.CopyFileRange(rfd, roff, wfd, woff, length, flags)
				},
			}
			copied, err := copyFileZeroCopyWithOps(context.Background(), dst, src, int64(len(payload)), ops)
			if err != nil || copied != int64(len(payload)) || cfrCalls == 0 {
				t.Fatalf("cloneErr=%v: copied=%d err=%v cfrCalls=%d", cloneErr, copied, err, cfrCalls)
			}
			if off, err := src.Seek(0, io.SeekCurrent); err != nil || off != 29 {
				t.Fatalf("cloneErr=%v: src offset=%d err=%v, want 29", cloneErr, off, err)
			}
			got, err := os.ReadFile(dst.Name())
			if err != nil || !bytes.Equal(got, payload) {
				t.Fatalf("cloneErr=%v: dst parity mismatch (err=%v)", cloneErr, err)
			}
		}
	})

	t.Run("copy_file_range_errors_fall_back_to_io_copy_n", func(t *testing.T) {
		for _, cfrErr := range []error{unix.ENOSYS, unix.EXDEV, unix.EINVAL, unix.EOPNOTSUPP} {
			dir := t.TempDir()
			src := zeroCopyTempFile(t, dir, "src-", payload)
			dst := zeroCopyTempFile(t, dir, "dst-", nil)
			if _, err := src.Seek(41, io.SeekStart); err != nil {
				t.Fatal(err)
			}

			ops := zeroCopyOps{
				ioctlFileClone: func(_, _ int) error { return unix.EOPNOTSUPP },
				copyFileRange:  func(_ int, _ *int64, _ int, _ *int64, _ int, _ int) (int, error) { return 0, cfrErr },
			}
			copied, err := copyFileZeroCopyWithOps(context.Background(), dst, src, int64(len(payload)), ops)
			if err != nil || copied != int64(len(payload)) {
				t.Fatalf("cfrErr=%v: copied=%d err=%v", cfrErr, copied, err)
			}
			if off, err := src.Seek(0, io.SeekCurrent); err != nil || off != 41 {
				t.Fatalf("cfrErr=%v: src offset=%d err=%v, want 41", cfrErr, off, err)
			}
			got, err := os.ReadFile(dst.Name())
			if err != nil || !bytes.Equal(got, payload) {
				t.Fatalf("cfrErr=%v: dst parity mismatch (err=%v)", cfrErr, err)
			}
		}
	})

	t.Run("partial_copy_file_range_resumes_via_io_copy_n", func(t *testing.T) {
		dir := t.TempDir()
		src := zeroCopyTempFile(t, dir, "src-", payload)
		dst := zeroCopyTempFile(t, dir, "dst-", nil)
		if _, err := src.Seek(7, io.SeekStart); err != nil {
			t.Fatal(err)
		}

		calls := 0
		ops := zeroCopyOps{
			ioctlFileClone: func(_, _ int) error { return unix.EOPNOTSUPP },
			copyFileRange: func(rfd int, roff *int64, wfd int, woff *int64, _ int, flags int) (int, error) {
				calls++
				if calls == 1 {
					return unix.CopyFileRange(rfd, roff, wfd, woff, 128, flags)
				}
				return 0, unix.EXDEV
			},
		}
		copied, err := copyFileZeroCopyWithOps(context.Background(), dst, src, int64(len(payload)), ops)
		if err != nil || copied != int64(len(payload)) {
			t.Fatalf("partial fallback failed: copied=%d err=%v", copied, err)
		}
		if off, err := src.Seek(0, io.SeekCurrent); err != nil || off != 7 {
			t.Fatalf("src offset=%d err=%v, want 7", off, err)
		}
		got, err := os.ReadFile(dst.Name())
		if err != nil || !bytes.Equal(got, payload) {
			t.Fatalf("dst parity mismatch after partial fallback (err=%v)", err)
		}
	})

	t.Run("zero_return_copy_file_range_falls_back_to_io_copy_n", func(t *testing.T) {
		dir := t.TempDir()
		src := zeroCopyTempFile(t, dir, "src-", payload)
		dst := zeroCopyTempFile(t, dir, "dst-", nil)

		ops := zeroCopyOps{
			ioctlFileClone: func(_, _ int) error { return unix.EOPNOTSUPP },
			copyFileRange:  func(_ int, _ *int64, _ int, _ *int64, _ int, _ int) (int, error) { return 0, nil },
		}
		copied, err := copyFileZeroCopyWithOps(context.Background(), dst, src, int64(len(payload)), ops)
		if err != nil || copied != int64(len(payload)) {
			t.Fatalf("zero-return fallback failed: copied=%d err=%v", copied, err)
		}
		got, err := os.ReadFile(dst.Name())
		if err != nil || !bytes.Equal(got, payload) {
			t.Fatalf("dst parity mismatch after zero-return fallback (err=%v)", err)
		}
	})

	t.Run("non_fallback_error_propagates", func(t *testing.T) {
		dir := t.TempDir()
		src := zeroCopyTempFile(t, dir, "src-", payload)
		dst := zeroCopyTempFile(t, dir, "dst-", nil)

		cfrCalled := false
		ops := zeroCopyOps{
			ioctlFileClone: func(_, _ int) error { return unix.EIO },
			copyFileRange: func(_ int, _ *int64, _ int, _ *int64, _ int, _ int) (int, error) {
				cfrCalled = true
				return 0, nil
			},
		}
		if _, err := copyFileZeroCopyWithOps(context.Background(), dst, src, int64(len(payload)), ops); !errors.Is(err, unix.EIO) || cfrCalled {
			t.Fatalf("expected direct EIO without fallback, got err=%v cfrCalled=%t", err, cfrCalled)
		}
	})

	t.Run("canceled_context_aborts", func(t *testing.T) {
		dir := t.TempDir()
		src := zeroCopyTempFile(t, dir, "src-", payload)
		dst := zeroCopyTempFile(t, dir, "dst-", nil)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := copyFileZeroCopyContext(ctx, dst, src, int64(len(payload))); !errors.Is(err, context.Canceled) {
			t.Fatalf("got err=%v, want context.Canceled", err)
		}
	})
}

func TestCopyFileZeroCopySkipsUnsupportedClone(t *testing.T) {
	payload := zeroCopyPattern(64 << 10)
	dir := t.TempDir()

	// Permanent unsupported error (EOPNOTSUPP) disables future FICLONE attempts.
	var skip atomic.Bool
	var cloneCalls int
	ops := zeroCopyOps{
		ioctlFileClone: func(_, _ int) error {
			cloneCalls++
			return unix.EOPNOTSUPP
		},
		copyFileRange: unix.CopyFileRange,
		skipClone:     &skip,
	}
	for range 5 {
		src := zeroCopyTempFile(t, dir, "src-", payload)
		dst := zeroCopyTempFile(t, dir, "dst-", nil)
		n, err := copyFileZeroCopyWithOps(context.Background(), dst, src, int64(len(payload)), ops)
		if err != nil || n != int64(len(payload)) {
			t.Fatalf("copy failed: n=%d err=%v", n, err)
		}
	}
	if cloneCalls != 1 || !skip.Load() {
		t.Fatalf("expected exactly 1 FICLONE probe then skip, got calls=%d skip=%t", cloneCalls, skip.Load())
	}

	// Cross-device EXDEV does not permanently disable FICLONE for other same-FS sources.
	var skipEXDEV atomic.Bool
	var exdevCalls int
	exdevOps := zeroCopyOps{
		ioctlFileClone: func(_, _ int) error {
			exdevCalls++
			return unix.EXDEV
		},
		copyFileRange: unix.CopyFileRange,
		skipClone:     &skipEXDEV,
	}
	for range 3 {
		src := zeroCopyTempFile(t, dir, "src-exdev-", payload)
		dst := zeroCopyTempFile(t, dir, "dst-exdev-", nil)
		if _, err := copyFileZeroCopyWithOps(context.Background(), dst, src, int64(len(payload)), exdevOps); err != nil {
			t.Fatalf("copy failed: %v", err)
		}
	}
	if exdevCalls != 3 || skipEXDEV.Load() {
		t.Fatalf("EXDEV must not permanently disable FICLONE: calls=%d skip=%t", exdevCalls, skipEXDEV.Load())
	}
}
