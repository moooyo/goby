package catalog

import (
	"slices"
	"strings"
	"time"

	"github.com/moooyo/goby/internal/kernel/cache"
)

const (
	homeCacheShards        = 64
	defaultHomeCacheCap    = 16384
	defaultSharedLatestCap = 512
	defaultHomeCacheTTL    = 60 * time.Second // push-invalidated via catGen/psGen; bounded safety TTL prevents stale resume on abandoned playback
	playstateGenBuckets    = 4096
	libraryGenBuckets      = 256
)

type homeCacheKind uint8

const (
	homeKindFull   homeCacheKind = 1
	homeKindResume homeCacheKind = 2
	homeKindNextUp homeCacheKind = 3
	homeKindLatest homeCacheKind = 4
)

type accessPolicyKey struct {
	hasMaxRating bool
	maxRating    int16
	blockedTags  []string
}

func (p accessPolicyKey) equal(other accessPolicyKey) bool {
	return p.hasMaxRating == other.hasMaxRating &&
		p.maxRating == other.maxRating &&
		slices.Equal(p.blockedTags, other.blockedTags)
}

func (p accessPolicyKey) clone() accessPolicyKey {
	return accessPolicyKey{
		hasMaxRating: p.hasMaxRating,
		maxRating:    p.maxRating,
		blockedTags:  slices.Clone(p.blockedTags),
	}
}

func normalizeAccessPolicy(access UserAccess) (accessPolicyKey, uint64) {
	if !access.HasItemFilters() {
		return accessPolicyKey{}, 0
	}
	var pk accessPolicyKey
	if access.MaxParentalRating != nil {
		pk.hasMaxRating = true
		pk.maxRating = *access.MaxParentalRating
	}
	if len(access.BlockedTags) > 0 {
		tags := make([]string, 0, len(access.BlockedTags))
		for _, raw := range access.BlockedTags {
			if norm := strings.ToLower(strings.TrimSpace(raw)); norm != "" {
				tags = append(tags, norm)
			}
		}
		if len(tags) > 0 {
			slices.Sort(tags)
			tags = slices.Compact(tags)
			pk.blockedTags = tags
		}
	}
	if !pk.hasMaxRating && len(pk.blockedTags) == 0 {
		return accessPolicyKey{}, 0
	}
	return pk, hashAccessPolicyKey(pk)
}

func hashAccessPolicyKey(pk accessPolicyKey) uint64 {
	const (
		offset64 uint64 = 14695981039346656037
		prime64  uint64 = 1099511628211
	)
	h := offset64
	if pk.hasMaxRating {
		h ^= 1
		h *= prime64
		h ^= uint64(uint16(pk.maxRating))
		h *= prime64
	}
	h ^= uint64(len(pk.blockedTags))
	h *= prime64
	for _, tag := range pk.blockedTags {
		for i := 0; i < len(tag); i++ {
			h ^= uint64(tag[i])
			h *= prime64
		}
		h ^= 0xff
		h *= prime64
	}
	return h
}

type homeCacheKey struct {
	userID     int64
	kind       homeCacheKind
	allLibs    bool
	limit      int
	libsHash   uint64
	policyHash uint64
}

type homeFlightKey struct {
	cacheKey homeCacheKey
	catGen   uint64
	psGen    uint64
}

type sharedLatestKey struct {
	allLibs    bool
	limit      int
	libsHash   uint64
	policyHash uint64
}

type sharedLatestFlightKey struct {
	key    sharedLatestKey
	catGen uint64
}

type homeCacheEntry struct {
	libIDs []int64
	policy accessPolicyKey
	catGen uint64
	psGen  uint64
	full   HomeResult
	items  []ItemSummary
}

type sharedLatestEntry struct {
	libIDs []int64
	policy accessPolicyKey
	catGen uint64
	items  []ItemSummary
}

func hashHomeKey(key homeCacheKey) uint64 {
	h := uint64(key.userID) ^ (uint64(key.kind) * 0x9e3779b97f4a7c15) ^ key.libsHash ^ (key.policyHash * 0xbf58476d1ce4e5b9)
	h ^= h >> 33
	h *= 0xff51afd7ed558ccd
	h ^= h >> 33
	return h
}

