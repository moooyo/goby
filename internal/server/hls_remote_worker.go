package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/moooyo/goby/internal/hlsmanifest"
	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/library"
	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/transcode"
	"github.com/moooyo/goby/internal/workerproto"
	"github.com/moooyo/goby/internal/workerruntime"
)

const (
	hlsRemoteTranscodeOffloadEnvVar  = "GOBY_REMOTE_TRANSCODE_OFFLOAD"
	hlsWorkerSourceBaseURLEnvVar     = "GOBY_WORKER_SOURCE_BASE_URL"
	defaultMaxRemoteWorkerSessions   = 32
	defaultRemoteWorkerIdleTTL       = 60 * time.Second
	defaultRemoteWorkerReapInterval  = 10 * time.Second
	defaultRemoteWorkerPollInterval  = 50 * time.Millisecond
	defaultRemoteWorkerCacheMaxBytes = 16 << 20 // 16 MiB per-session artifact cache cap
	defaultRemoteWorkerCacheMaxItems = 64
	maxRemoteWorkerPlaylistBytes     = hlsmanifest.MaxManifestBytes
	maxRemoteWorkerArtifactBytes     = 64 << 20 // 64 MiB single artifact cap
	remoteWorkerArtifactFetchTimeout = 30 * time.Second
)

var (
	errRemoteWorkerSaturated     = errors.New("remote worker hls session limit reached")
	errRemoteWorkerArtifactLimit = errors.New("remote worker artifact exceeds size limit")
	errRemoteWorkerInvalidM3U8   = errors.New("remote worker returned invalid HLS playlist")
)

// hlsRemoteTranscodeOffloadEnabled reports whether remote worker HLS transcode
// offload is enabled. Default is true; "false", "0", "off", or "no" disable it
// so operators can force local transcoding cleanly.
func hlsRemoteTranscodeOffloadEnabled() bool {
	switch strings.TrimSpace(strings.ToLower(os.Getenv(hlsRemoteTranscodeOffloadEnvVar))) {
	case "false", "0", "off", "no":
		return false
	default:
		return true
	}
}

// hlsRemoteWorkerPlanSupported reports whether plan has a single-rendition
// non-copy fMP4 HLS shape suitable for remote worker transcode offload,
// independent of current worker pool availability.
func hlsRemoteWorkerPlanSupported(plan transcode.Plan) bool {
	if plan.OutputMode != "" || plan.SourceMode != "" {
		return false
	}
	if plan.HLS.SegmentType != "fmp4" || plan.HLS.RenditionCount > 1 {
		return false
	}
	if plan.HLS.Window != (transcode.HLSWindow{}) {
		return false
	}
	if transcode.IsRemuxPlan(plan) {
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
	if plan.VideoStreamIndex >= 0 {
		switch strings.ToLower(strings.TrimSpace(plan.VideoCodec)) {
		case "", "copy", "h264", "hevc", "h265", "av1", "vp9":
		default:
			return false
		}
		if plan.VideoCodec != "copy" && plan.VideoBitDepth == 10 {
			return false
		}
	}
	if plan.AudioStreamIndex >= 0 {
		switch strings.ToLower(strings.TrimSpace(plan.AudioCodec)) {
		case "", "copy", "aac", "opus", "mp3", "ac3", "flac":
		default:
			return false
		}
	}
	return true
}

func mapPlanHardwareToWorkerBackend(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return "", true
	case "vaapi":
		return workerproto.BackendVAAPI, true
	case "qsv":
		return workerproto.BackendQSV, true
	case "nvenc", "cuda":
		return workerproto.BackendNVENC, true
	case "vulkan":
		return workerproto.BackendVulkan, true
	case "software":
		return workerproto.BackendSoftware, true
	default:
		return "", false
	}
}

func remoteWorkerVideoEncoderFor(videoCodec, backend string) string {
	switch strings.ToLower(strings.TrimSpace(videoCodec)) {
	case "", "h264":
		switch backend {
		case workerproto.BackendVAAPI:
			return "h264_vaapi"
		case workerproto.BackendNVENC:
			return "h264_nvenc"
		case workerproto.BackendQSV:
			return "h264_qsv"
		case workerproto.BackendVulkan:
			return "h264_vulkan"
		case workerproto.BackendSoftware, "":
			return "libx264"
		}
	case "hevc", "h265":
		switch backend {
		case workerproto.BackendVAAPI:
			return "hevc_vaapi"
		case workerproto.BackendNVENC:
			return "hevc_nvenc"
		case workerproto.BackendQSV:
			return "hevc_qsv"
		case workerproto.BackendVulkan:
			return "hevc_vulkan"
		case workerproto.BackendSoftware, "":
			return "libx265"
		}
	case "av1":
		switch backend {
		case workerproto.BackendVAAPI:
			return "av1_vaapi"
		case workerproto.BackendNVENC:
			return "av1_nvenc"
		case workerproto.BackendQSV:
			return "av1_qsv"
		case workerproto.BackendSoftware, "":
			return "libaom-av1"
		}
	case "vp9":
		switch backend {
		case workerproto.BackendVAAPI:
			return "vp9_vaapi"
		case workerproto.BackendQSV:
			return "vp9_qsv"
		case workerproto.BackendSoftware, "":
			return "libvpx-vp9"
		}
	}
	return ""
}

