package segcache

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/kernel/workerwire"
	"github.com/moooyo/goby/internal/platform/s3client"
)

type fakeS3Object struct {
	data    []byte
	modTime time.Time
	etag    string
}

type fakeS3Server struct {
	mu      sync.Mutex
	objects map[string]fakeS3Object
	pageCap int

	puts         atomic.Int64
	gets         atomic.Int64
	deletes      atomic.Int64
	batchDeletes atomic.Int64
	lists        atomic.Int64
}

func newFakeS3Server(pageCap int) (*fakeS3Server, *httptest.Server) {
	s := &fakeS3Server{
		objects: make(map[string]fakeS3Object),
		pageCap: pageCap,
	}
	return s, httptest.NewServer(http.HandlerFunc(s.serveHTTP))
}

func (s *fakeS3Server) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 ") {
		http.Error(w, "missing SigV4 auth", http.StatusForbidden)
		return
	}
	trimmed := strings.TrimPrefix(r.URL.Path, "/")
	parts := strings.SplitN(trimmed, "/", 2)
	if len(parts) == 0 || parts[0] == "" {
		http.NotFound(w, r)
		return
	}
	key := ""
	if len(parts) == 2 {
		key = parts[1]
	}

	if r.Method == http.MethodGet && r.URL.Query().Get("list-type") == "2" {
		s.lists.Add(1)
		s.handleList(w, r)
		return
	}
	if r.Method == http.MethodPost && r.URL.Query().Has("delete") {
		s.batchDeletes.Add(1)
		s.handleBatchDelete(w, r)
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	switch r.Method {
	case http.MethodPut:
		s.puts.Add(1)
		raw, _ := io.ReadAll(r.Body)
		sum := sha256.Sum256(raw)
		if gotHash := r.Header.Get("X-Amz-Content-Sha256"); gotHash != "" && gotHash != "UNSIGNED-PAYLOAD" {
			if wantHash := hex.EncodeToString(sum[:]); gotHash != wantHash {
				http.Error(w, "sha256 mismatch", http.StatusBadRequest)
				return
			}
		}
		etag := hex.EncodeToString(sum[:16])
		s.objects[key] = fakeS3Object{
			data:    raw,
			modTime: time.Now().UTC().Truncate(time.Second),
			etag:    etag,
		}
		w.Header().Set("ETag", `"`+etag+`"`)
		w.WriteHeader(http.StatusOK)
	case http.MethodGet:
		s.gets.Add(1)
		obj, ok := s.objects[key]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(obj.data)))
		w.Header().Set("ETag", `"`+obj.etag+`"`)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(obj.data)
	case http.MethodDelete:
		s.deletes.Add(1)
		delete(s.objects, key)
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (s *fakeS3Server) handleList(w http.ResponseWriter, r *http.Request) {
	prefix := r.URL.Query().Get("prefix")
	startAfter := r.URL.Query().Get("continuation-token")

	s.mu.Lock()
	keys := make([]string, 0, len(s.objects))
	for k := range s.objects {
		if strings.HasPrefix(k, prefix) && (startAfter == "" || k > startAfter) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	truncated := false
	nextToken := ""
	if s.pageCap > 0 && len(keys) > s.pageCap {
		truncated = true
		keys = keys[:s.pageCap]
		nextToken = keys[len(keys)-1]
	}

	type contentXML struct {
		Key          string `xml:"Key"`
		LastModified string `xml:"LastModified"`
		ETag         string `xml:"ETag"`
		Size         int64  `xml:"Size"`
	}
	type listRespXML struct {
		XMLName               xml.Name     `xml:"ListBucketResult"`
		IsTruncated           bool         `xml:"IsTruncated"`
		NextContinuationToken string       `xml:"NextContinuationToken,omitempty"`
		Contents              []contentXML `xml:"Contents"`
	}
	resp := listRespXML{
		IsTruncated:           truncated,
		NextContinuationToken: nextToken,
	}
	for _, k := range keys {
		obj := s.objects[k]
		resp.Contents = append(resp.Contents, contentXML{
			Key:          k,
			LastModified: obj.modTime.Format(time.RFC3339),
			ETag:         `"` + obj.etag + `"`,
			Size:         int64(len(obj.data)),
		})
	}
	s.mu.Unlock()

	raw, _ := xml.Marshal(resp)
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
}

func (s *fakeS3Server) handleBatchDelete(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "read body", http.StatusBadRequest)
		return
	}
	md5Sum := md5.Sum(raw)
	wantMD5 := base64.StdEncoding.EncodeToString(md5Sum[:])
	if gotMD5 := r.Header.Get("Content-MD5"); gotMD5 != wantMD5 {
		http.Error(w, "invalid Content-MD5", http.StatusBadRequest)
		return
	}
	var req struct {
		Objects []struct {
			Key string `xml:"Key"`
		} `xml:"Object"`
	}
	if err := xml.Unmarshal(raw, &req); err != nil {
		http.Error(w, "invalid xml", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	for _, obj := range req.Objects {
		delete(s.objects, obj.Key)
	}
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`<DeleteResult></DeleteResult>`))
}

