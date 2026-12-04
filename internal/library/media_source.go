package library

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/moooyo/goby/internal/media"
)

// MediaFile describes the exact indexed filesystem snapshot opened for an
// authorized user. ETag is a quoted HTTP validator identifying SourceID, inode
// identity, size, modification time, and Linux change time. It is a server-owned
// snapshot label, not a content hash.
type MediaFile struct {
	Item                          Item
	SourceID, Container, MIMEType string
	ETag                          string
	Size                          int64
	ModifiedAt                    time.Time
	primaryReadProof              *primaryMediaReadProof
}

type indexedMediaSource struct {
	mediaFile           MediaFile
	root                libraryRoot
	relativePath        string
	identity            string
	publicationRevision string
	rootBindingRevision int64
}

// ErrSourceChanged distinguishes a confirmed metadata/identity mismatch from
// transient filesystem or database unavailability. Callers still receive
// ErrUnavailable as well, preserving the existing delivery error contract.
var ErrSourceChanged = errors.New("indexed media source changed")

type mediaSourceWorkResult struct {
	file   *os.File
	source MediaFile
	err    error
}

// A canceled caller leaves its worker slot occupied until storage work and any
// undelivered descriptor cleanup finish. Results have an unbuffered ownership
// handoff, preventing a descriptor from being stranded in an abandoned channel.
// This channel adapter serves deterministic fixtures; production Store entry
// points use their owned runtime and the same process-wide admission budget.
func runMediaSourceWorker(ctx context.Context, slots chan struct{}, work func() (*os.File, MediaFile, error)) (*os.File, MediaFile, error) {
	if err := ctx.Err(); err != nil {
		return nil, MediaFile{}, err
	}
	select {
	case slots <- struct{}{}:
	case <-ctx.Done():
		return nil, MediaFile{}, ctx.Err()
	}
	release, err := mediaSourceAdmission.acquire(ctx, false)
	if err != nil {
		<-slots
		return nil, MediaFile{}, err
	}
	return runAdmittedMediaSourceWorker(ctx, func() { release(); <-slots }, work)
}

func runAdmittedMediaSourceWorker(ctx context.Context, release func(), work func() (*os.File, MediaFile, error)) (*os.File, MediaFile, error) {
	if err := ctx.Err(); err != nil {
		release()
		return nil, MediaFile{}, err
	}
	result := make(chan mediaSourceWorkResult)
	received := make(chan struct{})
	go func() {
		defer release()
		if ctx.Err() != nil {
			return
		}
		file, source, err := executeMediaSourceWorker(ctx, work)
		if err != nil && file != nil {
			_ = file.Close()
			file = nil
		}
		select {
		case result <- mediaSourceWorkResult{file: file, source: source, err: err}:
			// The receiver completes its cancellation check before the owner
			// releases its lifetime context or undelivered descriptor cleanup.
			<-received
		case <-ctx.Done():
			if file != nil {
				_ = file.Close()
			}
		}
	}()
	select {
	case outcome := <-result:
		defer close(received)
		if err := ctx.Err(); err != nil {
			if outcome.file != nil {
				_ = outcome.file.Close()
			}
			return nil, MediaFile{}, err
		}
		return outcome.file, outcome.source, outcome.err
	case <-ctx.Done():
		return nil, MediaFile{}, ctx.Err()
	}
}

// Source workers run outside HTTP middleware. Translate a worker panic after
// its transaction/file defers unwind, then use the normal descriptor handoff
// and owner release path. Cancellation remains the caller-visible error.
func executeMediaSourceWorker(ctx context.Context, work func() (*os.File, MediaFile, error)) (file *os.File, source MediaFile, err error) {
	defer func() {
		if recover() != nil {
			if file != nil {
				_ = file.Close()
				file = nil
			}
			source = MediaFile{}
			err = fmt.Errorf("%w: media source worker panicked", ErrUnavailable)
			if canceled := ctx.Err(); canceled != nil {
				err = canceled
			}
		}
	}()
	return work()
}

