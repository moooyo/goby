package blob

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/platform/s3client"
)

type fakeS3Obj struct {
	data    []byte
	modTime time.Time
	etag    string
}

type fakeBlobS3Server struct {
	mu           sync.Mutex
	objects      map[string]fakeS3Obj
	pageCap      int
	now          func() time.Time
	onPut        func(key string)
	onHead       func(key string)
	lastDelMatch string
	putCount     int
	headCnt      int
	getCnt       int
	delCnt       int
	listCnt      int
	badHash      string
}

func newFakeBlobS3Server(pageCap int) (*fakeBlobS3Server, *httptest.Server) {
	s := &fakeBlobS3Server{
		objects: make(map[string]fakeS3Obj),
		pageCap: pageCap,
		now:     func() time.Time { return time.Now().UTC().Truncate(time.Second) },
	}
	srv := httptest.NewServer(http.HandlerFunc(s.serveHTTP))
	return s, srv
}

func (s *fakeBlobS3Server) newClient(t *testing.T, srvURL string) *s3client.Client {
	t.Helper()
	c, err := s3client.New(s3client.Config{
		Endpoint:        srvURL,
		Bucket:          "goby-blobs",
		AccessKeyID:     "minioadmin",
		SecretAccessKey: "minioadmin",
		UsePathStyle:    true,
	})
	if err != nil {
		t.Fatalf("s3client.New: %v", err)
	}
	return c
}

func (s *fakeBlobS3Server) counts() (puts, heads, gets, dels, lists int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.putCount, s.headCnt, s.getCnt, s.delCnt, s.listCnt
}

func (s *fakeBlobS3Server) hasObject(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.objects[key]
	return ok
}

func (s *fakeBlobS3Server) seedRawObject(key string, data []byte, modTime time.Time) {
	sum := sha256.Sum256(data)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.objects[key] = fakeS3Obj{
		data:    append([]byte(nil), data...),
		modTime: modTime.UTC().Truncate(time.Second),
		etag:    hex.EncodeToString(sum[:16]),
	}
}

func (s *fakeBlobS3Server) setModTime(key string, modTime time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if obj, ok := s.objects[key]; ok {
		obj.modTime = modTime.UTC().Truncate(time.Second)
		s.objects[key] = obj
	}
}