func (s *fakeS3Server) keys() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.objects))
	for k := range s.objects {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func newTestS3Client(t *testing.T, endpoint string) *s3client.Client {
	t.Helper()
	c, err := s3client.New(s3client.Config{
		Endpoint:        endpoint,
		Bucket:          "goby-segcache",
		AccessKeyID:     "minioadmin",
		SecretAccessKey: "minioadmin",
		UsePathStyle:    true,
	})
	if err != nil {
		t.Fatalf("s3client.New: %v", err)
	}
	return c
}

func TestTieredStoreCrossNodeL2HitAndBackfill(t *testing.T) {
	fakeS3, srv := newFakeS3Server(2)
	defer srv.Close()

	s3A := newTestS3Client(t, srv.URL)
	s3B := newTestS3Client(t, srv.URL)

	l1A, err := NewRingStore(4<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore A: %v", err)
	}
	l1B, err := NewRingStore(4<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore B: %v", err)
	}

	nodeA, err := NewTieredStore(l1A, s3A, "cluster-prod")
	if err != nil {
		t.Fatalf("NewTieredStore A: %v", err)
	}
	defer func() { _ = nodeA.Close() }()
	nodeB, err := NewTieredStore(l1B, s3B, "cluster-prod")
	if err != nil {
		t.Fatalf("NewTieredStore B: %v", err)
	}
	defer func() { _ = nodeB.Close() }()

	ctx := context.Background()
	key := SegmentKey{
		AssetID:       77,
		MediaRevision: 3,
		ProfileHash:   "1080p-8m-h264",
		Track:         "video",
		Index:         0,
	}
	payload := bytes.Repeat([]byte{0xAB}, 2048)

	// Cold miss on Get must map s3client.ErrNotFound -> segcache.ErrNotFound.
	if _, err := nodeB.Get(ctx, key); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cold Get err = %v, want ErrNotFound", err)
	}

	// Node A computes the segment and writes through asynchronously to L2 S3.
	var computeA atomic.Int32
	gotA, err := nodeA.GetOrCompute(ctx, key, func(context.Context) ([]byte, error) {
		computeA.Add(1)
		return payload, nil
	})
	if err != nil {
		t.Fatalf("nodeA.GetOrCompute: %v", err)
	}
	if !bytes.Equal(gotA, payload) || computeA.Load() != 1 {
		t.Fatalf("nodeA unexpected result: len=%d computeA=%d", len(gotA), computeA.Load())
	}
	if err := nodeA.WaitUploads(ctx); err != nil {
		t.Fatalf("nodeA.WaitUploads: %v", err)
	}

	wantObjKey := "cluster-prod/segments/a77/r3/" + key.String() + ".m4s"
	if gotKeys := fakeS3.keys(); len(gotKeys) != 1 || gotKeys[0] != wantObjKey {
		t.Fatalf("S3 keys = %v, want [%s]", gotKeys, wantObjKey)
	}
	if nodeA.Stats().L2Writes != 1 {
		t.Fatalf("nodeA L2Writes = %d, want 1", nodeA.Stats().L2Writes)
	}

	// Node B (cold L1) calls GetOrCompute -> must hit L2 S3 with ZERO compute calls and backfill L1.
	var computeB atomic.Int32
	gotB, err := nodeB.GetOrCompute(ctx, key, func(context.Context) ([]byte, error) {
		computeB.Add(1)
		return []byte("should-not-run"), nil
	})
	if err != nil {
		t.Fatalf("nodeB.GetOrCompute: %v", err)
	}
	if !bytes.Equal(gotB, payload) {
		t.Fatalf("nodeB payload mismatch: len=%d", len(gotB))
	}
	if computeB.Load() != 0 {
		t.Fatalf("expected 0 compute calls on Node B L2 hit, got %d", computeB.Load())
	}
	if nodeB.Stats().L2Hits != 1 {
		t.Fatalf("nodeB L2Hits = %d, want 1", nodeB.Stats().L2Hits)
	}

	// Verify Node B's L1 was backfilled: subsequent Get must NOT issue any S3 GET.
	getsBefore := fakeS3.gets.Load()
	gotB2, err := nodeB.Get(ctx, key)
	if err != nil || !bytes.Equal(gotB2, payload) {
		t.Fatalf("nodeB warm Get: err=%v len=%d", err, len(gotB2))
	}
	if fakeS3.gets.Load() != getsBefore {
		t.Fatalf("expected 0 S3 GETs after L1 backfill, delta=%d", fakeS3.gets.Load()-getsBefore)
	}
}

func TestTieredStoreDeletePrefix(t *testing.T) {
	fakeS3, srv := newFakeS3Server(2)
	defer srv.Close()

	storeA, err := NewTieredStore(nil, newTestS3Client(t, srv.URL), "")
	if err != nil {
		t.Fatalf("NewTieredStore A: %v", err)
	}
	defer func() { _ = storeA.Close() }()
	storeB, err := NewTieredStore(nil, newTestS3Client(t, srv.URL), "")
	if err != nil {
		t.Fatalf("NewTieredStore B: %v", err)
	}
	defer func() { _ = storeB.Close() }()

	ctx := context.Background()
	targetKeys := []SegmentKey{
		{AssetID: 42, MediaRevision: 1, ProfileHash: "1080p", Track: "video", Index: -1},
		{AssetID: 42, MediaRevision: 1, ProfileHash: "1080p", Track: "video", Index: 0},
		{AssetID: 42, MediaRevision: 1, ProfileHash: "1080p", Track: "audio-0", Index: 0},
	}
	keepKeys := []SegmentKey{
		{AssetID: 42, MediaRevision: 2, ProfileHash: "1080p", Track: "video", Index: 0},
		{AssetID: 420, MediaRevision: 1, ProfileHash: "1080p", Track: "video", Index: 0},
	}

	for _, k := range append(append([]SegmentKey(nil), targetKeys...), keepKeys...) {
		if err := storeA.Put(ctx, k, []byte("seg-"+k.String())); err != nil {
			t.Fatalf("Put %s: %v", k.String(), err)
		}
	}
	if err := storeA.WaitUploads(ctx); err != nil {
		t.Fatalf("storeA.WaitUploads: %v", err)
	}

	if err := storeA.DeletePrefix(ctx, 42, 1); err != nil {
		t.Fatalf("DeletePrefix: %v", err)
	}
	if fakeS3.batchDeletes.Load() != 1 || fakeS3.deletes.Load() != 0 {
		t.Fatalf("expected 1 batch DeleteObjects and 0 serial DeleteObject calls, got batch=%d serial=%d",
			fakeS3.batchDeletes.Load(), fakeS3.deletes.Load())
	}

	// Deleted segments must be absent from both Node A L1 and shared L2 S3.
	for _, k := range targetKeys {
		if _, err := storeA.Get(ctx, k); !errors.Is(err, ErrNotFound) {
			t.Fatalf("storeA.Get(%s) = %v, want ErrNotFound", k.String(), err)
		}
		if _, err := storeB.Get(ctx, k); !errors.Is(err, ErrNotFound) {
			t.Fatalf("storeB.Get(%s) = %v, want ErrNotFound", k.String(), err)
		}
	}

	// Unrelated revision and asset must remain intact in L2 S3.
	for _, k := range keepKeys {
		got, err := storeB.Get(ctx, k)
		if err != nil || string(got) != "seg-"+k.String() {
			t.Fatalf("keep key %s damaged: got=%q err=%v", k.String(), string(got), err)
		}
	}
	if len(fakeS3.keys()) != len(keepKeys) {
		t.Fatalf("expected %d remaining S3 objects, got %v", len(keepKeys), fakeS3.keys())
	}
}

