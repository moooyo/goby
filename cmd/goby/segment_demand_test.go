package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/compute"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/mediaplane"
	mpcompute "github.com/moooyo/goby/internal/mediaplane/compute"
	"github.com/moooyo/goby/internal/platform/s3client"
	"github.com/moooyo/goby/internal/platform/segcache"
	"github.com/moooyo/goby/internal/platform/storage"
)

// Include both the HTTP fast path and the scheduler; a storage-only test cannot
// detect redundant remote reads from a queue recheck or speculative lookahead.
func TestOverlappingHTTPDemandOneRemoteRead(t *testing.T) {
	for _, hit := range []bool{false, true} {
		t.Run(fmt.Sprintf("remote_hit=%t", hit), func(t *testing.T) {
			const viewers = 8
			var gets, runs atomic.Int32
			release := make(chan struct{})
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "GET" {
					w.WriteHeader(200)
					return
				}
				gets.Add(1)
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
				if !hit {
					w.WriteHeader(404)
					return
				}
				_, _ = w.Write([]byte("complete"))
			}))
			defer origin.Close()
			client, err := s3client.New(s3client.Config{Endpoint: origin.URL, Bucket: "segments", AccessKeyID: "fixture", SecretAccessKey: "fixture", UsePathStyle: true})
			if err != nil {
				t.Fatal(err)
			}
			cache, err := segcache.NewTieredStore(nil, client, "")
			if err != nil {
				t.Fatal(err)
			}
			defer cache.Close()
			runner := staticRunnerFunc(func(_ context.Context, req compute.SegmentRequest, emit func(int, []byte) error) error {
				runs.Add(1)
				return emit(req.SegmentIndex, []byte("complete"))
			})
			scheduler, err := compute.NewScheduler(runner, cache, compute.SchedulerConfig{MaxPoolSlots: 2, SeekDebounce: -1, BatchSegments: 4})
			if err != nil {
				t.Fatal(err)
			}
			defer scheduler.Close()
			signer, err := ticket.NewSigner(ticket.KeyRing{ActiveEpoch: 1, Keys: map[uint32][]byte{1: make([]byte, 32)}})
			if err != nil {
				t.Fatal(err)
			}
			backend := storage.NewMemoryBackend()
			defer backend.Close()
			svc, err := mediaplane.NewService(mediaplane.Config{Signer: signer, Segments: cache, Transcoder: mpcompute.NewAdapter(mpcompute.AdapterConfig{Scheduler: scheduler}), Assets: singleAssetResolver{backend: backend, asset: mediaplane.AssetMeta{AssetID: 777, RelPath: "sample.ts", MediaRevision: 1, DurationMS: 120000, Container: "mpegts"}}})
			if err != nil {
				t.Fatal(err)
			}
			defer svc.Close()
			h := svc.Handler()
			results := make(chan *httptest.ResponseRecorder, viewers)
			for i := range viewers {
				token, _, err := svc.MintAssetTicket(ticket.Claims{UserID: 1, SessionID: 20, PlaybackID: 100 + int64(i), AssetID: 777, MediaRevision: 1, GridMS: 4000, AllowTranscode: true}, time.Hour)
				if err != nil {
					t.Fatal(err)
				}
				go func() {
					w := httptest.NewRecorder()
					h.ServeHTTP(w, httptest.NewRequest("GET", "/media/v1/assets/777/transcode/1080p-h264/seg/0.m4s?ticket="+token, nil))
					results <- w
				}()
			}
			deadline := time.Now().Add(time.Second)
			for cache.Stats().Coalesced < viewers-1 && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			close(release)
			for range viewers {
				select {
				case w := <-results:
					if w.Code != 200 || w.Body.String() != "complete" {
						t.Fatalf("delivery %d %q", w.Code, w.Body.String())
					}
				case <-time.After(3 * time.Second):
					t.Fatal("delivery stalled")
				}
			}
			wantRuns := int32(1)
			if hit {
				wantRuns = 0
			}
			if gets.Load() != 1 || runs.Load() != wantRuns || cache.Stats().Coalesced < viewers-1 {
				t.Fatalf("GETs=%d producers=%d coalesced=%d", gets.Load(), runs.Load(), cache.Stats().Coalesced)
			}
		})
	}
}
