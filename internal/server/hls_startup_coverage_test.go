package server

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/transcode"
)

func startupCoveragePlaylist(t *testing.T, durations string, ended bool) transcode.MediaPlaylist {
	t.Helper()
	var manifest strings.Builder
	manifest.WriteString("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:6\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-PLAYLIST-TYPE:EVENT\n")
	for n, duration := range strings.Fields(durations) {
		fmt.Fprintf(&manifest, "#EXTINF:%s,\nsegment-%06d.ts\n", duration, n)
	}
	if ended {
		manifest.WriteString("#EXT-X-ENDLIST\n")
	}
	playlist, err := transcode.ParseMediaPlaylist([]byte(manifest.String()))
	if err != nil {
		t.Fatal(err)
	}
	return playlist
}

func TestHLSStartupCoverageUsesSourceTimeAndRealTail(t *testing.T) {
	for _, tc := range []struct {
		name, durations string
		start           int64
		ended, covered  bool
	}{
		{"three full segments", "6 6 6", 0, false, true},
		{"three short segments", "5.99 6 6", 0, false, false},
		{"deep resume with plenty before target", "6 6 6 6 6 6 6 6 6", 42, false, false},
		{"deep resume with enough afterward", "6 6 6 6 6 6 6 6 6 6", 42, false, true},
		{"target not yet published", "6 6 6", 42, false, false},
		{"real short tail", "6 6 2", 13, true, true},
		{"same tail still open", "6 6 2", 13, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			list := startupCoveragePlaylist(t, tc.durations, tc.ended)
			if result := hlsStartupPlaylistCovered(list, tc.start*media.TicksPerSecond); result != tc.covered {
				t.Fatalf("covered=%v, want %v", result, tc.covered)
			}
		})
	}
}

func TestHLSStartupCoverageWaitUsesLatestSnapshotWithinBudget(t *testing.T) {
	for _, tc := range []struct {
		name      string
		updates   []string
		ended     bool
		readError error
		want      int
		wantWait  time.Duration
		wantError error
	}{
		{"already adequate", nil, false, nil, 3, 0, nil},
		{"grows enough", []string{"6 6", "6 6 6"}, false, nil, 3, 2 * hlsStartupCoveragePoll, nil},
		{"EOF before goal", []string{"6 3.25"}, true, nil, 2, hlsStartupCoveragePoll, nil},
		{"slow producer returns latest valid", []string{"6 6", "6 5"}, false, transcode.ErrOutputUnavailable, 2, hlsStartupCoverageWait, nil},
		{"reader capacity falls back", nil, false, transcode.ErrBusy, 1, hlsStartupCoveragePoll, nil},
		{"retired job is not served", nil, false, transcode.ErrJobCancelled, 0, hlsStartupCoveragePoll, transcode.ErrJobCancelled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				first := startupCoveragePlaylist(t, "6", false)
				if tc.wantWait == 0 {
					first = startupCoveragePlaylist(t, "6 6 6", false)
				}
				started := time.Now()
				reads := 0
				result, err := waitHLSStartupPlaylist(t.Context(), started.Add(hlsStartupCoverageWait), 0, first, func() (transcode.MediaPlaylist, error) {
					reads++
					if reads > len(tc.updates) {
						if tc.readError == nil {
							t.Fatal("an unnecessary playlist re-read occurred")
						}
						return transcode.MediaPlaylist{}, tc.readError
					}
					return startupCoveragePlaylist(t, tc.updates[reads-1], tc.ended), nil
				}, func() bool { return true })
				if !errors.Is(err, tc.wantError) || len(result.Segments) != tc.want || time.Since(started) != tc.wantWait || result.Ended != tc.ended {
					t.Fatalf("wait returned %d segments, ended=%v, in %s, error=%v", len(result.Segments), result.Ended, time.Since(started), err)
				}
			})
		})
	}
}

