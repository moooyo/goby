package server

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/moooyo/goby/internal/library"
	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/subtitle"
)

const (
	subtitlePreparingHeader      = "X-Goby-Subtitle-Preparing"
	subtitleExtractionQueueSize  = 8
	subtitleExtractionEntries    = 128
	subtitleExtractionBytes      = 64 << 20
	subtitleExtractionTTL        = 30 * time.Minute
	subtitleExtractionBackoff    = 30 * time.Second
	subtitleExtractionFastWait   = 500 * time.Millisecond
	subtitleExtractionNativeWait = 20 * time.Second
)

var (
	errSubtitlePreparing      = errors.New("embedded subtitle extraction is pending")
	errSubtitleExtractionBusy = errors.New("embedded subtitle extraction queue is full")
)

type subtitleExtractionKey struct {
	item, source, codec, format, tool string
	index                             int
	version                           library.MediaSourceReadVersion
}

type subtitleSourceKey struct {
	item, source, tool string
	version            library.MediaSourceReadVersion
}

func (k subtitleExtractionKey) sourceKey() subtitleSourceKey {
	return subtitleSourceKey{item: k.item, source: k.source, tool: k.tool, version: k.version}
}

type subtitleBundleResult struct {
	tracks         []subtitleDiskTrack
	fallbackSingle bool
}

type subtitleExtractionLoader func(context.Context, *subtitleExtractionTiming) ([]byte, error)
type subtitleBundleLoader func(context.Context, *subtitleExtractionTiming) (subtitleBundleResult, error)

// Only the bytes from a complete, validated extraction are shared. Authorization,
// subtitle metadata, cue filtering and transport timestamps belong to each request.
type subtitleExtractionCache struct {
	ctx     context.Context
	cancel  context.CancelFunc
	wake    chan struct{}
	done    chan struct{}
	observe func(subtitlePreparationSettlement)
	disk    *subtitleDiskCache

	mu                sync.Mutex
	onForegroundQueue func()
	queue             []*subtitleExtractionEntry
	entries           map[subtitleExtractionKey]*subtitleExtractionEntry
	inflightSources   map[subtitleSourceKey]*subtitleExtractionEntry
	bytes             int
	fault             *subtitleExtractionEntry
}

type subtitleExtractionEntry struct {
	key        subtitleExtractionKey
	sourceKey  subtitleSourceKey
	diskKey    string
	bundle     bool
	tool       os.FileInfo
	load       subtitleExtractionLoader
	loadBundle subtitleBundleLoader
	ready      chan struct{}
	ctx        context.Context
	cancel     context.CancelFunc
	requestID  string
	queued     time.Time

	// Accessed under cache.mu. Closing ready announces actual retirement.
	running           bool
	retirement        string
	finished          bool
	dequeued, readyAt time.Time
	used, expires     time.Time
	data              []byte
	err               error
}

func newSubtitleExtractionCache(observe func(subtitlePreparationSettlement)) *subtitleExtractionCache {
	return newSubtitleExtractionCacheWithDisk(observe, nil)
}

func newSubtitleExtractionCacheWithDisk(observe func(subtitlePreparationSettlement), disk *subtitleDiskCache) *subtitleExtractionCache {
	ctx, cancel := context.WithCancel(context.Background())
	c := &subtitleExtractionCache{
		ctx: ctx, cancel: cancel, wake: make(chan struct{}, 1), observe: observe, disk: disk,
		done:            make(chan struct{}),
		entries:         make(map[subtitleExtractionKey]*subtitleExtractionEntry),
		inflightSources: make(map[subtitleSourceKey]*subtitleExtractionEntry),
	}
	go c.run()
	return c
}

// Keep the configured invocation unchanged. A symlink or relative wrapper may
// read files relative to $0 that an executable stat cannot witness. A normal
// executable resolved through PATH is cacheable when its path is direct.
func subtitleExtractionTool(configured string) (string, os.FileInfo) {
	path, err := exec.LookPath(configured)
	if err != nil || !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return "", nil
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil || resolved != path {
		return "", nil
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return "", nil
	}
	return path, info
}

