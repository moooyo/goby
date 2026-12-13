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
			p.Video = r.readBytes(indexMaxInitBytes)
			if r.err != nil {
				return nil, nil, 0, fmt.Errorf("%w: invalid prebuilt video init", ErrInvalidIndexBlob)
			}
		}
		if hdr.audioTrackCount > 0 {
			p.Audios = make([][]byte, hdr.audioTrackCount)
			for i := uint32(0); i < hdr.audioTrackCount; i++ {
				p.Audios[i] = r.readBytes(indexMaxInitBytes)
				if r.err != nil {
					return nil, nil, 0, fmt.Errorf("%w: invalid prebuilt audio init", ErrInvalidIndexBlob)
				}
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

func decodeMP4TablesSection(data []byte, hdr indexHeader, summary *IndexSummary, memSoFar int64) (*mp4MultiAudioIndex, int64, error) {
	r := binReader{buf: data}
	movieTS := r.readU32()
	movieDur := r.readUvar()
	tableCountU := r.readUvar()
	if r.err != nil || movieTS == 0 {
		return nil, 0, fmt.Errorf("%w: invalid mp4 tables header", ErrInvalidIndexBlob)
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
		cur += r.readSvar()
		if r.err != nil {
			return nil, 0, r.err
		}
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
	sttsCountU := r.readUvar()
	if r.err != nil || sttsCountU > uint64(r.remaining()/2) {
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
	cttsCountU := r.readUvar()
	if r.err != nil || cttsCountU > uint64(r.remaining()/2) {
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
	stscCountU := r.readUvar()
	if r.err != nil || stscCountU == 0 || stscCountU > uint64(r.remaining()/2) {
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
	hasSTSSByte := r.readByte()
	if r.err != nil || hasSTSSByte > 1 {
		return nil, 0, fmt.Errorf("%w: invalid hasSTSS flag", ErrInvalidIndexBlob)
	}
	hasSTSS := hasSTSSByte == 1
	var stss []uint32
	if hasSTSS {
		stssCountU := r.readUvar()
		if r.err != nil {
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
	is64BitByte := r.readByte()
	if r.err != nil || is64BitByte > 1 {
		return nil, 0, fmt.Errorf("%w: invalid is64Bit flag", ErrInvalidIndexBlob)
	}
	chunkCountU := r.readUvar()
	if r.err != nil || chunkCountU > uint64(r.remaining()) {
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

type binReader struct {
	buf []byte
	pos int
	err error
}

func (r *binReader) remaining() int { return len(r.buf) - r.pos }

func (r *binReader) readByte() byte {
	if r.err != nil {
		return 0
	}
	if r.pos >= len(r.buf) {
		r.err = fmt.Errorf("%w: unexpected eof", ErrInvalidIndexBlob)
		return 0
	}
	b := r.buf[r.pos]
	r.pos++
	return b
}

func (r *binReader) readUvar() uint64 {
	if r.err != nil {
		return 0
	}
	v, n := binary.Uvarint(r.buf[r.pos:])
	if n <= 0 {
		r.err = fmt.Errorf("%w: invalid uvarint", ErrInvalidIndexBlob)
		return 0
	}
	r.pos += n
	return v
}

func (r *binReader) readSvar() int64 {
	if r.err != nil {
		return 0
	}
	v, n := binary.Varint(r.buf[r.pos:])
	if n <= 0 {
		r.err = fmt.Errorf("%w: invalid svarint", ErrInvalidIndexBlob)
		return 0
	}
	r.pos += n
	return v
}

func (r *binReader) readU16() uint16 {
	v := r.readUvar()
	if r.err != nil || v > math.MaxUint16 {
		if r.err == nil {
			r.err = fmt.Errorf("%w: uint16 out of range", ErrInvalidIndexBlob)
		}
		return 0
	}
	return uint16(v)
}

func (r *binReader) readU32() uint32 {
	v := r.readUvar()
	if r.err != nil || v > math.MaxUint32 {
		if r.err == nil {
			r.err = fmt.Errorf("%w: uint32 out of range", ErrInvalidIndexBlob)
		}
		return 0
	}
	return uint32(v)
}

func (r *binReader) readBytes(maxLen int) []byte {
	nU := r.readUvar()
	if r.err != nil || nU > uint64(maxLen) || nU > uint64(r.remaining()) {
		if r.err == nil {
			r.err = fmt.Errorf("%w: byte slice length out of bounds", ErrInvalidIndexBlob)
		}
		return nil
	}
	if nU == 0 {
		return nil
	}
	out := make([]byte, nU)
	copy(out, r.buf[r.pos:r.pos+int(nU)])
	r.pos += int(nU)
	return out
}

func (r *binReader) readStr(maxLen int) string {
	b := r.readBytes(maxLen)
	if len(b) == 0 {
		return ""
	}
	return string(b)
}
