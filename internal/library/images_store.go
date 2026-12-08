package library

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

const storedImageReadLimit int64 = 20 * 1024 * 1024

// These slots are separate from HTTP request slots. A canceled request cannot
// release a worker whose filesystem operation is still blocked on storage.
var publicImageWorkers = make(chan struct{}, 16)

// Image describes a validated, indexed local image. Path and Filename are
// authorized item metadata and must not be included in public image responses.
type Image struct {
	ImageType           string
	ImageIndex          int
	Path, Filename, Tag string
	MIMEType            string
	Width, Height       int
	Size                int64
	ModifiedAt          time.Time
	Source              string
	// Generated artwork uses a manifest tag for client/cache identity and a
	// separate byte digest for decoder integrity. Ordinary sources leave it empty.
	ContentTag     string
	SourceRevision string
}

func (image Image) ContentDigest() string {
	if image.ContentTag != "" {
		return image.ContentTag
	}
	return image.Tag
}

type storedImage struct {
	Image
	root                   libraryRoot
	relativePath, identity string
}

const storedImageColumns = `im.image_type, im.image_index, im.relative_path,
	im.file_identity, im.source_hash, im.file_size, im.modified_at,
	im.width, im.height, im.mime_type,
	r.id, r.library_id, r.path, r.allowed_path, r.relative_path`

// Both root relationships are checked explicitly because their foreign keys
// alone do not prevent a corrupt image or item from referencing another root.
const storedImageSource = ` FROM item_images im
	JOIN items i ON i.id = im.item_id
	JOIN library_roots r ON r.id = im.root_id AND r.id = i.root_id
		AND r.library_id = i.library_id `

const storedImageOrder = ` ORDER BY CASE im.image_type
	WHEN 'Primary' THEN 0 WHEN 'Backdrop' THEN 1 WHEN 'Thumb' THEN 2
	WHEN 'Banner' THEN 3 WHEN 'Logo' THEN 4 WHEN 'Art' THEN 5 ELSE 6 END,
	im.image_index`

// ListImages authorizes the item and reads its images in one policy snapshot.
// Missing and unauthorized items return the same error, including empty items.
func (s *Store) ListImages(ctx context.Context, userID, itemID string) ([]Image, error) {
	return s.ListImagesFor(ctx, Subject{UserID: userID}, itemID)
}

// ListImagesFor authorizes image metadata with the supplied catalog subject.
func (s *Store) ListImagesFor(ctx context.Context, subject Subject, itemID string) ([]Image, error) {
	if !validImageItemID(itemID) {
		return nil, ErrInvalidInput
	}
	tx, access, err := s.beginSubjectRead(ctx, subject)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if _, err := readQueryParent(ctx, tx, itemID, access); err != nil {
		if id, parseErr := strconv.ParseInt(itemID, 10, 64); errors.Is(err, ErrNotFound) && parseErr == nil && id > 0 {
			rollback(tx)
			return s.ListEntityImagesFor(ctx, subject, id)
		}
		return nil, err
	}
	result, err := loadAuthorizedItemImages(ctx, tx, access, []string{itemID}, false, &s.genreCollageCache)
	if err != nil {
		return nil, err
	}
	images := result[itemID]
	if images == nil {
		images = make([]Image, 0)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("%w: complete item image read: %w", ErrUnavailable, err)
	}
	return images, nil
}

// ImagesForItems batches at most 1000 identifiers and returns image entries only
// for accessible catalog items, using the current database policy snapshot.
func (s *Store) ImagesForItems(ctx context.Context, userID string, ids []string) (map[string][]Image, error) {
	return s.ImagesForItemsFor(ctx, Subject{UserID: userID}, ids)
}

