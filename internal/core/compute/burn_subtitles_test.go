package compute

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/kernel/subtitle"
	"github.com/moooyo/goby/internal/platform/blob"
)

type blockingFontMaterializer struct {
	started chan struct{}
	release chan struct{}
	payload []byte
}

func (m *blockingFontMaterializer) Count() int { return 1 }

func (m *blockingFontMaterializer) MaterializeMatchedFonts(destDir string, _ []string, _ int64) (int, error) {
	if m.started != nil {
		close(m.started)
	}
	if m.release != nil {
		<-m.release
	}
	if err := os.WriteFile(filepath.Join(destDir, "SharedFont.ttf"), m.payload, 0o600); err != nil {
		return 0, err
	}
	return 1, nil
}

func TestBurnSubtitleCacheEvictsFontDirectoriesByBudgetAndLRU(t *testing.T) {
	ctx := context.Background()
	store := blob.NewMemoryStore()

	putBlob := func(raw []byte) string {
		t.Helper()
		key, _, err := store.Put(ctx, bytes.NewReader(raw))
		if err != nil {
			t.Fatalf("blob.Put: %v", err)
		}
		return key
	}

	subKey := putBlob([]byte("[Script Info]\nTitle: Test\n"))
	font1Key := putBlob(bytes.Repeat([]byte{'A'}, 4000))
	font2Key := putBlob(bytes.Repeat([]byte{'B'}, 4000))
	font3Key := putBlob(bytes.Repeat([]byte{'C'}, 4000))

	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	cacheDir := t.TempDir()
	cache := NewBurnSubtitleCache(BurnSubtitleCacheConfig{
		DerivedBlobs: store,
		Dir:          cacheDir,
		MaxBytes:     6000, // fits at most 1 font directory + subtitle file
		MaxFiles:     10,
		Now:          func() time.Time { return now },
	})

	subPath, err := cache.MaterializeSubtitle(ctx, []BurnSubtitleInput{{
		Index:   2,
		Codec:   "ass",
		BlobKey: subKey,
	}}, 2)
	if err != nil || subPath == "" {
		t.Fatalf("MaterializeSubtitle: path=%q err=%v", subPath, err)
	}

	// Materialize fonts for asset 1 at t+1s.
	now = now.Add(time.Second)
	dir1, err := cache.MaterializeFonts(ctx, 1, 1, []BurnAttachmentInput{{
		Filename: "Font1.ttf",
		MimeType: "font/ttf",
		BlobKey:  font1Key,
	}}, subPath)
	if err != nil || dir1 == "" {
		t.Fatalf("MaterializeFonts(asset 1): dir=%q err=%v", dir1, err)
	}

	// Materialize fonts for asset 2 at t+2s -> total exceeds 6000 bytes -> dir1 MUST be evicted, subPath kept!
	now = now.Add(time.Second)
	dir2, err := cache.MaterializeFonts(ctx, 2, 1, []BurnAttachmentInput{{
		Filename: "Font2.ttf",
		MimeType: "font/ttf",
		BlobKey:  font2Key,
	}}, subPath)
	if err != nil || dir2 == "" {
		t.Fatalf("MaterializeFonts(asset 2): dir=%q err=%v", dir2, err)
	}
	if _, err := os.Stat(dir1); !os.IsNotExist(err) {
		t.Fatalf("expected oldest font directory %s to be evicted, stat err=%v", dir1, err)
	}
	if _, err := os.Stat(dir2); err != nil {
		t.Fatalf("expected newest font directory %s to remain: %v", dir2, err)
	}
	if _, err := os.Stat(subPath); err != nil {
		t.Fatalf("expected active subtitle file %s to remain: %v", subPath, err)
	}

	// Create a stale .tmp staging directory older than staleBurnSubTmpAge and confirm eviction removes it.
	staleTmp := filepath.Join(cacheDir, "fonts-a99-r1-stale.tmp")
	if err := os.MkdirAll(staleTmp, 0o700); err != nil {
		t.Fatalf("mkdir staleTmp: %v", err)
	}
	oldMod := now.Add(-10 * time.Minute)
	_ = os.Chtimes(staleTmp, oldMod, oldMod)

	now = now.Add(time.Second)
	dir3, err := cache.MaterializeFonts(ctx, 3, 1, []BurnAttachmentInput{{
		Filename: "Font3.ttf",
		MimeType: "font/ttf",
		BlobKey:  font3Key,
	}}, subPath)
	if err != nil || dir3 == "" {
		t.Fatalf("MaterializeFonts(asset 3): dir=%q err=%v", dir3, err)
	}
	if _, err := os.Stat(dir2); !os.IsNotExist(err) {
		t.Fatalf("expected dir2 %s to be evicted, stat err=%v", dir2, err)
	}
	if _, err := os.Stat(staleTmp); !os.IsNotExist(err) {
		t.Fatalf("expected stale tmp dir %s to be cleaned up, stat err=%v", staleTmp, err)
	}
}

