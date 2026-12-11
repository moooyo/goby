package s3client

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/s3/transfermanager"
)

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
		data := obj.data
		status := http.StatusOK
		if rng := r.Header.Get("Range"); strings.HasPrefix(rng, "bytes=") {
			spec := strings.TrimPrefix(rng, "bytes=")
			startStr, endStr, ok := strings.Cut(spec, "-")
			if ok {
				start, _ := strconv.Atoi(startStr)
				end := len(data) - 1
				if endStr != "" {
					end, _ = strconv.Atoi(endStr)
				}
				if start >= 0 && start < len(data) && end >= start {
					if end >= len(data) {
						end = len(data) - 1
					}
					data = data[start : end+1]
					status = http.StatusPartialContent
				}
			}
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.Header().Set("ETag", `"`+obj.etag+`"`)
		w.WriteHeader(status)
		_, _ = w.Write(data)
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

func TestClientCRUDRangeAndPaginatedListV2(t *testing.T) {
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

	// Head, Get, and GetObjectRange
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

	rangeRC, rangeSize, err := c.GetObjectRange(ctx, "seg/a3", 8, 13)
	if err != nil {
		t.Fatalf("GetObjectRange: %v", err)
	}
	gotRange, _ := io.ReadAll(rangeRC)
	_ = rangeRC.Close()
	if rangeSize != 6 || string(gotRange) != "seg/a3" {
		t.Fatalf("unexpected GetObjectRange: size=%d body=%q", rangeSize, string(gotRange))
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

func TestStreamingGetObjectSurvivesPastHeaderTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "no flusher", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("chunk-1:"))
		flusher.Flush()

		// Sleep longer than ResponseHeaderTimeout (80ms); streaming body must NOT be killed.
		select {
		case <-r.Context().Done():
			return
		case <-time.After(220 * time.Millisecond):
		}
		_, _ = w.Write([]byte("chunk-2-after-header-timeout"))
		flusher.Flush()
	}))
	defer srv.Close()

	c, err := New(Config{
		Endpoint:        srv.URL,
		Bucket:          "goby-stream",
		AccessKeyID:     "minioadmin",
		SecretAccessKey: "minioadmin",
		UsePathStyle:    true,
		Timeout:         80 * time.Millisecond, // ResponseHeaderTimeout only; http.Client.Timeout == 0
		MaxRetries:      -1,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if c.httpClient.Timeout != 0 {
		t.Fatalf("expected httpClient.Timeout == 0 for streaming reads, got %v", c.httpClient.Timeout)
	}

	rc, _, err := c.GetObject(context.Background(), "video/big.mp4")
	if err != nil {
		t.Fatalf("GetObject: %v", err)
	}
	defer func() { _ = rc.Close() }()

	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("ReadAll streaming body past header timeout failed: %v", err)
	}
	if string(got) != "chunk-1:chunk-2-after-header-timeout" {
		t.Fatalf("unexpected streaming body: %q", string(got))
	}
}

