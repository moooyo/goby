package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/kernel/ffmpeg"
	"github.com/moooyo/goby/internal/kernel/mediaframe"
	"github.com/moooyo/goby/internal/kernel/workerwire"
)

func TestWorkerCompletedWindowReuseAcrossNodes(t *testing.T) {
	auth, err := workerwire.NewAuthenticator([]byte(testSharedSecret))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	calls := 0
	incomplete := false
	executor := &mockStreamExecutor{fn: func(_ context.Context, job workerwire.WindowJobHeader, _ io.Reader, emit MediaFrameEmitter) error {
		calls++
		if err := emit(mediaframe.Header{Type: mediaframe.TypeInit, SegIndex: mediaframe.NoSegment, PartIndex: mediaframe.NoPart}, []byte("init")); err != nil || incomplete {
			return err
		}
		return emit(mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagFinalPart, SegIndex: uint32(job.StartSegment)}, []byte(fmt.Sprintf("encode-%d", calls)))
	}}
	srv := NewWorkerServer(testConfig(1), auth, ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware}, executor, testLogger())
	srv.nowFunc = func() time.Time { return now }
	job := workerwire.WindowJobHeader{DatasetGeneration: "sample", AssetID: 42, MediaRevision: 1, StreamKey: "audio", Mode: modeAudioCMAF, InputMode: inputModeRangeURL, StartSegment: 2, WindowSegments: 1, AudioSpec: &ffmpeg.AudioTranscodeSpec{AudioStreamIndex: 1, AudioCodec: "aac"}}
	run := func(id int64, want int) []byte {
		t.Helper()
		job.SessionID = id
		job.JobID = fmt.Sprintf("job-%d", id)
		job.SourceRangeURL = fmt.Sprintf("http://node-%d/media/v1/assets/42/direct", id)
		r := signedTranscodeRequest(t, auth, "http://worker/worker/v1/transcode/window", fmt.Sprintf("node-%d", id), job, nil, now)
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, r)
		if w.Code != 200 || calls != want {
			t.Fatalf("request %d: status %d, encodes %d, want %d", id, w.Code, calls, want)
		}
		return w.Body.Bytes()
	}
	first := run(1, 1)
	if got := run(2, 1); !bytes.Equal(first, got) || len(readAllFrames(t, bytes.NewReader(got))) != 2 {
		t.Fatal("cached window differed")
	}
	now = now.Add(time.Minute)
	run(3, 2)
	job.DatasetGeneration = "restored"
	run(4, 3)
	job.MediaRevision++
	run(5, 4)
	job.AudioSpec.BitrateBPS = 96000
	incomplete = true
	run(6, 5)
	incomplete = false
	run(7, 6)
	run(8, 6)
	job.DatasetGeneration = ""
	run(9, 7)
	run(10, 8)
}
