package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/moooyo/goby/internal/core/compute"
	"github.com/moooyo/goby/internal/kernel/ffmpeg"
	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/kernel/mediaframe"
	"github.com/moooyo/goby/internal/kernel/reqid"
	"github.com/moooyo/goby/internal/kernel/workerwire"
)

const (
	// HeaderJobSpec carries the JSON-encoded workerwire.WindowJobHeader.
	HeaderJobSpec = "X-Goby-Job-Spec"

	modeWindowCMAF = "window_cmaf"
	modeAudioCMAF  = "audio_cmaf"

	inputModeDemuxStream = "demux_stream"
	inputModeRangeURL    = "range_url"

	maxJobSpecHeaderBytes = 64 << 10
	maxStderrCaptureBytes = 16 << 10
	retryAfterSeconds     = "1"
	ewmaAlpha             = 0.3
	defaultGridDurationMS = int64(4000)
	sameSessionSlotGrace  = 50 * time.Millisecond
)

type activeWorkerJob struct {
	id             uint64
	startSegment   int
	windowSegments int
	cancel         context.CancelFunc
}

// FrameEmitter writes a single length-prefixed CMAF SegmentFrame onto the HTTP
// response stream and flushes it immediately.
type FrameEmitter func(frame workerwire.SegmentFrame) error

// MediaFrameEmitter writes a single verbatim 32-byte mediaframe.v1 frame directly
// onto the HTTP response stream without EncodeFrameBytes reallocation or
// workerwire.SegmentFrame double-wrapping.
type MediaFrameEmitter func(hdr mediaframe.Header, payload []byte) error

// StreamExecutor runs a validated windowed CMAF transcode job. In demux_stream
// mode input is the live HTTP request body fed directly to FFmpeg stdin; in
// range_url mode input is nil and FFmpeg reads job.SourceRangeURL.
type StreamExecutor interface {
	ExecuteWindow(ctx context.Context, job workerwire.WindowJobHeader, input io.Reader, emit FrameEmitter) error
}

type mediaFrameStreamExecutor interface {
	ExecuteWindowMediaFrames(ctx context.Context, job workerwire.WindowJobHeader, input io.Reader, emit MediaFrameEmitter) error
}

// HealthResponse is the JSON payload returned by GET /healthz.
type HealthResponse struct {
	Status      string         `json:"status"`
	WorkerID    string         `json:"worker_id"`
	EncodeSlots int            `json:"encode_slots"`
	FreeSlots   int            `json:"free_slots"`
	Draining    bool           `json:"draining"`
	WarmPool    *WarmPoolStats `json:"warm_pool,omitempty"`
}

type warmPoolStatsProvider interface {
	Stats() WarmPoolStats
}

// WorkerServer serves the stateless worker HTTP API using stdlib net/http.
type WorkerServer struct {
	cfg      Config
	auth     *workerwire.Authenticator
	hw       ffmpeg.HardwareMatrix
	executor StreamExecutor
	logger   *slog.Logger
	nowFunc  func() time.Time

	slots    chan struct{}
	drainMu  sync.RWMutex
	draining atomic.Bool
	inflight atomic.Int64
	wg       sync.WaitGroup

	ewmaMu   sync.Mutex
	ewmaLoad float64

	activeMu     sync.Mutex
	activeSeq    uint64
	activeBySess map[string]map[uint64]activeWorkerJob
}

// NewWorkerServer constructs a WorkerServer with a bounded encode slot semaphore.
func NewWorkerServer(
	cfg Config,
	auth *workerwire.Authenticator,
	hw ffmpeg.HardwareMatrix,
	executor StreamExecutor,
	logger *slog.Logger,
) *WorkerServer {
	if logger == nil {
		logger = slog.Default()
	}
	if executor == nil {
		executor = NewWarmPoolExecutor(WarmPoolConfig{
			HelperBin:        cfg.HelperBin,
			PoolSize:         cfg.EncodeSlots,
			MaxJobsPerHelper: cfg.MaxJobsPerHelper,
			CacheDir:         cfg.GPUCacheDir,
			Hardware:         hw,
			Logger:           logger,
		})
	}
	slotCount := cfg.EncodeSlots
	if slotCount <= 0 {
		slotCount = defaultEncodeSlots
	}
	return &WorkerServer{
		cfg:          cfg,
		auth:         auth,
		hw:           hw,
		executor:     executor,
		logger:       logger,
		nowFunc:      time.Now,
		slots:        make(chan struct{}, slotCount),
		activeBySess: make(map[string]map[uint64]activeWorkerJob),
	}
}