func hashSharedLatestKey(key sharedLatestKey) uint64 {
	h := key.libsHash ^ (uint64(key.limit) * 0x9e3779b97f4a7c15) ^ (key.policyHash * 0xbf58476d1ce4e5b9)
	if key.allLibs {
		h ^= 1
	}
	h ^= h >> 33
	h *= 0xff51afd7ed558ccd
	h ^= h >> 33
	return h
}

// userHomeCache is a read-lock-free SIEVE cache for per-user Home queries plus
// a cross-user shared base cache for static HomeLatest shelves (keyed only by
// sorted library set + limit + catalog generation, unaffected by playstate churn).
type userHomeCache struct {
	inner        *cache.ShardedSIEVE[homeCacheKey, *homeCacheEntry]
	sharedLatest *cache.ShardedSIEVE[sharedLatestKey, *sharedLatestEntry]
	ttl          time.Duration
	now          func() time.Time
}

func newUserHomeCache(totalCap int) *userHomeCache {
	return newUserHomeCacheWithOptions(totalCap, defaultHomeCacheTTL, time.Now)
}

func newUserHomeCacheWithOptions(totalCap int, ttl time.Duration, now func() time.Time) *userHomeCache {
	if totalCap <= 0 {
		totalCap = defaultHomeCacheCap
	}
	if ttl < 0 {
		ttl = 0
	}
	if now == nil {
		now = time.Now
	}
	shards := homeCacheShards
	if totalCap < shards {
		shards = 1
	}
	return &userHomeCache{
		inner:        cache.NewShardedSIEVE[homeCacheKey, *homeCacheEntry](shards, totalCap, hashHomeKey),
		sharedLatest: cache.NewShardedSIEVE[sharedLatestKey, *sharedLatestEntry](16, defaultSharedLatestCap, hashSharedLatestKey),
		ttl:          ttl,
		now:          now,
	}
}

func hashLibraryIDs(sortedLibs []int64) uint64 {
	const (
		offset64 uint64 = 14695981039346656037
		prime64  uint64 = 1099511628211
	)
	h := offset64
	h ^= uint64(len(sortedLibs))
	h *= prime64
	for _, id := range sortedLibs {
		v := uint64(id)
		h ^= v
		h *= prime64
		h ^= v >> 32
		h *= prime64
	}
	return h
}

func cloneItemSummaries(src []ItemSummary) []ItemSummary {
	if len(src) == 0 {
		return nil
	}
	out := slices.Clone(src)
	for i := range out {
		out[i].Tags = slices.Clone(out[i].Tags)
	}
	return out
}

func cloneStaticItemSummaries(src []ItemSummary) []ItemSummary {
	if len(src) == 0 {
		return nil
	}
	out := slices.Clone(src)
	for i := range out {
		out[i].Tags = slices.Clone(out[i].Tags)
		out[i].UserState = UserItemSummary{}
	}
	return out
}

func cloneLibraryViews(src []LibraryView) []LibraryView {
	if len(src) == 0 {
		return nil
	}
	return append([]LibraryView(nil), src...)
}

func cloneHomeResult(src HomeResult) HomeResult {
	return HomeResult{
		Views:  cloneLibraryViews(src.Views),
		Resume: cloneItemSummaries(src.Resume),
		NextUp: cloneItemSummaries(src.NextUp),
		Latest: cloneItemSummaries(src.Latest),
	}
}

// Len returns the total number of per-user cached entries across all shards.
func (c *userHomeCache) Len() int {
	if c == nil || c.inner == nil {
		return 0
	}
	return c.inner.Len()
}

func (c *userHomeCache) nowNano() int64 {
	if c.ttl <= 0 {
		return 0
	}
	return c.now().UnixNano()
}

func (c *userHomeCache) expireNano() int64 {
	if c.ttl <= 0 {
		return 0
	}
	return c.now().Add(c.ttl).UnixNano()
}

func (c *userHomeCache) GetFull(key homeCacheKey, sortedLibs []int64, policy accessPolicyKey, catGen, psGen uint64) (HomeResult, bool) {
	if c == nil || c.inner == nil {
		return HomeResult{}, false
	}
	ent, ok := c.inner.Get(key, c.nowNano())
	if !ok || ent == nil {
		return HomeResult{}, false
	}
	if ent.catGen != catGen || ent.psGen != psGen || !slices.Equal(ent.libIDs, sortedLibs) || !ent.policy.equal(policy) {
		return HomeResult{}, false
	}
	return cloneHomeResult(ent.full), true
}

