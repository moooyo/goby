package segcache

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestRingStoreSingleflightAndSpill(t *testing.T) {
	spill := t.TempDir()
	store, err := NewRingStore(1024, spill)
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}

	key := SegmentKey{AssetID: 1, MediaRevision: 2, ProfileHash: "1080p-8m", Track: "video", Index: 0}
	var calls atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, err := store.GetOrCompute(context.Background(), key, func(context.Context) ([]byte, error) {
				calls.Add(1)
				time.Sleep(15 * time.Millisecond)
				return bytes.Repeat([]byte{0x42}, 512), nil
			})
			if err != nil || len(got) != 512 {
				t.Errorf("GetOrCompute: len=%d err=%v", len(got), err)
			}
		}()
	}
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatalf("expected singleflight calls=1, got %d", calls.Load())
	}

	// Push additional segments to trigger NVMe spillover of key 0.
	for i := 1; i <= 3; i++ {
		k := SegmentKey{AssetID: 1, MediaRevision: 2, ProfileHash: "1080p-8m", Track: "video", Index: i}
		if err := store.Put(context.Background(), k, bytes.Repeat([]byte{byte(i)}, 512)); err != nil {
			t.Fatalf("Put %d: %v", i, err)
		}
	}
	st := store.Stats()
	if st.SpillFiles == 0 {
		t.Fatalf("expected spillover files > 0, stats=%+v", st)
	}
	// Spilled segment must still be readable.
	got, err := store.Get(context.Background(), key)
	if err != nil || len(got) != 512 || got[0] != 0x42 {
		t.Fatalf("spilled Get failed: len=%d err=%v", len(got), err)
	}
}

