package segcache

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/moooyo/goby/internal/platform/s3client"
)

// StackConfig configures a layered L1 (RingStore) -> shared S3 L2 (TieredStore)
// segment cache stack.
type StackConfig struct {
	Base              Store
	MaxBytes          int64
	SpillDir          string
	NodeID            string
	S3Client          *s3client.Client
	S3Prefix          string
	DatasetGeneration string
}

// Stack holds the assembled top-level segment cache Store along with references
// to each layer owned by this node for graceful shutdown.
type Stack struct {
	Store       Store
	RingStore   *RingStore
	TieredStore *TieredStore
}

// BuildStack constructs the layered segment cache stack. When Base is nil, a
// local RingStore is allocated and owned by the returned Stack.
func BuildStack(cfg StackConfig) (*Stack, error) {
	// Only the segment namespace changes; source and CAS keys are dataset references.
	if gen := cfg.DatasetGeneration; gen != "" {
		if gen == "." || gen == ".." || strings.ContainsAny(gen, "/\\") {
			return nil, fmt.Errorf("invalid segment dataset generation")
		}
		cfg.S3Prefix = strings.TrimRight(cfg.S3Prefix, "/") + "/datasets/" + gen
	}
	st := &Stack{}
	store := cfg.Base
	if store == nil {
		rs, err := NewRingStoreWithConfig(Config{
			MaxBytes: cfg.MaxBytes,
			SpillDir: cfg.SpillDir,
			NodeID:   cfg.NodeID,
		})
		if err != nil {
			return nil, fmt.Errorf("init segment cache: %w", err)
		}
		st.RingStore = rs
		store = rs
	}

	if cfg.S3Client != nil {
		ts, err := NewTieredStore(store, cfg.S3Client, cfg.S3Prefix)
		if err != nil {
			if st.RingStore != nil {
				_ = st.RingStore.Close()
			}
			return nil, fmt.Errorf("init S3 tiered segcache: %w", err)
		}
		st.TieredStore = ts
		store = ts
	}

	st.Store = store
	return st, nil
}

// Close drains queued S3 uploads and closes owned S3 tiered and L1 ring stores.
// A nil *Stack is a no-op.
func (s *Stack) Close(_ context.Context) error {
	if s == nil {
		return nil
	}
	var errs []error
	if s.TieredStore != nil {
		if err := s.TieredStore.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if s.RingStore != nil {
		if err := s.RingStore.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
