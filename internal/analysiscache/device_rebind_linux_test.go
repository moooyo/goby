//go:build linux

package analysiscache

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestOpenAndReadSurviveHostRebootDeviceNumberDrift(t *testing.T) {
	ctx := context.Background()
	cfg := cacheTestConfig(t)
	store, err := Open(ctx, cfg)
	if err != nil {
		t.Fatalf("Open initial: %v", err)
	}
	payload := []byte("bif-preview-bytes-across-reboot")
	key := cacheTestKey(1)
	cacheTestPublish(t, store, 1, payload)
	if err := store.Close(ctx); err != nil {
		t.Fatalf("Close initial: %v", err)
	}

	// Simulate LVM/dm st_dev drift across host reboot inside the sealed entry manifest.
	entryDir := filepath.Join(cfg.Root, readyDirectory(key))
	manifestPath := filepath.Join(entryDir, manifestName)
	sealPath := filepath.Join(entryDir, sealName)
	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	var rec manifestRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		t.Fatal(err)
	}
	for i := range rec.Artifacts {
		devStr, rest, ok := strings.Cut(rec.Artifacts[i].Identity, ":")
		if !ok {
			t.Fatalf("unexpected identity format: %q", rec.Artifacts[i].Identity)
		}
		dev, err := strconv.ParseUint(devStr, 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		rec.Artifacts[i].Identity = fmt.Sprintf("%d:%s", dev+1, rest)
	}
	mutated, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(mutated)
	newSeal := hex.EncodeToString(sum[:])
	if err := os.WriteFile(manifestPath, mutated, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sealPath, []byte(newSeal+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	reopened, err := Open(ctx, cfg)
	if err != nil {
		t.Fatalf("Open after device drift: %v", err)
	}
	defer reopened.Close(ctx)

	lease, err := reopened.Acquire(ctx, key, newSeal, "240.bif")
	if err != nil {
		t.Fatalf("Acquire after device drift: %v", err)
	}
	got, err := io.ReadAll(lease.File)
	_ = lease.Close()
	if err != nil || string(got) != string(payload) {
		t.Fatalf("unexpected artifact payload: %q err=%v", string(got), err)
	}
}

func TestOpenRejectsZeroDeviceOrWrongInodeInSealedManifest(t *testing.T) {
	ctx := context.Background()
	cfg := cacheTestConfig(t)
	store, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	key := cacheTestKey(2)
	cacheTestPublish(t, store, 2, []byte("sealed-bytes"))
	if err := store.Close(ctx); err != nil {
		t.Fatal(err)
	}

	entryDir := filepath.Join(cfg.Root, readyDirectory(key))
	manifestPath := filepath.Join(entryDir, manifestName)
	sealPath := filepath.Join(entryDir, sealName)
	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	var rec manifestRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		t.Fatal(err)
	}
	_, rest, _ := strings.Cut(rec.Artifacts[0].Identity, ":")
	rec.Artifacts[0].Identity = "0:" + rest
	mutated, _ := json.Marshal(rec)
	sum := sha256.Sum256(mutated)
	if err := os.WriteFile(manifestPath, mutated, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sealPath, []byte(hex.EncodeToString(sum[:])+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if s, err := Open(ctx, cfg); !errors.Is(err, ErrUnsafe) {
		if s != nil {
			_ = s.Close(ctx)
		}
		t.Fatalf("expected ErrUnsafe for zero device, got %v", err)
	}
}
