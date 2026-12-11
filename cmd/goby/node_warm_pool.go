package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync/atomic"

	"github.com/moooyo/goby/internal/core/compute"
	"github.com/moooyo/goby/internal/kernel/cmaf/stream"
	"github.com/moooyo/goby/internal/kernel/ffmpeg"
	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/kernel/helperwire"
)

func resolveLocalHelperBin(cfg Config, _ ffmpeg.HardwareMatrix) string {
	if cfg.WarmPoolDisabled {
		return ""
	}
	if explicit := strings.TrimSpace(cfg.HelperBin); explicit != "" {
		return explicit
	}
	if found, err := exec.LookPath("goby-gpu-helper"); err == nil {
		return found
	}
	return ""
}

// localWarmPoolRunner implements compute.ProgressiveBackendRunner for single-node
// (and hybrid-local fallback) execution backed by the shared resident Rust
// goby-gpu-helper pool (gpupool.Pool), falling back transparently to
// LocalFFmpegRunner whenever the helper is absent, busy, or declines a pipeline.
type localWarmPoolRunner struct {
	pool     *gpupool.Pool
	fallback compute.ProgressiveBackendRunner
	hw       ffmpeg.HardwareMatrix
	jobSeq   atomic.Uint64
}

var _ compute.ProgressiveBackendRunner = (*localWarmPoolRunner)(nil)

func newLocalWarmPoolRunner(pool *gpupool.Pool, fallback compute.ProgressiveBackendRunner, hw ffmpeg.HardwareMatrix) *localWarmPoolRunner {
	return &localWarmPoolRunner{
		pool:     pool,
		fallback: fallback,
		hw:       hw,
	}
}

func (r *localWarmPoolRunner) RunStream(ctx context.Context, rawReq compute.SegmentRequest, emit func(segIndex int, data []byte) error) error {
	pending := make(map[int][]byte)
	return r.RunStreamProgressive(ctx, rawReq, func(segIndex int, chunk []byte, isFinal bool) error {
		if !isFinal {
			if len(chunk) > 0 {
				pending[segIndex] = append(pending[segIndex], chunk...)
			}
			return nil
		}
		buf, had := pending[segIndex]
		if had {
			delete(pending, segIndex)
			if len(chunk) > 0 {
				buf = append(buf, chunk...)
			}
			return emit(segIndex, buf)
		}
		return emit(segIndex, chunk)
	})
}

