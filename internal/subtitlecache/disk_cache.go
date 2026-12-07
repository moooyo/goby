package subtitlecache

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/moooyo/goby/internal/library"
	"github.com/moooyo/goby/internal/media"
)

const (
	// BundleSuffix is the filename extension used for sealed on-disk subtitle bundles.
	BundleSuffix = ".goby-sub-bundle"
	// DiskCacheMaxEntries is the default maximum number of bundles retained on disk.
	DiskCacheMaxEntries = 4096

	subtitleBundleMagic             = "GOBYSUB1"
	subtitleBundleHeaderLen         = 12 // 8-byte magic + 4-byte uint32 manifest length
	subtitleBundleVersion           = 1
	subtitleBundleMaxManifestBytes  = 64 << 10
	subtitleBundleMaxFileBytes      = int64(media.MaxMultiTrackSubtitleExtractionTotalBytes) + subtitleBundleMaxManifestBytes + subtitleBundleHeaderLen
	subtitleBundleTmpPrefix         = ".tmp-"
	subtitleDiskCacheTouchInterval  = 5 * time.Minute
	subtitleToolDigestMaxExecutable = 256 << 20
)

var subtitleBundleNamePattern = regexp.MustCompile(`^[0-9a-f]{64}\.goby-sub-bundle$`)

// Track represents one extracted, validated subtitle track stored inside a bundle.
type Track struct {
	Index  int
	Codec  string
	Format string
	Data   []byte
	SHA256 string
}

type subtitleBundleManifest struct {
	Version int                         `json:"version"`
	Key     string                      `json:"key"`
	Item    string                      `json:"item"`
	Source  string                      `json:"source"`
	Tracks  []subtitleBundleTrackRecord `json:"tracks"`
}

type subtitleBundleTrackRecord struct {
	Index  int    `json:"index"`
	Codec  string `json:"codec"`
	Format string `json:"format"`
	Offset int64  `json:"offset"`
	Length int64  `json:"length"`
	SHA256 string `json:"sha256"`
}

type subtitleDiskEntryMeta struct {
	key     string
	item    string
	source  string
	size    int64
	used    time.Time
	touched time.Time
}

// DiskCache stores validated, self-verifying embedded subtitle bundles under a
// private os.Root directory. Authorization and source-version checks always
// remain the caller's responsibility; corrupt or unreadable cache files are
// removed and transparently fall back to live extraction.
type DiskCache struct {
	mu         sync.Mutex
	root       *os.Root
	dir        string
	maxBytes   int64
	maxEntries int
	totalBytes int64
	closed     bool
	entries    map[string]*subtitleDiskEntryMeta
	bySource   map[string]map[string]struct{}
}

type subtitleToolDigestEntry struct {
	info   os.FileInfo
	digest string
}

var subtitleToolDigestCache struct {
	mu      sync.Mutex
	entries map[string]subtitleToolDigestEntry
}

// ExtractionToolDigest computes and caches the SHA-256 hex digest of a regular
// extraction executable witnessed by info.
func ExtractionToolDigest(path string, info os.FileInfo) (string, bool) {
	if path == "" || info == nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > subtitleToolDigestMaxExecutable {
		return "", false
	}
	subtitleToolDigestCache.mu.Lock()
	if cached, ok := subtitleToolDigestCache.entries[path]; ok && SameExtractionTool(cached.info, info) {
		subtitleToolDigestCache.mu.Unlock()
		return cached.digest, true
	}
	subtitleToolDigestCache.mu.Unlock()

	file, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !SameExtractionTool(opened, info) {
		return "", false
	}
	hasher := sha256.New()
	n, err := io.Copy(hasher, io.LimitReader(file, subtitleToolDigestMaxExecutable+1))
	if err != nil || n != opened.Size() {
		return "", false
	}
	after, err := file.Stat()
	if err != nil || !SameExtractionTool(after, info) {
		return "", false
	}
	digest := hex.EncodeToString(hasher.Sum(nil))
	subtitleToolDigestCache.mu.Lock()
	if subtitleToolDigestCache.entries == nil {
		subtitleToolDigestCache.entries = make(map[string]subtitleToolDigestEntry)
	}
	subtitleToolDigestCache.entries[path] = subtitleToolDigestEntry{info: after, digest: digest}
	subtitleToolDigestCache.mu.Unlock()
	return digest, true
}