func (s *fakeBlobS3Server) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 ") {
		http.Error(w, "missing SigV4 authorization", http.StatusForbidden)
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
		s.handleList(w, r)
		return
	}

	switch r.Method {
	case http.MethodPut:
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		sum := sha256.Sum256(raw)
		actualHash := hex.EncodeToString(sum[:])
		wantHash := r.Header.Get("X-Amz-Content-Sha256")

		s.mu.Lock()
		s.putCount++
		onPut := s.onPut
		if wantHash != actualHash {
			s.badHash = fmt.Sprintf("header=%q actual=%q", wantHash, actualHash)
		}
		etag := hex.EncodeToString(sum[:16])
		s.objects[key] = fakeS3Obj{
			data:    raw,
			modTime: s.now().UTC().Truncate(time.Second),
			etag:    etag,
		}
		s.mu.Unlock()

		if onPut != nil {
			onPut(key)
		}
		if wantHash != actualHash {
			http.Error(w, "X-Amz-Content-Sha256 mismatch", http.StatusBadRequest)
			return
		}
		w.Header().Set("ETag", `"`+etag+`"`)
		w.WriteHeader(http.StatusOK)

	case http.MethodHead:
		s.mu.Lock()
		s.headCnt++
		obj, ok := s.objects[key]
		onHead := s.onHead
		s.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(obj.data)))
		if !obj.modTime.IsZero() {
			w.Header().Set("Last-Modified", obj.modTime.Format(http.TimeFormat))
		}
		w.Header().Set("ETag", `"`+obj.etag+`"`)
		w.WriteHeader(http.StatusOK)
		if onHead != nil {
			onHead(key)
		}

	case http.MethodGet:
		s.mu.Lock()
		s.getCnt++
		obj, ok := s.objects[key]
		s.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(obj.data)))
		if !obj.modTime.IsZero() {
			w.Header().Set("Last-Modified", obj.modTime.Format(http.TimeFormat))
		}
		w.Header().Set("ETag", `"`+obj.etag+`"`)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(obj.data)

	case http.MethodDelete:
		ifMatch := strings.TrimSpace(r.Header.Get("If-Match"))
		s.mu.Lock()
		s.delCnt++
		s.lastDelMatch = ifMatch
		if ifMatch != "" {
			if obj, ok := s.objects[key]; ok {
				want := `"` + obj.etag + `"`
				if ifMatch != want && strings.Trim(ifMatch, `"`) != obj.etag {
					s.mu.Unlock()
					w.Header().Set("Content-Type", "application/xml")
					w.WriteHeader(http.StatusPreconditionFailed)
					_, _ = w.Write([]byte(`<Error><Code>PreconditionFailed</Code><Message>ETag mismatch</Message></Error>`))
					return
				}
			}
		}
		delete(s.objects, key)
		s.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)

	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (s *fakeBlobS3Server) handleList(w http.ResponseWriter, r *http.Request) {
	prefix := r.URL.Query().Get("prefix")
	startAfter := r.URL.Query().Get("continuation-token")

	s.mu.Lock()
	s.listCnt++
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

func testSHA256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

type failingReader struct {
	prefix []byte
	err    error
	offset int
}

func (r *failingReader) Read(p []byte) (int, error) {
	if r.offset < len(r.prefix) {
		n := copy(p, r.prefix[r.offset:])
		r.offset += n
		return n, nil
	}
	return 0, r.err
}

func TestNewS3StoreValidationAndPrefixNormalization(t *testing.T) {
	if _, err := NewS3Store(nil, ""); err == nil {
		t.Fatal("expected error for nil s3 client")
	}

	fake, srv := newFakeBlobS3Server(10)
	defer srv.Close()
	client := fake.newClient(t, srv.URL)

	cases := []struct {
		raw        string
		wantPrefix string
		wantBase   string
	}{
		{"", "", "blobs/"},
		{"   ", "", "blobs/"},
		{"/", "", "blobs/"},
		{"///", "", "blobs/"},
		{"goby", "goby", "goby/blobs/"},
		{"/goby/prod/", "goby/prod", "goby/prod/blobs/"},
		{"  //tenant//tier2///  ", "tenant/tier2", "tenant/tier2/blobs/"},
	}

	sampleKey := testSHA256Hex([]byte("prefix-check"))
	for _, tc := range cases {
		store, err := NewS3Store(client, tc.raw)
		if err != nil {
			t.Fatalf("NewS3Store(%q): %v", tc.raw, err)
		}
		if store.Prefix() != tc.wantPrefix {
			t.Errorf("Prefix(%q) = %q, want %q", tc.raw, store.Prefix(), tc.wantPrefix)
		}
		wantObjKey := tc.wantBase + sampleKey[0:2] + "/" + sampleKey[2:4] + "/" + sampleKey
		if got := store.objectKey(sampleKey); got != wantObjKey {
			t.Errorf("objectKey(%q) = %q, want %q", tc.raw, got, wantObjKey)
		}
	}
}

func TestS3StoreRoundTripDedupAndWalk(t *testing.T) {
	for _, prefix := range []string{"", "/goby/media/"} {
		name := "root_prefix"
		if prefix != "" {
			name = "nested_prefix"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			fake, srv := newFakeBlobS3Server(2) // force paginated Walk
			defer srv.Close()

			store, err := NewS3Store(fake.newClient(t, srv.URL), prefix)
			if err != nil {
				t.Fatalf("NewS3Store: %v", err)
			}

			payload := []byte("poster-artwork-s3-cas-payload")
			wantKey := testSHA256Hex(payload)

			// First Put uploads once.
			key1, size1, err := store.Put(ctx, bytes.NewReader(payload))
			if err != nil {
				t.Fatalf("Put 1: %v", err)
			}
			if key1 != wantKey || size1 != int64(len(payload)) {
				t.Fatalf("Put 1 = (%q, %d), want (%q, %d)", key1, size1, wantKey, len(payload))
			}
			puts, heads, _, _, _ := fake.counts()
			if puts != 1 || heads != 1 {
				t.Fatalf("after Put 1: puts=%d heads=%d, want 1 and 1", puts, heads)
			}

			// Verify exact sharded key in S3.
			wantObjKey := store.objectKey(wantKey)
			if !fake.hasObject(wantObjKey) {
				t.Fatalf("expected S3 object at %q", wantObjKey)
			}

			// Second Put of identical content MUST deduplicate and skip PUT.
			key2, size2, err := store.Put(ctx, bytes.NewReader(payload))
			if err != nil {
				t.Fatalf("Put 2 (dedup): %v", err)
			}
			if key2 != wantKey || size2 != int64(len(payload)) {
				t.Fatalf("Put 2 = (%q, %d), want (%q, %d)", key2, size2, wantKey, len(payload))
			}
			puts, heads, _, _, _ = fake.counts()
			if puts != 1 {
				t.Fatalf("dedup Put issued unexpected PUT request: puts=%d, want 1", puts)
			}
			if heads != 2 {
				t.Fatalf("after Put 2: heads=%d, want 2", heads)
			}

			// Empty blob is valid and round-trips.
			emptyKey, emptySize, err := store.Put(ctx, bytes.NewReader(nil))
			if err != nil {
				t.Fatalf("Put empty: %v", err)
			}
			if emptyKey != testSHA256Hex(nil) || emptySize != 0 {
				t.Fatalf("Put empty = (%q, %d), want (%q, 0)", emptyKey, emptySize, testSHA256Hex(nil))
			}

			// Third blob to exercise paginated ListObjectsV2 (pageCap=2, 3 blobs).
			thirdKey, _, err := store.Put(ctx, bytes.NewReader([]byte("third-blob-for-pagination")))
			if err != nil {
				t.Fatalf("Put third: %v", err)
			}

			// Seed stray non-blob and wrongly-sharded objects that Walk must ignore.
			now := time.Now().UTC()
			fake.seedRawObject(store.blobsPrefix()+"readme.txt", []byte("ignore-me"), now)
			fake.seedRawObject(store.blobsPrefix()+"tmp/not-a-hash", []byte("ignore-me"), now)
			wrongShardKey := testSHA256Hex([]byte("wrong-shard"))
			fake.seedRawObject(store.blobsPrefix()+"zz/yy/"+wrongShardKey, []byte("wrong-shard"), now)
			fake.seedRawObject("unrelated/outside/prefix", []byte("outside"), now)

			// Get returns exact bytes and content length.
			rc, gotSize, err := store.Get(ctx, wantKey)
			if err != nil {
				t.Fatalf("Get: %v", err)
			}
			gotBytes, err := io.ReadAll(rc)
			_ = rc.Close()
			if err != nil {
				t.Fatalf("ReadAll: %v", err)
			}
			if gotSize != int64(len(payload)) || !bytes.Equal(gotBytes, payload) {
				t.Fatalf("Get mismatch: size=%d content=%q", gotSize, gotBytes)
			}

			// Stat returns key, size, and non-zero ModTime.
			info, err := store.Stat(ctx, wantKey)
			if err != nil {
				t.Fatalf("Stat: %v", err)
			}
			if info.Key != wantKey || info.Size != int64(len(payload)) || info.ModTime.IsZero() {
				t.Fatalf("unexpected Stat: %+v", info)
			}

			// Walk sees only the 3 valid canonical blobs across multiple pages.
			seen := make(map[string]BlobInfo)
			if err := store.Walk(ctx, func(bi BlobInfo) error {
				seen[bi.Key] = bi
				return nil
			}); err != nil {
				t.Fatalf("Walk: %v", err)
			}
			if len(seen) != 3 {
				t.Fatalf("Walk saw %d blobs, want 3: %+v", len(seen), seen)
			}
			for _, k := range []string{wantKey, emptyKey, thirdKey} {
				if _, ok := seen[k]; !ok {
					t.Errorf("Walk missing expected key %q", k)
				}
			}

			// Walk stops early if callback returns an error.
			stopErr := errors.New("stop-walk")
			visited := 0
			if err := store.Walk(ctx, func(BlobInfo) error {
				visited++
				return stopErr
			}); !errors.Is(err, stopErr) {
				t.Fatalf("Walk stop err = %v, want %v", err, stopErr)
			}
			if visited != 1 {
				t.Fatalf("Walk visited %d items before stopping, want 1", visited)
			}

			// Delete removes blob; Get and Stat map to ErrNotFound; second Delete is idempotent.
			if err := store.Delete(ctx, wantKey); err != nil {
				t.Fatalf("Delete: %v", err)
			}
			if _, _, err := store.Get(ctx, wantKey); !errors.Is(err, ErrNotFound) {
				t.Fatalf("Get after Delete err = %v, want ErrNotFound", err)
			}
			if _, err := store.Stat(ctx, wantKey); !errors.Is(err, ErrNotFound) {
				t.Fatalf("Stat after Delete err = %v, want ErrNotFound", err)
			}
			if err := store.Delete(ctx, wantKey); err != nil {
				t.Fatalf("idempotent second Delete err = %v, want nil", err)
			}

			if fake.badHash != "" {
				t.Fatalf("SigV4 payload hash mismatch observed by fake S3: %s", fake.badHash)
			}
		})
	}
}

