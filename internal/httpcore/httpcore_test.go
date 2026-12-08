package httpcore

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestNextRequestIDFormatUniquenessAndConcurrency(t *testing.T) {
	const goroutines = 8
	const perGoroutine = 320 // Exceeds one 4096-byte pool buffer (256 IDs).

	results := make(chan string, goroutines*perGoroutine)
	var wg sync.WaitGroup
	for range goroutines {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range perGoroutine {
				results <- NextRequestID()
			}
		}()
	}
	wg.Wait()
	close(results)

	seen := make(map[string]struct{}, goroutines*perGoroutine)
	for id := range results {
		if len(id) != 32 {
			t.Fatalf("request ID length = %d (%q), want 32", len(id), id)
		}
		if id != strings.ToLower(id) {
			t.Fatalf("request ID %q is not lowercase hex", id)
		}
		if _, err := hex.DecodeString(id); err != nil {
			t.Fatalf("request ID %q is not valid hex: %v", id, err)
		}
		if _, dup := seen[id]; dup {
			t.Fatalf("duplicate request ID generated: %q", id)
		}
		seen[id] = struct{}{}
	}
	if len(seen) != goroutines*perGoroutine {
		t.Fatalf("unique IDs = %d, want %d", len(seen), goroutines*perGoroutine)
	}
}