func (c *userHomeCache) SetFull(key homeCacheKey, sortedLibs []int64, policy accessPolicyKey, catGen, psGen uint64, res HomeResult) {
	if c == nil || c.inner == nil {
		return
	}
	cloned := cloneHomeResult(res)
	libsCopy := slices.Clone(sortedLibs)
	policyCopy := policy.clone()
	exp := c.expireNano()
	ent := &homeCacheEntry{
		libIDs: libsCopy,
		policy: policyCopy,
		catGen: catGen,
		psGen:  psGen,
		full:   cloned,
	}
	c.inner.PutConditional(key, false, 0, func(existing *homeCacheEntry, exists bool) (*homeCacheEntry, int64, bool) {
		if exists && existing != nil && slices.Equal(existing.libIDs, libsCopy) && existing.policy.equal(policyCopy) && (existing.catGen > catGen || existing.psGen > psGen) {
			return existing, 0, false
		}
		return ent, exp, true
	}, nil)
}

func (c *userHomeCache) GetSection(key homeCacheKey, sortedLibs []int64, policy accessPolicyKey, catGen, psGen uint64) ([]ItemSummary, bool) {
	if c == nil || c.inner == nil {
		return nil, false
	}
	ent, ok := c.inner.Get(key, c.nowNano())
	if !ok || ent == nil {
		return nil, false
	}
	if ent.catGen != catGen || ent.psGen != psGen || !slices.Equal(ent.libIDs, sortedLibs) || !ent.policy.equal(policy) {
		return nil, false
	}
	return cloneItemSummaries(ent.items), true
}

func (c *userHomeCache) SetSection(key homeCacheKey, sortedLibs []int64, policy accessPolicyKey, catGen, psGen uint64, items []ItemSummary) {
	if c == nil || c.inner == nil {
		return
	}
	cloned := cloneItemSummaries(items)
	libsCopy := slices.Clone(sortedLibs)
	policyCopy := policy.clone()
	exp := c.expireNano()
	ent := &homeCacheEntry{
		libIDs: libsCopy,
		policy: policyCopy,
		catGen: catGen,
		psGen:  psGen,
		items:  cloned,
	}
	c.inner.PutConditional(key, false, 0, func(existing *homeCacheEntry, exists bool) (*homeCacheEntry, int64, bool) {
		if exists && existing != nil && slices.Equal(existing.libIDs, libsCopy) && existing.policy.equal(policyCopy) && (existing.catGen > catGen || existing.psGen > psGen) {
			return existing, 0, false
		}
		return ent, exp, true
	}, nil)
}

// GetSharedLatest returns a cloned user-state-free Latest shelf shared across
// all users with the exact same library set, item-filter policy, and limit.
func (c *userHomeCache) GetSharedLatest(key sharedLatestKey, sortedLibs []int64, policy accessPolicyKey, catGen uint64) ([]ItemSummary, bool) {
	if c == nil || c.sharedLatest == nil {
		return nil, false
	}
	ent, ok := c.sharedLatest.Get(key, c.nowNano())
	if !ok || ent == nil {
		return nil, false
	}
	if ent.catGen != catGen || !slices.Equal(ent.libIDs, sortedLibs) || !ent.policy.equal(policy) {
		return nil, false
	}
	return cloneStaticItemSummaries(ent.items), true
}

// SetSharedLatest stores a user-state-free Latest shelf shared across all users
// with the same library set, item-filter policy, and limit.
func (c *userHomeCache) SetSharedLatest(key sharedLatestKey, sortedLibs []int64, policy accessPolicyKey, catGen uint64, items []ItemSummary) {
	if c == nil || c.sharedLatest == nil {
		return
	}
	cloned := cloneStaticItemSummaries(items)
	libsCopy := slices.Clone(sortedLibs)
	policyCopy := policy.clone()
	exp := c.expireNano()
	ent := &sharedLatestEntry{
		libIDs: libsCopy,
		policy: policyCopy,
		catGen: catGen,
		items:  cloned,
	}
	c.sharedLatest.PutConditional(key, false, 0, func(existing *sharedLatestEntry, exists bool) (*sharedLatestEntry, int64, bool) {
		if exists && existing != nil && slices.Equal(existing.libIDs, libsCopy) && existing.policy.equal(policyCopy) && existing.catGen > catGen {
			return existing, 0, false
		}
		return ent, exp, true
	}, nil)
}
