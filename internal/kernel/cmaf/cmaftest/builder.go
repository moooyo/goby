// Package cmaftest provides lockstep synthetic MP4/MKV fixture builders and
// in-memory MultiAudioIndex construction helpers for unit tests.
package cmaftest

import (
	"bytes"
	"encoding/binary"
	"io"
	"sync"

	"github.com/moooyo/goby/internal/kernel/cmaf"
)

// MP4STTSEntry is a run-length entry in an MP4 stts table.
type MP4STTSEntry struct{ Count, Delta uint32 }

// MP4CTTSEntry is a run-length entry in an MP4 ctts table.
type MP4CTTSEntry struct {
	Count  uint32
	Offset int32
}

// MP4STSCEntry maps a starting 1-based chunk index to its sample count.
type MP4STSCEntry struct{ FirstChunk, SamplesPerChunk uint32 }

// MP4TrackTable holds the sample tables serialized into Section 2 of goby.idx.v2.
type MP4TrackTable struct {
	SampleCount   uint32
	ConstSize     uint32
	SampleSizes   []uint32
	STCO32        []uint32
	CO64          []uint64
	STSC          []MP4STSCEntry
	STSS          []uint32
	HasSTSS       bool
	STTS          []MP4STTSEntry
	CTTS          []MP4CTTSEntry
	TotalDuration int64
	EditShift     int64
	DTSShift      int64
	CTSShift      int32
}

// MP4IndexData holds container-level MP4 tables for goby.idx.v2 serialization.
type MP4IndexData struct {
	FileSize       int64
	MovieTimescale uint32
	MovieDuration  uint64
	Video          *MP4TrackTable
	Audios         []*MP4TrackTable
}

// MKVCueEntry is a single Matroska cue point in Section 2 of goby.idx.v2.
type MKVCueEntry struct{ CueTime, TimeMS, ClusterOffset int64 }

// MKVTrackInfo holds per-track Matroska metadata serialized in Section 2.
type MKVTrackInfo struct{ TrackNumber, DefaultDurNs uint64 }

// MKVIndexData holds container-level Matroska tables for goby.idx.v2 serialization.
type MKVIndexData struct {
	FileSize       int64
	SegDataOffset  int64
	SegEndOffset   int64
	TimestampScale uint64
	Video          *MKVTrackInfo
	Audios         []*MKVTrackInfo
	RawHeader      []byte
	Cues           []MKVCueEntry
}

// BuiltIndex holds container metadata and raw sample/cue tables ready for
// goby.idx.v2 binary serialization via MarshalMultiAudioIndex.
type BuiltIndex struct {
	Container             string
	DurationMS            int64
	OriginMS              int64
	VideoTrack            *cmaf.TrackConfig
	VideoTrackIdx         int
	AudioTracks           []cmaf.MultiAudioTrack
	SubtitleTracks        []cmaf.SubtitleTrack
	Keyframes             []cmaf.Keyframe
	GlobalMaxReorderDepth int
	VideoReorderShift     int64

	MP4 *MP4IndexData
	MKV *MKVIndexData
}

// HasMKVRawHeader reports whether idx holds pre-assembled Matroska header bytes.
func (idx *BuiltIndex) HasMKVRawHeader() bool {
	return idx != nil && idx.Container == "mkv" && idx.MKV != nil && len(idx.MKV.RawHeader) > 0 && len(idx.MKV.Cues) > 0
}

// MKVRawHeader returns the pre-assembled Matroska header prefix bytes, or nil
// for non-MKV indices.
func (idx *BuiltIndex) MKVRawHeader() []byte {
	if idx == nil || idx.MKV == nil {
		return nil
	}
	return idx.MKV.RawHeader
}

// SourceFileSize returns the declared source media byte length for idx.
func (idx *BuiltIndex) SourceFileSize() int64 {
	if idx == nil {
		return 0
	}
	switch idx.Container {
	case "mp4":
		if idx.MP4 != nil {
			return idx.MP4.FileSize
		}
	case "mkv":
		if idx.MKV != nil {
			return idx.MKV.FileSize
		}
	}
	return 0
}

