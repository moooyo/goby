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
	defer func() { _ = store.Close() }()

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
	if err := store.WaitSpills(context.Background()); err != nil {
		t.Fatalf("WaitSpills: %v", err)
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
	defer func() { _ = store.Close() }()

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
	defer func() { _ = store.Close() }()
	ctx := context.Background()

	// Insert 5 x 500B segments: 2 stay in RAM (1000B), 3 spill to disk (1500B).
	for i := 0; i < 5; i++ {
		k := SegmentKey{AssetID: 1, MediaRevision: 1, ProfileHash: "1080p", Track: "video", Index: i}
		if err := store.Put(ctx, k, bytes.Repeat([]byte{byte(i + 1)}, 500)); err != nil {
			t.Fatalf("Put %d: %v", i, err)
		}
	}
	if err := store.WaitSpills(ctx); err != nil {
		t.Fatalf("WaitSpills: %v", err)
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
	if err := store.WaitSpills(ctx); err != nil {
		t.Fatalf("WaitSpills big: %v", err)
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
	defer func() { _ = entryCapStore.Close() }()
	for i := 0; i < 6; i++ {
		k := SegmentKey{AssetID: 2, MediaRevision: 1, ProfileHash: "720p", Track: "video", Index: i}
		if err := entryCapStore.Put(ctx, k, bytes.Repeat([]byte{byte(i + 1)}, 150)); err != nil {
			t.Fatalf("Put entryCap %d: %v", i, err)
		}
	}
	if err := entryCapStore.WaitSpills(ctx); err != nil {
		t.Fatalf("WaitSpills entryCap: %v", err)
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
	defer func() { _ = store.Close() }()
	ctx := context.Background()

	k0 := SegmentKey{AssetID: 7, MediaRevision: 1, ProfileHash: "1080p", Track: "video", Index: 0}
	k1 := SegmentKey{AssetID: 7, MediaRevision: 1, ProfileHash: "1080p", Track: "video", Index: 1}
	k2 := SegmentKey{AssetID: 7, MediaRevision: 1, ProfileHash: "1080p", Track: "video", Index: 2}
	for _, k := range []SegmentKey{k0, k1, k2} {
		if err := store.Put(ctx, k, bytes.Repeat([]byte{byte(k.Index + 1)}, 400)); err != nil {
			t.Fatalf("Put %s: %v", k.String(), err)
		}
	}
	if err := store.WaitSpills(ctx); err != nil {
		t.Fatalf("WaitSpills: %v", err)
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

func TestRingStoreNodeIDSpillIsolation(t *testing.T) {
	sharedParent := t.TempDir()
	ctx := context.Background()

	storeA, err := NewRingStoreWithConfig(Config{
		MaxBytes:      512,
		SpillDir:      sharedParent,
		NodeID:        "goby-replica-1",
		MaxSpillBytes: 4096,
	})
	if err != nil {
		t.Fatalf("NewRingStoreWithConfig node A: %v", err)
	}
	defer func() { _ = storeA.Close() }()

	k0 := SegmentKey{AssetID: 10, MediaRevision: 1, ProfileHash: "1080p", Track: "video", Index: 0}
	k1 := SegmentKey{AssetID: 10, MediaRevision: 1, ProfileHash: "1080p", Track: "video", Index: 1}
	payloadA0 := bytes.Repeat([]byte{0xAA}, 400)
	payloadA1 := bytes.Repeat([]byte{0xAB}, 400)

	if err := storeA.Put(ctx, k0, payloadA0); err != nil {
		t.Fatalf("storeA Put k0: %v", err)
	}
	if err := storeA.Put(ctx, k1, payloadA1); err != nil {
		t.Fatalf("storeA Put k1: %v", err)
	}
	if err := storeA.WaitSpills(ctx); err != nil {
		t.Fatalf("storeA WaitSpills: %v", err)
	}
	if st := storeA.Stats(); st.SpillFiles != 1 {
		t.Fatalf("expected storeA SpillFiles=1, got %+v", st)
	}

	// Second replica starts up pointing at the SAME parent SpillDir with a different NodeID.
	// Its startup orphan sweep MUST NOT wipe node A's *.seg files, and identical SegmentKeys
	// must never collide on disk.
	storeB, err := NewRingStoreWithConfig(Config{
		MaxBytes:      512,
		SpillDir:      sharedParent,
		NodeID:        "goby-replica-2",
		MaxSpillBytes: 4096,
	})
	if err != nil {
		t.Fatalf("NewRingStoreWithConfig node B: %v", err)
	}
	defer func() { _ = storeB.Close() }()

	payloadB0 := bytes.Repeat([]byte{0xBB}, 400)
	payloadB1 := bytes.Repeat([]byte{0xBC}, 400)
	if err := storeB.Put(ctx, k0, payloadB0); err != nil {
		t.Fatalf("storeB Put k0: %v", err)
	}
	if err := storeB.Put(ctx, k1, payloadB1); err != nil {
		t.Fatalf("storeB Put k1: %v", err)
	}
	if err := storeB.WaitSpills(ctx); err != nil {
		t.Fatalf("storeB WaitSpills: %v", err)
	}

	// Both replicas must read back their own intact spilled segments.
	gotA0, err := storeA.Get(ctx, k0)
	if err != nil || !bytes.Equal(gotA0, payloadA0) {
		t.Fatalf("storeA Get(k0) after storeB startup/spill failed: err=%v len=%d", err, len(gotA0))
	}
	gotB0, err := storeB.Get(ctx, k0)
	if err != nil || !bytes.Equal(gotB0, payloadB0) {
		t.Fatalf("storeB Get(k0) failed: err=%v len=%d", err, len(gotB0))
	}

	// Restarting node A sweeps only goby-replica-1 and preserves goby-replica-2's files.
	if _, err := NewRingStoreWithConfig(Config{
		MaxBytes:      512,
		SpillDir:      sharedParent,
		NodeID:        "goby-replica-1",
		MaxSpillBytes: 4096,
	}); err != nil {
		t.Fatalf("restart node A: %v", err)
	}
	gotB0After, err := storeB.Get(ctx, k0)
	if err != nil || !bytes.Equal(gotB0After, payloadB0) {
		t.Fatalf("storeB Get(k0) after node A restart failed: err=%v len=%d", err, len(gotB0After))
	}

	// Path-traversal NodeIDs must remain confined under sharedParent.
	storeWeird, err := NewRingStoreWithConfig(Config{
		MaxBytes:      512,
		SpillDir:      sharedParent,
		NodeID:        "../../etc/evil",
		MaxSpillBytes: 4096,
	})
	if err != nil {
		t.Fatalf("NewRingStoreWithConfig traversal NodeID: %v", err)
	}
	rel, err := filepath.Rel(sharedParent, storeWeird.spillDir)
	if err != nil || strings.HasPrefix(rel, "..") || strings.Contains(rel, string(filepath.Separator)) {
		t.Fatalf("traversal NodeID escaped parent dir: parent=%q spillDir=%q rel=%q err=%v", sharedParent, storeWeird.spillDir, rel, err)
	}
}

func TestRingStoreStateSpillingServesRAMHits(t *testing.T) {
	spill := t.TempDir()
	store, err := NewRingStoreWithConfig(Config{
		MaxBytes:      512,
		SpillDir:      spill,
		NodeID:        "node-spilling",
		MaxSpillBytes: 4096,
	})
	if err != nil {
		t.Fatalf("NewRingStoreWithConfig: %v", err)
	}
	defer func() { _ = store.Close() }()
	ctx := context.Background()

	k0 := SegmentKey{AssetID: 55, MediaRevision: 1, ProfileHash: "1080p", Track: "video", Index: 0}
	payload0 := bytes.Repeat([]byte{0x5A}, 400)

	if err := store.Put(ctx, k0, payload0); err != nil {
		t.Fatalf("Put k0: %v", err)
	}

	// Simulate the exact in-flight window while k0 is transitioning to disk
	// before processSpillTask completes.
	shIdx := ringShardIndex(k0)
	sh := &store.shards[shIdx]
	sh.mu.Lock()
	entry0 := sh.items[k0]
	if entry0 == nil || entry0.state != stateInRAM {
		sh.mu.Unlock()
		t.Fatalf("expected k0 in stateInRAM, got %+v", entry0)
	}
	sh.removeRAMLocked(entry0)
	sh.updateOldestTouchLocked()
	store.usedBytes.Add(-entry0.size)
	entry0.state = stateSpilling
	task := spillTask{
		key:      entry0.key,
		prefix:   prefixKey{assetID: entry0.assetID, mediaRevision: entry0.mediaRev},
		shardIdx: shIdx,
		entry:    entry0,
		gen:      entry0.gen,
		path:     store.spillFilePath(entry0.key, entry0.gen),
		data:     entry0.data,
		size:     entry0.size,
	}
	sh.mu.Unlock()

	// Get while k0 is in stateSpilling MUST serve the segment from RAM as a cache hit.
	got, err := store.Get(ctx, k0)
	if err != nil {
		t.Fatalf("Get(k0) while stateSpilling returned error: %v", err)
	}
	if !bytes.Equal(got, payload0) {
		t.Fatalf("Get(k0) while stateSpilling returned wrong bytes")
	}
	stDuring := store.Stats()
	if stDuring.Hits != 1 || stDuring.Misses != 0 {
		t.Fatalf("expected Hits=1 Misses=0 during stateSpilling, got %+v", stDuring)
	}

	// Complete the spill: entry transitions to stateSpilled, RAM slice is released,
	// and subsequent Get serves from disk.
	store.processSpillTask(task)

	sh.mu.Lock()
	if entry0.state != stateSpilled || entry0.data != nil {
		sh.mu.Unlock()
		t.Fatalf("expected k0 transitioned to stateSpilled with nil RAM data, got state=%v dataLen=%d", entry0.state, len(entry0.data))
	}
	sh.mu.Unlock()

	if _, hit := GetResident(store, k0); hit || store.Stats().Misses != 0 || store.Stats().Hits != 1 {
		t.Fatal("resident probe read spilled data or changed hit statistics")
	}
	gotAfter, err := store.Get(ctx, k0)
	if err != nil || !bytes.Equal(gotAfter, payload0) {
		t.Fatalf("Get(k0) after processSpillTask failed: err=%v len=%d", err, len(gotAfter))
	}
}

func TestRingStore64ShardZeroCopyImmutableAndConcurrentRace(t *testing.T) {
	store, err := NewRingStore(16<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	defer func() { _ = store.Close() }()

	ctx := context.Background()
	key := SegmentKey{AssetID: 99, MediaRevision: 1, ProfileHash: "1080p-h264", Track: "video", Index: 7}
	input := bytes.Repeat([]byte{0x33}, 8192)
	if err := store.Put(ctx, key, input); err != nil {
		t.Fatalf("Put: %v", err)
	}

	// Mutating caller's input buffer after Put MUST NOT affect cached bytes.
	input[0] = 0xFF
	input[len(input)-1] = 0xEE

	got1, err := store.Get(ctx, key)
	if err != nil {
		t.Fatalf("Get #1: %v", err)
	}
	got2, err := store.Get(ctx, key)
	if err != nil {
		t.Fatalf("Get #2: %v", err)
	}
	if got1[0] != 0x33 || got1[len(got1)-1] != 0x33 {
		t.Fatalf("caller mutation leaked into cache: first=0x%x last=0x%x", got1[0], got1[len(got1)-1])
	}
	// Zero-copy read verification: both Get calls return the exact same backing array.
	if &got1[0] != &got2[0] {
		t.Fatalf("expected zero-copy identical backing slice on repeated Get, got %p vs %p", &got1[0], &got2[0])
	}

	// Verify 64-shard concurrent read/write/evict safety under -race.
	spill := t.TempDir()
	sharded, err := NewRingStoreWithConfig(Config{
		MaxBytes:      32 << 10,
		SpillDir:      spill,
		MaxSpillBytes: 256 << 10,
	})
	if err != nil {
		t.Fatalf("NewRingStoreWithConfig: %v", err)
	}
	defer func() { _ = sharded.Close() }()

	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(gid int) {
			defer wg.Done()
			payload := bytes.Repeat([]byte{byte(gid + 1)}, 1024)
			for i := 0; i < 80; i++ {
				k := SegmentKey{
					AssetID:       int64(gid + 1),
					MediaRevision: 1,
					ProfileHash:   "720p",
					Track:         "video",
					Index:         i,
				}
				if err := sharded.Put(ctx, k, payload); err != nil {
					t.Errorf("Put: %v", err)
				}
				if b, err := sharded.Get(ctx, k); err == nil {
					if len(b) != len(payload) || b[0] != payload[0] {
						t.Errorf("corrupted Get for %s: len=%d first=0x%x", k.String(), len(b), b[0])
					}
				}
			}
		}(g)
	}
	wg.Wait()
	if err := sharded.WaitSpills(ctx); err != nil {
		t.Fatalf("WaitSpills: %v", err)
	}
	if st := sharded.Stats(); st.UsedBytes > 32<<10 {
		t.Fatalf("UsedBytes %d exceeded MaxBytes %d", st.UsedBytes, 32<<10)
	}
}

func TestRingStoreLongLoopHighChurnQuotaAndSpillBounds(t *testing.T) {
	spill := t.TempDir()
	const (
		maxBytes        = 32 << 10
		maxSpillBytes   = 64 << 10
		maxSpillEntries = 32
	)
	store, err := NewRingStoreWithConfig(Config{
		MaxBytes:        maxBytes,
		SpillDir:        spill,
		NodeID:          "churn-node",
		MaxSpillBytes:   maxSpillBytes,
		MaxSpillEntries: maxSpillEntries,
	})
	if err != nil {
		t.Fatalf("NewRingStoreWithConfig: %v", err)
	}

	ctx := context.Background()

	// Oversized put must remove any stale entry for the same key and never breach MaxBytes.
	ovKey := SegmentKey{AssetID: 900, MediaRevision: 1, ProfileHash: "4k", Track: "video", Index: 0}
	if err := store.Put(ctx, ovKey, bytes.Repeat([]byte{0x11}, 4096)); err != nil {
		t.Fatalf("seed Put: %v", err)
	}
	if err := store.Put(ctx, ovKey, bytes.Repeat([]byte{0x22}, maxBytes+4096)); err != nil {
		t.Fatalf("oversized Put: %v", err)
	}
	if _, err := store.Get(ctx, ovKey); !errors.Is(err, ErrNotFound) {
		t.Fatalf("oversized Put left stale entry: err=%v", err)
	}
	if st := store.Stats(); st.UsedBytes > maxBytes {
		t.Fatalf("oversized Put breached MaxBytes: %+v", st)
	}

	// Long-loop high-churn concurrent Put/PutOwned/Get/DeletePrefix across 16 workers.
	const (
		workers = 16
		iters   = 400
	)
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(wid int) {
			defer wg.Done()
			sizes := [...]int{1024, 2048, 4096, 8192}
			for i := 0; i < iters; i++ {
				assetID := int64((wid + i) % 12)
				k := SegmentKey{
					AssetID:       assetID,
					MediaRevision: 1,
					ProfileHash:   "1080p",
					Track:         "video",
					Index:         (wid*17 + i) % 64,
				}
				if i%97 == 0 {
					// Periodic oversized segment must never wipe or breach RAM budget.
					_ = store.Put(ctx, k, make([]byte, maxBytes+512))
					continue
				}
				sz := sizes[(wid+i)%len(sizes)]
				buf := bytes.Repeat([]byte{byte(wid + 1)}, sz)
				if i%2 == 0 {
					if err := PutOwned(ctx, store, k, buf); err != nil {
						t.Errorf("PutOwned: %v", err)
					}
				} else {
					if err := store.Put(ctx, k, buf); err != nil {
						t.Errorf("Put: %v", err)
					}
				}
				if got, err := store.Get(ctx, k); err == nil {
					if len(got) == 0 {
						t.Errorf("Get returned empty slice for %s", k.String())
					}
				}
				if i%45 == 0 {
					_ = store.DeletePrefix(ctx, assetID, 1)
				}
			}
		}(w)
	}
	wg.Wait()

	if err := store.WaitSpills(ctx); err != nil {
		t.Fatalf("WaitSpills: %v", err)
	}
	st := store.Stats()
	if st.UsedBytes > maxBytes || st.UsedBytes < 0 {
		t.Fatalf("quiescent UsedBytes=%d outside [0, %d]", st.UsedBytes, maxBytes)
	}
	if st.SpillBytes > maxSpillBytes || st.SpillBytes < 0 || st.SpillFiles > maxSpillEntries || st.SpillFiles < 0 {
		t.Fatalf("quiescent spill bounds violated: %+v", st)
	}

	// Disk usage in the node's spill directory must exactly match Stats().
	dirEntries, err := os.ReadDir(store.spillDir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	var diskFiles int64
	var diskBytes int64
	for _, de := range dirEntries {
		if strings.HasSuffix(de.Name(), ".seg") {
			info, err := de.Info()
			if err != nil {
				t.Fatalf("Info: %v", err)
			}
			diskFiles++
			diskBytes += info.Size()
		}
	}
	if diskFiles != st.SpillFiles || diskBytes != st.SpillBytes {
		t.Fatalf("disk (%d files, %dB) != stats (%d files, %dB)", diskFiles, diskBytes, st.SpillFiles, st.SpillBytes)
	}

	// Close must release all RAM entries and remove all ephemeral *.seg files.
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// Post-Close Put must be ignored without leaking entries or bytes.
	_ = store.Put(ctx, ovKey, bytes.Repeat([]byte{0x33}, 1024))
	stClosed := store.Stats()
	if stClosed.Entries != 0 || stClosed.UsedBytes != 0 || stClosed.SpillFiles != 0 || stClosed.SpillBytes != 0 {
		t.Fatalf("expected clean zero stats after Close, got %+v", stClosed)
	}
	afterEntries, err := os.ReadDir(store.spillDir)
	if err != nil {
		t.Fatalf("ReadDir after Close: %v", err)
	}
	if len(afterEntries) != 0 {
		t.Fatalf("expected 0 residual spill files after Close, got %d", len(afterEntries))
	}
}

func TestRingStoreDeletePrefixDoesNotLivelockOnUnrelatedSpillChurn(t *testing.T) {
	spill := t.TempDir()
	store, err := NewRingStoreWithConfig(Config{
		MaxBytes:      2048,
		SpillDir:      spill,
		MaxSpillBytes: 64 << 10,
	})
	if err != nil {
		t.Fatalf("NewRingStoreWithConfig: %v", err)
	}
	defer func() { _ = store.Close() }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Continuously churn unrelated assets (10..17) so spillPending stays non-zero.
	var churnWG sync.WaitGroup
	for w := 0; w < 4; w++ {
		churnWG.Add(1)
		go func(wid int) {
			defer churnWG.Done()
			payload := bytes.Repeat([]byte{byte('x' + wid)}, 1024)
			for i := 0; ctx.Err() == nil; i++ {
				k := SegmentKey{
					AssetID:       int64(10 + wid),
					MediaRevision: 1,
					ProfileHash:   "720p",
					Track:         "video",
					Index:         i,
				}
				_ = store.Put(ctx, k, payload)
			}
		}(w)
	}

	// Repeatedly seed and delete asset 1 while unrelated churn is active.
	for round := 0; round < 20; round++ {
		k := SegmentKey{AssetID: 1, MediaRevision: 1, ProfileHash: "1080p", Track: "video", Index: round}
		_ = store.Put(ctx, k, bytes.Repeat([]byte{0xAA}, 1024))
		delCtx, delCancel := context.WithTimeout(ctx, 2*time.Second)
		err := store.DeletePrefix(delCtx, 1, 1)
		delCancel()
		if err != nil {
			t.Fatalf("round %d DeletePrefix failed under unrelated churn: %v", round, err)
		}
		if _, err := store.Get(ctx, k); !errors.Is(err, ErrNotFound) {
			t.Fatalf("round %d key survived DeletePrefix: err=%v", round, err)
		}
	}

	cancel()
	churnWG.Wait()
}

func TestRingStoreDeletePrefixIsolatesInFlightGetOrCompute(t *testing.T) {
	store, err := NewRingStore(1<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	defer func() { _ = store.Close() }()

	ctx := context.Background()
	key1 := SegmentKey{AssetID: 301, MediaRevision: 1, ProfileHash: "1080p", Track: "video", Index: 0}
	key2 := SegmentKey{AssetID: 301, MediaRevision: 1, ProfileHash: "1080p", Track: "video", Index: 1}

	// Part 1: In-flight GetOrCompute started before DeletePrefix must not join a
	// post-delete GetOrCompute and must not overwrite the fresh value in L1.
	started1 := make(chan struct{})
	release1 := make(chan struct{})
	res1Ch := make(chan []byte, 1)
	go func() {
		b, err := store.GetOrCompute(ctx, key1, func(context.Context) ([]byte, error) {
			close(started1)
			<-release1
			return []byte("stale-pre-delete"), nil
		})
		if err != nil {
			t.Errorf("caller1 GetOrCompute: %v", err)
		}
		res1Ch <- b
	}()
	<-started1

	// Also start a second pre-delete flight on key2 (no post-delete caller).
	started2 := make(chan struct{})
	release2 := make(chan struct{})
	done2 := make(chan struct{})
	go func() {
		defer close(done2)
		_, _ = store.GetOrCompute(ctx, key2, func(context.Context) ([]byte, error) {
			close(started2)
			<-release2
			return []byte("stale-key2"), nil
		})
	}()
	<-started2

	if err := store.DeletePrefix(ctx, 301, 1); err != nil {
		t.Fatalf("DeletePrefix: %v", err)
	}

	// Post-delete GetOrCompute on key1 must run independently (not coalesce onto caller1).
	fresh, err := store.GetOrCompute(ctx, key1, func(context.Context) ([]byte, error) {
		return []byte("fresh-post-delete"), nil
	})
	if err != nil || string(fresh) != "fresh-post-delete" {
		t.Fatalf("post-delete GetOrCompute = (%q, %v), want fresh-post-delete", string(fresh), err)
	}

	// Release both pre-delete flights.
	close(release1)
	close(release2)
	<-res1Ch
	<-done2

	// key1 must retain the fresh value; key2 must remain absent (no resurrection).
	got1, err := store.Get(ctx, key1)
	if err != nil || string(got1) != "fresh-post-delete" {
		t.Fatalf("key1 after stale flight finished = (%q, %v), want fresh-post-delete", string(got1), err)
	}
	if _, err := store.Get(ctx, key2); !errors.Is(err, ErrNotFound) {
		t.Fatalf("key2 resurrected after DeletePrefix: err=%v", err)
	}
}

func TestRingStoreSpillQueueByteCapBoundsHiddenRAM(t *testing.T) {
	spill := t.TempDir()
	store, err := NewRingStoreWithConfig(Config{
		MaxBytes:      2048, // maxSpillQueueBytes defaults to 4096
		SpillDir:      spill,
		MaxSpillBytes: 1 << 20,
	})
	if err != nil {
		t.Fatalf("NewRingStoreWithConfig: %v", err)
	}
	defer func() { _ = store.Close() }()

	// Stop the worker from draining temporarily by filling queue directly via Puts
	// while verifying spillQueuedBytes never exceeds maxSpillQueueBytes.
	ctx := context.Background()
	for i := 0; i < 64; i++ {
		k := SegmentKey{AssetID: 500, MediaRevision: 1, ProfileHash: "1080p", Track: "video", Index: i}
		if err := store.Put(ctx, k, bytes.Repeat([]byte{byte(i)}, 1024)); err != nil {
			t.Fatalf("Put %d: %v", i, err)
		}
		store.spillQueueMu.Lock()
		qb := store.spillQueuedBytes
		capB := store.maxSpillQueueBytes
		store.spillQueueMu.Unlock()
		if qb > capB {
			t.Fatalf("spillQueuedBytes=%d exceeded maxSpillQueueBytes=%d", qb, capB)
		}
	}
	if err := store.WaitSpills(ctx); err != nil {
		t.Fatalf("WaitSpills: %v", err)
	}
	store.spillQueueMu.Lock()
	qbAfter := store.spillQueuedBytes
	store.spillQueueMu.Unlock()
	if qbAfter != 0 {
		t.Fatalf("expected spillQueuedBytes=0 after WaitSpills, got %d", qbAfter)
	}
}

func TestRingStoreSlowBackfillDoesNotOverwriteNewerPut(t *testing.T) {
	store, err := NewRingStore(1<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	defer func() { _ = store.Close() }()

	ctx := context.Background()
	key := SegmentKey{AssetID: 612, MediaRevision: 1, ProfileHash: "1080p", Track: "video", Index: 0}

	started := make(chan struct{})
	release := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = store.GetOrCompute(ctx, key, func(context.Context) ([]byte, error) {
			close(started)
			<-release
			return []byte("slow-stale-backfill"), nil
		})
	}()
	<-started

	// Newer direct Put arrives while GetOrCompute is still running.
	if err := store.Put(ctx, key, []byte("newer-direct-put")); err != nil {
		t.Fatalf("Put: %v", err)
	}

	close(release)
	<-done

	got, err := store.Get(ctx, key)
	if err != nil || string(got) != "newer-direct-put" {
		t.Fatalf("Get after slow backfill = (%q, %v), want newer-direct-put", string(got), err)
	}
}
