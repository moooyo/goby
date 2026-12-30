package ingest

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"hash"
	"io"
	"sync"
)

// FingerprintWindowBytes is the size of each sampled window (head, middle, tail)
// hashed by ComputeFingerprint. Total I/O per file is capped at 3 * 64 KiB = 192 KiB
// regardless of file size.
const FingerprintWindowBytes = 64 << 10 // 64 KiB

const fingerprintPrefix = "pf1:"

type fingerprintScratch struct {
	buf     [3 * FingerprintWindowBytes]byte
	sizeBuf [8]byte
	sum     [sha256.Size]byte
	h       hash.Hash
}

var fingerprintScratchPool = sync.Pool{
	New: func() any {
		return &fingerprintScratch{h: sha256.New()}
	},
}

// ComputeFingerprint computes a deterministic fast partial content fingerprint
// over size (8-byte big-endian) and up to three 64 KiB windows:
//   - Head:   [0, min(64 KiB, size))
//   - Middle: [size/2 - 32 KiB, size/2 + 32 KiB) when size > 128 KiB
//   - Tail:   [size - 64 KiB, size) when size > 64 KiB
//
// Files <= 192 KiB are read in a single ReadAt call and sliced in memory to
// avoid overlapping range requests while producing the exact same SHA-256 hash.
// The returned string has the format "pf1:<32 lowercase hex chars>" (36 bytes total).
func ComputeFingerprint(ra io.ReaderAt, size int64) (string, error) {
	fp, _, err := computeFingerprint(ra, size, false)
	return fp, err
}

// ComputeFingerprintWithHead computes the exact same partial content fingerprint
// as ComputeFingerprint and also returns a newly allocated copy of the already-read
// head window [0, min(64 KiB, size)) so Phase 2 probing can reuse it without
// re-reading from NAS/S3/WebDAV.
func ComputeFingerprintWithHead(ra io.ReaderAt, size int64) (string, []byte, error) {
	return computeFingerprint(ra, size, true)
}

func computeFingerprint(ra io.ReaderAt, size int64, captureHead bool) (string, []byte, error) {
	if size < 0 {
		return "", nil, errors.New("ingest: negative file size for fingerprint")
	}

	sc := fingerprintScratchPool.Get().(*fingerprintScratch)
	sc.h.Reset()
	defer fingerprintScratchPool.Put(sc)

	binary.BigEndian.PutUint64(sc.sizeBuf[:], uint64(size))
	_, _ = sc.h.Write(sc.sizeBuf[:])

	var headCopy []byte
	if size > 0 {
		if ra == nil {
			return "", nil, errors.New("ingest: nil ReaderAt for non-empty file")
		}

		if size <= 3*FingerprintWindowBytes {
			full := sc.buf[:size]
			n, err := ra.ReadAt(full, 0)
			if err != nil && !errors.Is(err, io.EOF) {
				return "", nil, err
			}
			if int64(n) < size {
				return "", nil, io.ErrUnexpectedEOF
			}

			// Head window: [0, min(64 KiB, size))
			winSize := min(size, int64(FingerprintWindowBytes))
			_, _ = sc.h.Write(full[:winSize])
			if captureHead && winSize > 0 {
				headCopy = make([]byte, winSize)
				copy(headCopy, full[:winSize])
			}

			// Middle window: [size/2 - 32 KiB, size/2 + 32 KiB) when size > 128 KiB
			if size > 2*FingerprintWindowBytes {
				midOff := size/2 - FingerprintWindowBytes/2
				_, _ = sc.h.Write(full[midOff : midOff+FingerprintWindowBytes])
			}

			// Tail window: [size - 64 KiB, size) when size > 64 KiB
			if size > FingerprintWindowBytes {
				tailOff := size - FingerprintWindowBytes
				_, _ = sc.h.Write(full[tailOff : tailOff+FingerprintWindowBytes])
			}
		} else {
			hintRandomAccessReader(ra)

			buf := sc.buf[:FingerprintWindowBytes]

			// Head window: [0, 64 KiB)
			if err := hashWindow(sc.h, ra, buf, 0); err != nil {
				return "", nil, err
			}
			if captureHead {
				headCopy = make([]byte, len(buf))
				copy(headCopy, buf)
			}

			// Middle window: [size/2 - 32 KiB, size/2 + 32 KiB)
			midOff := size/2 - FingerprintWindowBytes/2
			if err := hashWindow(sc.h, ra, buf, midOff); err != nil {
				return "", nil, err
			}

			// Tail window: [size - 64 KiB, size)
			tailOff := size - FingerprintWindowBytes
			if err := hashWindow(sc.h, ra, buf, tailOff); err != nil {
				return "", nil, err
			}
		}
	}

	sc.h.Sum(sc.sum[:0])
	var out [len(fingerprintPrefix) + 32]byte
	copy(out[:len(fingerprintPrefix)], fingerprintPrefix)
	hex.Encode(out[len(fingerprintPrefix):], sc.sum[:16])
	return string(out[:]), headCopy, nil
}

func hashWindow(dst io.Writer, ra io.ReaderAt, buf []byte, off int64) error {
	n, err := ra.ReadAt(buf, off)
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	if n < len(buf) {
		return io.ErrUnexpectedEOF
	}
	_, _ = dst.Write(buf[:n])
	return nil
}