// BuildVideoInitSegment builds the video-only init.mp4 (track_ID = 1).
func (idx *BuiltIndex) BuildVideoInitSegment() ([]byte, error) {
	if idx == nil || idx.VideoTrack == nil {
		return nil, cmaf.ErrFallback{Reason: "video_track_not_found"}
	}
	return cmaf.BuildVideoOnlyInitSegment(*idx.VideoTrack)
}

// BuildAudioInitSegment builds the audio-only init.mp4 (track_ID = 1) for the
// audio track at 0-based position audioPos within idx.AudioTracks.
func (idx *BuiltIndex) BuildAudioInitSegment(audioPos int) ([]byte, error) {
	if idx == nil || audioPos < 0 || audioPos >= len(idx.AudioTracks) {
		return nil, cmaf.ErrFallback{Reason: "audio_track_not_found"}
	}
	if !idx.AudioTracks[audioPos].CMAFMuxable {
		return nil, cmaf.ErrFallback{Reason: "audio_track_not_cmaf_muxable"}
	}
	return cmaf.BuildAudioOnlyInitSegment(idx.AudioTracks[audioPos].Config)
}

// UnmarshalBuiltIndex converts idx directly into an in-memory *cmaf.MultiAudioIndex
// so unit tests exercise the exact production representation.
func UnmarshalBuiltIndex(idx *BuiltIndex) (*cmaf.MultiAudioIndex, error) {
	out, _, err := BuildDirectIndex(idx)
	return out, err
}

