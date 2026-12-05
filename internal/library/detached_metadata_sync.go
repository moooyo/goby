package library

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/subtitle"
)

const maxDetachedMetadataSyncIssues = 200

// DetachedMetadataSyncDirection selects the copy direction between mounted
// media directories and GOBY_METADATA_DIR.
type DetachedMetadataSyncDirection string

const (
	DetachedMetadataSyncImport DetachedMetadataSyncDirection = "import"
	DetachedMetadataSyncExport DetachedMetadataSyncDirection = "export"
)

// DetachedMetadataBucketStats reports canonical file count and size for one
// detached metadata bucket without revealing host paths.
type DetachedMetadataBucketStats struct {
	Files int64 `json:"Files"`
	Bytes int64 `json:"Bytes"`
}

// DetachedMetadataStatus reports whether GOBY_METADATA_DIR is enabled and the
// current occupancy of its five buckets using local storage only (zero NAS I/O).
type DetachedMetadataStatus struct {
	Enabled           bool                        `json:"Enabled"`
	TotalFiles        int64                       `json:"TotalFiles"`
	TotalBytes        int64                       `json:"TotalBytes"`
	Artwork           DetachedMetadataBucketStats `json:"Artwork"`
	BackgroundClips   DetachedMetadataBucketStats `json:"BackgroundClips"`
	AudioWaveforms    DetachedMetadataBucketStats `json:"AudioWaveforms"`
	SubtitleTimelines DetachedMetadataBucketStats `json:"SubtitleTimelines"`
	Subtitles         DetachedMetadataBucketStats `json:"Subtitles"`
}

// DetachedMetadataSyncBucketSummary aggregates lossless copy counts for one bucket.
type DetachedMetadataSyncBucketSummary struct {
	Scanned int   `json:"Scanned"`
	ToCopy  int   `json:"ToCopy"`
	Copied  int   `json:"Copied"`
	Skipped int   `json:"Skipped"`
	Missing int   `json:"Missing"`
	Failed  int   `json:"Failed"`
	Bytes   int64 `json:"Bytes"`
}

// DetachedMetadataSyncIssue records one non-fatal conflict or unwritable target
// without exposing host filesystem paths.
type DetachedMetadataSyncIssue struct {
	Bucket string `json:"Bucket"`
	ItemID string `json:"ItemId,omitempty"`
	Reason string `json:"Reason"`
}

// DetachedMetadataSyncReport summarizes a preview or execution of lossless
// synchronization between media roots and GOBY_METADATA_DIR.
type DetachedMetadataSyncReport struct {
	Direction         DetachedMetadataSyncDirection     `json:"Direction"`
	DryRun            bool                              `json:"DryRun"`
	Artwork           DetachedMetadataSyncBucketSummary `json:"Artwork"`
	BackgroundClips   DetachedMetadataSyncBucketSummary `json:"BackgroundClips"`
	AudioWaveforms    DetachedMetadataSyncBucketSummary `json:"AudioWaveforms"`
	SubtitleTimelines DetachedMetadataSyncBucketSummary `json:"SubtitleTimelines"`
	Subtitles         DetachedMetadataSyncBucketSummary `json:"Subtitles"`
	Issues            []DetachedMetadataSyncIssue       `json:"Issues"`
	IssuesTruncated   bool                              `json:"IssuesTruncated"`
}

func (r *DetachedMetadataSyncReport) addIssue(bucket, itemID, reason string) {
	if len(r.Issues) >= maxDetachedMetadataSyncIssues {
		r.IssuesTruncated = true
		return
	}
	r.Issues = append(r.Issues, DetachedMetadataSyncIssue{
		Bucket: bucket,
		ItemID: itemID,
		Reason: reason,
	})
}

func (s *Store) checkDetachedMetadataAdmin(ctx context.Context, actor identity.Principal) error {
	if ctx == nil || s == nil || s.pool == nil {
		return ErrUnavailable
	}
	administrator := &catalogAdministrator{actor: actor, audience: identity.AdministratorNative}
	return s.checkLibraryRegistrationAdministrator(ctx, administrator)
}

// GetDetachedMetadataStatus returns whether GOBY_METADATA_DIR is active and
// per-bucket file counts and byte totals without touching mounted media roots.
func (s *Store) GetDetachedMetadataStatus(ctx context.Context, actor identity.Principal) (DetachedMetadataStatus, error) {
	if err := s.checkDetachedMetadataAdmin(ctx, actor); err != nil {
		return DetachedMetadataStatus{}, err
	}
	if s.metadataStore == nil {
		return DetachedMetadataStatus{Enabled: false}, nil
	}
	return s.metadataStore.status(ctx)
}

func (m *metadataStore) status(ctx context.Context) (DetachedMetadataStatus, error) {
	status := DetachedMetadataStatus{Enabled: true}
	err := m.walkCanonicalFiles(ctx, func(entry detachedMetadataCanonicalFile) error {
		switch entry.bucket {
		case metadataBucketArtwork:
			status.Artwork.Files++
			status.Artwork.Bytes += entry.size
		case metadataBucketBackgroundClips:
			status.BackgroundClips.Files++
			status.BackgroundClips.Bytes += entry.size
		case metadataBucketAudioWaveforms:
			status.AudioWaveforms.Files++
			status.AudioWaveforms.Bytes += entry.size
		case metadataBucketSubtitleTimelines:
			status.SubtitleTimelines.Files++
			status.SubtitleTimelines.Bytes += entry.size
		case metadataBucketSubtitles:
			status.Subtitles.Files++
			status.Subtitles.Bytes += entry.size
		}
		status.TotalFiles++
		status.TotalBytes += entry.size
		return nil
	})
	if err != nil {
		return DetachedMetadataStatus{}, err
	}
	return status, nil
}

// SyncDetachedMetadata performs a lossless preview (dryRun=true) or copy
// (dryRun=false) between mounted media directories and GOBY_METADATA_DIR.
// Existing matching files are skipped; source files are never deleted.
func (s *Store) SyncDetachedMetadata(ctx context.Context, actor identity.Principal, direction DetachedMetadataSyncDirection, dryRun bool) (DetachedMetadataSyncReport, error) {
	if direction != DetachedMetadataSyncImport && direction != DetachedMetadataSyncExport {
		return DetachedMetadataSyncReport{}, fmt.Errorf("%w: sync direction must be import or export", ErrInvalidInput)
	}
	if err := s.checkDetachedMetadataAdmin(ctx, actor); err != nil {
		return DetachedMetadataSyncReport{}, err
	}
	if s.metadataStore == nil {
		return DetachedMetadataSyncReport{}, fmt.Errorf("%w: detached metadata storage is not configured", ErrUnavailable)
	}
	if !s.detachedMetadataOpRunning.CompareAndSwap(false, true) {
		return DetachedMetadataSyncReport{}, ErrBusy
	}
	defer s.detachedMetadataOpRunning.Store(false)

	if direction == DetachedMetadataSyncImport && !dryRun {
		if err := s.metadataStore.ProbeWritable(ctx); err != nil {
			return DetachedMetadataSyncReport{}, err
		}
	}

	report := DetachedMetadataSyncReport{
		Direction: direction,
		DryRun:    dryRun,
		Issues:    []DetachedMetadataSyncIssue{},
	}

	switch direction {
	case DetachedMetadataSyncImport:
		if err := s.syncDetachedArtworkImport(ctx, dryRun, &report); err != nil {
			return DetachedMetadataSyncReport{}, err
		}
		if err := s.syncDetachedDerivedImport(ctx, dryRun, &report); err != nil {
			return DetachedMetadataSyncReport{}, err
		}
		if err := s.syncDetachedSubtitlesImport(ctx, dryRun, &report); err != nil {
			return DetachedMetadataSyncReport{}, err
		}
		if !dryRun && report.BackgroundClips.Copied > 0 {
			s.backgroundPreviewCache.invalidateAll()
		}
	case DetachedMetadataSyncExport:
		if err := s.syncDetachedDerivedExport(ctx, dryRun, &report); err != nil {
			return DetachedMetadataSyncReport{}, err
		}
		if err := s.syncDetachedSubtitlesExport(ctx, dryRun, &report); err != nil {
			return DetachedMetadataSyncReport{}, err
		}
	}

	return report, nil
}