func TestS3StoreMaxBlobBytesAndSpillToTempFile(t *testing.T) {
	ctx := context.Background()

	t.Run("max_blob_bytes_enforcement", func(t *testing.T) {
		fake, srv := newFakeBlobS3Server(10)
		defer srv.Close()

		const limit int64 = 1024
		store, err := NewS3Store(fake.newClient(t, srv.URL), "cap", WithMaxBlobBytes(limit))
		if err != nil {
			t.Fatalf("NewS3Store: %v", err)
		}
		if store.MaxBlobBytes() != limit {
			t.Fatalf("MaxBlobBytes = %d, want %d", store.MaxBlobBytes(), limit)
		}

		exact := bytes.Repeat([]byte("a"), int(limit))
		key, sz, err := store.Put(ctx, bytes.NewReader(exact))
		if err != nil {
			t.Fatalf("Put at exact limit: %v", err)
		}
		if key != testSHA256Hex(exact) || sz != limit {
			t.Fatalf("Put exact = (%q, %d), want (%q, %d)", key, sz, testSHA256Hex(exact), limit)
		}

		oversize := bytes.Repeat([]byte("b"), int(limit)+1)
		if _, _, err := store.Put(ctx, bytes.NewReader(oversize)); !errors.Is(err, ErrTooLarge) {
			t.Fatalf("Put oversize err = %v, want ErrTooLarge", err)
		}
		puts, _, _, _, _ := fake.counts()
		if puts != 1 {
			t.Fatalf("oversize Put should not upload to S3: puts=%d, want 1", puts)
		}
	})

	t.Run("spill_above_4mib_and_cleanup", func(t *testing.T) {
		fake, srv := newFakeBlobS3Server(10)
		defer srv.Close()

		tempDir := t.TempDir()
		store, err := NewS3Store(fake.newClient(t, srv.URL), "spill")
		if err != nil {
			t.Fatalf("NewS3Store: %v", err)
		}
		store.tempDir = tempDir

		var spillFilesDuringPut int
		fake.onPut = func(string) {
			entries, readErr := os.ReadDir(tempDir)
			if readErr == nil {
				spillFilesDuringPut = len(entries)
			}
		}

		// 1) Payload <= 4 MiB stays in memory (no temp file created).
		inMemPayload := bytes.Repeat([]byte("m"), 64<<10)
		if _, _, err := store.Put(ctx, bytes.NewReader(inMemPayload)); err != nil {
			t.Fatalf("Put in-memory: %v", err)
		}
		if spillFilesDuringPut != 0 {
			t.Fatalf("expected 0 spill files for 64 KiB blob, observed %d", spillFilesDuringPut)
		}

		// 2) Payload > 4 MiB spills to a temp file during Put and cleans it up on return.
		largePayload := make([]byte, defaultS3SpillThreshold+(64<<10))
		for i := range largePayload {
			largePayload[i] = byte(i % 251)
		}
		wantKey := testSHA256Hex(largePayload)

		key, sz, err := store.Put(ctx, bytes.NewReader(largePayload))
		if err != nil {
			t.Fatalf("Put >4MiB: %v", err)
		}
		if key != wantKey || sz != int64(len(largePayload)) {
			t.Fatalf("Put >4MiB = (%q, %d), want (%q, %d)", key, sz, wantKey, len(largePayload))
		}
		if spillFilesDuringPut != 1 {
			t.Fatalf("expected 1 spill temp file during >4MiB upload, observed %d", spillFilesDuringPut)
		}

		// Verify temp file was removed after Put returned.
		entries, err := os.ReadDir(tempDir)
		if err != nil {
			t.Fatalf("ReadDir(tempDir): %v", err)
		}
		if len(entries) != 0 {
			t.Fatalf("expected 0 temp files after Put return, found %d", len(entries))
		}

		// Verify uploaded content matches byte-for-byte via Get.
		rc, gotSize, err := store.Get(ctx, wantKey)
		if err != nil {
			t.Fatalf("Get >4MiB: %v", err)
		}
		gotBytes, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			t.Fatalf("ReadAll >4MiB: %v", err)
		}
		if gotSize != int64(len(largePayload)) || !bytes.Equal(gotBytes, largePayload) {
			t.Fatalf("Get >4MiB content mismatch: size=%d want=%d", gotSize, len(largePayload))
		}

		// 3) Oversize and reader errors AFTER spilling must still remove temp files.
		limitedStore, err := NewS3Store(fake.newClient(t, srv.URL), "spill-err", WithMaxBlobBytes(4096))
		if err != nil {
			t.Fatalf("NewS3Store limited: %v", err)
		}
		limitedStore.tempDir = tempDir
		limitedStore.spillThreshold = 1024

		if _, _, err := limitedStore.Put(ctx, bytes.NewReader(bytes.Repeat([]byte("x"), 5000))); !errors.Is(err, ErrTooLarge) {
			t.Fatalf("oversize after spill err = %v, want ErrTooLarge", err)
		}
		boom := errors.New("stream broken after spill")
		if _, _, err := limitedStore.Put(ctx, &failingReader{prefix: bytes.Repeat([]byte("y"), 2048), err: boom}); !errors.Is(err, boom) {
			t.Fatalf("reader error after spill err = %v, want %v", err, boom)
		}
		entries, err = os.ReadDir(tempDir)
		if err != nil {
			t.Fatalf("ReadDir(tempDir) after errors: %v", err)
		}
		if len(entries) != 0 {
			t.Fatalf("expected 0 temp files after failed spilled Puts, found %d", len(entries))
		}
	})
}

