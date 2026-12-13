package cmaftest

import (
	"bytes"
	"compress/flate"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"math"

	"github.com/moooyo/goby/internal/kernel/cmaf"
)

const (
	indexHeaderSize        = 64
	indexTOCEntrySize      = 16
	indexKnownFlagsMask    = cmaf.IndexFlagPrebuiltInits | cmaf.IndexFlagScannedMKVCues
	indexMaxAudioTracks    = 64
	indexMaxSubtitleTracks = 128
	indexMaxKeyframes      = 500_000
	indexMaxMKVCues        = 500_000
	indexMaxInitBytes      = 2 << 20 // 2 MiB per prebuilt init segment
	indexMaxCodecConfig    = 1 << 20 // 1 MiB per track codec config
	indexDeflateMinBytes   = 4 << 10 // compress Section 2 with raw deflate when > 4 KiB

	indexContainerMP4 uint8 = 1
	indexContainerMKV uint8 = 2

	indexSectionSummary         uint16 = 1
	indexSectionContainerTables uint16 = 2

	indexCodecRaw     uint8 = 0
	indexCodecDeflate uint8 = 1
)

var (
	indexMagicBytes = [4]byte{'G', 'B', 'I', 'X'}
	castagnoliTable = crc32.MakeTable(crc32.Castagnoli)
)

type indexTOCEntry struct {
	sectionType uint16
	codec       uint8
	flags       uint8
	offset      uint32
	encodedLen  uint32
	decodedLen  uint32
}

