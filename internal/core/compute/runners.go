package compute

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/moooyo/goby/internal/kernel/cmaf/stream"
	"github.com/moooyo/goby/internal/kernel/ffmpeg"
	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/kernel/reqid"
	"github.com/moooyo/goby/internal/kernel/workerwire"
)

const (
	// HeaderJobSpec carries the JSON-encoded workerwire.WindowJobHeader on remote worker requests.
	HeaderJobSpec = "X-Goby-Job-Spec"

	// RemoteWorkerWindowPath is the HTTP path for streaming window transcodes on goby-worker.
	RemoteWorkerWindowPath = "/worker/v1/transcode/window"

	// InputModeDemuxStream streams a Demux-at-Edge container chunk in the HTTP request body.
	InputModeDemuxStream = "demux_stream"
	// InputModeRangeURL supplies a scoped read-only HTTP Range URL for exotic containers.
	InputModeRangeURL = "range_url"

	// DefaultRemoteBatchSegments is the default short-batch length (16s at 4s grid)
	// dispatched to stateless remote workers so GPU encode slots are released
	// immediately after each batch completes rather than held across client pauses.
	DefaultRemoteBatchSegments = 4

	maxStderrCaptureBytes            = 64 << 10
	defaultRemoteCallerID            = "goby-node"
	defaultMaxRemoteFailoverAttempts = 3
)

type remoteUnreachableError struct {
	err error
}

func (e remoteUnreachableError) Error() string           { return e.err.Error() }
func (e remoteUnreachableError) Unwrap() error           { return e.err }
func (e remoteUnreachableError) WorkerUnreachable() bool { return true }

func isRemoteUnreachableError(err error) bool {
	var ue interface{ WorkerUnreachable() bool }
	return errors.As(err, &ue) && ue.WorkerUnreachable()
}

// LocalFFmpegRunner executes FFmpeg directly via exec.CommandContext (zero shell
// wrappers) using kernel/ffmpeg argv builders and splits stdout fragmented MP4
// into immutable CMAF init and media segments via kernel/cmaf/stream.StreamSplitter.
type LocalFFmpegRunner struct {
	FFmpegBin    string
	Hardware     ffmpeg.HardwareMatrix
	SplitterOpts stream.StreamSplitOptions
	ExtraEnv     []string
}

var (
	_ ProgressiveBackendRunner = (*LocalFFmpegRunner)(nil)
	_ ProgressiveBackendRunner = (*RemoteWorkerRunner)(nil)
	_ ProgressiveBackendRunner = (*HybridRunner)(nil)
	_ BatchRunner              = (*RemoteWorkerRunner)(nil)
)

// assembleChunkEmitter adapts a whole-segment emit callback to a progressive
// chunk emitter by buffering partial chunks per segIndex until isFinal is true.
func assembleChunkEmitter(emit func(segIndex int, data []byte) error) func(segIndex int, chunk []byte, isFinal bool) error {
	pending := make(map[int][]byte)
	return func(segIndex int, chunk []byte, isFinal bool) error {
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
	}
}

// RunStream executes one continuous local FFmpeg transcode stream and emits
// init.mp4 (index -1) followed by complete media segments starting at startSeg.
func (r *LocalFFmpegRunner) RunStream(ctx context.Context, rawReq SegmentRequest, emit func(segIndex int, data []byte) error) error {
	return r.RunStreamProgressive(ctx, rawReq, assembleChunkEmitter(emit))
}

