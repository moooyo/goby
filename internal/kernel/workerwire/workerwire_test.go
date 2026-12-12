package workerwire

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/kernel/ffmpeg"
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

func TestParseKeyRingAndMultiEpochRotation(t *testing.T) {
	sec1 := strings.Repeat("a", 32)
	sec2 := "k2:with:colons:" + strings.Repeat("b", 20)
	sec3 := strings.Repeat("c", 32)

	// Fallback secret -> epoch 1.
	ring1, err := ParseKeyRing("", sec1)
	if err != nil {
		t.Fatalf("ParseKeyRing fallback: %v", err)
	}
	if ring1.ActiveEpoch != 1 || string(ring1.Keys[1]) != sec1 {
		t.Fatalf("unexpected fallback ring: %+v", ring1)
	}

	// Multi-epoch string selects highest epoch.
	ring12, err := ParseKeyRing("1:"+sec1+", 2:"+sec2, "")
	if err != nil {
		t.Fatalf("ParseKeyRing multi: %v", err)
	}
	if ring12.ActiveEpoch != 2 || len(ring12.Keys) != 2 || string(ring12.Keys[2]) != sec2 {
		t.Fatalf("unexpected ring12: %+v", ring12)
	}

	// Invalid key rings fail cleanly.
	for _, raw := range []string{"", "bad-entry", "0:" + sec1, "1:short", "2:" + sec1 + ",2:" + sec3} {
		if _, err := ParseKeyRing(raw, ""); err == nil {
			t.Fatalf("expected error for raw=%q", raw)
		}
	}

	now := time.Unix(1_700_000_000, 0).UTC()
	oldAuth, err := NewAuthenticator([]byte(sec1))
	if err != nil {
		t.Fatalf("oldAuth: %v", err)
	}
	rollingAuth, err := NewAuthenticatorWithKeyRing(ring12)
	if err != nil {
		t.Fatalf("rollingAuth: %v", err)
	}

	// 1. Old sender (epoch 1) -> rolling receiver (epochs 1 & 2) succeeds.
	reqFromOld, _ := http.NewRequest(http.MethodPost, "http://worker:8098/worker/v1/transcode/window", nil)
	if err := oldAuth.SignRequest(reqFromOld, "worker-old", "hash1", now); err != nil {
		t.Fatalf("old SignRequest: %v", err)
	}
	if got := reqFromOld.Header.Get(HeaderKeyEpoch); got != "1" {
		t.Fatalf("HeaderKeyEpoch = %q, want 1", got)
	}
	if wid, err := rollingAuth.VerifyRequest(reqFromOld, "hash1", now.Add(time.Second)); err != nil || wid != "worker-old" {
		t.Fatalf("rolling VerifyRequest(old): wid=%q err=%v", wid, err)
	}

	// 2. Missing X-Goby-Key-Epoch header still verifies by trying active then all keys in ring.
	reqHeaderless, _ := http.NewRequest(http.MethodPost, "http://worker:8098/worker/v1/transcode/window", nil)
	if err := oldAuth.SignRequest(reqHeaderless, "worker-legacy", "hash2", now); err != nil {
		t.Fatalf("legacy SignRequest: %v", err)
	}
	reqHeaderless.Header.Del(HeaderKeyEpoch)
	if wid, err := rollingAuth.VerifyRequest(reqHeaderless, "hash2", now.Add(time.Second)); err != nil || wid != "worker-legacy" {
		t.Fatalf("rolling VerifyRequest(headerless): wid=%q err=%v", wid, err)
	}

	// 3. Rolling sender (active epoch 2) sets X-Goby-Key-Epoch: 2 and verifies on rolling receiver.
	reqFromNew, _ := http.NewRequest(http.MethodPost, "http://worker:8098/worker/v1/transcode/window", nil)
	if err := rollingAuth.SignRequest(reqFromNew, "worker-new", "hash3", now); err != nil {
		t.Fatalf("new SignRequest: %v", err)
	}
	if got := reqFromNew.Header.Get(HeaderKeyEpoch); got != "2" {
		t.Fatalf("HeaderKeyEpoch = %q, want 2", got)
	}
	if wid, err := rollingAuth.VerifyRequest(reqFromNew, "hash3", now.Add(time.Second)); err != nil || wid != "worker-new" {
		t.Fatalf("rolling VerifyRequest(new): wid=%q err=%v", wid, err)
	}

	// 4. Live Rotate dropping epoch 1 rejects epoch 1 requests while keeping epoch 2 valid.
	ring23, err := ParseKeyRing("3:"+sec3+",2:"+sec2, "")
	if err != nil {
		t.Fatalf("ParseKeyRing 23: %v", err)
	}
	if err := rollingAuth.Rotate(ring23); err != nil {
		t.Fatalf("Rotate: %v", err)
	}
	reqOldAfterDrop, _ := http.NewRequest(http.MethodPost, "http://worker:8098/worker/v1/transcode/window", nil)
	if err := oldAuth.SignRequest(reqOldAfterDrop, "worker-old", "hash4", now); err != nil {
		t.Fatalf("old SignRequest after drop: %v", err)
	}
	if _, err := rollingAuth.VerifyRequest(reqOldAfterDrop, "hash4", now.Add(time.Second)); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized after epoch 1 dropped, got %v", err)
	}

	// Request signed by active epoch 3 sets X-Goby-Key-Epoch: 3.
	reqEpoch3, _ := http.NewRequest(http.MethodPost, "http://worker:8098/worker/v1/transcode/window", nil)
	if err := rollingAuth.SignRequest(reqEpoch3, "worker-3", "hash5", now); err != nil {
		t.Fatalf("epoch 3 SignRequest: %v", err)
	}
	if got := reqEpoch3.Header.Get(HeaderKeyEpoch); got != "3" {
		t.Fatalf("HeaderKeyEpoch = %q, want 3", got)
	}
	if wid, err := rollingAuth.VerifyRequest(reqEpoch3, "hash5", now.Add(time.Second)); err != nil || wid != "worker-3" {
		t.Fatalf("VerifyRequest(epoch 3): wid=%q err=%v", wid, err)
	}
}

