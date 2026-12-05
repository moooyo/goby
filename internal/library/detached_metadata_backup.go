package library

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/subtitle"
)

const (
	detachedMetadataBackupFormat   = "goby-detached-metadata-backup-v1"
	maxDetachedBackupEntries       = 250000
	maxDetachedBackupManifestBytes = 64 << 20
	maxDetachedBackupTotalBytes    = 64 << 30
)

// ErrDetachedMetadataArchiveInvalid reports a malformed, unsafe, or checksum-
// mismatched detached metadata backup archive.
var ErrDetachedMetadataArchiveInvalid = errors.New("detached metadata backup archive is invalid")

// DetachedMetadataRestoreConflictPolicy controls behavior when restoring a file
// whose destination already exists with different content.
type DetachedMetadataRestoreConflictPolicy string

const (
	DetachedMetadataRestoreSkipExisting DetachedMetadataRestoreConflictPolicy = "skip"
	DetachedMetadataRestoreOverwrite    DetachedMetadataRestoreConflictPolicy = "overwrite"
)

// DetachedMetadataBackupEntry records one verified file in a backup archive.
type DetachedMetadataBackupEntry struct {
	Path   string `json:"Path"`
	Bucket string `json:"Bucket"`
	Size   int64  `json:"Size"`
	SHA256 string `json:"SHA256"`
}

// DetachedMetadataBackupManifest is stored as manifest.json inside the archive.
type DetachedMetadataBackupManifest struct {
	Format     string                        `json:"Format"`
	CreatedAt  time.Time                     `json:"CreatedAt"`
	TotalFiles int                           `json:"TotalFiles"`
	TotalBytes int64                         `json:"TotalBytes"`
	Files      []DetachedMetadataBackupEntry `json:"Files"`
}

// DetachedMetadataRestoreOptions configures conflict handling during restore.
type DetachedMetadataRestoreOptions struct {
	ConflictPolicy DetachedMetadataRestoreConflictPolicy
}

// DetachedMetadataRestoreReport summarizes a verified detached metadata restore.
type DetachedMetadataRestoreReport struct {
	ConflictPolicy      DetachedMetadataRestoreConflictPolicy `json:"ConflictPolicy"`
	ArchiveCreatedAt    time.Time                             `json:"ArchiveCreatedAt"`
	TotalFiles          int                                   `json:"TotalFiles"`
	RestoredFiles       int                                   `json:"RestoredFiles"`
	SkippedFiles        int                                   `json:"SkippedFiles"`
	OverwrittenFiles    int                                   `json:"OverwrittenFiles"`
	ConflictFiles       int                                   `json:"ConflictFiles"`
	RestoredBytes       int64                                 `json:"RestoredBytes"`
	ReconciledSubtitles int                                   `json:"ReconciledSubtitles"`
	Artwork             DetachedMetadataBucketStats           `json:"Artwork"`
	BackgroundClips     DetachedMetadataBucketStats           `json:"BackgroundClips"`
	AudioWaveforms      DetachedMetadataBucketStats           `json:"AudioWaveforms"`
	SubtitleTimelines   DetachedMetadataBucketStats           `json:"SubtitleTimelines"`
	Subtitles           DetachedMetadataBucketStats           `json:"Subtitles"`
}