type syncArtworkCandidate struct {
	itemID       string
	relativePath string
	sourceHash   string
	fileSize     int64
	root         libraryRoot
}

func (s *Store) syncDetachedArtworkImport(ctx context.Context, dryRun bool, report *DetachedMetadataSyncReport) error {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return err
	}
	defer rollback(tx)

	rows, err := tx.Query(ctx, `SELECT DISTINCT ON (im.source_hash)
		im.item_id, im.relative_path, im.source_hash, im.file_size,
		r.id, r.library_id, r.path, r.allowed_path, r.relative_path
		FROM item_images im
		JOIN items i ON i.id = im.item_id
		JOIN library_roots r ON r.id = im.root_id AND r.id = i.root_id AND r.library_id = i.library_id
		ORDER BY im.source_hash, im.item_id`)
	if err != nil {
		return fmt.Errorf("query artwork sync candidates: %w", err)
	}
	var candidates []syncArtworkCandidate
	for rows.Next() {
		var c syncArtworkCandidate
		if err := rows.Scan(&c.itemID, &c.relativePath, &c.sourceHash, &c.fileSize,
			&c.root.id, &c.root.libraryID, &c.root.path, &c.root.allowedPath, &c.root.relativePath); err != nil {
			rows.Close()
			return fmt.Errorf("scan artwork sync candidate: %w", err)
		}
		candidates = append(candidates, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}

	rootCache := make(map[string]*os.Root)
	defer func() {
		for _, r := range rootCache {
			_ = r.Close()
		}
	}()

	for _, c := range candidates {
		if err := ctx.Err(); err != nil {
			return err
		}
		report.Artwork.Scanned++
		if !validArtworkHash(c.sourceHash) || c.fileSize <= 0 || c.fileSize > maxLocalImageBytes {
			report.Artwork.Failed++
			report.addIssue(metadataBucketArtwork, c.itemID, "invalid_metadata")
			continue
		}
		if s.metadataStore.verifyArtwork(c.sourceHash, c.fileSize) {
			report.Artwork.Skipped++
			continue
		}
		rootFS, ok := rootCache[c.root.id]
		if !ok {
			var openErr error
			rootFS, openErr = s.openLibraryRoot(c.root)
			if openErr != nil {
				report.Artwork.Missing++
				continue
			}
			rootCache[c.root.id] = rootFS
		}
		rel := filepath.FromSlash(c.relativePath)
		parent, err := openRegisteredRoot(rootFS, filepath.Dir(rel))
		if err != nil {
			report.Artwork.Missing++
			continue
		}
		data, readErr := readVerifiedRegularFile(ctx, parent, filepath.Base(rel), c.fileSize, c.sourceHash)
		_ = parent.Close()
		if readErr != nil {
			if errors.Is(readErr, os.ErrNotExist) || errors.Is(readErr, ErrNotFound) {
				report.Artwork.Missing++
			} else {
				report.Artwork.Failed++
				report.addIssue(metadataBucketArtwork, c.itemID, syncIssueReason(readErr))
			}
			continue
		}
		if dryRun {
			report.Artwork.ToCopy++
			report.Artwork.Bytes += int64(len(data))
			continue
		}
		if err := s.metadataStore.PutArtwork(c.sourceHash, data); err != nil {
			report.Artwork.Failed++
			report.addIssue(metadataBucketArtwork, c.itemID, syncIssueReason(err))
			continue
		}
		report.Artwork.Copied++
		report.Artwork.Bytes += int64(len(data))
	}
	return nil
}

func (m *metadataStore) verifyArtwork(hash string, expectedSize int64) bool {
	if m == nil || !validArtworkHash(hash) || expectedSize <= 0 || expectedSize > maxLocalImageBytes {
		return false
	}
	shard, err := m.OpenSubdir(false, metadataBucketArtwork, hash[:2])
	if err != nil {
		return false
	}
	defer shard.Close()
	info, err := shard.Lstat(hash)
	if err != nil || !info.Mode().IsRegular() || info.Size() != expectedSize {
		return false
	}
	file, err := openScanFile(shard, hash)
	if err != nil {
		return false
	}
	defer file.Close()
	hasher := sha256.New()
	n, err := io.Copy(hasher, io.LimitReader(file, expectedSize+1))
	return err == nil && n == expectedSize && hex.EncodeToString(hasher.Sum(nil)) == hash
}

