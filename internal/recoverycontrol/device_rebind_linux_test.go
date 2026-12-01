//go:build linux

package recoverycontrol

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestOpenRebindsPersistedDeviceNumbersAcrossHostReboot(t *testing.T) {
	ctx := context.Background()
	dir := controlDirectory(t)
	store, err := Open(ctx, dir, deploymentOne)
	if err != nil {
		t.Fatalf("Open initial: %v", err)
	}
	snap0 := readControl(t, store)
	snap1 := writeControl(t, store, snap0.Digest, []byte(`{"operations":[]}`))
	if err := store.Close(); err != nil {
		t.Fatalf("Close initial: %v", err)
	}

	// Simulate LVM/dm st_dev drift across host reboot in both marker and cas-proof.json.
	markerPath := filepath.Join(dir, markerName)
	rawMarker, err := os.ReadFile(markerPath)
	if err != nil {
		t.Fatal(err)
	}
	var m ownerMarker
	if err := json.Unmarshal(rawMarker, &m); err != nil {
		t.Fatal(err)
	}
	actualDev := m.Lock.Device
	m.Lock.Device = actualDev + 1
	bm, _ := encode(m)
	if err := os.WriteFile(markerPath, bm, 0600); err != nil {
		t.Fatal(err)
	}

	proofPath := filepath.Join(dir, proofName)
	rawProof, err := os.ReadFile(proofPath)
	if err != nil {
		t.Fatal(err)
	}
	var proof publicationProof
	if err := json.Unmarshal(rawProof, &proof); err != nil {
		t.Fatal(err)
	}
	proof.Candidate.Identity.Device = actualDev + 1
	if proof.Before != nil {
		proof.Before.Identity.Device = actualDev + 1
	}
	bp, _ := encode(proof)
	if err := os.WriteFile(proofPath, bp, 0600); err != nil {
		t.Fatal(err)
	}

	reopened, err := Open(ctx, dir, deploymentOne)
	if err != nil {
		t.Fatalf("Open after device drift: %v", err)
	}
	defer reopened.Close()

	got := readControl(t, reopened)
	if got.Revision != snap1.Revision || got.Digest != snap1.Digest {
		t.Fatalf("unexpected snapshot after rebind: %+v vs %+v", got, snap1)
	}
	// Further CAS writes continue normally.
	snap2 := writeControl(t, reopened, got.Digest, []byte(`{"operations":[],"afterReboot":true}`))
	if snap2.Revision != snap1.Revision+1 {
		t.Fatalf("expected revision %d, got %d", snap1.Revision+1, snap2.Revision)
	}

	// Confirm marker and proof were rebound on disk to actualDev.
	rawMarkerAfter, _ := os.ReadFile(markerPath)
	var mAfter ownerMarker
	_ = json.Unmarshal(rawMarkerAfter, &mAfter)
	if mAfter.Lock.Device != actualDev {
		t.Fatalf("expected rebound marker lock device %d, got %d", actualDev, mAfter.Lock.Device)
	}
	rawProofAfter, _ := os.ReadFile(proofPath)
	var pAfter publicationProof
	_ = json.Unmarshal(rawProofAfter, &pAfter)
	if pAfter.Candidate.Identity.Device != actualDev || pAfter.Before == nil || pAfter.Before.Identity.Device != actualDev {
		t.Fatalf("expected rebound proof devices %d, got %+v", actualDev, pAfter)
	}
}

func TestOpenRejectsWrongProofInodeOrDigestDuringDeviceRebind(t *testing.T) {
	ctx := context.Background()
	dir := controlDirectory(t)
	store, err := Open(ctx, dir, deploymentOne)
	if err != nil {
		t.Fatal(err)
	}
	snap0 := readControl(t, store)
	_ = writeControl(t, store, snap0.Digest, []byte(`{"operations":[]}`))
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	proofPath := filepath.Join(dir, proofName)
	rawProof, err := os.ReadFile(proofPath)
	if err != nil {
		t.Fatal(err)
	}
	var proof publicationProof
	if err := json.Unmarshal(rawProof, &proof); err != nil {
		t.Fatal(err)
	}
	proof.Candidate.Identity.Device++
	proof.Candidate.Identity.Inode++
	bp, _ := encode(proof)
	if err := os.WriteFile(proofPath, bp, 0600); err != nil {
		t.Fatal(err)
	}

	if s, err := Open(ctx, dir, deploymentOne); !errors.Is(err, ErrRecoveryRequired) {
		if s != nil {
			_ = s.Close()
		}
		t.Fatalf("expected ErrRecoveryRequired for wrong proof inode, got %v", err)
	}
}
