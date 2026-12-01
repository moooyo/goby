//go:build linux

package backupstore

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestOpenRebindsPersistedDeviceNumbersAcrossHostReboot(t *testing.T) {
	ctx := context.Background()
	cfg := testStoreConfig(filepath.Join(t.TempDir(), "backups"))
	store, err := Open(cfg)
	if err != nil {
		t.Fatalf("Open initial: %v", err)
	}
	payload := []byte("encrypted-backup-payload")
	meta := publishTestObject(t, store, payload)
	if err := store.Close(); err != nil {
		t.Fatalf("Close initial: %v", err)
	}

	// Simulate LVM/dm st_dev drift across host reboot in .goby-backup-catalog.json.
	catPath := filepath.Join(cfg.Directory, catalogName)
	raw, err := os.ReadFile(catPath)
	if err != nil {
		t.Fatal(err)
	}
	var cat catalog
	if err := json.Unmarshal(raw, &cat); err != nil {
		t.Fatal(err)
	}
	if len(cat.Entries) != 1 {
		t.Fatalf("expected 1 catalog entry, got %d", len(cat.Entries))
	}
	actualDev := cat.Entries[0].Identity.Device
	cat.Entries[0].Identity.Device = actualDev + 1
	b, _ := json.Marshal(cat)
	if err := os.WriteFile(catPath, append(b, '\n'), 0600); err != nil {
		t.Fatal(err)
	}

	reopened, err := Open(cfg)
	if err != nil {
		t.Fatalf("Open after device drift: %v", err)
	}
	defer reopened.Close()

	snap, err := reopened.Snapshot(ctx, meta.ID)
	if err != nil {
		t.Fatalf("Snapshot after rebind: %v", err)
	}
	got, err := io.ReadAll(snap)
	_ = snap.Close()
	if err != nil || string(got) != string(payload) {
		t.Fatalf("unexpected payload readback: %q err=%v", string(got), err)
	}

	// Verify catalog on disk was rebound back to actualDev.
	afterRaw, err := os.ReadFile(catPath)
	if err != nil {
		t.Fatal(err)
	}
	var after catalog
	if err := json.Unmarshal(afterRaw, &after); err != nil {
		t.Fatal(err)
	}
	if after.Entries[0].Identity.Device != actualDev {
		t.Fatalf("expected rebound catalog device %d, got %d", actualDev, after.Entries[0].Identity.Device)
	}
}

func TestOpenRejectsWrongInodeEvenDuringDeviceRebind(t *testing.T) {
	cfg := testStoreConfig(filepath.Join(t.TempDir(), "backups"))
	store, err := Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	_ = publishTestObject(t, store, []byte("payload"))
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	catPath := filepath.Join(cfg.Directory, catalogName)
	raw, err := os.ReadFile(catPath)
	if err != nil {
		t.Fatal(err)
	}
	var cat catalog
	if err := json.Unmarshal(raw, &cat); err != nil {
		t.Fatal(err)
	}
	cat.Entries[0].Identity.Device++
	cat.Entries[0].Identity.Inode++
	b, _ := json.Marshal(cat)
	if err := os.WriteFile(catPath, append(b, '\n'), 0600); err != nil {
		t.Fatal(err)
	}

	if s, err := Open(cfg); !errors.Is(err, ErrUnavailable) {
		if s != nil {
			_ = s.Close()
		}
		t.Fatalf("expected ErrUnavailable for wrong inode, got %v", err)
	}
}