func TestRetryOnTransient429And503Recovery(t *testing.T) {
	var attempts atomic.Int32
	var lastPutBody atomic.Value

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		if r.Method == http.MethodPut {
			raw, _ := io.ReadAll(r.Body)
			if n <= 2 {
				if n == 1 {
					http.Error(w, "slow down", http.StatusTooManyRequests)
				} else {
					http.Error(w, "unavailable", http.StatusServiceUnavailable)
				}
				return
			}
			lastPutBody.Store(string(raw))
			w.WriteHeader(http.StatusOK)
			return
		}
		if n <= 2 {
			if n == 1 {
				http.Error(w, "rate limited", http.StatusTooManyRequests)
			} else {
				http.Error(w, "bad gateway", http.StatusBadGateway)
			}
			return
		}
		switch r.Method {
		case http.MethodGet:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("recovered-payload"))
		case http.MethodHead:
			w.Header().Set("Content-Length", "17")
			w.WriteHeader(http.StatusOK)
		case http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer srv.Close()

	c, err := New(Config{
		Endpoint:        srv.URL,
		Bucket:          "retry-bucket",
		AccessKeyID:     "ak",
		SecretAccessKey: "sk",
		UsePathStyle:    true,
		MaxRetries:      3,
		RetryBaseDelay:  5 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx := context.Background()

	// 1) GetObject retries 429 -> 502 -> 200.
	attempts.Store(0)
	rc, _, err := c.GetObject(ctx, "seg/0.m4s")
	if err != nil {
		t.Fatalf("GetObject retry failed: %v", err)
	}
	body, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(body) != "recovered-payload" || attempts.Load() != 3 {
		t.Fatalf("GetObject retry: body=%q attempts=%d", string(body), attempts.Load())
	}

	// 2) HeadObject retries 429 -> 502 -> 200.
	attempts.Store(0)
	info, err := c.HeadObject(ctx, "seg/0.m4s")
	if err != nil || info.Size != 17 || attempts.Load() != 3 {
		t.Fatalf("HeadObject retry: info=%+v attempts=%d err=%v", info, attempts.Load(), err)
	}

	// 3) DeleteObject retries 429 -> 502 -> 204.
	attempts.Store(0)
	if err := c.DeleteObject(ctx, "seg/0.m4s"); err != nil || attempts.Load() != 3 {
		t.Fatalf("DeleteObject retry: attempts=%d err=%v", attempts.Load(), err)
	}

	// 4) Seekable PutObject rewinds body across 429 -> 503 -> 200.
	attempts.Store(0)
	payload := []byte("seekable-segment-bytes")
	sum := sha256.Sum256(payload)
	if err := c.PutObject(ctx, "seg/1.m4s", bytes.NewReader(payload), int64(len(payload)), "application/octet-stream", hex.EncodeToString(sum[:])); err != nil {
		t.Fatalf("PutObject seekable retry failed: %v", err)
	}
	if attempts.Load() != 3 || lastPutBody.Load().(string) != string(payload) {
		t.Fatalf("PutObject retry: attempts=%d got=%q", attempts.Load(), lastPutBody.Load())
	}

	// 5) Non-seekable PutObject also recovers seamlessly via transfermanager.Client part buffering.
	attempts.Store(0)
	nonSeekable := io.NopCloser(bytes.NewReader(payload))
	if err := c.PutObject(ctx, "seg/2.m4s", nonSeekable, int64(len(payload)), "application/octet-stream", hex.EncodeToString(sum[:])); err != nil {
		t.Fatalf("PutObject non-seekable retry failed: %v", err)
	}
	if attempts.Load() != 3 || lastPutBody.Load().(string) != string(payload) {
		t.Fatalf("non-seekable PutObject retry: attempts=%d got=%q", attempts.Load(), lastPutBody.Load())
	}
}

func TestDeleteObjectsBatchContentMD5AndChunking(t *testing.T) {
	var mu sync.Mutex
	var batchSizes []int
	deleted := make(map[string]struct{})
	var returnPartialErr atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !r.URL.Query().Has("delete") {
			http.Error(w, "expected POST ?delete", http.StatusBadRequest)
			return
		}
		auth := r.Header.Get("Authorization")
		if !strings.Contains(auth, "content-md5") {
			http.Error(w, "content-md5 missing from SignedHeaders: "+auth, http.StatusForbidden)
			return
		}
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "read body failed", http.StatusBadRequest)
			return
		}
		md5Sum := md5.Sum(raw)
		wantMD5 := base64.StdEncoding.EncodeToString(md5Sum[:])
		if gotMD5 := r.Header.Get("Content-MD5"); gotMD5 != wantMD5 {
			http.Error(w, fmt.Sprintf("Content-MD5 mismatch: got %q want %q", gotMD5, wantMD5), http.StatusBadRequest)
			return
		}

		var req struct {
			Quiet   bool `xml:"Quiet"`
			Objects []struct {
				Key string `xml:"Key"`
			} `xml:"Object"`
		}
		if err := xml.Unmarshal(raw, &req); err != nil {
			http.Error(w, "invalid delete xml: "+err.Error(), http.StatusBadRequest)
			return
		}
		if !req.Quiet {
			http.Error(w, "expected Quiet=true", http.StatusBadRequest)
			return
		}

		mu.Lock()
		batchSizes = append(batchSizes, len(req.Objects))
		for _, obj := range req.Objects {
			deleted[obj.Key] = struct{}{}
		}
		mu.Unlock()

		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusOK)
		if returnPartialErr.Load() {
			_, _ = w.Write([]byte(`<DeleteResult><Error><Key>protected/key</Key><Code>AccessDenied</Code><Message>denied</Message></Error></DeleteResult>`))
			return
		}
		_, _ = w.Write([]byte(`<DeleteResult></DeleteResult>`))
	}))
	defer srv.Close()

	c, err := New(Config{
		Endpoint:        srv.URL,
		Bucket:          "batch-bucket",
		AccessKeyID:     "ak",
		SecretAccessKey: "sk",
		UsePathStyle:    true,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	keys := make([]string, 2050)
	for i := range keys {
		keys[i] = fmt.Sprintf("/segments/a1/r1/seg_%04d.m4s", i)
	}
	if err := c.DeleteObjects(context.Background(), keys); err != nil {
		t.Fatalf("DeleteObjects: %v", err)
	}

	mu.Lock()
	gotSizes := append([]int(nil), batchSizes...)
	gotDeleted := len(deleted)
	mu.Unlock()

	if len(gotSizes) != 3 || gotSizes[0] != 1000 || gotSizes[1] != 1000 || gotSizes[2] != 50 {
		t.Fatalf("batchSizes = %v, want [1000 1000 50]", gotSizes)
	}
	if gotDeleted != 2050 {
		t.Fatalf("deleted count = %d, want 2050", gotDeleted)
	}

	// Partial DeleteResult error must surface as an error.
	returnPartialErr.Store(true)
	if err := c.DeleteObjects(context.Background(), []string{"protected/key"}); err == nil || !strings.Contains(err.Error(), "AccessDenied") {
		t.Fatalf("expected AccessDenied error from DeleteResult, got %v", err)
	}
}

func TestListObjectsV2EncodingTypeURL(t *testing.T) {
	wantKeys := []string{
		"media/movie 1/cut+final&hdr%10.m4s",
		"media/ctrl\x01char/seg 2.m4s",
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("encoding-type") != "url" {
			http.Error(w, "missing encoding-type=url", http.StatusBadRequest)
			return
		}
		type contentXML struct {
			Key          string `xml:"Key"`
			LastModified string `xml:"LastModified"`
			ETag         string `xml:"ETag"`
			Size         int64  `xml:"Size"`
		}
		type respXML struct {
			XMLName      xml.Name     `xml:"ListBucketResult"`
			EncodingType string       `xml:"EncodingType"`
			IsTruncated  bool         `xml:"IsTruncated"`
			Contents     []contentXML `xml:"Contents"`
		}
		out := respXML{
			EncodingType: "url",
			IsTruncated:  false,
		}
		for _, k := range wantKeys {
			out.Contents = append(out.Contents, contentXML{
				Key:          url.QueryEscape(k),
				LastModified: "2026-01-01T00:00:00Z",
				ETag:         `"abc"`,
				Size:         123,
			})
		}
		raw, _ := xml.Marshal(out)
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(raw)
	}))
	defer srv.Close()

	c, err := New(Config{
		Endpoint:        srv.URL,
		Bucket:          "url-enc-bucket",
		AccessKeyID:     "ak",
		SecretAccessKey: "sk",
		UsePathStyle:    true,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	var got []string
	if err := c.ListObjectsV2(context.Background(), "media/", func(obj ObjectInfo) error {
		got = append(got, obj.Key)
		return nil
	}); err != nil {
		t.Fatalf("ListObjectsV2: %v", err)
	}
	if len(got) != len(wantKeys) {
		t.Fatalf("got %d keys, want %d: %q", len(got), len(wantKeys), got)
	}
	for i := range wantKeys {
		if got[i] != wantKeys[i] {
			t.Fatalf("key[%d] = %q, want %q", i, got[i], wantKeys[i])
		}
	}
}

func TestSigV4SessionTokenHeaderAndSigning(t *testing.T) {
	token := "FwoGZXIvYXdzEBYaDExampleSessionToken12345"
	var gotToken, gotAuth string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotToken = r.Header.Get("X-Amz-Security-Token")
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Length", "2")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	c, err := New(Config{
		Endpoint:        srv.URL,
		Region:          "us-west-2",
		Bucket:          "goby-sts",
		AccessKeyID:     "ASIAIOSFODNN7EXAMPLE",
		SecretAccessKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
		SessionToken:    token,
		UsePathStyle:    true,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	rc, _, err := c.GetObject(context.Background(), "seg/0.m4s")
	if err != nil {
		t.Fatalf("GetObject: %v", err)
	}
	_ = rc.Close()

	if gotToken != token {
		t.Fatalf("X-Amz-Security-Token = %q, want %q", gotToken, token)
	}
	if !strings.Contains(gotAuth, "x-amz-security-token") {
		t.Fatalf("expected x-amz-security-token in SignedHeaders, got: %s", gotAuth)
	}
}

type captureRoundTripper struct {
	mu      sync.Mutex
	lastReq *http.Request
}

func (rt *captureRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	rt.mu.Lock()
	rt.lastReq = req.Clone(req.Context())
	rt.mu.Unlock()
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Length": []string{"0"}},
		Body:       io.NopCloser(bytes.NewReader(nil)),
		Request:    req,
	}, nil
}

