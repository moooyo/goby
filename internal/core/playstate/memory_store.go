package playstate

import (
	"context"
	"strings"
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

type userOpKey struct {
	userID int64
	opID   string
}

type memoryLease struct {
	playbackID        int64
	userID            int64
	authSessionID     int64
	itemID            int64
	assetID           int64
	logicalDurationMS int64
	createOpID        string
	ownerVersion      int64
	intentRevision    int64
	planRevision      int64
	lastEventSeq      int64
	state             PlaybackState
	nodeID            string
	expiresAt         time.Time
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

// MemoryStore is an in-memory Store + ProgressStore + FieldUpdateStore +
// PlaybackInstanceStore for unit and multi-node simulation tests.
type MemoryStore struct {
	mu           sync.RWMutex
	batches      int
	gets         atomic.Int64
	data         map[userItemKey]memoryRecord
	deletedItems map[int64]bool
	leases       map[int64]memoryLease
	createOps    map[userOpKey]int64
	receipts     map[int64]TerminalReceipt
	terminalOps  map[userOpKey]int64
	admitErr     error
}

func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		data:         make(map[userItemKey]memoryRecord),
		deletedItems: make(map[int64]bool),
		leases:       make(map[int64]memoryLease),
		createOps:    make(map[userOpKey]int64),
		receipts:     make(map[int64]TerminalReceipt),
		terminalOps:  make(map[userOpKey]int64),
	}
}

