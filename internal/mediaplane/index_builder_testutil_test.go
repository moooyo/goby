package mediaplane

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/cmaf/cmaftest"
	"github.com/moooyo/goby/internal/platform/segcache"
)

// stubRemuxFixture describes a synthetic media asset handled by stubRemuxEngine
// in pure-Go unit tests without requiring a compiled Linux goby-cpu-worker.
type stubRemuxFixture struct {
	Tag              []byte // unique prefix identifying this fixture when matched via registry
	Index            *RemuxIndex
	BuildIndexErr    error
	RemuxErr         error
	VideoPayloadSize map[int64]int // optional startMS -> synthetic video payload size
	AudioPayloadSize map[int64]int // optional startMS -> synthetic audio payload size
	TextSubs         map[int]map[string][]byte
	PGSWindows       map[int]map[int64][]byte
	SkipOriginRead   bool // when true, BuildIndex/Remux do not read from RangeURL/File
}

var (
	stubFixtureMu  sync.RWMutex
	stubFixtureReg []*stubRemuxFixture
)

func registerStubRemuxFixture(data []byte, f *stubRemuxFixture) {
	if len(data) == 0 || f == nil {
		return
	}
	tagLen := min(len(data), 64)
	tag := append([]byte(nil), data[:tagLen]...)
	f.Tag = tag
	stubFixtureMu.Lock()
	defer stubFixtureMu.Unlock()
	for i, existing := range stubFixtureReg {
		if bytes.Equal(existing.Tag, tag) {
			stubFixtureReg[i] = f
			return
		}
	}
	stubFixtureReg = append(stubFixtureReg, f)
}

func makeStubMediaBytes(prefix string, size int) []byte {
	if size < len(prefix)+8 {
		size = len(prefix) + 8
	}
	out := make([]byte, size)
	copy(out, prefix)
	binary.BigEndian.PutUint64(out[len(prefix):len(prefix)+8], uint64(size))
	for i := len(prefix) + 8; i < size; i++ {
		out[i] = byte((i*31 + 17) & 0xFF)
	}
	return out
}

// stubRemuxEngine implements RemuxEngine for pure-Go unit tests while still
// exercising real local POSIX *os.File FDs, loopback RangeURL HTTP requests,
// BlockReadAheadCache, ArenaFile zero-copy writes, and sendfile delivery.
type stubRemuxEngine struct {
	fixed        *stubRemuxFixture
	onBuildIndex func(ctx context.Context) error
	buildCalls   atomic.Int32
	remuxCalls   atomic.Int32
}

var _ RemuxEngine = (*stubRemuxEngine)(nil)

func newTestRemuxEngine() *stubRemuxEngine {
	return &stubRemuxEngine{}
}

func newFixedStubRemuxEngine(f *stubRemuxFixture) *stubRemuxEngine {
	return &stubRemuxEngine{fixed: f}
}

func readStubInputRange(ctx context.Context, input RemuxInput, off, length int64) ([]byte, error) {
	if length <= 0 {
		return nil, nil
	}
	if input.File != nil {
		buf := make([]byte, length)
		n, err := input.File.ReadAt(buf, off)
		if err != nil && err != io.EOF {
			return nil, err
		}
		return buf[:n], nil
	}
	if input.RangeURL != "" {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, input.RangeURL, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", off, off+length-1))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return nil, err
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusPartialContent && resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("range proxy status %d", resp.StatusCode)
		}
		return io.ReadAll(resp.Body)
	}
	return nil, cmaf.ErrFallback{Reason: "missing_remux_input"}
}

