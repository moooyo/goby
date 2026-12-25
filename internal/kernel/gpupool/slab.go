package gpupool

import (
	"fmt"
	"os"
	"sync"
	"syscall"
)

const (
	defaultSlabInCap      = 1 << 20 // 1 MiB input region per slot
	defaultSlabOutCap     = 1 << 20 // 1 MiB output region per slot
	defaultSlabSlotStride = defaultSlabInCap + defaultSlabOutCap
	maxSlabSlots          = 16
)

// helperSlab manages a single long-lived shared memory mapping (`memfd` on
// Linux, unlinked temp file on other platforms) attached once per resident
// `goby-cpu-worker` during the Hello/Ready handshake. Each slot owns disjoint
// input and output byte ranges so concurrent stateless jobs (`resize_image`,
// `subset_font`, `probe`) execute with zero per-job os.Pipe() or SCM_RIGHTS
// overhead.
type helperSlab struct {
	file      *os.File
	data      []byte
	slotCount int
	inCap     int
	outCap    int
	stride    int

	mu       sync.Mutex
	usedMask uint64
	active   int
	closed   bool
	unmapped bool
}

type slabSlotLease struct {
	slab      *helperSlab
	idx       int
	inOffset  int
	inCap     int
	outOffset int
	outCap    int
	released  bool
}

func newHelperSlab(slotCount int) (*helperSlab, error) {
	if slotCount <= 0 {
		slotCount = 1
	}
	if slotCount > maxSlabSlots {
		slotCount = maxSlabSlots
	}
	totalBytes := slotCount * defaultSlabSlotStride

	f, err := createSlabOSFile()
	if err != nil {
		return nil, fmt.Errorf("gpupool: create slab file: %w", err)
	}
	if err := f.Truncate(int64(totalBytes)); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("gpupool: truncate slab to %d bytes: %w", totalBytes, err)
	}
	data, err := syscall.Mmap(
		int(f.Fd()),
		0,
		totalBytes,
		syscall.PROT_READ|syscall.PROT_WRITE,
		syscall.MAP_SHARED,
	)
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("gpupool: mmap slab (%d bytes): %w", totalBytes, err)
	}
	return &helperSlab{
		file:      f,
		data:      data,
		slotCount: slotCount,
		inCap:     defaultSlabInCap,
		outCap:    defaultSlabOutCap,
		stride:    defaultSlabSlotStride,
	}, nil
}

func createUnlinkedTempSlab() (*os.File, error) {
	f, err := os.CreateTemp("", "goby-cpu-slab-*")
	if err != nil {
		return nil, err
	}
	_ = os.Remove(f.Name())
	return f, nil
}

func (s *helperSlab) totalBytes() int {
	if s == nil {
		return 0
	}
	return len(s.data)
}

func (s *helperSlab) acquireSlot() (slabSlotLease, bool) {
	if s == nil {
		return slabSlotLease{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.unmapped {
		return slabSlotLease{}, false
	}
	for i := 0; i < s.slotCount; i++ {
		bit := uint64(1) << uint(i)
		if s.usedMask&bit == 0 {
			s.usedMask |= bit
			s.active++
			base := i * s.stride
			return slabSlotLease{
				slab:      s,
				idx:       i,
				inOffset:  base,
				inCap:     s.inCap,
				outOffset: base + s.inCap,
				outCap:    s.outCap,
			}, true
		}
	}
	return slabSlotLease{}, false
}

func (l *slabSlotLease) inSlice() []byte {
	if l == nil || l.slab == nil || l.released {
		return nil
	}
	return l.slab.data[l.inOffset : l.inOffset+l.inCap]
}

func (l *slabSlotLease) outSlice(n int) ([]byte, bool) {
	if l == nil || l.slab == nil || l.released || n < 0 || n > l.outCap {
		return nil, false
	}
	return l.slab.data[l.outOffset : l.outOffset+n], true
}

func (l *slabSlotLease) release() {
	l.releaseWithPoison(false)
}

// poison permanently retires this slot (leaving its bit set in usedMask) while
// decrementing active so munmap completes once the helper exits. Used when
// OpCancel times out on a retiring multiplexed helper so no sibling job can
// reuse this mmap slice while a stuck worker thread may still write to it.
func (l *slabSlotLease) poison() {
	l.releaseWithPoison(true)
}

func (l *slabSlotLease) releaseWithPoison(poison bool) {
	if l == nil || l.slab == nil || l.released {
		return
	}
	l.released = true
	s := l.slab
	s.mu.Lock()
	if !poison {
		s.usedMask &^= uint64(1) << uint(l.idx)
	}
	if s.active > 0 {
		s.active--
	}
	shouldUnmap := s.closed && s.active == 0 && !s.unmapped
	if shouldUnmap {
		s.unmapped = true
	}
	s.mu.Unlock()
	if shouldUnmap {
		s.disposeUnlocked()
	}
}

func (s *helperSlab) close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.closed = true
	shouldUnmap := s.active == 0 && !s.unmapped
	if shouldUnmap {
		s.unmapped = true
	}
	s.mu.Unlock()
	if shouldUnmap {
		s.disposeUnlocked()
	}
}

func (s *helperSlab) disposeUnlocked() {
	if s.data != nil {
		_ = syscall.Munmap(s.data)
		s.data = nil
	}
	if s.file != nil {
		_ = s.file.Close()
		s.file = nil
	}
}
