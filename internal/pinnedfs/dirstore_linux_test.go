//go:build linux

package pinnedfs

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestRebindDevice(t *testing.T) {
	id := Identity{Device: 10, Inode: 42}
	if rebound, ok := RebindDevice(&id, Identity{Device: 10, Inode: 42}, 10); rebound || !ok {
		t.Fatalf("same device: rebound=%v ok=%v", rebound, ok)
	}
	if rebound, ok := RebindDevice(&id, Identity{Device: 99, Inode: 42}, 99); !rebound || !ok || id.Device != 99 {
		t.Fatalf("drifted device: rebound=%v ok=%v id=%+v", rebound, ok, id)
	}
	if _, ok := RebindDevice(&id, Identity{Device: 99, Inode: 43}, 99); ok {
		t.Fatal("accepted mismatched inode")
	}
	if _, ok := RebindDevice(&id, Identity{Device: 100, Inode: 42}, 99); ok {
		t.Fatal("accepted mismatched root device")
	}
	zero := Identity{}
	if _, ok := RebindDevice(&zero, Identity{Device: 99, Inode: 0}, 99); ok {
		t.Fatal("accepted zero stored identity")
	}
}

func TestOpenDirectoryFDUnlinkExactAndAvailableBytes(t *testing.T) {
	errUnsafe := errors.New("unsafe")
	errUnavailable := errors.New("unavailable")
	ctx := context.Background()

	base := t.TempDir()
	realDir := filepath.Join(base, "real")
	if err := os.Mkdir(realDir, 0700); err != nil {
		t.Fatal(err)
	}
	linkDir := filepath.Join(base, "link")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Fatal(err)
	}
	if fd, _, err := OpenDirectoryFD(ctx, linkDir, false, errUnsafe, errUnavailable); !errors.Is(err, errUnsafe) {
		if fd >= 0 {
			unix.Close(fd)
		}
		t.Fatalf("OpenDirectoryFD(symlink) = %v, want errUnsafe", err)
	}

	createdPath := filepath.Join(base, "created")
	fd, stat, err := OpenDirectoryFD(ctx, createdPath, true, errUnsafe, errUnavailable)
	if err != nil {
		t.Fatalf("OpenDirectoryFD create: %v", err)
	}
	dir := os.NewFile(uintptr(fd), "created")
	defer dir.Close()
	if !OwnedDirectory(stat) {
		t.Fatal("created directory is not owned 0700")
	}

	free, err := AvailableBytes(int(dir.Fd()), errUnavailable)
	if err != nil || free == 0 {
		t.Fatalf("AvailableBytes = (%d, %v)", free, err)
	}
	if _, err := AvailableBytes(-1, errUnavailable); !errors.Is(err, errUnavailable) {
		t.Fatalf("AvailableBytes(-1) = %v, want errUnavailable", err)
	}

	f, fStat, err := OpenRegular(dir, "item", unix.O_RDWR|unix.O_CREAT|unix.O_EXCL, errUnavailable)
	if err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	fID := StatIdentity(fStat)

	if err := UnlinkExact(dir, "item", Identity{Device: fID.Device, Inode: fID.Inode + 1}, false, errUnavailable); !errors.Is(err, errUnavailable) {
		t.Fatalf("UnlinkExact wrong inode = %v, want errUnavailable", err)
	}
	if err := UnlinkExact(dir, "missing", fID, false, errUnavailable); !errors.Is(err, errUnavailable) {
		t.Fatalf("UnlinkExact missing = %v, want errUnavailable", err)
	}
	if err := UnlinkExact(dir, "missing", fID, true, errUnavailable); err != nil {
		t.Fatalf("UnlinkExact ignoreMissing = %v", err)
	}
	if err := UnlinkExact(dir, "item", fID, false, errUnavailable); err != nil {
		t.Fatalf("UnlinkExact exact = %v", err)
	}

	present, err := InspectInertRegular(ctx, dir, "missing", 64, errUnavailable)
	if err != nil || present {
		t.Fatalf("InspectInertRegular missing = (%v, %v)", present, err)
	}
}

type testDirMarker struct {
	Lock Identity `json:"lock"`
}

func testDirStoreConfig() DirStoreConfig {
	return DirStoreConfig{
		DirLabel:            "test store dir",
		ListingLabel:        "test store listing",
		MarkerName:          ".test-marker.json",
		LockName:            ".test-lock",
		MaxMetadataBytes:    64 << 10,
		MaxCheckBytes:       64 << 10,
		MaxDirEntries:       64,
		ErrInvalid:          errors.New("invalid"),
		ErrBusy:             errors.New("busy"),
		ErrUnavailable:      errors.New("unavailable"),
		ErrRecoveryRequired: errors.New("recovery required"),
		ErrTooManyEntries:   errors.New("too many"),
	}
}