// DiskKey builds the content-addressed bundle key for a versioned media source
// and extraction tool digest.
func DiskKey(item, source string, version library.MediaSourceReadVersion, toolDigest string) string {
	token := version.CacheToken()
	if item == "" || source == "" || token == "" || toolDigest == "" {
		return ""
	}
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "sub-bundle-v1\x00%d:%s\x00%d:%s\x00%s\x00%s",
		len(item), item, len(source), source, token, toolDigest)
	return hex.EncodeToString(h.Sum(nil))
}

func subtitleDiskSourceKey(item, source string) string {
	return item + "\x00" + source
}

// OpenDiskCache initializes a durable subtitle bundle cache rooted at dir.
func OpenDiskCache(dir string, maxBytes int64, maxEntries int) (*DiskCache, error) {
	if dir == "" {
		return nil, nil
	}
	if maxBytes <= 0 {
		return nil, errors.New("subtitle disk cache max bytes must be positive")
	}
	if maxEntries <= 0 {
		maxEntries = DiskCacheMaxEntries
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("subtitle disk cache directory must be a real directory")
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	c := &DiskCache{
		root:       root,
		dir:        dir,
		maxBytes:   maxBytes,
		maxEntries: maxEntries,
		entries:    make(map[string]*subtitleDiskEntryMeta),
		bySource:   make(map[string]map[string]struct{}),
	}
	if err := c.scanStartup(); err != nil {
		_ = root.Close()
		return nil, err
	}
	return c, nil
}

// Dir returns the root directory path backing this disk cache.
func (c *DiskCache) Dir() string {
	if c == nil {
		return ""
	}
	return c.dir
}

func (c *DiskCache) scanStartup() error {
	dirFile, err := c.root.Open(".")
	if err != nil {
		return err
	}
	defer dirFile.Close()
	dirEntries, err := dirFile.ReadDir(-1)
	if err != nil {
		return err
	}
	for _, de := range dirEntries {
		name := de.Name()
		if strings.HasPrefix(name, subtitleBundleTmpPrefix) {
			_ = c.root.Remove(name)
			continue
		}
		if !subtitleBundleNamePattern.MatchString(name) {
			continue
		}
		key := strings.TrimSuffix(name, BundleSuffix)
		info, err := c.root.Lstat(name)
		if err != nil || !info.Mode().IsRegular() || info.Size() <= subtitleBundleHeaderLen || info.Size() > subtitleBundleMaxFileBytes {
			_ = c.root.Remove(name)
			continue
		}
		manifest, ok := c.readManifestLocked(name, key, info.Size())
		if !ok {
			_ = c.root.Remove(name)
			continue
		}
		meta := &subtitleDiskEntryMeta{
			key:     key,
			item:    manifest.Item,
			source:  manifest.Source,
			size:    info.Size(),
			used:    info.ModTime(),
			touched: info.ModTime(),
		}
		c.addMetaLocked(meta)
	}
	c.evictLocked()
	return nil
}

func (c *DiskCache) readManifestLocked(name, expectedKey string, fileSize int64) (subtitleBundleManifest, bool) {
	file, err := c.root.Open(name)
	if err != nil {
		return subtitleBundleManifest{}, false
	}
	defer file.Close()
	var header [subtitleBundleHeaderLen]byte
	if _, err := io.ReadFull(file, header[:]); err != nil {
		return subtitleBundleManifest{}, false
	}
	if string(header[:8]) != subtitleBundleMagic {
		return subtitleBundleManifest{}, false
	}
	manifestLen := binary.BigEndian.Uint32(header[8:12])
	if manifestLen == 0 || int64(manifestLen) > subtitleBundleMaxManifestBytes || int64(subtitleBundleHeaderLen)+int64(manifestLen) > fileSize {
		return subtitleBundleManifest{}, false
	}
	raw := make([]byte, manifestLen)
	if _, err := io.ReadFull(file, raw); err != nil {
		return subtitleBundleManifest{}, false
	}
	var manifest subtitleBundleManifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return subtitleBundleManifest{}, false
	}
	if manifest.Version != subtitleBundleVersion || manifest.Key != expectedKey || len(manifest.Tracks) == 0 {
		return subtitleBundleManifest{}, false
	}
	payloadLen := fileSize - int64(subtitleBundleHeaderLen) - int64(manifestLen)
	for _, tr := range manifest.Tracks {
		if tr.Index < 0 || tr.Index > 4095 || tr.Length <= 0 || tr.Length > int64(media.MaxSubtitleExtractionBytes) ||
			tr.Offset < 0 || tr.Offset+tr.Length > payloadLen || len(tr.SHA256) != 64 {
			return subtitleBundleManifest{}, false
		}
	}
	return manifest, true
}