var imagesForItemsSingleQuerySQL = `WITH actor AS (
	SELECT is_administrator, is_disabled, policy FROM users WHERE id = $1
),
cat_flags AS MATERIALIZED (
	SELECT
		NOT (EXISTS(SELECT 1 FROM item_theme_resources LIMIT 1) OR EXISTS(SELECT 1 FROM theme_reserved_paths LIMIT 1)) AS no_themes,
		NOT (EXISTS(SELECT 1 FROM item_extra_resources LIMIT 1) OR EXISTS(SELECT 1 FROM extra_reserved_paths LIMIT 1)) AS no_extras,
		EXISTS(SELECT 1 FROM item_provider_images LIMIT 1) AS has_provider_images,
		EXISTS(SELECT 1 FROM artwork_state LIMIT 1) AS has_artwork_state,
		EXISTS(SELECT 1 FROM item_images LIMIT 1) AS has_item_images
),
matched AS MATERIALIZED (
	SELECT i.id, i.library_id, i.type, i.is_folder, i.root_id
	FROM items i
	CROSS JOIN cat_flags cf
	WHERE i.id = ANY($2::text[])
		AND ` + ordinaryItemWithFlagsSQL("i", "cf") + `
),
flags AS (
	SELECT
		(NOT cf.no_extras AND EXISTS(SELECT 1 FROM item_extra_resources WHERE resource_item_id = ANY($2::text[]) AND active))
		OR (NOT cf.no_themes AND EXISTS(SELECT 1 FROM item_theme_resources WHERE resource_item_id = ANY($2::text[]) AND active))
		OR EXISTS(SELECT 1 FROM matched m WHERE m.type = 'CollectionFolder'
			OR (NOT m.is_folder AND m.type = 'Audio'))
		OR (cf.has_provider_images AND EXISTS(SELECT 1 FROM item_provider_images pi WHERE pi.item_id IN (SELECT id FROM matched WHERE library_id <> ` + policySQLString(collectionLibraryID) + `)))
		OR (cf.has_artwork_state AND EXISTS(SELECT 1 FROM artwork_state st WHERE st.item_id IN (SELECT id FROM matched))) AS fallback_needed
	FROM cat_flags cf
),
img_rows AS (
	SELECT m.id AS item_id, m.library_id AS item_library_id,
		im.image_type, im.image_index, im.relative_path, im.file_identity,
		im.source_hash, im.file_size,
		to_char(im.modified_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"') AS modified_at,
		im.width, im.height, im.mime_type,
		r.id AS root_id, r.library_id AS root_library_id, r.path AS root_path,
		r.allowed_path AS root_allowed_path, r.relative_path AS root_relative_path
	FROM cat_flags cf
	JOIN matched m ON cf.has_item_images
	JOIN item_images im ON im.item_id = m.id
	JOIN library_roots r ON r.id = im.root_id AND r.id = m.root_id AND r.library_id = m.library_id
	WHERE NOT (SELECT fallback_needed FROM flags)
		AND m.library_id <> ` + policySQLString(collectionLibraryID) + `
	ORDER BY m.id, CASE im.image_type
		WHEN 'Primary' THEN 0 WHEN 'Backdrop' THEN 1 WHEN 'Thumb' THEN 2
		WHEN 'Banner' THEN 3 WHEN 'Logo' THEN 4 WHEN 'Art' THEN 5 ELSE 6 END,
		im.image_index
)
SELECT a.is_administrator, a.is_disabled, a.policy,
	(SELECT fallback_needed FROM flags),
	COALESCE((SELECT json_agg(row_to_json(img_rows)) FROM img_rows), '[]'::json),
	COALESCE((SELECT json_object_agg(id, library_id) FROM matched WHERE library_id <> ` + policySQLString(collectionLibraryID) + `), '{}'::json),
	(SELECT last_value FROM runtime_invalidation_epochs_auth_epoch_seq),
	(SELECT last_value FROM runtime_invalidation_epochs_catalog_epoch_seq),
	(pg_snapshot_xmin(pg_current_snapshot())::text = pg_snapshot_xmax(pg_current_snapshot())::text)
FROM actor a`

