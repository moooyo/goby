package cmaf

import (
	"bytes"
	"compress/flate"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"sort"
)

const (
	// IndexFormatVersion is the current binary format version for goby.idx.v2 blobs.
	IndexFormatVersion uint16 = 2

	// IndexFlagPrebuiltInits indicates Section 1 (SUMMARY) includes prebuilt
	// video and per-audio CMAF init.mp4 segments for zero-compute serving.
	IndexFlagPrebuiltInits uint16 = 1 << 0

	// IndexFlagScannedMKVCues indicates MKV cues were synthesized by scanning
	// clusters rather than read from a container Cues element.
	IndexFlagScannedMKVCues uint16 = 1 << 1
)

const (
	indexHeaderSize        = 64
	indexTOCEntrySize      = 16
	indexKnownFlagsMask    = IndexFlagPrebuiltInits | IndexFlagScannedMKVCues
	indexMaxSections       = 16
	indexMaxAudioTracks    = 64
	indexMaxSubtitleTracks = 128
	indexMaxKeyframes      = 500_000
	indexMaxMKVCues        = 500_000
	indexMaxInitBytes      = 2 << 20 // 2 MiB per prebuilt init segment
	indexMaxCodecConfig    = 1 << 20 // 1 MiB per track codec config
	indexMaxDVConfig       = 64 << 10
	indexMaxShortBytes     = 256
	indexMaxShortString    = 64
	indexMaxTitleString    = 512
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

	// ErrInvalidIndexBlob is returned when a precomputed goby.idx.v2 blob fails
	// structural, checksum, bounds, or source-file-size verification.
	ErrInvalidIndexBlob = errors.New("cmaf: invalid precomputed index blob")
)

// IndexEncodeOptions controls serialization options for MarshalMultiAudioIndex.
type IndexEncodeOptions struct {
	IncludePrebuiltInits bool
	Flags                uint16
}

// PrebuiltInits holds pre-muxed single-track CMAF init.mp4 byte slices decoded
// from Section 1 of a goby.idx.v2 index blob.
type PrebuiltInits struct {
	Video  []byte
	Audios [][]byte
}

// IndexSummary holds Section 1 metadata decoded without decompressing Section 2
// container sample/cue tables.
type IndexSummary struct {
	Container             string
	DurationMS            int64
	OriginMS              int64
	VideoTrack            *TrackConfig
	VideoTrackIdx         int
	AudioTracks           []MultiAudioTrack
	SubtitleTracks        []SubtitleTrack
	Keyframes             []Keyframe
	GlobalMaxReorderDepth int
	VideoReorderShift     int64
	SourceFileSize        int64
	SourceMtimeNS         int64
	Flags                 uint16
}

type indexHeader struct {
	version         uint16
	flags           uint16
	containerKind   uint8
	sectionCount    uint8
	headerCRC32C    uint32
	sourceFileSize  int64
	sourceMtimeNS   int64
	durationMS      int64
	originMS        int64
	videoTrackIdx   int32
	audioTrackCount uint32
	totalPayloadCRC uint64
}

type indexTOCEntry struct {
	sectionType uint16
	codec       uint8
	flags       uint8
	offset      uint32
	encodedLen  uint32
	decodedLen  uint32
}

