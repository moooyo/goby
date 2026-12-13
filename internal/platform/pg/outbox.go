package pg

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/moooyo/goby/internal/platform/bus"
)

// Search outbox operation codes stored in search_outbox.op.
const (
	SearchOutboxUpsert         int16 = 1
	SearchOutboxDelete         int16 = 2
	SearchOutboxDeleteLibrary  int16 = 3
	SearchOutboxReindexLibrary int16 = 4
	SearchOutboxInvalidate     int16 = 5
)

const (
	catalogWakeupChannel = "goby_bus"
	catalogWakeupPayload = `{"topic":"goby_catalog_wakeup"}`
)

// CatalogOutboxRecord describes one coalesced transactional catalog/asset change
// recorded in search_outbox and signaled via transactional pg_notify.
type CatalogOutboxRecord struct {
	Op              int16
	LibraryID       int64
	ItemIDs         []int64
	AssetIDs        []int64
	AffectedUserIDs []int64
}

// LibraryCountKey identifies one (library_id, kind) bucket in library_item_counts.
type LibraryCountKey struct {
	LibraryID int64
	Kind      string
}

// TxEventPublisher is implemented by *bus.PGBus for publishing durable cluster
// events atomically inside an existing PostgreSQL transaction.
type TxEventPublisher interface {
	PublishTx(ctx context.Context, tx pgx.Tx, topic bus.Topic, payload any) (int64, error)
}

var _ TxEventPublisher = (*bus.PGBus)(nil)

type txExecer interface {
	Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error)
}

// RecordSearchOutboxTx inserts one coalesced row into search_outbox inside tx
// and emits an ephemeral transactional pg_notify wakeup on goby_catalog_wakeup.
// For item-level ops (SearchOutboxUpsert / SearchOutboxDelete), positive itemIDs
// are deduplicated and sorted ascending; empty slices are skipped without writing.
// For library-level ops (SearchOutboxDeleteLibrary / SearchOutboxReindexLibrary),
// non-positive libraryIDs are skipped and item_ids is written as an empty array.
func RecordSearchOutboxTx(ctx context.Context, tx pgx.Tx, op int16, libraryID int64, itemIDs []int64) error {
	return RecordCatalogOutboxTx(ctx, tx, CatalogOutboxRecord{
		Op:        op,
		LibraryID: libraryID,
		ItemIDs:   itemIDs,
	})
}

// RecordCatalogOutboxTx inserts one coalesced CatalogOutboxRecord into
// search_outbox inside tx and emits an ephemeral pg_notify wakeup in a single
// SQL round-trip so every node's unified catalog outbox projector wakes on commit.
func RecordCatalogOutboxTx(ctx context.Context, tx pgx.Tx, rec CatalogOutboxRecord) error {
	if tx == nil {
		return errors.New("pg: nil tx in RecordCatalogOutboxTx")
	}
	return recordCatalogOutboxExec(ctx, tx, rec)
}

// RecordAssetInvalidationTx resolves the owning library_id and all affected
// catalog item_ids (including multi-episode playable_segments) for assetID inside
// tx and appends one SearchOutboxInvalidate (op=5) row so all nodes surgically
// invalidate AssetCache and DetailCache without triggering Tantivy work.
func RecordAssetInvalidationTx(ctx context.Context, tx pgx.Tx, assetID int64) error {
	if tx == nil {
		return errors.New("pg: nil tx in RecordAssetInvalidationTx")
	}
	if assetID <= 0 {
		return nil
	}
	var (
		libraryID int64
		itemIDs   []int64
	)
	err := tx.QueryRow(ctx, `
		SELECT
			ma.library_id,
			COALESCE(ARRAY(
				SELECT DISTINCT item_id
				FROM (
					SELECT mv.item_id
					FROM media_versions mv
					WHERE mv.id = ma.version_id
					UNION ALL
					SELECT mv2.item_id
					FROM playable_segments ps
					JOIN media_versions mv2 ON mv2.id = ps.version_id
					WHERE ps.asset_id = ma.id
				) affected
				WHERE item_id > 0
				ORDER BY item_id ASC
			), '{}'::bigint[])
		FROM media_assets ma
		WHERE ma.id = $1`,
		assetID,
	).Scan(&libraryID, &itemIDs)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return fmt.Errorf("pg: resolve asset %d owners for outbox invalidation: %w", assetID, err)
	}
	return recordCatalogOutboxExec(ctx, tx, CatalogOutboxRecord{
		Op:        SearchOutboxInvalidate,
		LibraryID: libraryID,
		ItemIDs:   itemIDs,
		AssetIDs:  []int64{assetID},
	})
}

