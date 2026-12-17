package mediaplane

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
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

func TestFixedGridHLSAndMediaAgreeAtWindowTail(t *testing.T) {
	const (
		originMS = 5_500
		gridMS   = 3_000
	)
	fixture := buildVariableGOPSyntheticAVMP4([]int{5, 6, 3})
	backend, err := storage.NewMemoryBackendFromMap(map[string][]byte{"film.mp4": fixture})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = backend.Close() })
	asset := AssetMeta{
		AssetID: 1, LibraryID: 1, MediaRevision: 1, DurationMS: 14_000,
		Container: "mp4", RelPath: "film.mp4", FileSize: int64(len(fixture)),
	}
	transcoder := &progressiveChunkFlushingTranscoder{parts: [][]byte{[]byte("media")}}
	svc, err := NewService(Config{
		Signer: newTestSigner(t), GridDurationMS: gridMS, Transcoder: transcoder, RemuxEngine: newTestRemuxEngine(),
		Assets: &mapAssetResolver{backend: backend, assets: map[int64]AssetMeta{asset.AssetID: asset}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	handler := svc.Handler()
	for _, tc := range []struct {
		tailMS    int64
		lastStart int64
		count     int
		lastEXT   string
	}{
		{249, 3_000, 2, "3.249"},
		{250, 6_000, 3, "0.250"},
	} {
		t.Run(strconv.FormatInt(tc.tailMS, 10), func(t *testing.T) {
			durationMS := 2*gridMS + tc.tailMS
			token, _, err := svc.MintAssetTicket(ticket.Claims{
				UserID: 1, SessionID: 1, AssetID: asset.AssetID, MediaRevision: asset.MediaRevision, AllowTranscode: true,
				GridMS: gridMS, FixedAudioGrid: true, SegmentStartMS: originMS, SegmentEndMS: originMS + durationMS,
			}, time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			for _, lane := range []struct {
				path string
				mode string
			}{
				{"transcode/720p-h264", TranscodeModeWindowCMAF},
				{"hybrid/audio-aac-2ch/audio/audio-1", TranscodeModeAudioCMAF},
				{"remux/audio-1", ""},
			} {
				t.Run(lane.path, func(t *testing.T) {
					base := "/media/v1/assets/1/" + lane.path + "/"
					playlistURL := base + "main.m3u8?ticket=" + token + "&start_ms=6000"
					playlist := fetchHLSBody(t, handler, playlistURL)
					if !strings.Contains(playlist, "#EXT-X-START:TIME-OFFSET=6.000,PRECISE=YES\n") {
						t.Fatal("window-relative resume offset not advertised")
					}
					lastIndex := strconv.Itoa(tc.count - 1)
					if n := strings.Count(playlist, "#EXTINF:"); n != tc.count ||
						!strings.Contains(playlist, "#EXTINF:"+tc.lastEXT+",\nseg/"+lastIndex+".m4s?ticket="+token+"\n") {
						t.Fatalf("playlist has unexpected fixed-grid tail:\n%s", playlist)
					}
					assertSegment := func(uri string) *httptest.ResponseRecorder {
						t.Helper()
						w := httptest.NewRecorder()
						handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, uri, nil))
						h := w.Header()
						if w.Code != http.StatusOK || h.Get(headerGobySegIndex) != lastIndex ||
							h.Get(headerGobySegCount) != strconv.Itoa(tc.count) || h.Get(headerGobySegEndMS) != strconv.FormatInt(durationMS, 10) {
							t.Fatalf("unexpected segment status=%d headers=%v", w.Code, h)
						}
						return w
					}
					seek := assertSegment(base + "seg/at.m4s?from_ms=6000&ticket=" + token)
					numbered := assertSegment(base + "seg/" + lastIndex + ".m4s?ticket=" + token)
					if seek.Body.String() != numbered.Body.String() || numbered.Header().Get(headerGobyCache) != "HIT" {
						t.Fatal("numbered HLS segment must reuse the seek result")
					}
					if lane.mode != "" {
						req := transcoder.lastReq
						if req.Mode != lane.mode || !req.SeekByTime || req.StartMS != originMS+tc.lastStart ||
							req.DurationMS != durationMS-tc.lastStart || req.GridMS != gridMS || len(req.SegmentSchedule) != 0 {
							t.Fatalf("wrong worker window: mode=%s start=%d duration=%d grid=%d", req.Mode, req.StartMS, req.DurationMS, req.GridMS)
						}
					} else {
						moof := extractFirstTopLevelBox(seek.Body.Bytes(), "moof")
						if tfdt, ok := firstTFDTBaseDecodeTime(moof); !ok || tfdt != uint64((originMS+tc.lastStart)*48) {
							t.Fatalf("wrong source timestamp for copied audio: tfdt=%d present=%t", tfdt, ok)
						}
					}
					w := httptest.NewRecorder()
					handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, base+"seg/"+strconv.Itoa(tc.count)+".m4s?ticket="+token, nil))
					if w.Code != http.StatusNotFound {
						t.Fatalf("past-EOF segment returned %d, want 404", w.Code)
					}
				})
			}
		})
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
	for _, path := range []string{"remux/video/main.m3u8", "remux/video/seg/1.m4s"} {
		w := httptest.NewRecorder()
		svc.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/media/v1/assets/3/"+path+"?ticket="+token, nil))
		if w.Code != http.StatusConflict {
			t.Fatalf("grid mismatch for %s returned %d", path, w.Code)
		}
	}
}
