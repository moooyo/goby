package helperwire

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"testing"
)

func TestFrameRoundTripBinaryAndJSON(t *testing.T) {
	var buf bytes.Buffer
	bw := bufio.NewWriter(&buf)

	if err := WriteJSON(bw, MsgHello, HelloPayload{
		HWBackend: "vaapi",
		HWDevice:  "/dev/dri/renderD128",
		CacheDir:  "/tmp/goby-gpu-cache",
	}); err != nil {
		t.Fatalf("WriteJSON hello: %v", err)
	}
	if err := WriteFrame(bw, MsgInputChunk, []byte{0x00, 0x01, 0x02, 0xFF}); err != nil {
		t.Fatalf("WriteFrame chunk: %v", err)
	}
	if err := WriteFrame(bw, MsgInputEOF, nil); err != nil {
		t.Fatalf("WriteFrame eof: %v", err)
	}
	if err := WriteJSON(bw, MsgJobDone, JobDonePayload{JobID: "j1", EncodeMS: 145, Frames: 96}); err != nil {
		t.Fatalf("WriteJSON done: %v", err)
	}

	r := bytes.NewReader(buf.Bytes())

	f1, err := ReadFrame(r)
	if err != nil || f1.Type != MsgHello {
		t.Fatalf("read hello: frame=%+v err=%v", f1, err)
	}
	var hello HelloPayload
	if err := DecodeJSON(f1, &hello); err != nil {
		t.Fatalf("DecodeJSON hello: %v", err)
	}
	if hello.HWBackend != "vaapi" || hello.HWDevice != "/dev/dri/renderD128" {
		t.Fatalf("unexpected hello: %+v", hello)
	}

	f2, err := ReadFrame(r)
	if err != nil || f2.Type != MsgInputChunk || !bytes.Equal(f2.Payload, []byte{0x00, 0x01, 0x02, 0xFF}) {
		t.Fatalf("unexpected chunk frame: %+v err=%v", f2, err)
	}

	f3, err := ReadFrame(r)
	if err != nil || f3.Type != MsgInputEOF || len(f3.Payload) != 0 {
		t.Fatalf("unexpected eof frame: %+v err=%v", f3, err)
	}

	f4, err := ReadFrame(r)
	if err != nil || f4.Type != MsgJobDone {
		t.Fatalf("read done: %+v err=%v", f4, err)
	}
	var done JobDonePayload
	if err := DecodeJSON(f4, &done); err != nil || done.JobID != "j1" || done.EncodeMS != 145 || done.Frames != 96 {
		t.Fatalf("unexpected done: %+v err=%v", done, err)
	}

	if _, err := ReadFrame(r); !errors.Is(err, io.EOF) {
		t.Fatalf("expected io.EOF at end of stream, got %v", err)
	}
}

func TestFrameSizeLimitRejected(t *testing.T) {
	if MaxPayloadBytes != 64<<20 {
		t.Fatalf("MaxPayloadBytes = %d, want %d (64 MiB)", MaxPayloadBytes, 64<<20)
	}

	var buf bytes.Buffer
	oversize := make([]byte, MaxPayloadBytes+1)
	if err := WriteFrame(&buf, MsgOutputChunk, oversize); !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("expected ErrFrameTooLarge on write, got %v", err)
	}

	// Wire header advertising MaxPayloadBytes+1 must be rejected before allocating.
	var badHdr [FrameHeaderBytes]byte
	badHdr[0] = byte(MsgOutputChunk)
	binary.BigEndian.PutUint32(badHdr[1:5], uint32(MaxPayloadBytes+1))
	if _, err := ReadFrame(bytes.NewReader(badHdr[:])); !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("expected ErrFrameTooLarge on read, got %v", err)
	}
}
