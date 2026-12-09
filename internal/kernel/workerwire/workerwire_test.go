package workerwire

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestAuthenticatorAndSegmentFraming(t *testing.T) {
	auth, err := NewAuthenticator(bytes.Repeat([]byte("s"), 32))
	if err != nil {
		t.Fatalf("NewAuthenticator: %v", err)
	}
	now := time.Unix(1_700_000_000, 0).UTC()
	req, _ := http.NewRequest(http.MethodPost, "http://worker:8098/worker/v1/transcode/window", nil)
	if err := auth.SignRequest(req, "worker-1", "deadbeef", now); err != nil {
		t.Fatalf("SignRequest: %v", err)
	}

	wid, err := auth.VerifyRequest(req, "deadbeef", now.Add(5*time.Second))
	if err != nil || wid != "worker-1" {
		t.Fatalf("VerifyRequest: wid=%q err=%v", wid, err)
	}
	// Replay must fail.
	if _, err := auth.VerifyRequest(req, "deadbeef", now.Add(6*time.Second)); !errors.Is(err, ErrReplayDetected) {
		t.Fatalf("expected ErrReplayDetected, got %v", err)
	}

	// Frame round-trip.
	var buf bytes.Buffer
	if err := WriteSegmentFrame(&buf, SegmentFrame{Index: -1, Data: []byte("initmp4")}); err != nil {
		t.Fatalf("Write init: %v", err)
	}
	if err := WriteSegmentFrame(&buf, SegmentFrame{Index: 0, Data: []byte("seg0m4s")}); err != nil {
		t.Fatalf("Write seg0: %v", err)
	}
	f1, err := ReadSegmentFrame(&buf)
	if err != nil || f1.Index != -1 || string(f1.Data) != "initmp4" {
		t.Fatalf("Read f1: %+v %v", f1, err)
	}
	f2, err := ReadSegmentFrame(&buf)
	if err != nil || f2.Index != 0 || string(f2.Data) != "seg0m4s" {
		t.Fatalf("Read f2: %+v %v", f2, err)
	}
	if _, err := ReadSegmentFrame(&buf); !errors.Is(err, io.EOF) {
		t.Fatalf("expected EOF, got %v", err)
	}
}

func TestWindowJobHeaderSegmentScheduleJSON(t *testing.T) {
	// Empty schedule must be omitted for wire compactness.
	emptyRaw, err := json.Marshal(WindowJobHeader{
		JobID:          "job-empty",
		Mode:           "audio_cmaf",
		InputMode:      "demux_stream",
		StartSegment:   0,
		WindowSegments: 8,
	})
	if err != nil {
		t.Fatalf("marshal empty: %v", err)
	}
	if strings.Contains(string(emptyRaw), "segment_schedule") {
		t.Fatalf("expected empty segment_schedule to be omitted, got %s", string(emptyRaw))
	}

	orig := WindowJobHeader{
		JobID:          "job-sched",
		Mode:           "audio_cmaf",
		InputMode:      "demux_stream",
		StartSegment:   2,
		WindowSegments: 8,
		SegmentSchedule: []SegmentWindow{
			{StartMS: 8120, EndMS: 11960},
			{StartMS: 11960, EndMS: 16200},
		},
	}
	raw, err := json.Marshal(orig)
	if err != nil {
		t.Fatalf("marshal schedule: %v", err)
	}
	var decoded WindowJobHeader
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal schedule: %v", err)
	}
	if len(decoded.SegmentSchedule) != 2 ||
		decoded.SegmentSchedule[0] != orig.SegmentSchedule[0] ||
		decoded.SegmentSchedule[1] != orig.SegmentSchedule[1] {
		t.Fatalf("decoded SegmentSchedule = %+v, want %+v", decoded.SegmentSchedule, orig.SegmentSchedule)
	}
}