// Handler returns the stdlib net/http.ServeMux serving worker endpoints.
func (s *WorkerServer) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.handleHealthz)
	mux.HandleFunc("POST /worker/v1/transcode/window", s.handleTranscodeWindow)
	return mux
}

// Capabilities returns the probed hardware capability matrix.
func (s *WorkerServer) Capabilities() ffmpeg.HardwareMatrix {
	return s.hw
}

// BeginDrain transitions the worker into draining mode so /healthz returns 503
// and new transcode requests are rejected immediately while in-flight jobs finish.
func (s *WorkerServer) BeginDrain() {
	s.drainMu.Lock()
	s.draining.Store(true)
	s.drainMu.Unlock()
}

// IsDraining reports whether graceful drain has started.
func (s *WorkerServer) IsDraining() bool {
	return s.draining.Load()
}

// FreeSlots returns the number of currently available encode slots, or 0 once
// draining has begun.
func (s *WorkerServer) FreeSlots() int {
	if s.draining.Load() {
		return 0
	}
	free := cap(s.slots) - int(s.inflight.Load())
	if free < 0 {
		return 0
	}
	return free
}

// EWMALoad returns the exponentially weighted moving average slot utilization
// in [0, 1].
func (s *WorkerServer) EWMALoad() float32 {
	s.ewmaMu.Lock()
	defer s.ewmaMu.Unlock()
	return float32(s.ewmaLoad)
}

// WaitDrain waits until all in-flight transcode jobs finish or ctx expires.
func (s *WorkerServer) WaitDrain(ctx context.Context) error {
	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *WorkerServer) recordUtilizationSample() {
	sample := float64(s.inflight.Load()) / float64(cap(s.slots))
	if sample < 0 {
		sample = 0
	}
	if sample > 1 {
		sample = 1
	}
	s.ewmaMu.Lock()
	s.ewmaLoad = ewmaAlpha*sample + (1-ewmaAlpha)*s.ewmaLoad
	s.ewmaMu.Unlock()
}

func workerSessionAffinityKey(job workerwire.WindowJobHeader) string {
	sk := strings.TrimSpace(job.StreamKey)
	if job.SessionID <= 0 || sk == "" {
		return ""
	}
	return fmt.Sprintf("s%d:%s", job.SessionID, sk)
}

// preemptObsoleteSessionJobs cancels any in-flight job on this worker for the
// same (SessionID, StreamKey) that is NOT a contiguous predecessor of job
// (so forward sequential prefetches never cancel the finishing batch, while
// backward or non-contiguous seeks preempt immediately to free their warm slot).
// Returns true if this session already had at least one active job on this worker.
func (s *WorkerServer) preemptObsoleteSessionJobs(job workerwire.WindowJobHeader) bool {
	key := workerSessionAffinityKey(job)
	if key == "" {
		return false
	}
	var toCancel []context.CancelFunc
	hadActive := false
	s.activeMu.Lock()
	if m := s.activeBySess[key]; len(m) > 0 {
		hadActive = true
		for _, aj := range m {
			contiguousForward := aj.windowSegments > 0 && job.StartSegment == aj.startSegment+aj.windowSegments
			if !contiguousForward {
				toCancel = append(toCancel, aj.cancel)
			}
		}
	}
	s.activeMu.Unlock()
	for _, cancelFn := range toCancel {
		cancelFn()
	}
	return hadActive
}

func (s *WorkerServer) registerActiveSessionJob(job workerwire.WindowJobHeader, cancel context.CancelFunc) func() {
	key := workerSessionAffinityKey(job)
	if key == "" {
		return func() {}
	}
	s.activeMu.Lock()
	s.activeSeq++
	id := s.activeSeq
	if s.activeBySess == nil {
		s.activeBySess = make(map[string]map[uint64]activeWorkerJob)
	}
	m := s.activeBySess[key]
	if m == nil {
		m = make(map[uint64]activeWorkerJob, 2)
		s.activeBySess[key] = m
	}
	m[id] = activeWorkerJob{
		id:             id,
		startSegment:   job.StartSegment,
		windowSegments: job.WindowSegments,
		cancel:         cancel,
	}
	s.activeMu.Unlock()
	return func() {
		s.activeMu.Lock()
		if cur := s.activeBySess[key]; cur != nil {
			delete(cur, id)
			if len(cur) == 0 {
				delete(s.activeBySess, key)
			}
		}
		s.activeMu.Unlock()
	}
}

