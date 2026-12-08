package library

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/notificationjournal"
)

type UserData struct {
	ItemID                string
	PlaybackPositionTicks int64
	PlayCount             int
	IsFavorite, Played    bool
	LastPlayedDate        *time.Time
	UnplayedItemCount     *int
	Rating                *float64
	Likes                 *bool
	HideFromResume        bool
}

// playbackAllowed is shared by source opening and event handling. Playback
// policy applies to administrators too; malformed policy fails closed.
func playbackAllowed(policy []byte) bool {
	parsed, err := identity.ParseRuntimePolicy(policy)
	return err == nil && parsed.EnableMediaPlayback && parsed.AllowsFeature(identity.FeaturePlayback)
}

func supportsUserData(itemType string) bool {
	switch itemType {
	case "Movie", "Series", "Season", "Episode", "Video", "Audio", "MusicVideo", "MusicAlbum", "MusicArtist", PlaylistKind, BoxSetKind:
		return true
	default:
		return false
	}
}

type stateItem struct {
	id, itemType, libraryID string
	isFolder                bool
	duration                int64
}

// Writes lock the account before reading its policy, so a concurrent disable or
// library-policy change cannot commit before a stale authorization writes data.
// These short transactions use the pool independently from the scan owner.
func (s *Store) beginStateWrite(ctx context.Context, subject Subject, requirePlayback bool) (pgx.Tx, libraryAccess, error) {
	if s == nil {
		return nil, libraryAccess{}, ErrInvalidInput
	}
	return s.beginStateWriteOnPool(ctx, subject, requirePlayback, s.pool)
}

func (s *Store) beginStateWriteOnPool(ctx context.Context, subject Subject, requirePlayback bool, pool *pgxpool.Pool) (pgx.Tx, libraryAccess, error) {
	if s == nil || pool == nil || !validSubject(subject) {
		return nil, libraryAccess{}, ErrInvalidInput
	}
	if s.closing.Load() {
		return nil, libraryAccess{}, ErrUnavailable
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		if subject.ApplicationCredentialID != "" {
			return nil, libraryAccess{}, fmt.Errorf("begin application state update: %w", err)
		}
		return nil, libraryAccess{}, fmt.Errorf("begin user state update: %w", err)
	}
	access, err := checkSubjectStateWrite(ctx, tx, subject, requirePlayback, true)
	if err != nil {
		rollback(tx)
		return nil, libraryAccess{}, err
	}
	return tx, access, nil
}

func lockStateItem(ctx context.Context, tx pgx.Tx, access libraryAccess, itemID string, playable bool) (stateItem, error) {
	return lockStateItemWithMedia(ctx, tx, access, itemID, playable, playable)
}

func lockStateItemWithMedia(ctx context.Context, tx pgx.Tx, access libraryAccess, itemID string, playable, needMedia bool) (stateItem, error) {
	if strings.TrimSpace(itemID) == "" || strings.ContainsRune(itemID, '\x00') {
		return stateItem{}, ErrInvalidInput
	}
	mediaCol := "NULL::jsonb"
	if playable || needMedia {
		mediaCol = "i.media"
	}
	var item stateItem
	var raw []byte
	batch := &pgx.Batch{}
	batch.Queue(`SELECT i.id, i.type, i.library_id, i.is_folder, `+mediaCol+` FROM items i
		WHERE i.id = $1 AND `+access.directSQL("i")+` FOR SHARE OF i`,
		itemID)
	// Keep a separate statement snapshot after SHARE. A scanner may publish a
	// theme marker or relationship while the first statement waits for its lock.
	batch.Queue("SELECT "+access.directSQL("i")+" FROM items i WHERE i.id=$1", itemID)
	results := tx.SendBatch(ctx, batch)
	defer results.Close()
	err := results.QueryRow().Scan(&item.id, &item.itemType, &item.libraryID, &item.isFolder, &raw)
	if errors.Is(err, pgx.ErrNoRows) {
		_ = results.Close()
		return stateItem{}, ErrNotFound
	}
	if err != nil {
		_ = results.Close()
		return stateItem{}, fmt.Errorf("authorize user state item: %w", err)
	}
	var direct bool
	err = results.QueryRow().Scan(&direct)
	closeErr := results.Close()
	if err != nil {
		return stateItem{}, fmt.Errorf("recheck user state item visibility: %w", err)
	}
	if closeErr != nil {
		return stateItem{}, fmt.Errorf("complete user state item lock: %w", closeErr)
	}
	if !direct {
		return stateItem{}, ErrNotFound
	}
	if !supportsUserData(item.itemType) {
		return stateItem{}, ErrNotFound
	}
	if len(raw) > 0 && string(raw) != "null" {
		var info media.Info
		if err := json.Unmarshal(raw, &info); err != nil {
			return stateItem{}, fmt.Errorf("read user state media duration: %w", err)
		}
		item.duration = info.DurationTicks
	}
	if item.duration < 0 || (playable && (item.isFolder || len(raw) == 0 || string(raw) == "null")) {
		return stateItem{}, ErrNotFound
	}
	return item, nil
}

