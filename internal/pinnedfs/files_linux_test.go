//go:build linux

package pinnedfs

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestOpenRootRejectsInvalidPathsAndSymlinks(t *testing.T) {
	errUnavailable := errors.New("unavailable")
	for _, invalid := range []string{"", "/", "relative/dir", "/tmp/../etc", "/tmp/bad\x00name"} {
		if _, _, err := OpenRoot(context.Background(), invalid, false, "test", errUnavailable); !errors.Is(err, errUnavailable) {
			t.Fatalf("OpenRoot(%q) = %v, want errUnavailable", invalid, err)
		}
	}

	base := t.TempDir()
	realDir := filepath.Join(base, "real")
	if err := os.Mkdir(realDir, 0700); err != nil {
		t.Fatal(err)
	}
	linkDir := filepath.Join(base, "link")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Fatal(err)
	}
	if _, _, err := OpenRoot(context.Background(), linkDir, false, "test", errUnavailable); !errors.Is(err, errUnavailable) {
		t.Fatalf("OpenRoot(symlink) = %v, want errUnavailable", err)
	}
}

func TestOpenRootReadWriteAndListNames(t *testing.T) {
	errUnavailable := errors.New("unavailable")
	errTooMany := errors.New("too many")
	ctx := context.Background()

	rootPath := filepath.Join(t.TempDir(), "store")
	dir, id, err := OpenRoot(ctx, rootPath, true, "store", errUnavailable)
	if err != nil {
		t.Fatalf("OpenRoot create: %v", err)
	}
	defer dir.Close()
	if id.Inode == 0 {
		t.Fatal("expected non-zero root inode identity")
	}

	payload := []byte("pinned-payload")
	f, _, err := OpenRegular(dir, "alpha", unix.O_RDWR|unix.O_CREAT|unix.O_EXCL, errUnavailable)
	if err != nil {
		t.Fatalf("OpenRegular create: %v", err)
	}
	if err := WriteBytes(ctx, f, payload, func(file *os.File) error { return file.Sync() }, errUnavailable); err != nil {
		_ = f.Close()
		t.Fatalf("WriteBytes: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	got, tracked, err := ReadRegular(ctx, dir, "alpha", 1024, errUnavailable)
	if err != nil {
		t.Fatalf("ReadRegular: %v", err)
	}
	if !tracked.Present || !bytes.Equal(got, payload) || tracked.Digest != Digest(payload) {
		t.Fatalf("unexpected ReadRegular result: present=%v digest=%s", tracked.Present, tracked.Digest)
	}
	if err := CheckNamed(dir, "alpha", tracked.Identity, false, errUnavailable); err != nil {
		t.Fatalf("CheckNamed: %v", err)
	}

	f2, _, err := OpenRegular(dir, "beta", unix.O_RDWR|unix.O_CREAT|unix.O_EXCL, errUnavailable)
	if err != nil {
		t.Fatal(err)
	}
	_ = f2.Close()

	names, err := ListNames(dir, "store", 4, errUnavailable, errTooMany)
	if err != nil {
		t.Fatalf("ListNames: %v", err)
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"alpha", "beta"}) {
		t.Fatalf("ListNames = %v, want [alpha beta]", names)
	}

	if _, err := ListNames(dir, "store", 1, errUnavailable, errTooMany); !errors.Is(err, errTooMany) {
		t.Fatalf("ListNames over limit = %v, want errTooMany", err)
	}

	// Non-directory fd or closed fd must classify as errUnavailable, never errTooMany.
	regular, _, err := OpenRegular(dir, "alpha", unix.O_RDONLY, errUnavailable)
	if err != nil {
		t.Fatal(err)
	}
	defer regular.Close()
	if _, err := ListNames(regular, "regular", 4, errUnavailable, errTooMany); !errors.Is(err, errUnavailable) {
		t.Fatalf("ListNames on non-directory = %v, want errUnavailable", err)
	}
}

func TestSnapshotArmAfterCloseDoesNotLeakHook(t *testing.T) {
	errUnavailable := errors.New("unavailable")
	errInvalid := errors.New("invalid")
	errRead := errors.New("read")

	file, err := os.CreateTemp(t.TempDir(), "snap-*")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	snap := NewSnapshot(file, ctx, "snap", 0, fileModTime(t, file), errUnavailable, errInvalid, errRead, false, nil)
	if err := snap.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	snap.Arm(ctx)
	snap.Mu.Lock()
	armed := snap.stop != nil
	snap.Mu.Unlock()
	if armed {
		t.Fatal("Arm registered a context hook on an already closed snapshot")
	}
}

func fileModTime(t *testing.T, f *os.File) time.Time {
	t.Helper()
	info, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	return info.ModTime()
}
