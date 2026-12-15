package cmaf

import (
	"encoding/binary"
	"strings"
)

// boxWriter builds big-endian ISO BMFF boxes in a contiguous byte buffer.
type boxWriter struct {
	buf []byte
}

func newBoxWriter(capHint int) *boxWriter { return &boxWriter{buf: make([]byte, 0, capHint)} }
func (w *boxWriter) bytes() []byte        { return w.buf }
func (w *boxWriter) len() int             { return len(w.buf) }
func (w *boxWriter) u8(v uint8)           { w.buf = append(w.buf, v) }
func (w *boxWriter) u16(v uint16)         { w.buf = binary.BigEndian.AppendUint16(w.buf, v) }
func (w *boxWriter) i16(v int16)          { w.buf = binary.BigEndian.AppendUint16(w.buf, uint16(v)) }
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

// identityMatrix is the standard ISO BMFF 3x3 unity transformation matrix.
var identityMatrix = [36]byte{
	0x00, 0x01, 0x00, 0x00, // a = 1.0 (16.16)
	0x00, 0x00, 0x00, 0x00, // b = 0
	0x00, 0x00, 0x00, 0x00, // u = 0
	0x00, 0x00, 0x00, 0x00, // c = 0
	0x00, 0x01, 0x00, 0x00, // d = 1.0 (16.16)
	0x00, 0x00, 0x00, 0x00, // v = 0
	0x00, 0x00, 0x00, 0x00, // x = 0
	0x00, 0x00, 0x00, 0x00, // y = 0
	0x40, 0x00, 0x00, 0x00, // w = 1.0 (2.30)
}

// encodeISO639Lang packs a 3-letter ASCII ISO-639-2/T language code into the
// 15-bit format used by mdhd. Defaults to "und" when empty or invalid.
func encodeISO639Lang(lang string) uint16 {
	lang = strings.ToLower(strings.TrimSpace(strings.TrimRight(lang, "\x00")))
	if len(lang) != 3 ||
		lang[0] < 'a' || lang[0] > 'z' ||
		lang[1] < 'a' || lang[1] > 'z' ||
		lang[2] < 'a' || lang[2] > 'z' {
		lang = "und"
	}
	return uint16(lang[0]-0x60)<<10 | uint16(lang[1]-0x60)<<5 | uint16(lang[2]-0x60)
}

// MP4Box represents a parsed ISO BMFF box header + payload slice.
type MP4Box struct {
	Type    string
	Payload []byte
}

// WalkMP4Boxes iterates over contiguous ISO BMFF boxes in data.
func WalkMP4Boxes(data []byte, fn func(box MP4Box) error) error {
	pos := 0
	for pos+8 <= len(data) {
		size := int64(binary.BigEndian.Uint32(data[pos : pos+4]))
		typ := string(data[pos+4 : pos+8])
		hdrLen := 8
		if size == 1 {
			if pos+16 > len(data) {
				return ErrFallback{Reason: "mp4_truncated_box"}
			}
			u := binary.BigEndian.Uint64(data[pos+8 : pos+16])
			if u < 16 || u > uint64(len(data)-pos) {
				return ErrFallback{Reason: "mp4_invalid_box_size"}
			}
			size = int64(u)
			hdrLen = 16
		} else if size == 0 {
			size = int64(len(data) - pos)
		}
		if size < int64(hdrLen) || int64(pos)+size > int64(len(data)) {
			return ErrFallback{Reason: "mp4_invalid_box_size"}
		}
		if err := fn(MP4Box{Type: typ, Payload: data[pos+hdrLen : pos+int(size)]}); err != nil {
			return err
		}
		pos += int(size)
	}
	return nil
}