func (s *WorkerServer) tryAcquireSlot() (release func(), ok bool) {
	return s.tryAcquireSlotWithGrace(context.Background(), 0)
}

func (s *WorkerServer) tryAcquireSlotWithGrace(ctx context.Context, grace time.Duration) (release func(), ok bool) {
	acquireOnce := func() (func(), bool) {
		s.drainMu.RLock()
		if s.draining.Load() {
			s.drainMu.RUnlock()
			return nil, false
		}
		select {
		case s.slots <- struct{}{}:
			s.wg.Add(1)
			s.inflight.Add(1)
			s.drainMu.RUnlock()
			s.recordUtilizationSample()
			var once sync.Once
			return func() {
				once.Do(func() {
					s.inflight.Add(-1)
					<-s.slots
					s.recordUtilizationSample()
					s.wg.Done()
				})
			}, true
		default:
			s.drainMu.RUnlock()
			return nil, false
		}
	}

	if rel, acquired := acquireOnce(); acquired {
		return rel, true
	}
	if grace <= 0 || s.IsDraining() {
		return nil, false
	}

	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case s.slots <- struct{}{}:
		s.drainMu.RLock()
		if s.draining.Load() {
			<-s.slots
			s.drainMu.RUnlock()
			return nil, false
		}
		s.wg.Add(1)
		s.inflight.Add(1)
		s.drainMu.RUnlock()
		s.recordUtilizationSample()
		var once sync.Once
		return func() {
			once.Do(func() {
				s.inflight.Add(-1)
				<-s.slots
				s.recordUtilizationSample()
				s.wg.Done()
			})
		}, true
	case <-timer.C:
		return nil, false
	case <-ctx.Done():
		return nil, false
	}
}

func (s *WorkerServer) handleHealthz(w http.ResponseWriter, r *http.Request) {
	if reqID := reqid.Sanitize(r.Header.Get(reqid.Header)); reqID != "" {
		w.Header().Set(reqid.Header, reqID)
	}
	draining := s.IsDraining()
	status := http.StatusOK
	resp := HealthResponse{
		Status:      "ok",
		WorkerID:    s.cfg.WorkerID,
		EncodeSlots: cap(s.slots),
		FreeSlots:   s.FreeSlots(),
		Draining:    draining,
	}
	if provider, ok := s.executor.(warmPoolStatsProvider); ok {
		st := provider.Stats()
		resp.WarmPool = &st
	}
	if draining {
		status = http.StatusServiceUnavailable
		resp.Status = "draining"
		resp.FreeSlots = 0
	}
	writeJSON(w, status, resp)
}

