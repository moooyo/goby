package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/transcode"
)

const (
	hlsGeneratedWindowSharedSchemaVersion uint8 = 1
	hlsGeneratedWindowSharedMaxEntries          = 128
	hlsGeneratedWindowSharedMaxBytesCap         = int64(512 << 20)
	hlsGeneratedWindowSharedMinBytes            = int64(8 << 20)
	hlsGeneratedWindowSharedTTL                 = 30 * time.Minute
)

// hlsArtifactReader abstracts a pinned read-only HLS artifact handle,
// implemented by both per-scope *transcode.ReadHandle and cross-user
// *hlsSharedArtifactHandle.
type hlsArtifactReader interface {
	io.ReadSeeker
	io.Closer
	Stat() (os.FileInfo, error)
	EncodingID() string
}

type hlsSharedArtifactHandle struct {
	*os.File
	id      string
	once    sync.Once
	release func()
	err     error
}

func (h *hlsSharedArtifactHandle) EncodingID() string { return h.id }

func (h *hlsSharedArtifactHandle) Close() error {
	h.once.Do(func() {
		h.err = h.File.Close()
		if h.release != nil {
			h.release()
		}
	})
	return h.err
}

// hlsGeneratedWindowSharedKey identifies an immutable, user-agnostic generated
// HLS window slot. No credential, user, session, device, or playback token
// belongs in this key.
type hlsGeneratedWindowSharedKey struct {
	schemaVersion    uint8
	itemID           string
	sourceID         string
	sourceStamp      string
	sourceIdentity   string
	plan             transcode.Plan
	toolPath         string
	toolSize         int64
	toolModUnixNano  int64
	toolChangeTimeNs int64
}

func canonicalSharedWindowPlan(plan transcode.Plan) transcode.Plan {
	// Sidecar WebVTT manifests/segments do not alter video/audio media bytes.
	plan.HLS.Subtitles = transcode.HLSSubtitlePlan{}
	// Seek candidates are transient input-probing hints, not output semantics.
	plan.VideoSeekCandidate = ""
	plan.VideoCopySeekCandidate = ""
	return plan
}

// hlsGeneratedWindowSharedLookupKeyFor builds the comparable in-memory key for
// cross-user V3 window reuse without marshaling or hashing the plan.
func hlsGeneratedWindowSharedLookupKeyFor(itemID, sourceID, sourceStamp, sourceIdentity string, plan transcode.Plan, ffmpeg string) (hlsGeneratedWindowSharedKey, bool) {
	if itemID == "" || sourceID == "" || sourceStamp == "" || sourceIdentity == "" {
		return hlsGeneratedWindowSharedKey{}, false
	}
	if !isGeneratedWindowSlotPlan(plan) {
		return hlsGeneratedWindowSharedKey{}, false
	}
	if plan.Subtitle != (transcode.SubtitlePlan{}) {
		if plan.Subtitle.Mode != "burn" || plan.Subtitle.Codec == "" || plan.Subtitle.StreamIndex < 0 {
			return hlsGeneratedWindowSharedKey{}, false
		}
	}
	key := hlsGeneratedWindowSharedKey{
		schemaVersion:  hlsGeneratedWindowSharedSchemaVersion,
		itemID:         itemID,
		sourceID:       sourceID,
		sourceStamp:    sourceStamp,
		sourceIdentity: sourceIdentity,
		plan:           canonicalSharedWindowPlan(plan),
	}
	if ffmpeg != "" {
		if resolved, err := exec.LookPath(ffmpeg); err == nil && filepath.IsAbs(resolved) {
			if info, statErr := os.Stat(resolved); statErr == nil && info.Mode().IsRegular() {
				key.toolPath = resolved
				key.toolSize = info.Size()
				key.toolModUnixNano = info.ModTime().UnixNano()
				key.toolChangeTimeNs = media.FileChangeTime(info)
			}
		}
	}
	return key, true
}