func sameSubtitleExtractionTool(first, second os.FileInfo) bool {
	return first != nil && second != nil && os.SameFile(first, second) && first.Size() == second.Size() &&
		first.ModTime().Equal(second.ModTime()) && media.FileChangeTime(first) == media.FileChangeTime(second)
}

func (c *subtitleExtractionCache) setOnForegroundQueue(fn func()) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.onForegroundQueue = fn
	c.mu.Unlock()
}

func (c *subtitleExtractionCache) hasActiveWork() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.queue) > 0 || len(c.inflightSources) > 0 {
		return true
	}
	for _, entry := range c.entries {
		if entry.running || !entry.finished {
			return true
		}
	}
	return false
}

func (c *subtitleExtractionCache) notifyForegroundQueued() {
	c.mu.Lock()
	fn := c.onForegroundQueue
	c.mu.Unlock()
	if fn != nil {
		fn()
	}
}

func (c *subtitleExtractionCache) read(ctx context.Context, key subtitleExtractionKey, tool os.FileInfo, wait time.Duration, load subtitleExtractionLoader) ([]byte, subtitleCacheObservation, error) {
	obs := subtitleCacheObservation{lookup: "not_admitted"}
	if c == nil {
		return nil, obs, library.ErrUnavailable
	}
	if err := ctx.Err(); err != nil {
		return nil, obs, err
	}
	requestID, _ := ctx.Value(requestIDKey).(string)
	entry, lookup, err := c.findOrQueue(key, tool, load, requestID)
	obs.lookup = lookup
	if err != nil {
		return nil, obs, err
	}
	if lookup == "queued" {
		c.notifyForegroundQueued()
	}
	return c.awaitEntry(ctx, key, entry, obs, wait)
}

func (c *subtitleExtractionCache) readBundle(ctx context.Context, key subtitleExtractionKey, tool os.FileInfo, toolDigest string, wait time.Duration, load subtitleBundleLoader) ([]byte, subtitleCacheObservation, error) {
	data, _, _, obs, err := c.readBundleWithParsed(ctx, key, tool, toolDigest, wait, load)
	return data, obs, err
}

func (c *subtitleExtractionCache) readBundleWithParsed(ctx context.Context, key subtitleExtractionKey, tool os.FileInfo, toolDigest string, wait time.Duration, load subtitleBundleLoader) ([]byte, *subtitle.Document, string, subtitleCacheObservation, error) {
	obs := subtitleCacheObservation{lookup: "not_admitted"}
	if c == nil {
		return nil, nil, "", obs, library.ErrUnavailable
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, "", obs, err
	}
	requestID, _ := ctx.Value(requestIDKey).(string)

	// Fast path 1: in-memory hit, backoff, or active in-flight track/source work.
	if entry, lookup, found, err := c.lookupMemory(key, tool, load != nil); found || err != nil {
		obs.lookup = lookup
		if err != nil {
			return nil, nil, "", obs, err
		}
		data, obs, err := c.awaitEntry(ctx, key, entry, obs, wait)
		return data, nil, "", obs, err
	}

	// Fast path 2: durable on-disk bundle cache checked outside cache.mu.
	var diskKey string
	if c.disk != nil {
		if toolDigest == "" && key.tool != "" && tool != nil {
			toolDigest, _ = subtitleExtractionToolDigest(key.tool, tool)
		}
		diskKey = subtitleDiskKey(key.item, key.source, key.version, toolDigest)
	}
	if c.disk != nil && diskKey != "" {
		if diskData, diskDigest, ok := c.disk.GetWithDigest(diskKey, key.index, key.codec, key.format); ok {
			if parsed, parseErr := subtitle.Parse(diskData, subtitle.Format(key.format)); parseErr != nil {
				c.disk.Remove(diskKey)
			} else {
				c.warmFromDisk(key, tool, diskData)
				return diskData, &parsed, diskDigest, subtitleCacheObservation{lookup: "disk_hit"}, nil
			}
		}
	}

	// Cold miss: re-check memory/in-flight and enqueue source-level extraction.
	entry, lookup, err := c.findOrQueueBundle(key, tool, diskKey, load, requestID)
	obs.lookup = lookup
	if err != nil {
		return nil, nil, "", obs, err
	}
	if lookup == "queued" {
		c.notifyForegroundQueued()
	}
	data, obs, err := c.awaitEntry(ctx, key, entry, obs, wait)
	return data, nil, "", obs, err
}