// resolveRemoteWorkerRequirements picks matching workerproto.DispatchRequirements
// for plan and checks s.HasEligibleRemoteWorker. When plan.Hardware.Encode is
// explicitly set, it strictly requires that backend and matching encoder. When
// unset, it prefers hardware-accelerated remote workers before falling back to
// software workers.
func resolveRemoteWorkerRequirements(s *Server, plan transcode.Plan) (workerproto.DispatchRequirements, bool) {
	if s == nil || s.remoteWorkers == nil {
		return workerproto.DispatchRequirements{}, false
	}
	encodesVideo := plan.VideoStreamIndex >= 0 && plan.VideoCodec != "copy"
	explicitBackend, ok := mapPlanHardwareToWorkerBackend(plan.Hardware.Encode)
	if !ok {
		return workerproto.DispatchRequirements{}, false
	}

	if explicitBackend != "" {
		req := workerproto.DispatchRequirements{
			Kind:            workerproto.JobKindTranscode,
			RequiredBackend: explicitBackend,
		}
		if encodesVideo {
			enc := remoteWorkerVideoEncoderFor(plan.VideoCodec, explicitBackend)
			if enc == "" {
				return workerproto.DispatchRequirements{}, false
			}
			req.RequiredEncoder = enc
		}
		return req, s.HasEligibleRemoteWorker(req)
	}

	if encodesVideo {
		preferredBackends := []string{
			workerproto.BackendNVENC,
			workerproto.BackendVAAPI,
			workerproto.BackendQSV,
			workerproto.BackendVulkan,
			workerproto.BackendSoftware,
		}
		for _, backend := range preferredBackends {
			enc := remoteWorkerVideoEncoderFor(plan.VideoCodec, backend)
			if enc == "" {
				continue
			}
			req := workerproto.DispatchRequirements{
				Kind:            workerproto.JobKindTranscode,
				RequiredBackend: backend,
				RequiredEncoder: enc,
			}
			if s.HasEligibleRemoteWorker(req) {
				return req, true
			}
		}
		return workerproto.DispatchRequirements{}, false
	}

	req := workerproto.DispatchRequirements{
		Kind: workerproto.JobKindTranscode,
	}
	return req, s.HasEligibleRemoteWorker(req)
}

// hlsRemoteWorkerEligible reports whether s and plan are eligible for remote
// goby-worker HLS fMP4 transcode offload.
func hlsRemoteWorkerEligible(s *Server, plan transcode.Plan) bool {
	if !hlsRemoteTranscodeOffloadEnabled() {
		return false
	}
	if s == nil || s.remoteWorkers == nil {
		return false
	}
	if !hlsRemoteWorkerPlanSupported(plan) {
		return false
	}
	_, ok := resolveRemoteWorkerRequirements(s, plan)
	return ok
}

func resolveRemoteWorkerSourceBaseURL(s *Server, r *http.Request) string {
	if raw := strings.TrimSpace(os.Getenv(hlsWorkerSourceBaseURLEnvVar)); raw != "" {
		return strings.TrimRight(raw, "/")
	}
	if r != nil && strings.TrimSpace(r.Host) != "" {
		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		} else if r.URL != nil && (r.URL.Scheme == "http" || r.URL.Scheme == "https") {
			scheme = r.URL.Scheme
		}
		candidate := scheme + "://" + strings.TrimSpace(r.Host)
		if _, err := parseRemoteSourceBaseURL(candidate); err == nil {
			return candidate
		}
	}
	if s != nil {
		if pub := strings.TrimRight(strings.TrimSpace(s.cfg.PublicURL), "/"); pub != "" {
			if _, err := parseRemoteSourceBaseURL(pub); err == nil {
				return pub
			}
		}
		if listen := strings.TrimSpace(s.cfg.ListenAddress); listen != "" {
			if candidate := listenAddrToHTTPOrigin(listen); candidate != "" {
				if _, err := parseRemoteSourceBaseURL(candidate); err == nil {
					return candidate
				}
			}
		}
	}
	return ""
}

func listenAddrToHTTPOrigin(listen string) string {
	host, port, err := net.SplitHostPort(listen)
	if err != nil || port == "" {
		return ""
	}
	switch strings.TrimSpace(host) {
	case "", "0.0.0.0", "::":
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, port)
}

func buildRemoteWorkerTranscodePlan(plan transcode.Plan, startTicks int64, req workerproto.DispatchRequirements) (workerruntime.TranscodePlan, error) {
	if startTicks < 0 {
		return workerruntime.TranscodePlan{}, fmt.Errorf("%w: negative start ticks", transcode.ErrInvalidPlan)
	}
	segSeconds := plan.SegmentSeconds
	if segSeconds <= 0 {
		segSeconds = 3
	} else if segSeconds > 10 {
		segSeconds = 10
	}

	videoCodec := "none"
	if plan.VideoStreamIndex >= 0 {
		videoCodec = strings.ToLower(strings.TrimSpace(plan.VideoCodec))
		if videoCodec == "" {
			videoCodec = "h264"
		}
	}
	audioCodec := "none"
	if plan.AudioStreamIndex >= 0 {
		audioCodec = strings.ToLower(strings.TrimSpace(plan.AudioCodec))
		if audioCodec == "" {
			audioCodec = "aac"
		}
	}

	var videoBitrateK int
	if plan.VideoBitrate > 0 && videoCodec != "copy" && videoCodec != "none" {
		videoBitrateK = int(plan.VideoBitrate / 1000)
		if videoBitrateK < 1 {
			videoBitrateK = 1
		} else if videoBitrateK > 200000 {
			videoBitrateK = 200000
		}
	}
	var audioBitrateK int
	if plan.AudioBitrate > 0 && audioCodec != "copy" && audioCodec != "none" {
		audioBitrateK = int(plan.AudioBitrate / 1000)
		if audioBitrateK < 1 {
			audioBitrateK = 1
		} else if audioBitrateK > 2048 {
			audioBitrateK = 2048
		}
	}

	var startSec, totalDurSec float64
	if startTicks > 0 {
		startSec = float64(startTicks) / float64(media.TicksPerSecond)
	}
	if plan.DurationTicks > startTicks {
		totalDurSec = float64(plan.DurationTicks-startTicks) / float64(media.TicksPerSecond)
		const maxDurSec = 7 * 24 * 3600
		if totalDurSec > maxDurSec {
			totalDurSec = maxDurSec
		}
	}

	width, height := plan.Width, plan.Height
	if videoCodec == "copy" || videoCodec == "none" {
		width, height = 0, 0
	}

	return workerruntime.TranscodePlan{
		Container:      "fmp4",
		OutputMode:     workerruntime.TranscodeOutputModeHLSFMP4,
		SegmentSeconds: segSeconds,
		VideoCodec:     videoCodec,
		AudioCodec:     audioCodec,
		VideoBitrateK:  videoBitrateK,
		AudioBitrateK:  audioBitrateK,
		Width:          width,
		Height:         height,
		StartSeconds:   startSec,
		TotalDurationS: totalDurSec,
		Preset:         pipeFMP4VideoPreset(plan),
		Backend:        req.RequiredBackend,
		Encoder:        req.RequiredEncoder,
		OutputFilename: "main.m3u8",
	}, nil
}