// OpenMedia opens only the catalog's original local source. The optional source
// identifier selects that same source; it is not a pathname, URL, or credential.
// The caller owns a successful descriptor at offset zero. File contents are not
// hashed or read here, and a regular file remains mutable after it is returned.
func (s *Store) OpenMedia(ctx context.Context, userID, itemID, mediaSourceID string) (*os.File, MediaFile, error) {
	return s.OpenMediaFor(ctx, Subject{UserID: userID}, itemID, mediaSourceID)
}

// OpenMediaFor preserves source snapshot and containment checks for every subject.
func (s *Store) OpenMediaFor(ctx context.Context, subject Subject, itemID, mediaSourceID string) (*os.File, MediaFile, error) {
	if strings.TrimSpace(itemID) == "" || strings.ContainsRune(itemID, '\x00') || strings.ContainsRune(mediaSourceID, '\x00') {
		return nil, MediaFile{}, ErrInvalidInput
	}
	if s == nil || s.pool == nil {
		return nil, MediaFile{}, ErrUnavailable
	}
	return s.openPublicMediaSourcePipelined(ctx, itemID, func(ctx context.Context) (indexedMediaSource, error) {
		return s.readMediaSourceFor(ctx, subject, itemID, mediaSourceID)
	})
}

func (s *Store) readMediaSource(ctx context.Context, userID, itemID, sourceID string) (indexedMediaSource, error) {
	return s.readMediaSourceFor(ctx, Subject{UserID: userID}, itemID, sourceID)
}

func (s *Store) readMediaSourceFor(ctx context.Context, subject Subject, itemID, sourceID string) (indexedMediaSource, error) {
	ctx, release, err := beginMediaSourceAuthorization(ctx)
	if err != nil {
		return indexedMediaSource{}, err
	}
	defer release()
	tx, access, err := s.beginSubjectRead(ctx, subject)
	if err != nil {
		return indexedMediaSource{}, err
	}
	defer tx.Rollback(ctx)
	if !access.canPlay {
		return indexedMediaSource{}, ErrForbidden
	}
	captureInline := taskSourceGrant(ctx) == nil
	snapshot, err := readIndexedMediaSourceMode(ctx, tx, access, itemID, sourceID, captureInline)
	if err != nil {
		return indexedMediaSource{}, err
	}
	if !captureInline {
		if err := captureMediaPublicationRead(ctx, tx, &snapshot); err != nil {
			return indexedMediaSource{}, err
		}
	}
	// Release the policy snapshot before potentially blocking filesystem calls;
	// unavailable NFS storage must not retain a database connection indefinitely.
	if err := tx.Commit(ctx); err != nil {
		return indexedMediaSource{}, fmt.Errorf("%w: complete authorized media source read: %w", ErrUnavailable, err)
	}
	if err := s.sealPrimaryMediaReadSnapshot(ctx, &snapshot); err != nil {
		return indexedMediaSource{}, err
	}
	return snapshot, nil
}

// readIndexedMediaSource shares visibility and source identity checks between
// playback and downloading after each caller has checked its own permission.
func readIndexedMediaSource(ctx context.Context, tx pgx.Tx, access libraryAccess, itemID, sourceID string) (indexedMediaSource, error) {
	return readIndexedMediaSourceMode(ctx, tx, access, itemID, sourceID, false)
}