func (s *WorkerServer) handleTranscodeWindow(w http.ResponseWriter, r *http.Request) {
	reqID := reqid.Sanitize(r.Header.Get(reqid.Header))
	if reqID != "" {
		w.Header().Set(reqid.Header, reqID)
	}

	rawSpec := r.Header.Get(HeaderJobSpec)
	if len(rawSpec) > maxJobSpecHeaderBytes {
		writeJSONError(w, http.StatusBadRequest, "job spec header too large")
		return
	}

	if _, err := s.auth.VerifyRequest(r, JobSpecHash(rawSpec), s.nowFunc().UTC()); err != nil {
		writeJSONError(w, http.StatusUnauthorized, err.Error())
		return
	}

	if strings.TrimSpace(rawSpec) == "" {
		writeJSONError(w, http.StatusBadRequest, "missing X-Goby-Job-Spec header")
		return
	}
	var job workerwire.WindowJobHeader
	if err := json.Unmarshal([]byte(rawSpec), &job); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid X-Goby-Job-Spec JSON")
		return
	}
	if err := validateWindowJob(job); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	hadSameSession := s.preemptObsoleteSessionJobs(job)
	slotGrace := time.Duration(0)
	if hadSameSession {
		slotGrace = sameSessionSlotGrace
	}
	release, acquired := s.tryAcquireSlotWithGrace(r.Context(), slotGrace)
	if !acquired {
		w.Header().Set("Retry-After", retryAfterSeconds)
		w.Header().Set(workerwire.HeaderWorkerFreeSlots, "0")
		if s.IsDraining() {
			w.Header().Set(workerwire.HeaderWorkerReason, workerwire.WorkerReasonDraining)
			writeJSONError(w, http.StatusServiceUnavailable, "worker is draining")
		} else {
			w.Header().Set(workerwire.HeaderWorkerReason, workerwire.WorkerReasonSlotsBusy)
			writeJSONError(w, http.StatusServiceUnavailable, "all encode slots are busy")
		}
		return
	}
	defer release()

	jobCtx, cancelJob := context.WithCancel(reqid.WithContext(r.Context(), reqID))
	defer cancelJob()
	unregisterJob := s.registerActiveSessionJob(job, cancelJob)
	defer unregisterJob()

	if job.BurnSubtitleInBody {
		subData, subErr := workerwire.ReadBurnSubtitlePreamble(r.Body)
		if subErr != nil {
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid burn subtitle body preamble: %v", subErr))
			return
		}
		if wantHash := strings.ToLower(strings.TrimSpace(job.BurnSubtitleSHA256)); wantHash != "" {
			if sha256Hex(subData) != wantHash {
				writeJSONError(w, http.StatusBadRequest, "burn subtitle body preamble sha256 mismatch")
				return
			}
		}
		specCopy := *job.WindowSpec
		specCopy.BurnSubtitleData = subData
		job.WindowSpec = &specCopy
		if err := validateWindowJob(job); err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
	}

	var input io.Reader
	if job.InputMode == inputModeDemuxStream {
		// Go's HTTP/1.1 server closes r.Body as soon as response headers are
		// written unless EnableFullDuplex() is called, which truncates multi-MB
		// demux_stream inputs mid-packet right after TypeInit flushes.
		if err := http.NewResponseController(w).EnableFullDuplex(); err != nil && !errors.Is(err, http.ErrNotSupported) {
			s.logger.Warn("failed to enable full-duplex HTTP/1.1 streaming for demux_stream",
				"request_id", reqID,
				"job_id", job.JobID,
				"err", err,
			)
		}
		input = r.Body
	}

	wantMediaFrame := strings.Contains(r.Header.Get("Accept"), mediaframe.ContentType)
	flusher, _ := w.(http.Flusher)
	headersWritten := false
	writeStreamHeaders := func() {
		if headersWritten {
			return
		}
		if wantMediaFrame {
			w.Header().Set("Content-Type", mediaframe.ContentType)
		} else {
			w.Header().Set("Content-Type", "application/octet-stream")
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set(workerwire.HeaderWorkerFreeSlots, strconv.Itoa(s.FreeSlots()))
		w.WriteHeader(http.StatusOK)
		headersWritten = true
	}

	var mfw *mediaframe.Writer
	if wantMediaFrame {
		mfw = mediaframe.NewWriter(w)
	}

	jobStart := time.Now()
	var execErr error
	if wantMediaFrame {
		emitMF := func(hdr mediaframe.Header, payload []byte) error {
			writeStreamHeaders()
			if err := mfw.WriteFrame(hdr, payload); err != nil {
				return err
			}
			if flusher != nil {
				flusher.Flush()
			}
			return nil
		}
		if mfExec, ok := s.executor.(mediaFrameStreamExecutor); ok {
			execErr = mfExec.ExecuteWindowMediaFrames(jobCtx, job, input, emitMF)
		} else {
			execErr = s.executor.ExecuteWindow(jobCtx, job, input, segmentFrameToMediaFrameEmitter(emitMF))
		}
	} else {
		emit := func(frame workerwire.SegmentFrame) error {
			writeStreamHeaders()
			if err := workerwire.WriteSegmentFrame(w, frame); err != nil {
				return err
			}
			if flusher != nil {
				flusher.Flush()
			}
			return nil
		}
		execErr = s.executor.ExecuteWindow(jobCtx, job, input, emit)
	}

	if execErr != nil {
		if !headersWritten {
			s.logger.Warn("transcode window job failed",
				"request_id", reqID,
				"job_id", job.JobID,
				"mode", job.Mode,
				"start_segment", job.StartSegment,
				"duration_ms", time.Since(jobStart).Milliseconds(),
				"err", execErr,
			)
			writeJSONError(w, http.StatusBadGateway, execErr.Error())
			return
		}
		s.logger.Warn("transcode window stream interrupted after headers sent",
			"request_id", reqID,
			"job_id", job.JobID,
			"mode", job.Mode,
			"start_segment", job.StartSegment,
			"duration_ms", time.Since(jobStart).Milliseconds(),
			"err", execErr,
		)
		errMsg := execErr.Error()
		if len(errMsg) > 4096 {
			errMsg = errMsg[:4096]
		}
		if wantMediaFrame {
			_ = mfw.WriteError(0, mediaframe.ErrorPayload{
				Code:    "transcode_error",
				Message: errMsg,
			})
		} else {
			_ = workerwire.WriteSegmentFrame(w, workerwire.SegmentFrame{
				Index: -1,
				Flags: workerwire.FlagStreamError,
				Data:  []byte(errMsg),
			})
		}
		if flusher != nil {
			flusher.Flush()
		}
		return
	}

	writeStreamHeaders()
	if wantMediaFrame {
		_ = mfw.WriteFrame(mediaframe.Header{
			Type:      mediaframe.TypeEOS,
			Flags:     mediaframe.FlagFinalPart,
			SegIndex:  mediaframe.NoSegment,
			PartIndex: mediaframe.NoPart,
		}, nil)
	} else {
		_ = workerwire.WriteSegmentFrame(w, workerwire.SegmentFrame{
			Index: -1,
			Flags: workerwire.FlagStreamEndOK,
		})
	}
	if flusher != nil {
		flusher.Flush()
	}
	s.logger.Info("transcode window job completed",
		"request_id", reqID,
		"job_id", job.JobID,
		"mode", job.Mode,
		"start_segment", job.StartSegment,
		"duration_ms", time.Since(jobStart).Milliseconds(),
	)
}

