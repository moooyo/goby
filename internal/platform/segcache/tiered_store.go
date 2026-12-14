package segcache

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/moooyo/goby/internal/kernel/singleflight"
	"github.com/moooyo/goby/internal/platform/s3client"
)

const (
	defaultS3UploadQueueSize = 128
	maxUploadBytes           = 128 << 20
	defaultL2ReadTimeout     = 2 * time.Second
	defaultS3UploadWorkers   = 4
	defaultS3UploadTimeout   = 30 * time.Second
	deletePrefixBatchSize    = 500
	maxDeletedPrefixEntries  = 1024
	deletedPrefixRetention   = defaultPrefixDeleteRetention
)

var _ Store = (*TieredStore)(nil)

type tieredUploadTask struct {
	key    SegmentKey
	keyStr string
	prefix prefixKey
	gen    uint64
	data   []byte
}

type pendingUploadState struct {
	activeGen   uint64
	activeSize  int
	replacement *tieredUploadTask
}

// TieredStore combines a fast local L1 Store (RingStore) with a shared S3/MinIO
// L2 object store so homogeneous cluster nodes reuse immutable CMAF segments
// without duplicate transcoding. L2 write-through uploads run asynchronously on
// a bounded worker pool so S3 latency never stalls hot segment delivery.
type TieredStore struct {
	l1     Store
	s3     *s3client.Client
	prefix string

	closeCtx    context.Context
	closeCancel context.CancelFunc

	uploadCh        chan tieredUploadTask
	latestDeleteGen atomic.Uint64
	pendingMu       sync.Mutex
	gen             uint64
	deletedPrefixes prefixDeleteTracker
	pending         map[string]*pendingUploadState
	uploadPending   int64
	uploadBytes     int
	reads           *singleflight.Group[flightKey, []byte]
	uploadIdleCh    chan struct{}
	closed          atomic.Bool
	closeOnce       sync.Once
	workerWG        sync.WaitGroup

	l2Hits   atomic.Int64
	l2Writes atomic.Int64
}

// NewTieredStore creates a tiered segment store backed by l1 (local RingStore)
// and s3 (shared S3/MinIO). When l1 is nil, a default 256 MiB RingStore is created.
func NewTieredStore(l1 Store, s3 *s3client.Client, prefix string) (*TieredStore, error) {
	if s3 == nil {
		return nil, errors.New("segcache: s3 client is required")
	}
	if l1 == nil {
		var err error
		l1, err = NewRingStore(256<<20, "")
		if err != nil {
			return nil, err
		}
	}
	idleCh := make(chan struct{})
	close(idleCh)
	closeCtx, closeCancel := context.WithCancel(context.Background())
	st := &TieredStore{
		l1:              l1,
		reads:           singleflight.New[flightKey, []byte](defaultL2ReadTimeout),
		s3:              s3,
		prefix:          strings.Trim(strings.TrimSpace(prefix), "/"),
		closeCtx:        closeCtx,
		closeCancel:     closeCancel,
		uploadCh:        make(chan tieredUploadTask, defaultS3UploadQueueSize),
		deletedPrefixes: newPrefixDeleteTracker(maxDeletedPrefixEntries, deletedPrefixRetention),
		pending:         make(map[string]*pendingUploadState, defaultS3UploadQueueSize),
		uploadIdleCh:    idleCh,
	}
	for i := 0; i < defaultS3UploadWorkers; i++ {
		st.workerWG.Add(1)
		go st.runUploadWorker()
	}
	return st, nil
}

// LocalStore strips remote I/O from repeated scheduling checks. Demand reads
// remain on the outer Store, and writes still go through both layers.
func LocalStore(store Store) Store {
	if t, ok := store.(*TieredStore); ok {
		return t.l1
	}
	return store
}

// Resident never turns an overlap probe into a remote or spill read.
func Resident(store Store, key SegmentKey) bool {
	if r, ok := LocalStore(store).(interface{ Resident(SegmentKey) bool }); ok {
		return r.Resident(key)
	}
	return false
}

