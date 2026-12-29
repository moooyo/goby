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
	buf     [FingerprintWindowBytes]byte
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
// The returned string has the format "pf1:<32 lowercase hex chars>" (36 bytes total).
func ComputeFingerprint(ra io.ReaderAt, size int64) (string, error) {
	if size < 0 {
		return "", errors.New("ingest: negative file size for fingerprint")
	}

	sc := fingerprintScratchPool.Get().(*fingerprintScratch)
	sc.h.Reset()
	defer fingerprintScratchPool.Put(sc)

	binary.BigEndian.PutUint64(sc.sizeBuf[:], uint64(size))
	_, _ = sc.h.Write(sc.sizeBuf[:])

	if size > 0 {
		if ra == nil {
			return "", errors.New("ingest: nil ReaderAt for non-empty file")
		}
		if size > 2*FingerprintWindowBytes {
			hintRandomAccessReader(ra)
		}

		winSize := min(size, int64(FingerprintWindowBytes))
		buf := sc.buf[:winSize]

		// Head window: [0, min(64 KiB, size))
		if err := hashWindow(sc.h, ra, buf, 0); err != nil {
			return "", err
		}

		// Middle window: [size/2 - 32 KiB, size/2 + 32 KiB) when size > 128 KiB
		if size > 2*FingerprintWindowBytes {
			midOff := size/2 - FingerprintWindowBytes/2
			if err := hashWindow(sc.h, ra, buf, midOff); err != nil {
				return "", err
			}
		}

		// Tail window: [size - 64 KiB, size) when size > 64 KiB
		if size > FingerprintWindowBytes {
			tailOff := size - FingerprintWindowBytes
			if err := hashWindow(sc.h, ra, buf, tailOff); err != nil {
				return "", err
			}
		}
	}

	sc.h.Sum(sc.sum[:0])
	var out [len(fingerprintPrefix) + 32]byte
	copy(out[:len(fingerprintPrefix)], fingerprintPrefix)
	hex.Encode(out[len(fingerprintPrefix):], sc.sum[:16])
	return string(out[:]), nil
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
