package hlsruntime

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/fmp4"
)

func TestLiveSegmentRingInitWaitAndFinish(t *testing.T) {
	t.Run("wakes_multiple_waiters", func(t *testing.T) {
		ring := NewLiveSegmentRing()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		const waiters = 8
		results := make(chan []byte, waiters)
		errs := make(chan error, waiters)
		var ready sync.WaitGroup
		ready.Add(waiters)

		for range waiters {
			go func() {
				ready.Done()
				data, err := ring.WaitInit(ctx)
				if err != nil {
					errs <- err
					return
				}
				results <- data
			}()
		}
		ready.Wait()

		src := []byte("ftypmoov-init-payload")
		if err := ring.PublishInit(src); err != nil {
			t.Fatalf("PublishInit: %v", err)
		}
		// Mutating caller slice must not affect stored init bytes.
		src[0] = 'X'

		for range waiters {
			select {
			case err := <-errs:
				t.Fatalf("WaitInit error: %v", err)
			case got := <-results:
				if string(got) != "ftypmoov-init-payload" {
					t.Fatalf("WaitInit = %q, want original payload", string(got))
				}
			case <-ctx.Done():
				t.Fatal("timed out waiting for WaitInit")
			}
		}

		// Still readable after Finish(nil).
		ring.Finish(nil)
		got, err := ring.WaitInit(ctx)
		if err != nil || string(got) != "ftypmoov-init-payload" {
			t.Fatalf("WaitInit after Finish = %q, %v", string(got), err)
		}
	})

	t.Run("finish_before_init_clean_and_error", func(t *testing.T) {
		ringClean := NewLiveSegmentRing()
		ringClean.Finish(nil)
		if _, err := ringClean.WaitInit(context.Background()); !errors.Is(err, io.EOF) {
			t.Fatalf("WaitInit after clean Finish = %v, want io.EOF", err)
		}

		boom := errors.New("ffmpeg crashed")
		ringErr := NewLiveSegmentRing()
		ringErr.Finish(boom)
		if _, err := ringErr.WaitInit(context.Background()); !errors.Is(err, boom) {
			t.Fatalf("WaitInit after error Finish = %v, want %v", err, boom)
		}
	})

	t.Run("wait_init_respects_context_cancel", func(t *testing.T) {
		ring := NewLiveSegmentRing()
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			_, err := ring.WaitInit(ctx)
			done <- err
		}()
		cancel()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("got %v, want context.Canceled", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("WaitInit did not unblock on ctx cancel")
		}
	})
}

func TestLiveSegmentRingEvictionByCountAndBytes(t *testing.T) {
	t.Run("evict_by_max_segments", func(t *testing.T) {
		ring := NewLiveSegmentRing(LiveSegmentRingOptions{
			MaxSegments:   3,
			MaxBytes:      1024,
			StartSequence: 10,
		})

		for i := range 5 {
			payload := []byte(fmt.Sprintf("seg-%d", i))
			if err := ring.PublishSegment(LiveSegment{
				DurationSeconds: 2.0,
				Data:            payload,
			}); err != nil {
				t.Fatalf("PublishSegment[%d]: %v", i, err)
			}
		}

		snap := ring.Snapshot()
		if snap.MediaSequence != 12 || snap.NextSequence != 15 || len(snap.Segments) != 3 {
			t.Fatalf("unexpected snapshot: %+v", snap)
		}
		if snap.BytesUsed != int64(len("seg-2")+len("seg-3")+len("seg-4")) {
			t.Fatalf("BytesUsed = %d, want 15", snap.BytesUsed)
		}

		if _, err := ring.WaitSegment(context.Background(), 10); !errors.Is(err, ErrSegmentEvicted) {
			t.Fatalf("seq 10 got %v, want ErrSegmentEvicted", err)
		}
		if _, err := ring.WaitSegment(context.Background(), 11); !errors.Is(err, ErrSegmentEvicted) {
			t.Fatalf("seq 11 got %v, want ErrSegmentEvicted", err)
		}
		for seq := uint64(12); seq < 15; seq++ {
			seg, err := ring.WaitSegment(context.Background(), seq)
			if err != nil {
				t.Fatalf("WaitSegment(%d): %v", seq, err)
			}
			want := fmt.Sprintf("seg-%d", seq-10)
			if seg.Sequence != seq || string(seg.Data) != want {
				t.Fatalf("seg %d = %+v, want %q", seq, seg, want)
			}
		}
	})

	t.Run("evict_by_max_bytes_and_reject_oversized_without_evicting", func(t *testing.T) {
		ring := NewLiveSegmentRing(LiveSegmentRingOptions{
			MaxSegments: 10,
			MaxBytes:    100,
		})

		for i := range 3 {
			if err := ring.PublishSegment(LiveSegment{
				DurationSeconds: 2.0,
				Data:            bytes.Repeat([]byte{byte('a' + i)}, 30),
			}); err != nil {
				t.Fatalf("PublishSegment[%d]: %v", i, err)
			}
		}
		// 90 bytes used across seq 0,1,2. Oversized segment (>100) must fail without evicting!
		if err := ring.PublishSegment(LiveSegment{
			DurationSeconds: 2.0,
			Data:            make([]byte, 101),
		}); !errors.Is(err, ErrLiveSegmentTooLarge) {
			t.Fatalf("oversized publish = %v, want ErrLiveSegmentTooLarge", err)
		}
		if snap := ring.Snapshot(); len(snap.Segments) != 3 || snap.BytesUsed != 90 {
			t.Fatalf("oversized publish mutated ring: %+v", snap)
		}

		// Publishing a 60-byte segment must evict seq 0 and 1, retaining seq 2 (30B) + seq 3 (60B) = 90B.
		if err := ring.PublishSegment(LiveSegment{
			DurationSeconds: 2.5,
			Data:            bytes.Repeat([]byte{'z'}, 60),
		}); err != nil {
			t.Fatalf("PublishSegment[3]: %v", err)
		}
		snap := ring.Snapshot()
		if snap.MediaSequence != 2 || len(snap.Segments) != 2 || snap.BytesUsed != 90 {
			t.Fatalf("unexpected snapshot after byte eviction: %+v", snap)
		}
		if _, err := ring.WaitSegment(context.Background(), 1); !errors.Is(err, ErrSegmentEvicted) {
			t.Fatalf("seq 1 got %v, want ErrSegmentEvicted", err)
		}
	})

	t.Run("publish_after_finish_rejected", func(t *testing.T) {
		ring := NewLiveSegmentRing()
		ring.Finish(nil)
		if err := ring.PublishInit([]byte("init")); !errors.Is(err, ErrLiveRingFinished) {
			t.Fatalf("PublishInit after Finish = %v", err)
		}
		if err := ring.PublishSegment(LiveSegment{Data: []byte("seg")}); !errors.Is(err, ErrLiveRingFinished) {
			t.Fatalf("PublishSegment after Finish = %v", err)
		}
	})
}

