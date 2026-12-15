package cmaf

import "io"

// Low-level container parsing helpers exported for internal/kernel/cmaf/indexer.

func ReadFullAt(r io.ReaderAt, buf []byte, off int64) (int, error) {
	return readFullAt(r, buf, off)
}

func ParseESDSFullBox(payload []byte) (asc []byte, objectType byte, ok bool) {
	return parseESDSFullBox(payload)
}

func ParseFLACMetadata(in []byte) (sampleRate uint32, channels uint16, bitDepth uint16, ok bool) {
	return parseFLACMetadata(in)
}

func NormalizeISO639Lang(lang string) string {
	return normalizeISO639Lang(lang)
}

func ReadEBMLHeader(data []byte, pos int) (id uint32, size int64, hdrLen int, unknown bool, ok bool) {
	return readEBMLHeader(data, pos)
}

func ReadEBMLHeaderAt(r io.ReaderAt, limit int64, window []byte, offset int64) (id uint32, size int64, hdrLen int, unknown bool, ok bool) {
	return readEBMLHeaderAt(r, limit, window, offset)
}

func WalkEBML(data []byte, fn func(id uint32, payload []byte) bool) bool {
	return walkEBML(data, fn)
}

func EBMLUint(data []byte) (uint64, bool) {
	return ebmlUint(data)
}

func MKVTimeToMS(mkvTime int64, timestampScale uint64) int64 {
	return mkvTimeToMS(mkvTime, timestampScale)
}

func ComputeMKVGOPReorder(pts []int64, rawDTSDst []int64) (maxReorder int, maxShift int64) {
	return computeMKVGOPReorder(pts, rawDTSDst)
}

func WalkMKVClusterSpan(
	r io.ReaderAt,
	spanStart, spanEnd, segEndOffset int64,
	onClusterTS func(clusterTS int64) (stop bool),
	onBlock func(blk MKVDecodedBlock, clusterTS int64, blockDur uint64, clusterOffset int64) (stop bool),
) (bool, error) {
	return walkMKVClusterSpan(r, spanStart, spanEnd, segEndOffset, onClusterTS, onBlock)
}
