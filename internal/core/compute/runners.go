package compute

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/kernel/helperwire"
	"github.com/moooyo/goby/internal/kernel/hwspec"
	"github.com/moooyo/goby/internal/kernel/mediaframe"
	"github.com/moooyo/goby/internal/kernel/subtitle"
	"github.com/moooyo/goby/internal/platform/segcache"
)

const (
	// InputModeRangeURL supplies a direct HTTP/HTTPS URL (such as a loopback Range proxy or presigned S3 URL).
	InputModeRangeURL = "range_url"

	// DefaultRemoteBatchSegments is the default short-batch length (16s at 4s grid)
	// dispatched to local workers so GPU encode slots are released promptly.
	DefaultRemoteBatchSegments = 4

	defaultPoisonAssetTTL  = 5 * time.Minute
	poisonAssetStrikeLimit = 2
	maxPoisonAssetEntries  = 1024
)

type poisonAssetKey struct {
	assetID  int64
	mediaRev int32
}

type poisonAssetEntry struct {
	strikes   int
	lastCrash time.Time
}

// poisonAssetTracker tracks recent worker crashes per (AssetID, MediaRevision)
// with bounded LRU eviction and TTL expiry to block poison assets after repeated crashes.
type poisonAssetTracker struct {
	mu     sync.Mutex
	poison map[poisonAssetKey]poisonAssetEntry
}

func (t *poisonAssetTracker) isPoisoned(assetID int64, mediaRev int32, now time.Time, ttl time.Duration) bool {
	if t == nil || assetID <= 0 {
		return false
	}
	key := poisonAssetKey{assetID: assetID, mediaRev: mediaRev}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.poison == nil {
		return false
	}
	entry, ok := t.poison[key]
	if !ok {
		return false
	}
	if now.Sub(entry.lastCrash) > ttl {
		delete(t.poison, key)
		return false
	}
	return entry.strikes >= poisonAssetStrikeLimit
}

func (t *poisonAssetTracker) recordCrash(assetID int64, mediaRev int32, now time.Time, ttl time.Duration) int {
	if t == nil || assetID <= 0 {
		return 1
	}
	key := poisonAssetKey{assetID: assetID, mediaRev: mediaRev}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.poison == nil {
		t.poison = make(map[poisonAssetKey]poisonAssetEntry, 16)
	}
	entry := t.poison[key]
	if now.Sub(entry.lastCrash) > ttl {
		entry.strikes = 0
	}
	entry.strikes++
	entry.lastCrash = now

	if _, exists := t.poison[key]; !exists && len(t.poison) >= maxPoisonAssetEntries {
		var oldestKey poisonAssetKey
		var oldestTime time.Time
		hasOldest := false
		for k, v := range t.poison {
			if now.Sub(v.lastCrash) > ttl {
				delete(t.poison, k)
				continue
			}
			if !hasOldest || v.lastCrash.Before(oldestTime) {
				oldestKey = k
				oldestTime = v.lastCrash
				hasOldest = true
			}
		}
		if len(t.poison) >= maxPoisonAssetEntries && hasOldest {
			delete(t.poison, oldestKey)
		}
	}
	t.poison[key] = entry
	return entry.strikes
}

func (t *poisonAssetTracker) clear(assetID int64, mediaRev int32) {
	if t == nil || assetID <= 0 {
		return
	}
	t.mu.Lock()
	if t.poison != nil {
		delete(t.poison, poisonAssetKey{assetID: assetID, mediaRev: mediaRev})
	}
	t.mu.Unlock()
}