func (c *DiskCache) addMetaLocked(meta *subtitleDiskEntryMeta) {
	if existing, ok := c.entries[meta.key]; ok {
		c.removeMetaLocked(existing)
	}
	c.entries[meta.key] = meta
	c.totalBytes += meta.size
	if meta.item != "" && meta.source != "" {
		sk := subtitleDiskSourceKey(meta.item, meta.source)
		set := c.bySource[sk]
		if set == nil {
			set = make(map[string]struct{})
			c.bySource[sk] = set
		}
		set[meta.key] = struct{}{}
	}
}

func (c *DiskCache) removeMetaLocked(meta *subtitleDiskEntryMeta) {
	delete(c.entries, meta.key)
	c.totalBytes -= meta.size
	if c.totalBytes < 0 {
		c.totalBytes = 0
	}
	if meta.item != "" && meta.source != "" {
		sk := subtitleDiskSourceKey(meta.item, meta.source)
		if set := c.bySource[sk]; set != nil {
			delete(set, meta.key)
			if len(set) == 0 {
				delete(c.bySource, sk)
			}
		}
	}
}

func (c *DiskCache) evictLocked() {
	if c.totalBytes <= c.maxBytes && len(c.entries) <= c.maxEntries {
		return
	}
	list := make([]*subtitleDiskEntryMeta, 0, len(c.entries))
	for _, m := range c.entries {
		list = append(list, m)
	}
	sort.Slice(list, func(i, j int) bool {
		if !list[i].used.Equal(list[j].used) {
			return list[i].used.Before(list[j].used)
		}
		return list[i].key < list[j].key
	})
	for _, m := range list {
		if c.totalBytes <= c.maxBytes && len(c.entries) <= c.maxEntries {
			break
		}
		_ = c.root.Remove(m.key + BundleSuffix)
		c.removeMetaLocked(m)
	}
}

// Get loads and verifies one track from a durable subtitle bundle. Any corrupt
// or truncated bundle is purged so the caller transparently falls back.
func (c *DiskCache) Get(key string, index int, codec, format string) ([]byte, bool) {
	data, _, ok := c.GetWithDigest(key, index, codec, format)
	return data, ok
}

// GetWithDigest loads and verifies one track from a durable subtitle bundle,
// returning its verified SHA-256 hex digest alongside the raw bytes.
func (c *DiskCache) GetWithDigest(key string, index int, codec, format string) ([]byte, string, bool) {
	if c == nil || key == "" {
		return nil, "", false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, "", false
	}
	meta, ok := c.entries[key]
	if !ok {
		return nil, "", false
	}
	name := key + BundleSuffix
	data, digest, matched, corrupt := c.readTrackLocked(name, key, index, codec, format)
	if corrupt {
		_ = c.root.Remove(name)
		c.removeMetaLocked(meta)
		return nil, "", false
	}
	if !matched {
		return nil, "", false
	}
	now := time.Now()
	meta.used = now
	if now.Sub(meta.touched) >= subtitleDiskCacheTouchInterval {
		if err := c.root.Chtimes(name, now, now); err == nil {
			meta.touched = now
		}
	}
	return data, digest, true
}

