package testutil_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"

	"github.com/moooyo/goby/internal/kernel/bif"
	"github.com/moooyo/goby/internal/testutil"
)

func TestEncodeBIFLayoutAndRoundTrip(t *testing.T) {
	frames := [][]byte{
		{0xFF, 0xD8, 0xFF, 0xE0, 0x01, 0x02, 0xFF, 0xD9},
		{0xFF, 0xD8, 0xFF, 0xE0, 0xAA, 0xBB, 0xCC, 0xFF, 0xD9},
	}

	var buf bytes.Buffer
	if err := testutil.EncodeBIF(&buf, 10_000, frames); err != nil {
		t.Fatalf("EncodeBIF: %v", err)
	}
	raw := buf.Bytes()

	wantTotal := bif.HeaderSize + (len(frames)+1)*bif.IndexEntrySize + len(frames[0]) + len(frames[1])
	if len(raw) != wantTotal {
		t.Fatalf("encoded length = %d, want %d", len(raw), wantTotal)
	}
	sentinelPos := bif.HeaderSize + len(frames)*bif.IndexEntrySize
	if got := binary.LittleEndian.Uint32(raw[sentinelPos : sentinelPos+4]); got != bif.SentinelTimestamp {
		t.Fatalf("sentinel timestamp = 0x%08X, want 0x%08X", got, bif.SentinelTimestamp)
	}

	arch, err := bif.Decode(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("bif.Decode: %v", err)
	}
	if arch.IntervalMS != 10_000 || len(arch.Frames) != len(frames) {
		t.Fatalf("unexpected decoded archive: %+v", arch)
	}
	for i, want := range frames {
		if !bytes.Equal(arch.Frames[i].Data, want) {
			t.Fatalf("frame %d = %x, want %x", i, arch.Frames[i].Data, want)
		}
	}
}

func TestEncodeBIFValidation(t *testing.T) {
	if err := testutil.EncodeBIF(nil, 1000, nil); err == nil {
		t.Fatalf("expected error on nil writer")
	}
	tooMany := make([][]byte, bif.MaxFrames+1)
	var buf bytes.Buffer
	if err := testutil.EncodeBIF(&buf, 1000, tooMany); !errors.Is(err, bif.ErrArchiveTooLarge) {
		t.Fatalf("expected ErrArchiveTooLarge, got %v", err)
	}
}