func (key hlsGeneratedWindowSharedKey) hexDigest() (string, bool) {
	encodedPlan, err := json.Marshal(key.plan)
	if err != nil {
		return "", false
	}
	sum := sha256.New()
	_, _ = fmt.Fprintf(sum, "v%d\x00%s\x00%s\x00%s\x00%s\x00%s\x00%d\x00%d\x00%d\x00",
		key.schemaVersion, key.itemID, key.sourceID, key.sourceStamp, key.sourceIdentity,
		key.toolPath, key.toolSize, key.toolModUnixNano, key.toolChangeTimeNs)
	_, _ = sum.Write(encodedPlan)
	return hex.EncodeToString(sum.Sum(nil)), true
}

// hlsGeneratedWindowSharedKeyFor builds a content-addressed key for cross-user
// V3 window reuse covering pure remux, standard video/audio transcode, and
// embedded or external subtitle burn-in slots. External burn-in subtitles are
// already content-pinned by Subtitle.ExternalTag and re-verified on every read
// by authorizeHLSCached / authorizeHLS.
func hlsGeneratedWindowSharedKeyFor(itemID, sourceID, sourceStamp, sourceIdentity string, plan transcode.Plan, ffmpeg string) (hlsGeneratedWindowSharedKey, string, bool) {
	key, ok := hlsGeneratedWindowSharedLookupKeyFor(itemID, sourceID, sourceStamp, sourceIdentity, plan, ffmpeg)
	if !ok {
		return hlsGeneratedWindowSharedKey{}, "", false
	}
	digest, ok := key.hexDigest()
	if !ok {
		return hlsGeneratedWindowSharedKey{}, "", false
	}
	return key, digest, true
}

type hlsGeneratedWindowSharedInflight struct {
	done chan struct{}
}

type hlsGeneratedWindowSharedEntry struct {
	key        hlsGeneratedWindowSharedKey
	keyHex     string
	generation uint64
	dir        string
	totalBytes int64
	binding    hlsGeneratedWindowBinding
	refs       int
	evicted    bool
	removed    bool
	lastUsed   time.Time
	expiresAt  time.Time
}

// hlsGeneratedWindowSharedCache stores immutable, content-addressed generated
// HLS window artifacts outside transcode.Manager's per-scope cache root so
// independently authorized users can reuse completed window slots with zero
// duplicate FFmpeg work. Every read still requires live per-user authorization
// and source-identity validation at the HTTP/runtime layer.
type hlsGeneratedWindowSharedCache struct {
	mu                 sync.Mutex
	cacheDir           string
	root               string
	maxEntries         int
	maxBytes           int64
	minFreeBytes       int64
	ttl                time.Duration
	now                func() time.Time
	closed             bool
	nextGen            uint64
	entries            map[hlsGeneratedWindowSharedKey]*hlsGeneratedWindowSharedEntry
	byHex              map[string]*hlsGeneratedWindowSharedEntry
	inflight           map[hlsGeneratedWindowSharedKey]*hlsGeneratedWindowSharedInflight
	totalBytes         int64
	stagedBytes        int64
	pinnedEvictedBytes int64
	activeReaders      int
	readersDrained     chan struct{}
}

func newHLSGeneratedWindowSharedCache(cacheDir string, maxCacheBytes int64, minFreeBytes ...int64) *hlsGeneratedWindowSharedCache {
	maxBytes := maxCacheBytes / 2
	if maxBytes > hlsGeneratedWindowSharedMaxBytesCap {
		maxBytes = hlsGeneratedWindowSharedMaxBytesCap
	}
	if maxBytes <= 0 {
		maxBytes = hlsGeneratedWindowSharedMinBytes
	}
	var minFree int64
	if len(minFreeBytes) > 0 && minFreeBytes[0] > 0 {
		minFree = minFreeBytes[0]
	}
	// Clean up any leftover sibling shared-windows directory from a prior
	// unclean process exit so crash restarts never accumulate disk usage.
	if cacheDir != "" {
		cleanSibling := filepath.Clean(cacheDir) + ".shared-windows"
		_ = os.RemoveAll(cleanSibling)
	}
	return &hlsGeneratedWindowSharedCache{
		cacheDir:     cacheDir,
		maxEntries:   hlsGeneratedWindowSharedMaxEntries,
		maxBytes:     maxBytes,
		minFreeBytes: minFree,
		ttl:          hlsGeneratedWindowSharedTTL,
		now:          time.Now,
		entries:      make(map[hlsGeneratedWindowSharedKey]*hlsGeneratedWindowSharedEntry),
		byHex:        make(map[string]*hlsGeneratedWindowSharedEntry),
		inflight:     make(map[hlsGeneratedWindowSharedKey]*hlsGeneratedWindowSharedInflight),
	}
}

