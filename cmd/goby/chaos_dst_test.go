package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/compute"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/kernel/ffmpeg"
	"github.com/moooyo/goby/internal/kernel/mediaframe"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/kernel/workerwire"
	"github.com/moooyo/goby/internal/mediaplane"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/bus"
	"github.com/moooyo/goby/internal/platform/segcache"
	"github.com/moooyo/goby/internal/platform/storage"
	"golang.org/x/crypto/bcrypt"
)

const (
	chaosSeedLo uint64 = 0x60b7c4a0
	chaosSeedHi uint64 = 0x20261210
)

func newChaosRNG(t *testing.T, salt uint64) *rand.Rand {
	t.Helper()
	lo := chaosSeedLo ^ salt
	hi := chaosSeedHi
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("chaos DST seed for reproduction: PCG(0x%x, 0x%x) [base=(0x%x, 0x%x) salt=0x%x]",
				lo, hi, chaosSeedLo, chaosSeedHi, salt)
		}
	})
	return rand.New(rand.NewPCG(lo, hi))
}

func deriveChaosRNG(parent *rand.Rand) *rand.Rand {
	return rand.New(rand.NewPCG(parent.Uint64(), parent.Uint64()))
}

// =============================================================================
// Test 1: Multi-Node Compute Owner Crash & Non-Sticky LB
// =============================================================================

const (
	chaosChunksPerSeg  = 4
	chaosChunkByteSize = 256
)

func chaosCanonicalInit(assetID int64) []byte {
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "GOBY-INIT-A%d:", assetID)
	for buf.Len() < 128 {
		buf.WriteByte('I')
	}
	return buf.Bytes()
}

// chaosCanonicalSegment produces a deterministic 4-chunk (1024-byte) byte
// signature identical across all homogeneous nodes for (assetID, segIndex).
func chaosCanonicalSegment(assetID int64, segIndex int) []byte {
	out := make([]byte, chaosChunksPerSeg*chaosChunkByteSize)
	for c := 0; c < chaosChunksPerSeg; c++ {
		off := c * chaosChunkByteSize
		hdr := fmt.Sprintf("GOBY-A%d-S%02d-C%d|", assetID, segIndex, c)
		copy(out[off:], hdr)
		for i := len(hdr); i < chaosChunkByteSize; i++ {
			out[off+i] = byte((int(assetID)*31 + segIndex*17 + c*13 + i) & 0xFF)
		}
	}
	// Stamp CRC32 over the first 1020 bytes into the final 4 bytes so any
	// truncation or cross-segment corruption is immediately detectable.
	sum := crc32.ChecksumIEEE(out[:len(out)-4])
	binary.BigEndian.PutUint32(out[len(out)-4:], sum)
	return out
}

type chaosProgressiveChunkRunner struct {
	maxSegIndex   int
	chunkDelay    time.Duration
	triggerSegIdx int
	midFlightCh   chan struct{}
	midFlightOnce *sync.Once
	holdOnTrigger bool
	starts        atomic.Int64
}

func (r *chaosProgressiveChunkRunner) RunStreamFrames(
	ctx context.Context,
	req compute.SegmentRequest,
	emitPart func(segIndex int, hdr mediaframe.Header, payload []byte, isFinal bool) error,
) error {
	emitChunk := func(segIndex int, chunk []byte, isFinal bool) error {
		return emitPart(segIndex, mediaframe.Header{}, chunk, isFinal)
	}
	r.starts.Add(1)
	if err := emitChunk(-1, chaosCanonicalInit(req.AssetID), true); err != nil {
		return err
	}
	start := req.SegmentIndex
	if start < 0 {
		start = 0
	}
	for idx := start; idx <= r.maxSegIndex; idx++ {
		full := chaosCanonicalSegment(req.AssetID, idx)
		for c := 0; c < chaosChunksPerSeg; c++ {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			chunk := full[c*chaosChunkByteSize : (c+1)*chaosChunkByteSize]
			isFinal := c == chaosChunksPerSeg-1
			if err := emitChunk(idx, chunk, isFinal); err != nil {
				return err
			}
			if r.midFlightCh != nil && idx == r.triggerSegIdx && c == 1 {
				r.midFlightOnce.Do(func() { close(r.midFlightCh) })
				if r.holdOnTrigger {
					// Keep the primary mid-chunk briefly so the crash lands mid-segment.
					timer := time.NewTimer(60 * time.Millisecond)
					select {
					case <-ctx.Done():
						timer.Stop()
						return ctx.Err()
					case <-timer.C:
					}
				}
			}
			if !isFinal && r.chunkDelay > 0 {
				timer := time.NewTimer(r.chunkDelay)
				select {
				case <-ctx.Done():
					timer.Stop()
					return ctx.Err()
				case <-timer.C:
				}
			}
		}
	}
	return nil
}

