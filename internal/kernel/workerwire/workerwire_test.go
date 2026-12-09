package workerwire

import (
	"bytes"
	"errors"
	"io"
	"net/http"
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
