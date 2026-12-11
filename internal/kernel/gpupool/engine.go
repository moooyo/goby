package gpupool

import (
	"context"
	"errors"
	"sync"

	"github.com/moooyo/goby/internal/kernel/helperwire"
)

// DualLaneConfig configures independent interactive (playback/seek) and
// background (probe, index, subtitle extract, BIF, image resize) helper pools.
type DualLaneConfig struct {
	Interactive Config
	Background  Config
}

// DualLaneStats exposes operational metrics for both helper lanes.
type DualLaneStats struct {
	Interactive Stats `json:"interactive"`
	Background  Stats `json:"background"`
}

// DualLaneEngine manages independent Interactive and Background *Pool instances
// so background media processing jobs can never starve interactive playback.
type DualLaneEngine struct {
	interactive *Pool
	background  *Pool
}

// NewDualLaneEngine constructs a DualLaneEngine with explicit lane tags on
// each underlying Pool.
func NewDualLaneEngine(cfg DualLaneConfig) *DualLaneEngine {
	iCfg := cfg.Interactive
	iCfg.Lane = helperwire.LaneInteractive

	bCfg := cfg.Background
	bCfg.Lane = helperwire.LaneBackground

	return &DualLaneEngine{
		interactive: New(iCfg),
		background:  New(bCfg),
	}
}

// Start starts both the interactive and background helper pools in parallel.
func (e *DualLaneEngine) Start(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	var (
		wg          sync.WaitGroup
		iErr, bErr  error
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		iErr = e.interactive.Start(ctx)
	}()
	go func() {
		defer wg.Done()
		bErr = e.background.Start(ctx)
	}()
	wg.Wait()
	return errors.Join(iErr, bErr)
}

// Close gracefully shuts down both the interactive and background helper pools
// in parallel.
func (e *DualLaneEngine) Close(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	var (
		wg         sync.WaitGroup
		iErr, bErr error
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		iErr = e.interactive.Close(ctx)
	}()
	go func() {
		defer wg.Done()
		bErr = e.background.Close(ctx)
	}()
	wg.Wait()
	return errors.Join(iErr, bErr)
}

// Interactive returns the low-latency interactive playback/seek helper pool.
func (e *DualLaneEngine) Interactive() *Pool {
	return e.interactive
}

// Background returns the isolated background media processing helper pool.
func (e *DualLaneEngine) Background() *Pool {
	return e.background
}

// Stats returns a point-in-time snapshot of both lanes' pool metrics.
func (e *DualLaneEngine) Stats() DualLaneStats {
	return DualLaneStats{
		Interactive: e.interactive.Stats(),
		Background:  e.background.Stats(),
	}
}