func TestChaosDST_MultiNodeComputeOwnerCrashAndNonStickyLB(t *testing.T) {
	rng := newChaosRNG(t, 0x01)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	mediaRoot := t.TempDir()
	relPath := "Movies/ChaosDST/feature.mp4"
	absPath := filepath.Join(mediaRoot, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(absPath), 0o750); err != nil {
		t.Fatalf("mkdir fixture dir: %v", err)
	}
	if err := os.WriteFile(absPath, buildSyntheticAVMP4(), 0o640); err != nil {
		t.Fatalf("write synthetic mp4: %v", err)
	}
	posixBackend, err := storage.NewPOSIXBackend(mediaRoot)
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}
	defer func() { _ = posixBackend.Close() }()

	const (
		assetID     int64 = 7701
		mediaRev    int32 = 1
		profileHash       = "1080p-h264"
		track             = "video"
		gridMS      int64 = 4000
		numClients        = 12
		numSegs           = 8
	)

	resolver := &staticAssetResolver{
		backend: posixBackend,
		assets: map[int64]mediaplane.AssetMeta{
			assetID: {
				AssetID:       assetID,
				ItemID:        7701,
				LibraryID:     1,
				RelPath:       relPath,
				FileSize:      4096,
				Container:     "mp4",
				DurationMS:    int64(numSegs) * gridMS,
				MediaRevision: mediaRev,
				Video:         &mediaplane.VideoTrackMeta{Index: 0, Codec: "h264", Width: 1920, Height: 1080},
			},
		},
	}

	srvs := make([]*httptest.Server, 3)
	peerURLs := make([]string, 3)
	for i := 0; i < 3; i++ {
		srvs[i] = httptest.NewUnstartedServer(nil)
		peerURLs[i] = "http://" + srvs[i].Listener.Addr().String()
	}

	sharedBus := bus.NewMemoryBus("chaos-dst-compute")
	defer func() { _ = sharedBus.Close() }()
	idRepo := identity.NewMemoryRepository()

	midFlightCh := make(chan struct{})
	var midFlightOnce sync.Once

	nodes := make([]*Node, 3)
	segCaches := make([]*segcache.RingStore, 3)
	runners := make([]*chaosProgressiveChunkRunner, 3)
	closed := make([]bool, 3)

	for i := 0; i < 3; i++ {
		nodeID := fmt.Sprintf("goby-dst-%d", i)
		store, err := segcache.NewRingStore(16<<20, "")
		if err != nil {
			t.Fatalf("NewRingStore[%d]: %v", i, err)
		}
		segCaches[i] = store
		runners[i] = &chaosProgressiveChunkRunner{
			maxSegIndex:   numSegs - 1,
			chunkDelay:    2 * time.Millisecond,
			triggerSegIdx: 2,
			midFlightCh:   midFlightCh,
			midFlightOnce: &midFlightOnce,
		}
		node, err := NewNode(Config{
			NodeID:             nodeID,
			TicketSecret:       testTicketSecret,
			WorkerSharedSecret: testClusterWorkerSecret,
			InternalURL:        peerURLs[i],
			PeerURLs:           peerURLs,
			TranscodeGridMS:    gridMS,
			SegCacheMaxMB:      16,
		}, Dependencies{
			Bus:             sharedBus,
			Segments:        store,
			IdentityRepo:    idRepo,
			IdentityOpts:    []identity.Option{identity.WithBcryptCost(bcrypt.MinCost)},
			AssetResolver:   resolver,
			TranscodeRunner: runners[i],
			SchedulerConfig: compute.SchedulerConfig{
				MaxPoolSlots:      16,
				SeekDebounce:      -1,
				LookaheadSegments: 4,
				IdleTimeout:       10 * time.Second,
			},
		})
		if err != nil {
			t.Fatalf("NewNode[%d]: %v", i, err)
		}
		if err := node.Start(ctx); err != nil {
			t.Fatalf("node[%d].Start: %v", i, err)
		}
		nodes[i] = node
		srvs[i].Config.Handler = node.Handler()
		srvs[i].Start()
	}

	t.Cleanup(func() {
		for i := 0; i < 3; i++ {
			if !closed[i] {
				srvs[i].Close()
				_ = nodes[i].Close(context.Background())
				closed[i] = true
			}
		}
	})

	ownerKey := computeOwnerKey(assetID, mediaRev, profileHash, track)
	owners := nodes[0].ComputeRing().OwnersForKey(ownerKey, 3)
	if len(owners) != 3 {
		t.Fatalf("expected 3 ring owners, got %v", owners)
	}
	urlToIdx := map[string]int{peerURLs[0]: 0, peerURLs[1]: 1, peerURLs[2]: 2}
	primaryIdx := urlToIdx[owners[0]]
	backupIdx := urlToIdx[owners[1]]
	thirdIdx := urlToIdx[owners[2]]
	runners[primaryIdx].holdOnTrigger = true
	surviving := []int{backupIdx, thirdIdx}

	// Mint 12 distinct session tickets valid across all 3 homogeneous nodes.
	tokens := make([]string, numClients)
	for c := 0; c < numClients; c++ {
		tok, _, err := nodes[0].MediaPlane().MintAssetTicket(ticket.Claims{
			SessionID:      int64(1000 + c),
			UserID:         int64(100 + c),
			AssetID:        assetID,
			MediaRevision:  mediaRev,
			AllowTranscode: true,
		}, 5*time.Minute)
		if err != nil {
			t.Fatalf("MintAssetTicket[%d]: %v", c, err)
		}
		tokens[c] = tok
	}

	httpClient := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			MaxIdleConns:        64,
			MaxIdleConnsPerHost: 32,
		},
	}
	defer httpClient.CloseIdleConnections()

	doFetch := func(nodeIdx int, tok, segPath string) (int, []byte, error) {
		u := fmt.Sprintf("%s/media/v1/assets/%d/transcode/%s/%s?%s=%s",
			peerURLs[nodeIdx], assetID, profileHash, segPath, ticket.QueryParam, tok)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return 0, nil, err
		}
		resp, err := httpClient.Do(req)
		if err != nil {
			return 0, nil, err
		}
		body, rerr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode, body, rerr
	}

	// Phase 1: Launch 12 concurrent non-sticky clients; kill the primary Compute
	// Owner mid-chunk as soon as trigger segment 2 hits chunk 1 on primary.
	var killingPrimary atomic.Bool
	var phase1WG sync.WaitGroup
	var phase1ErrMu sync.Mutex
	var phase1Errors []string

	recordPhase1Err := func(msg string) {
		phase1ErrMu.Lock()
		phase1Errors = append(phase1Errors, msg)
		phase1ErrMu.Unlock()
	}

	for c := 0; c < numClients; c++ {
		clientIdx := c
		clientRNG := deriveChaosRNG(rng)
		phase1WG.Add(1)
		go func() {
			defer phase1WG.Done()
			// Start with seg 0..2 sequentially so triggerSegIdx=2 reliably hits primary mid-flight,
			// followed by non-sticky random seeks across 0..7.
			seq := []int{0, 1, 2, clientRNG.IntN(numSegs), clientRNG.IntN(numSegs)}
			for _, segIdx := range seq {
				// Route through surviving nodes once primary crash begins, or all 3 beforehand.
				var targetNode int
				if killingPrimary.Load() {
					targetNode = surviving[clientRNG.IntN(len(surviving))]
				} else {
					targetNode = clientRNG.IntN(3)
				}
				status, body, derr := doFetch(targetNode, tokens[clientIdx], fmt.Sprintf("seg/%d.m4s", segIdx))
				if derr != nil || status != http.StatusOK {
					// Transient transport failure or 5xx is ONLY permissible once primary crash starts.
					if !killingPrimary.Load() {
						recordPhase1Err(fmt.Sprintf("client %d pre-kill seg/%d via node %d failed: status=%d err=%v",
							clientIdx, segIdx, targetNode, status, derr))
					}
					continue
				}
				want := chaosCanonicalSegment(assetID, segIdx)
				if !bytes.Equal(body, want) {
					// A client reading directly from a mid-crash chunked stream may receive a
					// clean prefix once killingPrimary starts, but MUST NEVER see corrupted bytes
					// and MUST NEVER see a partial payload before the crash begins.
					if !killingPrimary.Load() || !bytes.HasPrefix(want, body) {
						recordPhase1Err(fmt.Sprintf("client %d seg/%d corrupted payload (%d bytes, want %d, killing=%v)",
							clientIdx, segIdx, len(body), len(want), killingPrimary.Load()))
					}
				}
			}
		}()
	}

	// Wait until primary Compute Owner is mid-chunk on segment 2, then abruptly kill it!
	select {
	case <-midFlightCh:
	case <-ctx.Done():
		t.Fatalf("timed out waiting for primary compute owner mid-chunk signal")
	}

	killingPrimary.Store(true)
	srvs[primaryIdx].CloseClientConnections()
	srvs[primaryIdx].Close()
	if err := nodes[primaryIdx].Close(context.Background()); err != nil {
		t.Fatalf("close primary compute owner node[%d]: %v", primaryIdx, err)
	}
	closed[primaryIdx] = true

	phase1WG.Wait()
	if len(phase1Errors) > 0 {
		t.Fatalf("phase 1 unexpected errors:\n%s", strings.Join(phase1Errors, "\n"))
	}

	// Phase 2: Post-kill non-sticky LB storm across surviving nodes.
	// Every single request MUST succeed with HTTP 200 and exact canonical segment bytes (0 5xx!).
	var phase2WG sync.WaitGroup
	var phase2ErrMu sync.Mutex
	var phase2Errors []string
	var phase2Total atomic.Int64

	recordPhase2Err := func(msg string) {
		phase2ErrMu.Lock()
		phase2Errors = append(phase2Errors, msg)
		phase2ErrMu.Unlock()
	}

	for c := 0; c < numClients; c++ {
		clientIdx := c
		clientRNG := deriveChaosRNG(rng)
		phase2WG.Add(1)
		go func() {
			defer phase2WG.Done()
			// Fetch init.mp4 + 12 non-sticky random/sequential segments across 0..7.
			if status, body, derr := doFetch(surviving[clientRNG.IntN(len(surviving))], tokens[clientIdx], "init.mp4"); derr != nil || status != http.StatusOK {
				recordPhase2Err(fmt.Sprintf("client %d init.mp4 failed: status=%d err=%v", clientIdx, status, derr))
			} else if !bytes.Equal(body, chaosCanonicalInit(assetID)) {
				recordPhase2Err(fmt.Sprintf("client %d init.mp4 corrupted (%d bytes)", clientIdx, len(body)))
			}
			for step := 0; step < 12; step++ {
				segIdx := step % numSegs
				if step >= numSegs {
					segIdx = clientRNG.IntN(numSegs) // random seek
				}
				targetNode := surviving[clientRNG.IntN(len(surviving))]
				status, body, derr := doFetch(targetNode, tokens[clientIdx], fmt.Sprintf("seg/%d.m4s", segIdx))
				if derr != nil || status != http.StatusOK {
					recordPhase2Err(fmt.Sprintf("client %d post-kill seg/%d via node %d failed: status=%d err=%v",
						clientIdx, segIdx, targetNode, status, derr))
					continue
				}
				want := chaosCanonicalSegment(assetID, segIdx)
				if !bytes.Equal(body, want) {
					recordPhase2Err(fmt.Sprintf("client %d post-kill seg/%d via node %d payload mismatch: got %dB want %dB",
						clientIdx, segIdx, targetNode, len(body), len(want)))
					continue
				}
				phase2Total.Add(1)
			}
		}()
	}
	phase2WG.Wait()

	if len(phase2Errors) > 0 {
		t.Fatalf("phase 2 post-kill invariant violated (%d errors):\n%s", len(phase2Errors), strings.Join(phase2Errors, "\n"))
	}
	if phase2Total.Load() != int64(numClients*12) {
		t.Fatalf("phase 2 succeeded count = %d, want %d", phase2Total.Load(), numClients*12)
	}

	// Invariant 2: Inspect every surviving node's segcache; ZERO truncated or corrupted partial segments.
	verifiedSegments := make(map[int]bool)
	for _, nodeIdx := range surviving {
		initKey := segcache.SegmentKey{
			AssetID: assetID, MediaRevision: mediaRev, ProfileHash: profileHash, Track: track, Index: -1,
		}
		if gotInit, gerr := segCaches[nodeIdx].Get(ctx, initKey); gerr == nil {
			if !bytes.Equal(gotInit, chaosCanonicalInit(assetID)) {
				t.Fatalf("node[%d] segcache init.mp4 corrupted (%d bytes)", nodeIdx, len(gotInit))
			}
		}
		for segIdx := 0; segIdx < numSegs; segIdx++ {
			k := segcache.SegmentKey{
				AssetID: assetID, MediaRevision: mediaRev, ProfileHash: profileHash, Track: track, Index: segIdx,
			}
			got, gerr := segCaches[nodeIdx].Get(ctx, k)
			if gerr != nil {
				continue
			}
			want := chaosCanonicalSegment(assetID, segIdx)
			if !bytes.Equal(got, want) {
				t.Fatalf("node[%d] segcache seg/%d corrupted/truncated: got %dB, want %dB", nodeIdx, segIdx, len(got), len(want))
			}
			verifiedSegments[segIdx] = true
		}
	}
	if len(verifiedSegments) != numSegs {
		t.Fatalf("expected all %d canonical segments verified in surviving segcaches, verified %d", numSegs, len(verifiedSegments))
	}

	// Invariant 3: Release all client sessions and verify UsedSlots == 0 and ActiveStreams == 0 on all surviving nodes.
	for _, nodeIdx := range surviving {
		for c := 0; c < numClients; c++ {
			nodes[nodeIdx].Scheduler().ReleaseSession(int64(1000 + c))
		}
	}
	for _, nodeIdx := range surviving {
		idx := nodeIdx
		waitUntil(t, 5*time.Second, func() bool {
			st := nodes[idx].Scheduler().Stats()
			return st.UsedSlots == 0 && st.ActiveStreams == 0
		})
		st := nodes[idx].Scheduler().Stats()
		if st.UsedSlots != 0 || st.ActiveStreams != 0 {
			t.Fatalf("node[%d] leaked compute resources after release: %+v", idx, st)
		}
	}
}

// =============================================================================
// Test 2: Multi-Worker Busy, Draining, and Mid-Stream Connection Drop Chaos
// =============================================================================

type chaosCountingWorkerRepo struct {
	inner *compute.MemoryWorkerRepo

	upsertCalls       atomic.Int64
	markDrainingCalls atomic.Int64
	deleteCalls       atomic.Int64
	listActiveCalls   atomic.Int64
}