// JobSpecHash computes the hex-encoded SHA-256 digest of the raw X-Goby-Job-Spec
// header value used as bodyHashHex for mutual HMAC request authentication on
// streaming transcode requests without buffering the request body.
func JobSpecHash(rawJobSpec string) string {
	return sha256Hex([]byte(rawJobSpec))
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func validateWindowJob(job workerwire.WindowJobHeader) error {
	if strings.ContainsAny(job.JobID, "\x00\r\n") {
		return errors.New("job_id contains control characters")
	}
	if job.StartSegment < 0 {
		return errors.New("start_segment must be >= 0")
	}
	if job.WindowSegments < 0 {
		return errors.New("window_segments must be >= 0")
	}
	for i, sw := range job.SegmentSchedule {
		if sw.StartMS < 0 || sw.EndMS < sw.StartMS {
			return fmt.Errorf("invalid segment_schedule[%d]: [%d,%d)", i, sw.StartMS, sw.EndMS)
		}
	}

	if job.BurnSubtitleInBody && (job.Mode != modeWindowCMAF || job.WindowSpec == nil) {
		return errors.New("burn_subtitle_in_body requires window_cmaf mode with window_spec")
	}

	var effectiveInput string
	switch job.InputMode {
	case inputModeDemuxStream:
		effectiveInput = "pipe:0"
	case inputModeRangeURL:
		if err := validateHTTPURL(job.SourceRangeURL); err != nil {
			return fmt.Errorf("invalid source_range_url: %w", err)
		}
		effectiveInput = job.SourceRangeURL
	default:
		return fmt.Errorf("unsupported input_mode %q", job.InputMode)
	}

	switch job.Mode {
	case modeWindowCMAF:
		if job.WindowSpec == nil {
			return errors.New("window_cmaf mode requires window_spec")
		}
		spec := *job.WindowSpec
		spec.Input = effectiveInput
		if job.InputMode == inputModeDemuxStream && spec.InputFormat == "" && job.DemuxInputFormat != "" {
			spec.InputFormat = job.DemuxInputFormat
		}
		spec.Hardware = ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware}
		if err := spec.Validate(); err != nil {
			return err
		}
	case modeAudioCMAF:
		if job.AudioSpec == nil {
			return errors.New("audio_cmaf mode requires audio_spec")
		}
		spec := *job.AudioSpec
		spec.Input = effectiveInput
		if job.InputMode == inputModeDemuxStream && spec.InputFormat == "" && job.DemuxInputFormat != "" {
			spec.InputFormat = job.DemuxInputFormat
		}
		if err := spec.Validate(); err != nil {
			return err
		}
	default:
		return fmt.Errorf("unsupported mode %q", job.Mode)
	}
	return nil
}