func TestTieredStoreSingleflightWaiterCancellationResilience(t *testing.T) {
	_, srv := newFakeS3Server(10)
	defer srv.Close()

	store, err := NewTieredStore(nil, newTestS3Client(t, srv.URL), "sf")
	if err != nil {
		t.Fatalf("NewTieredStore: %v", err)
	}
	key := SegmentKey{AssetID: 99, MediaRevision: 1, ProfileHash: "720p", Track: "video", Index: 2}

	started := make(chan struct{})
	release := make(chan struct{})
	var computeCanceled atomic.Bool

	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()

	err1Ch := make(chan error, 1)
	go func() {
		_, err := store.GetOrCompute(ctx1, key, func(cctx context.Context) ([]byte, error) {
			close(started)
			select {
			case <-cctx.Done():
				computeCanceled.Store(true)
				return nil, cctx.Err()
			case <-release:
				return []byte("tiered-segment-payload"), nil
			}
		})
		err1Ch <- err
	}()

	<-started

	type result struct {
		data []byte
		err  error
	}
	res2Ch := make(chan result, 1)
	go func() {
		data, err := store.GetOrCompute(context.Background(), key, func(context.Context) ([]byte, error) {
			t.Error("coalesced caller must not invoke compute")
			return nil, errors.New("unexpected compute")
		})
		res2Ch <- result{data: data, err: err}
	}()

	deadline := time.Now().Add(2 * time.Second)
	for store.Stats().Coalesced == 0 {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for caller 2 to coalesce")
		}
		time.Sleep(2 * time.Millisecond)
	}

	// Canceling Caller 1 must NOT abort the flight while Caller 2 is waiting.
	cancel1()
	select {
	case err := <-err1Ch:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("caller 1 err = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("caller 1 did not return after cancel")
	}

	time.Sleep(15 * time.Millisecond)
	if computeCanceled.Load() {
		t.Fatal("compute was aborted while caller 2 was still waiting")
	}
	close(release)

	select {
	case r := <-res2Ch:
		if r.err != nil || string(r.data) != "tiered-segment-payload" {
			t.Fatalf("caller 2 got (%q, %v)", string(r.data), r.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for caller 2")
	}
}

func newTestAuthenticator(t *testing.T, secret string) *workerwire.Authenticator {
	t.Helper()
	auth, err := workerwire.NewAuthenticator([]byte(secret))
	if err != nil {
		t.Fatalf("NewAuthenticator: %v", err)
	}
	return auth
}

func TestPeerStoreCrossNodeFetchAuthAndFallback(t *testing.T) {
	auth := newTestAuthenticator(t, "0123456789abcdef0123456789abcdef-cluster-secret")

	localA, err := NewRingStore(4<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore A: %v", err)
	}
	localB, err := NewRingStore(4<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore B: %v", err)
	}

	var peerA, peerB *PeerStore
	var peerARequests atomic.Int64
	var peerBRequests atomic.Int64

	srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peerARequests.Add(1)
		peerA.ServeInternalSegment(w, r)
	}))
	defer srvA.Close()

	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peerBRequests.Add(1)
		peerB.ServeInternalSegment(w, r)
	}))
	defer srvB.Close()

	peerA, err = NewPeerStore(localA, PeerConfig{
		SelfURL:      srvA.URL + "/",
		PeerURLs:     []string{srvB.URL, srvA.URL},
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
		PeerURLs:     []string{srvA.URL + "/"},
		Auth:         auth,
		NodeID:       "node-b",
		HTTPClient:   srvB.Client(),
		FetchTimeout: time.Second,
	})
	if err != nil {
		t.Fatalf("NewPeerStore B: %v", err)
	}

	// Verify deterministic consistent-hash ownership agreement across both nodes.
	var assetOwnedByA int64 = -1
	var assetOwnedByB int64 = -1
	for id := int64(1); id <= 1000; id++ {
		probeKey := SegmentKey{AssetID: id, MediaRevision: 2, ProfileHash: "1080p-8m-h264", Track: "video", Index: 0}
		ownerA := peerA.OwnerURL(probeKey)
		ownerB := peerB.OwnerURL(probeKey)
		if ownerA != ownerB {
			t.Fatalf("consistent hash mismatch for asset %d: A=%q B=%q", id, ownerA, ownerB)
		}
		if ownerA == srvA.URL && assetOwnedByA < 0 {
			assetOwnedByA = id
		}
		if ownerA == srvB.URL && assetOwnedByB < 0 {
			assetOwnedByB = id
		}
	}
	if assetOwnedByA < 0 || assetOwnedByB < 0 {
		t.Fatalf("expected both peers to own assets on hash ring: A=%d B=%d", assetOwnedByA, assetOwnedByB)
	}

	ctx := context.Background()
	segKey := SegmentKey{
		AssetID:       assetOwnedByA,
		MediaRevision: 2,
		ProfileHash:   "1080p-8m-h264",
		Track:         "video",
		Index:         0,
	}
	initKey := SegmentKey{
		AssetID:       assetOwnedByA,
		MediaRevision: 2,
		ProfileHash:   "1080p-8m-h264",
		Track:         "video",
		Index:         -1,
	}
	segPayload := bytes.Repeat([]byte{0x5A}, 4096)
	initPayload := []byte("ftypisom-moov-init-payload")

	// Seed Node A's local L1 with both init (-1) and media (0) segments.
	if err := peerA.Put(ctx, segKey, segPayload); err != nil {
		t.Fatalf("peerA.Put seg: %v", err)
	}
	if err := peerA.Put(ctx, initKey, initPayload); err != nil {
		t.Fatalf("peerA.Put init: %v", err)
	}

	// Node B calls GetOrCompute -> fetches from Node A over HMAC-signed HTTP with 0 compute calls.
	var computeB atomic.Int32
	gotSeg, err := peerB.GetOrCompute(ctx, segKey, func(context.Context) ([]byte, error) {
		computeB.Add(1)
		return []byte("fallback"), nil
	})
	if err != nil {
		t.Fatalf("peerB.GetOrCompute seg: %v", err)
	}
	if !bytes.Equal(gotSeg, segPayload) || computeB.Load() != 0 {
		t.Fatalf("unexpected peer fetch result: len=%d computeB=%d", len(gotSeg), computeB.Load())
	}

	gotInit, err := peerB.GetOrCompute(ctx, initKey, func(context.Context) ([]byte, error) {
		computeB.Add(1)
		return []byte("fallback-init"), nil
	})
	if err != nil || !bytes.Equal(gotInit, initPayload) || computeB.Load() != 0 {
		t.Fatalf("unexpected peer init fetch: len=%d computeB=%d err=%v", len(gotInit), computeB.Load(), err)
	}
	if peerB.Stats().PeerHits != 2 {
		t.Fatalf("peerB PeerHits = %d, want 2", peerB.Stats().PeerHits)
	}

	// Subsequent Get on Node B must hit backfilled local L1 without contacting Node A.
	reqsBefore := peerARequests.Load()
	gotWarm, err := peerB.Get(ctx, segKey)
	if err != nil || !bytes.Equal(gotWarm, segPayload) {
		t.Fatalf("peerB warm Get: err=%v len=%d", err, len(gotWarm))
	}
	if peerARequests.Load() != reqsBefore {
		t.Fatalf("expected 0 peer requests after local backfill, got +%d", peerARequests.Load()-reqsBefore)
	}

	// Unauthenticated request to ServeInternalSegment must return 401 Unauthorized.
	unauthResp, err := srvA.Client().Get(srvA.URL + internalSegmentPath(segKey))
	if err != nil {
		t.Fatalf("unauthenticated GET: %v", err)
	}
	_ = unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status = %d, want 401", unauthResp.StatusCode)
	}

	// Wrong-secret signed request must also return 401 Unauthorized.
	badAuth := newTestAuthenticator(t, "wrong-secret-0123456789abcdef0123456789abcdef")
	badReq, err := http.NewRequestWithContext(ctx, http.MethodGet, srvA.URL+internalSegmentPath(segKey), nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	if err := badAuth.SignRequest(badReq, "intruder", "", time.Now().UTC()); err != nil {
		t.Fatalf("SignRequest: %v", err)
	}
	badResp, err := srvA.Client().Do(badReq)
	if err != nil {
		t.Fatalf("wrong-secret GET: %v", err)
	}
	_ = badResp.Body.Close()
	if badResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong-secret status = %d, want 401", badResp.StatusCode)
	}

	// ServeInternalSegment must NEVER recursively fan out to peers (loop prevention).
	bOnlyKey := SegmentKey{AssetID: assetOwnedByB, MediaRevision: 1, ProfileHash: "1080p", Track: "video", Index: 7}
	if err := peerB.Put(ctx, bOnlyKey, []byte("only-on-node-b")); err != nil {
		t.Fatalf("peerB.Put: %v", err)
	}
	bReqsBefore := peerBRequests.Load()
	directReq, err := http.NewRequestWithContext(ctx, http.MethodGet, srvA.URL+internalSegmentPath(bOnlyKey), nil)
	if err != nil {
		t.Fatalf("NewRequest direct: %v", err)
	}
	if err := auth.SignRequest(directReq, "node-c", "", time.Now().UTC()); err != nil {
		t.Fatalf("SignRequest direct: %v", err)
	}
	directResp, err := srvA.Client().Do(directReq)
	if err != nil {
		t.Fatalf("direct GET: %v", err)
	}
	_ = directResp.Body.Close()
	if directResp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 on non-local internal fetch, got %d", directResp.StatusCode)
	}
	if peerBRequests.Load() != bReqsBefore {
		t.Fatalf("ServeInternalSegment recursively fanned out to peer B!")
	}

	// Peer 404 gracefully falls back to local compute in GetOrCompute and ErrNotFound in Get.
	missingKey := SegmentKey{AssetID: assetOwnedByA, MediaRevision: 2, ProfileHash: "1080p", Track: "video", Index: 99}
	if _, err := peerB.Get(ctx, missingKey); !errors.Is(err, ErrNotFound) {
		t.Fatalf("peer 404 Get err = %v, want ErrNotFound", err)
	}
	var fallbackCalls atomic.Int32
	gotFallback, err := peerB.GetOrCompute(ctx, missingKey, func(context.Context) ([]byte, error) {
		fallbackCalls.Add(1)
		return []byte("computed-locally-after-404"), nil
	})
	if err != nil || string(gotFallback) != "computed-locally-after-404" || fallbackCalls.Load() != 1 {
		t.Fatalf("peer 404 fallback failed: got=%q calls=%d err=%v", string(gotFallback), fallbackCalls.Load(), err)
	}

	// Peer down (server closed) gracefully falls back to local compute without failing playback.
	srvA.Close()
	downKey := SegmentKey{AssetID: assetOwnedByA, MediaRevision: 2, ProfileHash: "1080p", Track: "video", Index: 100}
	if _, err := peerB.Get(ctx, downKey); !errors.Is(err, ErrNotFound) {
		t.Fatalf("peer down Get err = %v, want ErrNotFound", err)
	}
	var downFallbackCalls atomic.Int32
	gotDown, err := peerB.GetOrCompute(ctx, downKey, func(context.Context) ([]byte, error) {
		downFallbackCalls.Add(1)
		return []byte("computed-locally-after-peer-down"), nil
	})
	if err != nil || string(gotDown) != "computed-locally-after-peer-down" || downFallbackCalls.Load() != 1 {
		t.Fatalf("peer down fallback failed: got=%q calls=%d err=%v", string(gotDown), downFallbackCalls.Load(), err)
	}
}