func TestRingStoreSingleflightCaller1CancelDoesNotAbortWaiter(t *testing.T) {
	store, err := NewRingStore(1<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	key := SegmentKey{AssetID: 10, MediaRevision: 1, ProfileHash: "1080p", Track: "video", Index: 3}

	started := make(chan struct{})
	release := make(chan struct{})
	var computeCanceled atomic.Bool

	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()

	err1Ch := make(chan error, 1)
	go func() {
		_, err := store.GetOrCompute(ctx1, key, func(cctx context.Context) ([]byte, error) {
			close(started)
			select {
			case <-cctx.Done():
				computeCanceled.Store(true)
				return nil, cctx.Err()
			case <-release:
				return []byte("segment-payload"), nil
			}
		})
		err1Ch <- err
	}()

	<-started

	// Caller 2 joins the same in-flight computation.
	type res struct {
		data []byte
		err  error
	}
	res2Ch := make(chan res, 1)
	go func() {
		data, err := store.GetOrCompute(context.Background(), key, func(context.Context) ([]byte, error) {
			t.Error("coalesced caller should not invoke compute")
			return nil, errors.New("unexpected compute")
		})
		res2Ch <- res{data: data, err: err}
	}()

	// Wait until Caller 2 has coalesced onto the flight.
	deadline := time.Now().Add(2 * time.Second)
	for store.Stats().Coalesced == 0 {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for caller 2 to coalesce")
		}
		time.Sleep(2 * time.Millisecond)
	}

	// Cancel Caller 1: it must return promptly while compute continues for Caller 2.
	cancel1()
	select {
	case err := <-err1Ch:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("caller 1 err = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("caller 1 blocked after context cancel")
	}

	// Give compute a brief window to observe any bogus cancellation, then release it.
	time.Sleep(15 * time.Millisecond)
	if computeCanceled.Load() {
		t.Fatal("compute context was canceled while caller 2 was still waiting")
	}
	close(release)

	select {
	case r := <-res2Ch:
		if r.err != nil || string(r.data) != "segment-payload" {
			t.Fatalf("caller 2 got (%q, %v), want (\"segment-payload\", nil)", string(r.data), r.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for caller 2")
	}
}

func TestRingStoreSingleflightAllWaitersCancelAbortsCompute(t *testing.T) {
	store, err := NewRingStore(1<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	key := SegmentKey{AssetID: 11, MediaRevision: 1, ProfileHash: "1080p", Track: "video", Index: 4}

	started := make(chan struct{})
	computeAborted := make(chan error, 1)

	ctx1, cancel1 := context.WithCancel(context.Background())
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel1()
	defer cancel2()

	err1Ch := make(chan error, 1)
	go func() {
		_, err := store.GetOrCompute(ctx1, key, func(cctx context.Context) ([]byte, error) {
			close(started)
			<-cctx.Done()
			computeAborted <- cctx.Err()
			return nil, cctx.Err()
		})
		err1Ch <- err
	}()
	<-started

	err2Ch := make(chan error, 1)
	go func() {
		_, err := store.GetOrCompute(ctx2, key, func(context.Context) ([]byte, error) {
			return nil, errors.New("unexpected compute")
		})
		err2Ch <- err
	}()

	deadline := time.Now().Add(2 * time.Second)
	for store.Stats().Coalesced == 0 {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for caller 2 to coalesce")
		}
		time.Sleep(2 * time.Millisecond)
	}

	// Cancel caller 1 first: compute must stay alive.
	cancel1()
	if err := <-err1Ch; !errors.Is(err, context.Canceled) {
		t.Fatalf("caller 1 err = %v, want context.Canceled", err)
	}
	select {
	case err := <-computeAborted:
		t.Fatalf("compute aborted early with caller 2 still waiting: %v", err)
	case <-time.After(20 * time.Millisecond):
	}

	// Cancel caller 2 (last waiter): compute context must now be canceled.
	cancel2()
	if err := <-err2Ch; !errors.Is(err, context.Canceled) {
		t.Fatalf("caller 2 err = %v, want context.Canceled", err)
	}
	select {
	case err := <-computeAborted:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("compute err = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("compute context was not canceled after all waiters canceled")
	}

	// A fresh caller after all waiters canceled must start a new flight and succeed.
	got, err := store.GetOrCompute(context.Background(), key, func(context.Context) ([]byte, error) {
		return []byte("fresh-segment"), nil
	})
	if err != nil || string(got) != "fresh-segment" {
		t.Fatalf("fresh GetOrCompute = (%q, %v), want (\"fresh-segment\", nil)", string(got), err)
	}
}

func TestRingStoreConcurrentSpillPutGetDeleteRace(t *testing.T) {
	spill := t.TempDir()
	store, err := NewRingStore(2048, spill)
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}

	ctx := context.Background()
	const workers = 8
	const iters = 60

	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			payload := bytes.Repeat([]byte{byte('a' + id)}, 512)
			for i := 0; i < iters; i++ {
				assetID := int64((id + i) % 4)
				key := SegmentKey{
					AssetID:       assetID,
					MediaRevision: 1,
					ProfileHash:   "720p",
					Track:         "video",
					Index:         i % 10,
				}
				if err := store.Put(ctx, key, payload); err != nil {
					t.Errorf("Put: %v", err)
				}
				if data, err := store.Get(ctx, key); err == nil && len(data) != 512 {
					t.Errorf("Get corrupted len=%d", len(data))
				}
				if i%12 == 0 {
					_ = store.DeletePrefix(ctx, assetID, 1)
				}
				_ = store.Stats()
			}
		}(w)
	}
	wg.Wait()

	// Delete all assets and verify cache & spill directory are clean.
	for a := int64(0); a < 4; a++ {
		if err := store.DeletePrefix(ctx, a, 1); err != nil {
			t.Fatalf("DeletePrefix(%d): %v", a, err)
		}
	}
	st := store.Stats()
	if st.Entries != 0 || st.UsedBytes != 0 || st.SpillFiles != 0 || st.SpillBytes != 0 {
		t.Fatalf("expected clean stats after DeletePrefix, got %+v", st)
	}
	entries, err := os.ReadDir(spill)
	if err != nil {
		t.Fatalf("ReadDir(spill): %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected 0 residual spill files, got %d", len(entries))
	}
}

func TestRingStoreByteBoundedSpillEviction(t *testing.T) {
	spill := t.TempDir()
	store, err := NewRingStoreWithConfig(Config{
		MaxBytes:        1200,
		SpillDir:        spill,
		MaxSpillBytes:   1500,
		MaxSpillEntries: 100,
	})
	if err != nil {
		t.Fatalf("NewRingStoreWithConfig: %v", err)
	}
	ctx := context.Background()

	// Insert 5 x 500B segments: 2 stay in RAM (1000B), 3 spill to disk (1500B).
	for i := 0; i < 5; i++ {
		k := SegmentKey{AssetID: 1, MediaRevision: 1, ProfileHash: "1080p", Track: "video", Index: i}
		if err := store.Put(ctx, k, bytes.Repeat([]byte{byte(i + 1)}, 500)); err != nil {
			t.Fatalf("Put %d: %v", i, err)
		}
	}
	st := store.Stats()
	if st.SpillFiles != 3 || st.SpillBytes != 1500 {
		t.Fatalf("after 5x500B puts: SpillFiles=%d SpillBytes=%d, want 3 / 1500", st.SpillFiles, st.SpillBytes)
	}

	// Insert a 1100B segment (evicts both 500B RAM entries -> spill evicts oldest to stay <= 1500B),
	// then insert another 1100B segment so the first 1100B segment spills and must evict MULTIPLE 500B spill files.
	big1 := SegmentKey{AssetID: 1, MediaRevision: 1, ProfileHash: "1080p", Track: "video", Index: 10}
	big2 := SegmentKey{AssetID: 1, MediaRevision: 1, ProfileHash: "1080p", Track: "video", Index: 11}
	if err := store.Put(ctx, big1, bytes.Repeat([]byte{0xAA}, 1100)); err != nil {
		t.Fatalf("Put big1: %v", err)
	}
	if err := store.Put(ctx, big2, bytes.Repeat([]byte{0xBB}, 1100)); err != nil {
		t.Fatalf("Put big2: %v", err)
	}

	st = store.Stats()
	if st.SpillBytes > 1500 {
		t.Fatalf("SpillBytes=%d exceeded MaxSpillBytes=1500", st.SpillBytes)
	}
	if st.SpillFiles != 1 || st.SpillBytes != 1100 {
		t.Fatalf("expected only big1 spilled (1 file / 1100B), got files=%d bytes=%d", st.SpillFiles, st.SpillBytes)
	}

	// Verify actual disk usage matches tracked SpillBytes.
	var diskFiles int
	var diskBytes int64
	dirEntries, err := os.ReadDir(spill)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	for _, de := range dirEntries {
		if strings.HasSuffix(de.Name(), ".seg") {
			info, statErr := de.Info()
			if statErr != nil {
				t.Fatalf("Info: %v", statErr)
			}
			diskFiles++
			diskBytes += info.Size()
		}
	}
	if int64(diskFiles) != st.SpillFiles || diskBytes != st.SpillBytes {
		t.Fatalf("disk (%d files, %d bytes) != stats (%d files, %d bytes)", diskFiles, diskBytes, st.SpillFiles, st.SpillBytes)
	}

	// big1 must be readable from spill; oldest small entries must be evicted.
	gotBig1, err := store.Get(ctx, big1)
	if err != nil || len(gotBig1) != 1100 || gotBig1[0] != 0xAA {
		t.Fatalf("Get(big1) = len=%d err=%v", len(gotBig1), err)
	}
	oldest := SegmentKey{AssetID: 1, MediaRevision: 1, ProfileHash: "1080p", Track: "video", Index: 0}
	if _, err := store.Get(ctx, oldest); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected oldest spilled key evicted, got err=%v", err)
	}

	// Verify MaxSpillEntries safety cap is also enforced.
	spill2 := t.TempDir()
	entryCapStore, err := NewRingStoreWithConfig(Config{
		MaxBytes:        200,
		SpillDir:        spill2,
		MaxSpillBytes:   1 << 20,
		MaxSpillEntries: 2,
	})
	if err != nil {
		t.Fatalf("NewRingStoreWithConfig entryCap: %v", err)
	}
	for i := 0; i < 6; i++ {
		k := SegmentKey{AssetID: 2, MediaRevision: 1, ProfileHash: "720p", Track: "video", Index: i}
		if err := entryCapStore.Put(ctx, k, bytes.Repeat([]byte{byte(i + 1)}, 150)); err != nil {
			t.Fatalf("Put entryCap %d: %v", i, err)
		}
	}
	stCap := entryCapStore.Stats()
	if stCap.SpillFiles > 2 {
		t.Fatalf("SpillFiles=%d exceeded MaxSpillEntries=2", stCap.SpillFiles)
	}
}