func cmafConsumeOptions(job workerwire.WindowJobHeader) compute.MediaFrameConsumeOptions {
	opts := compute.MediaFrameConsumeOptions{
		MaxSegments:    job.WindowSegments,
		ErrorOnInitEOF: true,
	}
	if job.Mode == modeWindowCMAF && job.WindowSpec != nil {
		gridMS := defaultGridDurationMS
		if job.WindowSpec.GridDurationMS > 0 {
			gridMS = job.WindowSpec.GridDurationMS
		}
		if chunkMS := ffmpeg.EffectiveChunkDurationMS(gridMS, job.WindowSpec.ChunkDurationMS); chunkMS > 0 && chunkMS < gridMS {
			opts.Chunked = true
		}
	}
	return opts
}

func segmentFrameToMediaFrameEmitter(emit MediaFrameEmitter) FrameEmitter {
	return func(frame workerwire.SegmentFrame) error {
		if frame.Index < 0 {
			return emit(mediaframe.Header{
				Type:      mediaframe.TypeInit,
				SegIndex:  mediaframe.NoSegment,
				PartIndex: mediaframe.NoPart,
			}, frame.Data)
		}
		if frame.IsMediaFrame() {
			hdr, payload, err := mediaframe.DecodeFrameBytes(frame.Data)
			if err != nil {
				return err
			}
			return emit(hdr, payload)
		}
		if frame.IsFinal() && len(frame.Data) == 0 {
			return emit(mediaframe.Header{
				Type:      mediaframe.TypeSegDone,
				SegIndex:  uint32(frame.Index),
				PartIndex: mediaframe.NoPart,
			}, nil)
		}
		var flags uint8
		if frame.IsFinal() {
			flags |= mediaframe.FlagFinalPart
		}
		return emit(mediaframe.Header{
			Type:     mediaframe.TypePart,
			Flags:    flags,
			SegIndex: uint32(frame.Index),
		}, frame.Data)
	}
}

// ExecuteWindowMediaFrames runs a windowed transcode on the warm helper pool
// and streams verbatim 32-byte mediaframe.v1 frames directly to emit without
// EncodeFrameBytes reallocation or workerwire.SegmentFrame wrapping.
func (e *WarmPoolExecutor) ExecuteWindowMediaFrames(
	ctx context.Context,
	job workerwire.WindowJobHeader,
	input io.Reader,
	emit MediaFrameEmitter,
) error {
	if err := validateWindowJob(job); err != nil {
		return err
	}

	var ephemeralSubTmp string
	defer func() {
		if ephemeralSubTmp != "" {
			_ = os.Remove(ephemeralSubTmp)
		}
	}()
	if job.Mode == modeWindowCMAF && job.WindowSpec != nil &&
		job.WindowSpec.BurnSubtitlePath == "" && len(job.WindowSpec.BurnSubtitleData) > 0 {
		tmpPath, err := writeEphemeralBurnSubtitle(job.WindowSpec.BurnSubtitleData, job.WindowSpec.BurnSubtitleExt)
		if err != nil {
			return fmt.Errorf("materialize inline burn subtitle: %w", err)
		}
		ephemeralSubTmp = tmpPath
		specCopy := *job.WindowSpec
		specCopy.BurnSubtitlePath = tmpPath
		job.WindowSpec = &specCopy
	}

	runFallbackMF := func() error {
		if e.fallback == nil {
			return errors.New("warm pool fallback executor is not configured")
		}
		if mfFallback, ok := e.fallback.(mediaFrameStreamExecutor); ok {
			return mfFallback.ExecuteWindowMediaFrames(ctx, job, input, emit)
		}
		return e.fallback.ExecuteWindow(ctx, job, input, segmentFrameToMediaFrameEmitter(emit))
	}

	if !e.pool.Enabled() || !helperSupportsJob(job, e.hw, nil) {
		e.pool.RecordFallback()
		return runFallbackMF()
	}

	payload, err := buildHelperJobStartPayload(job, e.hw)
	if err != nil {
		return err
	}

	err = e.pool.RunJob(ctx, payload, input, func(r io.Reader) (bool, error) {
		return runCMAFPipelineMediaFrames(r, job, emit)
	})
	if errors.Is(err, gpupool.ErrFallbackRequired) {
		return runFallbackMF()
	}
	return err
}