func TestDirStoreLifecycleRebindAndErrorPaths(t *testing.T) {
	ctx := context.Background()
	cfg := testDirStoreConfig()
	errConflict := errors.New("conflict")

	dir := filepath.Join(t.TempDir(), "store")
	var stored testDirMarker
	hooks := DirStoreOpenHooks{
		ParseMarker: func(data []byte) (Identity, error) {
			if err := json.Unmarshal(data, &stored); err != nil {
				return Identity{}, cfg.ErrUnavailable
			}
			return stored.Lock, nil
		},
		RebindMarker: func(newLock Identity) ([]byte, error) {
			stored.Lock = newLock
			return json.Marshal(stored)
		},
		InitNew: func(_ context.Context, ds *DirStore, _ func(string, TrackedFile)) ([]byte, error) {
			stored = testDirMarker{Lock: ds.LockID}
			return json.Marshal(stored)
		},
	}

	ds, err := OpenDirStore(ctx, dir, cfg, hooks)
	if err != nil {
		t.Fatalf("OpenDirStore initial: %v", err)
	}

	// Second open must fail with ErrBusy.
	if second, err := OpenDirStore(ctx, dir, cfg, hooks); !errors.Is(err, cfg.ErrBusy) {
		if second != nil {
			_ = second.Close()
		}
		t.Fatalf("second OpenDirStore = %v, want ErrBusy", err)
	}

	// Replace & RemoveTracked round-trip.
	tracked, err := ds.Replace(ctx, "state.json", []byte(`{"v":1}`), TrackedFile{})
	if err != nil || !tracked.Present {
		t.Fatalf("Replace create = (%+v, %v)", tracked, err)
	}
	tracked2, err := ds.Replace(ctx, "state.json", []byte(`{"v":2}`), tracked)
	if err != nil || tracked2.Identity == tracked.Identity {
		t.Fatalf("Replace update = (%+v, %v)", tracked2, err)
	}
	if err := ds.RemoveTracked(ctx, "state.json", TrackedFile{}, errConflict); !errors.Is(err, errConflict) {
		t.Fatalf("RemoveTracked absent expected = %v, want errConflict", err)
	}
	if err := ds.RemoveTracked(ctx, "state.json", tracked2, errConflict); err != nil {
		t.Fatalf("RemoveTracked = %v", err)
	}

	// Gate cancellation while held.
	<-ds.Gate
	waitCtx, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	if err := ds.Enter(waitCtx); !errors.Is(err, context.DeadlineExceeded) {
		ds.Leave()
		t.Fatalf("Enter on busy gate = %v, want DeadlineExceeded", err)
	}
	ds.Leave()

	// Directory sync failure after rename marks store degraded and returns candidate.
	ds.SyncDirectory = func(*os.File) error { return errors.New("injected fsync error") }
	cand, err := ds.Replace(ctx, "after-sync.json", []byte("data"), TrackedFile{})
	if !errors.Is(err, cfg.ErrRecoveryRequired) || !cand.Present || !ds.Degraded {
		t.Fatalf("Replace sync error = (%+v, %v, degraded=%v)", cand, err, ds.Degraded)
	}
	if err := ds.Enter(ctx); !errors.Is(err, cfg.ErrRecoveryRequired) {
		t.Fatalf("Enter degraded = %v, want ErrRecoveryRequired", err)
	}
	if err := ds.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := ds.Enter(ctx); !errors.Is(err, cfg.ErrUnavailable) {
		t.Fatalf("Enter closed = %v, want ErrUnavailable", err)
	}

	// Simulate dm/LVM device drift in marker and verify RebindMarker updates it on reopen.
	markerPath := filepath.Join(dir, cfg.MarkerName)
	raw, err := os.ReadFile(markerPath)
	if err != nil {
		t.Fatal(err)
	}
	var m testDirMarker
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	origDev := m.Lock.Device
	m.Lock.Device = origDev + 7
	drifted, _ := json.Marshal(m)
	if err := os.WriteFile(markerPath, drifted, 0600); err != nil {
		t.Fatal(err)
	}
	rebound := false
	hooks.RebindMarker = func(newLock Identity) ([]byte, error) {
		rebound = true
		stored.Lock = newLock
		return json.Marshal(stored)
	}
	ds2, err := OpenDirStore(ctx, dir, cfg, hooks)
	if err != nil {
		t.Fatalf("OpenDirStore after device drift: %v", err)
	}
	defer ds2.Close()
	if !rebound || stored.Lock.Device != origDev {
		t.Fatalf("device rebind failed: rebound=%v device=%d want %d", rebound, stored.Lock.Device, origDev)
	}
}

func TestDirStoreUnpublishedInitCleanupAndNonEmptyRejection(t *testing.T) {
	ctx := context.Background()
	cfg := testDirStoreConfig()

	t.Run("cleanup unpublished files on InitNew error", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "initfail")
		errBoom := errors.New("init failed")
		hooks := DirStoreOpenHooks{
			InitNew: func(ctx context.Context, ds *DirStore, trackCreated func(string, TrackedFile)) ([]byte, error) {
				file, err := ds.Replace(ctx, "extra.json", []byte("{}"), TrackedFile{})
				trackCreated("extra.json", file)
				if err != nil {
					return nil, err
				}
				return nil, errBoom
			},
		}
		if ds, err := OpenDirStore(ctx, dir, cfg, hooks); !errors.Is(err, errBoom) {
			if ds != nil {
				_ = ds.Close()
			}
			t.Fatalf("OpenDirStore = %v, want errBoom", err)
		}
		entries, err := os.ReadDir(dir)
		if err != nil || len(entries) != 0 {
			t.Fatalf("unpublished init left debris: entries=%v err=%v", entries, err)
		}
	})

	t.Run("non-empty unowned directory rejected", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "nonempty")
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "foreign"), []byte("keep"), 0600); err != nil {
			t.Fatal(err)
		}
		if ds, err := OpenDirStore(ctx, dir, cfg, DirStoreOpenHooks{}); !errors.Is(err, cfg.ErrRecoveryRequired) {
			if ds != nil {
				_ = ds.Close()
			}
			t.Fatalf("OpenDirStore non-empty = %v, want ErrRecoveryRequired", err)
		}
	})
}
