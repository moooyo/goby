package segcache

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/moooyo/goby/internal/kernel/workerwire"
	"github.com/moooyo/goby/internal/platform/cluster"
	"github.com/moooyo/goby/internal/platform/s3client"
)

// StackConfig configures a layered L1 (RingStore) -> LAN Peer (PeerStore) ->
// shared S3 L2 (TieredStore) segment cache stack.
type StackConfig struct {
	Base           Store
	MaxBytes       int64
	SpillDir       string
	NodeID         string
	EnablePeerMesh bool
	Ring           *cluster.Ring
	SelfURL        string
	PeerURLs       []string
	Auth           *workerwire.Authenticator
	HTTPClient     *http.Client
	S3Client       *s3client.Client
	S3Prefix       string
	Now            func() time.Time
}

// Stack holds the assembled top-level segment cache Store along with references
// to each layer owned by this node for graceful shutdown.
type Stack struct {
	Store       Store
	RingStore   *RingStore
	PeerStore   *PeerStore
	TieredStore *TieredStore
	PeerHandler http.Handler
}

// BuildStack constructs the layered segment cache stack. When Base is nil, a
// local RingStore is allocated and owned by the returned Stack.
func BuildStack(cfg StackConfig) (*Stack, error) {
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

	if cfg.EnablePeerMesh {
		ps, err := NewPeerStore(store, PeerConfig{
			Ring:       cfg.Ring,
			SelfURL:    cfg.SelfURL,
			PeerURLs:   cfg.PeerURLs,
			Auth:       cfg.Auth,
			NodeID:     cfg.NodeID,
			HTTPClient: cfg.HTTPClient,
			Now:        cfg.Now,
		})
		if err != nil {
			if st.RingStore != nil {
				_ = st.RingStore.Close()
			}
			return nil, fmt.Errorf("init peer segcache: %w", err)
		}
		st.PeerStore = ps
		st.PeerHandler = http.HandlerFunc(ps.ServeInternalSegment)
		store = ps
	}

	// Wrap L1 (RingStore, or PeerStore(RingStore) in HA mesh) with shared S3 L2
	// AFTER PeerStore so reads always check L1 -> LAN Peer -> S3 L2, writes
	// upload to S3 exactly once, and DeletePrefix sweeps S3 once instead of N times.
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

// Close drains in-flight peer replications and closes owned S3 tiered and L1
// ring stores. A nil *Stack is a no-op.
func (s *Stack) Close(ctx context.Context) error {
	if s == nil {
		return nil
	}
	var errs []error
	if s.PeerStore != nil {
		if err := s.PeerStore.WaitReplications(ctx); err != nil {
			errs = append(errs, err)
		}
	}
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
