package subtitlecache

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
	// FastWait is the short foreground wait budget before returning a preparing hint.
	FastWait = 500 * time.Millisecond
	// NativeWait is the longer wait budget for native HLS subtitle clients.
	NativeWait = 20 * time.Second

	subtitleExtractionWorkers   = 4
	subtitleExtractionQueueSize = 64
	subtitleExtractionEntries   = 128
	subtitleExtractionBytes     = 64 << 20
	subtitleExtractionTTL       = 30 * time.Minute
	subtitleExtractionBackoff   = 30 * time.Second
)

var (
	// ErrPreparing indicates that embedded subtitle extraction is still pending.
	ErrPreparing = errors.New("embedded subtitle extraction is pending")
	// ErrBusy indicates that the embedded subtitle extraction queue is full.
	ErrBusy = errors.New("embedded subtitle extraction queue is full")
)

// Key identifies one embedded subtitle track extracted with a witnessed tool.
type Key struct {
	Item    string
	Source  string
	Codec   string
	Format  string
	Tool    string
	Index   int
	Version library.MediaSourceReadVersion
}

type sourceKey struct {
	item, source, tool string
	version            library.MediaSourceReadVersion
}

func (k Key) sourceKey() sourceKey {
	return sourceKey{item: k.Item, source: k.Source, tool: k.Tool, version: k.Version}
}

// BundleResult holds validated tracks produced by a single-pass multi-track extraction.
type BundleResult struct {
	Tracks         []Track
	FallbackSingle bool
}

// Loader extracts a single subtitle track payload.
type Loader func(context.Context, *ExtractionTiming) ([]byte, error)

// BundleLoader extracts a bundle of sibling subtitle tracks from one source.
type BundleLoader func(context.Context, *ExtractionTiming) (BundleResult, error)

// ExtractionCache deduplicates and caches validated embedded subtitle extractions
// in memory and optionally seals multi-track bundles to a DiskCache. Only bytes
// from complete, validated extractions are shared; authorization, cue filtering,
// and transport timestamps belong to each caller.
type ExtractionCache struct {
	ctx     context.Context
	cancel  context.CancelFunc
	wake    chan struct{}
	done    chan struct{}
	wg      sync.WaitGroup
	observe func(PreparationSettlement)
	disk    *DiskCache

	mu                sync.Mutex
	onForegroundQueue func()
	queue             []*ExtractionEntry
	entries           map[Key]*ExtractionEntry
	inflightSources   map[sourceKey]*ExtractionEntry
	bytes             int
	fault             *ExtractionEntry
	faults            []*ExtractionEntry
}

// ExtractionEntry represents an admitted extraction task and serves as a
// retirement handle returned by RetireSource.
type ExtractionEntry struct {
	key        Key
	sourceKey  sourceKey
	diskKey    string
	bundle     bool
	tool       os.FileInfo
	load       Loader
	loadBundle BundleLoader
	ready      chan struct{}
	ctx        context.Context
	cancel     context.CancelFunc
	requestID  string
	queued     time.Time

	// waitEntries is populated only on composite retirement handles returned
	// when RetireSource retires multiple concurrent running/faulted workers
	// for the same (item, source).
	waitEntries []*ExtractionEntry

	// Accessed under cache.mu. Closing ready announces actual retirement.
	running           bool
	retirement        string
	finished          bool
	dequeued, readyAt time.Time
	used, expires     time.Time
	data              []byte
	err               error
}

// NewExtractionCache creates an ExtractionCache backed by an optional DiskCache
// and starts its background extraction worker pool.
func NewExtractionCache(observe func(PreparationSettlement), disk *DiskCache) *ExtractionCache {
	ctx, cancel := context.WithCancel(context.Background())
	c := &ExtractionCache{
		ctx: ctx, cancel: cancel, wake: make(chan struct{}, subtitleExtractionWorkers), observe: observe, disk: disk,
		done:            make(chan struct{}),
		entries:         make(map[Key]*ExtractionEntry),
		inflightSources: make(map[sourceKey]*ExtractionEntry),
	}
	c.wg.Add(subtitleExtractionWorkers)
	for range subtitleExtractionWorkers {
		go func() {
			defer c.wg.Done()
			c.run()
		}()
	}
	go func() {
		c.wg.Wait()
		close(c.done)
	}()
	return c
}

// Disk returns the optional durable DiskCache backing this extraction cache.
func (c *ExtractionCache) Disk() *DiskCache {
	if c == nil {
		return nil
	}
	return c.disk
}

