package segcache

import (
	"bytes"
	"context"
	"errors"
	"os"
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
	if st.Entries != 0 || st.UsedBytes != 0 || st.SpillFiles != 0 {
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