func (r *chaosCountingWorkerRepo) UpsertHeartbeat(ctx context.Context, rec compute.WorkerRecord) error {
	r.upsertCalls.Add(1)
	return r.inner.UpsertHeartbeat(ctx, rec)
}

func (r *chaosCountingWorkerRepo) MarkDraining(ctx context.Context, workerID string, draining bool) error {
	r.markDrainingCalls.Add(1)
	return r.inner.MarkDraining(ctx, workerID, draining)
}

func (r *chaosCountingWorkerRepo) Delete(ctx context.Context, workerID string) error {
	r.deleteCalls.Add(1)
	return r.inner.Delete(ctx, workerID)
}

func (r *chaosCountingWorkerRepo) ListActive(ctx context.Context, staleCutoff time.Time) ([]compute.WorkerRecord, error) {
	r.listActiveCalls.Add(1)
	return r.inner.ListActive(ctx, staleCutoff)
}

type chaosAtomicClock struct {
	ns atomic.Int64
}

func newChaosAtomicClock(start time.Time) *chaosAtomicClock {
	c := &chaosAtomicClock{}
	c.ns.Store(start.UTC().UnixNano())
	return c
}

func (c *chaosAtomicClock) Now() time.Time {
	return time.Unix(0, c.ns.Load()).UTC()
}

func (c *chaosAtomicClock) Advance(d time.Duration) {
	c.ns.Add(int64(d))
}

type chaosWorkerNode struct {
	id       string
	maxSlots int
	auth     *workerwire.Authenticator
	clock    *chaosAtomicClock

	mode      string // "busy_recover" | "drain_midrun" | "crash_attempt1"
	forceBusy atomic.Bool
	draining  atomic.Bool

	attempts   atomic.Int64
	busyRejs   atomic.Int64
	drainRejs  atomic.Int64
	crashDrops atomic.Int64
	successes  atomic.Int64
	inUse      atomic.Int32

	sem chan struct{}
	srv *httptest.Server
}

func newChaosWorkerNode(t *testing.T, id, mode string, maxSlots int, auth *workerwire.Authenticator, clock *chaosAtomicClock) *chaosWorkerNode {
	t.Helper()
	wn := &chaosWorkerNode{
		id:       id,
		maxSlots: maxSlots,
		auth:     auth,
		clock:    clock,
		mode:     mode,
		sem:      make(chan struct{}, maxSlots),
	}
	wn.srv = httptest.NewServer(http.HandlerFunc(wn.handle))
	t.Cleanup(wn.srv.Close)
	return wn
}

func (w *chaosWorkerNode) handle(rw http.ResponseWriter, r *http.Request) {
	if r.URL.Path != compute.RemoteWorkerWindowPath {
		http.NotFound(rw, r)
		return
	}
	rawSpec := r.Header.Get(compute.HeaderJobSpec)
	if _, err := w.auth.VerifyRequest(r, compute.JobSpecDigestHex([]byte(rawSpec)), w.clock.Now()); err != nil {
		http.Error(rw, "unauthorized", http.StatusUnauthorized)
		return
	}
	var hdr workerwire.WindowJobHeader
	if err := json.Unmarshal([]byte(rawSpec), &hdr); err != nil {
		http.Error(rw, "invalid spec", http.StatusBadRequest)
		return
	}

	attempt := w.attempts.Add(1)

	// Drain chaos: worker returns 503 + X-Goby-Worker-Reason: draining.
	if w.draining.Load() {
		w.drainRejs.Add(1)
		rw.Header().Set("Retry-After", "2")
		rw.Header().Set(workerwire.HeaderWorkerFreeSlots, "0")
		rw.Header().Set(workerwire.HeaderWorkerReason, workerwire.WorkerReasonDraining)
		http.Error(rw, "worker draining", http.StatusServiceUnavailable)
		return
	}

	// Pre-first-frame abrupt TCP drop chaos on attempt 1.
	if w.mode == "crash_attempt1" && attempt == 1 {
		w.crashDrops.Add(1)
		if hj, ok := rw.(http.Hijacker); ok {
			if conn, _, err := hj.Hijack(); err == nil {
				_ = conn.Close()
				return
			}
		}
		http.Error(rw, "simulated crash", http.StatusBadGateway)
		return
	}

	// Busy cooldown chaos: return 503 slots_busy when forced or on attempt 1.
	if (w.mode == "busy_recover" && attempt == 1) || w.forceBusy.Load() {
		w.busyRejs.Add(1)
		rw.Header().Set("Retry-After", "1")
		rw.Header().Set(workerwire.HeaderWorkerFreeSlots, "0")
		rw.Header().Set(workerwire.HeaderWorkerReason, workerwire.WorkerReasonSlotsBusy)
		http.Error(rw, "slots busy", http.StatusServiceUnavailable)
		return
	}

	// Worker-owned local slot admission (zero DB writes).
	select {
	case w.sem <- struct{}{}:
	default:
		w.busyRejs.Add(1)
		rw.Header().Set("Retry-After", "1")
		rw.Header().Set(workerwire.HeaderWorkerFreeSlots, "0")
		rw.Header().Set(workerwire.HeaderWorkerReason, workerwire.WorkerReasonSlotsBusy)
		http.Error(rw, "slots busy", http.StatusServiceUnavailable)
		return
	}
	used := int(w.inUse.Add(1))
	defer func() {
		w.inUse.Add(-1)
		<-w.sem
	}()

	_, _ = io.Copy(io.Discard, r.Body)

	free := w.maxSlots - used
	if free < 0 {
		free = 0
	}
	rw.Header().Set("Content-Type", mediaframe.ContentType)
	rw.Header().Set(workerwire.HeaderWorkerFreeSlots, strconv.Itoa(free))
	rw.WriteHeader(http.StatusOK)

	flusher, _ := rw.(http.Flusher)
	mw := mediaframe.NewWriter(rw)
	emit := func(hdr mediaframe.Header, payload []byte) error {
		if err := mw.WriteFrame(hdr, payload); err != nil {
			return err
		}
		if flusher != nil {
			flusher.Flush()
		}
		return nil
	}

	_ = emit(mediaframe.Header{Type: mediaframe.TypeInit, SegIndex: mediaframe.NoSegment, PartIndex: mediaframe.NoPart}, []byte("init-ok:"+w.id))
	segIdx := uint32(hdr.StartSegment)
	_ = emit(mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagVideo | mediaframe.FlagIDR, SegIndex: segIdx, PartIndex: 0}, []byte("chunk0:"))
	_ = emit(mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagVideo, SegIndex: segIdx, PartIndex: 1}, []byte("chunk1:"))
	_ = emit(mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagVideo | mediaframe.FlagFinalPart, SegIndex: segIdx, PartIndex: 2}, []byte(fmt.Sprintf("seg-%d-final", segIdx)))
	_ = emit(mediaframe.Header{Type: mediaframe.TypeEOS, Flags: mediaframe.FlagFinalPart, SegIndex: mediaframe.NoSegment, PartIndex: mediaframe.NoPart}, nil)
	w.successes.Add(1)
}

