package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/compute"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/kernel/mediaframe"
	"github.com/moooyo/goby/internal/kernel/reqid"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/kernel/workerwire"
	"github.com/moooyo/goby/internal/mediaplane"
	mpcompute "github.com/moooyo/goby/internal/mediaplane/compute"
	"github.com/moooyo/goby/internal/platform/bus"
	"github.com/moooyo/goby/internal/platform/cluster"
	"github.com/moooyo/goby/internal/platform/segcache"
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

type instrumentedStreamRunner struct {
	nodeID      string
	maxSegIndex int
	starts      atomic.Int64
	totalStarts *atomic.Int64
}

func (r *instrumentedStreamRunner) RunStreamFrames(ctx context.Context, req compute.SegmentRequest, emitPart func(segIndex int, hdr mediaframe.Header, payload []byte, isFinal bool) error) error {
	emit := func(segIndex int, data []byte) error {
		return emitPart(segIndex, mediaframe.Header{}, data, true)
	}
	r.starts.Add(1)
	if r.totalStarts != nil {
		r.totalStarts.Add(1)
	}
	if err := emit(-1, []byte(fmt.Sprintf("init-asset-%d-by-%s", req.AssetID, r.nodeID))); err != nil {
		return err
	}
	start := req.SegmentIndex
	if start < 0 {
		start = 0
	}
	for idx := start; idx <= r.maxSegIndex; idx++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		payload := []byte(fmt.Sprintf("seg-%02d-asset-%d-by-%s", idx, req.AssetID, r.nodeID))
		if err := emit(idx, payload); err != nil {
			return err
		}
	}
	return nil
}

func TestComputeOwnerRouting3NodeNonStickyChaos(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// Create local read-only media fixture strictly under t.TempDir() (zero NAS).
	mediaRoot := t.TempDir()
	relPath := "Movies/ChaosTest/movie.mp4"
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
		assetID     int64 = 777
		mediaRev    int32 = 1
		profileHash       = "1080p-h264"
		track             = "video"
		gridMS      int64 = 2000
	)
	resolver := &staticAssetResolver{
		backend: posixBackend,
		assets: map[int64]mediaplane.AssetMeta{
			assetID: {
				AssetID:       assetID,
				ItemID:        100,
				LibraryID:     1,
				RelPath:       relPath,
				FileSize:      4096,
				Container:     "mp4",
				DurationMS:    40_000, // 20 x 2s segments
				MediaRevision: mediaRev,
				Video: &mediaplane.VideoTrackMeta{
					Index:  0,
					Codec:  "h264",
					Width:  1920,
					Height: 1080,
				},
			},
		},
	}

	// Pre-bind 3 httptest servers so every node knows all 3 real peer URLs at construction time.
	srvs := make([]*httptest.Server, 3)
	peerURLs := make([]string, 3)
	for i := 0; i < 3; i++ {
		srvs[i] = httptest.NewUnstartedServer(nil)
		peerURLs[i] = "http://" + srvs[i].Listener.Addr().String()
	}

	sharedBus := bus.NewMemoryBus("chaos-cluster")
	defer func() { _ = sharedBus.Close() }()
	idRepo := identity.NewMemoryRepository()

	var totalStarts atomic.Int64
	nodes := make([]*Node, 3)
	runners := make([]*instrumentedStreamRunner, 3)

	for i := 0; i < 3; i++ {
		nodeID := fmt.Sprintf("goby-chaos-%d", i)
		runners[i] = &instrumentedStreamRunner{
			nodeID:      nodeID,
			maxSegIndex: 19,
			totalStarts: &totalStarts,
		}
		localSegs, err := segcache.NewRingStore(16<<20, "")
		if err != nil {
			t.Fatalf("NewRingStore %d: %v", i, err)
		}
		node, err := NewNode(Config{
			NodeID:             nodeID,
			ListenAddr:         "",
			EnableEmby:         false,
			TicketSecret:       testTicketSecret,
			WorkerSharedSecret: testClusterWorkerSecret,
			InternalURL:        peerURLs[i],
			PeerURLs:           peerURLs,
			TranscodeGridMS:    gridMS,
			SegCacheMaxMB:      16,
		}, Dependencies{
			Bus:             sharedBus,
			Segments:        localSegs,
			IdentityRepo:    idRepo,
			IdentityOpts:    []identity.Option{identity.WithBcryptCost(bcrypt.MinCost)},
			AssetResolver:   resolver,
			TranscodeRunner: runners[i],
			SchedulerConfig: compute.SchedulerConfig{
				MaxPoolSlots:      4,
				SeekDebounce:      -1,
				LookaheadSegments: 3,
				IdleTimeout:       15 * time.Second,
			},
		})
		if err != nil {
			t.Fatalf("NewNode %d: %v", i, err)
		}
		if err := node.Start(ctx); err != nil {
			t.Fatalf("node[%d].Start: %v", i, err)
		}
		nodes[i] = node
		srvs[i].Config.Handler = node.Handler()
		srvs[i].Start()
	}
	defer func() {
		for i := 0; i < 3; i++ {
			srvs[i].Close()
			_ = nodes[i].Close(context.Background())
		}
	}()

	// Identify the deterministic primary and backup owners for this stream.
	ownerKey := mpcompute.OwnerKey(assetID, mediaRev, profileHash, track)
	owners := nodes[0].ComputeRing().OwnersForKey(ownerKey, 3)
	if len(owners) != 3 {
		t.Fatalf("expected 3 owners on ring, got %v", owners)
	}
	urlToIdx := make(map[string]int, 3)
	for i, u := range peerURLs {
		urlToIdx[u] = i
	}
	primaryIdx := urlToIdx[owners[0]]
	backupIdx := urlToIdx[owners[1]]
	thirdIdx := urlToIdx[owners[2]]

	// Mint a single playback ticket valid across all 3 homogeneous nodes.
	tok, _, err := nodes[0].MediaPlane().MintAssetTicket(ticket.Claims{
		SessionID:      42,
		UserID:         7,
		AssetID:        assetID,
		MediaRevision:  mediaRev,
		AllowTranscode: true,
	}, 5*time.Minute)
	if err != nil {
		t.Fatalf("MintAssetTicket: %v", err)
	}

	client := &http.Client{Timeout: 5 * time.Second}
	fetchSeg := func(nodeIdx int, segPath string) (int, string) {
		t.Helper()
		reqURL := fmt.Sprintf("%s/media/v1/assets/%d/transcode/%s/%s?%s=%s",
			peerURLs[nodeIdx], assetID, profileHash, segPath, ticket.QueryParam, tok)
		resp, err := client.Get(reqURL)
		if err != nil {
			t.Fatalf("GET %s via node %d: %v", segPath, nodeIdx, err)
		}
		body, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if readErr != nil {
			t.Fatalf("read body %s: %v", segPath, readErr)
		}
		return resp.StatusCode, string(body)
	}

	// Phase 1: Non-sticky round-robin requests for init.mp4 + seg/0..5 starting from non-owners.
	phase1Nodes := []int{backupIdx, thirdIdx, primaryIdx, thirdIdx, backupIdx, primaryIdx, thirdIdx}
	phase1Paths := []string{"init.mp4", "seg/0.m4s", "seg/1.m4s", "seg/2.m4s", "seg/3.m4s", "seg/4.m4s", "seg/5.m4s"}
	for i, segPath := range phase1Paths {
		targetIdx := phase1Nodes[i]
		status, body := fetchSeg(targetIdx, segPath)
		if status != http.StatusOK {
			t.Fatalf("phase1 %s via node %d: status=%d body=%q", segPath, targetIdx, status, body)
		}
		if !strings.Contains(body, fmt.Sprintf("by-goby-chaos-%d", primaryIdx)) {
			t.Fatalf("phase1 %s via node %d: expected payload produced by primary owner %d, got %q",
				segPath, targetIdx, primaryIdx, body)
		}
	}

	if got := totalStarts.Load(); got != 1 {
		t.Fatalf("phase1 total transcode streams started across 3-node cluster = %d, want 1 (per-node: %d,%d,%d)",
			got, runners[0].starts.Load(), runners[1].starts.Load(), runners[2].starts.Load())
	}
	if runners[primaryIdx].starts.Load() != 1 || runners[backupIdx].starts.Load() != 0 || runners[thirdIdx].starts.Load() != 0 {
		t.Fatalf("unexpected per-node starts: primary=%d backup=%d third=%d",
			runners[primaryIdx].starts.Load(), runners[backupIdx].starts.Load(), runners[thirdIdx].starts.Load())
	}
	if forwarded := nodes[backupIdx].computeRouter.Stats().Forwarded + nodes[thirdIdx].computeRouter.Stats().Forwarded; forwarded == 0 {
		t.Fatal("expected non-owner nodes to record forwarded compute requests")
	}

	// Phase 2: Mid-playback crash of the primary Compute Owner node!
	srvs[primaryIdx].Close()
	if err := nodes[primaryIdx].Close(context.Background()); err != nil {
		t.Fatalf("close primary node: %v", err)
	}

	// Continue requesting seg/6..11 alternating across the two surviving nodes.
	survivingOrder := []int{thirdIdx, backupIdx, thirdIdx, backupIdx, thirdIdx, backupIdx}
	for offset, segIdx := range []int{6, 7, 8, 9, 10, 11} {
		targetIdx := survivingOrder[offset]
		segPath := fmt.Sprintf("seg/%d.m4s", segIdx)
		status, body := fetchSeg(targetIdx, segPath)
		if status != http.StatusOK {
			t.Fatalf("phase2 failover %s via surviving node %d: status=%d body=%q (must be 200, 0 5xx)",
				segPath, targetIdx, status, body)
		}
		wantPrefix := fmt.Sprintf("seg-%02d-asset-%d-", segIdx, assetID)
		if !strings.HasPrefix(body, wantPrefix) {
			t.Fatalf("phase2 %s unexpected payload %q, want prefix %q", segPath, body, wantPrefix)
		}
	}

	// Both surviving nodes must have failed over cleanly to the single backup Compute Owner.
	if got := runners[backupIdx].starts.Load(); got != 1 {
		t.Fatalf("expected backup owner (%d) to launch exactly 1 failover stream, got %d (third=%d)",
			backupIdx, got, runners[thirdIdx].starts.Load())
	}
	if got := runners[thirdIdx].starts.Load(); got != 0 {
		t.Fatalf("expected third node (%d) to forward to backup owner with 0 local starts, got %d", thirdIdx, got)
	}
	if got := totalStarts.Load(); got != 2 {
		t.Fatalf("expected total cluster starts across playback + primary crash = 2, got %d", got)
	}
	if failovers := nodes[backupIdx].computeRouter.Stats().Failovers + nodes[thirdIdx].computeRouter.Stats().Failovers; failovers == 0 {
		t.Fatal("expected surviving nodes to record compute owner failover counter > 0")
	}

	// Verify OpenMetrics exposes all three compute owner routing counters on /admin/v1/metrics.
	if _, err := nodes[backupIdx].Identity().CreateUser(ctx, identity.CreateUserInput{
		Username: "admin-chaos",
		Password: "admin-password",
		Role:     identity.RoleAdmin,
	}); err != nil {
		t.Fatalf("CreateUser admin: %v", err)
	}
	var loginResp struct {
		AccessToken string `json:"access_token"`
	}
	doJSON(t, client, http.MethodPost, peerURLs[backupIdx]+"/api/v1/auth/login", "", map[string]any{
		"username":    "admin-chaos",
		"password":    "admin-password",
		"client_name": "MetricsCheck",
		"device_id":   "metrics-1",
	}, http.StatusOK, &loginResp)
	metricsReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, peerURLs[backupIdx]+"/admin/v1/metrics", nil)
	metricsReq.Header.Set("Authorization", "Bearer "+loginResp.AccessToken)
	metricsResp, err := client.Do(metricsReq)
	if err != nil {
		t.Fatalf("GET /admin/v1/metrics: %v", err)
	}
	metricsBody, _ := io.ReadAll(metricsResp.Body)
	_ = metricsResp.Body.Close()
	if metricsResp.StatusCode != http.StatusOK {
		t.Fatalf("metrics status = %d", metricsResp.StatusCode)
	}
	metricsText := string(metricsBody)
	for _, metricName := range []string{
		"goby_compute_owner_forwarded_total",
		"goby_compute_owner_failovers_total",
		"goby_compute_owner_local_total",
	} {
		if !strings.Contains(metricsText, metricName) {
			t.Fatalf("metrics output missing %q", metricName)
		}
	}
}