// MarshalMultiAudioIndex serializes idx into the binary goby.idx.v2 format.
func MarshalMultiAudioIndex(idx *BuiltIndex, sourceMtimeNS int64, opts IndexEncodeOptions) ([]byte, error) {
	if idx == nil {
		return nil, fmt.Errorf("%w: nil index", cmaf.ErrInvalidIndexBlob)
	}
	if opts.Flags&^indexKnownFlagsMask != 0 {
		return nil, fmt.Errorf("%w: reserved header flags set", cmaf.ErrInvalidIndexBlob)
	}
	if len(idx.AudioTracks) > indexMaxAudioTracks {
		return nil, fmt.Errorf("%w: too many audio tracks", cmaf.ErrInvalidIndexBlob)
	}
	if len(idx.SubtitleTracks) > indexMaxSubtitleTracks {
		return nil, fmt.Errorf("%w: too many subtitle tracks", cmaf.ErrInvalidIndexBlob)
	}
	if len(idx.Keyframes) > indexMaxKeyframes {
		return nil, fmt.Errorf("%w: too many keyframes", cmaf.ErrInvalidIndexBlob)
	}
	if idx.VideoTrackIdx < -1 || idx.VideoTrackIdx > math.MaxInt32 {
		return nil, fmt.Errorf("%w: invalid video track index", cmaf.ErrInvalidIndexBlob)
	}
	if (idx.VideoTrackIdx >= 0) != (idx.VideoTrack != nil) {
		return nil, fmt.Errorf("%w: video track presence mismatch", cmaf.ErrInvalidIndexBlob)
	}

	var (
		containerKind  uint8
		sourceFileSize int64
	)
	switch idx.Container {
	case "mp4":
		if idx.MP4 == nil {
			return nil, fmt.Errorf("%w: missing mp4 tables", cmaf.ErrInvalidIndexBlob)
		}
		containerKind = indexContainerMP4
		sourceFileSize = idx.MP4.FileSize
	case "mkv":
		if idx.MKV == nil {
			return nil, fmt.Errorf("%w: missing mkv tables", cmaf.ErrInvalidIndexBlob)
		}
		containerKind = indexContainerMKV
		sourceFileSize = idx.MKV.FileSize
	default:
		return nil, fmt.Errorf("%w: unsupported container %q", cmaf.ErrInvalidIndexBlob, idx.Container)
	}
	if sourceFileSize <= 0 {
		return nil, fmt.Errorf("%w: non-positive source file size", cmaf.ErrInvalidIndexBlob)
	}

	flags := opts.Flags
	includeInits := opts.IncludePrebuiltInits || (flags&cmaf.IndexFlagPrebuiltInits != 0)
	if includeInits {
		flags |= cmaf.IndexFlagPrebuiltInits
	}

	var prebuilt *cmaf.PrebuiltInits
	if includeInits {
		p := &cmaf.PrebuiltInits{}
		if idx.VideoTrack != nil {
			vInit, err := idx.BuildVideoInitSegment()
			if err != nil {
				return nil, fmt.Errorf("cmaftest: build prebuilt video init: %w", err)
			}
			p.Video = vInit
		}
		if len(idx.AudioTracks) > 0 {
			p.Audios = make([][]byte, len(idx.AudioTracks))
			for i, tr := range idx.AudioTracks {
				if !tr.CMAFMuxable {
					continue
				}
				aInit, err := idx.BuildAudioInitSegment(i)
				if err != nil {
					return nil, fmt.Errorf("cmaftest: build prebuilt audio init %d: %w", i, err)
				}
				p.Audios[i] = aInit
			}
		}
		prebuilt = p
	}

	sec1Raw, err := encodeSummarySection(idx, prebuilt)
	if err != nil {
		return nil, err
	}
	if int64(len(sec1Raw)) > cmaf.MaxIndexMemoryBytes {
		return nil, fmt.Errorf("%w: summary section exceeds memory cap", cmaf.ErrInvalidIndexBlob)
	}

	sec2Raw, err := encodeContainerTablesSection(idx)
	if err != nil {
		return nil, err
	}
	if int64(len(sec2Raw)) > cmaf.MaxIndexMemoryBytes {
		return nil, fmt.Errorf("%w: container tables section exceeds memory cap", cmaf.ErrInvalidIndexBlob)
	}

	sec1Codec := indexCodecRaw
	sec1Enc := sec1Raw

	sec2Codec := indexCodecRaw
	sec2Enc := sec2Raw
	if len(sec2Raw) > indexDeflateMinBytes {
		if compressed, ok := deflateRawIfSmaller(sec2Raw); ok {
			sec2Codec = indexCodecDeflate
			sec2Enc = compressed
		}
	}

	const sectionCount = 2
	tocStart := indexHeaderSize
	tocLen := sectionCount * indexTOCEntrySize
	sec1Off := tocStart + tocLen
	sec2Off := sec1Off + len(sec1Enc)
	totalLen := sec2Off + len(sec2Enc)
	if uint64(totalLen) > math.MaxUint32 {
		return nil, fmt.Errorf("%w: encoded index too large", cmaf.ErrInvalidIndexBlob)
	}

	toc := [sectionCount]indexTOCEntry{
		{
			sectionType: indexSectionSummary,
			codec:       sec1Codec,
			flags:       0,
			offset:      uint32(sec1Off),
			encodedLen:  uint32(len(sec1Enc)),
			decodedLen:  uint32(len(sec1Raw)),
		},
		{
			sectionType: indexSectionContainerTables,
			codec:       sec2Codec,
			flags:       0,
			offset:      uint32(sec2Off),
			encodedLen:  uint32(len(sec2Enc)),
			decodedLen:  uint32(len(sec2Raw)),
		},
	}

	payloadCRC := crc32.New(castagnoliTable)
	_, _ = payloadCRC.Write(sec1Enc)
	_, _ = payloadCRC.Write(sec2Enc)

	out := make([]byte, totalLen)
	copy(out[0x00:0x04], indexMagicBytes[:])
	binary.LittleEndian.PutUint16(out[0x04:0x06], cmaf.IndexFormatVersion)
	binary.LittleEndian.PutUint16(out[0x06:0x08], flags)
	out[0x08] = containerKind
	out[0x09] = sectionCount
	binary.LittleEndian.PutUint16(out[0x0A:0x0C], 0) // reserved0
	// 0x0C..0x10 header_crc32c written after [0x10..0x40) and TOC are populated.
	binary.LittleEndian.PutUint64(out[0x10:0x18], uint64(sourceFileSize))
	binary.LittleEndian.PutUint64(out[0x18:0x20], uint64(sourceMtimeNS))
	binary.LittleEndian.PutUint64(out[0x20:0x28], uint64(idx.DurationMS))
	binary.LittleEndian.PutUint64(out[0x28:0x30], uint64(idx.OriginMS))
	binary.LittleEndian.PutUint32(out[0x30:0x34], uint32(int32(idx.VideoTrackIdx)))
	binary.LittleEndian.PutUint32(out[0x34:0x38], uint32(len(idx.AudioTracks)))
	binary.LittleEndian.PutUint64(out[0x38:0x40], uint64(payloadCRC.Sum32()))

	for i, e := range toc {
		off := tocStart + i*indexTOCEntrySize
		binary.LittleEndian.PutUint16(out[off+0:off+2], e.sectionType)
		out[off+2] = e.codec
		out[off+3] = e.flags
		binary.LittleEndian.PutUint32(out[off+4:off+8], e.offset)
		binary.LittleEndian.PutUint32(out[off+8:off+12], e.encodedLen)
		binary.LittleEndian.PutUint32(out[off+12:off+16], e.decodedLen)
	}

	hdrCRC := crc32.New(castagnoliTable)
	_, _ = hdrCRC.Write(out[0x10 : tocStart+tocLen])
	binary.LittleEndian.PutUint32(out[0x0C:0x10], hdrCRC.Sum32())

	copy(out[sec1Off:], sec1Enc)
	copy(out[sec2Off:], sec2Enc)
	return out, nil
}

