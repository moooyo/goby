package httpcore

import (
	"crypto/rand"
	"encoding/hex"
	"sync"
)

type requestIDBuffer struct {
	buf [4096]byte
	off int
}

var requestIDPool = sync.Pool{
	New: func() any {
		return &requestIDBuffer{off: 4096}
	},
}

// NextRequestID returns a CSPRNG 128-bit lowercase hexadecimal request ID
// drawn from a pooled entropy buffer.
func NextRequestID() string {
	b := requestIDPool.Get().(*requestIDBuffer)
	if b.off+16 > len(b.buf) {
		_, _ = rand.Read(b.buf[:])
		b.off = 0
	}
	var dst [32]byte
	hex.Encode(dst[:], b.buf[b.off:b.off+16])
	b.off += 16
	requestIDPool.Put(b)
	return string(dst[:])
}