func (c *hlsGeneratedWindowSharedCache) currentTime() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c *hlsGeneratedWindowSharedCache) entryTTL() time.Duration {
	if c.ttl > 0 {
		return c.ttl
	}
	return hlsGeneratedWindowSharedTTL
}

func (c *hlsGeneratedWindowSharedCache) cachedBytes() int64 {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.totalBytes + c.pinnedEvictedBytes
}

func (c *hlsGeneratedWindowSharedCache) pruneExpired() {
	if c == nil {
		return
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	dirs := c.pruneExpiredLocked(c.currentTime())
	c.mu.Unlock()
	removeSharedDirs(dirs)
}

func (c *hlsGeneratedWindowSharedCache) ensureRootLocked() (string, error) {
	if c.closed {
		return "", transcode.ErrManagerClosed
	}
	if c.root != "" {
		return c.root, nil
	}
	var dir string
	var err error
	if c.cacheDir != "" {
		candidate := filepath.Clean(c.cacheDir) + ".shared-windows"
		if mkErr := os.MkdirAll(candidate, 0o700); mkErr == nil {
			dir = candidate
		}
	}
	if dir == "" {
		dir, err = os.MkdirTemp("", "goby-hls-shared-*")
		if err != nil {
			return "", err
		}
	}
	_ = os.Chmod(dir, 0o700)
	c.root = dir
	return dir, nil
}
func (c *hlsGeneratedWindowSharedCache) has(key hlsGeneratedWindowSharedKey) bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return false
	}
	entry, ok := c.entries[key]
	return ok && !entry.evicted && c.currentTime().Before(entry.expiresAt)
}

func (c *hlsGeneratedWindowSharedCache) lookup(key hlsGeneratedWindowSharedKey) *hlsGeneratedWindowSharedEntry {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil
	}
	now := c.currentTime()
	entry, ok := c.entries[key]
	if !ok || entry.evicted || !now.Before(entry.expiresAt) {
		return nil
	}
	entry.lastUsed = now
	return entry
}