// BuildDirectIndex converts idx directly into an in-memory *cmaf.MultiAudioIndex
// and *cmaf.PrebuiltInits without binary serialization.
func BuildDirectIndex(idx *BuiltIndex) (*cmaf.MultiAudioIndex, *cmaf.PrebuiltInits, error) {
	if idx == nil {
		return nil, nil, cmaf.ErrInvalidIndex
	}
	var out *cmaf.MultiAudioIndex
	switch idx.Container {
	case "mp4":
		if idx.MP4 == nil {
			return nil, nil, cmaf.ErrInvalidIndex
		}
		convertTable := func(cfg cmaf.TrackConfig, tbl *MP4TrackTable) (*cmaf.MP4TrackTable, error) {
			if tbl == nil {
				return nil, nil
			}
			stsc := make([]cmaf.MP4STSCEntry, len(tbl.STSC))
			for i, e := range tbl.STSC {
				stsc[i] = cmaf.MP4STSCEntry{FirstChunk: e.FirstChunk, SamplesPerChunk: e.SamplesPerChunk}
			}
			stts := make([]cmaf.MP4STTSEntry, len(tbl.STTS))
			for i, e := range tbl.STTS {
				stts[i] = cmaf.MP4STTSEntry{Count: e.Count, Delta: e.Delta}
			}
			ctts := make([]cmaf.MP4CTTSEntry, len(tbl.CTTS))
			for i, e := range tbl.CTTS {
				ctts[i] = cmaf.MP4CTTSEntry{Count: e.Count, Offset: e.Offset}
			}
			t, _, err := cmaf.NewMP4TrackTable(cmaf.MP4TrackTableSpec{
				Config:      cfg,
				SampleCount: tbl.SampleCount,
				ConstSize:   tbl.ConstSize,
				SampleSizes: tbl.SampleSizes,
				STCO32:      tbl.STCO32,
				CO64:        tbl.CO64,
				STSC:        stsc,
				STSS:        tbl.STSS,
				HasSTSS:     tbl.HasSTSS,
				STTS:        stts,
				CTTS:        ctts,
				EditShift:   tbl.EditShift,
				DTSShift:    tbl.DTSShift,
				CTSShift:    tbl.CTSShift,
			}, 0)
			return t, err
		}
		var videoTbl *cmaf.MP4TrackTable
		if idx.VideoTrack != nil && idx.MP4.Video != nil {
			var err error
			videoTbl, err = convertTable(*idx.VideoTrack, idx.MP4.Video)
			if err != nil {
				return nil, nil, err
			}
		}
		var audioTbls []*cmaf.MP4TrackTable
		if len(idx.AudioTracks) > 0 {
			audioTbls = make([]*cmaf.MP4TrackTable, len(idx.AudioTracks))
			for i, tr := range idx.AudioTracks {
				if i < len(idx.MP4.Audios) && idx.MP4.Audios[i] != nil {
					t, err := convertTable(tr.Config, idx.MP4.Audios[i])
					if err != nil {
						return nil, nil, err
					}
					audioTbls[i] = t
				}
			}
		}
		out = cmaf.NewMP4MultiAudioIndex(cmaf.MP4MultiAudioIndexSpec{
			FileSize:       idx.MP4.FileSize,
			MovieTimescale: idx.MP4.MovieTimescale,
			MovieDuration:  idx.MP4.MovieDuration,
			DurationMS:     idx.DurationMS,
			OriginMS:       idx.OriginMS,
			VideoTrackIdx:  idx.VideoTrackIdx,
			VideoTable:     videoTbl,
			AudioTracks:    idx.AudioTracks,
			AudioTables:    audioTbls,
			Keyframes:      idx.Keyframes,
		})
	case "mkv":
		if idx.MKV == nil {
			return nil, nil, cmaf.ErrInvalidIndex
		}
		var videoSpec *cmaf.MKVTrackSpec
		if idx.VideoTrack != nil && idx.MKV.Video != nil {
			videoSpec = &cmaf.MKVTrackSpec{
				Config:       *idx.VideoTrack,
				TrackNumber:  idx.MKV.Video.TrackNumber,
				DefaultDurNs: idx.MKV.Video.DefaultDurNs,
				CMAFMuxable:  true,
			}
		}
		var audioSpecs []cmaf.MKVTrackSpec
		if len(idx.AudioTracks) > 0 {
			audioSpecs = make([]cmaf.MKVTrackSpec, len(idx.AudioTracks))
			for i, tr := range idx.AudioTracks {
				var tn, dur uint64
				if i < len(idx.MKV.Audios) && idx.MKV.Audios[i] != nil {
					tn = idx.MKV.Audios[i].TrackNumber
					dur = idx.MKV.Audios[i].DefaultDurNs
				}
				audioSpecs[i] = cmaf.MKVTrackSpec{
					Config:       tr.Config,
					TrackNumber:  tn,
					DefaultDurNs: dur,
					CodecID:      tr.CodecID,
					Title:        tr.Title,
					CMAFMuxable:  tr.CMAFMuxable,
				}
			}
		}
		cues := make([]cmaf.MKVCueEntry, len(idx.MKV.Cues))
		for i, c := range idx.MKV.Cues {
			cues[i] = cmaf.MKVCueEntry{CueTime: c.CueTime, TimeMS: c.TimeMS, ClusterOffset: c.ClusterOffset}
		}
		out = cmaf.NewMKVMultiAudioIndex(cmaf.MKVMultiAudioIndexSpec{
			FileSize:              idx.MKV.FileSize,
			SegDataOffset:         idx.MKV.SegDataOffset,
			SegEndOffset:          idx.MKV.SegEndOffset,
			TimestampScale:        idx.MKV.TimestampScale,
			DurationMS:            idx.DurationMS,
			OriginMS:              idx.OriginMS,
			VideoTrackIdx:         idx.VideoTrackIdx,
			Video:                 videoSpec,
			AudioTracks:           idx.AudioTracks,
			Audios:                audioSpecs,
			SubtitleTracks:        idx.SubtitleTracks,
			RawHeader:             idx.MKV.RawHeader,
			Cues:                  cues,
			Keyframes:             idx.Keyframes,
			GlobalMaxReorderDepth: idx.GlobalMaxReorderDepth,
			VideoReorderShift:     idx.VideoReorderShift,
		})
	default:
		return nil, nil, cmaf.ErrInvalidIndex
	}

	prebuilt := &cmaf.PrebuiltInits{}
	if out.VideoTrack != nil {
		if vInit, err := out.BuildVideoInitSegment(); err == nil {
			prebuilt.Video = vInit
		}
	}
	if len(out.AudioTracks) > 0 {
		prebuilt.Audios = make([][]byte, len(out.AudioTracks))
		for i, tr := range out.AudioTracks {
			if tr.CMAFMuxable {
				if aInit, err := out.BuildAudioInitSegment(i); err == nil {
					prebuilt.Audios[i] = aInit
				}
			}
		}
	}
	return out, prebuilt, nil
}