func (e *stubRemuxEngine) resolveFixture(ctx context.Context, input RemuxInput) (*stubRemuxFixture, error) {
	if e.fixed != nil {
		if !e.fixed.SkipOriginRead {
			_, _ = readStubInputRange(ctx, input, 0, 64)
		}
		return e.fixed, nil
	}
	hdr, err := readStubInputRange(ctx, input, 0, 64)
	if err != nil {
		return nil, err
	}
	stubFixtureMu.RLock()
	defer stubFixtureMu.RUnlock()
	for _, f := range stubFixtureReg {
		if len(f.Tag) > 0 && len(hdr) >= len(f.Tag) && bytes.Equal(hdr[:len(f.Tag)], f.Tag) {
			return f, nil
		}
	}
	return nil, cmaf.ErrFallback{Reason: "unregistered_test_fixture"}
}

func (e *stubRemuxEngine) readSegmentOriginRange(ctx context.Context, input RemuxInput, f *stubRemuxFixture, startMS, endMS int64) error {
	if f == nil || f.SkipOriginRead || f.Index == nil {
		return nil
	}
	for i, seg := range f.Index.Segments {
		if seg.StartMS == startMS && seg.EndMS == endMS {
			if seg.ByteOffset > 0 {
				var endOff int64
				if i+1 < len(f.Index.Segments) && f.Index.Segments[i+1].ByteOffset > seg.ByteOffset {
					endOff = f.Index.Segments[i+1].ByteOffset
				} else {
					endOff = seg.ByteOffset + 1024
				}
				readLen := min(endOff-seg.ByteOffset, int64(256<<10))
				if readLen > 0 {
					if _, err := readStubInputRange(ctx, input, seg.ByteOffset, readLen); err != nil {
						return err
					}
				}
			}
			return nil
		}
	}
	return nil
}

func (e *stubRemuxEngine) BuildIndex(ctx context.Context, input RemuxInput, gridMS int64, videoIdx int, audioIdxs []int) (*RemuxIndex, error) {
	e.buildCalls.Add(1)
	if e.onBuildIndex != nil {
		if err := e.onBuildIndex(ctx); err != nil {
			return nil, err
		}
	}
	f, err := e.resolveFixture(ctx, input)
	if err != nil {
		return nil, err
	}
	if f.BuildIndexErr != nil {
		return nil, f.BuildIndexErr
	}
	if f.Index == nil {
		return nil, cmaf.ErrFallback{Reason: "empty_stub_index"}
	}
	cp := *f.Index
	if gridMS > 0 {
		cp.GridMS = gridMS
	}
	if videoIdx < 0 {
		cp.VideoStreamIndex = -1
		cp.VideoTrack = nil
	}
	if len(audioIdxs) > 0 && f.Index.Container != "mkv" {
		want := make(map[int]bool, len(audioIdxs))
		for _, id := range audioIdxs {
			want[id] = true
		}
		var kept []RemuxAudioTrack
		for _, a := range f.Index.AudioTracks {
			if want[a.StreamIndex] {
				kept = append(kept, a)
			}
		}
		cp.AudioTracks = kept
	}
	return &cp, nil
}

func (e *stubRemuxEngine) BuildInit(ctx context.Context, input RemuxInput, streamIdx int) ([]byte, error) {
	f, err := e.resolveFixture(ctx, input)
	if err != nil {
		return nil, err
	}
	if f.Index == nil {
		return nil, cmaf.ErrFallback{Reason: "empty_stub_index"}
	}
	if f.Index.VideoTrack != nil && streamIdx == f.Index.VideoStreamIndex {
		return cmaftest.BuildInitSegment([]cmaf.TrackConfig{*f.Index.VideoTrackConfig()})
	}
	for _, a := range f.Index.AudioTrackMetas() {
		if a.ContainerTrackIndex == streamIdx {
			return cmaftest.BuildInitSegment([]cmaf.TrackConfig{a.Config})
		}
	}
	return nil, ErrTrackNotFound
}

