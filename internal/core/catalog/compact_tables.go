package catalog

import (
	"slices"
	"strings"
	"unsafe"
)

const (
	// hashTableMaxLoadNum / hashTableMaxLoadDen enforces load factor <= 0.65.
	hashTableMaxLoadNum = 65
	hashTableMaxLoadDen = 100
	hashTableMinCap     = 8

	// arenaMaxDedupLen bounds string deduplication in stringArenaBuilder to short
	// repeating values (PremiereDate, Tags, common season/episode titles) so unique
	// long titles or 64-byte blob hashes do not bloat the build-time dedup map.
	arenaMaxDedupLen = 32
)

func splitMix64(x uint64) uint64 {
	x += 0x9e3779b97f4a7c15
	x = (x ^ (x >> 30)) * 0xbf58476d1ce4e5b9
	x = (x ^ (x >> 27)) * 0x94d049bb133111eb
	return x ^ (x >> 31)
}

func tableCapFor(expected int) int {
	if expected <= 0 {
		return 0
	}
	minCap := (expected*hashTableMaxLoadDen + hashTableMaxLoadNum - 1) / hashTableMaxLoadNum
	if minCap < hashTableMinCap {
		minCap = hashTableMinCap
	}
	capPow2 := hashTableMinCap
	for capPow2 < minCap {
		capPow2 <<= 1
	}
	return capPow2
}

// -----------------------------------------------------------------------------
// int64Int32Map: pointer-free open-addressing hash table (0 = empty key)
// -----------------------------------------------------------------------------

// int64Int32Map maps positive int64 keys (itemID > 0) to int32 values using
// SplitMix64 hashing and linear probing. It holds zero GC pointers.
type int64Int32Map struct {
	keys []int64
	vals []int32
	mask uint64
	len  int
}

func newInt64Int32Map(expected int) int64Int32Map {
	c := tableCapFor(expected)
	if c == 0 {
		return int64Int32Map{}
	}
	return int64Int32Map{
		keys: make([]int64, c),
		vals: make([]int32, c),
		mask: uint64(c - 1),
	}
}

func (m *int64Int32Map) Len() int {
	return m.len
}

func (m *int64Int32Map) MemoryBytes() int64 {
	return int64(len(m.keys)) * 12 // 8B key + 4B val
}

func (m *int64Int32Map) grow(newCap int) {
	if newCap < hashTableMinCap {
		newCap = hashTableMinCap
	}
	next := int64Int32Map{
		keys: make([]int64, newCap),
		vals: make([]int32, newCap),
		mask: uint64(newCap - 1),
	}
	for i, k := range m.keys {
		if k != 0 {
			next.insertNoGrow(k, m.vals[i])
		}
	}
	*m = next
}

func (m *int64Int32Map) insertNoGrow(k int64, v int32) {
	idx := splitMix64(uint64(k)) & m.mask
	for {
		ek := m.keys[idx]
		if ek == 0 {
			m.keys[idx] = k
			m.vals[idx] = v
			m.len++
			return
		}
		if ek == k {
			m.vals[idx] = v
			return
		}
		idx = (idx + 1) & m.mask
	}
}

func (m *int64Int32Map) Set(k int64, v int32) {
	if k == 0 {
		return
	}
	if len(m.keys) == 0 {
		m.grow(hashTableMinCap)
	} else if (m.len+1)*hashTableMaxLoadDen > len(m.keys)*hashTableMaxLoadNum {
		m.grow(len(m.keys) << 1)
	}
	m.insertNoGrow(k, v)
}

func (m *int64Int32Map) Get(k int64) (int32, bool) {
	if k == 0 || len(m.keys) == 0 {
		return 0, false
	}
	idx := splitMix64(uint64(k)) & m.mask
	for {
		ek := m.keys[idx]
		if ek == k {
			return m.vals[idx], true
		}
		if ek == 0 {
			return 0, false
		}
		idx = (idx + 1) & m.mask
	}
}