func TestRingStoreMissingAndCorruptedSpillFileCountsMissAndPrunesEntry(t *testing.T) {
	spill := t.TempDir()
	store, err := NewRingStoreWithConfig(Config{
		MaxBytes:      512,
		SpillDir:      spill,
		MaxSpillBytes: 4096,
	})
	if err != nil {
		t.Fatalf("NewRingStoreWithConfig: %v", err)
	}
	ctx := context.Background()

	k0 := SegmentKey{AssetID: 7, MediaRevision: 1, ProfileHash: "1080p", Track: "video", Index: 0}
	k1 := SegmentKey{AssetID: 7, MediaRevision: 1, ProfileHash: "1080p", Track: "video", Index: 1}
	k2 := SegmentKey{AssetID: 7, MediaRevision: 1, ProfileHash: "1080p", Track: "video", Index: 2}
	for _, k := range []SegmentKey{k0, k1, k2} {
		if err := store.Put(ctx, k, bytes.Repeat([]byte{byte(k.Index + 1)}, 400)); err != nil {
			t.Fatalf("Put %s: %v", k.String(), err)
		}
	}

	stBefore := store.Stats()
	if stBefore.SpillFiles != 2 || stBefore.SpillBytes != 800 {
		t.Fatalf("expected 2 spilled files (800B), got %+v", stBefore)
	}

	// Remove one spill file directly and truncate the other to 0 bytes.
	entries, err := os.ReadDir(spill)
	if err != nil || len(entries) != 2 {
		t.Fatalf("expected 2 spill files on disk, got %d err=%v", len(entries), err)
	}
	if err := os.Remove(filepath.Join(spill, entries[0].Name())); err != nil {
		t.Fatalf("remove spill file: %v", err)
	}
	if err := os.WriteFile(filepath.Join(spill, entries[1].Name()), nil, 0o600); err != nil {
		t.Fatalf("truncate spill file: %v", err)
	}

	hitsBefore := stBefore.Hits
	missesBefore := stBefore.Misses

	if _, err := store.Get(ctx, k0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get(k0) = %v, want ErrNotFound", err)
	}
	if _, err := store.Get(ctx, k1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get(k1) = %v, want ErrNotFound", err)
	}

	stAfter := store.Stats()
	if stAfter.Hits != hitsBefore {
		t.Fatalf("Hits incremented on missing/corrupted spill read: before=%d after=%d", hitsBefore, stAfter.Hits)
	}
	if stAfter.Misses != missesBefore+2 {
		t.Fatalf("Misses = %d, want %d", stAfter.Misses, missesBefore+2)
	}
	if stAfter.SpillFiles != 0 || stAfter.SpillBytes != 0 {
		t.Fatalf("stale spilled entries not pruned: %+v", stAfter)
	}
	if stAfter.Entries != 1 {
		t.Fatalf("expected only in-RAM k2 remaining (Entries=1), got %+v", stAfter)
	}
}

