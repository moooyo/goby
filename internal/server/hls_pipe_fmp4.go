package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/moooyo/goby/internal/config"
	"github.com/moooyo/goby/internal/hlsruntime"
	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/library"
	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/transcode"
)

const (
	hlsPipeFMP4EnvVar           = "GOBY_HLS_PIPE_FMP4"
	defaultMaxPipeFMP4Sessions  = 32
	defaultPipeFMP4IdleTTL      = 60 * time.Second
	defaultPipeFMP4ReapInterval = 10 * time.Second
)

var errPipeFMP4Saturated = errors.New("hls pipe fmp4 session limit reached")

// pipeFMP4Process abstracts a running transcode.PipeFMP4Session so unit tests
// can substitute an in-memory producer without spawning FFmpeg.
type pipeFMP4Process interface {
	Close() error
	Done() <-chan struct{}
	Err() error
}

// pipeFMP4Starter starts a zero-disk fragmented MP4 pipe producer writing into sink.
type pipeFMP4Starter func(ctx context.Context, ffmpegPath string, spec transcode.PipeFMP4Spec, sink transcode.PipeFMP4Sink) (pipeFMP4Process, error)

func defaultPipeFMP4Starter(ctx context.Context, ffmpegPath string, spec transcode.PipeFMP4Spec, sink transcode.PipeFMP4Sink) (pipeFMP4Process, error) {
	return transcode.StartPipeFMP4(ctx, ffmpegPath, spec, sink)
}

// hlsPipeFMP4Enabled reports whether the zero-disk stdout-pipe fMP4 HLS engine
// is enabled. Default is true; "false", "0", "off", or "no" disable it so
// operators or benchmarks can force disk-backed HLS.
func hlsPipeFMP4Enabled() bool {
	switch strings.TrimSpace(strings.ToLower(os.Getenv(hlsPipeFMP4EnvVar))) {
	case "false", "0", "off", "no":
		return false
	default:
		return true
	}
}

// hlsPipeFMP4Eligible reports whether cfg and plan can be served by Goby's
// zero-disk stdout-pipe fMP4 transcoding engine instead of disk-backed HLS.
// Any unsupported filter chain (such as subtitle burn-in, HDR tone mapping,
// Vulkan filter graphs, deinterlacing, or multi-variant ABR) cleanly returns
// false so callers fall back to the existing disk-backed HLS transcode path.
func hlsPipeFMP4Eligible(cfg config.Config, plan transcode.Plan) bool {
	if !hlsPipeFMP4Enabled() {
		return false
	}
	if cfg.FFmpegPath == "" || strings.ContainsAny(cfg.FFmpegPath, "\x00\r\n") {
		return false
	}
	if plan.OutputMode != "" || plan.SourceMode != "" {
		return false
	}
	if plan.HLS.SegmentType != "fmp4" || plan.HLS.RenditionCount > 1 {
		return false
	}
	if plan.HLS.Window != (transcode.HLSWindow{}) {
		return false
	}
	if plan.Subtitle.Mode != "" || plan.Subtitle != (transcode.SubtitlePlan{}) || transcode.HasHLSSubtitles(plan) {
		return false
	}
	if plan.VideoFilters.ToneMap != "" ||
		plan.VideoFilters.Deinterlace != "" ||
		plan.VideoFilters.Backend == "vulkan" ||
		(plan.VideoFilters.OutputRange != "" && plan.VideoFilters.OutputRange != "sdr") {
		return false
	}
	if plan.AudioSampleSeek || plan.CopyTimestamps {
		return false
	}
	if plan.VideoStreamIndex >= 0 && plan.VideoCodec != "copy" && plan.VideoBitDepth == 10 {
		return false
	}
	_, err := buildPipeFMP4Spec("/dev/null", plan, plan.StartTicks)
	return err == nil
}

func pipeFMP4VideoPreset(plan transcode.Plan) string {
	var raw string
	switch plan.VideoCodec {
	case "h264":
		raw = plan.Execution.H264.Preset
	case "hevc":
		raw = plan.Execution.HEVC.Preset
	}
	switch raw {
	case "ultrafast", "superfast", "veryfast", "faster", "fast", "medium", "slow":
		return raw
	default:
		return ""
	}
}

