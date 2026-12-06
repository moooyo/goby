package library

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/primaryio"
)

const (
	directMediaSnapshotCacheLimit = 2048
	directPlayHotCacheLimit       = 4096
)

type directMediaSnapshotEntry struct {
	fileIdentity        string
	publicationRevision string
	rootBindingRevision int64
	modifiedAt          time.Time
	hasModified         bool
	snapshot            indexedMediaSource
}

type directMediaSnapshotCache struct {
	mu      sync.RWMutex
	entries map[string]directMediaSnapshotEntry
}

func (c *directMediaSnapshotCache) get(itemID string) (directMediaSnapshotEntry, bool) {
	c.mu.RLock()
	entry, ok := c.entries[itemID]
	c.mu.RUnlock()
	return entry, ok
}

func (c *directMediaSnapshotCache) put(itemID string, entry directMediaSnapshotEntry) {
	c.mu.Lock()
	if c.entries == nil {
		c.entries = make(map[string]directMediaSnapshotEntry, 64)
	} else if len(c.entries) >= directMediaSnapshotCacheLimit {
		if _, exists := c.entries[itemID]; !exists {
			clear(c.entries)
		}
	}
	c.entries[itemID] = entry
	c.mu.Unlock()
}

type directPlayHotKey struct {
	tokenDigest    [32]byte
	localPeer      bool
	itemID         string
	sourceID       string
	playSessionRef string
}

type directPlayHotEntry struct {
	authEpoch       int64
	catalogEpoch    int64
	principal       identity.Principal
	playSessionID   string
	playExpiresAt   time.Time
	hasPlayExpires  bool
	expiresAt       time.Time
	snapshot        indexedMediaSource
	lastTouchedNano atomic.Int64
}

type directPlayHotCache struct {
	mu      sync.RWMutex
	entries map[directPlayHotKey]*directPlayHotEntry
}

func (c *directPlayHotCache) get(key directPlayHotKey) (*directPlayHotEntry, bool) {
	c.mu.RLock()
	entry, ok := c.entries[key]
	c.mu.RUnlock()
	return entry, ok
}

func (c *directPlayHotCache) put(key directPlayHotKey, entry *directPlayHotEntry) {
	c.mu.Lock()
	if c.entries == nil {
		c.entries = make(map[directPlayHotKey]*directPlayHotEntry, 128)
	} else if len(c.entries) >= directPlayHotCacheLimit {
		if _, exists := c.entries[key]; !exists {
			clear(c.entries)
		}
	}
	c.entries[key] = entry
	c.mu.Unlock()
}

func (c *directPlayHotCache) delete(key directPlayHotKey) {
	c.mu.Lock()
	delete(c.entries, key)
	c.mu.Unlock()
}

type runtimeEpochResult struct {
	authEpoch    int64
	catalogEpoch int64
	err          error
}

type runtimeEpochBatch struct {
	done chan struct{}
	res  runtimeEpochResult
}

// runtimeEpochVerifier coalesces concurrent epoch checks while preserving
// strict linearizability: any caller that arrives while a check is already in
// flight waits for the NEXT check, which starts strictly after the caller
// arrived and therefore observes every DB commit preceding that arrival.
type runtimeEpochVerifier struct {
	mu       sync.Mutex
	inFlight bool
	next     *runtimeEpochBatch
}

const readRuntimeEpochsSQL = `SELECT
	(SELECT last_value FROM runtime_invalidation_epochs_auth_epoch_seq),
	(SELECT last_value FROM runtime_invalidation_epochs_catalog_epoch_seq)`

func (s *Store) queryRuntimeEpochs(ctx context.Context) runtimeEpochResult {
	var res runtimeEpochResult
	var row pgx.Row
	if usePoolCachedStatement(s.pool) {
		row = s.pool.QueryRow(ctx, readRuntimeEpochsSQL, pgx.QueryExecModeCacheStatement)
	} else {
		row = s.pool.QueryRow(ctx, readRuntimeEpochsSQL)
	}
	res.err = row.Scan(&res.authEpoch, &res.catalogEpoch)
	return res
}