// runCMAFPipelineMediaFrames consumes structured 32-byte mediaframe.v1 output
// directly from goby-gpu-helper and forwards each verbatim frame to emit with
// zero EncodeFrameBytes reallocation and zero workerwire wrapping.
func runCMAFPipelineMediaFrames(r io.Reader, job workerwire.WindowJobHeader, emit MediaFrameEmitter) (windowReached bool, streamErr error) {
	return compute.ConsumeMediaFrameStreamParts(r, cmafConsumeOptions(job), func(segIndex int, hdr mediaframe.Header, data []byte, isFinal bool) error {
		if segIndex < 0 {
			hdr.Type = mediaframe.TypeInit
			hdr.SegIndex = mediaframe.NoSegment
			hdr.PartIndex = mediaframe.NoPart
			return emit(hdr, data)
		}
		if hdr.Type == mediaframe.TypeSegDone || (isFinal && len(data) == 0) {
			hdr.Type = mediaframe.TypeSegDone
			hdr.SegIndex = uint32(segIndex)
			hdr.PartIndex = mediaframe.NoPart
			return emit(hdr, nil)
		}
		if hdr.Type != mediaframe.TypePart {
			hdr.Type = mediaframe.TypePart
			hdr.SegIndex = uint32(segIndex)
		}
		if isFinal {
			hdr.Flags |= mediaframe.FlagFinalPart
		}
		return emit(hdr, data)
	})
}

// runCMAFPipeline consumes structured 32-byte mediaframe.v1 output directly from
// goby-gpu-helper (zero fMP4 box re-parsing), encoding each emitted media part
// as a workerwire.SegmentFrame carrying FlagMediaFrame + [32B Header][payload]
// so verbatim part metadata flows end-to-end up to job.WindowSegments segments.
func runCMAFPipeline(r io.Reader, job workerwire.WindowJobHeader, emit FrameEmitter) (windowReached bool, streamErr error) {
	return compute.ConsumeMediaFrameStreamParts(r, cmafConsumeOptions(job), func(segIndex int, hdr mediaframe.Header, data []byte, isFinal bool) error {
		var flags uint8
		frameData := data
		if segIndex >= 0 && hdr.Type == mediaframe.TypePart {
			if !isFinal {
				flags |= workerwire.FlagPartialChunk
			}
			encoded, err := mediaframe.EncodeFrameBytes(hdr, data)
			if err != nil {
				return err
			}
			flags |= workerwire.FlagMediaFrame
			frameData = encoded
		} else if segIndex >= 0 && !isFinal {
			flags |= workerwire.FlagPartialChunk
		}
		return emit(workerwire.SegmentFrame{
			Index: int32(segIndex),
			Flags: flags,
			Data:  frameData,
		})
	})
}

var errWorkerNotRegistered = errors.New("worker not registered")

// RegistrationLoop manages worker registration, periodic heartbeats, and
// graceful drain + unregister on shutdown.
type RegistrationLoop struct {
	cfg     Config
	server  *WorkerServer
	auth    *workerwire.Authenticator
	client  *http.Client
	logger  *slog.Logger
	nowFunc func() time.Time
}

// NewRegistrationLoop constructs a RegistrationLoop targeting cfg.ControlURL.
func NewRegistrationLoop(
	cfg Config,
	server *WorkerServer,
	auth *workerwire.Authenticator,
	client *http.Client,
	logger *slog.Logger,
) *RegistrationLoop {
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &RegistrationLoop{
		cfg:     cfg,
		server:  server,
		auth:    auth,
		client:  client,
		logger:  logger,
		nowFunc: time.Now,
	}
}

func (r *RegistrationLoop) buildPayload() workerwire.RegisterRequest {
	return workerwire.RegisterRequest{
		WorkerID:     r.cfg.WorkerID,
		AdvertiseURL: r.cfg.AdvertiseURL,
		Capabilities: r.server.Capabilities(),
		EncodeSlots:  r.cfg.EncodeSlots,
		FreeSlots:    r.server.FreeSlots(),
		EWMALoad:     r.server.EWMALoad(),
		Draining:     r.server.IsDraining(),
	}
}

