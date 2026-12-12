package segcache

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/kernel/reqid"
	"github.com/moooyo/goby/internal/kernel/workerwire"
)

func TestPeerStoreWriteThroughReplicationToOwner(t *testing.T) {
	auth := newTestAuthenticator(t, "0123456789abcdef0123456789abcdef-write-through-secret")

	localA, err := NewRingStore(4<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore A: %v", err)
	}
	localB, err := NewRingStore(4<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore B: %v", err)
	}
	localC, err := NewRingStore(4<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore C: %v", err)
	}

	var peerA, peerB, peerC *PeerStore
	var peerAPuts atomic.Int64
	var peerAGets atomic.Int64

	srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPut:
			peerAPuts.Add(1)
		case http.MethodGet:
			peerAGets.Add(1)
		}
		peerA.ServeInternalSegment(w, r)
	}))
	defer srvA.Close()

	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peerB.ServeInternalSegment(w, r)
	}))
	defer srvB.Close()

	srvC := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peerC.ServeInternalSegment(w, r)
	}))
	defer srvC.Close()

	allPeers := []string{srvA.URL, srvB.URL, srvC.URL}

	peerA, err = NewPeerStore(localA, PeerConfig{
		SelfURL:      srvA.URL,
		PeerURLs:     allPeers,
		Auth:         auth,
		NodeID:       "node-a",
		HTTPClient:   srvA.Client(),
		FetchTimeout: time.Second,
	})
	if err != nil {
		t.Fatalf("NewPeerStore A: %v", err)
	}
	peerB, err = NewPeerStore(localB, PeerConfig{
		SelfURL:      srvB.URL,
		PeerURLs:     allPeers,
		Auth:         auth,
		NodeID:       "node-b",
		HTTPClient:   srvB.Client(),
		FetchTimeout: time.Second,
	})
	if err != nil {
		t.Fatalf("NewPeerStore B: %v", err)
	}
	peerC, err = NewPeerStore(localC, PeerConfig{
		SelfURL:      srvC.URL,
		PeerURLs:     allPeers,
		Auth:         auth,
		NodeID:       "node-c",
		HTTPClient:   srvC.Client(),
		FetchTimeout: time.Second,
	})
	if err != nil {
		t.Fatalf("NewPeerStore C: %v", err)
	}

	// Find a stream deterministically owned by Node A.
	var assetOwnedByA int64 = -1
	for id := int64(1); id <= 2000; id++ {
		probeKey := SegmentKey{AssetID: id, MediaRevision: 1, ProfileHash: "1080p-8m-h264", Track: "video", Index: 0}
		if peerA.OwnerURL(probeKey) == srvA.URL {
			assetOwnedByA = id
			break
		}
	}
	if assetOwnedByA < 0 {
		t.Fatal("failed to locate an asset owned by node A")
	}

	ctx := context.Background()

	// 1) Non-owner Node B Put must write locally AND replicate asynchronously to Owner A,
	// making the segment immediately visible to Node C via Owner A.
	putKey := SegmentKey{
		AssetID:       assetOwnedByA,
		MediaRevision: 1,
		ProfileHash:   "1080p-8m-h264",
		Track:         "video",
		Index:         0,
	}
	putPayload := bytes.Repeat([]byte{0x7C}, 2048)
	if err := peerB.Put(ctx, putKey, putPayload); err != nil {
		t.Fatalf("peerB.Put: %v", err)
	}
	if err := peerB.WaitReplications(ctx); err != nil {
		t.Fatalf("peerB.WaitReplications: %v", err)
	}
	if peerAPuts.Load() != 1 {
		t.Fatalf("expected 1 replication PUT to owner A, got %d", peerAPuts.Load())
	}

	gotC, err := peerC.Get(ctx, putKey)
	if err != nil || !bytes.Equal(gotC, putPayload) {
		t.Fatalf("peerC.Get after Node B Put: len=%d err=%v", len(gotC), err)
	}
	if peerC.Stats().PeerHits != 1 {
		t.Fatalf("peerC PeerHits = %d, want 1", peerC.Stats().PeerHits)
	}

	// 2) Non-owner Node B GetOrCompute (cold miss) computes locally and replicates to Owner A,
	// so Node C GetOrCompute hits Owner A with 0 compute invocations.
	compKey := SegmentKey{
		AssetID:       assetOwnedByA,
		MediaRevision: 1,
		ProfileHash:   "1080p-8m-h264",
		Track:         "video",
		Index:         1,
	}
	compPayload := []byte("computed-on-node-b-visible-on-node-c")
	var computeB, computeC atomic.Int32
	gotB, err := peerB.GetOrCompute(ctx, compKey, func(context.Context) ([]byte, error) {
		computeB.Add(1)
		return compPayload, nil
	})
	if err != nil || !bytes.Equal(gotB, compPayload) || computeB.Load() != 1 {
		t.Fatalf("peerB.GetOrCompute: len=%d calls=%d err=%v", len(gotB), computeB.Load(), err)
	}
	if err := peerB.WaitReplications(ctx); err != nil {
		t.Fatalf("peerB.WaitReplications after GetOrCompute: %v", err)
	}

	gotC2, err := peerC.GetOrCompute(ctx, compKey, func(context.Context) ([]byte, error) {
		computeC.Add(1)
		return []byte("should-not-run"), nil
	})
	if err != nil || !bytes.Equal(gotC2, compPayload) || computeC.Load() != 0 {
		t.Fatalf("peerC.GetOrCompute: got=%q calls=%d err=%v", string(gotC2), computeC.Load(), err)
	}

	// 3) ServeInternalSegment PUT security & loop-prevention checks.
	// 3a) Unauthenticated PUT -> 401.
	unauthReq, _ := http.NewRequestWithContext(ctx, http.MethodPut, srvA.URL+internalSegmentPath(putKey), bytes.NewReader([]byte("evil")))
	unauthResp, err := srvA.Client().Do(unauthReq)
	if err != nil {
		t.Fatalf("unauth PUT: %v", err)
	}
	_ = unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth PUT status = %d, want 401", unauthResp.StatusCode)
	}

	// 3b) Signed PUT with tampered body digest -> 401.
	tamperReq, _ := http.NewRequestWithContext(ctx, http.MethodPut, srvA.URL+internalSegmentPath(putKey), bytes.NewReader([]byte("tampered")))
	if err := auth.SignRequest(tamperReq, "node-b", sha256Hex([]byte("original")), time.Now().UTC()); err != nil {
		t.Fatalf("SignRequest tamper: %v", err)
	}
	tamperResp, err := srvA.Client().Do(tamperReq)
	if err != nil {
		t.Fatalf("tampered PUT: %v", err)
	}
	_ = tamperResp.Body.Close()
	if tamperResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("tampered PUT status = %d, want 401", tamperResp.StatusCode)
	}

	// 3c) Direct signed PUT to non-owner Node B writes strictly to localB without recursively fanning out to Owner A.
	noFanoutKey := SegmentKey{AssetID: assetOwnedByA, MediaRevision: 1, ProfileHash: "1080p", Track: "video", Index: 9}
	noFanoutData := []byte("strictly-local-on-b")
	aPutsBefore := peerAPuts.Load()
	directPut, _ := http.NewRequestWithContext(ctx, http.MethodPut, srvB.URL+internalSegmentPath(noFanoutKey), bytes.NewReader(noFanoutData))
	if err := auth.SignRequest(directPut, "node-c", sha256Hex(noFanoutData), time.Now().UTC()); err != nil {
		t.Fatalf("SignRequest direct PUT: %v", err)
	}
	directResp, err := srvB.Client().Do(directPut)
	if err != nil {
		t.Fatalf("direct PUT: %v", err)
	}
	_ = directResp.Body.Close()
	if directResp.StatusCode != http.StatusNoContent {
		t.Fatalf("direct PUT status = %d, want 204", directResp.StatusCode)
	}
	if err := peerB.WaitReplications(ctx); err != nil {
		t.Fatalf("WaitReplications: %v", err)
	}
	if peerAPuts.Load() != aPutsBefore {
		t.Fatalf("ServeInternalSegment PUT recursively fanned out to owner A (+%d PUTs)", peerAPuts.Load()-aPutsBefore)
	}
	if gotLocalB, err := localB.Get(ctx, noFanoutKey); err != nil || !bytes.Equal(gotLocalB, noFanoutData) {
		t.Fatalf("expected direct PUT stored in localB, got len=%d err=%v", len(gotLocalB), err)
	}

	// 3d) Authenticated oversized PUT (> maxSegmentBytes) -> 413 Request Entity Too Large.
	bigReq := httptest.NewRequest(http.MethodPut, internalSegmentPath(noFanoutKey), bytes.NewReader([]byte("x")))
	bigReq.ContentLength = maxSegmentBytes + 1
	if err := auth.SignRequest(bigReq, "node-c", sha256Hex([]byte("x")), time.Now().UTC()); err != nil {
		t.Fatalf("SignRequest oversized PUT: %v", err)
	}
	rec := httptest.NewRecorder()
	peerA.ServeInternalSegment(rec, bigReq)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized PUT status = %d, want 413", rec.Code)
	}

	// 3e) Unauthenticated 64 MiB PUT with forged headers must be rejected with 401
	// BEFORE reading a single byte of r.Body (prevents pre-auth 64 MiB OOM).
	var bodyReads atomic.Int64
	boomReader := &countingReader{
		onRead: func() { bodyReads.Add(1) },
	}
	forgedPut := httptest.NewRequest(http.MethodPut, internalSegmentPath(noFanoutKey), boomReader)
	forgedPut.ContentLength = 64 << 20
	forgedPut.Header.Set(workerwire.HeaderWorkerID, "attacker")
	forgedPut.Header.Set(workerwire.HeaderTimestamp, strconv.FormatInt(time.Now().UTC().Unix(), 10))
	forgedPut.Header.Set(workerwire.HeaderNonce, "forged-nonce-1")
	forgedPut.Header.Set(workerwire.HeaderContentSHA256, sha256Hex([]byte("fake")))
	forgedPut.Header.Set(workerwire.HeaderSignature, "deadbeef")
	forgedRec := httptest.NewRecorder()
	peerA.ServeInternalSegment(forgedRec, forgedPut)
	if forgedRec.Code != http.StatusUnauthorized {
		t.Fatalf("forged 64 MiB PUT status = %d, want 401", forgedRec.Code)
	}
	if bodyReads.Load() != 0 {
		t.Fatalf("expected 0 body Read() calls on unauthenticated PUT, got %d", bodyReads.Load())
	}
}