// BuildMKVRawHeader assembles the pre-built Matroska header prefix expected by
// cmaf.WriteMKVRawWindow: EBML header + unknown-size Segment header + Info + Tracks.
func BuildMKVRawHeader(ebmlHeaderRaw, infoElem, tracksElem []byte) []byte {
	unknownSegHdr := []byte{0x18, 0x53, 0x80, 0x67, 0x01, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF}
	out := make([]byte, 0, len(ebmlHeaderRaw)+len(unknownSegHdr)+len(infoElem)+len(tracksElem))
	out = append(out, ebmlHeaderRaw...)
	out = append(out, unknownSegHdr...)
	out = append(out, infoElem...)
	out = append(out, tracksElem...)
	return out
}

// BuildMKVKeyframes derives the summary keyframe slice from Matroska cues.
func BuildMKVKeyframes(videoTimescale uint32, timestampScale uint64, cues []MKVCueEntry) []cmaf.Keyframe {
	if len(cues) == 0 || videoTimescale == 0 || timestampScale == 0 {
		return nil
	}
	keyframes := make([]cmaf.Keyframe, len(cues))
	vTS := int64(videoTimescale)
	for i, c := range cues {
		pts := cmaf.RescaleInt64(c.CueTime*int64(timestampScale), vTS, 1_000_000_000)
		keyframes[i] = cmaf.Keyframe{
			SampleIndex: i,
			PTS:         pts,
			DTS:         pts,
			TimeMS:      c.TimeMS,
			Offset:      c.ClusterOffset,
		}
	}
	return keyframes
}

// SyntheticMP4TrackSpec defines one track for BuildSyntheticMP4Fixture.
type SyntheticMP4TrackSpec struct {
	ContainerTrackIndex int
	Config              cmaf.TrackConfig
	Samples             [][]byte
	STTS                []MP4STTSEntry
	CTTS                []MP4CTTSEntry
	STSS                []uint32 // 1-based sync sample indices; empty means all sync
	ChunkStride         int      // samples per chunk (default 1)
	UseCO64             bool
	EditShift           int64 // effectivePTS = dts + cts + EditShift (in track timescale)
	DTSShift            int64 // optional explicit override; auto-derived when 0 and CTSShift==0
	CTSShift            int32 // optional explicit override
}

// SyntheticMP4Spec defines a synthetic MP4 payload + lockstep BuiltIndex.
type SyntheticMP4Spec struct {
	MovieTimescale   uint32
	MovieDuration    uint64
	Video            *SyntheticMP4TrackSpec
	Audios           []SyntheticMP4TrackSpec
	GapBetweenChunks int
}

