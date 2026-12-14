package search

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"os"
	"testing"
	"time"
)

// Drive the real IPC writer with a pipe and complete responses out of order.
// This keeps commits and overlapping queries deterministic without Tantivy.
func TestConcurrentStaticSearchVisibilityAndIsolation(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	deadline, _ := ctx.Deadline()
	if err := r.SetReadDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	c := NewClient(Config{})
	c.conn = w
	c.started = true
	next := func(op string) uint64 {
		t.Helper()
		var n uint32
		if err := binary.Read(r, binary.BigEndian, &n); err != nil {
			t.Fatal(err)
		}
		body := make([]byte, n)
		if _, err := io.ReadFull(r, body); err != nil {
			t.Fatal(err)
		}
		var req wireRequest
		if err := json.Unmarshal(body, &req); err != nil || req.Op != op {
			t.Fatalf("request %q: %v", req.Op, err)
		}
		return req.Seq
	}
	reply := func(seq uint64, id int64) {
		c.pendingMu.Lock()
		ch := c.pending[seq]
		delete(c.pending, seq)
		c.pendingMu.Unlock()
		if ch == nil {
			t.Fatalf("missing request %d", seq)
		}
		ch <- callResult{resp: wireResponse{OK: true, Summaries: []Summary{{ID: id, Tags: []string{"original"}}}}}
	}
	issue := func(ctx context.Context, q SearchQuery) <-chan []Summary {
		out := make(chan []Summary, 1)
		go func() { items, _ := c.Search(ctx, q); out <- items }()
		return out
	}
	q := SearchQuery{Q: "same title", Access: AccessFilter{AllowedLibraryIDs: []int64{2}}, Limit: 24}
	leaderCtx, stop := context.WithCancel(ctx)
	defer stop()
	leader := issue(leaderCtx, q)
	first := next("search")
	a, b := issue(ctx, q), issue(ctx, q)
	for c.reads.Coalesced() < 2 && ctx.Err() == nil {
		time.Sleep(time.Millisecond)
	}
	if c.reads.Coalesced() != 2 {
		t.Fatal("identical searches did not coalesce")
	}
	stop()
	if got := <-leader; got != nil {
		t.Fatal("canceled caller returned data")
	}
	for _, other := range []SearchQuery{
		{Q: q.Q, Limit: q.Limit, Access: AccessFilter{AllowedLibraryIDs: []int64{3}}},
		{Q: q.Q, Limit: q.Limit, Access: AccessFilter{AllowedLibraryIDs: []int64{2}, BlockedTags: []string{"blocked"}}},
		{Q: q.Q, Limit: q.Limit, Access: q.Access, Kinds: []string{"series"}},
		{Q: q.Q, Limit: 1, Access: q.Access},
	} {
		ch := issue(ctx, other)
		reply(next("search"), 2)
		if got := <-ch; len(got) != 1 || got[0].ID != 2 {
			t.Fatal("query filter lost")
		}
	}
	committed := make(chan error, 1)
	go func() { committed <- c.Commit(ctx) }()
	reply(next("commit"), 0)
	if err := <-committed; err != nil {
		t.Fatal(err)
	}
	after := issue(ctx, q)
	reply(next("search"), 3)
	reply(first, 1)
	one, two, fresh := <-a, <-b, <-after
	if len(one) != 1 || len(two) != 1 || len(fresh) != 1 || one[0].ID != 1 || two[0].ID != 1 || fresh[0].ID != 3 {
		t.Fatal("commit or cancellation crossed flights")
	}
	one[0].Tags[0] = "mutated"
	one[0].ID = 8
	if two[0].ID != 1 || two[0].Tags[0] != "original" {
		t.Fatal("callers share mutable summaries")
	}
	nonOverlapping := issue(ctx, q)
	reply(next("search"), 4)
	if got := <-nonOverlapping; len(got) != 1 || got[0].ID != 4 {
		t.Fatal("retained result beyond flight")
	}
}
