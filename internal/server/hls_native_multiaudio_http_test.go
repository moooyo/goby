package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/fmp4"
	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/library"
	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/playback"
	"github.com/moooyo/goby/internal/transcode"
)

func TestNativeMultiAudioHTTPMP4EndToEndAndSignedTicketAuth(t *testing.T) {
	dir := t.TempDir()
	mp4Path := filepath.Join(dir, "multi_audio.mp4")
	if err := os.WriteFile(mp4Path, buildTestSyntheticMultiAudioMP4(false), 0o600); err != nil {
		t.Fatalf("write synthetic multi-audio mp4: %v", err)
	}

	baseTime := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	now := baseTime
	srv, h, session, fdOpens := newNativeMultiAudioTestServer(t, mp4Path, "mov,mp4,m4a,3gp,3g2,mj2", "mp4", `"ma-mp4-v1"`, &now)

	mux := srv.Handler()

	basePrefix := "/emby/Videos/item-1/hls2/" + session.id + "/multiaudio/"
	ticket, err := srv.mediaTickets.Issue(MediaTicketClaims{
		SessionID:  session.principal.SessionID,
		UserID:     session.principal.User.ID,
		ItemID:     "item-1",
		PathPrefix: basePrefix,
	}, 5*time.Minute)
	if err != nil {
		t.Fatalf("Issue ticket: %v", err)
	}

	getWithTicket := func(relPath, rawTicket string) *httptest.ResponseRecorder {
		t.Helper()
		q := url.Values{MediaTicketQueryParam: {rawTicket}}
		req := httptest.NewRequest(http.MethodGet, basePrefix+relPath+"?"+q.Encode(), nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	// 1. master.m3u8 authenticated purely with signed ?goby_ticket=... (no api_key)
	recMaster := getWithTicket("master.m3u8", ticket)
	if recMaster.Code != http.StatusOK {
		t.Fatalf("GET master.m3u8 status = %d, want 200 (body=%q)", recMaster.Code, recMaster.Body.String())
	}
	masterBody := recMaster.Body.String()
	if strings.Contains(masterBody, "api_key=") {
		t.Fatalf("ticket-authenticated master.m3u8 leaked api_key:\n%s", masterBody)
	}
	for _, needle := range []string{
		"#EXTM3U",
		"#EXT-X-VERSION:7",
		"#EXT-X-INDEPENDENT-SEGMENTS",
		`#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio",NAME="English Stereo",LANGUAGE="eng",DEFAULT=YES,AUTOSELECT=YES,CHANNELS="2",URI="audio-1/main.m3u8?`,
		`#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio",NAME="Japanese 5.1",LANGUAGE="jpn",DEFAULT=NO,AUTOSELECT=YES,CHANNELS="6",URI="audio-2/main.m3u8?`,
		"#EXT-X-STREAM-INF:",
		`AUDIO="audio"`,
		"video/main.m3u8?",
		MediaTicketQueryParam + "=",
	} {
		if !strings.Contains(masterBody, needle) {
			t.Fatalf("master.m3u8 missing %q:\n%s", needle, masterBody)
		}
	}
	opensAfterMaster := fdOpens.Load()
	if opensAfterMaster != 1 {
		t.Fatalf("expected 1 file open during multi-audio indexing, got %d", opensAfterMaster)
	}

	// 2. video/main.m3u8 -> video/init.mp4 (RAM) + video/seg0.m4s (cold + warm)
	recVideoPL := getWithTicket("video/main.m3u8", ticket)
	if recVideoPL.Code != http.StatusOK {
		t.Fatalf("GET video/main.m3u8 status = %d, want 200 (body=%q)", recVideoPL.Code, recVideoPL.Body.String())
	}
	videoPL := recVideoPL.Body.String()
	if strings.Contains(videoPL, "api_key=") {
		t.Fatalf("video/main.m3u8 leaked api_key:\n%s", videoPL)
	}
	for _, needle := range []string{
		"#EXT-X-VERSION:7",
		"#EXT-X-PLAYLIST-TYPE:VOD",
		`#EXT-X-MAP:URI="init.mp4?`,
		"seg0.m4s?",
		"seg1.m4s?",
		"#EXT-X-ENDLIST",
	} {
		if !strings.Contains(videoPL, needle) {
			t.Fatalf("video/main.m3u8 missing %q:\n%s", needle, videoPL)
		}
	}

	recVideoInit := getWithTicket("video/init.mp4", ticket)
	if recVideoInit.Code != http.StatusOK {
		t.Fatalf("GET video/init.mp4 status = %d, want 200", recVideoInit.Code)
	}
	if got := recVideoInit.Header().Get("Content-Type"); got != "video/mp4" {
		t.Fatalf("video/init.mp4 Content-Type = %q, want video/mp4", got)
	}
	if fdOpens.Load() != opensAfterMaster {
		t.Fatalf("video/init.mp4 should serve from RAM with 0 extra opens; got %d vs %d", fdOpens.Load(), opensAfterMaster)
	}
	vInitTrackID, vHandler, vTimescale, _ := inspectMultiAudioInitSeg(t, recVideoInit.Body.Bytes())
	if vInitTrackID != 1 || vHandler != "vide" || vTimescale == 0 {
		t.Fatalf("video/init.mp4 mismatch: trackID=%d handler=%q timescale=%d", vInitTrackID, vHandler, vTimescale)
	}

	// Conditional ETag -> 304 Not Modified
	vInitETag := recVideoInit.Header().Get("ETag")
	if vInitETag == "" {
		t.Fatal("video/init.mp4 missing ETag")
	}
	condReq := httptest.NewRequest(http.MethodGet, basePrefix+"video/init.mp4?"+MediaTicketQueryParam+"="+url.QueryEscape(ticket), nil)
	condReq.Header.Set("If-None-Match", vInitETag)
	condRec := httptest.NewRecorder()
	mux.ServeHTTP(condRec, condReq)
	if condRec.Code != http.StatusNotModified {
		t.Fatalf("conditional video/init.mp4 status = %d, want 304", condRec.Code)
	}

	recVideoSeg0Cold := getWithTicket("video/seg0.m4s", ticket)
	if recVideoSeg0Cold.Code != http.StatusOK {
		t.Fatalf("GET video/seg0.m4s (cold) status = %d, want 200", recVideoSeg0Cold.Code)
	}
	vSeq, vTrackID, vTFDT, vSamples := inspectMultiAudioMediaSeg(t, recVideoSeg0Cold.Body.Bytes())
	if vSeq != 1 || vTrackID != 1 || vSamples == 0 {
		t.Fatalf("video/seg0.m4s mismatch: seq=%d trackID=%d samples=%d", vSeq, vTrackID, vSamples)
	}
	opensAfterVideoCold := fdOpens.Load()
	if opensAfterVideoCold != opensAfterMaster+1 {
		t.Fatalf("cold video/seg0.m4s opens = %d, want %d", opensAfterVideoCold, opensAfterMaster+1)
	}

	// Warm hit on video/seg0.m4s -> 0 extra opens
	recVideoSeg0Warm := getWithTicket("video/seg0.m4s", ticket)
	if recVideoSeg0Warm.Code != http.StatusOK || !bytes.Equal(recVideoSeg0Cold.Body.Bytes(), recVideoSeg0Warm.Body.Bytes()) {
		t.Fatalf("warm video/seg0.m4s mismatch: status=%d", recVideoSeg0Warm.Code)
	}
	if fdOpens.Load() != opensAfterVideoCold {
		t.Fatalf("warm video/seg0.m4s opened file: %d vs %d", fdOpens.Load(), opensAfterVideoCold)
	}

	// 3. audio-1/main.m3u8 -> audio-1/init.mp4 + audio-1/seg0.m4s
	recA1PL := getWithTicket("audio-1/main.m3u8", ticket)
	if recA1PL.Code != http.StatusOK {
		t.Fatalf("GET audio-1/main.m3u8 status = %d, want 200", recA1PL.Code)
	}
	recA1Init := getWithTicket("audio-1/init.mp4", ticket)
	if recA1Init.Code != http.StatusOK || recA1Init.Header().Get("Content-Type") != "audio/mp4" {
		t.Fatalf("GET audio-1/init.mp4 status=%d ct=%q", recA1Init.Code, recA1Init.Header().Get("Content-Type"))
	}
	a1InitTrackID, a1Handler, a1Timescale, a1Lang := inspectMultiAudioInitSeg(t, recA1Init.Body.Bytes())
	if a1InitTrackID != 1 || a1Handler != "soun" || a1Timescale == 0 || a1Lang != "eng" {
		t.Fatalf("audio-1/init.mp4 mismatch: trackID=%d handler=%q ts=%d lang=%q", a1InitTrackID, a1Handler, a1Timescale, a1Lang)
	}
	recA1Seg0 := getWithTicket("audio-1/seg0.m4s", ticket)
	if recA1Seg0.Code != http.StatusOK {
		t.Fatalf("GET audio-1/seg0.m4s status = %d, want 200", recA1Seg0.Code)
	}
	a1Seq, a1TrackID, a1TFDT, a1Samples := inspectMultiAudioMediaSeg(t, recA1Seg0.Body.Bytes())
	if a1Seq != 1 || a1TrackID != 1 || a1Samples == 0 {
		t.Fatalf("audio-1/seg0.m4s mismatch: seq=%d trackID=%d samples=%d", a1Seq, a1TrackID, a1Samples)
	}

	// 4. audio-2/main.m3u8 -> audio-2/init.mp4 + audio-2/seg0.m4s
	recA2PL := getWithTicket("audio-2/main.m3u8", ticket)
	if recA2PL.Code != http.StatusOK {
		t.Fatalf("GET audio-2/main.m3u8 status = %d, want 200", recA2PL.Code)
	}
	recA2Init := getWithTicket("audio-2/init.mp4", ticket)
	if recA2Init.Code != http.StatusOK || recA2Init.Header().Get("Content-Type") != "audio/mp4" {
		t.Fatalf("GET audio-2/init.mp4 status=%d ct=%q", recA2Init.Code, recA2Init.Header().Get("Content-Type"))
	}
	a2InitTrackID, a2Handler, a2Timescale, a2Lang := inspectMultiAudioInitSeg(t, recA2Init.Body.Bytes())
	if a2InitTrackID != 1 || a2Handler != "soun" || a2Timescale == 0 || a2Lang != "jpn" {
		t.Fatalf("audio-2/init.mp4 mismatch: trackID=%d handler=%q ts=%d lang=%q", a2InitTrackID, a2Handler, a2Timescale, a2Lang)
	}
	recA2Seg0 := getWithTicket("audio-2/seg0.m4s", ticket)
	if recA2Seg0.Code != http.StatusOK {
		t.Fatalf("GET audio-2/seg0.m4s status = %d, want 200", recA2Seg0.Code)
	}
	a2Seq, a2TrackID, a2TFDT, a2Samples := inspectMultiAudioMediaSeg(t, recA2Seg0.Body.Bytes())
	if a2Seq != 1 || a2TrackID != 1 || a2Samples == 0 {
		t.Fatalf("audio-2/seg0.m4s mismatch: seq=%d trackID=%d samples=%d", a2Seq, a2TrackID, a2Samples)
	}
	if bytes.Equal(recA1Seg0.Body.Bytes(), recA2Seg0.Body.Bytes()) {
		t.Fatal("audio-1 and audio-2 seg0.m4s unexpectedly produced identical bytes")
	}

	// 5. Verify shared deterministic tfdt origin across video, audio-1, and audio-2 (500ms elst delay = 5_000_000 ticks)
	vOriginTicks := (vTFDT * uint64(fmp4.TicksPerSecond)) / uint64(vTimescale)
	a1OriginTicks := (a1TFDT * uint64(fmp4.TicksPerSecond)) / uint64(a1Timescale)
	a2OriginTicks := (a2TFDT * uint64(fmp4.TicksPerSecond)) / uint64(a2Timescale)
	wantOriginTicks := uint64(500 * (fmp4.TicksPerSecond / 1000))
	if vOriginTicks != wantOriginTicks || a1OriginTicks != wantOriginTicks || a2OriginTicks != wantOriginTicks {
		t.Fatalf("tfdt origin mismatch: video=%d audio-1=%d audio-2=%d want=%d (raw tfdt v=%d a1=%d a2=%d)",
			vOriginTicks, a1OriginTicks, a2OriginTicks, wantOriginTicks, vTFDT, a1TFDT, a2TFDT)
	}

	// Verify NativeIndexCache (1 entry) & NativeSegmentRing (3 entries: video, audio:1, audio:2; 1 warm hit)
	idxMetrics, segMetrics := h.nativeRemuxMetrics()
	if idxMetrics.Entries != 1 {
		t.Fatalf("NativeIndexCache Entries = %d, want 1", idxMetrics.Entries)
	}
	if segMetrics.Entries != 3 || segMetrics.Hits != 1 {
		t.Fatalf("NativeSegmentRing metrics = %+v, want Entries=3 Hits=1", segMetrics)
	}

	// Unknown track returns 404
	if recUnknown := getWithTicket("audio-99/main.m3u8", ticket); recUnknown.Code != http.StatusNotFound {
		t.Fatalf("unknown track playlist status = %d, want 404", recUnknown.Code)
	}
	if recUnknownArt := getWithTicket("audio-99/init.mp4", ticket); recUnknownArt.Code != http.StatusNotFound {
		t.Fatalf("unknown track init status = %d, want 404", recUnknownArt.Code)
	}

	// 6. Security checks: reject tampered, wrong-path, wrong-session/user, expired, and missing credentials
	payloadB64, sigB64, _ := strings.Cut(ticket, ".")
	rawSig, _ := base64.RawURLEncoding.DecodeString(sigB64)
	rawSig[len(rawSig)-1] ^= 0x01
	tamperedSig := payloadB64 + "." + base64.RawURLEncoding.EncodeToString(rawSig)
	if rec := getWithTicket("video/seg0.m4s", tamperedSig); rec.Code != http.StatusUnauthorized {
		t.Fatalf("tampered signature status = %d, want 401", rec.Code)
	}

	rawPayload, _ := base64.RawURLEncoding.DecodeString(payloadB64)
	tamperedPayload := strings.Replace(string(rawPayload), "item-1", "item-2", 1)
	tamperedToken := base64.RawURLEncoding.EncodeToString([]byte(tamperedPayload)) + "." + sigB64
	if rec := getWithTicket("video/seg0.m4s", tamperedToken); rec.Code != http.StatusUnauthorized {
		t.Fatalf("tampered payload status = %d, want 401", rec.Code)
	}

	// Wrong PathPrefix (scoped to audio-1 only, used on video/seg0.m4s)
	audio1OnlyTicket, err := srv.mediaTickets.Issue(MediaTicketClaims{
		SessionID:  session.principal.SessionID,
		UserID:     session.principal.User.ID,
		ItemID:     "item-1",
		PathPrefix: basePrefix + "audio-1/",
	}, 5*time.Minute)
	if err != nil {
		t.Fatalf("Issue audio-1 ticket: %v", err)
	}
	if rec := getWithTicket("audio-1/seg0.m4s", audio1OnlyTicket); rec.Code != http.StatusOK {
		t.Fatalf("audio-1 scoped ticket on audio-1/seg0.m4s status = %d, want 200", rec.Code)
	}
	if rec := getWithTicket("video/seg0.m4s", audio1OnlyTicket); rec.Code != http.StatusUnauthorized {
		t.Fatalf("audio-1 scoped ticket on video/seg0.m4s status = %d, want 401", rec.Code)
	}

	// Wrong SessionID / UserID
	wrongUserTicket, err := srv.mediaTickets.Issue(MediaTicketClaims{
		SessionID:  session.principal.SessionID,
		UserID:     "other-user",
		ItemID:     "item-1",
		PathPrefix: basePrefix,
	}, 5*time.Minute)
	if err != nil {
		t.Fatalf("Issue wrong-user ticket: %v", err)
	}
	if rec := getWithTicket("master.m3u8", wrongUserTicket); rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong-user ticket status = %d, want 401", rec.Code)
	}

	// Unauthenticated request (neither Emby token nor goby_ticket) -> 401
	unauthReq := httptest.NewRequest(http.MethodGet, basePrefix+"master.m3u8", nil)
	unauthRec := httptest.NewRecorder()
	mux.ServeHTTP(unauthRec, unauthReq)
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status = %d, want 401", unauthRec.Code)
	}

	// Expired ticket -> 401
	now = baseTime.Add(6 * time.Minute)
	if rec := getWithTicket("video/seg0.m4s", ticket); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expired ticket status = %d, want 401", rec.Code)
	}
}

