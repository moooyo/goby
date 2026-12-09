package ingest

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
)

// FingerprintWindowBytes is the size of each sampled window (head, middle, tail)
// hashed by ComputeFingerprint. Total I/O per file is capped at 3 * 64 KiB = 192 KiB
// regardless of file size.
const FingerprintWindowBytes = 64 << 10 // 64 KiB

const fingerprintPrefix = "pf1:"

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

	h := sha256.New()
	var sizeBuf [8]byte
	binary.BigEndian.PutUint64(sizeBuf[:], uint64(size))
	_, _ = h.Write(sizeBuf[:])

	if size > 0 {
		if ra == nil {
			return "", errors.New("ingest: nil ReaderAt for non-empty file")
		}

		winSize := min(size, int64(FingerprintWindowBytes))
		buf := make([]byte, winSize)

		// Head window: [0, min(64 KiB, size))
		if err := hashWindow(h, ra, buf[:winSize], 0); err != nil {
			return "", err
		}

		// Middle window: [size/2 - 32 KiB, size/2 + 32 KiB) when size > 128 KiB
		if size > 2*FingerprintWindowBytes {
			midOff := size/2 - FingerprintWindowBytes/2
			if err := hashWindow(h, ra, buf, midOff); err != nil {
				return "", err
			}
		}

		// Tail window: [size - 64 KiB, size) when size > 64 KiB
		if size > FingerprintWindowBytes {
			tailOff := size - FingerprintWindowBytes
			if err := hashWindow(h, ra, buf, tailOff); err != nil {
				return "", err
			}
		}
	}

	var sum [sha256.Size]byte
	h.Sum(sum[:0])
	return fingerprintPrefix + hex.EncodeToString(sum[:16]), nil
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