func readVerifiedRegularFile(ctx context.Context, dir *os.Root, name string, expectedSize int64, expectedSHA256 string) ([]byte, error) {
	before, err := dir.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !before.Mode().IsRegular() {
		return nil, ErrBackgroundClipConflict
	}
	if before.Size() != expectedSize {
		return nil, errSyncChecksumMismatch
	}
	file, err := openScanFile(dir, name)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !sameMediaSourceFile(before, opened) {
		return nil, ErrSourceChanged
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	data, err := io.ReadAll(io.LimitReader(file, expectedSize+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) != expectedSize {
		return nil, errSyncChecksumMismatch
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != expectedSHA256 {
		return nil, errSyncChecksumMismatch
	}
	return data, nil
}

var (
	errSyncChecksumMismatch    = errors.New("checksum mismatch")
	errSyncDestinationConflict = errors.New("destination conflict")
)

func syncIssueReason(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, errSyncChecksumMismatch):
		return "checksum_mismatch"
	case errors.Is(err, errSyncDestinationConflict):
		return "destination_conflict"
	case errors.Is(err, ErrSubtitleTargetNotWritable),
		errors.Is(err, os.ErrPermission),
		errors.Is(err, syscall.EROFS),
		errors.Is(err, syscall.EACCES),
		errors.Is(err, syscall.EPERM):
		return "target_not_writable"
	case errors.Is(err, ErrBackgroundClipConflict),
		errors.Is(err, ErrAudioWaveformStorageConflict),
		errors.Is(err, ErrSubtitleTimelineStorageConflict):
		return "storage_conflict"
	case errors.Is(err, ErrSourceChanged):
		return "source_changed"
	case errors.Is(err, ErrNotFound), errors.Is(err, os.ErrNotExist):
		return "source_missing"
	default:
		return "io_failed"
	}
}

type syncMediaItemCandidate struct {
	itemID       string
	relativePath string
	root         libraryRoot
}

func (s *Store) queryDerivedSyncItems(ctx context.Context) ([]syncMediaItemCandidate, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	defer rollback(tx)

	rows, err := tx.Query(ctx, `SELECT i.id, i.relative_path,
		r.id, r.library_id, r.path, r.allowed_path, r.relative_path
		FROM items i
		JOIN library_roots r ON r.id = i.root_id AND r.library_id = i.library_id
		WHERE NOT i.is_folder AND i.media IS NOT NULL AND i.type IN ('Movie', 'Episode')
		ORDER BY i.id`)
	if err != nil {
		return nil, fmt.Errorf("query derived artifact sync candidates: %w", err)
	}
	var items []syncMediaItemCandidate
	for rows.Next() {
		var c syncMediaItemCandidate
		if err := rows.Scan(&c.itemID, &c.relativePath,
			&c.root.id, &c.root.libraryID, &c.root.path, &c.root.allowedPath, &c.root.relativePath); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan derived artifact sync candidate: %w", err)
		}
		items = append(items, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return items, nil
}

type validatedDerivedArtifact struct {
	ownerBytes    []byte
	manifestBytes []byte
	generation    string
	payloadSize   int64
	payloadSHA256 string
}

func (a validatedDerivedArtifact) totalBytes() int64 {
	return int64(len(a.ownerBytes)) + int64(len(a.manifestBytes)) + a.payloadSize
}

func readRegularBytesBounded(dir *os.Root, name string, maxBytes int64) ([]byte, error) {
	before, err := dir.Lstat(name)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if !before.Mode().IsRegular() || before.Size() <= 0 || before.Size() > maxBytes {
		return nil, ErrBackgroundClipConflict
	}
	file, err := openScanFile(dir, name)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !sameMediaSourceFile(before, opened) {
		return nil, ErrSourceChanged
	}
	data, err := io.ReadAll(io.LimitReader(file, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) != opened.Size() {
		return nil, ErrSourceChanged
	}
	return data, nil
}

func verifyFileSHA256(ctx context.Context, dir *os.Root, name string, expectedSize int64, expectedSHA256 string, requireMP4Ftyp bool) error {
	before, err := dir.Lstat(name)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ErrNotFound
		}
		return err
	}
	if !before.Mode().IsRegular() || before.Size() != expectedSize {
		return errSyncChecksumMismatch
	}
	file, err := openScanFile(dir, name)
	if err != nil {
		return err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !sameMediaSourceFile(before, opened) {
		return ErrSourceChanged
	}
	hasher := sha256.New()
	var buf [32 * 1024]byte
	var total int64
	var header [12]byte
	headerLen := 0
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, readErr := file.Read(buf[:])
		if n > 0 {
			if headerLen < len(header) {
				copied := copy(header[headerLen:], buf[:n])
				headerLen += copied
			}
			_, _ = hasher.Write(buf[:n])
			total += int64(n)
			if total > expectedSize {
				return errSyncChecksumMismatch
			}
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return readErr
		}
	}
	if total != expectedSize {
		return errSyncChecksumMismatch
	}
	if requireMP4Ftyp && (headerLen < 8 || string(header[4:8]) != "ftyp") {
		return ErrBackgroundClipConflict
	}
	if hex.EncodeToString(hasher.Sum(nil)) != expectedSHA256 {
		return errSyncChecksumMismatch
	}
	return nil
}

func validateBackgroundClipDir(ctx context.Context, dir *os.Root, sourceName string) (validatedDerivedArtifact, error) {
	var owner backgroundClipOwner
	if _, err := readBackgroundClipJSON(dir, ".owner.json", &owner); err != nil {
		return validatedDerivedArtifact{}, err
	}
	if owner.Format != backgroundClipFormat || owner.SourceName != sourceName {
		return validatedDerivedArtifact{}, ErrBackgroundClipConflict
	}
	var manifest backgroundClipManifest
	if _, err := readBackgroundClipJSON(dir, "manifest.json", &manifest); err != nil {
		return validatedDerivedArtifact{}, err
	}
	if !validBackgroundClipManifest(manifest, sourceName) {
		return validatedDerivedArtifact{}, ErrBackgroundClipConflict
	}
	if err := verifyFileSHA256(ctx, dir, manifest.Generation, manifest.Size, manifest.SHA256, true); err != nil {
		return validatedDerivedArtifact{}, err
	}
	ownerBytes, err := readRegularBytesBounded(dir, ".owner.json", 16<<10)
	if err != nil {
		return validatedDerivedArtifact{}, err
	}
	manifestBytes, err := readRegularBytesBounded(dir, "manifest.json", 16<<10)
	if err != nil {
		return validatedDerivedArtifact{}, err
	}
	return validatedDerivedArtifact{
		ownerBytes:    ownerBytes,
		manifestBytes: manifestBytes,
		generation:    manifest.Generation,
		payloadSize:   manifest.Size,
		payloadSHA256: manifest.SHA256,
	}, nil
}

func validateAudioWaveformDir(ctx context.Context, dir *os.Root, sourceName string) (validatedDerivedArtifact, error) {
	var owner audioWaveformOwner
	if _, err := readAudioWaveformJSON(dir, ".owner.json", &owner); err != nil {
		return validatedDerivedArtifact{}, err
	}
	if owner.Format != audioWaveformFileFormat || owner.SourceName != sourceName {
		return validatedDerivedArtifact{}, ErrAudioWaveformStorageConflict
	}
	var manifest audioWaveformManifest
	if _, err := readAudioWaveformJSON(dir, "manifest.json", &manifest); err != nil {
		return validatedDerivedArtifact{}, err
	}
	if !validAudioWaveformManifest(manifest, sourceName) {
		return validatedDerivedArtifact{}, ErrAudioWaveformStorageConflict
	}
	file, _, decoded, err := readAudioWaveformPayloadDataInfo(ctx, dir, manifest.Generation, manifest.Summary.Bytes, manifest.SHA256)
	if err != nil {
		return validatedDerivedArtifact{}, err
	}
	_ = file.Close()
	if !sameAudioWaveformSummary(decoded.Summary(manifest.Summary.Bytes), manifest.Summary) {
		return validatedDerivedArtifact{}, ErrAudioWaveformStorageConflict
	}
	ownerBytes, err := readRegularBytesBounded(dir, ".owner.json", audioWaveformManifestBytes)
	if err != nil {
		return validatedDerivedArtifact{}, err
	}
	manifestBytes, err := readRegularBytesBounded(dir, "manifest.json", audioWaveformManifestBytes)
	if err != nil {
		return validatedDerivedArtifact{}, err
	}
	return validatedDerivedArtifact{
		ownerBytes:    ownerBytes,
		manifestBytes: manifestBytes,
		generation:    manifest.Generation,
		payloadSize:   manifest.Summary.Bytes,
		payloadSHA256: manifest.SHA256,
	}, nil
}

func validateSubtitleTimelineDir(ctx context.Context, dir *os.Root, sourceName string) (validatedDerivedArtifact, error) {
	var owner subtitleTimelineOwner
	if _, err := readSubtitleTimelineJSON(dir, ".owner.json", &owner); err != nil {
		return validatedDerivedArtifact{}, err
	}
	if owner.Format != subtitleTimelineFileFormat || owner.SourceName != sourceName {
		return validatedDerivedArtifact{}, ErrSubtitleTimelineStorageConflict
	}
	var manifest subtitleTimelineManifest
	if _, err := readSubtitleTimelineJSON(dir, "manifest.json", &manifest); err != nil {
		return validatedDerivedArtifact{}, err
	}
	if !validSubtitleTimelineManifest(manifest, sourceName) {
		return validatedDerivedArtifact{}, ErrSubtitleTimelineStorageConflict
	}
	file, _, decoded, err := readSubtitleTimelinePayloadData(ctx, dir, manifest.Generation, manifest.Summary.Bytes, manifest.SHA256)
	if err != nil {
		return validatedDerivedArtifact{}, err
	}
	_ = file.Close()
	if !sameSubtitleTimelineSummary(decoded.Summary(manifest.Summary.Bytes), manifest.Summary) {
		return validatedDerivedArtifact{}, ErrSubtitleTimelineStorageConflict
	}
	ownerBytes, err := readRegularBytesBounded(dir, ".owner.json", subtitleTimelineManifestBytes)
	if err != nil {
		return validatedDerivedArtifact{}, err
	}
	manifestBytes, err := readRegularBytesBounded(dir, "manifest.json", subtitleTimelineManifestBytes)
	if err != nil {
		return validatedDerivedArtifact{}, err
	}
	return validatedDerivedArtifact{
		ownerBytes:    ownerBytes,
		manifestBytes: manifestBytes,
		generation:    manifest.Generation,
		payloadSize:   manifest.Summary.Bytes,
		payloadSHA256: manifest.SHA256,
	}, nil
}

func writeBytesAtomicallyNoReplace(dir *os.Root, targetName string, data []byte) error {
	var nonce [12]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return err
	}
	tempName := ".goby-sync-" + hex.EncodeToString(nonce[:]) + ".tmp"
	file, err := dir.OpenFile(tempName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, writeErr := file.Write(data)
	syncErr := file.Sync()
	closeErr := file.Close()
	if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
		_ = dir.Remove(tempName)
		return err
	}
	if err := backgroundClipRenameNoReplace(dir, tempName, targetName); err != nil {
		_ = dir.Remove(tempName)
		return err
	}
	return nil
}

