package cmaf

import "io"

// Low-level container parsing and index assembly helpers exported for
// internal/kernel/cmaf/indexer.

func ReadFullAt(r io.ReaderAt, buf []byte, off int64) (int, error) {
	return readFullAt(r, buf, off)
}

func ParseESDSFullBox(payload []byte) (asc []byte, objectType byte, ok bool) {
	return parseESDSFullBox(payload)
}

func ParseFLACMetadata(in []byte) (sampleRate uint32, channels uint16, bitDepth uint16, ok bool) {
	return parseFLACMetadata(in)
}

func NormalizeISO639Lang(lang string) string {
	return normalizeISO639Lang(lang)
}

func ReadEBMLHeader(data []byte, pos int) (id uint32, size int64, hdrLen int, unknown bool, ok bool) {
	return readEBMLHeader(data, pos)
}

func ReadEBMLHeaderAt(r io.ReaderAt, limit int64, window []byte, offset int64) (id uint32, size int64, hdrLen int, unknown bool, ok bool) {
	return readEBMLHeaderAt(r, limit, window, offset)
}

func WalkEBML(data []byte, fn func(id uint32, payload []byte) bool) bool {
	return walkEBML(data, fn)
}

func EBMLUint(data []byte) (uint64, bool) {
	return ebmlUint(data)
}

func MKVTimeToMS(mkvTime int64, timestampScale uint64) int64 {
	return mkvTimeToMS(mkvTime, timestampScale)
}

func ComputeMKVGOPReorder(pts []int64, rawDTSDst []int64) (maxReorder int, maxShift int64) {
	return computeMKVGOPReorder(pts, rawDTSDst)
}

func WalkMKVClusterSpan(
	r io.ReaderAt,
	spanStart, spanEnd, segEndOffset int64,
	onClusterTS func(clusterTS int64) (stop bool),
	onBlock func(blk MKVDecodedBlock, clusterTS int64, blockDur uint64, clusterOffset int64) (stop bool),
) (bool, error) {
	return walkMKVClusterSpan(r, spanStart, spanEnd, segEndOffset, onClusterTS, onBlock)
}

// MP4TrackTableSpec carries raw parsed MP4 sample-table slices used to build a
// checkpointed MP4TrackTable in place without intermediate copies.
type MP4TrackTableSpec struct {
	Config      TrackConfig
	SampleCount uint32
	ConstSize   uint32
	SampleSizes []uint32
	STCO32      []uint32
	CO64        []uint64
	STSC        []MP4STSCEntry
	STSS        []uint32
	HasSTSS     bool
	STTS        []MP4STTSEntry
	CTTS        []MP4CTTSEntry
	EditShift   int64
	DTSShift    int64
	CTSShift    int32
}

// NewMP4TrackTable validates STSC, builds O(log N) STTS/CTTS checkpoints, and
// returns a ready-to-use MP4TrackTable plus the additional checkpoint memory bytes.
func NewMP4TrackTable(spec MP4TrackTableSpec, memSoFar int64) (*MP4TrackTable, int64, error) {
	if err := populateSTSCFirstSamples(spec.STSC); err != nil {
		return nil, 0, err
	}
	sttsCk, totalDur, sttsCkMem, err := buildSTTSCheckpoints(spec.STTS, memSoFar)
	if err != nil {
		return nil, 0, err
	}
	var cttsCk []mp4CTSCheckpoint
	var cttsCkMem int64
	if len(spec.CTTS) > 0 {
		cttsCk, cttsCkMem, err = buildCTTSCheckpoints(spec.CTTS, memSoFar+sttsCkMem)
		if err != nil {
			return nil, 0, err
		}
	}
	if len(spec.SampleSizes) == 0 {
		spec.SampleSizes = nil
	}
	if len(spec.STCO32) == 0 {
		spec.STCO32 = nil
	}
	if len(spec.CO64) == 0 {
		spec.CO64 = nil
	}
	if len(spec.STSS) == 0 {
		spec.STSS = nil
	}
	if len(spec.STTS) == 0 {
		spec.STTS = nil
	}
	if len(spec.CTTS) == 0 {
		spec.CTTS = nil
	}
	return &mp4TrackTable{
		cfg:           spec.Config,
		sampleCount:   spec.SampleCount,
		constSize:     spec.ConstSize,
		sampleSizes:   spec.SampleSizes,
		stco32:        spec.STCO32,
		co64:          spec.CO64,
		stsc:          spec.STSC,
		stss:          spec.STSS,
		hasSTSS:       spec.HasSTSS,
		stts:          spec.STTS,
		sttsCheckpts:  sttsCk,
		ctts:          spec.CTTS,
		cttsCheckpts:  cttsCk,
		totalDuration: totalDur,
		editShift:     spec.EditShift,
		dtsShift:      spec.DTSShift,
		ctsShift:      spec.CTSShift,
	}, sttsCkMem + cttsCkMem, nil
}