func buildPipeFMP4Spec(inputPath string, plan transcode.Plan, startTicks int64) (transcode.PipeFMP4Spec, error) {
	if inputPath == "" {
		return transcode.PipeFMP4Spec{}, fmt.Errorf("%w: empty pipe input path", transcode.ErrInvalidPlan)
	}
	if startTicks < 0 {
		return transcode.PipeFMP4Spec{}, fmt.Errorf("%w: negative start ticks", transcode.ErrInvalidPlan)
	}

	spec := transcode.PipeFMP4Spec{
		InputPath:        inputPath,
		VideoStreamIndex: plan.VideoStreamIndex,
		AudioStreamIndex: plan.AudioStreamIndex,
		SegmentSeconds:   plan.SegmentSeconds,
		Threads:          plan.Execution.Threads,
	}
	if startTicks > 0 {
		spec.StartSeconds = float64(startTicks) / float64(media.TicksPerSecond)
	}

	if plan.VideoStreamIndex >= 0 {
		switch plan.VideoCodec {
		case "copy":
			spec.VideoCodec = "copy"
		case "h264", "hevc":
			spec.VideoCodec = plan.VideoCodec
			spec.VideoBitrate = plan.VideoBitrate
			spec.Width = plan.Width
			spec.Height = plan.Height
			spec.FrameRate = plan.FrameRate
			spec.VideoPreset = pipeFMP4VideoPreset(plan)
		default:
			return transcode.PipeFMP4Spec{}, fmt.Errorf("%w: unsupported pipe video codec %q", transcode.ErrInvalidPlan, plan.VideoCodec)
		}
	}

	if plan.AudioStreamIndex >= 0 {
		switch plan.AudioCodec {
		case "copy":
			spec.AudioCodec = "copy"
		case "aac":
			spec.AudioCodec = "aac"
			spec.AudioBitrate = plan.AudioBitrate
			spec.AudioChannels = plan.AudioChannels
			spec.AudioSampleRate = plan.AudioSampleRate
		default:
			return transcode.PipeFMP4Spec{}, fmt.Errorf("%w: unsupported pipe audio codec %q", transcode.ErrInvalidPlan, plan.AudioCodec)
		}
	}

	if err := transcode.ValidatePipeFMP4Spec(spec); err != nil {
		return transcode.PipeFMP4Spec{}, err
	}
	return spec, nil
}

func pipeFMP4VariantSignature(plan transcode.Plan) string {
	return fmt.Sprintf("v=%d:%s:%dx%d:%.3f:%d:%s|a=%d:%s:%d:%d:%d|s=%d|t=%d",
		plan.VideoStreamIndex, plan.VideoCodec, plan.Width, plan.Height, plan.FrameRate, plan.VideoBitrate, pipeFMP4VideoPreset(plan),
		plan.AudioStreamIndex, plan.AudioCodec, plan.AudioBitrate, plan.AudioChannels, plan.AudioSampleRate,
		plan.SegmentSeconds, plan.Execution.Threads)
}

// hlsPipeFMP4MetricsSnapshot is a point-in-time snapshot of zero-disk pipe fMP4
// counters for OpenMetrics export.
type hlsPipeFMP4MetricsSnapshot struct {
	SessionsStarted uint64
	SessionsActive  int64
	InitServed      uint64
	SegmentsServed  uint64
	Fallbacks       uint64
	BytesServed     uint64
}

type hlsPipeFMP4Session struct {
	key           string
	authSessionID string
	playSessionID string
	variantSig    string
	startTicks    int64
	createdAt     time.Time

	ring       *hlsruntime.LiveSegmentRing
	lastAccess atomic.Int64

	ctx       context.Context
	cancel    context.CancelFunc
	started   chan struct{}
	closeOnce sync.Once

	mu       sync.Mutex
	proc     pipeFMP4Process
	startErr error
	closed   bool
}

func (s *hlsPipeFMP4Session) touch() {
	s.lastAccess.Store(time.Now().UnixNano())
}

func (s *hlsPipeFMP4Session) isClosed() bool {
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	return closed
}

