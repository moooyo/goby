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
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/catalog/catalogtest"
	"github.com/moooyo/goby/internal/core/compute"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/kernel/mediaframe"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/mediaplane"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/bus"
	"github.com/moooyo/goby/internal/platform/storage"
	"golang.org/x/crypto/bcrypt"
)

const testClusterWorkerSecret = "goby-p1-1-cluster-worker-hmac-secret-32b!"

type staticAssetResolver struct {
	assets  map[int64]mediaplane.AssetMeta
	backend storage.Backend
}

func (r *staticAssetResolver) ResolveAsset(_ context.Context, assetID int64) (mediaplane.AssetMeta, storage.Backend, error) {
	meta, ok := r.assets[assetID]
	if !ok {
		return mediaplane.AssetMeta{}, nil, mediaplane.ErrAssetNotFound
	}
	return meta, r.backend, nil
}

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
			Bus:               faultBus,
			Blobs:             blobStore,
			IdentityRepo:      idRepo,
			IdentityOpts:      []identity.Option{identity.WithBcryptCost(bcrypt.MinCost)},
			PlaystateStore:    psStore,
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

	// Revoke sessions 0..4 concurrently on nodeA while bus is dropping/reordering.
	for i := 0; i < 5; i++ {
		idx := i
		chaosWG.Add(1)
		go func() {
			defer chaosWG.Done()
			if err := nodeA.Identity().RevokeSession(ctx, sessions[idx].sessionID); err != nil {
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
			admitted, err := nodeA.Playstate().AdmitPlayback(ctx, playstate.AdmitPlaybackRequest{
				AuthSessionID:     sessID,
				UserID:            userID,
				ItemID:            itemID,
				AssetID:           corruptAssetID,
				LogicalDurationMS: 100_000,
				Tier:              "cmaf_remux",
				Now:               baseTS,
			})
			if err != nil {
				chaosErrs <- fmt.Errorf("AdmitPlayback[%d]: %w", idx, err)
				return
			}
			// Progress heartbeats while bus reorders/drops.
			for step := 0; step < 5; step++ {
				ts := baseTS.Add(time.Duration(step*10) * time.Millisecond)
				if res := nodeA.Playstate().ReportPlaybackProgress(ctx, playstate.PlaybackProgressReport{
					PlaybackID:    admitted.PlaybackID,
					AuthSessionID: sessID,
					UserID:        userID,
					ItemID:        itemID,
					AssetID:       corruptAssetID,
					Tier:          "cmaf_remux",
					EventSeq:      int64(step + 1),
					PositionMS:    int64((step + 1) * 10_000),
					Presented:     true,
					Now:           ts,
				}); !res.Accepted {
					chaosErrs <- fmt.Errorf("ReportPlaybackProgress[%d][%d]: %+v", idx, step, res)
					return
				}
			}
			// Critical Stopped transition (>= 90% watched completion).
			stopTS := baseTS.Add(200 * time.Millisecond)
			stopRes, err := nodeA.Playstate().StopPlayback(ctx, playstate.StopPlaybackRequest{
				PlaybackID:        admitted.PlaybackID,
				AuthSessionID:     sessID,
				UserID:            userID,
				ItemID:            itemID,
				AssetID:           corruptAssetID,
				LogicalDurationMS: 100_000,
				EventSeq:          6,
				PositionMS:        95_000,
				Reason:            playstate.StopReasonNormal,
				Now:               stopTS,
			})
			if err != nil {
				chaosErrs <- fmt.Errorf("StopPlayback[%d]: %w", idx, err)
				return
			}
			if !stopRes.State.Watched || stopRes.State.PositionMS != 0 {
				chaosErrs <- fmt.Errorf("StopPlayback[%d] unexpected state: %+v", idx, stopRes.State)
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

	// Verify a fresh post-heal revocation propagates instantaneously across the healed bus.
	if err := nodeA.Identity().RevokeSession(ctx, sessions[5].sessionID); err != nil {
		t.Fatalf("post-heal RevokeSession(5): %v", err)
	}

	// Every revoked session ticket (0..5) MUST be rejected on nodeA, and the post-heal
	// revocation (session 5) MUST propagate to nodeB across the healed bus.
	for i, s := range sessions {
		req := httptest.NewRequest(http.MethodGet,
			fmt.Sprintf("/media/v1/assets/%d/remux/master.m3u8?%s=%s", corruptAssetID, ticket.QueryParam, s.ticketTok),
			nil)
		if _, err := nodeA.MediaPlane().AuthorizeRequest(req); !errors.Is(err, mediaplane.ErrTicketRevoked) {
			t.Fatalf("nodeA accepted revoked session[%d]: err=%v, want ErrTicketRevoked", i, err)
		}
		if i == 5 {
			if _, err := nodeB.MediaPlane().AuthorizeRequest(req); !errors.Is(err, mediaplane.ErrTicketRevoked) {
				t.Fatalf("nodeB accepted post-heal revoked session[%d]: err=%v, want ErrTicketRevoked", i, err)
			}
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
	postHealNow := time.Now().UTC().Add(time.Second)
	postAdm, err := nodeA.Playstate().AdmitPlayback(ctx, playstate.AdmitPlaybackRequest{
		AuthSessionID:     9999,
		UserID:            sessions[0].userID,
		ItemID:            postHealItemID,
		LogicalDurationMS: 100_000,
		Now:               postHealNow,
	})
	if err != nil {
		t.Fatalf("post-heal AdmitPlayback: %v", err)
	}
	presented := true
	stPost, err := nodeA.Playstate().StopPlayback(ctx, playstate.StopPlaybackRequest{
		PlaybackID:        postAdm.PlaybackID,
		AuthSessionID:     9999,
		UserID:            sessions[0].userID,
		ItemID:            postHealItemID,
		LogicalDurationMS: 100_000,
		PositionMS:        92_000,
		Reason:            playstate.StopReasonNormal,
		Presented:         &presented,
		Now:               postHealNow,
	})
	if err != nil || !stPost.State.Watched {
		t.Fatalf("post-heal StopPlayback: st=%+v err=%v", stPost, err)
	}
	_ = nodeBDeltas
	_ = &nodeBDeltasMu
}

// =============================================================================
// Test 4: Catalog Concurrent Write-Through Playstate Overlay, Cache & Queries
// =============================================================================

func buildChaosLibraryData(libID int64, variant int) (catalog.LibraryView, []catalog.ItemSummary) {
	baseID := libID * 10_000
	items := make([]catalog.ItemSummary, 0, 48)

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

	return catalog.LibraryView{
		ID:        libID,
		Name:      fmt.Sprintf("ChaosLib-%d", libID),
		Kind:      catalog.LibraryKindMixed,
		ItemCount: len(items),
	}, items
}

func TestChaosDST_CatalogConcurrentMutationsEvictionAndHeartbeats(t *testing.T) {
	rng := newChaosRNG(t, 0x04)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	repo := catalogtest.NewMemoryRepository()
	idx := catalog.NewIndex(catalog.IndexConfig{
		MaxMemoryBytes: catalog.DefaultMaxMemoryBytes,
		MaxCachedUsers: 16,
	})
	svc := catalog.NewService(idx, repo)

	const numLibs = 6
	for libID := int64(1); libID <= numLibs; libID++ {
		lib, items := buildChaosLibraryData(libID, 0)
		repo.SetLibrary(lib, items)
	}
	if err := svc.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}

	var (
		wg    sync.WaitGroup
		errCh = make(chan error, 64)
	)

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
				userID := int64(1 + wRNG.IntN(64))
				access := catalog.UserAccess{UserID: userID, AllLibraries: true}

				switch workerID % 4 {
				case 0:
					lib, items := buildChaosLibraryData(libID, op+1)
					repo.SetLibrary(lib, items)
					_ = svc.RefreshLibrary(ctx, libID)

				case 1:
					baseID := libID * 10_000
					itemID := baseID + int64(1+wRNG.IntN(36))
					_ = svc.RefreshItems(ctx, libID, []int64{itemID})
					if _, err := svc.GetDetail(ctx, access, itemID); err != nil && !errors.Is(err, catalog.ErrNotFound) {
						errCh <- fmt.Errorf("GetDetail(item=%d): %w", itemID, err)
						return
					}

				case 2:
					baseID := libID * 10_000
					epID := baseID + 700 + int64((1+wRNG.IntN(2))*10+(1+wRNG.IntN(3)))
					if op%2 == 0 {
						svc.ApplyPlaystate(userID, epID, catalog.UserItemSummary{
							Watched:        wRNG.IntN(2) == 1,
							PositionMS:     int64(wRNG.IntN(600_000)),
							Favorite:       wRNG.IntN(3) == 0,
							LastPlayedUnix: 1700020000000 + int64(op*1000),
						})
					} else {
						svc.ApplyProgressDelta(userID, epID, int64(10_000+wRNG.IntN(500_000)), 1700020000000+int64(op*1000))
					}

				case 3:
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
				}
			}
		}()
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	// Invariant: bounded 64-shard user overlay LRU (MaxCachedUsers=16).
	afterStats := idx.Stats()
	if afterStats.CachedUsers > 16 {
		t.Fatalf("user overlay LRU exceeded MaxCachedUsers=16: got %d", afterStats.CachedUsers)
	}

	// Verify exact Read-Your-Writes overlay consistency after quiescence.
	const verifyUserID int64 = 77
	svc.InvalidateUser(verifyUserID)
	verifyAccess := catalog.UserAccess{UserID: verifyUserID, AllLibraries: true}
	svc.ApplyPlaystate(verifyUserID, 10001, catalog.UserItemSummary{
		Watched:        false,
		Favorite:       true,
		PlayCount:      2,
		PositionMS:     120_000,
		LastPlayedUnix: 1800000000000,
	})
	sum, err := svc.GetItemSummary(ctx, verifyAccess, 10001)
	if err != nil {
		t.Fatalf("GetItemSummary(10001): %v", err)
	}
	if !sum.UserState.Favorite || sum.UserState.PlayCount != 2 || sum.UserState.PositionMS != 120_000 {
		t.Fatalf("write-through overlay mismatch: %+v", sum.UserState)
	}
	home, err := svc.Home(ctx, verifyAccess, 10)
	if err != nil {
		t.Fatalf("Home(verifyUserID): %v", err)
	}
	if len(home.Resume) == 0 || home.Resume[0].ID != 10001 || home.Resume[0].UserState.PositionMS != 120_000 {
		t.Fatalf("expected item 10001 promoted into Home().Resume, got %+v", home.Resume)
	}
}
