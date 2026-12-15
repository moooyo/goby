package jobs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/platform/pg/pgtest"
)

func sameJSON(a, b []byte) bool {
	var ca, cb bytes.Buffer
	if json.Compact(&ca, a) != nil || json.Compact(&cb, b) != nil {
		return false
	}
	return bytes.Equal(ca.Bytes(), cb.Bytes())
}

func TestResultLeaseTakeover(t *testing.T) {
	ctx := t.Context()
	pool := pgtest.Open(t)
	q := NewPGQueue(pool)
	const input = `{"library_id":1}`
	const result = `{"blob_key":"new"}`
	id, ok, err := q.Enqueue(ctx, EnqueueRequest{Kind: KindMetadataScrape, ResourceKey: "export", Payload: json.RawMessage(input), MaxAttempts: 3})
	if err != nil || !ok {
		t.Fatalf("enqueue: %v %v", ok, err)
	}
	claim := func(owner string, lease time.Duration) *Job {
		t.Helper()
		j, err := q.ClaimNext(ctx, owner, []string{KindMetadataScrape}, lease)
		if err != nil || j == nil || j.ID != id || !sameJSON(j.Payload, []byte(input)) {
			t.Fatalf("claim: %+v %v", j, err)
		}
		return j
	}
	old := claim("old", time.Second)
	old.Payload[0] = '!'
	if _, err := pool.Exec(ctx, `UPDATE jobs SET lease_until = now() - interval '1 second' WHERE id = $1`, id); err != nil {
		t.Fatalf("expire lease: %v", err)
	}
	stale := func() {
		t.Helper()
		for _, err := range []error{
			q.ExtendLease(ctx, id, "old", time.Minute), q.Complete(ctx, id, "old"),
			q.Release(ctx, id, "old"), q.Fail(ctx, id, "old", "expired", 0),
			q.CompleteWithResult(ctx, id, "old", json.RawMessage(`{}`)),
		} {
			if !errors.Is(err, ErrLeaseLost) {
				t.Fatalf("stale lease: %v", err)
			}
		}
	}
	stale()
	if n, err := q.ReclaimExpired(ctx); n != 1 || err != nil {
		t.Fatalf("reclaim: %d %v", n, err)
	}
	claim("new", time.Minute)
	stale()
	if err := q.CompleteWithResult(ctx, id, "new", json.RawMessage(`{`)); err == nil {
		t.Fatal("accepted invalid result")
	}
	data := json.RawMessage(result)
	if err := q.CompleteWithResult(ctx, id, "new", data); err != nil {
		t.Fatal(err)
	}
	data[0] = '!'
	stale()
	jobs, err := q.ListRecent(ctx, 1, StateDone, KindMetadataScrape)
	if err != nil || len(jobs) != 1 || !sameJSON(jobs[0].Payload, []byte(result)) || jobs[0].LeaseOwner != "" || !jobs[0].LeaseUntil.IsZero() {
		t.Fatalf("result: %+v %v", jobs, err)
	}
}

func TestFailedResultPreservesInput(t *testing.T) {
	q := NewPGQueue(pgtest.Open(t))
	ctx := t.Context()
	_, ok, err := q.Enqueue(ctx, EnqueueRequest{Kind: KindMetadataScrape, ResourceKey: "export", Payload: "input", MaxAttempts: 1})
	if !ok || err != nil {
		t.Fatalf("enqueue: %v %v", ok, err)
	}
	j, err := q.ClaimNext(ctx, "worker", []string{KindMetadataScrape}, time.Minute)
	if err != nil || j == nil {
		t.Fatalf("claim: %v", err)
	}
	r := NewRunner(q, RunnerConfig{})
	r.RegisterResult(KindMetadataScrape, func(context.Context, Job) (json.RawMessage, error) {
		return json.RawMessage(`"output"`), errors.New("export failed")
	})
	r.executeOne(ctx, "worker", *j)
	failed, err := q.ListRecent(ctx, 1, StateFailed, KindMetadataScrape)
	if err != nil || len(failed) != 1 || string(failed[0].Payload) != `"input"` {
		t.Fatalf("failed: %+v %v", failed, err)
	}
}

func TestWorkerOwnerChangesAcrossRestarts(t *testing.T) {
	pool := pgtest.Open(t)
	start := func(key string) string {
		t.Helper()
		r := NewRunner(NewPGQueue(pool), RunnerConfig{NodeID: "same", Concurrency: 1})
		owner := make(chan string, 1)
		r.Register(KindMetadataScrape, func(_ context.Context, j Job) error { owner <- j.LeaseOwner; return nil })
		if _, ok, err := r.Enqueue(t.Context(), EnqueueRequest{Kind: KindMetadataScrape, ResourceKey: key}); err != nil || !ok {
			t.Fatalf("enqueue: %v %v", ok, err)
		}
		r.Start(t.Context())
		defer r.Stop()
		select {
		case got := <-owner:
			return got
		case <-time.After(2 * time.Second):
			t.Fatal("worker did not claim")
			return ""
		}
	}
	if first, second := start("export-1"), start("export-2"); first == "" || second == "" || first == second {
		t.Fatalf("owners: %q %q", first, second)
	}
}