func (c *subtitleExtractionCache) awaitEntry(ctx context.Context, key subtitleExtractionKey, entry *subtitleExtractionEntry, obs subtitleCacheObservation, wait time.Duration) ([]byte, subtitleCacheObservation, error) {
	obs.id = entry.requestID
	// A small read can finish before the first response without borrowing the
	// background deadline. In-flight work is not owned by this HTTP request.
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-entry.ready:
	case <-timer.C:
		return nil, obs, errSubtitlePreparing
	case <-ctx.Done():
		return nil, obs, ctx.Err()
	case <-c.ctx.Done():
		return nil, obs, library.ErrUnavailable
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, obs, err
	}
	if c.ctx.Err() != nil {
		return nil, obs, library.ErrUnavailable
	}
	// For sibling waiters joined on a source-level bundle extraction, check the
	// sibling's published memory entry first.
	if entry.key != key {
		if target := c.entries[key]; target != nil && target.finished && target.retirement == "" && target.err == nil && len(target.data) > 0 {
			target.used = time.Now()
			obs.readyAt = target.readyAt
			return target.data, obs, nil
		}
		if entry.err != nil {
			return nil, obs, entry.err
		}
		if entry.retirement != "" {
			return nil, obs, library.ErrSourceChanged
		}
		// The source extraction succeeded via single-track fallback for another
		// track, or this sibling was skipped due to invalid syntax/budget.
		return nil, obs, errSubtitlePreparing
	}
	if entry.err != nil {
		return nil, obs, entry.err
	}
	if entry.retirement != "" {
		return nil, obs, library.ErrSourceChanged
	}
	entry.used = time.Now()
	obs.readyAt = entry.readyAt
	return entry.data, obs, nil
}

func (c *subtitleExtractionCache) lookupMemory(key subtitleExtractionKey, tool os.FileInfo, allowJoin bool) (*subtitleExtractionEntry, string, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ctx.Err() != nil {
		return nil, "not_admitted", false, library.ErrUnavailable
	}
	return c.lookupMemoryLocked(key, tool, allowJoin, time.Now())
}

func (c *subtitleExtractionCache) lookupMemoryLocked(key subtitleExtractionKey, tool os.FileInfo, allowJoin bool, now time.Time) (*subtitleExtractionEntry, string, bool, error) {
	if entry := c.entries[key]; entry != nil {
		if entry.retirement != "" {
			return nil, "not_admitted", false, library.ErrSourceChanged
		}
		if !sameSubtitleExtractionTool(entry.tool, tool) {
			if !entry.finished {
				return nil, "not_admitted", false, errSubtitlePreparing
			}
			c.remove(entry)
		} else if !entry.finished {
			if !allowJoin {
				return nil, "not_admitted", false, errSubtitlePreparing
			}
			return entry, "joined", true, nil
		} else if now.Before(entry.expires) {
			if entry.err != nil {
				return entry, "backoff", true, nil
			}
			return entry, "hit", true, nil
		} else {
			c.remove(entry)
		}
	}
	if active := c.inflightSources[key.sourceKey()]; active != nil {
		if active.retirement != "" {
			return nil, "not_admitted", false, library.ErrSourceChanged
		}
		if !sameSubtitleExtractionTool(active.tool, tool) {
			return nil, "not_admitted", false, errSubtitlePreparing
		}
		if !active.finished {
			if !allowJoin {
				return nil, "not_admitted", false, errSubtitlePreparing
			}
			return active, "joined", true, nil
		}
		delete(c.inflightSources, key.sourceKey())
	}
	return nil, "not_admitted", false, nil
}