func TestNativeMultiAudioHTTPMKVEndToEndZeroFFmpeg(t *testing.T) {
	dir := t.TempDir()
	mkvPath := filepath.Join(dir, "multi_audio.mkv")
	if err := os.WriteFile(mkvPath, buildTestSyntheticMultiAudioMKV(), 0o600); err != nil {
		t.Fatalf("write synthetic multi-audio mkv: %v", err)
	}

	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	srv, h, session, fdOpens := newNativeMultiAudioTestServer(t, mkvPath, "matroska,webm", "mkv", `"ma-mkv-v1"`, &now)

	mux := srv.Handler()

	basePrefix := "/emby/Videos/item-1/hls2/" + session.id + "/multiaudio/"
	ticket, err := srv.mediaTickets.Issue(MediaTicketClaims{
		SessionID:  session.principal.SessionID,
		UserID:     session.principal.User.ID,
		ItemID:     "item-1",
		PathPrefix: basePrefix,
	}, 5*time.Minute)
	if err != nil {
		t.Fatalf("Issue mkv ticket: %v", err)
	}

	get := func(rel string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, basePrefix+rel+"?"+MediaTicketQueryParam+"="+url.QueryEscape(ticket), nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	recMaster := get("master.m3u8")
	if recMaster.Code != http.StatusOK {
		t.Fatalf("MKV master.m3u8 status = %d, want 200 (body=%q)", recMaster.Code, recMaster.Body.String())
	}
	if !strings.Contains(recMaster.Body.String(), "audio-1/main.m3u8?") ||
		!strings.Contains(recMaster.Body.String(), "audio-2/main.m3u8?") ||
		!strings.Contains(recMaster.Body.String(), "video/main.m3u8?") {
		t.Fatalf("unexpected MKV master.m3u8:\n%s", recMaster.Body.String())
	}

	recVInit := get("video/init.mp4")
	recVSeg0 := get("video/seg0.m4s")
	recA1Init := get("audio-1/init.mp4")
	recA1Seg0 := get("audio-1/seg0.m4s")
	recA2Init := get("audio-2/init.mp4")
	recA2Seg0 := get("audio-2/seg0.m4s")
	for name, rec := range map[string]*httptest.ResponseRecorder{
		"video/init.mp4":   recVInit,
		"video/seg0.m4s":   recVSeg0,
		"audio-1/init.mp4": recA1Init,
		"audio-1/seg0.m4s": recA1Seg0,
		"audio-2/init.mp4": recA2Init,
		"audio-2/seg0.m4s": recA2Seg0,
	} {
		if rec.Code != http.StatusOK {
			t.Fatalf("MKV %s status = %d, want 200 (body=%q)", name, rec.Code, rec.Body.String())
		}
	}

	_, vHandler, vTS, _ := inspectMultiAudioInitSeg(t, recVInit.Body.Bytes())
	_, a1Handler, a1TS, a1Lang := inspectMultiAudioInitSeg(t, recA1Init.Body.Bytes())
	_, a2Handler, a2TS, a2Lang := inspectMultiAudioInitSeg(t, recA2Init.Body.Bytes())
	if vHandler != "vide" || a1Handler != "soun" || a2Handler != "soun" || a1Lang != "eng" || a2Lang != "jpn" {
		t.Fatalf("MKV init mismatch: v=%s a1=%s/%s a2=%s/%s", vHandler, a1Handler, a1Lang, a2Handler, a2Lang)
	}

	_, vTID, vTFDT, vCnt := inspectMultiAudioMediaSeg(t, recVSeg0.Body.Bytes())
	_, a1TID, a1TFDT, a1Cnt := inspectMultiAudioMediaSeg(t, recA1Seg0.Body.Bytes())
	_, a2TID, a2TFDT, a2Cnt := inspectMultiAudioMediaSeg(t, recA2Seg0.Body.Bytes())
	if vTID != 1 || a1TID != 1 || a2TID != 1 || vCnt == 0 || a1Cnt == 0 || a2Cnt == 0 {
		t.Fatalf("MKV seg0 invalid: v=(%d,%d) a1=(%d,%d) a2=(%d,%d)", vTID, vCnt, a1TID, a1Cnt, a2TID, a2Cnt)
	}

	vOrigin := (vTFDT * uint64(fmp4.TicksPerSecond)) / uint64(vTS)
	a1Origin := (a1TFDT * uint64(fmp4.TicksPerSecond)) / uint64(a1TS)
	a2Origin := (a2TFDT * uint64(fmp4.TicksPerSecond)) / uint64(a2TS)
	if vOrigin != a1Origin || vOrigin != a2Origin {
		t.Fatalf("MKV tfdt origin mismatch: video=%d audio-1=%d audio-2=%d", vOrigin, a1Origin, a2Origin)
	}

	// Warm hit check for audio-2/seg0.m4s -> zero additional file opens
	opensBeforeWarm := fdOpens.Load()
	recA2Seg0Warm := get("audio-2/seg0.m4s")
	if recA2Seg0Warm.Code != http.StatusOK || !bytes.Equal(recA2Seg0.Body.Bytes(), recA2Seg0Warm.Body.Bytes()) {
		t.Fatalf("MKV warm audio-2/seg0.m4s mismatch: status=%d", recA2Seg0Warm.Code)
	}
	if fdOpens.Load() != opensBeforeWarm {
		t.Fatalf("MKV warm audio-2/seg0.m4s opened file: %d vs %d", fdOpens.Load(), opensBeforeWarm)
	}
	_, segMetrics := h.nativeRemuxMetrics()
	if segMetrics.Hits != 1 {
		t.Fatalf("MKV segment ring Hits = %d, want 1", segMetrics.Hits)
	}
}

func TestNativeMultiAudioSourceMutationAndUnsupportedFallback(t *testing.T) {
	t.Run("source mutation invalidates caches", func(t *testing.T) {
		dir := t.TempDir()
		mp4Path := filepath.Join(dir, "mutated_multi.mp4")
		orig := buildTestSyntheticMultiAudioMP4(false)
		if err := os.WriteFile(mp4Path, orig, 0o600); err != nil {
			t.Fatalf("write mp4: %v", err)
		}

		now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
		_, h, session, _ := newNativeMultiAudioTestServer(t, mp4Path, "mp4", "mp4", `"ma-mut-v1"`, &now)

		openSource := func(context.Context) (*os.File, library.MediaFile, func(), error) {
			f, err := os.Open(mp4Path)
			if err != nil {
				return nil, library.MediaFile{}, nil, err
			}
			return f, session.sourceFile, func() { _ = f.Close() }, nil
		}

		if _, ok, err := h.tryPrepareNativeMultiAudio(context.Background(), session, openSource); err != nil || !ok {
			t.Fatalf("tryPrepareNativeMultiAudio failed: ok=%v err=%v", ok, err)
		}
		rec0 := httptest.NewRecorder()
		if err := h.serveNativeMultiAudioArtifact(context.Background(), rec0, httptest.NewRequest(http.MethodGet, "/seg0.m4s", nil), session, "video", "seg0.m4s", openSource); err != nil {
			t.Fatalf("serve video/seg0.m4s: %v", err)
		}
		idxBefore, segBefore := h.nativeRemuxMetrics()
		if idxBefore.Entries != 1 || segBefore.Entries != 1 {
			t.Fatalf("expected 1 index and 1 segment cached, got idx=%+v seg=%+v", idxBefore, segBefore)
		}

		// Mutate file on disk
		mutated := append(append([]byte(nil), orig...), []byte("MUTATED_TRAILER")...)
		if err := os.WriteFile(mp4Path, mutated, 0o600); err != nil {
			t.Fatalf("mutate file: %v", err)
		}
		future := time.Now().Add(5 * time.Second)
		if err := os.Chtimes(mp4Path, future, future); err != nil {
			t.Fatalf("chtimes: %v", err)
		}

		rec1 := httptest.NewRecorder()
		err := h.serveNativeMultiAudioArtifact(context.Background(), rec1, httptest.NewRequest(http.MethodGet, "/seg1.m4s", nil), session, "audio-1", "seg1.m4s", openSource)
		if !errors.Is(err, library.ErrSourceChanged) {
			t.Fatalf("serve after mutation err = %v, want library.ErrSourceChanged", err)
		}

		idxAfter, segAfter := h.nativeRemuxMetrics()
		if idxAfter.Entries != 0 || segAfter.Entries != 0 {
			t.Fatalf("caches were not invalidated after mutation: idx=%+v seg=%+v", idxAfter, segAfter)
		}
		if session.getNativeMultiAudio() != nil {
			t.Fatal("session multi-audio state was not cleared after source mutation")
		}
	})

	t.Run("fragmented MP4 sets fallback cleanly", func(t *testing.T) {
		dir := t.TempDir()
		fragPath := filepath.Join(dir, "fragmented_multi.mp4")
		if err := os.WriteFile(fragPath, buildTestSyntheticMultiAudioMP4(true), 0o600); err != nil {
			t.Fatalf("write fragmented mp4: %v", err)
		}

		now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
		srv, h, session, fdOpens := newNativeMultiAudioTestServer(t, fragPath, "mp4", "mp4", `"ma-frag-v1"`, &now)

		openSource := func(context.Context) (*os.File, library.MediaFile, func(), error) {
			fdOpens.Add(1)
			f, err := os.Open(fragPath)
			if err != nil {
				return nil, library.MediaFile{}, nil, err
			}
			return f, session.sourceFile, func() { _ = f.Close() }, nil
		}

		state, ok, err := h.tryPrepareNativeMultiAudio(context.Background(), session, openSource)
		if err != nil || ok || state != nil {
			t.Fatalf("tryPrepareNativeMultiAudio(fragmented) = (%v, %v, %v), want (nil, false, nil)", state, ok, err)
		}
		if fdOpens.Load() != 1 {
			t.Fatalf("expected 1 open for fallback detection, got %d", fdOpens.Load())
		}

		// Subsequent call short-circuits with zero additional I/O
		state2, ok2, err2 := h.tryPrepareNativeMultiAudio(context.Background(), session, openSource)
		if err2 != nil || ok2 || state2 != nil {
			t.Fatalf("second tryPrepareNativeMultiAudio = (%v, %v, %v), want (nil, false, nil)", state2, ok2, err2)
		}
		if fdOpens.Load() != 1 {
			t.Fatalf("fallback session reopened source: %d", fdOpens.Load())
		}

		// HTTP route returns 415 UnsupportedMediaType when multi-audio is unsupported
		mux := http.NewServeMux()
		srv.registerHLSRoutes(mux)
		basePrefix := "/emby/Videos/item-1/hls2/" + session.id + "/multiaudio/"
		ticket, err := srv.mediaTickets.Issue(MediaTicketClaims{
			SessionID:  session.principal.SessionID,
			UserID:     session.principal.User.ID,
			ItemID:     "item-1",
			PathPrefix: basePrefix,
		}, 5*time.Minute)
		if err != nil {
			t.Fatalf("Issue ticket: %v", err)
		}
		req := httptest.NewRequest(http.MethodGet, basePrefix+"master.m3u8?"+MediaTicketQueryParam+"="+url.QueryEscape(ticket), nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnsupportedMediaType {
			t.Fatalf("unsupported multiaudio master.m3u8 status = %d, want 415 (body=%q)", rec.Code, rec.Body.String())
		}
	})
}

func TestMasterM3U8AutoMultiAudioDispatchWithMediaTicket(t *testing.T) {
	extractQuotedURI := func(t *testing.T, manifest, contains string) string {
		t.Helper()
		for _, line := range strings.Split(manifest, "\n") {
			if !strings.Contains(line, contains) {
				continue
			}
			_, after, ok := strings.Cut(line, `URI="`)
			if !ok {
				continue
			}
			uri, _, ok := strings.Cut(after, `"`)
			if ok && strings.Contains(uri, contains) {
				return uri
			}
		}
		t.Fatalf("could not find quoted URI containing %q in manifest:\n%s", contains, manifest)
		return ""
	}
	extractBareLine := func(t *testing.T, manifest, contains string) string {
		t.Helper()
		for _, line := range strings.Split(manifest, "\n") {
			trimmed := strings.TrimSpace(line)
			if trimmed != "" && !strings.HasPrefix(trimmed, "#") && strings.Contains(trimmed, contains) {
				return trimmed
			}
		}
		t.Fatalf("could not find bare URI line containing %q in manifest:\n%s", contains, manifest)
		return ""
	}
	resolveRelative := func(t *testing.T, baseRaw, refRaw string) string {
		t.Helper()
		baseURL, err := url.Parse(baseRaw)
		if err != nil {
			t.Fatalf("parse base %q: %v", baseRaw, err)
		}
		refURL, err := url.Parse(refRaw)
		if err != nil {
			t.Fatalf("parse ref %q: %v", refRaw, err)
		}
		return baseURL.ResolveReference(refURL).String()
	}

	cases := []struct {
		name          string
		filename      string
		build         func() []byte
		infoContainer string
		fileContainer string
		etag          string
		queryParam    string
	}{
		{
			name:          "synthetic MP4 auto multi-audio with goby_ticket",
			filename:      "auto_multi.mp4",
			build:         func() []byte { return buildTestSyntheticMultiAudioMP4(false) },
			infoContainer: "mov,mp4,m4a,3gp,3g2,mj2",
			fileContainer: "mp4",
			etag:          `"auto-ma-mp4-v1"`,
			queryParam:    "GobyMultiAudio=true",
		},
		{
			name:          "synthetic MKV auto multi-audio with goby_ticket",
			filename:      "auto_multi.mkv",
			build:         buildTestSyntheticMultiAudioMKV,
			infoContainer: "matroska,webm",
			fileContainer: "mkv",
			etag:          `"auto-ma-mkv-v1"`,
			queryParam:    "gobymultiaudio=TRUE",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			mediaPath := filepath.Join(dir, tc.filename)
			if err := os.WriteFile(mediaPath, tc.build(), 0o600); err != nil {
				t.Fatalf("write synthetic container: %v", err)
			}

			now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
			srv, _, session, _ := newNativeMultiAudioTestServer(t, mediaPath, tc.infoContainer, tc.fileContainer, tc.etag, &now)
			session.output = playback.Source{
				ItemID:        session.sourceFile.Item.ID,
				MediaSourceID: session.sourceFile.SourceID,
				ItemType:      session.sourceFile.Item.Type,
				Info:          *session.sourceFile.Item.Media,
			}

			var sessionActive atomic.Bool
			sessionActive.Store(true)
			var dbLookups atomic.Int64
			srv.mediaTickets.resolveSession = func(_ context.Context, sessionID, userID, _ string) (identity.Principal, error) {
				dbLookups.Add(1)
				if sessionActive.Load() && sessionID == session.principal.SessionID && userID == session.principal.User.ID {
					return session.principal, nil
				}
				return identity.Principal{}, identity.ErrUnauthorized
			}

			mux := srv.Handler()
			ticket, err := srv.mediaTickets.Issue(MediaTicketClaims{
				SessionID:  session.principal.SessionID,
				UserID:     session.principal.User.ID,
				ItemID:     "item-1",
				PathPrefix: "/emby/Videos/item-1/",
			}, 5*time.Minute)
			if err != nil {
				t.Fatalf("Issue ticket: %v", err)
			}

			masterURL := "/emby/Videos/item-1/master.m3u8?GobyHlsId=" + url.QueryEscape(session.id) +
				"&" + tc.queryParam + "&" + MediaTicketQueryParam + "=" + url.QueryEscape(ticket)
			recMaster := httptest.NewRecorder()
			mux.ServeHTTP(recMaster, httptest.NewRequest(http.MethodGet, masterURL, nil))
			if recMaster.Code != http.StatusOK {
				t.Fatalf("GET master.m3u8 status = %d, want 200 (body=%q)", recMaster.Code, recMaster.Body.String())
			}
			masterBody := recMaster.Body.String()
			if strings.Contains(masterBody, "api_key=") {
				t.Fatalf("ticket-authenticated master.m3u8 leaked api_key:\n%s", masterBody)
			}
			expectedPrefix := "hls2/" + session.id + "/multiaudio/"
			for _, needle := range []string{
				"#EXTM3U",
				"#EXT-X-VERSION:7",
				"#EXT-X-INDEPENDENT-SEGMENTS",
				`URI="` + expectedPrefix + `audio-1/main.m3u8?`,
				`URI="` + expectedPrefix + `audio-2/main.m3u8?`,
				expectedPrefix + "video/main.m3u8?",
				MediaTicketQueryParam + "=",
			} {
				if !strings.Contains(masterBody, needle) {
					t.Fatalf("master.m3u8 missing %q:\n%s", needle, masterBody)
				}
			}
			if lookups := dbLookups.Load(); lookups != 1 {
				t.Fatalf("master.m3u8 should perform 1 session lookup, got %d", lookups)
			}

			// Follow video/main.m3u8 and audio-1/main.m3u8 emitted by master.m3u8
			videoPLURL := resolveRelative(t, masterURL, extractBareLine(t, masterBody, expectedPrefix+"video/main.m3u8"))
			audio1PLURL := resolveRelative(t, masterURL, extractQuotedURI(t, masterBody, expectedPrefix+"audio-1/main.m3u8"))

			recVideoPL := httptest.NewRecorder()
			mux.ServeHTTP(recVideoPL, httptest.NewRequest(http.MethodGet, videoPLURL, nil))
			if recVideoPL.Code != http.StatusOK {
				t.Fatalf("GET %s status = %d, want 200 (body=%q)", videoPLURL, recVideoPL.Code, recVideoPL.Body.String())
			}
			if strings.Contains(recVideoPL.Body.String(), "api_key=") {
				t.Fatalf("video playlist leaked api_key:\n%s", recVideoPL.Body.String())
			}

			recAudio1PL := httptest.NewRecorder()
			mux.ServeHTTP(recAudio1PL, httptest.NewRequest(http.MethodGet, audio1PLURL, nil))
			if recAudio1PL.Code != http.StatusOK {
				t.Fatalf("GET %s status = %d, want 200 (body=%q)", audio1PLURL, recAudio1PL.Code, recAudio1PL.Body.String())
			}
			if strings.Contains(recAudio1PL.Body.String(), "api_key=") {
				t.Fatalf("audio-1 playlist leaked api_key:\n%s", recAudio1PL.Body.String())
			}

			// Fetch init.mp4 and seg0.m4s for both video and audio-1
			videoInitURL := resolveRelative(t, videoPLURL, extractQuotedURI(t, recVideoPL.Body.String(), "init.mp4"))
			videoSeg0URL := resolveRelative(t, videoPLURL, extractBareLine(t, recVideoPL.Body.String(), "seg0.m4s"))
			audio1InitURL := resolveRelative(t, audio1PLURL, extractQuotedURI(t, recAudio1PL.Body.String(), "init.mp4"))
			audio1Seg0URL := resolveRelative(t, audio1PLURL, extractBareLine(t, recAudio1PL.Body.String(), "seg0.m4s"))

			for label, targetURL := range map[string]string{
				"video/init.mp4":   videoInitURL,
				"video/seg0.m4s":   videoSeg0URL,
				"audio-1/init.mp4": audio1InitURL,
				"audio-1/seg0.m4s": audio1Seg0URL,
			} {
				rec := httptest.NewRecorder()
				mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, targetURL, nil))
				if rec.Code != http.StatusOK {
					t.Fatalf("GET %s (%s) status = %d, want 200 (body=%q)", label, targetURL, rec.Code, rec.Body.String())
				}
				switch label {
				case "video/init.mp4":
					_, hdlr, ts, _ := inspectMultiAudioInitSeg(t, rec.Body.Bytes())
					if hdlr != "vide" || ts == 0 {
						t.Fatalf("video/init.mp4 invalid: handler=%q ts=%d", hdlr, ts)
					}
				case "audio-1/init.mp4":
					_, hdlr, ts, lang := inspectMultiAudioInitSeg(t, rec.Body.Bytes())
					if hdlr != "soun" || ts == 0 || lang != "eng" {
						t.Fatalf("audio-1/init.mp4 invalid: handler=%q ts=%d lang=%q", hdlr, ts, lang)
					}
				default:
					seq, tid, _, samples := inspectMultiAudioMediaSeg(t, rec.Body.Bytes())
					if seq != 1 || tid != 1 || samples == 0 {
						t.Fatalf("%s invalid: seq=%d tid=%d samples=%d", label, seq, tid, samples)
					}
				}
			}

			// All hls2/{PlaylistId}/multiaudio/... requests must hit the zero-DB fast path.
			if lookups := dbLookups.Load(); lookups != 1 {
				t.Fatalf("expected 0 extra session DB lookups for hls2 multiaudio routes, got total %d", lookups)
			}

			// Revoked session must be rejected with 401 on master.m3u8.
			sessionActive.Store(false)
			recRevoked := httptest.NewRecorder()
			mux.ServeHTTP(recRevoked, httptest.NewRequest(http.MethodGet, masterURL, nil))
			if recRevoked.Code != http.StatusUnauthorized {
				t.Fatalf("revoked session master.m3u8 status = %d, want 401 (body=%q)", recRevoked.Code, recRevoked.Body.String())
			}
		})
	}

	t.Run("without GobyMultiAudio preserves standard single-audio master.m3u8", func(t *testing.T) {
		dir := t.TempDir()
		mp4Path := filepath.Join(dir, "standard_master.mp4")
		if err := os.WriteFile(mp4Path, buildTestSyntheticMultiAudioMP4(false), 0o600); err != nil {
			t.Fatalf("write mp4: %v", err)
		}
		now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
		srv, _, session, _ := newNativeMultiAudioTestServer(t, mp4Path, "mov,mp4", "mp4", `"std-ma-v1"`, &now)
		session.output = playback.Source{
			ItemID:        session.sourceFile.Item.ID,
			MediaSourceID: session.sourceFile.SourceID,
			ItemType:      session.sourceFile.Item.Type,
			Info:          *session.sourceFile.Item.Media,
		}
		srv.mediaTickets.resolveSession = func(_ context.Context, sessionID, userID, _ string) (identity.Principal, error) {
			if sessionID == session.principal.SessionID && userID == session.principal.User.ID {
				return session.principal, nil
			}
			return identity.Principal{}, identity.ErrUnauthorized
		}

		mux := srv.Handler()
		ticket, err := srv.mediaTickets.Issue(MediaTicketClaims{
			SessionID:  session.principal.SessionID,
			UserID:     session.principal.User.ID,
			ItemID:     "item-1",
			PathPrefix: "/emby/Videos/item-1/",
		}, 5*time.Minute)
		if err != nil {
			t.Fatalf("Issue ticket: %v", err)
		}

		for _, extra := range []string{"", "&GobyMultiAudio=false"} {
			masterURL := "/emby/Videos/item-1/master.m3u8?GobyHlsId=" + url.QueryEscape(session.id) +
				extra + "&" + MediaTicketQueryParam + "=" + url.QueryEscape(ticket)
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, masterURL, nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("GET standard master.m3u8 (%q) status = %d, want 200 (body=%q)", extra, rec.Code, rec.Body.String())
			}
			body := rec.Body.String()
			if strings.Contains(body, "multiaudio/") || strings.Contains(body, "#EXT-X-MEDIA:TYPE=AUDIO") {
				t.Fatalf("standard master.m3u8 unexpectedly emitted multi-audio:\n%s", body)
			}
			if strings.Contains(body, "api_key=") {
				t.Fatalf("ticket-authenticated standard master.m3u8 leaked api_key:\n%s", body)
			}
			wantChild := "/emby/Videos/item-1/hls2/" + session.id + "/main.m3u8?"
			if !strings.Contains(body, wantChild) || !strings.Contains(body, MediaTicketQueryParam+"=") {
				t.Fatalf("standard master.m3u8 missing %q or goby_ticket:\n%s", wantChild, body)
			}

			// Following the single-audio main.m3u8 URL works with goby_ticket and zero api_key.
			mainURL := extractBareLine(t, body, wantChild)
			recMain := httptest.NewRecorder()
			mux.ServeHTTP(recMain, httptest.NewRequest(http.MethodGet, mainURL, nil))
			if recMain.Code != http.StatusOK {
				t.Fatalf("GET single-audio main.m3u8 status = %d, want 200 (body=%q)", recMain.Code, recMain.Body.String())
			}
			mainBody := recMain.Body.String()
			if strings.Contains(mainBody, "api_key=") {
				t.Fatalf("single-audio main.m3u8 leaked api_key:\n%s", mainBody)
			}
			if !strings.Contains(mainBody, "init.mp4?") || !strings.Contains(mainBody, "seg0.m4s?") || !strings.Contains(mainBody, MediaTicketQueryParam+"=") {
				t.Fatalf("single-audio main.m3u8 missing init/seg0/goby_ticket:\n%s", mainBody)
			}
		}
	})

	t.Run("GobyMultiAudio=true on fragmented MP4 falls back cleanly to standard master.m3u8", func(t *testing.T) {
		dir := t.TempDir()
		fragPath := filepath.Join(dir, "frag_auto.mp4")
		if err := os.WriteFile(fragPath, buildTestSyntheticMultiAudioMP4(true), 0o600); err != nil {
			t.Fatalf("write fragmented mp4: %v", err)
		}
		now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
		srv, _, session, _ := newNativeMultiAudioTestServer(t, fragPath, "mov,mp4", "mp4", `"frag-auto-v1"`, &now)
		session.output = playback.Source{
			ItemID:        session.sourceFile.Item.ID,
			MediaSourceID: session.sourceFile.SourceID,
			ItemType:      session.sourceFile.Item.Type,
			Info:          *session.sourceFile.Item.Media,
		}
		srv.mediaTickets.resolveSession = func(_ context.Context, sessionID, userID, _ string) (identity.Principal, error) {
			if sessionID == session.principal.SessionID && userID == session.principal.User.ID {
				return session.principal, nil
			}
			return identity.Principal{}, identity.ErrUnauthorized
		}

		mux := srv.Handler()
		ticket, err := srv.mediaTickets.Issue(MediaTicketClaims{
			SessionID:  session.principal.SessionID,
			UserID:     session.principal.User.ID,
			ItemID:     "item-1",
			PathPrefix: "/emby/Videos/item-1/",
		}, 5*time.Minute)
		if err != nil {
			t.Fatalf("Issue ticket: %v", err)
		}

		masterURL := "/emby/Videos/item-1/master.m3u8?GobyHlsId=" + url.QueryEscape(session.id) +
			"&GobyMultiAudio=true&" + MediaTicketQueryParam + "=" + url.QueryEscape(ticket)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, masterURL, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET fallback master.m3u8 status = %d, want 200 (body=%q)", rec.Code, rec.Body.String())
		}
		body := rec.Body.String()
		if strings.Contains(body, "multiaudio/") || strings.Contains(body, "api_key=") {
			t.Fatalf("fallback master.m3u8 should be single-audio with goby_ticket:\n%s", body)
		}
		if !strings.Contains(body, "/emby/Videos/item-1/hls2/"+session.id+"/main.m3u8?") || !strings.Contains(body, MediaTicketQueryParam+"=") {
			t.Fatalf("fallback master.m3u8 missing standard child playlist URL:\n%s", body)
		}
	})
}