type fastStoredImageRow struct {
	ItemID           string `json:"item_id"`
	ItemLibraryID    string `json:"item_library_id"`
	ImageType        string `json:"image_type"`
	ImageIndex       int    `json:"image_index"`
	RelativePath     string `json:"relative_path"`
	FileIdentity     string `json:"file_identity"`
	SourceHash       string `json:"source_hash"`
	FileSize         int64  `json:"file_size"`
	ModifiedAt       string `json:"modified_at"`
	Width            int    `json:"width"`
	Height           int    `json:"height"`
	MIMEType         string `json:"mime_type"`
	RootID           string `json:"root_id"`
	RootLibraryID    string `json:"root_library_id"`
	RootPath         string `json:"root_path"`
	RootAllowedPath  string `json:"root_allowed_path"`
	RootRelativePath string `json:"root_relative_path"`
}

func (s *Store) imagesForItemsSingleQuery(ctx context.Context, subject Subject, ids []string) (map[string][]Image, bool, error) {
	if s == nil || s.pool == nil || len(ids) == 0 || subject.ApplicationCredentialID != "" || !validSubject(subject) {
		return nil, false, nil
	}
	for _, id := range ids {
		if parsed, err := strconv.ParseInt(id, 10, 64); err == nil && parsed > 0 && strconv.FormatInt(parsed, 10) == id {
			return nil, false, nil
		}
	}
	if cached, wantAuth, wantCat, ok := s.nowPlayingCache.lookupImagesCandidate(subject.UserID, ids); ok {
		if curAuth, curCat, epochOK := s.readCurrentAuthAndCatalogEpochs(ctx); epochOK && curAuth == wantAuth && curCat == wantCat {
			return cached, true, nil
		}
	}
	priorAuth, priorCat := s.nowPlayingCache.observedEpochs()
	var (
		administrator, disabled, fallback, curStable bool
		policyRaw, rowsRaw, matchedRaw               []byte
		curAuth, curCat                              int64
	)
	var row pgx.Row
	if usePoolCachedStatement(s.pool) {
		row = s.pool.QueryRow(ctx, imagesForItemsSingleQuerySQL, pgx.QueryExecModeCacheStatement, subject.UserID, ids)
	} else {
		row = s.pool.QueryRow(ctx, imagesForItemsSingleQuerySQL, subject.UserID, ids)
	}
	err := row.Scan(&administrator, &disabled, &policyRaw, &fallback, &rowsRaw, &matchedRaw, &curAuth, &curCat, &curStable)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, true, ErrForbidden
	}
	if err != nil {
		return nil, true, fmt.Errorf("%w: query item image batch: %w", ErrUnavailable, err)
	}
	if disabled {
		return nil, true, ErrForbidden
	}
	access, err := parseLibraryPolicy(policyRaw)
	if err != nil {
		return nil, true, err
	}
	access.userID, access.administrator = subject.UserID, administrator
	if administrator {
		access.all = true
	}
	if fallback || !access.hasUnrestrictedContentPolicy() {
		return nil, false, nil
	}
	result := make(map[string][]Image)
	var decoded []fastStoredImageRow
	if len(rowsRaw) > 2 { // non-empty JSON array
		if err := json.Unmarshal(rowsRaw, &decoded); err != nil {
			return nil, true, fmt.Errorf("%w: decode item image batch: %w", ErrUnavailable, err)
		}
		for _, entry := range decoded {
			if !access.all && !slices.Contains(access.folders, entry.ItemLibraryID) {
				continue
			}
			modTime, err := time.Parse(time.RFC3339Nano, entry.ModifiedAt)
			if err != nil {
				return nil, true, fmt.Errorf("%w: invalid stored image timestamp: %w", ErrUnavailable, err)
			}
			stored := storedImage{
				Image: Image{
					ImageType:  entry.ImageType,
					ImageIndex: entry.ImageIndex,
					Tag:        entry.SourceHash,
					Size:       entry.FileSize,
					ModifiedAt: modTime.UTC(),
					Width:      entry.Width,
					Height:     entry.Height,
					MIMEType:   entry.MIMEType,
				},
				root: libraryRoot{
					id:           entry.RootID,
					libraryID:    entry.RootLibraryID,
					path:         entry.RootPath,
					allowedPath:  entry.RootAllowedPath,
					relativePath: entry.RootRelativePath,
				},
				relativePath: entry.RelativePath,
				identity:     entry.FileIdentity,
			}
			if err := validateStoredImage(&stored); err != nil {
				return nil, true, err
			}
			result[entry.ItemID] = append(result[entry.ItemID], stored.Image)
		}
	}
	s.nowPlayingCache.observeEpochs(curAuth, curCat)
	// Two-observation linearizable promotion: if a prior query finished observing
	// (priorAuth, priorCat) strictly before this statement took its snapshot, and
	// this snapshot has xmin == xmax with the exact same (curAuth, curCat), no
	// write transaction overlapped this snapshot without bumping a sequence.
	if curStable && curAuth > 0 && curCat > 0 && priorAuth == curAuth && priorCat == curCat && len(matchedRaw) > 2 {
		var matchedLibs map[string]string
		if json.Unmarshal(matchedRaw, &matchedLibs) == nil && len(matchedLibs) > 0 {
			s.nowPlayingCache.storeSubject(curAuth, subject.UserID, nowPlayingSubjectEntry{
				allFolders: access.all,
				canPlay:    access.canPlay,
				folders:    access.folders,
			})
			allImages := make(map[string][]Image, len(matchedLibs))
			for _, entry := range decoded {
				modTime, err := time.Parse(time.RFC3339Nano, entry.ModifiedAt)
				if err != nil {
					allImages = nil
					break
				}
				allImages[entry.ItemID] = append(allImages[entry.ItemID], Image{
					ImageType:  entry.ImageType,
					ImageIndex: entry.ImageIndex,
					Tag:        entry.SourceHash,
					Size:       entry.FileSize,
					ModifiedAt: modTime.UTC(),
					Width:      entry.Width,
					Height:     entry.Height,
					MIMEType:   entry.MIMEType,
				})
			}
			if allImages != nil {
				s.nowPlayingCache.storeImages(curCat, matchedLibs, allImages)
			}
		}
	}
	return result, true, nil
}