// SetAdmissionError injects an error returned by AdmitPlaybackLease for testing
// strict admission failure handling (RFC v6.0 §6.3).
func (m *MemoryStore) SetAdmissionError(err error) {
	m.mu.Lock()
	m.admitErr = err
	m.mu.Unlock()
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
		// Durable terminal fence: closed playback instances cannot mutate progress.
		if d.PlaybackID > 0 {
			lease, live := m.leases[d.PlaybackID]
			if !live || lease.userID != d.UserID || lease.itemID != d.ItemID || lease.ownerVersion != d.OwnerVersion {
				continue
			}
		}
		key := userItemKey{userID: d.UserID, itemID: d.ItemID}
		rec, ok := m.data[key]
		if !ok {
			rec = memoryRecord{state: ItemState{UserID: d.UserID, ItemID: d.ItemID}}
		}
		posTS := rec.effectivePositionTS()
		allow := false
		switch {
		case d.OwnerVersion > 0:
			switch {
			case d.OwnerVersion > rec.state.ResumeOwnerVersion:
				if rec.state.ResumeOwnerPlaybackID != 0 {
					// Newer server-assigned playback owner takes over regardless of clock skew.
					allow = true
				} else {
					// No playback owner (fresh row or manual SetWatched(true)); guard against stale pre-SetWatched flush.
					allow = posTS == 0 || d.LastPlayedUnix > posTS
				}
			case d.OwnerVersion == rec.state.ResumeOwnerVersion:
				sameOwner := rec.state.ResumeOwnerPlaybackID == 0 || rec.state.ResumeOwnerPlaybackID == d.PlaybackID
				allow = sameOwner && (posTS == 0 || d.LastPlayedUnix > posTS)
			default:
				// Superseded playback owner: fenced.
				allow = false
			}
		default:
			allow = posTS == 0 || d.LastPlayedUnix > posTS
		}
		if allow {
			rec.state.PositionMS = max(d.PositionMS, 0)
			if d.LastPlayedUnix > rec.state.LastPlayedUnix {
				rec.state.LastPlayedUnix = d.LastPlayedUnix
			}
			rec.positionUpdatedMS = max(rec.positionUpdatedMS, d.LastPlayedUnix)
			if d.PlaybackID > 0 {
				rec.state.ResumeOwnerPlaybackID = d.PlaybackID
			}
			if d.OwnerVersion > rec.state.ResumeOwnerVersion {
				rec.state.ResumeOwnerVersion = d.OwnerVersion
			}
			m.data[key] = rec
		}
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
			rec.state.ResumeOwnerPlaybackID = 0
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

func (m *MemoryStore) nextOwnerVersionLocked(userID, itemID int64) int64 {
	var maxVer int64
	if rec, ok := m.data[userItemKey{userID: userID, itemID: itemID}]; ok && rec.state.ResumeOwnerVersion > maxVer {
		maxVer = rec.state.ResumeOwnerVersion
	}
	for _, l := range m.leases {
		if l.userID == userID && l.itemID == itemID && l.ownerVersion > maxVer {
			maxVer = l.ownerVersion
		}
	}
	return maxVer + 1
}

func (m *MemoryStore) pruneExpiredLeasesLocked(userID int64, now time.Time) {
	for pid, l := range m.leases {
		if l.userID == userID && !l.expiresAt.After(now) {
			delete(m.leases, pid)
			if l.createOpID != "" {
				if cur, ok := m.createOps[userOpKey{userID: l.userID, opID: l.createOpID}]; ok && cur == pid {
					delete(m.createOps, userOpKey{userID: l.userID, opID: l.createOpID})
				}
			}
		}
	}
}

func (m *MemoryStore) AdmitPlaybackLease(_ context.Context, req AdmitPlaybackRequest, expiresAt time.Time) (AdmitPlaybackResult, error) {
	now := req.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	createOpID := strings.TrimSpace(req.CreateOpID)
	logicalDur := max(req.LogicalDurationMS, 0)

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.admitErr != nil {
		return AdmitPlaybackResult{}, m.admitErr
	}

	m.pruneExpiredLeasesLocked(req.UserID, now)

	// 1. Explicit renegotiation / renewal for an existing active PlaybackID.
	if req.Renegotiate {
		if req.PlaybackID <= 0 {
			return AdmitPlaybackResult{}, ErrInvalidPlaybackID
		}
		if _, closed := m.receipts[req.PlaybackID]; closed {
			return AdmitPlaybackResult{}, ErrPlaybackTerminal
		}
		cur, ok := m.leases[req.PlaybackID]
		if !ok {
			return AdmitPlaybackResult{}, ErrPlaybackNotFound
		}
		if cur.userID != req.UserID || cur.itemID != req.ItemID || !authSessionMatches(cur.authSessionID, req.AuthSessionID) {
			return AdmitPlaybackResult{}, ErrPlaybackMismatch
		}
		if req.IntentRevision > 0 && cur.intentRevision > 0 && req.IntentRevision < cur.intentRevision {
			return AdmitPlaybackResult{}, ErrStaleIntentRevision
		}
		if req.AssetID > 0 {
			cur.assetID = req.AssetID
		}
		if req.AuthSessionID > 0 && cur.authSessionID == 0 {
			cur.authSessionID = req.AuthSessionID
		}
		if logicalDur > 0 {
			cur.logicalDurationMS = logicalDur
		}
		if req.IntentRevision > cur.intentRevision {
			cur.intentRevision = req.IntentRevision
		}
		if req.PlanRevision > 0 {
			if req.PlanRevision > cur.planRevision {
				cur.planRevision = req.PlanRevision
			}
		} else {
			cur.planRevision = max(cur.planRevision, 1) + 1
		}
		if req.NodeID != "" {
			cur.nodeID = req.NodeID
		}
		if expiresAt.After(cur.expiresAt) {
			cur.expiresAt = expiresAt
		}
		m.leases[req.PlaybackID] = cur
		return AdmitPlaybackResult{
			PlaybackID:        cur.playbackID,
			AuthSessionID:     cur.authSessionID,
			UserID:            cur.userID,
			ItemID:            cur.itemID,
			AssetID:           cur.assetID,
			LogicalDurationMS: cur.logicalDurationMS,
			State:             cur.state,
			IntentRevision:    cur.intentRevision,
			PlanRevision:      cur.planRevision,
			OwnerVersion:      cur.ownerVersion,
			Renegotiated:      true,
			ExpiresAtUnix:     cur.expiresAt.Unix(),
		}, nil
	}

	// 2. Fresh admission with optional pre-minted PlaybackID.
	if req.PlaybackID > 0 {
		if _, closed := m.receipts[req.PlaybackID]; closed {
			return AdmitPlaybackResult{}, ErrPlaybackTerminal
		}
		if cur, ok := m.leases[req.PlaybackID]; ok {
			if cur.userID != req.UserID || cur.itemID != req.ItemID || !authSessionMatches(cur.authSessionID, req.AuthSessionID) {
				return AdmitPlaybackResult{}, ErrPlaybackMismatch
			}
			if req.AssetID > 0 {
				cur.assetID = req.AssetID
			}
			if req.AuthSessionID > 0 && cur.authSessionID == 0 {
				cur.authSessionID = req.AuthSessionID
			}
			if logicalDur > 0 {
				cur.logicalDurationMS = logicalDur
			}
			if req.IntentRevision > cur.intentRevision {
				cur.intentRevision = req.IntentRevision
			}
			if req.PlanRevision > cur.planRevision {
				cur.planRevision = req.PlanRevision
			}
			if req.NodeID != "" {
				cur.nodeID = req.NodeID
			}
			if expiresAt.After(cur.expiresAt) {
				cur.expiresAt = expiresAt
			}
			m.leases[req.PlaybackID] = cur
			return AdmitPlaybackResult{
				PlaybackID:        cur.playbackID,
				AuthSessionID:     cur.authSessionID,
				UserID:            cur.userID,
				ItemID:            cur.itemID,
				AssetID:           cur.assetID,
				LogicalDurationMS: cur.logicalDurationMS,
				State:             cur.state,
				IntentRevision:    cur.intentRevision,
				PlanRevision:      cur.planRevision,
				OwnerVersion:      cur.ownerVersion,
				Deduplicated:      true,
				ExpiresAtUnix:     cur.expiresAt.Unix(),
			}, nil
		}
	}

	// 3. Idempotent create retry via CreateOpID (does not consume another slot).
	if createOpID != "" {
		if existingPID, ok := m.createOps[userOpKey{userID: req.UserID, opID: createOpID}]; ok {
			if cur, exists := m.leases[existingPID]; exists && cur.expiresAt.After(now) {
				if cur.itemID != req.ItemID || (req.AssetID > 0 && cur.assetID > 0 && req.AssetID != cur.assetID) || !authSessionMatches(cur.authSessionID, req.AuthSessionID) {
					return AdmitPlaybackResult{}, ErrPlaybackMismatch
				}
				if expiresAt.After(cur.expiresAt) {
					cur.expiresAt = expiresAt
					m.leases[existingPID] = cur
				}
				return AdmitPlaybackResult{
					PlaybackID:        cur.playbackID,
					AuthSessionID:     cur.authSessionID,
					UserID:            cur.userID,
					ItemID:            cur.itemID,
					AssetID:           cur.assetID,
					LogicalDurationMS: cur.logicalDurationMS,
					State:             cur.state,
					IntentRevision:    cur.intentRevision,
					PlanRevision:      cur.planRevision,
					OwnerVersion:      cur.ownerVersion,
					Deduplicated:      true,
					ExpiresAtUnix:     cur.expiresAt.Unix(),
				}, nil
			}
		}
	}

	// 4. Enforce per-user active admission cap.
	if req.MaxActiveSessions > 0 && m.activeLeaseCountLocked(req.UserID, now) >= req.MaxActiveSessions {
		return AdmitPlaybackResult{}, ErrConcurrencyLimit
	}

	pid := req.PlaybackID
	if pid <= 0 {
		for range 4 {
			id, err := NewPlaybackID()
			if err != nil {
				return AdmitPlaybackResult{}, err
			}
			if _, inLease := m.leases[id]; !inLease {
				if _, inReceipt := m.receipts[id]; !inReceipt {
					pid = id
					break
				}
			}
		}
	}
	if pid <= 0 {
		return AdmitPlaybackResult{}, ErrInvalidPlaybackID
	}

	ver := m.nextOwnerVersionLocked(req.UserID, req.ItemID)
	planRev := max(req.PlanRevision, 1)
	intentRev := max(req.IntentRevision, 0)
	l := memoryLease{
		playbackID:        pid,
		userID:            req.UserID,
		authSessionID:     req.AuthSessionID,
		itemID:            req.ItemID,
		assetID:           req.AssetID,
		logicalDurationMS: logicalDur,
		createOpID:        createOpID,
		ownerVersion:      ver,
		intentRevision:    intentRev,
		planRevision:      planRev,
		state:             PlaybackStatePlanned,
		nodeID:            req.NodeID,
		expiresAt:         expiresAt,
	}
	m.leases[pid] = l
	if createOpID != "" {
		m.createOps[userOpKey{userID: req.UserID, opID: createOpID}] = pid
	}
	return AdmitPlaybackResult{
		PlaybackID:        l.playbackID,
		AuthSessionID:     l.authSessionID,
		UserID:            l.userID,
		ItemID:            l.itemID,
		AssetID:           l.assetID,
		LogicalDurationMS: l.logicalDurationMS,
		State:             l.state,
		IntentRevision:    l.intentRevision,
		PlanRevision:      l.planRevision,
		OwnerVersion:      l.ownerVersion,
		ExpiresAtUnix:     l.expiresAt.Unix(),
	}, nil
}

func (m *MemoryStore) LookupActivePlaybackLease(_ context.Context, playbackID int64, now time.Time) (ActiveStream, bool, error) {
	if playbackID <= 0 {
		return ActiveStream{}, false, nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if _, closed := m.receipts[playbackID]; closed {
		return ActiveStream{}, false, ErrPlaybackTerminal
	}
	cur, ok := m.leases[playbackID]
	if !ok || !cur.expiresAt.After(now) {
		return ActiveStream{}, false, nil
	}
	return ActiveStream{
		PlaybackID:        cur.playbackID,
		SessionID:         cur.authSessionID,
		UserID:            cur.userID,
		ItemID:            cur.itemID,
		AssetID:           cur.assetID,
		LogicalDurationMS: cur.logicalDurationMS,
		State:             cur.state,
		EventSeq:          cur.lastEventSeq,
		IntentRevision:    cur.intentRevision,
		PlanRevision:      cur.planRevision,
		OwnerVersion:      cur.ownerVersion,
		Presented:         cur.state != PlaybackStatePlanned,
		NodeID:            cur.nodeID,
		UpdatedAt:         now.Unix(),
	}, true, nil
}

func (m *MemoryStore) activeLeaseCountLocked(userID int64, now time.Time) int {
	n := 0
	for _, l := range m.leases {
		if l.userID == userID && l.expiresAt.After(now) {
			n++
		}
	}
	return n
}

func (m *MemoryStore) ConfirmPlaybackPresented(_ context.Context, playbackID, authSessionID, userID, itemID int64, now time.Time) (int64, error) {
	if playbackID <= 0 || userID <= 0 || itemID <= 0 {
		return 0, ErrInvalidPlaybackID
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, closed := m.receipts[playbackID]; closed {
		return 0, ErrPlaybackTerminal
	}
	cur, ok := m.leases[playbackID]
	if !ok {
		return 0, ErrPlaybackNotFound
	}
	if cur.userID != userID || cur.itemID != itemID || !authSessionMatches(cur.authSessionID, authSessionID) {
		return 0, ErrPlaybackMismatch
	}
	if cur.state == PlaybackStatePlanned {
		cur.state = PlaybackStatePresenting
		cur.ownerVersion = m.nextOwnerVersionLocked(userID, itemID)
		m.leases[playbackID] = cur
	}
	return cur.ownerVersion, nil
}

func (m *MemoryStore) RenewPlaybackLeases(_ context.Context, updates []LeaseHeartbeatUpdate) error {
	if len(updates) == 0 {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, u := range updates {
		if cur, ok := m.leases[u.PlaybackID]; ok {
			if !u.ExpiresAt.IsZero() && u.ExpiresAt.After(cur.expiresAt) {
				cur.expiresAt = u.ExpiresAt
			}
			if u.EventSeq >= cur.lastEventSeq && u.IntentRevision >= cur.intentRevision && u.PlanRevision >= cur.planRevision &&
				u.State.IsActive() && (cur.state == PlaybackStatePlanned || u.State != PlaybackStatePlanned) {
				cur.state = u.State
			}
			if u.EventSeq > cur.lastEventSeq {
				cur.lastEventSeq = u.EventSeq
			}
			if u.IntentRevision > cur.intentRevision {
				cur.intentRevision = u.IntentRevision
			}
			if u.PlanRevision > cur.planRevision {
				cur.planRevision = u.PlanRevision
			}
			m.leases[u.PlaybackID] = cur
		}
	}
	return nil
}

func (m *MemoryStore) ReleasePlaybackLease(_ context.Context, playbackID int64) error {
	if playbackID <= 0 {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if cur, ok := m.leases[playbackID]; ok {
		delete(m.leases, playbackID)
		if cur.createOpID != "" {
			k := userOpKey{userID: cur.userID, opID: cur.createOpID}
			if mapped, exists := m.createOps[k]; exists && mapped == playbackID {
				delete(m.createOps, k)
			}
		}
	}
	return nil
}

func (m *MemoryStore) CommitPlaybackStop(_ context.Context, req StopPlaybackRequest, wasPresented bool, ownerVersion int64) (StopPlaybackResult, error) {
	if req.PlaybackID <= 0 || req.UserID <= 0 || req.ItemID <= 0 {
		return StopPlaybackResult{}, ErrInvalidPlaybackID
	}
	reason, err := NormalizeStopReason(string(req.Reason))
	if err != nil {
		return StopPlaybackResult{}, err
	}
	now := req.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	ts := now.UTC().UnixMilli()
	pos := max(req.PositionMS, 0)
	dur := max(req.LogicalDurationMS, 0)
	opID := strings.TrimSpace(req.TerminalOpID)

	m.mu.Lock()
	defer m.mu.Unlock()

	// 1. Check durable terminal receipt deduplication by playback_id.
	if existing, ok := m.receipts[req.PlaybackID]; ok {
		if existing.UserID != req.UserID || existing.ItemID != req.ItemID || !authSessionMatches(existing.AuthSessionID, req.AuthSessionID) {
			return StopPlaybackResult{}, ErrPlaybackMismatch
		}
		m.deleteLeaseLocked(req.PlaybackID)
		return StopPlaybackResult{
			State:        existing.ResultState,
			Receipt:      existing,
			Deduplicated: true,
		}, nil
	}
	// 2. Prevent terminal_op_id collisions across different playback instances.
	if opID != "" {
		if existingPID, ok := m.terminalOps[userOpKey{userID: req.UserID, opID: opID}]; ok && existingPID != req.PlaybackID {
			return StopPlaybackResult{}, ErrTerminalOpConflict
		}
	}

	// 3. Validate active lease exists (unknown IDs must never create a receipt or state),
	//    matches (UserID, ItemID, AuthSessionID), and is not a stale revision/sequence.
	lease, hadLease := m.leases[req.PlaybackID]
	if !hadLease {
		return StopPlaybackResult{}, ErrPlaybackNotFound
	}
	if lease.userID != req.UserID || lease.itemID != req.ItemID || !authSessionMatches(lease.authSessionID, req.AuthSessionID) {
		return StopPlaybackResult{}, ErrPlaybackMismatch
	}
	if (req.IntentRevision > 0 && lease.intentRevision > 0 && req.IntentRevision < lease.intentRevision) ||
		(req.PlanRevision > 0 && lease.planRevision > 0 && req.PlanRevision < lease.planRevision) ||
		(req.EventSeq > 0 && lease.lastEventSeq > 0 && req.EventSeq <= lease.lastEventSeq) {
		return StopPlaybackResult{}, ErrStaleStop
	}

	// Atomically release active lease and read authoritative lease metadata.
	m.deleteLeaseLocked(req.PlaybackID)
	if ownerVersion <= 0 {
		ownerVersion = lease.ownerVersion
	}
	if lease.logicalDurationMS > 0 {
		// Enforce server-persisted logical window duration from admission.
		dur = lease.logicalDurationMS
	}
	if req.Presented == nil && lease.state == PlaybackStatePlanned && pos == 0 {
		wasPresented = false
	}
	if req.AuthSessionID == 0 {
		req.AuthSessionID = lease.authSessionID
	}
	if req.AssetID == 0 {
		req.AssetID = lease.assetID
	}

	key := userItemKey{userID: req.UserID, itemID: req.ItemID}
	rec, exists := m.data[key]
	if !exists {
		rec = memoryRecord{state: ItemState{UserID: req.UserID, ItemID: req.ItemID}}
	}

	// 3. Ownership fencing: a superseded background instance closes its own
	// resources and records its receipt without moving the newer owner's resume point.
	superseded := ownerVersion > 0 && exists && rec.state.ResumeOwnerVersion > ownerVersion
	if reason == StopReasonSuperseded && exists && rec.state.ResumeOwnerVersion > ownerVersion && ownerVersion > 0 {
		superseded = true
	}

	completed := wasPresented && !superseded && ShouldAutoComplete(reason, pos, dur)
	stateMutated := false

	if wasPresented && !superseded {
		stateMutated = true
		m.batches++
		effectiveOwner := max(ownerVersion, rec.state.ResumeOwnerVersion)
		newerOwnerTakeover := ownerVersion > 0 && rec.state.ResumeOwnerPlaybackID != 0 && ownerVersion > rec.state.ResumeOwnerVersion

		if completed {
			if newerOwnerTakeover || rec.watchedUpdatedMS == 0 || rec.watchedUpdatedMS <= ts {
				rec.state.Watched = true
				rec.state.PlayCount++
			}
			if ts > rec.watchedUpdatedMS {
				rec.watchedUpdatedMS = ts
			}
			posTS := rec.effectivePositionTS()
			if newerOwnerTakeover || posTS == 0 || posTS <= ts {
				rec.state.PositionMS = 0
				rec.state.ResumeOwnerPlaybackID = req.PlaybackID
				rec.state.ResumeOwnerVersion = effectiveOwner
			}
		} else {
			posTS := rec.effectivePositionTS()
			if newerOwnerTakeover || posTS == 0 || posTS <= ts {
				rec.state.PositionMS = pos
				rec.state.ResumeOwnerPlaybackID = req.PlaybackID
				rec.state.ResumeOwnerVersion = effectiveOwner
			}
		}
		if ts > rec.state.LastPlayedUnix {
			rec.state.LastPlayedUnix = ts
		}
		if ts > rec.positionUpdatedMS {
			rec.positionUpdatedMS = ts
		}
		m.data[key] = rec
	}

	resultState := rec.state
	resultState.EventUnixMS = ts
	resultState.TerminalPlaybackID = req.PlaybackID

	receipt := TerminalReceipt{
		PlaybackID:         req.PlaybackID,
		UserID:             req.UserID,
		ItemID:             req.ItemID,
		AuthSessionID:      req.AuthSessionID,
		AssetID:            req.AssetID,
		TerminalOpID:       opID,
		EventSeq:           max(req.EventSeq, 0),
		IntentRevision:     max(req.IntentRevision, 0),
		PlanRevision:       max(req.PlanRevision, 0),
		Reason:             reason,
		ReportedPositionMS: pos,
		LogicalDurationMS:  dur,
		Completed:          completed,
		StateMutated:       stateMutated,
		ResultState:        resultState,
		CommittedAtUnixMS:  ts,
	}
	m.receipts[req.PlaybackID] = receipt
	if opID != "" {
		m.terminalOps[userOpKey{userID: req.UserID, opID: opID}] = req.PlaybackID
	}

	return StopPlaybackResult{
		State:        resultState,
		Receipt:      receipt,
		Deduplicated: false,
	}, nil
}

func (m *MemoryStore) deleteLeaseLocked(playbackID int64) (memoryLease, bool) {
	cur, ok := m.leases[playbackID]
	if !ok {
		return memoryLease{}, false
	}
	delete(m.leases, playbackID)
	if cur.createOpID != "" {
		k := userOpKey{userID: cur.userID, opID: cur.createOpID}
		if mapped, exists := m.createOps[k]; exists && mapped == playbackID {
			delete(m.createOps, k)
		}
	}
	return cur, true
}

func (m *MemoryStore) GetTerminalReceipt(_ context.Context, playbackID int64) (TerminalReceipt, bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	r, ok := m.receipts[playbackID]
	return r, ok, nil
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