// --- Multi-audio test server & synthetic container builders ---

func newNativeMultiAudioTestServer(
	t *testing.T,
	filePath string,
	infoContainer string,
	fileContainer string,
	etag string,
	now *time.Time,
) (*Server, *hlsRuntime, *hlsSession, *atomic.Int64) {
	t.Helper()
	h := newNativeRemuxTestRuntime(t) // manager == nil: guarantees ZERO FFmpeg execution

	source := library.MediaFile{
		Item: library.Item{
			ID:   "item-1",
			Type: "Movie",
			Path: filePath,
			Media: &media.Info{
				Container:     infoContainer,
				DurationTicks: 4 * media.TicksPerSecond,
				Bitrate:       8_500_000,
				Streams: []media.Stream{
					{Index: 0, CodecType: "video", Codec: "h264", Width: 1280, Height: 720, Bitrate: 8_000_000, AverageFrameRate: "2/1"},
					{Index: 1, CodecType: "audio", Codec: "aac", Language: "eng", Title: "English Stereo", Channels: 2, SampleRate: 48000, IsDefault: true},
					{Index: 2, CodecType: "audio", Codec: "aac", Language: "jpn", Title: "Japanese 5.1", Channels: 6, SampleRate: 48000},
				},
			},
		},
		SourceID:  "src-1",
		Container: fileContainer,
		ETag:      etag,
	}

	session := nativeRemuxTestSession(h, source, 2)

	var fdOpens atomic.Int64
	h.verify = func(context.Context, identity.Principal, transcode.Scope, string, transcode.Plan) (*os.File, library.MediaFile, error) {
		fdOpens.Add(1)
		f, err := os.Open(filePath)
		if err != nil {
			return nil, library.MediaFile{}, err
		}
		return f, source, nil
	}
	h.verifyCached = func(context.Context, identity.Principal, transcode.Scope, string, transcode.Plan, library.MediaFile) (library.MediaFile, error) {
		return source, nil
	}

	signer, err := newMediaTicketSigner()
	if err != nil {
		t.Fatalf("newMediaTicketSigner: %v", err)
	}
	signer.now = func() time.Time { return *now }

	srv := &Server{
		log:           slog.New(slog.NewTextHandler(io.Discard, nil)),
		observability: newObservabilityRuntime(),
		hls:           h,
		mediaTickets:  signer,
	}
	h.server = srv
	return srv, h, session, &fdOpens
}