func (s *Store) readRuntimeEpochsLinearizable(ctx context.Context) (int64, int64, error) {
	v := &s.runtimeEpochs
	v.mu.Lock()
	if !v.inFlight {
		v.inFlight = true
		v.mu.Unlock()
		res := s.queryRuntimeEpochs(ctx)
		v.mu.Lock()
		pending := v.next
		v.next = nil
		if pending == nil {
			v.inFlight = false
			v.mu.Unlock()
		} else {
			v.mu.Unlock()
			go s.drainRuntimeEpochBatches(pending)
		}
		return res.authEpoch, res.catalogEpoch, res.err
	}
	batch := v.next
	if batch == nil {
		batch = &runtimeEpochBatch{done: make(chan struct{})}
		v.next = batch
	}
	v.mu.Unlock()
	select {
	case <-batch.done:
		return batch.res.authEpoch, batch.res.catalogEpoch, batch.res.err
	case <-ctx.Done():
		return 0, 0, ctx.Err()
	}
}

func (s *Store) drainRuntimeEpochBatches(current *runtimeEpochBatch) {
	v := &s.runtimeEpochs
	for current != nil {
		baseCtx := s.ctx
		if baseCtx == nil {
			baseCtx = context.Background()
		}
		queryCtx, cancel := context.WithTimeout(baseCtx, 5*time.Second)
		res := s.queryRuntimeEpochs(queryCtx)
		cancel()
		current.res = res
		close(current.done)

		v.mu.Lock()
		current = v.next
		v.next = nil
		if current == nil {
			v.inFlight = false
		}
		v.mu.Unlock()
	}
}

var errDirectTokenFallback = errors.New("direct original token fast path fallback")

// DirectOriginalStreamTokenResult carries the authenticated Emby principal and
// optional read-only PlaySession correlation resolved alongside the primary
// media source snapshot in one atomic read-only statement.
type DirectOriginalStreamTokenResult struct {
	Principal           identity.Principal
	PlaySessionID       string
	PlaySessionResolved bool
	TouchDue            bool
}