func TestPeerStoreSingleflightWaiterCancellation(t *testing.T) {
	auth := newTestAuthenticator(t, "0123456789abcdef0123456789abcdef-peer-sf-secret")
	store, err := NewPeerStore(nil, PeerConfig{
		SelfURL:      "http://node-self:8080",
		PeerURLs:     []string{"http://node-self:8080"},
		Auth:         auth,
		NodeID:       "node-self",
		FetchTimeout: 500 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewPeerStore: %v", err)
	}

	key := SegmentKey{AssetID: 55, MediaRevision: 1, ProfileHash: "1080p", Track: "video", Index: 1}
	started := make(chan struct{})
	release := make(chan struct{})

	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()

	err1Ch := make(chan error, 1)
	go func() {
		_, err := store.GetOrCompute(ctx1, key, func(cctx context.Context) ([]byte, error) {
			close(started)
			select {
			case <-cctx.Done():
				return nil, cctx.Err()
			case <-release:
				return []byte("peer-sf-payload"), nil
			}
		})
		err1Ch <- err
	}()
	<-started

	type res struct {
		data []byte
		err  error
	}
	res2Ch := make(chan res, 1)
	go func() {
		data, err := store.GetOrCompute(context.Background(), key, func(context.Context) ([]byte, error) {
			t.Error("coalesced caller must not run compute")
			return nil, errors.New("unexpected compute")
		})
		res2Ch <- res{data: data, err: err}
	}()

	deadline := time.Now().Add(2 * time.Second)
	for store.Stats().Coalesced == 0 {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for caller 2 to coalesce")
		}
		time.Sleep(2 * time.Millisecond)
	}

	cancel1()
	if err := <-err1Ch; !errors.Is(err, context.Canceled) {
		t.Fatalf("caller 1 err = %v, want context.Canceled", err)
	}

	close(release)
	select {
	case r := <-res2Ch:
		if r.err != nil || string(r.data) != "peer-sf-payload" {
			t.Fatalf("caller 2 got (%q, %v)", string(r.data), r.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for caller 2")
	}
}

func TestTieredStoreAsyncWriteThroughDoesNotBlockPut(t *testing.T) {
	putStarted := make(chan struct{}, 1)
	releaseS3Put := make(chan struct{})
	var putCount atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			_, _ = io.Copy(io.Discard, r.Body)
			select {
			case putStarted <- struct{}{}:
			default:
			}
			<-releaseS3Put
			putCount.Add(1)
			w.Header().Set("ETag", `"async-etag"`)
			w.WriteHeader(http.StatusOK)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	store, err := NewTieredStore(nil, newTestS3Client(t, srv.URL), "async")
	if err != nil {
		t.Fatalf("NewTieredStore: %v", err)
	}
	defer func() {
		select {
		case <-releaseS3Put:
		default:
			close(releaseS3Put)
		}
		_ = store.Close()
	}()

	ctx := context.Background()
	key := SegmentKey{AssetID: 500, MediaRevision: 1, ProfileHash: "1080p", Track: "video", Index: 0}
	payload := bytes.Repeat([]byte{0x44}, 4096)

	start := time.Now()
	if err := store.Put(ctx, key, payload); err != nil {
		t.Fatalf("Put: %v", err)
	}
	elapsed := time.Since(start)
	if elapsed >= 100*time.Millisecond {
		t.Fatalf("TieredStore.Put blocked on stalled S3 PUT: elapsed=%v", elapsed)
	}

	// Segment is immediately readable from L1 while S3 PUT is still blocked.
	got, err := store.Get(ctx, key)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("immediate L1 Get failed: len=%d err=%v", len(got), err)
	}

	// Confirm the background upload started, then release S3 and drain via WaitUploads.
	select {
	case <-putStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("background S3 upload never started")
	}
	close(releaseS3Put)
	if err := store.WaitUploads(ctx); err != nil {
		t.Fatalf("WaitUploads: %v", err)
	}
	if putCount.Load() != 1 || store.Stats().L2Writes != 1 {
		t.Fatalf("expected 1 completed async S3 write, putCount=%d L2Writes=%d", putCount.Load(), store.Stats().L2Writes)
	}
}

func TestTieredStoreDeletePrefixPreventsAsyncUploadResurrection(t *testing.T) {
	fakeS3, _ := newFakeS3Server(50)

	// Gate S3 PUTs for asset 700 rev 1 so we can deterministically exercise:
	// 1) An in-flight S3 PUT blocked while DeletePrefix runs (and completing after DeletePrefix returns)
	// 2) Queued uploads waiting behind occupied workers when DeletePrefix runs
	// 3) A fresh Put after DeletePrefix which must succeed normally
	inFlightStarted := make(chan struct{}, defaultS3UploadWorkers)
	releaseBlockedPut := make(chan struct{})
	var blockPuts atomic.Bool
	blockPuts.Store(true)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut && blockPuts.Load() && strings.Contains(r.URL.Path, "/a700/r1/") {
			select {
			case inFlightStarted <- struct{}{}:
			default:
			}
			// Intentionally ignore r.Context().Done() to simulate an S3 server that
			// finishes committing an in-flight PUT even after client cancellation.
			<-releaseBlockedPut
		}
		fakeS3.serveHTTP(w, r)
	}))
	defer srv.Close()

	store, err := NewTieredStore(nil, newTestS3Client(t, srv.URL), "resurrect")
	if err != nil {
		t.Fatalf("NewTieredStore: %v", err)
	}
	defer func() {
		select {
		case <-releaseBlockedPut:
		default:
			close(releaseBlockedPut)
		}
		_ = store.Close()
	}()

	ctx := context.Background()

	// Saturate all upload workers with blocked in-flight PUTs AND enqueue extra tasks behind them.
	totalKeys := defaultS3UploadWorkers + 8
	keys := make([]SegmentKey, 0, totalKeys)
	for i := 0; i < totalKeys; i++ {
		k := SegmentKey{AssetID: 700, MediaRevision: 1, ProfileHash: "1080p", Track: "video", Index: i}
		keys = append(keys, k)
		if err := store.Put(ctx, k, []byte("stale-segment-"+strconv.Itoa(i))); err != nil {
			t.Fatalf("Put %d: %v", i, err)
		}
	}

	// Wait until all workers are actively blocked inside S3 PUTs.
	for i := 0; i < defaultS3UploadWorkers; i++ {
		select {
		case <-inFlightStarted:
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for worker %d to enter S3 PUT", i)
		}
	}

	// Run DeletePrefix while 4 PUTs are in flight and 8 are still queued in uploadCh.
	if err := store.DeletePrefix(ctx, 700, 1); err != nil {
		t.Fatalf("DeletePrefix: %v", err)
	}

	// Release the blocked in-flight PUTs and wait for all workers to drain.
	close(releaseBlockedPut)
	if err := store.WaitUploads(ctx); err != nil {
		t.Fatalf("WaitUploads: %v", err)
	}

	// Zero objects for (700, 1) may remain resurrected in S3, and queued tasks must have been skipped.
	if gotKeys := fakeS3.keys(); len(gotKeys) != 0 {
		t.Fatalf("resurrected S3 objects found after DeletePrefix: %v", gotKeys)
	}
	if gotPuts := fakeS3.puts.Load(); gotPuts > int64(defaultS3UploadWorkers) {
		t.Fatalf("expected queued uploads to be skipped after DeletePrefix, got %d S3 PUTs (workers=%d)",
			gotPuts, defaultS3UploadWorkers)
	}
	for _, k := range keys {
		if _, err := store.Get(ctx, k); !errors.Is(err, ErrNotFound) {
			t.Fatalf("store.Get(%s) after DeletePrefix = %v, want ErrNotFound", k.String(), err)
		}
	}

	// A new Put for the same prefix AFTER DeletePrefix must upload cleanly to S3.
	blockPuts.Store(false)
	freshKey := SegmentKey{AssetID: 700, MediaRevision: 1, ProfileHash: "1080p", Track: "video", Index: 99}
	freshData := []byte("fresh-post-delete-segment")
	if err := store.Put(ctx, freshKey, freshData); err != nil {
		t.Fatalf("fresh Put: %v", err)
	}
	if err := store.WaitUploads(ctx); err != nil {
		t.Fatalf("WaitUploads fresh: %v", err)
	}
	wantObj := "resurrect/segments/a700/r1/" + freshKey.String() + ".m4s"
	if gotKeys := fakeS3.keys(); len(gotKeys) != 1 || gotKeys[0] != wantObj {
		t.Fatalf("fresh Put S3 keys = %v, want [%s]", gotKeys, wantObj)
	}
}