func TestMaxFrameSize64MiB(t *testing.T) {
	if maxFrameSize != 64<<20 {
		t.Fatalf("maxFrameSize = %d, want %d", maxFrameSize, 64<<20)
	}
	// Reject payload > 64 MiB without allocating 64 MiB during read header validation.
	hdr := []byte{0, 0, 0, 1, 0x04, 0x00, 0x00, 0x01} // index=1, length=64MiB+1
	if _, err := ReadSegmentFrame(bytes.NewReader(hdr)); !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("ReadSegmentFrame(64MiB+1) = %v, want ErrFrameTooLarge", err)
	}
}

func TestPartialChunkFrameRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	framesIn := []SegmentFrame{
		{Index: -1, Data: []byte("init")},
		{Index: 3, Flags: FlagPartialChunk, Data: []byte("chunk0")},
		{Index: 3, Flags: FlagPartialChunk | FlagMediaFrame, Data: []byte("hdr32+chunk1")},
		{Index: 3, Flags: FlagMediaFrame, Data: []byte("hdr32+chunk2")},
		{Index: 3, Flags: 0, Data: nil},
	}
	for _, f := range framesIn {
		if err := WriteSegmentFrame(&buf, f); err != nil {
			t.Fatalf("WriteSegmentFrame(%+v): %v", f, err)
		}
	}
	for i, want := range framesIn {
		got, err := ReadSegmentFrame(&buf)
		if err != nil {
			t.Fatalf("ReadSegmentFrame[%d]: %v", i, err)
		}
		if got.Index != want.Index || got.Flags != want.Flags || got.IsFinal() != want.IsFinal() || got.IsMediaFrame() != want.IsMediaFrame() || string(got.Data) != string(want.Data) {
			t.Fatalf("frame[%d] = %+v, want %+v", i, got, want)
		}
	}
	if _, err := ReadSegmentFrame(&buf); !errors.Is(err, io.EOF) {
		t.Fatalf("expected EOF, got %v", err)
	}
}

func TestTerminalControlFramesRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	framesIn := []SegmentFrame{
		{Index: -1, Data: []byte("init")},
		{Index: 0, Flags: 0, Data: []byte("seg0")},
		{Index: -1, Flags: FlagStreamEndOK},
		{Index: -1, Flags: FlagStreamError, Data: []byte("ffmpeg exited with code 1")},
	}
	for _, f := range framesIn {
		if err := WriteSegmentFrame(&buf, f); err != nil {
			t.Fatalf("WriteSegmentFrame(%+v): %v", f, err)
		}
	}

	for i, want := range framesIn {
		got, err := ReadSegmentFrame(&buf)
		if err != nil {
			t.Fatalf("ReadSegmentFrame[%d]: %v", i, err)
		}
		if got.Index != want.Index || got.Flags != want.Flags || string(got.Data) != string(want.Data) {
			t.Fatalf("frame[%d] = %+v, want %+v", i, got, want)
		}
		if got.IsStreamEndOK() != (want.Flags&FlagStreamEndOK != 0) {
			t.Fatalf("frame[%d].IsStreamEndOK() = %v", i, got.IsStreamEndOK())
		}
		if got.IsStreamError() != (want.Flags&FlagStreamError != 0) {
			t.Fatalf("frame[%d].IsStreamError() = %v", i, got.IsStreamError())
		}
	}
	if _, err := ReadSegmentFrame(&buf); !errors.Is(err, io.EOF) {
		t.Fatalf("expected EOF, got %v", err)
	}
}

func TestVerifyRequestHeadersAndBoundedNonceEviction(t *testing.T) {
	auth, err := NewAuthenticator(bytes.Repeat([]byte("k"), 32))
	if err != nil {
		t.Fatalf("NewAuthenticator: %v", err)
	}
	now := time.Unix(1_700_000_000, 0).UTC()

	// SignRequest attaches X-Goby-Content-SHA256 and VerifyRequestHeaders validates it pre-body.
	req, _ := http.NewRequest(http.MethodPut, "http://peer:8096/internal/v1/segments/1/1/p/v/0", nil)
	const digest = "abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789"
	if err := auth.SignRequest(req, "node-a", digest, now); err != nil {
		t.Fatalf("SignRequest: %v", err)
	}
	if got := req.Header.Get(HeaderContentSHA256); got != digest {
		t.Fatalf("HeaderContentSHA256 = %q, want %q", got, digest)
	}

	// Tampering with declared digest before verification must fail HMAC check.
	tampered := req.Clone(req.Context())
	tampered.Header.Set(HeaderContentSHA256, strings.Repeat("0", 64))
	if _, _, err := auth.VerifyRequestHeaders(tampered, now); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("VerifyRequestHeaders(tampered) = %v, want ErrUnauthorized", err)
	}

	wid, gotDigest, err := auth.VerifyRequestHeaders(req, now)
	if err != nil || wid != "node-a" || gotDigest != digest {
		t.Fatalf("VerifyRequestHeaders = (%q, %q, %v)", wid, gotDigest, err)
	}
	if _, _, err := auth.VerifyRequestHeaders(req, now); !errors.Is(err, ErrReplayDetected) {
		t.Fatalf("replay VerifyRequestHeaders = %v, want ErrReplayDetected", err)
	}

	// Insert > 8,192 unique nonces within the skew window and verify each shard stays bounded <= nonceShardCap.
	for i := 0; i < 8500; i++ {
		r, _ := http.NewRequest(http.MethodGet, "http://peer:8096/internal/v1/segments/1/1/p/v/0", nil)
		if err := auth.SignRequest(r, "node-a", "", now); err != nil {
			t.Fatalf("SignRequest[%d]: %v", i, err)
		}
		if _, err := auth.VerifyRequest(r, "", now); err != nil {
			t.Fatalf("VerifyRequest[%d]: %v", i, err)
		}
	}
	total := 0
	for i := range auth.shards {
		auth.shards[i].mu.Lock()
		n := len(auth.shards[i].entries)
		auth.shards[i].mu.Unlock()
		if n > nonceShardCap {
			t.Fatalf("shard[%d] len=%d exceeds nonceShardCap=%d", i, n, nonceShardCap)
		}
		total += n
	}
	if total == 0 || total > nonceShards*nonceShardCap {
		t.Fatalf("unexpected total cached nonces=%d", total)
	}
}