func copyVerifiedStreamAtomicallyNoReplace(ctx context.Context, srcDir *os.Root, srcName string, dstDir *os.Root, dstName string, expectedSize int64, expectedSHA256 string) error {
	srcFile, err := openScanFile(srcDir, srcName)
	if err != nil {
		return err
	}
	defer srcFile.Close()

	var nonce [12]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return err
	}
	tempName := ".goby-sync-" + hex.EncodeToString(nonce[:]) + ".tmp"
	dstFile, err := dstDir.OpenFile(tempName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	hasher := sha256.New()
	var buf [64 * 1024]byte
	var written int64
	for {
		if err := ctx.Err(); err != nil {
			_ = dstFile.Close()
			_ = dstDir.Remove(tempName)
			return err
		}
		n, readErr := srcFile.Read(buf[:])
		if n > 0 {
			if written+int64(n) > expectedSize {
				_ = dstFile.Close()
				_ = dstDir.Remove(tempName)
				return errSyncChecksumMismatch
			}
			w, writeErr := dstFile.Write(buf[:n])
			if writeErr != nil || w != n {
				_ = dstFile.Close()
				_ = dstDir.Remove(tempName)
				if writeErr == nil {
					writeErr = io.ErrShortWrite
				}
				return writeErr
			}
			_, _ = hasher.Write(buf[:n])
			written += int64(n)
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			_ = dstFile.Close()
			_ = dstDir.Remove(tempName)
			return readErr
		}
	}
	syncErr := dstFile.Sync()
	closeErr := dstFile.Close()
	if err := errors.Join(syncErr, closeErr); err != nil {
		_ = dstDir.Remove(tempName)
		return err
	}
	if written != expectedSize || hex.EncodeToString(hasher.Sum(nil)) != expectedSHA256 {
		_ = dstDir.Remove(tempName)
		return errSyncChecksumMismatch
	}
	if err := backgroundClipRenameNoReplace(dstDir, tempName, dstName); err != nil {
		_ = dstDir.Remove(tempName)
		return err
	}
	return nil
}

func directoryIsEmptyExceptLock(dir *os.Root) (bool, error) {
	f, err := dir.Open(".")
	if err != nil {
		return false, err
	}
	defer f.Close()
	names, err := f.Readdirnames(16)
	if err != nil && !errors.Is(err, io.EOF) {
		return false, err
	}
	for _, name := range names {
		if name == ".generation.lock" {
			continue
		}
		return false, nil
	}
	return true, nil
}

func publishDerivedArtifactCopy(ctx context.Context, srcDir, dstDir *os.Root, sourceName string, src validatedDerivedArtifact,
	validateDst func(context.Context, *os.Root, string) (validatedDerivedArtifact, error)) (skipped bool, err error) {
	unlock, err := lockBackgroundClipDirectory(dstDir)
	if err != nil {
		return false, err
	}
	defer func() { _ = unlock() }()

	if existing, dstErr := validateDst(ctx, dstDir, sourceName); dstErr == nil {
		if existing.generation == src.generation && existing.payloadSHA256 == src.payloadSHA256 {
			return true, nil
		}
		return false, errSyncDestinationConflict
	} else if !errors.Is(dstErr, ErrNotFound) {
		return false, errSyncDestinationConflict
	}

	empty, err := directoryIsEmptyExceptLock(dstDir)
	if err != nil {
		return false, err
	}
	if !empty {
		return false, errSyncDestinationConflict
	}

	// Write .owner.json and generation payload before manifest.json so readers
	// never observe a manifest referencing an absent generation.
	if err := writeBytesAtomicallyNoReplace(dstDir, ".owner.json", src.ownerBytes); err != nil {
		return false, err
	}
	if err := copyVerifiedStreamAtomicallyNoReplace(ctx, srcDir, src.generation, dstDir, src.generation, src.payloadSize, src.payloadSHA256); err != nil {
		return false, err
	}
	if err := writeBytesAtomicallyNoReplace(dstDir, "manifest.json", src.manifestBytes); err != nil {
		return false, err
	}
	if err := syncBackgroundClipDirectory(dstDir); err != nil {
		return false, err
	}
	return false, nil
}

type derivedSyncSpec struct {
	bucket      string
	summary     *DetachedMetadataSyncBucketSummary
	openSource  func(parent *os.Root, sourceName string, create bool) (*os.Root, error)
	validateDir func(ctx context.Context, dir *os.Root, sourceName string) (validatedDerivedArtifact, error)
}