// waitSharedInflight waits for an active in-flight producer to finish, bounded
// by both the request context and the caller's session context.
func waitSharedInflight(ctx, sessionCtx context.Context, done <-chan struct{}) error {
	if sessionCtx != nil {
		select {
		case <-done:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		case <-sessionCtx.Done():
			return transcode.ErrJobNotFound
		}
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// lookupOrWait returns an already-published shared slot or coalesces onto an
// actively running leader without claiming leadership itself (so throttled or
// quota-blocked callers never stall unthrottled peers). If a leader aborts
// without publishing, handedOff is true so the caller can assume production.
func (c *hlsGeneratedWindowSharedCache) lookupOrWait(ctx, sessionCtx context.Context, key hlsGeneratedWindowSharedKey) (entry *hlsGeneratedWindowSharedEntry, coalesced, handedOff bool, err error) {
	if c == nil {
		return nil, false, false, nil
	}
	waited := false
	for {
		if err := ctx.Err(); err != nil {
			return nil, false, false, err
		}
		if sessionCtx != nil && sessionCtx.Err() != nil {
			return nil, false, false, transcode.ErrJobNotFound
		}
		c.mu.Lock()
		if c.closed {
			c.mu.Unlock()
			return nil, false, false, nil
		}
		now := c.currentTime()
		dirsToRemove := c.pruneExpiredLocked(now)
		if existing, ok := c.entries[key]; ok && !existing.evicted && now.Before(existing.expiresAt) {
			existing.lastUsed = now
			c.mu.Unlock()
			removeSharedDirs(dirsToRemove)
			return existing, waited, false, nil
		}
		if active, ok := c.inflight[key]; ok {
			done := active.done
			c.mu.Unlock()
			removeSharedDirs(dirsToRemove)
			waited = true
			if waitErr := waitSharedInflight(ctx, sessionCtx, done); waitErr != nil {
				return nil, false, false, waitErr
			}
			continue
		}
		c.mu.Unlock()
		removeSharedDirs(dirsToRemove)
		return nil, false, waited, nil
	}
}

// tryClaimInflight atomically checks for a published entry or active leader
// right before launching a worker, claiming leadership only when no peer is
// already producing the same key.
func (c *hlsGeneratedWindowSharedCache) tryClaimInflight(key hlsGeneratedWindowSharedKey) (entry *hlsGeneratedWindowSharedEntry, flight *hlsGeneratedWindowSharedInflight, active *hlsGeneratedWindowSharedInflight) {
	if c == nil {
		return nil, nil, nil
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, nil, nil
	}
	now := c.currentTime()
	dirsToRemove := c.pruneExpiredLocked(now)
	if existing, ok := c.entries[key]; ok && !existing.evicted && now.Before(existing.expiresAt) {
		existing.lastUsed = now
		c.mu.Unlock()
		removeSharedDirs(dirsToRemove)
		return existing, nil, nil
	}
	if running, ok := c.inflight[key]; ok {
		c.mu.Unlock()
		removeSharedDirs(dirsToRemove)
		return nil, nil, running
	}
	leader := &hlsGeneratedWindowSharedInflight{done: make(chan struct{})}
	c.inflight[key] = leader
	c.mu.Unlock()
	removeSharedDirs(dirsToRemove)
	return nil, leader, nil
}

// acquireOrWait looks up an already-published shared slot, waits on an active
// same-key producer (singleflight), or claims leadership for producing key.
// When flight != nil, the caller MUST invoke finishInflight(key, flight).
func (c *hlsGeneratedWindowSharedCache) acquireOrWait(ctx, sessionCtx context.Context, key hlsGeneratedWindowSharedKey) (entry *hlsGeneratedWindowSharedEntry, flight *hlsGeneratedWindowSharedInflight, coalesced, handedOff bool, err error) {
	if c == nil {
		return nil, nil, false, false, nil
	}
	waited := false
	for {
		existing, waitedNow, handoffNow, waitErr := c.lookupOrWait(ctx, sessionCtx, key)
		if waitErr != nil {
			return nil, nil, false, false, waitErr
		}
		if waitedNow {
			waited = true
		}
		if existing != nil {
			return existing, nil, waited, false, nil
		}
		if handoffNow {
			handedOff = true
		}
		existing, claimed, active := c.tryClaimInflight(key)
		if existing != nil {
			return existing, nil, waited, false, nil
		}
		if claimed != nil {
			return nil, claimed, false, handedOff, nil
		}
		if active == nil {
			return nil, nil, false, handedOff, nil
		}
		waited = true
		if waitErr := waitSharedInflight(ctx, sessionCtx, active.done); waitErr != nil {
			return nil, nil, false, false, waitErr
		}
	}
}

func (c *hlsGeneratedWindowSharedCache) finishInflight(key hlsGeneratedWindowSharedKey, flight *hlsGeneratedWindowSharedInflight) {
	if c == nil || flight == nil {
		return
	}
	c.mu.Lock()
	if current, ok := c.inflight[key]; ok && current == flight {
		delete(c.inflight, key)
		close(flight.done)
	}
	c.mu.Unlock()
}

func sharedWindowBindingArtifactNames(binding hlsGeneratedWindowBinding) []string {
	count := max(1, binding.plan.HLS.RenditionCount)
	seen := make(map[string]struct{}, count*2)
	names := make([]string, 0, count*2)
	add := func(name string) {
		if name == "" {
			return
		}
		if _, ok := seen[name]; ok {
			return
		}
		seen[name] = struct{}{}
		names = append(names, name)
	}
	if binding.plan.HLS.SegmentType == "fmp4" {
		for variant := 0; variant < count; variant++ {
			add(binding.artifacts.resources[variant][0].name)
			add(binding.artifacts.resources[variant][1].name)
		}
	} else {
		for variant := 0; variant < count; variant++ {
			add(binding.artifactNames[variant])
		}
		add(binding.artifactName)
	}
	return names
}

// copySharedArtifact writes a standalone regular file (Nlink == 1) so
// transcode.Manager's no-hardlink cache invariant and inode ctime remain
// completely untouched when source jobs are cleaned up. Go's os.File.ReadFrom
// uses copy_file_range(2) on Linux for fast kernel-space copying.
func copySharedArtifact(srcPath, dstPath string, tryOpen func() (*transcode.ReadHandle, error)) (os.FileInfo, error) {
	var src io.ReadCloser
	if tryOpen != nil {
		handle, err := tryOpen()
		if err != nil {
			return nil, err
		}
		src = handle
	} else if srcPath != "" {
		file, err := os.Open(srcPath)
		if err != nil {
			return nil, err
		}
		src = file
	} else {
		return nil, transcode.ErrOutputUnavailable
	}
	defer src.Close()
	out, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		return nil, err
	}
	_, copyErr := io.Copy(out, src)
	closeErr := out.Close()
	if err := errors.Join(copyErr, closeErr); err != nil {
		_ = os.Remove(dstPath)
		return nil, err
	}
	return os.Stat(dstPath)
}

func randomSharedSuffix() string {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(raw[:])
}

// publish atomically stores a completed, verified window slot in the shared
// cache using zero-copy hardlinks when on the same filesystem (falling back to
// bounded file copies).
func (c *hlsGeneratedWindowSharedCache) publish(key hlsGeneratedWindowSharedKey, keyHex string, binding hlsGeneratedWindowBinding, srcJobDir string, tryOpen func(name string) (*transcode.ReadHandle, error)) (*hlsGeneratedWindowSharedEntry, error) {
	if c == nil || key.schemaVersion == 0 {
		return nil, nil
	}
	names := sharedWindowBindingArtifactNames(binding)
	if len(names) == 0 {
		return nil, nil
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, transcode.ErrManagerClosed
	}
	if existing, ok := c.entries[key]; ok && !existing.evicted && c.currentTime().Before(existing.expiresAt) {
		existing.lastUsed = c.currentTime()
		c.mu.Unlock()
		return existing, nil
	}
	root, err := c.ensureRootLocked()
	c.mu.Unlock()
	if err != nil {
		return nil, err
	}

	// Estimate source artifact size before staging so oversized or low-disk
	// copies never eat into foreground transcoding's MinFreeBytes reserve.
	var estimatedBytes int64
	if srcJobDir != "" {
		for _, name := range names {
			if info, statErr := os.Stat(filepath.Join(srcJobDir, name)); statErr == nil && info.Mode().IsRegular() {
				estimatedBytes += info.Size()
			}
		}
	}
	if estimatedBytes > c.maxBytes {
		return nil, nil
	}
	if c.minFreeBytes > 0 {
		var fs syscall.Statfs_t
		if statfsErr := syscall.Statfs(root, &fs); statfsErr == nil {
			avail := int64(fs.Bavail) * int64(fs.Bsize)
			if avail-estimatedBytes < c.minFreeBytes {
				return nil, nil
			}
		}
	}
	if keyHex == "" {
		var ok bool
		keyHex, ok = key.hexDigest()
		if !ok {
			return nil, nil
		}
	}
	reservedBytes := estimatedBytes
	if reservedBytes > 0 {
		c.mu.Lock()
		if c.closed {
			c.mu.Unlock()
			return nil, transcode.ErrManagerClosed
		}
		var preEvicted []string
		for c.totalBytes+c.stagedBytes+c.pinnedEvictedBytes+reservedBytes > c.maxBytes {
			dir, evicted := c.evictOldestIdleLocked()
			if !evicted {
				break
			}
			if dir != "" {
				preEvicted = append(preEvicted, dir)
			}
		}
		if c.totalBytes+c.stagedBytes+c.pinnedEvictedBytes+reservedBytes > c.maxBytes {
			c.mu.Unlock()
			removeSharedDirs(preEvicted)
			return nil, nil
		}
		c.stagedBytes += reservedBytes
		c.mu.Unlock()
		removeSharedDirs(preEvicted)
		defer func() {
			if reservedBytes > 0 {
				c.mu.Lock()
				c.stagedBytes -= reservedBytes
				c.mu.Unlock()
			}
		}()
	}

	tmpDir := filepath.Join(root, ".tmp-"+keyHex[:16]+"-"+randomSharedSuffix())
	if err := os.MkdirAll(tmpDir, 0o700); err != nil {
		return nil, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = os.RemoveAll(tmpDir)
		}
	}()

	identities := make(map[string]string, len(names))
	var totalBytes int64
	for _, name := range names {
		srcPath := ""
		if srcJobDir != "" {
			srcPath = filepath.Join(srcJobDir, name)
		}
		dstPath := filepath.Join(tmpDir, name)
		var openFn func() (*transcode.ReadHandle, error)
		if tryOpen != nil {
			openFn = func() (*transcode.ReadHandle, error) {
				return tryOpen(name)
			}
		}
		info, copyErr := copySharedArtifact(srcPath, dstPath, openFn)
		if copyErr != nil {
			return nil, copyErr
		}
		id, idErr := media.VideoSeekSourceIdentity(info)
		if idErr != nil {
			return nil, idErr
		}
		identities[name] = id
		totalBytes += info.Size()
	}
	if totalBytes <= 0 || totalBytes > c.maxBytes {
		return nil, nil
	}

	shardDir := filepath.Join(root, keyHex[:2])
	if err := os.MkdirAll(shardDir, 0o700); err != nil {
		return nil, err
	}
	finalDir := filepath.Join(shardDir, keyHex+"-"+randomSharedSuffix())
	if err := os.Rename(tmpDir, finalDir); err != nil {
		return nil, err
	}
	committed = true

	sharedProducerID := "shared-" + keyHex[:16]
	sharedBinding := binding
	sharedBinding.sharedKey = keyHex
	sharedBinding.producer = hlsProducer{id: sharedProducerID, first: hlsGeneratedWindowProducer, last: hlsGeneratedWindowProducer}
	sharedBinding.redirectedUntil = time.Time{}
	sharedBinding.redirectPin = nil
	sharedBinding.redirectPins = [transcode.MaxHLSRenditions]*transcode.ReadHandle{}
	sharedBinding.initializationPins = [transcode.MaxHLSRenditions]*transcode.ReadHandle{}
	if id, ok := identities[sharedBinding.artifactName]; ok {
		sharedBinding.artifactIdentity = id
	}
	count := max(1, sharedBinding.plan.HLS.RenditionCount)
	if sharedBinding.plan.HLS.SegmentType == "fmp4" {
		sharedBinding.artifacts.producerID = sharedProducerID
		for variant := 0; variant < count; variant++ {
			for role := 0; role < hlsGeneratedWindowResourcesPerRendition; role++ {
				res := sharedBinding.artifacts.resources[variant][role]
				if res.name != "" {
					if id, ok := identities[res.name]; ok {
						sharedBinding.artifacts.resources[variant][role].identity = id
					}
				}
			}
		}
	} else {
		for variant := 0; variant < count; variant++ {
			if name := sharedBinding.artifactNames[variant]; name != "" {
				if id, ok := identities[name]; ok {
					sharedBinding.artifactIdentities[variant] = id
				}
			}
		}
	}

	c.mu.Lock()
	if reservedBytes > 0 {
		c.stagedBytes -= reservedBytes
		reservedBytes = 0
	}
	if c.closed {
		c.mu.Unlock()
		_ = os.RemoveAll(finalDir)
		return nil, transcode.ErrManagerClosed
	}
	now := c.currentTime()
	dirsToRemove := c.pruneExpiredLocked(now)
	if existing, ok := c.entries[key]; ok && !existing.evicted && now.Before(existing.expiresAt) {
		existing.lastUsed = now
		c.mu.Unlock()
		dirsToRemove = append(dirsToRemove, finalDir)
		removeSharedDirs(dirsToRemove)
		return existing, nil
	}
	for len(c.entries) >= c.maxEntries || c.totalBytes+c.stagedBytes+c.pinnedEvictedBytes+totalBytes > c.maxBytes {
		dir, evicted := c.evictOldestIdleLocked()
		if !evicted {
			break
		}
		if dir != "" {
			dirsToRemove = append(dirsToRemove, dir)
		}
	}
	if len(c.entries) >= c.maxEntries || c.totalBytes+c.stagedBytes+c.pinnedEvictedBytes+totalBytes > c.maxBytes {
		// All existing entries are actively pinned by readers; drop this new
		// cache entry gracefully without blocking playback.
		c.mu.Unlock()
		dirsToRemove = append(dirsToRemove, finalDir)
		removeSharedDirs(dirsToRemove)
		return nil, nil
	}
	c.nextGen++
	gen := c.nextGen
	sharedBinding.sharedGen = gen
	entry := &hlsGeneratedWindowSharedEntry{
		key:        key,
		keyHex:     keyHex,
		generation: gen,
		dir:        finalDir,
		totalBytes: totalBytes,
		binding:    sharedBinding,
		lastUsed:   now,
		expiresAt:  now.Add(c.entryTTL()),
	}
	c.entries[key] = entry
	c.byHex[keyHex] = entry
	c.totalBytes += totalBytes
	c.mu.Unlock()
	removeSharedDirs(dirsToRemove)
	return entry, nil
}