func TestChaosDST_MultiWorkerBusyDrainingAndMidStreamDeath(t *testing.T) {
	rng := newChaosRNG(t, 0x02)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	auth, err := workerwire.NewAuthenticator([]byte(testClusterWorkerSecret))
	if err != nil {
		t.Fatalf("NewAuthenticator: %v", err)
	}
	clock := newChaosAtomicClock(time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC))

	countingRepo := &chaosCountingWorkerRepo{inner: compute.NewMemoryWorkerRepo()}
	memBus := bus.NewMemoryBus("chaos-workers")
	defer func() { _ = memBus.Close() }()

	reg := compute.NewWorkerRegistry(countingRepo, memBus, 5*time.Minute)
	reg.SetClock(clock.Now)
	defer func() { _ = reg.Close() }()

	worker1 := newChaosWorkerNode(t, "worker-1-busy", "busy_recover", 8, auth, clock)
	worker2 := newChaosWorkerNode(t, "worker-2-drain", "drain_midrun", 8, auth, clock)
	worker3 := newChaosWorkerNode(t, "worker-3-crash", "crash_attempt1", 8, auth, clock)

	caps := ffmpeg.HardwareMatrix{
		Backend: ffmpeg.BackendVAAPI,
		Vendor:  ffmpeg.VendorAMD,
		Decode:  []ffmpeg.CodecCap{{Codec: "h264", MaxBitDepth: 8, Chroma: []string{"4:2:0"}}},
		Encode:  []ffmpeg.CodecCap{{Codec: "h264", MaxBitDepth: 8, Chroma: []string{"4:2:0"}}},
		Filters: ffmpeg.FilterCap{ScaleVAAPI: true},
	}

	// Register all 3 workers with descending initial FreeSlots so the first
	// stream deterministically traverses Worker 1 (503 slots_busy) -> Worker 3
	// (abrupt TCP drop before first frame) -> Worker 2 (clean failover success).
	for _, entry := range []struct {
		w    *chaosWorkerNode
		free int
	}{
		{worker1, 8},
		{worker3, 6},
		{worker2, 4},
	} {
		if err := reg.RegisterFromWire(ctx, workerwire.RegisterRequest{
			WorkerID:     entry.w.id,
			AdvertiseURL: entry.w.srv.URL,
			EncodeSlots:  entry.w.maxSlots,
			FreeSlots:    entry.free,
			Capabilities: caps,
		}); err != nil {
			t.Fatalf("RegisterFromWire(%s): %v", entry.w.id, err)
		}
	}

	// Warm the registry snapshot cache once before snapshotting DB mutation counters.
	if active, err := reg.ListActive(ctx); err != nil || len(active) != 3 {
		t.Fatalf("initial ListActive = (%d, %v), want 3 active workers", len(active), err)
	}
	baseUpsert := countingRepo.upsertCalls.Load()
	baseDrain := countingRepo.markDrainingCalls.Load()
	baseDelete := countingRepo.deleteCalls.Load()

	runner := &compute.RemoteWorkerRunner{
		Registry:         reg,
		Auth:             auth,
		CallerID:         "goby-chaos-dst",
		Client:           &http.Client{Timeout: 5 * time.Second},
		MaxAttempts:      5,
		BusyBackoff:      500 * time.Millisecond,
		UnhealthyBackoff: 15 * time.Second,
		Now:              clock.Now,
	}

	runStream := func(streamID int, segIdx int) error {
		var (
			gotInit  bool
			segBuf   bytes.Buffer
			gotFinal bool
		)
		err := runner.RunStreamFrames(ctx, compute.SegmentRequest{
			SessionID:      int64(2000 + streamID),
			AssetID:        8001,
			MediaRevision:  1,
			ProfileHash:    "1080p-h264",
			Track:          "muxed",
			SegmentIndex:   segIdx,
			GridDurationMS: 4000,
			Mode:           compute.ModeWindowCMAF,
			SourceRangeURL: "http://127.0.0.1:8096/media/v1/assets/8001/original?ticket=test",
			WindowSpec: &ffmpeg.WindowTranscodeSpec{
				VideoStreamIndex: 0,
				AudioStreamIndex: -1,
				GridDurationMS:   4000,
				SourceCodec:      "h264",
				SourceBitDepth:   8,
				VideoCodec:       "h264",
				TargetBitDepth:   8,
				VideoBitrateBPS:  2_000_000,
			},
		}, func(idx int, _ mediaframe.Header, chunk []byte, isFinal bool) error {
			if idx == -1 {
				gotInit = len(chunk) > 0
				return nil
			}
			segBuf.Write(chunk)
			if isFinal {
				gotFinal = true
			}
			return nil
		})
		if err != nil {
			return err
		}
		wantPayload := fmt.Sprintf("chunk0:chunk1:seg-%d-final", segIdx)
		if !gotInit || !gotFinal || segBuf.String() != wantPayload {
			return fmt.Errorf("incomplete stream %d: init=%v final=%v payload=%q want=%q",
				streamID, gotInit, gotFinal, segBuf.String(), wantPayload)
		}
		return nil
	}

	// Phase 1: Lead stream deterministically hits Worker 1 (503 slots_busy -> 500ms cooldown),
	// fails over to Worker 3 (abrupt TCP drop before first frame -> 15s unhealthy backoff),
	// and succeeds on Worker 2. Follow with 6 concurrent streams absorbed cleanly by Worker 2.
	if err := runStream(0, rng.IntN(8)); err != nil {
		t.Fatalf("phase1 lead failover stream failed: %v", err)
	}
	var wg sync.WaitGroup
	phase1Errs := make(chan error, 6)
	for i := 1; i <= 6; i++ {
		id := i
		seg := rng.IntN(8)
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := runStream(id, seg); err != nil {
				phase1Errs <- fmt.Errorf("phase1 stream %d: %w", id, err)
			}
		}()
	}
	wg.Wait()
	close(phase1Errs)
	for err := range phase1Errs {
		t.Fatal(err)
	}
	if worker1.busyRejs.Load() == 0 {
		t.Fatal("expected worker-1-busy to return at least one 503 slots_busy in phase 1")
	}
	if worker3.crashDrops.Load() == 0 {
		t.Fatal("expected worker-3-crash to drop connection before first frame on attempt 1 in phase 1")
	}
	if worker2.successes.Load() == 0 {
		t.Fatal("expected worker-2-drain to serve failover streams in phase 1")
	}

	// Phase 2: Advance clock by +600ms (> 500ms busyCooldown, << 15s unhealthy backoff).
	// Flip Worker 2 to draining mid-run without any DB heartbeat.
	// Worker 1 MUST have recovered from short busyCooldown and absorb failover immediately!
	clock.Advance(600 * time.Millisecond)
	worker2.draining.Store(true)

	// Run 8 concurrent streams: Worker 2 rejects with 503 draining -> immediately marked
	// draining locally -> Worker 1 serves 100% of streams cleanly!
	phase2Errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		id := 100 + i
		seg := rng.IntN(8)
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := runStream(id, seg); err != nil {
				phase2Errs <- fmt.Errorf("phase2 stream %d: %w", id, err)
			}
		}()
	}
	wg.Wait()
	close(phase2Errs)
	for err := range phase2Errs {
		t.Fatal(err)
	}

	if worker1.successes.Load() == 0 {
		t.Fatal("worker-1-busy failed to recover after 500ms busyCooldown (was wrongly placed in 15s unhealthy backoff)")
	}
	if worker3.successes.Load() != 0 {
		t.Fatalf("worker-3-crash should still be in 15s unhealthy backoff at +600ms, got %d successes", worker3.successes.Load())
	}

	// Verify Worker 2 was immediately marked draining locally (excluded from ListActive without heartbeat)
	// if it received any request during Phase 2; if round-robin picked Worker 1 first, force one direct
	// busy toggle on Worker 1 so Worker 2 is guaranteed to be probed and marked draining locally.
	if worker2.drainRejs.Load() == 0 {
		worker1.forceBusy.Store(true)
		_ = runStream(199, 3) // fails over or hits worker2 -> worker2 responds 503 draining -> local drain set!
		worker1.forceBusy.Store(false)
		clock.Advance(600 * time.Millisecond)
		if err := runStream(200, 3); err != nil {
			t.Fatalf("post-drain probe stream failed: %v", err)
		}
	}
	if worker2.drainRejs.Load() == 0 {
		t.Fatal("expected worker-2-drain to emit 503 X-Goby-Worker-Reason: draining")
	}
	activeAfterDrain, err := reg.ListActive(ctx)
	if err != nil {
		t.Fatalf("ListActive after drain: %v", err)
	}
	for _, rec := range activeAfterDrain {
		if rec.WorkerID == worker2.id {
			t.Fatalf("worker-2-drain must be immediately marked draining locally without waiting for heartbeat")
		}
	}

	// Phase 3: Advance clock past 15s unhealthy backoff (still well inside 5m staleTTL),
	// temporarily mark Worker 1 busy so Worker 3 receives retry traffic and succeeds cleanly!
	clock.Advance(16 * time.Second)
	worker1.forceBusy.Store(true)

	phase3Errs := make(chan error, 4)
	for i := 0; i < 4; i++ {
		id := 300 + i
		seg := rng.IntN(8)
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := runStream(id, seg); err != nil {
				phase3Errs <- fmt.Errorf("phase3 stream %d: %w", id, err)
			}
		}()
	}
	wg.Wait()
	close(phase3Errs)
	for err := range phase3Errs {
		t.Fatal(err)
	}
	worker1.forceBusy.Store(false)

	if worker3.successes.Load() == 0 {
		t.Fatal("expected worker-3-crash to recover and succeed cleanly on retry after unhealthy backoff")
	}

	// Invariant: Zero slot-write DB mutations across the entire multi-worker chaos run!
	if got := countingRepo.upsertCalls.Load() - baseUpsert; got != 0 {
		t.Fatalf("unexpected WorkerRepository.UpsertHeartbeat mutations during streaming: %d (want 0)", got)
	}
	if got := countingRepo.markDrainingCalls.Load() - baseDrain; got != 0 {
		t.Fatalf("unexpected WorkerRepository.MarkDraining DB mutations during local drain: %d (want 0)", got)
	}
	if got := countingRepo.deleteCalls.Load() - baseDelete; got != 0 {
		t.Fatalf("unexpected WorkerRepository.Delete DB mutations during streaming: %d (want 0)", got)
	}

	// Wait briefly for in-flight HTTP server handler defers to release worker slots
	// after mid-stream client cancels or hijacked disconnects.
	slotDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(slotDeadline) {
		allClear := true
		for _, w := range []*chaosWorkerNode{worker1, worker2, worker3} {
			if w.inUse.Load() != 0 {
				allClear = false
				break
			}
		}
		if allClear {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Invariant: Zero leaked encode slots on any worker at completion.
	for _, w := range []*chaosWorkerNode{worker1, worker2, worker3} {
		if leaked := w.inUse.Load(); leaked != 0 {
			t.Fatalf("worker %s leaked %d encode slots", w.id, leaked)
		}
	}
}

// =============================================================================
// Test 3: Event Bus Reorder/Drop + Corrupt goby.idx.v1 Fallback & Self-Healing
// =============================================================================

type chaosFaultBus struct {
	inner *bus.MemoryBus

	mu           sync.Mutex
	rng          *rand.Rand
	faultActive  bool
	pending      []bus.Event
	droppedCount int64
	reorderCount int64
	deliveredCnt int64
}

func newChaosFaultBus(nodeID string, rng *rand.Rand) *chaosFaultBus {
	return &chaosFaultBus{
		inner:       bus.NewMemoryBus(nodeID),
		rng:         rng,
		faultActive: true,
	}
}

func (b *chaosFaultBus) Publish(ctx context.Context, topic bus.Topic, payload any) error {
	var raw json.RawMessage
	if payload != nil {
		if rm, ok := payload.(json.RawMessage); ok {
			raw = rm
		} else {
			data, err := json.Marshal(payload)
			if err != nil {
				return err
			}
			raw = data
		}
	}
	ev := bus.Event{
		Topic:     topic,
		Timestamp: time.Now().UTC(),
		Payload:   raw,
	}

	b.mu.Lock()
	if !b.faultActive {
		b.deliveredCnt++
		b.mu.Unlock()
		return b.inner.Dispatch(ctx, ev)
	}

	roll := b.rng.IntN(100)
	switch {
	case roll < 20:
		// Deterministic drop (~20%).
		b.droppedCount++
		b.mu.Unlock()
		return nil
	case roll < 80:
		// Deterministic delay + reorder (~60%).
		b.pending = append(b.pending, ev)
		b.reorderCount++
		var toDispatch []bus.Event
		if len(b.pending) >= 4 {
			b.rng.Shuffle(len(b.pending), func(i, j int) {
				b.pending[i], b.pending[j] = b.pending[j], b.pending[i]
			})
			half := len(b.pending) / 2
			toDispatch = append(toDispatch, b.pending[:half]...)
			b.pending = append([]bus.Event(nil), b.pending[half:]...)
			b.deliveredCnt += int64(len(toDispatch))
		}
		b.mu.Unlock()
		for _, d := range toDispatch {
			_ = b.inner.Dispatch(ctx, d)
		}
		return nil
	default:
		// Immediate delivery (~20%).
		b.deliveredCnt++
		b.mu.Unlock()
		return b.inner.Dispatch(ctx, ev)
	}
}

func (b *chaosFaultBus) Subscribe(topic bus.Topic, handler bus.Handler) func() {
	return b.inner.Subscribe(topic, handler)
}

func (b *chaosFaultBus) HealAndFlush(ctx context.Context) (dropped, reordered int64) {
	b.mu.Lock()
	b.faultActive = false
	remaining := b.pending
	b.pending = nil
	if len(remaining) > 1 {
		b.rng.Shuffle(len(remaining), func(i, j int) {
			remaining[i], remaining[j] = remaining[j], remaining[i]
		})
	}
	b.deliveredCnt += int64(len(remaining))
	dropped = b.droppedCount
	reordered = b.reorderCount
	b.mu.Unlock()

	for _, ev := range remaining {
		_ = b.inner.Dispatch(ctx, ev)
	}
	return dropped, reordered
}

func (b *chaosFaultBus) Close() error {
	return b.inner.Close()
}

type chaosRecordingJobQueue struct {
	*jobs.MemoryQueue
	indexMissJobs atomic.Int64
}

func (q *chaosRecordingJobQueue) Enqueue(ctx context.Context, req jobs.EnqueueRequest) (int64, bool, error) {
	if req.Kind == jobs.KindBuildMediaIndex {
		q.indexMissJobs.Add(1)
	}
	return q.MemoryQueue.Enqueue(ctx, req)
}

func TestChaosDST_EventBusReorderDropAndCorruptIndexFallback(t *testing.T) {
	rng := newChaosRNG(t, 0x03)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	faultBus := newChaosFaultBus("chaos-fault-bus", deriveChaosRNG(rng))
	defer func() { _ = faultBus.Close() }()

	// Shared storage with valid synthetic MP4 + BlobStore containing a CORRUPT goby.idx.v1 blob!
	mp4Bytes := buildSyntheticAVMP4()
	memStorage := storage.NewMemoryBackend()
	if err := memStorage.Put("movies/corrupt_idx.mp4", mp4Bytes, 1735689600_000000000, "video/mp4"); err != nil {
		t.Fatalf("memStorage.Put: %v", err)
	}
	blobStore := blob.NewMemoryStore()
	corruptKey, _, err := blobStore.Put(ctx, bytes.NewReader([]byte("GBIX\x01\x00corrupt-index-payload-chaos-dst")))
	if err != nil {
		t.Fatalf("blobStore.Put: %v", err)
	}

	const corruptAssetID int64 = 8801
	resolver := &staticAssetResolver{
		backend: memStorage,
		assets: map[int64]mediaplane.AssetMeta{
			corruptAssetID: {
				AssetID:       corruptAssetID,
				ItemID:        8801,
				LibraryID:     1,
				RelPath:       "movies/corrupt_idx.mp4",
				FileSize:      int64(len(mp4Bytes)),
				MtimeNS:       1735689600_000000000,
				Container:     "mp4",
				DurationMS:    4000,
				MediaRevision: 1,
				IndexBlobKey:  corruptKey,
				IndexVersion:  1,
				Video:         &mediaplane.VideoTrackMeta{Index: 0, Codec: "h264", Width: 1280, Height: 720},
				AudioTracks:   []mediaplane.TrackMeta{{Index: 1, Codec: "aac", Language: "eng", Channels: 2, IsDefault: true}},
			},
		},
	}

	idRepo := identity.NewMemoryRepository()
	psStore := playstate.NewMemoryStore()
	jobQueue := &chaosRecordingJobQueue{MemoryQueue: jobs.NewMemoryQueue()}

	buildNode := func(id string) (*Node, *httptest.Server) {
		t.Helper()
		n, err := NewNode(Config{
			NodeID:        id,
			TicketSecret:  testTicketSecret,
			SegCacheMaxMB: 16,
		}, Dependencies{
			Bus:            faultBus,
			Blobs:          blobStore,
			IdentityRepo:   idRepo,
			IdentityOpts:   []identity.Option{identity.WithBcryptCost(bcrypt.MinCost)},
			PlaystateStore: psStore,
			JobQueue:          jobQueue,
			AssetResolver:     resolver,
			MediaIndexBuilder: testGoMediaIndexBuilder{},
			PlaystateConfig: playstate.Config{
				NodeID:        id,
				FlushInterval: 100 * time.Millisecond,
			},
			JobsConfig: jobs.RunnerConfig{
				NodeID:           id,
				Concurrency:      1,
				FallbackInterval: 5 * time.Second,
			},
		})
		if err != nil {
			t.Fatalf("NewNode(%s): %v", id, err)
		}
		if err := n.Start(ctx); err != nil {
			t.Fatalf("node(%s).Start: %v", id, err)
		}
		srv := httptest.NewServer(n.Handler())
		t.Cleanup(func() {
			srv.Close()
			_ = n.Close(context.Background())
		})
		return n, srv
	}

	nodeA, srvA := buildNode("chaos-bus-node-a")
	nodeB, srvB := buildNode("chaos-bus-node-b")

	// Track Playstate delta convergence on nodeB.
	var (
		nodeBDeltasMu sync.Mutex
		nodeBDeltas   = make(map[int64]playstate.ItemState)
	)
	nodeB.Playstate().OnDelta(func(st playstate.ItemState) {
		nodeBDeltasMu.Lock()
		nodeBDeltas[st.ItemID] = st
		nodeBDeltasMu.Unlock()
	})

	// Create 6 users + authenticated sessions and mint valid media tickets on nodeA.
	type userSess struct {
		userID    int64
		sessionID int64
		ticketTok string
	}
	sessions := make([]userSess, 6)
	for i := 0; i < len(sessions); i++ {
		uname := fmt.Sprintf("chaos-user-%d", i)
		u, err := nodeA.Identity().CreateUser(ctx, identity.CreateUserInput{
			Username: uname,
			Password: "chaos-password",
			Role:     identity.RoleUser,
		})
		if err != nil {
			t.Fatalf("CreateUser(%s): %v", uname, err)
		}
		_, principal, err := nodeA.Identity().Authenticate(ctx, uname, "chaos-password", "ChaosClient", fmt.Sprintf("dev-%d", i), "native", time.Hour)
		if err != nil {
			t.Fatalf("Authenticate(%s): %v", uname, err)
		}
		tok, _, err := nodeA.MediaPlane().MintAssetTicket(ticket.Claims{
			UserID:        u.ID,
			SessionID:     principal.SessionID,
			AssetID:       corruptAssetID,
			MediaRevision: 1,
			PolicyVersion: u.PolicyVersion,
		}, 5*time.Minute)
		if err != nil {
			t.Fatalf("MintAssetTicket(%s): %v", uname, err)
		}
		sessions[i] = userSess{
			userID:    u.ID,
			sessionID: principal.SessionID,
			ticketTok: tok,
		}
	}

	// 1. Corrupt goby.idx.v1 fallback under concurrent playback on both homogeneous nodes.
	// Use session[5] (kept active until after playback checks) for remux requests.
	activeTok := sessions[5].ticketTok
	httpClient := &http.Client{Timeout: 5 * time.Second}
	var pbWG sync.WaitGroup
	pbErrs := make(chan error, 12)
	for _, srvURL := range []string{srvA.URL, srvB.URL} {
		for _, subPath := range []string{"remux/master.m3u8", "remux/video/init.mp4", "remux/video/seg/0.m4s"} {
			base := srvURL
			rel := subPath
			pbWG.Add(1)
			go func() {
				defer pbWG.Done()
				u := fmt.Sprintf("%s/media/v1/assets/%d/%s?%s=%s", base, corruptAssetID, rel, ticket.QueryParam, activeTok)
				resp, err := httpClient.Get(u)
				if err != nil {
					pbErrs <- fmt.Errorf("GET %s: %w", u, err)
					return
				}
				body, _ := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					pbErrs <- fmt.Errorf("GET %s status=%d body=%q (corrupt index must fall back silently)", u, resp.StatusCode, string(body))
					return
				}
				switch rel {
				case "remux/master.m3u8":
					if !strings.Contains(string(body), "#EXTM3U") {
						pbErrs <- fmt.Errorf("master.m3u8 invalid body")
					}
				case "remux/video/init.mp4":
					if !hasTopLevelMP4Box(body, "ftyp") || !hasTopLevelMP4Box(body, "moov") {
						pbErrs <- fmt.Errorf("init.mp4 missing ftyp/moov")
					}
				case "remux/video/seg/0.m4s":
					if !hasTopLevelMP4Box(body, "moof") || !hasTopLevelMP4Box(body, "mdat") {
						pbErrs <- fmt.Errorf("seg/0.m4s missing moof/mdat")
					}
				}
			}()
		}
	}
	pbWG.Wait()
	close(pbErrs)
	for err := range pbErrs {
		t.Fatal(err)
	}

	if gotCorruptA := nodeA.MediaPlane().IndexStats().BlobCorrupt; gotCorruptA < 1 {
		t.Fatalf("nodeA IndexStats.BlobCorrupt = %d, want >= 1", gotCorruptA)
	}
	if gotCorruptB := nodeB.MediaPlane().IndexStats().BlobCorrupt; gotCorruptB < 1 {
		t.Fatalf("nodeB IndexStats.BlobCorrupt = %d, want >= 1", gotCorruptB)
	}
	// OnIndexMiss runs asynchronously on a bounded semaphore; wait briefly for self-healing enqueue.
	waitUntil(t, 3*time.Second, func() bool {
		return jobQueue.indexMissJobs.Load() >= 1
	})

	// 2. Concurrent session revocations + critical Stopped playstate writes under active bus reorder/drop chaos!
	var chaosWG sync.WaitGroup
	chaosErrs := make(chan error, 32)
	baseTS := time.Now().UTC()

	// Revoke sessions 0..4 concurrently across nodeA and nodeB while bus is dropping/reordering.
	for i := 0; i < 5; i++ {
		idx := i
		chaosWG.Add(1)
		go func() {
			defer chaosWG.Done()
			target := nodeA
			if idx%2 == 1 {
				target = nodeB
			}
			if err := target.Identity().RevokeSession(ctx, sessions[idx].sessionID); err != nil {
				chaosErrs <- fmt.Errorf("RevokeSession[%d]: %w", idx, err)
			}
		}()
	}

	// Concurrent heartbeats + critical Stopped playstate transitions across both nodes.
	for i := 0; i < 6; i++ {
		idx := i
		itemID := int64(5000 + idx)
		userID := sessions[idx].userID
		sessID := sessions[idx].sessionID
		chaosWG.Add(1)
		go func() {
			defer chaosWG.Done()
			// Heartbeats from both nodes while bus reorders/drops.
			for step := 0; step < 5; step++ {
				ts := baseTS.Add(time.Duration(step*10) * time.Millisecond)
				nodeA.Playstate().ReportHeartbeat(ctx, playstate.ActiveStream{
					SessionID:  sessID,
					UserID:     userID,
					ItemID:     itemID,
					AssetID:    corruptAssetID,
					Tier:       "cmaf_remux",
					PositionMS: int64((step + 1) * 10_000),
				}, ts)
			}
			// Critical Stopped transition (>= 90% watched completion).
			stopTS := baseTS.Add(200 * time.Millisecond)
			st, err := nodeA.Playstate().ReportStopped(ctx, sessID, userID, itemID, 95_000, 100_000, stopTS)
			if err != nil {
				chaosErrs <- fmt.Errorf("ReportStopped[%d]: %w", idx, err)
				return
			}
			if !st.Watched || st.PositionMS != 0 {
				chaosErrs <- fmt.Errorf("ReportStopped[%d] unexpected state: %+v", idx, st)
			}
		}()
	}

	chaosWG.Wait()
	close(chaosErrs)
	for err := range chaosErrs {
		t.Fatal(err)
	}

	// 3. Heal fault-injector and flush all buffered/reordered events.
	dropped, reordered := faultBus.HealAndFlush(ctx)
	t.Logf("chaos fault bus stats before heal: dropped=%d reordered=%d", dropped, reordered)
	if reordered == 0 {
		t.Fatal("expected chaosFaultBus to reorder at least one event during fault phase")
	}

	// Reconcile any dropped revocations from shared identity repo (just as reconnect does)
	// AND verify a fresh post-heal revocation propagates instantaneously across the healed bus.
	if err := nodeA.Identity().WarmRevocations(ctx); err != nil {
		t.Fatalf("nodeA.WarmRevocations: %v", err)
	}
	if err := nodeB.Identity().WarmRevocations(ctx); err != nil {
		t.Fatalf("nodeB.WarmRevocations: %v", err)
	}
	if err := nodeA.Identity().RevokeSession(ctx, sessions[5].sessionID); err != nil {
		t.Fatalf("post-heal RevokeSession(5): %v", err)
	}

	// Every revoked session ticket (0..5) MUST now be rejected on BOTH nodes!
	for i, s := range sessions {
		req := httptest.NewRequest(http.MethodGet,
			fmt.Sprintf("/media/v1/assets/%d/remux/master.m3u8?%s=%s", corruptAssetID, ticket.QueryParam, s.ticketTok),
			nil)
		if _, err := nodeA.MediaPlane().AuthorizeRequest(req); !errors.Is(err, mediaplane.ErrTicketRevoked) {
			t.Fatalf("nodeA accepted revoked session[%d]: err=%v, want ErrTicketRevoked", i, err)
		}
		if _, err := nodeB.MediaPlane().AuthorizeRequest(req); !errors.Is(err, mediaplane.ErrTicketRevoked) {
			t.Fatalf("nodeB accepted revoked session[%d]: err=%v, want ErrTicketRevoked", i, err)
		}
	}

	// Verify shared playstate persistence converged for all 6 critical Stopped items AND
	// verify a post-heal critical Stopped write on nodeA immediately propagates to nodeB.
	for i := 0; i < 6; i++ {
		itemID := int64(5000 + i)
		st, ok, err := psStore.Get(ctx, sessions[i].userID, itemID)
		if err != nil || !ok || !st.Watched || st.PositionMS != 0 {
			t.Fatalf("playstate store item %d not converged: st=%+v ok=%v err=%v", itemID, st, ok, err)
		}
	}
	const postHealItemID int64 = 5999
	if _, err := nodeA.Playstate().ReportStopped(ctx, 9999, sessions[0].userID, postHealItemID, 92_000, 100_000, time.Now().UTC().Add(time.Second)); err != nil {
		t.Fatalf("post-heal ReportStopped: %v", err)
	}
	waitUntil(t, 2*time.Second, func() bool {
		nodeBDeltasMu.Lock()
		st, ok := nodeBDeltas[postHealItemID]
		nodeBDeltasMu.Unlock()
		return ok && st.Watched
	})
}

