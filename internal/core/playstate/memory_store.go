package playstate

import (
	"context"
	"sync"
	"time"
)

type userItemKey struct {
	userID int64
	itemID int64
}

type memoryRecord struct {
	state      ItemState
	posTS      int64
	watchedTS  int64
	favoriteTS int64
}

func (r memoryRecord) effectivePositionTS() int64 {
	if r.posTS > 0 {
		return r.posTS
	}
	return r.state.LastPlayedUnix
}

func (r memoryRecord) effectiveWatchedTS() int64 {
	if r.watchedTS > 0 {
		return r.watchedTS
	}
	return r.state.LastPlayedUnix
}

func (r memoryRecord) effectiveFavoriteTS() int64 {
	if r.favoriteTS > 0 {
		return r.favoriteTS
	}
	return r.state.LastPlayedUnix
}

// MemoryStore is a thread-safe in-memory Store for unit tests.
type MemoryStore struct {
	mu           sync.RWMutex
	data         map[userItemKey]memoryRecord
	deletedItems map[int64]bool
	batches      int
	gets         int64
}

func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		data:         make(map[userItemKey]memoryRecord),
		deletedItems: make(map[int64]bool),
	}
}

// MarkItemDeleted simulates a deleted/absent catalog_items row so
// UpsertProgressBatch skips progress deltas for itemID just like PGStore.
func (m *MemoryStore) MarkItemDeleted(itemID int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.deletedItems[itemID] = true
}

func (m *MemoryStore) UpsertBatch(_ context.Context, states []ItemState) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.batches++
	for _, s := range states {
		k := userItemKey{userID: s.UserID, itemID: s.ItemID}
		rec, exists := m.data[k]
		if !exists {
			m.data[k] = memoryRecord{
				state:      s,
				posTS:      s.LastPlayedUnix,
				watchedTS:  s.LastPlayedUnix,
				favoriteTS: s.LastPlayedUnix,
			}
			continue
		}
		if s.LastPlayedUnix == 0 || rec.effectiveWatchedTS() <= s.LastPlayedUnix {
			rec.state.Watched = s.Watched
			rec.state.PlayCount = s.PlayCount
			if s.LastPlayedUnix > rec.watchedTS {
				rec.watchedTS = s.LastPlayedUnix
			}
		}
		if s.LastPlayedUnix == 0 || rec.effectivePositionTS() <= s.LastPlayedUnix {
			rec.state.PositionMS = s.PositionMS
			if s.LastPlayedUnix > rec.posTS {
				rec.posTS = s.LastPlayedUnix
			}
		}
		if s.LastPlayedUnix == 0 || rec.effectiveFavoriteTS() <= s.LastPlayedUnix {
			rec.state.Favorite = s.Favorite
			if s.LastPlayedUnix > rec.favoriteTS {
				rec.favoriteTS = s.LastPlayedUnix
			}
		}
		if s.LastPlayedUnix > rec.state.LastPlayedUnix {
			rec.state.LastPlayedUnix = s.LastPlayedUnix
		}
		m.data[k] = rec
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
		k := userItemKey{userID: d.UserID, itemID: d.ItemID}
		rec, exists := m.data[k]
		if !exists {
			m.data[k] = memoryRecord{
				state: ItemState{
					UserID:           d.UserID,
					ItemID:           d.ItemID,
					PositionMS:       max(d.PositionMS, 0),
					LastPlayedUnix:   d.LastPlayedUnix,
					ActivePlaybackID: d.PlaybackID,
				},
				posTS: d.LastPlayedUnix,
			}
			continue
		}
		if d.PlaybackID > 0 && rec.state.LastPlaybackID == d.PlaybackID {
			continue
		}
		allow := false
		if d.PlaybackID > 0 {
			allow = rec.state.ActivePlaybackID == d.PlaybackID ||
				rec.state.ActivePlaybackID == 0 ||
				rec.effectivePositionTS() < d.LastPlayedUnix
		} else {
			allow = d.LastPlayedUnix == 0 || rec.effectivePositionTS() < d.LastPlayedUnix
		}
		if allow {
			rec.state.PositionMS = max(d.PositionMS, 0)
			if d.PlaybackID > 0 {
				rec.state.ActivePlaybackID = d.PlaybackID
			}
		}
		if d.LastPlayedUnix > rec.posTS {
			rec.posTS = d.LastPlayedUnix
		}
		if d.LastPlayedUnix > rec.state.LastPlayedUnix {
			rec.state.LastPlayedUnix = d.LastPlayedUnix
		}
		m.data[k] = rec
	}
	return nil
}

func (m *MemoryStore) SetFavoriteState(_ context.Context, userID, itemID int64, favorite bool, updatedAt time.Time) (ItemState, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ts := eventUnixMS(updatedAt)
	k := userItemKey{userID: userID, itemID: itemID}
	rec, exists := m.data[k]
	if !exists {
		rec = memoryRecord{
			state: ItemState{
				UserID:   userID,
				ItemID:   itemID,
				Favorite: favorite,
			},
			favoriteTS: ts,
		}
	} else {
		if rec.favoriteTS == 0 || rec.favoriteTS <= ts {
			rec.state.Favorite = favorite
		}
		if ts > rec.favoriteTS {
			rec.favoriteTS = ts
		}
	}
	m.data[k] = rec
	out := rec.state
	out.EventUnixMS = ts
	return out, nil
}