// ImagesForItemsFor batches image metadata in one authorized catalog snapshot.
func (s *Store) ImagesForItemsFor(ctx context.Context, subject Subject, ids []string) (map[string][]Image, error) {
	return s.imagesForItemsFor(ctx, subject, ids, true)
}

// ImagesForCollectionFoldersFor loads images (including generated library
// collages) for CollectionFolder batches without paying the guaranteed-fallback
// single-query probe that excludes CollectionFolder rows.
func (s *Store) ImagesForCollectionFoldersFor(ctx context.Context, subject Subject, ids []string) (map[string][]Image, error) {
	return s.imagesForItemsFor(ctx, subject, ids, false)
}

func (s *Store) imagesForItemsFor(ctx context.Context, subject Subject, ids []string, trySingleQuery bool) (map[string][]Image, error) {
	if len(ids) > 1000 {
		return nil, ErrInvalidInput
	}
	for _, id := range ids {
		if !validImageItemID(id) {
			return nil, ErrInvalidInput
		}
	}
	if trySingleQuery {
		if result, handled, err := s.imagesForItemsSingleQuery(ctx, subject, ids); handled {
			return result, err
		}
	}
	cacheEligible := len(ids) > 0 && subject.ApplicationCredentialID == "" && validSubject(subject)
	var preAuth, preCat int64
	var preStable bool
	if cacheEligible {
		if !trySingleQuery {
			if cached, wantAuth, wantCat, ok := s.nowPlayingCache.lookupImagesCandidate(subject.UserID, ids); ok {
				if curAuth, curCat, epochOK := s.readCurrentAuthAndCatalogEpochs(ctx); epochOK && curAuth == wantAuth && curCat == wantCat {
					return cached, nil
				}
			}
		}
		preAuth, preCat, preStable = s.readAuthAndCatalogFence(ctx)
	}
	tx, access, err := s.beginSubjectRead(ctx, subject)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	result, auth, err := loadAuthorizedItemImagesWithAuth(ctx, tx, access, ids, true, &s.genreCollageCache)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("%w: complete item image batch: %w", ErrUnavailable, err)
	}
	if cacheEligible && preStable && isUnrestrictedAccess(access) &&
		len(auth.entityIDs) == 0 && len(auth.itemLibraries) == len(ids) {
		noCollection := true
		for _, libID := range auth.itemLibraries {
			if libID == collectionLibraryID {
				noCollection = false
				break
			}
		}
		if noCollection {
			if postAuth, postCat, postStable := s.readAuthAndCatalogFence(ctx); postStable && postAuth == preAuth && postCat == preCat {
				s.nowPlayingCache.storeSubject(preAuth, subject.UserID, nowPlayingSubjectEntry{
					allFolders: access.all,
					canPlay:    access.canPlay,
					folders:    access.folders,
				})
				s.nowPlayingCache.storeImages(preCat, auth.itemLibraries, result)
			}
		}
	}
	return result, nil
}