// buildTestSyntheticMultiAudioMP4 builds a self-contained 4.5s MP4 (500ms elst
// delay + 4s media across two 2s GOPs) with 1 H.264 video track and 2 AAC audio
// tracks ("eng" and "jpn").
func buildTestSyntheticMultiAudioMP4(fragmented bool) []byte {
	avcc := testSampleAVCC()
	asc := []byte{0x11, 0x90} // AAC-LC 48kHz stereo
	esds := fmp4.BuildESDSPayload(asc, 128000, 128000)

	makeAVCC4 := func(nal []byte) []byte {
		out := binary.BigEndian.AppendUint32(nil, uint32(len(nal)))
		return append(out, nal...)
	}
	vSamples := [][]byte{
		makeAVCC4([]byte{0x65, 0x01, 0x02, 0x03, 0x04}), // IDR 0
		makeAVCC4([]byte{0x41, 0x11, 0x12, 0x13}),
		makeAVCC4([]byte{0x41, 0x21, 0x22, 0x23}),
		makeAVCC4([]byte{0x41, 0x31, 0x32, 0x33}),
		makeAVCC4([]byte{0x65, 0x41, 0x42, 0x43, 0x44}), // IDR 4
		makeAVCC4([]byte{0x41, 0x51, 0x52, 0x53}),
		makeAVCC4([]byte{0x41, 0x61, 0x62, 0x63}),
		makeAVCC4([]byte{0x41, 0x71, 0x72, 0x73}),
	}
	a1Samples := make([][]byte, 8)
	a2Samples := make([][]byte, 8)
	for i := 0; i < 8; i++ {
		a1Samples[i] = []byte{0x21, 0x10, byte(i + 1), 0xAA, 0xBB, 0xCC}
		a2Samples[i] = []byte{0x21, 0x20, byte(i + 1), 0xDD, 0xEE, 0xFF}
	}

	ftyp := mp4BoxBytes("ftyp", append([]byte("isom\x00\x00\x02\x00isomiso2mp41"), nil...))
	mdatStart := len(ftyp) + 8
	var mdatPayload []byte
	vOff := uint32(mdatStart)
	for _, s := range vSamples {
		mdatPayload = append(mdatPayload, s...)
	}
	a1Off := uint32(mdatStart + len(mdatPayload))
	for _, s := range a1Samples {
		mdatPayload = append(mdatPayload, s...)
	}
	a2Off := uint32(mdatStart + len(mdatPayload))
	for _, s := range a2Samples {
		mdatPayload = append(mdatPayload, s...)
	}
	mdat := mp4BoxBytes("mdat", mdatPayload)

	var mvhd []byte
	mvhd = append(mvhd, 0, 0, 0, 0)
	mvhd = binary.BigEndian.AppendUint32(mvhd, 0)
	mvhd = binary.BigEndian.AppendUint32(mvhd, 0)
	mvhd = binary.BigEndian.AppendUint32(mvhd, 1000) // timescale
	mvhd = binary.BigEndian.AppendUint32(mvhd, 4500) // 500ms empty edit + 4000ms media
	mvhd = binary.BigEndian.AppendUint32(mvhd, 0x00010000)
	mvhd = binary.BigEndian.AppendUint16(mvhd, 0x0100)
	mvhd = append(mvhd, make([]byte, 10)...)
	mvhd = append(mvhd, testIdentityMatrix()...)
	mvhd = append(mvhd, make([]byte, 24)...)
	mvhd = binary.BigEndian.AppendUint32(mvhd, 4)

	// Shared 500ms empty edit list so all tracks align at non-zero tfdt = 500ms.
	var elst []byte
	elst = append(elst, 0, 0, 0, 0)
	elst = binary.BigEndian.AppendUint32(elst, 2)
	elst = binary.BigEndian.AppendUint32(elst, 500)
	elst = binary.BigEndian.AppendUint32(elst, 0xFFFFFFFF) // -1 empty edit
	elst = binary.BigEndian.AppendUint16(elst, 1)
	elst = binary.BigEndian.AppendUint16(elst, 0)
	elst = binary.BigEndian.AppendUint32(elst, 4000)
	elst = binary.BigEndian.AppendUint32(elst, 0)
	elst = binary.BigEndian.AppendUint16(elst, 1)
	elst = binary.BigEndian.AppendUint16(elst, 0)

	videoTrak := buildTestMultiAudioMP4Trak(1, "vide", 1000, 4000, "und", 1280, 720, 0, 0, "avc1", "avcC", avcc, elst, vSamples, 500, []uint32{1, 5}, vOff)
	audio1Trak := buildTestMultiAudioMP4Trak(2, "soun", 48000, 192000, "eng", 0, 0, 2, 48000, "mp4a", "esds", esds, elst, a1Samples, 24000, nil, a1Off)
	audio2Trak := buildTestMultiAudioMP4Trak(3, "soun", 48000, 192000, "jpn", 0, 0, 6, 48000, "mp4a", "esds", esds, elst, a2Samples, 24000, nil, a2Off)

	var moovPayload []byte
	moovPayload = append(moovPayload, mp4BoxBytes("mvhd", mvhd)...)
	moovPayload = append(moovPayload, videoTrak...)
	moovPayload = append(moovPayload, audio1Trak...)
	moovPayload = append(moovPayload, audio2Trak...)
	if fragmented {
		trex := make([]byte, 24)
		binary.BigEndian.PutUint32(trex[4:8], 1)
		moovPayload = append(moovPayload, mp4BoxBytes("mvex", mp4BoxBytes("trex", trex))...)
	}
	moov := mp4BoxBytes("moov", moovPayload)

	var out []byte
	out = append(out, ftyp...)
	out = append(out, mdat...)
	out = append(out, moov...)
	return out
}