func TestBurnSubtitlePreambleFraming(t *testing.T) {
	subPayload := bytes.Repeat([]byte("Dialogue: 0,0:00:01.00,0:00:03.00,Default,,0,0,0,,Line\n"), 2500) // >125 KiB
	demuxTail := []byte("MATROSKA-DEMUX-STREAM-PAYLOAD")

	encoded, err := EncodeBurnSubtitlePreamble(subPayload)
	if err != nil {
		t.Fatalf("EncodeBurnSubtitlePreamble: %v", err)
	}
	if len(encoded) != 4+len(subPayload) {
		t.Fatalf("encoded len = %d, want %d", len(encoded), 4+len(subPayload))
	}

	var wire bytes.Buffer
	if err := WriteBurnSubtitlePreamble(&wire, subPayload); err != nil {
		t.Fatalf("WriteBurnSubtitlePreamble: %v", err)
	}
	if !bytes.Equal(wire.Bytes(), encoded) {
		t.Fatal("WriteBurnSubtitlePreamble output differs from EncodeBurnSubtitlePreamble")
	}
	wire.Write(demuxTail)

	gotSub, err := ReadBurnSubtitlePreamble(&wire)
	if err != nil {
		t.Fatalf("ReadBurnSubtitlePreamble: %v", err)
	}
	if !bytes.Equal(gotSub, subPayload) {
		t.Fatalf("decoded subtitle len=%d mismatch (want %d)", len(gotSub), len(subPayload))
	}
	gotTail, err := io.ReadAll(&wire)
	if err != nil {
		t.Fatalf("ReadAll trailing demux bytes: %v", err)
	}
	if !bytes.Equal(gotTail, demuxTail) {
		t.Fatalf("trailing demux bytes = %q, want %q", string(gotTail), string(demuxTail))
	}

	// Empty payload round-trip.
	emptyEncoded, err := EncodeBurnSubtitlePreamble(nil)
	if err != nil {
		t.Fatalf("EncodeBurnSubtitlePreamble(nil): %v", err)
	}
	gotEmpty, err := ReadBurnSubtitlePreamble(bytes.NewReader(emptyEncoded))
	if err != nil || len(gotEmpty) != 0 {
		t.Fatalf("ReadBurnSubtitlePreamble(empty) = (%d, %v), want (0, nil)", len(gotEmpty), err)
	}

	// Oversized payload (> 4 MiB) rejected on both encode and read.
	oversized := make([]byte, ffmpeg.MaxInlineBurnSubtitleBytes+1)
	if _, err := EncodeBurnSubtitlePreamble(oversized); !errors.Is(err, ErrBurnSubtitleTooLarge) {
		t.Fatalf("EncodeBurnSubtitlePreamble(oversized) = %v, want ErrBurnSubtitleTooLarge", err)
	}
	var badHdr [4]byte
	binary.BigEndian.PutUint32(badHdr[:], uint32(ffmpeg.MaxInlineBurnSubtitleBytes+1))
	if _, err := ReadBurnSubtitlePreamble(bytes.NewReader(badHdr[:])); !errors.Is(err, ErrBurnSubtitleTooLarge) {
		t.Fatalf("ReadBurnSubtitlePreamble(oversized) = %v, want ErrBurnSubtitleTooLarge", err)
	}

	// Truncated body rejected cleanly.
	if _, err := ReadBurnSubtitlePreamble(bytes.NewReader(encoded[:len(encoded)-5])); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("ReadBurnSubtitlePreamble(truncated) = %v, want io.ErrUnexpectedEOF", err)
	}
}
