package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/moooyo/goby/internal/library"
	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/subtitle"
	"github.com/moooyo/goby/internal/subtitlecache"
)

const (
	defaultPreextractIdleCooldown     = 30 * time.Second
	defaultPreextractSweepInterval    = 5 * time.Minute
	defaultPreextractPollInterval     = 1 * time.Second
	defaultPreextractHighWaterPercent = 85
	defaultPreextractBatchLimit       = 256
	maxPreextractFailureEntries       = 4096
	preextractFailedFilename          = ".preextract-failed.json"
)

type subtitlePreextractHost interface {
	subtitleDiskCache() *subtitlecache.DiskCache
	hasForegroundSubtitleBlockingWork(ctx context.Context) bool
	subtitleExtractionEnabled() bool
	ffmpegPath() string
	listEmbeddedTextSubtitleCandidatesAfter(ctx context.Context, cursor *library.SubtitlePreextractCursor, limit int) ([]library.SubtitlePreextractCandidate, *library.SubtitlePreextractCursor, error)
	openBackgroundSubtitlePreextractSource(ctx context.Context, itemID, sourceID string) (*os.File, library.MediaFile, error)
	prepareMediaSourceIO(ctx context.Context, source library.MediaFile) (*library.MediaSourceReadIO, error)
	observeSubtitlePreparation(record subtitlecache.PreparationSettlement)
}

type subtitlePreextractorOptions struct {
	idleCooldown     time.Duration
	sweepInterval    time.Duration
	pollInterval     time.Duration
	failureBackoff   time.Duration
	highWaterPercent int
	batchLimit       int
}

// subtitlePreextractor opportunistically extracts embedded text subtitle
// bundles into the durable disk cache while the server has no foreground
// playback, encoding, library scan, or cold subtitle requests. Any foreground
// activity immediately cancels in-flight pre-extraction and resets cooldown.
type subtitlePreextractor struct {
	host             subtitlePreextractHost
	ctx              context.Context
	cancel           context.CancelFunc
	done             chan struct{}
	wake             chan struct{}
	idleCooldown     time.Duration
	sweepInterval    time.Duration
	pollInterval     time.Duration
	failureBackoff   time.Duration
	highWaterPercent int
	batchLimit       int
	failedPath       string

	mu            sync.Mutex
	dirty         bool
	sweepGen      uint64
	cooldownUntil time.Time
	activeItem    string
	activeSource  string
	activeCancel  context.CancelFunc
	activeDone    chan struct{}
	activeReason  string
	failed        map[string]time.Time
	cursor        *library.SubtitlePreextractCursor
}

func newSubtitlePreextractor(host subtitlePreextractHost) *subtitlePreextractor {
	return newSubtitlePreextractorWithOptions(host, subtitlePreextractorOptions{})
}

func newSubtitlePreextractorWithOptions(host subtitlePreextractHost, opts subtitlePreextractorOptions) *subtitlePreextractor {
	if host == nil || host.subtitleDiskCache() == nil {
		return nil
	}
	if opts.idleCooldown <= 0 {
		opts.idleCooldown = defaultPreextractIdleCooldown
	}
	if opts.sweepInterval <= 0 {
		opts.sweepInterval = defaultPreextractSweepInterval
	}
	if opts.pollInterval <= 0 {
		opts.pollInterval = defaultPreextractPollInterval
	}
	if opts.highWaterPercent <= 0 || opts.highWaterPercent > 100 {
		opts.highWaterPercent = defaultPreextractHighWaterPercent
	}
	if opts.batchLimit <= 0 {
		opts.batchLimit = defaultPreextractBatchLimit
	}
	ctx, cancel := context.WithCancel(context.Background())
	var failedPath string
	if dir := host.subtitleDiskCache().Dir(); dir != "" {
		failedPath = filepath.Join(dir, preextractFailedFilename)
	}
	p := &subtitlePreextractor{
		host:             host,
		ctx:              ctx,
		cancel:           cancel,
		done:             make(chan struct{}),
		wake:             make(chan struct{}, 1),
		idleCooldown:     opts.idleCooldown,
		sweepInterval:    opts.sweepInterval,
		pollInterval:     opts.pollInterval,
		failureBackoff:   opts.failureBackoff,
		highWaterPercent: opts.highWaterPercent,
		batchLimit:       opts.batchLimit,
		failedPath:       failedPath,
		dirty:            true,
		cooldownUntil:    time.Now().Add(opts.idleCooldown),
		failed:           make(map[string]time.Time),
	}
	p.loadPersistedFailures()
	go p.run()
	return p
}