func (s *Store) syncDetachedDerivedImport(ctx context.Context, dryRun bool, report *DetachedMetadataSyncReport) error {
	items, err := s.queryDerivedSyncItems(ctx)
	if err != nil {
		return err
	}
	rootCache := make(map[string]*os.Root)
	defer func() {
		for _, r := range rootCache {
			_ = r.Close()
		}
	}()

	specs := []derivedSyncSpec{
		{metadataBucketBackgroundClips, &report.BackgroundClips, openBackgroundClipDirectory, validateBackgroundClipDir},
		{metadataBucketAudioWaveforms, &report.AudioWaveforms, openAudioWaveformDirectory, validateAudioWaveformDir},
		{metadataBucketSubtitleTimelines, &report.SubtitleTimelines, openSubtitleTimelineDirectory, validateSubtitleTimelineDir},
	}

	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return err
		}
		rel := filepath.FromSlash(item.relativePath)
		sourceName := filepath.Base(rel)

		rootFS, ok := rootCache[item.root.id]
		if !ok {
			var openErr error
			rootFS, openErr = s.openLibraryRoot(item.root)
			if openErr == nil {
				rootCache[item.root.id] = rootFS
			}
		}
		var parent *os.Root
		if rootFS != nil {
			parent, _ = openRegisteredRoot(rootFS, filepath.Dir(rel))
		}

		for _, spec := range specs {
			spec.summary.Scanned++
			if parent == nil {
				spec.summary.Missing++
				continue
			}
			srcDir, err := spec.openSource(parent, sourceName, false)
			if err != nil {
				if errors.Is(err, ErrNotFound) {
					spec.summary.Missing++
				} else {
					spec.summary.Failed++
					report.addIssue(spec.bucket, item.itemID, syncIssueReason(err))
				}
				continue
			}
			srcArtifact, valErr := spec.validateDir(ctx, srcDir, sourceName)
			if valErr != nil {
				_ = srcDir.Close()
				if errors.Is(valErr, ErrNotFound) {
					spec.summary.Missing++
				} else {
					spec.summary.Failed++
					report.addIssue(spec.bucket, item.itemID, syncIssueReason(valErr))
				}
				continue
			}

			// Check destination before mutating anything.
			if dstCheck, openErr := s.metadataStore.OpenItemBucket(spec.bucket, item.itemID, false); openErr == nil {
				existing, dstValErr := spec.validateDir(ctx, dstCheck, sourceName)
				empty, emptyErr := directoryIsEmptyExceptLock(dstCheck)
				_ = dstCheck.Close()
				if dstValErr == nil {
					if existing.generation == srcArtifact.generation && existing.payloadSHA256 == srcArtifact.payloadSHA256 {
						_ = srcDir.Close()
						spec.summary.Skipped++
						continue
					}
					_ = srcDir.Close()
					spec.summary.Failed++
					report.addIssue(spec.bucket, item.itemID, "destination_conflict")
					continue
				}
				if !errors.Is(dstValErr, ErrNotFound) || emptyErr != nil || !empty {
					_ = srcDir.Close()
					spec.summary.Failed++
					report.addIssue(spec.bucket, item.itemID, "destination_conflict")
					continue
				}
			}

			if dryRun {
				_ = srcDir.Close()
				spec.summary.ToCopy++
				spec.summary.Bytes += srcArtifact.totalBytes()
				continue
			}

			dstDir, err := s.metadataStore.OpenItemBucket(spec.bucket, item.itemID, true)
			if err != nil {
				_ = srcDir.Close()
				spec.summary.Failed++
				report.addIssue(spec.bucket, item.itemID, syncIssueReason(err))
				continue
			}
			skipped, copyErr := publishDerivedArtifactCopy(ctx, srcDir, dstDir, sourceName, srcArtifact, spec.validateDir)
			_ = dstDir.Close()
			_ = srcDir.Close()
			if copyErr != nil {
				spec.summary.Failed++
				report.addIssue(spec.bucket, item.itemID, syncIssueReason(copyErr))
				continue
			}
			if skipped {
				spec.summary.Skipped++
			} else {
				spec.summary.Copied++
				spec.summary.Bytes += srcArtifact.totalBytes()
			}
		}

		if parent != nil {
			_ = parent.Close()
		}
	}
	return nil
}

func (s *Store) syncDetachedDerivedExport(ctx context.Context, dryRun bool, report *DetachedMetadataSyncReport) error {
	items, err := s.queryDerivedSyncItems(ctx)
	if err != nil {
		return err
	}
	rootCache := make(map[string]*os.Root)
	defer func() {
		for _, r := range rootCache {
			_ = r.Close()
		}
	}()

	specs := []derivedSyncSpec{
		{metadataBucketBackgroundClips, &report.BackgroundClips, openBackgroundClipDirectory, validateBackgroundClipDir},
		{metadataBucketAudioWaveforms, &report.AudioWaveforms, openAudioWaveformDirectory, validateAudioWaveformDir},
		{metadataBucketSubtitleTimelines, &report.SubtitleTimelines, openSubtitleTimelineDirectory, validateSubtitleTimelineDir},
	}

	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return err
		}
		rel := filepath.FromSlash(item.relativePath)
		sourceName := filepath.Base(rel)

		rootFS, ok := rootCache[item.root.id]
		if !ok {
			var openErr error
			rootFS, openErr = s.openLibraryRoot(item.root)
			if openErr == nil {
				rootCache[item.root.id] = rootFS
			}
		}
		var parent *os.Root
		if rootFS != nil {
			parent, _ = openRegisteredRoot(rootFS, filepath.Dir(rel))
		}

		for _, spec := range specs {
			spec.summary.Scanned++
			srcDir, err := s.metadataStore.OpenItemBucket(spec.bucket, item.itemID, false)
			if err != nil {
				if errors.Is(err, ErrNotFound) {
					spec.summary.Missing++
				} else {
					spec.summary.Failed++
					report.addIssue(spec.bucket, item.itemID, syncIssueReason(err))
				}
				continue
			}
			srcArtifact, valErr := spec.validateDir(ctx, srcDir, sourceName)
			if valErr != nil {
				_ = srcDir.Close()
				if errors.Is(valErr, ErrNotFound) {
					spec.summary.Missing++
				} else {
					spec.summary.Failed++
					report.addIssue(spec.bucket, item.itemID, syncIssueReason(valErr))
				}
				continue
			}

			if parent == nil {
				_ = srcDir.Close()
				spec.summary.Failed++
				report.addIssue(spec.bucket, item.itemID, "source_unavailable")
				continue
			}

			// Check NAS destination before writing.
			if dstCheck, openErr := spec.openSource(parent, sourceName, false); openErr == nil {
				existing, dstValErr := spec.validateDir(ctx, dstCheck, sourceName)
				empty, emptyErr := directoryIsEmptyExceptLock(dstCheck)
				_ = dstCheck.Close()
				if dstValErr == nil {
					if existing.generation == srcArtifact.generation && existing.payloadSHA256 == srcArtifact.payloadSHA256 {
						_ = srcDir.Close()
						spec.summary.Skipped++
						continue
					}
					_ = srcDir.Close()
					spec.summary.Failed++
					report.addIssue(spec.bucket, item.itemID, "destination_conflict")
					continue
				}
				if !errors.Is(dstValErr, ErrNotFound) || emptyErr != nil || !empty {
					_ = srcDir.Close()
					spec.summary.Failed++
					report.addIssue(spec.bucket, item.itemID, "destination_conflict")
					continue
				}
			}

			if dryRun {
				_ = srcDir.Close()
				spec.summary.ToCopy++
				spec.summary.Bytes += srcArtifact.totalBytes()
				continue
			}

			dstDir, err := spec.openSource(parent, sourceName, true)
			if err != nil {
				_ = srcDir.Close()
				spec.summary.Failed++
				report.addIssue(spec.bucket, item.itemID, syncIssueReason(err))
				continue
			}
			skipped, copyErr := publishDerivedArtifactCopy(ctx, srcDir, dstDir, sourceName, srcArtifact, spec.validateDir)
			_ = dstDir.Close()
			_ = srcDir.Close()
			if copyErr != nil {
				spec.summary.Failed++
				report.addIssue(spec.bucket, item.itemID, syncIssueReason(copyErr))
				continue
			}
			if skipped {
				spec.summary.Skipped++
			} else {
				spec.summary.Copied++
				spec.summary.Bytes += srcArtifact.totalBytes()
			}
		}

		if parent != nil {
			_ = parent.Close()
		}
	}
	return nil
}