// RunStreamProgressive executes one continuous local FFmpeg transcode stream,
// emitting init.mp4 (index -1) followed by progressive moof+mdat chunks grouped
// onto the deterministic GridDurationMS segment boundaries.
func (r *LocalFFmpegRunner) RunStreamProgressive(ctx context.Context, rawReq SegmentRequest, emitChunk func(segIndex int, chunk []byte, isFinal bool) error) error {
	req, err := rawReq.normalized()
	if err != nil {
		return err
	}

	startSeg := req.SegmentIndex
	if startSeg < 0 {
		startSeg = 0
	}
	useAudioSchedule := req.Mode == ModeAudioCMAF && len(req.SegmentSchedule) > startSeg
	startMS := int64(startSeg) * req.GridDurationMS
	if useAudioSchedule {
		startMS = req.SegmentSchedule[startSeg].StartMS
	}

	var (
		args            []string
		demuxRC         io.ReadCloser
		ephemeralSubTmp string
		gridMS          = req.GridDurationMS
		chunked         bool
	)
	defer func() {
		if ephemeralSubTmp != "" {
			_ = os.Remove(ephemeralSubTmp)
		}
	}()

	switch req.Mode {
	case ModeWindowCMAF:
		if req.WindowSpec == nil {
			return fmt.Errorf("%w: window_spec is required for %s", ErrUnsupportedInput, ModeWindowCMAF)
		}
		spec := *req.WindowSpec
		if spec.BurnSubtitlePath == "" && len(spec.BurnSubtitleData) > 0 {
			tmpPath, mErr := writeEphemeralBurnSubtitle(spec.BurnSubtitleData, spec.BurnSubtitleExt)
			if mErr != nil {
				return fmt.Errorf("compute: materialize inline burn subtitle: %w", mErr)
			}
			ephemeralSubTmp = tmpPath
			spec.BurnSubtitlePath = tmpPath
		}
		if spec.GridDurationMS <= 0 {
			spec.GridDurationMS = req.GridDurationMS
		}
		gridMS = spec.GridDurationMS
		if chunkMS := ffmpeg.EffectiveChunkDurationMS(spec.GridDurationMS, spec.ChunkDurationMS); chunkMS > 0 && chunkMS < spec.GridDurationMS {
			chunked = true
		}
		if spec.StartMS == 0 && startMS > 0 {
			spec.StartMS = startMS
		} else if spec.StartMS > 0 {
			startMS = spec.StartMS
		}
		if spec.Hardware.Backend == "" && r.Hardware.Backend != "" {
			spec.Hardware = r.Hardware
		}
		if req.DemuxWindowReader != nil {
			rc, preRollMS, derr := req.DemuxWindowReader(ctx, spec.StartMS, spec.DurationMS)
			if derr != nil {
				return fmt.Errorf("compute: open demux window stream: %w", derr)
			}
			demuxRC = rc
			spec.Input = "pipe:0"
			spec.PreRollMS = max(int64(0), preRollMS)
			if req.DemuxInputFormat != "" {
				spec.InputFormat = req.DemuxInputFormat
			}
			if req.DemuxRemapped {
				spec.VideoStreamIndex = 0
				if spec.AudioStreamIndex >= 0 {
					spec.AudioStreamIndex = 1
				}
			}
		}
		args, err = ffmpeg.BuildWindowCMAFArgs(spec)
		if err != nil {
			if demuxRC != nil {
				_ = demuxRC.Close()
			}
			return fmt.Errorf("%w: %v", ErrUnsupportedInput, err)
		}

	case ModeAudioCMAF:
		if req.AudioSpec == nil {
			return fmt.Errorf("%w: audio_spec is required for %s", ErrUnsupportedInput, ModeAudioCMAF)
		}
		spec := *req.AudioSpec
		if spec.SegmentDurationMS <= 0 {
			spec.SegmentDurationMS = req.GridDurationMS
		}
		if useAudioSchedule {
			spec.StartMS = startMS
		} else if spec.StartMS == 0 && startMS > 0 {
			spec.StartMS = startMS
		} else if spec.StartMS > 0 {
			startMS = spec.StartMS
		}
		if req.DemuxWindowReader != nil {
			rc, preRollMS, derr := req.DemuxWindowReader(ctx, spec.StartMS, spec.DurationMS)
			if derr != nil {
				return fmt.Errorf("compute: open demux audio stream: %w", derr)
			}
			demuxRC = rc
			spec.Input = "pipe:0"
			spec.PreRollMS = max(int64(0), preRollMS)
			if req.DemuxInputFormat != "" {
				spec.InputFormat = req.DemuxInputFormat
			}
			if req.DemuxRemapped {
				spec.AudioStreamIndex = 0
			}
		}
		args, err = ffmpeg.BuildAudioCMAFArgs(spec)
		if err != nil {
			if demuxRC != nil {
				_ = demuxRC.Close()
			}
			return fmt.Errorf("%w: %v", ErrUnsupportedInput, err)
		}

	default:
		return fmt.Errorf("%w: unsupported mode %q", ErrUnsupportedInput, req.Mode)
	}

	if demuxRC != nil {
		defer demuxRC.Close()
	}

	bin := strings.TrimSpace(r.FFmpegBin)
	if bin == "" {
		bin = "ffmpeg"
	}

	cmdCtx, cmdCancel := context.WithCancel(ctx)
	defer cmdCancel()

	cmd := exec.CommandContext(cmdCtx, bin, args...)
	if len(r.ExtraEnv) > 0 {
		cmd.Env = gpupool.MergeEnv(os.Environ(), r.ExtraEnv)
	}
	if demuxRC != nil {
		cmd.Stdin = demuxRC
	}

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("compute: ffmpeg stdout pipe: %w", err)
	}
	stderrBuf := newBoundedBuffer(maxStderrCaptureBytes)
	cmd.Stderr = stderrBuf

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("compute: start %s: %w", bin, err)
	}

	splitOpts := r.SplitterOpts
	if splitOpts.AnchorStartMS <= 0 && startMS > 0 {
		splitOpts.AnchorStartMS = startMS
	}
	if splitOpts.StartSequence == 0 {
		splitOpts.StartSequence = uint32(startSeg + 1)
	}

	var streamErr error
	if useAudioSchedule {
		aligner := stream.NewAudioScheduleAligner(stdout, req.SegmentSchedule[startSeg:], uint32(startSeg+1), splitOpts)
		initSeg, ierr := aligner.ReadInit()
		if ierr != nil {
			if !errors.Is(ierr, io.EOF) {
				streamErr = ierr
			}
		} else if err := emitChunk(-1, initSeg, true); err != nil {
			streamErr = err
		} else {
			segIdx := startSeg
			for {
				frag, ferr := aligner.NextAlignedFragment()
				if errors.Is(ferr, io.EOF) {
					break
				}
				if ferr != nil {
					streamErr = ferr
					break
				}
				if err := emitChunk(segIdx, frag.Bytes, true); err != nil {
					streamErr = err
					break
				}
				segIdx++
			}
		}
	} else {
		splitter := stream.NewStreamSplitter(stdout, splitOpts)
		initSeg, ierr := splitter.ReadInit()
		if ierr != nil {
			if !errors.Is(ierr, io.EOF) {
				streamErr = ierr
			}
		} else if err := emitChunk(-1, initSeg, true); err != nil {
			streamErr = err
		} else {
			chunker := stream.NewSegmentChunker(splitter, startSeg, gridMS, chunked)
			for {
				ch, ferr := chunker.NextChunk()
				if errors.Is(ferr, io.EOF) {
					break
				}
				if ferr != nil {
					streamErr = ferr
					break
				}
				if err := emitChunk(ch.Index, ch.Data, ch.IsFinal); err != nil {
					streamErr = err
					break
				}
			}
		}
	}

	if streamErr != nil {
		cmdCancel()
		_ = stdout.Close()
		_ = cmd.Wait()
		return streamErr
	}

	waitErr := cmd.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if waitErr != nil {
		detail := strings.TrimSpace(stderrBuf.String())
		if detail != "" {
			return fmt.Errorf("compute: ffmpeg exited: %w: %s", waitErr, detail)
		}
		return fmt.Errorf("compute: ffmpeg exited: %w", waitErr)
	}
	return nil
}