func (c *subtitleExtractionCache) warmFromDisk(key subtitleExtractionKey, tool os.FileInfo, data []byte) {
	if len(data) == 0 || len(data) > subtitleExtractionBytes {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ctx.Err() != nil {
		return
	}
	now := time.Now()
	if existing := c.entries[key]; existing != nil {
		if !existing.finished || existing.retirement != "" {
			return
		}
		if existing.err == nil && len(existing.data) > 0 && sameSubtitleExtractionTool(existing.tool, tool) && now.Before(existing.expires) {
			existing.used = now
			return
		}
		c.remove(existing)
	}
	for _, entry := range c.entries {
		if entry.finished && !now.Before(entry.expires) {
			c.remove(entry)
		}
	}
	for len(c.entries) >= subtitleExtractionEntries || c.bytes+len(data) > subtitleExtractionBytes {
		if !c.evict() {
			return
		}
	}
	ready := make(chan struct{})
	close(ready)
	cp := make([]byte, len(data))
	copy(cp, data)
	ctx, cancel := context.WithCancel(c.ctx)
	cancel()
	c.entries[key] = &subtitleExtractionEntry{
		key: key, sourceKey: key.sourceKey(), tool: tool, ready: ready,
		ctx: ctx, cancel: cancel, finished: true,
		used: now, expires: now.Add(subtitleExtractionTTL), data: cp,
	}
	c.bytes += len(cp)
}

func (c *subtitleExtractionCache) findOrQueue(key subtitleExtractionKey, tool os.FileInfo, load subtitleExtractionLoader, requestID string) (*subtitleExtractionEntry, string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ctx.Err() != nil {
		return nil, "not_admitted", library.ErrUnavailable
	}
	now := time.Now()
	if entry, lookup, found, err := c.lookupMemoryLocked(key, tool, load != nil, now); found || err != nil {
		return entry, lookup, err
	}
	if c.fault != nil {
		return nil, "not_admitted", library.ErrUnavailable
	}
	if load == nil {
		return nil, "not_admitted", errSubtitlePreparing
	}
	for _, entry := range c.entries {
		if entry.finished && !now.Before(entry.expires) {
			c.remove(entry)
		}
	}
	if len(c.queue) >= subtitleExtractionQueueSize {
		return nil, "not_admitted", errSubtitleExtractionBusy
	}
	if len(c.entries) >= subtitleExtractionEntries && !c.evict() {
		return nil, "not_admitted", errSubtitleExtractionBusy
	}
	ctx, cancel := context.WithDeadline(c.ctx, now.Add(media.BackgroundSubtitleExtractionTimeout))
	entry := &subtitleExtractionEntry{
		key: key, sourceKey: key.sourceKey(), tool: tool, load: load,
		ready: make(chan struct{}), ctx: ctx, cancel: cancel, requestID: requestID,
	}
	c.entries[key] = entry
	entry.queued = time.Now()
	c.queue = append(c.queue, entry)
	select {
	case c.wake <- struct{}{}:
	default:
	}
	return entry, "queued", nil
}

func (c *subtitleExtractionCache) findOrQueueBundle(key subtitleExtractionKey, tool os.FileInfo, diskKey string, load subtitleBundleLoader, requestID string) (*subtitleExtractionEntry, string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ctx.Err() != nil {
		return nil, "not_admitted", library.ErrUnavailable
	}
	now := time.Now()
	if entry, lookup, found, err := c.lookupMemoryLocked(key, tool, load != nil, now); found || err != nil {
		return entry, lookup, err
	}
	if c.fault != nil {
		return nil, "not_admitted", library.ErrUnavailable
	}
	if load == nil {
		return nil, "not_admitted", errSubtitlePreparing
	}
	for _, entry := range c.entries {
		if entry.finished && !now.Before(entry.expires) {
			c.remove(entry)
		}
	}
	if len(c.queue) >= subtitleExtractionQueueSize {
		return nil, "not_admitted", errSubtitleExtractionBusy
	}
	if len(c.entries) >= subtitleExtractionEntries && !c.evict() {
		return nil, "not_admitted", errSubtitleExtractionBusy
	}
	ctx, cancel := context.WithDeadline(c.ctx, now.Add(media.BackgroundSubtitleExtractionTimeout))
	sk := key.sourceKey()
	entry := &subtitleExtractionEntry{
		key: key, sourceKey: sk, diskKey: diskKey, bundle: true, tool: tool, loadBundle: load,
		ready: make(chan struct{}), ctx: ctx, cancel: cancel, requestID: requestID,
	}
	c.entries[key] = entry
	c.inflightSources[sk] = entry
	entry.queued = time.Now()
	c.queue = append(c.queue, entry)
	select {
	case c.wake <- struct{}{}:
	default:
	}
	return entry, "queued", nil
}

func (c *subtitleExtractionCache) remove(entry *subtitleExtractionEntry) {
	c.bytes -= len(entry.data)
	delete(c.entries, entry.key)
	if c.inflightSources[entry.sourceKey] == entry {
		delete(c.inflightSources, entry.sourceKey)
	}
}

func (c *subtitleExtractionCache) evict() bool {
	return c.evictExcept(nil)
}

func (c *subtitleExtractionCache) evictExcept(keep *subtitleExtractionEntry) bool {
	var oldest *subtitleExtractionEntry
	for _, entry := range c.entries {
		if entry != keep && entry.finished && (oldest == nil || entry.used.Before(oldest.used)) {
			oldest = entry
		}
	}
	if oldest == nil {
		return false
	}
	c.remove(oldest)
	return true
}

func (c *subtitleExtractionCache) next() *subtitleExtractionEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ctx.Err() != nil || len(c.queue) == 0 {
		return nil
	}
	entry := c.queue[0]
	copy(c.queue, c.queue[1:])
	c.queue[len(c.queue)-1] = nil
	c.queue = c.queue[:len(c.queue)-1]
	entry.running = true
	entry.dequeued = time.Now()
	return entry
}

