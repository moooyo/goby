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
	defer func() { _ = store.Close() }()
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

type closerSpyStore struct {
	Store
	closeCalls atomic.Int32
	closeErr   error
}

func (c *closerSpyStore) Close() error {
	c.closeCalls.Add(1)
	return c.closeErr
}

type nonCloserStore struct {
	Store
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

	// Non-closer Store must close cleanly without panic.
	tsNonCloser, err := NewTieredStore(nonCloserStore{Store: ring}, newTestS3Client(t, srv.URL), "close-noncloser")
	if err != nil {
		t.Fatalf("NewTieredStore(nonCloser): %v", err)
	}
	if err := tsNonCloser.Close(); err != nil {
		t.Fatalf("tsNonCloser.Close() err = %v, want nil", err)
	}
}

func TestTieredStoreDeletePrefixTrackerBoundedUnderActiveUploads(t *testing.T) {
	fakeS3, _ := newFakeS3Server(50)
	putStarted := make(chan struct{}, defaultS3UploadWorkers)
	releasePut := make(chan struct{})
	var blockPuts atomic.Bool
	blockPuts.Store(true)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut && blockPuts.Load() {
			select {
			case putStarted <- struct{}{}:
			default:
			}
			<-releasePut
		}
		fakeS3.serveHTTP(w, r)
	}))
	defer srv.Close()

	store, err := NewTieredStore(nil, newTestS3Client(t, srv.URL), "bounded-del")
	if err != nil {
		t.Fatalf("NewTieredStore: %v", err)
	}
	defer func() {
		select {
		case <-releasePut:
		default:
			close(releasePut)
		}
		_ = store.Close()
	}()

	ctx := context.Background()
	// Keep uploadPending > 0 continuously while hammering DeletePrefix.
	for i := 0; i < defaultS3UploadWorkers; i++ {
		k := SegmentKey{AssetID: 1, MediaRevision: 1, ProfileHash: "1080p", Track: "video", Index: i}
		if err := store.Put(ctx, k, []byte("inflight-data")); err != nil {
			t.Fatalf("Put %d: %v", i, err)
		}
	}
	for i := 0; i < defaultS3UploadWorkers; i++ {
		select {
		case <-putStarted:
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for worker %d", i)
		}
	}

	const totalDeletes = maxDeletedPrefixEntries*2 + 250
	for a := int64(1); a <= totalDeletes; a++ {
		store.recordDeletePrefix(a, 1)
		if a%200 == 0 {
			store.pendingMu.Lock()
			n := store.deletedPrefixes.len()
			pending := store.uploadPending
			store.pendingMu.Unlock()
			if pending == 0 {
				t.Fatal("expected active uploads during delete storm")
			}
			if n > maxDeletedPrefixEntries {
				t.Fatalf("deletedPrefixes grew to %d > max %d while uploadPending=%d", n, maxDeletedPrefixEntries, pending)
			}
		}
	}

	store.pendingMu.Lock()
	finalLen := store.deletedPrefixes.len()
	floorGen := store.deletedPrefixes.floorGen
	store.pendingMu.Unlock()
	if finalLen > maxDeletedPrefixEntries || floorGen == 0 {
		t.Fatalf("unexpected tracker state: len=%d floorGen=%d", finalLen, floorGen)
	}

	// Release blocked pre-delete uploads: floorGen must still prevent resurrection of asset 1.
	close(releasePut)
	if err := store.WaitUploads(ctx); err != nil {
		t.Fatalf("WaitUploads: %v", err)
	}
	if keys := fakeS3.keys(); len(keys) != 0 {
		t.Fatalf("pre-delete asset 1 resurrected after tombstone eviction: %v", keys)
	}

	// Post-delete Put must still succeed cleanly.
	blockPuts.Store(false)
	freshKey := SegmentKey{AssetID: 1, MediaRevision: 1, ProfileHash: "1080p", Track: "video", Index: 99}
	if err := store.Put(ctx, freshKey, []byte("post-storm")); err != nil {
		t.Fatalf("fresh Put: %v", err)
	}
	if err := store.WaitUploads(ctx); err != nil {
		t.Fatalf("WaitUploads fresh: %v", err)
	}
	if keys := fakeS3.keys(); len(keys) != 1 {
		t.Fatalf("expected 1 fresh S3 key, got %v", keys)
	}
}