const userDataColumns = `item_id, playback_position_ticks, play_count, is_favorite, played, last_played_at, rating, likes, hide_from_resume`

func scanUserData(row rowScanner) (UserData, error) {
	var data UserData
	err := row.Scan(&data.ItemID, &data.PlaybackPositionTicks, &data.PlayCount, &data.IsFavorite, &data.Played, &data.LastPlayedDate,
		&data.Rating, &data.Likes, &data.HideFromResume)
	if data.LastPlayedDate != nil {
		utc := data.LastPlayedDate.UTC()
		data.LastPlayedDate = &utc
	}
	return data, err
}

func lockUserData(ctx context.Context, tx pgx.Tx, userID, itemID string) (UserData, error) {
	batch := &pgx.Batch{}
	batch.Queue(`INSERT INTO user_item_data (user_id, item_id) VALUES ($1, $2)
		ON CONFLICT (user_id, item_id) DO NOTHING`, userID, itemID)
	batch.Queue("SELECT "+userDataColumns+" FROM user_item_data WHERE user_id = $1 AND item_id = $2 FOR UPDATE", userID, itemID)
	results := tx.SendBatch(ctx, batch)
	defer results.Close()
	if _, err := results.Exec(); err != nil {
		_ = results.Close()
		return UserData{}, fmt.Errorf("initialize user item data: %w", err)
	}
	data, err := scanUserData(results.QueryRow())
	closeErr := results.Close()
	if err != nil {
		return UserData{}, fmt.Errorf("lock user item data: %w", err)
	}
	if closeErr != nil {
		return UserData{}, fmt.Errorf("complete user item data lock: %w", closeErr)
	}
	return data, nil
}

func (s *Store) GetUserData(ctx context.Context, userID, itemID string) (UserData, error) {
	return s.GetUserDataFor(ctx, Subject{UserID: userID}, itemID)
}

// GetUserDataFor always requires an explicit target account.
func (s *Store) GetUserDataFor(ctx context.Context, subject Subject, itemID string) (UserData, error) {
	items, err := s.GetUserDataBatchFor(ctx, subject, []string{itemID})
	if err != nil {
		return UserData{}, err
	}
	data, exists := items[itemID]
	if !exists {
		return UserData{}, ErrNotFound
	}
	return data, nil
}

// GetUserDataBatch returns authorized supported items, including their defaults.
// Missing, unsupported, and invisible identifiers are absent from the map.
func (s *Store) GetUserDataBatch(ctx context.Context, userID string, itemIDs []string) (map[string]UserData, error) {
	return s.GetUserDataBatchFor(ctx, Subject{UserID: userID}, itemIDs)
}