func readIndexedMediaSourceMode(ctx context.Context, tx pgx.Tx, access libraryAccess, itemID, sourceID string, capturePublication bool) (indexedMediaSource, error) {
	var snapshot indexedMediaSource
	var modified *time.Time
	var analysisSourceRevision string
	var hasDetectedIntro, hasDetectedCredits bool
	var publicationRevision string
	var publishing bool
	pubColumns := `''::text, false`
	if capturePublication {
		pubColumns = MediaOperationSourceRevisionSQL + `,
			EXISTS (SELECT 1 FROM media_operations publication WHERE publication.source_item_id=i.id
				AND publication.publication_phase IN ('prepared','catalog_committed'))`
	}
	item, err := scanItem(tx.QueryRow(ctx, "SELECT "+access.itemColumnsSQL()+`,
		i.relative_path, i.file_identity, i.file_size, i.modified_at,
		r.id, r.library_id, r.path, r.allowed_path, r.relative_path, r.binding_revision,
		CASE WHEN i.type IN ('Movie','Episode') THEN `+introSourceRevisionSQL+` ELSE '' END,
		CASE WHEN i.type='Episode' THEN EXISTS(SELECT 1 FROM analysis_detections ad WHERE ad.item_id=i.id AND ad.auto_published) ELSE false END,
		CASE WHEN i.type IN ('Movie','Episode') THEN EXISTS(SELECT 1 FROM analysis_credits_detections acd WHERE acd.item_id=i.id AND acd.auto_published) ELSE false END,
		`+pubColumns+`
		FROM items i JOIN library_roots r ON r.id = i.root_id AND r.library_id = i.library_id
		WHERE i.id = $1 AND NOT i.is_folder AND i.media IS NOT NULL
		AND i.type IN ('Movie', 'Episode', 'Video', 'Audio')
		AND ($2::boolean OR i.library_id = ANY($3::text[])) AND `+access.directSQL("i"), itemID, access.all, access.folders),
		&snapshot.relativePath, &snapshot.identity, &snapshot.mediaFile.Size, &modified,
		&snapshot.root.id, &snapshot.root.libraryID, &snapshot.root.path, &snapshot.root.allowedPath, &snapshot.root.relativePath, &snapshot.rootBindingRevision,
		&analysisSourceRevision, &hasDetectedIntro, &hasDetectedCredits, &publicationRevision, &publishing)
	if errors.Is(err, pgx.ErrNoRows) {
		return indexedMediaSource{}, ErrNotFound
	}
	if err != nil {
		return indexedMediaSource{}, fmt.Errorf("%w: read media source: %w", ErrUnavailable, err)
	}
	if capturePublication {
		if publishing {
			return indexedMediaSource{}, fmt.Errorf("%w: this media source is being published", ErrBusy)
		}
		snapshot.publicationRevision = publicationRevision
	}
	item.AnalysisSourceRevision = analysisSourceRevision
	item.AnalysisProjectionChecked = analysisSourceRevision != ""
	item.HasDetectedIntro = hasDetectedIntro
	item.HasDetectedCredits = hasDetectedCredits
	snapshot.mediaFile.Item = item
	return completeIndexedMediaSource(ctx, tx, access, snapshot, sourceID, modified, true)
}

// Both complete opens and delivery revalidation use exactly the same source
// snapshot contract before touching the filesystem.
func completeIndexedMediaSource(ctx context.Context, tx pgx.Tx, access libraryAccess, snapshot indexedMediaSource, sourceID string, modified *time.Time, includeSubtitles bool) (indexedMediaSource, error) {
	snapshot, err := prepareIndexedMediaSourceSnapshot(snapshot, sourceID, modified, access.canPlay)
	if err != nil {
		return indexedMediaSource{}, err
	}
	if includeSubtitles {
		items := []Item{snapshot.mediaFile.Item}
		if err := attachSubtitles(ctx, tx, items); err != nil {
			return indexedMediaSource{}, err
		}
		snapshot.mediaFile.Item = items[0]
	}
	return finishIndexedMediaSourceSnapshot(snapshot)
}

// Prepare and finish are pure snapshot stages shared with internal scans. The
// authorized read keeps optional subtitle attachment between the same checks.
func prepareIndexedMediaSourceSnapshot(snapshot indexedMediaSource, sourceID string, modified *time.Time, canPlay bool) (indexedMediaSource, error) {
	item := snapshot.mediaFile.Item
	if item.Media == nil || len(item.Media.Streams) == 0 {
		return indexedMediaSource{}, ErrNotFound
	}
	expectedSourceID := media.SourceID(item.ID)
	if sourceID != "" && sourceID != expectedSourceID {
		return indexedMediaSource{}, ErrNotFound
	}
	if item.Media.ProbeVersion < media.CurrentProbeVersion || item.Media.FileChangeTimeNs <= 0 {
		return indexedMediaSource{}, fmt.Errorf("%w: media probe snapshot is outdated; rescan required", ErrUnavailable)
	}
	if modified == nil || modified.IsZero() || snapshot.identity == "" || snapshot.mediaFile.Size <= 0 {
		return indexedMediaSource{}, fmt.Errorf("%w: media source has no valid indexed snapshot", ErrUnavailable)
	}
	item.CanPlay = canPlay
	snapshot.mediaFile.Item = item
	snapshot.mediaFile.SourceID = expectedSourceID
	snapshot.mediaFile.ModifiedAt = modified.UTC()
	return snapshot, nil
}

