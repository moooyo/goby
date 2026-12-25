package catalog

import (
	"slices"
	"strings"
	"time"

	"github.com/moooyo/goby/internal/kernel/cache"
)

const (
	defaultQueryCacheTTL     = 30 * time.Second
	defaultGenreCardsCap     = 512
	defaultFacetsCap         = 1024
	defaultRecsStaticCap     = 4096
	defaultRecsUserCap       = 8192
	queryCacheShardsSmall    = 16
	queryCacheShardsStandard = 32
)

type genreCardsCacheKey struct {
	allLibs    bool
	libsHash   uint64
	policyHash uint64
}

type genreCardsFlightKey struct {
	key    genreCardsCacheKey
	catGen uint64
}

type genreCardsCacheEntry struct {
	libIDs []int64
	policy accessPolicyKey
	catGen uint64
	cards  []GenreCardSummary
}

type facetsCacheKey struct {
	allLibs    bool
	libsHash   uint64
	kindsHash  uint64
	policyHash uint64
}

type facetsFlightKey struct {
	key    facetsCacheKey
	catGen uint64
}

type facetsCacheEntry struct {
	libIDs []int64
	kinds  []ItemKind
	policy accessPolicyKey
	catGen uint64
	facets CatalogFacets
}

type recsStaticCacheKey struct {
	itemID     int64
	allLibs    bool
	libsHash   uint64
	policyHash uint64
}

type recsStaticFlightKey struct {
	key    recsStaticCacheKey
	catGen uint64
}

type recsStaticCacheEntry struct {
	libIDs []int64
	policy accessPolicyKey
	catGen uint64
	items  []ItemSummary
}

type recsUserCacheKey struct {
	userID     int64
	itemID     int64
	allLibs    bool
	libsHash   uint64
	policyHash uint64
}

type recsUserFlightKey struct {
	key    recsUserCacheKey
	catGen uint64
	psGen  uint64
}

type recsUserCacheEntry struct {
	libIDs []int64
	policy accessPolicyKey
	catGen uint64
	psGen  uint64
	items  []ItemSummary
}

func hashKinds(sortedKinds []ItemKind) uint64 {
	const (
		offset64 uint64 = 14695981039346656037
		prime64  uint64 = 1099511628211
	)
	h := offset64
	for _, k := range sortedKinds {
		for i := 0; i < len(k); i++ {
			h ^= uint64(k[i])
			h *= prime64
		}
		h ^= 0xff
		h *= prime64
	}
	return h
}

func normalizeCacheKinds(kinds []ItemKind) ([]ItemKind, uint64) {
	if len(kinds) == 0 {
		return nil, 0
	}
	out := make([]ItemKind, 0, len(kinds))
	for _, k := range kinds {
		if nk := ItemKind(strings.ToLower(strings.TrimSpace(string(k)))); nk != "" {
			out = append(out, nk)
		}
	}
	if len(out) == 0 {
		return nil, 0
	}
	slices.Sort(out)
	out = slices.Compact(out)
	return out, hashKinds(out)
}

func hashGenreCardsKey(k genreCardsCacheKey) uint64 {
	h := k.libsHash ^ (k.policyHash * 0xbf58476d1ce4e5b9)
	if k.allLibs {
		h ^= 1
	}
	h ^= h >> 33
	h *= 0xff51afd7ed558ccd
	h ^= h >> 33
	return h
}

func hashFacetsKey(k facetsCacheKey) uint64 {
	h := k.libsHash ^ (k.kindsHash * 0x9e3779b97f4a7c15) ^ (k.policyHash * 0xbf58476d1ce4e5b9)
	if k.allLibs {
		h ^= 1
	}
	h ^= h >> 33
	h *= 0xff51afd7ed558ccd
	h ^= h >> 33
	return h
}

func hashRecsStaticKey(k recsStaticCacheKey) uint64 {
	h := uint64(k.itemID) ^ (k.libsHash * 0x9e3779b97f4a7c15) ^ (k.policyHash * 0xbf58476d1ce4e5b9)
	if k.allLibs {
		h ^= 1
	}
	h ^= h >> 33
	h *= 0xff51afd7ed558ccd
	h ^= h >> 33
	return h
}

func hashRecsUserKey(k recsUserCacheKey) uint64 {
	h := uint64(k.userID) ^ (uint64(k.itemID) * 0x9e3779b97f4a7c15) ^ k.libsHash ^ (k.policyHash * 0xbf58476d1ce4e5b9)
	if k.allLibs {
		h ^= 1
	}
	h ^= h >> 33
	h *= 0xff51afd7ed558ccd
	h ^= h >> 33
	return h
}

