package cachebus

import "sync/atomic"

const (
	libraryStripeCount = 512
	itemStripeCount    = 4096
	userStripeCount    = 2048
	sessionStripeCount = 4096

	fnvOffset64 uint64 = 14695981039346656037
	fnvPrime64  uint64 = 1099511628211
)

// VersionBusMetrics captures cumulative committed writes per VersionBus domain.
type VersionBusMetrics struct {
	LibraryCommits       uint64
	ItemCommits          uint64
	UserCommits          uint64
	SessionCommits       uint64
	GlobalCatalogCommits uint64
	GlobalAuthCommits    uint64
}

// VersionBus provides fine-grained striped in-process version tracking and
// two-phase write fences for single-primary deployments.
//
// Each mutation domain brackets its database transaction with Begin*Write and
// either Commit*Write (on commit) or Abort*Write (on rollback/error). While any
// writer is in flight on a stripe or its parent global domain, readers observe
// stable == false and must not serve or promote speculative cache entries.
// Commit*Write increments the version strictly before releasing the in-flight
// fence so readers can never observe stable == true with a pre-commit version.
type VersionBus struct {
	libraryVer      [libraryStripeCount]atomic.Uint64
	libraryInFlight [libraryStripeCount]atomic.Int64

	itemVer      [itemStripeCount]atomic.Uint64
	itemInFlight [itemStripeCount]atomic.Int64

	userVer      [userStripeCount]atomic.Uint64
	userInFlight [userStripeCount]atomic.Int64

	sessionVer      [sessionStripeCount]atomic.Uint64
	sessionInFlight [sessionStripeCount]atomic.Int64

	globalCatalogVer      atomic.Uint64
	globalCatalogInFlight atomic.Int64

	globalAuthVer      atomic.Uint64
	globalAuthInFlight atomic.Int64

	libraryCommits       atomic.Uint64
	itemCommits          atomic.Uint64
	userCommits          atomic.Uint64
	sessionCommits       atomic.Uint64
	globalCatalogCommits atomic.Uint64
	globalAuthCommits    atomic.Uint64
}

// NewVersionBus allocates a ready-to-use VersionBus.
func NewVersionBus() *VersionBus {
	return &VersionBus{}
}

// stripeIndex computes an inline FNV-1a 64-bit hash masked to a power-of-two table
// without heap allocations.
func stripeIndex(id string, mask uint64) uint64 {
	h := fnvOffset64
	for i := 0; i < len(id); i++ {
		h ^= uint64(id[i])
		h *= fnvPrime64
	}
	return h & mask
}

func decInFlight(c *atomic.Int64) {
	for {
		cur := c.Load()
		if cur <= 0 {
			return
		}
		if c.CompareAndSwap(cur, cur-1) {
			return
		}
	}
}

func commitWrite(ver *atomic.Uint64, inFlight *atomic.Int64, commits *atomic.Uint64) {
	ver.Add(1)
	commits.Add(1)
	decInFlight(inFlight)
}

func readSingleVersion(ver *atomic.Uint64, inFlight *atomic.Int64) (uint64, bool) {
	if inFlight.Load() != 0 {
		return ver.Load(), false
	}
	v1 := ver.Load()
	if inFlight.Load() != 0 {
		return v1, false
	}
	v2 := ver.Load()
	if v1 != v2 {
		return v2, false
	}
	return v1, true
}

func readScopedVersion(
	globalVer *atomic.Uint64, globalInFlight *atomic.Int64,
	stripeVer *atomic.Uint64, stripeInFlight *atomic.Int64,
) (uint64, bool) {
	if globalInFlight.Load() != 0 || stripeInFlight.Load() != 0 {
		return globalVer.Load() + stripeVer.Load(), false
	}
	g1 := globalVer.Load()
	s1 := stripeVer.Load()
	if globalInFlight.Load() != 0 || stripeInFlight.Load() != 0 {
		return g1 + s1, false
	}
	g2 := globalVer.Load()
	s2 := stripeVer.Load()
	if g1 != g2 || s1 != s2 {
		return g2 + s2, false
	}
	return g1 + s1, true
}

// BeginLibraryWrite opens a write fence on the library stripe for id.
func (b *VersionBus) BeginLibraryWrite(id string) {
	if b == nil {
		return
	}
	idx := stripeIndex(id, libraryStripeCount-1)
	b.libraryInFlight[idx].Add(1)
}

