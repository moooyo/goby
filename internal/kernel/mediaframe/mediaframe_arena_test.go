package mediaframe

import (
	"bytes"
	"errors"
	"io"
	"testing"
)

func TestArenaOffsetFrameRoundTrip(t *testing.T) {
	var wire bytes.Buffer
	w := NewWriter(&wire)

	// 1. Arena-backed INIT frame (exact 40 bytes on wire, PayloadLen=1024, offset=0).
	if err := w.WriteArenaFrame(Header{
		Type:        TypeInit,
		Flags:       FlagVideo,
		StreamEpoch: 3,
		SegIndex:    NoSegment,
		PartIndex:   NoPart,
	}, 1024, 0); err != nil {
		t.Fatalf("WriteArenaFrame(INIT): %v", err)
	}
	if wire.Len() != HeaderSize+ArenaDescriptorSize {
		t.Fatalf("wire len after INIT = %d, want %d", wire.Len(), HeaderSize+ArenaDescriptorSize)
	}

	// 2. Arena-backed PART frame (PayloadLen=65536, offset=1024).
	if err := w.WriteArenaFrame(Header{
		Type:        TypePart,
		Flags:       FlagVideo | FlagIDR,
		StreamEpoch: 3,
		SegIndex:    5,
		PartIndex:   0,
		StartUS:     20_000_000,
		DurationUS:  500_000,
	}, 65536, 1024); err != nil {
		t.Fatalf("WriteArenaFrame(PART): %v", err)
	}

	// 3. Inline PART frame mixed into the same stream.
	inlineData := []byte("inline-part-payload")
	if err := w.WriteFrame(Header{
		Type:        TypePart,
		Flags:       FlagVideo | FlagFinalPart,
		StreamEpoch: 3,
		SegIndex:    5,
		PartIndex:   1,
		StartUS:     20_500_000,
		DurationUS:  500_000,
	}, inlineData); err != nil {
		t.Fatalf("WriteFrame(inline PART): %v", err)
	}

	// 4. SEG_DONE + EOS (0-byte control frames, no FlagArenaOffset).
	if err := w.WriteFrame(Header{
		Type:        TypeSegDone,
		Flags:       FlagVideo,
		StreamEpoch: 3,
		SegIndex:    5,
		PartIndex:   NoPart,
		StartUS:     20_000_000,
		DurationUS:  1_000_000,
	}, nil); err != nil {
		t.Fatalf("WriteFrame(SEG_DONE): %v", err)
	}
	if err := w.WriteFrame(Header{
		Type:        TypeEOS,
		Flags:       FlagVideo | FlagFinalPart,
		StreamEpoch: 3,
		SegIndex:    NoSegment,
		PartIndex:   NoPart,
	}, nil); err != nil {
		t.Fatalf("WriteFrame(EOS): %v", err)
	}

	// Inline ReadFrame must reject FlagArenaOffset cleanly instead of blocking.
	inlineReader := NewReader(bytes.NewReader(wire.Bytes()))
	if _, err := inlineReader.ReadFrame(); !errors.Is(err, ErrUnexpectedArenaFrame) {
		t.Fatalf("ReadFrame on arena frame err = %v, want ErrUnexpectedArenaFrame", err)
	}

	// ReadFrameMeta decodes all 5 frames accurately.
	r := NewReader(bytes.NewReader(wire.Bytes()))

	f0, err := r.ReadFrameMeta()
	if err != nil {
		t.Fatalf("ReadFrameMeta(0): %v", err)
	}
	if !f0.HasArena || !f0.Header.IsArenaOffset() || f0.Header.Type != TypeInit || f0.Header.PayloadLen != 1024 || f0.ArenaOffset != 0 || f0.Payload != nil {
		t.Fatalf("unexpected INIT FrameMeta: %+v", f0)
	}

	f1, err := r.ReadFrameMeta()
	if err != nil {
		t.Fatalf("ReadFrameMeta(1): %v", err)
	}
	if !f1.HasArena || f1.Header.Type != TypePart || f1.Header.SegIndex != 5 || f1.Header.PartIndex != 0 || f1.Header.PayloadLen != 65536 || f1.ArenaOffset != 1024 {
		t.Fatalf("unexpected PART FrameMeta: %+v", f1)
	}

	f2, err := r.ReadFrameMeta()
	if err != nil {
		t.Fatalf("ReadFrameMeta(2): %v", err)
	}
	if f2.HasArena || f2.Header.IsArenaOffset() || !bytes.Equal(f2.Payload, inlineData) {
		t.Fatalf("unexpected inline PART FrameMeta: %+v", f2)
	}

	f3, err := r.ReadFrameMeta()
	if err != nil {
		t.Fatalf("ReadFrameMeta(3): %v", err)
	}
	if f3.HasArena || f3.Header.Type != TypeSegDone || f3.Header.SegIndex != 5 {
		t.Fatalf("unexpected SEG_DONE FrameMeta: %+v", f3)
	}

	f4, err := r.ReadFrameMeta()
	if err != nil {
		t.Fatalf("ReadFrameMeta(4): %v", err)
	}
	if f4.HasArena || f4.Header.Type != TypeEOS {
		t.Fatalf("unexpected EOS FrameMeta: %+v", f4)
	}

	if _, err := r.ReadFrameMeta(); !errors.Is(err, io.EOF) {
		t.Fatalf("expected io.EOF, got %v", err)
	}

	// Truncated 8-byte arena offset descriptor must return io.ErrUnexpectedEOF.
	trunc := wire.Bytes()[:HeaderSize+4]
	tr := NewReader(bytes.NewReader(trunc))
	if _, err := tr.ReadFrameMeta(); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("truncated arena descriptor err = %v, want io.ErrUnexpectedEOF", err)
	}
}

func BenchmarkReadFrameMetaArena(b *testing.B) {
	var single bytes.Buffer
	w := NewWriter(&single)
	_ = w.WriteArenaFrame(Header{
		Type:        TypePart,
		Flags:       FlagVideo | FlagIDR,
		StreamEpoch: 1,
		SegIndex:    0,
		PartIndex:   0,
		StartUS:     0,
		DurationUS:  500_000,
	}, 262144, 4096)
	raw := single.Bytes()
	var br bytes.Reader
	r := NewReader(&br)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		br.Reset(raw)
		if _, err := r.ReadFrameMeta(); err != nil {
			b.Fatal(err)
		}
	}
}
