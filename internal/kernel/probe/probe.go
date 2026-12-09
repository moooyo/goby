// Package probe implements a pure Go standard-library container header prober
// operating on io.ReaderAt + size for MP4/MOV, Matroska/WebM, FLAC, and Ogg
// (Opus/Vorbis). Unsupported or ambiguous containers return (AssetFacts{}, false)
// so callers can fall back cleanly to ffprobe.
package probe

import (
	"io"
	"math"
	"math/bits"
	"strings"
)

const (
	// SourceNative identifies facts extracted by the pure-Go container prober.
	SourceNative = "native"

	// Canonical stream kind values for StreamFacts.Kind.
	KindVideo    = "video"
	KindAudio    = "audio"
	KindSubtitle = "subtitle"

	// Bounded resource caps so corrupted or massive headers fall back cleanly.
	maxMoovBytes            = 16 << 20 // 16 MiB
	maxEBMLBlockBytes       = 4 << 20  // 4 MiB
	maxAudioHeaderBytes     = 64 << 10 // 64 KiB
	maxVorbisCommentBytes   = 1 << 20  // 1 MiB
	maxOggHeaderScanBytes   = 1 << 20  // 1 MiB
	oggTailWindowBytes      = 64 << 10 // 64 KiB
	maxOggPageBytes         = 65307
	maxFLACMetadataBlocks   = 256
	maxVorbisCommentCount   = 4096
)

// AssetFacts holds protocol-neutral technical container facts extracted from a
// media asset without spawning external processes.
type AssetFacts struct {
	Container   string
	DurationMS  int64
	BitrateBPS  int64
	ProbeSource string
	Streams     []StreamFacts
	Chapters    []ChapterFacts
}

// StreamFacts describes one video, audio, or subtitle elementary stream.
type StreamFacts struct {
	Index         int
	Kind          string // "video", "audio", or "subtitle"
	Codec         string
	Profile       string
	BitDepth      int
	Chroma        string // e.g. "4:2:0", "4:2:2", "4:4:4", "4:0:0"
	Width         int
	Height        int
	ColorSpace    string
	ColorTransfer string
	DVProfile     int
	Interlaced    bool
	Channels      int
	ChannelLayout string
	SampleRate    int
	Language      string
	Title         string
	IsDefault     bool
	IsForced      bool
}

// ChapterFacts describes one chapter marker in milliseconds.
type ChapterFacts struct {
	StartMS int64
	EndMS   int64
	Title   string
}

// Probe inspects container headers from r (of total byte length size) and
// extracts AssetFacts for self-contained MP4/MOV, Matroska/WebM, FLAC, and Ogg
// (Opus/Vorbis) streams.
//
// Any unsupported container, encrypted stream, HDR/Dolby Vision stream,
// fragmented MP4, attached cover picture, or ambiguous codec configuration
// returns (AssetFacts{}, false) so callers can fall back to ffprobe.
func Probe(r io.ReaderAt, size int64) (AssetFacts, bool) {
	if r == nil || size < 16 {
		return AssetFacts{}, false
	}
	var head [16]byte
	if !readFullAt(r, head[:], 0) {
		return AssetFacts{}, false
	}

	// EBML / Matroska / WebM signature: 0x1A 0x45 0xDF 0xA3
	if head[0] == 0x1a && head[1] == 0x45 && head[2] == 0xdf && head[3] == 0xa3 {
		return probeMKV(r, size)
	}
	// Native FLAC signature: "fLaC"
	if head[0] == 'f' && head[1] == 'L' && head[2] == 'a' && head[3] == 'C' {
		return probeFLAC(r, size)
	}
	// Ogg container signature: "OggS"
	if head[0] == 'O' && head[1] == 'g' && head[2] == 'g' && head[3] == 'S' {
		return probeOgg(r, size)
	}
	// ISO BMFF / MP4 / MOV top-level box types at bytes [4:8].
	switch string(head[4:8]) {
	case "ftyp", "moov", "mdat", "free", "skip", "wide", "pnot":
		return probeMP4(r, size)
	}
	return AssetFacts{}, false
}

func readFullAt(r io.ReaderAt, buf []byte, off int64) bool {
	if off < 0 {
		return false
	}
	n, err := r.ReadAt(buf, off)
	if n != len(buf) {
		return false
	}
	return err == nil || err == io.EOF
}

// msFromRatio computes round-to-nearest (num * 1000) / den using 128-bit
// intermediate arithmetic without overflow.
func msFromRatio(num, den int64) (int64, bool) {
	if num <= 0 || den <= 0 {
		return 0, false
	}
	hi, lo := bits.Mul64(uint64(num), 1_000)
	ud := uint64(den)
	half := ud >> 1
	var carry uint64
	lo, carry = bits.Add64(lo, half, 0)
	hi += carry
	if hi >= ud {
		return 0, false
	}
	q, _ := bits.Div64(hi, lo, ud)
	if q > math.MaxInt64 {
		return 0, false
	}
	return int64(q), true
}