func validateDetachedMetadataArchiveRelPath(rel string) (bucket, shard, key, name string, maxBytes int64, ok bool) {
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
	case metadataBucketArtwork:
		if len(parts) != 3 {
			return "", "", "", "", 0, false
		}
		shard, key = parts[1], parts[2]
		if !backgroundClipHex(shard, 2) || !validArtworkHash(key) || key[:2] != shard {
			return "", "", "", "", 0, false
		}
		return metadataBucketArtwork, shard, key, key, maxLocalImageBytes, true

	case metadataBucketBackgroundClips:
		if len(parts) != 4 {
			return "", "", "", "", 0, false
		}
		shard, key, name = parts[1], parts[2], parts[3]
		if len(shard) != 2 || !validMetadataBucketKey(key) || key[:2] != shard {
			return "", "", "", "", 0, false
		}
		switch {
		case name == ".owner.json" || name == "manifest.json":
			return metadataBucketBackgroundClips, shard, key, name, 16 << 10, true
		case backgroundClipGeneration(name):
			return metadataBucketBackgroundClips, shard, key, name, backgroundClipMaximumBytes, true
		default:
			return "", "", "", "", 0, false
		}

	case metadataBucketAudioWaveforms:
		if len(parts) != 4 {
			return "", "", "", "", 0, false
		}
		shard, key, name = parts[1], parts[2], parts[3]
		if len(shard) != 2 || !validMetadataBucketKey(key) || key[:2] != shard {
			return "", "", "", "", 0, false
		}
		switch {
		case name == ".owner.json" || name == "manifest.json":
			return metadataBucketAudioWaveforms, shard, key, name, audioWaveformManifestBytes, true
		case audioWaveformGeneration(name):
			return metadataBucketAudioWaveforms, shard, key, name, media.MaxAudioWaveformBytes, true
		default:
			return "", "", "", "", 0, false
		}

	case metadataBucketSubtitleTimelines:
		if len(parts) != 4 {
			return "", "", "", "", 0, false
		}
		shard, key, name = parts[1], parts[2], parts[3]
		if len(shard) != 2 || !validMetadataBucketKey(key) || key[:2] != shard {
			return "", "", "", "", 0, false
		}
		switch {
		case name == ".owner.json" || name == "manifest.json":
			return metadataBucketSubtitleTimelines, shard, key, name, subtitleTimelineManifestBytes, true
		case subtitleTimelineGeneration(name):
			return metadataBucketSubtitleTimelines, shard, key, name, media.MaxSubtitleTimelineBytes, true
		default:
			return "", "", "", "", 0, false
		}

	case metadataBucketSubtitles:
		if len(parts) != 4 {
			return "", "", "", "", 0, false
		}
		shard, key, name = parts[1], parts[2], parts[3]
		if len(shard) != 2 || !validMetadataBucketKey(key) || key[:2] != shard {
			return "", "", "", "", 0, false
		}
		if strings.HasPrefix(name, ".") || !safeSubtitleFilename(name) {
			return "", "", "", "", 0, false
		}
		return metadataBucketSubtitles, shard, key, name, subtitle.MaxInputBytes, true

	default:
		return "", "", "", "", 0, false
	}
}