func remoteWorkerVariantSignature(plan transcode.Plan) string {
	return fmt.Sprintf("v=%d:%s:%dx%d:%d:%s:%s|a=%d:%s:%d|s=%d",
		plan.VideoStreamIndex, plan.VideoCodec, plan.Width, plan.Height, plan.VideoBitrate, pipeFMP4VideoPreset(plan), plan.Hardware.Encode,
		plan.AudioStreamIndex, plan.AudioCodec, plan.AudioBitrate, plan.SegmentSeconds)
}

func isRemoteWorkerArtifactName(name string) bool {
	if validateRemoteArtifactName(name) != nil {
		return false
	}
	if name == "main.m3u8" || name == "live.m3u8" || name == "init.mp4" {
		return true
	}
	_, ok := parsePipeFMP4SegmentNumber(name)
	return ok
}

// hlsRemoteWorkerMetricsSnapshot is a point-in-time snapshot of remote worker
// HLS transcode offload counters for OpenMetrics export.
type hlsRemoteWorkerMetricsSnapshot struct {
	Dispatched      uint64
	Active          int64
	ArtifactsServed uint64
	Fallbacks       uint64
	Errors          uint64
}

type remoteArtifactFetch struct {
	done chan struct{}
	data []byte
	err  error
}

type boundedBytesWriter struct {
	buf      bytes.Buffer
	maxBytes int64
}

func (b *boundedBytesWriter) Write(p []byte) (int, error) {
	if int64(b.buf.Len())+int64(len(p)) > b.maxBytes {
		return 0, errRemoteWorkerArtifactLimit
	}
	return b.buf.Write(p)
}

type hlsRemoteWorkerSession struct {
	key           string
	authSessionID string
	playSessionID string
	variantSig    string
	startTicks    int64
	createdAt     time.Time

	lastAccess atomic.Int64

	ctx         context.Context
	cancel      context.CancelFunc
	handleReady chan struct{}
	ready       chan struct{}
	closeOnce   sync.Once

	mu            sync.Mutex
	handle        *RemoteJobHandle
	rawPlaylist   string
	readyErr      error
	closed        bool
	initData      []byte
	cache         map[string][]byte
	cacheOrder    []string
	cacheBytes    int64
	maxCacheBytes int64
	maxCacheItems int
	inFlight      map[string]*remoteArtifactFetch
}

func (s *hlsRemoteWorkerSession) touch() {
	s.lastAccess.Store(time.Now().UnixNano())
}

func (s *hlsRemoteWorkerSession) isClosed() bool {
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	return closed
}

// close cancels the session context, waits for any concurrent DispatchRemoteJob
// call to record its handle, and cancels + deletes the remote lease so zero
// remote worker slots or artifact directories leak.
func (s *hlsRemoteWorkerSession) close() {
	if s == nil {
		return
	}
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		s.cancel()
		handleReady := s.handleReady
		s.mu.Unlock()

		<-handleReady

		s.mu.Lock()
		handle := s.handle
		s.mu.Unlock()

		if handle != nil {
			cleanCtx, cancel := context.WithTimeout(context.Background(), remoteJobCancelCleanupTimeout+remoteJobDeleteCleanupTimeout)
			defer cancel()
			_ = handle.Cancel(cleanCtx)
			_ = handle.Cleanup(cleanCtx)
		}
	})
}

func (s *hlsRemoteWorkerSession) fetchArtifact(ctx context.Context, name string) ([]byte, error) {
	if s == nil {
		return nil, context.Canceled
	}
	if err := validateRemoteArtifactName(name); err != nil {
		return nil, err
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, context.Canceled
	}
	if name == "init.mp4" && len(s.initData) > 0 {
		data := s.initData
		s.mu.Unlock()
		s.touch()
		return data, nil
	}
	if cached, ok := s.cache[name]; ok {
		s.mu.Unlock()
		s.touch()
		return cached, nil
	}
	if inflight, ok := s.inFlight[name]; ok {
		s.mu.Unlock()
		select {
		case <-inflight.done:
			if inflight.err == nil {
				s.touch()
			}
			return inflight.data, inflight.err
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-s.ctx.Done():
			return nil, context.Canceled
		}
	}
	handle := s.handle
	if handle == nil {
		s.mu.Unlock()
		return nil, transcode.ErrJobNotFound
	}
	call := &remoteArtifactFetch{done: make(chan struct{})}
	if s.inFlight == nil {
		s.inFlight = make(map[string]*remoteArtifactFetch)
	}
	s.inFlight[name] = call
	s.mu.Unlock()

	fetchCtx, cancel := context.WithTimeout(s.ctx, remoteWorkerArtifactFetchTimeout)
	var dst boundedBytesWriter
	dst.maxBytes = maxRemoteWorkerArtifactBytes
	_, fetchErr := handle.FetchArtifact(fetchCtx, name, &dst)
	cancel()

	var data []byte
	if fetchErr == nil {
		data = dst.buf.Bytes()
	}

	s.mu.Lock()
	delete(s.inFlight, name)
	if fetchErr == nil && !s.closed {
		s.storeCacheLocked(name, data)
	}
	call.data = data
	call.err = fetchErr
	close(call.done)
	s.mu.Unlock()

	if fetchErr != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fetchErr
	}
	s.touch()
	return data, nil
}