func TestTieredStoreConcurrentGetAndGetOrComputeAcrossDeletePrefix(t *testing.T) {
	ctx := context.Background()

	t.Run("Get_then_DeletePrefix_then_GetOrCompute", func(t *testing.T) {
		fakeS3, _ := newFakeS3Server(50)
		getEntered := make(chan struct{}, 2)
		releaseGet := make(chan struct{})
		var gateGet atomic.Bool

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet && r.URL.Query().Get("list-type") != "2" && gateGet.Load() {
				// Snapshot stale object before waiting so DeletePrefix removes it while Get is in flight.
				trimmed := strings.TrimPrefix(r.URL.Path, "/")
				parts := strings.SplitN(trimmed, "/", 2)
				objKey := parts[1]
				fakeS3.mu.Lock()
				obj, ok := fakeS3.objects[objKey]
				fakeS3.mu.Unlock()
				if ok {
					gateGet.Store(false)
					getEntered <- struct{}{}
					<-releaseGet
					w.Header().Set("Content-Length", strconv.Itoa(len(obj.data)))
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write(obj.data)
					return
				}
			}
			fakeS3.serveHTTP(w, r)
		}))
		defer srv.Close()

		store, err := NewTieredStore(nil, newTestS3Client(t, srv.URL), "race-g-goc")
		if err != nil {
			t.Fatalf("NewTieredStore: %v", err)
		}
		defer func() {
			select {
			case <-releaseGet:
			default:
				close(releaseGet)
			}
			_ = store.Close()
		}()

		key := SegmentKey{AssetID: 801, MediaRevision: 1, ProfileHash: "1080p", Track: "video", Index: 0}
		if err := store.Put(ctx, key, []byte("stale-l2-bytes")); err != nil {
			t.Fatalf("seed Put: %v", err)
		}
		if err := store.WaitUploads(ctx); err != nil {
			t.Fatalf("WaitUploads: %v", err)
		}
		// Clear only L1 so Get must read from L2.
		if err := store.l1.DeletePrefix(ctx, 801, 1); err != nil {
			t.Fatalf("l1.DeletePrefix: %v", err)
		}

		gateGet.Store(true)
		staleDone := make(chan []byte, 1)
		go func() {
			b, _ := store.Get(ctx, key)
			staleDone <- b
		}()
		select {
		case <-getEntered:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for Get to enter L2")
		}

		// DeletePrefix runs while Get is still in flight on L2.
		if err := store.DeletePrefix(ctx, 801, 1); err != nil {
			t.Fatalf("DeletePrefix: %v", err)
		}

		// GetOrCompute after DeletePrefix MUST NOT join Get's pre-delete L2 flight.
		var computed atomic.Int32
		got, err := store.GetOrCompute(ctx, key, func(context.Context) ([]byte, error) {
			computed.Add(1)
			return []byte("fresh-compute-bytes"), nil
		})
		if err != nil || string(got) != "fresh-compute-bytes" || computed.Load() != 1 {
			t.Fatalf("post-delete GetOrCompute = (%q, %v, computed=%d), want fresh-compute-bytes / 1",
				string(got), err, computed.Load())
		}

		// Release the pre-delete Get: it must not overwrite L1 with stale bytes.
		close(releaseGet)
		<-staleDone
		if err := store.WaitUploads(ctx); err != nil {
			t.Fatalf("WaitUploads: %v", err)
		}
		cur, err := store.Get(ctx, key)
		if err != nil || string(cur) != "fresh-compute-bytes" {
			t.Fatalf("L1 after stale Get returned = (%q, %v), want fresh-compute-bytes", string(cur), err)
		}
	})

	t.Run("GetOrCompute_then_DeletePrefix_then_Get", func(t *testing.T) {
		fakeS3, _ := newFakeS3Server(50)
		getEntered := make(chan struct{}, 2)
		releaseGet := make(chan struct{})
		var gateGet atomic.Bool

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet && r.URL.Query().Get("list-type") != "2" && gateGet.Load() {
				trimmed := strings.TrimPrefix(r.URL.Path, "/")
				parts := strings.SplitN(trimmed, "/", 2)
				objKey := parts[1]
				fakeS3.mu.Lock()
				obj, ok := fakeS3.objects[objKey]
				fakeS3.mu.Unlock()
				if ok {
					gateGet.Store(false)
					getEntered <- struct{}{}
					<-releaseGet
					w.Header().Set("Content-Length", strconv.Itoa(len(obj.data)))
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write(obj.data)
					return
				}
			}
			fakeS3.serveHTTP(w, r)
		}))
		defer srv.Close()

		store, err := NewTieredStore(nil, newTestS3Client(t, srv.URL), "race-goc-g")
		if err != nil {
			t.Fatalf("NewTieredStore: %v", err)
		}
		defer func() {
			select {
			case <-releaseGet:
			default:
				close(releaseGet)
			}
			_ = store.Close()
		}()

		key := SegmentKey{AssetID: 802, MediaRevision: 1, ProfileHash: "1080p", Track: "video", Index: 0}
		if err := store.Put(ctx, key, []byte("stale-l2-bytes")); err != nil {
			t.Fatalf("seed Put: %v", err)
		}
		if err := store.WaitUploads(ctx); err != nil {
			t.Fatalf("WaitUploads: %v", err)
		}
		if err := store.l1.DeletePrefix(ctx, 802, 1); err != nil {
			t.Fatalf("l1.DeletePrefix: %v", err)
		}

		gateGet.Store(true)
		staleDone := make(chan struct{})
		go func() {
			defer close(staleDone)
			_, _ = store.GetOrCompute(ctx, key, func(context.Context) ([]byte, error) {
				return []byte("unexpected-compute"), nil
			})
		}()
		select {
		case <-getEntered:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for GetOrCompute to enter L2")
		}

		if err := store.DeletePrefix(ctx, 802, 1); err != nil {
			t.Fatalf("DeletePrefix: %v", err)
		}

		// Post-delete Get must NOT join pre-delete GetOrCompute's L2 flight.
		if _, err := store.Get(ctx, key); !errors.Is(err, ErrNotFound) {
			t.Fatalf("post-delete Get = %v, want ErrNotFound", err)
		}

		// Release pre-delete GetOrCompute: stale L2 data must NOT resurrect into L1.
		close(releaseGet)
		<-staleDone
		if _, err := store.Get(ctx, key); !errors.Is(err, ErrNotFound) {
			t.Fatalf("Get after stale GetOrCompute returned = %v, want ErrNotFound", err)
		}
	})

	t.Run("Coalesced_Get_and_GetOrCompute_independent_of_creator_cancel", func(t *testing.T) {
		for _, gocFirst := range []bool{false, true} {
			name := "get_first"
			if gocFirst {
				name = "goc_first"
			}
			t.Run(name, func(t *testing.T) {
				fakeS3, _ := newFakeS3Server(50)
				getEntered := make(chan struct{}, 2)
				releaseGet := make(chan struct{})
				var gateGet atomic.Bool

				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodGet && r.URL.Query().Get("list-type") != "2" && gateGet.Load() {
						gateGet.Store(false)
						getEntered <- struct{}{}
						<-releaseGet
					}
					fakeS3.serveHTTP(w, r)
				}))
				defer srv.Close()

				store, err := NewTieredStore(nil, newTestS3Client(t, srv.URL), "coalesce-"+name)
				if err != nil {
					t.Fatalf("NewTieredStore: %v", err)
				}
				defer func() {
					select {
					case <-releaseGet:
					default:
						close(releaseGet)
					}
					_ = store.Close()
				}()

				key := SegmentKey{AssetID: 803, MediaRevision: 1, ProfileHash: "1080p", Track: "video", Index: 0}
				want := []byte("shared-l2-payload")
				if err := store.Put(ctx, key, want); err != nil {
					t.Fatalf("seed Put: %v", err)
				}
				if err := store.WaitUploads(ctx); err != nil {
					t.Fatalf("WaitUploads: %v", err)
				}
				if err := store.l1.DeletePrefix(ctx, 803, 1); err != nil {
					t.Fatalf("l1.DeletePrefix: %v", err)
				}

				getsBefore := fakeS3.gets.Load()
				gateGet.Store(true)

				ctx1, cancel1 := context.WithCancel(ctx)
				defer cancel1()
				err1Ch := make(chan error, 1)
				go func() {
					var err error
					if gocFirst {
						_, err = store.GetOrCompute(ctx1, key, func(context.Context) ([]byte, error) {
							return nil, errors.New("unexpected compute")
						})
					} else {
						_, err = store.Get(ctx1, key)
					}
					err1Ch <- err
				}()
				<-getEntered

				type res struct {
					data []byte
					err  error
				}
				res2Ch := make(chan res, 1)
				go func() {
					var b []byte
					var err error
					if gocFirst {
						b, err = store.Get(ctx, key)
					} else {
						b, err = store.GetOrCompute(ctx, key, func(context.Context) ([]byte, error) {
							return nil, errors.New("unexpected compute")
						})
					}
					res2Ch <- res{b, err}
				}()

				deadline := time.Now().Add(2 * time.Second)
				for store.reads.Coalesced() == 0 && time.Now().Before(deadline) {
					time.Sleep(time.Millisecond)
				}
				if store.reads.Coalesced() == 0 {
					t.Fatal("second caller did not coalesce onto L2 read flight")
				}

				// Cancel the flight creator; survivor must still get data AND backfill L1.
				cancel1()
				if err := <-err1Ch; !errors.Is(err, context.Canceled) {
					t.Fatalf("creator err = %v, want context.Canceled", err)
				}
				close(releaseGet)

				r2 := <-res2Ch
				if r2.err != nil || !bytes.Equal(r2.data, want) {
					t.Fatalf("survivor got (%q, %v), want %q", string(r2.data), r2.err, string(want))
				}
				if delta := fakeS3.gets.Load() - getsBefore; delta != 1 {
					t.Fatalf("expected 1 coalesced S3 GET, got %d", delta)
				}
				if !Resident(store, key) {
					t.Fatal("expected survivor to backfill L1 regardless of creator order")
				}
			})
		}
	})
}