func TestApplyEmbyCORS(t *testing.T) {
	t.Run("non-emby paths pass through untouched", func(t *testing.T) {
		for _, path := range []string{"/", "/admin/v1/users", "/emby-other/Items", "/api/emby/Items"} {
			req := httptest.NewRequest(http.MethodOptions, path, nil)
			req.Header.Set("Origin", "https://client.example")
			rec := httptest.NewRecorder()
			if handled := ApplyEmbyCORS(rec, req); handled {
				t.Fatalf("path %q was handled by Emby CORS", path)
			}
			if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
				t.Fatalf("path %q set Access-Control-Allow-Origin=%q", path, got)
			}
			if got := rec.Header().Get("Access-Control-Allow-Private-Network"); got != "" {
				t.Fatalf("path %q set Access-Control-Allow-Private-Network=%q", path, got)
			}
		}
	})

	t.Run("preflight with valid origin", func(t *testing.T) {
		for _, path := range []string{"/emby", "/emby/Items"} {
			req := httptest.NewRequest(http.MethodOptions, path, nil)
			req.Header.Set("Origin", "https://client.example:8443")
			rec := httptest.NewRecorder()
			if handled := ApplyEmbyCORS(rec, req); !handled {
				t.Fatalf("preflight %q was not handled", path)
			}
			if rec.Code != http.StatusOK || rec.Body.Len() != 0 {
				t.Fatalf("preflight %q = %d %q, want 200 empty", path, rec.Code, rec.Body.String())
			}
			wantHeaders := map[string]string{
				"Vary":                                 "Origin",
				"Access-Control-Allow-Origin":          "https://client.example:8443",
				"Access-Control-Allow-Credentials":     "true",
				"Access-Control-Allow-Headers":         EmbyAllowHeaders,
				"Access-Control-Allow-Methods":         "GET, HEAD, POST, PUT, DELETE, PATCH, OPTIONS",
				"Access-Control-Allow-Private-Network": "true",
				"Content-Type":                         "text/plain",
				"Content-Length":                       "0",
			}
			for name, want := range wantHeaders {
				if got := rec.Header().Get(name); got != want {
					t.Errorf("%s %s = %q, want %q", path, name, got, want)
				}
			}
		}
	})

	t.Run("missing origin uses wildcard without credentials", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/emby/System/Ping", nil)
		rec := httptest.NewRecorder()
		if handled := ApplyEmbyCORS(rec, req); handled {
			t.Fatal("GET request should not be terminated by CORS")
		}
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "*" {
			t.Fatalf("Access-Control-Allow-Origin = %q, want *", got)
		}
		if got := rec.Header().Get("Access-Control-Allow-Credentials"); got != "" {
			t.Fatalf("wildcard origin unexpectedly set credentials header %q", got)
		}
		if got := rec.Header().Get("Access-Control-Allow-Private-Network"); got != "true" {
			t.Fatalf("Access-Control-Allow-Private-Network = %q, want true", got)
		}
		if got := rec.Header().Get("Vary"); got != "" {
			t.Fatalf("missing origin unexpectedly set Vary=%q", got)
		}
	})

	t.Run("null origin and loopback origins are accepted", func(t *testing.T) {
		for _, origin := range []string{"null", "http://127.0.0.1:8096", "https://app.example"} {
			if !ValidOrigin(origin) {
				t.Fatalf("ValidOrigin(%q) = false, want true", origin)
			}
			req := httptest.NewRequest(http.MethodGet, "/emby/System/Ping", nil)
			req.Header.Set("Origin", origin)
			rec := httptest.NewRecorder()
			if handled := ApplyEmbyCORS(rec, req); handled {
				t.Fatalf("GET with origin %q should pass through", origin)
			}
			if got := rec.Header().Get("Access-Control-Allow-Origin"); got != origin {
				t.Fatalf("origin %q: Access-Control-Allow-Origin = %q", origin, got)
			}
			if got := rec.Header().Get("Access-Control-Allow-Credentials"); got != "true" {
				t.Fatalf("origin %q: Access-Control-Allow-Credentials = %q", origin, got)
			}
		}
	})

	t.Run("invalid origins rejected on preflight and ignored on non-preflight", func(t *testing.T) {
		invalidOrigins := []string{
			"https://client.example/path",
			"https://user:pass@client.example",
			"https://client.example?query=1",
			"https://client.example#frag",
			"ftp://client.example",
			"javascript:alert(1)",
			"https://",
		}
		for _, origin := range invalidOrigins {
			if ValidOrigin(origin) {
				t.Fatalf("ValidOrigin(%q) = true, want false", origin)
			}
			preflight := httptest.NewRequest(http.MethodOptions, "/emby/Items", nil)
			preflight.Header.Set("Origin", origin)
			rec := httptest.NewRecorder()
			if handled := ApplyEmbyCORS(rec, preflight); !handled {
				t.Fatalf("invalid preflight origin %q was not rejected", origin)
			}
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("invalid preflight origin %q status = %d, want 400", origin, rec.Code)
			}
			if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
				t.Fatalf("invalid preflight origin %q leaked ACAO=%q", origin, got)
			}
			var body struct {
				ResponseStatus struct {
					ErrorCode string `json:"ErrorCode"`
					Message   string `json:"Message"`
				} `json:"ResponseStatus"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("invalid preflight JSON decode failed for %q: %v", origin, err)
			}
			if body.ResponseStatus.ErrorCode != "invalid_origin" {
				t.Fatalf("invalid preflight ErrorCode = %q, want invalid_origin", body.ResponseStatus.ErrorCode)
			}

			getReq := httptest.NewRequest(http.MethodGet, "/emby/Items", nil)
			getReq.Header.Set("Origin", origin)
			getRec := httptest.NewRecorder()
			if handled := ApplyEmbyCORS(getRec, getReq); handled {
				t.Fatalf("invalid GET origin %q should pass through without CORS headers", origin)
			}
			if got := getRec.Header().Get("Access-Control-Allow-Origin"); got != "" {
				t.Fatalf("invalid GET origin %q leaked ACAO=%q", origin, got)
			}
		}
	})
}

type testLockedBody struct {
	entered   chan struct{}
	enterOnce sync.Once
	released  chan struct{}
	closeOnce sync.Once
	closed    atomic.Bool
	mu        sync.Mutex
	deadline  time.Time
	changed   chan struct{}
}

func newTestLockedBody() *testLockedBody {
	return &testLockedBody{
		entered:  make(chan struct{}),
		released: make(chan struct{}),
		changed:  make(chan struct{}),
	}
}

func (b *testLockedBody) setDeadline(d time.Time) {
	b.mu.Lock()
	b.deadline = d
	close(b.changed)
	b.changed = make(chan struct{})
	b.mu.Unlock()
}

func (b *testLockedBody) Read([]byte) (int, error) {
	b.enterOnce.Do(func() { close(b.entered) })
	for {
		b.mu.Lock()
		d := b.deadline
		ch := b.changed
		b.mu.Unlock()
		var timer *time.Timer
		var expired <-chan time.Time
		if !d.IsZero() {
			wait := time.Until(d)
			if wait <= 0 {
				return 0, os.ErrDeadlineExceeded
			}
			timer = time.NewTimer(wait)
			expired = timer.C
		}
		select {
		case <-b.released:
			if timer != nil {
				timer.Stop()
			}
			return 0, io.ErrClosedPipe
		case <-ch:
			if timer != nil {
				timer.Stop()
			}
		case <-expired:
			return 0, os.ErrDeadlineExceeded
		}
	}
}

func (b *testLockedBody) Close() error {
	b.closed.Store(true)
	b.closeOnce.Do(func() { close(b.released) })
	return nil
}

type testDeadlineResponse struct {
	*httptest.ResponseRecorder
	body             *testLockedBody
	mu               sync.Mutex
	readDeadlines    []time.Time
	lastReadDeadline time.Time
	fullDuplexCalled bool
	flushed          bool
}

func (r *testDeadlineResponse) SetReadDeadline(d time.Time) error {
	r.mu.Lock()
	r.readDeadlines = append(r.readDeadlines, d)
	r.lastReadDeadline = d
	r.mu.Unlock()
	if r.body != nil {
		r.body.setDeadline(d)
	}
	return nil
}

func (r *testDeadlineResponse) EnableFullDuplex() error {
	r.mu.Lock()
	r.fullDuplexCalled = true
	r.mu.Unlock()
	return nil
}

func (r *testDeadlineResponse) FlushError() error {
	r.mu.Lock()
	r.flushed = true
	r.mu.Unlock()
	r.ResponseRecorder.Flush()
	return nil
}

func TestWithBoundedRequestBodiesLazyDeadlineAndEOFRetirement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const lifetime = time.Second
		rec := &testDeadlineResponse{ResponseRecorder: httptest.NewRecorder()}
		req := httptest.NewRequest(http.MethodPost, "/api/submit", strings.NewReader(`{"ok":true}`))

		handler := WithBoundedRequestBodies(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			time.Sleep(2 * lifetime)
			rec.mu.Lock()
			premature := len(rec.readDeadlines) > 0
			rec.mu.Unlock()
			if premature {
				t.Fatal("read deadline was armed before the first body read")
			}
			data, err := io.ReadAll(r.Body)
			if err != nil || string(data) != `{"ok":true}` {
				t.Fatalf("ReadAll = %q, %v", string(data), err)
			}
			if n, err := r.Body.Read(make([]byte, 1)); n != 0 || !errors.Is(err, io.EOF) {
				t.Fatalf("second read after EOF = (%d, %v), want (0, io.EOF)", n, err)
			}
			time.Sleep(2 * lifetime)
			if r.Context().Err() != nil {
				t.Fatalf("completed body canceled request context: %v", r.Context().Err())
			}
			w.WriteHeader(http.StatusAccepted)
		}), lifetime, nil)

		handler.ServeHTTP(rec, req)
		rec.mu.Lock()
		last := rec.lastReadDeadline
		fullDuplex := rec.fullDuplexCalled
		rec.mu.Unlock()
		if rec.Code != http.StatusAccepted || rec.Header().Get("Connection") == "close" || fullDuplex || !last.IsZero() {
			t.Fatalf("EOF retirement unexpected state: code=%d conn=%q fullDuplex=%t last=%v", rec.Code, rec.Header().Get("Connection"), fullDuplex, last)
		}
	})
}

func TestWithBoundedRequestBodiesInterruptsStalledReads(t *testing.T) {
	for _, reason := range []string{"lifetime", "cancel"} {
		t.Run(reason, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const lifetime = 3 * time.Second
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				body := newTestLockedBody()
				rec := &testDeadlineResponse{ResponseRecorder: httptest.NewRecorder(), body: body}
				req := httptest.NewRequest(http.MethodPost, "/api/slow", nil).WithContext(ctx)
				req.Body, req.ContentLength = body, -1

				done := make(chan error, 1)
				go func() {
					var readErr error
					handler := WithBoundedRequestBodies(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
						_, readErr = io.ReadAll(r.Body)
					}), lifetime, nil)
					handler.ServeHTTP(rec, req)
					done <- readErr
				}()

				<-body.entered
				if reason == "cancel" {
					cancel()
				} else {
					time.Sleep(lifetime)
				}

				err := <-done
				if reason == "cancel" && !errors.Is(err, context.Canceled) {
					t.Fatalf("cancel read err = %v, want context.Canceled", err)
				}
				if reason == "lifetime" && !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("lifetime read err = %v, want context.DeadlineExceeded", err)
				}
				rec.mu.Lock()
				reset := rec.lastReadDeadline.IsZero()
				rec.mu.Unlock()
				if !body.closed.Load() || !reset {
					t.Fatalf("stalled body cleanup incomplete: closed=%t deadlineReset=%t", body.closed.Load(), reset)
				}
			})
		})
	}
}

func TestWithBoundedRequestBodiesRetiresUnreadBodyOnResponseAndHonorsExemption(t *testing.T) {
	t.Run("http1 unread body retires on write and flush", func(t *testing.T) {
		for _, mode := range []string{"writeHeader", "flush"} {
			t.Run(mode, func(t *testing.T) {
				body := newTestLockedBody()
				rec := &testDeadlineResponse{ResponseRecorder: httptest.NewRecorder(), body: body}
				req := httptest.NewRequest(http.MethodPost, "/api/reject", nil)
				req.ProtoMajor, req.ProtoMinor = 1, 1
				req.Body, req.ContentLength = body, -1

				var lateReadErr error
				handler := WithBoundedRequestBodies(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if mode == "flush" {
						_ = http.NewResponseController(w).Flush()
					} else {
						w.WriteHeader(http.StatusUnauthorized)
					}
					_, lateReadErr = r.Body.Read(make([]byte, 8))
				}), time.Second, nil)

				handler.ServeHTTP(rec, req)
				rec.mu.Lock()
				fullDuplex := rec.fullDuplexCalled
				reset := rec.lastReadDeadline.IsZero()
				rec.mu.Unlock()
				if rec.Header().Get("Connection") != "close" || !fullDuplex {
					t.Fatalf("HTTP/1 unread body did not set Connection: close / EnableFullDuplex (conn=%q, fullDuplex=%t)", rec.Header().Get("Connection"), fullDuplex)
				}
				if !errors.Is(lateReadErr, io.ErrClosedPipe) {
					t.Fatalf("late read after unread-body retirement = %v, want io.ErrClosedPipe", lateReadErr)
				}
				if !body.closed.Load() || !reset {
					t.Fatalf("unread body finish incomplete: closed=%t reset=%t", body.closed.Load(), reset)
				}
			})
		}
	})

	t.Run("http2 unread body does not force Connection close", func(t *testing.T) {
		body := newTestLockedBody()
		rec := &testDeadlineResponse{ResponseRecorder: httptest.NewRecorder(), body: body}
		req := httptest.NewRequest(http.MethodPost, "/api/reject", nil)
		req.ProtoMajor, req.ProtoMinor = 2, 0
		req.Body, req.ContentLength = body, -1

		handler := WithBoundedRequestBodies(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusForbidden)
		}), time.Second, nil)

		handler.ServeHTTP(rec, req)
		if got := rec.Header().Get("Connection"); got != "" {
			t.Fatalf("HTTP/2 unread body set Connection=%q", got)
		}
		if !body.closed.Load() {
			t.Fatal("HTTP/2 unread body was not closed on handler exit")
		}
	})

	t.Run("exemption predicate bypasses wrapper", func(t *testing.T) {
		exempt := func(r *http.Request) bool {
			return strings.HasPrefix(r.URL.Path, "/upload/")
		}
		req := httptest.NewRequest(http.MethodPost, "/upload/large", strings.NewReader("stream"))
		originalBody := req.Body
		handler := WithBoundedRequestBodies(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Body != originalBody {
				t.Fatal("exempt request body was wrapped")
			}
			w.WriteHeader(http.StatusNoContent)
		}), 0, exempt)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("exempt request status = %d, want 204", rec.Code)
		}
	})
}

type testIdleTimedResponse struct {
	*httptest.ResponseRecorder
	mu         sync.Mutex
	deadlines  []time.Time
	deadline   time.Time
	changed    chan struct{}
	writeSizes []int
	writeDelay time.Duration
	blockWrite bool
	blockFlush bool
	entered    chan struct{}
	enterOnce  sync.Once
}

func newTestIdleTimedResponse() *testIdleTimedResponse {
	return &testIdleTimedResponse{
		ResponseRecorder: httptest.NewRecorder(),
		changed:          make(chan struct{}),
		entered:          make(chan struct{}),
	}
}

func (w *testIdleTimedResponse) SetWriteDeadline(d time.Time) error {
	w.mu.Lock()
	w.deadlines = append(w.deadlines, d)
	w.deadline = d
	close(w.changed)
	w.changed = make(chan struct{})
	w.mu.Unlock()
	return nil
}

func (w *testIdleTimedResponse) awaitProgress(block bool, delay time.Duration) error {
	var progress <-chan time.Time
	if !block {
		if delay <= 0 {
			return nil
		}
		timer := time.NewTimer(delay)
		defer timer.Stop()
		progress = timer.C
	}
	for {
		w.mu.Lock()
		d := w.deadline
		changed := w.changed
		w.mu.Unlock()
		var timer *time.Timer
		var expired <-chan time.Time
		if !d.IsZero() {
			wait := time.Until(d)
			if wait <= 0 {
				return os.ErrDeadlineExceeded
			}
			timer = time.NewTimer(wait)
			expired = timer.C
		}
		select {
		case <-progress:
			if timer != nil {
				timer.Stop()
			}
			return nil
		case <-changed:
			if timer != nil {
				timer.Stop()
			}
		case <-expired:
			return os.ErrDeadlineExceeded
		}
	}
}

func (w *testIdleTimedResponse) Write(data []byte) (int, error) {
	w.mu.Lock()
	w.writeSizes = append(w.writeSizes, len(data))
	w.mu.Unlock()
	if w.blockWrite {
		n, _ := w.ResponseRecorder.Write(data[:min(8, len(data))])
		w.enterOnce.Do(func() { close(w.entered) })
		return n, w.awaitProgress(true, 0)
	}
	if err := w.awaitProgress(false, w.writeDelay); err != nil {
		return 0, err
	}
	return w.ResponseRecorder.Write(data)
}

func (w *testIdleTimedResponse) FlushError() error {
	if w.blockFlush {
		w.enterOnce.Do(func() { close(w.entered) })
		return w.awaitProgress(true, 0)
	}
	w.ResponseRecorder.Flush()
	return nil
}

func TestSupportedDeadline(t *testing.T) {
	if err := SupportedDeadline(nil); err != nil {
		t.Fatalf("SupportedDeadline(nil) = %v", err)
	}
	if err := SupportedDeadline(http.ErrNotSupported); err != nil {
		t.Fatalf("SupportedDeadline(ErrNotSupported) = %v", err)
	}
	sentinel := errors.New("broken pipe")
	if err := SupportedDeadline(sentinel); !errors.Is(err, sentinel) {
		t.Fatalf("SupportedDeadline(sentinel) = %v, want %v", err, sentinel)
	}
}

func TestIdleResponseWriterProgressThrottlingAndNoReaderFrom(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const idle = 4 * time.Second
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		rec := newTestIdleTimedResponse()
		rec.writeDelay = 3 * time.Second
		writer, err := NewIdleResponseWriter(rec, ctx, idle)
		if err != nil {
			t.Fatalf("NewIdleResponseWriter: %v", err)
		}
		if _, ok := any(writer).(io.ReaderFrom); ok {
			t.Fatal("IdleResponseWriter must not implement io.ReaderFrom")
		}
		payload := bytes.Repeat([]byte("z"), IdleWriteChunk*2+13)
		started := time.Now()
		n, err := writer.Write(payload)
		if err != nil || n != len(payload) || !bytes.Equal(rec.Body.Bytes(), payload) {
			t.Fatalf("Write = (%d, %v)", n, err)
		}
		if writer.Status() != http.StatusOK {
			t.Fatalf("Status = %d, want 200", writer.Status())
		}
		writer.Finish()
		if time.Since(started) <= idle {
			t.Fatal("progressing transfer did not outlive a single idle window")
		}
		rec.mu.Lock()
		sizes := append([]int(nil), rec.writeSizes...)
		lastDeadline := rec.deadline
		rec.mu.Unlock()
		if len(sizes) != 3 {
			t.Fatalf("chunked write count = %d, want 3", len(sizes))
		}
		for _, sz := range sizes {
			if sz > IdleWriteChunk {
				t.Fatalf("write chunk size %d exceeded IdleWriteChunk %d", sz, IdleWriteChunk)
			}
		}
		if !lastDeadline.IsZero() {
			t.Fatalf("Finish did not clear write deadline: %v", lastDeadline)
		}
	})

	synctest.Test(t, func(t *testing.T) {
		rec := newTestIdleTimedResponse()
		writer, err := NewIdleResponseWriter(rec, context.Background(), 0)
		if err != nil {
			t.Fatalf("NewIdleResponseWriter(default idle): %v", err)
		}
		chunk := bytes.Repeat([]byte("a"), IdleWriteChunk)
		for range 12 {
			if _, err := writer.Write(chunk); err != nil {
				t.Fatalf("fast write failed: %v", err)
			}
		}
		rec.mu.Lock()
		fastCount := len(rec.deadlines)
		rec.mu.Unlock()
		if fastCount > 2 {
			t.Fatalf("expected rapid writes to throttle SetWriteDeadline, got %d calls", fastCount)
		}
		time.Sleep(2 * time.Second)
		if _, err := writer.Write(chunk); err != nil {
			t.Fatalf("write after refresh interval failed: %v", err)
		}
		rec.mu.Lock()
		afterCount := len(rec.deadlines)
		rec.mu.Unlock()
		if afterCount <= fastCount {
			t.Fatalf("expected deadline refresh after interval: before=%d after=%d", fastCount, afterCount)
		}
		writer.Finish()
	})
}

func TestIdleResponseWriterTimeoutCancellationAndExternalError(t *testing.T) {
	for _, phase := range []string{"write", "flush"} {
		t.Run("timeout_"+phase, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const idle = 2 * time.Second
				rec := newTestIdleTimedResponse()
				rec.blockWrite = phase == "write"
				rec.blockFlush = phase == "flush"
				writer, err := NewIdleResponseWriter(rec, context.Background(), idle)
				if err != nil {
					t.Fatalf("NewIdleResponseWriter: %v", err)
				}
				finished := make(chan any, 1)
				go func() {
					defer func() { finished <- recover() }()
					_, _ = writer.Write([]byte("payload"))
					writer.Finish()
				}()
				<-rec.entered
				if recovered := <-finished; recovered != http.ErrAbortHandler {
					t.Fatalf("recovered = %v, want http.ErrAbortHandler", recovered)
				}
				if !errors.Is(writer.Err(), os.ErrDeadlineExceeded) {
					t.Fatalf("writer.Err() = %v, want os.ErrDeadlineExceeded", writer.Err())
				}
				rec.mu.Lock()
				cleared := rec.deadline.IsZero()
				rec.mu.Unlock()
				if !cleared {
					t.Fatal("write deadline was not cleared after timeout abort")
				}
			})
		})

		t.Run("cancel_"+phase, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				rec := newTestIdleTimedResponse()
				rec.blockWrite = phase == "write"
				rec.blockFlush = phase == "flush"
				writer, err := NewIdleResponseWriter(rec, ctx, time.Minute)
				if err != nil {
					t.Fatalf("NewIdleResponseWriter: %v", err)
				}
				finished := make(chan any, 1)
				go func() {
					defer func() { finished <- recover() }()
					_, _ = writer.Write([]byte("payload"))
					writer.Finish()
				}()
				<-rec.entered
				cancel()
				if recovered := <-finished; recovered != http.ErrAbortHandler {
					t.Fatalf("recovered = %v, want http.ErrAbortHandler", recovered)
				}
				select {
				case <-writer.CallbackDone():
				default:
					t.Fatal("Finish returned before cancellation callback completed")
				}
			})
		})
	}

	t.Run("SetErr aborts Finish cleanly", func(t *testing.T) {
		rec := newTestIdleTimedResponse()
		writer, err := NewIdleResponseWriter(rec, context.Background(), time.Second)
		if err != nil {
			t.Fatalf("NewIdleResponseWriter: %v", err)
		}
		writer.WriteHeader(http.StatusOK)
		sentinel := errors.New("upstream stream failed")
		writer.SetErr(sentinel)
		var recovered any
		func() {
			defer func() { recovered = recover() }()
			writer.Finish()
		}()
		if recovered != http.ErrAbortHandler {
			t.Fatalf("recovered = %v, want http.ErrAbortHandler", recovered)
		}
		if !errors.Is(writer.Err(), sentinel) {
			t.Fatalf("writer.Err() = %v, want %v", writer.Err(), sentinel)
		}
		rec.mu.Lock()
		cleared := rec.deadline.IsZero()
		rec.mu.Unlock()
		if !cleared {
			t.Fatal("write deadline was not cleared after SetErr abort")
		}
	})
}
