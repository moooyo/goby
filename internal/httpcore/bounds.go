package httpcore

import (
	"context"
	"errors"
	"io"
	"net/http"
	"sync"
	"time"
)

const (
	// RequestBodyLimit is the default read lifetime for bounded request bodies.
	RequestBodyLimit = 15 * time.Second
	// IdleWriteTimeout is the default sliding write idle deadline for streaming responses.
	IdleWriteTimeout = 30 * time.Second
	// IdleWriteChunk is the maximum write chunk size between idle deadline refreshes.
	IdleWriteChunk = 256 * 1024
)

// WithBoundedRequestBodies wraps next with lazy read-deadline enforcement and
// unread-body retirement on response commitment. Requests matching exempt
// (when non-nil) bypass the wrapper to retain independent body ownership.
// If lifetime <= 0, RequestBodyLimit is used.
func WithBoundedRequestBodies(next http.Handler, lifetime time.Duration, exempt func(*http.Request) bool) http.Handler {
	if lifetime <= 0 {
		lifetime = RequestBodyLimit
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body == nil || r.Body == http.NoBody || (exempt != nil && exempt(r)) {
			next.ServeHTTP(w, r)
			return
		}
		body := &boundedRequestBody{body: r.Body, controller: http.NewResponseController(w), parent: r.Context(), lifetime: lifetime}
		reqCopy := r.WithContext(r.Context())
		reqCopy.Body = body
		response := &boundedBodyResponse{ResponseWriter: w, body: body, http1: r.ProtoMajor == 1}
		defer body.finish()
		next.ServeHTTP(response, reqCopy)
	})
}

type boundedBodyResponse struct {
	http.ResponseWriter
	body         *boundedRequestBody
	http1        bool
	responseOnce sync.Once
}

func (w *boundedBodyResponse) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *boundedBodyResponse) WriteHeader(status int) {
	if status >= 200 {
		w.prepareResponse()
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *boundedBodyResponse) Write(data []byte) (int, error) {
	w.prepareResponse()
	return w.ResponseWriter.Write(data)
}

func (w *boundedBodyResponse) prepareResponse() {
	w.responseOnce.Do(func() {
		if !w.body.complete() {
			// Do not drain or Close the raw body here: a failed connection read
			// cancels net/http's request context and can abort the authorized
			// response before its first flush. Connection: close suppresses the
			// normal response-time drain; the outer owner closes after return.
			if w.http1 {
				w.Header().Set("Connection", "close")
				// HTTP/1 must not consume the original body behind this wrapper
				// while flushing a response. HTTP/2 already permits duplex I/O;
				// Connection: close there would unnecessarily retire all streams.
				_ = http.NewResponseController(w.ResponseWriter).EnableFullDuplex()
			}
			w.body.stopReading()
		}
	})
}

func (w *boundedBodyResponse) Flush() { _ = w.FlushError() }

func (w *boundedBodyResponse) FlushError() error {
	// ResponseController must not unwrap past unread-body retirement when a
	// handler flushes its headers without calling Write or WriteHeader first.
	w.prepareResponse()
	return http.NewResponseController(w.ResponseWriter).Flush()
}

type boundedRequestBody struct {
	body       io.ReadCloser
	controller *http.ResponseController
	parent     context.Context
	lifetime   time.Duration
	mu         sync.Mutex
	ctx        context.Context
	cancel     context.CancelFunc
	stop       func() bool
	callback   chan struct{}
	eof        bool
	closed     bool
	watchOnce  sync.Once
	closeOnce  sync.Once
	rawOnce    sync.Once
	closeErr   error
}

func (b *boundedRequestBody) complete() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.eof
}