// MarshalMultiAudioIndex serializes idx into the binary goby.idx.v2 format.
func MarshalMultiAudioIndex(idx *MultiAudioIndex, sourceMtimeNS int64, opts IndexEncodeOptions) ([]byte, error) {
	if idx == nil {
		return nil, fmt.Errorf("%w: nil index", ErrInvalidIndexBlob)
	}
	if opts.Flags&^indexKnownFlagsMask != 0 {
		return nil, fmt.Errorf("%w: reserved header flags set", ErrInvalidIndexBlob)
	}
	if len(idx.AudioTracks) > indexMaxAudioTracks {
		return nil, fmt.Errorf("%w: too many audio tracks", ErrInvalidIndexBlob)
	}
	if len(idx.SubtitleTracks) > indexMaxSubtitleTracks {
		return nil, fmt.Errorf("%w: too many subtitle tracks", ErrInvalidIndexBlob)
	}
	if len(idx.Keyframes) > indexMaxKeyframes {
		return nil, fmt.Errorf("%w: too many keyframes", ErrInvalidIndexBlob)
	}
	if idx.VideoTrackIdx < -1 || idx.VideoTrackIdx > math.MaxInt32 {
		return nil, fmt.Errorf("%w: invalid video track index", ErrInvalidIndexBlob)
	}
	if (idx.VideoTrackIdx >= 0) != (idx.VideoTrack != nil) {
		return nil, fmt.Errorf("%w: video track presence mismatch", ErrInvalidIndexBlob)
	}

	var (
		containerKind  uint8
		sourceFileSize int64
	)
	switch idx.Container {
	case "mp4":
		if idx.mp4 == nil {
			return nil, fmt.Errorf("%w: missing mp4 tables", ErrInvalidIndexBlob)
		}
		containerKind = indexContainerMP4
		sourceFileSize = idx.mp4.fileSize
	case "mkv":
		if idx.mkv == nil {
			return nil, fmt.Errorf("%w: missing mkv tables", ErrInvalidIndexBlob)
		}
		containerKind = indexContainerMKV
		sourceFileSize = idx.mkv.fileSize
	default:
		return nil, fmt.Errorf("%w: unsupported container %q", ErrInvalidIndexBlob, idx.Container)
	}
	if sourceFileSize <= 0 {
		return nil, fmt.Errorf("%w: non-positive source file size", ErrInvalidIndexBlob)
	}

	flags := opts.Flags
	includeInits := opts.IncludePrebuiltInits || (flags&IndexFlagPrebuiltInits != 0)
	if includeInits {
		flags |= IndexFlagPrebuiltInits
	}

	var prebuilt *PrebuiltInits
	if includeInits {
		p := &PrebuiltInits{}
		if idx.VideoTrack != nil {
			vInit, err := idx.BuildVideoInitSegment()
			if err != nil {
				return nil, fmt.Errorf("cmaf: build prebuilt video init: %w", err)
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
					return nil, fmt.Errorf("cmaf: build prebuilt audio init %d: %w", i, err)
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
	if int64(len(sec1Raw)) > MaxIndexMemoryBytes {
		return nil, fmt.Errorf("%w: summary section exceeds memory cap", ErrInvalidIndexBlob)
	}

	sec2Raw, err := encodeContainerTablesSection(idx)
	if err != nil {
		return nil, err
	}
	if int64(len(sec2Raw)) > MaxIndexMemoryBytes {
		return nil, fmt.Errorf("%w: container tables section exceeds memory cap", ErrInvalidIndexBlob)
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
		return nil, fmt.Errorf("%w: encoded index too large", ErrInvalidIndexBlob)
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
	binary.LittleEndian.PutUint16(out[0x04:0x06], IndexFormatVersion)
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

// UnmarshalMultiAudioSummary validates the header, TOC, and payload checksum of
// a goby.idx.v2 blob and decodes only Section 1 (SUMMARY) without decompressing
// or parsing Section 2 container tables.
func UnmarshalMultiAudioSummary(data []byte, expectedFileSize int64) (*IndexSummary, *PrebuiltInits, error) {
	hdr, toc, err := parseAndValidateIndexEnvelope(data, expectedFileSize)
	if err != nil {
		return nil, nil, err
	}
	sec1, ok := findTOCSection(toc, indexSectionSummary)
	if !ok {
		return nil, nil, fmt.Errorf("%w: missing summary section", ErrInvalidIndexBlob)
	}
	sec1Raw, err := decodeSection(data, sec1)
	if err != nil {
		return nil, nil, err
	}
	summary, prebuilt, _, err := decodeSummarySection(sec1Raw, hdr)
	if err != nil {
		return nil, nil, err
	}
	return summary, prebuilt, nil
}

// UnmarshalMultiAudioIndex validates and decodes a complete goby.idx.v2 blob
// into a ready-to-use MultiAudioIndex (reconstructing MP4 checkpoint tables and
// STSC cumulative sample indices deterministically) plus optional PrebuiltInits.
func UnmarshalMultiAudioIndex(data []byte, expectedFileSize int64) (*MultiAudioIndex, *PrebuiltInits, error) {
	hdr, toc, err := parseAndValidateIndexEnvelope(data, expectedFileSize)
	if err != nil {
		return nil, nil, err
	}
	sec1, ok := findTOCSection(toc, indexSectionSummary)
	if !ok {
		return nil, nil, fmt.Errorf("%w: missing summary section", ErrInvalidIndexBlob)
	}
	sec2, ok := findTOCSection(toc, indexSectionContainerTables)
	if !ok {
		return nil, nil, fmt.Errorf("%w: missing container tables section", ErrInvalidIndexBlob)
	}

	sec1Raw, err := decodeSection(data, sec1)
	if err != nil {
		return nil, nil, err
	}
	summary, prebuilt, memUsed, err := decodeSummarySection(sec1Raw, hdr)
	if err != nil {
		return nil, nil, err
	}

	sec2Raw, err := decodeSection(data, sec2)
	if err != nil {
		return nil, nil, err
	}

	idx := &MultiAudioIndex{
		Container:             summary.Container,
		DurationMS:            summary.DurationMS,
		OriginMS:              summary.OriginMS,
		VideoTrack:            summary.VideoTrack,
		VideoTrackIdx:         summary.VideoTrackIdx,
		AudioTracks:           summary.AudioTracks,
		SubtitleTracks:        summary.SubtitleTracks,
		Keyframes:             summary.Keyframes,
		GlobalMaxReorderDepth: summary.GlobalMaxReorderDepth,
		VideoReorderShift:     summary.VideoReorderShift,
	}

	switch hdr.containerKind {
	case indexContainerMP4:
		mp4Idx, tablesMem, err := decodeMP4TablesSection(sec2Raw, hdr, summary, memUsed)
		if err != nil {
			return nil, nil, err
		}
		memUsed += tablesMem
		if memUsed > MaxIndexMemoryBytes {
			return nil, nil, fmt.Errorf("%w: mp4 index exceeds memory budget", ErrInvalidIndexBlob)
		}
		idx.mp4 = mp4Idx
		idx.memoryBytes = memUsed
	case indexContainerMKV:
		mkvIdx, tablesMem, err := decodeMKVTablesSection(sec2Raw, hdr, summary, memUsed)
		if err != nil {
			return nil, nil, err
		}
		memUsed += tablesMem
		if memUsed > MaxIndexMemoryBytes {
			return nil, nil, fmt.Errorf("%w: mkv index exceeds memory budget", ErrInvalidIndexBlob)
		}
		idx.mkv = mkvIdx
		idx.memoryBytes = memUsed
	default:
		return nil, nil, fmt.Errorf("%w: unknown container kind %d", ErrInvalidIndexBlob, hdr.containerKind)
	}

	return idx, prebuilt, nil
}

func parseAndValidateIndexEnvelope(data []byte, expectedFileSize int64) (indexHeader, []indexTOCEntry, error) {
	if len(data) < indexHeaderSize {
		return indexHeader{}, nil, fmt.Errorf("%w: truncated header", ErrInvalidIndexBlob)
	}
	if !bytes.Equal(data[0x00:0x04], indexMagicBytes[:]) {
		return indexHeader{}, nil, fmt.Errorf("%w: bad magic", ErrInvalidIndexBlob)
	}

	hdr := indexHeader{
		version:         binary.LittleEndian.Uint16(data[0x04:0x06]),
		flags:           binary.LittleEndian.Uint16(data[0x06:0x08]),
		containerKind:   data[0x08],
		sectionCount:    data[0x09],
		headerCRC32C:    binary.LittleEndian.Uint32(data[0x0C:0x10]),
		sourceFileSize:  int64(binary.LittleEndian.Uint64(data[0x10:0x18])),
		sourceMtimeNS:   int64(binary.LittleEndian.Uint64(data[0x18:0x20])),
		durationMS:      int64(binary.LittleEndian.Uint64(data[0x20:0x28])),
		originMS:        int64(binary.LittleEndian.Uint64(data[0x28:0x30])),
		videoTrackIdx:   int32(binary.LittleEndian.Uint32(data[0x30:0x34])),
		audioTrackCount: binary.LittleEndian.Uint32(data[0x34:0x38]),
		totalPayloadCRC: binary.LittleEndian.Uint64(data[0x38:0x40]),
	}
	reserved0 := binary.LittleEndian.Uint16(data[0x0A:0x0C])
	if hdr.version != IndexFormatVersion {
		return indexHeader{}, nil, fmt.Errorf("%w: unsupported version %d", ErrInvalidIndexBlob, hdr.version)
	}
	if hdr.flags&^indexKnownFlagsMask != 0 {
		return indexHeader{}, nil, fmt.Errorf("%w: unknown header flags 0x%x", ErrInvalidIndexBlob, hdr.flags)
	}
	if reserved0 != 0 {
		return indexHeader{}, nil, fmt.Errorf("%w: non-zero reserved0", ErrInvalidIndexBlob)
	}
	if hdr.containerKind != indexContainerMP4 && hdr.containerKind != indexContainerMKV {
		return indexHeader{}, nil, fmt.Errorf("%w: invalid container kind %d", ErrInvalidIndexBlob, hdr.containerKind)
	}
	if hdr.sectionCount == 0 || hdr.sectionCount > indexMaxSections {
		return indexHeader{}, nil, fmt.Errorf("%w: invalid section count %d", ErrInvalidIndexBlob, hdr.sectionCount)
	}
	if hdr.videoTrackIdx < -1 {
		return indexHeader{}, nil, fmt.Errorf("%w: invalid video track index %d", ErrInvalidIndexBlob, hdr.videoTrackIdx)
	}
	if hdr.audioTrackCount > indexMaxAudioTracks {
		return indexHeader{}, nil, fmt.Errorf("%w: audio track count %d exceeds limit", ErrInvalidIndexBlob, hdr.audioTrackCount)
	}
	if hdr.videoTrackIdx < 0 && hdr.audioTrackCount == 0 {
		return indexHeader{}, nil, fmt.Errorf("%w: index contains no tracks", ErrInvalidIndexBlob)
	}
	if hdr.sourceFileSize <= 0 {
		return indexHeader{}, nil, fmt.Errorf("%w: non-positive source file size", ErrInvalidIndexBlob)
	}
	if expectedFileSize > 0 && hdr.sourceFileSize != expectedFileSize {
		return indexHeader{}, nil, fmt.Errorf("%w: file size mismatch (blob=%d expected=%d)", ErrInvalidIndexBlob, hdr.sourceFileSize, expectedFileSize)
	}
	if hdr.totalPayloadCRC>>32 != 0 {
		return indexHeader{}, nil, fmt.Errorf("%w: non-zero payload crc high bits", ErrInvalidIndexBlob)
	}

	tocEnd := indexHeaderSize + int(hdr.sectionCount)*indexTOCEntrySize
	if len(data) < tocEnd {
		return indexHeader{}, nil, fmt.Errorf("%w: truncated toc", ErrInvalidIndexBlob)
	}

	hdrCRC := crc32.New(castagnoliTable)
	_, _ = hdrCRC.Write(data[0x10:tocEnd])
	if hdrCRC.Sum32() != hdr.headerCRC32C {
		return indexHeader{}, nil, fmt.Errorf("%w: header crc32c mismatch", ErrInvalidIndexBlob)
	}

	toc := make([]indexTOCEntry, hdr.sectionCount)
	seenTypes := make(map[uint16]bool, hdr.sectionCount)
	type span struct {
		start uint64
		end   uint64
	}
	spans := make([]span, hdr.sectionCount)
	payloadCRC := crc32.New(castagnoliTable)

	for i := 0; i < int(hdr.sectionCount); i++ {
		off := indexHeaderSize + i*indexTOCEntrySize
		e := indexTOCEntry{
			sectionType: binary.LittleEndian.Uint16(data[off+0 : off+2]),
			codec:       data[off+2],
			flags:       data[off+3],
			offset:      binary.LittleEndian.Uint32(data[off+4 : off+8]),
			encodedLen:  binary.LittleEndian.Uint32(data[off+8 : off+12]),
			decodedLen:  binary.LittleEndian.Uint32(data[off+12 : off+16]),
		}
		if e.sectionType == 0 || seenTypes[e.sectionType] {
			return indexHeader{}, nil, fmt.Errorf("%w: invalid or duplicate section type %d", ErrInvalidIndexBlob, e.sectionType)
		}
		seenTypes[e.sectionType] = true
		if e.flags != 0 {
			return indexHeader{}, nil, fmt.Errorf("%w: non-zero section flags", ErrInvalidIndexBlob)
		}
		if e.codec != indexCodecRaw && e.codec != indexCodecDeflate {
			return indexHeader{}, nil, fmt.Errorf("%w: unsupported section codec %d", ErrInvalidIndexBlob, e.codec)
		}
		if int64(e.decodedLen) > MaxIndexMemoryBytes || int64(e.encodedLen) > MaxIndexMemoryBytes {
			return indexHeader{}, nil, fmt.Errorf("%w: section size exceeds memory budget", ErrInvalidIndexBlob)
		}
		if e.codec == indexCodecRaw && e.encodedLen != e.decodedLen {
			return indexHeader{}, nil, fmt.Errorf("%w: raw section encoded/decoded length mismatch", ErrInvalidIndexBlob)
		}
		start := uint64(e.offset)
		end := start + uint64(e.encodedLen)
		if start < uint64(tocEnd) || end > uint64(len(data)) {
			return indexHeader{}, nil, fmt.Errorf("%w: section out of bounds", ErrInvalidIndexBlob)
		}
		toc[i] = e
		spans[i] = span{start: start, end: end}
		_, _ = payloadCRC.Write(data[start:end])
	}

	sort.Slice(spans, func(i, j int) bool { return spans[i].start < spans[j].start })
	for i := 1; i < len(spans); i++ {
		if spans[i].start < spans[i-1].end {
			return indexHeader{}, nil, fmt.Errorf("%w: overlapping toc sections", ErrInvalidIndexBlob)
		}
	}

	if uint64(payloadCRC.Sum32()) != hdr.totalPayloadCRC {
		return indexHeader{}, nil, fmt.Errorf("%w: payload crc32c mismatch", ErrInvalidIndexBlob)
	}
	return hdr, toc, nil
}

func findTOCSection(toc []indexTOCEntry, sectionType uint16) (indexTOCEntry, bool) {
	for _, e := range toc {
		if e.sectionType == sectionType {
			return e, true
		}
	}
	return indexTOCEntry{}, false
}

func decodeSection(data []byte, entry indexTOCEntry) ([]byte, error) {
	if int64(entry.decodedLen) > MaxIndexMemoryBytes {
		return nil, fmt.Errorf("%w: decoded section length exceeds cap", ErrInvalidIndexBlob)
	}
	raw := data[entry.offset : entry.offset+entry.encodedLen]
	switch entry.codec {
	case indexCodecRaw:
		if len(raw) != int(entry.decodedLen) {
			return nil, fmt.Errorf("%w: raw section size mismatch", ErrInvalidIndexBlob)
		}
		return raw, nil
	case indexCodecDeflate:
		fr := flate.NewReader(bytes.NewReader(raw))
		out, err := io.ReadAll(io.LimitReader(fr, int64(entry.decodedLen)+1))
		closeErr := fr.Close()
		if err != nil || closeErr != nil {
			return nil, fmt.Errorf("%w: deflate decompression failed", ErrInvalidIndexBlob)
		}
		if uint64(len(out)) != uint64(entry.decodedLen) {
			return nil, fmt.Errorf("%w: decompressed length mismatch (got=%d want=%d)", ErrInvalidIndexBlob, len(out), entry.decodedLen)
		}
		return out, nil
	default:
		return nil, fmt.Errorf("%w: unsupported codec %d", ErrInvalidIndexBlob, entry.codec)
	}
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

// --- Section 1 (SUMMARY) encoding / decoding ---

func encodeSummarySection(idx *MultiAudioIndex, prebuilt *PrebuiltInits) ([]byte, error) {
	var w binWriter
	if idx.VideoTrack != nil {
		if err := encodeTrackConfig(&w, *idx.VideoTrack, true); err != nil {
			return nil, err
		}
	}
	for _, tr := range idx.AudioTracks {
		if tr.ContainerTrackIndex < 0 {
			return nil, fmt.Errorf("%w: negative audio container track index", ErrInvalidIndexBlob)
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

	// Subtitle tracks.
	w.putUvarint(uint64(len(idx.SubtitleTracks)))
	for _, st := range idx.SubtitleTracks {
		if st.ContainerTrackIndex < 0 {
			return nil, fmt.Errorf("%w: negative subtitle container track index", ErrInvalidIndexBlob)
		}
		if len(st.CodecPrivate) > indexMaxCodecConfig {
			return nil, fmt.Errorf("%w: subtitle codec private too large", ErrInvalidIndexBlob)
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

	// Global video B-frame reorder depth and DTS shift.
	if idx.GlobalMaxReorderDepth < 0 {
		return nil, fmt.Errorf("%w: negative global reorder depth", ErrInvalidIndexBlob)
	}
	w.putUvarint(uint64(idx.GlobalMaxReorderDepth))
	w.putSvarint(idx.VideoReorderShift)

	// Columnar delta-coded Keyframes.
	w.putUvarint(uint64(len(idx.Keyframes)))
	if len(idx.Keyframes) > 0 {
		var prevSample int
		for _, kf := range idx.Keyframes {
			if kf.SampleIndex < prevSample {
				return nil, fmt.Errorf("%w: non-monotonic keyframe sample index", ErrInvalidIndexBlob)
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
				return nil, fmt.Errorf("%w: non-monotonic keyframe byte offset", ErrInvalidIndexBlob)
			}
			w.putUvarint(uint64(kf.Offset - prevOffset))
			prevOffset = kf.Offset
		}
	}

	if prebuilt != nil {
		if idx.VideoTrack != nil {
			if len(prebuilt.Video) > indexMaxInitBytes {
				return nil, fmt.Errorf("%w: prebuilt video init too large", ErrInvalidIndexBlob)
			}
			w.putBytes(prebuilt.Video)
		}
		for i := range idx.AudioTracks {
			var aInit []byte
			if i < len(prebuilt.Audios) {
				aInit = prebuilt.Audios[i]
			}
			if len(aInit) > indexMaxInitBytes {
				return nil, fmt.Errorf("%w: prebuilt audio init too large", ErrInvalidIndexBlob)
			}
			w.putBytes(aInit)
		}
	}
	return w.buf, nil
}

func decodeSummarySection(data []byte, hdr indexHeader) (*IndexSummary, *PrebuiltInits, int64, error) {
	r := binReader{buf: data}
	var memUsed int64

	containerName := "mp4"
	if hdr.containerKind == indexContainerMKV {
		containerName = "mkv"
	}

	var videoCfg *TrackConfig
	if hdr.videoTrackIdx >= 0 {
		cfg, cfgMem, err := decodeTrackConfig(&r, memUsed, true)
		if err != nil {
			return nil, nil, 0, err
		}
		if !cfg.Codec.IsVideo() {
			return nil, nil, 0, fmt.Errorf("%w: invalid video codec %q", ErrInvalidIndexBlob, cfg.Codec)
		}
		memUsed += cfgMem
		videoCfg = &cfg
	}

	var audioTracks []MultiAudioTrack
	if hdr.audioTrackCount > 0 {
		if uint64(hdr.audioTrackCount) > uint64(r.remaining()) {
			return nil, nil, 0, fmt.Errorf("%w: truncated audio tracks", ErrInvalidIndexBlob)
		}
		audioTracks = make([]MultiAudioTrack, hdr.audioTrackCount)
		seenIdx := make(map[int]bool, hdr.audioTrackCount+1)
		if hdr.videoTrackIdx >= 0 {
			seenIdx[int(hdr.videoTrackIdx)] = true
		}
		for i := uint32(0); i < hdr.audioTrackCount; i++ {
			cIdxU := r.readUvar()
			tNum := r.readUvar()
			muxByte := r.readByte()
			codecID := r.readStr(indexMaxShortString)
			title := r.readStr(indexMaxTitleString)
			if r.err != nil || cIdxU > math.MaxInt32 || muxByte > 1 {
				return nil, nil, 0, fmt.Errorf("%w: invalid audio track metadata", ErrInvalidIndexBlob)
			}
			cIdx := int(cIdxU)
			if seenIdx[cIdx] {
				return nil, nil, 0, fmt.Errorf("%w: duplicate track index %d", ErrInvalidIndexBlob, cIdx)
			}
			seenIdx[cIdx] = true
			cmafMuxable := muxByte == 1

			cfg, cfgMem, err := decodeTrackConfig(&r, memUsed, cmafMuxable)
			if err != nil {
				return nil, nil, 0, err
			}
			if (cmafMuxable && !cfg.Codec.IsAudio()) || (!cmafMuxable && !cfg.Codec.IsAnyAudio()) {
				return nil, nil, 0, fmt.Errorf("%w: invalid audio codec %q", ErrInvalidIndexBlob, cfg.Codec)
			}
			memUsed += cfgMem + int64(len(codecID)+len(title))
			if memUsed > MaxIndexMemoryBytes {
				return nil, nil, 0, fmt.Errorf("%w: audio tracks exceed memory budget", ErrInvalidIndexBlob)
			}
			audioTracks[i] = MultiAudioTrack{
				ContainerTrackIndex: cIdx,
				TrackNumber:         tNum,
				CodecID:             codecID,
				Title:               title,
				CMAFMuxable:         cmafMuxable,
				Config:              cfg,
			}
		}
	}

	subCountU := r.readUvar()
	if r.err != nil || subCountU > indexMaxSubtitleTracks {
		return nil, nil, 0, fmt.Errorf("%w: invalid subtitle track count", ErrInvalidIndexBlob)
	}
	var subtitleTracks []SubtitleTrack
	if subCountU > 0 {
		subtitleTracks = make([]SubtitleTrack, subCountU)
		for i := uint64(0); i < subCountU; i++ {
			cIdxU := r.readUvar()
			tNum := r.readUvar()
			codecID := r.readStr(indexMaxShortString)
			lang := r.readStr(indexMaxShortString)
			title := r.readStr(indexMaxTitleString)
			stFlags := r.readByte()
			defDurNs := r.readUvar()
			cp := r.readBytes(indexMaxCodecConfig)
			if r.err != nil || cIdxU > math.MaxInt32 || tNum == 0 || stFlags&^0x03 != 0 {
				return nil, nil, 0, fmt.Errorf("%w: invalid subtitle track entry", ErrInvalidIndexBlob)
			}
			subMem := int64(128 + len(codecID) + len(lang) + len(title) + len(cp))
			if memUsed+subMem > MaxIndexMemoryBytes {
				return nil, nil, 0, fmt.Errorf("%w: subtitle tracks exceed memory budget", ErrInvalidIndexBlob)
			}
			memUsed += subMem
			subtitleTracks[i] = SubtitleTrack{
				ContainerTrackIndex: int(cIdxU),
				TrackNumber:         tNum,
				CodecID:             codecID,
				Language:            lang,
				Title:               title,
				CodecPrivate:        cp,
				DefaultDurationNs:   defDurNs,
				IsDefault:           stFlags&(1<<0) != 0,
				IsForced:            stFlags&(1<<1) != 0,
			}
		}
	}

	globalReorderDepthU := r.readUvar()
	videoReorderShift := r.readSvar()
	kfCountU := r.readUvar()
	if r.err != nil || globalReorderDepthU > uint64(MaxMKVReorderDepth*4) || videoReorderShift < 0 || kfCountU > indexMaxKeyframes {
		return nil, nil, 0, fmt.Errorf("%w: invalid reorder or keyframe header", ErrInvalidIndexBlob)
	}
	kfCount := int(kfCountU)
	var keyframes []Keyframe
	if kfCount > 0 {
		if uint64(kfCount)*5 > uint64(r.remaining()) {
			return nil, nil, 0, fmt.Errorf("%w: truncated keyframes", ErrInvalidIndexBlob)
		}
		kfMem := int64(kfCount) * 40
		if memUsed+kfMem > MaxIndexMemoryBytes {
			return nil, nil, 0, fmt.Errorf("%w: keyframes exceed memory budget", ErrInvalidIndexBlob)
		}
		memUsed += kfMem
		keyframes = make([]Keyframe, kfCount)

		var curSample uint64
		for i := 0; i < kfCount; i++ {
			d := r.readUvar()
			if r.err != nil || d > math.MaxInt32 || curSample+d > math.MaxInt32 {
				return nil, nil, 0, fmt.Errorf("%w: invalid keyframe sample delta", ErrInvalidIndexBlob)
			}
			curSample += d
			keyframes[i].SampleIndex = int(curSample)
		}
		var curPTS int64
		for i := 0; i < kfCount; i++ {
			curPTS += r.readSvar()
			keyframes[i].PTS = curPTS
		}
		for i := 0; i < kfCount; i++ {
			keyframes[i].DTS = keyframes[i].PTS + r.readSvar()
		}
		var curTimeMS int64
		for i := 0; i < kfCount; i++ {
			curTimeMS += r.readSvar()
			keyframes[i].TimeMS = curTimeMS
		}
		var curOffset uint64
		for i := 0; i < kfCount; i++ {
			d := r.readUvar()
			if r.err != nil || d > uint64(hdr.sourceFileSize) || curOffset+d > uint64(hdr.sourceFileSize) {
				return nil, nil, 0, fmt.Errorf("%w: invalid keyframe offset delta", ErrInvalidIndexBlob)
			}
			curOffset += d
			keyframes[i].Offset = int64(curOffset)
		}
		if r.err != nil {
			return nil, nil, 0, r.err
		}
	}

	var prebuilt *PrebuiltInits
	if hdr.flags&IndexFlagPrebuiltInits != 0 {
		p := &PrebuiltInits{}
		if hdr.videoTrackIdx >= 0 {
			vInit, err := r.getBytes(indexMaxInitBytes)
			if err != nil {
				return nil, nil, 0, fmt.Errorf("%w: invalid prebuilt video init", ErrInvalidIndexBlob)
			}
			p.Video = vInit
		}
		if hdr.audioTrackCount > 0 {
			p.Audios = make([][]byte, hdr.audioTrackCount)
			for i := uint32(0); i < hdr.audioTrackCount; i++ {
				aInit, err := r.getBytes(indexMaxInitBytes)
				if err != nil {
					return nil, nil, 0, fmt.Errorf("%w: invalid prebuilt audio init", ErrInvalidIndexBlob)
				}
				p.Audios[i] = aInit
			}
		}
		prebuilt = p
	}

	if r.remaining() != 0 {
		return nil, nil, 0, fmt.Errorf("%w: trailing bytes in summary section", ErrInvalidIndexBlob)
	}

	return &IndexSummary{
		Container:             containerName,
		DurationMS:            hdr.durationMS,
		OriginMS:              hdr.originMS,
		VideoTrack:            videoCfg,
		VideoTrackIdx:         int(hdr.videoTrackIdx),
		AudioTracks:           audioTracks,
		SubtitleTracks:        subtitleTracks,
		Keyframes:             keyframes,
		GlobalMaxReorderDepth: int(globalReorderDepthU),
		VideoReorderShift:     videoReorderShift,
		SourceFileSize:        hdr.sourceFileSize,
		SourceMtimeNS:         hdr.sourceMtimeNS,
		Flags:                 hdr.flags,
	}, prebuilt, memUsed, nil
}

func encodeTrackConfig(w *binWriter, cfg TrackConfig, requireCMAFCodec bool) error {
	if requireCMAFCodec {
		if !cfg.Codec.Valid() {
			return fmt.Errorf("%w: invalid track codec %q", ErrInvalidIndexBlob, cfg.Codec)
		}
	} else if !cfg.Codec.IsAnyAudio() && !cfg.Codec.Valid() {
		return fmt.Errorf("%w: invalid track codec %q", ErrInvalidIndexBlob, cfg.Codec)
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
		return fmt.Errorf("%w: invalid NAL length size %d", ErrInvalidIndexBlob, cfg.NALLengthSize)
	}
	w.putUvarint(uint64(cfg.NALLengthSize))
	return nil
}

func decodeTrackConfig(r *binReader, memSoFar int64, requireCMAFCodec bool) (TrackConfig, int64, error) {
	var cfg TrackConfig
	cfg.TrackID = r.readU32()
	codecStr := r.readStr(indexMaxShortString)
	cfg.Codec = Codec(codecStr)
	cfg.Timescale = r.readU32()
	cfg.Duration = r.readUvar()
	cfg.Language = r.readStr(indexMaxShortString)
	cfg.Width = r.readU16()
	cfg.Height = r.readU16()
	cfg.PixelAspect = [2]uint32{r.readU32(), r.readU32()}

	hasColor := r.readByte()
	if r.err != nil {
		return TrackConfig{}, 0, r.err
	}
	if requireCMAFCodec {
		if !cfg.Codec.Valid() {
			return TrackConfig{}, 0, fmt.Errorf("%w: unsupported codec %q", ErrInvalidIndexBlob, codecStr)
		}
	} else if !cfg.Codec.IsAnyAudio() && !cfg.Codec.Valid() {
		return TrackConfig{}, 0, fmt.Errorf("%w: unsupported codec %q", ErrInvalidIndexBlob, codecStr)
	}
	if hasColor > 1 {
		return TrackConfig{}, 0, fmt.Errorf("%w: invalid color info flag", ErrInvalidIndexBlob)
	}
	if hasColor == 1 {
		prim, trc, mat, fr := r.readU16(), r.readU16(), r.readU16(), r.readByte()
		if r.err != nil || fr > 1 {
			return TrackConfig{}, 0, fmt.Errorf("%w: invalid color info", ErrInvalidIndexBlob)
		}
		cfg.ColorInfo = &ColorInfo{
			ColourPrimaries:         prim,
			TransferCharacteristics: trc,
			MatrixCoefficients:      mat,
			FullRange:               fr == 1,
		}
	}

	cfg.SampleEntryType = r.readStr(indexMaxShortString)
	cfg.MasteringDisplay = r.readBytes(indexMaxShortBytes)
	cfg.ContentLightLevel = r.readBytes(indexMaxShortBytes)
	cfg.DVConfigBoxType = r.readStr(indexMaxShortString)
	cfg.DVConfig = r.readBytes(indexMaxDVConfig)
	cfg.SampleRate = r.readU32()
	cfg.Channels = r.readU16()
	cfg.SampleSize = r.readU16()
	cfg.CodecConfig = r.readBytes(indexMaxCodecConfig)
	cfg.DefaultSampleDuration = r.readU32()
	cfg.DefaultSampleSize = r.readU32()
	nalLen := r.readUvar()
	if r.err != nil {
		return TrackConfig{}, 0, r.err
	}
	if nalLen > 4 {
		return TrackConfig{}, 0, fmt.Errorf("%w: invalid NAL length size", ErrInvalidIndexBlob)
	}
	cfg.NALLengthSize = int(nalLen)

	mem := int64(256 + len(cfg.CodecConfig) + len(cfg.MasteringDisplay) + len(cfg.ContentLightLevel) + len(cfg.DVConfig))
	if memSoFar+mem > MaxIndexMemoryBytes {
		return TrackConfig{}, 0, fmt.Errorf("%w: track config exceeds memory budget", ErrInvalidIndexBlob)
	}
	return cfg, mem, nil
}

// --- Section 2 (CONTAINER_TABLES) encoding / decoding ---

func encodeContainerTablesSection(idx *MultiAudioIndex) ([]byte, error) {
	switch idx.Container {
	case "mp4":
		return encodeMP4TablesSection(idx)
	case "mkv":
		return encodeMKVTablesSection(idx)
	default:
		return nil, fmt.Errorf("%w: unknown container %q", ErrInvalidIndexBlob, idx.Container)
	}
}

func encodeMP4TablesSection(idx *MultiAudioIndex) ([]byte, error) {
	m := idx.mp4
	if m == nil {
		return nil, fmt.Errorf("%w: missing mp4 index", ErrInvalidIndexBlob)
	}
	tables := make([]*mp4TrackTable, 0, 1+len(m.audios))
	if idx.VideoTrackIdx >= 0 {
		if m.video == nil {
			return nil, fmt.Errorf("%w: missing mp4 video table", ErrInvalidIndexBlob)
		}
		tables = append(tables, m.video)
	}
	if len(m.audios) != len(idx.AudioTracks) {
		return nil, fmt.Errorf("%w: mp4 audio table count mismatch", ErrInvalidIndexBlob)
	}
	for _, a := range m.audios {
		if a == nil {
			return nil, fmt.Errorf("%w: nil mp4 audio table", ErrInvalidIndexBlob)
		}
		tables = append(tables, a)
	}

	var w binWriter
	w.putUvarint(uint64(m.movieTimescale))
	w.putUvarint(m.movieDuration)
	w.putUvarint(uint64(len(tables)))

	for _, tbl := range tables {
		if err := encodeMP4TrackTable(&w, tbl); err != nil {
			return nil, err
		}
	}
	return w.buf, nil
}

func encodeMP4TrackTable(w *binWriter, tbl *mp4TrackTable) error {
	w.putUvarint(uint64(tbl.sampleCount))
	w.putUvarint(uint64(tbl.constSize))
	w.putSvarint(tbl.totalDuration)
	w.putSvarint(tbl.editShift)
	w.putSvarint(tbl.dtsShift)
	w.putSvarint(int64(tbl.ctsShift))

	// stts
	w.putUvarint(uint64(len(tbl.stts)))
	for _, e := range tbl.stts {
		w.putUvarint(uint64(e.count))
		w.putUvarint(uint64(e.delta))
	}

	// ctts
	w.putUvarint(uint64(len(tbl.ctts)))
	for _, e := range tbl.ctts {
		w.putUvarint(uint64(e.count))
		w.putSvarint(int64(e.offset))
	}

	// stsc (delta firstChunk, samplesPerChunk)
	w.putUvarint(uint64(len(tbl.stsc)))
	var prevChunk uint32
	for _, e := range tbl.stsc {
		if e.firstChunk <= prevChunk || e.samplesPerChunk == 0 {
			return fmt.Errorf("%w: invalid stsc entry", ErrInvalidIndexBlob)
		}
		w.putUvarint(uint64(e.firstChunk - prevChunk))
		w.putUvarint(uint64(e.samplesPerChunk))
		prevChunk = e.firstChunk
	}

	// stss
	if tbl.hasSTSS {
		w.putByte(1)
		w.putUvarint(uint64(len(tbl.stss)))
		w.putDeltaU32(tbl.stss)
	} else {
		w.putByte(0)
	}

	// stco32 / co64
	if len(tbl.co64) > 0 {
		w.putByte(1)
		w.putUvarint(uint64(len(tbl.co64)))
		var prev uint64
		for _, off := range tbl.co64 {
			w.putSvarint(int64(off - prev))
			prev = off
		}
	} else {
		w.putByte(0)
		w.putUvarint(uint64(len(tbl.stco32)))
		w.putDeltaU32(tbl.stco32)
	}

	// sampleSizes (only when constSize == 0)
	if tbl.constSize == 0 {
		if uint32(len(tbl.sampleSizes)) != tbl.sampleCount {
			return fmt.Errorf("%w: sampleSizes length mismatch", ErrInvalidIndexBlob)
		}
		w.putDeltaU32(tbl.sampleSizes)
	}
	return nil
}

func decodeMP4TablesSection(data []byte, hdr indexHeader, summary *IndexSummary, memSoFar int64) (*mp4MultiAudioIndex, int64, error) {
	r := binReader{buf: data}
	movieTS, err := r.getUint32()
	if err != nil || movieTS == 0 {
		return nil, 0, fmt.Errorf("%w: invalid mp4 movie timescale", ErrInvalidIndexBlob)
	}
	movieDur, err := r.getUvarint()
	if err != nil {
		return nil, 0, fmt.Errorf("%w: invalid mp4 movie duration", ErrInvalidIndexBlob)
	}
	tableCountU, err := r.getUvarint()
	if err != nil {
		return nil, 0, fmt.Errorf("%w: invalid mp4 table count", ErrInvalidIndexBlob)
	}
	expectedTables := uint64(hdr.audioTrackCount)
	if hdr.videoTrackIdx >= 0 {
		expectedTables++
	}
	if tableCountU != expectedTables {
		return nil, 0, fmt.Errorf("%w: mp4 table count mismatch (got=%d want=%d)", ErrInvalidIndexBlob, tableCountU, expectedTables)
	}

	var (
		videoTable  *mp4TrackTable
		audioTables []*mp4TrackTable
		tablesMem   int64
	)
	if hdr.videoTrackIdx >= 0 {
		tbl, m, err := decodeMP4TrackTable(&r, *summary.VideoTrack, memSoFar+tablesMem)
		if err != nil {
			return nil, 0, err
		}
		videoTable = tbl
		tablesMem += m
	}
	if len(summary.AudioTracks) > 0 {
		audioTables = make([]*mp4TrackTable, len(summary.AudioTracks))
		for i, tr := range summary.AudioTracks {
			tbl, m, err := decodeMP4TrackTable(&r, tr.Config, memSoFar+tablesMem)
			if err != nil {
				return nil, 0, err
			}
			audioTables[i] = tbl
			tablesMem += m
		}
	}
	if r.remaining() != 0 {
		return nil, 0, fmt.Errorf("%w: trailing bytes in mp4 container tables", ErrInvalidIndexBlob)
	}

	return &mp4MultiAudioIndex{
		fileSize:       hdr.sourceFileSize,
		movieTimescale: movieTS,
		movieDuration:  movieDur,
		video:          videoTable,
		audios:         audioTables,
	}, tablesMem, nil
}

func decodeDeltaU32(r *binReader, count uint64, memSoFar int64, name string) ([]uint32, int64, error) {
	if count > uint64(r.remaining()) {
		return nil, 0, fmt.Errorf("%w: invalid %s count", ErrInvalidIndexBlob, name)
	}
	mem := int64(count) * 4
	if memSoFar+mem > MaxIndexMemoryBytes {
		return nil, 0, fmt.Errorf("%w: %s exceeds memory budget", ErrInvalidIndexBlob, name)
	}
	if count == 0 {
		return nil, 0, nil
	}
	out := make([]uint32, count)
	var cur int64
	for i := uint64(0); i < count; i++ {
		d, err := r.getSvarint()
		if err != nil {
			return nil, 0, err
		}
		cur += d
		if cur < 0 || cur > math.MaxUint32 {
			return nil, 0, fmt.Errorf("%w: invalid %s value", ErrInvalidIndexBlob, name)
		}
		out[i] = uint32(cur)
	}
	return out, mem, nil
}

func decodeMP4TrackTable(r *binReader, cfg TrackConfig, memSoFar int64) (*mp4TrackTable, int64, error) {
	sampleCount := r.readU32()
	constSize := r.readU32()
	totalDuration := r.readSvar()
	editShift := r.readSvar()
	dtsShift := r.readSvar()
	ctsShift64 := r.readSvar()
	if r.err != nil || ctsShift64 < math.MinInt32 || ctsShift64 > math.MaxInt32 {
		return nil, 0, fmt.Errorf("%w: invalid mp4 track table header", ErrInvalidIndexBlob)
	}

	var mem int64

	// stts
	sttsCountU, err := r.getUvarint()
	if err != nil || sttsCountU > uint64(r.remaining()/2) {
		return nil, 0, fmt.Errorf("%w: invalid stts count", ErrInvalidIndexBlob)
	}
	if memSoFar+mem+int64(sttsCountU)*8 > MaxIndexMemoryBytes {
		return nil, 0, fmt.Errorf("%w: stts exceeds memory budget", ErrInvalidIndexBlob)
	}
	mem += int64(sttsCountU) * 8
	var stts []mp4STTSEntry
	if sttsCountU > 0 {
		stts = make([]mp4STTSEntry, sttsCountU)
		for i := uint64(0); i < sttsCountU; i++ {
			cnt, delta := r.readU32(), r.readU32()
			if r.err != nil || cnt == 0 {
				return nil, 0, fmt.Errorf("%w: invalid stts entry", ErrInvalidIndexBlob)
			}
			stts[i] = mp4STTSEntry{count: cnt, delta: delta}
		}
	}
	sttsCheckpts, computedDur, sttsCkMem, err := buildSTTSCheckpoints(stts, memSoFar+mem)
	if err != nil {
		return nil, 0, fmt.Errorf("%w: rebuild stts checkpoints: %v", ErrInvalidIndexBlob, err)
	}
	mem += sttsCkMem
	if computedDur != totalDuration {
		return nil, 0, fmt.Errorf("%w: stts totalDuration mismatch", ErrInvalidIndexBlob)
	}

	// ctts
	cttsCountU, err := r.getUvarint()
	if err != nil || cttsCountU > uint64(r.remaining()/2) {
		return nil, 0, fmt.Errorf("%w: invalid ctts count", ErrInvalidIndexBlob)
	}
	if memSoFar+mem+int64(cttsCountU)*8 > MaxIndexMemoryBytes {
		return nil, 0, fmt.Errorf("%w: ctts exceeds memory budget", ErrInvalidIndexBlob)
	}
	mem += int64(cttsCountU) * 8
	var ctts []mp4CTTSEntry
	var cttsCheckpts []mp4CTSCheckpoint
	if cttsCountU > 0 {
		ctts = make([]mp4CTTSEntry, cttsCountU)
		for i := uint64(0); i < cttsCountU; i++ {
			cnt, off64 := r.readU32(), r.readSvar()
			if r.err != nil || cnt == 0 || off64 < math.MinInt32 || off64 > math.MaxInt32 {
				return nil, 0, fmt.Errorf("%w: invalid ctts entry", ErrInvalidIndexBlob)
			}
			ctts[i] = mp4CTTSEntry{count: cnt, offset: int32(off64)}
		}
		var cttsCkMem int64
		cttsCheckpts, cttsCkMem, err = buildCTTSCheckpoints(ctts, memSoFar+mem)
		if err != nil {
			return nil, 0, fmt.Errorf("%w: rebuild ctts checkpoints: %v", ErrInvalidIndexBlob, err)
		}
		mem += cttsCkMem
	}

	// stsc
	stscCountU, err := r.getUvarint()
	if err != nil || stscCountU == 0 || stscCountU > uint64(r.remaining()/2) {
		return nil, 0, fmt.Errorf("%w: invalid stsc count", ErrInvalidIndexBlob)
	}
	if memSoFar+mem+int64(stscCountU)*12 > MaxIndexMemoryBytes {
		return nil, 0, fmt.Errorf("%w: stsc exceeds memory budget", ErrInvalidIndexBlob)
	}
	mem += int64(stscCountU) * 12
	stsc := make([]mp4STSCEntry, stscCountU)
	var prevChunk uint64
	for i := uint64(0); i < stscCountU; i++ {
		deltaChunk, spc := r.readUvar(), r.readU32()
		if r.err != nil || deltaChunk == 0 || prevChunk+deltaChunk > math.MaxUint32 || spc == 0 {
			return nil, 0, fmt.Errorf("%w: invalid stsc entry", ErrInvalidIndexBlob)
		}
		prevChunk += deltaChunk
		stsc[i] = mp4STSCEntry{firstChunk: uint32(prevChunk), samplesPerChunk: spc}
	}
	if err := populateSTSCFirstSamples(stsc); err != nil {
		return nil, 0, fmt.Errorf("%w: rebuild stsc firstSample: %v", ErrInvalidIndexBlob, err)
	}

	// stss
	hasSTSSByte, err := r.getByte()
	if err != nil || hasSTSSByte > 1 {
		return nil, 0, fmt.Errorf("%w: invalid hasSTSS flag", ErrInvalidIndexBlob)
	}
	hasSTSS := hasSTSSByte == 1
	var stss []uint32
	if hasSTSS {
		stssCountU, err := r.getUvarint()
		if err != nil {
			return nil, 0, fmt.Errorf("%w: invalid stss count", ErrInvalidIndexBlob)
		}
		var stssMem int64
		stss, stssMem, err = decodeDeltaU32(r, stssCountU, memSoFar+mem, "stss")
		if err != nil {
			return nil, 0, err
		}
		mem += stssMem
	}

	// stco32 / co64
	is64BitByte, err := r.getByte()
	if err != nil || is64BitByte > 1 {
		return nil, 0, fmt.Errorf("%w: invalid is64Bit flag", ErrInvalidIndexBlob)
	}
	chunkCountU, err := r.getUvarint()
	if err != nil || chunkCountU > uint64(r.remaining()) {
		return nil, 0, fmt.Errorf("%w: invalid chunk offset count", ErrInvalidIndexBlob)
	}
	var (
		stco32 []uint32
		co64   []uint64
	)
	if is64BitByte == 1 {
		co64Mem := int64(chunkCountU) * 8
		if memSoFar+mem+co64Mem > MaxIndexMemoryBytes {
			return nil, 0, fmt.Errorf("%w: co64 exceeds memory budget", ErrInvalidIndexBlob)
		}
		mem += co64Mem
		if chunkCountU > 0 {
			co64 = make([]uint64, chunkCountU)
			var cur uint64
			for i := uint64(0); i < chunkCountU; i++ {
				cur += uint64(r.readSvar())
				co64[i] = cur
			}
			if r.err != nil {
				return nil, 0, r.err
			}
		}
	} else {
		var stcoMem int64
		stco32, stcoMem, err = decodeDeltaU32(r, chunkCountU, memSoFar+mem, "stco32")
		if err != nil {
			return nil, 0, err
		}
		mem += stcoMem
	}

	// sampleSizes (when constSize == 0)
	var sampleSizes []uint32
	if constSize == 0 && sampleCount > 0 {
		var stszMem int64
		sampleSizes, stszMem, err = decodeDeltaU32(r, uint64(sampleCount), memSoFar+mem, "sampleSizes")
		if err != nil {
			return nil, 0, err
		}
		mem += stszMem
	}

	return &mp4TrackTable{
		cfg:           cfg,
		sampleCount:   sampleCount,
		constSize:     constSize,
		sampleSizes:   sampleSizes,
		stco32:        stco32,
		co64:          co64,
		stsc:          stsc,
		stss:          stss,
		hasSTSS:       hasSTSS,
		stts:          stts,
		sttsCheckpts:  sttsCheckpts,
		ctts:          ctts,
		cttsCheckpts:  cttsCheckpts,
		totalDuration: totalDuration,
		editShift:     editShift,
		dtsShift:      dtsShift,
		ctsShift:      int32(ctsShift64),
	}, mem, nil
}

func encodeMKVTablesSection(idx *MultiAudioIndex) ([]byte, error) {
	m := idx.mkv
	if m == nil {
		return nil, fmt.Errorf("%w: missing mkv index", ErrInvalidIndexBlob)
	}
	if m.segDataOffset < 0 || m.segEndOffset < m.segDataOffset || m.timestampScale == 0 {
		return nil, fmt.Errorf("%w: invalid mkv segment bounds", ErrInvalidIndexBlob)
	}
	if idx.VideoTrackIdx >= 0 && m.video == nil {
		return nil, fmt.Errorf("%w: missing mkv video info", ErrInvalidIndexBlob)
	}
	if len(m.audios) != len(idx.AudioTracks) {
		return nil, fmt.Errorf("%w: mkv audio info count mismatch", ErrInvalidIndexBlob)
	}
	if len(m.cues) > indexMaxMKVCues {
		return nil, fmt.Errorf("%w: too many mkv cues", ErrInvalidIndexBlob)
	}
	if int64(len(m.rawHeader)) > MaxMKVHeaderElementBytes {
		return nil, fmt.Errorf("%w: mkv raw header too large", ErrInvalidIndexBlob)
	}

	var w binWriter
	w.putUvarint(uint64(m.segDataOffset))
	w.putUvarint(uint64(m.segEndOffset))
	w.putUvarint(m.timestampScale)

	if idx.VideoTrackIdx >= 0 {
		w.putUvarint(m.video.trackNumber)
		w.putUvarint(m.video.defaultDurNs)
	}
	for _, a := range m.audios {
		if a == nil {
			return nil, fmt.Errorf("%w: nil mkv audio info", ErrInvalidIndexBlob)
		}
		w.putUvarint(a.trackNumber)
		w.putUvarint(a.defaultDurNs)
	}

	// Raw Matroska stream header prefix (EBML + unknown-size Segment + Info + Tracks).
	w.putBytes(m.rawHeader)

	// Columnar delta-coded cues.
	w.putUvarint(uint64(len(m.cues)))
	if len(m.cues) > 0 {
		var prevCueTime int64
		for _, c := range m.cues {
			w.putSvarint(c.cueTime - prevCueTime)
			prevCueTime = c.cueTime
		}
		var prevTimeMS int64
		for _, c := range m.cues {
			w.putSvarint(c.timeMS - prevTimeMS)
			prevTimeMS = c.timeMS
		}
		var prevOff int64
		for _, c := range m.cues {
			w.putSvarint(c.clusterOffset - prevOff)
			prevOff = c.clusterOffset
		}
	}
	return w.buf, nil
}

func decodeMKVTablesSection(data []byte, hdr indexHeader, summary *IndexSummary, memSoFar int64) (*mkvMultiAudioIndex, int64, error) {
	r := binReader{buf: data}

	segDataOffU := r.readUvar()
	segEndOffU := r.readUvar()
	tsScale := r.readUvar()
	if r.err != nil || segDataOffU > uint64(hdr.sourceFileSize) || segEndOffU < segDataOffU || segEndOffU > uint64(hdr.sourceFileSize) || tsScale == 0 {
		return nil, 0, fmt.Errorf("%w: invalid mkv segment header", ErrInvalidIndexBlob)
	}

	var videoInfo *mkvTrackInfo
	if hdr.videoTrackIdx >= 0 {
		tn, defDur := r.readUvar(), r.readUvar()
		if r.err != nil || tn == 0 {
			return nil, 0, fmt.Errorf("%w: invalid mkv video info", ErrInvalidIndexBlob)
		}
		videoInfo = &mkvTrackInfo{cfg: *summary.VideoTrack, trackNumber: tn, defaultDurNs: defDur, cmafMuxable: true}
	}

	var audioInfos []*mkvTrackInfo
	if len(summary.AudioTracks) > 0 {
		audioInfos = make([]*mkvTrackInfo, len(summary.AudioTracks))
		for i, tr := range summary.AudioTracks {
			tn, defDur := r.readUvar(), r.readUvar()
			if r.err != nil || tn == 0 {
				return nil, 0, fmt.Errorf("%w: invalid mkv audio info", ErrInvalidIndexBlob)
			}
			audioInfos[i] = &mkvTrackInfo{
				cfg:          tr.Config,
				trackNumber:  tn,
				defaultDurNs: defDur,
				codecID:      tr.CodecID,
				title:        tr.Title,
				cmafMuxable:  tr.CMAFMuxable,
			}
		}
	}

	rawHeader := r.readBytes(int(MaxMKVHeaderElementBytes))
	cueCountU := r.readUvar()
	if r.err != nil || cueCountU == 0 || cueCountU > indexMaxMKVCues || cueCountU*3 > uint64(r.remaining()) {
		return nil, 0, fmt.Errorf("%w: invalid mkv header or cue count", ErrInvalidIndexBlob)
	}
	tablesMem := int64(len(rawHeader)) + int64(cueCountU)*24 + 512
	if memSoFar+tablesMem > MaxIndexMemoryBytes {
		return nil, 0, fmt.Errorf("%w: mkv tables exceed memory budget", ErrInvalidIndexBlob)
	}

	cues := make([]mkvCueEntry, cueCountU)
	var curCueTime, curTimeMS, curOff int64
	for i := uint64(0); i < cueCountU; i++ {
		curCueTime += r.readSvar()
		cues[i].cueTime = curCueTime
	}
	for i := uint64(0); i < cueCountU; i++ {
		curTimeMS += r.readSvar()
		cues[i].timeMS = curTimeMS
	}
	for i := uint64(0); i < cueCountU; i++ {
		curOff += r.readSvar()
		if r.err != nil || curOff < int64(segDataOffU) || curOff > int64(segEndOffU) {
			return nil, 0, fmt.Errorf("%w: mkv cue clusterOffset out of bounds", ErrInvalidIndexBlob)
		}
		cues[i].clusterOffset = curOff
	}
	if r.err != nil || r.remaining() != 0 {
		return nil, 0, fmt.Errorf("%w: malformed or trailing bytes in mkv container tables", ErrInvalidIndexBlob)
	}

	return &mkvMultiAudioIndex{
		fileSize:              hdr.sourceFileSize,
		segDataOffset:         int64(segDataOffU),
		segEndOffset:          int64(segEndOffU),
		timestampScale:        tsScale,
		video:                 videoInfo,
		audios:                audioInfos,
		subtitles:             summary.SubtitleTracks,
		rawHeader:             rawHeader,
		cues:                  cues,
		globalMaxReorderDepth: summary.GlobalMaxReorderDepth,
		videoReorderShift:     summary.VideoReorderShift,
	}, tablesMem, nil
}

// --- Compact binary writer / reader helpers ---

type binWriter struct {
	buf []byte
}

func (w *binWriter) putByte(b byte) {
	w.buf = append(w.buf, b)
}

func (w *binWriter) putUvarint(v uint64) {
	w.buf = binary.AppendUvarint(w.buf, v)
}

func (w *binWriter) putSvarint(v int64) {
	w.buf = binary.AppendVarint(w.buf, v)
}

func (w *binWriter) putBytes(b []byte) {
	w.putUvarint(uint64(len(b)))
	w.buf = append(w.buf, b...)
}

func (w *binWriter) putString(s string) {
	w.putUvarint(uint64(len(s)))
	w.buf = append(w.buf, s...)
}

func (w *binWriter) putDeltaU32(vals []uint32) {
	var prev int64
	for _, v := range vals {
		cur := int64(v)
		w.putSvarint(cur - prev)
		prev = cur
	}
}

type binReader struct {
	buf []byte
	pos int
	err error
}

func (r *binReader) readByte() byte {
	if r.err != nil {
		return 0
	}
	v, err := r.getByte()
	r.err = err
	return v
}

func (r *binReader) readUvar() uint64 {
	if r.err != nil {
		return 0
	}
	v, err := r.getUvarint()
	r.err = err
	return v
}

func (r *binReader) readSvar() int64 {
	if r.err != nil {
		return 0
	}
	v, err := r.getSvarint()
	r.err = err
	return v
}

func (r *binReader) readU16() uint16 {
	if r.err != nil {
		return 0
	}
	v, err := r.getUint16()
	r.err = err
	return v
}

func (r *binReader) readU32() uint32 {
	if r.err != nil {
		return 0
	}
	v, err := r.getUint32()
	r.err = err
	return v
}

func (r *binReader) readStr(maxLen int) string {
	if r.err != nil {
		return ""
	}
	v, err := r.getString(maxLen)
	r.err = err
	return v
}

func (r *binReader) readBytes(maxLen int) []byte {
	if r.err != nil {
		return nil
	}
	v, err := r.getBytes(maxLen)
	r.err = err
	return v
}

func (r *binReader) remaining() int {
	return len(r.buf) - r.pos
}

func (r *binReader) getByte() (byte, error) {
	if r.pos >= len(r.buf) {
		return 0, fmt.Errorf("%w: unexpected eof", ErrInvalidIndexBlob)
	}
	b := r.buf[r.pos]
	r.pos++
	return b, nil
}

func (r *binReader) getUvarint() (uint64, error) {
	v, n := binary.Uvarint(r.buf[r.pos:])
	if n <= 0 {
		return 0, fmt.Errorf("%w: invalid uvarint", ErrInvalidIndexBlob)
	}
	r.pos += n
	return v, nil
}

func (r *binReader) getSvarint() (int64, error) {
	v, n := binary.Varint(r.buf[r.pos:])
	if n <= 0 {
		return 0, fmt.Errorf("%w: invalid svarint", ErrInvalidIndexBlob)
	}
	r.pos += n
	return v, nil
}

func (r *binReader) getUint16() (uint16, error) {
	v, err := r.getUvarint()
	if err != nil || v > math.MaxUint16 {
		return 0, fmt.Errorf("%w: uint16 out of range", ErrInvalidIndexBlob)
	}
	return uint16(v), nil
}

func (r *binReader) getUint32() (uint32, error) {
	v, err := r.getUvarint()
	if err != nil || v > math.MaxUint32 {
		return 0, fmt.Errorf("%w: uint32 out of range", ErrInvalidIndexBlob)
	}
	return uint32(v), nil
}

func (r *binReader) getBytes(maxLen int) ([]byte, error) {
	nU, err := r.getUvarint()
	if err != nil || nU > uint64(maxLen) || nU > uint64(r.remaining()) {
		return nil, fmt.Errorf("%w: byte slice length out of bounds", ErrInvalidIndexBlob)
	}
	if nU == 0 {
		return nil, nil
	}
	out := make([]byte, nU)
	copy(out, r.buf[r.pos:r.pos+int(nU)])
	r.pos += int(nU)
	return out, nil
}

func (r *binReader) getString(maxLen int) (string, error) {
	nU, err := r.getUvarint()
	if err != nil || nU > uint64(maxLen) || nU > uint64(r.remaining()) {
		return "", fmt.Errorf("%w: string length out of bounds", ErrInvalidIndexBlob)
	}
	if nU == 0 {
		return "", nil
	}
	s := string(r.buf[r.pos : r.pos+int(nU)])
	r.pos += int(nU)
	return s, nil
}
