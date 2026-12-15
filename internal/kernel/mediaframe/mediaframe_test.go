package mediaframe

import (
	"bytes"
	"errors"
	"io"
	"testing"
)

// TestGolden32ByteHeaderLayout locks the exact big-endian byte layout shared
// between Go (internal/kernel/mediaframe) and Rust (cmd/goby-media-worker/src/mediaframe.rs).
func TestGolden32ByteHeaderLayout(t *testing.T) {
	h := Header{
		Version:     Version1,
		Type:        TypePart,
		Flags:       FlagIDR | FlagFinalPart | FlagVideo, // 0x01 | 0x08 | 0x20 = 0x29
		StreamEpoch: 0x00000007,
		SegIndex:    0x0000001E, // 30
		PartIndex:   0x0003,
		Reserved:    0,
		StartUS:     120_000_000, // 0x0000000007270E00
		DurationUS:  500_000,     // 0x0007A120
		PayloadLen:  65_536,      // 0x00010000
	}
	var got [HeaderSize]byte
	if err := EncodeHeader(&got, h); err != nil {
		t.Fatalf("EncodeHeader: %v", err)
	}

	want := [HeaderSize]byte{
		0x47, 0x46, 0x12, 0x29, // "GF", (1<<4)|2, flags=0x29
		0x00, 0x00, 0x00, 0x07, // stream_epoch = 7
		0x00, 0x00, 0x00, 0x1E, // seg_index = 30
		0x00, 0x03, 0x00, 0x00, // part_index = 3, reserved = 0
		0x00, 0x00, 0x00, 0x00, 0x07, 0x27, 0x0E, 0x00, // start_us = 120_000_000
		0x00, 0x07, 0xA1, 0x20, // duration_us = 500_000
		0x00, 0x01, 0x00, 0x00, // payload_len = 65_536
	}
	if got != want {
		t.Fatalf("golden header mismatch:\n got: %x\nwant: %x", got, want)
	}

	dec, err := DecodeHeader(&got)
	if err != nil {
		t.Fatalf("DecodeHeader: %v", err)
	}
	if dec != h {
		t.Fatalf("decoded header = %+v, want %+v", dec, h)
	}
	if !dec.IsIDR() || !dec.IsFinalPart() || !dec.IsVideo() || dec.IsAudio() {
		t.Fatalf("unexpected flag helpers on %+v", dec)
	}
}

func TestStreamRoundTripAllFrameTypes(t *testing.T) {
	var buf bytes.Buffer
	w := NewWriter(&buf)

	if err := w.WriteFrame(Header{Type: TypeHeartbeat, StreamEpoch: 2, SegIndex: NoSegment, PartIndex: NoPart}, nil); err != nil {
		t.Fatalf("write heartbeat: %v", err)
	}
	if err := w.WriteFrame(Header{Type: TypeInit, Flags: FlagVideo, StreamEpoch: 2, SegIndex: NoSegment, PartIndex: NoPart}, []byte("ftypmoov")); err != nil {
		t.Fatalf("write init: %v", err)
	}
	if err := w.WriteFrame(Header{
		Type:        TypePart,
		Flags:       FlagIDR | FlagVideo,
		StreamEpoch: 2,
		SegIndex:    10,
		PartIndex:   0,
		StartUS:     40_000_000,
		DurationUS:  250_000,
	}, []byte("moof0mdat0")); err != nil {
		t.Fatalf("write part 0: %v", err)
	}
	if err := w.WriteFrame(Header{
		Type:        TypePart,
		Flags:       FlagFinalPart | FlagVideo,
		StreamEpoch: 2,
		SegIndex:    10,
		PartIndex:   1,
		StartUS:     40_250_000,
		DurationUS:  500_000,
	}, []byte("moof1mdat1")); err != nil {
		t.Fatalf("write part 1: %v", err)
	}
	if err := w.WriteFrame(Header{
		Type:        TypeSegDone,
		Flags:       FlagVideo,
		StreamEpoch: 2,
		SegIndex:    10,
		PartIndex:   NoPart,
		StartUS:     40_000_000,
		DurationUS:  750_000,
	}, nil); err != nil {
		t.Fatalf("write seg_done: %v", err)
	}
	if err := w.WriteError(2, ErrorPayload{Code: "gpu_reset", Message: "device lost", Retryable: true}); err != nil {
		t.Fatalf("write error: %v", err)
	}
	if err := w.WriteFrame(Header{Type: TypeEOS, Flags: FlagFinalPart, StreamEpoch: 2, SegIndex: NoSegment, PartIndex: NoPart}, nil); err != nil {
		t.Fatalf("write eos: %v", err)
	}

	r := NewReader(&buf)
	var frames []Frame
	for {
		f, err := r.ReadFrame()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("ReadFrame[%d]: %v", len(frames), err)
		}
		frames = append(frames, f)
	}

	if len(frames) != 7 {
		t.Fatalf("read %d frames, want 7", len(frames))
	}
	if frames[0].Header.Type != TypeHeartbeat || len(frames[0].Payload) != 0 {
		t.Fatalf("unexpected frame 0: %+v", frames[0])
	}
	if frames[1].Header.Type != TypeInit || string(frames[1].Payload) != "ftypmoov" {
		t.Fatalf("unexpected frame 1: %+v", frames[1])
	}
	if frames[2].Header.SegIndex != 10 || frames[2].Header.PartIndex != 0 || !frames[2].Header.IsIDR() {
		t.Fatalf("unexpected frame 2: %+v", frames[2].Header)
	}
	if !frames[3].Header.IsFinalPart() || frames[3].Header.DurationUS != 500_000 {
		t.Fatalf("unexpected frame 3: %+v", frames[3].Header)
	}
	if frames[4].Header.Type != TypeSegDone || frames[4].Header.DurationUS != 750_000 {
		t.Fatalf("unexpected frame 4: %+v", frames[4].Header)
	}
	ep, err := DecodeErrorPayload(frames[5].Payload)
	if err != nil || ep.Code != "gpu_reset" || !ep.Retryable {
		t.Fatalf("unexpected error payload: %+v err=%v", ep, err)
	}
	if frames[6].Header.Type != TypeEOS || !frames[6].Header.IsFinalPart() {
		t.Fatalf("unexpected frame 6: %+v", frames[6].Header)
	}
}