// Read lazily starts the body lifetime on first read and retires the read
// deadline on EOF before application/database work continues.
func (b *boundedRequestBody) Read(data []byte) (int, error) {
	b.mu.Lock()
	if b.eof {
		b.mu.Unlock()
		return 0, io.EOF
	}
	if b.closed {
		var err error = io.ErrClosedPipe
		if b.ctx != nil && b.ctx.Err() != nil {
			err = b.ctx.Err()
		}
		b.mu.Unlock()
		return 0, err
	}
	if b.ctx == nil {
		b.ctx, b.cancel = context.WithTimeout(b.parent, b.lifetime)
		deadline, _ := b.ctx.Deadline()
		if err := SupportedDeadline(b.controller.SetReadDeadline(deadline)); err != nil {
			b.cancel()
			b.mu.Unlock()
			return 0, err
		}
		b.callback = make(chan struct{})
		b.stop = context.AfterFunc(b.ctx, func() {
			defer close(b.callback)
			b.interrupt()
		})
	}
	ctx := b.ctx
	b.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	n, err := b.body.Read(data)
	if errors.Is(err, io.EOF) {
		b.mu.Lock()
		b.eof = true
		if !b.closed {
			_ = b.controller.SetReadDeadline(time.Time{})
		}
		b.mu.Unlock()
		b.stopWatch()
	} else {
		var timeout interface{ Timeout() bool }
		deadline, _ := ctx.Deadline()
		if errors.As(err, &timeout) && timeout.Timeout() && !time.Now().Before(deadline) {
			// net/http cancels the request context when its read deadline fires.
			// Preserve this owner's elapsed body budget as the more precise cause.
			err = context.DeadlineExceeded
		} else if cause := ctx.Err(); cause != nil {
			err = cause
		}
	}
	return n, err
}

func (b *boundedRequestBody) closeRaw() {
	b.rawOnce.Do(func() { b.closeErr = b.body.Close() })
}

func (b *boundedRequestBody) interrupt() {
	b.mu.Lock()
	if b.eof {
		b.mu.Unlock()
		return
	}
	b.closed = true
	_ = b.controller.SetReadDeadline(time.Now())
	b.mu.Unlock()
	// Expire the connection read before Close, which may wait for its read lock.
	// Close also interrupts well-behaved synthetic bodies without a connection.
	b.closeRaw()
}

func (b *boundedRequestBody) stopWatch() {
	b.watchOnce.Do(func() {
		b.mu.Lock()
		stop, done, cancel := b.stop, b.callback, b.cancel
		b.mu.Unlock()
		if stop != nil && !stop() {
			<-done
		}
		if cancel != nil {
			cancel()
		}
	})
}

func (b *boundedRequestBody) stopReading() {
	// Fence a concurrent first Read before snapshotting the callback. No newly
	// installed timer may survive cleanup and touch a later request.
	b.mu.Lock()
	b.closed = true
	b.mu.Unlock()
	b.stopWatch()
	b.mu.Lock()
	if !b.eof {
		_ = b.controller.SetReadDeadline(time.Now())
	}
	b.mu.Unlock()
}

func (b *boundedRequestBody) Close() error {
	b.closeOnce.Do(func() {
		b.stopReading()
		b.closeRaw()
		// An incomplete body retains its interruption deadline for the rest of
		// the handler. Only the outer owner clears it after response work ends.
		if b.complete() {
			_ = b.controller.SetReadDeadline(time.Time{})
		}
	})
	return b.closeErr
}

func (b *boundedRequestBody) finish() {
	_ = b.Close()
	// Close has joined the timer and raw body before this final reset. A
	// completed body remains reusable; an unread body's connection is closing.
	_ = b.controller.SetReadDeadline(time.Time{})
}

// SupportedDeadline ignores http.ErrNotSupported for memory-only
// ResponseRecorders while propagating real transport errors.
func SupportedDeadline(err error) error {
	if errors.Is(err, http.ErrNotSupported) {
		return nil
	}
	return err
}

// IdleResponseWriter intentionally omits an io.ReaderFrom fast path so bounded
// chunks refresh an idle write deadline (throttled to at most once per refresh
// window on fast streams while checking cancellation on every chunk). An active
// transfer has no fixed movie-length time limit.
type IdleResponseWriter struct {
	http.ResponseWriter
	ctx        context.Context
	controller *http.ResponseController
	idle       time.Duration
	refresh    time.Duration
	mu         sync.Mutex
	lastArmed  time.Time
	stop       func() bool
	callback   chan struct{}
	status     int
	err        error
}