// buildDirectOriginalMediaByTokenSQL specializes (localPeer, hasPlaySession)
// so PostgreSQL caches an optimal generic plan without OR/empty-string branches,
// drives 1-row PK lookups from sessions_token_hash_key into users_pkey, uses
// ordinaryItemSQL (avoiding 6 redundant extra/theme resource subqueries since
// the fast path already falls back for non-ordinary items), and omits i.media
// JSONB from the wire payload when the caller's cached version stamp matches.
func buildDirectOriginalMediaByTokenSQL(localPeer, hasPlaySession bool) string {
	localAuthClause := ""
	if !localPeer {
		localAuthClause = "\n\tAND NOT a.local_auth"
	}
	playCols := "NULL::text,\n\tNULL::timestamptz,\n\tfalse AS has_client_play_ref,"
	playJoin := ""
	if hasPlaySession {
		playCols = `p.id,
	p.expires_at,
	(p.id IS NULL AND EXISTS (
		SELECT 1 FROM client_playback_references cr
		WHERE cr.user_id = u.id AND cr.auth_session_id = a.id AND cr.device_id = a.device_id AND cr.client_nonce = $3
	)) AS has_client_play_ref,`
		playJoin = `
LEFT JOIN play_sessions p ON p.id = $3
	AND p.user_id = u.id
	AND p.auth_session_id = a.id
	AND p.device_id = a.device_id
	AND p.item_id = m.id
	AND p.media_source_id = 'mediasource_' || m.id
	AND p.application_client_id IS NULL
	AND NOT p.is_dynamic
	AND p.state IN ('Prepared', 'Playing', 'Paused')
	AND p.expires_at > clock_timestamp()`
	}
	fileIDParam, pubRevParam, bindRevParam := "$3", "$4", "$5"
	if hasPlaySession {
		fileIDParam, pubRevParam, bindRevParam = "$4", "$5", "$6"
	}
	return `WITH pre_ep AS MATERIALIZED (
	SELECT
		(SELECT last_value FROM runtime_invalidation_epochs_auth_epoch_seq) AS pre_auth,
		(SELECT last_value FROM runtime_invalidation_epochs_catalog_epoch_seq) AS pre_cat
)
SELECT
	u.id, u.name, u.is_administrator, u.is_disabled, u.has_password,
	u.created_at, u.policy, u.configuration,
	u.local_password_hash IS NOT NULL, u.profile_pin_ciphertext IS NOT NULL,
	a.id, a.client_name, a.device_id,
	COALESCE(d.custom_name, a.device_name), a.client_version,
	a.expires_at, a.last_seen_at,
	(a.last_seen_at IS NULL OR a.last_seen_at <= clock_timestamp() - interval '15 seconds') AS touch_due,
	m.id, m.library_id, m.type, m.path,
	CASE WHEN ` + fileIDParam + `::text <> '' AND m.file_identity = ` + fileIDParam + ` AND m.pub_revision = ` + pubRevParam + ` AND m.binding_revision = ` + bindRevParam + `
		THEN NULL::jsonb ELSE m.media END AS media_payload,
	m.relative_path, m.file_identity, m.file_size, m.modified_at,
	m.root_id, m.root_library_id, m.root_path, m.root_allowed_path, m.root_relative_path, m.binding_revision,
	m.pub_revision, m.publishing,
	` + playCols + `
	clock_timestamp(),
	pre_ep.pre_auth,
	pre_ep.pre_cat,
	(SELECT last_value FROM runtime_invalidation_epochs_auth_epoch_seq),
	(SELECT last_value FROM runtime_invalidation_epochs_catalog_epoch_seq),
	(pg_snapshot_xmin(pg_current_snapshot()) = pg_snapshot_xmax(pg_current_snapshot()))
FROM pre_ep
CROSS JOIN sessions a
JOIN LATERAL (
	SELECT u.id, u.name, u.is_administrator, u.is_disabled, u.has_password,
		u.created_at, u.policy, u.configuration,
		u.local_password_hash, u.profile_pin_ciphertext
	FROM users u
	WHERE u.id = a.user_id AND NOT u.is_disabled
	LIMIT 1
) u ON true
LEFT JOIN LATERAL (
	SELECT d.custom_name
	FROM devices d
	WHERE a.device_registry_id IS NOT NULL AND d.id = a.device_registry_id AND d.deleted_at IS NULL
	LIMIT 1
) d ON true
LEFT JOIN LATERAL (
	SELECT i.id, i.library_id, i.type, i.path, i.media,
		i.relative_path, i.file_identity, i.file_size, i.modified_at,
		r.id AS root_id, r.library_id AS root_library_id, r.path AS root_path,
		r.allowed_path AS root_allowed_path, r.relative_path AS root_relative_path, r.binding_revision,
		` + MediaOperationSourceRevisionSQL + ` AS pub_revision,
		EXISTS (SELECT 1 FROM media_operations publication WHERE publication.source_item_id=i.id
			AND publication.publication_phase IN ('prepared','catalog_committed')) AS publishing
	FROM items i JOIN library_roots r ON r.id = i.root_id AND r.library_id = i.library_id
	WHERE i.id = $2 AND NOT i.is_folder AND i.media IS NOT NULL
		AND i.type IN ('Movie', 'Episode', 'Video')
		AND ` + ordinaryItemSQL("i") + `
	LIMIT 1
) m ON true` + playJoin + `
WHERE a.token_hash = $1
	AND a.kind = 'emby'
	AND a.revoked_at IS NULL
	AND a.expires_at > clock_timestamp()` + localAuthClause
}

