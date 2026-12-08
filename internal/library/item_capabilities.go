package library

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/storagebinding"
)

const (
	maxItemCapabilityIDs          = 1000
	maxItemCapabilityBindingBytes = 8 << 20
	itemCapActorCacheLimit        = 4096
	itemCapItemCacheLimit         = 8192
)

type itemCapActorEntry struct {
	authEpoch         int64
	expiresAt         time.Time
	deviceID          string
	policy            identity.ManagedPolicy
	all               bool
	folders           []string
	canDownloadPolicy bool
}

type itemCapItemEntry struct {
	catalogEpoch        int64
	found               bool
	libraryID           string
	canDownloadEligible bool
}

type itemCapabilityCache struct {
	actors       boundedCache[string, *itemCapActorEntry]
	items        boundedCache[string, *itemCapItemEntry]
	observedAuth atomic.Int64
	observedCat  atomic.Int64
}

func (c *itemCapabilityCache) clear() {
	c.actors.clear()
	c.items.clear()
	c.observedAuth.Store(0)
	c.observedCat.Store(0)
}

func advanceAtomicMax(target *atomic.Int64, value int64) {
	if value <= 0 {
		return
	}
	for {
		prev := target.Load()
		if value <= prev {
			return
		}
		if target.CompareAndSwap(prev, value) {
			return
		}
	}
}

func itemCapActorKey(actor identity.Principal) string {
	return actor.User.ID + "\x00" + actor.SessionID + "\x00" + actor.Kind
}

func (c *itemCapabilityCache) observeAndPromoteActor(beforeAuth, authEpoch int64, cleanSnap bool, key string, entry *itemCapActorEntry) {
	advanceAtomicMax(&c.observedAuth, authEpoch)
	if cleanSnap && beforeAuth == authEpoch && authEpoch > 0 && entry != nil {
		entry.authEpoch = authEpoch
		c.actors.put(itemCapActorCacheLimit, key, entry)
	}
}

func (c *itemCapabilityCache) observeAndPromoteItems(beforeCat, catEpoch int64, cleanSnap bool, entries map[string]*itemCapItemEntry) {
	advanceAtomicMax(&c.observedCat, catEpoch)
	if !cleanSnap || beforeCat != catEpoch || catEpoch <= 0 {
		return
	}
	for id, entry := range entries {
		entry.catalogEpoch = catEpoch
		c.items.put(itemCapItemCacheLimit, id, entry)
	}
}

// ItemCapabilities describes current actor authority and retained catalog
// eligibility. It does not reserve an operation or assert live filesystem state.
type ItemCapabilities struct {
	CanDelete   bool
	CanDownload bool
}

type itemCapabilityFact struct {
	source          indexedMediaSource
	modified        *time.Time
	mediaFacts      []byte
	hasStreams      bool
	ordinary        bool
	independent     bool
	deletionAllowed bool
	deletionPending bool
	publishing      bool
	libraryBusy     bool
	collection      CollectionInfo
}

