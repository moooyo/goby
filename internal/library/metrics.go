package library

// CacheStats captures point-in-time occupancy and counters for an in-process cache.
type CacheStats struct {
	Entries       int
	Hits          uint64
	Misses        uint64
	Invalidations uint64
}

// OwnershipMetrics captures single-writer catalog ownership lock contention.
type OwnershipMetrics struct {
	Acquisitions    uint64
	WaitNanoseconds uint64
	Waiting         int64
}

// RuntimeEpochMetrics captures database sequence epoch check and coalescing volume.
type RuntimeEpochMetrics struct {
	Checks    uint64
	Coalesced uint64
}

// MetricsSnapshot is a zero-I/O point-in-time snapshot of Store hot caches,
// epoch checks, and single-writer ownership contention.
type MetricsSnapshot struct {
	Ownership          OwnershipMetrics
	RuntimeEpochs      RuntimeEpochMetrics
	NowPlayingSubjects CacheStats
	NowPlayingItems    CacheStats
	NowPlayingImages   CacheStats
	LatestShape        CacheStats
	ItemCapActors      CacheStats
	ItemCapItems       CacheStats
	HLSVerify          CacheStats
	DirectPlay         CacheStats
	MediaInfoEntries   int
	ImageSessions      int
	ImageDescriptors   int
}

func (s *Store) Metrics() MetricsSnapshot {
	if s == nil {
		return MetricsSnapshot{}
	}
	out := MetricsSnapshot{
		RuntimeEpochs: RuntimeEpochMetrics{
			Checks:    s.runtimeEpochs.checks.Load(),
			Coalesced: s.runtimeEpochs.coalesced.Load(),
		},
		NowPlayingSubjects: s.nowPlayingCache.subjects.stats(),
		NowPlayingItems:    s.nowPlayingCache.items.stats(),
		NowPlayingImages:   s.nowPlayingCache.images.stats(),
		LatestShape:        s.latestShapeCache.cache.stats(),
		ItemCapActors:      s.itemCapCache.actors.stats(),
		ItemCapItems:       s.itemCapCache.items.stats(),
		HLSVerify:          s.hlsVerifyHot.cache.stats(),
		DirectPlay:         s.directPlayHot.cache.stats(),
	}
	if s.ownership != nil {
		out.Ownership = OwnershipMetrics{
			Acquisitions:    s.ownership.acquisitions.Load(),
			WaitNanoseconds: s.ownership.waitNanos.Load(),
			Waiting:         s.ownership.waiting.Load(),
		}
	}
	s.mediaInfoCache.mu.RLock()
	out.MediaInfoEntries = len(s.mediaInfoCache.entries)
	s.mediaInfoCache.mu.RUnlock()

	s.imageTokenCache.mu.RLock()
	out.ImageSessions = len(s.imageTokenCache.sessions)
	out.ImageDescriptors = len(s.imageTokenCache.descriptors)
	s.imageTokenCache.mu.RUnlock()

	return out
}