// adaptBinding returns a copy of entry.binding matched to the caller's exact
// slot plan (preserving per-session sidecar subtitle metadata while keeping
// the verified immutable artifact identities and closure).
func (e *hlsGeneratedWindowSharedEntry) adaptBinding(plan transcode.Plan) hlsGeneratedWindowBinding {
	adapted := e.binding
	adapted.plan = plan
	if adapted.plan.HLS.SegmentType == "fmp4" {
		adapted.artifacts.plan = plan
	}
	return adapted
}

func (c *hlsGeneratedWindowSharedCache) invalidateEntry(target *hlsGeneratedWindowSharedEntry) {
	if c == nil || target == nil {
		return
	}
	var dirToRemove string
	c.mu.Lock()
	if current, ok := c.entries[target.key]; ok && current == target {
		delete(c.entries, target.key)
		if c.byHex[target.keyHex] == target {
			delete(c.byHex, target.keyHex)
		}
		c.totalBytes -= target.totalBytes
		target.evicted = true
		if target.refs == 0 && !target.removed {
			target.removed = true
			dirToRemove = target.dir
		} else if !target.removed {
			c.pinnedEvictedBytes += target.totalBytes
		}
	}
	c.mu.Unlock()
	if dirToRemove != "" {
		_ = os.RemoveAll(dirToRemove)
	}
}

