package bif

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

const (
	// Magic is the 8-byte Roku/Emby/Jellyfin BIF v0 file signature.
	Magic = "\x89BIF\r\n\x1a\n"

	// Version0 is the canonical BIF binary format version.
	Version0 uint32 = 0

	// HeaderSize is the fixed 64-byte BIF v0 header length.
	HeaderSize = 64

	// IndexEntrySize is the byte length of one (timestamp, offset) index record.
	IndexEntrySize = 8

	// SentinelTimestamp terminates the BIF v0 index table and carries the final
	// end-of-last-frame byte offset.
	SentinelTimestamp uint32 = 0xFFFFFFFF

	// DefaultIntervalMS is the Roku BIF spec fallback timestamp multiplier when
	// the header field is zero.
	DefaultIntervalMS uint32 = 1000

	// MaxFrames bounds the number of thumbnails accepted by Decode and Validate.
	MaxFrames = 100_000

	// MaxArchiveBytes bounds total decoded BIF size (128 MiB).
	MaxArchiveBytes = 128 << 20
)

var (
	// ErrInvalidMagic is returned when input does not begin with the 8-byte BIF signature.
	ErrInvalidMagic = errors.New("bif: invalid magic header")

	// ErrUnsupportedVersion is returned when the BIF header version is not 0.
	ErrUnsupportedVersion = errors.New("bif: unsupported format version")

	// ErrInvalidArchive is returned when a BIF index table or frame offset fails bounds checks.
	ErrInvalidArchive = errors.New("bif: invalid archive")

	// ErrArchiveTooLarge is returned when an archive exceeds MaxArchiveBytes or MaxFrames.
	ErrArchiveTooLarge = errors.New("bif: archive exceeds size bounds")
)

// Frame represents one trickplay thumbnail image entry in a BIF archive.
type Frame struct {
	Timestamp   uint32
	TimestampMS uint64
	Offset      uint32
	Data        []byte
}

// Archive represents a decoded BIF v0 trickplay archive.
type Archive struct {
	Version    uint32
	IntervalMS uint32
	Frames     []Frame
}

func validateRaw(raw []byte) (version, frameCount, intervalMS, sentinelOffset uint32, indexEnd uint64, err error) {
	if len(raw) > MaxArchiveBytes {
		return 0, 0, 0, 0, 0, fmt.Errorf("%w: exceeds %d bytes", ErrArchiveTooLarge, MaxArchiveBytes)
	}
	if len(raw) < HeaderSize+IndexEntrySize {
		return 0, 0, 0, 0, 0, fmt.Errorf("%w: truncated header (%d bytes)", ErrInvalidArchive, len(raw))
	}
	if string(raw[0:8]) != Magic {
		return 0, 0, 0, 0, 0, ErrInvalidMagic
	}

	version = binary.LittleEndian.Uint32(raw[8:12])
	if version != Version0 {
		return 0, 0, 0, 0, 0, fmt.Errorf("%w: version %d", ErrUnsupportedVersion, version)
	}

	frameCount = binary.LittleEndian.Uint32(raw[12:16])
	if frameCount > MaxFrames {
		return 0, 0, 0, 0, 0, fmt.Errorf("%w: %d frames exceeds max %d", ErrArchiveTooLarge, frameCount, MaxFrames)
	}

	intervalMS = binary.LittleEndian.Uint32(raw[16:20])
	if intervalMS == 0 {
		intervalMS = DefaultIntervalMS
	}

	indexEnd = uint64(HeaderSize) + (uint64(frameCount)+1)*IndexEntrySize
	totalLen := uint64(len(raw))
	if indexEnd > totalLen {
		return 0, 0, 0, 0, 0, fmt.Errorf("%w: truncated index table (need %d bytes, have %d)", ErrInvalidArchive, indexEnd, totalLen)
	}

	sentinelPos := HeaderSize + int(frameCount)*IndexEntrySize
	sentinelTS := binary.LittleEndian.Uint32(raw[sentinelPos : sentinelPos+4])
	sentinelOffset = binary.LittleEndian.Uint32(raw[sentinelPos+4 : sentinelPos+8])
	if sentinelTS != SentinelTimestamp {
		return 0, 0, 0, 0, 0, fmt.Errorf("%w: missing 0xFFFFFFFF index sentinel (got 0x%08X)", ErrInvalidArchive, sentinelTS)
	}
	if uint64(sentinelOffset) < indexEnd || uint64(sentinelOffset) > totalLen {
		return 0, 0, 0, 0, 0, fmt.Errorf("%w: sentinel offset %d out of bounds [%d, %d]", ErrInvalidArchive, sentinelOffset, indexEnd, totalLen)
	}

	for i := uint32(0); i < frameCount; i++ {
		pos := HeaderSize + int(i)*IndexEntrySize
		off := binary.LittleEndian.Uint32(raw[pos+4 : pos+8])

		var nextOff uint32
		if i+1 < frameCount {
			nextPos := pos + IndexEntrySize
			nextOff = binary.LittleEndian.Uint32(raw[nextPos+4 : nextPos+8])
		} else {
			nextOff = sentinelOffset
		}

		if uint64(off) < indexEnd || off > nextOff || uint64(nextOff) > totalLen {
			return 0, 0, 0, 0, 0, fmt.Errorf("%w: frame %d offset range [%d, %d) out of bounds", ErrInvalidArchive, i, off, nextOff)
		}
	}

	return version, frameCount, intervalMS, sentinelOffset, indexEnd, nil
}

// Validate performs zero-allocation BIF v0 header, index sentinel, and frame
// offset bounds validation directly over raw and returns the frame count.
func Validate(raw []byte) (frameCount int, err error) {
	_, count, _, _, _, err := validateRaw(raw)
	if err != nil {
		return 0, err
	}
	return int(count), nil
}

// Decode parses and validates a BIF v0 binary archive from r with strict header,
// index sentinel, and frame offset bounds checks.
func Decode(r io.Reader) (*Archive, error) {
	if r == nil {
		return nil, errors.New("bif: nil reader")
	}

	raw, err := io.ReadAll(io.LimitReader(r, MaxArchiveBytes+1))
	if err != nil {
		return nil, err
	}
	version, frameCount, intervalMS, sentinelOffset, _, err := validateRaw(raw)
	if err != nil {
		return nil, err
	}

	frames := make([]Frame, frameCount)
	for i := uint32(0); i < frameCount; i++ {
		pos := HeaderSize + int(i)*IndexEntrySize
		ts := binary.LittleEndian.Uint32(raw[pos : pos+4])
		off := binary.LittleEndian.Uint32(raw[pos+4 : pos+8])

		var nextOff uint32
		if i+1 < frameCount {
			nextPos := pos + IndexEntrySize
			nextOff = binary.LittleEndian.Uint32(raw[nextPos+4 : nextPos+8])
		} else {
			nextOff = sentinelOffset
		}

		frames[i] = Frame{
			Timestamp:   ts,
			TimestampMS: uint64(ts) * uint64(intervalMS),
			Offset:      off,
			Data:        raw[off:nextOff],
		}
	}

	return &Archive{
		Version:    version,
		IntervalMS: intervalMS,
		Frames:     frames,
	}, nil
}