func (m *MemoryStore) SetWatchedState(_ context.Context, userID, itemID int64, watched bool, updatedAt time.Time) (ItemState, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ts := eventUnixMS(updatedAt)
	k := userItemKey{userID: userID, itemID: itemID}
	rec, exists := m.data[k]
	if !exists {
		rec = memoryRecord{
			state: ItemState{
				UserID:  userID,
				ItemID:  itemID,
				Watched: watched,
			},
			watchedTS: ts,
		}
		if watched {
			rec.state.PlayCount = 1
			rec.state.LastPlayedUnix = ts
			rec.posTS = ts
		}
	} else {
		if rec.watchedTS == 0 || rec.watchedTS <= ts {
			rec.state.Watched = watched
			if watched && rec.state.PlayCount < 1 {
				rec.state.PlayCount = 1
			}
		}
		if ts > rec.watchedTS {
			rec.watchedTS = ts
		}
		if watched {
			if rec.effectivePositionTS() <= ts {
				rec.state.PositionMS = 0
				rec.state.ActivePlaybackID = 0
			}
			if ts > rec.posTS {
				rec.posTS = ts
			}
			if ts > rec.state.LastPlayedUnix {
				rec.state.LastPlayedUnix = ts
			}
		}
	}
	m.data[k] = rec
	out := rec.state
	out.EventUnixMS = ts
	return out, nil
}

func (m *MemoryStore) RecordStoppedState(_ context.Context, userID, itemID, positionMS, durationMS int64, updatedAt time.Time) (ItemState, error) {
	pos := max(positionMS, 0)
	completed := durationMS > 0 && pos*100 >= durationMS*90
	st, _, err := m.CommitPlaybackStop(context.Background(), StopPlaybackRequest{
		UserID:            userID,
		ItemID:            itemID,
		PositionMS:        pos,
		LogicalDurationMS: durationMS,
		Reason:            StopReasonNormal,
		Now:               updatedAt,
	}, true, completed)
	return st, err
}

func (m *MemoryStore) CommitPlaybackStop(_ context.Context, req StopPlaybackRequest, wasPresented, completed bool) (ItemState, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ts := eventUnixMS(req.Now)
	pos := max(req.PositionMS, 0)
	k := userItemKey{userID: req.UserID, itemID: req.ItemID}
	rec, exists := m.data[k]
	if exists && req.PlaybackID > 0 && rec.state.LastPlaybackID == req.PlaybackID {
		out := rec.state
		out.EventUnixMS = ts
		out.TerminalPlaybackID = req.PlaybackID
		return out, true, nil
	}
	if !wasPresented {
		out := rec.state
		if !exists {
			out = ItemState{UserID: req.UserID, ItemID: req.ItemID}
		}
		out.EventUnixMS = ts
		out.TerminalPlaybackID = req.PlaybackID
		return out, false, nil
	}

	if !exists {
		rec = memoryRecord{state: ItemState{UserID: req.UserID, ItemID: req.ItemID}}
	}
	superseded := req.PlaybackID > 0 && rec.state.ActivePlaybackID > 0 && rec.state.ActivePlaybackID != req.PlaybackID
	if completed {
		if rec.watchedTS == 0 || rec.watchedTS <= ts {
			rec.state.Watched = true
			rec.state.PlayCount++
		}
		if ts > rec.watchedTS {
			rec.watchedTS = ts
		}
		if rec.effectivePositionTS() <= ts {
			rec.state.PositionMS = 0
		}
		if req.PlaybackID == 0 || rec.state.ActivePlaybackID == req.PlaybackID {
			rec.state.ActivePlaybackID = 0
		}
		if req.PlaybackID > 0 {
			rec.state.LastPlaybackID = req.PlaybackID
		}
		if req.Reason != "" {
			rec.state.LastStopReason = string(req.Reason)
		}
		if ts > rec.posTS {
			rec.posTS = ts
		}
		if ts > rec.state.LastPlayedUnix {
			rec.state.LastPlayedUnix = ts
		}
	} else if !superseded {
		if rec.effectivePositionTS() <= ts {
			rec.state.PositionMS = pos
		}
		if req.PlaybackID == 0 || rec.state.ActivePlaybackID == req.PlaybackID {
			rec.state.ActivePlaybackID = 0
		}
		if req.PlaybackID > 0 {
			rec.state.LastPlaybackID = req.PlaybackID
		}
		if req.Reason != "" {
			rec.state.LastStopReason = string(req.Reason)
		}
		if ts > rec.posTS {
			rec.posTS = ts
		}
		if ts > rec.state.LastPlayedUnix {
			rec.state.LastPlayedUnix = ts
		}
	}
	m.data[k] = rec
	out := rec.state
	out.EventUnixMS = ts
	out.TerminalPlaybackID = req.PlaybackID
	return out, false, nil
}

func (m *MemoryStore) Get(_ context.Context, userID, itemID int64) (ItemState, bool, error) {
	m.mu.Lock()
	m.gets++
	rec, ok := m.data[userItemKey{userID: userID, itemID: itemID}]
	m.mu.Unlock()
	return rec.state, ok, nil
}

func (m *MemoryStore) BatchCount() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.batches
}

func (m *MemoryStore) GetCount() int64 {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.gets
}