// RemoteWorkerRunner dispatches short-batch CMAF transcode jobs to healthy
// stateless goby-worker nodes selected from WorkerRegistry over mutual HMAC-SHA256
// authenticated HTTP streaming with worker-owned slot admission and ranked failover.
type RemoteWorkerRunner struct {
	Registry         *WorkerRegistry
	Auth             *workerwire.Authenticator
	CallerID         string
	Client           *http.Client
	BatchSegments    int           // short-batch size per dispatch; defaults to DefaultRemoteBatchSegments (4)
	WindowSegments   int           // optional fallback when BatchSegments == 0
	RequireHardware  bool
	MaxAttempts      int           // max candidate HTTP dispatch attempts; defaults to 3
	UnhealthyBackoff time.Duration // local backoff duration on transport/5xx error; defaults to 15s
	BusyBackoff      time.Duration // short local cooldown on 503 slots_busy; defaults to 500ms
	Now              func() time.Time

	jobSeq atomic.Uint64
}

// BatchSize returns the short-batch segment count produced per remote worker
// dispatch (defaulting to DefaultRemoteBatchSegments = 4).
func (r *RemoteWorkerRunner) BatchSize() int {
	if r == nil {
		return 0
	}
	if r.BatchSegments > 0 {
		return r.BatchSegments
	}
	if r.WindowSegments > 0 {
		return r.WindowSegments
	}
	return DefaultRemoteBatchSegments
}