var (
	itemCapabilityResourceFlagsSQL = `SELECT
		EXISTS(SELECT 1 FROM item_extra_resources WHERE resource_item_id=ANY($1::text[]) AND active),
		EXISTS(SELECT 1 FROM item_theme_resources WHERE resource_item_id=ANY($1::text[]) AND active)`

	itemCapabilitiesWarmSQL = `SELECT
		` + runtimeAuthEpochExprSQL + `,
		` + runtimeCatalogEpochExprSQL + `,
		clock_timestamp(),
		EXISTS(SELECT 1 FROM media_deletion_operations LIMIT 1)`

	itemCapabilitiesSingleItemSQL = `SELECT
		u.is_disabled, u.is_administrator,
		CASE WHEN octet_length(u.policy::text) <= 131072 THEN u.policy END,
		s.id IS NOT NULL,
		COALESCE(s.revoked_at IS NULL AND s.expires_at > clock_timestamp(), false),
		s.expires_at,
		COALESCE(s.device_id, ''),
		clock_timestamp(),
		` + runtimeAuthEpochExprSQL + `,
		` + runtimeCatalogEpochExprSQL + `,
		(pg_snapshot_xmin(pg_current_snapshot()) = pg_snapshot_xmax(pg_current_snapshot())),
		(EXISTS(SELECT 1 FROM item_extra_resources WHERE resource_item_id = $4 AND active)
		 OR EXISTS(SELECT 1 FROM item_theme_resources WHERE resource_item_id = $4 AND active)
		 OR COALESCE(i.type IN ('Playlist', 'BoxSet') OR i.library_id = ` + policySQLString(collectionLibraryID) + `, false)),
		i.id IS NOT NULL,
		COALESCE(i.id, ''), COALESCE(i.library_id, ''), COALESCE(i.parent_id, ''),
		COALESCE(i.type, ''), COALESCE(i.path, ''), COALESCE(i.is_folder, false),
		CASE WHEN i.id IS NOT NULL AND octet_length((jsonb_build_object('ProbeVersion', i.media->'ProbeVersion', 'FileChangeTimeNs', i.media->'FileChangeTimeNs', 'Size', i.media->'Size'))::text) <= 256
			THEN jsonb_build_object('ProbeVersion', i.media->'ProbeVersion', 'FileChangeTimeNs', i.media->'FileChangeTimeNs', 'Size', i.media->'Size') END,
		CASE WHEN i.id IS NOT NULL AND jsonb_typeof(i.media->'Streams') = 'array' THEN jsonb_array_length(i.media->'Streams') > 0 ELSE false END,
		COALESCE(i.relative_path, ''), COALESCE(i.file_identity, ''), COALESCE(i.file_size, 0),
		i.modified_at,
		COALESCE(r.id, ''), COALESCE(r.library_id, ''), COALESCE(r.path, ''), COALESCE(r.allowed_path, ''), COALESCE(r.relative_path, ''),
		CASE WHEN i.id IS NOT NULL THEN EXISTS(SELECT 1 FROM media_deletion_operations operation WHERE operation.item_id = i.id) ELSE false END,
		CASE WHEN i.id IS NOT NULL THEN EXISTS(SELECT 1 FROM media_operations publication WHERE publication.source_item_id = i.id
			AND publication.publication_phase IN ('prepared', 'catalog_committed')) ELSE false END
	FROM users u
	LEFT JOIN sessions s ON s.id = $2 AND s.user_id = u.id AND s.kind = $3
	LEFT JOIN items i ON i.id = $4 AND ` + ordinaryItemSQL("i") + `
	LEFT JOIN library_roots r ON r.id = i.root_id AND r.library_id = i.library_id
	WHERE u.id = $1`

	itemCapabilitiesSingleQuerySQL = `WITH actor AS (
		SELECT u.is_disabled, u.is_administrator,
			CASE WHEN octet_length(u.policy::text) <= 131072 THEN u.policy END AS policy,
			s.id IS NOT NULL AS has_session,
			COALESCE(s.revoked_at IS NULL AND s.expires_at > clock_timestamp(), false) AS session_live,
			s.expires_at AS session_expires_at,
			COALESCE(s.device_id, '') AS device_id,
			clock_timestamp() AS db_now,
			` + runtimeAuthEpochExprSQL + ` AS auth_epoch,
			` + runtimeCatalogEpochExprSQL + ` AS cat_epoch,
			(pg_snapshot_xmin(pg_current_snapshot()) = pg_snapshot_xmax(pg_current_snapshot())) AS clean_snap
		FROM users u
		LEFT JOIN sessions s ON s.id = $2 AND s.user_id = u.id AND s.kind = $3
		WHERE u.id = $1
	),
	matched AS (
		SELECT i.id, i.library_id, COALESCE(i.parent_id, '') AS parent_id, i.type, i.path, i.is_folder,
			i.media, i.relative_path, i.file_identity, i.file_size, i.modified_at, i.root_id
		FROM items i
		WHERE i.id = ANY($4::text[]) AND ` + ordinaryItemSQL("i") + `
	),
	flags AS (
		SELECT
			EXISTS(SELECT 1 FROM item_extra_resources WHERE resource_item_id = ANY($4::text[]) AND active)
			OR EXISTS(SELECT 1 FROM item_theme_resources WHERE resource_item_id = ANY($4::text[]) AND active)
			OR EXISTS(SELECT 1 FROM matched m WHERE m.type IN ('Playlist', 'BoxSet') OR m.library_id = ` + policySQLString(collectionLibraryID) + `) AS fallback_needed
	),
	cap_rows AS (
		SELECT i.id, i.library_id, i.parent_id, i.type, i.path, i.is_folder,
			CASE WHEN octet_length((jsonb_build_object('ProbeVersion', i.media->'ProbeVersion', 'FileChangeTimeNs', i.media->'FileChangeTimeNs', 'Size', i.media->'Size'))::text) <= 256
				THEN jsonb_build_object('ProbeVersion', i.media->'ProbeVersion', 'FileChangeTimeNs', i.media->'FileChangeTimeNs', 'Size', i.media->'Size') END AS media_facts,
			CASE WHEN jsonb_typeof(i.media->'Streams') = 'array' THEN jsonb_array_length(i.media->'Streams') > 0 ELSE false END AS has_streams,
			COALESCE(i.relative_path, '') AS relative_path,
			COALESCE(i.file_identity, '') AS file_identity,
			COALESCE(i.file_size, 0) AS file_size,
			CASE WHEN i.modified_at IS NOT NULL THEN to_char(i.modified_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"') ELSE '' END AS modified_at,
			COALESCE(r.id, '') AS root_id,
			COALESCE(r.library_id, '') AS root_library_id,
			COALESCE(r.path, '') AS root_path,
			COALESCE(r.allowed_path, '') AS root_allowed_path,
			COALESCE(r.relative_path, '') AS root_relative_path,
			EXISTS(SELECT 1 FROM media_deletion_operations operation WHERE operation.item_id = i.id) AS deletion_pending,
			EXISTS(SELECT 1 FROM media_operations publication WHERE publication.source_item_id = i.id
				AND publication.publication_phase IN ('prepared', 'catalog_committed')) AS publishing
		FROM matched i
		LEFT JOIN library_roots r ON r.id = i.root_id AND r.library_id = i.library_id
		WHERE NOT (SELECT fallback_needed FROM flags)
		ORDER BY i.id
	)
	SELECT a.is_disabled, a.is_administrator, a.policy, a.has_session, a.session_live, a.session_expires_at,
		a.device_id, a.db_now, a.auth_epoch, a.cat_epoch, a.clean_snap,
		(SELECT fallback_needed FROM flags),
		COALESCE((SELECT json_agg(row_to_json(cap_rows)) FROM cap_rows), '[]'::json)
	FROM actor a`
)

