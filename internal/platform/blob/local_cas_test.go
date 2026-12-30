package blob

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

func TestLocalCASDeleteRemovesKnownSidecarsDirectly(t *testing.T) {
	ctx := context.Background()
	cas, err := NewLocalCAS(t.TempDir())
	if err != nil {
		t.Fatalf("NewLocalCAS: %v", err)
	}

	key, _, err := cas.Put(ctx, bytes.NewReader([]byte("subtitle-blob-payload")))
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	if err := cas.PutSidecar(ctx, key, SidecarPGSManifest, []byte(`{"windows":[]}`)); err != nil {
		t.Fatalf("PutSidecar PGS: %v", err)
	}
	if err := cas.PutSidecar(ctx, key, SidecarASSFonts, []byte(`{"fonts":[]}`)); err != nil {
		t.Fatalf("PutSidecar ASS: %v", err)
	}

	// Sibling file in the same shard directory must remain untouched.
	siblingPath := filepath.Join(filepath.Dir(cas.blobPath(key)), "unrelated-sibling")
	if err := os.WriteFile(siblingPath, []byte("keep"), 0o600); err != nil {
		t.Fatalf("WriteFile sibling: %v", err)
	}

	if err := cas.Delete(ctx, key); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := cas.Stat(ctx, key); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Stat after Delete = %v, want ErrNotFound", err)
	}
	for _, suffix := range []string{SidecarPGSManifest, SidecarASSFonts} {
		if _, err := cas.GetSidecar(ctx, key, suffix); !errors.Is(err, ErrNotFound) {
			t.Fatalf("GetSidecar(%s) after Delete = %v, want ErrNotFound", suffix, err)
		}
	}
	if _, err := os.Stat(siblingPath); err != nil {
		t.Fatalf("unrelated sibling removed: %v", err)
	}
}

func TestLocalCASPutBytesReaderDuplicateSkipsTempFileWriteAndThrottlesChtimes(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	cas, err := NewLocalCAS(t.TempDir(), WithClock(func() time.Time { return now }))
	if err != nil {
		t.Fatalf("NewLocalCAS: %v", err)
	}

	payload := bytes.Repeat([]byte("poster-bytes-"), 2048)
	key, size, err := cas.Put(ctx, bytes.NewReader(payload))
	if err != nil || size != int64(len(payload)) {
		t.Fatalf("initial Put = (%q, %d, %v)", key, size, err)
	}
	initialInfo, err := cas.Stat(ctx, key)
	if err != nil {
		t.Fatalf("initial Stat: %v", err)
	}
	now = initialInfo.ModTime

	// Remove .tmp so any temp-file staging attempt fails deterministically (even as root).
	if err := os.RemoveAll(cas.tmpDir); err != nil {
		t.Fatalf("remove tmpDir: %v", err)
	}

	// Warm duplicate puts within 1h must skip both temp-file staging and os.Chtimes.
	now = now.Add(5 * time.Minute)
	key2, size2, err := cas.Put(ctx, bytes.NewReader(payload))
	if err != nil || key2 != key || size2 != size {
		t.Fatalf("duplicate Put(*bytes.Reader) = (%q, %d, %v), want (%q, %d, nil)", key2, size2, err, key, size)
	}

	// Partially consumed *bytes.Reader hashes only the remaining unread bytes.
	prefixed := append([]byte("skip:"), payload...)
	br := bytes.NewReader(prefixed)
	var prefix [5]byte
	if _, err := br.Read(prefix[:]); err != nil {
		t.Fatalf("Read prefix: %v", err)
	}
	now = now.Add(5 * time.Minute)
	key3, size3, err := cas.Put(ctx, br)
	if err != nil || key3 != key || size3 != size {
		t.Fatalf("duplicate Put(partial *bytes.Reader) = (%q, %d, %v), want (%q, %d, nil)", key3, size3, err, key, size)
	}

	// PutBytes within 1h also skips os.Chtimes.
	now = now.Add(5 * time.Minute)
	key4, size4, err := cas.PutBytes(ctx, payload)
	if err != nil || key4 != key || size4 != size {
		t.Fatalf("duplicate PutBytes = (%q, %d, %v), want (%q, %d, nil)", key4, size4, err, key, size)
	}
	infoWarm, err := cas.Stat(ctx, key)
	if err != nil {
		t.Fatalf("Stat after warm duplicates: %v", err)
	}
	if !infoWarm.ModTime.Equal(initialInfo.ModTime) {
		t.Fatalf("warm duplicate mutated ModTime: got %v, want unchanged %v", infoWarm.ModTime, initialInfo.ModTime)
	}

	// Once the blob is older than 1h, duplicate PutBytes refreshes mtime to keep GC MinAge safe.
	now = initialInfo.ModTime.Add(2 * time.Hour)
	if key5, size5, err := cas.PutBytes(ctx, payload); err != nil || key5 != key || size5 != size {
		t.Fatalf("stale duplicate PutBytes = (%q, %d, %v)", key5, size5, err)
	}
	infoRefreshed, err := cas.Stat(ctx, key)
	if err != nil {
		t.Fatalf("Stat after stale duplicate: %v", err)
	}
	if !infoRefreshed.ModTime.Equal(now) {
		t.Fatalf("stale duplicate ModTime = %v, want refreshed %v", infoRefreshed.ModTime, now)
	}

	// Restore .tmp and verify commitTempFile (streaming io.Reader) applies the same 1h threshold.
	if err := os.MkdirAll(cas.tmpDir, 0o750); err != nil {
		t.Fatalf("recreate tmpDir: %v", err)
	}
	refreshedMod := infoRefreshed.ModTime
	now = refreshedMod.Add(10 * time.Minute)
	if k, sz, err := cas.Put(ctx, struct{ io.Reader }{bytes.NewReader(payload)}); err != nil || k != key || sz != size {
		t.Fatalf("warm stream duplicate Put = (%q, %d, %v)", k, sz, err)
	}
	if info, err := cas.Stat(ctx, key); err != nil || !info.ModTime.Equal(refreshedMod) {
		t.Fatalf("warm stream duplicate mutated ModTime = (%v, %v), want %v", info.ModTime, err, refreshedMod)
	}

	now = refreshedMod.Add(2 * time.Hour)
	if k, sz, err := cas.Put(ctx, struct{ io.Reader }{bytes.NewReader(payload)}); err != nil || k != key || sz != size {
		t.Fatalf("stale stream duplicate Put = (%q, %d, %v)", k, sz, err)
	}
	if info, err := cas.Stat(ctx, key); err != nil || !info.ModTime.Equal(now) {
		t.Fatalf("stale stream duplicate ModTime = (%v, %v), want %v", info.ModTime, err, now)
	}
}