// ExportDetachedMetadataBackup streams a gzip-compressed tar archive containing
// all canonical files under GOBY_METADATA_DIR plus a SHA-256 verified manifest.
// It performs zero NAS I/O.
func (s *Store) ExportDetachedMetadataBackup(ctx context.Context, actor identity.Principal, w io.Writer) (DetachedMetadataBackupManifest, error) {
	if w == nil {
		return DetachedMetadataBackupManifest{}, ErrInvalidInput
	}
	if err := s.checkDetachedMetadataAdmin(ctx, actor); err != nil {
		return DetachedMetadataBackupManifest{}, err
	}
	if s.metadataStore == nil {
		return DetachedMetadataBackupManifest{}, fmt.Errorf("%w: detached metadata storage is not configured", ErrUnavailable)
	}

	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)

	manifest := DetachedMetadataBackupManifest{
		Format:    detachedMetadataBackupFormat,
		CreatedAt: time.Now().UTC(),
		Files:     []DetachedMetadataBackupEntry{},
	}

	var buf [64 * 1024]byte
	err := s.metadataStore.walkCanonicalFiles(ctx, func(entry detachedMetadataCanonicalFile) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		var dir *os.Root
		var openErr error
		if entry.bucket == metadataBucketArtwork {
			dir, openErr = s.metadataStore.OpenSubdir(false, metadataBucketArtwork, entry.shard)
		} else {
			dir, openErr = s.metadataStore.OpenSubdir(false, entry.bucket, entry.shard, entry.key)
		}
		if openErr != nil {
			if errors.Is(openErr, ErrNotFound) {
				return nil
			}
			return openErr
		}
		defer dir.Close()

		before, err := dir.Lstat(entry.name)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		if !before.Mode().IsRegular() || before.Size() <= 0 {
			return nil
		}
		file, err := openScanFile(dir, entry.name)
		if err != nil {
			return err
		}
		defer file.Close()

		opened, err := file.Stat()
		if err != nil || !sameMediaSourceFile(before, opened) {
			return ErrSourceChanged
		}
		size := opened.Size()

		hdr := &tar.Header{
			Typeflag: tar.TypeReg,
			Name:     "files/" + entry.relPath,
			Size:     size,
			Mode:     0o600,
			ModTime:  opened.ModTime().UTC(),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}

		hasher := sha256.New()
		var written int64
		for written < size {
			if err := ctx.Err(); err != nil {
				return err
			}
			toRead := len(buf)
			if rem := size - written; rem < int64(toRead) {
				toRead = int(rem)
			}
			n, readErr := file.Read(buf[:toRead])
			if n > 0 {
				if _, writeErr := tw.Write(buf[:n]); writeErr != nil {
					return writeErr
				}
				_, _ = hasher.Write(buf[:n])
				written += int64(n)
			}
			if errors.Is(readErr, io.EOF) {
				break
			}
			if readErr != nil {
				return readErr
			}
		}
		if written != size {
			return ErrSourceChanged
		}
		after, err := file.Stat()
		if err != nil || !sameMediaSourceFile(opened, after) {
			return ErrSourceChanged
		}
		digest := hex.EncodeToString(hasher.Sum(nil))
		if entry.bucket == metadataBucketArtwork && digest != entry.key {
			return fmt.Errorf("%w: mirrored artwork checksum mismatch during export", ErrSourceChanged)
		}

		manifest.Files = append(manifest.Files, DetachedMetadataBackupEntry{
			Path:   entry.relPath,
			Bucket: entry.bucket,
			Size:   size,
			SHA256: digest,
		})
		manifest.TotalFiles++
		manifest.TotalBytes += size
		return nil
	})
	if err != nil {
		_ = tw.Close()
		_ = gz.Close()
		return DetachedMetadataBackupManifest{}, err
	}

	manifestBytes, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		_ = tw.Close()
		_ = gz.Close()
		return DetachedMetadataBackupManifest{}, err
	}
	manifestBytes = append(manifestBytes, '\n')
	if err := tw.WriteHeader(&tar.Header{
		Typeflag: tar.TypeReg,
		Name:     "manifest.json",
		Size:     int64(len(manifestBytes)),
		Mode:     0o600,
		ModTime:  manifest.CreatedAt,
	}); err != nil {
		_ = tw.Close()
		_ = gz.Close()
		return DetachedMetadataBackupManifest{}, err
	}
	if _, err := tw.Write(manifestBytes); err != nil {
		_ = tw.Close()
		_ = gz.Close()
		return DetachedMetadataBackupManifest{}, err
	}
	if err := tw.Close(); err != nil {
		_ = gz.Close()
		return DetachedMetadataBackupManifest{}, err
	}
	if err := gz.Close(); err != nil {
		return DetachedMetadataBackupManifest{}, err
	}
	return manifest, nil
}

type stagedBackupFile struct {
	stageName string
	bucket    string
	shard     string
	key       string
	name      string
	size      int64
	sha256    string
}