// formatBitrateBPS computes overall container bitrate in bits/sec from byte
// size and duration in milliseconds without int64 overflow.
func formatBitrateBPS(fileSize, durationMS int64) int64 {
	if fileSize <= 0 || durationMS <= 0 {
		return 0
	}
	// bitsPerSec = (fileSize * 8 * 1000) / durationMS
	hi, lo := bits.Mul64(uint64(fileSize), 8_000)
	ud := uint64(durationMS)
	if hi >= ud {
		return 0
	}
	q, _ := bits.Div64(hi, lo, ud)
	if q > math.MaxInt64 {
		return 0
	}
	return int64(q)
}

func normalizeLanguageTag(lang string) string {
	lang = strings.ToLower(strings.TrimSpace(strings.TrimRight(lang, "\x00")))
	if lang == "" || lang == "und" {
		return ""
	}
	return lang
}

// bitReader reads MSB-first bits from a byte slice (used for H.264/HEVC RBSP
// and AV1/AAC/AC-3/DTS configuration records).
type bitReader struct {
	data []byte
	pos  int
}

func (r *bitReader) readBits(n int) (uint32, bool) {
	if n < 0 || n > 32 || r.pos+n > len(r.data)*8 {
		return 0, false
	}
	var v uint32
	for i := 0; i < n; i++ {
		byteIdx := r.pos >> 3
		bitIdx := 7 - (r.pos & 7)
		v = (v << 1) | uint32((r.data[byteIdx]>>bitIdx)&1)
		r.pos++
	}
	return v, true
}

func (r *bitReader) skipBits(n int) bool {
	if n < 0 || r.pos+n > len(r.data)*8 {
		return false
	}
	r.pos += n
	return true
}

func (r *bitReader) readFlag() (bool, bool) {
	v, ok := r.readBits(1)
	return v == 1, ok
}

func (r *bitReader) readUE() (uint32, bool) {
	zeros := 0
	for {
		bit, ok := r.readBits(1)
		if !ok {
			return 0, false
		}
		if bit == 1 {
			break
		}
		zeros++
		if zeros > 31 {
			return 0, false
		}
	}
	if zeros == 0 {
		return 0, true
	}
	rest, ok := r.readBits(zeros)
	if !ok {
		return 0, false
	}
	return ((uint32(1) << zeros) - 1) + rest, true
}

func (r *bitReader) readSE() (int32, bool) {
	ue, ok := r.readUE()
	if !ok {
		return 0, false
	}
	if ue&1 == 1 {
		return int32((ue + 1) >> 1), true
	}
	return -int32(ue >> 1), true
}

func removeEmulationPrevention(nal []byte) []byte {
	out := make([]byte, 0, len(nal))
	zeros := 0
	for i := 0; i < len(nal); i++ {
		b := nal[i]
		if zeros == 2 && b == 0x03 {
			zeros = 0
			continue
		}
		out = append(out, b)
		if b == 0x00 {
			zeros++
		} else {
			zeros = 0
		}
	}
	return out
}

func chromaName(chromaFormat uint32) string {
	switch chromaFormat {
	case 0:
		return "4:0:0"
	case 1:
		return "4:2:0"
	case 2:
		return "4:2:2"
	case 3:
		return "4:4:4"
	default:
		return ""
	}
}

func isHDRTransfer(code uint32) bool {
	// 16 = SMPTE ST 2084 (PQ / HDR10), 17 = SMPTE ST 428, 18 = ARIB STD-B67 (HLG).
	return code == 16 || code == 17 || code == 18
}

func isoColorPrimaries(code uint32) string {
	switch code {
	case 1:
		return "bt709"
	case 4:
		return "bt470m"
	case 5:
		return "bt470bg"
	case 6:
		return "smpte170m"
	case 7:
		return "smpte240m"
	case 8:
		return "film"
	case 9:
		return "bt2020"
	case 11:
		return "smpte431"
	case 12:
		return "smpte432"
	default:
		return ""
	}
}

func isoColorTransfer(code uint32) string {
	switch code {
	case 1:
		return "bt709"
	case 4:
		return "bt470m"
	case 5:
		return "bt470bg"
	case 6:
		return "smpte170m"
	case 7:
		return "smpte240m"
	case 8:
		return "linear"
	case 13:
		return "iec61966-2-1"
	case 14:
		return "bt2020-10"
	case 15:
		return "bt2020-12"
	default:
		return ""
	}
}

func isoColorSpace(code uint32) string {
	switch code {
	case 0:
		return "gbr"
	case 1:
		return "bt709"
	case 4:
		return "fcc"
	case 5:
		return "bt470bg"
	case 6:
		return "smpte170m"
	case 7:
		return "smpte240m"
	case 9:
		return "bt2020nc"
	case 10:
		return "bt2020c"
	default:
		return ""
	}
}

func isBT2020OrHDRColor(primaries, transfer, space string) bool {
	return primaries == "bt2020" ||
		space == "bt2020nc" || space == "bt2020c" ||
		transfer == "bt2020-10" || transfer == "bt2020-12"
}

func defaultChannelLayout(channels int) string {
	switch channels {
	case 1:
		return "mono"
	case 2:
		return "stereo"
	case 3:
		return "2.1"
	case 4:
		return "4.0"
	case 5:
		return "5.0"
	case 6:
		return "5.1"
	case 7:
		return "6.1"
	case 8:
		return "7.1"
	default:
		return ""
	}
}
