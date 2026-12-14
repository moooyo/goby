package mediaplane

import (
	"context"
	"fmt"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/kernel/cmaf"

	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/platform/segcache"
	"github.com/moooyo/goby/internal/platform/storage"
)

type timeMarker struct{}

func (timeMarker) EnsureSegment(_ context.Context, r TranscodeRequest) ([]byte, error) {
	return []byte(fmt.Sprintf("%d:%d", r.StartMS, r.DurationMS)), nil
}

func TestSharedCacheSeparatesGridSchedules(t *testing.T) {
	for _, first := range []int64{4000, 2000} {
		t.Run(fmt.Sprint(first), func(t *testing.T) {
			cache, err := segcache.NewRingStore(1<<20, "")
			if err != nil {
				t.Fatal(err)
			}
			defer cache.Close()
			backend, err := storage.NewMemoryBackendFromMap(map[string][]byte{"a.ts": []byte("source")})
			if err != nil {
				t.Fatal(err)
			}
			defer backend.Close()
			assets := &mapAssetResolver{backend: backend, assets: map[int64]AssetMeta{1: {AssetID: 1, MediaRevision: 1, DurationMS: 120000, Container: "ts", RelPath: "a.ts", AudioTracks: []TrackMeta{{Index: 1, Codec: "dts"}}}}}
			for pass, ms := range []int64{first, 6000 - first, first} {
				s, err := NewService(Config{Signer: newTestSigner(t), GridDurationMS: ms, Assets: assets, Segments: cache, Transcoder: timeMarker{}})
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				for _, lane := range []string{"video", "audio"} {
					w := httptest.NewRecorder()
					r := httptest.NewRequest("GET", "/", nil)
					c := ticket.Claims{SessionID: 1, AssetID: 1, MediaRevision: 1, AllowTranscode: true}
					if lane == "video" {
						err = s.ServeTranscodeSegment(r.Context(), w, r, c, 1, "720p-h264-none-1280x720-b3000-c0-d8-tm0-an-sn", 10)
					} else {
						err = s.ServeHybridAudioSegment(r.Context(), w, r, c, 1, "audio-aac-c2-a1", "audio-1", 10)
					}
					if err != nil {
						t.Fatal(err)
					}
					if got, want := w.Body.String(), fmt.Sprintf("%d:%d", 10*ms, ms); got != want {
						t.Errorf("%s grid %d: got %q want %q", lane, ms, got, want)
					}
					if hit := w.Header().Get(headerGobyCache) == "HIT"; hit != (pass == 2) {
						t.Errorf("%s pass %d unexpected hit=%t", lane, pass, hit)
					}
				}
			}
		})
	}
}

type hotObserver struct {
	timeMarker
	sessions []int64
	intent   int64
}

func (o *hotObserver) ObserveCachedSegmentIntent(id, intent int64, _ segcache.SegmentKey, _ string, _ []cmaf.SegmentSpec) {
	o.sessions = append(o.sessions, id)
	o.intent = intent
}

func TestWarmSegmentOnlyCommitsUserDemand(t *testing.T) {
	cache, err := segcache.NewRingStore(1<<20, "")
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Close()
	observer := &hotObserver{}
	svc, err := NewService(Config{Signer: newTestSigner(t), Segments: cache, Transcoder: observer})
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	for _, tc := range []struct {
		method, purpose string
		index           int
	}{{"GET", "", -1}, {"HEAD", "", 25}, {"GET", "prefetch", 25}, {"GET", "", 25}} {
		key := segcache.SegmentKey{AssetID: 12, MediaRevision: 1, ProfileHash: "video-output", Track: "video", Index: tc.index, Timeline: segcache.Timeline{GridMS: 4000}}
		if err := cache.Put(t.Context(), key, []byte("warm")); err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest(tc.method, "/", nil)
		r.Header.Set("Sec-Purpose", tc.purpose)
		w := httptest.NewRecorder()
		err := svc.serveTranscodedCMAFSegment(r.Context(), w, r, transcodedCMAFSegmentParams{sessionID: 1234, intentRevision: 7, mode: TranscodeModeWindowCMAF, key: key, segIndex: tc.index, buildReq: func(context.Context) (TranscodeRequest, error) { panic("warm demand touched origin") }})
		if err != nil || w.Header().Get(headerGobyCache) != "HIT" {
			t.Fatalf("warm hit: %v", err)
		}
	}
	if len(observer.sessions) != 1 || observer.sessions[0] != 1234 || observer.intent != 7 {
		t.Fatalf("unexpected demand %+v", observer.sessions)
	}
}

func TestGridChangeRequiresReplanningBeforeOrigin(t *testing.T) {
	svc, err := NewService(Config{Signer: newTestSigner(t), GridDurationMS: 2000})
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	token, _, err := svc.MintAssetTicket(ticket.Claims{UserID: 1, SessionID: 2, AssetID: 3, MediaRevision: 1, GridMS: 4000}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	svc.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/media/v1/assets/3/remux/video/seg/1.m4s?ticket="+token, nil))
	if w.Code != 409 {
		t.Fatalf("grid mismatch returned %d", w.Code)
	}
}