func TestTieredStorePostDeleteSameKeyRePutSupersedesInFlightStaleUpload(t *testing.T) {
	fakeS3, _ := newFakeS3Server(50)
	inFlight := make(chan struct{}, 1)
	releasePut := make(chan struct{})
	var blockFirst atomic.Bool
	blockFirst.Store(true)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut && blockFirst.CompareAndSwap(true, false) {
			inFlight <- struct{}{}
			<-releasePut
		}
		fakeS3.serveHTTP(w, r)
	}))
	defer srv.Close()

	store, err := NewTieredStore(nil, newTestS3Client(t, srv.URL), "reput")
	if err != nil {
		t.Fatalf("NewTieredStore: %v", err)
	}
	defer func() {
		select {
		case <-releasePut:
		default:
			close(releasePut)
		}
		_ = store.Close()
	}()

	ctx := context.Background()
	key := SegmentKey{AssetID: 901, MediaRevision: 1, ProfileHash: "1080p", Track: "video", Index: 0}

	if err := store.Put(ctx, key, []byte("stale-v1")); err != nil {
		t.Fatalf("Put stale-v1: %v", err)
	}
	select {
	case <-inFlight:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for stale-v1 PUT to enter S3")
	}

	if err := store.DeletePrefix(ctx, 901, 1); err != nil {
		t.Fatalf("DeletePrefix: %v", err)
	}

	// Re-Put the EXACT SAME KEY while stale-v1 is still blocked in S3.
	if err := store.Put(ctx, key, []byte("fresh-v2")); err != nil {
		t.Fatalf("Put fresh-v2: %v", err)
	}

	close(releasePut)
	if err := store.WaitUploads(ctx); err != nil {
		t.Fatalf("WaitUploads: %v", err)
	}

	// Both L1 and L2 must hold fresh-v2 (neither dropped nor deleted by stale worker).
	gotL1, err := store.Get(ctx, key)
	if err != nil || string(gotL1) != "fresh-v2" {
		t.Fatalf("L1 Get = (%q, %v), want fresh-v2", string(gotL1), err)
	}
	gotL2, err := store.getFromL2(ctx, key)
	if err != nil || string(gotL2) != "fresh-v2" {
		t.Fatalf("L2 Get = (%q, %v), want fresh-v2", string(gotL2), err)
	}
	store.pendingMu.Lock()
	remPending := store.uploadPending
	remBytes := store.uploadBytes
	remMap := len(store.pending)
	store.pendingMu.Unlock()
	if remPending != 0 || remBytes != 0 || remMap != 0 {
		t.Fatalf("upload accounting leak: pending=%d bytes=%d map=%d", remPending, remBytes, remMap)
	}
}