func deflateRawIfSmaller(raw []byte) ([]byte, bool) {
	var buf bytes.Buffer
	w, err := flate.NewWriter(&buf, flate.DefaultCompression)
	if err != nil {
		return nil, false
	}
	if _, err := w.Write(raw); err != nil {
		_ = w.Close()
		return nil, false
	}
	if err := w.Close(); err != nil {
		return nil, false
	}
	if buf.Len() >= len(raw) {
		return nil, false
	}
	return buf.Bytes(), true
}

func encodeSummarySection(idx *BuiltIndex, prebuilt *cmaf.PrebuiltInits) ([]byte, error) {
	var w binWriter
	if idx.VideoTrack != nil {
		if err := encodeTrackConfig(&w, *idx.VideoTrack, true); err != nil {
			return nil, err
		}
	}
	for _, tr := range idx.AudioTracks {
		if tr.ContainerTrackIndex < 0 {
			return nil, fmt.Errorf("%w: negative audio container track index", cmaf.ErrInvalidIndexBlob)
		}
		w.putUvarint(uint64(tr.ContainerTrackIndex))
		w.putUvarint(tr.TrackNumber)
		if tr.CMAFMuxable {
			w.putByte(1)
		} else {
			w.putByte(0)
		}
		w.putString(tr.CodecID)
		w.putString(tr.Title)
		if err := encodeTrackConfig(&w, tr.Config, tr.CMAFMuxable); err != nil {
			return nil, err
		}
	}

	w.putUvarint(uint64(len(idx.SubtitleTracks)))
	for _, st := range idx.SubtitleTracks {
		if st.ContainerTrackIndex < 0 {
			return nil, fmt.Errorf("%w: negative subtitle container track index", cmaf.ErrInvalidIndexBlob)
		}
		if len(st.CodecPrivate) > indexMaxCodecConfig {
			return nil, fmt.Errorf("%w: subtitle codec private too large", cmaf.ErrInvalidIndexBlob)
		}
		w.putUvarint(uint64(st.ContainerTrackIndex))
		w.putUvarint(st.TrackNumber)
		w.putString(st.CodecID)
		w.putString(st.Language)
		w.putString(st.Title)
		var stFlags byte
		if st.IsDefault {
			stFlags |= 1 << 0
		}
		if st.IsForced {
			stFlags |= 1 << 1
		}
		w.putByte(stFlags)
		w.putUvarint(st.DefaultDurationNs)
		w.putBytes(st.CodecPrivate)
	}

	if idx.GlobalMaxReorderDepth < 0 {
		return nil, fmt.Errorf("%w: negative global reorder depth", cmaf.ErrInvalidIndexBlob)
	}
	w.putUvarint(uint64(idx.GlobalMaxReorderDepth))
	w.putSvarint(idx.VideoReorderShift)

	w.putUvarint(uint64(len(idx.Keyframes)))
	if len(idx.Keyframes) > 0 {
		var prevSample int
		for _, kf := range idx.Keyframes {
			if kf.SampleIndex < prevSample {
				return nil, fmt.Errorf("%w: non-monotonic keyframe sample index", cmaf.ErrInvalidIndexBlob)
			}
			w.putUvarint(uint64(kf.SampleIndex - prevSample))
			prevSample = kf.SampleIndex
		}
		var prevPTS int64
		for _, kf := range idx.Keyframes {
			w.putSvarint(kf.PTS - prevPTS)
			prevPTS = kf.PTS
		}
		for _, kf := range idx.Keyframes {
			w.putSvarint(kf.DTS - kf.PTS)
		}
		var prevTimeMS int64
		for _, kf := range idx.Keyframes {
			w.putSvarint(kf.TimeMS - prevTimeMS)
			prevTimeMS = kf.TimeMS
		}
		var prevOffset int64
		for _, kf := range idx.Keyframes {
			if kf.Offset < prevOffset {
				return nil, fmt.Errorf("%w: non-monotonic keyframe byte offset", cmaf.ErrInvalidIndexBlob)
			}
			w.putUvarint(uint64(kf.Offset - prevOffset))
			prevOffset = kf.Offset
		}
	}

	if prebuilt != nil {
		if idx.VideoTrack != nil {
			if len(prebuilt.Video) > indexMaxInitBytes {
				return nil, fmt.Errorf("%w: prebuilt video init too large", cmaf.ErrInvalidIndexBlob)
			}
			w.putBytes(prebuilt.Video)
		}
		for i := range idx.AudioTracks {
			var aInit []byte
			if i < len(prebuilt.Audios) {
				aInit = prebuilt.Audios[i]
			}
			if len(aInit) > indexMaxInitBytes {
				return nil, fmt.Errorf("%w: prebuilt audio init too large", cmaf.ErrInvalidIndexBlob)
			}
			w.putBytes(aInit)
		}
	}
	return w.buf, nil
}