type countingReader struct {
	onRead func()
}

func (c *countingReader) Read(p []byte) (int, error) {
	if c.onRead != nil {
		c.onRead()
	}
	return 0, io.EOF
}

func TestPeerStoreCircuitBreakerTripsFastFailsAndRecovers(t *testing.T) {
	auth := newTestAuthenticator(t, "0123456789abcdef0123456789abcdef-breaker-secret")

	var clockMu sync.Mutex
	curTime := time.Now().UTC()
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curTime
	}
	advanceClock := func(d time.Duration) {
		clockMu.Lock()
		curTime = curTime.Add(d)
		clockMu.Unlock()
	}

	var mode atomic.Int32 // 0 = healthy, 1 = stall past fetchTimeout, 2 = 503
	var ownerHits atomic.Int64
	var peerA *PeerStore

	srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ownerHits.Add(1)
		switch mode.Load() {
		case 1:
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
			}
			return
		case 2:
			http.Error(w, "service unavailable", http.StatusServiceUnavailable)
			return
		default:
			peerA.ServeInternalSegment(w, r)
		}
	}))
	defer srvA.Close()

	localA, err := NewRingStore(4<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore A: %v", err)
	}
	localB, err := NewRingStore(4<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore B: %v", err)
	}

	selfB := "http://node-b.local:8080"
	peerA, err = NewPeerStore(localA, PeerConfig{
		SelfURL:  srvA.URL,
		PeerURLs: []string{selfB},
		Auth:     auth,
		NodeID:   "node-a",
		Now:      nowFn,
	})
	if err != nil {
		t.Fatalf("NewPeerStore A: %v", err)
	}

	peerB, err := NewPeerStore(localB, PeerConfig{
		SelfURL:          selfB,
		PeerURLs:         []string{srvA.URL},
		Auth:             auth,
		NodeID:           "node-b",
		HTTPClient:       srvA.Client(),
		FetchTimeout:     120 * time.Millisecond,
		BreakerThreshold: 2,
		BreakerCooldown:  15 * time.Second,
		SyncReplicate:    true,
		Now:              nowFn,
	})
	if err != nil {
		t.Fatalf("NewPeerStore B: %v", err)
	}

	var assetOwnedByA int64 = -1
	for id := int64(1); id <= 2000; id++ {
		probeKey := SegmentKey{AssetID: id, MediaRevision: 1, ProfileHash: "1080p", Track: "video", Index: 0}
		if peerB.OwnerURL(probeKey) == srvA.URL {
			assetOwnedByA = id
			break
		}
	}
	if assetOwnedByA < 0 {
		t.Fatal("failed to locate an asset owned by node A")
	}

	ctx := context.Background()
	seededKey := SegmentKey{AssetID: assetOwnedByA, MediaRevision: 1, ProfileHash: "1080p", Track: "video", Index: 42}
	seededData := []byte("healthy-owner-segment")
	if err := localA.Put(ctx, seededKey, seededData); err != nil {
		t.Fatalf("localA.Put: %v", err)
	}

	// Put owner A into stall mode: 2 consecutive timeouts trip the breaker open.
	mode.Store(1)
	for i := 0; i < 2; i++ {
		k := SegmentKey{AssetID: assetOwnedByA, MediaRevision: 1, ProfileHash: "1080p", Track: "video", Index: i}
		if _, err := peerB.Get(ctx, k); !errors.Is(err, ErrNotFound) {
			t.Fatalf("miss %d err = %v, want ErrNotFound", i, err)
		}
	}
	if ownerHits.Load() != 2 {
		t.Fatalf("expected 2 requests to trip breaker, got %d", ownerHits.Load())
	}

	// Circuit is now OPEN: 10 consecutive misses AND a SyncReplicate Put must fast-fail
	// in < 50ms total without touching the stalled owner.
	start := time.Now()
	for i := 10; i < 20; i++ {
		k := SegmentKey{AssetID: assetOwnedByA, MediaRevision: 1, ProfileHash: "1080p", Track: "video", Index: i}
		if _, err := peerB.Get(ctx, k); !errors.Is(err, ErrNotFound) {
			t.Fatalf("open-circuit miss %d err = %v, want ErrNotFound", i, err)
		}
	}
	putDuringOpen := SegmentKey{AssetID: assetOwnedByA, MediaRevision: 1, ProfileHash: "1080p", Track: "video", Index: 99}
	if err := peerB.Put(ctx, putDuringOpen, []byte("local-only-while-open")); err != nil {
		t.Fatalf("Put during open circuit: %v", err)
	}
	elapsed := time.Since(start)
	if elapsed >= 50*time.Millisecond {
		t.Fatalf("open-circuit misses + Put took %v, want < 50ms fast-fail", elapsed)
	}
	if ownerHits.Load() != 2 {
		t.Fatalf("open circuit sent requests to dead peer: ownerHits=%d, want 2", ownerHits.Load())
	}

	// Advance clock past cooldown while peer returns 503: single half-open probe fails and reopens circuit.
	mode.Store(2)
	advanceClock(16 * time.Second)

	probeKey := SegmentKey{AssetID: assetOwnedByA, MediaRevision: 1, ProfileHash: "1080p", Track: "video", Index: 30}
	if _, err := peerB.Get(ctx, probeKey); !errors.Is(err, ErrNotFound) {
		t.Fatalf("half-open failing probe err = %v, want ErrNotFound", err)
	}
	if ownerHits.Load() != 3 {
		t.Fatalf("expected exactly 1 half-open probe (ownerHits=3), got %d", ownerHits.Load())
	}
	// Immediately after failed probe, circuit must be OPEN again (zero peer hits).
	if _, err := peerB.Get(ctx, SegmentKey{AssetID: assetOwnedByA, MediaRevision: 1, ProfileHash: "1080p", Track: "video", Index: 31}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("reopened circuit err = %v, want ErrNotFound", err)
	}
	if ownerHits.Load() != 3 {
		t.Fatalf("reopened circuit should not hit peer, ownerHits=%d", ownerHits.Load())
	}

	// Peer recovers; advance clock past cooldown -> half-open probe succeeds and closes circuit!
	mode.Store(0)
	advanceClock(16 * time.Second)

	got, err := peerB.Get(ctx, seededKey)
	if err != nil || !bytes.Equal(got, seededData) {
		t.Fatalf("recovery half-open Get = (%q, %v), want (%q, nil)", string(got), err, string(seededData))
	}
	if ownerHits.Load() != 4 {
		t.Fatalf("expected 4 total hits after recovery probe, got %d", ownerHits.Load())
	}

	// Verify circuit is now CLOSED by fetching another key from owner A.
	seededKey2 := SegmentKey{AssetID: assetOwnedByA, MediaRevision: 1, ProfileHash: "1080p", Track: "video", Index: 43}
	if err := localA.Put(ctx, seededKey2, []byte("closed-circuit-hit")); err != nil {
		t.Fatalf("localA.Put 2: %v", err)
	}
	got2, err := peerB.Get(ctx, seededKey2)
	if err != nil || string(got2) != "closed-circuit-hit" {
		t.Fatalf("closed-circuit Get = (%q, %v)", string(got2), err)
	}
	if ownerHits.Load() != 5 {
		t.Fatalf("expected 5 total hits after closed-circuit fetch, got %d", ownerHits.Load())
	}

	// Concurrent half-open race test: trip breaker again via 503, then fire 16 concurrent Gets right at cooldown boundary.
	mode.Store(2)
	for i := 50; i < 52; i++ {
		_, _ = peerB.Get(ctx, SegmentKey{AssetID: assetOwnedByA, MediaRevision: 1, ProfileHash: "1080p", Track: "video", Index: i})
	}
	hitsBeforeRace := ownerHits.Load()
	mode.Store(1) // stall so concurrent goroutines overlap while probe is in flight
	advanceClock(16 * time.Second)

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, _ = peerB.Get(ctx, SegmentKey{AssetID: assetOwnedByA, MediaRevision: 1, ProfileHash: "1080p", Track: "video", Index: 60 + idx})
		}(i)
	}
	wg.Wait()
	if delta := ownerHits.Load() - hitsBeforeRace; delta != 1 {
		t.Fatalf("expected exactly 1 concurrent half-open probe, got %d", delta)
	}
}

