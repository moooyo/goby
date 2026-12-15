// Package mediaframe implements Goby's unified 32-byte big-endian binary
// framing protocol (mediaframe.v1) shared across Rust goby-media-engine, Go
// MediaPlane/segcache, and the native web/player MSE/ManagedMediaSource engine.
//
// Pure Go standard library only (enforced by internal/archlint).
package mediaframe

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

const (
	// HeaderSize is the fixed 32-byte big-endian header length (naturally aligned).
	HeaderSize = 32
	// ArenaDescriptorSize is the 8-byte big-endian uint64 offset emitted on the
	// control/out pipe immediately after HeaderSize when FlagArenaOffset is set.
	ArenaDescriptorSize = 8
	// Version1 is the protocol version carried in the upper nibble of byte 2.
	Version1 uint8 = 1
	// MaxPayloadBytes caps a single frame payload at 32 MiB to prevent OOM.
	MaxPayloadBytes uint32 = 32 << 20

	// ContentType is the HTTP MIME type for native /media/v1/stream passthrough.
	ContentType = "application/vnd.goby.mediaframe.v1"

	// NoSegment is the sentinel SegIndex for non-segment frames (INIT, EOS, ERROR, HEARTBEAT).
	NoSegment uint32 = 0xFFFFFFFF
	// NoPart is the sentinel PartIndex for non-part frames.
	NoPart uint16 = 0xFFFF
)

// Magic bytes ("GF" — Goby Frame) occupying bytes 0..2 of every header.
var Magic = [2]byte{'G', 'F'}

// FrameType occupies the lower 4 bits of header byte 2.
type FrameType uint8

const (
	TypeInit      FrameType = 0x1 // Raw CMAF initialization segment (ftyp + moov)
	TypePart      FrameType = 0x2 // Single self-contained atomic moof + mdat fragment
	TypeSegDone   FrameType = 0x3 // Optional parent-segment completion summary (0-byte payload)
	TypeEOS       FrameType = 0x4 // Clean end of stream or requested range (0-byte payload)
	TypeError     FrameType = 0x5 // UTF-8 JSON ErrorPayload after HTTP 200 headers sent
	TypeHeartbeat FrameType = 0x6 // Keep-alive before first PART during cold init (0-byte payload)
)

// Header flag bitmasks occupying byte 3.
const (
	FlagIDR         uint8 = 0x01 // PART begins with an IDR / independent keyframe
	FlagDiscont     uint8 = 0x02 // Discontinuity across seek or rendition switch
	FlagCached      uint8 = 0x04 // Served from warm segcache rather than live transcode
	FlagFinalPart   uint8 = 0x08 // Final PART of SegIndex (or full-asset EOF on EOS)
	FlagAudio       uint8 = 0x10 // Audio track frame
	FlagVideo       uint8 = 0x20 // Video track frame
	FlagArenaOffset uint8 = 0x40 // Payload resides in shared Arena FD; wire carries 8B BE uint64 offset
)

var (
	// ErrInvalidMagic indicates the 2-byte sync magic does not match "GF".
	ErrInvalidMagic = errors.New("mediaframe: invalid magic")
	// ErrUnsupportedVersion indicates a header version other than Version1.
	ErrUnsupportedVersion = errors.New("mediaframe: unsupported version")
	// ErrInvalidFrameType indicates an unknown or zero frame type nibble.
	ErrInvalidFrameType = errors.New("mediaframe: invalid frame type")
	// ErrPayloadTooLarge indicates payload_len exceeds MaxPayloadBytes.
	ErrPayloadTooLarge = errors.New("mediaframe: payload exceeds 32 MiB cap")
	// ErrInvalidFrameBytes indicates a serialized frame buffer is truncated or length-mismatched.
	ErrInvalidFrameBytes = errors.New("mediaframe: invalid serialized frame bytes")
	// ErrUnexpectedArenaFrame indicates an arena-offset frame was encountered by inline ReadFrame.
	ErrUnexpectedArenaFrame = errors.New("mediaframe: unexpected FlagArenaOffset frame in inline ReadFrame")
)

