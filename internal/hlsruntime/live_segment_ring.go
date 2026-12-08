package hlsruntime

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"sync"

	"github.com/moooyo/goby/internal/fmp4"
	"github.com/moooyo/goby/internal/transcode"
)

const (
	// DefaultLiveSegmentRingMaxSegments bounds how many CMAF segments are
	// retained simultaneously in a LiveSegmentRing.
	DefaultLiveSegmentRingMaxSegments = 16

	// DefaultLiveSegmentRingMaxBytes bounds the total payload byte budget of
	// retained media segments in a LiveSegmentRing.
	DefaultLiveSegmentRingMaxBytes = int64(64 << 20) // 64 MiB
)

var (
	// ErrSegmentEvicted is returned by WaitSegment when the requested sequence
	// number is older than the oldest segment currently retained in the ring.
	ErrSegmentEvicted = errors.New("hlsruntime: live segment evicted")

	// ErrLiveRingFinished is returned when attempting to publish to a finished ring.
	ErrLiveRingFinished = errors.New("hlsruntime: live segment ring finished")

	// ErrLiveSegmentTooLarge is returned when a single segment exceeds MaxBytes.
	ErrLiveSegmentTooLarge = errors.New("hlsruntime: live segment exceeds ring byte capacity")
)

// Compile-time check that *LiveSegmentRing directly satisfies transcode.PipeFMP4Sink.
var _ transcode.PipeFMP4Sink = (*LiveSegmentRing)(nil)

// LiveSegmentRingOptions configures capacity limits for LiveSegmentRing.
// Non-positive limits fall back to package defaults.
type LiveSegmentRingOptions struct {
	MaxSegments   int
	MaxBytes      int64
	StartSequence uint64
}

// LiveSegment holds one immutable CMAF media segment stored in a LiveSegmentRing.
// Callers must treat Data as read-only once published or retrieved.
type LiveSegment struct {
	Sequence        uint64
	DurationSeconds float64
	DurationTicks   uint64
	Timescale       uint32
	BaseDecodeTime  uint64
	Keyframe        bool
	Data            []byte
}

// LiveSegmentMeta describes a retained segment without copying its payload bytes.
type LiveSegmentMeta struct {
	Sequence        uint64
	DurationSeconds float64
	DurationTicks   uint64
	Timescale       uint32
	BaseDecodeTime  uint64
	Keyframe        bool
	SizeBytes       int
}

// LiveRingSnapshot is a point-in-time view of a LiveSegmentRing.
type LiveRingSnapshot struct {
	InitReady     bool
	InitBytes     int
	MediaSequence uint64
	NextSequence  uint64
	Segments      []LiveSegmentMeta
	Ended         bool
	Err           error
	BytesUsed     int64
}

// LiveSegmentRing is a concurrency-safe, bounded in-memory ring buffer for
// live-produced CMAF transcode segments. Readers block without polling using a
// mutex-guarded broadcast channel swap.
type LiveSegmentRing struct {
	mu          sync.Mutex
	maxSegments int
	maxBytes    int64

	init      []byte
	initReady bool

	buf       []LiveSegment
	head      int
	count     int
	nextSeq   uint64
	bytesUsed int64

	ended  bool
	err    error
	notify chan struct{}
}

// NewLiveSegmentRing creates an empty bounded LiveSegmentRing.
func NewLiveSegmentRing(opts ...LiveSegmentRingOptions) *LiveSegmentRing {
	var cfg LiveSegmentRingOptions
	if len(opts) > 0 {
		cfg = opts[0]
	}
	if cfg.MaxSegments <= 0 {
		cfg.MaxSegments = DefaultLiveSegmentRingMaxSegments
	}
	if cfg.MaxBytes <= 0 {
		cfg.MaxBytes = DefaultLiveSegmentRingMaxBytes
	}
	return &LiveSegmentRing{
		maxSegments: cfg.MaxSegments,
		maxBytes:    cfg.MaxBytes,
		buf:         make([]LiveSegment, cfg.MaxSegments),
		nextSeq:     cfg.StartSequence,
		notify:      make(chan struct{}),
	}
}

func (r *LiveSegmentRing) broadcastLocked() {
	close(r.notify)
	r.notify = make(chan struct{})
}