func TestPeerStoreUnifiedStreamKeyAndBackupOwnerFailover(t *testing.T) {
	auth := newTestAuthenticator(t, "0123456789abcdef0123456789abcdef-failover-secret")

	localA, _ := NewRingStore(4<<20, "")
	localB, _ := NewRingStore(4<<20, "")
	localC, _ := NewRingStore(4<<20, "")

	var peerA, peerB, peerC *PeerStore
	var failA atomic.Bool

	srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failA.Load() {
			http.Error(w, "primary down", http.StatusBadGateway)
			return
		}
		peerA.ServeInternalSegment(w, r)
	}))
	defer srvA.Close()

	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peerB.ServeInternalSegment(w, r)
	}))
	defer srvB.Close()

	srvC := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peerC.ServeInternalSegment(w, r)
	}))
	defer srvC.Close()

	allPeers := []string{srvA.URL, srvB.URL, srvC.URL}
	var err error
	peerA, err = NewPeerStore(localA, PeerConfig{SelfURL: srvA.URL, PeerURLs: allPeers, Auth: auth, NodeID: "node-a", HTTPClient: srvA.Client(), BreakerThreshold: 1})
	if err != nil {
		t.Fatalf("NewPeerStore A: %v", err)
	}
	peerB, err = NewPeerStore(localB, PeerConfig{SelfURL: srvB.URL, PeerURLs: allPeers, Auth: auth, NodeID: "node-b", HTTPClient: srvB.Client(), BreakerThreshold: 1})
	if err != nil {
		t.Fatalf("NewPeerStore B: %v", err)
	}
	peerC, err = NewPeerStore(localC, PeerConfig{SelfURL: srvC.URL, PeerURLs: allPeers, Auth: auth, NodeID: "node-c", HTTPClient: srvC.Client(), BreakerThreshold: 1})
	if err != nil {
		t.Fatalf("NewPeerStore C: %v", err)
	}

	// Verify StreamOwnerKey matches computeRouter canonical format "stream:<assetID>:<mediaRev>:<profileHash>:<track>".
	sampleKey := SegmentKey{AssetID: 42, MediaRevision: 3, ProfileHash: "1080p-8m", Track: "video", Index: 9}
	if got := StreamOwnerKey(sampleKey); got != "stream:42:3:1080p-8m:video" {
		t.Fatalf("StreamOwnerKey = %q, want stream:42:3:1080p-8m:video", got)
	}
	// All segments of the same stream map to the exact same owner URL.
	initSameStream := sampleKey
	initSameStream.Index = -1
	if peerB.OwnerURL(sampleKey) != peerB.OwnerURL(initSameStream) {
		t.Fatalf("init and media segments of same stream mapped to different owners: %q vs %q",
			peerB.OwnerURL(sampleKey), peerB.OwnerURL(initSameStream))
	}

	// Find a stream whose primary owner is srvA and clockwise backup owner is srvC.
	var targetKey SegmentKey
	found := false
	for id := int64(1); id <= 4000; id++ {
		k := SegmentKey{AssetID: id, MediaRevision: 1, ProfileHash: "1080p-h264", Track: "video", Index: 0}
		owners := peerB.ring.OwnersForKey(StreamOwnerKey(k), 2)
		if len(owners) == 2 && owners[0] == srvA.URL && owners[1] == srvC.URL {
			targetKey = k
			found = true
			break
		}
	}
	if !found {
		t.Fatal("failed to locate stream with primary=srvA and backup=srvC")
	}

	// Seed backup owner C with the segment (e.g. after compute failover ran on C).
	ctx := context.Background()
	wantPayload := []byte("backup-owner-segment-payload")
	if err := localC.Put(ctx, targetKey, wantPayload); err != nil {
		t.Fatalf("localC.Put: %v", err)
	}

	// 1) Primary returns HTTP 502: peerB must fail over to backup owner C in the same Get!
	failA.Store(true)
	got, err := peerB.Get(ctx, targetKey)
	if err != nil || !bytes.Equal(got, wantPayload) {
		t.Fatalf("peerB.Get failover on 502 = (%q, %v), want %q", string(got), err, string(wantPayload))
	}

	// 2) Primary's circuit is now OPEN (threshold=1): next key on the same stream must
	// skip primary immediately and fetch from backup owner C via HealthyOwnersForKey.
	targetKey2 := targetKey
	targetKey2.Index = 1
	wantPayload2 := []byte("backup-owner-open-circuit-payload")
	if err := localC.Put(ctx, targetKey2, wantPayload2); err != nil {
		t.Fatalf("localC.Put 2: %v", err)
	}
	got2, err := peerB.Get(ctx, targetKey2)
	if err != nil || !bytes.Equal(got2, wantPayload2) {
		t.Fatalf("peerB.Get failover on open circuit = (%q, %v), want %q", string(got2), err, string(wantPayload2))
	}
}