func (s *Server) subtitleDiskCache() *subtitlecache.DiskCache {
	if s == nil || s.subtitleExtractions == nil {
		return nil
	}
	return s.subtitleExtractions.Disk()
}

func (s *Server) hasForegroundSubtitleBlockingWork(ctx context.Context) bool {
	if s.subtitleExtractions.HasActiveWork() {
		return true
	}
	if s.originals != nil && s.originals.hasActiveStreams() {
		return true
	}
	if s.hls != nil {
		s.hls.mu.Lock()
		activeHLS := len(s.hls.sessions) > 0
		s.hls.mu.Unlock()
		if activeHLS {
			return true
		}
	}
	checkCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	busy, err := s.library.HasActiveForegroundMediaWork(checkCtx)
	return err != nil || busy
}

func (s *Server) subtitleExtractionEnabled() bool {
	return s.currentSettingsSnapshot().Transcoding.EnableSubtitleExtraction
}

func (s *Server) ffmpegPath() string {
	return s.cfg.FFmpegPath
}

func (s *Server) listEmbeddedTextSubtitleCandidatesAfter(ctx context.Context, cursor *library.SubtitlePreextractCursor, limit int) ([]library.SubtitlePreextractCandidate, *library.SubtitlePreextractCursor, error) {
	return s.library.ListEmbeddedTextSubtitleCandidatesAfter(ctx, cursor, limit)
}

func (s *Server) openBackgroundSubtitlePreextractSource(ctx context.Context, itemID, sourceID string) (*os.File, library.MediaFile, error) {
	return s.library.OpenBackgroundSubtitlePreextractSource(ctx, itemID, sourceID)
}

func (s *Server) prepareMediaSourceIO(ctx context.Context, source library.MediaFile) (*library.MediaSourceReadIO, error) {
	return s.library.PrepareMediaSourceIO(ctx, source)
}

func (s *Server) notifySubtitlePreextractorForeground() {
	if s != nil && s.subtitlePreextractor != nil {
		s.subtitlePreextractor.NotifyForegroundActivity()
	}
}

// NotifyForegroundActivity yields any active background pre-extraction
// immediately and defers new sweeps until the idle cooldown elapses.
func (p *subtitlePreextractor) NotifyForegroundActivity() {
	if p == nil {
		return
	}
	p.mu.Lock()
	until := time.Now().Add(p.idleCooldown)
	if until.After(p.cooldownUntil) {
		p.cooldownUntil = until
	}
	if p.activeCancel != nil {
		if p.activeReason == "" {
			p.activeReason = "yielded"
		}
		p.activeCancel()
	}
	p.mu.Unlock()
}