// NewIdleResponseWriter wraps w with a sliding write idle timeout bound to ctx.
// If idle <= 0, IdleWriteTimeout is used.
func NewIdleResponseWriter(w http.ResponseWriter, ctx context.Context, idle time.Duration) (*IdleResponseWriter, error) {
	if idle <= 0 {
		idle = IdleWriteTimeout
	}
	refresh := min(time.Second, idle/4)
	writer := &IdleResponseWriter{
		ResponseWriter: w,
		ctx:            ctx,
		controller:     http.NewResponseController(w),
		idle:           idle,
		refresh:        refresh,
		callback:       make(chan struct{}),
	}
	if err := writer.Arm(); err != nil {
		return nil, err
	}
	writer.stop = context.AfterFunc(ctx, func() {
		defer close(writer.callback)
		writer.mu.Lock()
		_ = writer.controller.SetWriteDeadline(time.Now())
		writer.mu.Unlock()
	})
	return writer, nil
}

func (w *IdleResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// Status returns the first committed HTTP status code, or 0 if uncommitted.
func (w *IdleResponseWriter) Status() int { return w.status }

// Err returns the recorded transport or caller error, if any.
func (w *IdleResponseWriter) Err() error { return w.err }

// SetErr records an external failure so Finish aborts the HTTP stream cleanly.
func (w *IdleResponseWriter) SetErr(err error) { w.err = err }

// Stop unregisters the context cancellation callback.
func (w *IdleResponseWriter) Stop() bool { return w.stop() }

// CallbackDone returns a channel closed once the cancellation callback finishes.
func (w *IdleResponseWriter) CallbackDone() <-chan struct{} { return w.callback }

// Arm refreshes the write deadline if the throttle window has elapsed and checks
// context cancellation.
func (w *IdleResponseWriter) Arm() error {
	return w.armWithForce(false)
}

func (w *IdleResponseWriter) armWithForce(force bool) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.ctx.Err(); err != nil {
		return err
	}
	now := time.Now()
	if !force && !w.lastArmed.IsZero() && w.refresh > 0 && now.Sub(w.lastArmed) < w.refresh {
		return nil
	}
	deadline := now.Add(w.idle)
	if bound, ok := w.ctx.Deadline(); ok && bound.Before(deadline) {
		deadline = bound
	}
	if err := SupportedDeadline(w.controller.SetWriteDeadline(deadline)); err != nil {
		return err
	}
	w.lastArmed = now
	return nil
}

func (w *IdleResponseWriter) WriteHeader(status int) {
	if w.status != 0 {
		return
	}
	if err := w.Arm(); err != nil {
		w.err = err
		return
	}
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

func (w *IdleResponseWriter) Write(data []byte) (int, error) {
	total := 0
	for len(data) > 0 {
		if err := w.Arm(); err != nil {
			w.err = err
			return total, err
		}
		if w.status == 0 {
			w.WriteHeader(http.StatusOK)
			if w.err != nil {
				return total, w.err
			}
		}
		chunk := data[:min(len(data), IdleWriteChunk)]
		n, err := w.ResponseWriter.Write(chunk)
		total += n
		if err == nil && n != len(chunk) {
			err = io.ErrShortWrite
		}
		if err != nil {
			w.err = err
			return total, err
		}
		data = data[n:]
	}
	return total, nil
}

func (w *IdleResponseWriter) FlushError() error {
	if w.err != nil {
		return w.err
	}
	if err := w.armWithForce(true); err != nil {
		w.err = err
		return err
	}
	if err := w.controller.Flush(); err != nil && !errors.Is(err, http.ErrNotSupported) {
		w.err = err
		return err
	}
	return nil
}

// Finish flushes the final net/http buffer while this handler still owns the
// deadline, releases the cancellation callback, clears the write deadline, and
// panics with http.ErrAbortHandler on failure so a truncated transfer aborts
// instead of reporting normal EOF.
func (w *IdleResponseWriter) Finish() {
	err := w.FlushError()
	if !w.stop() {
		<-w.callback
	}
	_ = w.controller.SetWriteDeadline(time.Time{})
	if err != nil {
		panic(http.ErrAbortHandler)
	}
}