func TestDecodeHeaderValidationErrors(t *testing.T) {
	var raw [HeaderSize]byte
	if _, err := DecodeHeader(&raw); !errors.Is(err, ErrInvalidMagic) {
		t.Fatalf("bad magic err=%v, want ErrInvalidMagic", err)
	}

	raw[0], raw[1] = 'G', 'F'
	raw[2] = 0x22 // version 2
	if _, err := DecodeHeader(&raw); !errors.Is(err, ErrUnsupportedVersion) {
		t.Fatalf("bad version err=%v, want ErrUnsupportedVersion", err)
	}

	raw[2] = 0x1F // unknown type 15
	if _, err := DecodeHeader(&raw); !errors.Is(err, ErrInvalidFrameType) {
		t.Fatalf("bad type err=%v, want ErrInvalidFrameType", err)
	}

	raw[2] = 0x12
	raw[28], raw[29], raw[30], raw[31] = 0x05, 0x00, 0x00, 0x00 // 80 MiB > 32 MiB cap
	if _, err := DecodeHeader(&raw); !errors.Is(err, ErrPayloadTooLarge) {
		t.Fatalf("oversized err=%v, want ErrPayloadTooLarge", err)
	}
}

func TestEncodeDecodeFrameBytesRoundTrip(t *testing.T) {
	hdr := Header{
		Type:        TypePart,
		Flags:       FlagVideo | FlagIDR | FlagFinalPart,
		StreamEpoch: 4,
		SegIndex:    12,
		PartIndex:   2,
		StartUS:     48_500_000,
		DurationUS:  500_000,
	}
	pay := []byte("moof-mdat-raw")
	wire, err := EncodeFrameBytes(hdr, pay)
	if err != nil {
		t.Fatalf("EncodeFrameBytes: %v", err)
	}
	gotHdr, gotPay, err := DecodeFrameBytes(wire)
	if err != nil {
		t.Fatalf("DecodeFrameBytes: %v", err)
	}
	hdr.Version = Version1
	hdr.PayloadLen = uint32(len(pay))
	if gotHdr != hdr || !bytes.Equal(gotPay, pay) {
		t.Fatalf("decoded = (%+v, %q), want (%+v, %q)", gotHdr, gotPay, hdr, pay)
	}
	if &gotPay[0] != &wire[HeaderSize] {
		t.Fatal("DecodeFrameBytes payload is not zero-copy")
	}
	if _, _, err := DecodeFrameBytes(wire[:len(wire)-1]); !errors.Is(err, ErrInvalidFrameBytes) {
		t.Fatalf("truncated frame err = %v, want ErrInvalidFrameBytes", err)
	}
	if _, _, err := DecodeFrameBytes(wire[:10]); !errors.Is(err, ErrInvalidFrameBytes) {
		t.Fatalf("short frame err = %v, want ErrInvalidFrameBytes", err)
	}
}