type syncSubtitleCandidate struct {
	itemID       string
	libraryID    string
	parentID     string
	streamIndex  int
	detached     bool
	relativePath string
	sourceHash   string
	fileSize     int64
	codec        string
	root         libraryRoot
}

func (s *Store) syncDetachedSubtitlesImport(ctx context.Context, dryRun bool, report *DetachedMetadataSyncReport) error {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return err
	}
	defer rollback(tx)

	rows, err := tx.Query(ctx, `SELECT s.item_id, i.library_id, COALESCE(i.parent_id, ''),
		s.stream_index, s.detached, s.relative_path, s.source_hash, s.file_size, s.codec,
		r.id, r.library_id, r.path, r.allowed_path, r.relative_path
		FROM item_subtitles s
		JOIN item_subtitle_provider_sources ps ON ps.item_id = s.item_id AND ps.stream_index = s.stream_index
		JOIN items i ON i.id = s.item_id AND i.root_id = s.root_id
		JOIN library_roots r ON r.id = s.root_id AND r.library_id = i.library_id
		WHERE s.active
		ORDER BY s.item_id, s.stream_index`)
	if err != nil {
		return fmt.Errorf("query provider subtitle sync candidates: %w", err)
	}
	var candidates []syncSubtitleCandidate
	for rows.Next() {
		var c syncSubtitleCandidate
		if err := rows.Scan(&c.itemID, &c.libraryID, &c.parentID,
			&c.streamIndex, &c.detached, &c.relativePath, &c.sourceHash, &c.fileSize, &c.codec,
			&c.root.id, &c.root.libraryID, &c.root.path, &c.root.allowedPath, &c.root.relativePath); err != nil {
			rows.Close()
			return fmt.Errorf("scan provider subtitle sync candidate: %w", err)
		}
		candidates = append(candidates, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}

	rootCache := make(map[string]*os.Root)
	defer func() {
		for _, r := range rootCache {
			_ = r.Close()
		}
	}()

	for _, c := range candidates {
		if err := ctx.Err(); err != nil {
			return err
		}
		report.Subtitles.Scanned++
		filename := filepath.Base(filepath.FromSlash(c.relativePath))
		if !safeSubtitleFilename(filename) || c.fileSize <= 0 || c.fileSize > subtitle.MaxInputBytes || !validArtworkHash(c.sourceHash) {
			report.Subtitles.Failed++
			report.addIssue(metadataBucketSubtitles, c.itemID, "invalid_metadata")
			continue
		}

		// Already detached: verify local file matches and skip without touching NAS.
		if c.detached {
			dir, err := s.metadataStore.OpenItemBucket(metadataBucketSubtitles, c.itemID, false)
			if err != nil {
				report.Subtitles.Missing++
				continue
			}
			_, readErr := readVerifiedRegularFile(ctx, dir, filename, c.fileSize, c.sourceHash)
			_ = dir.Close()
			if readErr == nil {
				report.Subtitles.Skipped++
			} else {
				report.Subtitles.Failed++
				report.addIssue(metadataBucketSubtitles, c.itemID, syncIssueReason(readErr))
			}
			continue
		}

		rootFS, ok := rootCache[c.root.id]
		if !ok {
			var openErr error
			rootFS, openErr = s.openLibraryRoot(c.root)
			if openErr != nil {
				report.Subtitles.Missing++
				continue
			}
			rootCache[c.root.id] = rootFS
		}
		rel := filepath.FromSlash(c.relativePath)
		parent, err := openRegisteredRoot(rootFS, filepath.Dir(rel))
		if err != nil {
			report.Subtitles.Missing++
			continue
		}
		data, readErr := readVerifiedRegularFile(ctx, parent, filename, c.fileSize, c.sourceHash)
		_ = parent.Close()
		if readErr != nil {
			if errors.Is(readErr, os.ErrNotExist) || errors.Is(readErr, ErrNotFound) {
				report.Subtitles.Missing++
			} else {
				report.Subtitles.Failed++
				report.addIssue(metadataBucketSubtitles, c.itemID, syncIssueReason(readErr))
			}
			continue
		}
		if _, parseErr := subtitle.Parse(data, subtitle.Format(c.codec)); parseErr != nil {
			report.Subtitles.Failed++
			report.addIssue(metadataBucketSubtitles, c.itemID, "invalid_subtitle")
			continue
		}

		// Check if destination already has a conflicting file.
		if existingDir, openErr := s.metadataStore.OpenItemBucket(metadataBucketSubtitles, c.itemID, false); openErr == nil {
			_, existingErr := readVerifiedRegularFile(ctx, existingDir, filename, c.fileSize, c.sourceHash)
			_, statErr := existingDir.Lstat(filename)
			_ = existingDir.Close()
			if statErr == nil && existingErr != nil {
				report.Subtitles.Failed++
				report.addIssue(metadataBucketSubtitles, c.itemID, "destination_conflict")
				continue
			}
		}

		if dryRun {
			report.Subtitles.ToCopy++
			report.Subtitles.Bytes += int64(len(data))
			continue
		}

		dstDir, err := s.metadataStore.OpenItemBucket(metadataBucketSubtitles, c.itemID, true)
		if err != nil {
			report.Subtitles.Failed++
			report.addIssue(metadataBucketSubtitles, c.itemID, syncIssueReason(err))
			continue
		}
		info, created, stageErr := stageAndLinkSubtitleFile(ctx, dstDir, filename, data, c.sourceHash)
		if stageErr != nil {
			_ = dstDir.Close()
			report.Subtitles.Failed++
			report.addIssue(metadataBucketSubtitles, c.itemID, syncIssueReason(stageErr))
			continue
		}

		if err := s.switchSubtitleDetachedTx(ctx, c, true, info); err != nil {
			if created {
				_ = dstDir.Remove(filename)
			}
			_ = dstDir.Close()
			report.Subtitles.Failed++
			report.addIssue(metadataBucketSubtitles, c.itemID, syncIssueReason(err))
			continue
		}
		_ = dstDir.Close()
		report.Subtitles.Copied++
		report.Subtitles.Bytes += int64(len(data))
	}
	return nil
}