func (s *hlsPipeFMP4Session) close() {
	if s == nil {
		return
	}
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		s.cancel()
		started := s.started
		s.mu.Unlock()

		<-started

		s.mu.Lock()
		proc := s.proc
		s.mu.Unlock()

		if proc != nil {
			_ = proc.Close()
		}
		s.ring.Finish(context.Canceled)
	})
}

type hlsPipeFMP4RuntimeOptions struct {
	maxSessions  int
	idleTTL      time.Duration
	reapInterval time.Duration
	ringOpts     hlsruntime.LiveSegmentRingOptions
	starter      pipeFMP4Starter
}

// hlsPipeFMP4Runtime manages active zero-disk stdout-pipe fMP4 transcode
// sessions backed by in-memory LiveSegmentRings.
type hlsPipeFMP4Runtime struct {
	ctx          context.Context
	cancel       context.CancelFunc
	maxSessions  int
	idleTTL      time.Duration
	reapInterval time.Duration
	ringOpts     hlsruntime.LiveSegmentRingOptions
	starter      pipeFMP4Starter

	mu       sync.Mutex
	sessions map[string]*hlsPipeFMP4Session
	closed   bool

	wg        sync.WaitGroup
	closeOnce sync.Once
	done      chan struct{}

	sessionsStarted atomic.Uint64
	sessionsActive  atomic.Int64
	initServed      atomic.Uint64
	segmentsServed  atomic.Uint64
	fallbacks       atomic.Uint64
	bytesServed     atomic.Uint64
}

func newHLSPipeFMP4Runtime(opts ...hlsPipeFMP4RuntimeOptions) *hlsPipeFMP4Runtime {
	var cfg hlsPipeFMP4RuntimeOptions
	if len(opts) > 0 {
		cfg = opts[0]
	}
	if cfg.maxSessions <= 0 {
		cfg.maxSessions = defaultMaxPipeFMP4Sessions
	}
	if cfg.idleTTL <= 0 {
		cfg.idleTTL = defaultPipeFMP4IdleTTL
	}
	if cfg.reapInterval <= 0 {
		cfg.reapInterval = defaultPipeFMP4ReapInterval
	}
	if cfg.starter == nil {
		cfg.starter = defaultPipeFMP4Starter
	}
	ctx, cancel := context.WithCancel(context.Background())
	rt := &hlsPipeFMP4Runtime{
		ctx:          ctx,
		cancel:       cancel,
		maxSessions:  cfg.maxSessions,
		idleTTL:      cfg.idleTTL,
		reapInterval: cfg.reapInterval,
		ringOpts:     cfg.ringOpts,
		starter:      cfg.starter,
		sessions:     make(map[string]*hlsPipeFMP4Session),
		done:         make(chan struct{}),
	}
	rt.wg.Add(1)
	go rt.reapLoop()
	return rt
}

func (r *hlsPipeFMP4Runtime) reapLoop() {
	defer r.wg.Done()
	ticker := time.NewTicker(r.reapInterval)
	defer ticker.Stop()
	for {
		select {
		case <-r.ctx.Done():
			return
		case <-ticker.C:
			r.reapIdle(time.Now())
		}
	}
}

func (r *hlsPipeFMP4Runtime) reapIdle(now time.Time) {
	if r == nil {
		return
	}
	cutoff := now.Add(-r.idleTTL).UnixNano()
	r.mu.Lock()
	var expired []*hlsPipeFMP4Session
	for k, sess := range r.sessions {
		if sess.lastAccess.Load() < cutoff {
			expired = append(expired, sess)
			delete(r.sessions, k)
		}
	}
	if len(expired) > 0 {
		r.sessionsActive.Store(int64(len(r.sessions)))
	}
	r.mu.Unlock()

	for _, sess := range expired {
		sess.close()
	}
}

func (r *hlsPipeFMP4Runtime) metrics() hlsPipeFMP4MetricsSnapshot {
	if r == nil {
		return hlsPipeFMP4MetricsSnapshot{}
	}
	return hlsPipeFMP4MetricsSnapshot{
		SessionsStarted: r.sessionsStarted.Load(),
		SessionsActive:  r.sessionsActive.Load(),
		InitServed:      r.initServed.Load(),
		SegmentsServed:  r.segmentsServed.Load(),
		Fallbacks:       r.fallbacks.Load(),
		BytesServed:     r.bytesServed.Load(),
	}
}