func (c *hlsGeneratedWindowSharedCache) open(keyHex string, expectedGen uint64, artifactName, expectedIdentity string) (*hlsSharedArtifactHandle, error) {
	if c == nil || keyHex == "" || artifactName == "" || filepath.Base(artifactName) != artifactName {
		return nil, transcode.ErrOutputUnavailable
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, transcode.ErrManagerClosed
	}
	entry := c.byHex[keyHex]
	now := c.currentTime()
	if entry == nil || entry.evicted || !now.Before(entry.expiresAt) {
		c.mu.Unlock()
		return nil, transcode.ErrOutputUnavailable
	}
	if expectedGen != 0 && entry.generation != expectedGen {
		// Stale local graph binding from a prior generation: return a cache
		// miss so the caller detaches and rebinds to the new generation without
		// invalidating the healthy current entry.
		c.mu.Unlock()
		return nil, transcode.ErrOutputUnavailable
	}
	entry.refs++
	c.activeReaders++
	entry.lastUsed = now
	dir := entry.dir
	encID := entry.binding.producer.id
	c.mu.Unlock()

	file, err := os.Open(filepath.Join(dir, artifactName))
	if err != nil {
		c.invalidateEntry(entry)
		c.releaseReader(entry)
		return nil, transcode.ErrOutputUnavailable
	}
	if expectedIdentity != "" {
		stat, statErr := file.Stat()
		var id string
		if statErr == nil {
			id, statErr = media.VideoSeekSourceIdentity(stat)
		}
		if statErr != nil || id != expectedIdentity {
			_ = file.Close()
			c.invalidateEntry(entry)
			c.releaseReader(entry)
			return nil, transcode.ErrOutputUnavailable
		}
	}
	return &hlsSharedArtifactHandle{
		File:    file,
		id:      encID,
		release: func() { c.releaseReader(entry) },
	}, nil
}