func (r *RemoteWorkerRunner) unhealthyBackoff() time.Duration {
	if r.UnhealthyBackoff > 0 {
		return r.UnhealthyBackoff
	}
	return defaultWorkerUnhealthyTTL
}

func (r *RemoteWorkerRunner) busyBackoff() time.Duration {
	if r.BusyBackoff > 0 {
		return r.BusyBackoff
	}
	return defaultWorkerBusyTTL
}

// JobSpecDigestHex computes the SHA-256 hex digest of the raw X-Goby-Job-Spec
// JSON payload used as bodyHashHex in mutual HMAC-SHA256 workerwire signatures.
func JobSpecDigestHex(specJSON []byte) string {
	sum := sha256.Sum256(specJSON)
	return hex.EncodeToString(sum[:])
}

// RunStream selects ranked matching remote workers and emits complete CMAF
// segments by delegating to RunStreamProgressive.
func (r *RemoteWorkerRunner) RunStream(ctx context.Context, rawReq SegmentRequest, emit func(segIndex int, data []byte) error) error {
	return r.RunStreamProgressive(ctx, rawReq, assembleChunkEmitter(emit))
}

// RunStreamProgressive selects ranked matching remote workers, streams either a
// Demux-at-Edge chunk (demux_stream) or a scoped fallback Range URL (range_url)
// to POST <advertise_url>/worker/v1/transcode/window where the worker itself
// enforces encode-slot admission with zero database writes, forwards each
// progressive SegmentFrame chunk immediately, and seamlessly fails over across
// candidates on HTTP 503/5xx or transport errors before any frame is emitted.
func (r *RemoteWorkerRunner) RunStreamProgressive(ctx context.Context, rawReq SegmentRequest, emitChunk func(segIndex int, chunk []byte, isFinal bool) error) error {
	if r.Registry == nil {
		return errors.New("compute: worker registry is required")
	}
	if r.Auth == nil {
		return errors.New("compute: workerwire authenticator is required")
	}

	req, err := rawReq.normalized()
	if err != nil {
		return err
	}
	if req.DemuxWindowReader == nil && strings.TrimSpace(req.SourceRangeURL) == "" {
		return fmt.Errorf("%w: remote worker requires DemuxWindowReader or SourceRangeURL", ErrUnsupportedInput)
	}

	startSeg := req.SegmentIndex
	if startSeg < 0 {
		startSeg = 0
	}
	useAudioSchedule := req.Mode == ModeAudioCMAF && len(req.SegmentSchedule) > startSeg
	startMS := int64(startSeg) * req.GridDurationMS
	if useAudioSchedule {
		startMS = req.SegmentSchedule[startSeg].StartMS
	}

	capReq := CapabilityRequirement{
		RequireHardware: r.RequireHardware,
	}
	if req.Mode == ModeWindowCMAF {
		if req.WindowSpec == nil {
			return fmt.Errorf("%w: window_spec is required for %s", ErrUnsupportedInput, ModeWindowCMAF)
		}
		if req.WindowSpec.StartMS > 0 {
			startMS = req.WindowSpec.StartMS
		}
		if req.WindowSpec.BurnSubtitlePath != "" && len(req.WindowSpec.BurnSubtitleData) == 0 {
			return fmt.Errorf("%w: local-only burn subtitle path cannot be dispatched to remote worker", ErrUnsupportedInput)
		}
		capReq.SourceCodec = req.WindowSpec.SourceCodec
		capReq.SourceBitDepth = req.WindowSpec.SourceBitDepth
		capReq.SourceChroma = req.WindowSpec.SourceChroma
		capReq.SourceHDR = req.WindowSpec.SourceHDR
		capReq.SourceInterlaced = req.WindowSpec.SourceInterlaced
		capReq.PreserveHDR = req.WindowSpec.PreserveHDR
		capReq.TargetCodec = req.WindowSpec.VideoCodec
		capReq.TargetBitDepth = req.WindowSpec.TargetBitDepth
		capReq.BurnSubtitle = req.WindowSpec.BurnSubtitlePath != "" || len(req.WindowSpec.BurnSubtitleData) > 0 || req.WindowSpec.BurnSubtitleCodec != ""
	} else if req.AudioSpec == nil {
		return fmt.Errorf("%w: audio_spec is required for %s", ErrUnsupportedInput, ModeAudioCMAF)
	} else if !useAudioSchedule && req.AudioSpec.StartMS > 0 {
		startMS = req.AudioSpec.StartMS
	}

	candidates, err := r.Registry.SelectCandidates(ctx, capReq)
	if err != nil {
		return err
	}

	windowSegs := r.BatchSize()
	setActiveBatchSize(ctx, windowSegs)
	windowMS := int64(windowSegs) * req.GridDurationMS
	if useAudioSchedule {
		endIdx := min(len(req.SegmentSchedule), startSeg+windowSegs+2)
		if schedWinMS := req.SegmentSchedule[endIdx-1].EndMS - startMS; schedWinMS > windowMS {
			windowMS = schedWinMS
		}
	}

	maxAttempts := r.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = defaultMaxRemoteFailoverAttempts
	}

	var (
		attempts int
		sawBusy  bool
		lastErr  error
	)

	for _, worker := range candidates {
		if attempts >= maxAttempts {
			break
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}

		attempts++
		emittedAny, retryable, attemptErr := r.runCandidateStream(
			ctx, req, worker, startSeg, startMS, useAudioSchedule, windowSegs, windowMS, emitChunk,
		)
		if attemptErr == nil {
			return nil
		}
		if emittedAny {
			return attemptErr
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !retryable {
			return attemptErr
		}
		if errors.Is(attemptErr, ErrPoolBusy) {
			sawBusy = true
		} else if !errors.Is(attemptErr, ErrNoMatchingWorker) {
			lastErr = attemptErr
		}
	}

	if lastErr != nil {
		return lastErr
	}
	if sawBusy {
		return ErrPoolBusy
	}
	return ErrNoMatchingWorker
}