func (c *subtitleExtractionCache) run() {
	defer close(c.done)
	for c.ctx.Err() == nil {
		if entry := c.next(); entry != nil {
			var bundle subtitleBundleResult
			var timing subtitleExtractionTiming
			err := entry.ctx.Err()
			if err == nil {
				if entry.loadBundle != nil {
					bundle, err = entry.loadBundle(entry.ctx, &timing)
				} else {
					var data []byte
					data, err = entry.load(entry.ctx, &timing)
					if err == nil {
						bundle.tracks = []subtitleDiskTrack{{
							Index:  entry.key.index,
							Codec:  entry.key.codec,
							Format: entry.key.format,
							Data:   data,
						}}
					}
				}
				if entry.ctx.Err() != nil {
					bundle, err = subtitleBundleResult{}, errors.Join(err, entry.ctx.Err())
				}
			}
			// Persist to durable disk cache before marking ready so immediate
			// post-200 restarts reliably observe the sealed bundle. Disk errors
			// degrade gracefully to in-memory publication.
			wroteDisk := false
			if err == nil && c.disk != nil && entry.diskKey != "" && len(bundle.tracks) > 0 && c.ctx.Err() == nil {
				c.mu.Lock()
				retired := entry.retirement != ""
				c.mu.Unlock()
				if !retired {
					if putErr := c.disk.Put(entry.diskKey, entry.key.item, entry.key.source, bundle.tracks); putErr == nil {
						wroteDisk = true
					}
				}
			}
			entry.cancel()
			settled, cancelled, purgeDisk := c.finish(entry, bundle, err, timing)
			if wroteDisk && purgeDisk && c.disk != nil && entry.diskKey != "" {
				c.disk.Remove(entry.diskKey)
			}
			c.report(settled)
			c.report(cancelled...)
			continue
		}
		select {
		case <-c.ctx.Done():
			return
		case <-c.wake:
		}
	}
}