func TestComputeRouterLoopPreventionAndAuth(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	mediaRoot := t.TempDir()
	relPath := "Movies/Loop/movie.mp4"
	absPath := filepath.Join(mediaRoot, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(absPath), 0o750); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(absPath, buildSyntheticAVMP4(), 0o640); err != nil {
		t.Fatalf("write synthetic mp4: %v", err)
	}
	posixBackend, err := storage.NewPOSIXBackend(mediaRoot)
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}
	defer func() { _ = posixBackend.Close() }()

	auth, err := workerwire.NewAuthenticator([]byte(testClusterWorkerSecret))
	if err != nil {
		t.Fatalf("NewAuthenticator: %v", err)
	}

	srvA := httptest.NewUnstartedServer(nil)
	srvB := httptest.NewUnstartedServer(nil)
	urlA := "http://" + srvA.Listener.Addr().String()
	urlB := "http://" + srvB.Listener.Addr().String()
	peers := []string{urlA, urlB}

	// Find an assetID deterministically owned by nodeA.
	probeRing := cluster.NewRing(cluster.RingConfig{SelfURL: urlA, PeerURLs: peers})
	var assetOwnedByA int64 = -1
	for id := int64(1); id <= 1000; id++ {
		if probeRing.OwnerForKey(mpcompute.OwnerKey(id, 1, "1080p-h264", "muxed")) == urlA {
			assetOwnedByA = id
			break
		}
	}
	if assetOwnedByA < 0 {
		t.Fatal("could not find asset owned by nodeA")
	}

	resolver := &staticAssetResolver{
		backend: posixBackend,
		assets: map[int64]mediaplane.AssetMeta{
			assetOwnedByA: {
				AssetID:       assetOwnedByA,
				ItemID:        1,
				LibraryID:     1,
				RelPath:       relPath,
				FileSize:      4096,
				Container:     "mp4",
				DurationMS:    16_000,
				MediaRevision: 1,
				Video:         &mediaplane.VideoTrackMeta{Index: 0, Codec: "h264", Width: 1920, Height: 1080},
			},
		},
	}

	runnerA := &instrumentedStreamRunner{nodeID: "node-a", maxSegIndex: 5}
	runnerB := &instrumentedStreamRunner{nodeID: "node-b", maxSegIndex: 5}

	makeNode := func(id, selfURL string, r compute.BackendRunner) *Node {
		t.Helper()
		n, err := NewNode(Config{
			NodeID:             id,
			TicketSecret:       testTicketSecret,
			WorkerSharedSecret: testClusterWorkerSecret,
			InternalURL:        selfURL,
			PeerURLs:           peers,
			TranscodeGridMS:    2000,
		}, Dependencies{
			WorkerAuth:      auth,
			AssetResolver:   resolver,
			TranscodeRunner: r,
			SchedulerConfig: compute.SchedulerConfig{
				MaxPoolSlots:      2,
				SeekDebounce:      -1,
				LookaheadSegments: 2,
				IdleTimeout:       10 * time.Second,
			},
		})
		if err != nil {
			t.Fatalf("NewNode %s: %v", id, err)
		}
		if err := n.Start(ctx); err != nil {
			t.Fatalf("Start %s: %v", id, err)
		}
		return n
	}

	nodeA := makeNode("node-a", urlA, runnerA)
	defer func() { _ = nodeA.Close(context.Background()) }()
	nodeB := makeNode("node-b", urlB, runnerB)
	defer func() { _ = nodeB.Close(context.Background()) }()

	srvA.Config.Handler = nodeA.Handler()
	srvB.Config.Handler = nodeB.Handler()
	srvA.Start()
	defer srvA.Close()
	srvB.Start()
	defer srvB.Close()

	payload := mpcompute.InternalSegmentRequest{
		SessionID:     55,
		UserID:        1,
		AssetID:       assetOwnedByA,
		MediaRevision: 1,
		ProfileHash:   "1080p-h264",
		Track:         "muxed",
		AudioTrackIdx: -1,
		SegmentIndex:  0,
		GridMS:        2000,
		StartMS:       0,
		DurationMS:    2000,
		Mode:          mediaplane.TranscodeModeWindowCMAF,
	}
	rawBody, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}

	// 1. Unauthenticated request -> 401.
	unauthReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, urlB+mpcompute.InternalComputeSegmentPath, bytes.NewReader(rawBody))
	unauthResp, err := http.DefaultClient.Do(unauthReq)
	if err != nil {
		t.Fatalf("unauth POST: %v", err)
	}
	_ = unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth status = %d, want 401", unauthResp.StatusCode)
	}

	// 2. Tampered body digest -> 401.
	tamperReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, urlB+mpcompute.InternalComputeSegmentPath, bytes.NewReader(rawBody))
	if err := auth.SignRequest(tamperReq, "node-a", mpcompute.SHA256HexBytes([]byte("different-body")), time.Now().UTC()); err != nil {
		t.Fatalf("SignRequest tamper: %v", err)
	}
	tamperResp, err := http.DefaultClient.Do(tamperReq)
	if err != nil {
		t.Fatalf("tamper POST: %v", err)
	}
	_ = tamperResp.Body.Close()
	if tamperResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("tamper status = %d, want 401", tamperResp.StatusCode)
	}

	// 3. Valid signed request with X-Goby-Compute-Hop: 1 sent to NON-OWNER nodeB must execute
	//    locally on nodeB and NEVER forward to owner nodeA (zero loop).
	hopReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, urlB+mpcompute.InternalComputeSegmentPath, bytes.NewReader(rawBody))
	hopReq.Header.Set("Content-Type", "application/json")
	hopReq.Header.Set(mpcompute.HeaderComputeHop, "1")
	if err := auth.SignRequest(hopReq, "node-a", mpcompute.SHA256HexBytes(rawBody), time.Now().UTC()); err != nil {
		t.Fatalf("SignRequest hop: %v", err)
	}
	hopResp, err := http.DefaultClient.Do(hopReq)
	if err != nil {
		t.Fatalf("hop POST: %v", err)
	}
	hopBody, _ := io.ReadAll(hopResp.Body)
	_ = hopResp.Body.Close()
	if hopResp.StatusCode != http.StatusOK {
		t.Fatalf("hop POST status = %d body=%q, want 200", hopResp.StatusCode, string(hopBody))
	}
	if !strings.Contains(string(hopBody), "by-node-b") {
		t.Fatalf("expected non-owner nodeB to execute locally on hop=1, got %q", string(hopBody))
	}
	if runnerB.starts.Load() != 1 || runnerA.starts.Load() != 0 {
		t.Fatalf("loop prevention violated: runnerB=%d runnerA=%d, want 1, 0",
			runnerB.starts.Load(), runnerA.starts.Load())
	}
	if st := nodeB.computeRouter.Stats(); st.Forwarded != 0 || st.Local != 1 {
		t.Fatalf("unexpected nodeB router stats: %+v", st)
	}
}

