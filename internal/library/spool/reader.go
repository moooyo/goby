package spool

import "io"

const (
	ReadBlockEntries    = 8
	ReadCacheBlocks     = 16
	ReadBlockBytes      = ReadBlockEntries * EntrySize
	ReadCacheMinEntries = 16
	ReadCacheMaxEntries = 1024
)

// EntryCacheEligible reports whether a directory of count entries benefits from
// bounded block-cached binary-search lookups.
func EntryCacheEligible(count int) bool {
	return count > ReadCacheMinEntries && count <= ReadCacheMaxEntries
}

type entryReadBlock struct {
	data    [ReadBlockBytes]byte
	decoded [ReadBlockEntries]Entry
	valid   [ReadBlockEntries]bool
	start   int
	count   int
	used    uint64
}

// EntryBlockReader retains at most 44 KiB of raw record blocks for one
// verification pass. Reusing the upper binary-search blocks reduces small reads
// without retaining a directory name map. Checksums and source facts are decoded
// on every first entry access. This reader is never shared across verification
// passes, directories, or absence witnesses.
type EntryBlockReader struct {
	Source io.ReaderAt
	Offset int64
	Count  int
	clock  uint64
	blocks [ReadCacheBlocks]entryReadBlock
}

// Entry fetches and decodes entry index, populating or reusing a cached block.
func (reader *EntryBlockReader) Entry(index int) (Entry, error) {
	if index < 0 || index >= reader.Count {
		return Entry{}, ErrUnavailable
	}
	start := index / ReadBlockEntries * ReadBlockEntries
	oldest := &reader.blocks[0]
	reader.clock++
	for slot := range reader.blocks {
		block := &reader.blocks[slot]
		if block.count != 0 && block.start == start {
			block.used = reader.clock
			return block.entry(index)
		}
		if block.used < oldest.used {
			oldest = block
		}
	}
	if err := oldest.read(reader.Source, reader.Offset, start, reader.Count); err != nil {
		return Entry{}, err
	}
	oldest.used = reader.clock
	return oldest.entry(index)
}

func (block *entryReadBlock) read(source io.ReaderAt, offset int64, start, count int) error {
	// A failed refill cannot publish a partially read block or preserve a stale
	// accepted range in this slot.
	block.count, block.used = 0, 0
	block.valid = [ReadBlockEntries]bool{}
	length := min(ReadBlockEntries, count-start) * EntrySize
	n, err := source.ReadAt(block.data[:length], offset+int64(start)*EntrySize)
	if err != nil {
		return err
	}
	if n != length {
		return io.ErrUnexpectedEOF
	}
	block.start, block.count = start, length/EntrySize
	return nil
}

func (block *entryReadBlock) entry(index int) (Entry, error) {
	slot := index - block.start
	if block.valid[slot] {
		return block.decoded[slot], nil
	}
	start := slot * EntrySize
	entry, err := DecodeEntry(block.data[start : start+EntrySize])
	if err != nil {
		return Entry{}, err
	}
	block.decoded[slot], block.valid[slot] = entry, true
	return entry, nil
}