func TestTieredStoreCloseAbortsStalledUploadsQuickly(t *testing.T) {
	var putsStarted atomic.Int32
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			// HTTP/1 detects a disconnect after the request body has been read.
			if _, err := io.Copy(io.Discard, r.Body); err != nil {
				return
			}
			putsStarted.Add(1)
			select {
			case <-r.Context().Done():
			case <-release:
			}
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	defer close(release)

	store, err := NewTieredStore(nil, newTestS3Client(t, srv.URL), "fast-close")
	if err != nil {
		t.Fatalf("NewTieredStore: %v", err)
	}

	ctx := context.Background()
	for i := 0; i < 32; i++ {
		k := SegmentKey{AssetID: 950, MediaRevision: 1, ProfileHash: "1080p", Track: "video", Index: i}
		if err := store.Put(ctx, k, bytes.Repeat([]byte{byte(i + 1)}, 1024)); err != nil {
			t.Fatalf("Put %d: %v", i, err)
		}
	}

	deadline := time.Now().Add(2 * time.Second)
	for putsStarted.Load() < int32(defaultS3UploadWorkers) && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}

	start := time.Now()
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("Close took %v on stalled S3 uploads, want prompt abort", elapsed)
	}
	if started := putsStarted.Load(); started < int32(defaultS3UploadWorkers) || started > int32(defaultS3UploadWorkers*2) {
		t.Fatalf("Close started queued uploads instead of skipping: putsStarted=%d", started)
	}
	if st := store.Stats(); st.Entries != 0 || st.UsedBytes != 0 {
		t.Fatalf("expected L1 cleared on Close, got %+v", st)
	}
}