// Get checks local L1 first. On L1 miss, it fetches from L2 S3, backfills L1
// on hit (unless concurrently invalidated by DeletePrefix), and maps
// s3client.ErrNotFound to ErrNotFound.
func (s *TieredStore) Get(ctx context.Context, key SegmentKey) ([]byte, error) {
	if data, err := s.l1.Get(ctx, key); err == nil {
		return data, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	pk := prefixKey{assetID: key.AssetID, mediaRevision: key.MediaRevision}
	l2Gen, delGen := s.nextReadGen(pk)
	var l1Gen uint64
	rs, isRing := s.l1.(*RingStore)
	if isRing {
		l1Gen = rs.nextGen()
	}
	data, err := s.readFromL2(ctx, key, delGen)
	if err == nil && len(data) > 0 && !s.isPrefixDeleted(pk, l2Gen) {
		if isRing {
			if !rs.Resident(key) {
				_ = rs.putOwnedIfExactOrCopyGen(key, data, l1Gen)
			}
		} else {
			_ = PutOwned(ctx, s.l1, key, data)
		}
	}
	return data, err
}

func (s *TieredStore) readFromL2(ctx context.Context, key SegmentKey, delGen uint64) ([]byte, error) {
	return s.reads.Do(ctx, flightKey{key: key, delGen: delGen}, func(readCtx context.Context) ([]byte, error) {
		if data, err := s.l1.Get(readCtx, key); err == nil {
			return data, nil
		}
		return s.getFromL2(readCtx, key)
	})
}

// Put stores an immutable segment in L1 and enqueues an asynchronous bounded
// write-through upload to L2 S3 so hot segment delivery is never stalled by
// object-store latency or backpressure.
func (s *TieredStore) Put(ctx context.Context, key SegmentKey, data []byte) error {
	if len(data) == 0 {
		return errors.New("segcache: empty segment")
	}
	if s.closed.Load() {
		return nil
	}
	gen := s.nextGen()
	cp := make([]byte, len(data))
	copy(cp, data)
	return s.putOwned(ctx, key, cp, gen)
}

func (s *TieredStore) putOwned(ctx context.Context, key SegmentKey, data []byte, gen uint64) error {
	if s.closed.Load() {
		return nil
	}
	pk := prefixKey{assetID: key.AssetID, mediaRevision: key.MediaRevision}
	if s.isPrefixDeleted(pk, gen) {
		return nil
	}
	if rs, ok := s.l1.(*RingStore); ok {
		l1Gen := rs.nextGen()
		if s.isPrefixDeleted(pk, gen) {
			return nil
		}
		if err := rs.putOwnedGen(key, data, l1Gen); err != nil {
			return err
		}
	} else {
		if err := PutOwned(ctx, s.l1, key, data); err != nil {
			return err
		}
	}
	s.enqueueL2Upload(key, data, gen, true)
	return nil
}

// GetOrCompute checks L1 first, then coalesces concurrent callers via
// reference-counted singleflight. Inside the coalesced flight, it checks L2 S3
// before invoking compute; on L2 miss it invokes compute and enqueues an
// asynchronous L2 write-through upload.
func (s *TieredStore) GetOrCompute(ctx context.Context, key SegmentKey, compute func(context.Context) ([]byte, error)) ([]byte, error) {
	pk := prefixKey{assetID: key.AssetID, mediaRevision: key.MediaRevision}
	if rs, ok := s.l1.(*RingStore); ok {
		return rs.getOrCompute(ctx, key, true, func(computeCtx context.Context) ([]byte, error) {
			_, delGen := s.nextReadGen(pk)
			if data, err := s.readFromL2(computeCtx, key, delGen); err == nil && len(data) > 0 {
				return data, nil
			}
			if err := computeCtx.Err(); err != nil {
				return nil, err
			}
			gen := s.nextGen()
			data, err := compute(computeCtx)
			if err != nil || len(data) == 0 {
				return data, err
			}
			// Clone once so L1 and async L2 upload share one immutable owned buffer.
			owned := make([]byte, len(data))
			copy(owned, data)
			s.enqueueL2Upload(key, owned, gen, true)
			return owned, nil
		})
	}
	return s.l1.GetOrCompute(ctx, key, func(computeCtx context.Context) ([]byte, error) {
		_, delGen := s.nextReadGen(pk)
		if data, err := s.readFromL2(computeCtx, key, delGen); err == nil && len(data) > 0 {
			return data, nil
		}
		if err := computeCtx.Err(); err != nil {
			return nil, err
		}
		gen := s.nextGen()
		data, err := compute(computeCtx)
		if err != nil || len(data) == 0 {
			return data, err
		}
		s.enqueueL2Upload(key, data, gen, false)
		return data, nil
	})
}

// WaitUploads blocks until all currently queued and in-flight asynchronous S3
// uploads reach idle or ctx expires. Safe for concurrent calls alongside Put.
func (s *TieredStore) WaitUploads(ctx context.Context) error {
	if s == nil {
		return nil
	}
	s.pendingMu.Lock()
	if s.uploadPending == 0 {
		s.pendingMu.Unlock()
		return nil
	}
	ch := s.uploadIdleCh
	s.pendingMu.Unlock()

	if ctx == nil {
		<-ch
		return nil
	}
	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Close aborts in-flight and skips queued asynchronous S3 uploads, stops
// background upload workers cleanly, releases internal tracking state, and
// closes l1 when it implements io.Closer.
func (s *TieredStore) Close() error {
	if s == nil {
		return nil
	}
	var closeErr error
	s.closeOnce.Do(func() {
		s.pendingMu.Lock()
		s.closed.Store(true)
		close(s.uploadCh)
		s.pendingMu.Unlock()
		s.closeCancel()
		s.workerWG.Wait()

		s.pendingMu.Lock()
		s.deletedPrefixes.reset()
		s.latestDeleteGen.Store(0)
		s.pending = make(map[string]*pendingUploadState)
		s.uploadBytes = 0
		s.pendingMu.Unlock()

		if closer, ok := s.l1.(io.Closer); ok {
			closeErr = closer.Close()
		}
	})
	return closeErr
}

// DeletePrefix deletes all segments for (assetID, mediaRevision) from both L1
// and L2 S3 under <prefix>/segments/a<assetID>/r<mediaRev>/ in bounded batches
// instead of buffering all keys in memory first. It also advances the prefix
// deletion generation so queued async uploads are skipped and any in-flight S3
// upload that finishes after DeletePrefix is immediately removed (unless
// superseded by a fresh post-delete Put) instead of resurrecting deleted objects.
func (s *TieredStore) DeletePrefix(ctx context.Context, assetID int64, mediaRevision int32) error {
	s.recordDeletePrefix(assetID, mediaRevision)
	l1Err := s.l1.DeletePrefix(ctx, assetID, mediaRevision)

	prefix := s.objectPrefix(assetID, mediaRevision)
	batch := make([]string, 0, deletePrefixBatchSize)
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		if err := s.s3.DeleteObjects(ctx, batch); err != nil {
			return err
		}
		batch = batch[:0]
		return nil
	}

	if err := s.s3.ListObjectsV2(ctx, prefix, func(obj s3client.ObjectInfo) error {
		batch = append(batch, obj.Key)
		if len(batch) >= deletePrefixBatchSize {
			return flush()
		}
		return nil
	}); err != nil && !errors.Is(err, s3client.ErrNotFound) {
		return err
	}
	if err := flush(); err != nil {
		return err
	}
	return l1Err
}

// Stats returns L1 counters enriched with L2 S3 hit and write totals.
func (s *TieredStore) Stats() Stats {
	st := s.l1.Stats()
	st.Coalesced += s.reads.Coalesced()
	st.L2Hits = s.l2Hits.Load()
	st.L2Writes = s.l2Writes.Load()
	return st
}

func (s *TieredStore) nextGen() uint64 {
	s.pendingMu.Lock()
	s.gen++
	g := s.gen
	s.pendingMu.Unlock()
	return g
}

func (s *TieredStore) nextReadGen(pk prefixKey) (uint64, uint64) {
	s.pendingMu.Lock()
	s.gen++
	opGen := s.gen
	delGen := s.deletedPrefixes.deleteGen(pk)
	s.pendingMu.Unlock()
	return opGen, delGen
}

func (s *TieredStore) isDeletedLocked(pk prefixKey, taskGen uint64) bool {
	return s.deletedPrefixes.isDeleted(pk, taskGen)
}

func (s *TieredStore) isPrefixDeleted(pk prefixKey, opGen uint64) bool {
	if opGen > s.latestDeleteGen.Load() {
		return false
	}
	s.pendingMu.Lock()
	deleted := s.deletedPrefixes.isDeleted(pk, opGen)
	s.pendingMu.Unlock()
	return deleted
}

func (s *TieredStore) recordDeletePrefix(assetID int64, mediaRevision int32) {
	pk := prefixKey{assetID: assetID, mediaRevision: mediaRevision}
	now := time.Now()

	s.pendingMu.Lock()
	s.gen++
	s.deletedPrefixes.record(pk, s.gen, now)
	s.latestDeleteGen.Store(s.gen)
	s.pendingMu.Unlock()
}

func (s *TieredStore) promoteReplacementLocked(st *pendingUploadState) (tieredUploadTask, bool) {
	if st == nil || st.replacement == nil {
		return tieredUploadTask{}, false
	}
	rep := *st.replacement
	st.replacement = nil
	s.uploadBytes -= st.activeSize
	st.activeGen = rep.gen
	st.activeSize = len(rep.data)
	if s.isDeletedLocked(rep.prefix, rep.gen) {
		return tieredUploadTask{}, false
	}
	return rep, true
}

func (s *TieredStore) finishUploadEntryLocked(keyStr string, st *pendingUploadState) {
	if st != nil {
		s.uploadBytes -= st.activeSize
		st.activeSize = 0
		if st.replacement != nil {
			s.uploadBytes -= len(st.replacement.data)
			st.replacement.data = nil
			st.replacement = nil
		}
	}
	delete(s.pending, keyStr)
	s.uploadPending--
	if s.uploadPending == 0 {
		close(s.uploadIdleCh)
		s.deletedPrefixes.pruneExpired(time.Now())
	}
}

func (s *TieredStore) enqueueL2Upload(key SegmentKey, data []byte, gen uint64, owned bool) {
	if s.closed.Load() || len(data) == 0 || len(data) > maxSegmentBytes {
		return
	}
	k := key.String()
	pk := prefixKey{assetID: key.AssetID, mediaRevision: key.MediaRevision}
	s.pendingMu.Lock()
	if s.closed.Load() {
		s.pendingMu.Unlock()
		return
	}
	if s.isDeletedLocked(pk, gen) {
		s.pendingMu.Unlock()
		return
	}
	if st, dup := s.pending[k]; dup {
		// If the in-flight upload for this key was invalidated by DeletePrefix,
		// attach this fresh post-delete Put as a replacement so the worker
		// overwrites S3 instead of dropping or deleting the new value.
		if !s.isDeletedLocked(pk, st.activeGen) {
			s.pendingMu.Unlock()
			return
		}
		if st.replacement != nil && st.replacement.gen >= gen {
			s.pendingMu.Unlock()
			return
		}
		delta := len(data)
		if st.replacement != nil {
			delta -= len(st.replacement.data)
		}
		if delta > maxUploadBytes-s.uploadBytes {
			s.pendingMu.Unlock()
			return
		}
		if !owned {
			data = bytes.Clone(data)
		}
		st.replacement = &tieredUploadTask{key: key, keyStr: k, prefix: pk, gen: gen, data: data}
		s.uploadBytes += delta
		s.pendingMu.Unlock()
		return
	}
	if len(s.uploadCh) == cap(s.uploadCh) || len(data) > maxUploadBytes-s.uploadBytes {
		s.pendingMu.Unlock()
		return
	}
	if !owned {
		data = bytes.Clone(data)
	}
	task := tieredUploadTask{key: key, keyStr: k, prefix: pk, gen: gen, data: data}
	select {
	case s.uploadCh <- task:
		s.pending[k] = &pendingUploadState{activeGen: gen, activeSize: len(data)}
		if s.uploadPending == 0 {
			s.uploadIdleCh = make(chan struct{})
		}
		s.uploadPending++
		s.uploadBytes += len(data)
	default:
		// Bounded upload queue saturated; drop cleanly without stalling hot segment delivery.
	}
	s.pendingMu.Unlock()
}

func (s *TieredStore) runUploadWorker() {
	defer s.workerWG.Done()
	for task := range s.uploadCh {
		s.processUploadTask(task)
	}
}

func (s *TieredStore) processUploadTask(task tieredUploadTask) {
	for {
		s.pendingMu.Lock()
		st := s.pending[task.keyStr]
		if s.closed.Load() {
			s.finishUploadEntryLocked(task.keyStr, st)
			s.pendingMu.Unlock()
			return
		}
		if s.isDeletedLocked(task.prefix, task.gen) {
			if next, ok := s.promoteReplacementLocked(st); ok {
				task = next
				s.pendingMu.Unlock()
				continue
			}
			s.finishUploadEntryLocked(task.keyStr, st)
			s.pendingMu.Unlock()
			return
		}
		s.pendingMu.Unlock()

		upCtx, cancel := context.WithTimeout(s.closeCtx, defaultS3UploadTimeout)
		_ = s.putToL2(upCtx, task.key, task.data)
		cancel()

		s.pendingMu.Lock()
		if s.closed.Load() {
			s.finishUploadEntryLocked(task.keyStr, st)
			s.pendingMu.Unlock()
			return
		}
		deletedDuringUpload := s.isDeletedLocked(task.prefix, task.gen)
		if !deletedDuringUpload {
			s.finishUploadEntryLocked(task.keyStr, st)
			s.pendingMu.Unlock()
			return
		}
		// If a fresh post-delete Put for the exact same key arrived while this
		// stale PUT was in flight, upload the replacement directly (overwriting
		// any stale object) instead of deleting the key.
		if next, ok := s.promoteReplacementLocked(st); ok {
			task = next
			s.pendingMu.Unlock()
			continue
		}
		s.pendingMu.Unlock()

		delCtx, delCancel := context.WithTimeout(s.closeCtx, defaultS3UploadTimeout)
		_ = s.s3.DeleteObjects(delCtx, []string{s.objectKey(task.key)})
		delCancel()

		s.pendingMu.Lock()
		if !s.closed.Load() {
			if next, ok := s.promoteReplacementLocked(st); ok {
				task = next
				s.pendingMu.Unlock()
				continue
			}
		}
		s.finishUploadEntryLocked(task.keyStr, st)
		s.pendingMu.Unlock()
		return
	}
}

func (s *TieredStore) objectPrefix(assetID int64, mediaRevision int32) string {
	if s.prefix == "" {
		return fmt.Sprintf("segments/a%d/r%d/", assetID, mediaRevision)
	}
	return fmt.Sprintf("%s/segments/a%d/r%d/", s.prefix, assetID, mediaRevision)
}

func (s *TieredStore) objectKey(key SegmentKey) string {
	return s.objectPrefix(key.AssetID, key.MediaRevision) + key.String() + ".m4s"
}

func (s *TieredStore) getFromL2(ctx context.Context, key SegmentKey) ([]byte, error) {
	rc, size, err := s.s3.GetObject(ctx, s.objectKey(key))
	if err != nil {
		if errors.Is(err, s3client.ErrNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	defer func() { _ = rc.Close() }()

	if size == 0 {
		return nil, ErrNotFound
	}
	if size > maxSegmentBytes {
		return nil, fmt.Errorf("segcache: s3 segment %s exceeds %d byte limit", key.String(), maxSegmentBytes)
	}

	var data []byte
	if size > 0 {
		buf := make([]byte, size)
		n, readErr := io.ReadFull(rc, buf)
		if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
			return nil, readErr
		}
		if n == 0 {
			return nil, ErrNotFound
		}
		if int64(n) < size {
			return nil, io.ErrUnexpectedEOF
		}
		data = buf
	} else {
		var readErr error
		data, readErr = io.ReadAll(io.LimitReader(rc, maxSegmentBytes+1))
		if readErr != nil {
			return nil, readErr
		}
		if int64(len(data)) > maxSegmentBytes {
			return nil, fmt.Errorf("segcache: s3 segment %s exceeds %d byte limit", key.String(), maxSegmentBytes)
		}
		if len(data) == 0 {
			return nil, ErrNotFound
		}
	}
	s.l2Hits.Add(1)
	return data, nil
}

func (s *TieredStore) putToL2(ctx context.Context, key SegmentKey, data []byte) error {
	sum := sha256.Sum256(data)
	shaHex := hex.EncodeToString(sum[:])
	if err := s.s3.PutObject(
		ctx,
		s.objectKey(key),
		bytes.NewReader(data),
		int64(len(data)),
		"application/octet-stream",
		shaHex,
	); err != nil {
		return err
	}
	s.l2Writes.Add(1)
	return nil
}