func TestAddressingStyleAndConfigValidation(t *testing.T) {
	// Explicit VirtualHostStyle: true must NOT be overridden to path-style for R2/OSS/Spaces.
	vhRT := &captureRoundTripper{}
	cVH, err := New(Config{
		Endpoint:         "https://oss-cn-hangzhou.aliyuncs.com",
		Region:           "cn-hangzhou",
		Bucket:           "goby-media",
		AccessKeyID:      "ak",
		SecretAccessKey:  "sk",
		VirtualHostStyle: true,
		HTTPClient:       &http.Client{Transport: vhRT},
	})
	if err != nil {
		t.Fatalf("New VirtualHostStyle: %v", err)
	}
	if _, err := cVH.HeadObject(context.Background(), "segments/a1/0.m4s"); err != nil {
		t.Fatalf("HeadObject virtual-host: %v", err)
	}
	if gotHost := vhRT.lastReq.URL.Host; gotHost != "goby-media.oss-cn-hangzhou.aliyuncs.com" {
		t.Fatalf("virtual-host Host = %q, want goby-media.oss-cn-hangzhou.aliyuncs.com", gotHost)
	}
	if gotPath := vhRT.lastReq.URL.Path; gotPath != "/segments/a1/0.m4s" {
		t.Fatalf("virtual-host Path = %q, want /segments/a1/0.m4s", gotPath)
	}

	// Default on custom non-AWS endpoint when neither flag is set remains path-style.
	psRT := &captureRoundTripper{}
	cDefault, err := New(Config{
		Endpoint:        "http://minio:9000",
		Bucket:          "goby-media",
		AccessKeyID:     "ak",
		SecretAccessKey: "sk",
		HTTPClient:      &http.Client{Transport: psRT},
	})
	if err != nil {
		t.Fatalf("New default minio: %v", err)
	}
	if _, err := cDefault.HeadObject(context.Background(), "segments/a1/0.m4s"); err != nil {
		t.Fatalf("HeadObject path-style: %v", err)
	}
	if gotHost := psRT.lastReq.URL.Host; gotHost != "minio:9000" {
		t.Fatalf("path-style Host = %q, want minio:9000", gotHost)
	}
	if gotPath := psRT.lastReq.URL.Path; gotPath != "/goby-media/segments/a1/0.m4s" {
		t.Fatalf("path-style Path = %q, want /goby-media/segments/a1/0.m4s", gotPath)
	}

	// Omitting static keys falls back cleanly to default AWS credential chain (IAM/STS).
	if _, err := New(Config{
		Endpoint: "https://s3.us-east-1.amazonaws.com",
		Bucket:   "goby-iam-bucket",
	}); err != nil {
		t.Fatalf("New with IAM/default credentials failed: %v", err)
	}

	// Partial static keys must return ErrInvalidConfig.
	if _, err := New(Config{
		Endpoint:    "http://minio:9000",
		Bucket:      "b",
		AccessKeyID: "only-ak",
	}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig for partial credentials, got %v", err)
	}

	// Mutually exclusive flags must return ErrInvalidConfig.
	if _, err := New(Config{
		Endpoint:         "https://r2.example.com",
		Bucket:           "b",
		AccessKeyID:      "ak",
		SecretAccessKey:  "sk",
		UsePathStyle:     true,
		VirtualHostStyle: true,
	}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig when both addressing styles set, got %v", err)
	}
}