func TestRingStoreStartupSweepsOrphanSegFiles(t *testing.T) {
	spill := t.TempDir()
	orphan1 := filepath.Join(spill, "deadbeef_1.seg")
	orphan2 := filepath.Join(spill, "cafebabe_2.seg")
	unrelatedFile := filepath.Join(spill, "README.txt")
	unrelatedDir := filepath.Join(spill, "nested.seg")

	if err := os.WriteFile(orphan1, []byte("stale-1"), 0o600); err != nil {
		t.Fatalf("write orphan1: %v", err)
	}
	if err := os.WriteFile(orphan2, []byte("stale-2"), 0o600); err != nil {
		t.Fatalf("write orphan2: %v", err)
	}
	if err := os.WriteFile(unrelatedFile, []byte("keep"), 0o600); err != nil {
		t.Fatalf("write unrelated: %v", err)
	}
	if err := os.Mkdir(unrelatedDir, 0o700); err != nil {
		t.Fatalf("mkdir unrelatedDir: %v", err)
	}

	if _, err := NewRingStore(1024, spill); err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}

	if _, err := os.Stat(orphan1); !os.IsNotExist(err) {
		t.Fatalf("expected orphan1.seg removed on startup, stat err=%v", err)
	}
	if _, err := os.Stat(orphan2); !os.IsNotExist(err) {
		t.Fatalf("expected orphan2.seg removed on startup, stat err=%v", err)
	}
	if _, err := os.Stat(unrelatedFile); err != nil {
		t.Fatalf("unrelated file should be preserved, stat err=%v", err)
	}
	if info, err := os.Stat(unrelatedDir); err != nil || !info.IsDir() {
		t.Fatalf("unrelated directory should be preserved, info=%v err=%v", info, err)
	}
}