func TestLocalCASWalkConfinedToHexShards(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	cas, err := NewLocalCAS(root)
	if err != nil {
		t.Fatalf("NewLocalCAS: %v", err)
	}

	key1, _, err := cas.PutBytes(ctx, []byte("real-blob-one"))
	if err != nil {
		t.Fatalf("PutBytes #1: %v", err)
	}
	key2, _, err := cas.PutBytes(ctx, []byte("real-blob-two"))
	if err != nil {
		t.Fatalf("PutBytes #2: %v", err)
	}
	if err := cas.PutSidecar(ctx, key1, SidecarPGSManifest, []byte(`{"windows":[]}`)); err != nil {
		t.Fatalf("PutSidecar PGS: %v", err)
	}
	if err := cas.PutSidecar(ctx, key1, SidecarASSFonts, []byte(`{"fonts":[]}`)); err != nil {
		t.Fatalf("PutSidecar ASS: %v", err)
	}

	fakeKey := strings.Repeat("a", 64)
	mustWrite := func(rel string) {
		t.Helper()
		full := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(full, []byte("noise"), 0o600); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}

	// Unrelated sibling directories nested inside BlobDir.
	mustWrite(filepath.Join("artwork-resized", "aa", "aa", fakeKey))
	mustWrite(filepath.Join("custom-cache", "aa", "aa", fakeKey))
	mustWrite(filepath.Join("burn-subs", fakeKey+".ass"))
	mustWrite(filepath.Join(".tmp", "put-temp-123"))
	// Uppercase hex shard (invalid).
	mustWrite(filepath.Join("AA", "aa", fakeKey))
	// Valid depth-1/depth-2 shards with non-hex depth-2 or depth > 3 nesting.
	mustWrite(filepath.Join(key1[0:2], "not-hex", fakeKey))
	mustWrite(filepath.Join(key1[0:2], key1[2:4], "ff", fakeKey))
	// Valid key placed under the wrong shard path.
	wrongShard := "00"
	if fakeKey[0:2] == wrongShard {
		wrongShard = "11"
	}
	mustWrite(filepath.Join(wrongShard, "aa", fakeKey))

	// When not running as root, an unreadable sibling directory verifies Walk
	// never even calls ReadDir on non-hex sibling directories.
	if os.Geteuid() != 0 {
		unreadable := filepath.Join(root, "artwork-resized-unreadable")
		if err := os.MkdirAll(unreadable, 0o700); err != nil {
			t.Fatalf("mkdir unreadable: %v", err)
		}
		if err := os.Chmod(unreadable, 0o000); err != nil {
			t.Fatalf("chmod unreadable: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(unreadable, 0o700) })
	}

	var walked []string
	if err := cas.Walk(ctx, func(info BlobInfo) error {
		walked = append(walked, info.Key)
		return nil
	}); err != nil {
		t.Fatalf("Walk: %v", err)
	}
	sort.Strings(walked)
	want := []string{key1, key2}
	sort.Strings(want)
	if len(walked) != len(want) || walked[0] != want[0] || walked[1] != want[1] {
		t.Fatalf("Walk yielded %v, want %v", walked, want)
	}
}