type fastItemCapabilityRow struct {
	ID               string          `json:"id"`
	LibraryID        string          `json:"library_id"`
	ParentID         string          `json:"parent_id"`
	Type             string          `json:"type"`
	Path             string          `json:"path"`
	IsFolder         bool            `json:"is_folder"`
	MediaFacts       json.RawMessage `json:"media_facts"`
	HasStreams       bool            `json:"has_streams"`
	RelativePath     string          `json:"relative_path"`
	FileIdentity     string          `json:"file_identity"`
	FileSize         int64           `json:"file_size"`
	ModifiedAt       string          `json:"modified_at"`
	RootID           string          `json:"root_id"`
	RootLibraryID    string          `json:"root_library_id"`
	RootPath         string          `json:"root_path"`
	RootAllowedPath  string          `json:"root_allowed_path"`
	RootRelativePath string          `json:"root_relative_path"`
	DeletionPending  bool            `json:"deletion_pending"`
	Publishing       bool            `json:"publishing"`
}

func (s *Store) tryItemCapabilitiesWarmCache(ctx context.Context, actor identity.Principal, selected []string, result map[string]ItemCapabilities) (bool, error) {
	actorKey := itemCapActorKey(actor)
	actorEntry, ok := s.itemCapCache.actors.get(actorKey)
	if !ok || actorEntry == nil || actorEntry.authEpoch <= 0 {
		return false, nil
	}
	cachedItems := make([]*itemCapItemEntry, len(selected))
	var wantCat int64
	for i, id := range selected {
		entry, hit := s.itemCapCache.items.get(id)
		if !hit || entry == nil || entry.catalogEpoch <= 0 {
			return false, nil
		}
		if wantCat == 0 {
			wantCat = entry.catalogEpoch
		} else if entry.catalogEpoch != wantCat {
			return false, nil
		}
		cachedItems[i] = entry
	}
	var (
		curAuth, curCat int64
		dbNow           time.Time
		hasDeletionOp   bool
	)
	if err := poolQueryRowCached(ctx, s.pool, itemCapabilitiesWarmSQL).
		Scan(&curAuth, &curCat, &dbNow, &hasDeletionOp); err != nil {
		return true, fmt.Errorf("verify item capability epochs: %w", err)
	}
	if curAuth != actorEntry.authEpoch {
		s.itemCapCache.actors.delete(actorKey)
		return false, nil
	}
	if curCat != wantCat || hasDeletionOp {
		if curCat != wantCat {
			for _, id := range selected {
				s.itemCapCache.items.delete(id)
			}
		}
		return false, nil
	}
	if !actorEntry.expiresAt.After(dbNow) {
		return true, ErrForbidden
	}
	if actor.Kind == "emby" && (!actorEntry.policy.AllowsDevice(actorEntry.deviceID) ||
		!actorEntry.policy.AllowsAccessAt(dbNow) ||
		(!actorEntry.policy.EnableRemoteAccess && !identity.IsLocalPeer(actor.PeerIP))) {
		return true, ErrForbidden
	}
	for i, id := range selected {
		entry := cachedItems[i]
		if !entry.found || !entry.canDownloadEligible {
			continue
		}
		if !actorEntry.all && !slices.Contains(actorEntry.folders, entry.libraryID) {
			continue
		}
		result[id] = ItemCapabilities{CanDownload: actorEntry.canDownloadPolicy}
	}
	return true, nil
}

