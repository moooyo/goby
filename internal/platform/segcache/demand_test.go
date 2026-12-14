package segcache

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestCoalescedResultHasOneOwnedBuffer(t *testing.T) {
	s, err := NewRingStore(1<<20, "")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	key := SegmentKey{AssetID: 1, Track: "video"}
	scratch := []byte("payload")
	result, err := s.GetOrCompute(ctx, key, func(context.Context) ([]byte, error) { return scratch, nil })
	if err != nil {
		t.Fatal(err)
	}
	scratch[0] = 'X'
	cached, err := s.Get(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	if string(result) != "payload" || string(cached) != "payload" || &cached[0] != &result[0] {
		t.Fatal("waiters and cache must share one immutable copy, isolated from producer reuse")
	}
}

func TestOverlappingDemandReadsShareOneRemoteMiss(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var gets atomic.Int32
	entered := make(chan struct{}, 8)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gets.Add(1)
		entered <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
		}
		w.WriteHeader(404)
	}))
	defer srv.Close()
	cache, err := NewTieredStore(nil, newTestS3Client(t, srv.URL), "")
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Close()
	key := SegmentKey{AssetID: 4, Track: "video"}
	res := make(chan error, 8)
	for range 8 {
		go func() { _, err := cache.Get(ctx, key); res <- err }()
	}
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	for int64(gets.Load())+cache.Stats().Coalesced < 8 && ctx.Err() == nil {
		time.Sleep(time.Millisecond)
	}
	close(release)
	for range 8 {
		if err := <-res; !errors.Is(err, ErrNotFound) {
			t.Fatal(err)
		}
	}
	if gets.Load() != 1 {
		t.Fatalf("got %d remote reads, want 1", gets.Load())
	}
}

func TestDatasetRecoveryIsolatesSharedSegments(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	keys := map[string]bool{}
	for _, generation := range []string{"g1-before", "g2-after"} {
		stack, err := BuildStack(StackConfig{DatasetGeneration: generation, S3Client: newTestS3Client(t, srv.URL), S3Prefix: "media/", MaxBytes: 1 << 20})
		if err != nil {
			t.Fatal(err)
		}
		key := stack.TieredStore.objectKey(SegmentKey{AssetID: 1, MediaRevision: 1, Track: "video"})
		if keys[key] {
			t.Fatal("restored database reused a prior segment key")
		}
		keys[key] = true
		if err := stack.Close(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
}