// RestoreDetachedMetadataBackup validates a gzip-compressed tar archive in an
// isolated staging directory inside GOBY_METADATA_DIR (using os.Root), verifies
// every file's path, size, and SHA-256 digest against manifest.json, and then
// atomically commits files into GOBY_METADATA_DIR without touching NAS roots.
func (s *Store) RestoreDetachedMetadataBackup(ctx context.Context, actor identity.Principal, r io.Reader, opts DetachedMetadataRestoreOptions) (DetachedMetadataRestoreReport, error) {
	if r == nil {
		return DetachedMetadataRestoreReport{}, ErrInvalidInput
	}
	policy := opts.ConflictPolicy
	if policy == "" {
		policy = DetachedMetadataRestoreSkipExisting
	}
	if policy != DetachedMetadataRestoreSkipExisting && policy != DetachedMetadataRestoreOverwrite {
		return DetachedMetadataRestoreReport{}, fmt.Errorf("%w: conflict policy must be skip or overwrite", ErrInvalidInput)
	}
	if err := s.checkDetachedMetadataAdmin(ctx, actor); err != nil {
		return DetachedMetadataRestoreReport{}, err
	}
	if s.metadataStore == nil {
		return DetachedMetadataRestoreReport{}, fmt.Errorf("%w: detached metadata storage is not configured", ErrUnavailable)
	}
	if !s.detachedMetadataOpRunning.CompareAndSwap(false, true) {
		return DetachedMetadataRestoreReport{}, ErrBusy
	}
	defer s.detachedMetadataOpRunning.Store(false)

	if err := s.metadataStore.ProbeWritable(ctx); err != nil {
		return DetachedMetadataRestoreReport{}, err
	}

	baseRoot, err := s.metadataStore.OpenSubdir(false)
	if err != nil {
		return DetachedMetadataRestoreReport{}, err
	}
	defer baseRoot.Close()

	var nonce [12]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return DetachedMetadataRestoreReport{}, err
	}
	stageDirName := ".restore-stage-" + hex.EncodeToString(nonce[:])
	if err := baseRoot.Mkdir(stageDirName, 0o700); err != nil {
		return DetachedMetadataRestoreReport{}, fmt.Errorf("%w: create metadata restore staging directory: %w", ErrUnavailable, err)
	}
	stageRoot, err := openRegisteredRoot(baseRoot, stageDirName)
	if err != nil {
		_ = baseRoot.Remove(stageDirName)
		return DetachedMetadataRestoreReport{}, fmt.Errorf("%w: open metadata restore staging directory: %w", ErrUnavailable, err)
	}
	defer func() {
		_ = stageRoot.Close()
		removeRootDirContents(baseRoot, stageDirName)
	}()

	br := bufio.NewReader(r)
	gz, err := gzip.NewReader(br)
	if err != nil {
		return DetachedMetadataRestoreReport{}, fmt.Errorf("%w: invalid gzip stream: %w", ErrDetachedMetadataArchiveInvalid, err)
	}
	gz.Multistream(false)
	defer gz.Close()

	tr := tar.NewReader(gz)
	observed := make(map[string]stagedBackupFile)
	var manifest *DetachedMetadataBackupManifest
	var totalBytes int64
	stageSeq := 0
	var copyBuf [64 * 1024]byte

	for {
		if err := ctx.Err(); err != nil {
			return DetachedMetadataRestoreReport{}, err
		}
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return DetachedMetadataRestoreReport{}, fmt.Errorf("%w: invalid tar stream: %w", ErrDetachedMetadataArchiveInvalid, err)
		}
		if hdr.Typeflag != tar.TypeReg && hdr.Typeflag != tar.TypeRegA {
			return DetachedMetadataRestoreReport{}, fmt.Errorf("%w: unsupported archive entry type %d", ErrDetachedMetadataArchiveInvalid, hdr.Typeflag)
		}
		name := hdr.Name
		if name == "" || !utf8.ValidString(name) || strings.ContainsAny(name, "\\\x00") || strings.HasPrefix(name, "/") || path.Clean(name) != name {
			return DetachedMetadataRestoreReport{}, fmt.Errorf("%w: unsafe archive entry path", ErrDetachedMetadataArchiveInvalid)
		}

		if name == "manifest.json" {
			if manifest != nil {
				return DetachedMetadataRestoreReport{}, fmt.Errorf("%w: duplicate manifest.json", ErrDetachedMetadataArchiveInvalid)
			}
			if hdr.Size <= 0 || hdr.Size > maxDetachedBackupManifestBytes {
				return DetachedMetadataRestoreReport{}, fmt.Errorf("%w: manifest.json size out of bounds", ErrDetachedMetadataArchiveInvalid)
			}
			raw, err := io.ReadAll(io.LimitReader(tr, maxDetachedBackupManifestBytes+1))
			if err != nil || int64(len(raw)) != hdr.Size {
				return DetachedMetadataRestoreReport{}, fmt.Errorf("%w: unable to read manifest.json", ErrDetachedMetadataArchiveInvalid)
			}
			parsed, err := decodeDetachedBackupManifest(raw)
			if err != nil {
				return DetachedMetadataRestoreReport{}, err
			}
			manifest = &parsed
			continue
		}

		if !strings.HasPrefix(name, "files/") {
			return DetachedMetadataRestoreReport{}, fmt.Errorf("%w: unexpected archive entry outside files/", ErrDetachedMetadataArchiveInvalid)
		}
		rel := strings.TrimPrefix(name, "files/")
		bucket, shard, key, fileName, maxBytes, ok := validateDetachedMetadataArchiveRelPath(rel)
		if !ok {
			return DetachedMetadataRestoreReport{}, fmt.Errorf("%w: disallowed archive file path", ErrDetachedMetadataArchiveInvalid)
		}
		if _, dup := observed[rel]; dup {
			return DetachedMetadataRestoreReport{}, fmt.Errorf("%w: duplicate archive file entry", ErrDetachedMetadataArchiveInvalid)
		}
		if len(observed) >= maxDetachedBackupEntries {
			return DetachedMetadataRestoreReport{}, fmt.Errorf("%w: archive exceeds maximum file count", ErrDetachedMetadataArchiveInvalid)
		}
		if hdr.Size <= 0 || hdr.Size > maxBytes || totalBytes+hdr.Size > maxDetachedBackupTotalBytes {
			return DetachedMetadataRestoreReport{}, fmt.Errorf("%w: archive file size exceeds bounds", ErrDetachedMetadataArchiveInvalid)
		}

		stageSeq++
		stageName := "f-" + strconv.Itoa(stageSeq) + ".bin"
		out, err := stageRoot.OpenFile(stageName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return DetachedMetadataRestoreReport{}, fmt.Errorf("%w: stage restore file: %w", ErrUnavailable, err)
		}
		hasher := sha256.New()
		var written int64
		for {
			if err := ctx.Err(); err != nil {
				_ = out.Close()
				return DetachedMetadataRestoreReport{}, err
			}
			n, readErr := tr.Read(copyBuf[:])
			if n > 0 {
				if written+int64(n) > maxBytes || totalBytes+written+int64(n) > maxDetachedBackupTotalBytes {
					_ = out.Close()
					return DetachedMetadataRestoreReport{}, fmt.Errorf("%w: archive file exceeds declared size", ErrDetachedMetadataArchiveInvalid)
				}
				w, writeErr := out.Write(copyBuf[:n])
				if writeErr != nil || w != n {
					_ = out.Close()
					if writeErr == nil {
						writeErr = io.ErrShortWrite
					}
					return DetachedMetadataRestoreReport{}, writeErr
				}
				_, _ = hasher.Write(copyBuf[:n])
				written += int64(n)
			}
			if errors.Is(readErr, io.EOF) {
				break
			}
			if readErr != nil {
				_ = out.Close()
				return DetachedMetadataRestoreReport{}, fmt.Errorf("%w: corrupt archive entry stream: %w", ErrDetachedMetadataArchiveInvalid, readErr)
			}
		}
		syncErr := out.Sync()
		closeErr := out.Close()
		if err := errors.Join(syncErr, closeErr); err != nil {
			return DetachedMetadataRestoreReport{}, err
		}
		if written != hdr.Size {
			return DetachedMetadataRestoreReport{}, fmt.Errorf("%w: archive file length mismatch", ErrDetachedMetadataArchiveInvalid)
		}
		digest := hex.EncodeToString(hasher.Sum(nil))
		if bucket == metadataBucketArtwork && digest != key {
			return DetachedMetadataRestoreReport{}, fmt.Errorf("%w: artwork digest does not match path hash", ErrDetachedMetadataArchiveInvalid)
		}

		totalBytes += written
		observed[rel] = stagedBackupFile{
			stageName: stageName,
			bucket:    bucket,
			shard:     shard,
			key:       key,
			name:      fileName,
			size:      written,
			sha256:    digest,
		}
	}

	if err := gz.Close(); err != nil {
		return DetachedMetadataRestoreReport{}, fmt.Errorf("%w: corrupt gzip trailer: %w", ErrDetachedMetadataArchiveInvalid, err)
	}
	if _, err := br.ReadByte(); err == nil || !errors.Is(err, io.EOF) {
		return DetachedMetadataRestoreReport{}, fmt.Errorf("%w: unexpected trailing data after gzip archive", ErrDetachedMetadataArchiveInvalid)
	}

	if manifest == nil {
		return DetachedMetadataRestoreReport{}, fmt.Errorf("%w: missing manifest.json", ErrDetachedMetadataArchiveInvalid)
	}
	if len(observed) != len(manifest.Files) {
		return DetachedMetadataRestoreReport{}, fmt.Errorf("%w: manifest file count does not match archive contents", ErrDetachedMetadataArchiveInvalid)
	}
	for _, entry := range manifest.Files {
		staged, exists := observed[entry.Path]
		if !exists || staged.size != entry.Size || staged.sha256 != entry.SHA256 || staged.bucket != entry.Bucket {
			return DetachedMetadataRestoreReport{}, fmt.Errorf("%w: archive file checksum or size mismatch", ErrDetachedMetadataArchiveInvalid)
		}
	}

	// Commit phase: place .owner.json and generation payloads before manifest.json
	// so concurrent readers never see a manifest pointing to a missing payload.
	commitList := make([]DetachedMetadataBackupEntry, len(manifest.Files))
	copy(commitList, manifest.Files)
	sort.Slice(commitList, func(i, j int) bool {
		pi := restoreCommitPriority(commitList[i].Path)
		pj := restoreCommitPriority(commitList[j].Path)
		if pi != pj {
			return pi < pj
		}
		return commitList[i].Path < commitList[j].Path
	})

	report := DetachedMetadataRestoreReport{
		ConflictPolicy:   policy,
		ArchiveCreatedAt: manifest.CreatedAt,
		TotalFiles:       manifest.TotalFiles,
	}

	syncedDirs := make(map[string]struct{})
	for _, entry := range commitList {
		if err := ctx.Err(); err != nil {
			return DetachedMetadataRestoreReport{}, err
		}
		staged := observed[entry.Path]
		var targetDir *os.Root
		var dirKey string
		if staged.bucket == metadataBucketArtwork {
			targetDir, err = s.metadataStore.OpenSubdir(true, metadataBucketArtwork, staged.shard)
			dirKey = metadataBucketArtwork + "/" + staged.shard
		} else {
			targetDir, err = s.metadataStore.OpenSubdir(true, staged.bucket, staged.shard, staged.key)
			dirKey = staged.bucket + "/" + staged.shard + "/" + staged.key
		}
		if err != nil {
			return DetachedMetadataRestoreReport{}, err
		}

		existingInfo, statErr := targetDir.Lstat(staged.name)
		exists := statErr == nil
		if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
			_ = targetDir.Close()
			return DetachedMetadataRestoreReport{}, statErr
		}

		if exists {
			if existingInfo.Mode().IsRegular() && existingInfo.Size() == staged.size &&
				verifyFileSHA256(ctx, targetDir, staged.name, staged.size, staged.sha256, false) == nil {
				_ = targetDir.Close()
				report.SkippedFiles++
				continue
			}
			if existingInfo.IsDir() || policy == DetachedMetadataRestoreSkipExisting {
				_ = targetDir.Close()
				report.ConflictFiles++
				continue
			}
		}

		stageRel := stageDirName + "/" + staged.stageName
		if err := baseRoot.Rename(stageRel, entry.Path); err != nil {
			_ = targetDir.Close()
			return DetachedMetadataRestoreReport{}, err
		}
		if _, done := syncedDirs[dirKey]; !done {
			_ = syncBackgroundClipDirectory(targetDir)
			syncedDirs[dirKey] = struct{}{}
		}
		_ = targetDir.Close()

		if exists {
			report.OverwrittenFiles++
		} else {
			report.RestoredFiles++
		}
		report.RestoredBytes += staged.size
		addRestoreBucketStats(&report, staged.bucket, staged.size)
	}

	reconciled, err := s.reconcileDetachedSubtitlesAfterRestore(ctx)
	if err != nil {
		return DetachedMetadataRestoreReport{}, err
	}
	report.ReconciledSubtitles = reconciled
	s.backgroundPreviewCache.invalidateAll()
	return report, nil
}