func (s *hlsRemoteWorkerSession) storeCacheLocked(name string, data []byte) {
	if name == "init.mp4" {
		if int64(len(data)) <= s.maxCacheBytes {
			s.initData = data
		}
		return
	}
	size := int64(len(data))
	if size <= 0 || size > s.maxCacheBytes || s.maxCacheItems <= 0 {
		return
	}
	if s.cache == nil {
		s.cache = make(map[string][]byte)
	}
	if prev, exists := s.cache[name]; exists {
		s.cacheBytes -= int64(len(prev))
		s.cache[name] = data
		s.cacheBytes += size
		return
	}
	for len(s.cacheOrder) > 0 && (len(s.cache) >= s.maxCacheItems || s.cacheBytes+size > s.maxCacheBytes) {
		oldest := s.cacheOrder[0]
		s.cacheOrder = s.cacheOrder[1:]
		if evicted, ok := s.cache[oldest]; ok {
			s.cacheBytes -= int64(len(evicted))
			delete(s.cache, oldest)
		}
	}
	if s.cacheBytes+size <= s.maxCacheBytes && len(s.cache) < s.maxCacheItems {
		s.cache[name] = data
		s.cacheOrder = append(s.cacheOrder, name)
		s.cacheBytes += size
	}
}

type hlsRemoteWorkerRuntimeOptions struct {
	maxSessions   int
	idleTTL       time.Duration
	reapInterval  time.Duration
	pollInterval  time.Duration
	maxCacheBytes int64
	maxCacheItems int
}

// hlsRemoteWorkerRuntime manages active remote goby-worker HLS transcode
// sessions, handling singleflight dispatch/completion, seek/variant replacement,
// idle reaping, bounded artifact caching, and leak-free shutdown.
type hlsRemoteWorkerRuntime struct {
	ctx           context.Context
	cancel        context.CancelFunc
	maxSessions   int
	idleTTL       time.Duration
	reapInterval  time.Duration
	pollInterval  time.Duration
	maxCacheBytes int64
	maxCacheItems int

	mu       sync.Mutex
	sessions map[string]*hlsRemoteWorkerSession
	closed   bool

	wg        sync.WaitGroup
	closeOnce sync.Once
	done      chan struct{}

	dispatched      atomic.Uint64
	active          atomic.Int64
	artifactsServed atomic.Uint64
	fallbacks       atomic.Uint64
	errors          atomic.Uint64
}

func newHLSRemoteWorkerRuntime(opts ...hlsRemoteWorkerRuntimeOptions) *hlsRemoteWorkerRuntime {
	var cfg hlsRemoteWorkerRuntimeOptions
	if len(opts) > 0 {
		cfg = opts[0]
	}
	if cfg.maxSessions <= 0 {
		cfg.maxSessions = defaultMaxRemoteWorkerSessions
	}
	if cfg.idleTTL <= 0 {
		cfg.idleTTL = defaultRemoteWorkerIdleTTL
	}
	if cfg.reapInterval <= 0 {
		cfg.reapInterval = defaultRemoteWorkerReapInterval
	}
	if cfg.pollInterval <= 0 {
		cfg.pollInterval = defaultRemoteWorkerPollInterval
	}
	if cfg.maxCacheBytes <= 0 {
		cfg.maxCacheBytes = defaultRemoteWorkerCacheMaxBytes
	}
	if cfg.maxCacheItems <= 0 {
		cfg.maxCacheItems = defaultRemoteWorkerCacheMaxItems
	}
	ctx, cancel := context.WithCancel(context.Background())
	rt := &hlsRemoteWorkerRuntime{
		ctx:           ctx,
		cancel:        cancel,
		maxSessions:   cfg.maxSessions,
		idleTTL:       cfg.idleTTL,
		reapInterval:  cfg.reapInterval,
		pollInterval:  cfg.pollInterval,
		maxCacheBytes: cfg.maxCacheBytes,
		maxCacheItems: cfg.maxCacheItems,
		sessions:      make(map[string]*hlsRemoteWorkerSession),
		done:          make(chan struct{}),
	}
	rt.wg.Add(1)
	go rt.reapLoop()
	return rt
}

func (r *hlsRemoteWorkerRuntime) reapLoop() {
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

func (r *hlsRemoteWorkerRuntime) reapIdle(now time.Time) {
	if r == nil {
		return
	}
	cutoff := now.Add(-r.idleTTL).UnixNano()
	r.mu.Lock()
	var expired []*hlsRemoteWorkerSession
	for k, sess := range r.sessions {
		if sess.lastAccess.Load() < cutoff {
			expired = append(expired, sess)
			delete(r.sessions, k)
		}
	}
	if len(expired) > 0 {
		r.active.Store(int64(len(r.sessions)))
	}
	r.mu.Unlock()

	for _, sess := range expired {
		sess.close()
	}
}

func (r *hlsRemoteWorkerRuntime) metrics() hlsRemoteWorkerMetricsSnapshot {
	if r == nil {
		return hlsRemoteWorkerMetricsSnapshot{}
	}
	return hlsRemoteWorkerMetricsSnapshot{
		Dispatched:      r.dispatched.Load(),
		Active:          r.active.Load(),
		ArtifactsServed: r.artifactsServed.Load(),
		Fallbacks:       r.fallbacks.Load(),
		Errors:          r.errors.Load(),
	}
}

func (r *hlsRemoteWorkerRuntime) hasSession(key string) bool {
	if r == nil || key == "" {
		return false
	}
	r.mu.Lock()
	_, ok := r.sessions[key]
	r.mu.Unlock()
	return ok
}

func (r *hlsRemoteWorkerRuntime) getSession(key string) *hlsRemoteWorkerSession {
	if r == nil || key == "" {
		return nil
	}
	r.mu.Lock()
	sess := r.sessions[key]
	r.mu.Unlock()
	return sess
}

func (r *hlsRemoteWorkerRuntime) scheduleCloseLocked(sess *hlsRemoteWorkerSession) {
	if sess == nil {
		return
	}
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		sess.close()
	}()
}