func (s *Store) itemCapabilitiesSingleQuery(ctx context.Context, actor identity.Principal, selected []string, result map[string]ItemCapabilities) (bool, error) {
	if actor.IsApplicationKey() {
		return false, nil
	}
	if (actor.Kind != "admin" && actor.Kind != "emby") || actor.ApplicationKeyID != 0 || actor.ClientSessionID != "" ||
		!metadataIdentifier(actor.User.ID) || !metadataIdentifier(actor.SessionID) {
		return true, ErrForbidden
	}
	if handled, err := s.tryItemCapabilitiesWarmCache(ctx, actor, selected, result); handled {
		return true, err
	}
	beforeAuth := s.itemCapCache.observedAuth.Load()
	beforeCat := s.itemCapCache.observedCat.Load()
	var (
		disabled, administrator, hasSession, live, fallback, cleanSnap bool
		policyJSON, rowsRaw                                            []byte
		deviceID                                                       string
		now                                                            time.Time
		sessionExpiresAt                                               *time.Time
		authEpoch, catEpoch                                            int64
		singleFound                                                    bool
		singleEntry                                                    fastItemCapabilityRow
		singleModified                                                 *time.Time
	)
	var err error
	if len(selected) == 1 {
		err = poolQueryRowCached(ctx, s.pool, itemCapabilitiesSingleItemSQL,
			actor.User.ID, actor.SessionID, actor.Kind, selected[0]).
			Scan(&disabled, &administrator, &policyJSON, &hasSession, &live, &sessionExpiresAt,
				&deviceID, &now, &authEpoch, &catEpoch, &cleanSnap, &fallback,
				&singleFound,
				&singleEntry.ID, &singleEntry.LibraryID, &singleEntry.ParentID,
				&singleEntry.Type, &singleEntry.Path, &singleEntry.IsFolder,
				&singleEntry.MediaFacts, &singleEntry.HasStreams,
				&singleEntry.RelativePath, &singleEntry.FileIdentity, &singleEntry.FileSize,
				&singleModified,
				&singleEntry.RootID, &singleEntry.RootLibraryID, &singleEntry.RootPath,
				&singleEntry.RootAllowedPath, &singleEntry.RootRelativePath,
				&singleEntry.DeletionPending, &singleEntry.Publishing)
	} else {
		err = poolQueryRowCached(ctx, s.pool, itemCapabilitiesSingleQuerySQL,
			actor.User.ID, actor.SessionID, actor.Kind, selected).
			Scan(&disabled, &administrator, &policyJSON, &hasSession, &live, &sessionExpiresAt,
				&deviceID, &now, &authEpoch, &catEpoch, &cleanSnap, &fallback, &rowsRaw)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return true, ErrForbidden
	}
	if err != nil {
		return true, fmt.Errorf("query item capabilities: %w", err)
	}
	if disabled || (actor.Kind == "admin" && !administrator) || !hasSession {
		return true, ErrForbidden
	}
	access, err := parseLibraryPolicy(policyJSON)
	if err != nil {
		return true, err
	}
	if !live {
		return true, ErrForbidden
	}
	if bytes.Contains(policyJSON, []byte("LockedOutDate")) {
		var loginState struct{ LockedOutDate *int64 }
		if json.Unmarshal(policyJSON, &loginState) != nil || (loginState.LockedOutDate != nil && *loginState.LockedOutDate != 0) {
			return true, ErrForbidden
		}
	}
	if actor.Kind == "emby" && (!access.policy.AllowsDevice(deviceID) || !access.policy.AllowsAccessAt(now) || !access.policy.EnableRemoteAccess && !identity.IsLocalPeer(actor.PeerIP)) {
		return true, ErrForbidden
	}
	access.userID, access.administrator = actor.User.ID, administrator
	if administrator {
		access.all = true
	}
	p := access.policy
	// Fall back whenever deletion permissions, collections, extras/themes, or
	// restricted content filters require the full recursive capability query.
	if fallback || p.EnableContentDeletion || len(p.EnableContentDeletionFromFolders) != 0 ||
		!access.hasUnrestrictedContentPolicy() {
		return false, nil
	}
	canDownloadPolicy := p.EnableContentDownloading && p.AllowsFeature(identity.FeatureDownloads)
	if sessionExpiresAt != nil {
		s.itemCapCache.observeAndPromoteActor(beforeAuth, authEpoch, cleanSnap, itemCapActorKey(actor), &itemCapActorEntry{
			expiresAt:         sessionExpiresAt.UTC(),
			deviceID:          deviceID,
			policy:            p,
			all:               access.all,
			folders:           slices.Clone(access.folders),
			canDownloadPolicy: canDownloadPolicy,
		})
	}
	var decoded []fastItemCapabilityRow
	if len(selected) == 1 {
		if singleFound {
			if singleModified != nil {
				singleEntry.ModifiedAt = singleModified.UTC().Format(time.RFC3339Nano)
			}
			decoded = []fastItemCapabilityRow{singleEntry}
		}
	} else if len(rowsRaw) > 2 { // not "[]"
		if err := json.Unmarshal(rowsRaw, &decoded); err != nil {
			return true, fmt.Errorf("decode item capability facts: %w", err)
		}
	}
	promoteItems := make(map[string]*itemCapItemEntry, len(selected))
	for _, id := range selected {
		promoteItems[id] = &itemCapItemEntry{found: false}
	}
	anyDeletionPending := false
	for _, entry := range decoded {
		var fact itemCapabilityFact
		item, source, root := &fact.source.mediaFile.Item, &fact.source, &fact.source.root
		item.ID = entry.ID
		item.LibraryID = entry.LibraryID
		item.ParentID = entry.ParentID
		item.Type = entry.Type
		item.Path = entry.Path
		item.IsFolder = entry.IsFolder
		fact.mediaFacts = entry.MediaFacts
		fact.hasStreams = entry.HasStreams
		source.relativePath = entry.RelativePath
		source.identity = entry.FileIdentity
		source.mediaFile.Size = entry.FileSize
		if entry.ModifiedAt != "" {
			if parsed, parseErr := time.Parse(time.RFC3339Nano, entry.ModifiedAt); parseErr == nil {
				utc := parsed.UTC()
				fact.modified = &utc
			}
		}
		root.id = entry.RootID
		root.libraryID = entry.RootLibraryID
		root.path = entry.RootPath
		root.allowedPath = entry.RootAllowedPath
		root.relativePath = entry.RootRelativePath
		fact.deletionPending = entry.DeletionPending
		fact.publishing = entry.Publishing
		if fact.deletionPending {
			anyDeletionPending = true
		}
		eligible := itemCapabilitySourceEligible(fact) && !fact.deletionPending && !fact.publishing
		promoteItems[item.ID] = &itemCapItemEntry{
			found:               true,
			libraryID:           item.LibraryID,
			canDownloadEligible: eligible,
		}
		if !access.all && !slices.Contains(access.folders, entry.LibraryID) {
			continue
		}
		if eligible {
			result[item.ID] = ItemCapabilities{
				CanDownload: canDownloadPolicy,
			}
		}
	}
	if !anyDeletionPending {
		s.itemCapCache.observeAndPromoteItems(beforeCat, catEpoch, cleanSnap, promoteItems)
	}
	return true, nil
}

