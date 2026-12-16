package bif_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"

	"github.com/moooyo/goby/internal/kernel/bif"
	"github.com/moooyo/goby/internal/testutil"
)

func TestEncodeDecodeRoundTripAndSentinel(t *testing.T) {
	frames := [][]byte{
		{0xFF, 0xD8, 0xFF, 0xE0, 0x01, 0x02, 0xFF, 0xD9},
		{0xFF, 0xD8, 0xFF, 0xE0, 0xAA, 0xBB, 0xCC, 0xDD, 0xEE, 0xFF, 0xD9},
		{0xFF, 0xD8, 0xFF, 0xD9},
	}

	var buf bytes.Buffer
	if err := testutil.EncodeBIF(&buf, 10_000, frames); err != nil {
		t.Fatalf("EncodeBIF: %v", err)
	}
	raw := buf.Bytes()

	// Verify exact binary layout: 64-byte header + (3+1)*8 index table + frame bytes.
	wantIndexEnd := bif.HeaderSize + (len(frames)+1)*bif.IndexEntrySize
	wantTotal := wantIndexEnd + len(frames[0]) + len(frames[1]) + len(frames[2])
	if len(raw) != wantTotal {
		t.Fatalf("encoded length = %d, want %d", len(raw), wantTotal)
	}
	if string(raw[0:8]) != bif.Magic {
		t.Fatalf("magic = %q, want %q", raw[0:8], bif.Magic)
	}
	if gotVer := binary.LittleEndian.Uint32(raw[8:12]); gotVer != 0 {
		t.Fatalf("version = %d, want 0", gotVer)
	}
	if gotCount := binary.LittleEndian.Uint32(raw[12:16]); gotCount != 3 {
		t.Fatalf("frame count = %d, want 3", gotCount)
	}
	if gotInterval := binary.LittleEndian.Uint32(raw[16:20]); gotInterval != 10_000 {
		t.Fatalf("intervalMS = %d, want 10000", gotInterval)
	}

	// Verify terminating 0xFFFFFFFF sentinel entry and end offset.
	sentinelPos := bif.HeaderSize + len(frames)*bif.IndexEntrySize
	gotSentinelTS := binary.LittleEndian.Uint32(raw[sentinelPos : sentinelPos+4])
	gotSentinelOff := binary.LittleEndian.Uint32(raw[sentinelPos+4 : sentinelPos+8])
	if gotSentinelTS != bif.SentinelTimestamp {
		t.Fatalf("sentinel timestamp = 0x%08X, want 0x%08X", gotSentinelTS, bif.SentinelTimestamp)
	}
	if int(gotSentinelOff) != wantTotal {
		t.Fatalf("sentinel offset = %d, want %d", gotSentinelOff, wantTotal)
	}

	// Decode and verify all frames and timestamps match verbatim.
	arch, err := bif.Decode(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if arch.Version != bif.Version0 || arch.IntervalMS != 10_000 || len(arch.Frames) != len(frames) {
		t.Fatalf("unexpected decoded archive header: %+v", arch)
	}
	for i, want := range frames {
		got := arch.Frames[i]
		if got.Timestamp != uint32(i) || got.TimestampMS != uint64(i)*10_000 {
			t.Fatalf("frame %d timestamps = (%d, %d ms), want (%d, %d ms)", i, got.Timestamp, got.TimestampMS, i, uint64(i)*10_000)
		}
		if !bytes.Equal(got.Data, want) {
			t.Fatalf("frame %d data = %x, want %x", i, got.Data, want)
		}
	}
}

func TestEncodeDecodeEmptyAndDefaultInterval(t *testing.T) {
	var buf bytes.Buffer
	if err := testutil.EncodeBIF(&buf, 0, nil); err != nil {
		t.Fatalf("EncodeBIF empty: %v", err)
	}
	arch, err := bif.Decode(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("Decode empty: %v", err)
	}
	if arch.IntervalMS != bif.DefaultIntervalMS || len(arch.Frames) != 0 {
		t.Fatalf("unexpected empty archive: %+v", arch)
	}
}

func TestDecodeRejectsInvalidMagicVersionAndBounds(t *testing.T) {
	// 1. Truncated input.
	if _, err := bif.Decode(bytes.NewReader([]byte("short"))); !errors.Is(err, bif.ErrInvalidArchive) {
		t.Fatalf("expected ErrInvalidArchive for truncated input, got %v", err)
	}

	// 2. Invalid magic.
	badMagic := make([]byte, bif.HeaderSize+bif.IndexEntrySize)
	copy(badMagic[0:8], "NOT_BIF!")
	if _, err := bif.Decode(bytes.NewReader(badMagic)); !errors.Is(err, bif.ErrInvalidMagic) {
		t.Fatalf("expected ErrInvalidMagic, got %v", err)
	}

	// 3. Unsupported version.
	var valid bytes.Buffer
	if err := testutil.EncodeBIF(&valid, 5000, [][]byte{{1, 2, 3, 4}}); err != nil {
		t.Fatalf("EncodeBIF: %v", err)
	}
	badVer := append([]byte(nil), valid.Bytes()...)
	binary.LittleEndian.PutUint32(badVer[8:12], 1)
	if _, err := bif.Decode(bytes.NewReader(badVer)); !errors.Is(err, bif.ErrUnsupportedVersion) {
		t.Fatalf("expected ErrUnsupportedVersion, got %v", err)
	}

	// 4. Missing sentinel marker.
	badSentinel := append([]byte(nil), valid.Bytes()...)
	binary.LittleEndian.PutUint32(badSentinel[bif.HeaderSize+bif.IndexEntrySize:bif.HeaderSize+bif.IndexEntrySize+4], 0x12345678)
	if _, err := bif.Decode(bytes.NewReader(badSentinel)); !errors.Is(err, bif.ErrInvalidArchive) {
		t.Fatalf("expected ErrInvalidArchive for bad sentinel, got %v", err)
	}

	// 5. Sentinel offset past EOF.
	badSentinelOff := append([]byte(nil), valid.Bytes()...)
	binary.LittleEndian.PutUint32(badSentinelOff[bif.HeaderSize+bif.IndexEntrySize+4:bif.HeaderSize+bif.IndexEntrySize+8], uint32(len(badSentinelOff)+100))
	if _, err := bif.Decode(bytes.NewReader(badSentinelOff)); !errors.Is(err, bif.ErrInvalidArchive) {
		t.Fatalf("expected ErrInvalidArchive for out-of-bounds sentinel offset, got %v", err)
	}

	// 6. Frame offset pointing into header/index or non-monotonic.
	badFrameOff := append([]byte(nil), valid.Bytes()...)
	binary.LittleEndian.PutUint32(badFrameOff[bif.HeaderSize+4:bif.HeaderSize+8], 10) // inside header
	if _, err := bif.Decode(bytes.NewReader(badFrameOff)); !errors.Is(err, bif.ErrInvalidArchive) {
		t.Fatalf("expected ErrInvalidArchive for frame offset inside header, got %v", err)
	}

	// 7. Non-monotonic offsets across 2 frames.
	var twoBuf bytes.Buffer
	if err := testutil.EncodeBIF(&twoBuf, 5000, [][]byte{{1, 2, 3, 4}, {5, 6, 7, 8}}); err != nil {
		t.Fatalf("EncodeBIF 2 frames: %v", err)
	}
	nonMono := append([]byte(nil), twoBuf.Bytes()...)
	off0 := binary.LittleEndian.Uint32(nonMono[bif.HeaderSize+4 : bif.HeaderSize+8])
	off1 := binary.LittleEndian.Uint32(nonMono[bif.HeaderSize+bif.IndexEntrySize+4 : bif.HeaderSize+bif.IndexEntrySize+8])
	binary.LittleEndian.PutUint32(nonMono[bif.HeaderSize+4:bif.HeaderSize+8], off1)
	binary.LittleEndian.PutUint32(nonMono[bif.HeaderSize+bif.IndexEntrySize+4:bif.HeaderSize+bif.IndexEntrySize+8], off0)
	if _, err := bif.Decode(bytes.NewReader(nonMono)); !errors.Is(err, bif.ErrInvalidArchive) {
		t.Fatalf("expected ErrInvalidArchive for non-monotonic offsets, got %v", err)
	}

	// 8. Excessive frame count rejected.
	tooMany := append([]byte(nil), valid.Bytes()...)
	binary.LittleEndian.PutUint32(tooMany[12:16], bif.MaxFrames+1)
	if _, err := bif.Decode(bytes.NewReader(tooMany)); !errors.Is(err, bif.ErrArchiveTooLarge) {
		t.Fatalf("expected ErrArchiveTooLarge for excessive frame count, got %v", err)
	}
}

func TestValidateZeroAllocAndParity(t *testing.T) {
	var valid bytes.Buffer
	frames := [][]byte{{1, 2, 3}, {4, 5, 6, 7}, {8, 9}}
	if err := testutil.EncodeBIF(&valid, 5000, frames); err != nil {
		t.Fatalf("EncodeBIF: %v", err)
	}
	raw := valid.Bytes()

	count, err := bif.Validate(raw)
	if err != nil || count != len(frames) {
		t.Fatalf("Validate(valid) = (%d, %v), want (%d, nil)", count, err, len(frames))
	}

	allocs := testing.AllocsPerRun(50, func() {
		n, verr := bif.Validate(raw)
		if verr != nil || n != len(frames) {
			t.Fatalf("Validate: n=%d err=%v", n, verr)
		}
	})
	if allocs != 0 {
		t.Fatalf("Validate allocs/op = %.1f, want 0", allocs)
	}

	// Verify invalid magic / truncated / bad sentinel rejected by Validate.
	if _, err := bif.Validate([]byte("BADMAGIC")); !errors.Is(err, bif.ErrInvalidArchive) {
		t.Fatalf("Validate(short) = %v, want ErrInvalidArchive", err)
	}
	badMagic := append([]byte(nil), raw...)
	badMagic[0] = 'X'
	if _, err := bif.Validate(badMagic); !errors.Is(err, bif.ErrInvalidMagic) {
		t.Fatalf("Validate(badMagic) = %v, want ErrInvalidMagic", err)
	}
	badSentinel := append([]byte(nil), raw...)
	sentinelPos := bif.HeaderSize + len(frames)*bif.IndexEntrySize
	binary.LittleEndian.PutUint32(badSentinel[sentinelPos:sentinelPos+4], 0x12345678)
	if _, err := bif.Validate(badSentinel); !errors.Is(err, bif.ErrInvalidArchive) {
		t.Fatalf("Validate(badSentinel) = %v, want ErrInvalidArchive", err)
	}
}