func (t *mp4TrackTable) Config() TrackConfig    { return t.cfg }
func (t *mp4TrackTable) SampleCount() uint32    { return t.sampleCount }
func (t *mp4TrackTable) ChunkCount() uint32     { return t.chunkCount() }
func (t *mp4TrackTable) TotalDuration() int64   { return t.totalDuration }
func (t *mp4TrackTable) EditShift() int64       { return t.editShift }
func (t *mp4TrackTable) DTSShift() int64        { return t.dtsShift }
func (t *mp4TrackTable) CTTS() []MP4CTTSEntry   { return t.ctts }
func (t *mp4TrackTable) HasSTSS() bool          { return t.hasSTSS }
func (t *mp4TrackTable) STSS() []uint32         { return t.stss }
func (t *mp4TrackTable) DTSAt(idx int) int64    { return t.dtsAt(idx) }
func (t *mp4TrackTable) CTSAt(idx int) int32    { return t.ctsAt(idx) }

// SetEditShifts records resolved edit-list timing shifts on t during index construction.
func (t *mp4TrackTable) SetEditShifts(editShift, dtsShift int64, ctsShift int32) {
	t.editShift = editShift
	t.dtsShift = dtsShift
	t.ctsShift = ctsShift
}

// SampleOffsetAndSize resolves the container byte offset and byte size of sample idx.
func (t *mp4TrackTable) SampleOffsetAndSize(idx int) (int64, uint32, error) {
	if idx < 0 || uint32(idx) >= t.sampleCount {
		return 0, 0, ErrFallback{Reason: "mp4_sample_out_of_range"}
	}
	chunkIdx, chunkFirstSample, _, ok := t.locateSampleChunk(uint32(idx))
	if !ok {
		return 0, 0, ErrFallback{Reason: "mp4_invalid_stsc_lookup"}
	}
	base, ok := t.chunkOffset(chunkIdx)
	if !ok {
		return 0, 0, ErrFallback{Reason: "mp4_chunk_out_of_range"}
	}
	if t.constSize != 0 {
		return base + int64(uint32(idx)-chunkFirstSample)*int64(t.constSize), t.constSize, nil
	}
	off := base
	for s := int(chunkFirstSample); s < idx; s++ {
		off += int64(t.sampleSizes[s])
	}
	return off, t.sampleSizes[idx], nil
}

// MP4MultiAudioIndexSpec carries assembled MP4 metadata and track tables to
// construct a ready-to-use MultiAudioIndex directly in memory.
type MP4MultiAudioIndexSpec struct {
	FileSize       int64
	MovieTimescale uint32
	MovieDuration  uint64
	DurationMS     int64
	OriginMS       int64
	VideoTrackIdx  int
	VideoTable     *MP4TrackTable
	AudioTracks    []MultiAudioTrack
	AudioTables    []*MP4TrackTable
	Keyframes      []Keyframe
	MemoryBytes    int64
}

// NewMP4MultiAudioIndex constructs a ready-to-use MP4 MultiAudioIndex directly
// from parsed track tables with zero binary serialization round-trip.
func NewMP4MultiAudioIndex(spec MP4MultiAudioIndexSpec) *MultiAudioIndex {
	audioTracks := spec.AudioTracks
	audioTables := spec.AudioTables
	if len(audioTracks) == 0 {
		audioTracks = nil
		audioTables = nil
	}
	keyframes := spec.Keyframes
	if len(keyframes) == 0 {
		keyframes = nil
	}
	idx := &MultiAudioIndex{
		Container:     "mp4",
		DurationMS:    spec.DurationMS,
		OriginMS:      spec.OriginMS,
		VideoTrackIdx: spec.VideoTrackIdx,
		AudioTracks:   audioTracks,
		Keyframes:     keyframes,
		memoryBytes:   spec.MemoryBytes,
		mp4: &mp4MultiAudioIndex{
			fileSize:       spec.FileSize,
			movieTimescale: spec.MovieTimescale,
			movieDuration:  spec.MovieDuration,
			video:          spec.VideoTable,
			audios:         audioTables,
		},
	}
	if spec.VideoTable != nil {
		cfg := spec.VideoTable.cfg
		idx.VideoTrack = &cfg
	}
	return idx
}

