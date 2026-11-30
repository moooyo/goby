package server

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/moooyo/goby/internal/media"
)

func TestSubtitlePreparationSeparatesReadAdmissionAndCleanup(t *testing.T) {
	for _, admitted := range []bool{false, true} {
		t.Run(map[bool]string{false: "cancelled", true: "admitted"}[admitted], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var timing subtitleExtractionTiming
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				waiting, grant := make(chan struct{}), make(chan struct{})
				finished := make(chan error, 1)
				const admissionTime, readTime, cleanupTime = 28 * time.Millisecond, 37 * time.Millisecond, 11 * time.Millisecond
				var ran bool
				go func() {
					finished <- timing.runRead(ctx, func(ctx context.Context, work func(context.Context) error) error {
						close(waiting)
						select {
						case <-ctx.Done():
							return ctx.Err()
						case <-grant:
						}
						err := work(ctx)
						// Simulate release by the read owner after the callback returns.
						time.Sleep(cleanupTime)
						return err
					}, func(context.Context) error {
						ran = true
						start := time.Now()
						time.Sleep(readTime)
						timing.media.Process = media.SubtitlePhaseTime{Measured: true, Elapsed: time.Since(start)}
						timing.cleanupStarted()
						return nil
					})
				}()
				<-waiting
				time.Sleep(admissionTime)
				if admitted {
					close(grant)
				} else {
					cancel()
				}
				err := <-finished
				timing.cleanupFinished()
				if ran != admitted || admitted && err != nil || !admitted && !errors.Is(err, context.Canceled) {
					t.Fatalf("read admission changed callback or cancellation: ran=%v error=%v", ran, err)
				}
				fields := make(map[string]int64)
				for _, attr := range timing.appendRead(nil) {
					fields[attr.Key] = attr.Value.Int64()
				}
				if fields["read_admission_ms"] != admissionTime.Milliseconds() {
					t.Fatalf("read admission included work or owner cleanup: %v", fields)
				}
				if admitted {
					if len(fields) != 3 || fields["ffmpeg_wall_ms"] != readTime.Milliseconds() || fields["read_cleanup_ms"] != cleanupTime.Milliseconds() {
						t.Fatalf("work and owner cleanup were not accounted separately: %v", fields)
					}
				} else if len(fields) != 1 {
					t.Fatalf("unadmitted callback invented phases: %v", fields)
				}
			})
		})
	}
}