// =============================================================================
// Test 4: Catalog Concurrent Mutations, Eviction, Heartbeats & Consistency
// =============================================================================

type chaosCatalogRepo struct {
	mu      sync.RWMutex
	libs    map[int64]catalog.LibraryView
	items   map[int64][]catalog.ItemSummary
	uStates map[int64]map[int64]catalog.UserItemSummary
}

func newChaosCatalogRepo() *chaosCatalogRepo {
	return &chaosCatalogRepo{
		libs:    make(map[int64]catalog.LibraryView),
		items:   make(map[int64][]catalog.ItemSummary),
		uStates: make(map[int64]map[int64]catalog.UserItemSummary),
	}
}

func (r *chaosCatalogRepo) SetLibrary(data catalog.LibraryShardData) {
	r.mu.Lock()
	r.libs[data.Library.ID] = data.Library
	cp := make([]catalog.ItemSummary, len(data.Items))
	copy(cp, data.Items)
	r.items[data.Library.ID] = cp
	r.mu.Unlock()
}

func (r *chaosCatalogRepo) ListLibraries(_ context.Context) ([]catalog.LibraryView, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]catalog.LibraryView, 0, len(r.libs))
	for _, lib := range r.libs {
		out = append(out, lib)
	}
	return out, nil
}

func (r *chaosCatalogRepo) LoadLibraryShard(_ context.Context, libraryID int64) (catalog.LibraryShardData, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	lib, ok := r.libs[libraryID]
	if !ok {
		return catalog.LibraryShardData{}, catalog.ErrNotFound
	}
	cp := make([]catalog.ItemSummary, len(r.items[libraryID]))
	copy(cp, r.items[libraryID])
	return catalog.LibraryShardData{Library: lib, Items: cp}, nil
}

