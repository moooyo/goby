package collections

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"
)

type memCollectionRecord struct {
	col     Collection
	entries []Entry
	shares  map[int64]Share
}

// MemoryRepository is a thread-safe in-memory Repository implementation for
// unit tests and standalone ephemeral nodes.
type MemoryRepository struct {
	mu     sync.RWMutex
	nextID int64
	items  map[int64]*memCollectionRecord
}

// NewMemoryRepository returns an empty MemoryRepository.
func NewMemoryRepository() *MemoryRepository {
	return &MemoryRepository{
		nextID: 1,
		items:  make(map[int64]*memCollectionRecord),
	}
}

var _ Repository = (*MemoryRepository)(nil)

func (r *MemoryRepository) Create(_ context.Context, col Collection, itemIDs []int64) (Collection, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	col.ID = r.nextID
	r.nextID++

	entries := make([]Entry, 0, len(itemIDs))
	for pos, itemID := range itemIDs {
		entries = append(entries, Entry{
			CollectionID: col.ID,
			ItemID:       itemID,
			Position:     pos,
			AddedAt:      col.CreatedAt,
		})
	}
	col.ItemCount = len(entries)

	r.items[col.ID] = &memCollectionRecord{
		col:     col,
		entries: entries,
		shares:  make(map[int64]Share),
	}
	return col, nil
}

func (r *MemoryRepository) GetDetail(_ context.Context, collectionID int64) (CollectionDetail, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	rec, ok := r.items[collectionID]
	if !ok {
		return CollectionDetail{}, ErrNotFound
	}
	return snapshotMemRecord(rec), nil
}

func (r *MemoryRepository) ListAccessible(_ context.Context, actor Actor, filter ListFilter) ([]Collection, int, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	matched := make([]Collection, 0, len(r.items))
	for _, rec := range r.items {
		if filter.Kind != "" && rec.col.Kind != filter.Kind {
			continue
		}
		shares := sortedShares(rec.shares)
		if !canRead(actor, rec.col, shares) {
			continue
		}
		c := rec.col
		c.ItemCount = len(rec.entries)
		c.CanEdit = canEdit(actor, c, shares)
		matched = append(matched, c)
	}

	sort.Slice(matched, func(i, j int) bool {
		li := strings.ToLower(matched[i].SortTitle)
		lj := strings.ToLower(matched[j].SortTitle)
		if li != lj {
			return li < lj
		}
		return matched[i].ID < matched[j].ID
	})

	total := len(matched)
	if filter.Offset >= total {
		return []Collection{}, total, nil
	}
	end := min(filter.Offset+filter.Limit, total)
	page := make([]Collection, end-filter.Offset)
	copy(page, matched[filter.Offset:end])
	return page, total, nil
}

func (r *MemoryRepository) Update(_ context.Context, col Collection) (Collection, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	rec, ok := r.items[col.ID]
	if !ok {
		return Collection{}, ErrNotFound
	}
	rec.col.Title = col.Title
	rec.col.SortTitle = col.SortTitle
	rec.col.Overview = col.Overview
	rec.col.Visibility = col.Visibility
	rec.col.PosterBlobKey = col.PosterBlobKey
	rec.col.UpdatedAt = col.UpdatedAt
	rec.col.ItemCount = len(rec.entries)
	return rec.col, nil
}

func (r *MemoryRepository) Delete(_ context.Context, collectionID int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if _, ok := r.items[collectionID]; !ok {
		return ErrNotFound
	}
	delete(r.items, collectionID)
	return nil
}

func (r *MemoryRepository) AddItems(_ context.Context, collectionID int64, itemIDs []int64, now time.Time) (CollectionDetail, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	rec, ok := r.items[collectionID]
	if !ok {
		return CollectionDetail{}, ErrNotFound
	}

	existing := make(map[int64]struct{}, len(rec.entries))
	for _, e := range rec.entries {
		existing[e.ItemID] = struct{}{}
	}
	nextPos := len(rec.entries)
	for _, itemID := range itemIDs {
		if _, dup := existing[itemID]; dup {
			continue
		}
		existing[itemID] = struct{}{}
		rec.entries = append(rec.entries, Entry{
			CollectionID: collectionID,
			ItemID:       itemID,
			Position:     nextPos,
			AddedAt:      now,
		})
		nextPos++
	}
	rec.col.ItemCount = len(rec.entries)
	rec.col.UpdatedAt = now
	return snapshotMemRecord(rec), nil
}

func (r *MemoryRepository) RemoveItems(_ context.Context, collectionID int64, itemIDs []int64, now time.Time) (CollectionDetail, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	rec, ok := r.items[collectionID]
	if !ok {
		return CollectionDetail{}, ErrNotFound
	}

	removeSet := make(map[int64]struct{}, len(itemIDs))
	for _, id := range itemIDs {
		removeSet[id] = struct{}{}
	}
	compacted := make([]Entry, 0, len(rec.entries))
	for _, e := range rec.entries {
		if _, drop := removeSet[e.ItemID]; drop {
			continue
		}
		e.Position = len(compacted)
		compacted = append(compacted, e)
	}
	rec.entries = compacted
	rec.col.ItemCount = len(rec.entries)
	rec.col.UpdatedAt = now
	return snapshotMemRecord(rec), nil
}

func (r *MemoryRepository) ReorderItems(_ context.Context, collectionID int64, orderedItemIDs []int64, now time.Time) (CollectionDetail, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	rec, ok := r.items[collectionID]
	if !ok {
		return CollectionDetail{}, ErrNotFound
	}

	reordered, err := buildReorderedEntries(collectionID, rec.entries, orderedItemIDs)
	if err != nil {
		return CollectionDetail{}, err
	}
	rec.entries = reordered
	rec.col.ItemCount = len(rec.entries)
	rec.col.UpdatedAt = now
	return snapshotMemRecord(rec), nil
}

func (r *MemoryRepository) SetShare(_ context.Context, collectionID, targetUserID int64, allowEdit bool, now time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	rec, ok := r.items[collectionID]
	if !ok {
		return ErrNotFound
	}
	rec.shares[targetUserID] = Share{
		CollectionID: collectionID,
		UserID:       targetUserID,
		CanEdit:      allowEdit,
	}
	rec.col.UpdatedAt = now
	return nil
}

func (r *MemoryRepository) RemoveShare(_ context.Context, collectionID, targetUserID int64, now time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	rec, ok := r.items[collectionID]
	if !ok {
		return ErrNotFound
	}
	delete(rec.shares, targetUserID)
	rec.col.UpdatedAt = now
	return nil
}

func snapshotMemRecord(rec *memCollectionRecord) CollectionDetail {
	entries := make([]Entry, len(rec.entries))
	copy(entries, rec.entries)
	col := rec.col
	col.ItemCount = len(entries)
	return CollectionDetail{
		Collection: col,
		Entries:    entries,
		Shares:     sortedShares(rec.shares),
	}
}

func sortedShares(m map[int64]Share) []Share {
	if len(m) == 0 {
		return nil
	}
	out := make([]Share, 0, len(m))
	for _, s := range m {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].UserID < out[j].UserID
	})
	return out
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
