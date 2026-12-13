package playstate

import (
	"context"
	"sync"
	"sync/atomic"
	"time"
)

type memoryRecord struct {
	state             ItemState
	positionUpdatedMS int64
	watchedUpdatedMS  int64
	favoriteUpdatedMS int64
}

func (r memoryRecord) effectivePositionTS() int64 {
	if r.positionUpdatedMS > 0 {
		return r.positionUpdatedMS
	}
	return r.state.LastPlayedUnix
}

func (r memoryRecord) effectiveWatchedTS() int64 {
	if r.watchedUpdatedMS > 0 {
		return r.watchedUpdatedMS
	}
	return r.state.LastPlayedUnix
}

func (r memoryRecord) effectiveFavoriteTS() int64 {
	if r.favoriteUpdatedMS > 0 {
		return r.favoriteUpdatedMS
	}
	return r.state.LastPlayedUnix
}

// MemoryStore is an in-memory Store + ProgressStore + FieldUpdateStore for unit tests.
type MemoryStore struct {
	mu           sync.RWMutex
	batches      int
	gets         atomic.Int64
	data         map[userItemKey]memoryRecord
	deletedItems map[int64]bool
}

func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		data:         make(map[userItemKey]memoryRecord),
		deletedItems: make(map[int64]bool),
	}
}

// MarkItemDeleted simulates a deleted/merged catalog_items row so unit tests can
// verify UpsertProgressBatch silently skips missing items without failing surviving items.
func (m *MemoryStore) MarkItemDeleted(itemID int64) {
	m.mu.Lock()
	m.deletedItems[itemID] = true
	for k := range m.data {
		if k.itemID == itemID {
			delete(m.data, k)
		}
	}
	m.mu.Unlock()
}

func (m *MemoryStore) UpsertBatch(_ context.Context, states []ItemState) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.batches++
	for _, st := range states {
		key := userItemKey{userID: st.UserID, itemID: st.ItemID}
		cur, ok := m.data[key]
		if !ok {
			m.data[key] = memoryRecord{
				state:             st,
				positionUpdatedMS: st.LastPlayedUnix,
				watchedUpdatedMS:  st.LastPlayedUnix,
				favoriteUpdatedMS: st.LastPlayedUnix,
			}
			continue
		}
		if posTS := cur.effectivePositionTS(); posTS == 0 || st.LastPlayedUnix == 0 || posTS <= st.LastPlayedUnix {
			cur.state.PositionMS = st.PositionMS
			if st.LastPlayedUnix > cur.state.LastPlayedUnix {
				cur.state.LastPlayedUnix = st.LastPlayedUnix
			}
			if st.LastPlayedUnix > cur.positionUpdatedMS {
				cur.positionUpdatedMS = st.LastPlayedUnix
			}
		}
		if watTS := cur.effectiveWatchedTS(); watTS == 0 || st.LastPlayedUnix == 0 || watTS <= st.LastPlayedUnix {
			cur.state.Watched = st.Watched
			cur.state.PlayCount = st.PlayCount
			if st.LastPlayedUnix > cur.watchedUpdatedMS {
				cur.watchedUpdatedMS = st.LastPlayedUnix
			}
		}
		if favTS := cur.effectiveFavoriteTS(); favTS == 0 || st.LastPlayedUnix == 0 || favTS <= st.LastPlayedUnix {
			cur.state.Favorite = st.Favorite
			if st.LastPlayedUnix > cur.favoriteUpdatedMS {
				cur.favoriteUpdatedMS = st.LastPlayedUnix
			}
		}
		m.data[key] = cur
	}
	return nil
}

func (m *MemoryStore) UpsertProgressBatch(_ context.Context, deltas []ProgressDelta) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.batches++
	for _, d := range deltas {
		if m.deletedItems[d.ItemID] {
			continue
		}
		key := userItemKey{userID: d.UserID, itemID: d.ItemID}
		rec, ok := m.data[key]
		if !ok {
			rec = memoryRecord{state: ItemState{UserID: d.UserID, ItemID: d.ItemID}}
		}
		posTS := rec.effectivePositionTS()
		if posTS == 0 || d.LastPlayedUnix > posTS {
			rec.state.PositionMS = max(d.PositionMS, 0)
			if d.LastPlayedUnix > rec.state.LastPlayedUnix {
				rec.state.LastPlayedUnix = d.LastPlayedUnix
			}
			rec.positionUpdatedMS = max(rec.positionUpdatedMS, d.LastPlayedUnix)
		}
		m.data[key] = rec
	}
	return nil
}

