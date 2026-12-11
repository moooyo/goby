package stream

import "encoding/binary"

const (
	// tfhd flags (ISO/IEC 14496-12 Section 8.8.7).
	tfhdFlagBaseDataOffsetPresent         uint32 = 0x000001
	tfhdFlagSampleDescriptionIndexPresent uint32 = 0x000002
	tfhdFlagDefaultSampleDurationPresent  uint32 = 0x000008
	tfhdFlagDefaultSampleSizePresent      uint32 = 0x000010
	tfhdFlagDefaultSampleFlagsPresent     uint32 = 0x000020
	tfhdFlagDefaultBaseIsMoof             uint32 = 0x020000

	// trun flags (ISO/IEC 14496-12 Section 8.8.8).
	trunFlagDataOffsetPresent       uint32 = 0x000001
	trunFlagFirstSampleFlagsPresent uint32 = 0x000004
	trunFlagSampleDurationPresent   uint32 = 0x000100
	trunFlagSampleSizePresent       uint32 = 0x000200
	trunFlagSampleFlagsPresent      uint32 = 0x000400
	trunFlagSampleCTOPresent        uint32 = 0x000800

	// ISO/IEC 14496-12 Section 8.8.3.1 sample_flags.
	sampleFlagSync    uint32 = 0x02000000
	sampleFlagNonSync uint32 = 0x01010000
)

type mp4Box struct {
	typ     string
	payload []byte
}

func walkMP4Boxes(data []byte, fn func(box mp4Box) error) error {
	pos := 0
	for pos+8 <= len(data) {
		typ, boxRaw, hdrLen, nextPos, err := nextRawBox(data, pos)
		if err != nil {
			return err
		}
		if err := fn(mp4Box{typ: typ, payload: boxRaw[hdrLen:]}); err != nil {
			return err
		}
		pos = nextPos
	}
	return nil
}

// boxWriter builds big-endian ISO BMFF boxes in a contiguous byte buffer.
type boxWriter struct {
	buf []byte
}

func newBoxWriter(capHint int) *boxWriter { return &boxWriter{buf: make([]byte, 0, capHint)} }
func (w *boxWriter) bytes() []byte        { return w.buf }
func (w *boxWriter) len() int             { return len(w.buf) }
func (w *boxWriter) u8(v uint8)           { w.buf = append(w.buf, v) }
func (w *boxWriter) u24(v uint32)         { w.buf = append(w.buf, byte(v>>16), byte(v>>8), byte(v)) }
func (w *boxWriter) u32(v uint32)         { w.buf = binary.BigEndian.AppendUint32(w.buf, v) }
func (w *boxWriter) i32(v int32)          { w.buf = binary.BigEndian.AppendUint32(w.buf, uint32(v)) }
func (w *boxWriter) u64(v uint64)         { w.buf = binary.BigEndian.AppendUint64(w.buf, v) }
func (w *boxWriter) raw(b []byte)         { w.buf = append(w.buf, b...) }
func (w *boxWriter) patchI32(off int, v int32) {
	binary.BigEndian.PutUint32(w.buf[off:off+4], uint32(v))
}

func (w *boxWriter) zeros(n int) {
	if n <= 0 {
		return
	}
	start := len(w.buf)
	if cap(w.buf)-start >= n {
		w.buf = w.buf[:start+n]
		clear(w.buf[start:])
		return
	}
	w.buf = append(w.buf, make([]byte, n)...)
}

func (w *boxWriter) fourCC(s string) {
	if len(s) == 4 {
		w.buf = append(w.buf, s[0], s[1], s[2], s[3])
		return
	}
	var tmp [4]byte
	copy(tmp[:], s)
	w.buf = append(w.buf, tmp[:]...)
}

func (w *boxWriter) beginBox(typ string) int {
	start := len(w.buf)
	w.u32(0)
	w.fourCC(typ)
	return start
}

func (w *boxWriter) beginFullBox(typ string, version uint8, flags uint32) int {
	start := w.beginBox(typ)
	w.u8(version)
	w.u24(flags)
	return start
}

func (w *boxWriter) endBox(start int) {
	binary.BigEndian.PutUint32(w.buf[start:start+4], uint32(len(w.buf)-start))
}
