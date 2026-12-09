package metadatamodel

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	BucketArtwork           = "artwork"
	BucketBackgroundClips   = "background-clips"
	BucketAudioWaveforms    = "audio-waveforms"
	BucketSubtitleTimelines = "subtitle-timelines"
	BucketSubtitles         = "subtitles"

	BackupFormatV1          = "goby-detached-metadata-backup-v1"
	MaxBackupEntries        = 250000
	MaxBackupManifestBytes  = 64 << 20
	MaxBackupTotalBytes     = 64 << 30
	MaxDetachedSyncIssues   = 200
)

// ErrDetachedArchiveInvalid reports a malformed, unsafe, or checksum-mismatched
// detached metadata backup archive or manifest.
var ErrDetachedArchiveInvalid = errors.New("detached metadata backup archive is invalid")

// SyncDirection selects the copy direction between mounted media directories
// and GOBY_METADATA_DIR.
type SyncDirection string

const (
	SyncImport SyncDirection = "import"
	SyncExport SyncDirection = "export"
)

// RestoreConflictPolicy controls behavior when restoring a detached metadata
// file whose destination already exists with different content.
type RestoreConflictPolicy string

const (
	RestoreSkipExisting RestoreConflictPolicy = "skip"
	RestoreOverwrite    RestoreConflictPolicy = "overwrite"
)

// RestoreConflictAction describes the deterministic outcome for one destination
// file during a detached metadata backup restore.
type RestoreConflictAction uint8

const (
	// RestoreWrite installs a new file at a previously absent destination.
	RestoreWrite RestoreConflictAction = iota
	// RestoreSkipIdentical skips a destination whose bytes already match.
	RestoreSkipIdentical
	// RestoreSkipConflict records a conflict and leaves the destination untouched.
	RestoreSkipConflict
	// RestoreOverwriteConflict replaces a differing regular destination file.
	RestoreOverwriteConflict
)

// BucketStats reports canonical file count and size for one detached metadata
// bucket without revealing host paths.
type BucketStats struct {
	Files int64 `json:"Files"`
	Bytes int64 `json:"Bytes"`
}

// DetachedStatus reports whether GOBY_METADATA_DIR is enabled and the current
// occupancy of its five buckets.
type DetachedStatus struct {
	Enabled           bool        `json:"Enabled"`
	TotalFiles        int64       `json:"TotalFiles"`
	TotalBytes        int64       `json:"TotalBytes"`
	Artwork           BucketStats `json:"Artwork"`
	BackgroundClips   BucketStats `json:"BackgroundClips"`
	AudioWaveforms    BucketStats `json:"AudioWaveforms"`
	SubtitleTimelines BucketStats `json:"SubtitleTimelines"`
	Subtitles         BucketStats `json:"Subtitles"`
}

// SyncBucketSummary aggregates lossless copy counts for one detached bucket.
type SyncBucketSummary struct {
	Scanned int   `json:"Scanned"`
	ToCopy  int   `json:"ToCopy"`
	Copied  int   `json:"Copied"`
	Skipped int   `json:"Skipped"`
	Missing int   `json:"Missing"`
	Failed  int   `json:"Failed"`
	Bytes   int64 `json:"Bytes"`
}

// SyncIssue records one non-fatal conflict or unwritable target without
// exposing host filesystem paths.
type SyncIssue struct {
	Bucket string `json:"Bucket"`
	ItemID string `json:"ItemId,omitempty"`
	Reason string `json:"Reason"`
}

// SyncReport summarizes a preview or execution of lossless synchronization
// between media roots and GOBY_METADATA_DIR.
type SyncReport struct {
	Direction         SyncDirection     `json:"Direction"`
	DryRun            bool              `json:"DryRun"`
	Artwork           SyncBucketSummary `json:"Artwork"`
	BackgroundClips   SyncBucketSummary `json:"BackgroundClips"`
	AudioWaveforms    SyncBucketSummary `json:"AudioWaveforms"`
	SubtitleTimelines SyncBucketSummary `json:"SubtitleTimelines"`
	Subtitles         SyncBucketSummary `json:"Subtitles"`
	Issues            []SyncIssue       `json:"Issues"`
	IssuesTruncated   bool              `json:"IssuesTruncated"`
}

// AddIssue appends a bounded issue entry to r, setting IssuesTruncated when the
// cap has been reached.
func (r *SyncReport) AddIssue(bucket, itemID, reason string) {
	if len(r.Issues) >= MaxDetachedSyncIssues {
		r.IssuesTruncated = true
		return
	}
	r.Issues = append(r.Issues, SyncIssue{
		Bucket: bucket,
		ItemID: itemID,
		Reason: reason,
	})
}