// GetUserDataBatchFor projects an existing target within its catalog visibility.
func (s *Store) GetUserDataBatchFor(ctx context.Context, subject Subject, itemIDs []string) (map[string]UserData, error) {
	if strings.TrimSpace(subject.UserID) == "" || len(itemIDs) > 1000 {
		return nil, ErrInvalidInput
	}
	userID := subject.UserID
	for _, id := range itemIDs {
		if strings.TrimSpace(id) == "" || strings.ContainsRune(id, '\x00') {
			return nil, ErrInvalidInput
		}
	}
	tx, access, err := s.beginSubjectRead(ctx, subject)
	if err != nil {
		return nil, err
	}
	defer rollback(tx)
	rows, err := tx.Query(ctx, `SELECT i.id, COALESCE(data.playback_position_ticks, 0),
		COALESCE(data.play_count, 0), COALESCE(data.is_favorite, false), COALESCE(data.played, false), data.last_played_at,
		data.rating, data.likes, COALESCE(data.hide_from_resume, false)
		FROM items i LEFT JOIN user_item_data data ON data.item_id = i.id AND data.user_id = $1
		WHERE i.id = ANY($2::text[])
		AND i.type IN (`+userDataFolderTypesSQL+`) AND `+access.directSQL("i"),
		userID, itemIDs)
	if err != nil {
		return nil, fmt.Errorf("query user item data: %w", err)
	}
	defer rows.Close()
	result := make(map[string]UserData)
	for rows.Next() {
		data, err := scanUserData(rows)
		if err != nil {
			return nil, fmt.Errorf("read user item data: %w", err)
		}
		result[data.ItemID] = data
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read user item data list: %w", err)
	}
	rows.Close()
	if err := deriveUserDataFolders(ctx, tx, userID, result, access); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("complete user item data read: %w", err)
	}
	return result, nil
}

func (s *Store) SetFavorite(ctx context.Context, userID, itemID string, favorite bool) (UserData, error) {
	return s.SetFavoriteFor(ctx, Subject{UserID: userID}, itemID, favorite)
}