func (r *chaosCatalogRepo) LoadUserState(_ context.Context, userID int64) (map[int64]catalog.UserItemSummary, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	src := r.uStates[userID]
	out := make(map[int64]catalog.UserItemSummary, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out, nil
}

func (r *chaosCatalogRepo) GetItemDetail(_ context.Context, itemID int64) (*catalog.ItemDetail, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, list := range r.items {
		for _, it := range list {
			if it.ID == itemID {
				return &catalog.ItemDetail{ItemSummary: it}, nil
			}
		}
	}
	return nil, catalog.ErrNotFound
}

func (r *chaosCatalogRepo) QueryLongTail(_ context.Context, _ catalog.UserAccess, _ catalog.LongTailFilter) ([]catalog.ItemSummary, int, error) {
	return nil, 0, nil
}

func (r *chaosCatalogRepo) QueryLibraryFallback(_ context.Context, _ catalog.UserAccess, libraryID int64, kind catalog.ItemKind, _ catalog.SortField, _ bool, offset, limit int) ([]catalog.ItemSummary, int, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	src := r.items[libraryID]
	filtered := make([]catalog.ItemSummary, 0, len(src))
	for _, it := range src {
		if kind == "" || it.Kind == kind {
			filtered = append(filtered, it)
		}
	}
	total := len(filtered)
	if offset >= total {
		return nil, total, nil
	}
	end := total
	if limit > 0 && offset+limit < end {
		end = offset + limit
	}
	return filtered[offset:end], total, nil
}

func (r *chaosCatalogRepo) QueryHomeFallback(_ context.Context, _ catalog.UserAccess, libraryIDs []int64, limit int) ([]catalog.ItemSummary, []catalog.ItemSummary, []catalog.ItemSummary, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var latest []catalog.ItemSummary
	for _, libID := range libraryIDs {
		for _, it := range r.items[libID] {
			if it.Kind != catalog.KindSeason {
				latest = append(latest, it)
				if limit > 0 && len(latest) >= limit {
					return nil, nil, latest, nil
				}
			}
		}
	}
	return nil, nil, latest, nil
}

func (r *chaosCatalogRepo) QuerySearchFallback(_ context.Context, _ catalog.UserAccess, libraryIDs []int64, query string, kinds []catalog.ItemKind, limit int) ([]catalog.ItemSummary, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	q := strings.ToLower(strings.TrimSpace(query))
	var kindSet map[catalog.ItemKind]struct{}
	if len(kinds) > 0 {
		kindSet = make(map[catalog.ItemKind]struct{}, len(kinds))
		for _, k := range kinds {
			kindSet[k] = struct{}{}
		}
	}
	var out []catalog.ItemSummary
	for _, libID := range libraryIDs {
		for _, it := range r.items[libID] {
			if len(kindSet) > 0 {
				if _, ok := kindSet[it.Kind]; !ok {
					continue
				}
			}
			if strings.Contains(strings.ToLower(it.Title), q) {
				out = append(out, it)
				if limit > 0 && len(out) >= limit {
					return out, nil
				}
			}
		}
	}
	return out, nil
}

func (r *chaosCatalogRepo) QuerySeriesDrillDownFallback(_ context.Context, _ catalog.UserAccess, seriesID, seasonID int64) ([]catalog.ItemSummary, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var out []catalog.ItemSummary
	for _, list := range r.items {
		for _, it := range list {
			if seasonID == 0 {
				if it.Kind == catalog.KindSeason && it.SeriesID == seriesID {
					out = append(out, it)
				}
			} else {
				if it.Kind == catalog.KindEpisode && it.ParentID == seasonID {
					out = append(out, it)
				}
			}
		}
	}
	return out, nil
}

func (r *chaosCatalogRepo) QueryItemSummaryFallback(_ context.Context, _ catalog.UserAccess, itemID int64) (catalog.ItemSummary, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, list := range r.items {
		for _, it := range list {
			if it.ID == itemID {
				return it, nil
			}
		}
	}
	return catalog.ItemSummary{}, catalog.ErrNotFound
}

func buildChaosLibraryShard(libID int64, variant int) catalog.LibraryShardData {
	baseID := libID * 10_000
	items := make([]catalog.ItemSummary, 0, 48)

	// 36 movies with EN + CJK titles for rich N-gram Search Tier memory footprint.
	for m := 0; m < 36; m++ {
		id := baseID + int64(m+1)
		title := fmt.Sprintf("Starlight Odyssey Lib%d Film%02d V%d 星际漫游", libID, m, variant)
		items = append(items, catalog.ItemSummary{
			ID:              id,
			LibraryID:       libID,
			Kind:            catalog.KindMovie,
			Title:           title,
			SortTitle:       strings.ToLower(title),
			ReleaseYear:     int16(2000 + (m % 26)),
			AddedAtUnix:     1700000000 + libID*1000 + int64(m),
			CommunityRating: float32(7.0 + float64(m%30)/10.0),
			DurationMS:      7_200_000,
			Tags:            []string{"scifi", fmt.Sprintf("lib-%d", libID)},
		})
	}

	// 1 Series -> 2 Seasons -> 6 Episodes for Euler-Tour subtree progress & drill-down.
	seriesID := baseID + 500
	items = append(items, catalog.ItemSummary{
		ID:          seriesID,
		LibraryID:   libID,
		Kind:        catalog.KindSeries,
		Title:       fmt.Sprintf("Chronicles of Horizon Lib%d 地平线纪事", libID),
		SortTitle:   fmt.Sprintf("chronicles of horizon lib%d", libID),
		ReleaseYear: 2024,
		AddedAtUnix: 1700005000 + libID,
	})
	for s := 1; s <= 2; s++ {
		seasonID := baseID + 600 + int64(s)
		items = append(items, catalog.ItemSummary{
			ID:          seasonID,
			LibraryID:   libID,
			Kind:        catalog.KindSeason,
			Title:       fmt.Sprintf("Season %d", s),
			SortTitle:   fmt.Sprintf("season %02d", s),
			SeriesID:    seriesID,
			ParentID:    seriesID,
			GroupNum:    int32(s),
			AddedAtUnix: 1700005100 + int64(s),
		})
		for e := 1; e <= 3; e++ {
			epID := baseID + 700 + int64(s*10+e)
			items = append(items, catalog.ItemSummary{
				ID:          epID,
				LibraryID:   libID,
				Kind:        catalog.KindEpisode,
				Title:       fmt.Sprintf("Horizon S%02dE%02d Lib%d", s, e, libID),
				SortTitle:   fmt.Sprintf("horizon s%02de%02d", s, e),
				SeriesID:    seriesID,
				ParentID:    seasonID,
				GroupNum:    int32(s),
				ItemNum:     int32(e),
				DurationMS:  2_700_000,
				AddedAtUnix: 1700005200 + int64(s*10+e),
			})
		}
	}

	return catalog.LibraryShardData{
		Library: catalog.LibraryView{
			ID:        libID,
			Name:      fmt.Sprintf("ChaosLib-%d", libID),
			Kind:      catalog.LibraryKindMixed,
			ItemCount: len(items),
		},
		Items: items,
	}
}

func TestChaosDST_CatalogConcurrentMutationsEvictionAndHeartbeats(t *testing.T) {
	rng := newChaosRNG(t, 0x04)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// Calibrate tight MaxMemoryBytes against one real shard so Phase-1 Search-Tier
	// shedding and Phase-2/3 Core-Tier eviction both trigger reliably across 6 libraries.
	probeIdx := catalog.NewIndex(catalog.DefaultIndexConfig())
	sampleLib := buildChaosLibraryShard(1, 0)
	probeIdx.ReplaceLibrary(sampleLib)
	probeStats := probeIdx.Stats()
	corePerShard := probeStats.MemoryBytes - probeStats.SearchMemoryBytes
	searchPerShard := probeStats.SearchMemoryBytes
	if corePerShard <= 0 || searchPerShard <= 0 {
		t.Fatalf("unexpected probe shard footprint: %+v", probeStats)
	}

	// Budget holds ~2 Core Tiers + 1 Search Tier (forcing repeated Phase-1 Search shedding
	// AND Phase-2/3 Core eviction when 6 libraries churn concurrently).
	tightBudget := 2*corePerShard + searchPerShard

	repo := newChaosCatalogRepo()
	idx := catalog.NewIndex(catalog.IndexConfig{
		MaxMemoryBytes: tightBudget,
		MaxCachedUsers: 64,
	})
	svc := catalog.NewService(idx, repo)

	const numLibs = 6
	for libID := int64(1); libID <= numLibs; libID++ {
		sh := buildChaosLibraryShard(libID, 0)
		repo.SetLibrary(sh)
		idx.ReplaceLibrary(sh)
	}

	var (
		sawCoreOnly atomic.Bool
		sawDegraded atomic.Bool
		wg          sync.WaitGroup
		errCh       = make(chan error, 64)
	)

	recordBudgetObs := func() {
		st := idx.Stats()
		if st.CoreOnlyShards > 0 {
			sawCoreOnly.Store(true)
		}
		if st.DegradedShards > 0 {
			sawDegraded.Store(true)
		}
	}

	// Launch 16 concurrent goroutines exercising all mutation and query paths under -race.
	const (
		numGoroutines = 16
		opsPerWorker  = 100
	)
	for g := 0; g < numGoroutines; g++ {
		workerID := g
		wRNG := deriveChaosRNG(rng)
		wg.Add(1)
		go func() {
			defer wg.Done()
			for op := 0; op < opsPerWorker; op++ {
				libID := int64(1 + wRNG.IntN(numLibs))
				userID := int64(1 + wRNG.IntN(32))
				access := catalog.UserAccess{UserID: userID, AllLibraries: true}

				switch workerID % 4 {
				case 0:
					// ReplaceLibrary churn triggering progressive eviction.
					sh := buildChaosLibraryShard(libID, op+1)
					repo.SetLibrary(sh)
					idx.ReplaceLibrary(sh)
					recordBudgetObs()

				case 1:
					// ApplyDelta upserts + removes.
					baseID := libID * 10_000
					upsertID := baseID + int64(800+wRNG.IntN(20))
					removeID := baseID + int64(800+wRNG.IntN(20))
					if removeID == upsertID {
						removeID = baseID + 825
					}
					upsert := catalog.ItemSummary{
						ID:          upsertID,
						LibraryID:   libID,
						Kind:        catalog.KindMovie,
						Title:       fmt.Sprintf("Delta Nebula %d-%d 星云", libID, op),
						SortTitle:   fmt.Sprintf("delta nebula %d-%d", libID, op),
						ReleaseYear: 2026,
						AddedAtUnix: 1700010000 + int64(op),
						DurationMS:  5_400_000,
					}
					idx.ApplyDelta(libID, []catalog.ItemSummary{upsert}, []int64{removeID})
					recordBudgetObs()

				case 2:
					// Concurrent ApplyUserStateDelta & ApplyProgressDelta heartbeats.
					baseID := libID * 10_000
					epID := baseID + 700 + int64((1+wRNG.IntN(2))*10+(1+wRNG.IntN(3)))
					if op%2 == 0 {
						idx.ApplyUserStateDelta(userID, epID, catalog.UserItemSummary{
							Watched:        wRNG.IntN(2) == 1,
							PositionMS:     int64(wRNG.IntN(600_000)),
							Favorite:       wRNG.IntN(3) == 0,
							LastPlayedUnix: 1700020000000 + int64(op*1000),
						})
					} else {
						idx.ApplyProgressDelta(userID, epID, int64(10_000+wRNG.IntN(500_000)), 1700020000000+int64(op*1000))
					}

				case 3:
					// Concurrent Home, BrowseLibrary, SeriesDrillDown, and Search queries.
					switch op % 4 {
					case 0:
						if _, err := svc.Home(ctx, access, 10); err != nil {
							errCh <- fmt.Errorf("Home(u=%d): %w", userID, err)
							return
						}
					case 1:
						if _, _, err := svc.BrowseLibrary(ctx, access, libID, "", catalog.SortBySortTitle, false, 0, 15); err != nil {
							errCh <- fmt.Errorf("BrowseLibrary(lib=%d): %w", libID, err)
							return
						}
					case 2:
						seriesID := libID*10_000 + 500
						if _, err := svc.SeriesDrillDown(ctx, access, seriesID, 0); err != nil && !errors.Is(err, catalog.ErrNotFound) {
							errCh <- fmt.Errorf("SeriesDrillDown(series=%d): %w", seriesID, err)
							return
						}
					case 3:
						q := "Starlight"
						if op%8 == 3 {
							q = "星际漫游"
						}
						if _, err := svc.Search(ctx, access, q, nil, 10); err != nil {
							errCh <- fmt.Errorf("Search(%q): %w", q, err)
							return
						}
					}
					recordBudgetObs()
				}
			}
		}()
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	// Invariant 1: Bounded memory after quiescence.
	afterStats := idx.Stats()
	t.Logf("Catalog chaos post-storm stats: memory=%dB max=%dB loaded=%d coreOnly=%d degraded=%d patches=%d rebuilds=%d",
		afterStats.MemoryBytes, afterStats.MaxMemoryBytes, afterStats.LoadedShards,
		afterStats.CoreOnlyShards, afterStats.DegradedShards, afterStats.PatchCount, afterStats.RebuildCount)

	if afterStats.MemoryBytes > afterStats.MaxMemoryBytes {
		t.Fatalf("memory budget exceeded after quiescence: MemoryBytes=%d > MaxMemoryBytes=%d",
			afterStats.MemoryBytes, afterStats.MaxMemoryBytes)
	}
	if !sawCoreOnly.Load() && !sawDegraded.Load() {
		t.Fatalf("tight budget (%dB) did not trigger Search-Tier shedding or Core-Tier eviction", tightBudget)
	}

	// Invariant 2: Exact Search & Euler-Tour consistency after quiescence.
	// Clear libs 2..6 so canonical lib 1 stays fully hot with its Search Tier intact.
	for libID := int64(2); libID <= numLibs; libID++ {
		idx.RemoveLibrary(libID)
	}

	canonicalLib1 := catalog.LibraryShardData{
		Library: catalog.LibraryView{ID: 1, Name: "CanonicalLib", Kind: catalog.LibraryKindMixed},
		Items: []catalog.ItemSummary{
			{ID: 9050, LibraryID: 1, Kind: catalog.KindMovie, Title: "Obsolete Phantom", SortTitle: "obsolete phantom", AddedAtUnix: 100},
			{ID: 9051, LibraryID: 1, Kind: catalog.KindMovie, Title: "Persistent Beacon", SortTitle: "persistent beacon", AddedAtUnix: 101},
			{ID: 9000, LibraryID: 1, Kind: catalog.KindSeries, Title: "Euler Saga", SortTitle: "euler saga", AddedAtUnix: 102},
			{ID: 9001, LibraryID: 1, Kind: catalog.KindSeason, Title: "Season 1", SortTitle: "season 01", SeriesID: 9000, ParentID: 9000, GroupNum: 1, AddedAtUnix: 103},
			{ID: 9002, LibraryID: 1, Kind: catalog.KindSeason, Title: "Season 2", SortTitle: "season 02", SeriesID: 9000, ParentID: 9000, GroupNum: 2, AddedAtUnix: 104},
			{ID: 9011, LibraryID: 1, Kind: catalog.KindEpisode, Title: "Pilot", SortTitle: "ep01", SeriesID: 9000, ParentID: 9001, GroupNum: 1, ItemNum: 1, DurationMS: 1800_000, AddedAtUnix: 105},
			{ID: 9012, LibraryID: 1, Kind: catalog.KindEpisode, Title: "Rising", SortTitle: "ep02", SeriesID: 9000, ParentID: 9001, GroupNum: 1, ItemNum: 2, DurationMS: 1800_000, AddedAtUnix: 106},
			{ID: 9013, LibraryID: 1, Kind: catalog.KindEpisode, Title: "Removed Episode", SortTitle: "ep03", SeriesID: 9000, ParentID: 9001, GroupNum: 1, ItemNum: 3, DurationMS: 1800_000, AddedAtUnix: 107},
			{ID: 9021, LibraryID: 1, Kind: catalog.KindEpisode, Title: "Season Two Open", SortTitle: "s2ep01", SeriesID: 9000, ParentID: 9002, GroupNum: 2, ItemNum: 1, DurationMS: 1800_000, AddedAtUnix: 108},
			{ID: 9022, LibraryID: 1, Kind: catalog.KindEpisode, Title: "Season Two Mid", SortTitle: "s2ep02", SeriesID: 9000, ParentID: 9002, GroupNum: 2, ItemNum: 2, DurationMS: 1800_000, AddedAtUnix: 109},
		},
	}
	repo.SetLibrary(canonicalLib1)
	if degraded := idx.ReplaceLibrary(canonicalLib1); degraded {
		t.Fatalf("canonicalLib1 unexpectedly degraded under budget %dB", tightBudget)
	}

	// Apply incremental delta: upsert 1 EN+CJK movie + 1 new S2 episode; remove 1 movie + 1 S1 episode.
	patched := idx.ApplyDelta(1, []catalog.ItemSummary{
		{ID: 9100, LibraryID: 1, Kind: catalog.KindMovie, Title: "Quantum Nebula 量子星云", SortTitle: "quantum nebula", AddedAtUnix: 200},
		{ID: 9023, LibraryID: 1, Kind: catalog.KindEpisode, Title: "Season Two Finale", SortTitle: "s2ep03", SeriesID: 9000, ParentID: 9002, GroupNum: 2, ItemNum: 3, DurationMS: 1800_000, AddedAtUnix: 201},
	}, []int64{9050, 9013})
	if !patched {
		t.Fatal("expected ApplyDelta on hot canonicalLib1 to patch incrementally")
	}

	const verifyUserID int64 = 77
	idx.InvalidateUser(verifyUserID)
	verifyAccess := catalog.UserAccess{UserID: verifyUserID, AllLibraries: true}
	// Mark 9011 (S1E1) and 9021 (S2E1) watched; mark 9012 (S1E2) in-progress.
	idx.ApplyUserStateDelta(verifyUserID, 9011, catalog.UserItemSummary{Watched: true, LastPlayedUnix: 1000})
	idx.ApplyUserStateDelta(verifyUserID, 9021, catalog.UserItemSummary{Watched: true, LastPlayedUnix: 2000})
	idx.ApplyProgressDelta(verifyUserID, 9012, 120_000, 3000)

	// Search consistency: upserted EN+CJK movie is found; removed movie is gone.
	enHits, err := svc.Search(ctx, verifyAccess, "Quantum", nil, 10)
	if err != nil || len(enHits) != 1 || enHits[0].ID != 9100 {
		t.Fatalf("Search(\"Quantum\") = (%+v, %v), want single item ID=9100", enHits, err)
	}
	cjkHits, err := svc.Search(ctx, verifyAccess, "量子星云", nil, 10)
	if err != nil || len(cjkHits) != 1 || cjkHits[0].ID != 9100 {
		t.Fatalf("Search(\"量子星云\") = (%+v, %v), want single item ID=9100", cjkHits, err)
	}
	removedHits, err := svc.Search(ctx, verifyAccess, "Obsolete Phantom", nil, 10)
	if err != nil || len(removedHits) != 0 {
		t.Fatalf("Search(\"Obsolete Phantom\") = (%+v, %v), want 0 hits after removal", removedHits, err)
	}

	// Euler-Tour subtree consistency:
	// Surviving episodes: S1 = {9011(W), 9012} (1 unplayed / 2 total = 50%);
	//                     S2 = {9021(W), 9022, 9023} (2 unplayed / 3 total);
	//                     Series 9000 = 2 watched / 5 total -> UnplayedCount=3, PlayedPercent=40.
	seasons, err := svc.SeriesDrillDown(ctx, verifyAccess, 9000, 0)
	if err != nil || len(seasons) != 2 {
		t.Fatalf("SeriesDrillDown(9000, 0) = (%d seasons, %v), want 2 seasons", len(seasons), err)
	}
	if seasons[0].ID != 9001 || seasons[0].UserState.UnplayedCount != 1 {
		t.Fatalf("Season 1 Euler state mismatch: %+v, want ID=9001 UnplayedCount=1", seasons[0].UserState)
	}
	if seasons[1].ID != 9002 || seasons[1].UserState.UnplayedCount != 2 {
		t.Fatalf("Season 2 Euler state mismatch: %+v, want ID=9002 UnplayedCount=2", seasons[1].UserState)
	}

	seriesSummary, err := svc.GetItemSummary(ctx, verifyAccess, 9000)
	if err != nil {
		t.Fatalf("GetItemSummary(9000): %v", err)
	}
	if seriesSummary.UserState.UnplayedCount != 3 || seriesSummary.UserState.PlayedPercent != 40 {
		t.Fatalf("Series 9000 Euler progress mismatch: %+v, want UnplayedCount=3 PlayedPercent=40", seriesSummary.UserState)
	}

	finalStats := idx.Stats()
	if finalStats.MemoryBytes > finalStats.MaxMemoryBytes {
		t.Fatalf("final memory budget exceeded: %d > %d", finalStats.MemoryBytes, finalStats.MaxMemoryBytes)
	}
}