func TestBurnSubtitleCacheMaterializeFontsStagesOutsideGlobalLock(t *testing.T) {
	ctx := context.Background()
	store := blob.NewMemoryStore()

	subKey, _, err := store.Put(ctx, bytes.NewReader([]byte("[Script Info]\nTitle: LockTest\n")))
	if err != nil {
		t.Fatalf("blob.Put(sub): %v", err)
	}
	manifestBytes, _ := json.Marshal(subtitle.ASSFontAnalysis{ReferencedFonts: []string{"SharedFont"}})
	if err := blob.PutSidecar(ctx, store, subKey, blob.SidecarASSFonts, manifestBytes); err != nil {
		t.Fatalf("blob.PutSidecar: %v", err)
	}

	sub2Key, _, err := store.Put(ctx, bytes.NewReader([]byte("[Script Info]\nTitle: FastSub\n")))
	if err != nil {
		t.Fatalf("blob.Put(sub2): %v", err)
	}

	blocker := &blockingFontMaterializer{
		started: make(chan struct{}),
		release: make(chan struct{}),
		payload: bytes.Repeat([]byte{'F'}, 1024),
	}
	cache := NewBurnSubtitleCache(BurnSubtitleCacheConfig{
		DerivedBlobs: store,
		SharedFonts:  blocker,
		Dir:          t.TempDir(),
		MaxBytes:     1 << 20,
		MaxFiles:     16,
	})

	subPath, err := cache.MaterializeSubtitle(ctx, []BurnSubtitleInput{{Index: 1, Codec: "ass", BlobKey: subKey}}, 1)
	if err != nil {
		t.Fatalf("MaterializeSubtitle: %v", err)
	}

	var wg sync.WaitGroup
	wg.Add(1)
	var fontDir string
	var fontErr error
	go func() {
		defer wg.Done()
		fontDir, fontErr = cache.MaterializeFonts(ctx, 10, 1, nil, subPath)
	}()

	// Wait until MaterializeMatchedFonts is blocked inside font copying I/O.
	<-blocker.started

	// Concurrent MaterializeSubtitle MUST complete immediately without blocking on globalBurnSubMu!
	done := make(chan error, 1)
	go func() {
		_, merr := cache.MaterializeSubtitle(ctx, []BurnSubtitleInput{{Index: 2, Codec: "ass", BlobKey: sub2Key}}, 2)
		done <- merr
	}()

	select {
	case merr := <-done:
		if merr != nil {
			close(blocker.release)
			t.Fatalf("concurrent MaterializeSubtitle failed: %v", merr)
		}
	case <-time.After(2 * time.Second):
		close(blocker.release)
		t.Fatal("concurrent MaterializeSubtitle blocked on globalBurnSubMu while MaterializeMatchedFonts ran")
	}

	close(blocker.release)
	wg.Wait()
	if fontErr != nil || fontDir == "" {
		t.Fatalf("MaterializeFonts failed: dir=%q err=%v", fontDir, fontErr)
	}
	if _, err := os.Stat(filepath.Join(fontDir, "SharedFont.ttf")); err != nil {
		t.Fatalf("expected SharedFont.ttf in %s: %v", fontDir, err)
	}
}