func (c *subtitleExtractionCache) finish(entry *subtitleExtractionEntry, bundle subtitleBundleResult, err error, timing subtitleExtractionTiming) (settled subtitlePreparationSettlement, cancelled []subtitlePreparationSettlement, purgeDisk bool) {
	publishing := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	outcome := "failed"
	publishedTracks := 0
	defer func() {
		settled = settleSubtitlePreparation(entry, outcome, publishing, timing, publishedTracks, bundle.fallbackSingle)
	}()
	entry.load = nil
	entry.loadBundle = nil
	entry.running = false
	if c.inflightSources[entry.sourceKey] == entry {
		delete(c.inflightSources, entry.sourceKey)
	}
	if errors.Is(err, media.ErrProcessRetirementUnknown) {
		// A returned callback is not proof of process or descriptor retirement.
		// Preserve the exact owner's fault and never admit a replacement worker.
		outcome = "retirement_unknown"
		entry.err = media.ErrProcessRetirementUnknown
		c.fault = entry
		c.remove(entry)
		cancelled = c.cancelQueue("worker_unavailable")
		purgeDisk = true
		return
	}
	if entry.retirement != "" || c.ctx.Err() != nil {
		outcome = entry.retirement
		if outcome == "" {
			outcome = "shutdown"
		}
		c.remove(entry)
		purgeDisk = true
		return
	}
	now := time.Now()
	entry.used = now

	var requestedData []byte
	if err == nil {
		for _, tr := range bundle.tracks {
			if tr.Index == entry.key.index && tr.Codec == entry.key.codec && tr.Format == entry.key.format {
				requestedData = tr.Data
				break
			}
		}
		if len(requestedData) == 0 || len(requestedData) > media.MaxSubtitleExtractionBytes {
			err = media.ErrSubtitleExtraction
		}
	}
	if err != nil {
		switch {
		case errors.Is(err, context.DeadlineExceeded):
			outcome = "expired"
		case errors.Is(err, context.Canceled):
			outcome = "cancelled"
		case errors.Is(err, library.ErrSourceChanged):
			outcome = "source_retired"
		}
		// Do not retain stderr or any caller-specific authority failure in a
		// reusable entry. Another authorized caller may start its own work.
		switch {
		case errors.Is(err, media.ErrOutputLimit), errors.Is(err, subtitle.ErrLimitExceeded):
			entry.err = subtitle.ErrLimitExceeded
		case errors.Is(err, media.ErrSubtitleExtraction), errors.Is(err, context.DeadlineExceeded), errors.Is(err, subtitle.ErrInvalidDocument), errors.Is(err, subtitle.ErrInvalidEncoding):
			entry.err = media.ErrSubtitleExtraction
		default:
			entry.err = library.ErrUnavailable
			c.remove(entry)
			return
		}
		if outcome == "failed" {
			outcome = "backoff"
		}
		entry.finished = true
		entry.expires = now.Add(subtitleExtractionBackoff)
		return
	}
	// Evict finished entries only, never free a slot for work still running.
	for c.bytes+len(requestedData) > subtitleExtractionBytes {
		if !c.evict() {
			entry.err = library.ErrUnavailable
			c.remove(entry)
			return
		}
	}
	entry.finished = true
	entry.expires = now.Add(subtitleExtractionTTL)
	entry.data = make([]byte, len(requestedData))
	copy(entry.data, requestedData)
	c.bytes += len(requestedData)
	publishedTracks = len(bundle.tracks)
	outcome = "ready"

	// Best-effort publish sibling tracks from the same single-pass extraction
	// into memory so immediate track switches hit RAM without even disk I/O.
	readyAt := time.Now()
	entry.readyAt = readyAt
	for _, tr := range bundle.tracks {
		if tr.Index == entry.key.index && tr.Codec == entry.key.codec && tr.Format == entry.key.format {
			continue
		}
		if len(tr.Data) == 0 || len(tr.Data) > media.MaxSubtitleExtractionBytes {
			continue
		}
		sibKey := subtitleExtractionKey{
			item: entry.key.item, source: entry.key.source, version: entry.key.version,
			index: tr.Index, codec: tr.Codec, format: tr.Format, tool: entry.key.tool,
		}
		if existing := c.entries[sibKey]; existing != nil {
			if !existing.finished {
				continue
			}
			c.remove(existing)
		}
		for len(c.entries) >= subtitleExtractionEntries || c.bytes+len(tr.Data) > subtitleExtractionBytes {
			if !c.evictExcept(entry) {
				break
			}
		}
		if len(c.entries) >= subtitleExtractionEntries || c.bytes+len(tr.Data) > subtitleExtractionBytes {
			continue
		}
		ready := make(chan struct{})
		close(ready)
		cp := make([]byte, len(tr.Data))
		copy(cp, tr.Data)
		sibCtx, sibCancel := context.WithCancel(c.ctx)
		sibCancel()
		c.entries[sibKey] = &subtitleExtractionEntry{
			key: sibKey, sourceKey: entry.sourceKey, tool: entry.tool, ready: ready,
			ctx: sibCtx, cancel: sibCancel, requestID: entry.requestID,
			finished: true, readyAt: readyAt, used: now, expires: now.Add(subtitleExtractionTTL),
			data: cp,
		}
		c.bytes += len(cp)
	}
	return
}