func TestHLSStartupCoverageCancelAndSupersede(t *testing.T) {
	for _, canceled := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			inactive := make(chan struct{})
			time.AfterFunc(time.Millisecond, func() {
				if canceled {
					cancel()
				}
				close(inactive)
			})
			started := time.Now()
			first := startupCoveragePlaylist(t, "6", false)
			result, err := waitHLSStartupPlaylist(ctx, started.Add(hlsStartupCoverageWait), 0, first, func() (transcode.MediaPlaylist, error) {
				t.Fatal("read after the wait was superseded or canceled")
				return transcode.MediaPlaylist{}, nil
			}, func() bool {
				select {
				case <-inactive:
					return false
				default:
					return true
				}
			})
			if canceled && (!errors.Is(err, context.Canceled) || time.Since(started) != time.Millisecond) ||
				!canceled && (err != nil || len(result.Segments) != 1 || time.Since(started) != hlsStartupCoveragePoll) {
				t.Fatalf("canceled=%v, got %d segments after %v: %v", canceled, len(result.Segments), time.Since(started), err)
			}
		})
	}
}

func TestHLSStartupCoverageIsBoundToOneClaimAndProducer(t *testing.T) {
	ctx := t.Context()
	tagged := context.WithValue(ctx, hlsStartupAttemptContextKey{}, "issued")
	for name, mutate := range map[string]func(*hlsSession, *hlsAdmission){
		"consumed without completed grant": func(s *hlsSession, p *hlsAdmission) { s.startupAttempt.granted = false },
		"no attempt on media request":      func(s *hlsSession, p *hlsAdmission) { p.request = ctx },
		"stale attempt":                    func(s *hlsSession, p *hlsAdmission) { s.startupAttempt.id = "another" },
		"already retried admission":        func(s *hlsSession, p *hlsAdmission) { p.revision++ },
		"expired grant":                    func(s *hlsSession, p *hlsAdmission) { s.startupAttempt.claimUntil = time.Now().Add(-1) },
		"superseded negotiation":           func(s *hlsSession, p *hlsAdmission) { s.startupNegotiation++ },
	} {
		t.Run(name, func(t *testing.T) {
			session := &hlsSession{startupNegotiation: 2, startupAttempt: &hlsStartupAttempt{
				id: "issued", negotiation: 2, firstAdmissionRevision: 3, consumed: true, granted: true, claimUntil: time.Now().Add(time.Second),
			}}
			pending := &hlsAdmission{revision: 4, request: tagged}
			mutate(session, pending)
			session.bindStartupCoverageProducerLocked(pending, "job")
			if session.startupAttempt.coverageProducer != "" {
				t.Fatal("an ineligible admission armed the coverage window")
			}
		})
	}
	synctest.Test(t, func(t *testing.T) {
		ctx := context.WithValue(t.Context(), hlsStartupAttemptContextKey{}, "issued")
		// Use a shorter lifetime to demonstrate that the wait cannot extend the
		// original receipt window, even for an HTTP caller that arrives late.
		until := time.Now().Add(140 * time.Millisecond)
		attempt := &hlsStartupAttempt{id: "issued", negotiation: 2, firstAdmissionRevision: 3, consumed: true, granted: true, claimUntil: until}
		session := &hlsSession{ctx: ctx, startupNegotiation: 2, startupAttempt: attempt, admissionRevision: 4,
			demand:    hlsPlaybackDemand{initialized: true, state: "Prepared"},
			producers: []hlsProducer{{id: "job", first: -1, ownership: &hlsProducerOwnership{}}}}
		session.bindStartupCoverageProducerLocked(&hlsAdmission{revision: 4, request: ctx}, "job")
		h := &hlsRuntime{}
		if !h.startupCoverageDeadline(context.Background(), session, "job").IsZero() || !h.startupCoverageDeadline(ctx, session, "other-job").IsZero() {
			t.Fatal("an unbound request or different producer inherited the coverage deadline")
		}
		if first := h.startupCoverageDeadline(ctx, session, "job"); first != until {
			t.Fatal("first read did not use the bounded startup deadline")
		}
		time.Sleep(40 * time.Millisecond)
		if second := h.startupCoverageDeadline(ctx, session, "job"); second != until {
			t.Fatal("a parallel read extended the deadline")
		}
		time.Sleep(101 * time.Millisecond)
		if h.startupCoverageDeadline(ctx, session, "job").After(time.Now()) {
			t.Fatal("a reload could wait again after exhausting the shared deadline")
		}
		session.admissionRevision++
		if h.startupCoverageCurrent(ctx, session, "job") {
			t.Fatal("an obsolete admission retained the coverage window")
		}
	})
}