func (e *stubRemuxEngine) buildSegBytes(ctx context.Context, input RemuxInput, req RemuxSegmentRequest) ([]byte, RemuxSegmentResult, error) {
	e.remuxCalls.Add(1)
	f, err := e.resolveFixture(ctx, input)
	if err != nil {
		return nil, RemuxSegmentResult{}, err
	}
	if f.RemuxErr != nil {
		return nil, RemuxSegmentResult{}, f.RemuxErr
	}
	if err := e.readSegmentOriginRange(ctx, input, f, req.StartMS, req.EndMS); err != nil {
		return nil, RemuxSegmentResult{}, err
	}
	durMS := max(int64(1), req.EndMS-req.StartMS)
	seq := max(req.SequenceNumber, uint32(1))

	var track cmaf.SegmentTrack
	if f.Index != nil && f.Index.VideoTrack != nil && req.StreamIndex == f.Index.VideoStreamIndex {
		ts := f.Index.VideoTrack.Timescale
		if ts == 0 {
			ts = 1000
		}
		paySize := 64
		if sz, ok := f.VideoPayloadSize[req.StartMS]; ok && sz > 0 {
			paySize = sz
		}
		payload := make([]byte, max(paySize, 6))
		binary.BigEndian.PutUint32(payload[0:4], uint32(len(payload)-4))
		payload[4] = 0x65
		track = cmaf.SegmentTrack{
			TrackID:             1,
			Codec:               cmaf.Codec(f.Index.VideoTrack.Codec),
			Timescale:           ts,
			BaseMediaDecodeTime: uint64(cmaf.RescaleInt64(max(int64(0), req.StartMS), int64(ts), 1000)),
			Samples: []cmaf.Sample{{
				Data:     payload,
				Duration: uint32(max(int64(1), cmaf.RescaleInt64(durMS, int64(ts), 1000))),
				IsSync:   true,
			}},
		}
	} else {
		ts := uint32(48000)
		codec := cmaf.CodecAAC
		if f.Index != nil {
			for _, a := range f.Index.AudioTracks {
				if a.StreamIndex == req.StreamIndex {
					if a.Timescale > 0 {
						ts = a.Timescale
					}
					if a.Codec != "" {
						codec = cmaf.Codec(a.Codec)
					}
					break
				}
			}
		}
		paySize := 32
		if sz, ok := f.AudioPayloadSize[req.StartMS]; ok && sz > 0 {
			paySize = sz
		}
		payload := bytes.Repeat([]byte{0x21}, paySize)
		track = cmaf.SegmentTrack{
			TrackID:             1,
			Codec:               codec,
			Timescale:           ts,
			BaseMediaDecodeTime: uint64(cmaf.RescaleInt64(max(int64(0), req.StartMS), int64(ts), 1000)),
			Samples: []cmaf.Sample{{
				Data:     payload,
				Duration: uint32(max(int64(1), cmaf.RescaleInt64(durMS, int64(ts), 1000))),
				IsSync:   true,
			}},
		}
	}

	seg, err := cmaftest.BuildMediaSegment(seq, []cmaf.SegmentTrack{track})
	if err != nil {
		return nil, RemuxSegmentResult{}, err
	}
	return seg, RemuxSegmentResult{
		BytesWritten:       int64(len(seg)),
		ArenaOffset:        req.ArenaOffset,
		FragmentCount:      1,
		SampleCount:        len(track.Samples),
		BaseDecodeTime:     track.BaseMediaDecodeTime,
		DurationTicks:      uint64(track.Samples[0].Duration),
		Timescale:          track.Timescale,
		NextSequenceNumber: seq + 1,
	}, nil
}

func (e *stubRemuxEngine) RemuxSegment(ctx context.Context, input RemuxInput, req RemuxSegmentRequest) ([]byte, RemuxSegmentResult, error) {
	return e.buildSegBytes(ctx, input, req)
}

func (e *stubRemuxEngine) RemuxSegmentToArena(ctx context.Context, input RemuxInput, req RemuxSegmentRequest, arena *segcache.ArenaFile) (RemuxSegmentResult, error) {
	seg, res, err := e.buildSegBytes(ctx, input, req)
	if err != nil {
		return RemuxSegmentResult{}, err
	}
	if _, err := arena.File().WriteAt(seg, req.ArenaOffset); err != nil {
		return RemuxSegmentResult{}, err
	}
	return res, nil
}