// ExtractionTool resolves and witnesses a cacheable extraction executable.
// Keep the configured invocation unchanged: a symlink or relative wrapper may
// read files relative to $0 that an executable stat cannot witness. A normal
// executable resolved through PATH is cacheable when its path is direct.
func ExtractionTool(configured string) (string, os.FileInfo) {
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

// SameExtractionTool reports whether two file stats witness the exact same
// unmodified executable binary.
func SameExtractionTool(first, second os.FileInfo) bool {
	return first != nil && second != nil && os.SameFile(first, second) && first.Size() == second.Size() &&
		first.ModTime().Equal(second.ModTime()) && media.FileChangeTime(first) == media.FileChangeTime(second)
}

// SetOnForegroundQueue registers a callback invoked whenever a cold foreground
// extraction is admitted to the queue.
func (c *ExtractionCache) SetOnForegroundQueue(fn func()) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.onForegroundQueue = fn
	c.mu.Unlock()
}

// HasActiveWork reports whether any extraction task is queued or running.
func (c *ExtractionCache) HasActiveWork() bool {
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

// RetainedBytes returns the total payload bytes currently retained in RAM.
func (c *ExtractionCache) RetainedBytes() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.bytes
}

// Metrics is a point-in-time snapshot of the embedded subtitle extraction cache.
type Metrics struct {
	Entries    int
	MaxEntries int
	Bytes      int
	MaxBytes   int
	Queued     int
	MaxQueue   int
	InFlight   int
}