func finishIndexedMediaSourceSnapshot(snapshot indexedMediaSource) (indexedMediaSource, error) {
	if err := validateMediaSource(snapshot); err != nil {
		return indexedMediaSource{}, err
	}
	item := snapshot.mediaFile.Item
	snapshot.mediaFile.Container = media.CanonicalContainer(*item.Media, item.Path)
	snapshot.mediaFile.MIMEType = media.SourceMIMEType(*item.Media, item.Path)
	snapshot.mediaFile.ETag = mediaSnapshotTag(snapshot)
	return snapshot, nil
}

func validateMediaSource(snapshot indexedMediaSource) error {
	if snapshot.mediaFile.Item.Media == nil {
		return fmt.Errorf("%w: indexed media facts are missing", ErrUnavailable)
	}
	path := filepath.FromSlash(snapshot.relativePath)
	root := snapshot.root
	if path == "." || !validMediaSourceRelativePath(path) || filepath.Clean(path) != path ||
		!filepath.IsAbs(root.path) || !filepath.IsAbs(root.allowedPath) ||
		strings.ContainsRune(root.path, '\x00') || strings.ContainsRune(root.allowedPath, '\x00') ||
		hasTraversal(root.path) || hasTraversal(root.allowedPath) || !validLibraryRootRelativePath(root.relativePath) ||
		filepath.Clean(root.path) != filepath.Join(root.allowedPath, root.relativePath) {
		return fmt.Errorf("%w: invalid indexed media path or root", ErrUnavailable)
	}
	expectedPath := filepath.Join(root.path, path)
	if !pathWithin(root.path, expectedPath) || snapshot.mediaFile.Item.Path != expectedPath ||
		snapshot.mediaFile.Item.LibraryID != root.libraryID {
		return fmt.Errorf("%w: indexed media path does not match its root", ErrUnavailable)
	}
	if snapshot.mediaFile.Item.Media.Size > 0 && snapshot.mediaFile.Item.Media.Size != snapshot.mediaFile.Size {
		return fmt.Errorf("%w: probed media size disagrees with its file snapshot", ErrUnavailable)
	}
	return nil
}

func validMediaSourceRelativePath(path string) bool {
	return path != "" && filepath.IsLocal(path) && !hasTraversal(path) && !strings.ContainsAny(path, "\\\x00")
}

// Registered roots use Linux path components, where a backslash is a literal
// name character. Media item paths retain their separate catalog restrictions.
func validLibraryRootRelativePath(path string) bool {
	return path != "" && filepath.IsLocal(path) && !hasTraversal(path) && !strings.ContainsRune(path, '\x00')
}

func mediaSnapshotTag(snapshot indexedMediaSource) string {
	value := fmt.Sprintf("goby.media.snapshot.v2\x00%s\x00%s\x00%d\x00%d\x00%d", snapshot.mediaFile.SourceID,
		stableFileIdentity(snapshot.identity), snapshot.mediaFile.Size, snapshot.mediaFile.ModifiedAt.UnixNano(), snapshot.mediaFile.Item.Media.FileChangeTimeNs)
	digest := sha256.Sum256([]byte(value))
	return `"snapshot-` + hex.EncodeToString(digest[:]) + `"`
}

func (s *Store) openMediaSource(ctx context.Context, snapshot indexedMediaSource) (*os.File, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := s.checkMediaSourceRootAdmission(ctx, snapshot); err != nil {
		return nil, err
	}
	return s.runSourceMetadataOpen(ctx, snapshot, func(work context.Context) (*os.File, error) {
		return s.openMediaSourceFilesystem(work, snapshot)
	})
}