// TriggerSweep nudges the background worker to consider a sweep once idle.
func (p *subtitlePreextractor) TriggerSweep() {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.dirty = true
	p.sweepGen++
	p.cursor = nil
	p.mu.Unlock()
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

// retireSource cancels any active pre-extraction on the replaced media source
// and returns a channel closed once its descriptor and subprocess have retired.
func (p *subtitlePreextractor) retireSource(itemID, sourceID string) <-chan struct{} {
	if p == nil || itemID == "" || sourceID == "" {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.activeItem == itemID && p.activeSource == sourceID && p.activeDone != nil {
		p.activeReason = "source_retired"
		if p.activeCancel != nil {
			p.activeCancel()
		}
		return p.activeDone
	}
	return nil
}

func (p *subtitlePreextractor) beginClose() {
	if p == nil {
		return
	}
	p.mu.Lock()
	if p.activeCancel != nil {
		if p.activeReason == "" {
			p.activeReason = "shutdown"
		}
		p.activeCancel()
	}
	p.cancel()
	p.mu.Unlock()
}

func (p *subtitlePreextractor) close(ctx context.Context) error {
	if p == nil {
		return nil
	}
	p.beginClose()
	select {
	case <-p.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (p *subtitlePreextractor) isSystemIdle(ctx context.Context) bool {
	if p.ctx.Err() != nil {
		return false
	}
	p.mu.Lock()
	cooling := time.Now().Before(p.cooldownUntil)
	p.mu.Unlock()
	if cooling {
		return false
	}
	return !p.host.hasForegroundSubtitleBlockingWork(ctx)
}

func (p *subtitlePreextractor) run() {
	defer close(p.done)
	retryDelay := time.Duration(0)
	for p.ctx.Err() == nil {
		p.mu.Lock()
		dirty := p.dirty
		cooldown := time.Until(p.cooldownUntil)
		p.mu.Unlock()

		if !dirty {
			retryDelay = 0
			select {
			case <-p.ctx.Done():
				return
			case <-p.wake:
				continue
			}
		}

		wait := cooldown
		if retryDelay > wait {
			wait = retryDelay
		}
		if wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-p.ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			case <-p.wake:
				timer.Stop()
				retryDelay = 0
				continue
			}
		}
		if p.ctx.Err() != nil {
			return
		}
		if p.sweepOnce() {
			retryDelay = p.sweepInterval
		} else {
			retryDelay = 0
		}
	}
}

// sweepOnce drains pending embedded text subtitle candidates while the server
// remains idle. It returns true only when work was deferred by foreground
// activity or a transient read error and should be retried later.
func (p *subtitlePreextractor) sweepOnce() (needsRetry bool) {
	disk := p.host.subtitleDiskCache()
	p.mu.Lock()
	gen := p.sweepGen
	p.mu.Unlock()

	markClean := func() {
		p.mu.Lock()
		if p.sweepGen == gen {
			p.dirty = false
		}
		p.mu.Unlock()
	}

	if disk == nil || disk.HighWaterReached(p.highWaterPercent) {
		markClean()
		return false
	}
	if !p.host.subtitleExtractionEnabled() {
		markClean()
		return false
	}
	if !p.isSystemIdle(p.ctx) {
		return true
	}
	toolPath, toolInfo := subtitlecache.ExtractionTool(p.host.ffmpegPath())
	if toolInfo == nil {
		markClean()
		return false
	}
	toolDigest, ok := subtitlecache.ExtractionToolDigest(toolPath, toolInfo)
	if !ok || toolDigest == "" {
		markClean()
		return false
	}
	for {
		if p.ctx.Err() != nil {
			return false
		}
		if disk.HighWaterReached(p.highWaterPercent) || !p.host.subtitleExtractionEnabled() {
			markClean()
			return false
		}
		if !p.isSystemIdle(p.ctx) {
			return true
		}
		p.mu.Lock()
		cursor := p.cursor
		p.mu.Unlock()
		listCtx, cancel := context.WithTimeout(p.ctx, 10*time.Second)
		candidates, nextCursor, err := p.host.listEmbeddedTextSubtitleCandidatesAfter(listCtx, cursor, p.batchLimit)
		cancel()
		if err != nil {
			return true
		}
		for _, cand := range candidates {
			if p.ctx.Err() != nil {
				return false
			}
			if disk.HighWaterReached(p.highWaterPercent) || !p.host.subtitleExtractionEnabled() {
				markClean()
				return false
			}
			if !p.isSystemIdle(p.ctx) {
				return true
			}
			diskKey := subtitlecache.DiskKey(cand.ItemID, cand.SourceID, cand.Version, toolDigest)
			if diskKey == "" || disk.Has(diskKey) {
				continue
			}
			if p.isFailedBackedOff(diskKey) {
				continue
			}
			yielded := p.preextractOne(cand, toolPath, toolInfo, toolDigest, diskKey)
			if yielded {
				return true
			}
		}
		p.mu.Lock()
		p.cursor = nextCursor
		p.mu.Unlock()
		if nextCursor == nil {
			markClean()
			return false
		}
	}
}

func (p *subtitlePreextractor) isFailedBackedOff(key string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	exp, ok := p.failed[key]
	if !ok {
		return false
	}
	if exp.IsZero() || time.Now().Before(exp) {
		return true
	}
	delete(p.failed, key)
	return false
}

func (p *subtitlePreextractor) recordFailure(key string) {
	p.mu.Lock()
	now := time.Now()
	if len(p.failed) >= maxPreextractFailureEntries {
		for k, exp := range p.failed {
			if !exp.IsZero() && !now.Before(exp) {
				delete(p.failed, k)
			}
		}
		if len(p.failed) >= maxPreextractFailureEntries {
			// Drop one arbitrary entry to stay strictly bounded.
			for k := range p.failed {
				delete(p.failed, k)
				break
			}
		}
	}
	var exp time.Time
	if p.failureBackoff > 0 {
		exp = now.Add(p.failureBackoff)
	}
	p.failed[key] = exp
	snapshot := make([]string, 0, len(p.failed))
	for k, e := range p.failed {
		if e.IsZero() || now.Before(e) {
			snapshot = append(snapshot, k)
		}
	}
	failedPath := p.failedPath
	p.mu.Unlock()
	if failedPath != "" && p.failureBackoff == 0 {
		p.savePersistedFailures(failedPath, snapshot)
	}
}

func (p *subtitlePreextractor) loadPersistedFailures() {
	if p.failedPath == "" || p.failureBackoff > 0 {
		return
	}
	raw, err := os.ReadFile(p.failedPath)
	if err != nil || len(raw) == 0 || len(raw) > 512<<10 {
		return
	}
	var keys []string
	if json.Unmarshal(raw, &keys) != nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, key := range keys {
		if len(p.failed) >= maxPreextractFailureEntries {
			break
		}
		if len(key) == 64 {
			p.failed[key] = time.Time{}
		}
	}
}

func (p *subtitlePreextractor) savePersistedFailures(path string, keys []string) {
	encoded, err := json.Marshal(keys)
	if err != nil {
		return
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".preextract-failed-*.tmp")
	if err != nil {
		return
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(encoded); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
	}
}

func randomPreextractAttemptID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return ""
	}
	return hex.EncodeToString(b[:])
}