func TestComputeRouterSemanticErrorsDoNotTripBreakerOrFailover(t *testing.T) {
	ctx := context.Background()
	auth, err := workerwire.NewAuthenticator([]byte(testClusterWorkerSecret))
	if err != nil {
		t.Fatalf("NewAuthenticator: %v", err)
	}

	var (
		primaryHits atomic.Int32
		nextStatus  atomic.Int32
		nextErrCode atomic.Value
		nextRetry   atomic.Value
	)
	nextErrCode.Store("")
	nextRetry.Store("")

	primarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		primaryHits.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		if code, _ := nextErrCode.Load().(string); code != "" {
			w.Header().Set(mpcompute.HeaderComputeError, code)
		}
		if retry, _ := nextRetry.Load().(string); retry != "" {
			w.Header().Set("Retry-After", retry)
		}
		http.Error(w, "simulated", int(nextStatus.Load()))
	}))
	defer primarySrv.Close()

	selfURL := "http://self-node.local:8096"
	ring := cluster.NewRing(cluster.RingConfig{
		SelfURL:          selfURL,
		PeerURLs:         []string{primarySrv.URL},
		BreakerThreshold: 2,
		BreakerCooldown:  30 * time.Second,
	})

	// Find an assetID whose primary owner is primarySrv.URL.
	var assetID int64 = -1
	for id := int64(1); id <= 1000; id++ {
		if ring.OwnerForKey(mpcompute.OwnerKey(id, 1, "1080p-h264", "muxed")) == primarySrv.URL {
			assetID = id
			break
		}
	}
	if assetID < 0 {
		t.Fatal("failed to locate asset owned by primarySrv")
	}

	localRunner := &instrumentedStreamRunner{nodeID: "self-local", maxSegIndex: 4}
	localCache, err := segcache.NewRingStore(4<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	sched, err := compute.NewScheduler(localRunner, localCache, compute.SchedulerConfig{
		MaxPoolSlots:      2,
		SeekDebounce:      -1,
		LookaheadSegments: 2,
		IdleTimeout:       10 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	defer func() { _ = sched.Close() }()

	adapter := mpcompute.NewAdapter(mpcompute.AdapterConfig{
		Scheduler: sched,
		Now:       time.Now,
	})
	router := mpcompute.NewRouter(mpcompute.RouterConfig{
		Ring:           ring,
		Auth:           auth,
		NodeID:         "self-node",
		HTTPClient:     primarySrv.Client(),
		ForwardTimeout: 2 * time.Second,
		Segments:       localCache,
		Adapter:        adapter,
		Now:            time.Now,
	})
	adapter.SetComputeRouter(router)

	req := mediaplane.TranscodeRequest{
		Mode: mediaplane.TranscodeModeWindowCMAF,
		Asset: mediaplane.AssetMeta{
			AssetID:       assetID,
			MediaRevision: 1,
			DurationMS:    10_000,
		},
		Claims:       ticket.Claims{SessionID: 9, UserID: 1, AssetID: assetID, MediaRevision: 1},
		ProfileHash:  "1080p-h264",
		Track:        "muxed",
		SegmentIndex: 0,
		GridMS:       2000,
		DurationMS:   2000,
	}

	cases := []struct {
		name      string
		status    int
		errHeader string
		retryHdr  string
		checkErr  func(error) bool
	}{
		{
			name:      "503 pool_busy",
			status:    http.StatusServiceUnavailable,
			errHeader: mpcompute.ErrorPoolBusy,
			retryHdr:  "3",
			checkErr: func(err error) bool {
				var pe interface {
					PoolExhausted() bool
					RetryAfterSeconds() int
				}
				return errors.As(err, &pe) && pe.PoolExhausted() && pe.RetryAfterSeconds() == 3
			},
		},
		{
			name:      "503 no_matching_worker",
			status:    http.StatusServiceUnavailable,
			errHeader: mpcompute.ErrorNoMatchingWorker,
			checkErr:  func(err error) bool { return errors.Is(err, mediaplane.ErrWorkerUnavailable) },
		},
		{
			name:      "409 preempted",
			status:    http.StatusConflict,
			errHeader: mpcompute.ErrorPreempted,
			checkErr:  func(err error) bool { return errors.Is(err, mediaplane.ErrRequestPreempted) },
		},
		{
			name:      "504 stream_idle",
			status:    http.StatusGatewayTimeout,
			errHeader: mpcompute.ErrorStreamIdle,
			checkErr:  func(err error) bool { return errors.Is(err, mediaplane.ErrStreamIdle) },
		},
		{
			name:     "404 not_found",
			status:   http.StatusNotFound,
			checkErr: func(err error) bool { return errors.Is(err, mediaplane.ErrAssetNotFound) },
		},
	}

	for i, tc := range cases {
		nextStatus.Store(int32(tc.status))
		nextErrCode.Store(tc.errHeader)
		nextRetry.Store(tc.retryHdr)

		_, err := adapter.EnsureSegment(ctx, req)
		if !tc.checkErr(err) {
			t.Fatalf("%s: unexpected error %v", tc.name, err)
		}
		if got := primaryHits.Load(); got != int32(i+1) {
			t.Fatalf("%s: expected primaryHits=%d (breaker must stay closed), got %d", tc.name, i+1, got)
		}
		if localRunner.starts.Load() != 0 {
			t.Fatalf("%s: semantic error triggered pointless local failover", tc.name)
		}
	}

	// Now simulate real 500 internal server errors: 2 failures fail over locally AND trip circuit breaker open.
	nextStatus.Store(http.StatusInternalServerError)
	nextErrCode.Store("")
	nextRetry.Store("")
	hitsBefore500 := primaryHits.Load()

	for segIdx := 0; segIdx < 3; segIdx++ {
		r := req
		r.SegmentIndex = segIdx
		data, err := adapter.EnsureSegment(ctx, r)
		if err != nil {
			t.Fatalf("failover seg %d: %v", segIdx, err)
		}
		if !strings.Contains(string(data), "by-self-local") {
			t.Fatalf("failover seg %d payload = %q, want local execution", segIdx, string(data))
		}
	}
	// Only 2 requests should have hit the failing primary before the circuit opened; the 3rd skipped it.
	if delta := primaryHits.Load() - hitsBefore500; delta != 2 {
		t.Fatalf("expected exactly 2 primary hits before circuit opened, got %d", delta)
	}
	if localRunner.starts.Load() != 1 {
		t.Fatalf("expected 1 local failover stream serving seg/0..2, got %d", localRunner.starts.Load())
	}
}

type gatedOwnerProgressiveRunner struct {
	chunk0      []byte
	chunk1      []byte
	releaseGate chan struct{}
	abortAfter0 bool
	starts      atomic.Int64
}

func (r *gatedOwnerProgressiveRunner) RunStreamFrames(ctx context.Context, req compute.SegmentRequest, emitPart func(segIndex int, hdr mediaframe.Header, payload []byte, isFinal bool) error) error {
	emitChunk := func(segIndex int, chunk []byte, isFinal bool) error {
		return emitPart(segIndex, mediaframe.Header{}, chunk, isFinal)
	}
	r.starts.Add(1)
	if err := emitChunk(-1, []byte("init-owner-progressive"), true); err != nil {
		return err
	}
	if err := emitChunk(req.SegmentIndex, r.chunk0, false); err != nil {
		return err
	}
	select {
	case <-r.releaseGate:
	case <-ctx.Done():
		return ctx.Err()
	}
	if r.abortAfter0 {
		return errors.New("simulated owner encode failure mid-segment")
	}
	return emitChunk(req.SegmentIndex, r.chunk1, true)
}

func TestComputeRouterProgressiveChunkForwardingAndCacheBackfill(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	mediaRoot := t.TempDir()
	relPath := "Movies/Progressive/movie.mp4"
	absPath := filepath.Join(mediaRoot, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(absPath), 0o750); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(absPath, buildSyntheticAVMP4(), 0o640); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	posixBackend, err := storage.NewPOSIXBackend(mediaRoot)
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}
	defer func() { _ = posixBackend.Close() }()

	const (
		assetID     int64 = 888
		mediaRev    int32 = 1
		profileHash       = "1080p-h264"
		track             = "video"
		gridMS      int64 = 4000
	)
	resolver := &staticAssetResolver{
		backend: posixBackend,
		assets: map[int64]mediaplane.AssetMeta{
			assetID: {
				AssetID:       assetID,
				ItemID:        100,
				LibraryID:     1,
				RelPath:       relPath,
				FileSize:      4096,
				Container:     "mp4",
				DurationMS:    16_000,
				MediaRevision: mediaRev,
				Video:         &mediaplane.VideoTrackMeta{Index: 0, Codec: "h264", Width: 1920, Height: 1080},
				AudioTracks:   []mediaplane.TrackMeta{{Index: 1, Codec: "aac", Channels: 2, IsDefault: true}},
			},
		},
	}

	auth, err := workerwire.NewAuthenticator([]byte(testClusterWorkerSecret))
	if err != nil {
		t.Fatalf("NewAuthenticator: %v", err)
	}
	signer, err := ticket.NewSigner(ticket.KeyRing{
		ActiveEpoch: 1,
		Keys:        map[uint32][]byte{1: []byte(testClusterWorkerSecret)},
	})
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}

	// Build Compute Owner node with a gated progressive runner.
	ownerRunner := &gatedOwnerProgressiveRunner{
		chunk0:      []byte("OWNER-CHUNK-0-500MS-IDR|"),
		chunk1:      []byte("OWNER-CHUNK-1-REMAINDER-3500MS"),
		releaseGate: make(chan struct{}),
	}
	ownerCache, err := segcache.NewRingStore(8<<20, "")
	if err != nil {
		t.Fatalf("owner NewRingStore: %v", err)
	}
	ownerSched, err := compute.NewScheduler(ownerRunner, ownerCache, compute.SchedulerConfig{
		MaxPoolSlots: 4,
		SeekDebounce: -1,
		IdleTimeout:  -1,
	})
	if err != nil {
		t.Fatalf("owner NewScheduler: %v", err)
	}
	defer func() { _ = ownerSched.Close() }()

	ownerAdapter := mpcompute.NewAdapter(mpcompute.AdapterConfig{Scheduler: ownerSched, Now: time.Now})
	ownerMP, err := mediaplane.NewService(mediaplane.Config{
		Signer:         signer,
		Assets:         resolver,
		Segments:       ownerCache,
		Transcoder:     ownerAdapter,
		GridDurationMS: gridMS,
		Now:            time.Now,
	})
	if err != nil {
		t.Fatalf("owner mediaplane.NewService: %v", err)
	}
	ownerRouter := mpcompute.NewRouter(mpcompute.RouterConfig{
		Auth:       auth,
		NodeID:     "owner-node",
		Segments:   ownerCache,
		MediaPlane: ownerMP,
		Adapter:    ownerAdapter,
		Now:        time.Now,
	})
	ownerMux := http.NewServeMux()
	ownerMux.HandleFunc(mpcompute.InternalComputeSegmentPath, ownerRouter.ServeInternalComputeSegment)
	ownerSrv := httptest.NewServer(ownerMux)
	defer ownerSrv.Close()

	// Build Peer node whose consistent-hash ring maps this stream to ownerSrv.
	peerCache, err := segcache.NewRingStore(8<<20, "")
	if err != nil {
		t.Fatalf("peer NewRingStore: %v", err)
	}
	peerRunner := &instrumentedStreamRunner{nodeID: "peer-local", maxSegIndex: 10}
	peerSched, err := compute.NewScheduler(peerRunner, peerCache, compute.SchedulerConfig{
		MaxPoolSlots: 4,
		SeekDebounce: -1,
		IdleTimeout:  -1,
	})
	if err != nil {
		t.Fatalf("peer NewScheduler: %v", err)
	}
	defer func() { _ = peerSched.Close() }()

	peerAdapter := mpcompute.NewAdapter(mpcompute.AdapterConfig{Scheduler: peerSched, Now: time.Now})
	peerMP, err := mediaplane.NewService(mediaplane.Config{
		Signer:         signer,
		Assets:         resolver,
		Segments:       peerCache,
		Transcoder:     peerAdapter,
		GridDurationMS: gridMS,
		Now:            time.Now,
	})
	if err != nil {
		t.Fatalf("peer mediaplane.NewService: %v", err)
	}

	// Pick a selfURL that hashes away from ownerKey so ownerSrv is primary owner.
	ownerKey := mpcompute.OwnerKey(assetID, mediaRev, profileHash, track)
	selfURL := "http://peer-self.invalid:8096"
	var ring *cluster.Ring
	for attempt := 0; attempt < 4096; attempt++ {
		candSelf := fmt.Sprintf("http://peer-self-%d.invalid:8096", attempt)
		candRing := cluster.NewRing(cluster.RingConfig{
			SelfURL:  candSelf,
			PeerURLs: []string{ownerSrv.URL},
		})
		owners := candRing.OwnersForKey(ownerKey, 2)
		if len(owners) > 0 && owners[0] == ownerSrv.URL {
			selfURL = candSelf
			ring = candRing
			break
		}
	}
	if ring == nil {
		t.Fatalf("could not construct ring with %s as primary owner for %s", ownerSrv.URL, ownerKey)
	}
	_ = selfURL

	peerRouter := mpcompute.NewRouter(mpcompute.RouterConfig{
		Ring:           ring,
		Auth:           auth,
		NodeID:         "peer-node",
		HTTPClient:     ownerSrv.Client(),
		ForwardTimeout: 5 * time.Second,
		Segments:       peerCache,
		MediaPlane:     peerMP,
		Adapter:        peerAdapter,
		Now:            time.Now,
	})
	peerAdapter.SetComputeRouter(peerRouter)

	peerSrv := httptest.NewServer(peerMP.Handler())
	defer peerSrv.Close()

	tok, _, err := signer.Sign(ticket.Claims{
		UserID:         1,
		SessionID:      42,
		AssetID:        assetID,
		MediaRevision:  mediaRev,
		AllowedPrefix:  fmt.Sprintf("/media/v1/assets/%d/", assetID),
		AllowTranscode: true,
	}, time.Now().UTC(), time.Minute)
	if err != nil {
		t.Fatalf("signer.Sign: %v", err)
	}

	segURL := fmt.Sprintf("%s/media/v1/assets/%d/transcode/%s/seg/0.m4s?%s=%s",
		peerSrv.URL, assetID, profileHash, ticket.QueryParam, tok)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, segURL, nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	resp, err := peerSrv.Client().Do(httpReq)
	if err != nil {
		t.Fatalf("GET seg/0.m4s: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET seg/0.m4s status = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "video/iso.segment" {
		t.Fatalf("Content-Type = %q, want video/iso.segment", ct)
	}

	// Read exact len(chunk0) bytes BEFORE releasing chunk1 gate on the Compute Owner!
	firstBuf := make([]byte, len(ownerRunner.chunk0))
	readDone := make(chan error, 1)
	go func() {
		_, rerr := io.ReadFull(resp.Body, firstBuf)
		readDone <- rerr
	}()
	select {
	case rerr := <-readDone:
		if rerr != nil {
			t.Fatalf("read chunk0 progressively: %v", rerr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for progressive chunk0 through Peer -> Compute Owner before chunk1 gate opened")
	}
	if !bytes.Equal(firstBuf, ownerRunner.chunk0) {
		t.Fatalf("first chunk = %q, want %q", firstBuf, ownerRunner.chunk0)
	}

	// Peer local cache MUST NOT be backfilled while segment is still incomplete.
	segKey := segcache.SegmentKey{
		AssetID:       assetID,
		MediaRevision: mediaRev,
		ProfileHash:   profileHash,
		Track:         track,
		Index:         0,
	}
	if _, cerr := peerCache.Get(ctx, segKey); cerr == nil {
		t.Fatal("peer local segcache was prematurely populated before segment EOF")
	}

	// Release Chunk 1 gate on Compute Owner and read remainder to EOF.
	close(ownerRunner.releaseGate)
	rest, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read remainder: %v", err)
	}
	if !bytes.Equal(rest, ownerRunner.chunk1) {
		t.Fatalf("second chunk = %q, want %q", rest, ownerRunner.chunk1)
	}

	wantFull := append(append([]byte(nil), ownerRunner.chunk0...), ownerRunner.chunk1...)
	// Wait briefly for peer handler to finish post-EOF cache backfill.
	var cachedPeer []byte
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if d, cerr := peerCache.Get(ctx, segKey); cerr == nil {
			cachedPeer = d
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !bytes.Equal(cachedPeer, wantFull) {
		t.Fatalf("peer local cache backfill = %q, want %q", cachedPeer, wantFull)
	}
	if ownerRunner.starts.Load() != 1 || peerRunner.starts.Load() != 0 {
		t.Fatalf("expected ownerStarts=1 peerStarts=0, got owner=%d peer=%d",
			ownerRunner.starts.Load(), peerRunner.starts.Load())
	}

	// Verify mid-segment abort on Compute Owner does NOT backfill peer local cache.
	ownerRunner.abortAfter0 = true
	ownerRunner.releaseGate = make(chan struct{})
	close(ownerRunner.releaseGate)
	seg1Key := segKey
	seg1Key.Index = 1
	_, abortErr := peerAdapter.StreamSegmentFrames(ctx, mediaplane.TranscodeRequest{
		Mode:          mediaplane.TranscodeModeWindowCMAF,
		Asset:         resolver.assets[assetID],
		Backend:       posixBackend,
		Claims:        ticket.Claims{UserID: 1, SessionID: 43, AssetID: assetID, MediaRevision: mediaRev},
		ProfileHash:   profileHash,
		Track:         track,
		AudioTrackIdx: 1,
		SegmentIndex:  1,
		GridMS:        gridMS,
		StartMS:       4000,
		DurationMS:    4000,
	}, func(mediaframe.Header, []byte) error { return nil })
	if abortErr == nil {
		t.Fatal("expected error from mid-segment aborted Compute Owner stream, got nil")
	}
	if _, cerr := peerCache.Get(ctx, seg1Key); cerr == nil {
		t.Fatal("aborted mid-segment response polluted peer local cache!")
	}

	// End-to-end HTTP check: when Compute Owner sends X-Goby-Compute-Error trailer
	// mid-stream, the edge mediaplane handler MUST abort the client HTTP response
	// (no clean chunked EOF) and send Cache-Control: no-store.
	abortResp, err := peerSrv.Client().Get(fmt.Sprintf("%s/media/v1/assets/%d/transcode/%s/seg/1.m4s?%s=%s",
		peerSrv.URL, assetID, profileHash, ticket.QueryParam, tok))
	if err != nil {
		t.Fatalf("HTTP GET aborted seg1: %v", err)
	}
	if cc := abortResp.Header.Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("edge cold stream Cache-Control = %q, want no-store", cc)
	}
	_, httpReadErr := io.ReadAll(abortResp.Body)
	_ = abortResp.Body.Close()
	if httpReadErr == nil {
		t.Fatal("expected edge HTTP client read error when Compute Owner aborted mid-stream, got clean EOF")
	}
}

func TestComputeRouterPropagatesRequestIDHeader(t *testing.T) {
	ctx := reqid.WithContext(context.Background(), "trace-compute-hop-55")
	auth, err := workerwire.NewAuthenticator([]byte(strings.Repeat("x", 32)))
	if err != nil {
		t.Fatalf("NewAuthenticator: %v", err)
	}

	var receivedReqID atomic.Value
	ownerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedReqID.Store(r.Header.Get(reqid.Header))
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("forwarded-segment-bytes"))
	}))
	defer ownerSrv.Close()

	assetID := int64(777)
	ownerKey := mpcompute.OwnerKey(assetID, 1, "1080p", "muxed")
	var ring *cluster.Ring
	for attempt := 0; attempt < 4096; attempt++ {
		candSelf := fmt.Sprintf("http://reqid-self-%d.invalid:8096", attempt)
		candRing := cluster.NewRing(cluster.RingConfig{
			SelfURL:  candSelf,
			PeerURLs: []string{ownerSrv.URL},
		})
		if owners := candRing.OwnersForKey(ownerKey, 1); len(owners) > 0 && owners[0] == ownerSrv.URL {
			ring = candRing
			break
		}
	}
	if ring == nil {
		t.Fatalf("could not construct ring mapping %s to %s", ownerKey, ownerSrv.URL)
	}

	router := mpcompute.NewRouter(mpcompute.RouterConfig{
		Ring:           ring,
		Auth:           auth,
		NodeID:         "edge-a",
		HTTPClient:     ownerSrv.Client(),
		ForwardTimeout: 5 * time.Second,
		Now:            time.Now,
	})

	got, err := router.RouteOrLocal(ctx, mediaplane.TranscodeRequest{
		Mode: mediaplane.TranscodeModeWindowCMAF,
		Asset: mediaplane.AssetMeta{
			AssetID:       assetID,
			MediaRevision: 1,
		},
		Claims:       ticket.Claims{UserID: 1, SessionID: 10, AssetID: assetID, MediaRevision: 1},
		ProfileHash:  "1080p",
		Track:        "muxed",
		SegmentIndex: 0,
		GridMS:       4000,
	})
	if err != nil {
		t.Fatalf("RouteOrLocal: %v", err)
	}
	if string(got) != "forwarded-segment-bytes" {
		t.Fatalf("segment = %q, want forwarded-segment-bytes", string(got))
	}
	if gotID, _ := receivedReqID.Load().(string); gotID != "trace-compute-hop-55" {
		t.Fatalf("Compute Owner received X-Request-Id = %q, want trace-compute-hop-55", gotID)
	}
}