func (s *Store) syncDetachedSubtitlesExport(ctx context.Context, dryRun bool, report *DetachedMetadataSyncReport) error {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return err
	}
	defer rollback(tx)

	rows, err := tx.Query(ctx, `SELECT s.item_id, i.library_id, COALESCE(i.parent_id, ''),
		s.stream_index, s.detached, s.relative_path, s.source_hash, s.file_size, s.codec,
		r.id, r.library_id, r.path, r.allowed_path, r.relative_path
		FROM item_subtitles s
		JOIN items i ON i.id = s.item_id AND i.root_id = s.root_id
		JOIN library_roots r ON r.id = s.root_id AND r.library_id = i.library_id
		WHERE s.active AND (s.detached OR EXISTS(
			SELECT 1 FROM item_subtitle_provider_sources ps
			WHERE ps.item_id = s.item_id AND ps.stream_index = s.stream_index
		))
		ORDER BY s.item_id, s.stream_index`)
	if err != nil {
		return fmt.Errorf("query detached subtitle export candidates: %w", err)
	}
	var candidates []syncSubtitleCandidate
	for rows.Next() {
		var c syncSubtitleCandidate
		if err := rows.Scan(&c.itemID, &c.libraryID, &c.parentID,
			&c.streamIndex, &c.detached, &c.relativePath, &c.sourceHash, &c.fileSize, &c.codec,
			&c.root.id, &c.root.libraryID, &c.root.path, &c.root.allowedPath, &c.root.relativePath); err != nil {
			rows.Close()
			return fmt.Errorf("scan detached subtitle export candidate: %w", err)
		}
		candidates = append(candidates, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}

	rootCache := make(map[string]*os.Root)
	defer func() {
		for _, r := range rootCache {
			_ = r.Close()
		}
	}()

	for _, c := range candidates {
		if err := ctx.Err(); err != nil {
			return err
		}
		filename := filepath.Base(filepath.FromSlash(c.relativePath))
		if !safeSubtitleFilename(filename) || c.fileSize <= 0 || c.fileSize > subtitle.MaxInputBytes || !validArtworkHash(c.sourceHash) {
			if c.detached {
				report.Subtitles.Scanned++
				report.Subtitles.Failed++
				report.addIssue(metadataBucketSubtitles, c.itemID, "invalid_metadata")
			}
			continue
		}

		srcDir, openErr := s.metadataStore.OpenItemBucket(metadataBucketSubtitles, c.itemID, false)
		if openErr != nil {
			if c.detached {
				report.Subtitles.Scanned++
				report.Subtitles.Missing++
			}
			continue
		}
		data, readErr := readVerifiedRegularFile(ctx, srcDir, filename, c.fileSize, c.sourceHash)
		_ = srcDir.Close()
		if readErr != nil {
			if !c.detached && (errors.Is(readErr, os.ErrNotExist) || errors.Is(readErr, ErrNotFound)) {
				// Ordinary non-detached provider subtitle never stored in GOBY_METADATA_DIR.
				continue
			}
			report.Subtitles.Scanned++
			if errors.Is(readErr, os.ErrNotExist) || errors.Is(readErr, ErrNotFound) {
				report.Subtitles.Missing++
			} else {
				report.Subtitles.Failed++
				report.addIssue(metadataBucketSubtitles, c.itemID, syncIssueReason(readErr))
			}
			continue
		}
		if _, parseErr := subtitle.Parse(data, subtitle.Format(c.codec)); parseErr != nil {
			report.Subtitles.Scanned++
			report.Subtitles.Failed++
			report.addIssue(metadataBucketSubtitles, c.itemID, "invalid_subtitle")
			continue
		}

		report.Subtitles.Scanned++
		rootFS, ok := rootCache[c.root.id]
		if !ok {
			var err error
			rootFS, err = s.openLibraryRoot(c.root)
			if err == nil {
				rootCache[c.root.id] = rootFS
			}
		}
		if rootFS == nil {
			report.Subtitles.Failed++
			report.addIssue(metadataBucketSubtitles, c.itemID, "source_unavailable")
			continue
		}
		rel := filepath.FromSlash(c.relativePath)
		parent, err := openRegisteredRoot(rootFS, filepath.Dir(rel))
		if err != nil {
			report.Subtitles.Failed++
			report.addIssue(metadataBucketSubtitles, c.itemID, "source_unavailable")
			continue
		}

		existingInfo, statErr := parent.Lstat(filename)
		if statErr == nil {
			_, verifyErr := readVerifiedRegularFile(ctx, parent, filename, c.fileSize, c.sourceHash)
			if verifyErr != nil {
				_ = parent.Close()
				report.Subtitles.Failed++
				report.addIssue(metadataBucketSubtitles, c.itemID, "destination_conflict")
				continue
			}
			// Identical file already present on NAS.
			if !dryRun && c.detached {
				if err := s.switchSubtitleDetachedTx(ctx, c, false, existingInfo); err != nil {
					_ = parent.Close()
					report.Subtitles.Failed++
					report.addIssue(metadataBucketSubtitles, c.itemID, syncIssueReason(err))
					continue
				}
			}
			_ = parent.Close()
			report.Subtitles.Skipped++
			continue
		} else if !errors.Is(statErr, os.ErrNotExist) {
			_ = parent.Close()
			report.Subtitles.Failed++
			report.addIssue(metadataBucketSubtitles, c.itemID, syncIssueReason(statErr))
			continue
		}

		if dryRun {
			_ = parent.Close()
			report.Subtitles.ToCopy++
			report.Subtitles.Bytes += int64(len(data))
			continue
		}

		info, created, stageErr := stageAndLinkSubtitleFile(ctx, parent, filename, data, c.sourceHash)
		if stageErr != nil {
			_ = parent.Close()
			report.Subtitles.Failed++
			report.addIssue(metadataBucketSubtitles, c.itemID, syncIssueReason(stageErr))
			continue
		}
		if c.detached {
			if err := s.switchSubtitleDetachedTx(ctx, c, false, info); err != nil {
				if created {
					_ = parent.Remove(filename)
				}
				_ = parent.Close()
				report.Subtitles.Failed++
				report.addIssue(metadataBucketSubtitles, c.itemID, syncIssueReason(err))
				continue
			}
		}
		_ = parent.Close()
		report.Subtitles.Copied++
		report.Subtitles.Bytes += int64(len(data))
	}
	return nil
}

func stageAndLinkSubtitleFile(ctx context.Context, dir *os.Root, filename string, data []byte, expectedSHA256 string) (os.FileInfo, bool, error) {
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, false, err
	}
	stageName := ".goby-sync-subtitle-" + hex.EncodeToString(nonce[:]) + ".tmp"
	staged, err := dir.OpenFile(stageName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, false, fmt.Errorf("%w: %w", ErrSubtitleTargetNotWritable, err)
	}
	written, writeErr := io.Copy(staged, bytes.NewReader(data))
	syncErr := staged.Sync()
	closeErr := staged.Close()
	if err := errors.Join(writeErr, syncErr, closeErr); err != nil || written != int64(len(data)) {
		_ = dir.Remove(stageName)
		return nil, false, err
	}
	created := false
	if err := dir.Link(stageName, filename); err == nil {
		created = true
		_ = dir.Remove(stageName)
	} else if errors.Is(err, os.ErrExist) {
		_ = dir.Remove(stageName)
		if _, verifyErr := readVerifiedRegularFile(ctx, dir, filename, int64(len(data)), expectedSHA256); verifyErr != nil {
			return nil, false, errSyncDestinationConflict
		}
	} else {
		_ = dir.Remove(stageName)
		return nil, false, fmt.Errorf("%w: %w", ErrSubtitleTargetNotWritable, err)
	}
	_ = syncBackgroundClipDirectory(dir)
	info, err := dir.Lstat(filename)
	if err != nil || !info.Mode().IsRegular() || info.Size() != int64(len(data)) {
		if created {
			_ = dir.Remove(filename)
		}
		return nil, false, ErrUnavailable
	}
	return info, created, nil
}

