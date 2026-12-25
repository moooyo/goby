package collections

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PGRepository persists collections, ordered entries, and shares in the
// normalized PostgreSQL 17 tables defined by 0001_clean_room_schema.sql.
// All queries are strictly pgx SimpleProtocol-safe for PgBouncer transaction pooling.
type PGRepository struct {
	pool *pgxpool.Pool
}

// NewPGRepository constructs a PostgreSQL-backed Repository using pool.
func NewPGRepository(pool *pgxpool.Pool) *PGRepository {
	return &PGRepository{pool: pool}
}

var (
	_ Repository                      = (*PGRepository)(nil)
	_ transactionalUpdateRepository   = (*PGRepository)(nil)
	_ transactionalMutationRepository = (*PGRepository)(nil)
)

func (r *PGRepository) Create(ctx context.Context, col Collection, itemIDs []int64) (Collection, error) {
	if r == nil || r.pool == nil {
		return Collection{}, errors.New("collections: nil pg pool")
	}

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return Collection{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var ownerID *int64
	if col.OwnerUserID > 0 {
		v := col.OwnerUserID
		ownerID = &v
	}

	out := col
	var kindRaw, visRaw string
	err = tx.QueryRow(ctx, `
		INSERT INTO collections (
			kind, owner_user_id, visibility, title, sort_title,
			overview, poster_blob_key, created_at, updated_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		RETURNING id, kind, COALESCE(owner_user_id, 0), visibility, title, sort_title,
			overview, poster_blob_key, created_at, updated_at`,
		string(col.Kind),
		ownerID,
		string(col.Visibility),
		col.Title,
		col.SortTitle,
		col.Overview,
		col.PosterBlobKey,
		col.CreatedAt.UTC(),
		col.UpdatedAt.UTC(),
	).Scan(
		&out.ID,
		&kindRaw,
		&out.OwnerUserID,
		&visRaw,
		&out.Title,
		&out.SortTitle,
		&out.Overview,
		&out.PosterBlobKey,
		&out.CreatedAt,
		&out.UpdatedAt,
	)
	if err != nil {
		return Collection{}, mapPGError(err)
	}
	out.Kind = Kind(kindRaw)
	out.Visibility = Visibility(visRaw)

	if len(itemIDs) > 0 {
		positions := make([]int, len(itemIDs))
		for pos := range itemIDs {
			positions[pos] = pos
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO collection_entries (collection_id, item_id, position, added_at)
			SELECT $1, u.item_id, u.pos, $4
			FROM unnest($2::bigint[], $3::integer[]) AS u(item_id, pos)`,
			out.ID, itemIDs, positions, out.CreatedAt.UTC(),
		); err != nil {
			return Collection{}, mapPGError(err)
		}
	}
	out.ItemCount = len(itemIDs)

	if err := tx.Commit(ctx); err != nil {
		return Collection{}, mapPGError(err)
	}
	return out, nil
}

func (r *PGRepository) GetDetail(ctx context.Context, collectionID int64) (CollectionDetail, error) {
	if r == nil || r.pool == nil {
		return CollectionDetail{}, errors.New("collections: nil pg pool")
	}

	batch := &pgx.Batch{}
	batch.Queue(`
		SELECT
			id, kind, COALESCE(owner_user_id, 0), visibility,
			title, sort_title, overview, poster_blob_key,
			created_at, updated_at
		FROM collections
		WHERE id = $1`, collectionID)
	batch.Queue(`
		SELECT collection_id, item_id, position, added_at
		FROM collection_entries
		WHERE collection_id = $1
		ORDER BY position ASC, item_id ASC`, collectionID)
	batch.Queue(`
		SELECT collection_id, user_id, can_edit
		FROM collection_shares
		WHERE collection_id = $1
		ORDER BY user_id ASC`, collectionID)

	br := r.pool.SendBatch(ctx, batch)
	defer func() { _ = br.Close() }()

	var (
		col     Collection
		kindRaw string
		visRaw  string
	)
	if err := br.QueryRow().Scan(
		&col.ID, &kindRaw, &col.OwnerUserID, &visRaw,
		&col.Title, &col.SortTitle, &col.Overview, &col.PosterBlobKey,
		&col.CreatedAt, &col.UpdatedAt,
	); err != nil {
		return CollectionDetail{}, mapPGError(err)
	}
	col.Kind = Kind(kindRaw)
	col.Visibility = Visibility(visRaw)

	entRows, err := br.Query()
	if err != nil {
		return CollectionDetail{}, mapPGError(err)
	}
	entries := make([]Entry, 0)
	for entRows.Next() {
		var e Entry
		if err := entRows.Scan(&e.CollectionID, &e.ItemID, &e.Position, &e.AddedAt); err != nil {
			entRows.Close()
			return CollectionDetail{}, mapPGError(err)
		}
		entries = append(entries, e)
	}
	entRows.Close()
	if err := entRows.Err(); err != nil {
		return CollectionDetail{}, mapPGError(err)
	}

	shareRows, err := br.Query()
	if err != nil {
		return CollectionDetail{}, mapPGError(err)
	}
	var shares []Share
	for shareRows.Next() {
		var s Share
		if err := shareRows.Scan(&s.CollectionID, &s.UserID, &s.CanEdit); err != nil {
			shareRows.Close()
			return CollectionDetail{}, mapPGError(err)
		}
		shares = append(shares, s)
	}
	shareRows.Close()
	if err := shareRows.Err(); err != nil {
		return CollectionDetail{}, mapPGError(err)
	}

	col.ItemCount = len(entries)
	return CollectionDetail{
		Collection: col,
		Entries:    entries,
		Shares:     shares,
	}, nil
}

func (r *PGRepository) ListAccessible(ctx context.Context, actor Actor, filter ListFilter) ([]Collection, int, error) {
	if r == nil || r.pool == nil {
		return nil, 0, errors.New("collections: nil pg pool")
	}

	var (
		rows pgx.Rows
		err  error
	)

	switch {
	case actor.IsAdmin && filter.Kind != "":
		rows, err = r.pool.Query(ctx, `
			SELECT
				c.id, c.kind, COALESCE(c.owner_user_id, 0), c.visibility,
				c.title, c.sort_title, c.overview, c.poster_blob_key,
				c.created_at, c.updated_at,
				(SELECT COUNT(*) FROM collection_entries ce WHERE ce.collection_id = c.id),
				TRUE,
				COUNT(*) OVER()
			FROM collections c
			WHERE c.kind = $1
			ORDER BY lower(c.sort_title) COLLATE "C" ASC, c.id ASC
			LIMIT $2 OFFSET $3`,
			string(filter.Kind), filter.Limit, filter.Offset,
		)

	case actor.IsAdmin:
		rows, err = r.pool.Query(ctx, `
			SELECT
				c.id, c.kind, COALESCE(c.owner_user_id, 0), c.visibility,
				c.title, c.sort_title, c.overview, c.poster_blob_key,
				c.created_at, c.updated_at,
				(SELECT COUNT(*) FROM collection_entries ce WHERE ce.collection_id = c.id),
				TRUE,
				COUNT(*) OVER()
			FROM collections c
			ORDER BY lower(c.sort_title) COLLATE "C" ASC, c.id ASC
			LIMIT $1 OFFSET $2`,
			filter.Limit, filter.Offset,
		)

	case filter.Kind != "":
		rows, err = r.pool.Query(ctx, `
			SELECT
				c.id, c.kind, COALESCE(c.owner_user_id, 0), c.visibility,
				c.title, c.sort_title, c.overview, c.poster_blob_key,
				c.created_at, c.updated_at,
				(SELECT COUNT(*) FROM collection_entries ce WHERE ce.collection_id = c.id),
				(
					c.owner_user_id = $2
					OR COALESCE((
						SELECT cs.can_edit FROM collection_shares cs
						WHERE cs.collection_id = c.id AND cs.user_id = $2
					), FALSE)
				),
				COUNT(*) OVER()
			FROM collections c
			WHERE c.kind = $1
				AND (
					c.visibility = 'public'
					OR c.owner_user_id = $2
					OR EXISTS (
						SELECT 1 FROM collection_shares cs
						WHERE cs.collection_id = c.id AND cs.user_id = $2
					)
				)
			ORDER BY lower(c.sort_title) COLLATE "C" ASC, c.id ASC
			LIMIT $3 OFFSET $4`,
			string(filter.Kind), actor.UserID, filter.Limit, filter.Offset,
		)

	default:
		rows, err = r.pool.Query(ctx, `
			SELECT
				c.id, c.kind, COALESCE(c.owner_user_id, 0), c.visibility,
				c.title, c.sort_title, c.overview, c.poster_blob_key,
				c.created_at, c.updated_at,
				(SELECT COUNT(*) FROM collection_entries ce WHERE ce.collection_id = c.id),
				(
					c.owner_user_id = $1
					OR COALESCE((
						SELECT cs.can_edit FROM collection_shares cs
						WHERE cs.collection_id = c.id AND cs.user_id = $1
					), FALSE)
				),
				COUNT(*) OVER()
			FROM collections c
			WHERE
				c.visibility = 'public'
				OR c.owner_user_id = $1
				OR EXISTS (
					SELECT 1 FROM collection_shares cs
					WHERE cs.collection_id = c.id AND cs.user_id = $1
				)
			ORDER BY lower(c.sort_title) COLLATE "C" ASC, c.id ASC
			LIMIT $2 OFFSET $3`,
			actor.UserID, filter.Limit, filter.Offset,
		)
	}
	if err != nil {
		return nil, 0, mapPGError(err)
	}
	defer rows.Close()

	var total int
	out := make([]Collection, 0)
	for rows.Next() {
		var (
			c             Collection
			kindRaw       string
			visRaw        string
			itemCount     int64
			canEditResult bool
			totalCount    int64
		)
		if err := rows.Scan(
			&c.ID, &kindRaw, &c.OwnerUserID, &visRaw,
			&c.Title, &c.SortTitle, &c.Overview, &c.PosterBlobKey,
			&c.CreatedAt, &c.UpdatedAt,
			&itemCount, &canEditResult, &totalCount,
		); err != nil {
			return nil, 0, mapPGError(err)
		}
		c.Kind = Kind(kindRaw)
		c.Visibility = Visibility(visRaw)
		c.ItemCount = int(itemCount)
		c.CanEdit = canEditResult
		total = int(totalCount)
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, mapPGError(err)
	}

	// When an empty page is requested past the end (Offset > 0) or with Limit == 0,
	// COUNT(*) OVER() yields no rows; compute exact total on that rare path only.
	if len(out) == 0 && (filter.Offset > 0 || filter.Limit == 0) {
		total, err = r.countAccessible(ctx, actor, filter.Kind)
		if err != nil {
			return nil, 0, mapPGError(err)
		}
	}
	return out, total, nil
}

func (r *PGRepository) countAccessible(ctx context.Context, actor Actor, kind Kind) (int, error) {
	var (
		total int
		err   error
	)
	switch {
	case actor.IsAdmin && kind != "":
		err = r.pool.QueryRow(ctx, `
			SELECT COUNT(*) FROM collections c WHERE c.kind = $1`,
			string(kind),
		).Scan(&total)
	case actor.IsAdmin:
		err = r.pool.QueryRow(ctx, `SELECT COUNT(*) FROM collections`).Scan(&total)
	case kind != "":
		err = r.pool.QueryRow(ctx, `
			SELECT COUNT(*)
			FROM collections c
			WHERE c.kind = $1
				AND (
					c.visibility = 'public'
					OR c.owner_user_id = $2
					OR EXISTS (
						SELECT 1 FROM collection_shares cs
						WHERE cs.collection_id = c.id AND cs.user_id = $2
					)
				)`,
			string(kind), actor.UserID,
		).Scan(&total)
	default:
		err = r.pool.QueryRow(ctx, `
			SELECT COUNT(*)
			FROM collections c
			WHERE
				c.visibility = 'public'
				OR c.owner_user_id = $1
				OR EXISTS (
					SELECT 1 FROM collection_shares cs
					WHERE cs.collection_id = c.id AND cs.user_id = $1
				)`,
			actor.UserID,
		).Scan(&total)
	}
	return total, err
}

const lockCollectionForUpdateSQL = `
	SELECT
		id, kind, COALESCE(owner_user_id, 0), visibility,
		title, sort_title, overview, poster_blob_key,
		created_at, updated_at
	FROM collections
	WHERE id = $1
	FOR UPDATE`

const updateCollectionAuthorizedSQL = `
	UPDATE collections
	SET
		visibility = $2,
		title = $3,
		sort_title = $4,
		overview = $5,
		poster_blob_key = $6,
		updated_at = $7
	WHERE id = $1
	RETURNING id, kind, COALESCE(owner_user_id, 0), visibility, title, sort_title,
		overview, poster_blob_key, created_at, updated_at,
		(SELECT COUNT(*)::int FROM collection_entries ce WHERE ce.collection_id = $1)`

// UpdateAuthorized locks the target collection row FOR UPDATE, verifies actor's
// edit/manage permissions against committed state in the same transaction, and
// applies the update atomically to eliminate read-then-write TOCTOU races.
func (r *PGRepository) UpdateAuthorized(
	ctx context.Context,
	actor Actor,
	collectionID int64,
	input UpdateInput,
	now time.Time,
) (Collection, error) {
	if r == nil || r.pool == nil {
		return Collection{}, errors.New("collections: nil pg pool")
	}

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return Collection{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var (
		col     Collection
		kindRaw string
		visRaw  string
	)
	if err := tx.QueryRow(ctx, lockCollectionForUpdateSQL, collectionID).Scan(
		&col.ID, &kindRaw, &col.OwnerUserID, &visRaw,
		&col.Title, &col.SortTitle, &col.Overview, &col.PosterBlobKey,
		&col.CreatedAt, &col.UpdatedAt,
	); err != nil {
		return Collection{}, mapPGError(err)
	}
	col.Kind = Kind(kindRaw)
	col.Visibility = Visibility(visRaw)

	var shares []Share
	if !canManage(actor, col) && actor.UserID > 0 {
		var canEditShare bool
		sErr := tx.QueryRow(ctx, `
			SELECT can_edit
			FROM collection_shares
			WHERE collection_id = $1 AND user_id = $2
			FOR SHARE`, collectionID, actor.UserID,
		).Scan(&canEditShare)
		if sErr != nil && !errors.Is(sErr, pgx.ErrNoRows) {
			return Collection{}, mapPGError(sErr)
		}
		if sErr == nil {
			shares = []Share{{CollectionID: collectionID, UserID: actor.UserID, CanEdit: canEditShare}}
		}
	}

	nextCol, err := applyCollectionUpdate(actor, col, shares, input, now)
	if err != nil {
		return Collection{}, err
	}

	var out Collection
	if err := tx.QueryRow(ctx, updateCollectionAuthorizedSQL,
		nextCol.ID,
		string(nextCol.Visibility),
		nextCol.Title,
		nextCol.SortTitle,
		nextCol.Overview,
		nextCol.PosterBlobKey,
		nextCol.UpdatedAt.UTC(),
	).Scan(
		&out.ID,
		&kindRaw,
		&out.OwnerUserID,
		&visRaw,
		&out.Title,
		&out.SortTitle,
		&out.Overview,
		&out.PosterBlobKey,
		&out.CreatedAt,
		&out.UpdatedAt,
		&out.ItemCount,
	); err != nil {
		return Collection{}, mapPGError(err)
	}
	out.Kind = Kind(kindRaw)
	out.Visibility = Visibility(visRaw)
	out.CanEdit = true

	if err := tx.Commit(ctx); err != nil {
		return Collection{}, mapPGError(err)
	}
	return out, nil
}

func (r *PGRepository) Update(ctx context.Context, col Collection) (Collection, error) {
	if r == nil || r.pool == nil {
		return Collection{}, errors.New("collections: nil pg pool")
	}

	var (
		out     Collection
		kindRaw string
		visRaw  string
	)
	err := r.pool.QueryRow(ctx, `
		UPDATE collections
		SET
			visibility = $2,
			title = $3,
			sort_title = $4,
			overview = $5,
			poster_blob_key = $6,
			updated_at = $7
		WHERE id = $1
		RETURNING id, kind, COALESCE(owner_user_id, 0), visibility, title, sort_title,
			overview, poster_blob_key, created_at, updated_at`,
		col.ID,
		string(col.Visibility),
		col.Title,
		col.SortTitle,
		col.Overview,
		col.PosterBlobKey,
		col.UpdatedAt.UTC(),
	).Scan(
		&out.ID,
		&kindRaw,
		&out.OwnerUserID,
		&visRaw,
		&out.Title,
		&out.SortTitle,
		&out.Overview,
		&out.PosterBlobKey,
		&out.CreatedAt,
		&out.UpdatedAt,
	)
	if err != nil {
		return Collection{}, mapPGError(err)
	}
	out.Kind = Kind(kindRaw)
	out.Visibility = Visibility(visRaw)
	return out, nil
}

func lockCollectionForManageTx(ctx context.Context, tx pgx.Tx, actor Actor, collectionID int64) (Collection, error) {
	col, err := queryCollectionRow(ctx, tx, collectionID, true)
	if err != nil {
		return Collection{}, err
	}
	if !canManage(actor, col) {
		return Collection{}, ErrForbidden
	}
	return col, nil
}

func lockCollectionForEditTx(ctx context.Context, tx pgx.Tx, actor Actor, collectionID int64) (Collection, error) {
	col, err := queryCollectionRow(ctx, tx, collectionID, true)
	if err != nil {
		return Collection{}, err
	}
	if canManage(actor, col) {
		return col, nil
	}
	var shares []Share
	if actor.UserID > 0 {
		var canEditShare bool
		sErr := tx.QueryRow(ctx, `
			SELECT can_edit
			FROM collection_shares
			WHERE collection_id = $1 AND user_id = $2
			FOR SHARE`, collectionID, actor.UserID,
		).Scan(&canEditShare)
		if sErr != nil && !errors.Is(sErr, pgx.ErrNoRows) {
			return Collection{}, mapPGError(sErr)
		}
		if sErr == nil {
			shares = []Share{{CollectionID: collectionID, UserID: actor.UserID, CanEdit: canEditShare}}
		}
	}
	if !canEdit(actor, col, shares) {
		return Collection{}, ErrForbidden
	}
	return col, nil
}

// DeleteAuthorized locks the collection row FOR UPDATE, verifies owner/admin
// privileges against committed state, and deletes the collection atomically.
func (r *PGRepository) DeleteAuthorized(ctx context.Context, actor Actor, collectionID int64) error {
	if r == nil || r.pool == nil {
		return errors.New("collections: nil pg pool")
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := lockCollectionForManageTx(ctx, tx, actor, collectionID); err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `DELETE FROM collections WHERE id = $1`, collectionID)
	if err != nil {
		return mapPGError(err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return mapPGError(tx.Commit(ctx))
}

func (r *PGRepository) Delete(ctx context.Context, collectionID int64) error {
	if r == nil || r.pool == nil {
		return errors.New("collections: nil pg pool")
	}
	tag, err := r.pool.Exec(ctx, `DELETE FROM collections WHERE id = $1`, collectionID)
	if err != nil {
		return mapPGError(err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// AddItemsAuthorized locks the collection FOR UPDATE, verifies edit ACLs in
// the same transaction, and appends deduplicated items atomically.
func (r *PGRepository) AddItemsAuthorized(ctx context.Context, actor Actor, collectionID int64, itemIDs []int64, now time.Time) (CollectionDetail, error) {
	return r.addItems(ctx, &actor, collectionID, itemIDs, now)
}

func (r *PGRepository) AddItems(ctx context.Context, collectionID int64, itemIDs []int64, now time.Time) (CollectionDetail, error) {
	return r.addItems(ctx, nil, collectionID, itemIDs, now)
}

func (r *PGRepository) addItems(ctx context.Context, actor *Actor, collectionID int64, itemIDs []int64, now time.Time) (CollectionDetail, error) {
	if r == nil || r.pool == nil {
		return CollectionDetail{}, errors.New("collections: nil pg pool")
	}

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return CollectionDetail{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var col Collection
	if actor != nil {
		col, err = lockCollectionForEditTx(ctx, tx, *actor, collectionID)
	} else {
		col, err = queryCollectionRow(ctx, tx, collectionID, true)
	}
	if err != nil {
		return CollectionDetail{}, err
	}
	entries, err := queryEntries(ctx, tx, collectionID)
	if err != nil {
		return CollectionDetail{}, err
	}

	if len(itemIDs) == 0 {
		shares, err := queryShares(ctx, tx, collectionID)
		if err != nil {
			return CollectionDetail{}, err
		}
		if err := tx.Commit(ctx); err != nil {
			return CollectionDetail{}, mapPGError(err)
		}
		col.ItemCount = len(entries)
		return CollectionDetail{Collection: col, Entries: entries, Shares: shares}, nil
	}

	existing := make(map[int64]struct{}, len(entries))
	maxPos := -1
	for _, e := range entries {
		existing[e.ItemID] = struct{}{}
		if e.Position > maxPos {
			maxPos = e.Position
		}
	}

	nowUTC := now.UTC()
	nextPos := maxPos + 1
	newItemIDs := make([]int64, 0, len(itemIDs))
	newPositions := make([]int, 0, len(itemIDs))
	for _, itemID := range itemIDs {
		if _, dup := existing[itemID]; dup {
			continue
		}
		existing[itemID] = struct{}{}
		newItemIDs = append(newItemIDs, itemID)
		newPositions = append(newPositions, nextPos)
		entries = append(entries, Entry{
			CollectionID: collectionID,
			ItemID:       itemID,
			Position:     nextPos,
			AddedAt:      nowUTC,
		})
		nextPos++
	}
	if len(newItemIDs) > 0 {
		if _, err := tx.Exec(ctx, `
			INSERT INTO collection_entries (collection_id, item_id, position, added_at)
			SELECT $1, u.item_id, u.pos, $4
			FROM unnest($2::bigint[], $3::integer[]) AS u(item_id, pos)`,
			collectionID, newItemIDs, newPositions, nowUTC,
		); err != nil {
			return CollectionDetail{}, mapPGError(err)
		}
	}

	if _, err := tx.Exec(ctx, `UPDATE collections SET updated_at = $2 WHERE id = $1`, collectionID, nowUTC); err != nil {
		return CollectionDetail{}, mapPGError(err)
	}
	shares, err := queryShares(ctx, tx, collectionID)
	if err != nil {
		return CollectionDetail{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return CollectionDetail{}, mapPGError(err)
	}

	col.UpdatedAt = nowUTC
	col.ItemCount = len(entries)
	return CollectionDetail{
		Collection: col,
		Entries:    entries,
		Shares:     shares,
	}, nil
}

// RemoveItemsAuthorized locks the collection FOR UPDATE, verifies edit ACLs in
// the same transaction, and removes/compacts items atomically.
func (r *PGRepository) RemoveItemsAuthorized(ctx context.Context, actor Actor, collectionID int64, itemIDs []int64, now time.Time) (CollectionDetail, error) {
	return r.removeItems(ctx, &actor, collectionID, itemIDs, now)
}

func (r *PGRepository) RemoveItems(ctx context.Context, collectionID int64, itemIDs []int64, now time.Time) (CollectionDetail, error) {
	return r.removeItems(ctx, nil, collectionID, itemIDs, now)
}

func (r *PGRepository) removeItems(ctx context.Context, actor *Actor, collectionID int64, itemIDs []int64, now time.Time) (CollectionDetail, error) {
	if r == nil || r.pool == nil {
		return CollectionDetail{}, errors.New("collections: nil pg pool")
	}

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return CollectionDetail{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var col Collection
	if actor != nil {
		col, err = lockCollectionForEditTx(ctx, tx, *actor, collectionID)
	} else {
		col, err = queryCollectionRow(ctx, tx, collectionID, true)
	}
	if err != nil {
		return CollectionDetail{}, err
	}
	entries, err := queryEntries(ctx, tx, collectionID)
	if err != nil {
		return CollectionDetail{}, err
	}

	if len(itemIDs) == 0 {
		shares, err := queryShares(ctx, tx, collectionID)
		if err != nil {
			return CollectionDetail{}, err
		}
		if err := tx.Commit(ctx); err != nil {
			return CollectionDetail{}, mapPGError(err)
		}
		col.ItemCount = len(entries)
		return CollectionDetail{Collection: col, Entries: entries, Shares: shares}, nil
	}

	removeSet := make(map[int64]struct{}, len(itemIDs))
	for _, id := range itemIDs {
		removeSet[id] = struct{}{}
	}
	compacted := make([]Entry, 0, len(entries))
	for _, e := range entries {
		if _, drop := removeSet[e.ItemID]; drop {
			continue
		}
		e.Position = len(compacted)
		compacted = append(compacted, e)
	}

	if err := replaceEntriesTx(ctx, tx, collectionID, compacted); err != nil {
		return CollectionDetail{}, err
	}

	nowUTC := now.UTC()
	if _, err := tx.Exec(ctx, `UPDATE collections SET updated_at = $2 WHERE id = $1`, collectionID, nowUTC); err != nil {
		return CollectionDetail{}, mapPGError(err)
	}
	shares, err := queryShares(ctx, tx, collectionID)
	if err != nil {
		return CollectionDetail{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return CollectionDetail{}, mapPGError(err)
	}

	col.UpdatedAt = nowUTC
	col.ItemCount = len(compacted)
	return CollectionDetail{
		Collection: col,
		Entries:    compacted,
		Shares:     shares,
	}, nil
}

// ReorderItemsAuthorized locks the collection FOR UPDATE, verifies edit ACLs in
// the same transaction, and rewrites item positions atomically.
func (r *PGRepository) ReorderItemsAuthorized(ctx context.Context, actor Actor, collectionID int64, orderedItemIDs []int64, now time.Time) (CollectionDetail, error) {
	return r.reorderItems(ctx, &actor, collectionID, orderedItemIDs, now)
}

func (r *PGRepository) ReorderItems(ctx context.Context, collectionID int64, orderedItemIDs []int64, now time.Time) (CollectionDetail, error) {
	return r.reorderItems(ctx, nil, collectionID, orderedItemIDs, now)
}

func (r *PGRepository) reorderItems(ctx context.Context, actor *Actor, collectionID int64, orderedItemIDs []int64, now time.Time) (CollectionDetail, error) {
	if r == nil || r.pool == nil {
		return CollectionDetail{}, errors.New("collections: nil pg pool")
	}

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return CollectionDetail{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var col Collection
	if actor != nil {
		col, err = lockCollectionForEditTx(ctx, tx, *actor, collectionID)
	} else {
		col, err = queryCollectionRow(ctx, tx, collectionID, true)
	}
	if err != nil {
		return CollectionDetail{}, err
	}
	entries, err := queryEntries(ctx, tx, collectionID)
	if err != nil {
		return CollectionDetail{}, err
	}

	reordered, err := buildReorderedEntries(collectionID, entries, orderedItemIDs)
	if err != nil {
		return CollectionDetail{}, err
	}

	if err := replaceEntriesTx(ctx, tx, collectionID, reordered); err != nil {
		return CollectionDetail{}, err
	}

	nowUTC := now.UTC()
	if _, err := tx.Exec(ctx, `UPDATE collections SET updated_at = $2 WHERE id = $1`, collectionID, nowUTC); err != nil {
		return CollectionDetail{}, mapPGError(err)
	}
	shares, err := queryShares(ctx, tx, collectionID)
	if err != nil {
		return CollectionDetail{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return CollectionDetail{}, mapPGError(err)
	}

	col.UpdatedAt = nowUTC
	col.ItemCount = len(reordered)
	return CollectionDetail{
		Collection: col,
		Entries:    reordered,
		Shares:     shares,
	}, nil
}

// SetShareAuthorized locks the collection FOR UPDATE, verifies owner/admin ACLs
// and owner-self-share rejection inside the same transaction, and upserts the share.
func (r *PGRepository) SetShareAuthorized(ctx context.Context, actor Actor, collectionID, targetUserID int64, allowEdit bool, now time.Time) error {
	return r.setShare(ctx, &actor, collectionID, targetUserID, allowEdit, now)
}

func (r *PGRepository) SetShare(ctx context.Context, collectionID, targetUserID int64, allowEdit bool, now time.Time) error {
	return r.setShare(ctx, nil, collectionID, targetUserID, allowEdit, now)
}

func (r *PGRepository) setShare(ctx context.Context, actor *Actor, collectionID, targetUserID int64, allowEdit bool, now time.Time) error {
	if r == nil || r.pool == nil {
		return errors.New("collections: nil pg pool")
	}

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var col Collection
	if actor != nil {
		col, err = lockCollectionForManageTx(ctx, tx, *actor, collectionID)
		if err != nil {
			return err
		}
		if col.OwnerUserID > 0 && targetUserID == col.OwnerUserID {
			return ErrInvalidInput
		}
	} else {
		if _, err := queryCollectionRow(ctx, tx, collectionID, true); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO collection_shares (collection_id, user_id, can_edit)
		VALUES ($1, $2, $3)
		ON CONFLICT (collection_id, user_id) DO UPDATE SET can_edit = EXCLUDED.can_edit`,
		collectionID, targetUserID, allowEdit,
	); err != nil {
		return mapPGError(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE collections SET updated_at = $2 WHERE id = $1`, collectionID, now.UTC()); err != nil {
		return mapPGError(err)
	}
	return mapPGError(tx.Commit(ctx))
}

// RemoveShareAuthorized locks the collection FOR UPDATE, verifies owner/admin
// ACLs inside the same transaction, and revokes the share atomically.
func (r *PGRepository) RemoveShareAuthorized(ctx context.Context, actor Actor, collectionID, targetUserID int64, now time.Time) error {
	return r.removeShare(ctx, &actor, collectionID, targetUserID, now)
}

func (r *PGRepository) RemoveShare(ctx context.Context, collectionID, targetUserID int64, now time.Time) error {
	return r.removeShare(ctx, nil, collectionID, targetUserID, now)
}

func (r *PGRepository) removeShare(ctx context.Context, actor *Actor, collectionID, targetUserID int64, now time.Time) error {
	if r == nil || r.pool == nil {
		return errors.New("collections: nil pg pool")
	}

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if actor != nil {
		if _, err := lockCollectionForManageTx(ctx, tx, *actor, collectionID); err != nil {
			return err
		}
	} else {
		if _, err := queryCollectionRow(ctx, tx, collectionID, true); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(ctx, `
		DELETE FROM collection_shares WHERE collection_id = $1 AND user_id = $2`,
		collectionID, targetUserID,
	); err != nil {
		return mapPGError(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE collections SET updated_at = $2 WHERE id = $1`, collectionID, now.UTC()); err != nil {
		return mapPGError(err)
	}
	return mapPGError(tx.Commit(ctx))
}

type pgQuerier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func queryCollectionRow(ctx context.Context, q pgQuerier, collectionID int64, forUpdate bool) (Collection, error) {
	query := `
		SELECT
			id, kind, COALESCE(owner_user_id, 0), visibility,
			title, sort_title, overview, poster_blob_key,
			created_at, updated_at
		FROM collections
		WHERE id = $1`
	if forUpdate {
		query += ` FOR UPDATE`
	}
	var (
		c       Collection
		kindRaw string
		visRaw  string
	)
	err := q.QueryRow(ctx, query, collectionID).Scan(
		&c.ID, &kindRaw, &c.OwnerUserID, &visRaw,
		&c.Title, &c.SortTitle, &c.Overview, &c.PosterBlobKey,
		&c.CreatedAt, &c.UpdatedAt,
	)
	if err != nil {
		return Collection{}, mapPGError(err)
	}
	c.Kind = Kind(kindRaw)
	c.Visibility = Visibility(visRaw)
	return c, nil
}

func queryEntries(ctx context.Context, q pgQuerier, collectionID int64) ([]Entry, error) {
	rows, err := q.Query(ctx, `
		SELECT collection_id, item_id, position, added_at
		FROM collection_entries
		WHERE collection_id = $1
		ORDER BY position ASC, item_id ASC`,
		collectionID,
	)
	if err != nil {
		return nil, mapPGError(err)
	}
	defer rows.Close()

	out := make([]Entry, 0)
	for rows.Next() {
		var e Entry
		if err := rows.Scan(&e.CollectionID, &e.ItemID, &e.Position, &e.AddedAt); err != nil {
			return nil, mapPGError(err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, mapPGError(err)
	}
	return out, nil
}

func queryShares(ctx context.Context, q pgQuerier, collectionID int64) ([]Share, error) {
	rows, err := q.Query(ctx, `
		SELECT collection_id, user_id, can_edit
		FROM collection_shares
		WHERE collection_id = $1
		ORDER BY user_id ASC`,
		collectionID,
	)
	if err != nil {
		return nil, mapPGError(err)
	}
	defer rows.Close()

	var out []Share
	for rows.Next() {
		var s Share
		if err := rows.Scan(&s.CollectionID, &s.UserID, &s.CanEdit); err != nil {
			return nil, mapPGError(err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		return nil, mapPGError(err)
	}
	return out, nil
}

func replaceEntriesTx(ctx context.Context, tx pgx.Tx, collectionID int64, entries []Entry) error {
	if _, err := tx.Exec(ctx, `DELETE FROM collection_entries WHERE collection_id = $1`, collectionID); err != nil {
		return mapPGError(err)
	}
	if len(entries) == 0 {
		return nil
	}
	itemIDs := make([]int64, len(entries))
	positions := make([]int, len(entries))
	addedAts := make([]time.Time, len(entries))
	for i, e := range entries {
		itemIDs[i] = e.ItemID
		positions[i] = e.Position
		addedAts[i] = e.AddedAt.UTC()
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO collection_entries (collection_id, item_id, position, added_at)
		SELECT $1, u.item_id, u.pos, u.added_at
		FROM unnest($2::bigint[], $3::integer[], $4::timestamptz[]) AS u(item_id, pos, added_at)`,
		collectionID, itemIDs, positions, addedAts,
	); err != nil {
		return mapPGError(err)
	}
	return nil
}

func buildReorderedEntries(collectionID int64, existing []Entry, orderedItemIDs []int64) ([]Entry, error) {
	byItem := make(map[int64]Entry, len(existing))
	for _, e := range existing {
		byItem[e.ItemID] = e
	}
	for _, id := range orderedItemIDs {
		if _, ok := byItem[id]; !ok {
			return nil, ErrInvalidInput
		}
	}

	placed := make(map[int64]struct{}, len(existing))
	reordered := make([]Entry, 0, len(existing))
	for _, id := range orderedItemIDs {
		e := byItem[id]
		e.CollectionID = collectionID
		e.Position = len(reordered)
		reordered = append(reordered, e)
		placed[id] = struct{}{}
	}
	for _, e := range existing {
		if _, ok := placed[e.ItemID]; ok {
			continue
		}
		e.CollectionID = collectionID
		e.Position = len(reordered)
		reordered = append(reordered, e)
	}
	return reordered, nil
}

func mapPGError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "23505":
			return fmt.Errorf("%w: %s", ErrConflict, pgErr.Message)
		case "23503", "23514", "22P02":
			return fmt.Errorf("%w: %s", ErrInvalidInput, pgErr.Message)
		}
	}
	return err
}