// stopSessionAsync immediately removes key from the active registry and cancels
// & deletes its remote lease in a Close()-joined goroutine so callers holding
// outer runtime/session mutexes never block on network RPCs.
func (r *hlsRemoteWorkerRuntime) stopSessionAsync(key string) {
	if r == nil || key == "" {
		return
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	if sess := r.sessions[key]; sess != nil {
		delete(r.sessions, key)
		r.active.Store(int64(len(r.sessions)))
		r.scheduleCloseLocked(sess)
	}
	r.mu.Unlock()
}

// stopPlaybackAsync removes and closes all remote worker sessions matching
// (authSessionID, playSessionID).
func (r *hlsRemoteWorkerRuntime) stopPlaybackAsync(authSessionID, playSessionID string) {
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
	r.active.Store(int64(len(r.sessions)))
	r.mu.Unlock()
}

// ensureSession returns a ready remote worker HLS session for key, startTicks,
// and variantSig. Seeking or changing variant synchronously cancels and cleans
// up the superseded remote lease before dispatching the replacement so worker
// slots are freed immediately.
func (r *hlsRemoteWorkerRuntime) ensureSession(
	ctx context.Context,
	s *Server,
	key string,
	authSessionID string,
	playSessionID string,
	startTicks int64,
	explicitStart bool,
	variantSig string,
	remoteReq RemoteJobRequest,
) (*hlsRemoteWorkerSession, bool, error) {
	if r == nil {
		return nil, false, transcode.ErrManagerClosed
	}

	for {
		r.mu.Lock()
		if r.closed {
			r.mu.Unlock()
			return nil, false, transcode.ErrManagerClosed
		}

		var superseded []*hlsRemoteWorkerSession
		if existing := r.sessions[key]; existing != nil {
			startMatch := !explicitStart || existing.startTicks == startTicks
			variantMatch := existing.variantSig == variantSig
			if startMatch && variantMatch && !existing.isClosed() {
				existing.touch()
				ready := existing.ready
				r.mu.Unlock()

				select {
				case <-ready:
				case <-ctx.Done():
					return nil, false, ctx.Err()
				}

				existing.mu.Lock()
				readyErr := existing.readyErr
				closed := existing.closed
				existing.mu.Unlock()
				if closed {
					continue
				}
				if readyErr != nil {
					return nil, false, readyErr
				}
				existing.touch()
				return existing, false, nil
			}
			delete(r.sessions, key)
			superseded = append(superseded, existing)
		}

		if authSessionID != "" && playSessionID != "" {
			for k, other := range r.sessions {
				if k != key && other.authSessionID == authSessionID && other.playSessionID == playSessionID {
					delete(r.sessions, k)
					superseded = append(superseded, other)
				}
			}
		}

		if len(superseded) > 0 {
			r.active.Store(int64(len(r.sessions)))
			r.mu.Unlock()
			for _, old := range superseded {
				old.close()
			}
			continue
		}

		if remoteReq.JobKind == "" {
			r.mu.Unlock()
			return nil, true, ErrNoRemoteWorkerAvailable
		}

		if len(r.sessions) >= r.maxSessions {
			r.mu.Unlock()
			return nil, true, errRemoteWorkerSaturated
		}

		sessCtx, sessCancel := context.WithCancel(r.ctx)
		sess := &hlsRemoteWorkerSession{
			key:           key,
			authSessionID: authSessionID,
			playSessionID: playSessionID,
			variantSig:    variantSig,
			startTicks:    startTicks,
			createdAt:     time.Now(),
			ctx:           sessCtx,
			cancel:        sessCancel,
			handleReady:   make(chan struct{}),
			ready:         make(chan struct{}),
			maxCacheBytes: r.maxCacheBytes,
			maxCacheItems: r.maxCacheItems,
		}
		sess.touch()
		r.sessions[key] = sess
		r.active.Store(int64(len(r.sessions)))
		r.wg.Add(1)
		pollInterval := r.pollInterval
		r.mu.Unlock()

		// Execute dispatch, completion wait, and initial main.m3u8 fetch.
		fallbackEligible, err := r.prepareSession(ctx, s, sess, remoteReq, pollInterval)
		r.wg.Done()
		if err != nil {
			return nil, fallbackEligible, err
		}
		sess.touch()
		return sess, false, nil
	}
}

func (r *hlsRemoteWorkerRuntime) prepareSession(
	ctx context.Context,
	s *Server,
	sess *hlsRemoteWorkerSession,
	remoteReq RemoteJobRequest,
	pollInterval time.Duration,
) (fallbackEligible bool, retErr error) {
	dispatchCtx, cancelDispatch := context.WithCancel(sess.ctx)
	stopReqCancel := context.AfterFunc(ctx, cancelDispatch)
	defer func() {
		stopReqCancel()
		cancelDispatch()
	}()

	if remoteReq.PollInterval <= 0 {
		remoteReq.PollInterval = pollInterval
	}

	var handle *RemoteJobHandle
	var err error
	if dispatchCtx.Err() != nil {
		err = dispatchCtx.Err()
	} else {
		// Keep the submit RPC decoupled from dispatchCtx so a concurrent Close()
		// or request cancellation cannot drop the returned LeaseID after the remote
		// worker has already accepted and started executing the job.
		submitCtx, cancelSubmit := context.WithTimeout(context.Background(), remoteJobCancelCleanupTimeout)
		handle, err = s.DispatchRemoteJob(submitCtx, remoteReq)
		cancelSubmit()
	}

	sess.mu.Lock()
	sess.handle = handle
	wasClosed := sess.closed
	close(sess.handleReady)
	sess.mu.Unlock()

	cleanupFailed := func(err error, canFallback bool) (bool, error) {
		r.mu.Lock()
		if r.sessions[sess.key] == sess {
			delete(r.sessions, sess.key)
			r.active.Store(int64(len(r.sessions)))
		}
		r.mu.Unlock()

		sess.mu.Lock()
		sess.readyErr = err
		close(sess.ready)
		sess.mu.Unlock()

		sess.close()
		return canFallback, err
	}

	if err != nil {
		canFallback := ctx.Err() == nil && !wasClosed
		if !errors.Is(err, ErrNoRemoteWorkerAvailable) && !errors.Is(err, ErrRemoteWorkersDisabled) && ctx.Err() == nil {
			r.errors.Add(1)
		}
		return cleanupFailed(err, canFallback)
	}

	r.dispatched.Add(1)

	if wasClosed || dispatchCtx.Err() != nil {
		return cleanupFailed(context.Canceled, false)
	}

	status, waitErr := handle.Wait(dispatchCtx, nil)
	if waitErr != nil {
		canFallback := ctx.Err() == nil && !sess.isClosed()
		if ctx.Err() == nil && !errors.Is(waitErr, context.Canceled) {
			r.errors.Add(1)
		}
		return cleanupFailed(waitErr, canFallback)
	}
	if status.State != workerproto.JobStateCompleted {
		r.errors.Add(1)
		execErr := fmt.Errorf("remote worker job %s ended in state %s (code=%s)", handle.LeaseID, status.State, status.ErrorCode)
		return cleanupFailed(execErr, ctx.Err() == nil && !sess.isClosed())
	}

	var playlistBuf boundedBytesWriter
	playlistBuf.maxBytes = maxRemoteWorkerPlaylistBytes
	if _, fetchErr := handle.FetchArtifact(dispatchCtx, "main.m3u8", &playlistBuf); fetchErr != nil {
		canFallback := ctx.Err() == nil && !sess.isClosed()
		if ctx.Err() == nil {
			r.errors.Add(1)
		}
		return cleanupFailed(fetchErr, canFallback)
	}
	rawPlaylist := playlistBuf.buf.String()
	if !strings.HasPrefix(strings.TrimSpace(rawPlaylist), "#EXTM3U") {
		r.errors.Add(1)
		return cleanupFailed(errRemoteWorkerInvalidM3U8, ctx.Err() == nil && !sess.isClosed())
	}

	sess.mu.Lock()
	if sess.closed {
		sess.readyErr = context.Canceled
		close(sess.ready)
		sess.mu.Unlock()
		return false, context.Canceled
	}
	sess.rawPlaylist = rawPlaylist
	close(sess.ready)
	sess.mu.Unlock()
	return false, nil
}

// Close cancels and deletes all active remote worker leases and waits for
// background maintenance and cleanup goroutines so zero worker slots leak.
func (r *hlsRemoteWorkerRuntime) Close(ctx context.Context) error {
	if r == nil {
		return nil
	}
	r.closeOnce.Do(func() {
		r.mu.Lock()
		r.closed = true
		r.cancel()
		toClose := make([]*hlsRemoteWorkerSession, 0, len(r.sessions))
		for k, sess := range r.sessions {
			toClose = append(toClose, sess)
			delete(r.sessions, k)
		}
		r.active.Store(0)
		r.mu.Unlock()

		go func() {
			var closeWG sync.WaitGroup
			for _, sess := range toClose {
				closeWG.Add(1)
				go func(rs *hlsRemoteWorkerSession) {
					defer closeWG.Done()
					rs.close()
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

func (s *Server) hlsRemoteWorkerQuery(session *hlsSession, basePath, token string, start int64) string {
	values := url.Values{
		"GobyHlsId":      {session.id},
		"PlaySessionId":  {session.key.scope.PlaySessionID},
		"MediaSourceId":  {session.key.scope.SourceID},
		"DeviceId":       {session.key.scope.DeviceID},
		"StartTimeTicks": {strconv.FormatInt(start, 10)},
	}
	for name, value := range hlsVideoEncodingQuery(session) {
		values[name] = value
	}
	if s != nil && s.mediaTickets != nil && session.key.scope.AuthSessionID != "" && session.key.scope.ItemID != "" && isSafeMediaTicketPath(basePath) {
		if ticket, err := s.mediaTickets.Issue(MediaTicketClaims{
			SessionID:  session.key.scope.AuthSessionID,
			UserID:     session.key.scope.UserID,
			ItemID:     session.key.scope.ItemID,
			PathPrefix: basePath,
		}, mediaTicketDefaultTTL); err == nil && ticket != "" {
			values.Del("api_key")
			values.Set(MediaTicketQueryParam, ticket)
			return values.Encode()
		}
	}
	if token != "" {
		applyHLSAuthQuery(values, token)
	}
	return values.Encode()
}

func (s *Server) rewriteRemoteWorkerPlaylist(session *hlsSession, resource, token string, startTicks int64, rawPlaylist string) ([]byte, error) {
	basePath := "/emby/" + resource + "/" + url.PathEscape(session.key.scope.ItemID) + "/hls2/" + session.id + "/"
	query := s.hlsRemoteWorkerQuery(session, basePath, token, startTicks)
	suffix := ""
	if query != "" {
		suffix = "?" + query
	}
	rewritten, err := hlsmanifest.RewritePlaylistURIs(rawPlaylist, func(uri string) (string, error) {
		clean := strings.TrimSpace(uri)
		if !isRemoteWorkerArtifactName(clean) {
			return "", errRemoteWorkerInvalidM3U8
		}
		return basePath + clean + suffix, nil
	})
	if err != nil {
		return nil, err
	}
	return []byte(rewritten), nil
}

func (s *Server) buildRemoteWorkerHLSJobRequest(
	r *http.Request,
	session *hlsSession,
	resource string,
	start int64,
	req workerproto.DispatchRequirements,
) (RemoteJobRequest, error) {
	plan, err := buildRemoteWorkerTranscodePlan(session.key.plan, start, req)
	if err != nil {
		return RemoteJobRequest{}, err
	}
	planJSON, err := json.Marshal(plan)
	if err != nil {
		return RemoteJobRequest{}, err
	}

	sourceBaseURL := resolveRemoteWorkerSourceBaseURL(s, r)
	if sourceBaseURL == "" {
		return RemoteJobRequest{}, fmt.Errorf("%w: unable to determine worker source base URL", ErrRemoteJobInvalidRequest)
	}

	mediaPath := "/emby/" + resource + "/" + url.PathEscape(session.key.scope.ItemID) + "/stream?Static=true"
	if session.key.scope.SourceID != "" {
		mediaPath += "&MediaSourceId=" + url.QueryEscape(session.key.scope.SourceID)
	}

	jobReq := RemoteJobRequest{
		JobKind:         workerproto.JobKindTranscode,
		ItemID:          session.key.scope.ItemID,
		MediaSourcePath: mediaPath,
		SourceBaseURL:   sourceBaseURL,
		SessionID:       session.key.scope.AuthSessionID,
		UserID:          session.key.scope.UserID,
		PlanJSON:        planJSON,
	}
	if req.RequiredBackend != "" {
		jobReq.RequiredBackends = []string{req.RequiredBackend}
	}
	if req.RequiredEncoder != "" {
		jobReq.RequiredEncoders = []string{req.RequiredEncoder}
	}
	return jobReq, nil
}

func (s *Server) remoteWorkerEligibleForSession(session *hlsSession) (workerproto.DispatchRequirements, bool, bool) {
	if s == nil || s.hls == nil || s.hls.remoteWorker == nil || session == nil {
		return workerproto.DispatchRequirements{}, false, false
	}
	plan := session.key.plan
	if !hlsRemoteWorkerPlanSupported(plan) {
		return workerproto.DispatchRequirements{}, false, false
	}
	if s.hls.generatedWindowsEnabledForSession(session) {
		return workerproto.DispatchRequirements{}, false, true
	}
	if !hlsRemoteTranscodeOffloadEnabled() {
		return workerproto.DispatchRequirements{}, false, true
	}
	if s.remoteWorkers == nil {
		return workerproto.DispatchRequirements{}, false, true
	}
	req, ok := resolveRemoteWorkerRequirements(s, plan)
	if !ok {
		return workerproto.DispatchRequirements{}, false, true
	}
	return req, true, false
}

// tryRenderRemoteWorkerHLSPlaylist offloads a single-rendition non-copy fMP4
// HLS transcode to an eligible remote goby-worker when available, waits for
// main.m3u8, and returns a rewritten playlist pointing to /emby/{resource}/
// {ItemId}/hls2/{PlaylistId}/{Artifact}?goby_ticket=.... When no worker is
// eligible, offload is disabled, or dispatch fails before response commit, it
// increments fallbacks and returns (nil, false, nil) so callers transparently
// fall back to local pipeFMP4 / disk HLS.
func (s *Server) tryRenderRemoteWorkerHLSPlaylist(
	ctx context.Context,
	r *http.Request,
	session *hlsSession,
	source library.MediaFile,
	resource string,
	token string,
	start int64,
	explicitStart bool,
) ([]byte, bool, error) {
	if s == nil || s.hls == nil || s.hls.remoteWorker == nil || session == nil {
		return nil, false, nil
	}

	hasRemote := s.hls.remoteWorker.hasSession(session.id)
	req, eligible, recordFallback := s.remoteWorkerEligibleForSession(session)
	if !eligible && !hasRemote {
		if recordFallback {
			s.hls.remoteWorker.fallbacks.Add(1)
		}
		return nil, false, nil
	}

	var remoteReq RemoteJobRequest
	if eligible {
		var err error
		remoteReq, err = s.buildRemoteWorkerHLSJobRequest(r, session, resource, start, req)
		if err != nil && !hasRemote {
			s.hls.remoteWorker.fallbacks.Add(1)
			return nil, false, nil
		}
	}

	remoteSess, fallbackEligible, err := s.hls.remoteWorker.ensureSession(
		ctx,
		s,
		session.id,
		session.key.scope.AuthSessionID,
		session.key.scope.PlaySessionID,
		start,
		explicitStart,
		remoteWorkerVariantSignature(session.key.plan),
		remoteReq,
	)
	if err != nil {
		if fallbackEligible && ctx.Err() == nil {
			s.hls.remoteWorker.fallbacks.Add(1)
			return nil, false, nil
		}
		return nil, true, err
	}

	remoteSess.mu.Lock()
	rawPlaylist := remoteSess.rawPlaylist
	remoteSess.mu.Unlock()

	body, err := s.rewriteRemoteWorkerPlaylist(session, resource, token, remoteSess.startTicks, rawPlaylist)
	if err != nil {
		s.hls.remoteWorker.errors.Add(1)
		s.hls.remoteWorker.stopSessionAsync(session.id)
		if ctx.Err() == nil {
			s.hls.remoteWorker.fallbacks.Add(1)
			return nil, false, nil
		}
		return nil, true, err
	}
	return body, true, nil
}

func (s *Server) writeRemoteWorkerHLSError(w http.ResponseWriter, r *http.Request, err error) {
	var httpErr *workerproto.HTTPError
	switch {
	case errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusNotFound:
		apiError(w, r, http.StatusNotFound, "hls_not_found", "The requested HLS segment is not available.")
	case errors.Is(err, errRemoteWorkerSaturated):
		apiError(w, r, http.StatusServiceUnavailable, "hls_remote_saturated", "The remote worker HLS capacity limit has been reached.")
	case errors.Is(err, transcode.ErrManagerClosed):
		apiError(w, r, http.StatusServiceUnavailable, "conversion_unavailable", "HLS conversion is unavailable.")
	case errors.Is(err, transcode.ErrJobNotFound):
		apiError(w, r, http.StatusNotFound, "hls_not_found", "The HLS resource is no longer available.")
	case errors.Is(err, context.Canceled):
		if r.Context().Err() == nil {
			apiError(w, r, http.StatusNotFound, "hls_not_found", "The HLS request was cancelled.")
		}
	default:
		apiError(w, r, http.StatusBadGateway, "hls_remote_worker_error", "The remote worker HLS transcode stream failed.")
	}
}

// hlsArtifactWithRemoteWorker serves /emby/{Videos|Audio}/{Id}/hls2/{PlaylistId}/{Artifact}
// by checking zero-FFmpeg nativeRemux first, then remote goby-worker offload,
// and finally falling back to local pipeFMP4 / disk HLS.
func (s *Server) hlsArtifactWithRemoteWorker(audioOnly bool) http.HandlerFunc {
	fallback := s.hlsArtifactWithPipeFMP4(audioOnly)
	return func(w http.ResponseWriter, r *http.Request) {
		if s.tryServeNativeRemuxArtifact(w, r, audioOnly) {
			return
		}
		if s.tryServeRemoteWorkerArtifact(w, r, audioOnly) {
			return
		}
		fallback(w, r)
	}
}

func (s *Server) tryServeRemoteWorkerArtifact(w http.ResponseWriter, r *http.Request, audioOnly bool) bool {
	if s.hls == nil || s.hls.remoteWorker == nil {
		return false
	}
	name := r.PathValue("Artifact")
	if !isRemoteWorkerArtifactName(name) {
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

	isPlaylist := name == "main.m3u8" || name == "live.m3u8"
	hasRemote := s.hls.remoteWorker.hasSession(session.id)
	var (
		dispatchReq    workerproto.DispatchRequirements
		eligible       bool
		recordFallback bool
	)
	if !hasRemote {
		if !isPlaylist {
			// Segment/init requests only belong to remoteWorker if a remote
			// session was already established for this playlist.
			return false
		}
		dispatchReq, eligible, recordFallback = s.remoteWorkerEligibleForSession(session)
		if !eligible {
			if recordFallback {
				s.hls.remoteWorker.fallbacks.Add(1)
			}
			return false
		}
	} else if isPlaylist {
		// Recompute requirements in case a seek/variant switch requires a new dispatch.
		dispatchReq, eligible, _ = s.remoteWorkerEligibleForSession(session)
	}

	ctx, done, ok := s.beginHLS(w, r)
	if !ok {
		return true
	}
	defer done()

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
	fallBackToLocal := false
	if r.Method != http.MethodHead {
		policyContext, release, policyErr := s.acquireHLSArtifactMediaPolicy(work, principal, session)
		if policyErr != nil {
			s.hlsError(w, r, policyErr)
			return true
		}
		defer release()
		work = policyContext
		defer func() {
			if fallBackToLocal {
				return
			}
			if work.Err() == nil && policyDelivered {
				s.touchMediaPolicy(work, principal, session.key.scope)
			} else {
				s.failHLSMediaPolicy(work, session)
			}
		}()
	}

	resource := "Videos"
	if audioOnly {
		resource = "Audio"
	}

	if isPlaylist {
		var remoteReq RemoteJobRequest
		if eligible {
			var buildErr error
			remoteReq, buildErr = s.buildRemoteWorkerHLSJobRequest(r, session, resource, start, dispatchReq)
			if buildErr != nil && !hasRemote {
				s.hls.remoteWorker.fallbacks.Add(1)
				fallBackToLocal = true
				return false
			}
		} else if !hasRemote {
			s.hls.remoteWorker.fallbacks.Add(1)
			fallBackToLocal = true
			return false
		}

		remoteSess, fallbackEligible, ensureErr := s.hls.remoteWorker.ensureSession(
			work,
			s,
			session.id,
			session.key.scope.AuthSessionID,
			session.key.scope.PlaySessionID,
			start,
			explicitStart,
			remoteWorkerVariantSignature(session.key.plan),
			remoteReq,
		)
		if ensureErr != nil {
			if fallbackEligible && work.Err() == nil {
				s.hls.remoteWorker.fallbacks.Add(1)
				fallBackToLocal = true
				return false
			}
			s.writeRemoteWorkerHLSError(w, r, ensureErr)
			return true
		}

		session.mu.Lock()
		if !session.closed {
			session.accessed = time.Now()
		}
		session.mu.Unlock()

		// Revalidate authorization after waiting for remote worker readiness.
		if _, reauthErr := s.authorizeNativeRemuxRequest(work, principal, session); reauthErr != nil {
			if permanentHLSError(reauthErr) {
				s.retireHLSAuthorizationFailure(work, session)
			}
			s.logPlaybackFailure(work, "hls_source", reauthErr)
			s.hlsError(w, r, reauthErr)
			return true
		}

		remoteSess.mu.Lock()
		rawPlaylist := remoteSess.rawPlaylist
		remoteSess.mu.Unlock()

		token := hlsRequestAuthToken(r)
		body, rewriteErr := s.rewriteRemoteWorkerPlaylist(session, resource, token, remoteSess.startTicks, rawPlaylist)
		if rewriteErr != nil {
			s.hls.remoteWorker.errors.Add(1)
			s.hls.remoteWorker.stopSessionAsync(session.id)
			if work.Err() == nil {
				s.hls.remoteWorker.fallbacks.Add(1)
				fallBackToLocal = true
				return false
			}
			s.writeRemoteWorkerHLSError(w, r, rewriteErr)
			return true
		}

		remoteSess.touch()
		policyDelivered = true
		writeGeneratedHLSManifest(w, r, body)
		return true
	}

	remoteSess := s.hls.remoteWorker.getSession(session.id)
	if remoteSess == nil {
		s.hlsError(w, r, transcode.ErrJobNotFound)
		return true
	}

	select {
	case <-remoteSess.ready:
	case <-work.Done():
		s.writeRemoteWorkerHLSError(w, r, work.Err())
		return true
	}
	remoteSess.mu.Lock()
	readyErr := remoteSess.readyErr
	remoteSess.mu.Unlock()
	if readyErr != nil {
		s.writeRemoteWorkerHLSError(w, r, readyErr)
		return true
	}

	data, fetchErr := remoteSess.fetchArtifact(work, name)
	if fetchErr != nil {
		if work.Err() == nil {
			s.hls.remoteWorker.errors.Add(1)
		}
		s.writeRemoteWorkerHLSError(w, r, fetchErr)
		return true
	}

	session.mu.Lock()
	if !session.closed {
		if seq, ok := parsePipeFMP4SegmentNumber(name); ok {
			session.lastAsked = int(seq)
		}
		session.accessed = time.Now()
	}
	session.mu.Unlock()

	s.hls.remoteWorker.artifactsServed.Add(1)
	if name == "init.mp4" {
		if audioOnly || session.key.plan.VideoStreamIndex < 0 {
			w.Header().Set("Content-Type", "audio/mp4")
		} else {
			w.Header().Set("Content-Type", "video/mp4")
		}
	} else {
		w.Header().Set("Content-Type", "video/iso.segment")
	}
	w.Header().Set("Cache-Control", "private, max-age=60")
	policyDelivered = true
	http.ServeContent(w, r.WithContext(work), name, remoteSess.createdAt, bytes.NewReader(data))
	return true
}