func buildTestMultiAudioMP4Trak(
	trackID uint32,
	handler string,
	timescale, duration uint32,
	lang string,
	width, height, channels uint16,
	sampleRate uint32,
	fourCC, cfgBoxType string,
	cfgPayload []byte,
	elstPayload []byte,
	samples [][]byte,
	sampleDelta uint32,
	syncSamples []uint32,
	chunkOffset uint32,
) []byte {
	var tkhd []byte
	tkhd = append(tkhd, 0, 0, 0, 3)
	tkhd = binary.BigEndian.AppendUint32(tkhd, 0)
	tkhd = binary.BigEndian.AppendUint32(tkhd, 0)
	tkhd = binary.BigEndian.AppendUint32(tkhd, trackID)
	tkhd = binary.BigEndian.AppendUint32(tkhd, 0)
	tkhd = binary.BigEndian.AppendUint32(tkhd, duration)
	tkhd = append(tkhd, make([]byte, 8)...)
	tkhd = append(tkhd, make([]byte, 4)...)
	if handler == "soun" {
		tkhd = binary.BigEndian.AppendUint16(tkhd, 0x0100)
	} else {
		tkhd = binary.BigEndian.AppendUint16(tkhd, 0)
	}
	tkhd = binary.BigEndian.AppendUint16(tkhd, 0)
	tkhd = append(tkhd, testIdentityMatrix()...)
	tkhd = binary.BigEndian.AppendUint32(tkhd, uint32(width)<<16)
	tkhd = binary.BigEndian.AppendUint32(tkhd, uint32(height)<<16)

	var mdhd []byte
	mdhd = append(mdhd, 0, 0, 0, 0)
	mdhd = binary.BigEndian.AppendUint32(mdhd, 0)
	mdhd = binary.BigEndian.AppendUint32(mdhd, 0)
	mdhd = binary.BigEndian.AppendUint32(mdhd, timescale)
	mdhd = binary.BigEndian.AppendUint32(mdhd, duration)
	mdhd = binary.BigEndian.AppendUint16(mdhd, encodeTestMP4Lang(lang))
	mdhd = binary.BigEndian.AppendUint16(mdhd, 0)

	var hdlr []byte
	hdlr = append(hdlr, 0, 0, 0, 0)
	hdlr = binary.BigEndian.AppendUint32(hdlr, 0)
	hdlr = append(hdlr, handler...)
	hdlr = append(hdlr, make([]byte, 13)...)

	var sePayload []byte
	if handler == "vide" {
		sePayload = append(sePayload, make([]byte, 6)...)
		sePayload = binary.BigEndian.AppendUint16(sePayload, 1)
		sePayload = append(sePayload, make([]byte, 16)...)
		sePayload = binary.BigEndian.AppendUint16(sePayload, width)
		sePayload = binary.BigEndian.AppendUint16(sePayload, height)
		sePayload = binary.BigEndian.AppendUint32(sePayload, 0x00480000)
		sePayload = binary.BigEndian.AppendUint32(sePayload, 0x00480000)
		sePayload = binary.BigEndian.AppendUint32(sePayload, 0)
		sePayload = binary.BigEndian.AppendUint16(sePayload, 1)
		sePayload = append(sePayload, make([]byte, 32)...)
		sePayload = binary.BigEndian.AppendUint16(sePayload, 0x0018)
		sePayload = binary.BigEndian.AppendUint16(sePayload, 0xFFFF)
	} else {
		sePayload = append(sePayload, make([]byte, 6)...)
		sePayload = binary.BigEndian.AppendUint16(sePayload, 1)
		sePayload = append(sePayload, make([]byte, 8)...)
		sePayload = binary.BigEndian.AppendUint16(sePayload, channels)
		sePayload = binary.BigEndian.AppendUint16(sePayload, 16)
		sePayload = binary.BigEndian.AppendUint16(sePayload, 0)
		sePayload = binary.BigEndian.AppendUint16(sePayload, 0)
		sePayload = binary.BigEndian.AppendUint32(sePayload, sampleRate<<16)
	}
	sePayload = append(sePayload, mp4BoxBytes(cfgBoxType, cfgPayload)...)

	var stsd []byte
	stsd = append(stsd, 0, 0, 0, 0)
	stsd = binary.BigEndian.AppendUint32(stsd, 1)
	stsd = append(stsd, mp4BoxBytes(fourCC, sePayload)...)

	var stts []byte
	stts = append(stts, 0, 0, 0, 0)
	stts = binary.BigEndian.AppendUint32(stts, 1)
	stts = binary.BigEndian.AppendUint32(stts, uint32(len(samples)))
	stts = binary.BigEndian.AppendUint32(stts, sampleDelta)

	var stsc []byte
	stsc = append(stsc, 0, 0, 0, 0)
	stsc = binary.BigEndian.AppendUint32(stsc, 1)
	stsc = binary.BigEndian.AppendUint32(stsc, 1)
	stsc = binary.BigEndian.AppendUint32(stsc, uint32(len(samples)))
	stsc = binary.BigEndian.AppendUint32(stsc, 1)

	var stsz []byte
	stsz = append(stsz, 0, 0, 0, 0)
	stsz = binary.BigEndian.AppendUint32(stsz, 0)
	stsz = binary.BigEndian.AppendUint32(stsz, uint32(len(samples)))
	for _, s := range samples {
		stsz = binary.BigEndian.AppendUint32(stsz, uint32(len(s)))
	}

	var stco []byte
	stco = append(stco, 0, 0, 0, 0)
	stco = binary.BigEndian.AppendUint32(stco, 1)
	stco = binary.BigEndian.AppendUint32(stco, chunkOffset)

	var stblPayload []byte
	stblPayload = append(stblPayload, mp4BoxBytes("stsd", stsd)...)
	stblPayload = append(stblPayload, mp4BoxBytes("stts", stts)...)
	if len(syncSamples) > 0 {
		var stss []byte
		stss = append(stss, 0, 0, 0, 0)
		stss = binary.BigEndian.AppendUint32(stss, uint32(len(syncSamples)))
		for _, idx := range syncSamples {
			stss = binary.BigEndian.AppendUint32(stss, idx)
		}
		stblPayload = append(stblPayload, mp4BoxBytes("stss", stss)...)
	}
	stblPayload = append(stblPayload, mp4BoxBytes("stsc", stsc)...)
	stblPayload = append(stblPayload, mp4BoxBytes("stsz", stsz)...)
	stblPayload = append(stblPayload, mp4BoxBytes("stco", stco)...)

	minf := mp4BoxBytes("minf", mp4BoxBytes("stbl", stblPayload))
	var mdiaPayload []byte
	mdiaPayload = append(mdiaPayload, mp4BoxBytes("mdhd", mdhd)...)
	mdiaPayload = append(mdiaPayload, mp4BoxBytes("hdlr", hdlr)...)
	mdiaPayload = append(mdiaPayload, minf...)

	var trakPayload []byte
	trakPayload = append(trakPayload, mp4BoxBytes("tkhd", tkhd)...)
	if len(elstPayload) > 0 {
		trakPayload = append(trakPayload, mp4BoxBytes("edts", mp4BoxBytes("elst", elstPayload))...)
	}
	trakPayload = append(trakPayload, mp4BoxBytes("mdia", mdiaPayload)...)
	return mp4BoxBytes("trak", trakPayload)
}