type captureSourceRangeRunner struct {
	mu             sync.Mutex
	sourceRangeURL string
}

func (r *captureSourceRangeRunner) RunStreamFrames(_ context.Context, req compute.SegmentRequest, emitPart func(segIndex int, hdr mediaframe.Header, payload []byte, isFinal bool) error) error {
	r.mu.Lock()
	r.sourceRangeURL = req.SourceRangeURL
	r.mu.Unlock()
	if err := emitPart(-1, mediaframe.Header{}, []byte("init-authgen-test"), true); err != nil {
		return err
	}
	return emitPart(req.SegmentIndex, mediaframe.Header{}, []byte("seg-authgen-ok"), true)
}

func TestComputeRouterPropagatesAuthGenAndPolicyVersion(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	mediaRoot := t.TempDir()
	relPath := "Movies/AuthGen/movie.mp4"
	absPath := filepath.Join(mediaRoot, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(absPath), 0o750); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(absPath, buildSyntheticAVMP4(), 0o640); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	posixBackend, err := storage.NewPOSIXBackend(mediaRoot)
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}
	defer func() { _ = posixBackend.Close() }()

	const (
		assetID     int64 = 901
		mediaRev    int32 = 1
		profileHash       = "1080p-h264"
		track             = "video"
		gridMS      int64 = 2000
	)
	resolver := &staticAssetResolver{
		backend: posixBackend,
		assets: map[int64]mediaplane.AssetMeta{
			assetID: {
				AssetID:       assetID,
				ItemID:        10,
				LibraryID:     1,
				RelPath:       relPath,
				FileSize:      4096,
				Container:     "mp4",
				DurationMS:    10_000,
				MediaRevision: mediaRev,
				Video:         &mediaplane.VideoTrackMeta{Index: 0, Codec: "h264", Width: 1920, Height: 1080},
			},
		},
	}

	auth, err := workerwire.NewAuthenticator([]byte(testClusterWorkerSecret))
	if err != nil {
		t.Fatalf("NewAuthenticator: %v", err)
	}
	signer, err := ticket.NewSigner(ticket.KeyRing{
		ActiveEpoch: 1,
		Keys:        map[uint32][]byte{1: []byte(testTicketSecret)},
	})
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	// Enforce strict non-zero AuthGen exactly as NewPGNode does in production.
	signer.SetRequireAuthGen(true)

	ownerRunner := &captureSourceRangeRunner{}
	ownerCache, err := segcache.NewRingStore(4<<20, "")
	if err != nil {
		t.Fatalf("owner NewRingStore: %v", err)
	}
	ownerSched, err := compute.NewScheduler(ownerRunner, ownerCache, compute.SchedulerConfig{
		MaxPoolSlots: 2,
		SeekDebounce: -1,
		IdleTimeout:  -1,
	})
	if err != nil {
		t.Fatalf("owner NewScheduler: %v", err)
	}
	defer func() { _ = ownerSched.Close() }()

	var ownerLogBuf bytes.Buffer
	ownerLogger := slog.New(slog.NewTextHandler(&ownerLogBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))

	ownerAdapter := mpcompute.NewAdapter(mpcompute.AdapterConfig{
		Scheduler:   ownerSched,
		InternalURL: "http://owner-internal.local:8096",
		Signer:      signer,
		Now:         time.Now,
		Logger:      ownerLogger,
	})
	ownerMP, err := mediaplane.NewService(mediaplane.Config{
		Signer:         signer,
		Assets:         resolver,
		Segments:       ownerCache,
		Transcoder:     ownerAdapter,
		GridDurationMS: gridMS,
		Now:            time.Now,
	})
	if err != nil {
		t.Fatalf("owner mediaplane.NewService: %v", err)
	}
	ownerRouter := mpcompute.NewRouter(mpcompute.RouterConfig{
		Auth:              auth,
		NodeID:            "owner-node",
		Segments:          ownerCache,
		MediaPlane:        ownerMP,
		Adapter:           ownerAdapter,
		LocalMediaFrameFn: ownerAdapter.StreamSegmentFramesLocal,
		Now:               time.Now,
	})
	ownerMux := http.NewServeMux()
	ownerMux.HandleFunc(mpcompute.InternalComputeSegmentPath, ownerRouter.ServeInternalComputeSegment)
	ownerSrv := httptest.NewServer(ownerMux)
	defer ownerSrv.Close()

	peerCache, err := segcache.NewRingStore(4<<20, "")
	if err != nil {
		t.Fatalf("peer NewRingStore: %v", err)
	}
	ownerKey := mpcompute.OwnerKey(assetID, mediaRev, profileHash, track)
	var ring *cluster.Ring
	for attempt := 0; attempt < 4096; attempt++ {
		candSelf := fmt.Sprintf("http://authgen-peer-%d.invalid:8096", attempt)
		candRing := cluster.NewRing(cluster.RingConfig{
			SelfURL:  candSelf,
			PeerURLs: []string{ownerSrv.URL},
		})
		if owners := candRing.OwnersForKey(ownerKey, 1); len(owners) > 0 && owners[0] == ownerSrv.URL {
			ring = candRing
			break
		}
	}
	if ring == nil {
		t.Fatalf("could not construct ring mapping %s to %s", ownerKey, ownerSrv.URL)
	}

	peerRouter := mpcompute.NewRouter(mpcompute.RouterConfig{
		Ring:           ring,
		Auth:           auth,
		NodeID:         "peer-node",
		HTTPClient:     ownerSrv.Client(),
		ForwardTimeout: 5 * time.Second,
		Segments:       peerCache,
		Now:            time.Now,
	})

	got, err := peerRouter.RouteOrLocal(ctx, mediaplane.TranscodeRequest{
		Mode:          mediaplane.TranscodeModeWindowCMAF,
		Asset:         resolver.assets[assetID],
		Backend:       posixBackend,
		Claims:        ticket.Claims{UserID: 7, SessionID: 42, PolicyVersion: 5, AuthGen: 9, AssetID: assetID, MediaRevision: mediaRev},
		ProfileHash:   profileHash,
		Track:         track,
		AudioTrackIdx: -1,
		SegmentIndex:  0,
		GridMS:        gridMS,
		StartMS:       0,
		DurationMS:    gridMS,
	})
	if err != nil {
		t.Fatalf("RouteOrLocal with strict AuthGen: %v", err)
	}
	if string(got) != "seg-authgen-ok" {
		t.Fatalf("segment payload = %q, want seg-authgen-ok", string(got))
	}

	ownerRunner.mu.Lock()
	rangeURL := ownerRunner.sourceRangeURL
	ownerRunner.mu.Unlock()
	if rangeURL == "" {
		t.Fatalf("expected non-empty SourceRangeURL on Compute Owner under SetRequireAuthGen(true), logs=%q", ownerLogBuf.String())
	}
	parsedURL, err := url.Parse(rangeURL)
	if err != nil {
		t.Fatalf("parse SourceRangeURL %q: %v", rangeURL, err)
	}
	tok := parsedURL.Query().Get(ticket.QueryParam)
	if tok == "" {
		t.Fatalf("SourceRangeURL %q missing ticket query param", rangeURL)
	}
	verifiedClaims, err := signer.VerifyPath(tok, parsedURL.Path, time.Now().UTC())
	if err != nil {
		t.Fatalf("VerifyPath on Compute Owner SourceRangeURL ticket: %v", err)
	}
	if verifiedClaims.AuthGen != 9 || verifiedClaims.PolicyVersion != 5 {
		t.Fatalf("verified SourceRangeURL claims = (AuthGen=%d, PolicyVersion=%d), want (9, 5)",
			verifiedClaims.AuthGen, verifiedClaims.PolicyVersion)
	}

	// Verify signing failure (missing AuthGen under strict mode) emits a warning log
	// rather than silently discarding the error.
	ownerLogBuf.Reset()
	segReq, err := ownerAdapter.BuildSegmentRequest(ctx, mediaplane.TranscodeRequest{
		Mode:          mediaplane.TranscodeModeWindowCMAF,
		Asset:         resolver.assets[assetID],
		Backend:       posixBackend,
		Claims:        ticket.Claims{UserID: 7, SessionID: 42, AuthGen: 0, AssetID: assetID, MediaRevision: mediaRev},
		ProfileHash:   profileHash,
		Track:         track,
		AudioTrackIdx: -1,
		SegmentIndex:  1,
		GridMS:        gridMS,
		StartMS:       gridMS,
		DurationMS:    gridMS,
	})
	if err != nil {
		t.Fatalf("buildSegmentRequest(zero AuthGen): %v", err)
	}
	if segReq.SourceRangeURL != "" {
		t.Fatalf("expected empty SourceRangeURL on missing AuthGen, got %q", segReq.SourceRangeURL)
	}
	if !strings.Contains(ownerLogBuf.String(), "failed to sign internal source range ticket") {
		t.Fatalf("expected warning log when internal source range ticket signing fails, got %q", ownerLogBuf.String())
	}
}