func (m *MemoryStore) SetFavoriteState(_ context.Context, userID, itemID int64, favorite bool, updatedAt time.Time) (ItemState, error) {
	if updatedAt.IsZero() {
		updatedAt = time.Now().UTC()
	}
	ts := updatedAt.UTC().UnixMilli()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.batches++
	key := userItemKey{userID: userID, itemID: itemID}
	rec, ok := m.data[key]
	if !ok {
		rec = memoryRecord{
			state:             ItemState{UserID: userID, ItemID: itemID, Favorite: favorite},
			favoriteUpdatedMS: ts,
		}
		m.data[key] = rec
		out := rec.state
		out.EventUnixMS = ts
		return out, nil
	}
	if rec.favoriteUpdatedMS == 0 || rec.favoriteUpdatedMS <= ts {
		rec.state.Favorite = favorite
	}
	if ts > rec.favoriteUpdatedMS {
		rec.favoriteUpdatedMS = ts
	}
	m.data[key] = rec
	out := rec.state
	out.EventUnixMS = ts
	return out, nil
}

func (m *MemoryStore) SetWatchedState(_ context.Context, userID, itemID int64, watched bool, updatedAt time.Time) (ItemState, error) {
	if updatedAt.IsZero() {
		updatedAt = time.Now().UTC()
	}
	ts := updatedAt.UTC().UnixMilli()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.batches++
	key := userItemKey{userID: userID, itemID: itemID}
	rec, ok := m.data[key]
	if !ok {
		st := ItemState{UserID: userID, ItemID: itemID, Watched: watched}
		rec = memoryRecord{state: st, watchedUpdatedMS: ts}
		if watched {
			rec.state.PlayCount = 1
			rec.state.LastPlayedUnix = ts
			rec.positionUpdatedMS = ts
		}
		m.data[key] = rec
		out := rec.state
		out.EventUnixMS = ts
		return out, nil
	}
	if rec.watchedUpdatedMS == 0 || rec.watchedUpdatedMS <= ts {
		rec.state.Watched = watched
		if watched && rec.state.PlayCount == 0 {
			rec.state.PlayCount = 1
		}
	}
	if ts > rec.watchedUpdatedMS {
		rec.watchedUpdatedMS = ts
	}
	if watched {
		posTS := rec.effectivePositionTS()
		if posTS == 0 || posTS <= ts {
			rec.state.PositionMS = 0
		}
		if ts > rec.state.LastPlayedUnix {
			rec.state.LastPlayedUnix = ts
		}
		if ts > rec.positionUpdatedMS {
			rec.positionUpdatedMS = ts
		}
	}
	m.data[key] = rec
	out := rec.state
	out.EventUnixMS = ts
	return out, nil
}

func (m *MemoryStore) RecordStoppedState(_ context.Context, userID, itemID, positionMS, durationMS int64, updatedAt time.Time) (ItemState, error) {
	if updatedAt.IsZero() {
		updatedAt = time.Now().UTC()
	}
	ts := updatedAt.UTC().UnixMilli()
	pos := max(positionMS, 0)
	completed := durationMS > 0 && pos*100 >= durationMS*90

	m.mu.Lock()
	defer m.mu.Unlock()
	m.batches++
	key := userItemKey{userID: userID, itemID: itemID}
	rec, ok := m.data[key]
	if !ok {
		st := ItemState{UserID: userID, ItemID: itemID, PositionMS: pos, LastPlayedUnix: ts}
		rec = memoryRecord{state: st, positionUpdatedMS: ts}
		if completed {
			rec.state.Watched = true
			rec.state.PositionMS = 0
			rec.state.PlayCount = 1
			rec.watchedUpdatedMS = ts
		}
		m.data[key] = rec
		out := rec.state
		out.EventUnixMS = ts
		return out, nil
	}
	if completed {
		if rec.watchedUpdatedMS == 0 || rec.watchedUpdatedMS <= ts {
			rec.state.Watched = true
			rec.state.PlayCount++
		}
		if ts > rec.watchedUpdatedMS {
			rec.watchedUpdatedMS = ts
		}
		posTS := rec.effectivePositionTS()
		if posTS == 0 || posTS <= ts {
			rec.state.PositionMS = 0
		}
	} else {
		posTS := rec.effectivePositionTS()
		if posTS == 0 || posTS <= ts {
			rec.state.PositionMS = pos
		}
	}
	if ts > rec.state.LastPlayedUnix {
		rec.state.LastPlayedUnix = ts
	}
	if ts > rec.positionUpdatedMS {
		rec.positionUpdatedMS = ts
	}
	m.data[key] = rec
	out := rec.state
	out.EventUnixMS = ts
	return out, nil
}

func (m *MemoryStore) Get(_ context.Context, userID, itemID int64) (ItemState, bool, error) {
	m.gets.Add(1)
	m.mu.RLock()
	defer m.mu.RUnlock()
	rec, ok := m.data[userItemKey{userID: userID, itemID: itemID}]
	return rec.state, ok, nil
}

func (m *MemoryStore) BatchCount() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.batches
}

func (m *MemoryStore) GetCount() int64 {
	return m.gets.Load()
}