// BackupEntry records one verified file in a detached metadata backup archive.
type BackupEntry struct {
	Path   string `json:"Path"`
	Bucket string `json:"Bucket"`
	Size   int64  `json:"Size"`
	SHA256 string `json:"SHA256"`
}

// BackupManifest is stored as manifest.json inside a detached metadata backup.
type BackupManifest struct {
	Format     string        `json:"Format"`
	CreatedAt  time.Time     `json:"CreatedAt"`
	TotalFiles int           `json:"TotalFiles"`
	TotalBytes int64         `json:"TotalBytes"`
	Files      []BackupEntry `json:"Files"`
}

// RestoreOptions configures conflict handling during restore.
type RestoreOptions struct {
	ConflictPolicy RestoreConflictPolicy
}

// RestoreReport summarizes a verified detached metadata restore.
type RestoreReport struct {
	ConflictPolicy      RestoreConflictPolicy `json:"ConflictPolicy"`
	ArchiveCreatedAt    time.Time             `json:"ArchiveCreatedAt"`
	TotalFiles          int                   `json:"TotalFiles"`
	RestoredFiles       int                   `json:"RestoredFiles"`
	SkippedFiles        int                   `json:"SkippedFiles"`
	OverwrittenFiles    int                   `json:"OverwrittenFiles"`
	ConflictFiles       int                   `json:"ConflictFiles"`
	RestoredBytes       int64                 `json:"RestoredBytes"`
	ReconciledSubtitles int                   `json:"ReconciledSubtitles"`
	Artwork             BucketStats           `json:"Artwork"`
	BackgroundClips     BucketStats           `json:"BackgroundClips"`
	AudioWaveforms      BucketStats           `json:"AudioWaveforms"`
	SubtitleTimelines   BucketStats           `json:"SubtitleTimelines"`
	Subtitles           BucketStats           `json:"Subtitles"`
}

// AddBucketStats increments the bucket counters on report for bucket and size.
func (report *RestoreReport) AddBucketStats(bucket string, size int64) {
	switch bucket {
	case BucketArtwork:
		report.Artwork.Files++
		report.Artwork.Bytes += size
	case BucketBackgroundClips:
		report.BackgroundClips.Files++
		report.BackgroundClips.Bytes += size
	case BucketAudioWaveforms:
		report.AudioWaveforms.Files++
		report.AudioWaveforms.Bytes += size
	case BucketSubtitleTimelines:
		report.SubtitleTimelines.Files++
		report.SubtitleTimelines.Bytes += size
	case BucketSubtitles:
		report.Subtitles.Files++
		report.Subtitles.Bytes += size
	}
}

// ArchiveSizeLimits configures per-bucket maximum file sizes when validating
// detached metadata backup archive entries and manifests.
type ArchiveSizeLimits struct {
	ArtworkMaxBytes           int64
	BackgroundClipMaxBytes    int64
	BackgroundManifestMax     int64
	AudioWaveformMaxBytes     int64
	AudioWaveformManifestMax  int64
	SubtitleTimelineMaxBytes  int64
	SubtitleTimelineManifest  int64
	SubtitleMaxBytes          int64
}

