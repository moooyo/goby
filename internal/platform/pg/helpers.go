package pg

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
)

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