func (r *RemoteWorkerRunner) runCandidateStream(
	ctx context.Context,
	req SegmentRequest,
	worker WorkerRecord,
	startSeg int,
	startMS int64,
	useAudioSchedule bool,
	windowSegs int,
	windowMS int64,
	emitChunk func(segIndex int, chunk []byte, isFinal bool) error,
) (emittedAny bool, retryable bool, err error) {
	jobHdr := workerwire.WindowJobHeader{
		JobID:          fmt.Sprintf("s%d-a%d-g%d-%d", req.SessionID, req.AssetID, startSeg, r.jobSeq.Add(1)),
		StreamKey:      StreamKeyForRequest(req),
		Mode:           req.Mode,
		StartSegment:   startSeg,
		WindowSegments: windowSegs,
	}
	if useAudioSchedule {
		endIdx := min(len(req.SegmentSchedule), startSeg+windowSegs+2)
		sched := make([]workerwire.SegmentWindow, 0, endIdx-startSeg)
		for _, seg := range req.SegmentSchedule[startSeg:endIdx] {
			sched = append(sched, workerwire.SegmentWindow{
				StartMS: seg.StartMS,
				EndMS:   seg.EndMS,
			})
		}
		jobHdr.SegmentSchedule = sched
	}

	var (
		body           io.ReadCloser
		contentType    string
		demuxPreRollMS int64
	)

	if req.DemuxWindowReader != nil {
		rc, preRollMS, derr := req.DemuxWindowReader(ctx, startMS, windowMS)
		if derr != nil {
			return false, false, fmt.Errorf("compute: open demux window stream: %w", derr)
		}
		defer rc.Close()
		body = rc
		demuxPreRollMS = max(int64(0), preRollMS)
		jobHdr.InputMode = InputModeDemuxStream
		jobHdr.DemuxInputFormat = req.DemuxInputFormat
		contentType = "application/octet-stream"
	} else {
		jobHdr.InputMode = InputModeRangeURL
		jobHdr.SourceRangeURL = strings.TrimSpace(req.SourceRangeURL)
		contentType = "application/json"
	}

	var burnSubPreamble []byte
	if req.Mode == ModeWindowCMAF {
		spec := *req.WindowSpec
		if len(spec.BurnSubtitleData) > 0 {
			// Never leak node-local temp paths to stateless remote workers and
			// carry inline subtitle bytes in a length-prefixed body preamble so
			// X-Goby-Job-Spec stays well below the 64 KiB HTTP header cap.
			spec.BurnSubtitlePath = ""
			preamble, pErr := workerwire.EncodeBurnSubtitlePreamble(spec.BurnSubtitleData)
			if pErr != nil {
				return false, false, fmt.Errorf("compute: encode burn subtitle preamble: %w", pErr)
			}
			burnSubPreamble = preamble
			jobHdr.BurnSubtitleInBody = true
			jobHdr.BurnSubtitleSHA256 = JobSpecDigestHex(spec.BurnSubtitleData)
			spec.BurnSubtitleData = nil
		}
		if spec.GridDurationMS <= 0 {
			spec.GridDurationMS = req.GridDurationMS
		}
		if spec.StartMS == 0 && startMS > 0 {
			spec.StartMS = startMS
		}
		if jobHdr.InputMode == InputModeDemuxStream {
			spec.Input = "pipe:0"
			spec.PreRollMS = demuxPreRollMS
			if req.DemuxInputFormat != "" {
				spec.InputFormat = req.DemuxInputFormat
			}
			if req.DemuxRemapped {
				spec.VideoStreamIndex = 0
				if spec.AudioStreamIndex >= 0 {
					spec.AudioStreamIndex = 1
				}
			}
		} else if spec.Input == "" {
			spec.Input = jobHdr.SourceRangeURL
		}
		jobHdr.WindowSpec = &spec
	} else {
		spec := *req.AudioSpec
		if spec.SegmentDurationMS <= 0 {
			spec.SegmentDurationMS = req.GridDurationMS
		}
		if useAudioSchedule {
			spec.StartMS = startMS
		} else if spec.StartMS == 0 && startMS > 0 {
			spec.StartMS = startMS
		}
		if jobHdr.InputMode == InputModeDemuxStream {
			spec.Input = "pipe:0"
			spec.PreRollMS = demuxPreRollMS
			if req.DemuxInputFormat != "" {
				spec.InputFormat = req.DemuxInputFormat
			}
			if req.DemuxRemapped {
				spec.AudioStreamIndex = 0
			}
		} else if spec.Input == "" {
			spec.Input = jobHdr.SourceRangeURL
		}
		jobHdr.AudioSpec = &spec
	}

	specJSON, mErr := json.Marshal(jobHdr)
	if mErr != nil {
		return false, false, fmt.Errorf("compute: marshal remote job header: %w", mErr)
	}

	endpoint := strings.TrimRight(worker.AdvertiseURL, "/") + RemoteWorkerWindowPath
	var reqBody io.Reader
	switch {
	case len(burnSubPreamble) > 0 && body != nil:
		reqBody = io.MultiReader(bytes.NewReader(burnSubPreamble), body)
		contentType = "application/octet-stream"
	case len(burnSubPreamble) > 0:
		reqBody = bytes.NewReader(burnSubPreamble)
		contentType = "application/octet-stream"
	case body != nil:
		reqBody = body
	}
	httpReq, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, reqBody)
	if reqErr != nil {
		return false, false, fmt.Errorf("compute: build remote worker request: %w", reqErr)
	}
	httpReq.Header.Set("Content-Type", contentType)
	httpReq.Header.Set(HeaderJobSpec, string(specJSON))
	reqid.InjectHTTP(ctx, httpReq.Header)

	callerID := strings.TrimSpace(r.CallerID)
	if callerID == "" {
		callerID = defaultRemoteCallerID
	}
	now := time.Now().UTC()
	if r.Now != nil {
		now = r.Now()
	}
	if signErr := r.Auth.SignRequest(httpReq, callerID, JobSpecDigestHex(specJSON), now); signErr != nil {
		return false, false, fmt.Errorf("compute: sign remote worker request: %w", signErr)
	}

	client := r.Client
	if client == nil {
		client = http.DefaultClient
	}
	resp, doErr := client.Do(httpReq)
	if doErr != nil {
		if ctx.Err() != nil {
			return false, false, ctx.Err()
		}
		r.Registry.MarkWorkerUnhealthy(worker.WorkerID, r.unhealthyBackoff())
		return false, true, remoteUnreachableError{
			err: fmt.Errorf("compute: remote worker %q request failed: %w", worker.WorkerID, doErr),
		}
	}
	defer resp.Body.Close()

	if rawFree := strings.TrimSpace(resp.Header.Get(workerwire.HeaderWorkerFreeSlots)); rawFree != "" {
		if freeSlots, parseErr := strconv.Atoi(rawFree); parseErr == nil && freeSlots >= 0 {
			r.Registry.ObserveWorkerFreeSlots(worker.WorkerID, freeSlots)
		}
	}

	switch {
	case resp.StatusCode == http.StatusOK:
	case resp.StatusCode == http.StatusServiceUnavailable || resp.StatusCode == http.StatusTooManyRequests:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		reason := strings.ToLower(strings.TrimSpace(resp.Header.Get(workerwire.HeaderWorkerReason)))
		if reason == workerwire.WorkerReasonDraining {
			r.Registry.MarkWorkerDrainingLocal(worker.WorkerID)
			return false, true, ErrNoMatchingWorker
		}
		r.Registry.MarkWorkerBusy(worker.WorkerID, r.busyBackoff())
		return false, true, ErrPoolBusy
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return false, false, workerwire.ErrUnauthorized
	case resp.StatusCode >= http.StatusInternalServerError:
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		r.Registry.MarkWorkerUnhealthy(worker.WorkerID, r.unhealthyBackoff())
		msg := strings.TrimSpace(string(snippet))
		if msg != "" {
			return false, true, remoteUnreachableError{
				err: fmt.Errorf("compute: remote worker %q returned HTTP %d: %s", worker.WorkerID, resp.StatusCode, msg),
			}
		}
		return false, true, remoteUnreachableError{
			err: fmt.Errorf("compute: remote worker %q returned HTTP %d", worker.WorkerID, resp.StatusCode),
		}
	default:
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		msg := strings.TrimSpace(string(snippet))
		if msg != "" {
			return false, false, fmt.Errorf("compute: remote worker %q returned HTTP %d: %s", worker.WorkerID, resp.StatusCode, msg)
		}
		return false, false, fmt.Errorf("compute: remote worker %q returned HTTP %d", worker.WorkerID, resp.StatusCode)
	}

	for {
		frame, ferr := workerwire.ReadSegmentFrame(resp.Body)
		if errors.Is(ferr, io.EOF) {
			if ctx.Err() != nil {
				return emittedAny, false, ctx.Err()
			}
			r.Registry.MarkWorkerUnhealthy(worker.WorkerID, r.unhealthyBackoff())
			truncErr := fmt.Errorf("compute: remote worker %q stream truncated before end marker: %w", worker.WorkerID, io.ErrUnexpectedEOF)
			if !emittedAny {
				return false, true, remoteUnreachableError{err: truncErr}
			}
			return true, false, truncErr
		}
		if ferr != nil {
			if ctx.Err() != nil {
				return emittedAny, false, ctx.Err()
			}
			r.Registry.MarkWorkerUnhealthy(worker.WorkerID, r.unhealthyBackoff())
			if !emittedAny {
				return false, true, remoteUnreachableError{
					err: fmt.Errorf("compute: read remote segment frame: %w", ferr),
				}
			}
			return true, false, fmt.Errorf("compute: read remote segment frame: %w", ferr)
		}
		if frame.IsStreamEndOK() {
			return emittedAny, false, nil
		}
		if frame.IsStreamError() {
			msg := strings.TrimSpace(string(frame.Data))
			if msg == "" {
				msg = "remote worker stream error"
			}
			r.Registry.MarkWorkerUnhealthy(worker.WorkerID, r.unhealthyBackoff())
			streamErr := fmt.Errorf("compute: remote worker %q stream error: %s", worker.WorkerID, msg)
			if !emittedAny {
				return false, true, remoteUnreachableError{err: streamErr}
			}
			return true, false, streamErr
		}
		emittedAny = true
		if emitErr := emitChunk(int(frame.Index), frame.Data, frame.IsFinal()); emitErr != nil {
			return true, false, emitErr
		}
	}
}

