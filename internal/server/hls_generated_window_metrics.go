package server

import (
	"net/http"
	"sync/atomic"
	"time"

	"github.com/moooyo/goby/internal/transcode"
)

// hlsGeneratedWindowMetrics tracks lock-free runtime counters for generated HLS
// window admission, fallback classification, slot reuse, production latency,
// and sidecar WebVTT delivery.
type hlsGeneratedWindowMetrics struct {
	graphsPrepared          atomic.Int64
	graphsPublishedV1       atomic.Int64
	graphsPublishedV2       atomic.Int64
	graphsPublishedV3       atomic.Int64
	fallbacksIneligible     atomic.Int64
	fallbacksEvidence       atomic.Int64
	fallbacksProducer       atomic.Int64
	fallbacksManual         atomic.Int64
	slotCacheHits           atomic.Int64
	sharedSlotHits          atomic.Int64
	sharedBurnInHits        atomic.Int64
	sharedInflightCoalesced atomic.Int64
	sharedLeaderHandoffs    atomic.Int64
	prefetchTriggered       atomic.Int64
	prefetchCompleted       atomic.Int64
	prefetchCancelled       atomic.Int64
	slotProductions         atomic.Int64
	slotFailures            atomic.Int64
	slotProduceTotalMs      atomic.Int64
	slotProduceMaxMs        atomic.Int64
	subtitleManifests       atomic.Int64
	subtitleSegments        atomic.Int64
}

type hlsGeneratedWindowMetricsDTO struct {
	Enabled                 bool  `json:"Enabled"`
	GraphsPrepared          int64 `json:"GraphsPrepared"`
	GraphsPublishedV1       int64 `json:"GraphsPublishedV1"`
	GraphsPublishedV2       int64 `json:"GraphsPublishedV2"`
	GraphsPublishedV3       int64 `json:"GraphsPublishedV3"`
	FallbacksIneligible     int64 `json:"FallbacksIneligible"`
	FallbacksEvidence       int64 `json:"FallbacksEvidence"`
	FallbacksProducer       int64 `json:"FallbacksProducer"`
	FallbacksManual         int64 `json:"FallbacksManual"`
	SlotCacheHits           int64 `json:"SlotCacheHits"`
	SharedSlotHits          int64 `json:"SharedSlotHits"`
	SharedBurnInHits        int64 `json:"SharedBurnInHits"`
	SharedInflightCoalesced int64 `json:"SharedInflightCoalesced"`
	SharedLeaderHandoffs    int64 `json:"SharedLeaderHandoffs"`
	SharedCacheBytes        int64 `json:"SharedCacheBytes"`
	PrefetchTriggered       int64 `json:"PrefetchTriggered"`
	PrefetchCompleted       int64 `json:"PrefetchCompleted"`
	PrefetchCancelled       int64 `json:"PrefetchCancelled"`
	SlotProductions         int64 `json:"SlotProductions"`
	SlotFailures            int64 `json:"SlotFailures"`
	SlotProduceTotalMs      int64 `json:"SlotProduceTotalMs"`
	SlotProduceMaxMs        int64 `json:"SlotProduceMaxMs"`
	SubtitleManifests       int64 `json:"SubtitleManifests"`
	SubtitleSegments        int64 `json:"SubtitleSegments"`
}

func (m *hlsGeneratedWindowMetrics) recordPublished(version uint8) {
	switch version {
	case transcode.GeneratedWindowNativeClockV1:
		m.graphsPublishedV1.Add(1)
	case transcode.GeneratedWindowNativeClockV2:
		m.graphsPublishedV2.Add(1)
	case transcode.GeneratedWindowNativeClockV3:
		m.graphsPublishedV3.Add(1)
	}
}

func (m *hlsGeneratedWindowMetrics) recordSlotProduce(elapsed time.Duration, err error) {
	if err != nil {
		m.slotFailures.Add(1)
		return
	}
	ms := elapsed.Milliseconds()
	if ms < 0 {
		ms = 0
	}
	m.slotProductions.Add(1)
	m.slotProduceTotalMs.Add(ms)
	for cur := m.slotProduceMaxMs.Load(); ms > cur; cur = m.slotProduceMaxMs.Load() {
		if m.slotProduceMaxMs.CompareAndSwap(cur, ms) {
			break
		}
	}
}

func (m *hlsGeneratedWindowMetrics) recordSharedHit(plan transcode.Plan, coalesced bool) {
	m.sharedSlotHits.Add(1)
	if plan.Subtitle.Mode == "burn" {
		m.sharedBurnInHits.Add(1)
	}
	if coalesced {
		m.sharedInflightCoalesced.Add(1)
	}
}

func (m *hlsGeneratedWindowMetrics) snapshot(enabled bool, sharedBytes int64) hlsGeneratedWindowMetricsDTO {
	return hlsGeneratedWindowMetricsDTO{
		Enabled:                 enabled,
		GraphsPrepared:          m.graphsPrepared.Load(),
		GraphsPublishedV1:       m.graphsPublishedV1.Load(),
		GraphsPublishedV2:       m.graphsPublishedV2.Load(),
		GraphsPublishedV3:       m.graphsPublishedV3.Load(),
		FallbacksIneligible:     m.fallbacksIneligible.Load(),
		FallbacksEvidence:       m.fallbacksEvidence.Load(),
		FallbacksProducer:       m.fallbacksProducer.Load(),
		FallbacksManual:         m.fallbacksManual.Load(),
		SlotCacheHits:           m.slotCacheHits.Load(),
		SharedSlotHits:          m.sharedSlotHits.Load(),
		SharedBurnInHits:        m.sharedBurnInHits.Load(),
		SharedInflightCoalesced: m.sharedInflightCoalesced.Load(),
		SharedLeaderHandoffs:    m.sharedLeaderHandoffs.Load(),
		SharedCacheBytes:        sharedBytes,
		PrefetchTriggered:       m.prefetchTriggered.Load(),
		PrefetchCompleted:       m.prefetchCompleted.Load(),
		PrefetchCancelled:       m.prefetchCancelled.Load(),
		SlotProductions:         m.slotProductions.Load(),
		SlotFailures:            m.slotFailures.Load(),
		SlotProduceTotalMs:      m.slotProduceTotalMs.Load(),
		SlotProduceMaxMs:        m.slotProduceMaxMs.Load(),
		SubtitleManifests:       m.subtitleManifests.Load(),
		SubtitleSegments:        m.subtitleSegments.Load(),
	}
}

func (s *Server) adminRuntimeHLSWindows(w http.ResponseWriter, r *http.Request) {
	if r.URL.RawQuery != "" || r.URL.ForceQuery {
		apiError(w, r, http.StatusBadRequest, "invalid_query", "This resource does not accept query parameters.")
		return
	}
	if s.hls == nil {
		jsonResponse(w, http.StatusOK, hlsGeneratedWindowMetricsDTO{Enabled: s.settingsForContext(r.Context()).GeneratedHLSWindows})
		return
	}
	jsonResponse(w, http.StatusOK, s.hls.windowMetrics.snapshot(
		s.hls.generatedWindowsEnabledForContext(r.Context()),
		s.hls.windowSharedCache.CachedBytes(),
	))
}
