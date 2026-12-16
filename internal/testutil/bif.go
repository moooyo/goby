package testutil

import (
	"io"

	"github.com/moooyo/goby/internal/testutil/mediafmt"
)

// EncodeBIF writes a spec-compliant BIF v0 binary archive containing frames at
// fixed intervalMS millisecond intervals to w.
func EncodeBIF(w io.Writer, intervalMS uint32, frames [][]byte) error {
	return mediafmt.EncodeBIF(w, intervalMS, frames)
}