// CommitLibraryWrite advances the library stripe version and releases its fence.
func (b *VersionBus) CommitLibraryWrite(id string) {
	if b == nil {
		return
	}
	idx := stripeIndex(id, libraryStripeCount-1)
	commitWrite(&b.libraryVer[idx], &b.libraryInFlight[idx], &b.libraryCommits)
}

// AbortLibraryWrite releases the write fence on rollback without advancing the version.
func (b *VersionBus) AbortLibraryWrite(id string) {
	if b == nil {
		return
	}
	idx := stripeIndex(id, libraryStripeCount-1)
	decInFlight(&b.libraryInFlight[idx])
}

// LibraryVersion returns the monotonic version for library id (incorporating
// GlobalCatalog) and whether no catalog or library write is currently in flight.
func (b *VersionBus) LibraryVersion(id string) (ver uint64, stable bool) {
	if b == nil {
		return 0, false
	}
	idx := stripeIndex(id, libraryStripeCount-1)
	return readScopedVersion(
		&b.globalCatalogVer, &b.globalCatalogInFlight,
		&b.libraryVer[idx], &b.libraryInFlight[idx],
	)
}

// BeginItemWrite opens a write fence on the item stripe for id.
func (b *VersionBus) BeginItemWrite(id string) {
	if b == nil {
		return
	}
	idx := stripeIndex(id, itemStripeCount-1)
	b.itemInFlight[idx].Add(1)
}

// CommitItemWrite advances the item stripe version and releases its fence.
func (b *VersionBus) CommitItemWrite(id string) {
	if b == nil {
		return
	}
	idx := stripeIndex(id, itemStripeCount-1)
	commitWrite(&b.itemVer[idx], &b.itemInFlight[idx], &b.itemCommits)
}

// AbortItemWrite releases the write fence on rollback without advancing the version.
func (b *VersionBus) AbortItemWrite(id string) {
	if b == nil {
		return
	}
	idx := stripeIndex(id, itemStripeCount-1)
	decInFlight(&b.itemInFlight[idx])
}

// ItemVersion returns the monotonic version for item id (incorporating
// GlobalCatalog) and whether no catalog or item write is currently in flight.
func (b *VersionBus) ItemVersion(id string) (ver uint64, stable bool) {
	if b == nil {
		return 0, false
	}
	idx := stripeIndex(id, itemStripeCount-1)
	return readScopedVersion(
		&b.globalCatalogVer, &b.globalCatalogInFlight,
		&b.itemVer[idx], &b.itemInFlight[idx],
	)
}

// BeginUserWrite opens a write fence on the user stripe for id.
func (b *VersionBus) BeginUserWrite(id string) {
	if b == nil {
		return
	}
	idx := stripeIndex(id, userStripeCount-1)
	b.userInFlight[idx].Add(1)
}

// CommitUserWrite advances the user stripe version and releases its fence.
func (b *VersionBus) CommitUserWrite(id string) {
	if b == nil {
		return
	}
	idx := stripeIndex(id, userStripeCount-1)
	commitWrite(&b.userVer[idx], &b.userInFlight[idx], &b.userCommits)
}

// AbortUserWrite releases the write fence on rollback without advancing the version.
func (b *VersionBus) AbortUserWrite(id string) {
	if b == nil {
		return
	}
	idx := stripeIndex(id, userStripeCount-1)
	decInFlight(&b.userInFlight[idx])
}

// UserVersion returns the monotonic version for user id (incorporating
// GlobalAuth) and whether no global-auth or user write is currently in flight.
func (b *VersionBus) UserVersion(id string) (ver uint64, stable bool) {
	if b == nil {
		return 0, false
	}
	idx := stripeIndex(id, userStripeCount-1)
	return readScopedVersion(
		&b.globalAuthVer, &b.globalAuthInFlight,
		&b.userVer[idx], &b.userInFlight[idx],
	)
}

// BeginSessionWrite opens a write fence on the session stripe for id.
func (b *VersionBus) BeginSessionWrite(id string) {
	if b == nil {
		return
	}
	idx := stripeIndex(id, sessionStripeCount-1)
	b.sessionInFlight[idx].Add(1)
}

// CommitSessionWrite advances the session stripe version and releases its fence.
func (b *VersionBus) CommitSessionWrite(id string) {
	if b == nil {
		return
	}
	idx := stripeIndex(id, sessionStripeCount-1)
	commitWrite(&b.sessionVer[idx], &b.sessionInFlight[idx], &b.sessionCommits)
}

