package catalog

import (
	"maps"
	"sync"
	"time"

	"github.com/moooyo/goby/internal/kernel/playstateoverlay"
)

const (
	// singleflightLoadTimeout bounds singleflight DB loads so first-caller
	// cancellation cannot cascade to coalesced waiters.
	singleflightLoadTimeout = 30 * time.Second
	// maxLockedOverlayPage bounds how many items use point lookups before taking
	// a single per-user snapshot on large exports.
	maxLockedOverlayPage = 128
)

// ServiceStats reports live operational metrics for the attached live playstate
// overlay and DetailCache.
type ServiceStats struct {
	CachedUsers      int
	UserStateBytes   int64
	DetailCacheBytes int64
	TotalMemoryBytes int64
}

// ApplyOverlayEntry merges a live playstate overlay entry into it, preserving
// SQL-computed container rollups and ignoring stale progress-only deltas.
func ApplyOverlayEntry(it *ItemSummary, d playstateoverlay.Entry) {
	if it == nil {
		return
	}
	if d.ProgressOnly {
		if d.State.LastPlayedUnix >= it.UserState.LastPlayedUnix || it.UserState.LastPlayedUnix == 0 {
			it.UserState.PositionMS = d.State.PositionMS
			it.UserState.LastPlayedUnix = d.State.LastPlayedUnix
		}
		return
	}
	st := UserItemSummary{
		Watched:        d.State.Watched,
		PositionMS:     d.State.PositionMS,
		PlayCount:      d.State.PlayCount,
		Favorite:       d.State.Favorite,
		LastPlayedUnix: d.State.LastPlayedUnix,
	}
	if it.Kind.IsContainer() {
		st.UnplayedCount = it.UserState.UnplayedCount
		st.PlayedPercent = it.UserState.PlayedPercent
		if it.UserState.Watched {
			st.Watched = true
		}
	}
	it.UserState = st
}

type overlayHolder struct {
	ov playstateoverlay.Reader
}

// standaloneOverlay is a minimal single-mutex playstateoverlay.Reader lazily
// allocated only when isolated unit tests invoke ApplyPlaystate/ApplyProgressDelta
// without wiring playstate.Service via SetPlaystateOverlay.
type standaloneOverlay struct {
	mu    sync.Mutex
	users map[int64]map[int64]playstateoverlay.Entry
}

var _ playstateoverlay.Reader = (*standaloneOverlay)(nil)

func (o *standaloneOverlay) applyState(userID, itemID int64, state UserItemSummary) {
	o.mu.Lock()
	u := o.users[userID]
	if u == nil {
		u = make(map[int64]playstateoverlay.Entry)
		o.users[userID] = u
	}
	u[itemID] = playstateoverlay.Entry{
		State: playstateoverlay.State{
			Watched:        state.Watched,
			PositionMS:     state.PositionMS,
			PlayCount:      state.PlayCount,
			Favorite:       state.Favorite,
			LastPlayedUnix: state.LastPlayedUnix,
		},
		ProgressOnly: false,
	}
	o.mu.Unlock()
}

func (o *standaloneOverlay) applyProgress(userID, itemID, positionMS, lastPlayedUnix int64) {
	o.mu.Lock()
	u := o.users[userID]
	if u == nil {
		u = make(map[int64]playstateoverlay.Entry)
		o.users[userID] = u
	}
	if existing, ok := u[itemID]; ok {
		if lastPlayedUnix > 0 && existing.State.LastPlayedUnix > lastPlayedUnix {
			o.mu.Unlock()
			return
		}
		existing.State.PositionMS = positionMS
		if lastPlayedUnix > 0 || existing.State.LastPlayedUnix == 0 {
			existing.State.LastPlayedUnix = lastPlayedUnix
		}
		u[itemID] = existing
	} else {
		u[itemID] = playstateoverlay.Entry{
			State: playstateoverlay.State{
				PositionMS:     positionMS,
				LastPlayedUnix: lastPlayedUnix,
			},
			ProgressOnly: true,
		}
	}
	o.mu.Unlock()
}

func (o *standaloneOverlay) HasUserOverlay(userID int64) bool {
	if userID == 0 {
		return false
	}
	o.mu.Lock()
	has := len(o.users[userID]) > 0
	o.mu.Unlock()
	return has
}

func (o *standaloneOverlay) LookupOverlay(userID, itemID int64) (playstateoverlay.Entry, bool) {
	if userID == 0 || itemID <= 0 {
		return playstateoverlay.Entry{}, false
	}
	o.mu.Lock()
	d, ok := o.users[userID][itemID]
	o.mu.Unlock()
	return d, ok
}

func (o *standaloneOverlay) RecentUserDeltas(userID int64) map[int64]playstateoverlay.Entry {
	if userID == 0 {
		return nil
	}
	o.mu.Lock()
	deltas := o.users[userID]
	if len(deltas) == 0 {
		o.mu.Unlock()
		return nil
	}
	cp := maps.Clone(deltas)
	o.mu.Unlock()
	return cp
}

func (o *standaloneOverlay) InvalidateUserOverlay(userID int64) {
	o.mu.Lock()
	delete(o.users, userID)
	o.mu.Unlock()
}

func (o *standaloneOverlay) InvalidateAllUserOverlays() {
	o.mu.Lock()
	clear(o.users)
	o.mu.Unlock()
}

func (o *standaloneOverlay) OverlayStats() (int, int64) {
	o.mu.Lock()
	defer o.mu.Unlock()
	users := len(o.users)
	var approx int64
	for _, m := range o.users {
		approx += 128 + int64(len(m))*64
	}
	return users, approx
}