func TestTieredPeerStoreHierarchyReadWriteAndDelete(t *testing.T) {
	fakeS3, s3Srv := newFakeS3Server(100)
	defer s3Srv.Close()

	auth := newTestAuthenticator(t, "0123456789abcdef0123456789abcdef-tiered-peer-hierarchy")

	ringA, err := NewRingStore(4<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore A: %v", err)
	}
	defer func() { _ = ringA.Close() }()
	ringB, err := NewRingStore(4<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore B: %v", err)
	}
	defer func() { _ = ringB.Close() }()

	var peerA, peerB *PeerStore
	var peerAGets, peerAPuts, peerADeletes atomic.Int64
	var peerBGets, peerBPuts, peerBDeletes atomic.Int64

	srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			peerAGets.Add(1)
		case http.MethodPut:
			peerAPuts.Add(1)
		case http.MethodDelete:
			peerADeletes.Add(1)
		}
		peerA.ServeInternalSegment(w, r)
	}))
	defer srvA.Close()

	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			peerBGets.Add(1)
		case http.MethodPut:
			peerBPuts.Add(1)
		case http.MethodDelete:
			peerBDeletes.Add(1)
		}
		peerB.ServeInternalSegment(w, r)
	}))
	defer srvB.Close()

	allPeers := []string{srvA.URL, srvB.URL}

	peerA, err = NewPeerStore(ringA, PeerConfig{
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
	peerB, err = NewPeerStore(ringB, PeerConfig{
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

	// Compose true L1 RingStore -> LAN Peer -> S3 L2 hierarchy: TieredStore(PeerStore(RingStore)).
	tieredA, err := NewTieredStore(peerA, newTestS3Client(t, s3Srv.URL), "hierarchy")
	if err != nil {
		t.Fatalf("NewTieredStore A: %v", err)
	}
	defer func() { _ = tieredA.Close() }()

	tieredB, err := NewTieredStore(peerB, newTestS3Client(t, s3Srv.URL), "hierarchy")
	if err != nil {
		t.Fatalf("NewTieredStore B: %v", err)
	}
	defer func() { _ = tieredB.Close() }()

	// Locate an asset deterministically owned by Node A.
	var assetOwnedByA int64 = -1
	for id := int64(1); id <= 2000; id++ {
		probeKey := SegmentKey{AssetID: id, MediaRevision: 1, ProfileHash: "1080p", Track: "video", Index: 0}
		if peerA.OwnerURL(probeKey) == srvA.URL && peerB.OwnerURL(probeKey) == srvA.URL {
			assetOwnedByA = id
			break
		}
	}
	if assetOwnedByA < 0 {
		t.Fatal("failed to locate an asset owned by node A")
	}

	ctx := context.Background()

	// 1) Peer read hits LAN peer with 0 S3 GETs (both Get and GetOrCompute).
	peerReadKey := SegmentKey{AssetID: assetOwnedByA, MediaRevision: 1, ProfileHash: "1080p", Track: "video", Index: 0}
	peerComputeKey := SegmentKey{AssetID: assetOwnedByA, MediaRevision: 1, ProfileHash: "1080p", Track: "video", Index: 1}
	peerReadPayload := bytes.Repeat([]byte{0x11}, 2048)
	peerComputePayload := bytes.Repeat([]byte{0x22}, 2048)

	if err := tieredA.Put(ctx, peerReadKey, peerReadPayload); err != nil {
		t.Fatalf("tieredA.Put peerReadKey: %v", err)
	}
	if err := tieredA.Put(ctx, peerComputeKey, peerComputePayload); err != nil {
		t.Fatalf("tieredA.Put peerComputeKey: %v", err)
	}
	if err := tieredA.WaitUploads(ctx); err != nil {
		t.Fatalf("tieredA.WaitUploads: %v", err)
	}

	s3GetsBefore := fakeS3.gets.Load()
	s3PutsBefore := fakeS3.puts.Load()
	peerAGetsBefore := peerAGets.Load()

	gotPeer, err := tieredB.Get(ctx, peerReadKey)
	if err != nil || !bytes.Equal(gotPeer, peerReadPayload) {
		t.Fatalf("tieredB.Get(peerReadKey) = (len=%d, %v), want payload len=%d", len(gotPeer), err, len(peerReadPayload))
	}
	var computeCalls atomic.Int32
	gotPeerCompute, err := tieredB.GetOrCompute(ctx, peerComputeKey, func(context.Context) ([]byte, error) {
		computeCalls.Add(1)
		return []byte("should-not-compute"), nil
	})
	if err != nil || !bytes.Equal(gotPeerCompute, peerComputePayload) {
		t.Fatalf("tieredB.GetOrCompute(peerComputeKey) = (len=%d, %v), want payload len=%d", len(gotPeerCompute), err, len(peerComputePayload))
	}
	if computeCalls.Load() != 0 {
		t.Fatalf("expected 0 compute calls on LAN peer hit, got %d", computeCalls.Load())
	}
	if fakeS3.gets.Load() != s3GetsBefore {
		t.Fatalf("expected 0 S3 GETs on LAN peer hits, got +%d", fakeS3.gets.Load()-s3GetsBefore)
	}
	if fakeS3.puts.Load() != s3PutsBefore {
		t.Fatalf("expected 0 S3 PUTs on LAN peer hits, got +%d", fakeS3.puts.Load()-s3PutsBefore)
	}
	if peerAGets.Load()-peerAGetsBefore != 2 {
		t.Fatalf("expected 2 LAN GETs to owner Node A, got %d", peerAGets.Load()-peerAGetsBefore)
	}
	if tieredB.Stats().PeerHits != 2 {
		t.Fatalf("tieredB PeerHits = %d, want 2", tieredB.Stats().PeerHits)
	}

	// 2) Non-owner write (Put and GetOrCompute) replicates to owner RingStore and uploads to S3 ONCE (not 2x).
	nonOwnerPutKey := SegmentKey{AssetID: assetOwnedByA, MediaRevision: 1, ProfileHash: "1080p", Track: "video", Index: 2}
	nonOwnerPutPayload := bytes.Repeat([]byte{0x33}, 2048)

	s3PutsBefore = fakeS3.puts.Load()
	peerAPutsBefore := peerAPuts.Load()
	aL2WritesBefore := tieredA.Stats().L2Writes

	if err := tieredB.Put(ctx, nonOwnerPutKey, nonOwnerPutPayload); err != nil {
		t.Fatalf("tieredB.Put(nonOwnerPutKey): %v", err)
	}
	if err := peerB.WaitReplications(ctx); err != nil {
		t.Fatalf("peerB.WaitReplications: %v", err)
	}
	if err := tieredB.WaitUploads(ctx); err != nil {
		t.Fatalf("tieredB.WaitUploads: %v", err)
	}
	if err := tieredA.WaitUploads(ctx); err != nil {
		t.Fatalf("tieredA.WaitUploads: %v", err)
	}

	if gotDelta := fakeS3.puts.Load() - s3PutsBefore; gotDelta != 1 {
		t.Fatalf("non-owner Put S3 PUT delta = %d, want exactly 1", gotDelta)
	}
	if gotDelta := peerAPuts.Load() - peerAPutsBefore; gotDelta != 1 {
		t.Fatalf("non-owner Put LAN replication PUTs to owner A = %d, want 1", gotDelta)
	}
	if tieredA.Stats().L2Writes != aL2WritesBefore {
		t.Fatalf("owner Node A must not re-upload replicated segment to S3: L2Writes delta=%d", tieredA.Stats().L2Writes-aL2WritesBefore)
	}
	if gotOwner, err := ringA.Get(ctx, nonOwnerPutKey); err != nil || !bytes.Equal(gotOwner, nonOwnerPutPayload) {
		t.Fatalf("owner ringA.Get(nonOwnerPutKey) = (len=%d, %v), want replicated payload", len(gotOwner), err)
	}

	// Also verify non-owner GetOrCompute on full miss uploads to S3 exactly ONCE.
	nonOwnerComputeKey := SegmentKey{AssetID: assetOwnedByA, MediaRevision: 1, ProfileHash: "1080p", Track: "video", Index: 3}
	nonOwnerComputePayload := bytes.Repeat([]byte{0x44}, 2048)

	s3PutsBefore = fakeS3.puts.Load()
	peerAPutsBefore = peerAPuts.Load()
	aL2WritesBefore = tieredA.Stats().L2Writes

	var missComputeCalls atomic.Int32
	gotComputed, err := tieredB.GetOrCompute(ctx, nonOwnerComputeKey, func(context.Context) ([]byte, error) {
		missComputeCalls.Add(1)
		return nonOwnerComputePayload, nil
	})
	if err != nil || !bytes.Equal(gotComputed, nonOwnerComputePayload) || missComputeCalls.Load() != 1 {
		t.Fatalf("tieredB.GetOrCompute(nonOwnerComputeKey) = (len=%d, %v, calls=%d)", len(gotComputed), err, missComputeCalls.Load())
	}
	if err := peerB.WaitReplications(ctx); err != nil {
		t.Fatalf("peerB.WaitReplications compute: %v", err)
	}
	if err := tieredB.WaitUploads(ctx); err != nil {
		t.Fatalf("tieredB.WaitUploads compute: %v", err)
	}
	if err := tieredA.WaitUploads(ctx); err != nil {
		t.Fatalf("tieredA.WaitUploads compute: %v", err)
	}
	if gotDelta := fakeS3.puts.Load() - s3PutsBefore; gotDelta != 1 {
		t.Fatalf("non-owner GetOrCompute S3 PUT delta = %d, want exactly 1", gotDelta)
	}
	if gotDelta := peerAPuts.Load() - peerAPutsBefore; gotDelta != 1 {
		t.Fatalf("non-owner GetOrCompute LAN replication PUTs = %d, want 1", gotDelta)
	}
	if tieredA.Stats().L2Writes != aL2WritesBefore {
		t.Fatalf("owner Node A must not re-upload GetOrCompute replicated segment to S3: delta=%d", tieredA.Stats().L2Writes-aL2WritesBefore)
	}
	if gotOwner, err := ringA.Get(ctx, nonOwnerComputeKey); err != nil || !bytes.Equal(gotOwner, nonOwnerComputePayload) {
		t.Fatalf("owner ringA.Get(nonOwnerComputeKey) = (len=%d, %v), want replicated payload", len(gotOwner), err)
	}

	// 3) S3 L2 hit on Get backfills local RingStore via PutLocal without redundant remote peer replication.
	// Find a second revision for assetOwnedByA that is also owned by Node A (StreamOwnerKey includes MediaRevision),
	// seed it in S3, then clear both local RingStores so both L1 and LAN peer miss.
	var rev2OwnedByA int32 = -1
	for rev := int32(2); rev <= 200; rev++ {
		probeKey := SegmentKey{AssetID: assetOwnedByA, MediaRevision: rev, ProfileHash: "1080p", Track: "video", Index: 0}
		if peerA.OwnerURL(probeKey) == srvA.URL && peerB.OwnerURL(probeKey) == srvA.URL {
			rev2OwnedByA = rev
			break
		}
	}
	if rev2OwnedByA < 0 {
		t.Fatal("failed to locate a second revision owned by node A")
	}
	s3OnlyGetKey := SegmentKey{AssetID: assetOwnedByA, MediaRevision: rev2OwnedByA, ProfileHash: "1080p", Track: "video", Index: 0}
	s3OnlyComputeKey := SegmentKey{AssetID: assetOwnedByA, MediaRevision: rev2OwnedByA, ProfileHash: "1080p", Track: "video", Index: 1}
	s3OnlyGetPayload := bytes.Repeat([]byte{0x55}, 1024)
	s3OnlyComputePayload := bytes.Repeat([]byte{0x66}, 1024)

	if err := tieredA.Put(ctx, s3OnlyGetKey, s3OnlyGetPayload); err != nil {
		t.Fatalf("seed s3OnlyGetKey: %v", err)
	}
	if err := tieredA.Put(ctx, s3OnlyComputeKey, s3OnlyComputePayload); err != nil {
		t.Fatalf("seed s3OnlyComputeKey: %v", err)
	}
	if err := tieredA.WaitUploads(ctx); err != nil {
		t.Fatalf("tieredA.WaitUploads seed rev %d: %v", rev2OwnedByA, err)
	}
	if err := ringA.DeletePrefix(ctx, assetOwnedByA, rev2OwnedByA); err != nil {
		t.Fatalf("ringA.DeletePrefix rev %d: %v", rev2OwnedByA, err)
	}
	if err := ringB.DeletePrefix(ctx, assetOwnedByA, rev2OwnedByA); err != nil {
		t.Fatalf("ringB.DeletePrefix rev %d: %v", rev2OwnedByA, err)
	}

	s3GetsBefore = fakeS3.gets.Load()
	s3PutsBefore = fakeS3.puts.Load()
	peerAPutsBefore = peerAPuts.Load()

	gotS3Get, err := tieredB.Get(ctx, s3OnlyGetKey)
	if err != nil || !bytes.Equal(gotS3Get, s3OnlyGetPayload) {
		t.Fatalf("tieredB.Get(s3OnlyGetKey) = (len=%d, %v), want payload", len(gotS3Get), err)
	}
	if err := peerB.WaitReplications(ctx); err != nil {
		t.Fatalf("peerB.WaitReplications s3OnlyGetKey: %v", err)
	}
	if fakeS3.gets.Load()-s3GetsBefore != 1 {
		t.Fatalf("expected 1 S3 GET on cold Get, got +%d", fakeS3.gets.Load()-s3GetsBefore)
	}
	if fakeS3.puts.Load() != s3PutsBefore {
		t.Fatalf("expected 0 S3 PUTs on L2 hit Get, got +%d", fakeS3.puts.Load()-s3PutsBefore)
	}
	if peerAPuts.Load() != peerAPutsBefore {
		t.Fatalf("expected 0 peer PUT replications on Get L2 backfill (PutLocal), got +%d", peerAPuts.Load()-peerAPutsBefore)
	}
	if _, err := ringB.Get(ctx, s3OnlyGetKey); err != nil {
		t.Fatalf("expected local ringB backfill on L2 hit Get: %v", err)
	}
	if _, err := ringA.Get(ctx, s3OnlyGetKey); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected owner ringA untouched on Get PutLocal backfill, got err=%v", err)
	}

	// 4) S3 L2 hit on GetOrCompute causes 0 compute calls and 0 S3 PUTs, while warming owner L1.
	s3GetsBefore = fakeS3.gets.Load()
	s3PutsBefore = fakeS3.puts.Load()
	var s3HitComputeCalls atomic.Int32
	gotS3Compute, err := tieredB.GetOrCompute(ctx, s3OnlyComputeKey, func(context.Context) ([]byte, error) {
		s3HitComputeCalls.Add(1)
		return []byte("must-not-compute"), nil
	})
	if err != nil || !bytes.Equal(gotS3Compute, s3OnlyComputePayload) || s3HitComputeCalls.Load() != 0 {
		t.Fatalf("tieredB.GetOrCompute(s3OnlyComputeKey) = (len=%d, %v, calls=%d)", len(gotS3Compute), err, s3HitComputeCalls.Load())
	}
	if err := peerB.WaitReplications(ctx); err != nil {
		t.Fatalf("peerB.WaitReplications s3OnlyComputeKey: %v", err)
	}
	if err := tieredB.WaitUploads(ctx); err != nil {
		t.Fatalf("tieredB.WaitUploads s3OnlyComputeKey: %v", err)
	}
	if err := tieredA.WaitUploads(ctx); err != nil {
		t.Fatalf("tieredA.WaitUploads s3OnlyComputeKey: %v", err)
	}
	if fakeS3.gets.Load()-s3GetsBefore != 1 {
		t.Fatalf("expected 1 S3 GET on GetOrCompute L2 hit, got +%d", fakeS3.gets.Load()-s3GetsBefore)
	}
	if fakeS3.puts.Load() != s3PutsBefore {
		t.Fatalf("expected 0 S3 PUTs on GetOrCompute L2 hit, got +%d", fakeS3.puts.Load()-s3PutsBefore)
	}
	if _, err := ringA.Get(ctx, s3OnlyComputeKey); err != nil {
		t.Fatalf("expected owner ringA warmed after GetOrCompute L2 hit: %v", err)
	}

	// 5) DeletePrefix across 2-node cluster executes S3 list/delete ONCE (not 2x) while clearing both L1 RingStores.
	rev1Keys := []SegmentKey{peerReadKey, peerComputeKey, nonOwnerPutKey, nonOwnerComputeKey}
	for _, k := range rev1Keys {
		if _, err := ringA.Get(ctx, k); err != nil {
			t.Fatalf("pre-delete ringA missing %s: %v", k.String(), err)
		}
		if _, err := ringB.Get(ctx, k); err != nil {
			t.Fatalf("pre-delete ringB missing %s: %v", k.String(), err)
		}
	}

	listsBefore := fakeS3.lists.Load()
	batchDeletesBefore := fakeS3.batchDeletes.Load()
	serialDeletesBefore := fakeS3.deletes.Load()
	peerBDeletesBefore := peerBDeletes.Load()

	if err := tieredA.DeletePrefix(ctx, assetOwnedByA, 1); err != nil {
		t.Fatalf("tieredA.DeletePrefix: %v", err)
	}

	if gotDelta := peerBDeletes.Load() - peerBDeletesBefore; gotDelta != 1 {
		t.Fatalf("expected 1 LAN DELETE fan-out to peer B, got %d", gotDelta)
	}
	if gotDelta := fakeS3.lists.Load() - listsBefore; gotDelta != 1 {
		t.Fatalf("expected exactly 1 S3 ListObjectsV2 call across 2-node DeletePrefix, got %d", gotDelta)
	}
	if gotDelta := fakeS3.batchDeletes.Load() - batchDeletesBefore; gotDelta != 1 {
		t.Fatalf("expected exactly 1 S3 batch DeleteObjects call across 2-node DeletePrefix, got %d", gotDelta)
	}
	if fakeS3.deletes.Load() != serialDeletesBefore {
		t.Fatalf("expected 0 serial S3 DeleteObject calls, got +%d", fakeS3.deletes.Load()-serialDeletesBefore)
	}

	for _, k := range rev1Keys {
		if _, err := ringA.Get(ctx, k); !errors.Is(err, ErrNotFound) {
			t.Fatalf("post-delete ringA.Get(%s) = %v, want ErrNotFound", k.String(), err)
		}
		if _, err := ringB.Get(ctx, k); !errors.Is(err, ErrNotFound) {
			t.Fatalf("post-delete ringB.Get(%s) = %v, want ErrNotFound", k.String(), err)
		}
		if _, err := tieredB.Get(ctx, k); !errors.Is(err, ErrNotFound) {
			t.Fatalf("post-delete tieredB.Get(%s) = %v, want ErrNotFound", k.String(), err)
		}
	}

	// Unrelated revision must remain intact in S3.
	if got, err := tieredA.Get(ctx, s3OnlyGetKey); err != nil || !bytes.Equal(got, s3OnlyGetPayload) {
		t.Fatalf("unrelated rev %d segment damaged after rev 1 DeletePrefix: len=%d err=%v", rev2OwnedByA, len(got), err)
	}
	_ = peerADeletes.Load()
	_ = peerBGets.Load()
	_ = peerBPuts.Load()
}

type closerSpyStore struct {
	Store
	closeCalls atomic.Int32
	closeErr   error
}

func (c *closerSpyStore) Close() error {
	c.closeCalls.Add(1)
	return c.closeErr
}

func TestTieredStoreCloseClosesCloserL1(t *testing.T) {
	_, srv := newFakeS3Server(10)
	defer srv.Close()

	ring, err := NewRingStore(1<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	wantErr := errors.New("l1 close failed")
	spy := &closerSpyStore{Store: ring, closeErr: wantErr}

	ts, err := NewTieredStore(spy, newTestS3Client(t, srv.URL), "close-test")
	if err != nil {
		t.Fatalf("NewTieredStore: %v", err)
	}
	if err := ts.Close(); !errors.Is(err, wantErr) {
		t.Fatalf("first Close() err = %v, want %v", err, wantErr)
	}
	// Second Close() must be idempotent and not call l1.Close() again.
	if err := ts.Close(); err != nil {
		t.Fatalf("second Close() err = %v, want nil", err)
	}
	if spy.closeCalls.Load() != 1 {
		t.Fatalf("l1.Close() calls = %d, want 1", spy.closeCalls.Load())
	}

	// Non-closer Store (PeerStore) must close cleanly without panic.
	peer, err := NewPeerStore(ring, PeerConfig{SelfURL: "http://node-self:8080"})
	if err != nil {
		t.Fatalf("NewPeerStore: %v", err)
	}
	tsPeer, err := NewTieredStore(peer, newTestS3Client(t, srv.URL), "close-peer")
	if err != nil {
		t.Fatalf("NewTieredStore(peer): %v", err)
	}
	if err := tsPeer.Close(); err != nil {
		t.Fatalf("tsPeer.Close() err = %v, want nil", err)
	}
}