// Delete removes k using Knuth backward-shift deletion so probe chains stay
// dense without tombstones.
func (m *int64Int32Map) Delete(k int64) bool {
	if k == 0 || len(m.keys) == 0 {
		return false
	}
	idx := splitMix64(uint64(k)) & m.mask
	for {
		ek := m.keys[idx]
		if ek == 0 {
			return false
		}
		if ek == k {
			break
		}
		idx = (idx + 1) & m.mask
	}

	m.len--
	i := idx
	j := (i + 1) & m.mask
	for m.keys[j] != 0 {
		home := splitMix64(uint64(m.keys[j])) & m.mask
		if ((i - home) & m.mask) < ((j - home) & m.mask) {
			m.keys[i] = m.keys[j]
			m.vals[i] = m.vals[j]
			i = j
		}
		j = (j + 1) & m.mask
	}
	m.keys[i] = 0
	m.vals[i] = 0
	return true
}

// CloneWithExtra creates an independent copy with capacity for at least extra
// additional insertions without rehashing.
func (m *int64Int32Map) CloneWithExtra(extra int) int64Int32Map {
	need := m.len + extra
	if need <= 0 {
		return int64Int32Map{}
	}
	if len(m.keys) > 0 && need*hashTableMaxLoadDen <= len(m.keys)*hashTableMaxLoadNum {
		keys := make([]int64, len(m.keys))
		vals := make([]int32, len(m.vals))
		copy(keys, m.keys)
		copy(vals, m.vals)
		return int64Int32Map{
			keys: keys,
			vals: vals,
			mask: m.mask,
			len:  m.len,
		}
	}
	next := newInt64Int32Map(need)
	for i, k := range m.keys {
		if k != 0 {
			next.insertNoGrow(k, m.vals[i])
		}
	}
	return next
}

// -----------------------------------------------------------------------------
// int64EulerMap: pointer-free open-addressing hash table for Euler intervals
// -----------------------------------------------------------------------------

// int64EulerMap maps container itemID (> 0) to its half-open DFS Euler-Tour
// leaf interval [tin, tout) with zero GC pointers.
type int64EulerMap struct {
	keys []int64
	vals []eulerInterval
	mask uint64
	len  int
}

func newInt64EulerMap(expected int) int64EulerMap {
	c := tableCapFor(expected)
	if c == 0 {
		return int64EulerMap{}
	}
	return int64EulerMap{
		keys: make([]int64, c),
		vals: make([]eulerInterval, c),
		mask: uint64(c - 1),
	}
}

func (m *int64EulerMap) Len() int {
	return m.len
}

func (m *int64EulerMap) MemoryBytes() int64 {
	return int64(len(m.keys)) * (8 + int64(unsafe.Sizeof(eulerInterval{})))
}

func (m *int64EulerMap) grow(newCap int) {
	if newCap < hashTableMinCap {
		newCap = hashTableMinCap
	}
	next := int64EulerMap{
		keys: make([]int64, newCap),
		vals: make([]eulerInterval, newCap),
		mask: uint64(newCap - 1),
	}
	for i, k := range m.keys {
		if k != 0 {
			next.insertNoGrow(k, m.vals[i])
		}
	}
	*m = next
}

func (m *int64EulerMap) insertNoGrow(k int64, v eulerInterval) {
	idx := splitMix64(uint64(k)) & m.mask
	for {
		ek := m.keys[idx]
		if ek == 0 {
			m.keys[idx] = k
			m.vals[idx] = v
			m.len++
			return
		}
		if ek == k {
			m.vals[idx] = v
			return
		}
		idx = (idx + 1) & m.mask
	}
}

func (m *int64EulerMap) Set(k int64, v eulerInterval) {
	if k == 0 {
		return
	}
	if len(m.keys) == 0 {
		m.grow(hashTableMinCap)
	} else if (m.len+1)*hashTableMaxLoadDen > len(m.keys)*hashTableMaxLoadNum {
		m.grow(len(m.keys) << 1)
	}
	m.insertNoGrow(k, v)
}

func (m *int64EulerMap) Get(k int64) (eulerInterval, bool) {
	if k == 0 || len(m.keys) == 0 {
		return eulerInterval{}, false
	}
	idx := splitMix64(uint64(k)) & m.mask
	for {
		ek := m.keys[idx]
		if ek == k {
			return m.vals[idx], true
		}
		if ek == 0 {
			return eulerInterval{}, false
		}
		idx = (idx + 1) & m.mask
	}
}

// -----------------------------------------------------------------------------
// csrInt32Index: Compressed Sparse Row adjacency index (zero GC pointers)
// -----------------------------------------------------------------------------