// Called with cache.mu held, exactly where the original ready notification
// belongs. It snapshots timings but never waits for diagnostic storage.
func settleSubtitlePreparation(entry *subtitleExtractionEntry, outcome string, publishing time.Time, timing subtitleExtractionTiming, tracks int, fallbackSingle bool) subtitlePreparationSettlement {
	at := time.Now()
	if outcome == "ready" && entry.readyAt.IsZero() {
		entry.readyAt = at
	}
	close(entry.ready)
	return subtitlePreparationSettlement{id: entry.requestID, outcome: outcome,
		queued: entry.queued, dequeued: entry.dequeued, publishing: publishing, at: at,
		tracks: tracks, fallbackSingle: fallbackSingle, timing: timing}
}

func (c *subtitleExtractionCache) report(records ...subtitlePreparationSettlement) {
	if c.observe == nil {
		return
	}
	for _, record := range records {
		if record.id != "" {
			c.observe(record)
		}
	}
}

// Publication invalidates both ready data and pending work for the exact source.
// A running job stays charged until its descriptor and read owner really retire.
func (c *subtitleExtractionCache) retireSource(item, source string) *subtitleExtractionEntry {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	matches := func(entry *subtitleExtractionEntry) bool {
		return entry.key.item == item && entry.key.source == source
	}
	var pending *subtitleExtractionEntry
	var settled []subtitlePreparationSettlement
	if c.fault != nil && matches(c.fault) {
		pending = c.fault
	}
	for _, entry := range c.entries {
		if matches(entry) {
			settled = c.retire(entry, "source_retired", settled)
			if entry.running {
				pending = entry // There is only one running worker.
			}
		}
	}
	c.dropRetiredQueueEntries()
	c.mu.Unlock()
	if c.disk != nil {
		c.disk.RetireSource(item, source)
	}
	c.report(settled...)
	return pending
}

func (entry *subtitleExtractionEntry) waitRetirement(ctx context.Context) error {
	if entry == nil {
		return nil
	}
	select {
	case <-entry.ready:
		if errors.Is(entry.err, media.ErrProcessRetirementUnknown) {
			return media.ErrProcessRetirementUnknown
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Caller holds c.mu. Only the worker settles a running entry's receipt.
func (c *subtitleExtractionCache) retire(entry *subtitleExtractionEntry, reason string, settled []subtitlePreparationSettlement) []subtitlePreparationSettlement {
	if entry.retirement == "" {
		entry.retirement = reason
	}
	entry.cancel()
	if entry.running {
		return settled
	}
	if !entry.finished {
		record := settleSubtitlePreparation(entry, entry.retirement, time.Time{}, subtitleExtractionTiming{}, 0, false)
		settled = append(settled, record)
	}
	c.remove(entry)
	return settled
}

func (c *subtitleExtractionCache) dropRetiredQueueEntries() {
	c.queue = slices.DeleteFunc(c.queue, func(entry *subtitleExtractionEntry) bool { return entry.retirement != "" })
}

func (c *subtitleExtractionCache) cancelQueue(reason string) (settled []subtitlePreparationSettlement) {
	for _, entry := range c.queue {
		entry.err = library.ErrUnavailable
		settled = c.retire(entry, reason, settled)
	}
	c.queue = nil
	return settled
}

func (c *subtitleExtractionCache) beginClose() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.cancel()
	settled := c.cancelQueue("shutdown")
	for _, entry := range c.entries {
		settled = c.retire(entry, "shutdown", settled)
	}
	c.mu.Unlock()
	c.report(settled...)
}

func (c *subtitleExtractionCache) close(ctx context.Context) error {
	if c == nil {
		return nil
	}
	c.beginClose()
	select {
	case <-c.done:
		diskErr := c.disk.Close()
		if c.fault != nil {
			return errors.Join(media.ErrProcessRetirementUnknown, diskErr)
		}
		return diskErr
	case <-ctx.Done():
		return ctx.Err()
	}
}