func encodeTestMP4Lang(lang string) uint16 {
	if len(lang) != 3 {
		lang = "und"
	}
	return uint16(lang[0]-0x60)<<10 | uint16(lang[1]-0x60)<<5 | uint16(lang[2]-0x60)
}

func decodeTestMP4Lang(v uint16) string {
	return string([]byte{
		byte(((v >> 10) & 0x1F) + 0x60),
		byte(((v >> 5) & 0x1F) + 0x60),
		byte((v & 0x1F) + 0x60),
	})
}

// buildTestSyntheticMultiAudioMKV builds a minimal 4-second Matroska file with
// 1 H.264 video track and 2 AAC audio tracks ("eng" and "jpn"), 2 Clusters, and Cues.
func buildTestSyntheticMultiAudioMKV() []byte {
	ebmlHeader := testEBMLElem(0x1A45DFA3, testEBMLElem(0x4282, []byte("matroska")))

	infoEl := testEBMLElem(0x1549A966, append(
		testEBMLUintElem(0x2AD7B1, 1_000_000),
		testEBMLFloat64Elem(0x4489, 4000.0)...,
	))

	videoEntry := testEBMLElem(0xAE, bytes.Join([][]byte{
		testEBMLUintElem(0xD7, 1),
		testEBMLUintElem(0x83, 1),
		testEBMLUintElem(0x23E383, 500_000_000),
		testEBMLElem(0x86, []byte("V_MPEG4/ISO/AVC")),
		testEBMLElem(0x63A2, testSampleAVCC()),
		testEBMLElem(0xE0, append(testEBMLUintElem(0xB0, 1280), testEBMLUintElem(0xBA, 720)...)),
	}, nil))

	audio1Entry := testEBMLElem(0xAE, bytes.Join([][]byte{
		testEBMLUintElem(0xD7, 2),
		testEBMLUintElem(0x83, 2),
		testEBMLUintElem(0x23E383, 500_000_000),
		testEBMLElem(0x22B59C, []byte("eng")),
		testEBMLElem(0x86, []byte("A_AAC")),
		testEBMLElem(0x63A2, []byte{0x11, 0x90}),
		testEBMLElem(0xE1, append(testEBMLFloat64Elem(0xB5, 48000), testEBMLUintElem(0x9F, 2)...)),
	}, nil))

	audio2Entry := testEBMLElem(0xAE, bytes.Join([][]byte{
		testEBMLUintElem(0xD7, 3),
		testEBMLUintElem(0x83, 2),
		testEBMLUintElem(0x23E383, 500_000_000),
		testEBMLElem(0x22B59C, []byte("jpn")),
		testEBMLElem(0x86, []byte("A_AAC")),
		testEBMLElem(0x63A2, []byte{0x11, 0x90}),
		testEBMLElem(0xE1, append(testEBMLFloat64Elem(0xB5, 48000), testEBMLUintElem(0x9F, 2)...)),
	}, nil))

	tracksEl := testEBMLElem(0x1654AE6B, bytes.Join([][]byte{videoEntry, audio1Entry, audio2Entry}, nil))

	nal4 := func(nal []byte) []byte {
		out := binary.BigEndian.AppendUint32(nil, uint32(len(nal)))
		return append(out, nal...)
	}
	simpleBlock := func(trackNum uint64, relTS int16, key bool, payload []byte) []byte {
		b := testEBMLEncodeSize(trackNum)
		b = binary.BigEndian.AppendUint16(b, uint16(relTS))
		var flags byte
		if key {
			flags = 0x80
		}
		b = append(b, flags)
		b = append(b, payload...)
		return testEBMLElem(0xA3, b)
	}

	c0 := testEBMLElem(0x1F43B675, bytes.Join([][]byte{
		testEBMLUintElem(0xE7, 0),
		simpleBlock(1, 0, true, nal4([]byte{0x65, 0x01, 0x02, 0x03})),
		simpleBlock(2, 0, true, []byte{0x21, 0x01, 0xAA, 0xBB}),
		simpleBlock(3, 0, true, []byte{0x21, 0x11, 0xCC, 0xDD}),
		simpleBlock(1, 500, false, nal4([]byte{0x41, 0x11, 0x12})),
		simpleBlock(2, 500, true, []byte{0x21, 0x02, 0xAA, 0xBB}),
		simpleBlock(3, 500, true, []byte{0x21, 0x12, 0xCC, 0xDD}),
		simpleBlock(1, 1000, false, nal4([]byte{0x41, 0x21, 0x22})),
		simpleBlock(2, 1000, true, []byte{0x21, 0x03, 0xAA, 0xBB}),
		simpleBlock(3, 1000, true, []byte{0x21, 0x13, 0xCC, 0xDD}),
		simpleBlock(1, 1500, false, nal4([]byte{0x41, 0x31, 0x32})),
		simpleBlock(2, 1500, true, []byte{0x21, 0x04, 0xAA, 0xBB}),
		simpleBlock(3, 1500, true, []byte{0x21, 0x14, 0xCC, 0xDD}),
	}, nil))

	c1 := testEBMLElem(0x1F43B675, bytes.Join([][]byte{
		testEBMLUintElem(0xE7, 2000),
		simpleBlock(1, 0, true, nal4([]byte{0x65, 0x41, 0x42, 0x43})),
		simpleBlock(2, 0, true, []byte{0x21, 0x05, 0xAA, 0xBB}),
		simpleBlock(3, 0, true, []byte{0x21, 0x15, 0xCC, 0xDD}),
		simpleBlock(1, 500, false, nal4([]byte{0x41, 0x51, 0x52})),
		simpleBlock(2, 500, true, []byte{0x21, 0x06, 0xAA, 0xBB}),
		simpleBlock(3, 500, true, []byte{0x21, 0x16, 0xCC, 0xDD}),
		simpleBlock(1, 1000, false, nal4([]byte{0x41, 0x61, 0x62})),
		simpleBlock(2, 1000, true, []byte{0x21, 0x07, 0xAA, 0xBB}),
		simpleBlock(3, 1000, true, []byte{0x21, 0x17, 0xCC, 0xDD}),
		simpleBlock(1, 1500, false, nal4([]byte{0x41, 0x71, 0x72})),
		simpleBlock(2, 1500, true, []byte{0x21, 0x08, 0xAA, 0xBB}),
		simpleBlock(3, 1500, true, []byte{0x21, 0x18, 0xCC, 0xDD}),
	}, nil))

	cuePoint := func(cueTime, trackNum, clusterPos uint64) []byte {
		tp := append(testEBMLUintElem(0xF7, trackNum), testEBMLUintElem(0xF1, clusterPos)...)
		return testEBMLElem(0xBB, append(testEBMLUintElem(0xB3, cueTime), testEBMLElem(0xB7, tp)...))
	}

	c0Pos := uint64(len(infoEl) + len(tracksEl))
	c1Pos := c0Pos + uint64(len(c0))
	cuesEl := testEBMLElem(0x1C53BB6B, append(cuePoint(0, 1, c0Pos), cuePoint(2000, 1, c1Pos)...))

	segPayload := bytes.Join([][]byte{infoEl, tracksEl, c0, c1, cuesEl}, nil)
	segment := testEBMLElem(0x18538067, segPayload)
	return append(ebmlHeader, segment...)
}