// csrInt32Index stores parentID -> []int32 child lists in contiguous CSR arrays.
type csrInt32Index struct {
	parentMap int64Int32Map
	offsets   []uint32
	children  []int32
}

func buildCSRInt32Index(groups map[int64][]int32) csrInt32Index {
	if len(groups) == 0 {
		return csrInt32Index{}
	}
	parentIDs := make([]int64, 0, len(groups))
	totalChildren := 0
	for pid, list := range groups {
		if len(list) == 0 || pid == 0 {
			continue
		}
		parentIDs = append(parentIDs, pid)
		totalChildren += len(list)
	}
	if len(parentIDs) == 0 {
		return csrInt32Index{}
	}
	slices.Sort(parentIDs)

	pm := newInt64Int32Map(len(parentIDs))
	offsets := make([]uint32, len(parentIDs)+1)
	children := make([]int32, 0, totalChildren)
	for i, pid := range parentIDs {
		pm.Set(pid, int32(i))
		offsets[i] = uint32(len(children))
		children = append(children, groups[pid]...)
	}
	offsets[len(parentIDs)] = uint32(len(children))

	return csrInt32Index{
		parentMap: pm,
		offsets:   offsets,
		children:  children,
	}
}

func (c *csrInt32Index) Get(parentID int64) []int32 {
	g, ok := c.parentMap.Get(parentID)
	if !ok {
		return nil
	}
	start, end := c.offsets[g], c.offsets[g+1]
	return c.children[start:end:end]
}

func (c *csrInt32Index) Len() int {
	return c.parentMap.Len()
}

func (c *csrInt32Index) MemoryBytes() int64 {
	return c.parentMap.MemoryBytes() + int64(len(c.offsets))*4 + int64(len(c.children))*4
}

// -----------------------------------------------------------------------------
// stringArena: contiguous immutable string slab (O(1) GC root pointer)
// -----------------------------------------------------------------------------

// arenaSpan identifies an immutable substring [off, off+len) inside a stringArena.
type arenaSpan struct {
	off uint32
	len uint32
}

// stringArena packs all item text fields of an immutable baseShard into one
// contiguous backing string, eliminating millions of individual string pointers
// from GC scanning. Incremental writes go to shardDeltaOverlay instead of
// appending unbounded dead bytes to the base arena.
type stringArena struct {
	data string
}

func (a *stringArena) Get(sp arenaSpan) string {
	if sp.len == 0 {
		return ""
	}
	return a.data[sp.off : sp.off+sp.len]
}

func (a *stringArena) MemoryBytes() int64 {
	return int64(len(a.data))
}

type stringArenaBuilder struct {
	buf   strings.Builder
	dedup map[string]arenaSpan
}

func newStringArenaBuilder(capHint int, enableDedup bool) *stringArenaBuilder {
	b := &stringArenaBuilder{}
	if capHint > 0 {
		b.buf.Grow(capHint)
	}
	if enableDedup {
		b.dedup = make(map[string]arenaSpan, 256)
	}
	return b
}

func (b *stringArenaBuilder) Add(s string) arenaSpan {
	if len(s) == 0 {
		return arenaSpan{}
	}
	if b.dedup != nil && len(s) <= arenaMaxDedupLen {
		if sp, ok := b.dedup[s]; ok {
			return sp
		}
	}
	off := uint32(b.buf.Len())
	b.buf.WriteString(s)
	sp := arenaSpan{off: off, len: uint32(len(s))}
	if b.dedup != nil && len(s) <= arenaMaxDedupLen {
		b.dedup[s] = sp
	}
	return sp
}

func (b *stringArenaBuilder) Build() stringArena {
	return stringArena{data: b.buf.String()}
}

// -----------------------------------------------------------------------------
// ngramCSR: zero-GC-pointer Compressed Sparse Row inverted index
// -----------------------------------------------------------------------------

// ngramCSR stores sorted UTF-8 N-gram keys and their sorted item posting lists
// in flat byte/uint32/int32 arrays with first-byte prefix buckets.
type ngramCSR struct {
	keyData   []byte
	keyOff    []uint32
	postOff   []uint32
	postings  []int32
	firstByte [257]uint32
}

