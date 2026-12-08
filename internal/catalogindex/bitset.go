package catalogindex

import (
	"math/bits"
	"slices"
)

// docBitset is a compact bit vector over dense uint32 document IDs.
// Its zero value represents an empty set and is ready to use.
type docBitset struct {
	words []uint64
}

func newDocBitset(numDocs int) docBitset {
	if numDocs <= 0 {
		return docBitset{}
	}
	return docBitset{
		words: make([]uint64, (numDocs+63)/64),
	}
}

// Set marks doc as present in the bitset, growing storage on demand.
func (b *docBitset) Set(doc uint32) {
	wordIdx := int(doc >> 6)
	if wordIdx >= len(b.words) {
		next := make([]uint64, wordIdx+1)
		copy(next, b.words)
		b.words = next
	}
	b.words[wordIdx] |= uint64(1) << (doc & 63)
}

// Clear removes doc from the bitset if present.
func (b *docBitset) Clear(doc uint32) {
	wordIdx := int(doc >> 6)
	if wordIdx >= len(b.words) {
		return
	}
	b.words[wordIdx] &^= uint64(1) << (doc & 63)
}

// Has reports whether doc is set in the bitset.
func (b *docBitset) Has(doc uint32) bool {
	if b == nil {
		return false
	}
	wordIdx := int(doc >> 6)
	if wordIdx >= len(b.words) {
		return false
	}
	return (b.words[wordIdx] & (uint64(1) << (doc & 63))) != 0
}

// Count returns the total number of set bits.
func (b *docBitset) Count() int {
	if b == nil {
		return 0
	}
	total := 0
	for _, w := range b.words {
		total += bits.OnesCount64(w)
	}
	return total
}

// Clone returns an independent copy of the bitset.
func (b *docBitset) Clone() docBitset {
	if b == nil || len(b.words) == 0 {
		return docBitset{}
	}
	return docBitset{
		words: slices.Clone(b.words),
	}
}

// ForEachSet invokes fn for every set document ID in ascending order until all
// set bits are visited or fn returns false.
func (b *docBitset) ForEachSet(fn func(doc uint32) bool) {
	if b == nil || fn == nil {
		return
	}
	for wi, word := range b.words {
		base := uint32(wi) << 6
		for word != 0 {
			tz := uint32(bits.TrailingZeros64(word))
			if !fn(base + tz) {
				return
			}
			word &= word - 1
		}
	}
}