func (r *localWarmPoolRunner) RunStreamProgressive(
	ctx context.Context,
	rawReq compute.SegmentRequest,
	emitChunk func(segIndex int, chunk []byte, isFinal bool) error,
) error {
	if r.pool == nil || !r.pool.Enabled() {
		return r.runFallback(ctx, rawReq, emitChunk)
	}

	startSeg := rawReq.SegmentIndex
	if startSeg < 0 {
		startSeg = 0
	}
	gridMS := rawReq.GridDurationMS
	if gridMS <= 0 {
		gridMS = defaultTranscodeGridMS
	}
	useAudioSchedule := rawReq.Mode == compute.ModeAudioCMAF && len(rawReq.SegmentSchedule) > startSeg
	startMS := int64(startSeg) * gridMS
	if useAudioSchedule {
		startMS = rawReq.SegmentSchedule[startSeg].StartMS
	}

	payload, durMS, chunked, ok := r.buildPayload(rawReq, startSeg, startMS, gridMS, useAudioSchedule)
	if !ok || !gpupool.HelperSupportsJob(payload, r.hw, nil) {
		r.pool.RecordFallback()
		return r.runFallback(ctx, rawReq, emitChunk)
	}

	var demuxRC io.ReadCloser
	if rawReq.DemuxWindowReader != nil {
		rc, preRollMS, err := rawReq.DemuxWindowReader(ctx, payload.StartMS, durMS)
		if err != nil {
			return fmt.Errorf("compute: open demux window stream: %w", err)
		}
		demuxRC = rc
		defer demuxRC.Close()
		payload.InputMode = compute.InputModeDemuxStream
		payload.InputURL = ""
		payload.PreRollMS = max(int64(0), preRollMS)
		if rawReq.DemuxInputFormat != "" {
			payload.InputFormat = rawReq.DemuxInputFormat
		}
		if rawReq.DemuxRemapped {
			if payload.Mode == compute.ModeWindowCMAF {
				payload.VideoStreamIndex = 0
				if payload.AudioStreamIndex >= 0 {
					payload.AudioStreamIndex = 1
				}
			} else if payload.Mode == compute.ModeAudioCMAF {
				payload.AudioStreamIndex = 0
			}
		}
	}

	splitOpts := stream.StreamSplitOptions{
		AnchorStartMS: payload.StartMS,
		StartSequence: uint32(startSeg + 1),
	}
	if splitOpts.AnchorStartMS <= 0 && startMS > 0 {
		splitOpts.AnchorStartMS = startMS
	}

	err := r.pool.RunJob(ctx, payload, demuxRC, func(outR io.Reader) (bool, error) {
		if useAudioSchedule {
			aligner := stream.NewAudioScheduleAligner(outR, rawReq.SegmentSchedule[startSeg:], uint32(startSeg+1), splitOpts)
			initSeg, ierr := aligner.ReadInit()
			if ierr != nil {
				if errors.Is(ierr, io.EOF) {
					return false, nil
				}
				return false, ierr
			}
			if err := emitChunk(-1, initSeg, true); err != nil {
				return false, err
			}
			segIdx := startSeg
			for {
				frag, ferr := aligner.NextAlignedFragment()
				if errors.Is(ferr, io.EOF) {
					return false, nil
				}
				if ferr != nil {
					return false, ferr
				}
				if err := emitChunk(segIdx, frag.Bytes, true); err != nil {
					return false, err
				}
				segIdx++
			}
		}

		splitter := stream.NewStreamSplitter(outR, splitOpts)
		initSeg, ierr := splitter.ReadInit()
		if ierr != nil {
			if errors.Is(ierr, io.EOF) {
				return false, nil
			}
			return false, ierr
		}
		if err := emitChunk(-1, initSeg, true); err != nil {
			return false, err
		}
		chunker := stream.NewSegmentChunker(splitter, startSeg, payload.GridDurationMS, chunked)
		for {
			ch, ferr := chunker.NextChunk()
			if errors.Is(ferr, io.EOF) {
				return false, nil
			}
			if ferr != nil {
				return false, ferr
			}
			if err := emitChunk(ch.Index, ch.Data, ch.IsFinal); err != nil {
				return false, err
			}
		}
	})
	if errors.Is(err, gpupool.ErrFallbackRequired) {
		if r.fallback == nil && strings.Contains(err.Error(), "no idle warm helper") {
			return fmt.Errorf("%w: %v", compute.ErrPoolBusy, err)
		}
		return r.runFallback(ctx, rawReq, emitChunk)
	}
	return err
}

func (r *localWarmPoolRunner) runFallback(
	ctx context.Context,
	req compute.SegmentRequest,
	emitChunk func(segIndex int, chunk []byte, isFinal bool) error,
) error {
	if r.fallback == nil {
		return errors.New("local warm pool fallback runner is not configured")
	}
	return r.fallback.RunStreamProgressive(ctx, req, emitChunk)
}