func (e *stubRemuxEngine) buildRawAudioBytes(ctx context.Context, input RemuxInput, req RemuxRawAudioRequest) ([]byte, RemuxRawAudioResult, error) {
	e.remuxCalls.Add(1)
	f, err := e.resolveFixture(ctx, input)
	if err != nil {
		return nil, RemuxRawAudioResult{}, err
	}
	if f.RemuxErr != nil {
		return nil, RemuxRawAudioResult{}, f.RemuxErr
	}
	if err := e.readSegmentOriginRange(ctx, input, f, req.StartMS, req.EndMS); err != nil {
		return nil, RemuxRawAudioResult{}, err
	}
	cid := cmaf.RawAudioCodecAC3
	ch := uint16(6)
	sr := uint32(48000)
	if f.Index != nil {
		for _, a := range f.Index.AudioTracks {
			if a.StreamIndex == req.StreamIndex {
				if a.RawAudioCodecID != cmaf.RawAudioCodecUnknown {
					cid = a.RawAudioCodecID
				} else {
					cid = cmaf.RawAudioCodecIDFromCodec(cmaf.Codec(a.Codec), a.CodecID)
				}
				if a.Channels > 0 {
					ch = a.Channels
				}
				if a.SampleRate > 0 {
					sr = a.SampleRate
				}
				break
			}
		}
	}
	paySize := 64
	if sz, ok := f.AudioPayloadSize[req.StartMS]; ok && sz > 0 {
		paySize = sz
	}
	gbra := cmaftest.MarshalRawAudioSegment(cmaf.RawAudioSegment{
		Version:        cmaf.RawAudioFormatVersion,
		CodecID:        cid,
		Channels:       ch,
		SampleRate:     sr,
		Timescale:      sr,
		BaseDecodeTime: uint64(max(int64(0), req.StartMS)) * uint64(sr) / 1000,
		Packets:        []cmaf.RawAudioPacket{{Duration: 1536, Data: bytes.Repeat([]byte{0x0B, 0x77}, max(1, paySize/2))}},
	})
	return gbra, RemuxRawAudioResult{
		BytesWritten:   int64(len(gbra)),
		ArenaOffset:    req.ArenaOffset,
		PacketCount:    1,
		BaseDecodeTime: uint64(max(int64(0), req.StartMS)) * uint64(sr) / 1000,
		Timescale:      sr,
		CodecID:        cid,
	}, nil
}

func (e *stubRemuxEngine) RemuxRawAudio(ctx context.Context, input RemuxInput, req RemuxRawAudioRequest) ([]byte, RemuxRawAudioResult, error) {
	return e.buildRawAudioBytes(ctx, input, req)
}

func (e *stubRemuxEngine) RemuxRawAudioToArena(ctx context.Context, input RemuxInput, req RemuxRawAudioRequest, arena *segcache.ArenaFile) (RemuxRawAudioResult, error) {
	gbra, res, err := e.buildRawAudioBytes(ctx, input, req)
	if err != nil {
		return RemuxRawAudioResult{}, err
	}
	if _, err := arena.File().WriteAt(gbra, req.ArenaOffset); err != nil {
		return RemuxRawAudioResult{}, err
	}
	return res, nil
}

func (e *stubRemuxEngine) ExtractTextSubtitles(ctx context.Context, input RemuxInput, streamIdx int, format string, _, _ int64) (ExtractTextSubsResult, error) {
	f, err := e.resolveFixture(ctx, input)
	if err != nil {
		return ExtractTextSubsResult{}, err
	}
	if len(f.Index.Segments) > 0 {
		_ = e.readSegmentOriginRange(ctx, input, f, f.Index.Segments[0].StartMS, f.Index.Segments[0].EndMS)
	}
	if m := f.TextSubs[streamIdx]; m != nil {
		if data, ok := m[format]; ok {
			return ExtractTextSubsResult{
				Data:         append([]byte(nil), data...),
				BytesWritten: int64(len(data)),
				Format:       format,
				CueCount:     1,
			}, nil
		}
	}
	return ExtractTextSubsResult{}, cmaf.ErrFallback{Reason: "subtitle_track_not_found"}
}