// --- Lightweight MP4 box tree inspectors for CMAF verification ---

type testMP4Box struct {
	typ      string
	payload  []byte
	children []testMP4Box
}

func parseTestMP4Boxes(t *testing.T, data []byte) []testMP4Box {
	t.Helper()
	var boxes []testMP4Box
	pos := 0
	for pos+8 <= len(data) {
		sz := int(binary.BigEndian.Uint32(data[pos : pos+4]))
		typ := string(data[pos+4 : pos+8])
		if sz < 8 || pos+sz > len(data) {
			t.Fatalf("malformed MP4 box %q at %d (size=%d len=%d)", typ, pos, sz, len(data))
		}
		payload := data[pos+8 : pos+sz]
		box := testMP4Box{typ: typ, payload: payload}
		switch typ {
		case "moov", "trak", "mdia", "mvex", "moof", "traf":
			box.children = parseTestMP4Boxes(t, payload)
		}
		boxes = append(boxes, box)
		pos += sz
	}
	if pos != len(data) {
		t.Fatalf("trailing %d bytes after MP4 boxes", len(data)-pos)
	}
	return boxes
}

func findTestMP4Box(boxes []testMP4Box, typ string) *testMP4Box {
	for i := range boxes {
		if boxes[i].typ == typ {
			return &boxes[i]
		}
	}
	return nil
}