// ValidLowerHex reports whether value is an exact-length lowercase hexadecimal
// string.
func ValidLowerHex(value string, length int) bool {
	if len(value) != length || value != strings.ToLower(value) {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

// ValidBucketKey reports whether key is a safe sharded detached-bucket key.
func ValidBucketKey(key string) bool {
	if len(key) < 4 || len(key) > 128 {
		return false
	}
	for i := 0; i < len(key); i++ {
		c := key[i]
		if (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '-' || c == '_' {
			continue
		}
		return false
	}
	return true
}

// ValidArtworkHash reports whether hash is a 64-character lowercase hex SHA-256.
func ValidArtworkHash(hash string) bool {
	return ValidLowerHex(hash, 64)
}

// ValidGenerationFilename reports whether name matches "gen-<32 lowercase hex><ext>".
func ValidGenerationFilename(name, ext string) bool {
	return strings.HasPrefix(name, "gen-") && strings.HasSuffix(name, ext) &&
		ValidLowerHex(strings.TrimSuffix(strings.TrimPrefix(name, "gen-"), ext), 32)
}

// ValidSubdirComponent reports whether component is a single non-traversal
// directory segment without path separators or NUL bytes.
func ValidSubdirComponent(component string) bool {
	return component != "" && component != "." && component != ".." &&
		!strings.ContainsAny(component, "/\\\x00")
}

// SafeSubtitleFilename reports whether name is a single non-empty filename
// without separators or NUL bytes.
func SafeSubtitleFilename(name string) bool {
	return name != "" && name != "." && name != ".." && name == path.Base(name) && !strings.ContainsAny(name, "/\\\x00")
}

// ParseSyncDirection validates a detached metadata sync direction string.
func ParseSyncDirection(raw string) (SyncDirection, bool) {
	switch SyncDirection(raw) {
	case SyncImport, SyncExport:
		return SyncDirection(raw), true
	default:
		return "", false
	}
}

// NormalizeRestoreConflictPolicy defaults an empty policy to RestoreSkipExisting
// and validates that policy is either skip or overwrite.
func NormalizeRestoreConflictPolicy(policy RestoreConflictPolicy) (RestoreConflictPolicy, bool) {
	if policy == "" {
		return RestoreSkipExisting, true
	}
	if policy == RestoreSkipExisting || policy == RestoreOverwrite {
		return policy, true
	}
	return "", false
}

// ResolveRestoreConflict determines the deterministic action for one restored
// file given the configured policy and observed destination state.
func ResolveRestoreConflict(policy RestoreConflictPolicy, exists, isRegular, isDir, contentMatches bool) RestoreConflictAction {
	if !exists {
		return RestoreWrite
	}
	if isRegular && contentMatches {
		return RestoreSkipIdentical
	}
	if isDir || policy == RestoreSkipExisting {
		return RestoreSkipConflict
	}
	return RestoreOverwriteConflict
}

// RestoreCommitPriority orders .owner.json before payload files and
// manifest.json last so concurrent readers never observe a manifest referencing
// an uncommitted payload.
func RestoreCommitPriority(rel string) int {
	switch path.Base(rel) {
	case ".owner.json":
		return 0
	case "manifest.json":
		return 2
	default:
		return 1
	}
}

// SortBackupEntriesForCommit returns a copy of entries ordered by
// RestoreCommitPriority and then lexicographically by Path.
func SortBackupEntriesForCommit(entries []BackupEntry) []BackupEntry {
	commitList := make([]BackupEntry, len(entries))
	copy(commitList, entries)
	sort.Slice(commitList, func(i, j int) bool {
		pi := RestoreCommitPriority(commitList[i].Path)
		pj := RestoreCommitPriority(commitList[j].Path)
		if pi != pj {
			return pi < pj
		}
		return commitList[i].Path < commitList[j].Path
	})
	return commitList
}

// ValidateArchiveRelPath validates one archive-relative path against the
// canonical five-bucket layout and size bounds.
func ValidateArchiveRelPath(rel string, limits ArchiveSizeLimits) (bucket, shard, key, name string, maxBytes int64, ok bool) {
	if rel == "" || len(rel) > 1024 || !utf8.ValidString(rel) ||
		strings.ContainsAny(rel, "\\\x00") || strings.HasPrefix(rel, "/") || strings.HasSuffix(rel, "/") {
		return "", "", "", "", 0, false
	}
	if path.Clean(rel) != rel {
		return "", "", "", "", 0, false
	}
	parts := strings.Split(rel, "/")
	for _, p := range parts {
		if p == "" || p == "." || p == ".." {
			return "", "", "", "", 0, false
		}
	}
	switch parts[0] {
	case BucketArtwork:
		if len(parts) != 3 {
			return "", "", "", "", 0, false
		}
		shard, key = parts[1], parts[2]
		if !ValidLowerHex(shard, 2) || !ValidArtworkHash(key) || key[:2] != shard {
			return "", "", "", "", 0, false
		}
		return BucketArtwork, shard, key, key, limits.ArtworkMaxBytes, true

	case BucketBackgroundClips:
		if len(parts) != 4 {
			return "", "", "", "", 0, false
		}
		shard, key, name = parts[1], parts[2], parts[3]
		if len(shard) != 2 || !ValidBucketKey(key) || key[:2] != shard {
			return "", "", "", "", 0, false
		}
		switch {
		case name == ".owner.json" || name == "manifest.json":
			return BucketBackgroundClips, shard, key, name, limits.BackgroundManifestMax, true
		case ValidGenerationFilename(name, ".mp4"):
			return BucketBackgroundClips, shard, key, name, limits.BackgroundClipMaxBytes, true
		default:
			return "", "", "", "", 0, false
		}

	case BucketAudioWaveforms:
		if len(parts) != 4 {
			return "", "", "", "", 0, false
		}
		shard, key, name = parts[1], parts[2], parts[3]
		if len(shard) != 2 || !ValidBucketKey(key) || key[:2] != shard {
			return "", "", "", "", 0, false
		}
		switch {
		case name == ".owner.json" || name == "manifest.json":
			return BucketAudioWaveforms, shard, key, name, limits.AudioWaveformManifestMax, true
		case ValidGenerationFilename(name, ".gawf"):
			return BucketAudioWaveforms, shard, key, name, limits.AudioWaveformMaxBytes, true
		default:
			return "", "", "", "", 0, false
		}

	case BucketSubtitleTimelines:
		if len(parts) != 4 {
			return "", "", "", "", 0, false
		}
		shard, key, name = parts[1], parts[2], parts[3]
		if len(shard) != 2 || !ValidBucketKey(key) || key[:2] != shard {
			return "", "", "", "", 0, false
		}
		switch {
		case name == ".owner.json" || name == "manifest.json":
			return BucketSubtitleTimelines, shard, key, name, limits.SubtitleTimelineManifest, true
		case ValidGenerationFilename(name, ".gstl"):
			return BucketSubtitleTimelines, shard, key, name, limits.SubtitleTimelineMaxBytes, true
		default:
			return "", "", "", "", 0, false
		}

	case BucketSubtitles:
		if len(parts) != 4 {
			return "", "", "", "", 0, false
		}
		shard, key, name = parts[1], parts[2], parts[3]
		if len(shard) != 2 || !ValidBucketKey(key) || key[:2] != shard {
			return "", "", "", "", 0, false
		}
		if strings.HasPrefix(name, ".") || !SafeSubtitleFilename(name) {
			return "", "", "", "", 0, false
		}
		return BucketSubtitles, shard, key, name, limits.SubtitleMaxBytes, true

	default:
		return "", "", "", "", 0, false
	}
}

// DecodeBackupManifest decodes and strictly validates a detached metadata
// backup manifest.json payload against limits and ErrDetachedArchiveInvalid.
func DecodeBackupManifest(raw []byte, limits ArchiveSizeLimits) (BackupManifest, error) {
	if !utf8.Valid(raw) {
		return BackupManifest{}, fmt.Errorf("%w: manifest is not valid UTF-8", ErrDetachedArchiveInvalid)
	}
	var manifest BackupManifest
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&manifest); err != nil {
		return BackupManifest{}, fmt.Errorf("%w: malformed manifest.json: %w", ErrDetachedArchiveInvalid, err)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return BackupManifest{}, fmt.Errorf("%w: manifest.json contains trailing JSON", ErrDetachedArchiveInvalid)
	}
	if manifest.Format != BackupFormatV1 || manifest.CreatedAt.IsZero() {
		return BackupManifest{}, fmt.Errorf("%w: unsupported manifest format", ErrDetachedArchiveInvalid)
	}
	if manifest.TotalFiles < 0 || manifest.TotalFiles > MaxBackupEntries || manifest.TotalFiles != len(manifest.Files) {
		return BackupManifest{}, fmt.Errorf("%w: invalid manifest file count", ErrDetachedArchiveInvalid)
	}
	if manifest.TotalBytes < 0 || manifest.TotalBytes > MaxBackupTotalBytes {
		return BackupManifest{}, fmt.Errorf("%w: invalid manifest total size", ErrDetachedArchiveInvalid)
	}
	seen := make(map[string]struct{}, len(manifest.Files))
	var sum int64
	for _, entry := range manifest.Files {
		bucket, _, key, _, maxBytes, ok := ValidateArchiveRelPath(entry.Path, limits)
		if !ok || entry.Bucket != bucket {
			return BackupManifest{}, fmt.Errorf("%w: invalid manifest entry path or bucket", ErrDetachedArchiveInvalid)
		}
		if _, dup := seen[entry.Path]; dup {
			return BackupManifest{}, fmt.Errorf("%w: duplicate manifest entry", ErrDetachedArchiveInvalid)
		}
		seen[entry.Path] = struct{}{}
		if entry.Size <= 0 || entry.Size > maxBytes || !ValidArtworkHash(entry.SHA256) {
			return BackupManifest{}, fmt.Errorf("%w: invalid manifest entry size or checksum", ErrDetachedArchiveInvalid)
		}
		if bucket == BucketArtwork && entry.SHA256 != key {
			return BackupManifest{}, fmt.Errorf("%w: artwork manifest entry hash mismatch", ErrDetachedArchiveInvalid)
		}
		sum += entry.Size
		if sum > MaxBackupTotalBytes {
			return BackupManifest{}, fmt.Errorf("%w: manifest total size exceeds bounds", ErrDetachedArchiveInvalid)
		}
	}
	if sum != manifest.TotalBytes {
		return BackupManifest{}, fmt.Errorf("%w: manifest total bytes mismatch", ErrDetachedArchiveInvalid)
	}
	return manifest, nil
}