func buildNgramCSR(gramMap map[string][]int32) *ngramCSR {
	if len(gramMap) == 0 {
		return &ngramCSR{}
	}
	keys := make([]string, 0, len(gramMap))
	totalKeyBytes := 0
	totalPostings := 0
	for k, p := range gramMap {
		if len(k) == 0 || len(p) == 0 {
			continue
		}
		keys = append(keys, k)
		totalKeyBytes += len(k)
		totalPostings += len(p)
	}
	if len(keys) == 0 {
		return &ngramCSR{}
	}
	slices.Sort(keys)

	csr := &ngramCSR{
		keyData:  make([]byte, 0, totalKeyBytes),
		keyOff:   make([]uint32, len(keys)+1),
		postOff:  make([]uint32, len(keys)+1),
		postings: make([]int32, 0, totalPostings),
	}

	b := 0
	for i, k := range keys {
		fb := int(k[0])
		for b <= fb {
			csr.firstByte[b] = uint32(i)
			b++
		}
		csr.keyOff[i] = uint32(len(csr.keyData))
		csr.keyData = append(csr.keyData, k...)
		csr.postOff[i] = uint32(len(csr.postings))
		csr.postings = append(csr.postings, gramMap[k]...)
	}
	for b <= 256 {
		csr.firstByte[b] = uint32(len(keys))
		b++
	}
	csr.keyOff[len(keys)] = uint32(len(csr.keyData))
	csr.postOff[len(keys)] = uint32(len(csr.postings))
	return csr
}

// Lookup performs an O(log(bucket)) zero-allocation lookup returning a read-only
// sub-slice of sorted item indices matching gram.
func (c *ngramCSR) Lookup(gram string) []int32 {
	if c == nil || len(gram) == 0 || len(c.keyOff) <= 1 {
		return nil
	}
	fb := gram[0]
	lo := int(c.firstByte[fb])
	hi := int(c.firstByte[int(fb)+1])
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		kStart, kEnd := c.keyOff[mid], c.keyOff[mid+1]
		ks := unsafe.String(&c.keyData[kStart], kEnd-kStart)
		if ks < gram {
			lo = mid + 1
		} else if ks > gram {
			hi = mid
		} else {
			pStart, pEnd := c.postOff[mid], c.postOff[mid+1]
			return c.postings[pStart:pEnd:pEnd]
		}
	}
	return nil
}

// ForEachPrefixPosting binary-searches sorted N-gram keys starting with prefix
// and invokes fn for up to maxPostings posting entries (stopping early when fn
// returns false). Runs in O(log(bucket) + K) with zero heap allocations.
func (c *ngramCSR) ForEachPrefixPosting(prefix string, maxPostings int, fn func(pos int32) bool) {
	if c == nil || len(prefix) == 0 || len(c.keyOff) <= 1 || maxPostings <= 0 {
		return
	}
	fb := prefix[0]
	lo := int(c.firstByte[fb])
	hi := int(c.firstByte[int(fb)+1])
	if lo >= hi {
		return
	}

	// Lower bound: first key >= prefix within the first-byte bucket.
	l, r := lo, hi
	for l < r {
		mid := int(uint(l+r) >> 1)
		kStart, kEnd := c.keyOff[mid], c.keyOff[mid+1]
		ks := unsafe.String(&c.keyData[kStart], kEnd-kStart)
		if ks < prefix {
			l = mid + 1
		} else {
			r = mid
		}
	}

	visited := 0
	for idx := l; idx < hi && visited < maxPostings; idx++ {
		kStart, kEnd := c.keyOff[idx], c.keyOff[idx+1]
		ks := unsafe.String(&c.keyData[kStart], kEnd-kStart)
		if !strings.HasPrefix(ks, prefix) {
			break
		}
		pStart, pEnd := c.postOff[idx], c.postOff[idx+1]
		for p := pStart; p < pEnd && visited < maxPostings; p++ {
			visited++
			if !fn(c.postings[p]) {
				return
			}
		}
	}
}

func (c *ngramCSR) MemoryBytes() int64 {
	if c == nil {
		return 0
	}
	return int64(unsafe.Sizeof(*c)) +
		int64(len(c.keyData)) +
		int64(len(c.keyOff))*4 +
		int64(len(c.postOff))*4 +
		int64(len(c.postings))*4
}