func cloneCatalogFacets(f CatalogFacets) CatalogFacets {
	genres := slices.Clone(f.Genres)
	if genres == nil {
		genres = []string{}
	}
	tags := slices.Clone(f.Tags)
	if tags == nil {
		tags = []string{}
	}
	years := slices.Clone(f.Years)
	if years == nil {
		years = []int{}
	}
	return CatalogFacets{
		Genres: genres,
		Tags:   tags,
		Years:  years,
	}
}

// catalogQueryCache holds short-TTL, generation-fenced ShardedSIEVE caches for
// expensive read-heavy aggregation queries (GenreCards, Facets, Recommendations).
type catalogQueryCache struct {
	genreCards *cache.ShardedSIEVE[genreCardsCacheKey, *genreCardsCacheEntry]
	facets     *cache.ShardedSIEVE[facetsCacheKey, *facetsCacheEntry]
	recsStatic *cache.ShardedSIEVE[recsStaticCacheKey, *recsStaticCacheEntry]
	recsUser   *cache.ShardedSIEVE[recsUserCacheKey, *recsUserCacheEntry]
	ttl        time.Duration
	now        func() time.Time
}

func newCatalogQueryCache(ttl time.Duration, now func() time.Time) *catalogQueryCache {
	if ttl <= 0 {
		ttl = defaultQueryCacheTTL
	}
	if now == nil {
		now = time.Now
	}
	return &catalogQueryCache{
		genreCards: cache.NewShardedSIEVE[genreCardsCacheKey, *genreCardsCacheEntry](queryCacheShardsSmall, defaultGenreCardsCap, hashGenreCardsKey),
		facets:     cache.NewShardedSIEVE[facetsCacheKey, *facetsCacheEntry](queryCacheShardsSmall, defaultFacetsCap, hashFacetsKey),
		recsStatic: cache.NewShardedSIEVE[recsStaticCacheKey, *recsStaticCacheEntry](queryCacheShardsStandard, defaultRecsStaticCap, hashRecsStaticKey),
		recsUser:   cache.NewShardedSIEVE[recsUserCacheKey, *recsUserCacheEntry](queryCacheShardsStandard, defaultRecsUserCap, hashRecsUserKey),
		ttl:        ttl,
		now:        now,
	}
}

func (c *catalogQueryCache) nowNano() int64 {
	if c.ttl <= 0 {
		return 0
	}
	return c.now().UnixNano()
}

func (c *catalogQueryCache) expireNano() int64 {
	if c.ttl <= 0 {
		return 0
	}
	return c.now().Add(c.ttl).UnixNano()
}

func (c *catalogQueryCache) GetGenreCards(key genreCardsCacheKey, sortedLibs []int64, policy accessPolicyKey, catGen uint64) ([]GenreCardSummary, bool) {
	if c == nil || c.genreCards == nil {
		return nil, false
	}
	e, ok := c.genreCards.Get(key, c.nowNano())
	if !ok || e == nil || e.catGen != catGen || !slices.Equal(e.libIDs, sortedLibs) || !e.policy.equal(policy) {
		return nil, false
	}
	return slices.Clone(e.cards), true
}

func (c *catalogQueryCache) SetGenreCards(key genreCardsCacheKey, sortedLibs []int64, policy accessPolicyKey, catGen uint64, cards []GenreCardSummary) {
	if c == nil || c.genreCards == nil {
		return
	}
	libsCopy := slices.Clone(sortedLibs)
	policyCopy := policy.clone()
	exp := c.expireNano()
	ent := &genreCardsCacheEntry{
		libIDs: libsCopy,
		policy: policyCopy,
		catGen: catGen,
		cards:  slices.Clone(cards),
	}
	c.genreCards.PutConditional(key, false, 0, func(existing *genreCardsCacheEntry, exists bool) (*genreCardsCacheEntry, int64, bool) {
		if exists && existing != nil && slices.Equal(existing.libIDs, libsCopy) && existing.policy.equal(policyCopy) && existing.catGen > catGen {
			return existing, 0, false
		}
		return ent, exp, true
	}, nil)
}

func (c *catalogQueryCache) GetFacets(key facetsCacheKey, sortedLibs []int64, sortedKinds []ItemKind, policy accessPolicyKey, catGen uint64) (CatalogFacets, bool) {
	if c == nil || c.facets == nil {
		return CatalogFacets{}, false
	}
	e, ok := c.facets.Get(key, c.nowNano())
	if !ok || e == nil || e.catGen != catGen || !slices.Equal(e.libIDs, sortedLibs) || !slices.Equal(e.kinds, sortedKinds) || !e.policy.equal(policy) {
		return CatalogFacets{}, false
	}
	return cloneCatalogFacets(e.facets), true
}