// MKVTrackSpec carries per-track Matroska metadata for NewMKVMultiAudioIndex.
type MKVTrackSpec struct {
	Config       TrackConfig
	TrackNumber  uint64
	DefaultDurNs uint64
	CodecID      string
	Title        string
	CMAFMuxable  bool
}

// MKVMultiAudioIndexSpec carries assembled Matroska metadata and cue tables to
// construct a ready-to-use MultiAudioIndex directly in memory.
type MKVMultiAudioIndexSpec struct {
	FileSize              int64
	SegDataOffset         int64
	SegEndOffset          int64
	TimestampScale        uint64
	DurationMS            int64
	OriginMS              int64
	VideoTrackIdx         int
	Video                 *MKVTrackSpec
	AudioTracks           []MultiAudioTrack
	Audios                []MKVTrackSpec
	SubtitleTracks        []SubtitleTrack
	RawHeader             []byte
	Cues                  []MKVCueEntry
	Keyframes             []Keyframe
	GlobalMaxReorderDepth int
	VideoReorderShift     int64
	MemoryBytes           int64
}

// NewMKVMultiAudioIndex constructs a ready-to-use Matroska MultiAudioIndex
// directly from parsed container metadata and cues with zero binary round-trip.
func NewMKVMultiAudioIndex(spec MKVMultiAudioIndexSpec) *MultiAudioIndex {
	var videoInfo *mkvTrackInfo
	var videoCfg *TrackConfig
	if spec.Video != nil {
		cfg := spec.Video.Config
		videoCfg = &cfg
		videoInfo = &mkvTrackInfo{
			cfg:          cfg,
			trackNumber:  spec.Video.TrackNumber,
			defaultDurNs: spec.Video.DefaultDurNs,
			cmafMuxable:  true,
		}
	}
	var audioTracks []MultiAudioTrack
	var audioInfos []*mkvTrackInfo
	if len(spec.AudioTracks) > 0 {
		audioTracks = spec.AudioTracks
		audioInfos = make([]*mkvTrackInfo, len(spec.Audios))
		for i, a := range spec.Audios {
			audioInfos[i] = &mkvTrackInfo{
				cfg:          a.Config,
				trackNumber:  a.TrackNumber,
				defaultDurNs: a.DefaultDurNs,
				codecID:      a.CodecID,
				title:        a.Title,
				cmafMuxable:  a.CMAFMuxable,
			}
		}
	}
	subtitleTracks := spec.SubtitleTracks
	if len(subtitleTracks) == 0 {
		subtitleTracks = nil
	}
	keyframes := spec.Keyframes
	if len(keyframes) == 0 {
		keyframes = nil
	}
	return &MultiAudioIndex{
		Container:             "mkv",
		DurationMS:            spec.DurationMS,
		OriginMS:              spec.OriginMS,
		VideoTrack:            videoCfg,
		VideoTrackIdx:         spec.VideoTrackIdx,
		AudioTracks:           audioTracks,
		SubtitleTracks:        subtitleTracks,
		Keyframes:             keyframes,
		GlobalMaxReorderDepth: spec.GlobalMaxReorderDepth,
		VideoReorderShift:     spec.VideoReorderShift,
		memoryBytes:           spec.MemoryBytes,
		mkv: &mkvMultiAudioIndex{
			fileSize:              spec.FileSize,
			segDataOffset:         spec.SegDataOffset,
			segEndOffset:          spec.SegEndOffset,
			timestampScale:        spec.TimestampScale,
			video:                 videoInfo,
			audios:                audioInfos,
			subtitles:             subtitleTracks,
			rawHeader:             spec.RawHeader,
			cues:                  spec.Cues,
			globalMaxReorderDepth: spec.GlobalMaxReorderDepth,
			videoReorderShift:     spec.VideoReorderShift,
		},
	}
}