// StreamKeyForRequest returns the canonical per-stream identity key used to
// scope warm AVFilterGraph reuse strictly to consecutive seeks/continuations of
// the same asset, revision, profile, and track.
func StreamKeyForRequest(req SegmentRequest) string {
	if req.AssetID <= 0 {
		return ""
	}
	return fmt.Sprintf("a%d:r%d:%s:%s", req.AssetID, req.MediaRevision, req.ProfileHash, req.Track)
}

// HybridRunner dispatches transcode streams to healthy remote goby-worker nodes
// via Remote when available, and seamlessly falls back to Local execution
// (warm Rust GPU pool or local FFmpeg) when no healthy remote worker is
// available, all remote workers are busy, or remote workers are unreachable
// before any segment is emitted.
type HybridRunner struct {
	Remote *RemoteWorkerRunner
	Local  ProgressiveBackendRunner
}

// RunStream attempts remote worker execution first (preferring GPU/stateless
// pool capacity) and falls back to Local on ErrNoMatchingWorker, ErrPoolBusy,
// or unreachable/502 worker errors before any segment has been emitted.
func (h *HybridRunner) RunStream(ctx context.Context, req SegmentRequest, emit func(segIndex int, data []byte) error) error {
	return h.RunStreamProgressive(ctx, req, assembleChunkEmitter(emit))
}

