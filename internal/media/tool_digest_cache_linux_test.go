package media

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
)

func TestToolDigestCacheSkipsFreshFilesAndInvalidatesChanges(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tool")
	first := []byte("#!/bin/sh\necho first\n")
	if err := os.WriteFile(path, first, 0700); err != nil {
		t.Fatal(err)
	}
	file, err := openLocalMedia(path)
	if err != nil {
		t.Fatal(err)
	}
	info, err := file.Stat()
	if err != nil {
		file.Close()
		t.Fatal(err)
	}
	if _, ok := toolDigestKey(info); ok {
		file.Close()
		t.Fatal("freshly written file unexpectedly entered tool digest cache")
	}
	wantFirst := sha256.Sum256(first)
	got, err := cachedToolFileDigest(context.Background(), file, info)
	file.Close()
	if err != nil || got != hex.EncodeToString(wantFirst[:]) {
		t.Fatalf("cachedToolFileDigest(fresh) = %q, %v; want %x", got, err, wantFirst)
	}

	// Overwrite with same length in-place: fresh file must not return stale digest.
	second := []byte("#!/bin/sh\necho secnd\n")
	if len(second) != len(first) {
		t.Fatal("test fixture lengths must match")
	}
	if err := os.WriteFile(path, second, 0700); err != nil {
		t.Fatal(err)
	}
	file, err = openLocalMedia(path)
	if err != nil {
		t.Fatal(err)
	}
	info, err = file.Stat()
	if err != nil {
		file.Close()
		t.Fatal(err)
	}
	wantSecond := sha256.Sum256(second)
	got, err = cachedToolFileDigest(context.Background(), file, info)
	file.Close()
	if err != nil || got != hex.EncodeToString(wantSecond[:]) {
		t.Fatalf("cachedToolFileDigest(updated) = %q, %v; want %x", got, err, wantSecond)
	}

	// A settled system binary (mtime/ctime older than toolDigestCacheMinAge) is cached.
	settled := "/bin/sh"
	resolved, err := filepath.EvalSymlinks(settled)
	if err == nil {
		settled = resolved
	}
	sysFile, err := openLocalMedia(settled)
	if err != nil {
		t.Skipf("cannot open %s: %v", settled, err)
	}
	defer sysFile.Close()
	sysInfo, err := sysFile.Stat()
	if err != nil {
		t.Fatal(err)
	}
	key, ok := toolDigestKey(sysInfo)
	if !ok {
		t.Skipf("%s is newer than %v", settled, toolDigestCacheMinAge)
	}
	digest1, err := cachedToolFileDigest(context.Background(), sysFile, sysInfo)
	if err != nil {
		t.Fatal(err)
	}
	toolDigestCacheMu.Lock()
	cached, present := toolDigestCache[key]
	toolDigestCacheMu.Unlock()
	if !present || cached != digest1 {
		t.Fatalf("settled binary %s was not stored in toolDigestCache", settled)
	}
	digest2, err := cachedToolFileDigest(context.Background(), sysFile, sysInfo)
	if err != nil || digest2 != digest1 {
		t.Fatalf("cachedToolFileDigest(hit) = %q, %v; want %q", digest2, err, digest1)
	}
}