type mediaFramePartSpec struct {
	hdr     mediaframe.Header
	payload []byte
}

type fakeMediaFrameOwnerRunner struct {
	initBytes   []byte
	partsBySeg  map[int][]mediaFramePartSpec
	abortAfter0 atomic.Bool
	starts      atomic.Int64
}

func (r *fakeMediaFrameOwnerRunner) RunStreamFrames(_ context.Context, req compute.SegmentRequest, emitPart func(segIndex int, hdr mediaframe.Header, payload []byte, isFinal bool) error) error {
	r.starts.Add(1)
	if err := emitPart(-1, mediaframe.Header{}, r.initBytes, true); err != nil {
		return err
	}
	abort := r.abortAfter0.Load()
	parts := r.partsBySeg[req.SegmentIndex]
	for i, p := range parts {
		isFinal := i == len(parts)-1
		if abort && i > 0 {
			return errors.New("simulated owner mediaframe abort mid-segment")
		}
		if err := emitPart(req.SegmentIndex, p.hdr, p.payload, isFinal && !abort); err != nil {
			return err
		}
	}
	if abort {
		return errors.New("simulated owner mediaframe abort mid-segment")
	}
	return nil
}

func TestComputeRouterRouteOrLocalMediaFramesPreservesAtomicParts(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	mediaRoot := t.TempDir()
	relPath := "Movies/MediaFrame/movie.mp4"
	absPath := filepath.Join(mediaRoot, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(absPath), 0o750); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(absPath, buildSyntheticAVMP4(), 0o640); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	posixBackend, err := storage.NewPOSIXBackend(mediaRoot)
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}
	defer func() { _ = posixBackend.Close() }()

	const (
		assetID     int64 = 902
		mediaRev    int32 = 2
		profileHash       = "1080p-h264"
		track             = "video"
		gridMS      int64 = 2000
	)
	resolver := &staticAssetResolver{
		backend: posixBackend,
		assets: map[int64]mediaplane.AssetMeta{
			assetID: {
				AssetID:       assetID,
				ItemID:        20,
				LibraryID:     1,
				RelPath:       relPath,
				FileSize:      4096,
				Container:     "mp4",
				DurationMS:    12_000,
				MediaRevision: mediaRev,
				Video:         &mediaplane.VideoTrackMeta{Index: 0, Codec: "h264", Width: 1920, Height: 1080},
			},
		},
	}

	auth, err := workerwire.NewAuthenticator([]byte(testClusterWorkerSecret))
	if err != nil {
		t.Fatalf("NewAuthenticator: %v", err)
	}
	signer, err := ticket.NewSigner(ticket.KeyRing{
		ActiveEpoch: 1,
		Keys:        map[uint32][]byte{1: []byte(testTicketSecret)},
	})
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}

	// Build two atomic moof+mdat parts substantially larger than computeStreamReadBufBytes (32 KiB)
	// to prove zero mid-box TCP slicing across the HTTP peer hop.
	part0Payload := bytes.Repeat([]byte("M0OF-PART0-IDR-ATOMIC-BOX!"), 4000) // ~104 KiB (> 32 KiB)
	part1Payload := bytes.Repeat([]byte("M0OF-PART1-NONIDR-ATOMIC!!"), 3000) // ~78 KiB (> 32 KiB)
	wantParts := []mediaFramePartSpec{
		{
			hdr: mediaframe.Header{
				Version:    mediaframe.Version1,
				Type:       mediaframe.TypePart,
				Flags:      mediaframe.FlagIDR | mediaframe.FlagVideo,
				SegIndex:   0,
				PartIndex:  0,
				StartUS:    0,
				DurationUS: 500_000,
			},
			payload: part0Payload,
		},
		{
			hdr: mediaframe.Header{
				Version:    mediaframe.Version1,
				Type:       mediaframe.TypePart,
				Flags:      mediaframe.FlagVideo | mediaframe.FlagFinalPart,
				SegIndex:   0,
				PartIndex:  1,
				StartUS:    500_000,
				DurationUS: 1_500_000,
			},
			payload: part1Payload,
		},
	}

	ownerRunner := &fakeMediaFrameOwnerRunner{
		initBytes: []byte("ftyp-moov-init-owner"),
		partsBySeg: map[int][]mediaFramePartSpec{
			0: wantParts,
			1: wantParts,
		},
	}
	ownerCache, err := segcache.NewRingStore(16<<20, "")
	if err != nil {
		t.Fatalf("owner NewRingStore: %v", err)
	}
	ownerSched, err := compute.NewScheduler(ownerRunner, ownerCache, compute.SchedulerConfig{
		MaxPoolSlots: 2,
		SeekDebounce: -1,
		IdleTimeout:  -1,
	})
	if err != nil {
		t.Fatalf("owner NewScheduler: %v", err)
	}
	defer func() { _ = ownerSched.Close() }()

	ownerAdapter := mpcompute.NewAdapter(mpcompute.AdapterConfig{Scheduler: ownerSched, Now: time.Now})
	ownerMP, err := mediaplane.NewService(mediaplane.Config{
		Signer:         signer,
		Assets:         resolver,
		Segments:       ownerCache,
		Transcoder:     ownerAdapter,
		GridDurationMS: gridMS,
		Now:            time.Now,
	})
	if err != nil {
		t.Fatalf("owner mediaplane.NewService: %v", err)
	}
	ownerRouter := mpcompute.NewRouter(mpcompute.RouterConfig{
		Auth:              auth,
		NodeID:            "owner-mf-node",
		Segments:          ownerCache,
		MediaPlane:        ownerMP,
		Adapter:           ownerAdapter,
		LocalMediaFrameFn: ownerAdapter.StreamSegmentFramesLocal,
		Now:               time.Now,
	})
	ownerMux := http.NewServeMux()
	ownerMux.HandleFunc(mpcompute.InternalComputeSegmentPath, ownerRouter.ServeInternalComputeSegment)
	ownerSrv := httptest.NewServer(ownerMux)
	defer ownerSrv.Close()

	peerCache, err := segcache.NewRingStore(16<<20, "")
	if err != nil {
		t.Fatalf("peer NewRingStore: %v", err)
	}
	peerRunner := &instrumentedStreamRunner{nodeID: "peer-should-not-run", maxSegIndex: 5}
	peerSched, err := compute.NewScheduler(peerRunner, peerCache, compute.SchedulerConfig{
		MaxPoolSlots: 2,
		SeekDebounce: -1,
		IdleTimeout:  -1,
	})
	if err != nil {
		t.Fatalf("peer NewScheduler: %v", err)
	}
	defer func() { _ = peerSched.Close() }()

	ownerKey := mpcompute.OwnerKey(assetID, mediaRev, profileHash, track)
	var ring *cluster.Ring
	for attempt := 0; attempt < 4096; attempt++ {
		candSelf := fmt.Sprintf("http://mf-peer-%d.invalid:8096", attempt)
		candRing := cluster.NewRing(cluster.RingConfig{
			SelfURL:  candSelf,
			PeerURLs: []string{ownerSrv.URL},
		})
		if owners := candRing.OwnersForKey(ownerKey, 1); len(owners) > 0 && owners[0] == ownerSrv.URL {
			ring = candRing
			break
		}
	}
	if ring == nil {
		t.Fatalf("could not construct ring mapping %s to %s", ownerKey, ownerSrv.URL)
	}

	peerAdapter := mpcompute.NewAdapter(mpcompute.AdapterConfig{Scheduler: peerSched, Now: time.Now})
	peerRouter := mpcompute.NewRouter(mpcompute.RouterConfig{
		Ring:              ring,
		Auth:              auth,
		NodeID:            "peer-mf-node",
		HTTPClient:        ownerSrv.Client(),
		ForwardTimeout:    5 * time.Second,
		Segments:          peerCache,
		Adapter:           peerAdapter,
		LocalMediaFrameFn: peerAdapter.StreamSegmentFramesLocal,
		Now:               time.Now,
	})
	peerAdapter.SetComputeRouter(peerRouter)

	var gotParts []mediaFramePartSpec
	_, err = peerAdapter.StreamSegmentFrames(ctx, mediaplane.TranscodeRequest{
		Mode:          mediaplane.TranscodeModeWindowCMAF,
		Asset:         resolver.assets[assetID],
		Backend:       posixBackend,
		Claims:        ticket.Claims{UserID: 3, SessionID: 19, PolicyVersion: 2, AuthGen: 4, AssetID: assetID, MediaRevision: mediaRev},
		ProfileHash:   profileHash,
		Track:         track,
		AudioTrackIdx: -1,
		SegmentIndex:  0,
		GridMS:        gridMS,
		StartMS:       0,
		DurationMS:    gridMS,
	}, func(hdr mediaframe.Header, payload []byte) error {
		cp := make([]byte, len(payload))
		copy(cp, payload)
		gotParts = append(gotParts, mediaFramePartSpec{hdr: hdr, payload: cp})
		return nil
	})
	if err != nil {
		t.Fatalf("StreamSegmentFrames across peer hop: %v", err)
	}

	if len(gotParts) != len(wantParts) {
		t.Fatalf("received %d parts across peer hop, want %d (no 32 KiB slicing allowed!)", len(gotParts), len(wantParts))
	}
	for i, want := range wantParts {
		got := gotParts[i]
		if got.hdr.Type != mediaframe.TypePart {
			t.Fatalf("part[%d].Type = %v, want TypePart", i, got.hdr.Type)
		}
		if got.hdr.PartIndex != want.hdr.PartIndex ||
			got.hdr.StartUS != want.hdr.StartUS ||
			got.hdr.DurationUS != want.hdr.DurationUS ||
			got.hdr.Flags != want.hdr.Flags {
			t.Fatalf("part[%d] header mismatch:\n got  %+v\n want %+v", i, got.hdr, want.hdr)
		}
		if !bytes.Equal(got.payload, want.payload) {
			t.Fatalf("part[%d] payload mismatch: len got=%d want=%d", i, len(got.payload), len(want.payload))
		}
	}
	if peerRunner.starts.Load() != 0 || ownerRunner.starts.Load() != 1 {
		t.Fatalf("expected peerStarts=0 ownerStarts=1, got peer=%d owner=%d",
			peerRunner.starts.Load(), ownerRunner.starts.Load())
	}
	if st := peerRouter.Stats(); st.Forwarded != 1 {
		t.Fatalf("expected peerRouter Forwarded=1, got %+v", st)
	}

	// Peer local segcache must have been backfilled as a verbatim SegmentBundle!
	segKey := segcache.SegmentKey{
		AssetID:       assetID,
		MediaRevision: mediaRev,
		ProfileHash:   profileHash,
		Track:         track,
		Index:         0,
	}
	cachedRaw, cerr := peerCache.Get(ctx, segKey)
	if cerr != nil {
		t.Fatalf("peerCache.Get(seg 0): %v", cerr)
	}
	bParts, bPayload, ok := mediaframe.DecodeBundle(cachedRaw)
	if !ok || len(bParts) != len(wantParts) {
		t.Fatalf("expected peer local cache SegmentBundle with %d parts, ok=%v len=%d", len(wantParts), ok, len(bParts))
	}
	for i, want := range wantParts {
		if bParts[i].PartIndex != want.hdr.PartIndex ||
			bParts[i].StartUS != want.hdr.StartUS ||
			bParts[i].DurationUS != want.hdr.DurationUS ||
			bParts[i].Flags != want.hdr.Flags {
			t.Fatalf("cached bundle part[%d] meta mismatch: got %+v want %+v", i, bParts[i], want.hdr)
		}
		slice, sok := bParts[i].Slice(bPayload)
		if !sok || !bytes.Equal(slice, want.payload) {
			t.Fatalf("cached bundle part[%d] payload mismatch (ok=%v len=%d)", i, sok, len(slice))
		}
	}

	// Verify mid-stream abort in mediaframe.v1 mode surfaces an error and does NOT pollute peerCache.
	ownerRunner.abortAfter0.Store(true)
	seg1Key := segKey
	seg1Key.Index = 1
	_, abortErr := peerAdapter.StreamSegmentFrames(ctx, mediaplane.TranscodeRequest{
		Mode:          mediaplane.TranscodeModeWindowCMAF,
		Asset:         resolver.assets[assetID],
		Backend:       posixBackend,
		Claims:        ticket.Claims{UserID: 3, SessionID: 20, PolicyVersion: 2, AuthGen: 4, AssetID: assetID, MediaRevision: mediaRev},
		ProfileHash:   profileHash,
		Track:         track,
		AudioTrackIdx: -1,
		SegmentIndex:  1,
		GridMS:        gridMS,
		StartMS:       gridMS,
		DurationMS:    gridMS,
	}, func(mediaframe.Header, []byte) error { return nil })
	if abortErr == nil {
		t.Fatal("expected error from mid-stream aborted mediaframe.v1 Compute Owner response, got nil")
	}
	if _, cerr := peerCache.Get(ctx, seg1Key); cerr == nil {
		t.Fatal("aborted mediaframe.v1 response polluted peer local cache")
	}
}