func encodeTrackConfig(w *binWriter, cfg cmaf.TrackConfig, requireCMAFCodec bool) error {
	if requireCMAFCodec {
		if !cfg.Codec.Valid() {
			return fmt.Errorf("%w: invalid track codec %q", cmaf.ErrInvalidIndexBlob, cfg.Codec)
		}
	} else if !cfg.Codec.IsAnyAudio() && !cfg.Codec.Valid() {
		return fmt.Errorf("%w: invalid track codec %q", cmaf.ErrInvalidIndexBlob, cfg.Codec)
	}
	w.putUvarint(uint64(cfg.TrackID))
	w.putString(string(cfg.Codec))
	w.putUvarint(uint64(cfg.Timescale))
	w.putUvarint(cfg.Duration)
	w.putString(cfg.Language)

	w.putUvarint(uint64(cfg.Width))
	w.putUvarint(uint64(cfg.Height))
	w.putUvarint(uint64(cfg.PixelAspect[0]))
	w.putUvarint(uint64(cfg.PixelAspect[1]))
	if cfg.ColorInfo != nil {
		w.putByte(1)
		w.putUvarint(uint64(cfg.ColorInfo.ColourPrimaries))
		w.putUvarint(uint64(cfg.ColorInfo.TransferCharacteristics))
		w.putUvarint(uint64(cfg.ColorInfo.MatrixCoefficients))
		if cfg.ColorInfo.FullRange {
			w.putByte(1)
		} else {
			w.putByte(0)
		}
	} else {
		w.putByte(0)
	}

	w.putString(cfg.SampleEntryType)
	w.putBytes(cfg.MasteringDisplay)
	w.putBytes(cfg.ContentLightLevel)
	w.putString(cfg.DVConfigBoxType)
	w.putBytes(cfg.DVConfig)

	w.putUvarint(uint64(cfg.SampleRate))
	w.putUvarint(uint64(cfg.Channels))
	w.putUvarint(uint64(cfg.SampleSize))
	w.putBytes(cfg.CodecConfig)
	w.putUvarint(uint64(cfg.DefaultSampleDuration))
	w.putUvarint(uint64(cfg.DefaultSampleSize))
	if cfg.NALLengthSize < 0 || cfg.NALLengthSize > 4 {
		return fmt.Errorf("%w: invalid NAL length size %d", cmaf.ErrInvalidIndexBlob, cfg.NALLengthSize)
	}
	w.putUvarint(uint64(cfg.NALLengthSize))
	return nil
}

