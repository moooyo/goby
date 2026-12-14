package main

import (
	"crypto/sha256"
	"encoding/json"
	"sync"
	"time"

	"github.com/moooyo/goby/internal/kernel/workerwire"
)

// Only short, completed range-source windows can cross node boundaries. The
// sender must supply a durable dataset namespace; streamed inputs are never
// interchangeable. Exclude transport and session fields, not encode settings.
func windowIdentity(job workerwire.WindowJobHeader) ([32]byte, bool) {
	if job.DatasetGeneration == "" || job.StreamKey == "" || job.AssetID <= 0 || job.MediaRevision <= 0 ||
		job.InputMode != inputModeRangeURL || job.BurnSubtitleInBody || job.WindowSegments <= 0 {
		return [32]byte{}, false
	}
	job.JobID, job.SessionID, job.SourceRangeURL = "", 0, ""
	if job.WindowSpec != nil {
		spec := *job.WindowSpec
		spec.Input = ""
		job.WindowSpec = &spec
	}
	if job.AudioSpec != nil {
		spec := *job.AudioSpec
		spec.Input = ""
		job.AudioSpec = &spec
	}
	raw, err := json.Marshal(job)
	return sha256.Sum256(raw), err == nil
}

// Direct-mapped, 32 MiB total including partial writes. Contended buckets
// bypass capture rather than queuing an encoder behind a slow reader.
const windowCaptureLimit = 8 << 20

type windowBucket struct {
	mu       sync.RWMutex
	key      [32]byte
	expires  time.Time
	data     []byte
	overflow bool
}

func (b *windowBucket) begin(key [32]byte, now time.Time) (hit []byte, filling bool, release func()) {
	if b.mu.TryRLock() {
		if b.key == key && now.Before(b.expires) {
			return b.data, false, b.mu.RUnlock
		}
		b.mu.RUnlock()
	}
	if !b.mu.TryLock() {
		return nil, false, nil
	}
	b.key, b.expires, b.overflow = key, time.Time{}, false
	b.data = b.data[:0]
	return nil, true, b.mu.Unlock
}

// Write is the optional second sink, after a successful downstream write.
func (b *windowBucket) Write(p []byte) (int, error) {
	if len(p) > windowCaptureLimit-len(b.data) {
		b.overflow = true
	}
	if !b.overflow {
		if b.data == nil {
			b.data = make([]byte, 0, windowCaptureLimit)
		}
		b.data = append(b.data, p...)
	}
	return len(p), nil
}
