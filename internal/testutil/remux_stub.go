package testutil

import (
	"context"
	"encoding/binary"
	"errors"

	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/cmaf/cmaftest"
	"github.com/moooyo/goby/internal/mediaplane"
	"github.com/moooyo/goby/internal/platform/segcache"
	"github.com/moooyo/goby/internal/platform/storage"
)

// StaticAssetResolver serves fixed AssetMeta entries backed by a single storage.Backend.
type StaticAssetResolver struct {
	Assets  map[int64]mediaplane.AssetMeta
	Backend storage.Backend
}

func (r *StaticAssetResolver) ResolveAsset(_ context.Context, assetID int64) (mediaplane.AssetMeta, storage.Backend, error) {
	meta, ok := r.Assets[assetID]
	if !ok {
		return mediaplane.AssetMeta{}, nil, mediaplane.ErrAssetNotFound
	}
	return meta, r.Backend, nil
}

// MakeSampleAVCC builds a minimal valid H.264 AVCDecoderConfigurationRecord for tests.
func MakeSampleAVCC() []byte {
	sps := []byte{0x67, 0x64, 0x00, 0x28, 0xAC, 0xD9, 0x40}
	pps := []byte{0x68, 0xEB, 0xE3, 0xCB, 0x22, 0xC0}
	b := []byte{1, 0x64, 0x00, 0x28, 0xFF, 0xE1}
	b = binary.BigEndian.AppendUint16(b, uint16(len(sps)))
	b = append(b, sps...)
	b = append(b, 1)
	b = binary.BigEndian.AppendUint16(b, uint16(len(pps)))
	b = append(b, pps...)
	return b
}

// StubRemuxEngine provides a lightweight in-memory mediaplane.RemuxEngine for
// pure-Go unit/E2E tests without requiring a compiled Rust worker binary.
type StubRemuxEngine struct {
	idx *mediaplane.RemuxIndex
}

var _ mediaplane.RemuxEngine = (*StubRemuxEngine)(nil)

// NewStubRemuxEngine constructs a StubRemuxEngine with a 2-segment 8s H.264/AAC index.
func NewStubRemuxEngine() *StubRemuxEngine {
	return &StubRemuxEngine{
		idx: &mediaplane.RemuxIndex{
			Container:        "mp4",
			DurationMS:       8000,
			GridMS:           4000,
			VideoStreamIndex: 0,
			VideoTrack: &mediaplane.RemuxVideoTrack{
				StreamIndex: 0,
				Codec:       "h264",
				CMAFMuxable: true,
				Timescale:   1000,
				Width:       1280,
				Height:      720,
				CodecConfig: MakeSampleAVCC(),
			},
			AudioTracks: []mediaplane.RemuxAudioTrack{{
				StreamIndex: 1,
				Codec:       "aac",
				CMAFMuxable: true,
				Timescale:   48000,
				SampleRate:  48000,
				Channels:    2,
				SampleSize:  16,
				Language:    "eng",
				CodecConfig: []byte{0x11, 0x90},
			}},
			Segments: []mediaplane.RemuxSegmentEntry{
				{Index: 0, StartMS: 0, EndMS: 4000, KeyframeTimeMS: 0, StartSample: 0, EndSample: 4},
				{Index: 1, StartMS: 4000, EndMS: 8000, KeyframeTimeMS: 4000, StartSample: 4, EndSample: 8},
			},
		},
	}
}

func (e *StubRemuxEngine) BuildIndex(_ context.Context, _ mediaplane.RemuxInput, _ int64, _ int, _ []int) (*mediaplane.RemuxIndex, error) {
	return e.idx, nil
}

func (e *StubRemuxEngine) BuildInit(_ context.Context, _ mediaplane.RemuxInput, streamIdx int) ([]byte, error) {
	if e.idx.VideoTrack != nil && streamIdx == e.idx.VideoStreamIndex {
		return cmaftest.BuildInitSegment([]cmaf.TrackConfig{*e.idx.VideoTrackConfig()})
	}
	for _, a := range e.idx.AudioTrackMetas() {
		if a.ContainerTrackIndex == streamIdx {
			return cmaftest.BuildInitSegment([]cmaf.TrackConfig{a.Config})
		}
	}
	return nil, errors.New("track not found")
}

