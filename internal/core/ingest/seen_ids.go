package ingest

const (
	seenIDChunkBits  = 16
	seenIDChunkWords = 1 << (seenIDChunkBits - 6) // 1024 uint64 words = 8 KiB = 65,536 IDs per chunk
	seenIDWordMask   = seenIDChunkWords - 1
)

// seenIDSet is a compact, sparse chunked bitmap for tracking positive asset IDs
// observed during a library scan. Each 8 KiB chunk covers 65,536 IDs, so
// 10,000,000 dense asset IDs require ~1.25 MiB of RAM with O(1) Add and Has.
type seenIDSet struct {
	chunks map[uint64]*[seenIDChunkWords]uint64
	count  int
}

func (s *seenIDSet) Add(id int64) {
	if s == nil || id <= 0 {
		return
	}
	uid := uint64(id)
	chunkIdx := uid >> seenIDChunkBits
	if s.chunks == nil {
		s.chunks = make(map[uint64]*[seenIDChunkWords]uint64, 4)
	}
	chunk := s.chunks[chunkIdx]
	if chunk == nil {
		chunk = new([seenIDChunkWords]uint64)
		s.chunks[chunkIdx] = chunk
	}
	wordIdx := (uid >> 6) & seenIDWordMask
	bit := uint64(1) << (uid & 63)
	if chunk[wordIdx]&bit == 0 {
		chunk[wordIdx] |= bit
		s.count++
	}
}

func (s *seenIDSet) Has(id int64) bool {
	if s == nil || id <= 0 || s.chunks == nil {
		return false
	}
	uid := uint64(id)
	chunk := s.chunks[uid>>seenIDChunkBits]
	if chunk == nil {
		return false
	}
	return (chunk[(uid>>6)&seenIDWordMask] & (uint64(1) << (uid & 63))) != 0
}

func (s *seenIDSet) Len() int {
	if s == nil {
		return 0
	}
	return s.count
}