// BuildSyntheticMP4Fixture writes minimal MP4 ftyp+mdat bytes containing the
// given track samples and constructs the exact matching BuiltIndex in lockstep
// without any container header parsing.
func BuildSyntheticMP4Fixture(spec SyntheticMP4Spec) ([]byte, *BuiltIndex) {
	movieTS := spec.MovieTimescale
	if movieTS == 0 {
		movieTS = 1000
	}

	ftyp := []byte{
		0x00, 0x00, 0x00, 0x14, 'f', 't', 'y', 'p',
		'i', 's', 'o', 'm', 0x00, 0x00, 0x00, 0x00, 'i', 's', 'o', 'm',
	}
	mdatBase := len(ftyp) + 8
	var mdatPayload []byte

	layoutTrack := func(tr *SyntheticMP4TrackSpec, defaultTrackID uint32) (*MP4TrackTable, cmaf.TrackConfig, []int64) {
		stride := tr.ChunkStride
		if stride <= 0 {
			stride = 1
		}
		var (
			stco32        []uint32
			co64          []uint64
			stsc          []MP4STSCEntry
			sampleSizes   = make([]uint32, len(tr.Samples))
			sampleOffsets = make([]int64, len(tr.Samples))
		)
		for s := 0; s < len(tr.Samples); {
			if spec.GapBetweenChunks > 0 && len(mdatPayload) > 0 {
				mdatPayload = append(mdatPayload, make([]byte, spec.GapBetweenChunks)...)
			}
			chunkNum := uint32(len(stco32) + len(co64) + 1)
			chunkOff := uint64(mdatBase + len(mdatPayload))
			if tr.UseCO64 {
				co64 = append(co64, chunkOff)
			} else {
				stco32 = append(stco32, uint32(chunkOff))
			}
			cnt := stride
			if s+cnt > len(tr.Samples) {
				cnt = len(tr.Samples) - s
			}
			if len(stsc) == 0 || stsc[len(stsc)-1].SamplesPerChunk != uint32(cnt) {
				stsc = append(stsc, MP4STSCEntry{FirstChunk: chunkNum, SamplesPerChunk: uint32(cnt)})
			}
			for k := 0; k < cnt; k++ {
				sample := tr.Samples[s+k]
				sampleOffsets[s+k] = int64(mdatBase + len(mdatPayload))
				sampleSizes[s+k] = uint32(len(sample))
				mdatPayload = append(mdatPayload, sample...)
			}
			s += cnt
		}

		var totalDur int64
		for _, e := range tr.STTS {
			totalDur += int64(e.Count) * int64(e.Delta)
		}

		dtsShift := tr.DTSShift
		ctsShift := tr.CTSShift
		if tr.EditShift != 0 && dtsShift == 0 && ctsShift == 0 {
			if tr.EditShift > 0 {
				dtsShift = tr.EditShift
			} else {
				var minCTS int32
				if len(tr.CTTS) > 0 {
					first := true
					for _, e := range tr.CTTS {
						if e.Count == 0 {
							continue
						}
						if first || e.Offset < minCTS {
							minCTS = e.Offset
							first = false
						}
					}
				}
				if minCTS > 0 {
					maxCTSDrop := -int64(minCTS)
					if tr.EditShift < maxCTSDrop {
						ctsShift = int32(maxCTSDrop)
						dtsShift = tr.EditShift - maxCTSDrop
					} else {
						ctsShift = int32(tr.EditShift)
						dtsShift = 0
					}
				} else {
					dtsShift = tr.EditShift
				}
			}
		}

		cfg := tr.Config
		if cfg.TrackID == 0 {
			cfg.TrackID = defaultTrackID
		}
		if cfg.Duration == 0 && totalDur > 0 {
			cfg.Duration = uint64(totalDur)
		}
		if cfg.Language == "" {
			cfg.Language = "und"
		}
		if cfg.Codec.IsVideo() && cfg.NALLengthSize == 0 && (cfg.Codec == cmaf.CodecH264 || cfg.Codec == cmaf.CodecHEVC) {
			cfg.NALLengthSize = 4
		}

		tbl := &MP4TrackTable{
			SampleCount:   uint32(len(tr.Samples)),
			SampleSizes:   sampleSizes,
			STCO32:        stco32,
			CO64:          co64,
			STSC:          stsc,
			STSS:          append([]uint32(nil), tr.STSS...),
			HasSTSS:       len(tr.STSS) > 0,
			STTS:          append([]MP4STTSEntry(nil), tr.STTS...),
			CTTS:          append([]MP4CTTSEntry(nil), tr.CTTS...),
			TotalDuration: totalDur,
			EditShift:     tr.EditShift,
			DTSShift:      dtsShift,
			CTSShift:      ctsShift,
		}
		return tbl, cfg, sampleOffsets
	}

	var (
		videoTrackIdx = -1
		videoCfgPtr   *cmaf.TrackConfig
		videoTable    *MP4TrackTable
		videoOffsets  []int64
	)
	if spec.Video != nil {
		videoTrackIdx = spec.Video.ContainerTrackIndex
		var vCfg cmaf.TrackConfig
		videoTable, vCfg, videoOffsets = layoutTrack(spec.Video, 1)
		videoCfgPtr = &vCfg
	}

	audioTables := make([]*MP4TrackTable, len(spec.Audios))
	audioTracks := make([]cmaf.MultiAudioTrack, len(spec.Audios))
	for i := range spec.Audios {
		tr := &spec.Audios[i]
		cIdx := tr.ContainerTrackIndex
		if cIdx == 0 && videoTrackIdx == 0 {
			cIdx = i + 1
		}
		tbl, aCfg, _ := layoutTrack(tr, uint32(cIdx+1))
		audioTables[i] = tbl
		audioTracks[i] = cmaf.MultiAudioTrack{
			ContainerTrackIndex: cIdx,
			TrackNumber:         uint64(cIdx + 1),
			CMAFMuxable:         true,
			Config:              aCfg,
		}
	}

	out := make([]byte, 0, len(ftyp)+8+len(mdatPayload))
	out = append(out, ftyp...)
	out = binary.BigEndian.AppendUint32(out, uint32(8+len(mdatPayload)))
	out = append(out, 'm', 'd', 'a', 't')
	out = append(out, mdatPayload...)

	var durationMS int64
	if spec.MovieDuration > 0 {
		durationMS = cmaf.RescaleInt64(int64(spec.MovieDuration), cmaf.MillisecondsPerSecond, int64(movieTS))
	}
	if videoTable != nil && videoTable.TotalDuration > 0 {
		vt := cmaf.RescaleInt64(videoTable.TotalDuration+videoTable.EditShift, cmaf.MillisecondsPerSecond, int64(videoCfgPtr.Timescale))
		if vt > durationMS {
			durationMS = vt
		}
	}
	if durationMS <= 0 {
		for i, tbl := range audioTables {
			if tbl.TotalDuration > 0 {
				at := cmaf.RescaleInt64(tbl.TotalDuration+tbl.EditShift, cmaf.MillisecondsPerSecond, int64(audioTracks[i].Config.Timescale))
				if at > durationMS {
					durationMS = at
				}
			}
		}
	}

	var keyframes []cmaf.Keyframe
	if videoTable != nil && videoTable.SampleCount > 0 {
		dtsAt := func(sampleIdx int) int64 {
			var cur int64
			rem := uint32(sampleIdx)
			for _, e := range videoTable.STTS {
				if rem < e.Count {
					return cur + int64(rem)*int64(e.Delta)
				}
				cur += int64(e.Count) * int64(e.Delta)
				rem -= e.Count
			}
			return cur
		}
		ctsAt := func(sampleIdx int) int64 {
			rem := uint32(sampleIdx)
			for _, e := range videoTable.CTTS {
				if rem < e.Count {
					return int64(e.Offset)
				}
				rem -= e.Count
			}
			return 0
		}
		appendKF := func(sampleIdx int) {
			dts := dtsAt(sampleIdx)
			cts := ctsAt(sampleIdx)
			pts := dts + cts + videoTable.EditShift
			keyframes = append(keyframes, cmaf.Keyframe{
				SampleIndex: sampleIdx,
				PTS:         pts,
				DTS:         dts + videoTable.DTSShift,
				TimeMS:      cmaf.RescaleInt64(pts, cmaf.MillisecondsPerSecond, int64(videoCfgPtr.Timescale)),
				Offset:      videoOffsets[sampleIdx],
			})
		}
		if videoTable.HasSTSS {
			for _, oneBased := range videoTable.STSS {
				if oneBased > 0 && oneBased <= videoTable.SampleCount {
					appendKF(int(oneBased - 1))
				}
			}
		} else {
			for s := 0; s < int(videoTable.SampleCount); s++ {
				appendKF(s)
			}
		}
	}

	var originMS int64
	if len(keyframes) > 0 && keyframes[0].TimeMS > 0 {
		originMS = keyframes[0].TimeMS
	} else if len(keyframes) == 0 && len(audioTables) > 0 && audioTables[0].SampleCount > 0 {
		firstPTS := audioTables[0].EditShift
		if len(audioTables[0].CTTS) > 0 {
			firstPTS += int64(audioTables[0].CTTS[0].Offset)
		}
		if firstPTS > 0 {
			originMS = cmaf.RescaleInt64(firstPTS, cmaf.MillisecondsPerSecond, int64(audioTracks[0].Config.Timescale))
		}
	}

	built := &BuiltIndex{
		Container:     "mp4",
		DurationMS:    durationMS,
		OriginMS:      originMS,
		VideoTrack:    videoCfgPtr,
		VideoTrackIdx: videoTrackIdx,
		AudioTracks:   audioTracks,
		Keyframes:     keyframes,
		MP4: &MP4IndexData{
			FileSize:       int64(len(out)),
			MovieTimescale: movieTS,
			MovieDuration:  spec.MovieDuration,
			Video:          videoTable,
			Audios:         audioTables,
		},
	}
	return out, built
}