func (r *localWarmPoolRunner) buildPayload(
	req compute.SegmentRequest,
	startSeg int,
	startMS int64,
	gridMS int64,
	useAudioSchedule bool,
) (payload helperwire.JobStartPayload, durMS int64, chunked bool, ok bool) {
	payload = helperwire.JobStartPayload{
		JobID:                   fmt.Sprintf("local-s%d-a%d-g%d-%d", req.SessionID, req.AssetID, startSeg, r.jobSeq.Add(1)),
		StreamKey:               compute.StreamKeyForRequest(req),
		Mode:                    req.Mode,
		VideoStreamIndex:        -1,
		AudioStreamIndex:        -1,
		VAAPIVulkanReverseHWMap: r.hw.Filters.VAAPIVulkanReverseHWMap,
	}

	switch req.Mode {
	case compute.ModeWindowCMAF:
		if req.WindowSpec == nil {
			return helperwire.JobStartPayload{}, 0, false, false
		}
		s := *req.WindowSpec
		if s.GridDurationMS <= 0 {
			s.GridDurationMS = gridMS
		}
		if s.StartMS == 0 && startMS > 0 {
			s.StartMS = startMS
		}
		if chunkMS := ffmpeg.EffectiveChunkDurationMS(s.GridDurationMS, s.ChunkDurationMS); chunkMS > 0 && chunkMS < s.GridDurationMS {
			chunked = true
		}

		hw := r.hw
		if s.Hardware.Backend != "" {
			hw = s.Hardware
		}
		sel := hw.SelectBackend(ffmpeg.BackendRequest{
			SourceCodec:      s.SourceCodec,
			SourceBitDepth:   s.SourceBitDepth,
			SourceChroma:     s.SourceChroma,
			SourceHDR:        s.SourceHDR,
			SourceInterlaced: s.SourceInterlaced,
			PreserveHDR:      s.PreserveHDR,
			TargetCodec:      s.VideoCodec,
			TargetBitDepth:   s.TargetBitDepth,
			BurnSubtitle:     s.BurnSubtitlePath != "" || strings.TrimSpace(s.BurnSubtitleCodec) != "",
		})

		inputMode, inputURL, inputOK := resolveLocalHelperInput(req, s.Input)
		if !inputOK {
			return helperwire.JobStartPayload{}, 0, false, false
		}
		payload.InputMode = inputMode
		payload.InputURL = inputURL
		payload.InputFormat = s.InputFormat
		payload.StartMS = s.StartMS
		payload.PreRollMS = s.PreRollMS
		payload.DurationMS = s.DurationMS
		payload.GridDurationMS = s.GridDurationMS
		payload.ChunkDurationMS = s.ChunkDurationMS
		payload.VideoStreamIndex = s.VideoStreamIndex
		payload.AudioStreamIndex = s.AudioStreamIndex
		payload.VideoCodec = s.VideoCodec
		payload.AudioCodec = s.AudioCodec
		payload.TargetWidth = s.TargetWidth
		payload.TargetHeight = s.TargetHeight
		payload.VideoBitrateBPS = s.VideoBitrateBPS
		payload.TargetBitDepth = s.TargetBitDepth
		payload.AudioChannels = s.AudioChannels
		payload.AudioBitrateBPS = s.AudioBitrateBPS
		payload.AudioSampleRate = s.AudioSampleRate
		payload.SourceCodec = s.SourceCodec
		payload.SourceBitDepth = s.SourceBitDepth
		payload.SourceHDR = s.SourceHDR
		payload.SourceInterlaced = s.SourceInterlaced
		payload.PreserveHDR = s.PreserveHDR
		payload.VAAPIVulkanReverseHWMap = hw.Filters.VAAPIVulkanReverseHWMap
		payload.DecodeBackend = sel.Decode
		payload.FilterBackend = sel.Filter
		payload.BurnSubtitlePath = s.BurnSubtitlePath
		payload.BurnSubtitleCodec = s.BurnSubtitleCodec
		if s.BurnSubtitleStreamIndex >= 0 {
			idx := s.BurnSubtitleStreamIndex
			payload.BurnSubtitleStreamIndex = &idx
		}
		payload.EncodeBackend = sel.Encode
		payload.Threads = s.Threads
		return payload, s.DurationMS, chunked, true

	case compute.ModeAudioCMAF:
		if req.AudioSpec == nil {
			return helperwire.JobStartPayload{}, 0, false, false
		}
		s := *req.AudioSpec
		if s.SegmentDurationMS <= 0 {
			s.SegmentDurationMS = gridMS
		}
		if useAudioSchedule {
			s.StartMS = startMS
		} else if s.StartMS == 0 && startMS > 0 {
			s.StartMS = startMS
		}
		inputMode, inputURL, inputOK := resolveLocalHelperInput(req, s.Input)
		if !inputOK {
			return helperwire.JobStartPayload{}, 0, false, false
		}
		payload.InputMode = inputMode
		payload.InputURL = inputURL
		payload.InputFormat = s.InputFormat
		payload.StartMS = s.StartMS
		payload.PreRollMS = s.PreRollMS
		payload.DurationMS = s.DurationMS
		payload.GridDurationMS = s.SegmentDurationMS
		payload.AudioStreamIndex = s.AudioStreamIndex
		payload.AudioCodec = s.AudioCodec
		payload.AudioChannels = s.Channels
		payload.AudioBitrateBPS = s.BitrateBPS
		payload.AudioSampleRate = s.SampleRate
		payload.DecodeBackend = ffmpeg.BackendSoftware
		payload.FilterBackend = ffmpeg.BackendSoftware
		payload.EncodeBackend = ffmpeg.BackendSoftware
		payload.Threads = s.Threads
		return payload, s.DurationMS, false, true

	default:
		return helperwire.JobStartPayload{}, 0, false, false
	}
}

func resolveLocalHelperInput(req compute.SegmentRequest, specInput string) (mode, url string, ok bool) {
	if req.DemuxWindowReader != nil {
		return compute.InputModeDemuxStream, "", true
	}
	in := strings.TrimSpace(specInput)
	if in == "" || in == "pipe:0" {
		if ru := strings.TrimSpace(req.SourceRangeURL); ru != "" {
			return compute.InputModeRangeURL, ru, true
		}
		return "", "", false
	}
	if strings.HasPrefix(in, "http://") || strings.HasPrefix(in, "https://") {
		return compute.InputModeRangeURL, in, true
	}
	return "local_file", in, true
}