func (e *StubRemuxEngine) buildSeg(req mediaplane.RemuxSegmentRequest) ([]byte, mediaplane.RemuxSegmentResult, error) {
	durMS := max(int64(1), req.EndMS-req.StartMS)
	var track cmaf.SegmentTrack
	if e.idx.VideoTrack != nil && req.StreamIndex == e.idx.VideoStreamIndex {
		track = cmaf.SegmentTrack{
			TrackID:             1,
			Codec:               cmaf.CodecH264,
			Timescale:           1000,
			BaseMediaDecodeTime: uint64(max(int64(0), req.StartMS)),
			Samples:             []cmaf.Sample{{Data: []byte{0, 0, 0, 2, 0x65, 0x88}, Duration: uint32(durMS), IsSync: true}},
		}
	} else {
		track = cmaf.SegmentTrack{
			TrackID:             1,
			Codec:               cmaf.CodecAAC,
			Timescale:           48000,
			BaseMediaDecodeTime: uint64(max(int64(0), req.StartMS)) * 48,
			Samples:             []cmaf.Sample{{Data: []byte{0x21, 0x10, 0x04, 0x60}, Duration: uint32(durMS * 48), IsSync: true}},
		}
	}
	seg, err := cmaftest.BuildMediaSegment(max(req.SequenceNumber, uint32(1)), []cmaf.SegmentTrack{track})
	if err != nil {
		return nil, mediaplane.RemuxSegmentResult{}, err
	}
	return seg, mediaplane.RemuxSegmentResult{
		BytesWritten:       int64(len(seg)),
		ArenaOffset:        req.ArenaOffset,
		FragmentCount:      1,
		SampleCount:        1,
		BaseDecodeTime:     track.BaseMediaDecodeTime,
		Timescale:          track.Timescale,
		NextSequenceNumber: max(req.SequenceNumber, uint32(1)) + 1,
	}, nil
}

func (e *StubRemuxEngine) RemuxSegment(_ context.Context, _ mediaplane.RemuxInput, req mediaplane.RemuxSegmentRequest) ([]byte, mediaplane.RemuxSegmentResult, error) {
	return e.buildSeg(req)
}

func (e *StubRemuxEngine) RemuxSegmentToArena(_ context.Context, _ mediaplane.RemuxInput, req mediaplane.RemuxSegmentRequest, arena *segcache.ArenaFile) (mediaplane.RemuxSegmentResult, error) {
	seg, res, err := e.buildSeg(req)
	if err != nil {
		return mediaplane.RemuxSegmentResult{}, err
	}
	if _, err := arena.File().WriteAt(seg, req.ArenaOffset); err != nil {
		return mediaplane.RemuxSegmentResult{}, err
	}
	return res, nil
}

func (e *StubRemuxEngine) RemuxRawAudio(context.Context, mediaplane.RemuxInput, mediaplane.RemuxRawAudioRequest) ([]byte, mediaplane.RemuxRawAudioResult, error) {
	return nil, mediaplane.RemuxRawAudioResult{}, cmaf.ErrUnsupported
}

func (e *StubRemuxEngine) RemuxRawAudioToArena(context.Context, mediaplane.RemuxInput, mediaplane.RemuxRawAudioRequest, *segcache.ArenaFile) (mediaplane.RemuxRawAudioResult, error) {
	return mediaplane.RemuxRawAudioResult{}, cmaf.ErrUnsupported
}

func (e *StubRemuxEngine) ExtractTextSubtitles(context.Context, mediaplane.RemuxInput, int, string, int64, int64) (mediaplane.ExtractTextSubsResult, error) {
	return mediaplane.ExtractTextSubsResult{}, cmaf.ErrUnsupported
}

func (e *StubRemuxEngine) ExtractPGSWindow(context.Context, mediaplane.RemuxInput, int, int64, int64) (mediaplane.ExtractPGSWindowResult, error) {
	return mediaplane.ExtractPGSWindowResult{}, cmaf.ErrUnsupported
}