// --- In-memory synthetic fixture registry (no container parsing) ---

type registeredFixture struct {
	data  []byte
	built *BuiltIndex
}

var (
	fixtureRegMu sync.RWMutex
	fixtureReg   = make(map[int64][]registeredFixture)
)

// RegisterFixture associates synthetic media bytes with their lockstep BuiltIndex
// so test MediaIndexBuilder implementations can serve goby.idx.v2 blobs without
// parsing container headers.
func RegisterFixture(data []byte, built *BuiltIndex) {
	if len(data) == 0 || built == nil {
		return
	}
	sz := int64(len(data))
	fixtureRegMu.Lock()
	defer fixtureRegMu.Unlock()
	for _, entry := range fixtureReg[sz] {
		if bytes.Equal(entry.data, data) {
			return
		}
	}
	cp := make([]byte, len(data))
	copy(cp, data)
	fixtureReg[sz] = append(fixtureReg[sz], registeredFixture{data: cp, built: built})
}

// BuildRegisteredDirectIndex looks up a registered synthetic fixture from r,
// applies videoIdx/audioIdxs selection, and returns the in-memory MultiAudioIndex
// and PrebuiltInits.
func BuildRegisteredDirectIndex(r io.ReaderAt, size int64, videoIdx int, audioIdxs []int) (*cmaf.MultiAudioIndex, *cmaf.PrebuiltInits, error) {
	if r == nil || size <= 0 {
		return nil, nil, cmaf.ErrFallback{Reason: "container_too_small"}
	}
	fixtureRegMu.RLock()
	candidates := fixtureReg[size]
	fixtureRegMu.RUnlock()
	if len(candidates) == 0 {
		return nil, nil, cmaf.ErrFallback{Reason: "unregistered_test_fixture"}
	}
	buf := make([]byte, size)
	n, err := r.ReadAt(buf, 0)
	if err != nil && !(err == io.EOF && n == len(buf)) {
		return nil, nil, err
	}
	for _, entry := range candidates {
		if bytes.Equal(entry.data, buf) {
			return BuildDirectIndex(selectFixtureTracks(entry.built, videoIdx, audioIdxs))
		}
	}
	return nil, nil, cmaf.ErrFallback{Reason: "unregistered_test_fixture"}
}