func TestS3StoreInvalidKeyNotFoundCancelAndConcurrency(t *testing.T) {
	ctx := context.Background()
	fake, srv := newFakeBlobS3Server(10)
	defer srv.Close()

	store, err := NewS3Store(fake.newClient(t, srv.URL), "edge")
	if err != nil {
		t.Fatalf("NewS3Store: %v", err)
	}

	// Invalid keys must be rejected locally without hitting S3.
	badKeys := []string{
		"",
		"not-a-sha256",
		strings.ToUpper(testSHA256Hex([]byte("upper"))),
		"../../etc/passwd" + strings.Repeat("0", 48),
	}
	for _, k := range badKeys {
		if _, _, err := store.Get(ctx, k); !errors.Is(err, ErrInvalidKey) {
			t.Errorf("Get(%q) err = %v, want ErrInvalidKey", k, err)
		}
		if _, err := store.Stat(ctx, k); !errors.Is(err, ErrInvalidKey) {
			t.Errorf("Stat(%q) err = %v, want ErrInvalidKey", k, err)
		}
		if err := store.Delete(ctx, k); !errors.Is(err, ErrInvalidKey) {
			t.Errorf("Delete(%q) err = %v, want ErrInvalidKey", k, err)
		}
	}
	puts, heads, gets, dels, lists := fake.counts()
	if puts+heads+gets+dels+lists != 0 {
		t.Fatalf("invalid key checks should make 0 S3 calls, made puts=%d heads=%d gets=%d dels=%d lists=%d", puts, heads, gets, dels, lists)
	}

	// Missing valid key maps s3client.ErrNotFound -> blob.ErrNotFound.
	missingKey := testSHA256Hex([]byte("does-not-exist"))
	if _, _, err := store.Get(ctx, missingKey); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get(missing) err = %v, want ErrNotFound", err)
	}
	if _, err := store.Stat(ctx, missingKey); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Stat(missing) err = %v, want ErrNotFound", err)
	}

	// Context cancellation.
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := store.Put(canceled, bytes.NewReader([]byte("x"))); !errors.Is(err, context.Canceled) {
		t.Fatalf("Put canceled err = %v, want context.Canceled", err)
	}
	if _, _, err := store.Get(canceled, missingKey); !errors.Is(err, context.Canceled) {
		t.Fatalf("Get canceled err = %v, want context.Canceled", err)
	}
	if _, err := store.Stat(canceled, missingKey); !errors.Is(err, context.Canceled) {
		t.Fatalf("Stat canceled err = %v, want context.Canceled", err)
	}
	if err := store.Delete(canceled, missingKey); !errors.Is(err, context.Canceled) {
		t.Fatalf("Delete canceled err = %v, want context.Canceled", err)
	}
	if err := store.Walk(canceled, func(BlobInfo) error { return nil }); !errors.Is(err, context.Canceled) {
		t.Fatalf("Walk canceled err = %v, want context.Canceled", err)
	}

	// Concurrent Put (shared dedup + unique) and Get under -race.
	const workers = 12
	shared := []byte("shared-s3-subtitle-font")
	sharedKey := testSHA256Hex(shared)

	var wg sync.WaitGroup
	errCh := make(chan error, workers*2)
	for i := 0; i < workers; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			k, sz, putErr := store.Put(ctx, bytes.NewReader(shared))
			if putErr != nil || k != sharedKey || sz != int64(len(shared)) {
				errCh <- fmt.Errorf("worker %d shared Put: k=%q sz=%d err=%v", i, k, sz, putErr)
				return
			}
			uniq := []byte(fmt.Sprintf("s3-worker-blob-%d", i))
			uk, _, putErr := store.Put(ctx, bytes.NewReader(uniq))
			if putErr != nil {
				errCh <- fmt.Errorf("worker %d unique Put: %v", i, putErr)
				return
			}
			rc, _, getErr := store.Get(ctx, uk)
			if getErr != nil {
				errCh <- fmt.Errorf("worker %d Get: %v", i, getErr)
				return
			}
			got, readErr := io.ReadAll(rc)
			_ = rc.Close()
			if readErr != nil || !bytes.Equal(got, uniq) {
				errCh <- fmt.Errorf("worker %d Get mismatch: err=%v got=%q", i, readErr, got)
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for e := range errCh {
		t.Error(e)
	}
}

