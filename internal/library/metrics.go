package library

import "github.com/moooyo/goby/internal/cachebus"

// CacheStats captures point-in-time occupancy and counters for an in-process cache.
type CacheStats = cachebus.CacheStats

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
// epoch checks, VersionBus commit counts, and single-writer ownership contention.
type MetricsSnapshot struct {
	Ownership          OwnershipMetrics
	RuntimeEpochs      RuntimeEpochMetrics
	VersionBus         cachebus.VersionBusMetrics
	NowPlayingSubjects CacheStats
	NowPlayingItems    CacheStats
	NowPlayingImages   CacheStats
	LatestShape        CacheStats
	ItemCapActors      CacheStats
	ItemCapItems       CacheStats
	HLSVerify          CacheStats
	DirectPlay         CacheStats
	MediaInfo          CacheStats
	MediaInfoEntries   int
	ImageSessions      int
	ImageDescriptors   int
}

func (s *Store) Metrics() MetricsSnapshot {
	if s == nil {
		return MetricsSnapshot{}
	}
	mediaInfoStats := s.mediaInfoCache.Stats()
	out := MetricsSnapshot{
		RuntimeEpochs: RuntimeEpochMetrics{
			Checks:    s.runtimeEpochs.Checks(),
			Coalesced: s.runtimeEpochs.Coalesced(),
		},
		VersionBus:         s.versions.Metrics(),
		NowPlayingSubjects: s.nowPlayingCache.subjects.stats(),
		NowPlayingItems:    s.nowPlayingCache.items.stats(),
		NowPlayingImages:   s.nowPlayingCache.images.stats(),
		LatestShape:        s.latestShapeCache.cache.stats(),
		ItemCapActors:      s.itemCapCache.actors.stats(),
		ItemCapItems:       s.itemCapCache.items.stats(),
		HLSVerify:          s.hlsVerifyHot.cache.stats(),
		DirectPlay:         s.directPlayHot.cache.stats(),
		MediaInfo: CacheStats{
			Entries:       mediaInfoStats.Entries,
			Hits:          mediaInfoStats.Hits,
			Misses:        mediaInfoStats.Misses,
			Invalidations: mediaInfoStats.Invalidations,
		},
		MediaInfoEntries: mediaInfoStats.Entries,
	}
	if s.ownership != nil {
		out.Ownership = OwnershipMetrics{
			Acquisitions:    s.ownership.acquisitions.Load(),
			WaitNanoseconds: s.ownership.waitNanos.Load(),
			Waiting:         s.ownership.waiting.Load(),
		}
	}

	s.imageTokenCache.mu.RLock()
	out.ImageSessions = s.imageTokenCache.sessions.len()
	out.ImageDescriptors = s.imageTokenCache.descriptors.len()
	s.imageTokenCache.mu.RUnlock()

	return out
}