func addRestoreBucketStats(report *DetachedMetadataRestoreReport, bucket string, size int64) {
	switch bucket {
	case metadataBucketArtwork:
		report.Artwork.Files++
		report.Artwork.Bytes += size
	case metadataBucketBackgroundClips:
		report.BackgroundClips.Files++
		report.BackgroundClips.Bytes += size
	case metadataBucketAudioWaveforms:
		report.AudioWaveforms.Files++
		report.AudioWaveforms.Bytes += size
	case metadataBucketSubtitleTimelines:
		report.SubtitleTimelines.Files++
		report.SubtitleTimelines.Bytes += size
	case metadataBucketSubtitles:
		report.Subtitles.Files++
		report.Subtitles.Bytes += size
	}
}

func restoreCommitPriority(rel string) int {
	base := path.Base(rel)
	switch base {
	case ".owner.json":
		return 0
	case "manifest.json":
		return 2
	default:
		return 1
	}
}

func decodeDetachedBackupManifest(raw []byte) (DetachedMetadataBackupManifest, error) {
	if !utf8.Valid(raw) {
		return DetachedMetadataBackupManifest{}, fmt.Errorf("%w: manifest is not valid UTF-8", ErrDetachedMetadataArchiveInvalid)
	}
	var manifest DetachedMetadataBackupManifest
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&manifest); err != nil {
		return DetachedMetadataBackupManifest{}, fmt.Errorf("%w: malformed manifest.json: %w", ErrDetachedMetadataArchiveInvalid, err)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return DetachedMetadataBackupManifest{}, fmt.Errorf("%w: manifest.json contains trailing JSON", ErrDetachedMetadataArchiveInvalid)
	}
	if manifest.Format != detachedMetadataBackupFormat || manifest.CreatedAt.IsZero() {
		return DetachedMetadataBackupManifest{}, fmt.Errorf("%w: unsupported manifest format", ErrDetachedMetadataArchiveInvalid)
	}
	if manifest.TotalFiles < 0 || manifest.TotalFiles > maxDetachedBackupEntries || manifest.TotalFiles != len(manifest.Files) {
		return DetachedMetadataBackupManifest{}, fmt.Errorf("%w: invalid manifest file count", ErrDetachedMetadataArchiveInvalid)
	}
	if manifest.TotalBytes < 0 || manifest.TotalBytes > maxDetachedBackupTotalBytes {
		return DetachedMetadataBackupManifest{}, fmt.Errorf("%w: invalid manifest total size", ErrDetachedMetadataArchiveInvalid)
	}
	seen := make(map[string]struct{}, len(manifest.Files))
	var sum int64
	for _, entry := range manifest.Files {
		bucket, _, key, _, maxBytes, ok := validateDetachedMetadataArchiveRelPath(entry.Path)
		if !ok || entry.Bucket != bucket {
			return DetachedMetadataBackupManifest{}, fmt.Errorf("%w: invalid manifest entry path or bucket", ErrDetachedMetadataArchiveInvalid)
		}
		if _, dup := seen[entry.Path]; dup {
			return DetachedMetadataBackupManifest{}, fmt.Errorf("%w: duplicate manifest entry", ErrDetachedMetadataArchiveInvalid)
		}
		seen[entry.Path] = struct{}{}
		if entry.Size <= 0 || entry.Size > maxBytes || !validArtworkHash(entry.SHA256) {
			return DetachedMetadataBackupManifest{}, fmt.Errorf("%w: invalid manifest entry size or checksum", ErrDetachedMetadataArchiveInvalid)
		}
		if bucket == metadataBucketArtwork && entry.SHA256 != key {
			return DetachedMetadataBackupManifest{}, fmt.Errorf("%w: artwork manifest entry hash mismatch", ErrDetachedMetadataArchiveInvalid)
		}
		sum += entry.Size
		if sum > maxDetachedBackupTotalBytes {
			return DetachedMetadataBackupManifest{}, fmt.Errorf("%w: manifest total size exceeds bounds", ErrDetachedMetadataArchiveInvalid)
		}
	}
	if sum != manifest.TotalBytes {
		return DetachedMetadataBackupManifest{}, fmt.Errorf("%w: manifest total bytes mismatch", ErrDetachedMetadataArchiveInvalid)
	}
	return manifest, nil
}