func (e *stubRemuxEngine) ExtractPGSWindow(ctx context.Context, input RemuxInput, streamIdx int, startMS, _ int64) (ExtractPGSWindowResult, error) {
	f, err := e.resolveFixture(ctx, input)
	if err != nil {
		return ExtractPGSWindowResult{}, err
	}
	if m := f.PGSWindows[streamIdx]; m != nil {
		if data, ok := m[startMS]; ok {
			return ExtractPGSWindowResult{
				Data:         append([]byte(nil), data...),
				BytesWritten: int64(len(data)),
				PacketCount:  1,
			}, nil
		}
		return ExtractPGSWindowResult{}, nil
	}
	return ExtractPGSWindowResult{}, cmaf.ErrFallback{Reason: "pgs_track_not_found"}
}

// buildStandardMP4StubFixture creates a registered synthetic MP4 byte slice and
// matching stubRemuxFixture with numGOPs keyframe-aligned 4s segments.
func buildStandardMP4StubFixture(tag string, numGOPs int, videoPayloadBytes, audioPayloadBytes int) ([]byte, *stubRemuxFixture) {
	if numGOPs <= 0 {
		numGOPs = 2
	}
	segStride := int64(max(videoPayloadBytes+audioPayloadBytes, 4096))
	totalSize := int(4096 + int64(numGOPs)*segStride)
	data := makeStubMediaBytes("STUB-MP4-"+tag+"-"+strconv.Itoa(numGOPs)+"-", totalSize)

	segs := make([]RemuxSegmentEntry, numGOPs)
	kfs := make([]RemuxKeyframe, numGOPs)
	vSizes := make(map[int64]int, numGOPs)
	aSizes := make(map[int64]int, numGOPs)
	for i := 0; i < numGOPs; i++ {
		startMS := int64(i) * 4000
		endMS := int64(i+1) * 4000
		off := 4096 + int64(i)*segStride
		segs[i] = RemuxSegmentEntry{
			Index:          i,
			StartMS:        startMS,
			EndMS:          endMS,
			KeyframeTimeMS: startMS,
			StartSample:    i * 4,
			EndSample:      (i + 1) * 4,
			ByteOffset:     off,
		}
		kfs[i] = RemuxKeyframe{
			SampleIndex: i * 4,
			PTS:         startMS,
			DTS:         startMS,
			TimeMS:      startMS,
			Offset:      off,
		}
		if videoPayloadBytes > 0 {
			vSizes[startMS] = videoPayloadBytes
		}
		if audioPayloadBytes > 0 {
			aSizes[startMS] = audioPayloadBytes
		}
	}

	avcc := []byte{
		0x01, 0x64, 0x00, 0x28, 0xFF, 0xE1, 0x00, 0x07,
		0x67, 0x64, 0x00, 0x28, 0xAC, 0xD9, 0x40,
		0x01, 0x00, 0x06, 0x68, 0xEB, 0xE3, 0xCB, 0x22, 0xC0,
	}
	f := &stubRemuxFixture{
		Index: &RemuxIndex{
			Container:        "mp4",
			DurationMS:       int64(numGOPs) * 4000,
			GridMS:           4000,
			VideoStreamIndex: 0,
			VideoTrack: &RemuxVideoTrack{
				StreamIndex: 0,
				Codec:       "h264",
				CMAFMuxable: true,
				Timescale:   1000,
				Width:       1280,
				Height:      720,
				CodecConfig: avcc,
			},
			AudioTracks: []RemuxAudioTrack{{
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
			Keyframes: kfs,
			Segments:  segs,
		},
		VideoPayloadSize: vSizes,
		AudioPayloadSize: aSizes,
	}
	registerStubRemuxFixture(data, f)
	return data, f
}