// WriteEphemeralBurnSubtitle materializes inline burn-in text subtitle bytes
// into a temporary ASS/SSA file on local tmpfs for Rust libass consumption.
// SRT and WebVTT inputs are pre-converted to ASS via internal/kernel/subtitle
// so goby-media-worker always receives ASS/SSA. Callers must remove the
// returned path once the job finishes.
func WriteEphemeralBurnSubtitle(data []byte, ext string) (string, error) {
	if len(data) == 0 {
		return "", nil
	}
	if len(data) > hwspec.MaxInlineBurnSubtitleBytes {
		return "", fmt.Errorf("subtitle data exceeds %d byte cap", hwspec.MaxInlineBurnSubtitleBytes)
	}
	cleanExt := ".ass"
	convertCodec := ""
	switch strings.ToLower(strings.TrimPrefix(strings.TrimSpace(ext), ".")) {
	case "ass":
		cleanExt = ".ass"
	case "ssa":
		cleanExt = ".ssa"
	case "vtt", "webvtt":
		convertCodec = "vtt"
	case "srt", "subrip", "":
		convertCodec = "srt"
	default:
		return "", fmt.Errorf("unsupported inline burn subtitle extension %q", ext)
	}
	outBytes := data
	if convertCodec != "" {
		converted, err := subtitle.ToASS(convertCodec, data)
		if err != nil {
			return "", err
		}
		outBytes = converted
	}
	f, err := os.CreateTemp("", "goby-burn-sub-*"+cleanExt)
	if err != nil {
		return "", err
	}
	name := f.Name()
	if _, err := f.Write(outBytes); err != nil {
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

// isDeterministicInputErrorMessage reports whether an error message or Rust
// worker error code represents a deterministic bad/corrupt/unsupported input
// rather than a transient worker or GPU infrastructure failure.
func isDeterministicInputErrorMessage(msg string) bool {
	lower := strings.ToLower(strings.TrimSpace(msg))
	if lower == "" {
		return false
	}
	for _, marker := range []string{
		"compute: unsupported input",
		"invalid_stream",
		"bad_input",
		"invalid_request",
		"pixel_bomb",
		"no_video_stream",
		"no_audio_stream",
		"invalid data found when processing input",
		"moov atom not found",
		"ebml header parsing failed",
		"corrupt input",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

func isDeterministicInputError(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, ErrUnsupportedInput) || isDeterministicInputErrorMessage(err.Error())
}

func isHelperCrashError(err error) bool {
	if err == nil || errors.Is(err, gpupool.ErrPoolBusy) || errors.Is(err, gpupool.ErrHelperUnavailable) || isDeterministicInputError(err) {
		return false
	}
	var jobErr gpupool.JobError
	if errors.As(err, &jobErr) {
		return false
	}
	if errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ECONNRESET) {
		return true
	}
	lower := strings.ToLower(err.Error())
	for _, marker := range []string{
		"gpu helper ipc failed",
		"broken pipe",
		"unexpected eof",
		"read mediaframe: eof",
		"helper exited",
		"signal:",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

// HelperPoolRunner executes local CMAF transcode jobs through a resident Rust
// goby-media-worker Pool (gpupool.Pool) with single transparent retry on
// unexpected worker death before any emission and a 2-strike poison-asset
// circuit breaker.
type HelperPoolRunner struct {
	Pool *gpupool.Pool
	// AudioPool optionally executes CPU-only ModeAudioCMAF jobs on a dedicated
	// lightweight software worker pool (zero GPU/VRAM context, scale-to-zero)
	// so audio transcodes never occupy GPU video worker slots. Falls back to
	// Pool when nil or disabled.
	AudioPool     *gpupool.Pool
	Hardware      hwspec.HardwareMatrix
	BatchSegments int           // short-batch size per dispatch; defaults to DefaultRemoteBatchSegments (4), <0 disables batching
	PoisonTTL     time.Duration // defaults to 5m
	Now           func() time.Time

	jobSeq atomic.Uint64
	poison poisonAssetTracker
}

func (r *HelperPoolRunner) poolForMode(mode string) *gpupool.Pool {
	if r == nil {
		return nil
	}
	if mode == ModeAudioCMAF && r.AudioPool != nil && r.AudioPool.Enabled() {
		return r.AudioPool
	}
	return r.Pool
}

// DedicatedAudioSlots reports the independent interactive CPU pool capacity
// available for ModeAudioCMAF when a separate AudioPool is enabled, allowing
// Scheduler to account audio transcodes without consuming video GPU slots.
func (r *HelperPoolRunner) DedicatedAudioSlots() int {
	if r == nil || r.AudioPool == nil || !r.AudioPool.Enabled() {
		return 0
	}
	return r.AudioPool.PoolSize()
}

func (r *HelperPoolRunner) poisonNow() time.Time {
	if r != nil && r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *HelperPoolRunner) poisonTTL() time.Duration {
	if r != nil && r.PoisonTTL > 0 {
		return r.PoisonTTL
	}
	return defaultPoisonAssetTTL
}

// BatchSize returns the bounded short-batch segment count produced per local
// worker dispatch (defaulting to DefaultRemoteBatchSegments = 4).
func (r *HelperPoolRunner) BatchSize() int {
	if r != nil && r.BatchSegments > 0 {
		return r.BatchSegments
	}
	return DefaultRemoteBatchSegments
}

// boundFixedGridBatch keeps encoder work and emitted segment IDs within the
// requested batch. A folded last slot can extend beyond its nominal grid end.
func boundFixedGridBatch(p *helperwire.JobStartPayload, totalMS int64, batch int) {
	if batch <= 0 || len(p.SegmentSchedule) > 0 || (p.Mode == ModeWindowCMAF && p.AudioStreamIndex >= 0) {
		return
	}
	gridMS, start := p.GridDurationMS, int64(p.StartSegment)
	schedule := cmaf.NewFixedGridSchedule(totalMS, gridMS)
	if p.Mode == ModeAudioCMAF {
		// Preserve normal audio packet cuts and continuous encoding unless this
		// job contains a folded tail. Its existing explicit-window mux path
		// then keeps the remaining packets in the last advertised slot.
		last, ok := schedule.SegmentAt(schedule.Count() - 1)
		if !ok || last.DurationMS() <= gridMS || schedule.Count()-start > int64(batch) {
			return
		}
		originMS := p.StartMS - start*gridMS
		for idx := start; idx < schedule.Count(); idx++ {
			slot, _ := schedule.SegmentAt(idx)
			p.SegmentSchedule = append(p.SegmentSchedule, helperwire.SegmentWindow{
				StartMS: originMS + slot.StartMS, EndMS: originMS + slot.EndMS,
			})
		}
		p.DurationMS = last.EndMS - start*gridMS
		return
	}
	p.DurationMS = fixedGridBatchDuration(totalMS, gridMS, p.StartSegment, batch, p.DurationMS)
	if schedule.Count() > 0 {
		p.EndSegment = int(min(start+int64(batch), schedule.Count()))
	}
}

func fixedGridBatchDuration(totalMS, gridMS int64, start, batch int, durationMS int64) int64 {
	limitMS := int64(batch) * gridMS
	schedule := cmaf.NewFixedGridSchedule(totalMS, gridMS)
	last, ok := schedule.SegmentAt(min(int64(start)+int64(batch), schedule.Count()) - 1)
	if ok {
		limitMS = last.EndMS - int64(start)*gridMS
	}
	if durationMS > 0 {
		return min(durationMS, limitMS)
	}
	return limitMS
}

var (
	_ BackendRunner              = (*HelperPoolRunner)(nil)
	_ ArenaBackendRunner         = (*HelperPoolRunner)(nil)
	_ SeekableArenaBackendRunner = (*HelperPoolRunner)(nil)
	_ BatchRunner                = (*HelperPoolRunner)(nil)
)

func StreamKeyForRequest(req SegmentRequest) string {
	if req.AssetID <= 0 {
		return ""
	}
	return fmt.Sprintf("a%d:r%d:%s:%s:%s", req.AssetID, req.MediaRevision, req.ProfileHash, req.Track, req.Timeline())
}

func resolveHelperInput(req SegmentRequest, specInput string) (mode, url string, ok bool) {
	if req.OpenLocalFile != nil {
		return "fd", "", true
	}
	if req.OpenRemoteRangeURL != nil {
		return InputModeRangeURL, "", true
	}
	in := strings.TrimSpace(specInput)
	if in == "" || in == "pipe:0" {
		return "", "", false
	}
	lower := strings.ToLower(in)
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
		return InputModeRangeURL, in, true
	}
	return "local_file", in, true
}

// RunStreamFrames executes one continuous local Rust worker transcode stream,
// preserving verbatim mediaframe.v1 Header metadata on every emitted part.
func (r *HelperPoolRunner) RunStreamFrames(ctx context.Context, rawReq SegmentRequest, emitPart func(segIndex int, hdr mediaframe.Header, payload []byte, isFinal bool) error) error {
	return r.RunStreamArenaFrames(ctx, rawReq, func(segIndex int, part StreamPart, isFinal bool) error {
		raw, err := part.Bytes()
		if err != nil {
			return err
		}
		return emitPart(segIndex, part.Header, raw, isFinal)
	})
}

// RunStreamArenaFrames executes one continuous local Rust worker transcode
// stream backed by a per-job shared ArenaFile (memfd on Linux, unlinked temp
// file elsewhere) passed via SCM_RIGHTS so emitted media parts bypass Go heap
// copies completely. Helpers emitting inline frames remain fully supported.
func (r *HelperPoolRunner) RunStreamArenaFrames(ctx context.Context, rawReq SegmentRequest, emitPart func(segIndex int, part StreamPart, isFinal bool) error) error {
	retained, err := r.RunSeekableStreamWithHandle(ctx, rawReq, nil, nil, emitPart)
	if retained != nil {
		retained.Release()
	}
	return err
}

// RunSeekableStreamWithHandle executes one local Rust worker transcode stream
// on handle and, for ModeWindowCMAF, publishes a LiveSeekController via
// onLiveSeek so Scheduler can issue in-band OpSeek requests without canceling
// or reopening the live video encoder.
func (r *HelperPoolRunner) RunSeekableStreamWithHandle(
	ctx context.Context,
	rawReq SegmentRequest,
	handle *gpupool.Handle,
	onLiveSeek func(ctrl LiveSeekController),
	emitPart func(segIndex int, part StreamPart, isFinal bool) error,
) (*gpupool.Handle, error) {
	releaseHandle := func() {
		if handle != nil {
			handle.Release()
			handle = nil
		}
	}
	targetPool := r.poolForMode(rawReq.Mode)
	if r == nil || targetPool == nil || !targetPool.Enabled() {
		releaseHandle()
		return nil, errors.New("compute: resident Rust media engine pool is not configured")
	}
	req, err := rawReq.normalized()
	if err != nil {
		releaseHandle()
		return nil, err
	}
	targetPool = r.poolForMode(req.Mode)
	if targetPool == nil || !targetPool.Enabled() {
		releaseHandle()
		return nil, errors.New("compute: resident Rust media engine pool is not configured")
	}
	if r.poison.isPoisoned(req.AssetID, req.MediaRevision, r.poisonNow(), r.poisonTTL()) {
		releaseHandle()
		return nil, fmt.Errorf("%w: asset %d rev %d blocked by poison-asset circuit breaker after repeated helper crashes",
			ErrUnsupportedInput, req.AssetID, req.MediaRevision)
	}

	var releaseBurn func()
	if req.PinBurnAssets != nil {
		rb, pinErr := req.PinBurnAssets(ctx)
		if pinErr != nil {
			releaseHandle()
			return nil, pinErr
		}
		releaseBurn = rb
		defer releaseBurn()
	}

	var ephemeralSubTmp string
	defer func() {
		if ephemeralSubTmp != "" {
			_ = os.Remove(ephemeralSubTmp)
		}
	}()

	var specInput string
	switch req.Mode {
	case ModeWindowCMAF:
		if req.WindowSpec == nil {
			releaseHandle()
			return nil, fmt.Errorf("%w: window_spec is required for %s", ErrUnsupportedInput, ModeWindowCMAF)
		}
		s := *req.WindowSpec
		if s.BurnSubtitlePath == "" && len(s.BurnSubtitleData) > 0 {
			tmpPath, mErr := WriteEphemeralBurnSubtitle(s.BurnSubtitleData, s.BurnSubtitleExt)
			if mErr != nil {
				releaseHandle()
				return nil, fmt.Errorf("compute: materialize inline burn subtitle: %w", mErr)
			}
			ephemeralSubTmp = tmpPath
			s.BurnSubtitlePath = tmpPath
		}
		specInput = s.Input
		req.WindowSpec = &s
	case ModeAudioCMAF:
		if req.AudioSpec == nil {
			releaseHandle()
			return nil, fmt.Errorf("%w: audio_spec is required for %s", ErrUnsupportedInput, ModeAudioCMAF)
		}
		specInput = req.AudioSpec.Input
	default:
		releaseHandle()
		return nil, fmt.Errorf("%w: unsupported mode %q", ErrUnsupportedInput, req.Mode)
	}

	inputMode, inputURL, inputOK := resolveHelperInput(req, specInput)
	if !inputOK {
		releaseHandle()
		return nil, fmt.Errorf("%w: no usable input for goby-media-worker", ErrUnsupportedInput)
	}

	startSeg := max(0, req.SegmentIndex)
	nextJobID := func() string {
		return fmt.Sprintf("helper-s%d-a%d-g%d-%d", req.SessionID, req.AssetID, startSeg, r.jobSeq.Add(1))
	}
	basePayload, _, chunked, err := BuildHelperPayload(req, nextJobID(), inputMode, inputURL, r.Hardware)
	if err != nil {
		releaseHandle()
		return nil, err
	}

	maxSegs := r.BatchSize()
	if req.MaxBatchSegments > 0 && req.MaxBatchSegments < maxSegs {
		maxSegs = req.MaxBatchSegments
	}
	maxSegs = req.limitBatchToEOF(maxSegs)
	setActiveBatchSize(ctx, maxSegs)
	boundFixedGridBatch(&basePayload, req.TotalDurationMS, maxSegs)

	consumeOpts := MediaFrameConsumeOptions{
		Chunked:     chunked,
		MaxSegments: maxSegs,
	}

	if handle != nil && (handle.Pool() != targetPool || !handle.Alive()) {
		releaseHandle()
	}

	for attempt := range 2 {
		if ctx.Err() != nil {
			if handle != nil && !handle.Alive() {
				releaseHandle()
			}
			return handle, ctx.Err()
		}
		payload := basePayload
		if attempt > 0 {
			payload.JobID = nextJobID()
		}

		if handle == nil {
			checkedOut, cerr := targetPool.Checkout(ctx, payload.StreamKey)
			if cerr != nil {
				if errors.Is(cerr, gpupool.ErrPoolBusy) {
					return nil, fmt.Errorf("%w: %w", ErrPoolBusy, cerr)
				}
				return nil, cerr
			}
			handle = checkedOut
		}

		inputReader, cleanupIn, openErr := openRunnerInput(ctx, req, &payload)
		if openErr != nil {
			releaseHandle()
			return nil, openErr
		}

		var (
			arena       *segcache.ArenaFile
			arenaOSFile *os.File
		)
		if a, aErr := segcache.NewArenaFile(); aErr == nil {
			arena = a
			arenaOSFile = a.File()
		}

		emittedAny := false
		var runErr error
		if onLiveSeek != nil && req.Mode == ModeWindowCMAF {
			ctrl := newHelperLiveSeekController(handle, arena, maxSegs)
			onLiveSeek(ctrl)
			runErr = handle.RunTranscode(ctx, payload, inputReader, arenaOSFile, func(outR io.Reader) (bool, error) {
				return consumeSeekableMediaFrameParts(outR, ctrl, consumeOpts, func(segIndex int, part StreamPart, isFinal bool) error {
					emittedAny = true
					return emitPart(segIndex, part, isFinal)
				})
			})
			onLiveSeek(nil)
			ctrl.close()
		} else {
			runErr = handle.RunTranscode(ctx, payload, inputReader, arenaOSFile, func(outR io.Reader) (bool, error) {
				return ConsumeMediaFrameArenaParts(outR, arena, consumeOpts, func(segIndex int, part StreamPart, isFinal bool) error {
					emittedAny = true
					return emitPart(segIndex, part, isFinal)
				})
			})
			if arena != nil {
				_ = arena.Release()
			}
		}
		if cleanupIn != nil {
			cleanupIn()
		}

		if runErr == nil {
			r.poison.clear(req.AssetID, req.MediaRevision)
			if !handle.Alive() {
				releaseHandle()
			}
			return handle, nil
		}
		if !handle.Alive() {
			releaseHandle()
		}
		if errors.Is(runErr, gpupool.ErrPoolBusy) {
			releaseHandle()
			return nil, fmt.Errorf("%w: %w", ErrPoolBusy, runErr)
		}
		var jobErr gpupool.JobError
		if errors.As(runErr, &jobErr) && jobErr.Code == "unsupported" {
			return handle, fmt.Errorf("%w: %w", ErrUnsupportedInput, runErr)
		}
		if ctx.Err() == nil && isHelperCrashError(runErr) {
			strikes := r.poison.recordCrash(req.AssetID, req.MediaRevision, r.poisonNow(), r.poisonTTL())
			if !emittedAny && attempt == 0 && strikes < poisonAssetStrikeLimit {
				releaseHandle()
				continue
			}
		}
		return handle, runErr
	}
	releaseHandle()
	return nil, errors.New("compute: helper retry loop exhausted")
}

func openRunnerInput(
	ctx context.Context,
	req SegmentRequest,
	payload *helperwire.JobStartPayload,
) (io.Reader, func(), error) {
	if req.OpenLocalFile != nil {
		f, err := req.OpenLocalFile(ctx)
		if err != nil {
			return nil, nil, fmt.Errorf("compute: open confined local file: %w", err)
		}
		payload.InputMode = "fd"
		payload.InputURL = ""
		return f, func() { _ = f.Close() }, nil
	}
	if req.OpenRemoteRangeURL != nil {
		rangeURL, cleanup, err := req.OpenRemoteRangeURL(ctx)
		if err != nil {
			return nil, nil, fmt.Errorf("compute: open remote range proxy: %w", err)
		}
		payload.InputMode = InputModeRangeURL
		payload.InputURL = rangeURL
		payload.InputFormat = ""
		return nil, cleanup, nil
	}
	return nil, nil, nil
}

type helperLiveSeekController struct {
	handle *gpupool.Handle

	mu          sync.Mutex
	closed      bool
	activeEpoch uint32
	maxSegs     int
	arenas      map[uint32]*segcache.ArenaFile
}

func newHelperLiveSeekController(handle *gpupool.Handle, initialArena *segcache.ArenaFile, maxSegs int) *helperLiveSeekController {
	arenas := make(map[uint32]*segcache.ArenaFile, 4)
	if initialArena != nil {
		arenas[0] = initialArena
	}
	return &helperLiveSeekController{
		handle:  handle,
		maxSegs: maxSegs,
		arenas:  arenas,
	}
}

func (c *helperLiveSeekController) SendSeek(spec helperwire.SeekSpec) error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return gpupool.ErrHelperUnavailable
	}
	epoch := uint32(spec.SeekEpoch)
	var (
		newArena    *segcache.ArenaFile
		arenaOSFile *os.File
	)
	if a, err := segcache.NewArenaFile(); err == nil {
		newArena = a
		arenaOSFile = a.File()
	}
	prevEpoch := c.activeEpoch
	prevMax := c.maxSegs
	prevArena := c.arenas[epoch]
	if newArena != nil {
		// Pin an extra reference across c.handle.SendSeek so a concurrent c.close()
		// cannot close arenaOSFile while SCM_RIGHTS is inspecting its FD.
		newArena.Acquire()
		defer func() { _ = newArena.Release() }()
		c.arenas[epoch] = newArena
	}
	c.activeEpoch = epoch
	if spec.SegmentCount > 0 {
		c.maxSegs = spec.SegmentCount
	}
	c.mu.Unlock()
	if prevArena != nil && prevArena != newArena {
		_ = prevArena.Release()
	}

	err := c.handle.SendSeek(0, spec, arenaOSFile)
	if err != nil {
		var toRelease *segcache.ArenaFile
		c.mu.Lock()
		if !c.closed {
			if newArena != nil && c.arenas[epoch] == newArena {
				delete(c.arenas, epoch)
				toRelease = newArena
			}
			if c.activeEpoch == epoch {
				c.activeEpoch = prevEpoch
				c.maxSegs = prevMax
			}
		}
		c.mu.Unlock()
		if toRelease != nil {
			_ = toRelease.Release()
		}
		return err
	}
	return nil
}

func (c *helperLiveSeekController) arenaForEpoch(epoch uint32) *segcache.ArenaFile {
	c.mu.Lock()
	a := c.arenas[epoch]
	c.mu.Unlock()
	return a
}

func (c *helperLiveSeekController) state() (activeEpoch uint32, maxSegs int) {
	c.mu.Lock()
	activeEpoch = c.activeEpoch
	maxSegs = c.maxSegs
	c.mu.Unlock()
	return activeEpoch, maxSegs
}

// evictArenasBefore removes and releases all ArenaFiles belonging to epochs
// strictly older than curEpoch once the stream reader has advanced past them.
func (c *helperLiveSeekController) evictArenasBefore(curEpoch uint32) {
	if c == nil {
		return
	}
	c.mu.Lock()
	var toRelease []*segcache.ArenaFile
	for ep, a := range c.arenas {
		if ep < curEpoch {
			if a != nil {
				toRelease = append(toRelease, a)
			}
			delete(c.arenas, ep)
		}
	}
	c.mu.Unlock()
	for _, a := range toRelease {
		_ = a.Release()
	}
}

func (c *helperLiveSeekController) close() {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	toRelease := make([]*segcache.ArenaFile, 0, len(c.arenas))
	for k, a := range c.arenas {
		if a != nil {
			toRelease = append(toRelease, a)
		}
		delete(c.arenas, k)
	}
	c.mu.Unlock()
	for _, a := range toRelease {
		_ = a.Release()
	}
}

// consumeSeekableMediaFrameParts consumes a mediaframe.v1 stream across zero or
// more in-place OpSeek epoch transitions, discarding stale pre-seek frames and
// resolving each epoch's shared ArenaFile without reallocating pipes.
func consumeSeekableMediaFrameParts(
	r io.Reader,
	ctrl *helperLiveSeekController,
	opts MediaFrameConsumeOptions,
	emit func(segIndex int, part StreamPart, isFinal bool) error,
) (windowReached bool, err error) {
	fr := mediaframe.NewReader(r)
	curEpoch := uint32(0)
	completed := 0
	openSeg := -1
	lastFinalizedSeg := -1
	var (
		accSeg   int = -1
		accHdr   mediaframe.Header
		accDurUS uint64
		acc      arenaRangeCoalescer
	)
	hasAccum := func() bool {
		return !acc.empty()
	}
	resetAccum := func() {
		acc.reset()
		accSeg = -1
		accDurUS = 0
	}
	flushAccum := func() error {
		if !hasAccum() || accSeg < 0 {
			resetAccum()
			return nil
		}
		accHdr.Flags |= mediaframe.FlagFinalPart
		if accDurUS > uint64(0xFFFFFFFF) {
			accHdr.DurationUS = 0xFFFFFFFF
		} else {
			accHdr.DurationUS = uint32(accDurUS)
		}
		seg := accSeg
		outPart := acc.streamPart(accHdr)
		resetAccum()
		return emit(seg, outPart, true)
	}
	appendAccum := func(part StreamPart) error {
		if !hasAccum() {
			accSeg = int(part.Header.SegIndex)
			accHdr = part.Header
			accHdr.PartIndex = 0
			accDurUS = 0
		}
		if err := acc.add(part.Arena, part.Offset, part.Length, part.Data, 0); err != nil {
			return err
		}
		accDurUS += uint64(part.Header.DurationUS)
		accHdr.Flags |= part.Header.Flags & (mediaframe.FlagVideo | mediaframe.FlagAudio | mediaframe.FlagDiscont)
		return nil
	}

	windowDone := func() bool {
		targetEpoch, maxSegs := ctrl.state()
		if targetEpoch > curEpoch {
			return false
		}
		return maxSegs > 0 && completed >= maxSegs
	}

	for {
		if windowDone() {
			return true, nil
		}
		f, rerr := fr.ReadFrameMeta()
		if errors.Is(rerr, io.EOF) {
			if opts.RequireEOS {
				return false, io.ErrUnexpectedEOF
			}
			return false, nil
		}
		if rerr != nil {
			return false, fmt.Errorf("read mediaframe: %w", rerr)
		}

		hdr := f.Header
		hdr.Flags &^= mediaframe.FlagArenaOffset

		targetEpoch, _ := ctrl.state()
		if hdr.StreamEpoch < targetEpoch {
			// Stale pre-seek frame still draining from pipe before SeekReset.
			continue
		}
		if hdr.StreamEpoch > curEpoch {
			curEpoch = hdr.StreamEpoch
			completed = 0
			openSeg = -1
			lastFinalizedSeg = -1
			resetAccum()
			ctrl.evictArenasBefore(curEpoch)
		}

		arena := ctrl.arenaForEpoch(hdr.StreamEpoch)
		makePart := func() (StreamPart, error) {
			if f.HasArena {
				if arena == nil {
					return StreamPart{}, errors.New("read mediaframe: received FlagArenaOffset without shared arena")
				}
				return StreamPart{
					Header: hdr,
					Arena:  arena,
					Offset: int64(f.ArenaOffset),
					Length: int64(hdr.PayloadLen),
				}, nil
			}
			return StreamPart{
				Header: hdr,
				Data:   f.Payload,
			}, nil
		}

		switch hdr.Type {
		case mediaframe.TypeHeartbeat:
			continue
		case mediaframe.TypeSegDone:
			if hdr.SegIndex == mediaframe.NoSegment {
				continue
			}
			segIdx := int(hdr.SegIndex)
			if opts.Chunked {
				if segIdx != lastFinalizedSeg && (openSeg == segIdx || segIdx >= 0) {
					if err := emit(segIdx, StreamPart{Header: hdr}, true); err != nil {
						return false, err
					}
					lastFinalizedSeg = segIdx
					openSeg = -1
					completed++
				}
			} else {
				if accSeg == segIdx && hasAccum() && segIdx != lastFinalizedSeg {
					if err := flushAccum(); err != nil {
						return false, err
					}
					lastFinalizedSeg = segIdx
					completed++
				}
			}
		case mediaframe.TypeInit:
			part, perr := makePart()
			if perr != nil {
				return false, perr
			}
			if err := emit(-1, part, true); err != nil {
				return false, err
			}
		case mediaframe.TypePart:
			segIdx := int(hdr.SegIndex)
			isFinal := hdr.IsFinalPart()
			part, perr := makePart()
			if perr != nil {
				return false, perr
			}
			if opts.Chunked {
				if openSeg >= 0 && openSeg != segIdx && openSeg != lastFinalizedSeg {
					if err := emit(openSeg, StreamPart{Header: mediaframe.Header{Type: mediaframe.TypeSegDone, StreamEpoch: hdr.StreamEpoch, SegIndex: uint32(openSeg)}}, true); err != nil {
						return false, err
					}
					lastFinalizedSeg = openSeg
					openSeg = -1
					completed++
					if windowDone() {
						return true, nil
					}
				}
				if err := emit(segIdx, part, isFinal); err != nil {
					return false, err
				}
				if isFinal {
					lastFinalizedSeg = segIdx
					openSeg = -1
					completed++
				} else {
					openSeg = segIdx
				}
			} else {
				if accSeg != segIdx && hasAccum() {
					prevSeg := accSeg
					if err := flushAccum(); err != nil {
						return false, err
					}
					lastFinalizedSeg = prevSeg
					completed++
					if windowDone() {
						return true, nil
					}
				}
				if isFinal && !hasAccum() {
					if err := emit(segIdx, part, true); err != nil {
						return false, err
					}
					lastFinalizedSeg = segIdx
					completed++
					resetAccum()
				} else {
					if err := appendAccum(part); err != nil {
						return false, err
					}
					if isFinal {
						if err := flushAccum(); err != nil {
							return false, err
						}
						lastFinalizedSeg = segIdx
						completed++
					}
				}
			}
		case mediaframe.TypeEOS:
			if opts.Chunked {
				if openSeg >= 0 && openSeg != lastFinalizedSeg {
					if err := emit(openSeg, StreamPart{Header: mediaframe.Header{Type: mediaframe.TypeSegDone, StreamEpoch: hdr.StreamEpoch, SegIndex: uint32(openSeg)}}, true); err != nil {
						return false, err
					}
					lastFinalizedSeg = openSeg
					openSeg = -1
					completed++
				}
			} else if hasAccum() && accSeg >= 0 {
				prevSeg := accSeg
				if err := flushAccum(); err != nil {
					return false, err
				}
				lastFinalizedSeg = prevSeg
				completed++
			}
			return false, nil
		case mediaframe.TypeError:
			ep, derr := mediaframe.DecodeErrorPayload(f.Payload)
			if derr != nil {
				return false, fmt.Errorf("mediaframe remote error: %s", string(f.Payload))
			}
			return false, fmt.Errorf("mediaframe remote error (%s): %s", ep.Code, ep.Message)
		}
	}
}
