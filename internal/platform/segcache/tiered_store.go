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
	"sync/atomic"

	"github.com/moooyo/goby/internal/platform/s3client"
)

var _ Store = (*TieredStore)(nil)

// TieredStore combines a fast local L1 RingStore (RAM + optional NVMe spill)
// with a shared S3/MinIO L2 object store so homogeneous cluster nodes reuse
// immutable CMAF segments without duplicate FFmpeg transcoding.
type TieredStore struct {
	l1     *RingStore
	s3     *s3client.Client
	prefix string

	l2Hits   atomic.Int64
	l2Writes atomic.Int64
}

// NewTieredStore creates a two-tier segment store backed by l1 (local RAM/NVMe)
// and s3 (shared S3/MinIO). When l1 is nil, a default 256 MiB RingStore is created.
func NewTieredStore(l1 *RingStore, s3 *s3client.Client, prefix string) (*TieredStore, error) {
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
	return &TieredStore{
		l1:     l1,
		s3:     s3,
		prefix: strings.Trim(strings.TrimSpace(prefix), "/"),
	}, nil
}

// Get checks L1 first (0 network RTT). On L1 miss, it fetches from L2 S3,
// backfills L1 on hit, and maps s3client.ErrNotFound to ErrNotFound.
func (s *TieredStore) Get(ctx context.Context, key SegmentKey) ([]byte, error) {
	if data, err := s.l1.Get(ctx, key); err == nil {
		return data, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	data, err := s.getFromL2(ctx, key)
	if err != nil {
		return nil, err
	}
	_ = s.l1.Put(ctx, key, data)
	return data, nil
}

// Put stores an immutable segment in L1 and writes it through to L2 S3 with
// a precomputed SHA-256 payload digest so peer nodes immediately observe it.
func (s *TieredStore) Put(ctx context.Context, key SegmentKey, data []byte) error {
	if len(data) == 0 {
		return errors.New("segcache: empty segment")
	}
	if err := s.l1.Put(ctx, key, data); err != nil {
		return err
	}
	return s.putToL2(ctx, key, data)
}

// GetOrCompute checks L1 first, then coalesces concurrent callers via
// reference-counted singleflight. Inside the coalesced flight, it checks L2 S3
// before invoking compute; on L2 miss it invokes compute and writes through to
// both L1 and L2 S3.
func (s *TieredStore) GetOrCompute(ctx context.Context, key SegmentKey, compute func(context.Context) ([]byte, error)) ([]byte, error) {
	return s.l1.GetOrCompute(ctx, key, func(computeCtx context.Context) ([]byte, error) {
		if data, err := s.getFromL2(computeCtx, key); err == nil && len(data) > 0 {
			return data, nil
		}
		if err := computeCtx.Err(); err != nil {
			return nil, err
		}
		data, err := compute(computeCtx)
		if err != nil || len(data) == 0 {
			return data, err
		}
		_ = s.putToL2(computeCtx, key, data)
		return data, nil
	})
}

// DeletePrefix deletes all segments for (assetID, mediaRevision) from both L1
// and L2 S3 under <prefix>/segments/a<assetID>/r<mediaRev>/.
func (s *TieredStore) DeletePrefix(ctx context.Context, assetID int64, mediaRevision int32) error {
	l1Err := s.l1.DeletePrefix(ctx, assetID, mediaRevision)

	prefix := s.objectPrefix(assetID, mediaRevision)
	var keys []string
	if err := s.s3.ListObjectsV2(ctx, prefix, func(obj s3client.ObjectInfo) error {
		keys = append(keys, obj.Key)
		return nil
	}); err != nil && !errors.Is(err, s3client.ErrNotFound) {
		return err
	}
	for _, k := range keys {
		if err := s.s3.DeleteObject(ctx, k); err != nil {
			return err
		}
	}
	return l1Err
}

// Stats returns L1 counters enriched with L2 S3 hit and write totals.
func (s *TieredStore) Stats() Stats {
	st := s.l1.Stats()
	st.L2Hits = s.l2Hits.Load()
	st.L2Writes = s.l2Writes.Load()
	return st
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