var (
	directOrigLocalNoPlaySQL  = buildDirectOriginalMediaByTokenSQL(true, false)
	directOrigLocalPlaySQL    = buildDirectOriginalMediaByTokenSQL(true, true)
	directOrigRemoteNoPlaySQL = buildDirectOriginalMediaByTokenSQL(false, false)
	directOrigRemotePlaySQL   = buildDirectOriginalMediaByTokenSQL(false, true)
)

// OpenDirectOriginalMediaByToken collapses Emby token authentication, primary
// media revalidation, and optional PlaySession correlation for steady-state
// Direct Play video requests into either a linearizable epoch-verified in-memory
// hit or one statement-cached read-only SQL batch without row locks. Any
// non-standard condition (application key, restricted policy, missing/audio/extra
// item, or client play-session alias) returns handled=false, err=nil so the HTTP
// layer falls back cleanly to requireEmby + videoStream.
func (s *Store) OpenDirectOriginalMediaByToken(
	prepare, ctx context.Context,
	tokenDigest [32]byte,
	peerIP, itemID, sourceID, playSessionRef, expectedUserID, expectedDeviceID string,
	beforeOpen func(DirectOriginalStreamTokenResult, MediaFile) error,
) (DirectOriginalStreamTokenResult, *os.File, MediaFile, *primaryio.ReadSeeker, bool, error) {
	if s == nil || s.pool == nil || prepare == nil || ctx == nil {
		return DirectOriginalStreamTokenResult{}, nil, MediaFile{}, nil, false, nil
	}
	if strings.TrimSpace(itemID) == "" || strings.ContainsRune(itemID, '\x00') ||
		strings.ContainsRune(sourceID, '\x00') || strings.ContainsRune(playSessionRef, '\x00') {
		return DirectOriginalStreamTokenResult{}, nil, MediaFile{}, nil, false, nil
	}
	if playSessionRef != "" && !validClientPlaybackReference(playSessionRef) {
		return DirectOriginalStreamTokenResult{}, nil, MediaFile{}, nil, false, nil
	}
	localPeer := identity.IsLocalPeer(peerIP)
	hotKey := directPlayHotKey{
		tokenDigest:    tokenDigest,
		localPeer:      localPeer,
		itemID:         itemID,
		sourceID:       sourceID,
		playSessionRef: playSessionRef,
	}
	var resolved DirectOriginalStreamTokenResult
	readSnapshot := func(readCtx context.Context, _ Subject, itemID, sourceID string) (indexedMediaSource, error) {
		readCtx, release, err := beginMediaSourceAuthorization(readCtx)
		if err != nil {
			return indexedMediaSource{}, err
		}
		defer release()

		// Linearizable hot-cache check: verify lock-free auth/catalog sequence
		// epochs (coalesced across concurrent callers without breaking linearizability)
		// plus local expiry bounds before reusing the cached principal & media snapshot.
		if entry, ok := s.directPlayHot.get(hotKey); ok {
			now := time.Now()
			expOK := (entry.expiresAt.IsZero() || now.Add(time.Second).Before(entry.expiresAt)) &&
				(!entry.hasPlayExpires || now.Add(time.Second).Before(entry.playExpiresAt))
			if expOK {
				curAuth, curCat, epochErr := s.readRuntimeEpochsLinearizable(readCtx)
				if epochErr == nil && curAuth == entry.authEpoch && curCat == entry.catalogEpoch {
					if (expectedUserID != "" && expectedUserID != entry.principal.User.ID) ||
						(expectedDeviceID != "" && expectedDeviceID != entry.principal.Client.DeviceID) {
						return indexedMediaSource{}, errDirectTokenFallback
					}
					touchDue := false
					nowNano := now.UnixNano()
					prev := entry.lastTouchedNano.Load()
					if prev == 0 || nowNano-prev >= int64(15*time.Second) {
						if entry.lastTouchedNano.CompareAndSwap(prev, nowNano) {
							touchDue = true
						}
					}
					p := entry.principal
					p.PeerIP = peerIP
					resolved = DirectOriginalStreamTokenResult{
						Principal:           p,
						PlaySessionID:       entry.playSessionID,
						PlaySessionResolved: true,
						TouchDue:            touchDue,
					}
					snapshot := entry.snapshot
					if err := s.sealPrimaryMediaReadSnapshot(readCtx, &snapshot); err != nil {
						return indexedMediaSource{}, err
					}
					return snapshot, nil
				}
				if epochErr == nil {
					s.directPlayHot.delete(hotKey)
				}
			} else {
				s.directPlayHot.delete(hotKey)
			}
		}

		var (
			principal           identity.Principal
			createdAt           *time.Time
			expiresAt           *time.Time
			foundItemID         *string
			itemLibraryID       *string
			itemType            *string
			itemPath            *string
			encodedMedia        []byte
			relativePath        *string
			fileIdentity        *string
			fileSize            *int64
			modified            *time.Time
			rootID              *string
			rootLibraryID       *string
			rootPath            *string
			rootAllowedPath     *string
			rootRelativePath    *string
			rootBindingRevision *int64
			publicationRevision *string
			publishing          *bool
			matchedPlayID       *string
			playExpiresAt       *time.Time
			hasClientPlayRef    bool
			touchDue            bool
			observedAt          time.Time
			preAuthEpoch        int64
			preCatEpoch         int64
			postAuthEpoch       int64
			postCatEpoch        int64
			cleanSnapshot       bool
		)
		cachedEntry, hasCached := s.directSnapshots.get(itemID)
		cachedFileID := ""
		cachedPubRev := ""
		var cachedBindRev int64
		if hasCached && (sourceID == "" || sourceID == cachedEntry.snapshot.mediaFile.SourceID) {
			cachedFileID = cachedEntry.fileIdentity
			cachedPubRev = cachedEntry.publicationRevision
			cachedBindRev = cachedEntry.rootBindingRevision
		} else {
			hasCached = false
		}
		hasPlay := playSessionRef != ""
		var querySQL string
		switch {
		case localPeer && hasPlay:
			querySQL = directOrigLocalPlaySQL
		case localPeer && !hasPlay:
			querySQL = directOrigLocalNoPlaySQL
		case !localPeer && hasPlay:
			querySQL = directOrigRemotePlaySQL
		default:
			querySQL = directOrigRemoteNoPlaySQL
		}
		var args []any
		if hasPlay {
			args = []any{tokenDigest[:], itemID, playSessionRef, cachedFileID, cachedPubRev, cachedBindRev}
		} else {
			args = []any{tokenDigest[:], itemID, cachedFileID, cachedPubRev, cachedBindRev}
		}
		var row pgx.Row
		if usePoolCachedStatement(s.pool) {
			cachedArgs := make([]any, 0, len(args)+1)
			cachedArgs = append(cachedArgs, pgx.QueryExecModeCacheStatement)
			cachedArgs = append(cachedArgs, args...)
			row = s.pool.QueryRow(readCtx, querySQL, cachedArgs...)
		} else {
			row = s.pool.QueryRow(readCtx, querySQL, args...)
		}
		err = row.Scan(
			&principal.User.ID, &principal.User.Name, &principal.User.IsAdministrator, &principal.User.IsDisabled,
			&principal.User.HasPassword, &createdAt, &principal.User.Policy, &principal.User.Configuration,
			&principal.User.HasLocalPassword, &principal.User.HasProfilePin,
			&principal.SessionID, &principal.Client.Name, &principal.Client.DeviceID,
			&principal.Client.Device, &principal.Client.Version,
			&expiresAt, &principal.LastSeenAt, &touchDue,
			&foundItemID, &itemLibraryID, &itemType, &itemPath, &encodedMedia,
			&relativePath, &fileIdentity, &fileSize, &modified,
			&rootID, &rootLibraryID, &rootPath, &rootAllowedPath, &rootRelativePath, &rootBindingRevision,
			&publicationRevision, &publishing,
			&matchedPlayID, &playExpiresAt, &hasClientPlayRef,
			&observedAt, &preAuthEpoch, &preCatEpoch, &postAuthEpoch, &postCatEpoch, &cleanSnapshot,
		)
		if errors.Is(err, pgx.ErrNoRows) {
			return indexedMediaSource{}, errDirectTokenFallback
		}
		if err != nil {
			return indexedMediaSource{}, fmt.Errorf("%w: direct token media revalidation: %w", ErrUnavailable, err)
		}
		if expectedUserID != "" && expectedUserID != principal.User.ID ||
			expectedDeviceID != "" && expectedDeviceID != principal.Client.DeviceID {
			return indexedMediaSource{}, errDirectTokenFallback
		}
		principal.Kind = "emby"
		principal.PeerIP = peerIP
		if createdAt != nil {
			principal.User.CreatedAt = *createdAt
		}
		if expiresAt != nil {
			principal.ExpiresAt = *expiresAt
		}
		runtimePolicy, lockedOut, err := identity.ParseRuntimePolicyWithLockout(principal.User.Policy)
		if err != nil || lockedOut || !runtimePolicy.EnableMediaPlayback ||
			!runtimePolicy.AllowsDevice(principal.Client.DeviceID) ||
			!runtimePolicy.AllowsAccessAt(observedAt) ||
			(!runtimePolicy.EnableRemoteAccess && !localPeer) {
			return indexedMediaSource{}, errDirectTokenFallback
		}
		access, err := parseLibraryPolicy(principal.User.Policy)
		if err != nil {
			return indexedMediaSource{}, errDirectTokenFallback
		}
		access.userID, access.administrator = principal.User.ID, principal.User.IsAdministrator
		if principal.User.IsAdministrator {
			access.all = true
		}
		if !access.canPlay {
			return indexedMediaSource{}, errDirectTokenFallback
		}
		p := access.policy
		if len(p.ExcludedSubFolders) != 0 || p.MaxParentalRating != nil || len(p.BlockUnratedItems) != 0 ||
			len(p.BlockedTags) != 0 || len(p.IncludeTags) != 0 {
			return indexedMediaSource{}, errDirectTokenFallback
		}
		if foundItemID == nil || *itemLibraryID == collectionLibraryID {
			return indexedMediaSource{}, errDirectTokenFallback
		}
		if !access.all && !slices.Contains(access.folders, *itemLibraryID) {
			return indexedMediaSource{}, errDirectTokenFallback
		}
		if hasClientPlayRef {
			return indexedMediaSource{}, errDirectTokenFallback
		}
		if publishing != nil && *publishing {
			return indexedMediaSource{}, fmt.Errorf("%w: this media source is being published", ErrBusy)
		}
		pubRev := ""
		if publicationRevision != nil {
			pubRev = *publicationRevision
		}
		var snapshot indexedMediaSource
		if hasCached && len(encodedMedia) == 0 &&
			*fileIdentity == cachedEntry.fileIdentity &&
			pubRev == cachedEntry.publicationRevision &&
			*rootBindingRevision == cachedEntry.rootBindingRevision &&
			*fileSize == cachedEntry.snapshot.mediaFile.Size &&
			*rootID == cachedEntry.snapshot.root.id &&
			*rootPath == cachedEntry.snapshot.root.path &&
			*itemPath == cachedEntry.snapshot.mediaFile.Item.Path &&
			((modified == nil && !cachedEntry.hasModified) || (modified != nil && cachedEntry.hasModified && modified.Equal(cachedEntry.modifiedAt))) {
			snapshot = cachedEntry.snapshot
		} else {
			item := &snapshot.mediaFile.Item
			item.ID = *foundItemID
			item.LibraryID = *itemLibraryID
			item.Type = *itemType
			item.Path = *itemPath
			snapshot.relativePath = *relativePath
			snapshot.identity = *fileIdentity
			snapshot.mediaFile.Size = *fileSize
			snapshot.root = libraryRoot{
				id:           *rootID,
				libraryID:    *rootLibraryID,
				path:         *rootPath,
				allowedPath:  *rootAllowedPath,
				relativePath: *rootRelativePath,
			}
			snapshot.rootBindingRevision = *rootBindingRevision
			snapshot.publicationRevision = pubRev
			if len(encodedMedia) != 0 && string(encodedMedia) != "null" {
				decoded, err := decodeMediaInfoCached(encodedMedia)
				if err != nil {
					return indexedMediaSource{}, fmt.Errorf("%w: decode media revalidation snapshot: %w", ErrUnavailable, err)
				}
				item.Media = decoded
			}
			snapshot, err = prepareIndexedMediaSourceSnapshot(snapshot, sourceID, modified, access.canPlay)
			if err != nil {
				return indexedMediaSource{}, errDirectTokenFallback
			}
			snapshot, err = finishIndexedMediaSourceSnapshot(snapshot)
			if err != nil {
				return indexedMediaSource{}, errDirectTokenFallback
			}
			if *fileIdentity != "" && pubRev != "" && *rootBindingRevision > 0 {
				entry := directMediaSnapshotEntry{
					fileIdentity:        *fileIdentity,
					publicationRevision: pubRev,
					rootBindingRevision: *rootBindingRevision,
					snapshot:            snapshot,
				}
				if modified != nil {
					entry.modifiedAt = *modified
					entry.hasModified = true
				}
				s.directSnapshots.put(itemID, entry)
			}
		}
		if cleanSnapshot && preAuthEpoch == postAuthEpoch && preCatEpoch == postCatEpoch &&
			len(runtimePolicy.AccessSchedules) == 0 && (playSessionRef == "" || matchedPlayID != nil) {
			hot := &directPlayHotEntry{
				authEpoch:    postAuthEpoch,
				catalogEpoch: postCatEpoch,
				principal:    principal,
				snapshot:     snapshot,
				expiresAt:    principal.ExpiresAt,
			}
			if matchedPlayID != nil {
				hot.playSessionID = *matchedPlayID
			}
			if playExpiresAt != nil {
				hot.playExpiresAt = *playExpiresAt
				hot.hasPlayExpires = true
			}
			if touchDue {
				hot.lastTouchedNano.Store(time.Now().UnixNano())
			} else if !principal.LastSeenAt.IsZero() {
				hot.lastTouchedNano.Store(principal.LastSeenAt.UnixNano())
			}
			s.directPlayHot.put(hotKey, hot)
		}
		if err := s.sealPrimaryMediaReadSnapshot(readCtx, &snapshot); err != nil {
			return indexedMediaSource{}, err
		}
		res := DirectOriginalStreamTokenResult{
			Principal:           principal,
			PlaySessionResolved: true,
			TouchDue:            touchDue,
		}
		if matchedPlayID != nil {
			res.PlaySessionID = *matchedPlayID
		}
		resolved = res
		return snapshot, nil
	}
	opener := func(openCtx context.Context, snapshot indexedMediaSource) (*os.File, error) {
		if beforeOpen != nil {
			if err := beforeOpen(resolved, snapshot.mediaFile); err != nil {
				return nil, err
			}
		}
		return s.openDirectOriginalMediaSourceWarm(openCtx, snapshot)
	}
	file, source, content, err := s.openPreparedOriginalReadFor(prepare, ctx, Subject{}, itemID, sourceID, "", false, readSnapshot, opener)
	if err != nil {
		if errors.Is(err, errDirectTokenFallback) {
			return DirectOriginalStreamTokenResult{}, nil, MediaFile{}, nil, false, nil
		}
		return DirectOriginalStreamTokenResult{}, nil, MediaFile{}, nil, true, err
	}
	return resolved, file, source, content, true, nil
}