// RunStreamProgressive attempts progressive remote worker streaming first and
// falls back to Local on ErrNoMatchingWorker, ErrPoolBusy, or unreachable/502
// worker errors before any chunk has been emitted.
func (h *HybridRunner) RunStreamProgressive(ctx context.Context, req SegmentRequest, emitChunk func(segIndex int, chunk []byte, isFinal bool) error) error {
	localOnlySub := req.Mode == ModeWindowCMAF && req.WindowSpec != nil &&
		req.WindowSpec.BurnSubtitlePath != "" && len(req.WindowSpec.BurnSubtitleData) == 0
	if !localOnlySub && h.Remote != nil && h.Remote.Registry != nil && h.Remote.Auth != nil &&
		(strings.TrimSpace(req.SourceRangeURL) != "" || req.DemuxWindowReader != nil) {
		emitted := false
		err := h.Remote.RunStreamProgressive(ctx, req, func(segIndex int, chunk []byte, isFinal bool) error {
			emitted = true
			return emitChunk(segIndex, chunk, isFinal)
		})
		if err == nil {
			return nil
		}
		if emitted || ctx.Err() != nil || h.Local == nil || !shouldFallbackToLocal(err) || !canRunLocally(req) {
			return err
		}
	}
	if h.Local == nil {
		return ErrNoMatchingWorker
	}
	localBatch := 0
	if br, ok := h.Local.(BatchRunner); ok {
		localBatch = br.BatchSize()
	}
	setActiveBatchSize(ctx, localBatch)
	localReq := req
	localReq.SourceRangeURL = ""
	if localInputAvailable(localReq) {
		localReq.DemuxWindowReader = nil
	}
	return h.Local.RunStreamProgressive(ctx, localReq, emitChunk)
}