// Header is the exact 32-byte naturally-aligned big-endian wire header:
//
//	Bytes  0..2  : magic ("GF")
//	Byte   2     : (version << 4) | frame_type
//	Byte   3     : flags
//	Bytes  4..8  : stream_epoch (uint32 BE)
//	Bytes  8..12 : seg_index    (uint32 BE)
//	Bytes 12..14 : part_index   (uint16 BE)
//	Bytes 14..16 : reserved     (uint16 BE, 0 in v1)
//	Bytes 16..24 : start_us     (int64  BE)
//	Bytes 24..28 : duration_us  (uint32 BE)
//	Bytes 28..32 : payload_len  (uint32 BE)
type Header struct {
	Version     uint8
	Type        FrameType
	Flags       uint8
	StreamEpoch uint32
	SegIndex    uint32
	PartIndex   uint16
	Reserved    uint16
	StartUS     int64
	DurationUS  uint32
	PayloadLen  uint32
}

// IsIDR reports whether FlagIDR is set.
func (h Header) IsIDR() bool { return h.Flags&FlagIDR != 0 }

// IsFinalPart reports whether FlagFinalPart is set.
func (h Header) IsFinalPart() bool { return h.Flags&FlagFinalPart != 0 }

// IsVideo reports whether FlagVideo is set.
func (h Header) IsVideo() bool { return h.Flags&FlagVideo != 0 }

// IsAudio reports whether FlagAudio is set.
func (h Header) IsAudio() bool { return h.Flags&FlagAudio != 0 }

// IsArenaOffset reports whether FlagArenaOffset is set (meaning the media
// payload resides in the shared Arena FD and the wire carries an 8-byte BE
// uint64 offset instead of inline payload bytes).
func (h Header) IsArenaOffset() bool { return h.Flags&FlagArenaOffset != 0 }

// Frame pairs a decoded 32-byte Header with its raw payload bytes.
type Frame struct {
	Header  Header
	Payload []byte
}

// FrameMeta pairs a decoded 32-byte Header with either inline Payload bytes
// (when HasArena is false) or an ArenaOffset into the shared Arena FD (when
// HasArena is true, in which case Payload is nil and the payload occupies
// [ArenaOffset, ArenaOffset+Header.PayloadLen) in the Arena FD).
type FrameMeta struct {
	Header      Header
	Payload     []byte
	ArenaOffset uint64
	HasArena    bool
}

// ErrorPayload is the UTF-8 JSON payload carried by TypeError frames.
type ErrorPayload struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	Retryable bool   `json:"retryable,omitempty"`
}

// EncodeHeader serializes h into dst (exact 32 bytes, zero heap allocations).
func EncodeHeader(dst *[HeaderSize]byte, h Header) error {
	ver := h.Version
	if ver == 0 {
		ver = Version1
	}
	if ver != Version1 {
		return fmt.Errorf("%w: %d", ErrUnsupportedVersion, ver)
	}
	if !isValidFrameType(h.Type) {
		return fmt.Errorf("%w: %d", ErrInvalidFrameType, h.Type)
	}
	if h.PayloadLen > MaxPayloadBytes {
		return fmt.Errorf("%w: %d", ErrPayloadTooLarge, h.PayloadLen)
	}
	dst[0] = Magic[0]
	dst[1] = Magic[1]
	dst[2] = (ver << 4) | (uint8(h.Type) & 0x0F)
	dst[3] = h.Flags
	binary.BigEndian.PutUint32(dst[4:8], h.StreamEpoch)
	binary.BigEndian.PutUint32(dst[8:12], h.SegIndex)
	binary.BigEndian.PutUint16(dst[12:14], h.PartIndex)
	binary.BigEndian.PutUint16(dst[14:16], h.Reserved)
	binary.BigEndian.PutUint64(dst[16:24], uint64(h.StartUS))
	binary.BigEndian.PutUint32(dst[24:28], h.DurationUS)
	binary.BigEndian.PutUint32(dst[28:32], h.PayloadLen)
	return nil
}