// AbortSessionWrite releases the write fence on rollback without advancing the version.
func (b *VersionBus) AbortSessionWrite(id string) {
	if b == nil {
		return
	}
	idx := stripeIndex(id, sessionStripeCount-1)
	decInFlight(&b.sessionInFlight[idx])
}

// SessionVersion returns the monotonic version for session id (incorporating
// GlobalAuth) and whether no global-auth or session write is currently in flight.
func (b *VersionBus) SessionVersion(id string) (ver uint64, stable bool) {
	if b == nil {
		return 0, false
	}
	idx := stripeIndex(id, sessionStripeCount-1)
	return readScopedVersion(
		&b.globalAuthVer, &b.globalAuthInFlight,
		&b.sessionVer[idx], &b.sessionInFlight[idx],
	)
}

// BeginGlobalCatalogWrite opens a write fence across all catalog domains.
func (b *VersionBus) BeginGlobalCatalogWrite() {
	if b == nil {
		return
	}
	b.globalCatalogInFlight.Add(1)
}

// CommitGlobalCatalogWrite advances the global catalog version and releases its fence.
func (b *VersionBus) CommitGlobalCatalogWrite() {
	if b == nil {
		return
	}
	commitWrite(&b.globalCatalogVer, &b.globalCatalogInFlight, &b.globalCatalogCommits)
}

// AbortGlobalCatalogWrite releases the global catalog write fence on rollback.
func (b *VersionBus) AbortGlobalCatalogWrite() {
	if b == nil {
		return
	}
	decInFlight(&b.globalCatalogInFlight)
}

// GlobalCatalogVersion returns the global catalog version and whether no global
// catalog write is currently in flight.
func (b *VersionBus) GlobalCatalogVersion() (ver uint64, stable bool) {
	if b == nil {
		return 0, false
	}
	return readSingleVersion(&b.globalCatalogVer, &b.globalCatalogInFlight)
}

// BeginGlobalAuthWrite opens a write fence across all authentication domains.
func (b *VersionBus) BeginGlobalAuthWrite() {
	if b == nil {
		return
	}
	b.globalAuthInFlight.Add(1)
}

// CommitGlobalAuthWrite advances the global auth version and releases its fence.
func (b *VersionBus) CommitGlobalAuthWrite() {
	if b == nil {
		return
	}
	commitWrite(&b.globalAuthVer, &b.globalAuthInFlight, &b.globalAuthCommits)
}

// AbortGlobalAuthWrite releases the global auth write fence on rollback.
func (b *VersionBus) AbortGlobalAuthWrite() {
	if b == nil {
		return
	}
	decInFlight(&b.globalAuthInFlight)
}

// GlobalAuthVersion returns the global auth version and whether no global auth
// write is currently in flight.
func (b *VersionBus) GlobalAuthVersion() (ver uint64, stable bool) {
	if b == nil {
		return 0, false
	}
	return readSingleVersion(&b.globalAuthVer, &b.globalAuthInFlight)
}

// ResetAll monotonically advances every global and striped version counter so
// all previously observed cached versions are invalidated without disturbing
// active write fences.
func (b *VersionBus) ResetAll() {
	if b == nil {
		return
	}
	b.globalCatalogVer.Add(1)
	b.globalAuthVer.Add(1)
	for i := range b.libraryVer {
		b.libraryVer[i].Add(1)
	}
	for i := range b.itemVer {
		b.itemVer[i].Add(1)
	}
	for i := range b.userVer {
		b.userVer[i].Add(1)
	}
	for i := range b.sessionVer {
		b.sessionVer[i].Add(1)
	}
}

// Metrics returns cumulative committed write counts across all domains.
func (b *VersionBus) Metrics() VersionBusMetrics {
	if b == nil {
		return VersionBusMetrics{}
	}
	return VersionBusMetrics{
		LibraryCommits:       b.libraryCommits.Load(),
		ItemCommits:          b.itemCommits.Load(),
		UserCommits:          b.userCommits.Load(),
		SessionCommits:       b.sessionCommits.Load(),
		GlobalCatalogCommits: b.globalCatalogCommits.Load(),
		GlobalAuthCommits:    b.globalAuthCommits.Load(),
	}
}