func encodeContainerTablesSection(idx *BuiltIndex) ([]byte, error) {
	switch idx.Container {
	case "mp4":
		return encodeMP4TablesSection(idx)
	case "mkv":
		return encodeMKVTablesSection(idx)
	default:
		return nil, fmt.Errorf("%w: unknown container %q", cmaf.ErrInvalidIndexBlob, idx.Container)
	}
}

func encodeMP4TablesSection(idx *BuiltIndex) ([]byte, error) {
	m := idx.MP4
	if m == nil {
		return nil, fmt.Errorf("%w: missing mp4 index", cmaf.ErrInvalidIndexBlob)
	}
	tables := make([]*MP4TrackTable, 0, 1+len(m.Audios))
	if idx.VideoTrackIdx >= 0 {
		if m.Video == nil {
			return nil, fmt.Errorf("%w: missing mp4 video table", cmaf.ErrInvalidIndexBlob)
		}
		tables = append(tables, m.Video)
	}
	if len(m.Audios) != len(idx.AudioTracks) {
		return nil, fmt.Errorf("%w: mp4 audio table count mismatch", cmaf.ErrInvalidIndexBlob)
	}
	for _, a := range m.Audios {
		if a == nil {
			return nil, fmt.Errorf("%w: nil mp4 audio table", cmaf.ErrInvalidIndexBlob)
		}
		tables = append(tables, a)
	}

	var w binWriter
	w.putUvarint(uint64(m.MovieTimescale))
	w.putUvarint(m.MovieDuration)
	w.putUvarint(uint64(len(tables)))

	for _, tbl := range tables {
		if err := encodeMP4TrackTable(&w, tbl); err != nil {
			return nil, err
		}
	}
	return w.buf, nil
}

func encodeMP4TrackTable(w *binWriter, tbl *MP4TrackTable) error {
	w.putUvarint(uint64(tbl.SampleCount))
	w.putUvarint(uint64(tbl.ConstSize))
	w.putSvarint(tbl.TotalDuration)
	w.putSvarint(tbl.EditShift)
	w.putSvarint(tbl.DTSShift)
	w.putSvarint(int64(tbl.CTSShift))

	w.putUvarint(uint64(len(tbl.STTS)))
	for _, e := range tbl.STTS {
		w.putUvarint(uint64(e.Count))
		w.putUvarint(uint64(e.Delta))
	}

	w.putUvarint(uint64(len(tbl.CTTS)))
	for _, e := range tbl.CTTS {
		w.putUvarint(uint64(e.Count))
		w.putSvarint(int64(e.Offset))
	}

	w.putUvarint(uint64(len(tbl.STSC)))
	var prevChunk uint32
	for _, e := range tbl.STSC {
		if e.FirstChunk <= prevChunk || e.SamplesPerChunk == 0 {
			return fmt.Errorf("%w: invalid stsc entry", cmaf.ErrInvalidIndexBlob)
		}
		w.putUvarint(uint64(e.FirstChunk - prevChunk))
		w.putUvarint(uint64(e.SamplesPerChunk))
		prevChunk = e.FirstChunk
	}

	if tbl.HasSTSS {
		w.putByte(1)
		w.putUvarint(uint64(len(tbl.STSS)))
		w.putDeltaU32(tbl.STSS)
	} else {
		w.putByte(0)
	}

	if len(tbl.CO64) > 0 {
		w.putByte(1)
		w.putUvarint(uint64(len(tbl.CO64)))
		var prev uint64
		for _, off := range tbl.CO64 {
			w.putSvarint(int64(off - prev))
			prev = off
		}
	} else {
		w.putByte(0)
		w.putUvarint(uint64(len(tbl.STCO32)))
		w.putDeltaU32(tbl.STCO32)
	}

	if tbl.ConstSize == 0 {
		if uint32(len(tbl.SampleSizes)) != tbl.SampleCount {
			return fmt.Errorf("%w: sampleSizes length mismatch", cmaf.ErrInvalidIndexBlob)
		}
		w.putDeltaU32(tbl.SampleSizes)
	}
	return nil
}