func TestLiveSegmentRingWaitSegmentAndPlaylistRendering(t *testing.T) {
	ring := NewLiveSegmentRing(LiveSegmentRingOptions{MaxSegments: 8, MaxBytes: 1 << 20})
	if err := ring.PublishInit([]byte("ftypmoov")); err != nil {
		t.Fatalf("PublishInit: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Start a waiter for seq 1 before seq 0 or seq 1 exist.
	gotCh := make(chan LiveSegment, 1)
	errCh := make(chan error, 1)
	go func() {
		seg, err := ring.WaitSegment(ctx, 1)
		if err != nil {
			errCh <- err
			return
		}
		gotCh <- seg
	}()

	if err := ring.PublishFragment(fmp4.StreamFragment{
		Sequence:        1,
		TrackID:         1,
		Timescale:       90000,
		BaseDecodeTime:  0,
		DurationTicks:   180000,
		DurationSeconds: 2.0,
		Keyframe:        true,
		Bytes:           []byte("frag-0"),
	}); err != nil {
		t.Fatalf("PublishFragment[0]: %v", err)
	}
	if err := ring.PublishFragment(fmp4.StreamFragment{
		Sequence:        2,
		TrackID:         1,
		Timescale:       90000,
		BaseDecodeTime:  180000,
		DurationTicks:   225000,
		DurationSeconds: 2.5,
		Keyframe:        true,
		Bytes:           []byte("frag-1"),
	}); err != nil {
		t.Fatalf("PublishFragment[1]: %v", err)
	}

	select {
	case err := <-errCh:
		t.Fatalf("WaitSegment(1) error: %v", err)
	case seg := <-gotCh:
		if seg.Sequence != 1 || string(seg.Data) != "frag-1" || seg.DurationSeconds != 2.5 || !seg.Keyframe {
			t.Fatalf("unexpected WaitSegment(1): %+v", seg)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for seq 1")
	}

	// Live playlist (not yet ended) must not contain EXT-X-ENDLIST.
	livePL := ring.RenderMediaPlaylist("init.mp4", func(seq uint64) string {
		return fmt.Sprintf("seg-%d.m4s", seq)
	})
	for _, want := range []string{
		"#EXTM3U\n",
		"#EXT-X-VERSION:7\n",
		"#EXT-X-TARGETDURATION:3\n",
		"#EXT-X-MEDIA-SEQUENCE:0\n",
		"#EXT-X-MAP:URI=\"init.mp4\"\n",
		"#EXTINF:2.000000,\nseg-0.m4s\n",
		"#EXTINF:2.500000,\nseg-1.m4s\n",
	} {
		if !strings.Contains(livePL, want) {
			t.Errorf("live playlist missing %q:\n%s", want, livePL)
		}
	}
	if strings.Contains(livePL, "#EXT-X-ENDLIST") {
		t.Errorf("live playlist unexpectedly contains #EXT-X-ENDLIST:\n%s", livePL)
	}

	// Clean finish adds #EXT-X-ENDLIST and wakes waiters for future seq with io.EOF.
	ring.Finish(nil)
	if _, err := ring.WaitSegment(ctx, 2); !errors.Is(err, io.EOF) {
		t.Fatalf("WaitSegment(2) after clean Finish = %v, want io.EOF", err)
	}
	vodPL := ring.RenderMediaPlaylist("init.mp4", nil)
	if !strings.Contains(vodPL, "#EXT-X-ENDLIST\n") {
		t.Errorf("finished playlist missing #EXT-X-ENDLIST:\n%s", vodPL)
	}
	if !strings.Contains(vodPL, "segment-000000.m4s\n") {
		t.Errorf("default segment URI missing:\n%s", vodPL)
	}

	// Error finish must NOT emit #EXT-X-ENDLIST.
	failedRing := NewLiveSegmentRing()
	_ = failedRing.PublishInit([]byte("init"))
	_ = failedRing.PublishSegment(LiveSegment{DurationSeconds: 2.0, Data: []byte("s0")})
	failedRing.Finish(errors.New("encoder failure"))
	if pl := failedRing.RenderMediaPlaylist("init.mp4", nil); strings.Contains(pl, "#EXT-X-ENDLIST") {
		t.Errorf("failed playlist must not contain #EXT-X-ENDLIST:\n%s", pl)
	}
}

func TestLiveSegmentRingConcurrentProducerAndMultiReaderChurn(t *testing.T) {
	ring := NewLiveSegmentRing(LiveSegmentRingOptions{
		MaxSegments: 8,
		MaxBytes:    1 << 20,
	})

	const (
		totalSegments = 200
		numReaders    = 16
	)

	var wg sync.WaitGroup
	errCh := make(chan error, numReaders+1)

	// Start concurrent readers before producer publishes anything.
	for r := range numReaders {
		wg.Add(1)
		go func(readerID int) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			if readerID%4 == 0 {
				// Simulate short-lived reader that cancels mid-stream.
				shortCtx, shortCancel := context.WithTimeout(ctx, 15*time.Millisecond)
				defer shortCancel()
				_, _ = ring.WaitInit(shortCtx)
				for seq := uint64(0); seq < totalSegments; seq++ {
					_, err := ring.WaitSegment(shortCtx, seq)
					if err != nil {
						return
					}
				}
				return
			}

			initData, err := ring.WaitInit(ctx)
			if err != nil {
				errCh <- fmt.Errorf("reader %d WaitInit: %w", readerID, err)
				return
			}
			if string(initData) != "init-header" {
				errCh <- fmt.Errorf("reader %d bad init: %q", readerID, string(initData))
				return
			}

			var seq uint64
			for {
				seg, err := ring.WaitSegment(ctx, seq)
				if errors.Is(err, ErrSegmentEvicted) {
					snap := ring.Snapshot()
					if snap.MediaSequence > seq {
						seq = snap.MediaSequence
					} else {
						seq++
					}
					continue
				}
				if errors.Is(err, io.EOF) {
					return
				}
				if err != nil {
					errCh <- fmt.Errorf("reader %d WaitSegment(%d): %w", readerID, seq, err)
					return
				}
				if seg.Sequence != seq || len(seg.Data) == 0 {
					errCh <- fmt.Errorf("reader %d unexpected seg %d: %+v", readerID, seq, seg)
					return
				}
				if seq%10 == 0 {
					_ = ring.RenderMediaPlaylist("init.mp4", nil)
				}
				seq++
			}
		}(r)
	}

	// Producer goroutine.
	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := ring.PublishInit([]byte("init-header")); err != nil {
			errCh <- fmt.Errorf("producer PublishInit: %w", err)
			return
		}
		for i := range totalSegments {
			payload := []byte(fmt.Sprintf("segment-payload-%04d", i))
			if err := ring.PublishSegment(LiveSegment{
				DurationSeconds: 2.0,
				DurationTicks:   180000,
				Timescale:       90000,
				BaseDecodeTime:  uint64(i) * 180000,
				Keyframe:        true,
				Data:            payload,
			}); err != nil {
				errCh <- fmt.Errorf("producer PublishSegment(%d): %w", i, err)
				return
			}
			if i%5 == 0 {
				time.Sleep(time.Millisecond)
			}
		}
		ring.Finish(nil)
	}()

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}

	snap := ring.Snapshot()
	if !snap.Ended || snap.Err != nil || snap.NextSequence != totalSegments || len(snap.Segments) != 8 {
		t.Fatalf("unexpected final snapshot: %+v", snap)
	}
}