func (s *Store) switchSubtitleDetachedTx(ctx context.Context, c syncSubtitleCandidate, targetDetached bool, info os.FileInfo) error {
	protected := context.WithoutCancel(ctx)
	tx, err := s.beginOwnedTx(protected)
	if err != nil {
		return err
	}
	defer rollback(tx)

	var active, detached bool
	var sourceHash string
	err = tx.QueryRow(protected, `SELECT active, detached, source_hash FROM item_subtitles
		WHERE item_id = $1 AND stream_index = $2 FOR UPDATE`, c.itemID, c.streamIndex).
		Scan(&active, &detached, &sourceHash)
	if errors.Is(err, pgx.ErrNoRows) || !active || sourceHash != c.sourceHash {
		return ErrSourceChanged
	}
	if err != nil {
		return err
	}
	if detached == targetDetached {
		return tx.Commit(protected)
	}
	if _, err := tx.Exec(protected, `UPDATE item_subtitles
		SET detached = $3, file_identity = $4, file_size = $5, modified_at = $6, change_time_ns = $7
		WHERE item_id = $1 AND stream_index = $2`,
		c.itemID, c.streamIndex, targetDetached,
		fileIdentity(info), info.Size(), catalogModifiedTime(info), media.FileChangeTime(info)); err != nil {
		return err
	}
	if err := recordCatalogChanges(tx, CatalogChange{
		Kind:      CatalogUpdated,
		ItemID:    c.itemID,
		LibraryID: c.libraryID,
		ParentID:  c.parentID,
	}); err != nil {
		return err
	}
	return tx.Commit(protected)
}

type detachedMetadataCanonicalFile struct {
	relPath string // slash-separated path relative to GOBY_METADATA_DIR, e.g. artwork/ab/ab...
	bucket  string
	shard   string
	key     string
	name    string
	size    int64
	modTime time.Time
}

func (m *metadataStore) walkCanonicalFiles(ctx context.Context, visit func(detachedMetadataCanonicalFile) error) error {
	if m == nil {
		return ErrUnavailable
	}
	if err := m.walkArtworkFiles(ctx, visit); err != nil {
		return err
	}
	for _, bucket := range []string{
		metadataBucketAudioWaveforms,
		metadataBucketBackgroundClips,
		metadataBucketSubtitleTimelines,
		metadataBucketSubtitles,
	} {
		if err := m.walkItemBucketFiles(ctx, bucket, visit); err != nil {
			return err
		}
	}
	return nil
}

func readSortedDirNames(dir *os.Root) ([]string, error) {
	f, err := dir.Open(".")
	if err != nil {
		return nil, err
	}
	defer f.Close()
	names, err := f.Readdirnames(-1)
	if err != nil {
		return nil, err
	}
	sort.Strings(names)
	return names, nil
}

func (m *metadataStore) walkArtworkFiles(ctx context.Context, visit func(detachedMetadataCanonicalFile) error) error {
	bucketRoot, err := m.OpenSubdir(false, metadataBucketArtwork)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		return err
	}
	defer bucketRoot.Close()

	shards, err := readSortedDirNames(bucketRoot)
	if err != nil {
		return err
	}
	for _, shard := range shards {
		if err := ctx.Err(); err != nil {
			return err
		}
		if len(shard) != 2 || !backgroundClipHex(shard, 2) {
			continue
		}
		shardRoot, err := openRegisteredRoot(bucketRoot, shard)
		if err != nil {
			continue
		}
		names, readErr := readSortedDirNames(shardRoot)
		if readErr != nil {
			_ = shardRoot.Close()
			return readErr
		}
		for _, name := range names {
			if err := ctx.Err(); err != nil {
				_ = shardRoot.Close()
				return err
			}
			if !validArtworkHash(name) || name[:2] != shard {
				continue
			}
			info, err := shardRoot.Lstat(name)
			if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxLocalImageBytes {
				continue
			}
			rel := metadataBucketArtwork + "/" + shard + "/" + name
			if err := visit(detachedMetadataCanonicalFile{
				relPath: rel,
				bucket:  metadataBucketArtwork,
				shard:   shard,
				key:     name,
				name:    name,
				size:    info.Size(),
				modTime: info.ModTime().UTC(),
			}); err != nil {
				_ = shardRoot.Close()
				return err
			}
		}
		_ = shardRoot.Close()
	}
	return nil
}

func (m *metadataStore) walkItemBucketFiles(ctx context.Context, bucket string, visit func(detachedMetadataCanonicalFile) error) error {
	bucketRoot, err := m.OpenSubdir(false, bucket)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		return err
	}
	defer bucketRoot.Close()

	shards, err := readSortedDirNames(bucketRoot)
	if err != nil {
		return err
	}
	for _, shard := range shards {
		if err := ctx.Err(); err != nil {
			return err
		}
		if len(shard) != 2 || strings.ContainsAny(shard, "/\\\x00") || shard == ".." {
			continue
		}
		shardRoot, err := openRegisteredRoot(bucketRoot, shard)
		if err != nil {
			continue
		}
		itemIDs, readErr := readSortedDirNames(shardRoot)
		if readErr != nil {
			_ = shardRoot.Close()
			return readErr
		}
		for _, itemID := range itemIDs {
			if err := ctx.Err(); err != nil {
				_ = shardRoot.Close()
				return err
			}
			if !validMetadataBucketKey(itemID) || itemID[:2] != shard {
				continue
			}
			itemRoot, err := openRegisteredRoot(shardRoot, itemID)
			if err != nil {
				continue
			}
			files, readErr := readSortedDirNames(itemRoot)
			if readErr != nil {
				_ = itemRoot.Close()
				_ = shardRoot.Close()
				return readErr
			}
			for _, name := range files {
				if err := ctx.Err(); err != nil {
					_ = itemRoot.Close()
					_ = shardRoot.Close()
					return err
				}
				rel := bucket + "/" + shard + "/" + itemID + "/" + name
				_, _, _, _, maxBytes, ok := validateDetachedMetadataArchiveRelPath(rel)
				if !ok {
					continue
				}
				info, err := itemRoot.Lstat(name)
				if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxBytes {
					continue
				}
				if err := visit(detachedMetadataCanonicalFile{
					relPath: rel,
					bucket:  bucket,
					shard:   shard,
					key:     itemID,
					name:    name,
					size:    info.Size(),
					modTime: info.ModTime().UTC(),
				}); err != nil {
					_ = itemRoot.Close()
					_ = shardRoot.Close()
					return err
				}
			}
			_ = itemRoot.Close()
		}
		_ = shardRoot.Close()
	}
	return nil
}
