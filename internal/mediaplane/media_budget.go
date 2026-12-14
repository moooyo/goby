package mediaplane

import "sync/atomic"

const (
	// DefaultMediaInFlightMaxBytes bounds concurrent transient media assembly
	// and streaming cache-fill buffers across active remux requests (64 MiB).
	DefaultMediaInFlightMaxBytes int64 = 64 << 20
)

// mediaMemoryBudget tracks concurrent in-flight transient media bytes with
// lock-free admission and high-water pressure reporting.
type mediaMemoryBudget struct {
	maxBytes      int64
	pressureBytes int64
	used          atomic.Int64
}

func newMediaMemoryBudget(maxBytes int64) *mediaMemoryBudget {
	if maxBytes <= 0 {
		maxBytes = DefaultMediaInFlightMaxBytes
	}
	pressure := max(int64(1), (maxBytes*3)/4)
	return &mediaMemoryBudget{
		maxBytes:      maxBytes,
		pressureBytes: pressure,
	}
}

func (b *mediaMemoryBudget) tryReserve(n int64) bool {
	if b == nil || n <= 0 {
		return true
	}
	for {
		cur := b.used.Load()
		if cur+n > b.maxBytes {
			return false
		}
		if b.used.CompareAndSwap(cur, cur+n) {
			return true
		}
	}
}

func (b *mediaMemoryBudget) release(n int64) {
	if b == nil || n <= 0 {
		return
	}
	for {
		cur := b.used.Load()
		next := cur - n
		if next < 0 {
			next = 0
		}
		if b.used.CompareAndSwap(cur, next) {
			return
		}
	}
}

func (b *mediaMemoryBudget) usedBytes() int64 {
	if b == nil {
		return 0
	}
	return b.used.Load()
}

func (b *mediaMemoryBudget) underPressure() bool {
	if b == nil {
		return false
	}
	return b.used.Load() >= b.pressureBytes
}