func TestMarkAndSweepS3Store(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	fake, srv := newFakeBlobS3Server(2) // exercise multi-page Walk during GC
	defer srv.Close()

	store, err := NewS3Store(fake.newClient(t, srv.URL), "goby-tier2")
	if err != nil {
		t.Fatalf("NewS3Store: %v", err)
	}

	// Upload 5 blobs:
	// - liveOld: referenced in liveKeys, aged 10 days -> RETAINED.
	// - orphanOld1, orphanOld2: unreferenced, aged 10 days -> DELETED.
	// - boundaryOrphan: unreferenced, aged exactly 7 days -> RETAINED.
	// - freshOrphan: unreferenced, aged 1 day -> RETAINED.
	liveOldKey, _, err := store.Put(ctx, bytes.NewReader([]byte("s3-live-old-blob")))
	if err != nil {
		t.Fatalf("Put liveOld: %v", err)
	}
	orphan1Payload := []byte("s3-aged-orphan-blob-one")
	orphan1Key, orphan1Size, err := store.Put(ctx, bytes.NewReader(orphan1Payload))
	if err != nil {
		t.Fatalf("Put orphan1: %v", err)
	}
	orphan2Payload := []byte("s3-aged-orphan-blob-two-longer")
	orphan2Key, orphan2Size, err := store.Put(ctx, bytes.NewReader(orphan2Payload))
	if err != nil {
		t.Fatalf("Put orphan2: %v", err)
	}
	boundaryKey, _, err := store.Put(ctx, bytes.NewReader([]byte("s3-boundary-grace-blob")))
	if err != nil {
		t.Fatalf("Put boundary: %v", err)
	}
	freshKey, _, err := store.Put(ctx, bytes.NewReader([]byte("s3-fresh-inflight-blob")))
	if err != nil {
		t.Fatalf("Put fresh: %v", err)
	}

	// Set deterministic object LastModified timestamps.
	gcNow := base.Add(10 * 24 * time.Hour)
	fake.setModTime(store.objectKey(liveOldKey), base)
	fake.setModTime(store.objectKey(orphan1Key), base)
	fake.setModTime(store.objectKey(orphan2Key), base.Add(time.Hour))
	fake.setModTime(store.objectKey(boundaryKey), gcNow.Add(-DefaultGCGracePeriod))
	fake.setModTime(store.objectKey(freshKey), gcNow.Add(-24*time.Hour))

	// Seed a stray non-blob object older than grace period; GC must leave it untouched.
	strayObjKey := store.blobsPrefix() + "manifest.json"
	fake.seedRawObject(strayObjKey, []byte(`{"v":1}`), base)

	liveKeys := map[string]struct{}{
		liveOldKey: {},
	}
	res, err := MarkAndSweep(ctx, store, liveKeys, gcNow, DefaultGCGracePeriod)
	if err != nil {
		t.Fatalf("MarkAndSweep: %v", err)
	}

	wantReclaimed := orphan1Size + orphan2Size
	if res.Scanned != 5 || res.LiveRetained != 1 || res.GraceRetained != 2 || res.Deleted != 2 || res.ReclaimedBytes != wantReclaimed {
		t.Fatalf("unexpected GCResult: got %+v, want Scanned=5 LiveRetained=1 GraceRetained=2 Deleted=2 ReclaimedBytes=%d", res, wantReclaimed)
	}

	for _, retained := range []string{liveOldKey, boundaryKey, freshKey} {
		if _, err := store.Stat(ctx, retained); err != nil {
			t.Errorf("expected key %q to be retained, Stat err = %v", retained, err)
		}
	}
	for _, deleted := range []string{orphan1Key, orphan2Key} {
		if _, err := store.Stat(ctx, deleted); !errors.Is(err, ErrNotFound) {
			t.Errorf("expected orphan key %q to be deleted, Stat err = %v", deleted, err)
		}
	}
	if !fake.hasObject(strayObjKey) {
		t.Errorf("expected stray non-blob object %q to remain untouched by GC", strayObjKey)
	}
}