func encodeMKVTablesSection(idx *BuiltIndex) ([]byte, error) {
	m := idx.MKV
	if m == nil {
		return nil, fmt.Errorf("%w: missing mkv index", cmaf.ErrInvalidIndexBlob)
	}
	if m.SegDataOffset < 0 || m.SegEndOffset < m.SegDataOffset || m.TimestampScale == 0 {
		return nil, fmt.Errorf("%w: invalid mkv segment bounds", cmaf.ErrInvalidIndexBlob)
	}
	if idx.VideoTrackIdx >= 0 && m.Video == nil {
		return nil, fmt.Errorf("%w: missing mkv video info", cmaf.ErrInvalidIndexBlob)
	}
	if len(m.Audios) != len(idx.AudioTracks) {
		return nil, fmt.Errorf("%w: mkv audio info count mismatch", cmaf.ErrInvalidIndexBlob)
	}
	if len(m.Cues) > indexMaxMKVCues {
		return nil, fmt.Errorf("%w: too many mkv cues", cmaf.ErrInvalidIndexBlob)
	}
	if int64(len(m.RawHeader)) > cmaf.MaxMKVHeaderElementBytes {
		return nil, fmt.Errorf("%w: mkv raw header too large", cmaf.ErrInvalidIndexBlob)
	}

	var w binWriter
	w.putUvarint(uint64(m.SegDataOffset))
	w.putUvarint(uint64(m.SegEndOffset))
	w.putUvarint(m.TimestampScale)

	if idx.VideoTrackIdx >= 0 {
		w.putUvarint(m.Video.TrackNumber)
		w.putUvarint(m.Video.DefaultDurNs)
	}
	for _, a := range m.Audios {
		if a == nil {
			return nil, fmt.Errorf("%w: nil mkv audio info", cmaf.ErrInvalidIndexBlob)
		}
		w.putUvarint(a.TrackNumber)
		w.putUvarint(a.DefaultDurNs)
	}

	w.putBytes(m.RawHeader)

	w.putUvarint(uint64(len(m.Cues)))
	if len(m.Cues) > 0 {
		var prevCueTime int64
		for _, c := range m.Cues {
			w.putSvarint(c.CueTime - prevCueTime)
			prevCueTime = c.CueTime
		}
		var prevTimeMS int64
		for _, c := range m.Cues {
			w.putSvarint(c.TimeMS - prevTimeMS)
			prevTimeMS = c.TimeMS
		}
		var prevOff int64
		for _, c := range m.Cues {
			w.putSvarint(c.ClusterOffset - prevOff)
			prevOff = c.ClusterOffset
		}
	}
	return w.buf, nil
}

type binWriter struct{ buf []byte }

func (w *binWriter) putByte(b byte)      { w.buf = append(w.buf, b) }
func (w *binWriter) putUvarint(v uint64) { w.buf = binary.AppendUvarint(w.buf, v) }
func (w *binWriter) putSvarint(v int64)  { w.buf = binary.AppendVarint(w.buf, v) }
func (w *binWriter) putBytes(b []byte)   { w.putUvarint(uint64(len(b))); w.buf = append(w.buf, b...) }
func (w *binWriter) putString(s string)  { w.putUvarint(uint64(len(s))); w.buf = append(w.buf, s...) }

func (w *binWriter) putDeltaU32(vals []uint32) {
	var prev int64
	for _, v := range vals {
		cur := int64(v)
		w.putSvarint(cur - prev)
		prev = cur
	}
}
