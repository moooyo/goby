package server

import (
	"math"
	"sync"

	"github.com/moooyo/goby/internal/introskipper"
	"github.com/moooyo/goby/internal/library"
)

const (
	creditsFingerprintCacheEntries  = 128
	creditsFingerprintCacheBytes    = 2 << 20
	creditsFingerprintKeyFixedBytes = 128
)

type creditsFingerprintCacheKey struct {
	run, revision, content, audioProfile, executionProfile, tool string
	audioIndex                                                   int
	duration                                                     int64
	analysisPercent                                              int
	analysisLengthLimit                                          int
	minimumIntroDuration                                         int
	maximumIntroDuration                                         int
	maximumFingerprintPointDifferences                           int
	maximumTimeSkipBits                                          uint64
	invertedIndexShift                                           int
}

func (k creditsFingerprintCacheKey) sizeBytes() int {
	return creditsFingerprintKeyFixedBytes + len(k.run) + len(k.revision) + len(k.content) +
		len(k.audioProfile) + len(k.executionProfile) + len(k.tool)
}

// This cache holds only detached raw tail words. Bounded comparable keys
// include the run and freshly read content, never a child capability or a
// descriptor. FIFO eviction bounds both map overhead and the combined
// fingerprint/key storage.
type creditsFingerprintCache struct {
	mu      sync.Mutex
	entries map[creditsFingerprintCacheKey][]uint32
	order   [creditsFingerprintCacheEntries]creditsFingerprintCacheKey
	oldest  int
	count   int
	bytes   int
}

func (c *creditsFingerprintCache) get(key creditsFingerprintCacheKey) []uint32 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]uint32(nil), c.entries[key]...)
}

func (c *creditsFingerprintCache) put(key creditsFingerprintCacheKey, raw []uint32) {
	if len(raw) == 0 || len(raw) > introskipper.MaxFingerprintPoints {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.entries[key]; exists {
		return
	}
	size := key.sizeBytes() + len(raw)*4
	for c.count == creditsFingerprintCacheEntries || c.bytes+size > creditsFingerprintCacheBytes {
		oldest := c.order[c.oldest]
		c.bytes -= oldest.sizeBytes() + len(c.entries[oldest])*4
		delete(c.entries, oldest)
		c.oldest = (c.oldest + 1) % creditsFingerprintCacheEntries
		c.count--
	}
	if c.entries == nil {
		c.entries = make(map[creditsFingerprintCacheKey][]uint32)
	}
	c.entries[key] = append([]uint32(nil), raw...)
	c.order[(c.oldest+c.count)%creditsFingerprintCacheEntries] = key
	c.count++
	c.bytes += size
}

func creditsFingerprintKey(work library.AnalysisWork, source library.AnalysisSource, hash, audioProfile string, index int) (creditsFingerprintCacheKey, bool) {
	// Profiles and identifiers normally have much tighter admission limits. Keep
	// this optional cache bounded even if an internal caller supplies other data.
	for _, value := range []string{work.RunID, source.SourceRevision, hash, audioProfile, work.Execution.IntroProfile, work.Execution.FingerprintSHA256} {
		if len(value) == 0 || len(value) > 1024 {
			return creditsFingerprintCacheKey{}, false
		}
	}
	opts := work.Execution.IntroSkipperOptions
	if math.IsNaN(opts.MaximumTimeSkip) || math.IsInf(opts.MaximumTimeSkip, 0) {
		return creditsFingerprintCacheKey{}, false
	}
	return creditsFingerprintCacheKey{
		run:                                work.RunID,
		revision:                           source.SourceRevision,
		content:                            hash,
		audioProfile:                       audioProfile,
		executionProfile:                   work.Execution.IntroProfile,
		tool:                               work.Execution.FingerprintSHA256,
		audioIndex:                         index,
		duration:                           source.DurationTicks,
		analysisPercent:                    opts.AnalysisPercent,
		analysisLengthLimit:                opts.AnalysisLengthLimit,
		minimumIntroDuration:               opts.MinimumIntroDuration,
		maximumIntroDuration:               opts.MaximumIntroDuration,
		maximumFingerprintPointDifferences: opts.MaximumFingerprintPointDifferences,
		maximumTimeSkipBits:                math.Float64bits(opts.MaximumTimeSkip),
		invertedIndexShift:                 opts.InvertedIndexShift,
	}, true
}

type creditsFingerprintRead struct {
	hash      string
	raw       []uint32
	key       creditsFingerprintCacheKey
	cacheable bool
}
