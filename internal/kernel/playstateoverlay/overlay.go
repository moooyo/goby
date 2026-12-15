package playstateoverlay

// State is the compact per-(user, item) live playstate exposed by the
// in-memory overlay for zero-allocation catalog Read-Your-Writes reads.
type State struct {
	Watched        bool
	PositionMS     int64
	PlayCount      int32
	Favorite       bool
	LastPlayedUnix int64
}

// Entry is one live in-memory playstate entry for a single item.
type Entry struct {
	State        State
	ProgressOnly bool
}

// Reader exposes zero-allocation Read-Your-Writes playstate lookups owned by
// internal/core/playstate so internal/core/catalog can consume it directly
// without core-to-core coupling or composition-root adapter glue.
type Reader interface {
	HasUserOverlay(userID int64) bool
	LookupOverlay(userID, itemID int64) (Entry, bool)
	RecentUserDeltas(userID int64) map[int64]Entry
	InvalidateUserOverlay(userID int64)
	InvalidateAllUserOverlays()
	OverlayStats() (cachedUsers int, approxBytes int64)
}