func TestPutObjectMultipartUploadAndHeaders(t *testing.T) {
	var mu sync.Mutex
	var createdContentType string
	var gotChecksumHeader string
	parts := make(map[int][]byte)
	var completed bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch {
		case r.Method == http.MethodPost && q.Has("uploads"):
			mu.Lock()
			createdContentType = r.Header.Get("Content-Type")
			gotChecksumHeader = r.Header.Get("x-amz-sdk-checksum-algorithm")
			mu.Unlock()
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`<InitiateMultipartUploadResult><Bucket>mpu-bucket</Bucket><Key>big/video.m4s</Key><UploadId>upload-123</UploadId></InitiateMultipartUploadResult>`))
		case r.Method == http.MethodPut && q.Get("uploadId") == "upload-123":
			partNum, err := strconv.Atoi(q.Get("partNumber"))
			if err != nil {
				http.Error(w, "bad partNumber", http.StatusBadRequest)
				return
			}
			raw, _ := io.ReadAll(r.Body)
			sum := sha256.Sum256(raw)
			etag := hex.EncodeToString(sum[:16])
			mu.Lock()
			parts[partNum] = raw
			mu.Unlock()
			w.Header().Set("ETag", `"`+etag+`"`)
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && q.Get("uploadId") == "upload-123":
			_, _ = io.ReadAll(r.Body)
			mu.Lock()
			completed = true
			mu.Unlock()
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`<CompleteMultipartUploadResult><Location>http://example/mpu-bucket/big/video.m4s</Location><Bucket>mpu-bucket</Bucket><Key>big/video.m4s</Key><ETag>"final-etag"</ETag></CompleteMultipartUploadResult>`))
		default:
			http.Error(w, "unexpected request: "+r.Method+" "+r.URL.String(), http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	c, err := New(Config{
		Endpoint:        srv.URL,
		Bucket:          "mpu-bucket",
		AccessKeyID:     "ak",
		SecretAccessKey: "sk",
		UsePathStyle:    true,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	c.transfer = transfermanager.New(c.s3Client, func(o *transfermanager.Options) {
		o.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
		o.MultipartUploadThreshold = 64
		o.PartSizeBytes = 32
	})

	payload := bytes.Repeat([]byte("0123456789abcdef"), 7) // 112 bytes -> 4 parts (32, 32, 32, 16)
	nonSeekable := io.NopCloser(bytes.NewReader(payload))
	if err := c.PutObject(context.Background(), "big/video.m4s", nonSeekable, int64(len(payload)), "video/mp4", ""); err != nil {
		t.Fatalf("PutObject multipart: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if !completed {
		t.Fatalf("expected CompleteMultipartUpload to be called")
	}
	if createdContentType != "video/mp4" {
		t.Fatalf("Content-Type = %q, want video/mp4", createdContentType)
	}
	if gotChecksumHeader != "" {
		t.Fatalf("expected empty x-amz-sdk-checksum-algorithm with WhenRequired, got %q", gotChecksumHeader)
	}
	if len(parts) != 4 {
		t.Fatalf("uploaded %d parts, want 4", len(parts))
	}
	var assembled []byte
	for i := 1; i <= len(parts); i++ {
		assembled = append(assembled, parts[i]...)
	}
	if !bytes.Equal(assembled, payload) {
		t.Fatalf("reassembled multipart body mismatch: got %d bytes, want %d", len(assembled), len(payload))
	}
}