func TestPeerStorePropagatesRequestIDOnFetchAndReplicate(t *testing.T) {
	auth := newTestAuthenticator(t, "0123456789abcdef0123456789abcdef-reqid-propagation")

	localOwner, err := NewRingStore(4<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore owner: %v", err)
	}
	localEdge, err := NewRingStore(4<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore edge: %v", err)
	}

	var (
		mu         sync.Mutex
		putReqIDs  []string
		getReqIDs  []string
		ownerStore *PeerStore
	)
	ownerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		switch r.Method {
		case http.MethodPut:
			putReqIDs = append(putReqIDs, r.Header.Get(reqid.Header))
		case http.MethodGet:
			getReqIDs = append(getReqIDs, r.Header.Get(reqid.Header))
		}
		mu.Unlock()
		ownerStore.ServeInternalSegment(w, r)
	}))
	defer ownerSrv.Close()

	// Find a selfURL where ownerSrv is the primary owner for key.
	key := SegmentKey{AssetID: 505, MediaRevision: 1, ProfileHash: "1080p", Track: "video", Index: 0}
	var edgeStore *PeerStore
	for attempt := 0; attempt < 4096; attempt++ {
		selfURL := "http://edge-reqid-" + strconv.Itoa(attempt) + ".invalid:8096"
		peers := []string{selfURL, ownerSrv.URL}
		candOwner, err := NewPeerStore(localOwner, PeerConfig{SelfURL: ownerSrv.URL, PeerURLs: peers, Auth: auth, NodeID: "owner"})
		if err != nil {
			t.Fatalf("NewPeerStore owner: %v", err)
		}
		candEdge, err := NewPeerStore(localEdge, PeerConfig{SelfURL: selfURL, PeerURLs: peers, Auth: auth, NodeID: "edge", HTTPClient: ownerSrv.Client()})
		if err != nil {
			t.Fatalf("NewPeerStore edge: %v", err)
		}
		if candEdge.OwnerURL(key) == ownerSrv.URL {
			ownerStore = candOwner
			edgeStore = candEdge
			break
		}
	}
	if edgeStore == nil {
		t.Fatal("failed to construct ring mapping key to ownerSrv")
	}

	// 1. Async Put replication carries X-Request-Id from caller ctx.
	putCtx := reqid.WithContext(context.Background(), "trace-seg-put-11")
	if err := edgeStore.Put(putCtx, key, []byte("replicated-segment")); err != nil {
		t.Fatalf("edgeStore.Put: %v", err)
	}
	if err := edgeStore.WaitReplications(context.Background()); err != nil {
		t.Fatalf("WaitReplications: %v", err)
	}

	// 2. Peer Get fetch carries X-Request-Id from caller ctx.
	keyFetch := key
	keyFetch.Index = 1
	if err := localOwner.Put(context.Background(), keyFetch, []byte("owner-hosted-segment")); err != nil {
		t.Fatalf("localOwner.Put: %v", err)
	}
	getCtx := reqid.WithContext(context.Background(), "trace-seg-get-22")
	got, err := edgeStore.Get(getCtx, keyFetch)
	if err != nil || string(got) != "owner-hosted-segment" {
		t.Fatalf("edgeStore.Get = (%q, %v), want owner-hosted-segment", string(got), err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(putReqIDs) != 1 || putReqIDs[0] != "trace-seg-put-11" {
		t.Fatalf("peer PUT X-Request-Id = %v, want [trace-seg-put-11]", putReqIDs)
	}
	if len(getReqIDs) != 1 || getReqIDs[0] != "trace-seg-get-22" {
		t.Fatalf("peer GET X-Request-Id = %v, want [trace-seg-get-22]", getReqIDs)
	}
}

func TestPeerStoreDefaultHTTPTransportPoolSizing(t *testing.T) {
	store, err := NewPeerStore(nil, PeerConfig{
		SelfURL: "http://node-a:8096",
	})
	if err != nil {
		t.Fatalf("NewPeerStore: %v", err)
	}
	tr, ok := store.httpClient.Transport.(*http.Transport)
	if !ok || tr == nil {
		t.Fatalf("expected dedicated *http.Transport, got %T", store.httpClient.Transport)
	}
	if tr == http.DefaultTransport {
		t.Fatal("default peer HTTPClient must clone http.DefaultTransport instead of mutating it in place")
	}
	if tr.MaxIdleConns != 256 || tr.MaxIdleConnsPerHost != 64 {
		t.Fatalf("transport pool = (MaxIdleConns=%d, MaxIdleConnsPerHost=%d), want (256, 64)",
			tr.MaxIdleConns, tr.MaxIdleConnsPerHost)
	}
}

func TestPeerStoreCircuitBreakerHandles404VsUnexpected4xx(t *testing.T) {
	auth := newTestAuthenticator(t, "0123456789abcdef0123456789abcdef-4xx-breaker-secret")

	var clockMu sync.Mutex
	cur := time.Now().UTC()
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return cur
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		cur = cur.Add(d)
		clockMu.Unlock()
	}

	var statusCode atomic.Int32
	statusCode.Store(http.StatusNotFound)
	var ownerHits atomic.Int64

	srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ownerHits.Add(1)
		w.WriteHeader(int(statusCode.Load()))
	}))
	defer srvA.Close()

	selfB := "http://node-b-4xx.local:8096"
	peerB, err := NewPeerStore(nil, PeerConfig{
		SelfURL:          selfB,
		PeerURLs:         []string{srvA.URL},
		Auth:             auth,
		NodeID:           "node-b",
		HTTPClient:       srvA.Client(),
		FetchTimeout:     time.Second,
		BreakerThreshold: 2,
		BreakerCooldown:  15 * time.Second,
		Now:              nowFn,
	})
	if err != nil {
		t.Fatalf("NewPeerStore: %v", err)
	}

	var assetOwnedByA int64 = -1
	for id := int64(1); id <= 2000; id++ {
		if peerB.OwnerURL(SegmentKey{AssetID: id, MediaRevision: 1, ProfileHash: "1080p", Track: "video", Index: 0}) == srvA.URL {
			assetOwnedByA = id
			break
		}
	}
	if assetOwnedByA < 0 {
		t.Fatal("failed to locate an asset owned by srvA")
	}

	ctx := context.Background()

	// Repeated 404s are normal cache misses and must NOT trip the circuit breaker.
	for i := 0; i < 5; i++ {
		k := SegmentKey{AssetID: assetOwnedByA, MediaRevision: 1, ProfileHash: "1080p", Track: "video", Index: i}
		if _, err := peerB.Get(ctx, k); !errors.Is(err, ErrNotFound) {
			t.Fatalf("404 Get %d err = %v, want ErrNotFound", i, err)
		}
	}
	if ownerHits.Load() != 5 {
		t.Fatalf("404s tripped breaker prematurely: ownerHits=%d, want 5", ownerHits.Load())
	}

	// Unexpected 401 (e.g., clock skew or secret mismatch) must count as failure and trip breaker at threshold=2.
	statusCode.Store(http.StatusUnauthorized)
	for i := 10; i < 15; i++ {
		k := SegmentKey{AssetID: assetOwnedByA, MediaRevision: 1, ProfileHash: "1080p", Track: "video", Index: i}
		if _, err := peerB.Get(ctx, k); !errors.Is(err, ErrNotFound) {
			t.Fatalf("401 Get %d err = %v, want ErrNotFound", i, err)
		}
	}
	if ownerHits.Load() != 7 {
		t.Fatalf("expected breaker to open after 2x 401 (total hits=7), got %d", ownerHits.Load())
	}

	// Advance past cooldown while peer returns 403: single half-open probe must fail and reopen
	// the breaker instead of leaving the probe unsettled and causing a probe storm.
	statusCode.Store(http.StatusForbidden)
	advance(16 * time.Second)
	for i := 20; i < 25; i++ {
		k := SegmentKey{AssetID: assetOwnedByA, MediaRevision: 1, ProfileHash: "1080p", Track: "video", Index: i}
		if _, err := peerB.Get(ctx, k); !errors.Is(err, ErrNotFound) {
			t.Fatalf("half-open 403 Get %d err = %v, want ErrNotFound", i, err)
		}
	}
	if ownerHits.Load() != 8 {
		t.Fatalf("half-open 403 caused probe storm: ownerHits=%d, want 8", ownerHits.Load())
	}

	// Advance past cooldown with 404: half-open probe settles cleanly as healthy (closes circuit).
	statusCode.Store(http.StatusNotFound)
	advance(16 * time.Second)
	for i := 30; i < 33; i++ {
		k := SegmentKey{AssetID: assetOwnedByA, MediaRevision: 1, ProfileHash: "1080p", Track: "video", Index: i}
		if _, err := peerB.Get(ctx, k); !errors.Is(err, ErrNotFound) {
			t.Fatalf("recovery 404 Get %d err = %v, want ErrNotFound", i, err)
		}
	}
	if ownerHits.Load() != 11 {
		t.Fatalf("expected circuit closed after 404 recovery probe (total hits=11), got %d", ownerHits.Load())
	}
}