// DecodeHeader parses a 32-byte big-endian wire header from src with zero allocations.
func DecodeHeader(src *[HeaderSize]byte) (Header, error) {
	if src[0] != Magic[0] || src[1] != Magic[1] {
		return Header{}, fmt.Errorf("%w: got %x%x", ErrInvalidMagic, src[0], src[1])
	}
	ver := src[2] >> 4
	if ver != Version1 {
		return Header{}, fmt.Errorf("%w: %d", ErrUnsupportedVersion, ver)
	}
	ft := FrameType(src[2] & 0x0F)
	if !isValidFrameType(ft) {
		return Header{}, fmt.Errorf("%w: %d", ErrInvalidFrameType, ft)
	}
	plen := binary.BigEndian.Uint32(src[28:32])
	if plen > MaxPayloadBytes {
		return Header{}, fmt.Errorf("%w: %d", ErrPayloadTooLarge, plen)
	}
	return Header{
		Version:     ver,
		Type:        ft,
		Flags:       src[3],
		StreamEpoch: binary.BigEndian.Uint32(src[4:8]),
		SegIndex:    binary.BigEndian.Uint32(src[8:12]),
		PartIndex:   binary.BigEndian.Uint16(src[12:14]),
		Reserved:    binary.BigEndian.Uint16(src[14:16]),
		StartUS:     int64(binary.BigEndian.Uint64(src[16:24])),
		DurationUS:  binary.BigEndian.Uint32(src[24:28]),
		PayloadLen:  plen,
	}, nil
}

func isValidFrameType(ft FrameType) bool {
	return ft >= TypeInit && ft <= TypeHeartbeat
}

// Writer encodes back-to-back mediaframe.v1 frames onto an io.Writer.
type Writer struct {
	w   io.Writer
	hdr [HeaderSize]byte
}

// NewWriter wraps w for emitting mediaframe.v1 frames.
func NewWriter(w io.Writer) *Writer {
	return &Writer{w: w}
}

// WriteFrame writes the 32-byte header (auto-populating Version1 and PayloadLen)
// immediately followed by payload.
func (w *Writer) WriteFrame(h Header, payload []byte) error {
	if uint64(len(payload)) > uint64(MaxPayloadBytes) {
		return fmt.Errorf("%w: %d", ErrPayloadTooLarge, len(payload))
	}
	h.Version = Version1
	h.PayloadLen = uint32(len(payload))
	if err := EncodeHeader(&w.hdr, h); err != nil {
		return err
	}
	if err := writeAll(w.w, w.hdr[:]); err != nil {
		return err
	}
	if len(payload) > 0 {
		return writeAll(w.w, payload)
	}
	return nil
}

// WriteArenaFrame writes a 32-byte header with FlagArenaOffset set (preserving
// payloadLen as the exact media payload byte length in the shared Arena FD)
// immediately followed by the 8-byte big-endian arenaOffset descriptor (40 bytes total).
func (w *Writer) WriteArenaFrame(h Header, payloadLen uint32, arenaOffset uint64) error {
	if payloadLen > MaxPayloadBytes {
		return fmt.Errorf("%w: %d", ErrPayloadTooLarge, payloadLen)
	}
	h.Version = Version1
	h.Flags |= FlagArenaOffset
	h.PayloadLen = payloadLen
	if err := EncodeHeader(&w.hdr, h); err != nil {
		return err
	}
	var frame [HeaderSize + ArenaDescriptorSize]byte
	copy(frame[:HeaderSize], w.hdr[:])
	binary.BigEndian.PutUint64(frame[HeaderSize:], arenaOffset)
	return writeAll(w.w, frame[:])
}