func recordCatalogOutboxExec(ctx context.Context, exec txExecer, rec CatalogOutboxRecord) error {
	normItems := normalizePositiveIDs(rec.ItemIDs)
	normAssets := normalizePositiveIDs(rec.AssetIDs)
	normUsers := normalizePositiveIDs(rec.AffectedUserIDs)
	libID := rec.LibraryID
	if libID < 0 {
		libID = 0
	}

	switch rec.Op {
	case SearchOutboxUpsert, SearchOutboxDelete:
		if len(normItems) == 0 {
			return nil
		}
	case SearchOutboxDeleteLibrary, SearchOutboxReindexLibrary:
		if libID <= 0 {
			return nil
		}
		normItems = []int64{}
		normAssets = []int64{}
		normUsers = []int64{}
	case SearchOutboxInvalidate:
		if libID <= 0 && len(normItems) == 0 && len(normAssets) == 0 && len(normUsers) == 0 {
			return nil
		}
	default:
		return fmt.Errorf("pg: invalid search_outbox op %d", rec.Op)
	}

	if _, err := exec.Exec(ctx, `
		WITH ins AS (
			INSERT INTO search_outbox (op, item_ids, library_id, asset_ids, affected_user_ids)
			VALUES ($1, $2::bigint[], $3, $4::bigint[], $5::bigint[])
			RETURNING 1
		)
		SELECT pg_notify($6, $7) FROM ins`,
		rec.Op, normItems, libID, normAssets, normUsers, catalogWakeupChannel, catalogWakeupPayload,
	); err != nil {
		return fmt.Errorf("pg: insert search_outbox (op=%d, library=%d): %w", rec.Op, libID, err)
	}
	return nil
}

// ApplyLibraryItemCountDeltasTx applies net (library_id, kind) item_count deltas
// to library_item_counts inside tx in deterministic (library_id ASC, kind ASC)
// lock order to prevent deadlocks across concurrent transactions.
// Zero deltas are skipped; negative deltas clamp at 0 matching the prior SQL
// trigger semantics.
func ApplyLibraryItemCountDeltasTx(ctx context.Context, tx pgx.Tx, deltas map[LibraryCountKey]int) error {
	if tx == nil {
		return errors.New("pg: nil tx in ApplyLibraryItemCountDeltasTx")
	}
	return applyLibraryItemCountDeltasExec(ctx, tx, deltas)
}

type countDeltaEntry struct {
	key   LibraryCountKey
	delta int
}

func applyLibraryItemCountDeltasExec(ctx context.Context, exec txExecer, deltas map[LibraryCountKey]int) error {
	if len(deltas) == 0 {
		return nil
	}
	entries := make([]countDeltaEntry, 0, len(deltas))
	for k, d := range deltas {
		if d == 0 || k.LibraryID <= 0 || k.Kind == "" {
			continue
		}
		entries = append(entries, countDeltaEntry{key: k, delta: d})
	}
	if len(entries) == 0 {
		return nil
	}

	slices.SortFunc(entries, func(a, b countDeltaEntry) int {
		if a.key.LibraryID < b.key.LibraryID {
			return -1
		}
		if a.key.LibraryID > b.key.LibraryID {
			return 1
		}
		return strings.Compare(a.key.Kind, b.key.Kind)
	})

	for _, e := range entries {
		if e.delta > 0 {
			if _, err := exec.Exec(ctx, `
				INSERT INTO library_item_counts (library_id, kind, item_count)
				SELECT $1, $2, $3
				WHERE EXISTS (SELECT 1 FROM libraries WHERE id = $1)
				ON CONFLICT (library_id, kind) DO UPDATE SET
					item_count = library_item_counts.item_count + EXCLUDED.item_count`,
				e.key.LibraryID, e.key.Kind, e.delta,
			); err != nil {
				return fmt.Errorf("pg: increment library_item_counts (%d, %s): %w", e.key.LibraryID, e.key.Kind, err)
			}
		} else {
			if _, err := exec.Exec(ctx, `
				UPDATE library_item_counts
				SET item_count = GREATEST(0, item_count + $3)
				WHERE library_id = $1 AND kind = $2`,
				e.key.LibraryID, e.key.Kind, e.delta,
			); err != nil {
				return fmt.Errorf("pg: decrement library_item_counts (%d, %s): %w", e.key.LibraryID, e.key.Kind, err)
			}
		}
	}
	return nil
}

// NormalizeLowerTags trims whitespace, lowercases, drops empty strings,
// deduplicates, and sorts tags in canonical ascending order. Always returns a
// non-nil slice so PostgreSQL TEXT[] NOT NULL columns never receive NULL.
func NormalizeLowerTags(tags []string) []string {
	if len(tags) == 0 {
		return []string{}
	}
	seen := make(map[string]struct{}, len(tags))
	out := make([]string, 0, len(tags))
	for _, raw := range tags {
		t := strings.ToLower(strings.TrimSpace(raw))
		if t == "" {
			continue
		}
		if _, dup := seen[t]; dup {
			continue
		}
		seen[t] = struct{}{}
		out = append(out, t)
	}
	slices.Sort(out)
	return out
}

func normalizePositiveIDs(ids []int64) []int64 {
	if len(ids) == 0 {
		return []int64{}
	}
	out := make([]int64, 0, len(ids))
	for _, id := range ids {
		if id > 0 {
			out = append(out, id)
		}
	}
	if len(out) == 0 {
		return []int64{}
	}
	slices.Sort(out)
	return slices.Compact(out)
}