type authorizedImageItems struct {
	allIDs           []string
	nonCollectionIDs []string
	audioIDs         []string
	collageFolderIDs []string
	entityIDs        []int64
	itemLibraries    map[string]string
}

func authorizeImageItems(ctx context.Context, tx pgx.Tx, access libraryAccess, ids []string, includeEntities bool) (authorizedImageItems, error) {
	var auth authorizedImageItems
	if len(ids) == 0 {
		return auth, nil
	}
	if includeEntities {
		for _, id := range ids {
			if parsed, err := strconv.ParseInt(id, 10, 64); err == nil && parsed > 0 && strconv.FormatInt(parsed, 10) == id {
				auth.entityIDs = append(auth.entityIDs, parsed)
			}
		}
	}
	var hasActiveExtra, hasActiveTheme bool
	if err := txQueryRowCached(ctx, tx, true, `SELECT
		EXISTS(SELECT 1 FROM item_extra_resources WHERE resource_item_id = ANY($1::text[]) AND active),
		EXISTS(SELECT 1 FROM item_theme_resources WHERE resource_item_id = ANY($1::text[]) AND active)`, ids).
		Scan(&hasActiveExtra, &hasActiveTheme); err != nil {
		return authorizedImageItems{}, fmt.Errorf("%w: check image resource flags: %w", ErrUnavailable, err)
	}
	parameters := &policySQLParameters{arguments: []any{ids}}
	direct := access.directSQLForResources("i", hasActiveExtra, hasActiveTheme, parameters)
	cacheStmt := access.hasShareablePolicySQL()
	rows, err := txQueryCached(ctx, tx, cacheStmt, `SELECT i.id, i.library_id, i.type, i.is_folder, i.library_id = `+policySQLString(collectionLibraryID)+`
		FROM items i WHERE i.id = ANY($1::text[]) AND `+direct+` ORDER BY i.id`, parameters.arguments...)
	if err != nil {
		return authorizedImageItems{}, fmt.Errorf("%w: authorize item image batch: %w", ErrUnavailable, err)
	}
	defer rows.Close()
	auth.itemLibraries = make(map[string]string, len(ids))
	for rows.Next() {
		var id, libraryID, itemType string
		var isFolder, isCollection bool
		if err := rows.Scan(&id, &libraryID, &itemType, &isFolder, &isCollection); err != nil {
			return authorizedImageItems{}, fmt.Errorf("%w: scan authorized image item: %w", ErrUnavailable, err)
		}
		auth.allIDs = append(auth.allIDs, id)
		auth.itemLibraries[id] = libraryID
		if !isCollection {
			auth.nonCollectionIDs = append(auth.nonCollectionIDs, id)
			if !isFolder && itemType == "Audio" {
				auth.audioIDs = append(auth.audioIDs, id)
			}
		}
		if itemType == "CollectionFolder" {
			auth.collageFolderIDs = append(auth.collageFolderIDs, id)
		}
	}
	if err := rows.Err(); err != nil {
		return authorizedImageItems{}, fmt.Errorf("%w: finish authorized image batch: %w", ErrUnavailable, err)
	}
	return auth, nil
}