func TestTieredStoreMultiNodeSharedL2ConcurrentChurnAndInvalidation(t *testing.T) {
	fakeS3, srv := newFakeS3Server(25)
	defer srv.Close()

	const nodeCount = 3
	const l1MaxBytes = 16 << 10
	const spillMaxBytes = 32 << 10
	spillRoot := t.TempDir()

	nodes := make([]*TieredStore, nodeCount)
	for i := 0; i < nodeCount; i++ {
		l1, err := NewRingStoreWithConfig(Config{
			MaxBytes:        l1MaxBytes,
			SpillDir:        spillRoot,
			NodeID:          "node-" + strconv.Itoa(i),
			MaxSpillBytes:   spillMaxBytes,
			MaxSpillEntries: 32,
		})
		if err != nil {
			t.Fatalf("NewRingStore node %d: %v", i, err)
		}
		ts, err := NewTieredStore(l1, newTestS3Client(t, srv.URL), "ha-cluster")
		if err != nil {
			t.Fatalf("NewTieredStore node %d: %v", i, err)
		}
		nodes[i] = ts
	}

	ctx := context.Background()
	makePayload := func(assetID int64, rev int32, idx int) []byte {
		b := make([]byte, 2048)
		tag := byte((assetID*13 + int64(rev)*7 + int64(idx)) & 0xFF)
		for i := range b {
			b[i] = tag ^ byte(i)
		}
		return b
	}
	verifyPayload := func(assetID int64, rev int32, idx int, got []byte) bool {
		if len(got) != 2048 {
			return false
		}
		tag := byte((assetID*13 + int64(rev)*7 + int64(idx)) & 0xFF)
		return got[0] == tag && got[len(got)-1] == (tag^byte(len(got)-1))
	}

	var wg sync.WaitGroup
	const workersPerNode = 4
	const iters = 120
	for nIdx := 0; nIdx < nodeCount; nIdx++ {
		for w := 0; w < workersPerNode; w++ {
			wg.Add(1)
			go func(node *TieredStore, nid, wid int) {
				defer wg.Done()
				for i := 0; i < iters; i++ {
					assetID := int64((nid + wid + i) % 8)
					rev := int32(1 + (i/40)%2)
					idx := (wid*7 + i) % 16
					key := SegmentKey{
						AssetID:       assetID,
						MediaRevision: rev,
						ProfileHash:   "1080p",
						Track:         "video",
						Index:         idx,
					}
					switch i % 4 {
					case 0:
						p := makePayload(assetID, rev, idx)
						if err := PutOwned(ctx, node, key, p); err != nil {
							t.Errorf("node %d PutOwned: %v", nid, err)
						}
					case 1:
						got, err := node.GetOrCompute(ctx, key, func(context.Context) ([]byte, error) {
							return makePayload(assetID, rev, idx), nil
						})
						if err != nil {
							t.Errorf("node %d GetOrCompute: %v", nid, err)
						} else if !verifyPayload(assetID, rev, idx, got) {
							t.Errorf("node %d corrupted GetOrCompute payload for %s", nid, key.String())
						}
					case 2:
						if got, err := node.Get(ctx, key); err == nil {
							if !verifyPayload(assetID, rev, idx, got) {
								t.Errorf("node %d corrupted Get payload for %s", nid, key.String())
							}
						} else if !errors.Is(err, ErrNotFound) {
							t.Errorf("node %d Get unexpected err: %v", nid, err)
						}
					case 3:
						if i%23 == 0 {
							_ = node.DeletePrefix(ctx, assetID, rev)
						} else {
							p := makePayload(assetID, rev, idx)
							if err := node.Put(ctx, key, p); err != nil {
								t.Errorf("node %d Put: %v", nid, err)
							}
						}
					}
				}
			}(nodes[nIdx], nIdx, w)
		}
	}
	wg.Wait()

	// Drain uploads and spills across all 3 nodes and verify per-node bounds.
	for i, node := range nodes {
		if err := node.WaitUploads(ctx); err != nil {
			t.Fatalf("node %d WaitUploads: %v", i, err)
		}
		if rs, ok := node.l1.(*RingStore); ok {
			if err := rs.WaitSpills(ctx); err != nil {
				t.Fatalf("node %d WaitSpills: %v", i, err)
			}
		}
		st := node.Stats()
		if st.UsedBytes > l1MaxBytes || st.UsedBytes < 0 {
			t.Fatalf("node %d UsedBytes=%d exceeded budget %d", i, st.UsedBytes, l1MaxBytes)
		}
		if st.SpillBytes > spillMaxBytes || st.SpillBytes < 0 {
			t.Fatalf("node %d SpillBytes=%d exceeded budget %d", i, st.SpillBytes, spillMaxBytes)
		}
	}

	// Coordinated invalidation across all 3 nodes must leave both S3 L2 and every L1 clean.
	for assetID := int64(0); assetID < 8; assetID++ {
		for rev := int32(1); rev <= 2; rev++ {
			for i, node := range nodes {
				if err := node.DeletePrefix(ctx, assetID, rev); err != nil {
					t.Fatalf("node %d DeletePrefix(%d, %d): %v", i, assetID, rev, err)
				}
			}
		}
	}
	for i, node := range nodes {
		if err := node.WaitUploads(ctx); err != nil {
			t.Fatalf("node %d WaitUploads final: %v", i, err)
		}
		st := node.Stats()
		if st.Entries != 0 || st.UsedBytes != 0 || st.SpillFiles != 0 || st.SpillBytes != 0 {
			t.Fatalf("node %d residual state after coordinated DeletePrefix: %+v", i, st)
		}
	}
	if remKeys := fakeS3.keys(); len(remKeys) != 0 {
		t.Fatalf("expected 0 residual S3 keys after coordinated DeletePrefix, got %d: %v", len(remKeys), remKeys)
	}

	// Close all nodes cleanly.
	for i, node := range nodes {
		if err := node.Close(); err != nil {
			t.Fatalf("node %d Close: %v", i, err)
		}
	}
}