func inspectMultiAudioInitSeg(t *testing.T, initBytes []byte) (trackID uint32, handler string, timescale uint32, lang string) {
	t.Helper()
	top := parseTestMP4Boxes(t, initBytes)
	if len(top) != 2 || top[0].typ != "ftyp" || top[1].typ != "moov" {
		t.Fatalf("unexpected init boxes: %v", topLevelMP4BoxTypes(t, initBytes))
	}
	moov := top[1]
	var traks []testMP4Box
	for _, b := range moov.children {
		if b.typ == "trak" {
			traks = append(traks, b)
		}
	}
	if len(traks) != 1 {
		t.Fatalf("expected exactly 1 trak in demuxed init.mp4, got %d", len(traks))
	}
	tkhd := findTestMP4Box(traks[0].children, "tkhd")
	if tkhd == nil || len(tkhd.payload) < 16 {
		t.Fatal("missing tkhd")
	}
	if tkhd.payload[0] == 1 {
		trackID = binary.BigEndian.Uint32(tkhd.payload[20:24])
	} else {
		trackID = binary.BigEndian.Uint32(tkhd.payload[12:16])
	}
	mdia := findTestMP4Box(traks[0].children, "mdia")
	if mdia == nil {
		t.Fatal("missing mdia")
	}
	mdhd := findTestMP4Box(mdia.children, "mdhd")
	if mdhd == nil || len(mdhd.payload) < 22 {
		t.Fatal("missing mdhd")
	}
	if mdhd.payload[0] == 1 {
		timescale = binary.BigEndian.Uint32(mdhd.payload[20:24])
		lang = decodeTestMP4Lang(binary.BigEndian.Uint16(mdhd.payload[32:34]))
	} else {
		timescale = binary.BigEndian.Uint32(mdhd.payload[12:16])
		lang = decodeTestMP4Lang(binary.BigEndian.Uint16(mdhd.payload[20:22]))
	}
	hdlr := findTestMP4Box(mdia.children, "hdlr")
	if hdlr == nil || len(hdlr.payload) < 12 {
		t.Fatal("missing hdlr")
	}
	handler = string(hdlr.payload[8:12])
	return trackID, handler, timescale, lang
}

func inspectMultiAudioMediaSeg(t *testing.T, segBytes []byte) (seq uint32, trackID uint32, tfdt uint64, sampleCount uint32) {
	t.Helper()
	top := parseTestMP4Boxes(t, segBytes)
	if len(top) != 3 || top[0].typ != "styp" || top[1].typ != "moof" || top[2].typ != "mdat" {
		t.Fatalf("unexpected media segment boxes: %v", topLevelMP4BoxTypes(t, segBytes))
	}
	moof := top[1]
	mfhd := findTestMP4Box(moof.children, "mfhd")
	if mfhd == nil || len(mfhd.payload) < 8 {
		t.Fatal("missing mfhd")
	}
	seq = binary.BigEndian.Uint32(mfhd.payload[4:8])

	var trafs []testMP4Box
	for _, b := range moof.children {
		if b.typ == "traf" {
			trafs = append(trafs, b)
		}
	}
	if len(trafs) != 1 {
		t.Fatalf("expected 1 traf in demuxed segment, got %d", len(trafs))
	}
	tfhd := findTestMP4Box(trafs[0].children, "tfhd")
	if tfhd == nil || len(tfhd.payload) < 8 {
		t.Fatal("missing tfhd")
	}
	trackID = binary.BigEndian.Uint32(tfhd.payload[4:8])

	tfdtBox := findTestMP4Box(trafs[0].children, "tfdt")
	if tfdtBox == nil || len(tfdtBox.payload) < 12 || tfdtBox.payload[0] != 1 {
		t.Fatal("missing or non-v1 tfdt")
	}
	tfdt = binary.BigEndian.Uint64(tfdtBox.payload[4:12])

	trun := findTestMP4Box(trafs[0].children, "trun")
	if trun == nil || len(trun.payload) < 8 {
		t.Fatal("missing trun")
	}
	sampleCount = binary.BigEndian.Uint32(trun.payload[4:8])
	return seq, trackID, tfdt, sampleCount
}
