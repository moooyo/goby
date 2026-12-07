package library

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/moooyo/goby/internal/artwork"
	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/providers"
)

const maxProviderImageCacheBytes int64 = 512 << 20
const maxProviderImageCacheEntries int64 = 10000

type ProviderImageResult struct {
	Provider   string `json:"Provider"`
	ProviderID string `json:"ProviderId"`
	ImageID    string `json:"ImageId"`
	ImageType  string `json:"ImageType"`
	ImageIndex int    `json:"ImageIndex"`
	Width      int    `json:"Width"`
	Height     int    `json:"Height"`
	Tag        string `json:"Tag"`
}

func (s *Store) SelectProviderImage(ctx context.Context, actor identity.Principal, itemID, revision string, selected providers.RemoteImage, index int, data []byte) (ProviderImageResult, error) {
	if !validMetadataActor(actor) {
		return ProviderImageResult{}, ErrForbidden
	}
	imageType, err := normalizeStoredImageType(selected.ImageType, index)
	if err != nil || (imageType != "Backdrop" && index != 0) || selected.Provider != "tmdb" || !metadataIdentifier(selected.ID) || !metadataIdentifier(selected.ImageID) || len(data) == 0 || int64(len(data)) > storedImageReadLimit {
		return ProviderImageResult{}, ErrInvalidInput
	}
	info, err := artwork.InspectContext(ctx, bytes.NewReader(data))
	if err != nil {
		return ProviderImageResult{}, fmt.Errorf("%w: provider image is invalid", ErrInvalidInput)
	}
	tx, err := s.beginOwnedTx(ctx)
	if err != nil {
		return ProviderImageResult{}, err
	}
	defer rollback(tx)
	if err := lockMetadataActor(ctx, tx, actor); err != nil {
		return ProviderImageResult{}, err
	}
	record, err := readProviderMetadataTarget(ctx, tx, itemID, true)
	if err != nil {
		return ProviderImageResult{}, err
	}
	if revision != strconv.FormatInt(record.revision, 10) || selected.Type != record.itemType {
		return ProviderImageResult{}, ErrRevisionConflict
	}
	var bytesUsed, entries, previous int64
	if err := tx.QueryRow(ctx, `SELECT COALESCE(sum(octet_length(content)),0),count(*) FROM item_provider_images`).Scan(&bytesUsed, &entries); err != nil {
		return ProviderImageResult{}, err
	}
	if err := tx.QueryRow(ctx, `SELECT COALESCE((SELECT octet_length(content) FROM item_provider_images WHERE item_id=$1 AND image_type=$2 AND image_index=$3),0)`, itemID, imageType, index).Scan(&previous); err != nil {
		return ProviderImageResult{}, err
	}
	if bytesUsed-previous+int64(len(data)) > maxProviderImageCacheBytes || (previous == 0 && entries >= maxProviderImageCacheEntries) {
		return ProviderImageResult{}, fmt.Errorf("%w: provider image cache is full; run cache maintenance", ErrUnavailable)
	}
	before, err := readAuxiliaryCatalogSnapshot(ctx, tx, []string{itemID})
	if err != nil {
		return ProviderImageResult{}, err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO item_provider_images(item_id,image_type,image_index,provider,provider_id,image_id,content,mime_type,width,height,source_hash)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11) ON CONFLICT(item_id,image_type,image_index) DO UPDATE SET provider=excluded.provider,provider_id=excluded.provider_id,image_id=excluded.image_id,content=excluded.content,mime_type=excluded.mime_type,width=excluded.width,height=excluded.height,source_hash=excluded.source_hash,fetched_at=clock_timestamp()`, itemID, imageType, index, selected.Provider, selected.ID, selected.ImageID, data, info.MIMEType, info.Width, info.Height, info.Tag); err != nil {
		return ProviderImageResult{}, err
	}
	change := CatalogChange{Kind: CatalogUpdated, ItemID: itemID, LibraryID: record.libraryID, ParentID: record.parentID, IsFolder: record.isFolder}
	if item, exists := before.items[itemID]; exists && !item.ordinary {
		change.ParentID = ""
	}
	if err := recordCatalogChanges(tx, change); err != nil {
		return ProviderImageResult{}, err
	}
	if err := before.record(ctx, tx, nil); err != nil {
		return ProviderImageResult{}, err
	}
	if err := authorizeMetadataActor(ctx, tx, actor); err != nil {
		return ProviderImageResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return ProviderImageResult{}, err
	}
	return ProviderImageResult{Provider: selected.Provider, ProviderID: selected.ID, ImageID: selected.ImageID, ImageType: imageType, ImageIndex: index, Width: info.Width, Height: info.Height, Tag: info.Tag}, nil
}

// ReplaceProviderImageArtwork explicitly replaces one effective image through
// managed artwork. Both editor revisions are checked in the publication
// transaction, and the other images of the same type retain their bytes.
func (s *Store) ReplaceProviderImageArtwork(ctx context.Context, actor identity.Principal, itemID, metadataRevision, artworkRevision string, selected providers.RemoteImage, index int, data []byte) (ProviderImageResult, ArtworkCollection, error) {
	if !validMetadataActor(actor) {
		return ProviderImageResult{}, ArtworkCollection{}, ErrForbidden
	}
	imageType, err := normalizeStoredImageType(selected.ImageType, index)
	if err != nil || (imageType != "Backdrop" && index != 0) || selected.Provider != "tmdb" || !metadataIdentifier(selected.ID) || !metadataIdentifier(selected.ImageID) || metadataRevision == "" || artworkRevision == "" {
		return ProviderImageResult{}, ArtworkCollection{}, ErrInvalidInput
	}
	collection, err := s.mutateArtworkWithMetadata(ctx, actor, identity.AdministratorNative, ArtworkTarget{ItemID: itemID}, artworkRevision, imageType, "upload", index, nil, data,
		&artworkMetadataPrecondition{revision: metadataRevision, itemType: selected.Type})
	if err != nil {
		return ProviderImageResult{}, ArtworkCollection{}, err
	}
	for _, image := range collection.Items {
		if image.ImageType == imageType && image.ImageIndex == index {
			return ProviderImageResult{Provider: selected.Provider, ProviderID: selected.ID, ImageID: selected.ImageID,
				ImageType: imageType, ImageIndex: index, Width: image.Width, Height: image.Height, Tag: image.Tag}, collection, nil
		}
	}
	return ProviderImageResult{}, ArtworkCollection{}, ErrUnavailable
}

var inspectImageSingleQuerySQL = `SELECT
	u.is_administrator, u.is_disabled, u.policy,
	i.id, i.library_id,
	CASE WHEN i.id IS NULL THEN false ELSE NOT (` + ordinaryItemSQL("i") + `) END AS non_ordinary,
	CASE WHEN i.id IS NULL THEN false ELSE EXISTS (SELECT 1 FROM artwork_state a WHERE a.item_id = i.id) END AS has_managed,
	pi.image_type, pi.image_index, pi.mime_type, pi.width, pi.height,
	octet_length(pi.content), pi.source_hash, pi.fetched_at,
	si.image_type, si.image_index, si.relative_path,
	si.file_identity, si.source_hash, si.file_size, si.modified_at,
	si.width, si.height, si.mime_type,
	sr.id, sr.library_id, sr.path, sr.allowed_path, sr.relative_path
FROM users u
LEFT JOIN items i ON i.id = $2
LEFT JOIN item_provider_images pi
	ON pi.item_id = i.id AND pi.image_type = $3 AND pi.image_index = $4
LEFT JOIN item_images si
	ON si.item_id = i.id AND si.image_type = $3 AND si.image_index = $4
LEFT JOIN library_roots sr
	ON sr.id = si.root_id AND sr.id = i.root_id AND sr.library_id = i.library_id
WHERE u.id = $1`

type imageSessionCacheKey struct {
	tokenDigest [32]byte
	localPeer   bool
}

type imageSessionCacheEntry struct {
	userID     string
	allFolders bool
	folders    []string
	expiresAt  time.Time
	touchDueAt time.Time
}

type imageDescriptorCacheKey struct {
	itemID    string
	imageType string
	index     int
}

type imageDescriptorCacheEntry struct {
	libraryID string
	image     Image
}

// imageTokenInspectCache stores linearizable, epoch-validated artwork session
// auth (keyed by token, validated by auth_epoch) and item image descriptors
// (keyed by item/type/index, validated by catalog_epoch) separately so cache
// memory scales as O(users + items) rather than O(users * items). Entries are
// populated only when the reading snapshot observes zero concurrent uncommitted
// writers (xmin == xmax) and identical pre/post epochs.
type imageTokenInspectCache struct {
	mu          sync.RWMutex
	authEpoch   int64
	sessions    map[imageSessionCacheKey]imageSessionCacheEntry
	catEpoch    int64
	descriptors map[imageDescriptorCacheKey]imageDescriptorCacheEntry
}

const (
	maxImageSessionCacheEntries    = 4096
	maxImageDescriptorCacheEntries = 16384
)

func (c *imageTokenInspectCache) lookupCandidates(
	sessKey imageSessionCacheKey, descKey imageDescriptorCacheKey, now time.Time,
) (imageSessionCacheEntry, imageDescriptorCacheEntry, int64, int64, bool) {
	if c == nil {
		return imageSessionCacheEntry{}, imageDescriptorCacheEntry{}, 0, 0, false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.sessions == nil || c.descriptors == nil {
		return imageSessionCacheEntry{}, imageDescriptorCacheEntry{}, 0, 0, false
	}
	sess, ok := c.sessions[sessKey]
	if !ok || !now.Before(sess.expiresAt) || !now.Before(sess.touchDueAt) {
		return imageSessionCacheEntry{}, imageDescriptorCacheEntry{}, 0, 0, false
	}
	desc, ok := c.descriptors[descKey]
	if !ok {
		return imageSessionCacheEntry{}, imageDescriptorCacheEntry{}, 0, 0, false
	}
	return sess, desc, c.authEpoch, c.catEpoch, true
}

func (c *imageTokenInspectCache) storeSession(authEpoch int64, key imageSessionCacheKey, entry imageSessionCacheEntry) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if authEpoch < c.authEpoch {
		return
	}
	if authEpoch > c.authEpoch || c.sessions == nil || len(c.sessions) >= maxImageSessionCacheEntries {
		c.authEpoch = authEpoch
		c.sessions = make(map[imageSessionCacheKey]imageSessionCacheEntry, 64)
	}
	c.sessions[key] = entry
}

func (c *imageTokenInspectCache) storeDescriptor(catEpoch int64, key imageDescriptorCacheKey, entry imageDescriptorCacheEntry) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if catEpoch < c.catEpoch {
		return
	}
	if catEpoch > c.catEpoch || c.descriptors == nil || len(c.descriptors) >= maxImageDescriptorCacheEntries {
		c.catEpoch = catEpoch
		c.descriptors = make(map[imageDescriptorCacheKey]imageDescriptorCacheEntry, 64)
	}
	c.descriptors[key] = entry
}

const readAuthAndCatalogEpochSQL = `SELECT
	(SELECT last_value FROM runtime_invalidation_epochs_auth_epoch_seq),
	(SELECT last_value FROM runtime_invalidation_epochs_catalog_epoch_seq)`

func buildInspectImageByTokenSQL(localPeer bool) string {
	localAuthClause := ""
	if !localPeer {
		localAuthClause = "\n\tAND NOT a.local_auth"
	}
	return `WITH pre_ep AS MATERIALIZED (
	SELECT
		(SELECT last_value FROM runtime_invalidation_epochs_auth_epoch_seq) AS pre_auth,
		(SELECT last_value FROM runtime_invalidation_epochs_catalog_epoch_seq) AS pre_cat
)
SELECT
	u.id, u.is_administrator, u.policy,
	a.device_id,
	a.expires_at,
	a.last_seen_at,
	(a.last_seen_at IS NULL OR a.last_seen_at <= clock_timestamp() - interval '15 seconds') AS touch_due,
	clock_timestamp(),
	i.id, i.library_id,
	CASE WHEN i.id IS NULL THEN false ELSE NOT (` + ordinaryItemSQL("i") + `) END AS non_ordinary,
	CASE WHEN i.id IS NULL THEN false ELSE EXISTS (SELECT 1 FROM artwork_state st WHERE st.item_id = i.id) END AS has_managed,
	pi.image_type, pi.image_index, pi.mime_type, pi.width, pi.height,
	octet_length(pi.content), pi.source_hash, pi.fetched_at,
	si.image_type, si.image_index, si.relative_path,
	si.file_identity, si.source_hash, si.file_size, si.modified_at,
	si.width, si.height, si.mime_type,
	sr.id, sr.library_id, sr.path, sr.allowed_path, sr.relative_path,
	pre_ep.pre_auth, pre_ep.pre_cat,
	(SELECT last_value FROM runtime_invalidation_epochs_auth_epoch_seq),
	(SELECT last_value FROM runtime_invalidation_epochs_catalog_epoch_seq),
	(pg_snapshot_xmin(pg_current_snapshot()) = pg_snapshot_xmax(pg_current_snapshot()))
FROM pre_ep
CROSS JOIN sessions a
JOIN users u ON u.id = a.user_id AND NOT u.is_disabled
LEFT JOIN items i ON i.id = $2
LEFT JOIN item_provider_images pi
	ON pi.item_id = i.id AND pi.image_type = $3 AND pi.image_index = $4
LEFT JOIN item_images si
	ON si.item_id = i.id AND si.image_type = $3 AND si.image_index = $4
LEFT JOIN library_roots sr
	ON sr.id = si.root_id AND sr.id = i.root_id AND sr.library_id = i.library_id
WHERE a.token_hash = $1
	AND a.kind = 'emby'
	AND a.revoked_at IS NULL
	AND a.expires_at > clock_timestamp()` + localAuthClause
}

var (
	inspectImageByTokenLocalSQL  = buildInspectImageByTokenSQL(true)
	inspectImageByTokenRemoteSQL = buildInspectImageByTokenSQL(false)
)

// InspectImageByToken collapses Emby session authentication, policy validation,
// and indexed provider/sidecar image descriptor inspection into one flat
// statement-cached read-only query, backed by a linearizable (auth_epoch,
// catalog_epoch)-validated cache. Any non-standard case (invalid/application
// credentials, session touch due, restricted policy, collection/entity/extra/
// theme/managed/embedded/collage artwork) returns handled=false, err=nil so the
// HTTP handler delegates cleanly to requireEmby + embyImage.
func (s *Store) InspectImageByToken(ctx context.Context, tokenDigest [32]byte, peerIP, itemID, imageType string, index int) (Image, string, bool, error) {
	if s == nil || s.pool == nil || !validImageItemID(itemID) {
		return Image{}, "", false, nil
	}
	normalizedType, err := normalizeStoredImageType(imageType, index)
	if err != nil {
		return Image{}, "", false, nil
	}
	localPeer := identity.IsLocalPeer(peerIP)
	cacheStmt := usePoolCachedStatement(s.pool)
	sessKey := imageSessionCacheKey{tokenDigest: tokenDigest, localPeer: localPeer}
	descKey := imageDescriptorCacheKey{itemID: itemID, imageType: normalizedType, index: index}
	if sess, desc, wantAuth, wantCat, ok := s.imageTokenCache.lookupCandidates(sessKey, descKey, time.Now()); ok {
		var curAuth, curCat int64
		var epochRow pgx.Row
		if cacheStmt {
			epochRow = s.pool.QueryRow(ctx, readAuthAndCatalogEpochSQL, pgx.QueryExecModeCacheStatement)
		} else {
			epochRow = s.pool.QueryRow(ctx, readAuthAndCatalogEpochSQL)
		}
		if err := epochRow.Scan(&curAuth, &curCat); err == nil && curAuth == wantAuth && curCat == wantCat {
			if !sess.allFolders && !slices.Contains(sess.folders, desc.libraryID) {
				return Image{}, sess.userID, true, ErrNotFound
			}
			return desc.image, sess.userID, true, nil
		}
	}
	querySQL := inspectImageByTokenRemoteSQL
	if localPeer {
		querySQL = inspectImageByTokenLocalSQL
	}
	var (
		userID            string
		administrator     bool
		policyRaw         []byte
		deviceID          string
		expiresAt         *time.Time
		lastSeenAt        *time.Time
		touchDue          bool
		observedAt        time.Time
		foundItemID       *string
		itemLibraryID     *string
		nonOrdinary       bool
		hasManaged        bool
		piType            *string
		piIndex           *int
		piMIME            *string
		piWidth, piHeight *int
		piSize            *int64
		piTag             *string
		piFetchedAt       *time.Time
		siType            *string
		siIndex           *int
		siRelPath         *string
		siIdentity        *string
		siTag             *string
		siSize            *int64
		siModAt           *time.Time
		siWidth, siHeight *int
		siMIME            *string
		srID              *string
		srLibraryID       *string
		srPath            *string
		srAllowedPath     *string
		srRelPath         *string
		preAuth, preCat   int64
		postAuth, postCat int64
		snapshotClean     bool
	)
	var row pgx.Row
	if cacheStmt {
		row = s.pool.QueryRow(ctx, querySQL, pgx.QueryExecModeCacheStatement, tokenDigest[:], itemID, normalizedType, index)
	} else {
		row = s.pool.QueryRow(ctx, querySQL, tokenDigest[:], itemID, normalizedType, index)
	}
	err = row.Scan(
		&userID, &administrator, &policyRaw,
		&deviceID, &expiresAt, &lastSeenAt, &touchDue, &observedAt,
		&foundItemID, &itemLibraryID, &nonOrdinary, &hasManaged,
		&piType, &piIndex, &piMIME, &piWidth, &piHeight, &piSize, &piTag, &piFetchedAt,
		&siType, &siIndex, &siRelPath, &siIdentity, &siTag, &siSize, &siModAt, &siWidth, &siHeight, &siMIME,
		&srID, &srLibraryID, &srPath, &srAllowedPath, &srRelPath,
		&preAuth, &preCat, &postAuth, &postCat, &snapshotClean,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return Image{}, "", false, nil
	}
	if err != nil {
		return Image{}, "", false, nil
	}
	if touchDue {
		return Image{}, "", false, nil
	}
	runtimePolicy, lockedOut, err := identity.ParseRuntimePolicyWithLockout(policyRaw)
	if err != nil || lockedOut ||
		!runtimePolicy.AllowsDevice(deviceID) ||
		!runtimePolicy.AllowsAccessAt(observedAt) ||
		(!runtimePolicy.EnableRemoteAccess && !localPeer) {
		return Image{}, "", false, nil
	}
	access, err := parseLibraryPolicy(policyRaw)
	if err != nil {
		return Image{}, "", false, nil
	}
	access.userID, access.administrator = userID, administrator
	if administrator {
		access.all = true
	}
	p := access.policy
	if len(p.ExcludedSubFolders) != 0 || p.MaxParentalRating != nil || len(p.BlockUnratedItems) != 0 ||
		len(p.BlockedTags) != 0 || len(p.IncludeTags) != 0 {
		return Image{}, "", false, nil
	}
	if foundItemID == nil || (!access.all && *itemLibraryID != collectionLibraryID && !slices.Contains(access.folders, *itemLibraryID)) {
		if id, parseErr := strconv.ParseInt(itemID, 10, 64); parseErr == nil && id > 0 {
			return Image{}, "", false, nil
		}
		return Image{}, userID, true, ErrNotFound
	}
	if *itemLibraryID == collectionLibraryID || nonOrdinary || hasManaged {
		return Image{}, "", false, nil
	}
	maybeCache := func(img Image) {
		if !snapshotClean {
			return
		}
		if preAuth == postAuth && len(runtimePolicy.AccessSchedules) == 0 && expiresAt != nil && lastSeenAt != nil {
			s.imageTokenCache.storeSession(preAuth, sessKey, imageSessionCacheEntry{
				userID:     userID,
				allFolders: access.all,
				folders:    slices.Clone(access.folders),
				expiresAt:  expiresAt.Add(-time.Second),
				touchDueAt: lastSeenAt.Add(14 * time.Second),
			})
		}
		if preCat == postCat && itemLibraryID != nil {
			s.imageTokenCache.storeDescriptor(preCat, descKey, imageDescriptorCacheEntry{
				libraryID: *itemLibraryID,
				image:     img,
			})
		}
	}
	if piType != nil {
		if piSize == nil || *piSize <= 0 || *piSize > storedImageReadLimit || piTag == nil || *piTag == "" ||
			piIndex == nil || piMIME == nil || piWidth == nil || piHeight == nil || piFetchedAt == nil {
			return Image{}, userID, true, ErrUnavailable
		}
		img := Image{
			ImageType:  *piType,
			ImageIndex: *piIndex,
			MIMEType:   *piMIME,
			Width:      *piWidth,
			Height:     *piHeight,
			Size:       *piSize,
			Tag:        *piTag,
			ModifiedAt: *piFetchedAt,
		}
		maybeCache(img)
		return img, userID, true, nil
	}
	if siType != nil && srID != nil {
		if siIndex == nil || siRelPath == nil || siIdentity == nil || siTag == nil || siSize == nil ||
			siModAt == nil || siWidth == nil || siHeight == nil || siMIME == nil ||
			srLibraryID == nil || srPath == nil || srAllowedPath == nil || srRelPath == nil {
			return Image{}, userID, true, fmt.Errorf("%w: read stored image: unexpected null column", ErrUnavailable)
		}
		stored := storedImage{
			Image: Image{
				ImageType:  *siType,
				ImageIndex: *siIndex,
				Tag:        *siTag,
				Size:       *siSize,
				ModifiedAt: siModAt.UTC(),
				Width:      *siWidth,
				Height:     *siHeight,
				MIMEType:   *siMIME,
			},
			relativePath: *siRelPath,
			identity:     *siIdentity,
			root: libraryRoot{
				id:           *srID,
				libraryID:    *srLibraryID,
				path:         *srPath,
				allowedPath:  *srAllowedPath,
				relativePath: *srRelPath,
			},
		}
		if err := validateStoredImage(&stored); err != nil {
			return Image{}, userID, true, err
		}
		maybeCache(stored.Image)
		return stored.Image, userID, true, nil
	}
	return Image{}, "", false, nil
}

// inspectImageSingleQuery collapses user authorization, item visibility check,
// managed-artwork presence check, and provider/sidecar image descriptor lookup
// into one atomic auto-commit SELECT for unrestricted standard users. Restricted
// policies, collections, auxiliary resources, managed artwork, and embedded
// audio artwork fall back transparently to the full transactional path.
func (s *Store) inspectImageSingleQuery(ctx context.Context, subject Subject, itemID, imageType string, index int) (Image, bool, bool, error) {
	if !validSubject(subject) {
		return Image{}, true, true, ErrInvalidInput
	}
	if s == nil || s.pool == nil {
		return Image{}, true, true, ErrUnavailable
	}
	var (
		administrator, disabled bool
		policyRaw               []byte
		foundItemID             *string
		itemLibraryID           *string
		nonOrdinary             bool
		hasManaged              bool
		piType                  *string
		piIndex                 *int
		piMIME                  *string
		piWidth, piHeight       *int
		piSize                  *int64
		piTag                   *string
		piFetchedAt             *time.Time
		siType                  *string
		siIndex                 *int
		siRelPath               *string
		siIdentity              *string
		siTag                   *string
		siSize                  *int64
		siModAt                 *time.Time
		siWidth, siHeight       *int
		siMIME                  *string
		srID                    *string
		srLibraryID             *string
		srPath                  *string
		srAllowedPath           *string
		srRelPath               *string
	)
	var row pgx.Row
	if usePoolCachedStatement(s.pool) {
		row = s.pool.QueryRow(ctx, inspectImageSingleQuerySQL, pgx.QueryExecModeCacheStatement, subject.UserID, itemID, imageType, index)
	} else {
		row = s.pool.QueryRow(ctx, inspectImageSingleQuerySQL, subject.UserID, itemID, imageType, index)
	}
	err := row.Scan(
		&administrator, &disabled, &policyRaw,
		&foundItemID, &itemLibraryID, &nonOrdinary, &hasManaged,
		&piType, &piIndex, &piMIME, &piWidth, &piHeight, &piSize, &piTag, &piFetchedAt,
		&siType, &siIndex, &siRelPath, &siIdentity, &siTag, &siSize, &siModAt, &siWidth, &siHeight, &siMIME,
		&srID, &srLibraryID, &srPath, &srAllowedPath, &srRelPath,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return Image{}, true, true, ErrForbidden
	}
	if err != nil {
		return Image{}, true, true, fmt.Errorf("%w: inspect image: %w", ErrUnavailable, err)
	}
	if disabled {
		return Image{}, true, true, ErrForbidden
	}
	access, err := parseLibraryPolicy(policyRaw)
	if err != nil {
		return Image{}, true, true, err
	}
	access.userID, access.administrator = subject.UserID, administrator
	if administrator {
		access.all = true
	}
	p := access.policy
	if len(p.ExcludedSubFolders) != 0 || p.MaxParentalRating != nil || len(p.BlockUnratedItems) != 0 ||
		len(p.BlockedTags) != 0 || len(p.IncludeTags) != 0 {
		return Image{}, false, false, nil
	}
	if foundItemID == nil || (!access.all && *itemLibraryID != collectionLibraryID && !slices.Contains(access.folders, *itemLibraryID)) {
		if id, parseErr := strconv.ParseInt(itemID, 10, 64); parseErr == nil && id > 0 {
			return Image{}, false, true, nil
		}
		return Image{}, true, true, ErrNotFound
	}
	if *itemLibraryID == collectionLibraryID || nonOrdinary || hasManaged {
		return Image{}, false, false, nil
	}
	if piType != nil {
		if piSize == nil || *piSize <= 0 || *piSize > storedImageReadLimit || piTag == nil || *piTag == "" ||
			piIndex == nil || piMIME == nil || piWidth == nil || piHeight == nil || piFetchedAt == nil {
			return Image{}, true, true, ErrUnavailable
		}
		return Image{
			ImageType:  *piType,
			ImageIndex: *piIndex,
			MIMEType:   *piMIME,
			Width:      *piWidth,
			Height:     *piHeight,
			Size:       *piSize,
			Tag:        *piTag,
			ModifiedAt: *piFetchedAt,
		}, true, true, nil
	}
	if siType != nil && srID != nil {
		if siIndex == nil || siRelPath == nil || siIdentity == nil || siTag == nil || siSize == nil ||
			siModAt == nil || siWidth == nil || siHeight == nil || siMIME == nil ||
			srLibraryID == nil || srPath == nil || srAllowedPath == nil || srRelPath == nil {
			return Image{}, true, true, fmt.Errorf("%w: read stored image: unexpected null column", ErrUnavailable)
		}
		stored := storedImage{
			Image: Image{
				ImageType:  *siType,
				ImageIndex: *siIndex,
				Tag:        *siTag,
				Size:       *siSize,
				ModifiedAt: siModAt.UTC(),
				Width:      *siWidth,
				Height:     *siHeight,
				MIMEType:   *siMIME,
			},
			relativePath: *siRelPath,
			identity:     *siIdentity,
			root: libraryRoot{
				id:           *srID,
				libraryID:    *srLibraryID,
				path:         *srPath,
				allowedPath:  *srAllowedPath,
				relativePath: *srRelPath,
			},
		}
		if err := validateStoredImage(&stored); err != nil {
			return Image{}, true, true, err
		}
		return stored.Image, true, true, nil
	}
	if s.metadataStore != nil && imageType == "Primary" && index == 0 {
		return Image{}, false, false, nil
	}
	return Image{}, false, true, nil
}

// InspectImageFor authorizes access to an item's image and returns its indexed
// descriptor from Postgres without fetching stored image blobs or opening
// sidecar files on media roots. It returns fast=false for entity, embedded, or
// generated collage sources that require full source opening.
func (s *Store) InspectImageFor(ctx context.Context, subject Subject, itemID, imageType string, index int) (Image, bool, error) {
	if !validImageItemID(itemID) {
		return Image{}, true, ErrInvalidInput
	}
	imageType, err := normalizeStoredImageType(imageType, index)
	if err != nil {
		return Image{}, true, err
	}
	if subject.ApplicationCredentialID == "" {
		if source, fast, handled, err := s.inspectImageSingleQuery(ctx, subject, itemID, imageType, index); handled {
			return source, fast, err
		}
	}
	tx, access, err := s.beginSubjectRead(ctx, subject)
	if err != nil {
		return Image{}, true, err
	}
	defer rollback(tx)
	if _, err := readQueryParent(ctx, tx, itemID, access); err != nil {
		if id, parseErr := strconv.ParseInt(itemID, 10, 64); errors.Is(err, ErrNotFound) && parseErr == nil && id > 0 {
			return Image{}, false, nil
		}
		return Image{}, true, err
	}
	managed, ownsType, err := artwork.ReadManagedImageMeta(ctx, tx, artwork.Target{Kind: "item", ID: itemID}, imageType, index)
	if err != nil {
		return Image{}, true, err
	}
	if ownsType {
		if managed.Tag == "" {
			return Image{}, true, ErrNotFound
		}
		if err := tx.Commit(ctx); err != nil {
			return Image{}, true, err
		}
		return imageFromManaged(managed), true, nil
	}
	var source Image
	err = tx.QueryRow(ctx, `SELECT im.image_type,im.image_index,im.mime_type,im.width,im.height,octet_length(im.content),im.source_hash,im.fetched_at FROM item_provider_images im JOIN items i ON i.id=im.item_id WHERE i.id=$1 AND im.image_type=$2 AND im.image_index=$3 AND ($4::boolean OR i.library_id=ANY($5::text[])) AND `+access.directSQL("i"), itemID, imageType, index, access.all, access.folders).Scan(&source.ImageType, &source.ImageIndex, &source.MIMEType, &source.Width, &source.Height, &source.Size, &source.Tag, &source.ModifiedAt)
	if err == nil {
		if source.Size <= 0 || source.Size > storedImageReadLimit || source.Tag == "" {
			return Image{}, true, ErrUnavailable
		}
		if err := tx.Commit(ctx); err != nil {
			return Image{}, true, err
		}
		return source, true, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return Image{}, true, fmt.Errorf("%w: inspect selected artwork", ErrUnavailable)
	}
	stored, err := scanStoredImage(tx.QueryRow(ctx, "SELECT "+storedImageColumns+storedImageSource+`
		WHERE i.id=$1 AND im.image_type=$2 AND im.image_index=$3 AND `+access.directSQL("i"), itemID, imageType, index))
	if err == nil {
		if err := tx.Commit(ctx); err != nil {
			return Image{}, true, err
		}
		return stored.Image, true, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return Image{}, true, err
	}
	if s.metadataStore != nil && imageType == "Primary" && index == 0 {
		embedded, embedErr := scanEmbeddedArtworkImage(tx.QueryRow(ctx, `SELECT `+embeddedArtworkColumns+`
			FROM item_embedded_artwork e JOIN items i ON i.id=e.item_id WHERE i.id=$1 AND `+embeddedArtworkCurrentSQL, itemID))
		if embedErr == nil {
			if err := tx.Commit(ctx); err != nil {
				return Image{}, true, err
			}
			return embedded, true, nil
		}
		if !errors.Is(embedErr, pgx.ErrNoRows) {
			return Image{}, true, embedErr
		}
	}
	return Image{}, false, nil
}

// OpenImageContentFor checks current policy in the same transaction as reading
// selected online bytes; local artwork continues through its descriptor checks.
func (s *Store) OpenImageContentFor(ctx context.Context, subject Subject, itemID, imageType string, index int) (io.ReadCloser, Image, error) {
	if !validImageItemID(itemID) {
		return nil, Image{}, ErrInvalidInput
	}
	imageType, err := normalizeStoredImageType(imageType, index)
	if err != nil {
		return nil, Image{}, err
	}
	tx, access, err := s.beginSubjectRead(ctx, subject)
	if err != nil {
		return nil, Image{}, err
	}
	defer rollback(tx)
	if _, err := readQueryParent(ctx, tx, itemID, access); err != nil {
		if id, parseErr := strconv.ParseInt(itemID, 10, 64); errors.Is(err, ErrNotFound) && parseErr == nil && id > 0 {
			rollback(tx)
			return s.OpenEntityImageFor(ctx, subject, id, imageType, index)
		}
		return nil, Image{}, err
	}
	managed, ownsType, err := artwork.ReadManagedImage(ctx, tx, artwork.Target{Kind: "item", ID: itemID}, imageType, index)
	if err != nil {
		return nil, Image{}, err
	}
	if ownsType {
		if managed.Tag == "" {
			return nil, Image{}, ErrNotFound
		}
		if err := tx.Commit(ctx); err != nil {
			return nil, Image{}, err
		}
		return io.NopCloser(bytes.NewReader(managed.Content)), imageFromManaged(managed), nil
	}
	var data []byte
	var source Image
	err = tx.QueryRow(ctx, `SELECT im.content,im.image_type,im.image_index,im.mime_type,im.width,im.height,im.source_hash,im.fetched_at FROM item_provider_images im JOIN items i ON i.id=im.item_id WHERE i.id=$1 AND im.image_type=$2 AND im.image_index=$3 AND ($4::boolean OR i.library_id=ANY($5::text[])) AND `+access.directSQL("i"), itemID, imageType, index, access.all, access.folders).Scan(&data, &source.ImageType, &source.ImageIndex, &source.MIMEType, &source.Width, &source.Height, &source.Tag, &source.ModifiedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		rollback(tx)
		file, image, err := s.openSidecarImageContentFor(ctx, subject, itemID, imageType, index)
		if !errors.Is(err, ErrNotFound) {
			return file, image, err
		}
		embedded, image, err := s.OpenEmbeddedImageFor(ctx, subject, itemID, imageType, index)
		if !errors.Is(err, ErrNotFound) {
			return embedded, image, err
		}
		if imageType == "Primary" && index == 0 {
			return s.openCollageFor(ctx, subject, ArtworkTarget{ItemID: itemID})
		}
		return nil, Image{}, ErrNotFound
	}
	if err != nil {
		return nil, Image{}, fmt.Errorf("%w: read selected artwork", ErrUnavailable)
	}
	if len(data) == 0 || int64(len(data)) > storedImageReadLimit || source.Tag == "" {
		return nil, Image{}, ErrUnavailable
	}
	source.Size = int64(len(data))
	if err := tx.Commit(ctx); err != nil {
		return nil, Image{}, err
	}
	return io.NopCloser(bytes.NewReader(data)), source, nil
}

func mergeProviderImageListing(ctx context.Context, tx pgx.Tx, access libraryAccess, ids []string, result map[string][]Image) error {
	if len(ids) == 0 {
		return nil
	}
	rows, err := tx.Query(ctx, `SELECT i.id,im.image_type,im.image_index,im.mime_type,im.width,im.height,octet_length(im.content),im.source_hash,im.fetched_at FROM item_provider_images im JOIN items i ON i.id=im.item_id WHERE i.id=ANY($1::text[]) AND ($2::boolean OR i.library_id=ANY($3::text[])) AND `+access.directSQL("i"), ids, access.all, access.folders)
	if err != nil {
		return err
	}
	return scanProviderImageListingRows(rows, result)
}

// mergeAuthorizedProviderImageListing requires ids already authorized outside
// __collections__ in the same repeatable-read transaction snapshot.
func mergeAuthorizedProviderImageListing(ctx context.Context, tx pgx.Tx, ids []string, result map[string][]Image) error {
	if len(ids) == 0 {
		return nil
	}
	rows, err := txQueryCached(ctx, tx, true, `SELECT im.item_id,im.image_type,im.image_index,im.mime_type,im.width,im.height,octet_length(im.content),im.source_hash,im.fetched_at FROM item_provider_images im WHERE im.item_id=ANY($1::text[])`, ids)
	if err != nil {
		return err
	}
	return scanProviderImageListingRows(rows, result)
}

func scanProviderImageListingRows(rows pgx.Rows, result map[string][]Image) error {
	defer rows.Close()
	for rows.Next() {
		var id string
		var source Image
		if err := rows.Scan(&id, &source.ImageType, &source.ImageIndex, &source.MIMEType, &source.Width, &source.Height, &source.Size, &source.Tag, &source.ModifiedAt); err != nil {
			return err
		}
		images := result[id]
		replaced := false
		for index := range images {
			if images[index].ImageType == source.ImageType && images[index].ImageIndex == source.ImageIndex {
				images[index] = source
				replaced = true
				break
			}
		}
		if !replaced {
			images = append(images, source)
		}
		sort.Slice(images, func(i, j int) bool {
			if images[i].ImageType == images[j].ImageType {
				return images[i].ImageIndex < images[j].ImageIndex
			}
			rank := map[string]int{"Primary": 0, "Backdrop": 1, "Thumb": 2, "Banner": 3, "Logo": 4, "Art": 5}
			return rank[images[i].ImageType] < rank[images[j].ImageType]
		})
		result[id] = images
	}
	return rows.Err()
}