// loadAuthorizedItemImages authorizes ids once inside the caller's repeatable-read
// transaction and reuses that exact authorized set across all image layers.
func loadAuthorizedItemImages(ctx context.Context, tx pgx.Tx, access libraryAccess, ids []string, includeEntities bool, caches ...*genreCollageManifestCache) (map[string][]Image, error) {
	result, _, err := loadAuthorizedItemImagesWithAuth(ctx, tx, access, ids, includeEntities, caches...)
	return result, err
}

func loadAuthorizedItemImagesWithAuth(ctx context.Context, tx pgx.Tx, access libraryAccess, ids []string, includeEntities bool, caches ...*genreCollageManifestCache) (map[string][]Image, authorizedImageItems, error) {
	result := make(map[string][]Image)
	if len(ids) == 0 {
		return result, authorizedImageItems{}, nil
	}
	auth, err := authorizeImageItems(ctx, tx, access, ids, includeEntities)
	if err != nil {
		return nil, authorizedImageItems{}, err
	}
	if len(auth.nonCollectionIDs) != 0 {
		rows, err := txQueryCached(ctx, tx, true, "SELECT i.id, "+storedImageColumns+storedImageSource+`
			WHERE i.id = ANY($1::text[])`+strings.Replace(storedImageOrder, " ORDER BY ", " ORDER BY i.id, ", 1),
			auth.nonCollectionIDs)
		if err != nil {
			return nil, authorizedImageItems{}, fmt.Errorf("%w: query item image batch: %w", ErrUnavailable, err)
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			stored, err := scanStoredImage(rows, &id)
			if err != nil {
				return nil, authorizedImageItems{}, err
			}
			result[id] = append(result[id], stored.Image)
		}
		if err := rows.Err(); err != nil {
			return nil, authorizedImageItems{}, fmt.Errorf("%w: read item image batch: %w", ErrUnavailable, err)
		}
		rows.Close()
	}
	if err := mergeAuthorizedEmbeddedImageListing(ctx, tx, auth.audioIDs, result); err != nil {
		return nil, authorizedImageItems{}, err
	}
	if err := mergeAuthorizedProviderImageListing(ctx, tx, auth.nonCollectionIDs, result); err != nil {
		return nil, authorizedImageItems{}, err
	}
	if err := mergeAuthorizedManagedImageListing(ctx, tx, auth.allIDs, result); err != nil {
		return nil, authorizedImageItems{}, err
	}
	if includeEntities && len(auth.entityIDs) != 0 {
		if err := mergeEntityImageListing(ctx, tx, access, ids, result); err != nil {
			return nil, authorizedImageItems{}, err
		}
	}
	if err := mergeAuthorizedCollageImageListing(ctx, tx, access, auth.collageFolderIDs, auth.entityIDs, result, caches...); err != nil {
		return nil, authorizedImageItems{}, err
	}
	return result, auth, nil
}

// OpenImageFor authorizes the item and its image in one policy snapshot before
// any cache hit or filesystem open can expose media artwork.
func (s *Store) OpenImageFor(ctx context.Context, subject Subject, itemID, imageType string, index int) (io.ReadCloser, Image, error) {
	if !validImageItemID(itemID) {
		return nil, Image{}, ErrInvalidInput
	}
	imageType, err := normalizeStoredImageType(imageType, index)
	if err != nil {
		return nil, Image{}, err
	}
	return s.openSidecarImageContentFor(ctx, subject, itemID, imageType, index)
}