func TestS3StorePutRefreshesAgedObjectForConcurrentGC(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	now := base

	fake, srv := newFakeBlobS3Server(10)
	defer srv.Close()
	fake.now = func() time.Time { return now }

	store, err := NewS3Store(fake.newClient(t, srv.URL), "goby-gc-race", WithClock(func() time.Time { return now }))
	if err != nil {
		t.Fatalf("NewS3Store: %v", err)
	}

	// 1. Seed two blobs at t=base: one will be re-referenced after 10 days, one remains orphaned.
	reusedPayload := []byte("re-referenced-poster-artwork-blob")
	reusedKey, reusedSize, err := store.Put(ctx, bytes.NewReader(reusedPayload))
	if err != nil {
		t.Fatalf("Put reused initial: %v", err)
	}
	orphanPayload := []byte("truly-orphaned-poster-artwork-blob")
	orphanKey, orphanSize, err := store.Put(ctx, bytes.NewReader(orphanPayload))
	if err != nil {
		t.Fatalf("Put orphan initial: %v", err)
	}

	// 2. Fresh dedup (1 hour later, < 24h) skips re-PUT.
	now = base.Add(1 * time.Hour)
	putsBefore, _, _, _, _ := fake.counts()
	if _, _, err := store.Put(ctx, bytes.NewReader(reusedPayload)); err != nil {
		t.Fatalf("Put fresh dedup: %v", err)
	}
	putsAfter, _, _, _, _ := fake.counts()
	if putsAfter != putsBefore {
		t.Fatalf("expected fresh (<24h) dedup to skip PUT: puts %d -> %d", putsBefore, putsAfter)
	}

	// 3. Advance clock 10 days (> DefaultGCGracePeriod of 7d). Re-uploading the identical
	// content MUST re-PUT to refresh LastModified before the DB transaction commits.
	now = base.Add(10 * 24 * time.Hour)
	putsBefore, _, _, _, _ = fake.counts()
	key2, size2, err := store.Put(ctx, bytes.NewReader(reusedPayload))
	if err != nil {
		t.Fatalf("Put aged dedup: %v", err)
	}
	if key2 != reusedKey || size2 != reusedSize {
		t.Fatalf("aged dedup returned (%q, %d), want (%q, %d)", key2, size2, reusedKey, reusedSize)
	}
	putsAfter, _, _, _, _ = fake.counts()
	if putsAfter != putsBefore+1 {
		t.Fatalf("expected aged (>24h) dedup to re-PUT and refresh LastModified: puts %d -> %d", putsBefore, putsAfter)
	}

	info, err := store.Stat(ctx, reusedKey)
	if err != nil {
		t.Fatalf("Stat refreshed blob: %v", err)
	}
	if !info.ModTime.Equal(now) {
		t.Fatalf("refreshed blob ModTime = %v, want %v", info.ModTime, now)
	}

	// 4. Run concurrent MarkAndSweep with EMPTY liveKeys (simulating GC running BEFORE
	// the caller's PostgreSQL reference commits): reusedKey MUST survive via refreshed
	// grace window, while orphanKey (still aged 10 days) MUST be deleted.
	res, err := MarkAndSweep(ctx, store, map[string]struct{}{}, now, DefaultGCGracePeriod)
	if err != nil {
		t.Fatalf("MarkAndSweep: %v", err)
	}
	if res.Scanned != 2 || res.GraceRetained != 1 || res.Deleted != 1 || res.ReclaimedBytes != orphanSize {
		t.Fatalf("unexpected GCResult: %+v", res)
	}
	if _, err := store.Stat(ctx, reusedKey); err != nil {
		t.Fatalf("re-referenced blob was deleted by concurrent GC: %v", err)
	}
	if _, err := store.Stat(ctx, orphanKey); !errors.Is(err, ErrNotFound) {
		t.Fatalf("aged orphan blob should have been deleted, Stat err = %v", err)
	}

	// 5. Missing/zero Last-Modified on an existing object must also trigger a refresh PUT.
	fake.mu.Lock()
	obj := fake.objects[store.objectKey(reusedKey)]
	obj.modTime = time.Time{}
	fake.objects[store.objectKey(reusedKey)] = obj
	fake.mu.Unlock()

	putsBefore, _, _, _, _ = fake.counts()
	if _, _, err := store.Put(ctx, bytes.NewReader(reusedPayload)); err != nil {
		t.Fatalf("Put unknown-mtime dedup: %v", err)
	}
	putsAfter, _, _, _, _ = fake.counts()
	if putsAfter != putsBefore+1 {
		t.Fatalf("expected zero LastModified dedup to re-PUT: puts %d -> %d", putsBefore, putsAfter)
	}
}