func TestPeerStoreDeletePrefixInvalidatesRemotePeers(t *testing.T) {
	auth := newTestAuthenticator(t, "0123456789abcdef0123456789abcdef-delete-prefix-secret")

	localA, _ := NewRingStore(4<<20, "")
	localB, _ := NewRingStore(4<<20, "")
	localC, _ := NewRingStore(4<<20, "")

	var peerA, peerB, peerC *PeerStore
	var deletesA, deletesB, deletesC atomic.Int64

	srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			deletesA.Add(1)
		}
		peerA.ServeInternalSegment(w, r)
	}))
	defer srvA.Close()

	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			deletesB.Add(1)
		}
		peerB.ServeInternalSegment(w, r)
	}))
	defer srvB.Close()

	srvC := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			deletesC.Add(1)
		}
		peerC.ServeInternalSegment(w, r)
	}))
	defer srvC.Close()

	allPeers := []string{srvA.URL, srvB.URL, srvC.URL}
	var err error
	peerA, err = NewPeerStore(localA, PeerConfig{SelfURL: srvA.URL, PeerURLs: allPeers, Auth: auth, NodeID: "node-a", HTTPClient: srvA.Client()})
	if err != nil {
		t.Fatalf("NewPeerStore A: %v", err)
	}
	peerB, err = NewPeerStore(localB, PeerConfig{SelfURL: srvB.URL, PeerURLs: allPeers, Auth: auth, NodeID: "node-b", HTTPClient: srvB.Client()})
	if err != nil {
		t.Fatalf("NewPeerStore B: %v", err)
	}
	peerC, err = NewPeerStore(localC, PeerConfig{SelfURL: srvC.URL, PeerURLs: allPeers, Auth: auth, NodeID: "node-c", HTTPClient: srvC.Client()})
	if err != nil {
		t.Fatalf("NewPeerStore C: %v", err)
	}

	ctx := context.Background()
	rev1Key := SegmentKey{AssetID: 88, MediaRevision: 1, ProfileHash: "1080p", Track: "video", Index: 0}
	rev2Key := SegmentKey{AssetID: 88, MediaRevision: 2, ProfileHash: "1080p", Track: "video", Index: 0}

	for _, local := range []*RingStore{localA, localB, localC} {
		if err := local.Put(ctx, rev1Key, []byte("rev1-data")); err != nil {
			t.Fatalf("local.Put rev1: %v", err)
		}
		if err := local.Put(ctx, rev2Key, []byte("rev2-data")); err != nil {
			t.Fatalf("local.Put rev2: %v", err)
		}
	}

	// DeletePrefix on peerA must invalidate rev1 on localA, localB, and localC without loop fan-out.
	if err := peerA.DeletePrefix(ctx, 88, 1); err != nil {
		t.Fatalf("peerA.DeletePrefix: %v", err)
	}
	if deletesA.Load() != 0 || deletesB.Load() != 1 || deletesC.Load() != 1 {
		t.Fatalf("DELETE fan-out counts = (A=%d, B=%d, C=%d), want (0, 1, 1)",
			deletesA.Load(), deletesB.Load(), deletesC.Load())
	}

	for name, local := range map[string]*RingStore{"A": localA, "B": localB, "C": localC} {
		if _, err := local.Get(ctx, rev1Key); !errors.Is(err, ErrNotFound) {
			t.Fatalf("local%s still had rev1 after DeletePrefix: err=%v", name, err)
		}
		got, err := local.Get(ctx, rev2Key)
		if err != nil || string(got) != "rev2-data" {
			t.Fatalf("local%s rev2 damaged: got=%q err=%v", name, string(got), err)
		}
	}

	// Unauthenticated DELETE must be rejected with 401.
	unauthDel, _ := http.NewRequestWithContext(ctx, http.MethodDelete, srvB.URL+internalPrefixPath(88, 2), nil)
	unauthResp, err := srvB.Client().Do(unauthDel)
	if err != nil {
		t.Fatalf("unauth DELETE: %v", err)
	}
	_ = unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth DELETE status = %d, want 401", unauthResp.StatusCode)
	}
	if got, err := localB.Get(ctx, rev2Key); err != nil || string(got) != "rev2-data" {
		t.Fatalf("unauth DELETE modified localB rev2: got=%q err=%v", string(got), err)
	}
}