// Metrics reports current cache occupancy, queue depth, and active extractions.
func (c *ExtractionCache) Metrics() Metrics {
	if c == nil {
		return Metrics{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	inFlight := 0
	for _, entry := range c.entries {
		if entry.running {
			inFlight++
		}
	}
	return Metrics{
		Entries:    len(c.entries),
		MaxEntries: subtitleExtractionEntries,
		Bytes:      c.bytes,
		MaxBytes:   subtitleExtractionBytes,
		Queued:     len(c.queue),
		MaxQueue:   subtitleExtractionQueueSize,
		InFlight:   inFlight,
	}
}

// RunningReady returns the ready channel of the currently running extraction
// for itemID, or nil if no extraction for itemID is actively running.
func (c *ExtractionCache) RunningReady(itemID string) <-chan struct{} {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, entry := range c.entries {
		if entry.running && entry.key.Item == itemID {
			return entry.ready
		}
	}
	return nil
}

func (c *ExtractionCache) notifyForegroundQueued() {
	c.mu.Lock()
	fn := c.onForegroundQueue
	c.mu.Unlock()
	if fn != nil {
		fn()
	}
}

// Read returns cached bytes for key, joins an in-flight extraction, or admits a
// new single-track extraction if load is non-nil.
func (c *ExtractionCache) Read(ctx context.Context, requestID string, key Key, tool os.FileInfo, wait time.Duration, load Loader) ([]byte, CacheObservation, error) {
	obs := CacheObservation{Lookup: "not_admitted"}
	if c == nil {
		return nil, obs, library.ErrUnavailable
	}
	if err := ctx.Err(); err != nil {
		return nil, obs, err
	}
	entry, lookup, err := c.findOrQueue(key, tool, load, requestID)
	obs.Lookup = lookup
	if err != nil {
		return nil, obs, err
	}
	if lookup == "queued" {
		c.notifyForegroundQueued()
	}
	return c.awaitEntry(ctx, key, entry, obs, wait)
}

// ReadBundle returns cached bytes for key using the multi-track bundle cache.
func (c *ExtractionCache) ReadBundle(ctx context.Context, requestID string, key Key, tool os.FileInfo, toolDigest string, wait time.Duration, load BundleLoader) ([]byte, CacheObservation, error) {
	data, _, _, obs, err := c.ReadBundleWithParsed(ctx, requestID, key, tool, toolDigest, wait, load)
	return data, obs, err
}

// ReadBundleWithParsed checks RAM, durable disk bundles, and in-flight source
// extractions before admitting a new multi-track extraction. On a verified disk
// hit it also returns the parsed subtitle document and its verified SHA-256 hex.
func (c *ExtractionCache) ReadBundleWithParsed(ctx context.Context, requestID string, key Key, tool os.FileInfo, toolDigest string, wait time.Duration, load BundleLoader) ([]byte, *subtitle.Document, string, CacheObservation, error) {
	obs := CacheObservation{Lookup: "not_admitted"}
	if c == nil {
		return nil, nil, "", obs, library.ErrUnavailable
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, "", obs, err
	}

	// Fast path 1: in-memory hit, backoff, or active in-flight track/source work.
	if entry, lookup, found, err := c.lookupMemory(key, tool, load != nil); found || err != nil {
		obs.Lookup = lookup
		if err != nil {
			return nil, nil, "", obs, err
		}
		data, obs, err := c.awaitEntry(ctx, key, entry, obs, wait)
		return data, nil, "", obs, err
	}

	// Fast path 2: durable on-disk bundle cache checked outside cache.mu.
	var diskKey string
	if c.disk != nil {
		if toolDigest == "" && key.Tool != "" && tool != nil {
			toolDigest, _ = ExtractionToolDigest(key.Tool, tool)
		}
		diskKey = DiskKey(key.Item, key.Source, key.Version, toolDigest)
	}
	if c.disk != nil && diskKey != "" {
		if diskData, diskDigest, ok := c.disk.GetWithDigest(diskKey, key.Index, key.Codec, key.Format); ok {
			if parsed, parseErr := subtitle.Parse(diskData, subtitle.Format(key.Format)); parseErr != nil {
				c.disk.Remove(diskKey)
			} else {
				c.warmFromDisk(key, tool, diskData)
				return diskData, &parsed, diskDigest, CacheObservation{Lookup: "disk_hit"}, nil
			}
		}
	}

	// Cold miss: re-check memory/in-flight and enqueue source-level extraction.
	entry, lookup, err := c.findOrQueueBundle(key, tool, diskKey, load, requestID)
	obs.Lookup = lookup
	if err != nil {
		return nil, nil, "", obs, err
	}
	if lookup == "queued" {
		c.notifyForegroundQueued()
	}
	data, obs, err := c.awaitEntry(ctx, key, entry, obs, wait)
	return data, nil, "", obs, err
}

func (c *ExtractionCache) awaitEntry(ctx context.Context, key Key, entry *ExtractionEntry, obs CacheObservation, wait time.Duration) ([]byte, CacheObservation, error) {
	obs.ID = entry.requestID
	// A small read can finish before the first response without borrowing the
	// background deadline. In-flight work is not owned by this caller request.
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-entry.ready:
	case <-timer.C:
		return nil, obs, ErrPreparing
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
			obs.ReadyAt = target.readyAt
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
		return nil, obs, ErrPreparing
	}
	if entry.err != nil {
		return nil, obs, entry.err
	}
	if entry.retirement != "" {
		return nil, obs, library.ErrSourceChanged
	}
	entry.used = time.Now()
	obs.ReadyAt = entry.readyAt
	return entry.data, obs, nil
}

func (c *ExtractionCache) lookupMemory(key Key, tool os.FileInfo, allowJoin bool) (*ExtractionEntry, string, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ctx.Err() != nil {
		return nil, "not_admitted", false, library.ErrUnavailable
	}
	return c.lookupMemoryLocked(key, tool, allowJoin, time.Now())
}

func (c *ExtractionCache) lookupMemoryLocked(key Key, tool os.FileInfo, allowJoin bool, now time.Time) (*ExtractionEntry, string, bool, error) {
	if entry := c.entries[key]; entry != nil {
		if entry.retirement != "" {
			return nil, "not_admitted", false, library.ErrSourceChanged
		}
		if !SameExtractionTool(entry.tool, tool) {
			if !entry.finished {
				return nil, "not_admitted", false, ErrPreparing
			}
			c.remove(entry)
		} else if !entry.finished {
			if !allowJoin {
				return nil, "not_admitted", false, ErrPreparing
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
		if !SameExtractionTool(active.tool, tool) {
			return nil, "not_admitted", false, ErrPreparing
		}
		if !active.finished {
			if !allowJoin {
				return nil, "not_admitted", false, ErrPreparing
			}
			return active, "joined", true, nil
		}
		delete(c.inflightSources, key.sourceKey())
	}
	return nil, "not_admitted", false, nil
}

func (c *ExtractionCache) warmFromDisk(key Key, tool os.FileInfo, data []byte) {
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
		if existing.err == nil && len(existing.data) > 0 && SameExtractionTool(existing.tool, tool) && now.Before(existing.expires) {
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
	c.entries[key] = &ExtractionEntry{
		key: key, sourceKey: key.sourceKey(), tool: tool, ready: ready,
		ctx: ctx, cancel: cancel, finished: true,
		used: now, expires: now.Add(subtitleExtractionTTL), data: cp,
	}
	c.bytes += len(cp)
}

func (c *ExtractionCache) findOrQueue(key Key, tool os.FileInfo, load Loader, requestID string) (*ExtractionEntry, string, error) {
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
		return nil, "not_admitted", ErrPreparing
	}
	for _, entry := range c.entries {
		if entry.finished && !now.Before(entry.expires) {
			c.remove(entry)
		}
	}
	if len(c.queue) >= subtitleExtractionQueueSize {
		return nil, "not_admitted", ErrBusy
	}
	if len(c.entries) >= subtitleExtractionEntries && !c.evict() {
		return nil, "not_admitted", ErrBusy
	}
	ctx, cancel := context.WithDeadline(c.ctx, now.Add(media.BackgroundSubtitleExtractionTimeout))
	entry := &ExtractionEntry{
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

func (c *ExtractionCache) findOrQueueBundle(key Key, tool os.FileInfo, diskKey string, load BundleLoader, requestID string) (*ExtractionEntry, string, error) {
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
		return nil, "not_admitted", ErrPreparing
	}
	for _, entry := range c.entries {
		if entry.finished && !now.Before(entry.expires) {
			c.remove(entry)
		}
	}
	if len(c.queue) >= subtitleExtractionQueueSize {
		return nil, "not_admitted", ErrBusy
	}
	if len(c.entries) >= subtitleExtractionEntries && !c.evict() {
		return nil, "not_admitted", ErrBusy
	}
	ctx, cancel := context.WithDeadline(c.ctx, now.Add(media.BackgroundSubtitleExtractionTimeout))
	sk := key.sourceKey()
	entry := &ExtractionEntry{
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

func (c *ExtractionCache) remove(entry *ExtractionEntry) {
	c.bytes -= len(entry.data)
	delete(c.entries, entry.key)
	if c.inflightSources[entry.sourceKey] == entry {
		delete(c.inflightSources, entry.sourceKey)
	}
}

func (c *ExtractionCache) evict() bool {
	return c.evictExcept(nil)
}

func (c *ExtractionCache) evictExcept(keep *ExtractionEntry) bool {
	var oldest *ExtractionEntry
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

func (c *ExtractionCache) next() *ExtractionEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ctx.Err() != nil || c.fault != nil || len(c.queue) == 0 {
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

func (c *ExtractionCache) run() {
	for c.ctx.Err() == nil {
		if entry := c.next(); entry != nil {
			var bundle BundleResult
			var timing ExtractionTiming
			err := entry.ctx.Err()
			if err == nil {
				if entry.loadBundle != nil {
					bundle, err = entry.loadBundle(entry.ctx, &timing)
				} else {
					var data []byte
					data, err = entry.load(entry.ctx, &timing)
					if err == nil {
						bundle.Tracks = []Track{{
							Index:  entry.key.Index,
							Codec:  entry.key.Codec,
							Format: entry.key.Format,
							Data:   data,
						}}
					}
				}
				if entry.ctx.Err() != nil {
					bundle, err = BundleResult{}, errors.Join(err, entry.ctx.Err())
				}
			}
			// Persist to durable disk cache before marking ready so immediate
			// post-200 restarts reliably observe the sealed bundle. Disk errors
			// degrade gracefully to in-memory publication.
			wroteDisk := false
			if err == nil && c.disk != nil && entry.diskKey != "" && len(bundle.Tracks) > 0 && c.ctx.Err() == nil {
				c.mu.Lock()
				retired := entry.retirement != ""
				c.mu.Unlock()
				if !retired {
					if putErr := c.disk.Put(entry.diskKey, entry.key.Item, entry.key.Source, bundle.Tracks); putErr == nil {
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

func (c *ExtractionCache) finish(entry *ExtractionEntry, bundle BundleResult, err error, timing ExtractionTiming) (settled PreparationSettlement, cancelled []PreparationSettlement, purgeDisk bool) {
	publishing := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	outcome := "failed"
	publishedTracks := 0
	defer func() {
		settled = settlePreparation(entry, outcome, publishing, timing, publishedTracks, bundle.FallbackSingle)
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
		if c.fault == nil {
			c.fault = entry
		}
		c.faults = append(c.faults, entry)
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
		for _, tr := range bundle.Tracks {
			if tr.Index == entry.key.Index && tr.Codec == entry.key.Codec && tr.Format == entry.key.Format {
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
	publishedTracks = len(bundle.Tracks)
	outcome = "ready"

	// Best-effort publish sibling tracks from the same single-pass extraction
	// into memory so immediate track switches hit RAM without even disk I/O.
	readyAt := time.Now()
	entry.readyAt = readyAt
	for _, tr := range bundle.Tracks {
		if tr.Index == entry.key.Index && tr.Codec == entry.key.Codec && tr.Format == entry.key.Format {
			continue
		}
		if len(tr.Data) == 0 || len(tr.Data) > media.MaxSubtitleExtractionBytes {
			continue
		}
		sibKey := Key{
			Item: entry.key.Item, Source: entry.key.Source, Version: entry.key.Version,
			Index: tr.Index, Codec: tr.Codec, Format: tr.Format, Tool: entry.key.Tool,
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
		c.entries[sibKey] = &ExtractionEntry{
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
func settlePreparation(entry *ExtractionEntry, outcome string, publishing time.Time, timing ExtractionTiming, tracks int, fallbackSingle bool) PreparationSettlement {
	at := time.Now()
	if outcome == "ready" && entry.readyAt.IsZero() {
		entry.readyAt = at
	}
	close(entry.ready)
	return PreparationSettlement{ID: entry.requestID, Outcome: outcome,
		Queued: entry.queued, Dequeued: entry.dequeued, Publishing: publishing, At: at,
		Tracks: tracks, FallbackSingle: fallbackSingle, Timing: timing}
}

func (c *ExtractionCache) report(records ...PreparationSettlement) {
	if c.observe == nil {
		return
	}
	for _, record := range records {
		if record.ID != "" {
			c.observe(record)
		}
	}
}

// RetireSource invalidates both ready data and pending work for the exact
// source. Any running job stays charged until its descriptor and read owner
// really retire.
func (c *ExtractionCache) RetireSource(item, source string) *ExtractionEntry {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	matches := func(entry *ExtractionEntry) bool {
		return entry.key.Item == item && entry.key.Source == source
	}
	var pending []*ExtractionEntry
	var settled []PreparationSettlement
	for _, faulted := range c.faults {
		if matches(faulted) {
			pending = append(pending, faulted)
		}
	}
	for _, entry := range c.entries {
		if matches(entry) {
			settled = c.retire(entry, "source_retired", settled)
			if entry.running {
				pending = append(pending, entry)
			}
		}
	}
	c.dropRetiredQueueEntries()
	c.mu.Unlock()
	if c.disk != nil {
		c.disk.RetireSource(item, source)
	}
	c.report(settled...)
	switch len(pending) {
	case 0:
		return nil
	case 1:
		return pending[0]
	default:
		return &ExtractionEntry{waitEntries: pending}
	}
}

// WaitRetirement waits for a retired running entry (or all retired running
// entries represented by a composite handle) to exit or ctx to cancel.
func (entry *ExtractionEntry) WaitRetirement(ctx context.Context) error {
	if entry == nil {
		return nil
	}
	if len(entry.waitEntries) > 0 {
		var firstErr error
		for _, target := range entry.waitEntries {
			if err := target.WaitRetirement(ctx); err != nil {
				if errors.Is(err, media.ErrProcessRetirementUnknown) {
					return err
				}
				if firstErr == nil {
					firstErr = err
				}
			}
		}
		return firstErr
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
func (c *ExtractionCache) retire(entry *ExtractionEntry, reason string, settled []PreparationSettlement) []PreparationSettlement {
	if entry.retirement == "" {
		entry.retirement = reason
	}
	entry.cancel()
	if entry.running {
		return settled
	}
	if !entry.finished {
		record := settlePreparation(entry, entry.retirement, time.Time{}, ExtractionTiming{}, 0, false)
		settled = append(settled, record)
	}
	c.remove(entry)
	return settled
}

func (c *ExtractionCache) dropRetiredQueueEntries() {
	c.queue = slices.DeleteFunc(c.queue, func(entry *ExtractionEntry) bool { return entry.retirement != "" })
}

func (c *ExtractionCache) cancelQueue(reason string) (settled []PreparationSettlement) {
	for _, entry := range c.queue {
		entry.err = library.ErrUnavailable
		settled = c.retire(entry, reason, settled)
	}
	c.queue = nil
	return settled
}

// BeginClose cancels the worker context and retires queued and cached entries
// without waiting for active workers to exit.
func (c *ExtractionCache) BeginClose() {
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

// Close stops the background workers, closes the optional DiskCache, and waits
// until shutdown finishes or ctx expires.
func (c *ExtractionCache) Close(ctx context.Context) error {
	if c == nil {
		return nil
	}
	c.BeginClose()
	select {
	case <-c.done:
		diskErr := c.disk.Close()
		c.mu.Lock()
		fault := c.fault
		c.mu.Unlock()
		if fault != nil {
			return errors.Join(media.ErrProcessRetirementUnknown, diskErr)
		}
		return diskErr
	case <-ctx.Done():
		return ctx.Err()
	}
}