type s3WalkHookStore struct {
	*S3Store
	onWalk func(info BlobInfo)
}

func (w *s3WalkHookStore) Walk(ctx context.Context, fn func(BlobInfo) error) error {
	return w.S3Store.Walk(ctx, func(info BlobInfo) error {
		if w.onWalk != nil {
			w.onWalk(info)
		}
		return fn(info)
	})
}

func TestS3StoreConditionalDeleteTOCTOUAndGracePeriodClamp(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	now := base

	fake, srv := newFakeBlobS3Server(10)
	defer srv.Close()
	fake.now = func() time.Time { return now }

	store, err := NewS3Store(fake.newClient(t, srv.URL), "goby-toctou", WithClock(func() time.Time { return now }))
	if err != nil {
		t.Fatalf("NewS3Store: %v", err)
	}

	// 1. Walk-to-Delete TOCTOU: blob is aged during Walk, re-uploaded by a peer before
	// DeleteIfOlderThan runs -> DeleteIfOlderThan re-HEADs LastModified and retains it.
	payload := []byte("s3-toctou-refreshed-blob")
	key, _, err := store.Put(ctx, bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	gcNow := base.Add(10 * 24 * time.Hour)
	now = gcNow

	refreshed := false
	hooked := &s3WalkHookStore{
		S3Store: store,
		onWalk: func(info BlobInfo) {
			if info.Key == key && !refreshed {
				refreshed = true
				fake.setModTime(store.objectKey(key), gcNow)
			}
		},
	}

	res, err := MarkAndSweep(ctx, hooked, map[string]struct{}{}, gcNow, DefaultGCGracePeriod)
	if err != nil {
		t.Fatalf("MarkAndSweep TOCTOU: %v", err)
	}
	if res.Deleted != 0 || res.GraceRetained != 1 {
		t.Fatalf("expected refreshed S3 blob retained (Deleted=0, GraceRetained=1), got %+v", res)
	}
	if _, err := store.Stat(ctx, key); err != nil {
		t.Fatalf("refreshed S3 blob was deleted: %v", err)
	}

	// 2. Grace period clamp: a 10h-old blob skipped by 24h Put dedup refresh MUST NOT be
	// deleted even if a caller passes a shorter gracePeriod (e.g., 2h) to MarkAndSweep.
	tenHoursLater := gcNow.Add(10 * time.Hour)
	now = tenHoursLater
	res2, err := MarkAndSweep(ctx, store, map[string]struct{}{}, tenHoursLater, 2*time.Hour)
	if err != nil {
		t.Fatalf("MarkAndSweep short grace: %v", err)
	}
	if res2.Deleted != 0 || res2.GraceRetained != 1 {
		t.Fatalf("expected S3 grace period to clamp to refreshAge (24h), got %+v", res2)
	}
	if _, err := store.Stat(ctx, key); err != nil {
		t.Fatalf("dedup-protected S3 blob was deleted under short gracePeriod: %v", err)
	}
}

func TestS3StoreConditionalDeleteIfMatch412SkipAndRefreshMargin(t *testing.T) {
	ctx := context.Background()
	fake, srv := newFakeBlobS3Server(0)
	defer srv.Close()

	base := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)
	now := base
	fake.now = func() time.Time { return now }

	store, err := NewS3Store(fake.newClient(t, srv.URL), "goby", WithClock(func() time.Time { return now }))
	if err != nil {
		t.Fatalf("NewS3Store: %v", err)
	}

	// 1. Verify Put dedup refresh threshold (12h) has a 12h safety margin below 24h minGCGracePeriod.
	payload := []byte("s3-refresh-margin-blob-payload")
	key, _, err := store.Put(ctx, bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("Put initial: %v", err)
	}
	puts0, _, _, _, _ := fake.counts()
	if puts0 != 1 {
		t.Fatalf("initial puts = %d, want 1", puts0)
	}

	// At +6h (< 12h): dedup skips PUT.
	now = base.Add(6 * time.Hour)
	if _, _, err := store.Put(ctx, bytes.NewReader(payload)); err != nil {
		t.Fatalf("Put +6h: %v", err)
	}
	puts6, _, _, _, _ := fake.counts()
	if puts6 != 1 {
		t.Fatalf("expected dedup skip at +6h, puts=%d want 1", puts6)
	}

	// At +13h (>= 12h, well before 24h GC grace floor): Put re-uploads to refresh LastModified & ETag.
	now = base.Add(13 * time.Hour)
	if _, _, err := store.Put(ctx, bytes.NewReader(payload)); err != nil {
		t.Fatalf("Put +13h: %v", err)
	}
	puts13, _, _, _, _ := fake.counts()
	if puts13 != 2 {
		t.Fatalf("expected dedup refresh re-PUT at +13h (>= 12h threshold), puts=%d want 2", puts13)
	}

	// 2. Multi-node concurrent ETag change between HEAD and DELETE -> S3 returns 412
	// PreconditionFailed -> DeleteIfOlderThan returns (false, nil) and retains the blob!
	gcNow := base.Add(10 * 24 * time.Hour)
	now = gcNow
	objKey := store.objectKey(key)

	// Simulate another node concurrently re-PUTting the object (changing its ETag)
	// immediately after Node A's HEAD in DeleteIfOlderThan completes.
	mutated := false
	fake.mu.Lock()
	fake.onHead = func(k string) {
		if k == objKey && !mutated {
			mutated = true
			fake.mu.Lock()
			if obj, ok := fake.objects[k]; ok {
				obj.etag = "concurrently-refreshed-etag-v2"
				obj.modTime = gcNow
				fake.objects[k] = obj
			}
			fake.mu.Unlock()
		}
	}
	fake.mu.Unlock()

	res, err := MarkAndSweep(ctx, store, map[string]struct{}{}, gcNow, DefaultGCGracePeriod)
	if err != nil {
		t.Fatalf("MarkAndSweep with 412 race: %v", err)
	}
	if res.Deleted != 0 || res.GraceRetained != 1 {
		t.Fatalf("expected 412 skip -> Deleted=0 GraceRetained=1, got %+v", res)
	}
	fake.mu.Lock()
	gotIfMatch := fake.lastDelMatch
	fake.mu.Unlock()
	if gotIfMatch == "" {
		t.Fatal("expected DeleteIfOlderThan to send non-empty If-Match header")
	}
	if !fake.hasObject(objKey) {
		t.Fatal("blob was deleted despite 412 PreconditionFailed ETag mismatch!")
	}

	// 3. Without concurrent modification, conditional DeleteIfOlderThan succeeds with matching If-Match.
	fake.mu.Lock()
	fake.onHead = nil
	fake.mu.Unlock()
	later := gcNow.Add(10 * 24 * time.Hour)
	now = later
	resDel, err := MarkAndSweep(ctx, store, map[string]struct{}{}, later, DefaultGCGracePeriod)
	if err != nil {
		t.Fatalf("MarkAndSweep clean delete: %v", err)
	}
	if resDel.Deleted != 1 || fake.hasObject(objKey) {
		t.Fatalf("expected conditional delete to succeed on matching ETag, res=%+v exists=%v", resDel, fake.hasObject(objKey))
	}
}
