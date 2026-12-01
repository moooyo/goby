//go:build linux

package diagnostics

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestOpenRebindsPersistedDeviceNumbersAcrossHostReboot(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "logs")
	store, err := Open(Config{Directory: dir})
	if err != nil {
		t.Fatalf("Open initial: %v", err)
	}
	appendTestRecord(t, store, "before-reboot")
	if err := store.Close(); err != nil {
		t.Fatalf("Close initial: %v", err)
	}

	// Simulate LVM/dm st_dev drift across a host reboot while keeping the exact inodes.
	markerPath := filepath.Join(dir, markerName)
	raw, err := os.ReadFile(markerPath)
	if err != nil {
		t.Fatal(err)
	}
	var reg manifest
	if err := json.Unmarshal(raw, &reg); err != nil {
		t.Fatal(err)
	}
	if len(reg.Files) == 0 {
		t.Fatal("expected registered log file")
	}
	actualDev := reg.Files[0].ID.Device
	for i := range reg.Files {
		reg.Files[i].ID.Device = actualDev + 1
	}
	mutated, err := json.Marshal(reg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(markerPath, append(mutated, '\n'), 0600); err != nil {
		t.Fatal(err)
	}

	reopened, err := Open(Config{Directory: dir})
	if err != nil {
		t.Fatalf("Open after device drift: %v", err)
	}
	defer reopened.Close()

	// Verify persisted registry was rebound back to actualDev on disk.
	afterRaw, err := os.ReadFile(markerPath)
	if err != nil {
		t.Fatal(err)
	}
	var after manifest
	if err := json.Unmarshal(afterRaw, &after); err != nil {
		t.Fatal(err)
	}
	for _, f := range after.Files {
		if f.ID.Device != actualDev {
			t.Fatalf("expected rebound device %d for %s, got %d", actualDev, f.Name, f.ID.Device)
		}
	}
	appendTestRecord(t, reopened, "after-reboot")
}

func TestOpenRejectsZeroDeviceOrWrongInodeEvenDuringDeviceRebind(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "logs")
	store, err := Open(Config{Directory: dir})
	if err != nil {
		t.Fatal(err)
	}
	appendTestRecord(t, store, "entry")
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	markerPath := filepath.Join(dir, markerName)
	raw, err := os.ReadFile(markerPath)
	if err != nil {
		t.Fatal(err)
	}
	var reg manifest
	if err := json.Unmarshal(raw, &reg); err != nil {
		t.Fatal(err)
	}
	orig := reg.Files[0].ID

	// Case 1: zero device must be rejected.
	reg.Files[0].ID.Device = 0
	b, _ := json.Marshal(reg)
	if err := os.WriteFile(markerPath, append(b, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	if s, err := Open(Config{Directory: dir}); !errors.Is(err, ErrUnavailable) {
		if s != nil {
			_ = s.Close()
		}
		t.Fatalf("expected ErrUnavailable for zero device, got %v", err)
	}

	// Case 2: mismatched inode must still be rejected.
	reg.Files[0].ID = identity{Device: orig.Device + 1, Inode: orig.Inode + 1}
	b, _ = json.Marshal(reg)
	if err := os.WriteFile(markerPath, append(b, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	if s, err := Open(Config{Directory: dir}); !errors.Is(err, ErrUnavailable) {
		if s != nil {
			_ = s.Close()
		}
		t.Fatalf("expected ErrUnavailable for wrong inode, got %v", err)
	}
	_ = context.Background()
}