func shouldFallbackToLocal(err error) bool {
	return errors.Is(err, ErrNoMatchingWorker) ||
		errors.Is(err, ErrPoolBusy) ||
		isRemoteUnreachableError(err)
}

func canRunLocally(req SegmentRequest) bool {
	return localInputAvailable(req) || req.DemuxWindowReader != nil
}

func localInputAvailable(req SegmentRequest) bool {
	var in string
	switch req.Mode {
	case ModeWindowCMAF:
		if req.WindowSpec != nil {
			in = strings.TrimSpace(req.WindowSpec.Input)
		}
	case ModeAudioCMAF:
		if req.AudioSpec != nil {
			in = strings.TrimSpace(req.AudioSpec.Input)
		}
	}
	if in == "" || in == "pipe:0" {
		return false
	}
	return !strings.HasPrefix(in, "http://") && !strings.HasPrefix(in, "https://")
}

func writeEphemeralBurnSubtitle(data []byte, ext string) (string, error) {
	if len(data) == 0 {
		return "", nil
	}
	if len(data) > ffmpeg.MaxInlineBurnSubtitleBytes {
		return "", fmt.Errorf("subtitle data exceeds %d byte cap", ffmpeg.MaxInlineBurnSubtitleBytes)
	}
	cleanExt := ".srt"
	switch strings.ToLower(strings.TrimPrefix(strings.TrimSpace(ext), ".")) {
	case "ass":
		cleanExt = ".ass"
	case "ssa":
		cleanExt = ".ssa"
	case "vtt", "webvtt":
		cleanExt = ".vtt"
	case "srt", "subrip", "":
		cleanExt = ".srt"
	default:
		return "", fmt.Errorf("unsupported inline burn subtitle extension %q", ext)
	}
	f, err := os.CreateTemp("", "goby-burn-sub-*"+cleanExt)
	if err != nil {
		return "", err
	}
	name := f.Name()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(name)
		return "", err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(name)
		return "", err
	}
	return name, nil
}

type boundedBuffer struct {
	mu  sync.Mutex
	max int
	buf bytes.Buffer
}

func newBoundedBuffer(maxBytes int) *boundedBuffer {
	return &boundedBuffer{max: maxBytes}
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	rem := b.max - b.buf.Len()
	if rem > 0 {
		if len(p) > rem {
			_, _ = b.buf.Write(p[:rem])
		} else {
			_, _ = b.buf.Write(p)
		}
	}
	return len(p), nil
}

func (b *boundedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
