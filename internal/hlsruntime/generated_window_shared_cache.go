package hlsruntime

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
	generatedWindowSharedSchemaVersion uint8 = 1
	generatedWindowSharedMaxEntries          = 128
	generatedWindowSharedMaxBytesCap         = int64(512 << 20)
	generatedWindowSharedMinBytes            = int64(8 << 20)
	generatedWindowSharedTTL                 = 30 * time.Minute
)

// ArtifactReader abstracts a pinned read-only HLS artifact handle, implemented
// by both per-scope *transcode.ReadHandle and cross-user *SharedArtifactHandle.
type ArtifactReader interface {
	io.ReadSeeker
	io.Closer
	Stat() (os.FileInfo, error)
	EncodingID() string
}

// SharedArtifactHandle is a reference-counted read-only handle to a shared
// generated-window artifact file.
type SharedArtifactHandle struct {
	*os.File
	id      string
	once    sync.Once
	release func()
	err     error
}

// EncodingID returns the shared producer identifier associated with this artifact.
func (h *SharedArtifactHandle) EncodingID() string { return h.id }

// Close closes the underlying file descriptor and releases the shared entry pin.
func (h *SharedArtifactHandle) Close() error {
	h.once.Do(func() {
		h.err = h.File.Close()
		if h.release != nil {
			h.release()
		}
	})
	return h.err
}

// IsGeneratedWindowSlotPlan reports whether plan targets a single generated HLS
// window slot with input-evidence or V3 native clock semantics.
func IsGeneratedWindowSlotPlan(plan transcode.Plan) bool {
	return plan.HLS.Window.RequireInputEvidence || plan.HLS.Window.NativeClockVersion == transcode.GeneratedWindowNativeClockV3
}

