package mediaframe

import (
	"encoding/binary"
	"errors"
	"fmt"
)

const (
	// BundleHeaderSize is the fixed 8-byte SegmentBundle preamble:
	//   Bytes 0..2 : magic ("GP")
	//   Byte  2    : version (1)
	//   Byte  3    : reserved (0)
	//   Bytes 4..8 : part_count (uint32 BE)
	BundleHeaderSize = 8

	// PartMetaSize is the fixed 24-byte big-endian per-part metadata entry:
	//   Bytes  0..2  : part_index  (uint16 BE)
	//   Byte   2     : flags       (uint8)
	//   Byte   3     : reserved    (0)
	//   Bytes  4..8  : duration_us (uint32 BE)
	//   Bytes  8..16 : start_us    (int64  BE)
	//   Bytes 16..20 : offset      (uint32 BE, relative to payload start)
	//   Bytes 20..24 : length      (uint32 BE)
	PartMetaSize = 24

	// BundleVersion1 is the current SegmentBundle wire version.
	BundleVersion1 uint8 = 1

	// MaxBundleParts bounds part_count during decode to prevent OOM on corrupt input.
	MaxBundleParts uint32 = 4096
)

// BundleMagic ("GP" — Goby Part bundle) identifies an immutable SegmentBundle
// stored directly in segcache alongside raw CMAF segments and init.mp4.
var BundleMagic = [2]byte{'G', 'P'}

// ErrInvalidFrameBytes indicates a serialized frame buffer is truncated or length-mismatched.
var ErrInvalidFrameBytes = errors.New("mediaframe: invalid serialized frame bytes")

// PartMeta describes one atomic moof+mdat partial segment inside a SegmentBundle.
type PartMeta struct {
	PartIndex  uint16
	Flags      uint8
	StartUS    int64
	DurationUS uint32
	Offset     uint32
	Length     uint32
}

// IsIDR reports whether FlagIDR is set on this part.
func (m PartMeta) IsIDR() bool { return m.Flags&FlagIDR != 0 }

// IsFinalPart reports whether FlagFinalPart is set on this part.
func (m PartMeta) IsFinalPart() bool { return m.Flags&FlagFinalPart != 0 }

// Slice returns the zero-copy sub-slice of payload corresponding to m, or false
// if m's [Offset, Offset+Length) exceeds payload bounds.
func (m PartMeta) Slice(payload []byte) ([]byte, bool) {
	end := uint64(m.Offset) + uint64(m.Length)
	if end > uint64(len(payload)) {
		return nil, false
	}
	return payload[m.Offset:end], true
}

// EncodeBundle serializes parts and their contiguous concatenated raw fMP4
// payload into an immutable SegmentBundle byte slice.
func EncodeBundle(parts []PartMeta, payload []byte) []byte {
	total := BundleHeaderSize + len(parts)*PartMetaSize + len(payload)
	out := make([]byte, total)
	out[0] = BundleMagic[0]
	out[1] = BundleMagic[1]
	out[2] = BundleVersion1
	out[3] = 0
	binary.BigEndian.PutUint32(out[4:8], uint32(len(parts)))

	off := BundleHeaderSize
	for _, p := range parts {
		binary.BigEndian.PutUint16(out[off:off+2], p.PartIndex)
		out[off+2] = p.Flags
		out[off+3] = 0
		binary.BigEndian.PutUint32(out[off+4:off+8], p.DurationUS)
		binary.BigEndian.PutUint64(out[off+8:off+16], uint64(p.StartUS))
		binary.BigEndian.PutUint32(out[off+16:off+20], p.Offset)
		binary.BigEndian.PutUint32(out[off+20:off+24], p.Length)
		off += PartMetaSize
	}
	copy(out[off:], payload)
	return out
}

// BundleBuilder accumulates mediaframe.v1 parts belonging to a single segment
// and builds an immutable SegmentBundle in one contiguous allocation.
type BundleBuilder struct {
	parts   []PartMeta
	chunks  [][]byte
	paySize uint64
}

// AddPart appends a part's verbatim Header metadata and raw fMP4 bytes.
func (b *BundleBuilder) AddPart(hdr Header, payload []byte) {
	b.parts = append(b.parts, PartMeta{
		PartIndex:  hdr.PartIndex,
		Flags:      hdr.Flags,
		StartUS:    hdr.StartUS,
		DurationUS: hdr.DurationUS,
		Offset:     uint32(b.paySize),
		Length:     uint32(len(payload)),
	})
	b.chunks = append(b.chunks, payload)
	b.paySize += uint64(len(payload))
}

// Len returns the number of parts added to the builder.
func (b *BundleBuilder) Len() int { return len(b.parts) }

// PayloadLen returns the total concatenated raw fMP4 byte length.
func (b *BundleBuilder) PayloadLen() int { return int(b.paySize) }

// Build serializes all accumulated parts into an immutable SegmentBundle byte slice.
// Returns nil when no parts have been added.
func (b *BundleBuilder) Build() []byte {
	if len(b.parts) == 0 {
		return nil
	}
	total := BundleHeaderSize + len(b.parts)*PartMetaSize + int(b.paySize)
	out := make([]byte, total)
	out[0] = BundleMagic[0]
	out[1] = BundleMagic[1]
	out[2] = BundleVersion1
	out[3] = 0
	binary.BigEndian.PutUint32(out[4:8], uint32(len(b.parts)))

	off := BundleHeaderSize
	for i, p := range b.parts {
		flags := p.Flags
		if i == len(b.parts)-1 {
			flags |= FlagFinalPart
		}
		binary.BigEndian.PutUint16(out[off:off+2], p.PartIndex)
		out[off+2] = flags
		out[off+3] = 0
		binary.BigEndian.PutUint32(out[off+4:off+8], p.DurationUS)
		binary.BigEndian.PutUint64(out[off+8:off+16], uint64(p.StartUS))
		binary.BigEndian.PutUint32(out[off+16:off+20], p.Offset)
		binary.BigEndian.PutUint32(out[off+20:off+24], p.Length)
		off += PartMetaSize
	}
	for _, ch := range b.chunks {
		copy(out[off:], ch)
		off += len(ch)
	}
	return out
}

