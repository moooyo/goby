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
	deletedPrefixRetention   = time.Minute
)

var _ Store = (*TieredStore)(nil)

type prefixKey struct {
	assetID       int64
	mediaRevision int32
}

type deletedPrefixRecord struct {
	gen       uint64
	deletedAt time.Time
}

type tieredUploadTask struct {
	key    SegmentKey
	keyStr string
	prefix prefixKey
	gen    uint64
	data   []byte
}

// TieredStore combines a fast local L1 Store (RingStore) with a shared S3/MinIO
// L2 object store so homogeneous cluster nodes reuse immutable CMAF segments
// without duplicate transcoding. L2 write-through uploads run asynchronously on
// a bounded worker pool so S3 latency never stalls hot segment delivery.
type TieredStore struct {
	l1     Store
	s3     *s3client.Client
	prefix string

	uploadCh        chan tieredUploadTask
	pendingMu       sync.Mutex
	gen             uint64
	deletedPrefixes map[prefixKey]deletedPrefixRecord
	pending         map[string]struct{}
	uploadPending   int64
	uploadBytes     int
	reads           *singleflight.Group[SegmentKey, []byte]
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
	st := &TieredStore{
		l1:              l1,
		reads:           singleflight.New[SegmentKey, []byte](defaultL2ReadTimeout),
		s3:              s3,
		prefix:          strings.Trim(strings.TrimSpace(prefix), "/"),
		uploadCh:        make(chan tieredUploadTask, defaultS3UploadQueueSize),
		deletedPrefixes: make(map[prefixKey]deletedPrefixRecord),
		pending:         make(map[string]struct{}, defaultS3UploadQueueSize),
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
// on hit, and maps s3client.ErrNotFound to ErrNotFound.
func (s *TieredStore) Get(ctx context.Context, key SegmentKey) ([]byte, error) {
	if data, err := s.l1.Get(ctx, key); err == nil {
		return data, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return s.reads.Do(ctx, key, func(readCtx context.Context) ([]byte, error) {
		if data, err := s.l1.Get(readCtx, key); err == nil {
			return data, nil
		}
		data, err := s.getFromL2(readCtx, key)
		if err == nil {
			_ = s.l1.Put(readCtx, key, data)
		}
		return data, err
	})
}

// Put stores an immutable segment in L1 and enqueues an asynchronous bounded
// write-through upload to L2 S3 so hot segment delivery is never stalled by
// object-store latency or backpressure.
func (s *TieredStore) Put(ctx context.Context, key SegmentKey, data []byte) error {
	if len(data) == 0 {
		return errors.New("segcache: empty segment")
	}
	gen := s.nextGen()
	cp := make([]byte, len(data))
	copy(cp, data)
	return s.putOwned(ctx, key, cp, gen)
}

func (s *TieredStore) putOwned(ctx context.Context, key SegmentKey, data []byte, gen uint64) error {
	if err := PutOwned(ctx, s.l1, key, data); err != nil {
		return err
	}
	s.enqueueL2Upload(key, data, gen, true)
	return nil
}

// GetOrCompute checks L1 first, then coalesces concurrent callers via
// reference-counted singleflight. Inside the coalesced flight, it checks L2 S3
// before invoking compute; on L2 miss it invokes compute and enqueues an
// asynchronous L2 write-through upload.
func (s *TieredStore) GetOrCompute(ctx context.Context, key SegmentKey, compute func(context.Context) ([]byte, error)) ([]byte, error) {
	return s.l1.GetOrCompute(ctx, key, func(computeCtx context.Context) ([]byte, error) {
		if data, err := s.reads.Do(computeCtx, key, func(readCtx context.Context) ([]byte, error) { return s.getFromL2(readCtx, key) }); err == nil && len(data) > 0 {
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

// Close drains all queued asynchronous S3 uploads, stops background upload
// workers cleanly, and closes l1 when it implements io.Closer.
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
		s.workerWG.Wait()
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
// upload that finishes after DeletePrefix is immediately removed instead of
// resurrecting deleted objects.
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

func (s *TieredStore) isDeletedLocked(pk prefixKey, taskGen uint64) bool {
	rec, ok := s.deletedPrefixes[pk]
	return ok && rec.gen > taskGen
}

func (s *TieredStore) recordDeletePrefix(assetID int64, mediaRevision int32) {
	pk := prefixKey{assetID: assetID, mediaRevision: mediaRevision}
	now := time.Now()

	s.pendingMu.Lock()
	s.gen++
	s.deletedPrefixes[pk] = deletedPrefixRecord{gen: s.gen, deletedAt: now}
	s.pruneDeletedPrefixesLocked(now)
	s.pendingMu.Unlock()
}

func (s *TieredStore) pruneDeletedPrefixesLocked(now time.Time) {
	if s.uploadPending != 0 || len(s.deletedPrefixes) <= maxDeletedPrefixEntries {
		return
	}
	for pk, rec := range s.deletedPrefixes {
		if now.Sub(rec.deletedAt) > deletedPrefixRetention {
			delete(s.deletedPrefixes, pk)
		}
	}
}

func (s *TieredStore) finishUploadLocked(keyStr string, size int) {
	s.uploadBytes -= size
	delete(s.pending, keyStr)
	s.uploadPending--
	if s.uploadPending == 0 {
		close(s.uploadIdleCh)
		s.pruneDeletedPrefixesLocked(time.Now())
	}
}

func (s *TieredStore) enqueueL2Upload(key SegmentKey, data []byte, gen uint64, owned bool) {
	if s.closed.Load() || len(data) == 0 {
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
	if _, dup := s.pending[k]; dup || len(s.uploadCh) == cap(s.uploadCh) || len(data) > maxSegmentBytes || len(data) > maxUploadBytes-s.uploadBytes {
		s.pendingMu.Unlock()
		return
	}
	if !owned {
		data = bytes.Clone(data)
	}
	task := tieredUploadTask{key: key, keyStr: k, prefix: pk, gen: gen, data: data}
	select {
	case s.uploadCh <- task:
		s.pending[k] = struct{}{}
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
		s.pendingMu.Lock()
		if s.isDeletedLocked(task.prefix, task.gen) {
			s.finishUploadLocked(task.keyStr, len(task.data))
			s.pendingMu.Unlock()
			continue
		}
		s.pendingMu.Unlock()

		upCtx, cancel := context.WithTimeout(context.Background(), defaultS3UploadTimeout)
		_ = s.putToL2(upCtx, task.key, task.data)
		cancel()

		s.pendingMu.Lock()
		deletedDuringUpload := s.isDeletedLocked(task.prefix, task.gen)
		s.pendingMu.Unlock()

		if deletedDuringUpload {
			delCtx, delCancel := context.WithTimeout(context.Background(), defaultS3UploadTimeout)
			_ = s.s3.DeleteObjects(delCtx, []string{s.objectKey(task.key)})
			delCancel()
		}

		s.pendingMu.Lock()
		s.finishUploadLocked(task.keyStr, len(task.data))
		s.pendingMu.Unlock()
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
	rc, _, err := s.s3.GetObject(ctx, s.objectKey(key))
	if err != nil {
		if errors.Is(err, s3client.ErrNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	defer func() { _ = rc.Close() }()

	data, err := io.ReadAll(io.LimitReader(rc, maxSegmentBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxSegmentBytes {
		return nil, fmt.Errorf("segcache: s3 segment %s exceeds %d byte limit", key.String(), maxSegmentBytes)
	}
	if len(data) == 0 {
		return nil, ErrNotFound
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