// GeneratedWindowSharedKey identifies an immutable, user-agnostic generated
// HLS window slot. No credential, user, session, device, or playback token
// belongs in this key.
type GeneratedWindowSharedKey struct {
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

// Valid reports whether key was constructed by GeneratedWindowSharedLookupKeyFor.
func (key GeneratedWindowSharedKey) Valid() bool {
	return key.schemaVersion != 0
}

func canonicalSharedWindowPlan(plan transcode.Plan) transcode.Plan {
	// Sidecar WebVTT manifests/segments do not alter video/audio media bytes.
	plan.HLS.Subtitles = transcode.HLSSubtitlePlan{}
	// Seek candidates are transient input-probing hints, not output semantics.
	plan.VideoSeekCandidate = ""
	plan.VideoCopySeekCandidate = ""
	return plan
}

// GeneratedWindowSharedLookupKeyFor builds the comparable in-memory key for
// cross-user V3 window reuse without marshaling or hashing the plan.
func GeneratedWindowSharedLookupKeyFor(itemID, sourceID, sourceStamp, sourceIdentity string, plan transcode.Plan, ffmpeg string) (GeneratedWindowSharedKey, bool) {
	if itemID == "" || sourceID == "" || sourceStamp == "" || sourceIdentity == "" {
		return GeneratedWindowSharedKey{}, false
	}
	if !IsGeneratedWindowSlotPlan(plan) {
		return GeneratedWindowSharedKey{}, false
	}
	if plan.Subtitle != (transcode.SubtitlePlan{}) {
		if plan.Subtitle.Mode != "burn" || plan.Subtitle.Codec == "" || plan.Subtitle.StreamIndex < 0 {
			return GeneratedWindowSharedKey{}, false
		}
	}
	key := GeneratedWindowSharedKey{
		schemaVersion:  generatedWindowSharedSchemaVersion,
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

// HexDigest returns the stable SHA-256 hex digest for key.
func (key GeneratedWindowSharedKey) HexDigest() (string, bool) {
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

// GeneratedWindowSharedInflight represents an in-flight shared window producer.
type GeneratedWindowSharedInflight struct {
	done chan struct{}
}

// Done returns a channel that is closed when the in-flight producer settles.
func (f *GeneratedWindowSharedInflight) Done() <-chan struct{} {
	return f.done
}

// SharedPublishMeta supplies the immutable shared-cache metadata assigned when
// publishing an entry so callers can attach their own typed payload.
type SharedPublishMeta struct {
	ProducerID string
	KeyHex     string
	Generation uint64
	Identities map[string]string
}

// GeneratedWindowSharedEntry represents one published immutable window slot in
// GeneratedWindowSharedCache.
type GeneratedWindowSharedEntry[T any] struct {
	key        GeneratedWindowSharedKey
	keyHex     string
	producerID string
	generation uint64
	dir        string
	totalBytes int64
	payload    T
	refs       int
	evicted    bool
	removed    bool
	lastUsed   time.Time
	expiresAt  time.Time
}

// KeyHex returns the SHA-256 hex key assigned to this shared entry.
func (e *GeneratedWindowSharedEntry[T]) KeyHex() string { return e.keyHex }

// Generation returns the monotonically increasing publication generation.
func (e *GeneratedWindowSharedEntry[T]) Generation() uint64 { return e.generation }

// ProducerID returns the shared producer identifier ("shared-<prefix>").
func (e *GeneratedWindowSharedEntry[T]) ProducerID() string { return e.producerID }

// Payload returns the caller-defined immutable binding value stored with this entry.
func (e *GeneratedWindowSharedEntry[T]) Payload() T { return e.payload }

// GeneratedWindowSharedCache stores immutable, content-addressed generated
// HLS window artifacts outside transcode.Manager's per-scope cache root so
// independently authorized users can reuse completed window slots with zero
// duplicate FFmpeg work. Every read still requires live per-user authorization
// and source-identity validation at the runtime layer.
type GeneratedWindowSharedCache[T any] struct {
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
	entries            map[GeneratedWindowSharedKey]*GeneratedWindowSharedEntry[T]
	byHex              map[string]*GeneratedWindowSharedEntry[T]
	inflight           map[GeneratedWindowSharedKey]*GeneratedWindowSharedInflight
	totalBytes         int64
	stagedBytes        int64
	pinnedEvictedBytes int64
	activeReaders      int
	readersDrained     chan struct{}
}

// NewGeneratedWindowSharedCache creates a bounded ephemeral shared window cache
// alongside cacheDir and cleans up any leftover directory from an unclean exit.
func NewGeneratedWindowSharedCache[T any](cacheDir string, maxCacheBytes int64, minFreeBytes ...int64) *GeneratedWindowSharedCache[T] {
	maxBytes := maxCacheBytes / 2
	if maxBytes > generatedWindowSharedMaxBytesCap {
		maxBytes = generatedWindowSharedMaxBytesCap
	}
	if maxBytes <= 0 {
		maxBytes = generatedWindowSharedMinBytes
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
	return &GeneratedWindowSharedCache[T]{
		cacheDir:     cacheDir,
		maxEntries:   generatedWindowSharedMaxEntries,
		maxBytes:     maxBytes,
		minFreeBytes: minFree,
		ttl:          generatedWindowSharedTTL,
		now:          time.Now,
		entries:      make(map[GeneratedWindowSharedKey]*GeneratedWindowSharedEntry[T]),
		byHex:        make(map[string]*GeneratedWindowSharedEntry[T]),
		inflight:     make(map[GeneratedWindowSharedKey]*GeneratedWindowSharedInflight),
	}
}

func (c *GeneratedWindowSharedCache[T]) currentTime() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c *GeneratedWindowSharedCache[T]) entryTTL() time.Duration {
	if c.ttl > 0 {
		return c.ttl
	}
	return generatedWindowSharedTTL
}

// CachedBytes returns the total disk bytes currently occupied by active and
// reader-pinned evicted entries.
func (c *GeneratedWindowSharedCache[T]) CachedBytes() int64 {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.totalBytes + c.pinnedEvictedBytes
}

// PruneExpired evicts expired entries and removes unpinned directories.
func (c *GeneratedWindowSharedCache[T]) PruneExpired() {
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

func (c *GeneratedWindowSharedCache[T]) ensureRootLocked() (string, error) {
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

// Has reports whether a live unexpired entry exists for key.
func (c *GeneratedWindowSharedCache[T]) Has(key GeneratedWindowSharedKey) bool {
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

// Lookup returns a live unexpired entry for key and updates its LRU timestamp.
func (c *GeneratedWindowSharedCache[T]) Lookup(key GeneratedWindowSharedKey) *GeneratedWindowSharedEntry[T] {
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

// WaitSharedInflight waits for an active in-flight producer to finish, bounded
// by both the request context and the caller's session context.
func WaitSharedInflight(ctx, sessionCtx context.Context, done <-chan struct{}) error {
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

// LookupOrWait returns an already-published shared slot or coalesces onto an
// actively running leader without claiming leadership itself (so throttled or
// quota-blocked callers never stall unthrottled peers). If a leader aborts
// without publishing, handedOff is true so the caller can assume production.
func (c *GeneratedWindowSharedCache[T]) LookupOrWait(ctx, sessionCtx context.Context, key GeneratedWindowSharedKey) (entry *GeneratedWindowSharedEntry[T], coalesced, handedOff bool, err error) {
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
			if waitErr := WaitSharedInflight(ctx, sessionCtx, done); waitErr != nil {
				return nil, false, false, waitErr
			}
			continue
		}
		c.mu.Unlock()
		removeSharedDirs(dirsToRemove)
		return nil, false, waited, nil
	}
}

// TryClaimInflight atomically checks for a published entry or active leader
// right before launching a worker, claiming leadership only when no peer is
// already producing the same key.
func (c *GeneratedWindowSharedCache[T]) TryClaimInflight(key GeneratedWindowSharedKey) (entry *GeneratedWindowSharedEntry[T], flight *GeneratedWindowSharedInflight, active *GeneratedWindowSharedInflight) {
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
	leader := &GeneratedWindowSharedInflight{done: make(chan struct{})}
	c.inflight[key] = leader
	c.mu.Unlock()
	removeSharedDirs(dirsToRemove)
	return nil, leader, nil
}

// FinishInflight releases leadership for flight and wakes any coalesced waiters.
func (c *GeneratedWindowSharedCache[T]) FinishInflight(key GeneratedWindowSharedKey, flight *GeneratedWindowSharedInflight) {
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

// Publish atomically copies the named artifacts of a completed, verified window
// slot into the shared cache and invokes buildPayload to construct the entry's
// immutable payload with the assigned shared producer ID, generation, and
// artifact identities.
func (c *GeneratedWindowSharedCache[T]) Publish(
	key GeneratedWindowSharedKey,
	keyHex string,
	artifactNames []string,
	srcJobDir string,
	tryOpen func(name string) (*transcode.ReadHandle, error),
	buildPayload func(SharedPublishMeta) T,
) (*GeneratedWindowSharedEntry[T], error) {
	if c == nil || key.schemaVersion == 0 || len(artifactNames) == 0 {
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
		for _, name := range artifactNames {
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
		keyHex, ok = key.HexDigest()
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

	identities := make(map[string]string, len(artifactNames))
	var totalBytes int64
	for _, name := range artifactNames {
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
	var payload T
	if buildPayload != nil {
		payload = buildPayload(SharedPublishMeta{
			ProducerID: sharedProducerID,
			KeyHex:     keyHex,
			Generation: gen,
			Identities: identities,
		})
	}
	entry := &GeneratedWindowSharedEntry[T]{
		key:        key,
		keyHex:     keyHex,
		producerID: sharedProducerID,
		generation: gen,
		dir:        finalDir,
		totalBytes: totalBytes,
		payload:    payload,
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

// InvalidateEntry evicts target from the index and deletes its backing directory
// once all active readers close.
func (c *GeneratedWindowSharedCache[T]) InvalidateEntry(target *GeneratedWindowSharedEntry[T]) {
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

// Open pins and opens artifactName from the shared entry identified by keyHex
// and expectedGen, verifying expectedIdentity when non-empty.
func (c *GeneratedWindowSharedCache[T]) Open(keyHex string, expectedGen uint64, artifactName, expectedIdentity string) (*SharedArtifactHandle, error) {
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
	encID := entry.producerID
	c.mu.Unlock()

	file, err := os.Open(filepath.Join(dir, artifactName))
	if err != nil {
		c.InvalidateEntry(entry)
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
			c.InvalidateEntry(entry)
			c.releaseReader(entry)
			return nil, transcode.ErrOutputUnavailable
		}
	}
	return &SharedArtifactHandle{
		File:    file,
		id:      encID,
		release: func() { c.releaseReader(entry) },
	}, nil
}

func (c *GeneratedWindowSharedCache[T]) releaseReader(entry *GeneratedWindowSharedEntry[T]) {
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

// InvalidateSource evicts all cached shared slots associated with itemID (and
// sourceID when non-empty).
func (c *GeneratedWindowSharedCache[T]) InvalidateSource(itemID, sourceID string) {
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

func (c *GeneratedWindowSharedCache[T]) pruneExpiredLocked(now time.Time) []string {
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

func (c *GeneratedWindowSharedCache[T]) evictOldestIdleLocked() (string, bool) {
	var victim *GeneratedWindowSharedEntry[T]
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

// Close closes the cache, waits for active readers to drain (bounded by ctx),
// and removes the ephemeral root directory.
func (c *GeneratedWindowSharedCache[T]) Close(ctx context.Context) {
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