func (c *hlsGeneratedWindowSharedCache) releaseReader(entry *hlsGeneratedWindowSharedEntry) {
	var dirToRemove string
	c.mu.Lock()
	entry.refs--
	c.activeReaders--
	if entry.evicted && entry.refs == 0 && !entry.removed {
		entry.removed = true
		c.pinnedEvictedBytes -= entry.totalBytes
		if c.pinnedEvictedBytes < 0 {
			c.pinnedEvictedBytes = 0
		}
		dirToRemove = entry.dir
	}
	if c.closed && c.activeReaders == 0 && c.readersDrained != nil {
		close(c.readersDrained)
		c.readersDrained = nil
	}
	c.mu.Unlock()
	if dirToRemove != "" {
		_ = os.RemoveAll(dirToRemove)
	}
}

func (c *hlsGeneratedWindowSharedCache) invalidateSource(itemID, sourceID string) {
	if c == nil || itemID == "" {
		return
	}
	var dirsToRemove []string
	c.mu.Lock()
	for key, entry := range c.entries {
		if key.itemID == itemID && (sourceID == "" || key.sourceID == sourceID) {
			delete(c.entries, key)
			delete(c.byHex, entry.keyHex)
			c.totalBytes -= entry.totalBytes
			entry.evicted = true
			if entry.refs == 0 && !entry.removed {
				entry.removed = true
				dirsToRemove = append(dirsToRemove, entry.dir)
			} else if !entry.removed {
				c.pinnedEvictedBytes += entry.totalBytes
			}
		}
	}
	c.mu.Unlock()
	removeSharedDirs(dirsToRemove)
}

