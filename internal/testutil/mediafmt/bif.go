package mediafmt

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"

	"github.com/moooyo/goby/internal/kernel/bif"
)

// EncodeBIF writes a spec-compliant BIF v0 binary archive containing frames at
// fixed intervalMS millisecond intervals to w.
func EncodeBIF(w io.Writer, intervalMS uint32, frames [][]byte) error {
	if w == nil {
		return errors.New("bif: nil writer")
	}
	if len(frames) > bif.MaxFrames {
		return fmt.Errorf("%w: %d frames exceeds max %d", bif.ErrArchiveTooLarge, len(frames), bif.MaxFrames)
	}
	if intervalMS == 0 {
		intervalMS = bif.DefaultIntervalMS
	}

	indexBytes := uint64(len(frames)+1) * bif.IndexEntrySize
	curOffset := uint64(bif.HeaderSize) + indexBytes
	offsets := make([]uint32, len(frames)+1)

	for i, frame := range frames {
		if curOffset > bif.MaxArchiveBytes || curOffset > math.MaxUint32 {
			return fmt.Errorf("%w: offset %d exceeds limit", bif.ErrArchiveTooLarge, curOffset)
		}
		offsets[i] = uint32(curOffset)
		frameLen := uint64(len(frame))
		if frameLen > bif.MaxArchiveBytes || curOffset+frameLen > bif.MaxArchiveBytes || curOffset+frameLen > math.MaxUint32 {
			return fmt.Errorf("%w: total size exceeds limit", bif.ErrArchiveTooLarge)
		}
		curOffset += frameLen
	}
	offsets[len(frames)] = uint32(curOffset)

	var hdr [bif.HeaderSize]byte
	copy(hdr[0:8], bif.Magic)
	binary.LittleEndian.PutUint32(hdr[8:12], bif.Version0)
	binary.LittleEndian.PutUint32(hdr[12:16], uint32(len(frames)))
	binary.LittleEndian.PutUint32(hdr[16:20], intervalMS)
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}

	idxBuf := make([]byte, indexBytes)
	for i := 0; i < len(frames); i++ {
		pos := i * bif.IndexEntrySize
		binary.LittleEndian.PutUint32(idxBuf[pos:pos+4], uint32(i))
		binary.LittleEndian.PutUint32(idxBuf[pos+4:pos+8], offsets[i])
	}
	sentinelPos := len(frames) * bif.IndexEntrySize
	binary.LittleEndian.PutUint32(idxBuf[sentinelPos:sentinelPos+4], bif.SentinelTimestamp)
	binary.LittleEndian.PutUint32(idxBuf[sentinelPos+4:sentinelPos+8], offsets[len(frames)])
	if _, err := w.Write(idxBuf); err != nil {
		return err
	}

	for _, frame := range frames {
		if len(frame) == 0 {
			continue
		}
		if _, err := w.Write(frame); err != nil {
			return err
		}
	}
	return nil
}