// ItemCapabilitiesFor uses the credential that would perform Download/Delete,
// independently from a UserId chosen for another account's catalog projection.
// A bounded batch uses one authorization snapshot and at most two data queries.
// Missing, hidden, entity-only and expected-episode IDs retain false values.
func (s *Store) ItemCapabilitiesFor(ctx context.Context, actor identity.Principal, ids []string) (map[string]ItemCapabilities, error) {
	if ctx == nil || len(ids) > maxItemCapabilityIDs {
		return nil, ErrInvalidInput
	}
	result := make(map[string]ItemCapabilities, len(ids))
	selected := make([]string, 0, len(ids))
	for _, id := range ids {
		if strings.TrimSpace(id) == "" || len(id) > 256 || !utf8.ValidString(id) || strings.ContainsRune(id, '\x00') {
			return nil, ErrInvalidInput
		}
		if _, exists := result[id]; !exists {
			result[id] = ItemCapabilities{}
			selected = append(selected, id)
		}
	}
	if len(selected) == 0 {
		return result, nil
	}
	if s == nil || s.pool == nil {
		return nil, ErrUnavailable
	}
	if handled, err := s.itemCapabilitiesSingleQuery(ctx, actor, selected, result); handled {
		if err != nil {
			return nil, err
		}
		return result, nil
	}
	// Authorization helpers may evolve to acquire credential locks. This
	// transaction performs no writes without requiring PostgreSQL READ ONLY.
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	if err != nil {
		return nil, fmt.Errorf("begin item capability read: %w", err)
	}
	defer rollback(tx)
	access, err := checkFileMutationActor(ctx, tx, actor, false)
	if err != nil {
		return nil, err
	}
	facts, err := readItemCapabilityFacts(ctx, tx, usePoolCachedStatement(s.pool), access, selected)
	if err != nil {
		return nil, err
	}
	rootIDs := make([]string, 0)
	rootSeen := make(map[string]bool)
	for _, fact := range facts {
		id := fact.source.root.id
		if fact.ordinary && fact.independent && fact.deletionAllowed && itemCapabilitySourceEligible(fact) && !rootSeen[id] {
			rootSeen[id] = true
			rootIDs = append(rootIDs, id)
		}
	}
	bindings, err := readItemCapabilityBindings(ctx, tx, rootIDs)
	if err != nil {
		return nil, err
	}
	for _, fact := range facts {
		capability := ItemCapabilities{}
		item := fact.source.mediaFile.Item
		if validCollectionKind(item.Type) {
			capability.CanDelete = fact.collection.ID == item.ID && fact.collection.Kind == item.Type &&
				collectionFeatureAllowed(access, item.Type) && collectionOwner(access, fact.collection) && !fact.collection.IsLocked
		} else if itemCapabilitySourceEligible(fact) {
			capability.CanDownload = !fact.deletionPending && !fact.publishing &&
				(actor.IsApplicationKey() || access.policy.EnableContentDownloading && access.policy.AllowsFeature(identity.FeatureDownloads))
			capability.CanDelete = fact.ordinary && fact.independent && fact.deletionAllowed &&
				!fact.deletionPending && !fact.libraryBusy && bindings[fact.source.root.id]
		}
		result[item.ID] = capability
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("complete item capability read: %w", err)
	}
	return result, nil
}

