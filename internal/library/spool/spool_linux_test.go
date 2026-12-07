//go:build linux

package spool

import (
	"context"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestSpoolLifecycleRecordVerifyRevalidateAndAbsence(t *testing.T) {
	mediaDir := t.TempDir()
	if err := os.Mkdir(filepath.Join(mediaDir, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mediaDir, "movie.mp4"), []byte("video"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mediaDir, "sub", "clip.mkv"), []byte("clip"), 0o600); err != nil {
		t.Fatal(err)
	}

	s, err := New(context.Background(), Options{Directory: t.TempDir()})
	if err != nil {
		t.Fatalf("New spool: %v", err)
	}
	defer func() {
		if err := s.Close(nil); err != nil {
			t.Errorf("Close spool: %v", err)
		}
	}()

	borrowed, err := os.OpenRoot(mediaDir)
	if err != nil {
		t.Fatal(err)
	}
	defer borrowed.Close()

	anchor, err := s.AttachRoot("root", borrowed, 0)
	if err != nil {
		t.Fatalf("AttachRoot: %v", err)
	}
	defer anchor.Anchor.Close()

	roots := func(id string) (RootAnchor, bool) {
		if id == "root" {
			return anchor, true
		}
		return RootAnchor{}, false
	}

	recordDir := func(rel string) {
		t.Helper()
		f, err := OpenNoFollowFile(borrowed, filepath.FromSlash(rel))
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil {
			t.Fatal(err)
		}
		if err := s.BeginDirectoryObservation(context.Background(), "root", rel, f, info, true); err != nil {
			t.Fatalf("BeginDirectoryObservation(%q): %v", rel, err)
		}
		raw, err := f.ReadDir(-1)
		if err != nil {
			t.Fatal(err)
		}
		charged, err := s.RecordDirectory(context.Background(), "root", rel, info, raw, roots)
		if err != nil || !charged {
			t.Fatalf("RecordDirectory(%q): charged=%v err=%v", rel, charged, err)
		}
	}

	recordDir(".")
	recordDir("sub")

	if newly, err := s.CompleteDirectory(context.Background(), "root", "sub", roots); err != nil || !newly {
		t.Fatalf("CompleteDirectory(sub): newly=%v err=%v", newly, err)
	}
	if newly, err := s.CompleteDirectory(context.Background(), "root", ".", roots); err != nil || !newly {
		t.Fatalf("CompleteDirectory(.): newly=%v err=%v", newly, err)
	}

	if err := s.Revalidate(context.Background(), roots, nil); err != nil {
		t.Fatalf("Revalidate: %v", err)
	}

	if absent, err := s.PathAbsent(context.Background(), "root", "missing.mp4", roots); err != nil || !absent {
		t.Fatalf("PathAbsent(missing.mp4) = (%v, %v), want (true, nil)", absent, err)
	}
	if absent, err := s.PathAbsent(context.Background(), "root", "sub/missing.mkv", roots); err != nil || !absent {
		t.Fatalf("PathAbsent(sub/missing.mkv) = (%v, %v), want (true, nil)", absent, err)
	}
	if absent, err := s.PathAbsent(context.Background(), "root", "sub/clip.mkv", roots); err != nil || absent {
		t.Fatalf("PathAbsent(sub/clip.mkv) = (%v, %v), want (false, nil)", absent, err)
	}

	spoolPath := s.Path()
	if err := s.Close(nil); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// Idempotent close
	if err := s.Close(nil); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if _, err := os.Stat(spoolPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("spool directory still exists after Close: %v", err)
	}
	done, receipt := s.CleanupStatus()
	if !done || receipt.Err != nil || receipt.Files != 2 || receipt.Bytes <= 0 {
		t.Fatalf("unexpected cleanup receipt: done=%v receipt=%+v", done, receipt)
	}
}

func TestSpoolRejectsOverlappingRootAndInvalidOptions(t *testing.T) {
	if _, err := New(nil, Options{Directory: t.TempDir()}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("nil context err = %v, want ErrUnavailable", err)
	}
	if _, err := New(context.Background(), Options{Directory: t.TempDir(), MaxDirectories: -1}); !errors.Is(err, ErrBudget) {
		t.Fatalf("invalid budget err = %v, want ErrBudget", err)
	}

	shared := t.TempDir()
	s, err := New(context.Background(), Options{Directory: shared})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close(nil)
	borrowed, err := os.OpenRoot(shared)
	if err != nil {
		t.Fatal(err)
	}
	defer borrowed.Close()
	if _, err := s.AttachRoot("root", borrowed, 0); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("overlapping root err = %v, want ErrUnavailable", err)
	}
}

func TestDirectoryChangesDetectsRenameAndLostQueues(t *testing.T) {
	dir := t.TempDir()
	child := filepath.Join(dir, "child")
	if err := os.Mkdir(child, 0o700); err != nil {
		t.Fatal(err)
	}
	held, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()

	tracker, err := NewChangeTracker(1)
	if err != nil {
		t.Fatal(err)
	}
	defer tracker.Close()
	if err := tracker.Watch(held); err != nil {
		t.Fatal(err)
	}
	if err := tracker.Watch(held); !errors.Is(err, ErrBudget) {
		t.Fatalf("over-budget watch err = %v, want ErrBudget", err)
	}

	var fds [2]int
	if err := unix.Pipe2(fds[:], unix.O_NONBLOCK|unix.O_CLOEXEC); err != nil {
		t.Fatal(err)
	}
	pipeTracker := NewDirectoryChangesWithDescriptor(fds[0], 1)
	defer pipeTracker.Close()
	defer unix.Close(fds[1])
	if err := pipeTracker.Check(); err != nil {
		t.Fatalf("empty queue Check: %v", err)
	}
	var event [unix.SizeofInotifyEvent]byte
	binary.NativeEndian.PutUint32(event[4:8], unix.IN_Q_OVERFLOW)
	if _, err := unix.Write(fds[1], event[:]); err != nil {
		t.Fatal(err)
	}
	if err := pipeTracker.Check(); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("overflow queue err = %v, want ErrUnavailable", err)
	}

	if LocalNotificationFilesystem(unix.NFS_SUPER_MAGIC) || LocalNotificationFilesystem(unix.CIFS_SUPER_MAGIC) {
		t.Fatal("network filesystems must not be treated as local notification filesystems")
	}
	if !LocalNotificationFilesystem(unix.EXT4_SUPER_MAGIC) || !LocalNotificationFilesystem(unix.TMPFS_MAGIC) {
		t.Fatal("local filesystems were rejected")
	}
}
