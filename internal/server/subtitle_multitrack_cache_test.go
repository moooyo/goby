package server

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/diagnostics"
	"github.com/moooyo/goby/internal/library"
	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/subtitlecache"
)

func TestSubtitleExtractionCacheFallbackAndReadOnlyDiskDegradation(t *testing.T) {
	dir := t.TempDir()
	toolPath := filepath.Join(dir, "ffmpeg-bin")
	if err := os.WriteFile(toolPath, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	resolvedTool, toolInfo := subtitlecache.ExtractionTool(toolPath)
	toolDigest, _ := subtitlecache.ExtractionToolDigest(resolvedTool, toolInfo)

	diskDir := filepath.Join(dir, "ro-disk")
	disk, err := subtitlecache.OpenDiskCache(diskDir, 16<<20, 64)
	if err != nil {
		t.Fatalf("OpenDiskCache: %v", err)
	}
	// Make directory read-only so disk.Put fails (simulating ENOSPC / EACCES).
	if err := os.Chmod(diskDir, 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(diskDir, 0o700)

	reports := make(chan subtitlecache.PreparationSettlement, 4)
	cache := subtitlecache.NewExtractionCache(func(r subtitlecache.PreparationSettlement) { reports <- r }, disk)
	defer cache.Close(context.Background())

	ass5 := []byte("[Script Info]\nTitle: T5\n[Events]\nFormat: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\nDialogue: 0,0:00:01.00,0:00:03.00,Default,,0,0,0,,Fallback OK\n")
	key5 := subtitlecache.Key{Item: "item-ro", Source: "src-ro", Index: 5, Codec: "ass", Format: "ass", Tool: resolvedTool}
	loader := func(context.Context, *subtitlecache.ExtractionTiming) (subtitlecache.BundleResult, error) {
		return subtitlecache.BundleResult{
			Tracks:         []subtitlecache.Track{{Index: 5, Codec: "ass", Format: "ass", Data: ass5}},
			FallbackSingle: true,
		}, nil
	}
	got, obs, err := cache.ReadBundle(context.Background(), "cccccccccccccccccccccccccccccccc", key5, toolInfo, toolDigest, 2*time.Second, loader)
	if err != nil {
		t.Fatalf("expected memory delivery despite read-only disk failure, got %v", err)
	}
	if obs.Lookup != "queued" || !bytes.Equal(got, ass5) {
		t.Fatalf("unexpected delivery obs=%+v len=%d", obs, len(got))
	}
	select {
	case rep := <-reports:
		if rep.Outcome != "ready" || rep.Tracks != 1 || !rep.FallbackSingle {
			t.Fatalf("unexpected fallback settlement: %+v", rep)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for fallback settlement")
	}
}

func TestSubtitleExtractionCacheMultiTrackJoinCancelAndDiskHit(t *testing.T) {
	dir := t.TempDir()
	toolPath := filepath.Join(dir, "ffmpeg-bin")
	if err := os.WriteFile(toolPath, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	resolvedTool, toolInfo := subtitlecache.ExtractionTool(toolPath)
	if toolInfo == nil {
		t.Fatal("expected direct tool info")
	}
	toolDigest, ok := subtitlecache.ExtractionToolDigest(resolvedTool, toolInfo)
	if !ok || toolDigest == "" {
		t.Fatal("expected tool digest")
	}

	diskDir := filepath.Join(dir, "disk-cache")
	disk, err := subtitlecache.OpenDiskCache(diskDir, 16<<20, 64)
	if err != nil {
		t.Fatalf("OpenDiskCache: %v", err)
	}

	reports := make(chan subtitlecache.PreparationSettlement, 8)
	cache := subtitlecache.NewExtractionCache(func(r subtitlecache.PreparationSettlement) { reports <- r }, disk)

	ass5 := []byte("[Script Info]\nTitle: T5\n[Events]\nFormat: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\nDialogue: 0,0:00:01.00,0:00:03.00,Default,,0,0,0,,Track Five\n")
	ass7 := []byte("[Script Info]\nTitle: T7\n[Events]\nFormat: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\nDialogue: 0,0:00:02.00,0:00:04.00,Default,,0,0,0,,Track Seven\n")

	key5 := subtitlecache.Key{Item: "item-a", Source: "src-a", Index: 5, Codec: "ass", Format: "ass", Tool: resolvedTool}
	key7 := subtitlecache.Key{Item: "item-a", Source: "src-a", Index: 7, Codec: "ass", Format: "ass", Tool: resolvedTool}

	started := make(chan struct{})
	release := make(chan struct{})
	var loads atomic.Int32
	loader := func(ctx context.Context, _ *subtitlecache.ExtractionTiming) (subtitlecache.BundleResult, error) {
		loads.Add(1)
		close(started)
		select {
		case <-release:
		case <-ctx.Done():
			return subtitlecache.BundleResult{}, ctx.Err()
		}
		return subtitlecache.BundleResult{
			Tracks: []subtitlecache.Track{
				{Index: 5, Codec: "ass", Format: "ass", Data: ass5},
				{Index: 7, Codec: "ass", Format: "ass", Data: ass7},
			},
		}, nil
	}

	// Request A queues extraction, then cancels its own HTTP wait while running.
	ctxA, cancelA := context.WithCancel(context.Background())
	doneA := make(chan error, 1)
	go func() {
		_, _, err := cache.ReadBundle(ctxA, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", key5, toolInfo, toolDigest, 5*time.Second, loader)
		doneA <- err
	}()
	<-started

	// Request B asks for sibling track 7 while track 5's source scan is running.
	// It must join the exact same in-flight source extraction!
	type resB struct {
		data []byte
		obs  subtitlecache.CacheObservation
		err  error
	}
	doneB := make(chan resB, 1)
	go func() {
		data, obs, err := cache.ReadBundle(context.Background(), "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", key7, toolInfo, toolDigest, 5*time.Second, loader)
		doneB <- resB{data: data, obs: obs, err: err}
	}()
	time.Sleep(40 * time.Millisecond)

	// Cancel waiter A; background work must survive for waiter B.
	cancelA()
	if err := <-doneA; err != context.Canceled {
		t.Fatalf("expected waiter A context.Canceled, got %v", err)
	}

	close(release)
	rb := <-doneB
	if rb.err != nil {
		t.Fatalf("waiter B failed: %v", rb.err)
	}
	if rb.obs.Lookup != "joined" || rb.obs.ID != "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" {
		t.Fatalf("expected waiter B to join attempt aaaa..., got %+v", rb.obs)
	}
	if !bytes.Equal(rb.data, ass7) {
		t.Fatalf("waiter B got wrong track 7 payload")
	}
	if loads.Load() != 1 {
		t.Fatalf("expected single source extraction, got %d", loads.Load())
	}

	// Verify settlement reported 2 extracted tracks.
	select {
	case rep := <-reports:
		if rep.Outcome != "ready" || rep.Tracks != 2 || rep.FallbackSingle {
			t.Fatalf("unexpected settlement: %+v", rep)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for settlement")
	}

	// Immediate follow-up for track 5 hits memory without re-extracting.
	got5, obs5, err := cache.ReadBundle(context.Background(), "", key5, toolInfo, toolDigest, 500*time.Millisecond, loader)
	if err != nil || obs5.Lookup != "hit" || !bytes.Equal(got5, ass5) {
		t.Fatalf("expected warm memory hit for track 5, err=%v obs=%+v", err, obs5)
	}

	if err := cache.Close(context.Background()); err != nil {
		t.Fatalf("cache.Close: %v", err)
	}
}

func TestEmbeddedTextSubtitleTargetsCapsAt31AndIncludesRequested(t *testing.T) {
	streams := make([]media.Stream, 0, 40)
	for i := 0; i < 40; i++ {
		streams = append(streams, media.Stream{Index: i, CodecType: "subtitle", Codec: "ass"})
	}
	src := library.MediaFile{Item: library.Item{Media: &media.Info{Streams: streams}}}
	requested := streams[37]
	targets := embeddedTextSubtitleTargets(src, requested, "ass")
	if len(targets) != media.MaxMultiTrackSubtitleExtractionTracks {
		t.Fatalf("expected %d targets, got %d", media.MaxMultiTrackSubtitleExtractionTracks, len(targets))
	}
	if targets[0].Stream.Index != 37 {
		t.Fatalf("expected requested stream 37 first, got %d", targets[0].Stream.Index)
	}
}

func TestDiagnosticAllowlistAcceptsNewSubtitleFields(t *testing.T) {
	var buf bytes.Buffer
	h := diagnostics.NewHandler(nil, slog.NewJSONHandler(&buf, nil))
	logger := slog.New(h)
	logger.Info("request completed",
		slog.String("subtitle_lookup", "disk_hit"),
		slog.String("subtitle_read", "ready"),
		slog.Int("subtitle_tracks", 3),
		slog.String("secret_token", "must-not-appear"),
	)
	logger.Info("subtitle.preparation.settled",
		slog.String("subtitle_outcome", "ready"),
		slog.Int("subtitle_tracks", 3),
		slog.Bool("subtitle_fallback_single", true),
		slog.String("secret_token", "must-not-appear"),
	)
	out := buf.String()
	for _, want := range []string{`"subtitle_lookup":"disk_hit"`, `"subtitle_read":"ready"`, `"subtitle_tracks":3`, `"subtitle_fallback_single":true`} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected %s in diagnostic output: %s", want, out)
		}
	}
	if strings.Contains(out, "must-not-appear") {
		t.Fatalf("unallowlisted secret leaked into diagnostic output: %s", out)
	}
}