// PublishInit stores the fMP4 initialization segment (ftyp+moov) and wakes all
// readers blocked in WaitInit.
func (r *LiveSegmentRing) PublishInit(data []byte) error {
	if r == nil {
		return errors.New("hlsruntime: nil live segment ring")
	}
	if len(data) == 0 {
		return errors.New("hlsruntime: empty init segment")
	}
	cloned := bytes.Clone(data)

	r.mu.Lock()
	if r.ended {
		r.mu.Unlock()
		return ErrLiveRingFinished
	}
	r.init = cloned
	r.initReady = true
	r.broadcastLocked()
	r.mu.Unlock()
	return nil
}

// PublishSegment appends a media segment with the next sequential media sequence
// index, evicting the oldest retained segments as needed to enforce MaxSegments
// and MaxBytes, and wakes all waiting readers.
func (r *LiveSegmentRing) PublishSegment(seg LiveSegment) error {
	if r == nil {
		return errors.New("hlsruntime: nil live segment ring")
	}
	if len(seg.Data) == 0 {
		return errors.New("hlsruntime: empty live segment")
	}
	segBytes := int64(len(seg.Data))

	r.mu.Lock()
	if r.ended {
		r.mu.Unlock()
		return ErrLiveRingFinished
	}
	if segBytes > r.maxBytes {
		r.mu.Unlock()
		return ErrLiveSegmentTooLarge
	}

	seg.Sequence = r.nextSeq
	r.nextSeq++

	for r.count == r.maxSegments || (r.count > 0 && r.bytesUsed+segBytes > r.maxBytes) {
		evicted := r.buf[r.head]
		r.bytesUsed -= int64(len(evicted.Data))
		r.buf[r.head] = LiveSegment{} // release slice reference for GC
		r.head = (r.head + 1) % r.maxSegments
		r.count--
	}

	tail := (r.head + r.count) % r.maxSegments
	r.buf[tail] = seg
	r.count++
	r.bytesUsed += segBytes
	r.broadcastLocked()
	r.mu.Unlock()
	return nil
}

// PublishFragment converts an fmp4.StreamFragment into a LiveSegment and publishes
// it to the ring. This satisfies transcode.PipeFMP4Sink directly.
func (r *LiveSegmentRing) PublishFragment(frag fmp4.StreamFragment) error {
	return r.PublishSegment(LiveSegment{
		DurationSeconds: frag.DurationSeconds,
		DurationTicks:   frag.DurationTicks,
		Timescale:       frag.Timescale,
		BaseDecodeTime:  frag.BaseDecodeTime,
		Keyframe:        frag.Keyframe,
		Data:            frag.Bytes,
	})
}

// Finish marks the stream as ended cleanly (err == nil) or failed (err != nil)
// and wakes all waiting readers. Subsequent Finish calls are no-ops.
func (r *LiveSegmentRing) Finish(err error) {
	if r == nil {
		return
	}
	r.mu.Lock()
	if r.ended {
		r.mu.Unlock()
		return
	}
	r.ended = true
	r.err = err
	r.broadcastLocked()
	r.mu.Unlock()
}