// Binding SQL has completed before this primitive enters its shared phase.
func (s *Store) openMediaSourceFilesystem(ctx context.Context, snapshot indexedMediaSource) (resultFile *os.File, resultErr error) {
	openedAt := time.Now()
	defer func() { mediaSourceAdmissionMeasurement.fileOpenNS.Add(uint64(time.Since(openedAt))) }()
	root, err := s.openLibraryRootContext(ctx, snapshot.root)
	if err != nil {
		return nil, err
	}
	defer func() { resultErr = errors.Join(resultErr, closeDirectoryPrimaryRoot(ctx, root)) }()
	path := filepath.FromSlash(snapshot.relativePath)
	parent, err := openRegisteredRoot(root, filepath.Dir(path))
	if err != nil {
		return nil, fmt.Errorf("%w: media parent directory cannot be opened safely", ErrUnavailable)
	}
	defer func() { resultErr = errors.Join(resultErr, closeDirectoryPrimaryRoot(ctx, parent)) }()
	name := filepath.Base(path)
	before, err := parent.Lstat(name)
	if err != nil {
		return nil, fmt.Errorf("%w: indexed media metadata cannot be read", ErrUnavailable)
	}
	if !snapshot.matches(before) {
		return nil, fmt.Errorf("%w: %w before opening; rescan required", ErrUnavailable, ErrSourceChanged)
	}
	file, err := openScanFile(parent, name)
	if err != nil {
		return nil, fmt.Errorf("%w: indexed media cannot be opened safely", ErrUnavailable)
	}
	success := false
	defer func() {
		if !success {
			if closeErr := file.Close(); closeErr != nil && !errors.Is(closeErr, os.ErrClosed) {
				resultErr = errors.Join(resultErr, media.SourceReadRetirementError(closeErr, file))
			}
		}
	}()
	opened, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("%w: open media metadata cannot be read", ErrUnavailable)
	}
	if !snapshot.matches(opened) || !sameMediaSourceFile(before, opened) {
		return nil, fmt.Errorf("%w: %w while opening; rescan required", ErrUnavailable, ErrSourceChanged)
	}
	currentRoot, err := s.openLibraryRootContext(ctx, snapshot.root)
	if err != nil {
		return nil, err
	}
	defer func() { resultErr = errors.Join(resultErr, closeDirectoryPrimaryRoot(ctx, currentRoot)) }()
	if !sameMediaSourceDirectory(root, currentRoot) {
		return nil, fmt.Errorf("%w: registered media root changed while opening", ErrUnavailable)
	}
	currentParent, err := openRegisteredRoot(currentRoot, filepath.Dir(path))
	if err != nil {
		return nil, fmt.Errorf("%w: media directory changed while opening", ErrUnavailable)
	}
	defer func() { resultErr = errors.Join(resultErr, closeDirectoryPrimaryRoot(ctx, currentParent)) }()
	if !sameMediaSourceDirectory(parent, currentParent) {
		return nil, fmt.Errorf("%w: media directory was replaced while opening", ErrUnavailable)
	}
	current, err := currentParent.Lstat(name)
	after, afterErr := file.Stat()
	if err != nil || afterErr != nil {
		return nil, fmt.Errorf("%w: media metadata cannot be rechecked", ErrUnavailable)
	}
	if !snapshot.matches(current) || !snapshot.matches(after) ||
		!sameMediaSourceFile(opened, current) || !sameMediaSourceFile(opened, after) {
		return nil, fmt.Errorf("%w: %w while rechecking; rescan required", ErrUnavailable, ErrSourceChanged)
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return nil, fmt.Errorf("%w: media descriptor cannot be positioned", ErrUnavailable)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	success = true
	return file, nil
}

func (snapshot indexedMediaSource) matches(info os.FileInfo) bool {
	return info != nil && info.Mode().IsRegular() && info.Size() == snapshot.mediaFile.Size &&
		samePersistedFileIdentity(info, snapshot.identity) && catalogModifiedTime(info).Equal(snapshot.mediaFile.ModifiedAt) &&
		media.FileChangeTime(info) == snapshot.mediaFile.Item.Media.FileChangeTimeNs
}

func sameMediaSourceFile(first, second os.FileInfo) bool {
	return first != nil && second != nil && os.SameFile(first, second) && first.Size() == second.Size() &&
		first.ModTime().Equal(second.ModTime()) && media.FileChangeTime(first) == media.FileChangeTime(second)
}

func sameMediaSourceDirectory(first, second *os.Root) bool {
	before, err := first.Stat(".")
	if err != nil || !before.IsDir() {
		return false
	}
	after, err := second.Stat(".")
	return err == nil && after.IsDir() && os.SameFile(before, after)
}