func (c *hlsGeneratedWindowSharedCache) pruneExpiredLocked(now time.Time) []string {
	var dirs []string
	for key, entry := range c.entries {
		if !now.Before(entry.expiresAt) {
			delete(c.entries, key)
			delete(c.byHex, entry.keyHex)
			c.totalBytes -= entry.totalBytes
			entry.evicted = true
			if entry.refs == 0 && !entry.removed {
				entry.removed = true
				dirs = append(dirs, entry.dir)
			} else if !entry.removed {
				c.pinnedEvictedBytes += entry.totalBytes
			}
		}
	}
	return dirs
}

func (c *hlsGeneratedWindowSharedCache) evictOldestIdleLocked() (string, bool) {
	var victim *hlsGeneratedWindowSharedEntry
	for _, entry := range c.entries {
		if entry.refs > 0 {
			continue
		}
		if victim == nil || entry.lastUsed.Before(victim.lastUsed) {
			victim = entry
		}
	}
	if victim == nil {
		return "", false
	}
	delete(c.entries, victim.key)
	delete(c.byHex, victim.keyHex)
	c.totalBytes -= victim.totalBytes
	victim.evicted = true
	victim.removed = true
	return victim.dir, true
}

func (c *hlsGeneratedWindowSharedCache) close(ctx context.Context) {
	if c == nil {
		return
	}
	var dirsToRemove []string
	var drained chan struct{}
	var root string
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	root = c.root
	for key, entry := range c.entries {
		delete(c.entries, key)
		delete(c.byHex, entry.keyHex)
		c.totalBytes -= entry.totalBytes
		entry.evicted = true
		if entry.refs == 0 && !entry.removed {
			entry.removed = true
			dirsToRemove = append(dirsToRemove, entry.dir)
		}
	}
	if c.activeReaders > 0 {
		drained = make(chan struct{})
		c.readersDrained = drained
	}
	c.mu.Unlock()
	removeSharedDirs(dirsToRemove)
	if drained != nil {
		if ctx != nil {
			select {
			case <-drained:
			case <-ctx.Done():
			}
		} else {
			<-drained
		}
	}
	if root != "" {
		_ = os.RemoveAll(root)
	}
}

func removeSharedDirs(dirs []string) {
	for _, dir := range dirs {
		if dir != "" {
			_ = os.RemoveAll(dir)
		}
	}
}