func (r *hlsPipeFMP4Runtime) hasSession(key string) bool {
	if r == nil || key == "" {
		return false
	}
	r.mu.Lock()
	_, ok := r.sessions[key]
	r.mu.Unlock()
	return ok
}

func (r *hlsPipeFMP4Runtime) scheduleCloseLocked(sess *hlsPipeFMP4Session) {
	if sess == nil {
		return
	}
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		sess.close()
	}()
}

// stopSessionAsync immediately removes key from the active registry and
// terminates its producer in a Close()-joined background goroutine so callers
// holding outer runtime/session mutexes never block on process reaping.
func (r *hlsPipeFMP4Runtime) stopSessionAsync(key string) {
	if r == nil || key == "" {
		return
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	sess := r.sessions[key]
	if sess != nil {
		delete(r.sessions, key)
		r.sessionsActive.Store(int64(len(r.sessions)))
		r.scheduleCloseLocked(sess)
	}
	r.mu.Unlock()
}

// stopPlaybackAsync removes and closes all pipe sessions matching (authSessionID, playSessionID).
func (r *hlsPipeFMP4Runtime) stopPlaybackAsync(authSessionID, playSessionID string) {
	if r == nil || authSessionID == "" {
		return
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	for k, sess := range r.sessions {
		if sess.authSessionID == authSessionID && (playSessionID == "" || sess.playSessionID == playSessionID) {
			delete(r.sessions, k)
			r.scheduleCloseLocked(sess)
		}
	}
	r.sessionsActive.Store(int64(len(r.sessions)))
	r.mu.Unlock()
}

// ensureSession returns an active pipe fMP4 session matching key, startTicks,
// and variantSig. Seeking to a new startTicks or changing variant cleanly
// closes the old pipe session and starts a fresh ring and producer.
func (r *hlsPipeFMP4Runtime) ensureSession(
	ctx context.Context,
	key string,
	authSessionID string,
	playSessionID string,
	ffmpegPath string,
	spec transcode.PipeFMP4Spec,
	startTicks int64,
	explicitStart bool,
	variantSig string,
	restartOnError bool,
) (*hlsPipeFMP4Session, error) {
	if r == nil {
		return nil, transcode.ErrManagerClosed
	}

	for {
		r.mu.Lock()
		if r.closed {
			r.mu.Unlock()
			return nil, transcode.ErrManagerClosed
		}

		if existing := r.sessions[key]; existing != nil {
			startMatch := !explicitStart || existing.startTicks == startTicks
			variantMatch := existing.variantSig == variantSig
			reusable := startMatch && variantMatch && !existing.isClosed()
			if reusable && restartOnError {
				snap := existing.ring.Snapshot()
				if snap.Ended && snap.Err != nil {
					reusable = false
				}
			}
			if reusable {
				existing.touch()
				started := existing.started
				r.mu.Unlock()

				select {
				case <-started:
				case <-ctx.Done():
					return nil, ctx.Err()
				}

				existing.mu.Lock()
				startErr := existing.startErr
				closed := existing.closed
				existing.mu.Unlock()
				if startErr != nil {
					if restartOnError {
						continue
					}
					return nil, startErr
				}
				if closed {
					continue
				}
				existing.touch()
				return existing, nil
			}

			// Seek, variant switch, or dead session replacement: retire old producer.
			delete(r.sessions, key)
			r.sessionsActive.Store(int64(len(r.sessions)))
			r.scheduleCloseLocked(existing)
		}

		// If the same playback switched audio/quality to a new session ID, retire
		// the superseded pipe producer immediately so it does not keep transcoding.
		if authSessionID != "" && playSessionID != "" {
			for k, other := range r.sessions {
				if k != key && other.authSessionID == authSessionID && other.playSessionID == playSessionID {
					delete(r.sessions, k)
					r.scheduleCloseLocked(other)
				}
			}
			r.sessionsActive.Store(int64(len(r.sessions)))
		}

		if len(r.sessions) >= r.maxSessions {
			r.mu.Unlock()
			return nil, errPipeFMP4Saturated
		}

		sessCtx, sessCancel := context.WithCancel(r.ctx)
		sess := &hlsPipeFMP4Session{
			key:           key,
			authSessionID: authSessionID,
			playSessionID: playSessionID,
			variantSig:    variantSig,
			startTicks:    startTicks,
			createdAt:     time.Now(),
			ring:          hlsruntime.NewLiveSegmentRing(r.ringOpts),
			ctx:           sessCtx,
			cancel:        sessCancel,
			started:       make(chan struct{}),
		}
		sess.touch()
		r.sessions[key] = sess
		r.sessionsActive.Store(int64(len(r.sessions)))
		r.sessionsStarted.Add(1)
		r.wg.Add(1)
		starter := r.starter
		r.mu.Unlock()

		proc, err := starter(sess.ctx, ffmpegPath, spec, sess.ring)

		sess.mu.Lock()
		sess.proc = proc
		sess.startErr = err
		wasClosed := sess.closed
		close(sess.started)
		sess.mu.Unlock()

		if err != nil {
			sess.ring.Finish(err)
			r.mu.Lock()
			if r.sessions[key] == sess {
				delete(r.sessions, key)
				r.sessionsActive.Store(int64(len(r.sessions)))
			}
			r.mu.Unlock()
			sess.cancel()
			r.wg.Done()
			return nil, err
		}

		if wasClosed {
			// sess.close() is already waiting on <-sess.started and will close proc.
			r.wg.Done()
			return nil, context.Canceled
		}

		r.wg.Done()
		sess.touch()
		return sess, nil
	}
}

// Close cancels and waits on all active pipe fMP4 producers and background
// maintenance goroutines so zero orphan FFmpeg processes survive.
func (r *hlsPipeFMP4Runtime) Close(ctx context.Context) error {
	if r == nil {
		return nil
	}
	r.closeOnce.Do(func() {
		r.mu.Lock()
		r.closed = true
		r.cancel()
		toClose := make([]*hlsPipeFMP4Session, 0, len(r.sessions))
		for k, sess := range r.sessions {
			toClose = append(toClose, sess)
			delete(r.sessions, k)
		}
		r.sessionsActive.Store(0)
		r.mu.Unlock()

		go func() {
			var closeWG sync.WaitGroup
			for _, sess := range toClose {
				closeWG.Add(1)
				go func(s *hlsPipeFMP4Session) {
					defer closeWG.Done()
					s.close()
				}(sess)
			}
			closeWG.Wait()
			r.wg.Wait()
			close(r.done)
		}()
	})
	if ctx == nil {
		<-r.done
		return nil
	}
	select {
	case <-r.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func parsePipeFMP4SegmentNumber(name string) (uint64, bool) {
	var raw string
	switch {
	case strings.HasPrefix(name, "segment-") && strings.HasSuffix(name, ".m4s"):
		raw = strings.TrimSuffix(strings.TrimPrefix(name, "segment-"), ".m4s")
	case strings.HasPrefix(name, "seg") && strings.HasSuffix(name, ".m4s"):
		raw = strings.TrimSuffix(strings.TrimPrefix(name, "seg"), ".m4s")
	case strings.HasSuffix(name, ".m4s"):
		raw = strings.TrimSuffix(name, ".m4s")
	default:
		return 0, false
	}
	if raw == "" || len(raw) > 18 {
		return 0, false
	}
	for _, ch := range raw {
		if ch < '0' || ch > '9' {
			return 0, false
		}
	}
	n, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}

func isPipeFMP4ArtifactName(name string) bool {
	if name == "main.m3u8" || name == "live.m3u8" || name == "init.mp4" {
		return true
	}
	_, ok := parsePipeFMP4SegmentNumber(name)
	return ok
}

func hlsPipeFMP4Query(session *hlsSession, token string, start int64) string {
	values := url.Values{
		"GobyHlsId":      {session.id},
		"PlaySessionId":  {session.key.scope.PlaySessionID},
		"MediaSourceId":  {session.key.scope.SourceID},
		"DeviceId":       {session.key.scope.DeviceID},
		"StartTimeTicks": {strconv.FormatInt(start, 10)},
	}
	if token != "" {
		applyHLSAuthQuery(values, token)
	}
	for name, value := range hlsVideoEncodingQuery(session) {
		values[name] = value
	}
	return values.Encode()
}

func pipeFMP4SourcePath(source library.MediaFile, session *hlsSession) string {
	if source.Item.Path != "" {
		return source.Item.Path
	}
	if session != nil {
		return session.sourceFile.Item.Path
	}
	return ""
}

func (s *Server) pipeFMP4EligibleForSession(session *hlsSession) bool {
	if s == nil || s.hls == nil || s.hls.pipeFMP4 == nil || session == nil {
		return false
	}
	if s.hls.generatedWindowsEnabledForSession(session) {
		if session.key.plan.HLS.SegmentType == "fmp4" {
			s.hls.pipeFMP4.fallbacks.Add(1)
		}
		return false
	}
	if !hlsPipeFMP4Eligible(s.cfg, session.key.plan) {
		if session.key.plan.HLS.SegmentType == "fmp4" {
			s.hls.pipeFMP4.fallbacks.Add(1)
		}
		return false
	}
	return true
}

// tryRenderPipeFMP4Playlist renders an HLS v7 fMP4 media playlist from an
// in-memory pipe fMP4 session when session is eligible. It waits for the init
// segment and first available media segment so the player receives an
// immediately playable playlist on the first request.
func (s *Server) tryRenderPipeFMP4Playlist(
	ctx context.Context,
	session *hlsSession,
	source library.MediaFile,
	resource string,
	token string,
	start int64,
	explicitStart bool,
) ([]byte, bool, error) {
	if !s.pipeFMP4EligibleForSession(session) {
		return nil, false, nil
	}
	inputPath := pipeFMP4SourcePath(source, session)
	spec, err := buildPipeFMP4Spec(inputPath, session.key.plan, start)
	if err != nil {
		s.hls.pipeFMP4.fallbacks.Add(1)
		return nil, false, nil
	}

	pipeSess, err := s.hls.pipeFMP4.ensureSession(
		ctx,
		session.id,
		session.key.scope.AuthSessionID,
		session.key.scope.PlaySessionID,
		s.cfg.FFmpegPath,
		spec,
		start,
		explicitStart,
		pipeFMP4VariantSignature(session.key.plan),
		true,
	)
	if err != nil {
		return nil, true, err
	}
	if _, err := pipeSess.ring.WaitInit(ctx); err != nil {
		return nil, true, err
	}
	snap := pipeSess.ring.Snapshot()
	if len(snap.Segments) == 0 {
		if _, err := pipeSess.ring.WaitSegment(ctx, snap.MediaSequence); err != nil && !errors.Is(err, io.EOF) {
			return nil, true, err
		}
	}
	pipeSess.touch()

	basePath := "/emby/" + resource + "/" + url.PathEscape(session.key.scope.ItemID) + "/hls2/" + session.id + "/"
	query := hlsPipeFMP4Query(session, token, pipeSess.startTicks)
	suffix := ""
	if query != "" {
		suffix = "?" + query
	}
	initURI := basePath + "init.mp4" + suffix
	playlist := pipeSess.ring.RenderMediaPlaylist(initURI, func(seq uint64) string {
		return fmt.Sprintf("%sseg%d.m4s%s", basePath, seq, suffix)
	})
	return []byte(playlist), true, nil
}

func (s *Server) writePipeFMP4Error(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, hlsruntime.ErrSegmentEvicted):
		apiError(w, r, http.StatusGone, "hls_segment_evicted", "The requested HLS segment has been evicted from the live buffer.")
	case errors.Is(err, errPipeFMP4Saturated):
		apiError(w, r, http.StatusServiceUnavailable, "hls_pipe_saturated", "The live fMP4 transcode capacity limit has been reached.")
	case errors.Is(err, transcode.ErrManagerClosed):
		apiError(w, r, http.StatusServiceUnavailable, "conversion_unavailable", "HLS conversion is unavailable.")
	case errors.Is(err, io.EOF):
		apiError(w, r, http.StatusNotFound, "hls_not_found", "The requested HLS segment is not available.")
	case errors.Is(err, context.Canceled):
		if r.Context().Err() == nil {
			apiError(w, r, http.StatusNotFound, "hls_not_found", "The HLS request was cancelled.")
		}
	default:
		apiError(w, r, http.StatusBadGateway, "hls_pipe_error", "The live fMP4 transcode stream failed.")
	}
}

func (s *Server) hlsArtifactWithPipeFMP4(audioOnly bool) http.HandlerFunc {
	fallback := s.hlsArtifactWithNativeRemux(audioOnly)
	return func(w http.ResponseWriter, r *http.Request) {
		if s.tryServeNativeRemuxArtifact(w, r, audioOnly) {
			return
		}
		if s.tryServePipeFMP4Artifact(w, r, audioOnly) {
			return
		}
		fallback(w, r)
	}
}

func (s *Server) tryServePipeFMP4Artifact(w http.ResponseWriter, r *http.Request, audioOnly bool) bool {
	if s.hls == nil || s.hls.pipeFMP4 == nil {
		return false
	}
	name := r.PathValue("Artifact")
	if !isPipeFMP4ArtifactName(name) {
		return false
	}
	values, err := hlsValues(r)
	if err != nil || values["gobyhlsproducerid"] != "" || values["gobyhlswindowgraphid"] != "" {
		return false
	}
	values["gobyhlsid"] = r.PathValue("PlaylistId")
	session, err := s.resolveExistingHLSSession(r.Context(), r, values)
	if err != nil {
		return false
	}
	if !s.pipeFMP4EligibleForSession(session) {
		return false
	}
	if _, specErr := buildPipeFMP4Spec(pipeFMP4SourcePath(library.MediaFile{}, session), session.key.plan, session.startHint); specErr != nil {
		s.hls.pipeFMP4.fallbacks.Add(1)
		return false
	}

	ctx, done, ok := s.beginHLS(w, r)
	if !ok {
		return true
	}
	defer done()

	isPlaylist := name == "main.m3u8" || name == "live.m3u8"
	if !audioOnly && isPlaylist {
		ctx, err = bindHLSStartupURL(ctx, values, r.PathValue("PlaylistId"))
		if err != nil {
			s.hlsError(w, r, err)
			return true
		}
		if startup := hlsStartupID(ctx); startup != "" {
			if err := session.checkStartupURL(startup, values); err != nil {
				s.hlsError(w, r, err)
				return true
			}
		}
	}

	principal := r.Context().Value(principalKey).(identity.Principal)
	work, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(session.ctx, cancel)
	defer func() {
		stop()
		cancel()
	}()

	source, authErr := s.authorizeNativeRemuxRequest(work, principal, session)
	if authErr != nil {
		if permanentHLSError(authErr) {
			s.retireHLSAuthorizationFailure(work, session)
		}
		if isPlaylist {
			s.logPlaybackFailure(work, "hls_source", authErr)
		}
		s.hlsError(w, r, authErr)
		return true
	}
	if (source.Item.Type == "Audio") != audioOnly {
		s.hlsError(w, r, library.ErrNotFound)
		return true
	}
	_, explicitStart := values["starttimeticks"]
	start, startErr := hlsStart(values, session.startHint, session.key.plan.DurationTicks)
	if startErr != nil {
		s.hlsError(w, r, startErr)
		return true
	}
	if id := hlsStartupID(work); id != "" && !session.hasStartupAttempt(id) {
		s.hlsError(w, r, library.ErrNotFound)
		return true
	}

	if r.Method == http.MethodHead && isPlaylist {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		return true
	}

	policyDelivered := false
	if r.Method != http.MethodHead {
		policyContext, release, policyErr := s.acquireHLSArtifactMediaPolicy(work, principal, session)
		if policyErr != nil {
			s.hlsError(w, r, policyErr)
			return true
		}
		defer release()
		work = policyContext
		defer func() {
			if work.Err() == nil && policyDelivered {
				s.touchMediaPolicy(work, principal, session.key.scope)
			} else {
				s.failHLSMediaPolicy(work, session)
			}
		}()
	}

	inputPath := pipeFMP4SourcePath(source, session)
	spec, specErr := buildPipeFMP4Spec(inputPath, session.key.plan, start)
	if specErr != nil {
		s.hlsError(w, r, specErr)
		return true
	}

	pipeSess, pipeErr := s.hls.pipeFMP4.ensureSession(
		work,
		session.id,
		session.key.scope.AuthSessionID,
		session.key.scope.PlaySessionID,
		s.cfg.FFmpegPath,
		spec,
		start,
		explicitStart,
		pipeFMP4VariantSignature(session.key.plan),
		isPlaylist,
	)
	if pipeErr != nil {
		s.writePipeFMP4Error(w, r, pipeErr)
		return true
	}

	session.mu.Lock()
	if !session.closed {
		session.accessed = time.Now()
	}
	session.mu.Unlock()

	if isPlaylist {
		if _, err := pipeSess.ring.WaitInit(work); err != nil {
			s.writePipeFMP4Error(w, r, err)
			return true
		}
		snap := pipeSess.ring.Snapshot()
		if len(snap.Segments) == 0 {
			if _, err := pipeSess.ring.WaitSegment(work, snap.MediaSequence); err != nil && !errors.Is(err, io.EOF) {
				s.writePipeFMP4Error(w, r, err)
				return true
			}
		}
		// Revalidate authorization after potentially blocking for cold start.
		if _, reauthErr := s.authorizeNativeRemuxRequest(work, principal, session); reauthErr != nil {
			if permanentHLSError(reauthErr) {
				s.retireHLSAuthorizationFailure(work, session)
			}
			s.logPlaybackFailure(work, "hls_source", reauthErr)
			s.hlsError(w, r, reauthErr)
			return true
		}
		pipeSess.touch()
		resource := "Videos"
		if audioOnly {
			resource = "Audio"
		}
		token := hlsRequestAuthToken(r)
		basePath := "/emby/" + resource + "/" + url.PathEscape(session.key.scope.ItemID) + "/hls2/" + session.id + "/"
		query := hlsPipeFMP4Query(session, token, pipeSess.startTicks)
		suffix := ""
		if query != "" {
			suffix = "?" + query
		}
		initURI := basePath + "init.mp4" + suffix
		body := []byte(pipeSess.ring.RenderMediaPlaylist(initURI, func(seq uint64) string {
			return fmt.Sprintf("%sseg%d.m4s%s", basePath, seq, suffix)
		}))
		policyDelivered = true
		writeGeneratedHLSManifest(w, r, body)
		return true
	}

	if name == "init.mp4" {
		initData, waitErr := pipeSess.ring.WaitInit(work)
		if waitErr != nil {
			s.writePipeFMP4Error(w, r, waitErr)
			return true
		}
		pipeSess.touch()
		s.hls.pipeFMP4.initServed.Add(1)
		if r.Method != http.MethodHead {
			s.hls.pipeFMP4.bytesServed.Add(uint64(len(initData)))
		}
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("Cache-Control", "private, max-age=60")
		policyDelivered = true
		http.ServeContent(w, r.WithContext(work), "init.mp4", pipeSess.createdAt, bytes.NewReader(initData))
		return true
	}

	seq, ok := parsePipeFMP4SegmentNumber(name)
	if !ok {
		s.hlsError(w, r, library.ErrNotFound)
		return true
	}
	seg, waitErr := pipeSess.ring.WaitSegment(work, seq)
	if waitErr != nil {
		s.writePipeFMP4Error(w, r, waitErr)
		return true
	}
	pipeSess.touch()
	session.mu.Lock()
	if !session.closed {
		session.lastAsked = int(seq)
		session.accessed = time.Now()
	}
	session.mu.Unlock()
	s.hls.pipeFMP4.segmentsServed.Add(1)
	if r.Method != http.MethodHead {
		s.hls.pipeFMP4.bytesServed.Add(uint64(len(seg.Data)))
	}
	w.Header().Set("Content-Type", "video/iso.segment")
	w.Header().Set("Cache-Control", "private, max-age=60")
	policyDelivered = true
	http.ServeContent(w, r.WithContext(work), name, pipeSess.createdAt, bytes.NewReader(seg.Data))
	return true
}