func TestPeerStorePrimary404FallsBackToSecondaryOwner(t *testing.T) {
	ctx := context.Background()
	auth := newTestAuthenticator(t, "0123456789abcdef0123456789abcdef-secondary-404-secret")

	localA, _ := NewRingStore(4<<20, "")
	localB, _ := NewRingStore(4<<20, "")
	localC, _ := NewRingStore(4<<20, "")

	var peerA, peerB, peerC *PeerStore
	var hitsA, hitsC atomic.Int64

	srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitsA.Add(1)
		peerA.ServeInternalSegment(w, r)
	}))
	defer srvA.Close()

	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peerB.ServeInternalSegment(w, r)
	}))
	defer srvB.Close()

	srvC := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitsC.Add(1)
		peerC.ServeInternalSegment(w, r)
	}))
	defer srvC.Close()

	peers := []string{srvA.URL, srvB.URL, srvC.URL}
	var err error
	peerA, err = NewPeerStore(localA, PeerConfig{SelfURL: srvA.URL, PeerURLs: peers, Auth: auth, NodeID: "node-a"})
	if err != nil {
		t.Fatalf("NewPeerStore A: %v", err)
	}
	peerB, err = NewPeerStore(localB, PeerConfig{SelfURL: srvB.URL, PeerURLs: peers, Auth: auth, NodeID: "node-b", BreakerThreshold: 2})
	if err != nil {
		t.Fatalf("NewPeerStore B: %v", err)
	}
	peerC, err = NewPeerStore(localC, PeerConfig{SelfURL: srvC.URL, PeerURLs: peers, Auth: auth, NodeID: "node-c"})
	if err != nil {
		t.Fatalf("NewPeerStore C: %v", err)
	}

	// Locate a stream whose clockwise owners are [primary=srvA, secondary=srvC].
	var targetKey SegmentKey
	found := false
	for assetID := int64(1); assetID < 10000; assetID++ {
		cand := SegmentKey{AssetID: assetID, MediaRevision: 1, ProfileHash: "1080p", Track: "video", Index: 0}
		owners := peerB.ring.OwnersForKey(StreamOwnerKey(cand), 2)
		if len(owners) == 2 && owners[0] == srvA.URL && owners[1] == srvC.URL {
			targetKey = cand
			found = true
			break
		}
	}
	if !found {
		t.Fatal("failed to find stream with primary=srvA and secondary=srvC")
	}

	// Simulate a ring join where newly added primary A is cold (returns 404)
	// while previous owner C (now clockwise secondary) still holds the warm segment.
	want := []byte("warm-segment-held-by-secondary-owner")
	if err := localC.Put(ctx, targetKey, want); err != nil {
		t.Fatalf("localC.Put: %v", err)
	}

	got, err := peerB.Get(ctx, targetKey)
	if err != nil {
		t.Fatalf("peerB.Get primary-404 -> secondary-hit failed: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("got payload %q, want %q", string(got), string(want))
	}
	if hitsA.Load() != 1 || hitsC.Load() != 1 {
		t.Fatalf("expected 1 hit on primary A (404) and 1 hit on secondary C (200), got A=%d C=%d", hitsA.Load(), hitsC.Load())
	}
	if peerB.Stats().PeerHits != 1 {
		t.Fatalf("PeerHits = %d, want 1", peerB.Stats().PeerHits)
	}
	// Primary A returned 404 (normal cache miss), so its circuit breaker must stay closed.
	if allowed, isProbe := peerB.ring.Allow(srvA.URL); !allowed || isProbe {
		t.Fatalf("primary A circuit should remain closed after 404, got allowed=%v isProbe=%v", allowed, isProbe)
	}
}


