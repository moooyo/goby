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

	// Create a stale .tmp staging directory older than staleBurnSubTmpAge.
	// An eviction occurring within staleBurnSubTmpAge of lastTmpSweep must NOT
	// trigger an unnecessary ReadDir tmp sweep; once staleBurnSubTmpAge elapses,
	// the next eviction sweeps it.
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
	if _, err := os.Stat(staleTmp); err != nil {
		t.Fatalf("expected stale tmp sweep to stay throttled within staleBurnSubTmpAge, stat err=%v", err)
	}

	// Advance past staleBurnSubTmpAge and confirm the next eviction cleans staleTmp.
	font4Key := putBlob(bytes.Repeat([]byte{'D'}, 4000))
	now = now.Add(staleBurnSubTmpAge)
	dir4, err := cache.MaterializeFonts(ctx, 4, 1, []BurnAttachmentInput{{
		Filename: "Font4.ttf",
		MimeType: "font/ttf",
		BlobKey:  font4Key,
	}}, subPath)
	if err != nil || dir4 == "" {
		t.Fatalf("MaterializeFonts(asset 4): dir=%q err=%v", dir4, err)
	}
	if _, err := os.Stat(staleTmp); !os.IsNotExist(err) {
		t.Fatalf("expected stale tmp dir %s to be cleaned up after staleBurnSubTmpAge, stat err=%v", staleTmp, err)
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

func TestBurnSubtitleCacheActiveLeaseProtectsInUseFilesFromEviction(t *testing.T) {
	if defaultBurnSubFontMaxBytes < 128<<20 {
		t.Fatalf("defaultBurnSubFontMaxBytes = %d, want >= %d (128 MiB)", defaultBurnSubFontMaxBytes, 128<<20)
	}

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

	sub1Key := putBlob(bytes.Repeat([]byte("A"), 2000))
	sub2Key := putBlob(bytes.Repeat([]byte("B"), 2000))
	font1Key := putBlob(bytes.Repeat([]byte("1"), 4000))
	font2Key := putBlob(bytes.Repeat([]byte("2"), 4000))
	font3Key := putBlob(bytes.Repeat([]byte("3"), 4000))

	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	cache := NewBurnSubtitleCache(BurnSubtitleCacheConfig{
		DerivedBlobs: store,
		Dir:          t.TempDir(),
		MaxBytes:     5000, // tighter than 2 font dirs + 2 subtitles combined
		MaxFiles:     2,
		Now:          func() time.Time { return now },
	})

	// Worker 1 acquires active leases on sub1 + fonts for asset 1.
	sub1Path, relSub1, err := cache.AcquireSubtitle(ctx, []BurnSubtitleInput{{Index: 1, Codec: "ass", BlobKey: sub1Key}}, 1)
	if err != nil || sub1Path == "" {
		t.Fatalf("AcquireSubtitle(1): path=%q err=%v", sub1Path, err)
	}
	now = now.Add(time.Second)
	dir1, relDir1, err := cache.AcquireFonts(ctx, 1, 1, []BurnAttachmentInput{{Filename: "F1.ttf", MimeType: "font/ttf", BlobKey: font1Key}}, sub1Path)
	if err != nil || dir1 == "" {
		relSub1()
		t.Fatalf("AcquireFonts(1): dir=%q err=%v", dir1, err)
	}

	// Worker 2 materializes sub2 + fonts for asset 2 (exceeding both MaxBytes and MaxFiles).
	now = now.Add(time.Second)
	sub2Path, err := cache.MaterializeSubtitle(ctx, []BurnSubtitleInput{{Index: 2, Codec: "ass", BlobKey: sub2Key}}, 2)
	if err != nil || sub2Path == "" {
		relDir1()
		relSub1()
		t.Fatalf("MaterializeSubtitle(2): %v", err)
	}
	now = now.Add(time.Second)
	dir2, err := cache.MaterializeFonts(ctx, 2, 1, []BurnAttachmentInput{{Filename: "F2.ttf", MimeType: "font/ttf", BlobKey: font2Key}}, sub2Path)
	if err != nil || dir2 == "" {
		relDir1()
		relSub1()
		t.Fatalf("MaterializeFonts(2): %v", err)
	}

	// Active worker 1 files MUST NOT have been evicted!
	if _, err := os.Stat(sub1Path); err != nil {
		t.Fatalf("pinned active subtitle %s was evicted while worker still running: %v", sub1Path, err)
	}
	if _, err := os.Stat(filepath.Join(dir1, "F1.ttf")); err != nil {
		t.Fatalf("pinned active font dir %s was evicted while worker still running: %v", dir1, err)
	}

	// Release worker 1 leases, then materialize asset 3 -> oldest unpinned asset 1 files are now evicted cleanly.
	relDir1()
	relSub1()
	now = now.Add(time.Second)
	if _, err := cache.MaterializeFonts(ctx, 3, 1, []BurnAttachmentInput{{Filename: "F3.ttf", MimeType: "font/ttf", BlobKey: font3Key}}, sub2Path); err != nil {
		t.Fatalf("MaterializeFonts(3): %v", err)
	}
	if _, err := os.Stat(dir1); !os.IsNotExist(err) {
		t.Fatalf("expected released font dir %s to be evicted, stat err=%v", dir1, err)
	}
	if _, err := os.Stat(sub1Path); !os.IsNotExist(err) {
		t.Fatalf("expected released subtitle %s to be evicted, stat err=%v", sub1Path, err)
	}
}

func TestBurnSubtitleCacheIncrementalMemoryByteAccounting(t *testing.T) {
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

	subRaw := bytes.Repeat([]byte("S"), 1000)
	f1Raw := bytes.Repeat([]byte("1"), 3000)
	f2Raw := bytes.Repeat([]byte("2"), 3500)
	subKey := putBlob(subRaw)
	f1Key := putBlob(f1Raw)
	f2Key := putBlob(f2Raw)

	now := time.Date(2026, 12, 24, 15, 0, 0, 0, time.UTC)
	cacheDir := t.TempDir()
	cache := NewBurnSubtitleCache(BurnSubtitleCacheConfig{
		DerivedBlobs: store,
		Dir:          cacheDir,
		MaxBytes:     5000,
		MaxFiles:     8,
		Now:          func() time.Time { return now },
	})

	subPath, err := cache.MaterializeSubtitle(ctx, []BurnSubtitleInput{{Index: 1, Codec: "ass", BlobKey: subKey}}, 1)
	if err != nil || subPath == "" {
		t.Fatalf("MaterializeSubtitle: %v", err)
	}
	now = now.Add(time.Second)
	dir1, err := cache.MaterializeFonts(ctx, 1, 1, []BurnAttachmentInput{{Filename: "F1.ttf", MimeType: "font/ttf", BlobKey: f1Key}}, subPath)
	if err != nil || dir1 == "" {
		t.Fatalf("MaterializeFonts(1): %v", err)
	}

	globalBurnSubMu.Lock()
	st := globalBurnSubDirs[filepath.Clean(cacheDir)]
	gotBytes := st.totalBytes
	gotEntries := len(st.entries)
	globalBurnSubMu.Unlock()
	if gotBytes != 4000 || gotEntries != 2 {
		t.Fatalf("tracked state before eviction = (%d bytes, %d entries), want (4000, 2)", gotBytes, gotEntries)
	}

	// Adding dir2 (3500 bytes) brings total to 7500 > 5000 -> evicts dir1 (3000) -> remaining = 4500 bytes, 2 entries.
	now = now.Add(time.Second)
	if _, err := cache.MaterializeFonts(ctx, 2, 1, []BurnAttachmentInput{{Filename: "F2.ttf", MimeType: "font/ttf", BlobKey: f2Key}}, subPath); err != nil {
		t.Fatalf("MaterializeFonts(2): %v", err)
	}

	globalBurnSubMu.Lock()
	gotBytes = st.totalBytes
	gotEntries = len(st.entries)
	globalBurnSubMu.Unlock()
	if gotBytes != 4500 || gotEntries != 2 {
		t.Fatalf("tracked state after eviction = (%d bytes, %d entries), want (4500, 2)", gotBytes, gotEntries)
	}
}

type countingSharedFonts struct {
	mu           sync.Mutex
	calls        int
	expectedFile string
	content      []byte
}

func (m *countingSharedFonts) Count() int { return 1 }

func (m *countingSharedFonts) MatchedFontFilenames(_ []string, _ int64) []string {
	return []string{m.expectedFile}
}

func (m *countingSharedFonts) MaterializeMatchedFonts(destDir string, _ []string, _ int64) (int, error) {
	m.mu.Lock()
	m.calls++
	m.mu.Unlock()
	if err := os.WriteFile(filepath.Join(destDir, m.expectedFile), m.content, 0o600); err != nil {
		return 0, err
	}
	return 1, nil
}

func TestBurnSubtitleCacheWarmSharedFontsHitSkipsStaging(t *testing.T) {
	ctx := context.Background()
	store := blob.NewMemoryStore()
	subKey, _, err := store.Put(ctx, bytes.NewReader([]byte("[Script Info]\nTitle: warm\n")))
	if err != nil {
		t.Fatalf("blob.Put: %v", err)
	}
	sidecar, _ := json.Marshal(subtitle.ASSFontAnalysis{ReferencedFonts: []string{"Noto Sans CJK"}})
	if err := blob.PutSidecar(ctx, store, subKey, blob.SidecarASSFonts, sidecar); err != nil {
		t.Fatalf("PutSidecar: %v", err)
	}

	shared := &countingSharedFonts{
		expectedFile: "shared-cjk.ttc",
		content:      bytes.Repeat([]byte("F"), 4096),
	}
	cache := NewBurnSubtitleCache(BurnSubtitleCacheConfig{
		DerivedBlobs: store,
		SharedFonts:  shared,
		Dir:          t.TempDir(),
	})

	subPath, err := cache.MaterializeSubtitle(ctx, []BurnSubtitleInput{{Index: 1, Codec: "ass", BlobKey: subKey}}, 1)
	if err != nil {
		t.Fatalf("MaterializeSubtitle: %v", err)
	}

	// First call: cold miss -> materializes once.
	dir1, err := cache.MaterializeFonts(ctx, 77, 1, nil, subPath)
	if err != nil || dir1 == "" {
		t.Fatalf("cold MaterializeFonts: dir=%q err=%v", dir1, err)
	}
	if shared.calls != 1 {
		t.Fatalf("cold MaterializeMatchedFonts calls = %d, want 1", shared.calls)
	}

	// Second call (e.g. seek): warm hit -> MUST NOT invoke MaterializeMatchedFonts!
	dir2, rel2, err := cache.AcquireFonts(ctx, 77, 1, nil, subPath)
	if err != nil || dir2 != dir1 {
		t.Fatalf("warm AcquireFonts: dir=%q err=%v, want %q", dir2, err, dir1)
	}
	rel2()
	if shared.calls != 1 {
		t.Fatalf("warm hit invoked MaterializeMatchedFonts again (calls=%d, want 1)", shared.calls)
	}
}

func TestBurnSubtitleCachePinsExistingFontsDirDuringMissingFontStaging(t *testing.T) {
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

	subKey := putBlob([]byte("[Script Info]\nTitle: StagePinTest\n"))
	sidecar, _ := json.Marshal(subtitle.ASSFontAnalysis{ReferencedFonts: []string{"SharedFont"}})
	if err := blob.PutSidecar(ctx, store, subKey, blob.SidecarASSFonts, sidecar); err != nil {
		t.Fatalf("PutSidecar: %v", err)
	}
	font1Key := putBlob(bytes.Repeat([]byte("1"), 3000))
	font2Key := putBlob(bytes.Repeat([]byte("2"), 4500))

	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	var nowMu sync.Mutex
	nowFn := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}
	advanceNow := func() {
		nowMu.Lock()
		now = now.Add(time.Second)
		nowMu.Unlock()
	}

	cacheDir := t.TempDir()
	// Step 1: Materialize Font1.ttf for asset 1 WITHOUT shared fonts so fonts-a1-r1 exists.
	initCache := NewBurnSubtitleCache(BurnSubtitleCacheConfig{
		DerivedBlobs: store,
		Dir:          cacheDir,
		MaxBytes:     5000,
		MaxFiles:     10,
		Now:          nowFn,
	})
	subPath, err := initCache.MaterializeSubtitle(ctx, []BurnSubtitleInput{{Index: 1, Codec: "ass", BlobKey: subKey}}, 1)
	if err != nil {
		t.Fatalf("MaterializeSubtitle: %v", err)
	}
	advanceNow()
	dir1, err := initCache.MaterializeFonts(ctx, 1, 1, []BurnAttachmentInput{{
		Filename: "Font1.ttf", MimeType: "font/ttf", BlobKey: font1Key,
	}}, subPath)
	if err != nil || dir1 == "" {
		t.Fatalf("initial MaterializeFonts(asset 1): dir=%q err=%v", dir1, err)
	}

	// Step 2: Now call MaterializeFonts for asset 1 with a blocking SharedFonts
	// materializer so existingCount == 1 (Font1.ttf present) while SharedFont.ttf is staged outside lock.
	blocker := &blockingFontMaterializer{
		started: make(chan struct{}),
		release: make(chan struct{}),
		payload: bytes.Repeat([]byte("S"), 1024),
	}
	cache := NewBurnSubtitleCache(BurnSubtitleCacheConfig{
		DerivedBlobs: store,
		SharedFonts:  blocker,
		Dir:          cacheDir,
		MaxBytes:     5000, // tighter than dir1 + dir2 combined -> forces eviction!
		MaxFiles:     10,
		Now:          nowFn,
	})

	stageDone := make(chan struct {
		dir string
		err error
	}, 1)
	go func() {
		d, merr := cache.MaterializeFonts(ctx, 1, 1, []BurnAttachmentInput{{
			Filename: "Font1.ttf", MimeType: "font/ttf", BlobKey: font1Key,
		}}, subPath)
		stageDone <- struct {
			dir string
			err error
		}{d, merr}
	}()

	// Wait until asset 1 has unlocked globalBurnSubMu and is staging SharedFont.ttf.
	<-blocker.started

	// Trigger concurrent eviction from asset 2 exceeding MaxBytes=5000 on the same cacheDir.
	advanceNow()
	if _, err := initCache.MaterializeFonts(ctx, 2, 1, []BurnAttachmentInput{{
		Filename: "Font2.ttf", MimeType: "font/ttf", BlobKey: font2Key,
	}}, subPath); err != nil {
		close(blocker.release)
		t.Fatalf("concurrent MaterializeFonts(asset 2): %v", err)
	}

	// Asset 1's existing Font1.ttf MUST NOT have been evicted while staging!
	if _, err := os.Stat(filepath.Join(dir1, "Font1.ttf")); err != nil {
		close(blocker.release)
		t.Fatalf("existing Font1.ttf in %s was evicted during concurrent staging: %v", dir1, err)
	}

	// Unblock staging and verify both Font1.ttf and SharedFont.ttf are present and pin count returns to 0.
	advanceNow()
	close(blocker.release)
	res := <-stageDone
	if res.err != nil || res.dir != dir1 {
		t.Fatalf("MaterializeFonts(asset 1 with shared): dir=%q err=%v", res.dir, res.err)
	}
	if _, err := os.Stat(filepath.Join(dir1, "Font1.ttf")); err != nil {
		t.Fatalf("Font1.ttf missing after commit: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir1, "SharedFont.ttf")); err != nil {
		t.Fatalf("SharedFont.ttf missing after commit: %v", err)
	}

	globalBurnSubMu.Lock()
	remainingPins := globalBurnSubPins[filepath.Clean(dir1)]
	globalBurnSubMu.Unlock()
	if remainingPins != 0 {
		t.Fatalf("temporary staging pin leaked on %s: pins=%d, want 0", dir1, remainingPins)
	}
}

func TestBurnSubtitleCacheWarmHitSkipsChtimesAndUpdatesMemoryLRU(t *testing.T) {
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

	subKey := putBlob([]byte("[Script Info]\nTitle: WarmHit\n"))
	font1Key := putBlob(bytes.Repeat([]byte{'1'}, 3000))
	font2Key := putBlob(bytes.Repeat([]byte{'2'}, 3000))
	font3Key := putBlob(bytes.Repeat([]byte{'3'}, 3000))

	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	cache := NewBurnSubtitleCache(BurnSubtitleCacheConfig{
		DerivedBlobs: store,
		Dir:          t.TempDir(),
		MaxBytes:     6500, // fits subtitle + 2 font directories
		MaxFiles:     10,
		Now:          func() time.Time { return now },
	})

	subPath, err := cache.MaterializeSubtitle(ctx, []BurnSubtitleInput{{Index: 1, Codec: "ass", BlobKey: subKey}}, 1)
	if err != nil {
		t.Fatalf("MaterializeSubtitle: %v", err)
	}
	now = now.Add(time.Minute)
	dir1, err := cache.MaterializeFonts(ctx, 1, 1, []BurnAttachmentInput{{Filename: "F1.ttf", MimeType: "font/ttf", BlobKey: font1Key}}, subPath)
	if err != nil {
		t.Fatalf("MaterializeFonts(1): %v", err)
	}
	now = now.Add(time.Minute)
	dir2, err := cache.MaterializeFonts(ctx, 2, 1, []BurnAttachmentInput{{Filename: "F2.ttf", MimeType: "font/ttf", BlobKey: font2Key}}, subPath)
	if err != nil {
		t.Fatalf("MaterializeFonts(2): %v", err)
	}

	subInfoBefore, err := os.Stat(subPath)
	if err != nil {
		t.Fatalf("stat subPath: %v", err)
	}
	dir1InfoBefore, err := os.Stat(dir1)
	if err != nil {
		t.Fatalf("stat dir1: %v", err)
	}

	// Warm hits after advancing the clock must NOT mutate on-disk mtimes, while
	// still refreshing in-memory LRU timestamps so dir1 outlives untouched dir2.
	now = now.Add(10 * time.Minute)
	if _, err := cache.MaterializeSubtitle(ctx, []BurnSubtitleInput{{Index: 1, Codec: "ass", BlobKey: subKey}}, 1); err != nil {
		t.Fatalf("warm MaterializeSubtitle: %v", err)
	}
	if _, err := cache.MaterializeFonts(ctx, 1, 1, []BurnAttachmentInput{{Filename: "F1.ttf", MimeType: "font/ttf", BlobKey: font1Key}}, subPath); err != nil {
		t.Fatalf("warm MaterializeFonts(1): %v", err)
	}

	subInfoAfter, err := os.Stat(subPath)
	if err != nil {
		t.Fatalf("stat subPath after warm hit: %v", err)
	}
	if !subInfoAfter.ModTime().Equal(subInfoBefore.ModTime()) {
		t.Fatalf("warm subtitle hit mutated on-disk ModTime: %v -> %v", subInfoBefore.ModTime(), subInfoAfter.ModTime())
	}
	dir1InfoAfter, err := os.Stat(dir1)
	if err != nil {
		t.Fatalf("stat dir1 after warm hit: %v", err)
	}
	if !dir1InfoAfter.ModTime().Equal(dir1InfoBefore.ModTime()) {
		t.Fatalf("warm font hit mutated on-disk ModTime: %v -> %v", dir1InfoBefore.ModTime(), dir1InfoAfter.ModTime())
	}

	// Inserting dir3 exceeds MaxBytes -> untouched dir2 must be evicted, warm dir1 preserved.
	now = now.Add(time.Minute)
	if _, err := cache.MaterializeFonts(ctx, 3, 1, []BurnAttachmentInput{{Filename: "F3.ttf", MimeType: "font/ttf", BlobKey: font3Key}}, subPath); err != nil {
		t.Fatalf("MaterializeFonts(3): %v", err)
	}
	if _, err := os.Stat(dir1); err != nil {
		t.Fatalf("expected warm dir1 to survive LRU eviction: %v", err)
	}
	if _, err := os.Stat(dir2); !os.IsNotExist(err) {
		t.Fatalf("expected untouched dir2 to be evicted, stat err=%v", err)
	}
}