func readItemCapabilityFacts(ctx context.Context, tx pgx.Tx, cacheStmt bool, access libraryAccess, ids []string) ([]itemCapabilityFact, error) {
	var hasActiveExtra, hasActiveTheme bool
	if err := txQueryRowCached(ctx, tx, cacheStmt, itemCapabilityResourceFlagsSQL, ids).
		Scan(&hasActiveExtra, &hasActiveTheme); err != nil {
		return nil, fmt.Errorf("check item capability resource flags: %w", err)
	}
	parameters := &policySQLParameters{
		arguments: []any{ids, access.policy.EnableContentDeletion, access.policy.EnableContentDeletionFromFolders},
	}
	direct := access.directSQLForResources("i", hasActiveExtra, hasActiveTheme, parameters)
	// The media projection contains only the indexed source facts used by
	// readIndexedMediaSource. It never transfers decoder indexes or artwork.
	// Rows in selected already satisfied itemPolicySQL in this snapshot, so
	// ordinaryItemSQL suffices for fact.ordinary.
	mediaFacts := `jsonb_build_object('ProbeVersion',i.media->'ProbeVersion','FileChangeTimeNs',i.media->'FileChangeTimeNs','Size',i.media->'Size')`
	statement := `WITH RECURSIVE selected AS (
		SELECT i.* FROM items i WHERE i.id=ANY($1::text[]) AND ` + direct + `
	), ancestors AS (
		SELECT id AS source_id,id,parent_id,library_id,path,ARRAY[id] AS visited FROM selected
		UNION ALL
		SELECT child.source_id,parent.id,parent.parent_id,parent.library_id,parent.path,child.visited||parent.id
		FROM ancestors child JOIN items parent ON parent.id=child.parent_id AND parent.library_id=child.library_id
		WHERE NOT parent.id=ANY(child.visited)
	)
	SELECT i.id,i.library_id,COALESCE(i.parent_id,''),i.type,i.path,i.is_folder,
		CASE WHEN octet_length((` + mediaFacts + `)::text)<=256 THEN ` + mediaFacts + ` END,
		CASE WHEN jsonb_typeof(i.media->'Streams')='array' THEN jsonb_array_length(i.media->'Streams')>0 ELSE false END,
		COALESCE(i.relative_path,''),COALESCE(i.file_identity,''),COALESCE(i.file_size,0),i.modified_at,
		COALESCE(r.id,''),COALESCE(r.library_id,''),COALESCE(r.path,''),COALESCE(r.allowed_path,''),COALESCE(r.relative_path,''),
		` + ordinaryItemSQL("i") + `,
		NOT EXISTS(SELECT 1 FROM items child WHERE child.parent_id=i.id)
			AND NOT EXISTS(SELECT 1 FROM item_theme_resources theme WHERE theme.owner_item_id=i.id)
			AND NOT EXISTS(SELECT 1 FROM item_extra_resources extra WHERE extra.owner_item_id=i.id),
		$2::boolean OR EXISTS(SELECT 1 FROM ancestors ancestor WHERE ancestor.source_id=i.id
			AND (ancestor.id=ANY($3::text[]) OR ancestor.library_id=ANY($3::text[]) OR ancestor.path=ANY($3::text[]))),
		EXISTS(SELECT 1 FROM media_deletion_operations operation WHERE operation.item_id=i.id),
		EXISTS(SELECT 1 FROM media_operations publication WHERE publication.source_item_id=i.id
			AND publication.publication_phase IN ('prepared','catalog_committed')),
		EXISTS(SELECT 1 FROM scan_jobs scan WHERE scan.library_id=i.library_id AND scan.status IN ('Queued','Running'))
			OR EXISTS(SELECT 1 FROM media_operations publication WHERE publication.source_library_id=i.library_id
				AND publication.publication_phase IN ('prepared','catalog_committed')),
		COALESCE(collection.item_id,''),COALESCE(collection.owner_id,''),COALESCE(collection.kind,''),COALESCE(collection.is_locked,false)
	FROM selected i LEFT JOIN library_roots r ON r.id=i.root_id AND r.library_id=i.library_id
	LEFT JOIN media_collections collection ON collection.item_id=i.id ORDER BY i.id`
	rows, err := tx.Query(ctx, statement, parameters.arguments...)
	if err != nil {
		return nil, fmt.Errorf("query item capabilities: %w", err)
	}
	defer rows.Close()
	result := make([]itemCapabilityFact, 0, len(ids))
	for rows.Next() {
		var fact itemCapabilityFact
		item, source, root := &fact.source.mediaFile.Item, &fact.source, &fact.source.root
		if err := rows.Scan(&item.ID, &item.LibraryID, &item.ParentID, &item.Type, &item.Path, &item.IsFolder,
			&fact.mediaFacts, &fact.hasStreams, &source.relativePath, &source.identity, &source.mediaFile.Size, &fact.modified,
			&root.id, &root.libraryID, &root.path, &root.allowedPath, &root.relativePath,
			&fact.ordinary, &fact.independent, &fact.deletionAllowed, &fact.deletionPending, &fact.publishing, &fact.libraryBusy,
			&fact.collection.ID, &fact.collection.OwnerID, &fact.collection.Kind, &fact.collection.IsLocked); err != nil {
			return nil, fmt.Errorf("read item capability facts: %w", err)
		}
		result = append(result, fact)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("finish item capability facts: %w", err)
	}
	return result, nil
}

