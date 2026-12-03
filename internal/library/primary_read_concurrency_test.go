package library

import (
	"bytes"
	"context"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/primaryio"
)

type bytesReadSeekerCloser struct {
	*bytes.Reader
}

func (bytesReadSeekerCloser) Close() error { return nil }

func TestOriginalMediaReadRuntimeSupports64ConcurrentSingleRootReaders(t *testing.T) {
	governor, owners := newOriginalMediaReadRuntime()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := owners.Close(ctx); err != nil {
			t.Errorf("close original media owners: %v", err)
		}
		governor.Close()
	})

	route := primaryio.Route{
		Roots:   []primaryio.RootKey{{Catalog: "catalog", RootID: "single-root"}},
		Domains: []string{"/media/movies"},
	}
	payload := bytes.Repeat([]byte("a"), 512*1024)

	const streams = 64
	start := make(chan struct{})
	errCh := make(chan error, streams)
	var wg sync.WaitGroup
	for range streams {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			owner, err := owners.Register(ctx)
			if err != nil {
				errCh <- err
				return
			}
			reader, err := primaryio.NewReadSeeker(owner, route, primaryio.Foreground, bytesReadSeekerCloser{bytes.NewReader(payload)}, primaryio.MaxReadChunkBytes, nil)
			if err != nil {
				_ = owner.Complete()
				errCh <- err
				return
			}
			defer func() {
				if closeErr := reader.Close(); closeErr != nil {
					errCh <- closeErr
				}
			}()
			<-start
			n, err := io.CopyBuffer(io.Discard, reader, make([]byte, primaryio.MaxReadChunkBytes))
			if err != nil {
				errCh <- err
				return
			}
			if n != int64(len(payload)) {
				errCh <- io.ErrShortWrite
			}
		}()
	}
	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("64 concurrent single-root readers failed: %v", err)
	}
}