func selectFixtureTracks(src *BuiltIndex, videoIdx int, audioIdxs []int) *BuiltIndex {
	cp := *src
	if videoIdx < 0 {
		cp.VideoTrackIdx, cp.VideoTrack, cp.Keyframes = -1, nil, nil
	}
	if src.Container == "mkv" && len(audioIdxs) == 0 {
		return &cp
	}
	want := make(map[int]bool, len(audioIdxs))
	for _, id := range audioIdxs {
		want[id] = true
	}
	var keptAudios []cmaf.MultiAudioTrack
	var keptMP4 []*MP4TrackTable
	var keptMKV []*MKVTrackInfo
	for i, tr := range src.AudioTracks {
		if !want[tr.ContainerTrackIndex] {
			continue
		}
		keptAudios = append(keptAudios, tr)
		if src.MP4 != nil && i < len(src.MP4.Audios) {
			keptMP4 = append(keptMP4, src.MP4.Audios[i])
		}
		if src.MKV != nil && i < len(src.MKV.Audios) {
			keptMKV = append(keptMKV, src.MKV.Audios[i])
		}
	}
	cp.AudioTracks = keptAudios
	if src.MP4 != nil {
		mp4Copy := *src.MP4
		if videoIdx < 0 {
			mp4Copy.Video = nil
		}
		mp4Copy.Audios = keptMP4
		cp.MP4 = &mp4Copy
	}
	if src.MKV != nil {
		mkvCopy := *src.MKV
		if videoIdx < 0 {
			mkvCopy.Video = nil
		}
		mkvCopy.Audios = keptMKV
		cp.MKV = &mkvCopy
	}
	return &cp
}
