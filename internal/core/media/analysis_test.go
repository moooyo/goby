package media

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/ingest"
	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/kernel/helperwire"
	"github.com/moooyo/goby/internal/kernel/hwspec"
	"github.com/moooyo/goby/internal/kernel/probe"
	"github.com/moooyo/goby/internal/platform/storage"
	"github.com/moooyo/goby/internal/testutil/mediafmt"
)

const envWantAnalysisMock = "GO_WANT_MEDIA_ANALYSIS_MOCK"

func TestMediaAnalysisMockHelper(t *testing.T) {
	if os.Getenv(envWantAnalysisMock) != "1" {
		return
	}
	conn, err := helperwire.OpenInheritedConn()
	if err != nil {
		os.Exit(2)
	}
	defer conn.Close()
	hello, fds, err := conn.RecvMessage()
	for _, f := range fds {
		_ = f.Close()
	}
	if err != nil || hello.Op != helperwire.OpHello {
		os.Exit(3)
	}
	_ = conn.Send(helperwire.Message{
		Op:            helperwire.OpReady,
		PID:           os.Getpid(),
		HWBackend:     "software",
		SupportedJobs: []string{helperwire.JobKindAnalyzeVideo},
	})
	for {
		msg, rxFDs, rerr := conn.RecvMessage()
		if rerr != nil {
			os.Exit(0)
		}
		if msg.Op == helperwire.OpShutdown {
			os.Exit(0)
		}
		if msg.Op != helperwire.OpRun {
			for _, f := range rxFDs {
				_ = f.Close()
			}
			continue
		}
		var inFD, outFD *os.File
		for i, role := range msg.FDs {
			if i >= len(rxFDs) {
				break
			}
			switch role {
			case helperwire.FDRoleIn:
				inFD = rxFDs[i]
			case helperwire.FDRoleOut:
				outFD = rxFDs[i]
			default:
				_ = rxFDs[i].Close()
			}
		}
		if inFD != nil {
			_, _ = io.ReadAll(inFD)
			_ = inFD.Close()
		}
		if msg.Kind == helperwire.JobKindAnalyzeVideo {
			if outFD != nil {
				_ = mediafmt.EncodeBIF(outFD, 10_000, [][]byte{{0xFF, 0xD8, 0x01, 0xFF, 0xD9}})
				_ = outFD.Close()
			}
			res, _ := json.Marshal(RustAnalyzeVideoOutput{
				BIFFrames:     1,
				BIFIntervalMS: 10_000,
				Markers: []DetectedMarker{
					{Kind: "intro", StartMS: 60_000, EndMS: 145_000, Title: "Intro", Confidence: 0.91},
				},
				Chapters: []probe.ChapterFacts{
					{StartMS: 0, EndMS: 60_000, Title: "Prologue"},
				},
				FramesScanned: 12,
				DurationMS:    1_440_000,
			})
			_ = conn.Send(helperwire.Message{Op: helperwire.OpDone, ID: msg.ID, Frames: 12, Result: res})
		} else {
			if outFD != nil {
				_ = outFD.Close()
			}
			_ = conn.Send(helperwire.Message{Op: helperwire.OpErr, ID: msg.ID, Code: "unexpected_kind", Message: msg.Kind})
		}
	}
}

type countingProber struct {
	calls atomic.Int64
}

func (c *countingProber) Probe(context.Context, storage.Backend, string) (probe.AssetFacts, error) {
	c.calls.Add(1)
	return probe.AssetFacts{}, nil
}

type stubAnalysisResolver struct {
	meta    AssetMeta
	backend storage.Backend
}

func (s *stubAnalysisResolver) ResolveAsset(context.Context, int64) (AssetMeta, storage.Backend, error) {
	return s.meta, s.backend, nil
}

func (s *stubAnalysisResolver) ResolveAssetMeta(context.Context, int64) (AssetMeta, error) {
	return s.meta, nil
}

type stubAnalysisStores struct {
	chapters []probe.ChapterFacts
	markers  []DetectedMarker
}

func (s *stubAnalysisStores) ReplaceContainerChapters(_ context.Context, _ int64, ch []probe.ChapterFacts) error {
	s.chapters = append([]probe.ChapterFacts(nil), ch...)
	return nil
}

func (s *stubAnalysisStores) UpsertAutoDetectedMarkers(_ context.Context, _ int64, ms []DetectedMarker) error {
	s.markers = append([]DetectedMarker(nil), ms...)
	return nil
}

func (s *stubAnalysisStores) UpsertMediaAttachments(context.Context, int64, []catalog.MediaAttachment) error {
	return nil
}

func TestRunMediaAnalysis_SinglePassAnalyzeVideoWithoutRedundantReProbe(t *testing.T) {
	dir := t.TempDir()
	wrapper := filepath.Join(dir, "mock-analysis.sh")
	script := fmt.Sprintf("#!/bin/sh\n%s=1 exec %q -test.run=^TestMediaAnalysisMockHelper$\n",
		envWantAnalysisMock, os.Args[0])
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	mediaDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(mediaDir, "ep01.mkv"), []byte("FAKE"), 0o600); err != nil {
		t.Fatal(err)
	}
	be, err := storage.NewPOSIXBackend(mediaDir)
	if err != nil {
		t.Fatal(err)
	}
	defer be.Close()

	pool := gpupool.New(gpupool.Config{
		HelperBin:      wrapper,
		PoolSize:       1,
		StartupTimeout: 5 * time.Second,
		CancelTimeout:  2 * time.Second,
		AcquireWait:    3 * time.Second,
		CacheDir:       t.TempDir(),
		Hardware:       hwspec.HardwareMatrix{Backend: hwspec.BackendSoftware},
	})
	if err := pool.Start(context.Background()); err != nil {
		t.Fatalf("pool.Start: %v", err)
	}
	defer func() { _ = pool.Close(context.Background()) }()

	prober := &countingProber{}
	stores := &stubAnalysisStores{}
	resolver := &stubAnalysisResolver{
		meta: AssetMeta{
			AssetID:     42,
			LibraryID:   7,
			RelPath:     "ep01.mkv",
			DurationMS:  1_440_000,
			ProbeSource: probe.SourceRust,
		},
		backend: be,
	}

	an := NewAnalyzer(AnalyzerConfig{
		BGPool:          pool,
		Prober:          prober,
		AssetResolver:   resolver,
		AttachmentStore: stores,
		MarkerStore:     stores,
		AutoMarkerStore: stores,
	})

	err = an.RunMediaAnalysis(context.Background(), AnalysisPayload{
		AssetID:    42,
		LibraryID:  7,
		RelPath:    "ep01.mkv",
		IntervalMS: 10_000,
	}, func(context.Context, int64) (ingest.LibraryTarget, error) {
		return ingest.LibraryTarget{LibraryID: 7, Backend: be}, nil
	}, nil)
	if err != nil {
		t.Fatalf("RunMediaAnalysis: %v", err)
	}

	if got := prober.calls.Load(); got != 0 {
		t.Fatalf("expected 0 redundant mediaProber.Probe calls, got %d", got)
	}
	if len(stores.chapters) != 1 || stores.chapters[0].Title != "Prologue" {
		t.Fatalf("unexpected persisted chapters: %+v", stores.chapters)
	}
	if len(stores.markers) != 1 || stores.markers[0].Kind != "intro" {
		t.Fatalf("unexpected persisted markers: %+v", stores.markers)
	}
	if got := pool.Stats().JobsServed; got != 1 {
		t.Fatalf("expected single fused analyze_video job (JobsServed=1), got %d", got)
	}
}