// WaitInit returns the initialization segment immediately if already published,
// otherwise blocks without polling until published, finished, or ctx.Done().
// Callers must treat the returned slice as read-only.
func (r *LiveSegmentRing) WaitInit(ctx context.Context) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r == nil {
		return nil, errors.New("hlsruntime: nil live segment ring")
	}

	for {
		r.mu.Lock()
		if r.initReady {
			data := r.init
			r.mu.Unlock()
			return data, nil
		}
		if r.ended {
			err := r.err
			r.mu.Unlock()
			if err != nil {
				return nil, err
			}
			return nil, io.EOF
		}
		ch := r.notify
		r.mu.Unlock()

		select {
		case <-ch:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// WaitSegment returns segment seq immediately if retained in the ring, returns
// ErrSegmentEvicted if seq is older than the oldest retained segment, or blocks
// without polling while seq >= nextSeq until published, finished, or ctx.Done().
func (r *LiveSegmentRing) WaitSegment(ctx context.Context, seq uint64) (LiveSegment, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return LiveSegment{}, err
	}
	if r == nil {
		return LiveSegment{}, errors.New("hlsruntime: nil live segment ring")
	}

	for {
		r.mu.Lock()
		oldestSeq := r.nextSeq - uint64(r.count)
		if seq < oldestSeq {
			r.mu.Unlock()
			return LiveSegment{}, ErrSegmentEvicted
		}
		if seq < r.nextSeq {
			idx := (r.head + int(seq-oldestSeq)) % r.maxSegments
			seg := r.buf[idx]
			r.mu.Unlock()
			return seg, nil
		}
		if r.ended {
			err := r.err
			r.mu.Unlock()
			if err != nil {
				return LiveSegment{}, err
			}
			return LiveSegment{}, io.EOF
		}
		ch := r.notify
		r.mu.Unlock()

		select {
		case <-ch:
		case <-ctx.Done():
			return LiveSegment{}, ctx.Err()
		}
	}
}

// Snapshot returns a point-in-time copy of ring state and segment metadata.
func (r *LiveSegmentRing) Snapshot() LiveRingSnapshot {
	if r == nil {
		return LiveRingSnapshot{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	oldestSeq := r.nextSeq - uint64(r.count)
	segs := make([]LiveSegmentMeta, r.count)
	for i := 0; i < r.count; i++ {
		seg := r.buf[(r.head+i)%r.maxSegments]
		segs[i] = LiveSegmentMeta{
			Sequence:        seg.Sequence,
			DurationSeconds: seg.DurationSeconds,
			DurationTicks:   seg.DurationTicks,
			Timescale:       seg.Timescale,
			BaseDecodeTime:  seg.BaseDecodeTime,
			Keyframe:        seg.Keyframe,
			SizeBytes:       len(seg.Data),
		}
	}
	return LiveRingSnapshot{
		InitReady:     r.initReady,
		InitBytes:     len(r.init),
		MediaSequence: oldestSeq,
		NextSequence:  r.nextSeq,
		Segments:      segs,
		Ended:         r.ended,
		Err:           r.err,
		BytesUsed:     r.bytesUsed,
	}
}

// RenderMediaPlaylist renders an RFC 8216 HLS v7 fMP4 media playlist reflecting
// the current ring snapshot, including #EXT-X-ENDLIST when ended cleanly.
func (r *LiveSegmentRing) RenderMediaPlaylist(initURI string, segmentURIFn func(seq uint64) string) string {
	snap := r.Snapshot()

	maxDur := 0.0
	for _, seg := range snap.Segments {
		if !math.IsNaN(seg.DurationSeconds) && !math.IsInf(seg.DurationSeconds, 0) && seg.DurationSeconds > maxDur {
			maxDur = seg.DurationSeconds
		}
	}
	targetDur := int(math.Ceil(maxDur))
	if targetDur < 1 {
		targetDur = 1
	}

	var b strings.Builder
	b.Grow(256 + len(snap.Segments)*48)
	b.WriteString("#EXTM3U\n")
	b.WriteString("#EXT-X-VERSION:7\n")
	b.WriteString("#EXT-X-TARGETDURATION:")
	b.WriteString(strconv.Itoa(targetDur))
	b.WriteByte('\n')
	b.WriteString("#EXT-X-MEDIA-SEQUENCE:")
	b.WriteString(strconv.FormatUint(snap.MediaSequence, 10))
	b.WriteByte('\n')
	if initURI != "" {
		b.WriteString("#EXT-X-MAP:URI=")
		b.WriteString(strconv.Quote(initURI))
		b.WriteByte('\n')
	}
	for _, seg := range snap.Segments {
		dur := seg.DurationSeconds
		if math.IsNaN(dur) || math.IsInf(dur, 0) || dur < 0 {
			dur = 0
		}
		b.WriteString("#EXTINF:")
		b.WriteString(strconv.FormatFloat(dur, 'f', 6, 64))
		b.WriteString(",\n")
		if segmentURIFn != nil {
			b.WriteString(segmentURIFn(seg.Sequence))
		} else {
			b.WriteString(fmt.Sprintf("segment-%06d.m4s", seg.Sequence))
		}
		b.WriteByte('\n')
	}
	if snap.Ended && snap.Err == nil {
		b.WriteString("#EXT-X-ENDLIST\n")
	}
	return b.String()
}