func (c *catalogQueryCache) SetFacets(key facetsCacheKey, sortedLibs []int64, sortedKinds []ItemKind, policy accessPolicyKey, catGen uint64, facets CatalogFacets) {
	if c == nil || c.facets == nil {
		return
	}
	libsCopy := slices.Clone(sortedLibs)
	kindsCopy := slices.Clone(sortedKinds)
	policyCopy := policy.clone()
	exp := c.expireNano()
	ent := &facetsCacheEntry{
		libIDs: libsCopy,
		kinds:  kindsCopy,
		policy: policyCopy,
		catGen: catGen,
		facets: cloneCatalogFacets(facets),
	}
	c.facets.PutConditional(key, false, 0, func(existing *facetsCacheEntry, exists bool) (*facetsCacheEntry, int64, bool) {
		if exists && existing != nil && slices.Equal(existing.libIDs, libsCopy) && slices.Equal(existing.kinds, kindsCopy) && existing.policy.equal(policyCopy) && existing.catGen > catGen {
			return existing, 0, false
		}
		return ent, exp, true
	}, nil)
}

func (c *catalogQueryCache) GetRecsStatic(key recsStaticCacheKey, sortedLibs []int64, policy accessPolicyKey, catGen uint64) ([]ItemSummary, bool) {
	if c == nil || c.recsStatic == nil {
		return nil, false
	}
	e, ok := c.recsStatic.Get(key, c.nowNano())
	if !ok || e == nil || e.catGen != catGen || !slices.Equal(e.libIDs, sortedLibs) || !e.policy.equal(policy) {
		return nil, false
	}
	return cloneStaticItemSummaries(e.items), true
}

func (c *catalogQueryCache) SetRecsStatic(key recsStaticCacheKey, sortedLibs []int64, policy accessPolicyKey, catGen uint64, items []ItemSummary) {
	if c == nil || c.recsStatic == nil {
		return
	}
	libsCopy := slices.Clone(sortedLibs)
	policyCopy := policy.clone()
	exp := c.expireNano()
	ent := &recsStaticCacheEntry{
		libIDs: libsCopy,
		policy: policyCopy,
		catGen: catGen,
		items:  cloneStaticItemSummaries(items),
	}
	c.recsStatic.PutConditional(key, false, 0, func(existing *recsStaticCacheEntry, exists bool) (*recsStaticCacheEntry, int64, bool) {
		if exists && existing != nil && slices.Equal(existing.libIDs, libsCopy) && existing.policy.equal(policyCopy) && existing.catGen > catGen {
			return existing, 0, false
		}
		return ent, exp, true
	}, nil)
}

func (c *catalogQueryCache) GetRecsUser(key recsUserCacheKey, sortedLibs []int64, policy accessPolicyKey, catGen, psGen uint64) ([]ItemSummary, bool) {
	if c == nil || c.recsUser == nil {
		return nil, false
	}
	e, ok := c.recsUser.Get(key, c.nowNano())
	if !ok || e == nil || e.catGen != catGen || e.psGen != psGen || !slices.Equal(e.libIDs, sortedLibs) || !e.policy.equal(policy) {
		return nil, false
	}
	return cloneItemSummaries(e.items), true
}

func (c *catalogQueryCache) SetRecsUser(key recsUserCacheKey, sortedLibs []int64, policy accessPolicyKey, catGen, psGen uint64, items []ItemSummary) {
	if c == nil || c.recsUser == nil {
		return
	}
	libsCopy := slices.Clone(sortedLibs)
	policyCopy := policy.clone()
	exp := c.expireNano()
	ent := &recsUserCacheEntry{
		libIDs: libsCopy,
		policy: policyCopy,
		catGen: catGen,
		psGen:  psGen,
		items:  cloneItemSummaries(items),
	}
	c.recsUser.PutConditional(key, false, 0, func(existing *recsUserCacheEntry, exists bool) (*recsUserCacheEntry, int64, bool) {
		if exists && existing != nil && slices.Equal(existing.libIDs, libsCopy) && existing.policy.equal(policyCopy) && (existing.catGen > catGen || existing.psGen > psGen) {
			return existing, 0, false
		}
		return ent, exp, true
	}, nil)
}
