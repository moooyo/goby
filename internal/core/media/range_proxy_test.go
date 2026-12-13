package media

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/moooyo/goby/internal/platform/storage"
)

func TestLoopbackRangeProxy_HeadRangeAuthAndClose(t *testing.T) {
	t.Parallel()

	payload := bytes.Repeat([]byte("ABCDEFGHIJKLMNOPQRSTUVWXYZ012345"), 64) // 2048 bytes
	mem, err := storage.NewMemoryBackendFromMap(map[string][]byte{
		"movies/remote.mkv": payload,
	})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	defer func() { _ = mem.Close() }()

	ctx := context.Background()
	rangeURL, size, closeFn, err := OpenRangeProxy(ctx, mem, "movies/remote.mkv")
	if err != nil {
		t.Fatalf("OpenRangeProxy: %v", err)
	}
	if size != int64(len(payload)) {
		t.Fatalf("size = %d, want %d", size, len(payload))
	}

	u, err := url.Parse(rangeURL)
	if err != nil {
		t.Fatalf("parse rangeURL %q: %v", rangeURL, err)
	}
	if u.Hostname() != "127.0.0.1" {
		t.Fatalf("proxy host = %q, want 127.0.0.1", u.Hostname())
	}
	if !strings.HasPrefix(u.Path, "/range/") || len(strings.TrimPrefix(u.Path, "/range/")) != 64 {
		t.Fatalf("unexpected token path %q", u.Path)
	}

	client := &http.Client{}

	// 1. HEAD returns authoritative Content-Length and Accept-Ranges: bytes.
	headReq, _ := http.NewRequestWithContext(ctx, http.MethodHead, rangeURL, nil)
	headResp, err := client.Do(headReq)
	if err != nil {
		t.Fatalf("HEAD: %v", err)
	}
	_ = headResp.Body.Close()
	if headResp.StatusCode != http.StatusOK {
		t.Fatalf("HEAD status = %d, want 200", headResp.StatusCode)
	}
	if headResp.ContentLength != int64(len(payload)) {
		t.Fatalf("HEAD Content-Length = %d, want %d", headResp.ContentLength, len(payload))
	}
	if headResp.Header.Get("Accept-Ranges") != "bytes" {
		t.Fatalf("HEAD Accept-Ranges = %q, want bytes", headResp.Header.Get("Accept-Ranges"))
	}

	// 2. Bounded 206 Range GET.
	getReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, rangeURL, nil)
	getReq.Header.Set("Range", "bytes=100-227")
	getResp, err := client.Do(getReq)
	if err != nil {
		t.Fatalf("GET Range: %v", err)
	}
	body, err := io.ReadAll(getResp.Body)
	_ = getResp.Body.Close()
	if err != nil {
		t.Fatalf("read Range body: %v", err)
	}
	if getResp.StatusCode != http.StatusPartialContent {
		t.Fatalf("GET Range status = %d, want 206", getResp.StatusCode)
	}
	if getResp.Header.Get("Content-Range") != "bytes 100-227/2048" {
		t.Fatalf("Content-Range = %q, want bytes 100-227/2048", getResp.Header.Get("Content-Range"))
	}
	if !bytes.Equal(body, payload[100:228]) {
		t.Fatalf("Range body mismatch")
	}

	// 3. Suffix range GET (bytes=-32).
	sufReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, rangeURL, nil)
	sufReq.Header.Set("Range", "bytes=-32")
	sufResp, err := client.Do(sufReq)
	if err != nil {
		t.Fatalf("GET suffix Range: %v", err)
	}
	sufBody, _ := io.ReadAll(sufResp.Body)
	_ = sufResp.Body.Close()
	if sufResp.StatusCode != http.StatusPartialContent || !bytes.Equal(sufBody, payload[len(payload)-32:]) {
		t.Fatalf("suffix Range status=%d len=%d", sufResp.StatusCode, len(sufBody))
	}

	// 4. Out-of-bounds range -> 416.
	oobReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, rangeURL, nil)
	oobReq.Header.Set("Range", "bytes=5000-5010")
	oobResp, err := client.Do(oobReq)
	if err != nil {
		t.Fatalf("GET OOB Range: %v", err)
	}
	_ = oobResp.Body.Close()
	if oobResp.StatusCode != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("OOB status = %d, want 416", oobResp.StatusCode)
	}

	// 5. Invalid token -> 403 Forbidden; unrelated path -> 404 Not Found.
	badTokenURL := "http://" + u.Host + "/range/" + strings.Repeat("0", 64)
	badResp, err := client.Get(badTokenURL)
	if err != nil {
		t.Fatalf("GET invalid token: %v", err)
	}
	_ = badResp.Body.Close()
	if badResp.StatusCode != http.StatusForbidden {
		t.Fatalf("invalid token status = %d, want 403", badResp.StatusCode)
	}

	otherResp, err := client.Get("http://" + u.Host + "/other")
	if err != nil {
		t.Fatalf("GET /other: %v", err)
	}
	_ = otherResp.Body.Close()
	if otherResp.StatusCode != http.StatusNotFound {
		t.Fatalf("unrelated path status = %d, want 404", otherResp.StatusCode)
	}

	// 6. Close shuts down listener cleanly and rejects subsequent requests.
	closeFn()
	closeFn() // idempotent

	freshClient := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	if resp, err := freshClient.Get(rangeURL); err == nil {
		_ = resp.Body.Close()
		t.Fatalf("expected connection error after closeFn(), got HTTP %d", resp.StatusCode)
	}

	// 7. Missing file returns storage.ErrNotFound immediately.
	if _, _, _, err := OpenRangeProxy(ctx, mem, "movies/missing.mkv"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("OpenRangeProxy(missing) err = %v, want storage.ErrNotFound", err)
	}
}
