//go:build linux

package lifecycle

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestOpenRebindsPersistedDeviceNumbersAcrossHostReboot(t *testing.T) {
	ctx := context.Background()
	dir := lifecycleDirectory(t)
	store, err := Open(ctx, dir)
	if err != nil {
		t.Fatalf("Open initial: %v", err)
	}
	masterKey := bytes.Repeat([]byte{0x42}, 32)
	stageLifecycle(t, store, generationOne, masterKey)
	if err := store.Close(); err != nil {
		t.Fatalf("Close initial: %v", err)
	}

	// Mutate persisted device numbers in both .goby-lifecycle.json and generation-registry.json.
	markerPath := filepath.Join(dir, markerName)
	rawMarker, err := os.ReadFile(markerPath)
	if err != nil {
		t.Fatal(err)
	}
	var m marker
	if err := json.Unmarshal(rawMarker, &m); err != nil {
		t.Fatal(err)
	}
	actualDev := m.Lock.Device
	m.Lock.Device = actualDev + 1
	bm, _ := encode(m)
	if err := os.WriteFile(markerPath, bm, 0600); err != nil {
		t.Fatal(err)
	}

	regPath := filepath.Join(dir, registryName)
	rawReg, err := os.ReadFile(regPath)
	if err != nil {
		t.Fatal(err)
	}
	var reg registry
	if err := json.Unmarshal(rawReg, &reg); err != nil {
		t.Fatal(err)
	}
	if len(reg.Generations) != 1 {
		t.Fatalf("expected 1 generation, got %d", len(reg.Generations))
	}
	reg.Generations[0].Directory.Device = actualDev + 1
	reg.Generations[0].Config.Identity.Device = actualDev + 1
	reg.Generations[0].Master.Identity.Device = actualDev + 1
	br, _ := encode(reg)
	if err := os.WriteFile(regPath, br, 0600); err != nil {
		t.Fatal(err)
	}

	reopened, err := Open(ctx, dir)
	if err != nil {
		t.Fatalf("Open after device drift: %v", err)
	}
	defer reopened.Close()

	// Confirm both files were rebound back to actualDev.
	rawMarkerAfter, err := os.ReadFile(markerPath)
	if err != nil {
		t.Fatal(err)
	}
	var mAfter marker
	if err := json.Unmarshal(rawMarkerAfter, &mAfter); err != nil {
		t.Fatal(err)
	}
	if mAfter.Lock.Device != actualDev {
		t.Fatalf("expected rebound marker lock device %d, got %d", actualDev, mAfter.Lock.Device)
	}

	rawRegAfter, err := os.ReadFile(regPath)
	if err != nil {
		t.Fatal(err)
	}
	var regAfter registry
	if err := json.Unmarshal(rawRegAfter, &regAfter); err != nil {
		t.Fatal(err)
	}
	g := regAfter.Generations[0]
	if g.Directory.Device != actualDev || g.Config.Identity.Device != actualDev || g.Master.Identity.Device != actualDev {
		t.Fatalf("expected all generation identities rebound to %d, got %+v", actualDev, g)
	}
}

func TestOpenRejectsWrongLockInodeEvenDuringDeviceRebind(t *testing.T) {
	ctx := context.Background()
	dir := lifecycleDirectory(t)
	store, err := Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	markerPath := filepath.Join(dir, markerName)
	rawMarker, err := os.ReadFile(markerPath)
	if err != nil {
		t.Fatal(err)
	}
	var m marker
	if err := json.Unmarshal(rawMarker, &m); err != nil {
		t.Fatal(err)
	}
	m.Lock.Device++
	m.Lock.Inode++
	bm, _ := encode(m)
	if err := os.WriteFile(markerPath, bm, 0600); err != nil {
		t.Fatal(err)
	}

	if s, err := Open(ctx, dir); !errors.Is(err, ErrUnavailable) {
		if s != nil {
			_ = s.Close()
		}
		t.Fatalf("expected ErrUnavailable for wrong lock inode, got %v", err)
	}
}
