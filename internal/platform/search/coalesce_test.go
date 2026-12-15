package search

import (
	"context"
	"encoding/binary"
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
	next := func(wantOp uint8) uint64 {
		t.Helper()
		var n uint32
		if err := binary.Read(r, binary.BigEndian, &n); err != nil {
			t.Fatal(err)
		}
		if n < 9 {
			t.Fatalf("short request frame: %d", n)
		}
		body := make([]byte, n)
		if _, err := io.ReadFull(r, body); err != nil {
			t.Fatal(err)
		}
		if body[0] != wantOp {
			t.Fatalf("request op=%s, want %s", opName(body[0]), opName(wantOp))
		}
		return binary.LittleEndian.Uint64(body[1:9])
	}
	reply := func(seq uint64, id int64) {
		c.pendingMu.Lock()
		ch := c.pending[seq]
		delete(c.pending, seq)
		c.pendingMu.Unlock()
		if ch == nil {
			t.Fatalf("missing request %d", seq)
		}
		var ids []int64
		if id > 0 {
			ids = []int64{id}
		}
		ch <- callResult{resp: wireResponse{OK: true, ItemIDs: ids}}
	}
	issue := func(ctx context.Context, q SearchQuery) <-chan []int64 {
		out := make(chan []int64, 1)
		go func() { ids, _ := c.Search(ctx, q); out <- ids }()
		return out
	}
	q := SearchQuery{Q: "same title", Access: AccessFilter{AllowedLibraryIDs: []int64{2}}, Limit: 24}
	leaderCtx, stop := context.WithCancel(ctx)
	defer stop()
	leader := issue(leaderCtx, q)
	first := next(opSearch)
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
		reply(next(opSearch), 2)
		if got := <-ch; len(got) != 1 || got[0] != 2 {
			t.Fatal("query filter lost")
		}
	}
	committed := make(chan error, 1)
	go func() { committed <- c.Commit(ctx) }()
	reply(next(opCommit), 0)
	if err := <-committed; err != nil {
		t.Fatal(err)
	}
	after := issue(ctx, q)
	reply(next(opSearch), 3)
	reply(first, 1)
	one, two, fresh := <-a, <-b, <-after
	if len(one) != 1 || len(two) != 1 || len(fresh) != 1 || one[0] != 1 || two[0] != 1 || fresh[0] != 3 {
		t.Fatal("commit or cancellation crossed flights")
	}
	one[0] = 8
	if two[0] != 1 {
		t.Fatal("callers share mutable item_ids slice")
	}
	nonOverlapping := issue(ctx, q)
	reply(next(opSearch), 4)
	if got := <-nonOverlapping; len(got) != 1 || got[0] != 4 {
		t.Fatal("retained result beyond flight")
	}
}