func (p *subtitlePreextractor) preextractOne(cand library.SubtitlePreextractCandidate, toolPath string, toolInfo os.FileInfo, toolDigest, diskKey string) (yielded bool) {
	disk := p.host.subtitleDiskCache()
	ffmpeg := p.host.ffmpegPath()
	attemptID := randomPreextractAttemptID()
	queuedAt := time.Now()
	dequeuedAt := queuedAt

	workCtx, workCancel := context.WithTimeout(p.ctx, media.BackgroundSubtitleExtractionTimeout)
	doneCh := make(chan struct{})

	p.mu.Lock()
	if p.ctx.Err() != nil || time.Now().Before(p.cooldownUntil) {
		p.mu.Unlock()
		workCancel()
		close(doneCh)
		return true
	}
	p.activeItem = cand.ItemID
	p.activeSource = cand.SourceID
	p.activeCancel = workCancel
	p.activeDone = doneCh
	p.activeReason = ""
	p.mu.Unlock()

	monitorDone := make(chan struct{})
	go func() {
		defer close(monitorDone)
		ticker := time.NewTicker(p.pollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-workCtx.Done():
				return
			case <-ticker.C:
				if !p.isSystemIdle(workCtx) {
					p.mu.Lock()
					if p.activeReason == "" {
						p.activeReason = "yielded"
					}
					p.mu.Unlock()
					workCancel()
					return
				}
			}
		}
	}()

	var timing subtitlecache.ExtractionTiming
	var validTracks []subtitlecache.Track
	var extractErr error
	var outcome string
	var publishing time.Time

	defer func() {
		workCancel()
		<-monitorDone
		p.mu.Lock()
		reason := p.activeReason
		p.activeItem = ""
		p.activeSource = ""
		p.activeCancel = nil
		p.activeDone = nil
		p.activeReason = ""
		p.mu.Unlock()
		close(doneCh)

		if reason != "" {
			outcome = reason
		} else if outcome == "" {
			switch {
			case extractErr == nil:
				outcome = "ready"
			case errors.Is(extractErr, context.DeadlineExceeded):
				outcome = "expired"
			case errors.Is(extractErr, library.ErrSourceChanged):
				outcome = "source_retired"
			case errors.Is(extractErr, context.Canceled):
				outcome = "cancelled"
			default:
				outcome = "failed"
			}
		}
		if outcome == "yielded" {
			yielded = true
		}
		if outcome == "failed" || outcome == "expired" {
			p.recordFailure(diskKey)
		}
		if attemptID != "" {
			p.host.observeSubtitlePreparation(subtitlecache.PreparationSettlement{
				ID:         attemptID,
				Outcome:    outcome,
				Queued:     queuedAt,
				Dequeued:   dequeuedAt,
				Publishing: publishing,
				At:         time.Now(),
				Tracks:     len(validTracks),
				Timing:     timing,
			})
		}
	}()

	matchesTool := func() bool {
		path, info := subtitlecache.ExtractionTool(ffmpeg)
		return path == toolPath && subtitlecache.SameExtractionTool(info, toolInfo)
	}
	if !matchesTool() {
		extractErr = library.ErrUnavailable
		return false
	}

	timing.Source.Begin()
	file, source, err := p.host.openBackgroundSubtitlePreextractSource(workCtx, cand.ItemID, cand.SourceID)
	timing.Source.EndNow()
	if err != nil {
		extractErr = err
		return false
	}
	if source.ReadVersion() != cand.Version {
		_ = file.Close()
		extractErr = library.ErrSourceChanged
		return false
	}

	var firstStream media.Stream
	var firstFormat string
	if source.Item.Media != nil {
		for _, stream := range source.Item.Media.Streams {
			if stream.CodecType == "subtitle" && !stream.IsExternal {
				if fmtName := media.SubtitleExtractFormat(stream.Codec); fmtName != "" {
					firstStream = stream
					firstFormat = fmtName
					break
				}
			}
		}
	}
	if firstFormat == "" {
		_ = file.Close()
		extractErr = media.ErrSubtitleExtraction
		return false
	}
	targets := embeddedTextSubtitleTargets(source, firstStream, firstFormat)

	timing.ReadSetup.Begin()
	read, err := p.host.prepareMediaSourceIO(workCtx, source)
	timing.ReadSetup.EndNow()
	defer timing.CleanupFinished()
	if err != nil {
		timing.CleanupStarted()
		extractErr = errors.Join(err, file.Close())
		return false
	}

	var extracted []media.ExtractedSubtitleTrack
	extractErr = func() (result error) {
		defer func() {
			if file != nil {
				timing.CleanupStarted()
				result = errors.Join(result, closePrimaryMediaSource(file, read))
			}
		}()
		return timing.RunRead(workCtx, read.Run, func(execution context.Context) (result error) {
			defer func() {
				timing.CleanupStarted()
				result = errors.Join(result, closePrimaryMediaSource(file, read))
				file = nil
			}()
			extracted, result = media.ExtractBackgroundSubtitles(execution, ffmpeg, file, targets)
			return result
		})
	}()
	timing.CleanupFinished()
	if extractErr != nil {
		return false
	}

	timing.Validate.Begin()
	for _, tr := range extracted {
		if _, parseErr := subtitle.Parse(tr.Data, subtitle.Format(tr.Format)); parseErr != nil {
			continue
		}
		validTracks = append(validTracks, subtitlecache.Track{
			Index:  tr.Index,
			Codec:  tr.Codec,
			Format: tr.Format,
			Data:   tr.Data,
		})
	}
	timing.Validate.EndNow()
	if len(validTracks) == 0 {
		extractErr = media.ErrSubtitleExtraction
		return false
	}

	timing.Revalidate.Begin()
	recheckFile, recheckSource, err := p.host.openBackgroundSubtitlePreextractSource(workCtx, cand.ItemID, cand.SourceID)
	if err == nil {
		err = recheckFile.Close()
	}
	timing.Revalidate.EndNow()
	if err != nil {
		extractErr = err
		return false
	}
	if recheckSource.ReadVersion() != cand.Version || !matchesTool() {
		extractErr = library.ErrSourceChanged
		return false
	}

	p.mu.Lock()
	interrupted := p.activeReason != "" || p.ctx.Err() != nil
	p.mu.Unlock()
	if interrupted {
		return false
	}

	publishing = time.Now()
	if putErr := disk.Put(diskKey, cand.ItemID, cand.SourceID, validTracks); putErr != nil {
		extractErr = putErr
		return false
	}

	// Guard against concurrent source retirement during disk.Put.
	p.mu.Lock()
	retiredDuringPut := p.activeReason == "source_retired"
	p.mu.Unlock()
	if retiredDuringPut {
		disk.Remove(diskKey)
		return false
	}

	outcome = "ready"
	return false
}