func (c *DiskCache) readTrackLocked(name, expectedKey string, index int, codec, format string) (data []byte, digest string, matched bool, corrupt bool) {
	file, err := c.root.Open(name)
	if err != nil {
		return nil, "", false, true
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() <= subtitleBundleHeaderLen || info.Size() > subtitleBundleMaxFileBytes {
		return nil, "", false, true
	}
	var header [subtitleBundleHeaderLen]byte
	if n, err := file.ReadAt(header[:], 0); err != nil || n != len(header) || string(header[:8]) != subtitleBundleMagic {
		return nil, "", false, true
	}
	manifestLen := binary.BigEndian.Uint32(header[8:12])
	payloadOffset := int64(subtitleBundleHeaderLen) + int64(manifestLen)
	if manifestLen == 0 || int64(manifestLen) > subtitleBundleMaxManifestBytes || payloadOffset > info.Size() {
		return nil, "", false, true
	}
	manifestRaw := make([]byte, manifestLen)
	if n, err := file.ReadAt(manifestRaw, subtitleBundleHeaderLen); err != nil || n != len(manifestRaw) {
		return nil, "", false, true
	}
	var manifest subtitleBundleManifest
	if err := json.Unmarshal(manifestRaw, &manifest); err != nil {
		return nil, "", false, true
	}
	if manifest.Version != subtitleBundleVersion || manifest.Key != expectedKey || len(manifest.Tracks) == 0 {
		return nil, "", false, true
	}
	payloadLen := info.Size() - payloadOffset
	for _, tr := range manifest.Tracks {
		if tr.Offset < 0 || tr.Length <= 0 || tr.Length > int64(media.MaxSubtitleExtractionBytes) || tr.Offset+tr.Length > payloadLen {
			return nil, "", false, true
		}
		if tr.Index == index && tr.Codec == codec && tr.Format == format {
			out := make([]byte, tr.Length)
			if n, err := file.ReadAt(out, payloadOffset+tr.Offset); err != nil || int64(n) != tr.Length {
				return nil, "", false, true
			}
			sum := sha256.Sum256(out)
			if hex.EncodeToString(sum[:]) != tr.SHA256 {
				return nil, "", false, true
			}
			return out, tr.SHA256, true, false
		}
	}
	return nil, "", false, false
}

func (c *DiskCache) readUnreplacedTracksLocked(name, expectedKey string, replaced map[string]struct{}, trackID func(Track) string) []Track {
	file, err := c.root.Open(name)
	if err != nil {
		return nil
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() <= subtitleBundleHeaderLen || info.Size() > subtitleBundleMaxFileBytes {
		return nil
	}
	var header [subtitleBundleHeaderLen]byte
	if n, err := file.ReadAt(header[:], 0); err != nil || n != len(header) || string(header[:8]) != subtitleBundleMagic {
		return nil
	}
	manifestLen := binary.BigEndian.Uint32(header[8:12])
	payloadOffset := int64(subtitleBundleHeaderLen) + int64(manifestLen)
	if manifestLen == 0 || int64(manifestLen) > subtitleBundleMaxManifestBytes || payloadOffset > info.Size() {
		return nil
	}
	manifestRaw := make([]byte, manifestLen)
	if n, err := file.ReadAt(manifestRaw, subtitleBundleHeaderLen); err != nil || n != len(manifestRaw) {
		return nil
	}
	var manifest subtitleBundleManifest
	if err := json.Unmarshal(manifestRaw, &manifest); err != nil {
		return nil
	}
	if manifest.Version != subtitleBundleVersion || manifest.Key != expectedKey || len(manifest.Tracks) == 0 {
		return nil
	}
	payloadLen := info.Size() - payloadOffset
	keep := make([]subtitleBundleTrackRecord, 0, len(manifest.Tracks))
	for _, tr := range manifest.Tracks {
		if tr.Offset < 0 || tr.Length <= 0 || tr.Length > int64(media.MaxSubtitleExtractionBytes) || tr.Offset+tr.Length > payloadLen {
			return nil
		}
		if _, skip := replaced[trackID(Track{Index: tr.Index, Codec: tr.Codec, Format: tr.Format})]; !skip {
			keep = append(keep, tr)
		}
	}
	if len(keep) == 0 {
		return nil
	}
	out := make([]Track, 0, len(keep))
	for _, tr := range keep {
		data := make([]byte, tr.Length)
		if n, err := file.ReadAt(data, payloadOffset+tr.Offset); err != nil || int64(n) != tr.Length {
			return nil
		}
		sum := sha256.Sum256(data)
		if hex.EncodeToString(sum[:]) != tr.SHA256 {
			return nil
		}
		out = append(out, Track{Index: tr.Index, Codec: tr.Codec, Format: tr.Format, Data: data, SHA256: tr.SHA256})
	}
	return out
}

// Put atomically writes a validated track bundle to disk and enforces LRU limits.
// If a valid bundle for the same key already exists on disk (e.g. from single-
// track fallback or >31-track sources), existing non-overlapping tracks are
// preserved. Callers may treat disk write failures as best-effort degradation
// without failing subtitle delivery.
func (c *DiskCache) Put(key, item, source string, tracks []Track) error {
	if c == nil || key == "" || len(tracks) == 0 {
		return nil
	}

	var rnd [16]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return err
	}
	tmpName := subtitleBundleTmpPrefix + hex.EncodeToString(rnd[:])
	finalName := key + BundleSuffix

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return errors.New("subtitle disk cache closed")
	}

	merged := make([]Track, 0, len(tracks))
	seen := make(map[string]struct{}, len(tracks))
	trackID := func(tr Track) string {
		return fmt.Sprintf("%d\x00%s\x00%s", tr.Index, tr.Codec, tr.Format)
	}
	for _, tr := range tracks {
		id := trackID(tr)
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		merged = append(merged, tr)
	}
	if _, exists := c.entries[key]; exists {
		for _, prev := range c.readUnreplacedTracksLocked(finalName, key, seen, trackID) {
			id := trackID(prev)
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
			merged = append(merged, prev)
		}
	}

	manifest := subtitleBundleManifest{
		Version: subtitleBundleVersion,
		Key:     key,
		Item:    item,
		Source:  source,
		Tracks:  make([]subtitleBundleTrackRecord, 0, len(merged)),
	}
	var totalPayload int64
	for _, tr := range merged {
		if tr.Index < 0 || tr.Index > 4095 || len(tr.Data) == 0 || len(tr.Data) > media.MaxSubtitleExtractionBytes {
			return errors.New("invalid subtitle track for disk bundle")
		}
		digest := tr.SHA256
		if digest == "" {
			sum := sha256.Sum256(tr.Data)
			digest = hex.EncodeToString(sum[:])
		}
		manifest.Tracks = append(manifest.Tracks, subtitleBundleTrackRecord{
			Index:  tr.Index,
			Codec:  tr.Codec,
			Format: tr.Format,
			Offset: totalPayload,
			Length: int64(len(tr.Data)),
			SHA256: digest,
		})
		totalPayload += int64(len(tr.Data))
	}
	manifestBytes, err := json.Marshal(manifest)
	if err != nil {
		return err
	}
	if len(manifestBytes) > subtitleBundleMaxManifestBytes {
		return errors.New("subtitle bundle manifest exceeds limit")
	}
	fileSize := int64(subtitleBundleHeaderLen) + int64(len(manifestBytes)) + totalPayload
	if fileSize > subtitleBundleMaxFileBytes || fileSize > c.maxBytes {
		return errors.New("subtitle bundle exceeds disk cache limit")
	}

	tmpFile, err := c.root.OpenFile(tmpName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	writeAll := func() error {
		var header [subtitleBundleHeaderLen]byte
		copy(header[:8], subtitleBundleMagic)
		binary.BigEndian.PutUint32(header[8:12], uint32(len(manifestBytes)))
		if _, err := tmpFile.Write(header[:]); err != nil {
			return err
		}
		if _, err := tmpFile.Write(manifestBytes); err != nil {
			return err
		}
		for _, tr := range merged {
			if _, err := tmpFile.Write(tr.Data); err != nil {
				return err
			}
		}
		return tmpFile.Close()
	}
	if err := writeAll(); err != nil {
		_ = tmpFile.Close()
		_ = c.root.Remove(tmpName)
		return err
	}
	if err := c.root.Rename(tmpName, finalName); err != nil {
		_ = c.root.Remove(tmpName)
		return err
	}
	now := time.Now()
	c.addMetaLocked(&subtitleDiskEntryMeta{
		key:     key,
		item:    item,
		source:  source,
		size:    fileSize,
		used:    now,
		touched: now,
	})
	c.evictLocked()
	return nil
}

// Remove deletes one durable bundle entry from disk and the in-memory index.
func (c *DiskCache) Remove(key string) {
	if c == nil || key == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	_ = c.root.Remove(key + BundleSuffix)
	if meta := c.entries[key]; meta != nil {
		c.removeMetaLocked(meta)
	}
}

// RetireSource removes all durable bundles associated with an invalidated media source.
func (c *DiskCache) RetireSource(item, source string) {
	if c == nil || item == "" || source == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	sk := subtitleDiskSourceKey(item, source)
	keys := c.bySource[sk]
	if len(keys) == 0 {
		return
	}
	toRemove := make([]string, 0, len(keys))
	for k := range keys {
		toRemove = append(toRemove, k)
	}
	for _, k := range toRemove {
		_ = c.root.Remove(k + BundleSuffix)
		if meta := c.entries[k]; meta != nil {
			c.removeMetaLocked(meta)
		}
	}
}

// Close closes the underlying os.Root handle.
func (c *DiskCache) Close() error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	root := c.root
	c.mu.Unlock()
	if root != nil {
		return root.Close()
	}
	return nil
}

// Stats returns the current entry count and total retained bytes on disk.
func (c *DiskCache) Stats() (entries int, totalBytes int64) {
	if c == nil {
		return 0, 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries), c.totalBytes
}

// Has reports whether a bundle for key is currently indexed in the disk cache.
func (c *DiskCache) Has(key string) bool {
	if c == nil || key == "" {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return false
	}
	_, ok := c.entries[key]
	return ok
}

// HighWaterReached reports whether retained bytes or entry count have reached
// percent of the configured disk cache limits.
func (c *DiskCache) HighWaterReached(percent int) bool {
	if c == nil || percent <= 0 || percent > 100 {
		return true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return true
	}
	byteLimit := (c.maxBytes * int64(percent)) / 100
	entryLimit := (c.maxEntries * percent) / 100
	return c.totalBytes >= byteLimit || len(c.entries) >= entryLimit
}