// Register announces this worker and its probed capabilities to the control node.
func (r *RegistrationLoop) Register(ctx context.Context) error {
	return r.postSignedJSON(ctx, "/api/v1/workers/register", r.buildPayload())
}

// Heartbeat reports current slot availability, load, and drain state.
func (r *RegistrationLoop) Heartbeat(ctx context.Context) error {
	return r.postSignedJSON(ctx, "/api/v1/workers/heartbeat", r.buildPayload())
}

// Unregister removes this worker from the control node registry.
func (r *RegistrationLoop) Unregister(ctx context.Context) error {
	targetURL := r.cfg.ControlURL + "/api/v1/workers/" + url.PathEscape(r.cfg.WorkerID)
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, targetURL, nil)
	if err != nil {
		return err
	}
	if err := r.auth.SignRequest(req, r.cfg.WorkerID, sha256Hex(nil), r.nowFunc().UTC()); err != nil {
		return err
	}
	resp, err := r.client.Do(req)
	if err != nil {
		return err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
	}()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 || resp.StatusCode == http.StatusNotFound {
		return nil
	}
	return fmt.Errorf("unregister returned HTTP %d", resp.StatusCode)
}

func (r *RegistrationLoop) postSignedJSON(ctx context.Context, path string, payload workerwire.RegisterRequest) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.cfg.ControlURL+path, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if err := r.auth.SignRequest(req, r.cfg.WorkerID, sha256Hex(raw), r.nowFunc().UTC()); err != nil {
		return err
	}
	resp, err := r.client.Do(req)
	if err != nil {
		return err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
	}()
	if resp.StatusCode == http.StatusNotFound {
		return errWorkerNotRegistered
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("POST %s returned HTTP %d", path, resp.StatusCode)
	}
	return nil
}

// Run registers the worker, sends periodic heartbeats until ctx is cancelled,
// and then marks the server draining, sends DELETE /api/v1/workers/{workerId},
// and waits up to cfg.DrainTimeout for in-flight transcodes to complete.
func (r *RegistrationLoop) Run(ctx context.Context) error {
	registered := false
	if r.cfg.ControlURL != "" {
		if err := r.Register(ctx); err != nil {
			r.logger.Warn("initial worker registration failed; will retry", "worker_id", r.cfg.WorkerID, "err", err)
		} else {
			registered = true
		}
	}

	ticker := time.NewTicker(r.cfg.HeartbeatInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			r.server.BeginDrain()
			if r.cfg.ControlURL != "" {
				unregTimeout := 5 * time.Second
				if r.cfg.DrainTimeout > 0 && r.cfg.DrainTimeout < unregTimeout {
					unregTimeout = r.cfg.DrainTimeout
				}
				unregCtx, unregCancel := context.WithTimeout(context.Background(), unregTimeout)
				if err := r.Unregister(unregCtx); err != nil {
					r.logger.Warn("worker unregister failed during drain", "worker_id", r.cfg.WorkerID, "err", err)
				}
				unregCancel()
			}

			drainCtx, drainCancel := context.WithTimeout(context.Background(), r.cfg.DrainTimeout)
			defer drainCancel()
			return r.server.WaitDrain(drainCtx)

		case <-ticker.C:
			if r.cfg.ControlURL == "" {
				continue
			}
			if !registered {
				if err := r.Register(ctx); err != nil {
					r.logger.Warn("worker registration retry failed", "worker_id", r.cfg.WorkerID, "err", err)
				} else {
					registered = true
				}
				continue
			}
			if err := r.Heartbeat(ctx); err != nil {
				if errors.Is(err, errWorkerNotRegistered) {
					registered = false
					if regErr := r.Register(ctx); regErr != nil {
						r.logger.Warn("worker re-registration failed", "worker_id", r.cfg.WorkerID, "err", regErr)
					} else {
						registered = true
					}
					continue
				}
				r.logger.Warn("worker heartbeat failed", "worker_id", r.cfg.WorkerID, "err", err)
			}
		}
	}
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	raw, err := json.Marshal(payload)
	if err != nil {
		http.Error(w, "internal json marshal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}

func writeJSONError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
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