// IsBundle reports whether raw begins with a structurally valid SegmentBundle
// header and complete PartMeta table.
func IsBundle(raw []byte) bool {
	_, ok := bundlePayloadOffset(raw)
	return ok
}

// bundlePayloadOffset validates the SegmentBundle preamble and every PartMeta
// [Offset, Offset+Length) bound with zero heap allocations, returning the byte
// offset where the contiguous raw fMP4 payload begins.
func bundlePayloadOffset(raw []byte) (int, bool) {
	if len(raw) < BundleHeaderSize {
		return 0, false
	}
	if raw[0] != BundleMagic[0] || raw[1] != BundleMagic[1] || raw[2] != BundleVersion1 || raw[3] != 0 {
		return 0, false
	}
	partCount := binary.BigEndian.Uint32(raw[4:8])
	if partCount == 0 || partCount > MaxBundleParts {
		return 0, false
	}
	metaBytes := uint64(partCount) * uint64(PartMetaSize)
	dataStart := uint64(BundleHeaderSize) + metaBytes
	if dataStart > uint64(len(raw)) {
		return 0, false
	}
	payLen := uint64(len(raw)) - dataStart
	off := BundleHeaderSize
	for i := uint32(0); i < partCount; i++ {
		if raw[off+3] != 0 {
			return 0, false
		}
		pOff := uint64(binary.BigEndian.Uint32(raw[off+16 : off+20]))
		pLen := uint64(binary.BigEndian.Uint32(raw[off+20 : off+24]))
		if pOff+pLen > payLen {
			return 0, false
		}
		off += PartMetaSize
	}
	return int(dataStart), true
}

// DecodeBundle parses a SegmentBundle and returns its PartMeta entries alongside
// a zero-copy sub-slice pointing directly at the contiguous concatenated fMP4 payload.
func DecodeBundle(raw []byte) (parts []PartMeta, payload []byte, ok bool) {
	dataStart, valid := bundlePayloadOffset(raw)
	if !valid {
		return nil, nil, false
	}
	partCount := binary.BigEndian.Uint32(raw[4:8])
	parts = make([]PartMeta, partCount)
	off := BundleHeaderSize
	for i := uint32(0); i < partCount; i++ {
		parts[i] = PartMeta{
			PartIndex:  binary.BigEndian.Uint16(raw[off : off+2]),
			Flags:      raw[off+2],
			DurationUS: binary.BigEndian.Uint32(raw[off+4 : off+8]),
			StartUS:    int64(binary.BigEndian.Uint64(raw[off+8 : off+16])),
			Offset:     binary.BigEndian.Uint32(raw[off+16 : off+20]),
			Length:     binary.BigEndian.Uint32(raw[off+20 : off+24]),
		}
		off += PartMetaSize
	}
	return parts, raw[dataStart:], true
}

// RawPayload returns the contiguous concatenated raw fMP4 bytes with zero copies
// and zero allocations when raw is a valid SegmentBundle; otherwise it returns
// raw unchanged (safe passthrough for raw CMAF remux segments or init.mp4).
func RawPayload(raw []byte) []byte {
	if dataStart, ok := bundlePayloadOffset(raw); ok {
		return raw[dataStart:]
	}
	return raw
}

// EncodeFrameBytes serializes a single mediaframe.v1 frame ([32B header][payload])
// into one contiguous byte slice suitable for embedding inside workerwire frames.
func EncodeFrameBytes(h Header, payload []byte) ([]byte, error) {
	if uint64(len(payload)) > uint64(MaxPayloadBytes) {
		return nil, fmt.Errorf("%w: %d", ErrPayloadTooLarge, len(payload))
	}
	h.Version = Version1
	h.PayloadLen = uint32(len(payload))
	out := make([]byte, HeaderSize+len(payload))
	var hdrBuf [HeaderSize]byte
	if err := EncodeHeader(&hdrBuf, h); err != nil {
		return nil, err
	}
	copy(out[:HeaderSize], hdrBuf[:])
	copy(out[HeaderSize:], payload)
	return out, nil
}

// DecodeFrameBytes parses a serialized [32B header][payload] frame and returns
// the decoded Header alongside a zero-copy sub-slice of payload.
func DecodeFrameBytes(raw []byte) (Header, []byte, error) {
	if len(raw) < HeaderSize {
		return Header{}, nil, fmt.Errorf("%w: len=%d < %d", ErrInvalidFrameBytes, len(raw), HeaderSize)
	}
	var hdrBuf [HeaderSize]byte
	copy(hdrBuf[:], raw[:HeaderSize])
	h, err := DecodeHeader(&hdrBuf)
	if err != nil {
		return Header{}, nil, err
	}
	if uint64(len(raw)-HeaderSize) != uint64(h.PayloadLen) {
		return Header{}, nil, fmt.Errorf("%w: payload len=%d want %d", ErrInvalidFrameBytes, len(raw)-HeaderSize, h.PayloadLen)
	}
	return h, raw[HeaderSize:], nil
}