// OpenPublicImage is retained for internal source-integrity fixtures. HTTP item
// image handlers must use OpenImageFor so media policies cover cached artwork.
func (s *Store) OpenPublicImage(ctx context.Context, itemID, imageType string, index int) (io.ReadCloser, Image, error) {
	if !validImageItemID(itemID) {
		return nil, Image{}, ErrInvalidInput
	}
	imageType, err := normalizeStoredImageType(imageType, index)
	if err != nil {
		return nil, Image{}, err
	}
	if s == nil || s.pool == nil {
		return nil, Image{}, ErrUnavailable
	}
	return s.openSidecarImageContent(ctx, func(work context.Context) (storedImage, error) {
		stored, err := scanStoredImage(s.pool.QueryRow(work, "SELECT "+storedImageColumns+storedImageSource+`
			WHERE i.id = $1 AND im.image_type = $2 AND im.image_index = $3 AND `+directItemSQL("i"), itemID, imageType, index))
		if errors.Is(err, pgx.ErrNoRows) {
			return storedImage{}, ErrNotFound
		}
		if err != nil {
			return storedImage{}, err
		}
		return stored, nil
	})
}

func scanStoredImage(row rowScanner, prefix ...any) (storedImage, error) {
	var image storedImage
	fields := []any{&image.ImageType, &image.ImageIndex, &image.relativePath,
		&image.identity, &image.Tag, &image.Size, &image.ModifiedAt,
		&image.Width, &image.Height, &image.MIMEType,
		&image.root.id, &image.root.libraryID, &image.root.path,
		&image.root.allowedPath, &image.root.relativePath}
	if err := row.Scan(append(prefix, fields...)...); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return storedImage{}, err
		}
		return storedImage{}, fmt.Errorf("%w: read stored image: %w", ErrUnavailable, err)
	}
	image.ModifiedAt = image.ModifiedAt.UTC()
	if err := validateStoredImage(&image); err != nil {
		return storedImage{}, err
	}
	return image, nil
}