func itemCapabilitySourceEligible(fact itemCapabilityFact) bool {
	source := fact.source
	item := &source.mediaFile.Item
	if item.IsFolder || (item.Type != "Movie" && item.Type != "Episode" && item.Type != "Video" && item.Type != "Audio") ||
		!fact.hasStreams || fact.modified == nil || fact.modified.IsZero() || source.identity == "" || source.mediaFile.Size <= 0 {
		return false
	}
	item.Media = &media.Info{}
	if len(fact.mediaFacts) > 256 || json.Unmarshal(fact.mediaFacts, item.Media) != nil ||
		item.Media.ProbeVersion < media.CurrentProbeVersion || item.Media.FileChangeTimeNs <= 0 {
		return false
	}
	return validateMediaSource(source) == nil
}

func readItemCapabilityBindings(ctx context.Context, tx pgx.Tx, ids []string) (map[string]bool, error) {
	result := make(map[string]bool, len(ids))
	if len(ids) == 0 {
		return result, nil
	}
	rows, err := tx.Query(ctx, `SELECT `+rootBindingMetadataColumns+`,r.storage_binding IS NOT NULL,
		CASE WHEN octet_length(r.storage_binding::text)<=$2 THEN r.storage_binding::text END,r.bound_at,
		CASE WHEN octet_length(r.bound_by)<=256 THEN r.bound_by ELSE '' END
		FROM library_roots r WHERE r.id=ANY($1::text[]) ORDER BY r.id`, ids, storagebinding.MaxDocumentBytes)
	if err != nil {
		return nil, fmt.Errorf("query item capability bindings: %w", err)
	}
	defer rows.Close()
	retainedBytes := 0
	for rows.Next() {
		var row rootBindingRow
		if err := rows.Scan(&row.root.id, &row.root.libraryID, &row.root.path, &row.root.allowedPath, &row.root.relativePath,
			&row.revision, &row.stored, &row.document, &row.boundAt, &row.boundBy); err != nil {
			return nil, fmt.Errorf("read item capability binding: %w", err)
		}
		retainedBytes += len(row.document)
		if retainedBytes > maxItemCapabilityBindingBytes {
			return nil, fmt.Errorf("%w: item capability binding budget exceeded", ErrUnavailable)
		}
		approved, err := row.validate()
		result[row.root.id] = err == nil && approved != nil
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("finish item capability bindings: %w", err)
	}
	return result, nil
}