func removeRootDirContents(parent *os.Root, dirName string) {
	sub, err := openRegisteredRoot(parent, dirName)
	if err == nil {
		if names, readErr := readSortedDirNames(sub); readErr == nil {
			for _, name := range names {
				_ = sub.Remove(name)
			}
		}
		_ = sub.Close()
	}
	_ = parent.Remove(dirName)
}

type detachedSubtitleRow struct {
	itemID       string
	streamIndex  int
	relativePath string
	sourceHash   string
	fileSize     int64
	identity     string
	modifiedAt   time.Time
	changeTimeNs int64
}

// reconcileDetachedSubtitlesAfterRestore updates file_identity, modified_at,
// and change_time_ns on active detached item_subtitles rows whose local file
// in GOBY_METADATA_DIR matches the persisted SHA-256 and size. Restoring an
// archive creates fresh local inodes/ctimes, and readDetachedSubtitleContent
// validates those filesystem stat fields on read.
func (s *Store) reconcileDetachedSubtitlesAfterRestore(ctx context.Context) (int, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return 0, err
	}
	defer rollback(tx)

	rows, err := tx.Query(ctx, `SELECT item_id, stream_index, relative_path, source_hash,
		file_size, file_identity, modified_at, change_time_ns
		FROM item_subtitles
		WHERE active AND detached
		ORDER BY item_id, stream_index`)
	if err != nil {
		return 0, err
	}
	var candidates []detachedSubtitleRow
	for rows.Next() {
		var r detachedSubtitleRow
		if err := rows.Scan(&r.itemID, &r.streamIndex, &r.relativePath, &r.sourceHash,
			&r.fileSize, &r.identity, &r.modifiedAt, &r.changeTimeNs); err != nil {
			rows.Close()
			return 0, err
		}
		r.modifiedAt = r.modifiedAt.UTC()
		candidates = append(candidates, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}

	type pendingUpdate struct {
		itemID       string
		streamIndex  int
		sourceHash   string
		identity     string
		modifiedAt   time.Time
		changeTimeNs int64
	}
	var updates []pendingUpdate

	for _, c := range candidates {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		filename := filepath.Base(filepath.FromSlash(c.relativePath))
		if !safeSubtitleFilename(filename) || c.fileSize <= 0 || c.fileSize > subtitle.MaxInputBytes || !validArtworkHash(c.sourceHash) {
			continue
		}
		dir, err := s.metadataStore.OpenItemBucket(metadataBucketSubtitles, c.itemID, false)
		if err != nil {
			continue
		}
		info, statErr := dir.Lstat(filename)
		if statErr != nil || !info.Mode().IsRegular() || info.Size() != c.fileSize {
			_ = dir.Close()
			continue
		}
		if verifyErr := verifyFileSHA256(ctx, dir, filename, c.fileSize, c.sourceHash, false); verifyErr != nil {
			_ = dir.Close()
			continue
		}
		_ = dir.Close()

		newIdentity := fileIdentity(info)
		newModified := catalogModifiedTime(info)
		newChangeNs := media.FileChangeTime(info)
		if newIdentity == c.identity && newModified.Equal(c.modifiedAt) && newChangeNs == c.changeTimeNs {
			continue
		}
		updates = append(updates, pendingUpdate{
			itemID:       c.itemID,
			streamIndex:  c.streamIndex,
			sourceHash:   c.sourceHash,
			identity:     newIdentity,
			modifiedAt:   newModified,
			changeTimeNs: newChangeNs,
		})
	}

	if len(updates) == 0 {
		return 0, nil
	}

	protected := context.WithoutCancel(ctx)
	writeTx, err := s.beginOwnedTx(protected)
	if err != nil {
		return 0, err
	}
	defer rollback(writeTx)

	reconciled := 0
	for _, u := range updates {
		tag, err := writeTx.Exec(protected, `UPDATE item_subtitles
			SET file_identity = $4, modified_at = $5, change_time_ns = $6
			WHERE item_id = $1 AND stream_index = $2 AND active AND detached AND source_hash = $3`,
			u.itemID, u.streamIndex, u.sourceHash, u.identity, u.modifiedAt, u.changeTimeNs)
		if err != nil {
			return 0, err
		}
		if tag.RowsAffected() > 0 {
			reconciled++
		}
	}
	if err := writeTx.Commit(protected); err != nil {
		return 0, err
	}
	return reconciled, nil
}