// SetFavoriteFor updates only the explicitly selected account's item state.
func (s *Store) SetFavoriteFor(ctx context.Context, subject Subject, itemID string, favorite bool) (UserData, error) {
	if strings.TrimSpace(subject.UserID) == "" {
		return UserData{}, ErrInvalidInput
	}
	userID := subject.UserID
	tx, access, err := s.beginSubjectStateWrite(ctx, subject, false)
	if err != nil {
		return UserData{}, err
	}
	defer rollback(tx)
	item, err := lockStateItemWithMedia(ctx, tx, access, itemID, false, false)
	if err != nil {
		return UserData{}, err
	}
	data, err := scanUserData(txQueryRowCached(ctx, tx, usePoolCachedStatement(s.pool), `INSERT INTO user_item_data (user_id, item_id, is_favorite, updated_at)
		VALUES ($1, $2, $3, now())
		ON CONFLICT (user_id, item_id) DO UPDATE SET is_favorite = EXCLUDED.is_favorite, updated_at = now()
		RETURNING `+userDataColumns, userID, itemID, favorite))
	if err != nil {
		return UserData{}, fmt.Errorf("set favorite state: %w", err)
	}
	if item.isFolder {
		derived := map[string]UserData{itemID: data}
		if err := deriveUserDataFolders(ctx, tx, userID, derived, access); err != nil {
			return UserData{}, err
		}
		data = derived[itemID]
	}
	if err := notificationjournal.RecordUserData(ctx, tx, userID, notificationjournal.Reference{Kind: "Item", ID: itemID}, false); err != nil {
		return UserData{}, err
	}
	if _, err := checkSubjectStateWrite(ctx, tx, subject, false, false); err != nil {
		return UserData{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return UserData{}, fmt.Errorf("commit favorite state: %w", err)
	}
	return data, nil
}

// SetPlayed updates a supported folder and its ordinary same-library descendants
// in one transaction, preserving attachment history. An explicitly selected
// active theme remains writable. Folder summaries use only ordinary leaves.
func (s *Store) SetPlayed(ctx context.Context, userID, itemID string, played bool, datePlayed *time.Time) (UserData, error) {
	return s.SetPlayedFor(ctx, Subject{UserID: userID}, itemID, played, datePlayed)
}

// SetPlayedFor updates the explicit account's visible folder members. BoxSet
// references may cross libraries; playlists expose derived state without a
// bulk-marking contract and therefore reject this mutation explicitly.
func (s *Store) SetPlayedFor(ctx context.Context, subject Subject, itemID string, played bool, datePlayed *time.Time) (UserData, error) {
	if strings.TrimSpace(subject.UserID) == "" {
		return UserData{}, ErrInvalidInput
	}
	userID := subject.UserID
	if datePlayed != nil {
		utc := datePlayed.UTC()
		if utc.Year() < 1 || utc.Year() > 9999 {
			return UserData{}, ErrInvalidInput
		}
		datePlayed = &utc
	}
	callerCtx := ctx
	tx, access, err := s.beginPlayedStateWrite(ctx, subject, itemID)
	if err != nil {
		return UserData{}, err
	}
	defer rollback(tx)
	if owned, ok := tx.(*ownedTx); ok {
		ctx = owned.ctx
	}
	item, err := lockStateItemWithMedia(ctx, tx, access, itemID, false, false)
	if err != nil {
		return UserData{}, err
	}
	if item.itemType == PlaylistKind {
		return UserData{}, fmt.Errorf("%w: playlist played state is derived from its members", ErrInvalidInput)
	}
	var data UserData
	if !item.isFolder {
		data, err = scanUserData(txQueryRowCached(ctx, tx, usePoolCachedStatement(s.pool), `INSERT INTO user_item_data
			(user_id, item_id, playback_position_ticks, played, play_count, last_played_at, updated_at)
			VALUES ($1, $2, 0, $3, CASE WHEN $3 THEN 1 ELSE 0 END,
				CASE WHEN $3 THEN COALESCE($4::timestamptz, now()) ELSE NULL END, clock_timestamp())
			ON CONFLICT (user_id, item_id) DO UPDATE SET
				playback_position_ticks = 0,
				played = $3,
				play_count = CASE WHEN $3 THEN GREATEST(user_item_data.play_count, 1) ELSE 0 END,
				last_played_at = CASE WHEN NOT $3 THEN NULL ELSE COALESCE($4::timestamptz, user_item_data.last_played_at, now()) END,
				updated_at = clock_timestamp()
			RETURNING `+userDataColumns, userID, itemID, played, datePlayed))
		if err != nil {
			return UserData{}, fmt.Errorf("set played state: %w", err)
		}
	} else {
		itemIDs, err := lockPlayedTargets(ctx, tx, item, access)
		if err != nil {
			return UserData{}, err
		}
		if err := lockUserDataTargets(ctx, tx, userID, itemIDs); err != nil {
			return UserData{}, err
		}
		_, err = tx.Exec(ctx, `UPDATE user_item_data data SET playback_position_ticks = 0,
			played = $3, play_count = CASE WHEN i.is_folder THEN 0 WHEN $3 THEN GREATEST(data.play_count, 1) ELSE 0 END,
			last_played_at = CASE WHEN i.is_folder OR NOT $3 THEN NULL ELSE COALESCE($4::timestamptz, data.last_played_at, now()) END,
			updated_at = clock_timestamp() FROM items i WHERE data.user_id = $1 AND data.item_id = ANY($2::text[]) AND i.id = data.item_id`,
			userID, itemIDs, played, datePlayed)
		if err != nil {
			return UserData{}, fmt.Errorf("set played state: %w", err)
		}
		data, err = scanUserData(tx.QueryRow(ctx, "SELECT "+userDataColumns+" FROM user_item_data WHERE user_id = $1 AND item_id = $2", userID, itemID))
		if err != nil {
			return UserData{}, err
		}
		derived := map[string]UserData{itemID: data}
		if err := deriveUserDataFolders(ctx, tx, userID, derived, access); err != nil {
			return UserData{}, err
		}
		data = derived[itemID]
	}
	if err := notificationjournal.RecordUserData(ctx, tx, userID, notificationjournal.Reference{Kind: "Item", ID: itemID}, true); err != nil {
		return UserData{}, err
	}
	if _, err := checkSubjectStateWrite(ctx, tx, subject, false, false); err != nil {
		return UserData{}, err
	}
	if _, owned := tx.(*ownedTx); owned {
		err = commitCollectionWrite(callerCtx, tx)
	} else {
		err = tx.Commit(ctx)
	}
	if err != nil {
		return UserData{}, fmt.Errorf("commit played state: %w", err)
	}
	return data, nil
}

func lockPlayedTargets(ctx context.Context, tx pgx.Tx, root stateItem, scopes ...libraryAccess) ([]string, error) {
	access := unrestrictedLibraryAccess()
	if len(scopes) != 0 {
		access = scopes[0]
	}
	if !root.isFolder {
		return []string{root.id}, nil
	}
	if root.itemType == BoxSetKind {
		return lockCollectionPlayedTargets(ctx, tx, root, access)
	}
	rows, err := tx.Query(ctx, `WITH RECURSIVE targets AS (
		SELECT i.id, i.library_id FROM items i WHERE i.id = $1 AND i.library_id = $2 AND `+access.ordinarySQL("i")+`
		UNION
		SELECT child.id, child.library_id FROM items child JOIN targets parent
			ON child.parent_id = parent.id AND child.library_id = parent.library_id
		WHERE `+access.ordinarySQL("child")+`
	) SELECT i.id FROM items i JOIN targets target ON target.id = i.id AND target.library_id = i.library_id
	WHERE i.type IN (`+userDataPhysicalTypesSQL+`) AND `+access.ordinarySQL("i")+`
	ORDER BY i.id FOR SHARE OF i`, root.id, root.libraryID)
	if err != nil {
		return nil, fmt.Errorf("lock played folder descendants: %w", err)
	}
	defer rows.Close()
	ids := make([]string, 0)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	// The classification writer takes UPDATE locks on these same item rows.
	// Recheck in a fresh statement before any user-data row is created or changed;
	// a marker committed while the locking query waited must reject the batch.
	var ordinaryCount int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM items i
		WHERE i.id=ANY($1::text[]) AND i.library_id=$2 AND `+access.ordinarySQL("i"), ids, root.libraryID).Scan(&ordinaryCount); err != nil {
		return nil, fmt.Errorf("recheck played folder item visibility: %w", err)
	}
	if ordinaryCount != len(ids) || ordinaryCount == 0 {
		return nil, ErrNotFound
	}
	return ids, nil
}

func lockUserDataTargets(ctx context.Context, tx pgx.Tx, userID string, ids []string) error {
	// All bulk writers acquire user-data rows in the same order. Single-item
	// playback writers never lock a second user-data row or a parent state row.
	if _, err := tx.Exec(ctx, `INSERT INTO user_item_data (user_id, item_id)
		SELECT $1, id FROM unnest($2::text[]) AS target(id) ORDER BY id
		ON CONFLICT (user_id, item_id) DO NOTHING`, userID, ids); err != nil {
		return fmt.Errorf("initialize played folder data: %w", err)
	}
	rows, err := tx.Query(ctx, `SELECT item_id FROM user_item_data
		WHERE user_id = $1 AND item_id = ANY($2::text[]) ORDER BY item_id FOR UPDATE`, userID, ids)
	if err != nil {
		return fmt.Errorf("lock played folder user data: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
	}
	return rows.Err()
}
