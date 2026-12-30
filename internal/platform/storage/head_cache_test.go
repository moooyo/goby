package storage

import (
	"bytes"
	"context"
	"testing"
)

func TestWithKnownHeadContext(t *testing.T) {
	if got, ok := KnownHeadFromContext(context.Background()); ok || got != nil {
		t.Fatalf("empty context returned (%v, %v)", got, ok)
	}
	if got, ok := KnownHeadFromContext(WithKnownHead(context.Background(), nil)); ok || got != nil {
		t.Fatalf("empty slice should not attach head, got (%v, %v)", got, ok)
	}
	want := []byte("ftypisom-head-bytes")
	ctx := WithKnownHead(context.Background(), want)
	got, ok := KnownHeadFromContext(ctx)
	if !ok || !bytes.Equal(got, want) {
		t.Fatalf("KnownHeadFromContext = (%q, %v), want (%q, true)", got, ok, want)
	}
}

func TestHeadWindowCacheFIFOAndOneShotTake(t *testing.T) {
	c := NewHeadWindowCache(128)
	k1 := HeadWindowKey{LibraryID: 1, RelPath: "a.mkv", Size: 1000, MtimeNS: 10}
	k2 := HeadWindowKey{LibraryID: 1, RelPath: "b.mkv", Size: 1000, MtimeNS: 20}
	k3 := HeadWindowKey{LibraryID: 1, RelPath: "c.mkv", Size: 1000, MtimeNS: 30}

	d1 := bytes.Repeat([]byte("a"), 64)
	d2 := bytes.Repeat([]byte("b"), 64)
	d3 := bytes.Repeat([]byte("c"), 64)

	c.Put(k1, d1)
	c.Put(k2, d2)
	if c.Len() != 2 {
		t.Fatalf("Len() = %d, want 2", c.Len())
	}

	// Third 64B entry exceeds 128B cap and evicts oldest k1.
	c.Put(k3, d3)
	if c.Len() != 2 {
		t.Fatalf("Len() after eviction = %d, want 2", c.Len())
	}
	if _, ok := c.Take(k1); ok {
		t.Fatal("expected k1 to be evicted")
	}

	// Take is one-shot: first Take succeeds, second returns false.
	got2, ok := c.Take(k2)
	if !ok || !bytes.Equal(got2, d2) {
		t.Fatalf("Take(k2) = (%d bytes, %v), want d2", len(got2), ok)
	}
	if _, ok := c.Take(k2); ok {
		t.Fatal("second Take(k2) should miss after one-shot pop")
	}
	if c.Len() != 1 {
		t.Fatalf("Len() after Take(k2) = %d, want 1", c.Len())
	}

	// Mismatched MtimeNS must not hit k3.
	if _, ok := c.Take(HeadWindowKey{LibraryID: 1, RelPath: "c.mkv", Size: 1000, MtimeNS: 99}); ok {
		t.Fatal("Take with mismatched MtimeNS must not hit")
	}
	got3, ok := c.Take(k3)
	if !ok || !bytes.Equal(got3, d3) {
		t.Fatalf("Take(k3) = (%d bytes, %v), want d3", len(got3), ok)
	}
}
