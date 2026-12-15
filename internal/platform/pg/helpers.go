package pg

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// LibraryCountKey identifies one (library_id, kind) bucket in library_item_counts.
type LibraryCountKey struct {
	LibraryID int64
	Kind      string
}

type txExecer interface {
	Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error)
}

// TouchSearchUpdatedAtTx stamps catalog_items.search_updated_at = now() for the
// given item IDs inside tx so the single-node Tantivy safety-net sweep picks up
// mutations even if the process crashes before the in-process dirty queue flushes.
func TouchSearchUpdatedAtTx(ctx context.Context, tx pgx.Tx, itemIDs []int64) error {
	if tx == nil {
		return errors.New("pg: nil tx in TouchSearchUpdatedAtTx")
	}
	norm := normalizePositiveIDs(itemIDs)
	if len(norm) == 0 {
		return nil
	}
	if _, err := tx.Exec(ctx, `
		UPDATE catalog_items
		SET search_updated_at = now()
		WHERE id = ANY($1::bigint[])`, norm); err != nil {
		return fmt.Errorf("pg: touch catalog_items.search_updated_at: %w", err)
	}
	return nil
}

// TouchLibrarySearchUpdatedAtTx stamps catalog_items.search_updated_at = now()
// for all items in libraryID inside tx.
func TouchLibrarySearchUpdatedAtTx(ctx context.Context, tx pgx.Tx, libraryID int64) error {
	if tx == nil {
		return errors.New("pg: nil tx in TouchLibrarySearchUpdatedAtTx")
	}
	if libraryID <= 0 {
		return nil
	}
	if _, err := tx.Exec(ctx, `
		UPDATE catalog_items
		SET search_updated_at = now()
		WHERE library_id = $1`, libraryID); err != nil {
		return fmt.Errorf("pg: touch library %d search_updated_at: %w", libraryID, err)
	}
	return nil
}

// ApplyLibraryItemCountDeltasTx applies net (library_id, kind) item_count deltas
// to library_item_counts inside tx in deterministic (library_id ASC, kind ASC)
// lock order.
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
// deduplicates, and sorts tags in canonical ascending order.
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
		return nil
	}
	out := make([]int64, 0, len(ids))
	for _, id := range ids {
		if id > 0 {
			out = append(out, id)
		}
	}
	if len(out) == 0 {
		return nil
	}
	slices.Sort(out)
	return slices.Compact(out)
}
