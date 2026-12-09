package server

import (
	"context"
	"net/http"
	"time"

	"github.com/moooyo/goby/internal/httpcore"
	"github.com/moooyo/goby/internal/httperr"
)

const (
	requestBodyLifetime = httpcore.RequestBodyLimit
	mediaWriteIdle      = httpcore.IdleWriteTimeout
	mediaWriteChunk     = httpcore.IdleWriteChunk
)

// Normal API bodies are small, byte-bounded messages. Start their time budget
// on the first read, after the route's origin, authentication and rate checks.
// Backup routes retain their independent JSON and long-upload body owners.
func withBoundedRequestBodies(next http.Handler) http.Handler {
	return boundedRequestBodies(next, requestBodyLifetime)
}

func boundedRequestBodies(next http.Handler, lifetime time.Duration) http.Handler {
	return httpcore.WithBoundedRequestBodies(next, lifetime, separateBackupBody)
}

func separateBackupBody(r *http.Request) bool {
	return httperr.IsExemptLongUpload(r)
}

func supportedDeadline(err error) error {
	return httpcore.SupportedDeadline(err)
}

type idleResponseWriter struct {
	http.ResponseWriter
	inner    *httpcore.IdleResponseWriter
	stop     func() bool
	callback <-chan struct{}
	status   int
	err      error
}

func newIdleResponseWriter(w http.ResponseWriter, ctx context.Context, idle time.Duration) (*idleResponseWriter, error) {
	inner, err := httpcore.NewIdleResponseWriter(w, ctx, idle)
	if err != nil {
		return nil, err
	}
	return &idleResponseWriter{
		ResponseWriter: w,
		inner:          inner,
		stop:           inner.Stop,
		callback:       inner.CallbackDone(),
	}, nil
}

func (w *idleResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *idleResponseWriter) arm() error { return w.inner.Arm() }

func (w *idleResponseWriter) WriteHeader(status int) {
	w.inner.WriteHeader(status)
	w.status = w.inner.Status()
	if err := w.inner.Err(); err != nil && w.err == nil {
		w.err = err
	}
}

func (w *idleResponseWriter) Write(data []byte) (int, error) {
	n, err := w.inner.Write(data)
	w.status = w.inner.Status()
	if innerErr := w.inner.Err(); innerErr != nil {
		w.err = innerErr
	}
	return n, err
}

func (w *idleResponseWriter) FlushError() error {
	if w.err != nil {
		w.inner.SetErr(w.err)
	}
	err := w.inner.FlushError()
	if innerErr := w.inner.Err(); innerErr != nil {
		w.err = innerErr
	}
	return err
}

func (w *idleResponseWriter) finish() {
	if w.err != nil {
		w.inner.SetErr(w.err)
	}
	defer func() {
		if innerErr := w.inner.Err(); innerErr != nil {
			w.err = innerErr
		}
	}()
	w.inner.Finish()
}