func validateStoredImage(image *storedImage) error {
	canonical, err := normalizeStoredImageType(image.ImageType, image.ImageIndex)
	if err != nil || canonical != image.ImageType || image.identity == "" ||
		image.Size <= 0 || image.Size > storedImageReadLimit || image.ModifiedAt.IsZero() ||
		image.Width <= 0 || image.Height <= 0 || image.Width > 16384 || image.Height > 16384 ||
		int64(image.Width)*int64(image.Height) > 25*1024*1024 {
		return fmt.Errorf("%w: invalid stored image metadata", ErrUnavailable)
	}
	switch image.ImageType {
	case "Primary", "Thumb", "Banner", "Logo", "Art":
		if image.ImageIndex != 0 {
			return fmt.Errorf("%w: invalid stored image index", ErrUnavailable)
		}
	case "Backdrop":
	default:
		return fmt.Errorf("%w: unsupported stored image type", ErrUnavailable)
	}
	digest, err := hex.DecodeString(image.Tag)
	if err != nil || len(digest) != sha256.Size || strings.ToLower(image.Tag) != image.Tag {
		return fmt.Errorf("%w: invalid stored image hash", ErrUnavailable)
	}
	switch image.MIMEType {
	case "image/jpeg", "image/png", "image/gif":
	default:
		return fmt.Errorf("%w: unsupported stored image format", ErrUnavailable)
	}
	path := filepath.FromSlash(image.relativePath)
	if strings.Contains(image.relativePath, `\`) || !validStoredImageRelativePath(path) || filepath.Clean(path) != path {
		return fmt.Errorf("%w: invalid stored image path", ErrUnavailable)
	}
	switch strings.ToLower(filepath.Ext(path)) {
	case ".jpg", ".jpeg", ".png", ".gif":
	default:
		return fmt.Errorf("%w: unsupported stored image extension", ErrUnavailable)
	}
	root := image.root
	if !filepath.IsAbs(root.path) || !filepath.IsAbs(root.allowedPath) ||
		strings.ContainsRune(root.path, '\x00') || strings.ContainsRune(root.allowedPath, '\x00') ||
		hasTraversal(root.path) || hasTraversal(root.allowedPath) ||
		!validStoredImageRelativePath(root.relativePath) ||
		filepath.Clean(root.path) != filepath.Join(root.allowedPath, root.relativePath) {
		return fmt.Errorf("%w: invalid stored image root", ErrUnavailable)
	}
	image.Path = filepath.Join(root.path, path)
	if !pathWithin(root.path, image.Path) {
		return fmt.Errorf("%w: stored image is outside its root", ErrUnavailable)
	}
	image.Filename = filepath.Base(path)
	return nil
}

func validStoredImageRelativePath(path string) bool {
	return path != "" && !strings.ContainsRune(path, '\x00') &&
		filepath.IsLocal(path) && !hasTraversal(path)
}

func validImageItemID(id string) bool {
	return strings.TrimSpace(id) != "" && !strings.ContainsRune(id, '\x00')
}

func normalizeStoredImageType(value string, index int) (string, error) {
	if index < 0 || index > 31 {
		return "", ErrInvalidInput
	}
	var canonical string
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "primary":
		canonical = "Primary"
	case "backdrop":
		canonical = "Backdrop"
	case "thumb":
		canonical = "Thumb"
	case "banner":
		canonical = "Banner"
	case "logo":
		canonical = "Logo"
	case "art", "clearart":
		canonical = "Art"
	case "disc":
		canonical = "Disc"
	case "box":
		canonical = "Box"
	case "boxrear":
		canonical = "BoxRear"
	case "menu":
		canonical = "Menu"
	case "screenshot":
		canonical = "Screenshot"
	default:
		return "", ErrInvalidInput
	}
	return canonical, nil
}

func (s *Store) readStoredImageBytes(ctx context.Context, image storedImage) (_ []byte, resultErr error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	root, err := s.openLibraryRoot(image.root)
	if err != nil {
		return nil, err
	}
	defer func() { resultErr = errors.Join(resultErr, closePrimarySidecarResource(ctx, root)) }()
	path := filepath.FromSlash(image.relativePath)
	parent, err := openRegisteredRoot(root, filepath.Dir(path))
	if err != nil {
		return nil, fmt.Errorf("%w: image directory cannot be opened safely", ErrUnavailable)
	}
	defer func() { resultErr = errors.Join(resultErr, closePrimarySidecarResource(ctx, parent)) }()
	file, err := openScanFile(parent, filepath.Base(path))
	if err != nil {
		return nil, fmt.Errorf("%w: indexed image cannot be opened safely", ErrUnavailable)
	}
	defer func() { resultErr = errors.Join(resultErr, closePrimarySidecarResource(ctx, file)) }()
	opened, err := file.Stat()
	if err != nil || !image.matchesFile(opened) {
		return nil, fmt.Errorf("%w: indexed image changed before reading", ErrUnavailable)
	}
	var buf bytes.Buffer
	buf.Grow(int(image.Size))
	count, err := io.Copy(&buf, io.LimitReader(imageContextReader{ctx: ctx, reader: file}, storedImageReadLimit+1))
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("%w: indexed image cannot be read", ErrUnavailable)
	}
	if count != image.Size || count > storedImageReadLimit {
		return nil, fmt.Errorf("%w: indexed image size changed while reading", ErrUnavailable)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func (image storedImage) matchesFile(info os.FileInfo) bool {
	return info != nil && info.Mode().IsRegular() && info.Size() > 0 &&
		info.Size() <= storedImageReadLimit && info.Size() == image.Size &&
		image.identity != "" && samePersistedFileIdentity(info, image.identity) &&
		catalogModifiedTime(info).Equal(image.ModifiedAt)
}

type imageContextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (reader imageContextReader) Read(data []byte) (int, error) {
	if err := reader.ctx.Err(); err != nil {
		return 0, err
	}
	return reader.reader.Read(data)
}
