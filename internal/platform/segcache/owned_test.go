package segcache

import (
	"bytes"
	"testing"
)

func TestPutOwnedAdmission(t *testing.T) {
	ring, err := NewRingStore(4<<20, "")
	if err != nil {
		t.Fatal(err)
	}
	defer ring.Close()
	ctx := t.Context()
	key := SegmentKey{AssetID: 1, MediaRevision: 1, Track: "video"}
	if PutOwned(ctx, ring, key, nil) == nil {
		t.Fatal("empty segment accepted")
	}
	for _, extra := range []int{0, 1 << 20} {
		p := make([]byte, 1024, 1024+extra)
		p[0] = 1
		if err := PutOwned(ctx, ring, key, p); err != nil {
			t.Fatal(err)
		}
		got, err := ring.Get(ctx, key)
		if err != nil || !bytes.Equal(got, p) || cap(got) != len(p) || (&got[0] == &p[0]) != (extra == 0) {
			t.Fatalf("wrong ownership with extra capacity %d", extra)
		}
	}
}

func TestRingHitAccountingAndOldestTouch(t *testing.T) {
	ring, err := NewRingStore(3<<10, "")
	if err != nil {
		t.Fatal(err)
	}
	defer ring.Close()
	ctx := t.Context()
	a := SegmentKey{AssetID: 1, Track: "video"}
	b, c := a, a
	for b.Index = 1; ringShardIndex(a) != ringShardIndex(b); b.Index++ {
		if b.Index >= 4096 {
			t.Fatal("no colliding index")
		}
	}
	for c.Index = 1; ringShardIndex(a) == ringShardIndex(c); c.Index++ {
		if c.Index >= 4096 {
			t.Fatal("no distinct shard")
		}
	}
	put := func(k SegmentKey) {
		t.Helper()
		if err := ring.Put(ctx, k, make([]byte, 1024)); err != nil {
			t.Fatal(err)
		}
	}
	put(a)
	put(c)
	put(b)
	for _, k := range []SegmentKey{c, a, a} {
		if _, ok := GetResident(ring, k); !ok {
			t.Fatal("missing resident key")
		}
	}
	put(SegmentKey{AssetID: 2, Track: "video"})
	if ring.Resident(b) || !ring.Resident(a) || !ring.Resident(c) || ring.Stats().Hits != 3 {
		t.Fatalf("wrong cross-shard LRU or hit count: %+v", ring.Stats())
	}
}