// WriteError emits a terminal TypeError frame carrying JSON-encoded errPayload.
func (w *Writer) WriteError(epoch uint32, ep ErrorPayload) error {
	raw, err := json.Marshal(ep)
	if err != nil {
		return err
	}
	return w.WriteFrame(Header{
		Type:        TypeError,
		StreamEpoch: epoch,
		SegIndex:    NoSegment,
		PartIndex:   NoPart,
	}, raw)
}

// Reader decodes back-to-back mediaframe.v1 frames from an io.Reader.
type Reader struct {
	r      io.Reader
	hdr    [HeaderSize]byte
	offBuf [ArenaDescriptorSize]byte
}

// NewReader wraps r for decoding mediaframe.v1 frames.
func NewReader(r io.Reader) *Reader {
	return &Reader{r: r}
}

// ReadFrame reads the next complete inline frame. Returns io.EOF on clean
// boundary EOF, io.ErrUnexpectedEOF if the stream ends mid-header or
// mid-payload, and ErrUnexpectedArenaFrame if FlagArenaOffset is set.
func (r *Reader) ReadFrame() (Frame, error) {
	if _, err := io.ReadFull(r.r, r.hdr[:]); err != nil {
		return Frame{}, err
	}
	h, err := DecodeHeader(&r.hdr)
	if err != nil {
		return Frame{}, err
	}
	if h.IsArenaOffset() {
		return Frame{}, ErrUnexpectedArenaFrame
	}
	var payload []byte
	if h.PayloadLen > 0 {
		payload = make([]byte, h.PayloadLen)
		if _, err := io.ReadFull(r.r, payload); err != nil {
			if errors.Is(err, io.EOF) {
				return Frame{}, io.ErrUnexpectedEOF
			}
			return Frame{}, err
		}
	}
	return Frame{Header: h, Payload: payload}, nil
}

// ReadFrameMeta reads the next complete frame supporting both inline payloads
// (FlagArenaOffset == 0) and zero-copy shared Arena FD descriptors
// (FlagArenaOffset != 0, reading an 8-byte big-endian uint64 offset with zero
// heap allocations).
func (r *Reader) ReadFrameMeta() (FrameMeta, error) {
	if _, err := io.ReadFull(r.r, r.hdr[:]); err != nil {
		return FrameMeta{}, err
	}
	h, err := DecodeHeader(&r.hdr)
	if err != nil {
		return FrameMeta{}, err
	}
	if h.IsArenaOffset() {
		if _, err := io.ReadFull(r.r, r.offBuf[:]); err != nil {
			if errors.Is(err, io.EOF) {
				return FrameMeta{}, io.ErrUnexpectedEOF
			}
			return FrameMeta{}, err
		}
		return FrameMeta{
			Header:      h,
			ArenaOffset: binary.BigEndian.Uint64(r.offBuf[:]),
			HasArena:    true,
		}, nil
	}
	var payload []byte
	if h.PayloadLen > 0 {
		payload = make([]byte, h.PayloadLen)
		if _, err := io.ReadFull(r.r, payload); err != nil {
			if errors.Is(err, io.EOF) {
				return FrameMeta{}, io.ErrUnexpectedEOF
			}
			return FrameMeta{}, err
		}
	}
	return FrameMeta{Header: h, Payload: payload}, nil
}

// DecodeErrorPayload decodes a TypeError frame's UTF-8 JSON body.
func DecodeErrorPayload(payload []byte) (ErrorPayload, error) {
	var ep ErrorPayload
	if err := json.Unmarshal(payload, &ep); err != nil {
		return ErrorPayload{}, err
	}
	return ep, nil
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

func writeAll(w io.Writer, b []byte) error {
	for len(b) > 0 {
		n, err := w.Write(b)
		if err != nil {
			return err
		}
		if n <= 0 {
			return io.ErrShortWrite
		}
		b = b[n:]
	}
	return nil
}
