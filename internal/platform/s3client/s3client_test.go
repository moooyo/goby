package s3client

import (
	"bytes"
	"context"
	"crypto/sha256"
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
	"testing"
	"time"
)

func TestSigV4CanonicalSigningVector(t *testing.T) {
	// Validates deterministic AWS SigV4 signing output (Credential scope,
	// SignedHeaders ordering, and HMAC-SHA256 signature stability).
	fixedTime := time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC)
	c, err := New(Config{
		Endpoint:        "https://s3.amazonaws.com",
		Region:          "us-east-1",
		Bucket:          "examplebucket",
		AccessKeyID:     "AKIAIOSFODNN7EXAMPLE",
		SecretAccessKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
		UsePathStyle:    false,
		Now:             func() time.Time { return fixedTime },
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	reqURL, host := c.objectURL("test.txt", nil)
	if host != "examplebucket.s3.amazonaws.com" {
		t.Fatalf("unexpected virtual host %q", host)
	}
	req, err := http.NewRequest(http.MethodGet, reqURL, nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Host = host
	req.Header.Set("Range", "bytes=0-9")
	c.signRequest(req, emptyPayloadSHA256Hex)

	auth := req.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request, SignedHeaders=host;range;x-amz-content-sha256;x-amz-date, Signature=") {
		t.Fatalf("unexpected Authorization header: %s", auth)
	}
	// Official AWS S3 SigV4 GET Object test vector signature.
	const wantSig = "f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41"
	if !strings.HasSuffix(auth, "Signature="+wantSig) {
		t.Fatalf("SigV4 signature mismatch:\n got: %s\nwant suffix: Signature=%s", auth, wantSig)
	}
}

type fakeS3Server struct {
	mu      sync.Mutex
	objects map[string]fakeS3Object
	pageCap int
}

type fakeS3Object struct {
	data    []byte
	modTime time.Time
	etag    string
}

func newFakeS3Server(pageCap int) *httptest.Server {
	s := &fakeS3Server{
		objects: make(map[string]fakeS3Object),
		pageCap: pageCap,
	}
	return httptest.NewServer(http.HandlerFunc(s.serveHTTP))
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
		s.handleList(w, r)
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	switch r.Method {
	case http.MethodPut:
		raw, _ := io.ReadAll(r.Body)
		sum := sha256.Sum256(raw)
		etag := hex.EncodeToString(sum[:16])
		s.objects[key] = fakeS3Object{data: raw, modTime: time.Now().UTC().Truncate(time.Second), etag: etag}
		w.Header().Set("ETag", `"`+etag+`"`)
		w.WriteHeader(http.StatusOK)
	case http.MethodHead:
		obj, ok := s.objects[key]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(obj.data)))
		w.Header().Set("Last-Modified", obj.modTime.Format(http.TimeFormat))
		w.Header().Set("ETag", `"`+obj.etag+`"`)
		w.WriteHeader(http.StatusOK)
	case http.MethodGet:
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

func TestClientCRUDAndPaginatedListV2(t *testing.T) {
	srv := newFakeS3Server(2)
	defer srv.Close()

	c, err := New(Config{
		Endpoint:        srv.URL,
		Bucket:          "goby-test",
		AccessKeyID:     "minioadmin",
		SecretAccessKey: "minioadmin",
		UsePathStyle:    true,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx := context.Background()

	// Missing object -> ErrNotFound
	if _, _, err := c.GetObject(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
	if _, err := c.HeadObject(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected HeadObject ErrNotFound, got %v", err)
	}

	// Put 5 objects across 3 pages (pageCap=2).
	for _, k := range []string{"seg/a1", "seg/a2", "seg/a3", "seg/a4", "other/b1"} {
		payload := []byte("payload-" + k)
		sum := sha256.Sum256(payload)
		if err := c.PutObject(ctx, k, bytes.NewReader(payload), int64(len(payload)), "application/octet-stream", hex.EncodeToString(sum[:])); err != nil {
			t.Fatalf("PutObject %s: %v", k, err)
		}
	}

	// Head & Get
	info, err := c.HeadObject(ctx, "seg/a3")
	if err != nil || info.Size != int64(len("payload-seg/a3")) {
		t.Fatalf("HeadObject: info=%+v err=%v", info, err)
	}
	rc, size, err := c.GetObject(ctx, "seg/a3")
	if err != nil {
		t.Fatalf("GetObject: %v", err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if size != int64(len(got)) || string(got) != "payload-seg/a3" {
		t.Fatalf("unexpected GetObject: size=%d body=%q", size, string(got))
	}

	// Paginated ListObjectsV2 under "seg/"
	var listed []string
	if err := c.ListObjectsV2(ctx, "seg/", func(obj ObjectInfo) error {
		listed = append(listed, obj.Key)
		return nil
	}); err != nil {
		t.Fatalf("ListObjectsV2: %v", err)
	}
	if strings.Join(listed, ",") != "seg/a1,seg/a2,seg/a3,seg/a4" {
		t.Fatalf("unexpected ListObjectsV2 keys: %v", listed)
	}

	// Delete & verify gone
	if err := c.DeleteObject(ctx, "seg/a3"); err != nil {
		t.Fatalf("DeleteObject: %v", err)
	}
	if _, err := c.HeadObject(ctx, "seg/a3"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound after delete, got %v", err)
	}
}
