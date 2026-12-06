package server

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/transcode"
)

func hlsGeneratedWindowSharedKeyFor(itemID, sourceID, sourceStamp, sourceIdentity string, plan transcode.Plan, ffmpeg string) (hlsGeneratedWindowSharedKey, string, bool) {
	key, ok := hlsGeneratedWindowSharedLookupKeyFor(itemID, sourceID, sourceStamp, sourceIdentity, plan, ffmpeg)
	if !ok {
		return hlsGeneratedWindowSharedKey{}, "", false
	}
	digest, ok := key.hexDigest()
	if !ok {
		return hlsGeneratedWindowSharedKey{}, "", false
	}
	return key, digest, true
}

func (c *hlsGeneratedWindowSharedCache) acquireOrWait(ctx, sessionCtx context.Context, key hlsGeneratedWindowSharedKey) (entry *hlsGeneratedWindowSharedEntry, flight *hlsGeneratedWindowSharedInflight, coalesced, handedOff bool, err error) {
	if c == nil {
		return nil, nil, false, false, nil
	}
	waited := false
	for {
		existing, waitedNow, handoffNow, waitErr := c.lookupOrWait(ctx, sessionCtx, key)
		if waitErr != nil {
			return nil, nil, false, false, waitErr
		}
		if waitedNow {
			waited = true
		}
		if existing != nil {
			return existing, nil, waited, false, nil
		}
		if handoffNow {
			handedOff = true
		}
		existing, claimed, active := c.tryClaimInflight(key)
		if existing != nil {
			return existing, nil, waited, false, nil
		}
		if claimed != nil {
			return nil, claimed, false, handedOff, nil
		}
		if active == nil {
			return nil, nil, false, handedOff, nil
		}
		waited = true
		if waitErr := waitSharedInflight(ctx, sessionCtx, active.done); waitErr != nil {
			return nil, nil, false, false, waitErr
		}
	}
}

func sharedCacheTestPlan(number int, segmentType string) transcode.Plan {
	return transcode.Plan{
		Container:        "mpegts",
		VideoCodec:       "h264",
		AudioCodec:       "aac",
		VideoStreamIndex: 0,
		AudioStreamIndex: 1,
		StartTicks:       int64(number) * 6 * media.TicksPerSecond,
		DurationTicks:    100 * media.TicksPerSecond,
		SegmentSeconds:   6,
		HLS: transcode.HLSPlan{
			SegmentType: segmentType,
			Window: transcode.HLSWindow{
				StartNumber:          number,
				EndTicks:             int64(number+1) * 6 * media.TicksPerSecond,
				RequireInputEvidence: true,
				NativeClockVersion:   transcode.GeneratedWindowNativeClockV3,
			},
		},
	}
}

func TestGeneratedWindowSharedKeyEligibilityAndCanonicalization(t *testing.T) {
	base := sharedCacheTestPlan(15, "mpegts")
	keyA, hexA, okA := hlsGeneratedWindowSharedKeyFor("item-1", "src-1", "etag-1", "id-1", base, "")
	if !okA || hexA == "" {
		t.Fatal("eligible V3 slot plan was rejected")
	}

	// Sidecar subtitle metadata and transient seek candidates must canonicalize
	// to the exact same shared key.
	withSidecar := base
	withSidecar.HLS.Subtitles = transcode.HLSSubtitlePlan{Count: 1}
	withSidecar.VideoSeekCandidate = "seek-hint-a"
	withSidecar.VideoCopySeekCandidate = "copy-hint-a"
	keyB, hexB, okB := hlsGeneratedWindowSharedKeyFor("item-1", "src-1", "etag-1", "id-1", withSidecar, "")
	if !okB || keyA != keyB || hexA != hexB {
		t.Fatalf("sidecar/seek hints changed canonical shared key: %q vs %q", hexA, hexB)
	}

	// Embedded and external subtitle burn-in slots are eligible in Phase 2 and
	// must stay isolated from non-burn-in slots and from different tracks/tags.
	withBurnPGS := base
	withBurnPGS.Subtitle = transcode.SubtitlePlan{Mode: "burn", Codec: "hdmv_pgs_subtitle", StreamIndex: 2}
	_, hexBurnPGS, okBurnPGS := hlsGeneratedWindowSharedKeyFor("item-1", "src-1", "etag-1", "id-1", withBurnPGS, "")
	if !okBurnPGS || hexBurnPGS == "" || hexBurnPGS == hexA {
		t.Fatalf("embedded burn-in PGS key invalid or collided with plain slot: ok=%t hex=%q", okBurnPGS, hexBurnPGS)
	}
	withBurnExtA := base
	withBurnExtA.Subtitle = transcode.SubtitlePlan{Mode: "burn", Codec: "srt", StreamIndex: 3, ExternalTag: "aaaa"}
	withBurnExtB := base
	withBurnExtB.Subtitle = transcode.SubtitlePlan{Mode: "burn", Codec: "srt", StreamIndex: 3, ExternalTag: "bbbb"}
	_, hexExtA, okExtA := hlsGeneratedWindowSharedKeyFor("item-1", "src-1", "etag-1", "id-1", withBurnExtA, "")
	_, hexExtB, okExtB := hlsGeneratedWindowSharedKeyFor("item-1", "src-1", "etag-1", "id-1", withBurnExtB, "")
	if !okExtA || !okExtB || hexExtA == hexExtB || hexExtA == hexBurnPGS || hexExtA == hexA {
		t.Fatalf("external burn-in tag keys collided: extA=%q extB=%q pgs=%q plain=%q", hexExtA, hexExtB, hexBurnPGS, hexA)
	}
	// Non-burn subtitle modes remain ineligible.
	withNonBurn := base
	withNonBurn.Subtitle = transcode.SubtitlePlan{Mode: "hls", Codec: "srt", StreamIndex: 3}
	if _, _, ok := hlsGeneratedWindowSharedKeyFor("item-1", "src-1", "etag-1", "id-1", withNonBurn, ""); ok {
		t.Fatal("non-burn subtitle mode was unexpectedly accepted")
	}

	// Different source identity or slot number must produce a distinct key.
	_, hexDiffSrc, okDiffSrc := hlsGeneratedWindowSharedKeyFor("item-1", "src-1", "etag-1", "id-2", base, "")
	if !okDiffSrc || hexDiffSrc == hexA {
		t.Fatal("different source identity collided with existing shared key")
	}
	_, hexDiffSlot, okDiffSlot := hlsGeneratedWindowSharedKeyFor("item-1", "src-1", "etag-1", "id-1", sharedCacheTestPlan(16, "mpegts"), "")
	if !okDiffSlot || hexDiffSlot == hexA {
		t.Fatal("different slot number collided with existing shared key")
	}
}

func TestGeneratedWindowSharedCacheSingleflightRefcountAndInvalidation(t *testing.T) {
	tmpRoot := t.TempDir()
	fakeCacheDir := filepath.Join(tmpRoot, "transcode")
	if err := os.MkdirAll(fakeCacheDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cache := newHLSGeneratedWindowSharedCache(fakeCacheDir, 16<<20)
	t.Cleanup(func() { cache.close(context.Background()) })

	plan := sharedCacheTestPlan(5, "mpegts")
	key, keyHex, ok := hlsGeneratedWindowSharedKeyFor("item-1", "src-1", "etag-1", "id-1", plan, "")
	if !ok {
		t.Fatal("failed to construct shared key")
	}

	// Leader acquires flight; concurrent waiter must block until leader publishes.
	entry, flight, coalesced, handedOff, err := cache.acquireOrWait(context.Background(), nil, key)
	if err != nil || entry != nil || flight == nil || coalesced || handedOff {
		t.Fatalf("unexpected leader acquisition: entry=%v flight=%v coalesced=%v handedOff=%v err=%v", entry, flight, coalesced, handedOff, err)
	}

	var waiterEntry *hlsGeneratedWindowSharedEntry
	var waiterCoalesced bool
	var waiterErr error
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		waiterEntry, _, waiterCoalesced, _, waiterErr = cache.acquireOrWait(context.Background(), nil, key)
	}()

	// Create a fake completed job output file and publish via hardlink.
	jobDir := filepath.Join(fakeCacheDir, "job-1")
	if err := os.MkdirAll(jobDir, 0o700); err != nil {
		t.Fatal(err)
	}
	segName := "segment-000005.ts"
	segPath := filepath.Join(jobDir, segName)
	payload := []byte("GobySharedWindowTestSegmentBytes0123456789")
	if err := os.WriteFile(segPath, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	binding := hlsGeneratedWindowBinding{
		plan:          plan,
		artifactName:  segName,
		artifactNames: [transcode.MaxHLSRenditions]string{segName},
	}
	published, pubErr := cache.publish(key, keyHex, binding, jobDir, nil)
	cache.finishInflight(key, flight)
	if pubErr != nil || published == nil {
		t.Fatalf("publish failed: entry=%v err=%v", published, pubErr)
	}

	wg.Wait()
	if waiterErr != nil || waiterEntry == nil || !waiterCoalesced || waiterEntry.keyHex != keyHex {
		t.Fatalf("waiter did not coalesce onto published entry: entry=%v coalesced=%v err=%v", waiterEntry, waiterCoalesced, waiterErr)
	}

	// Removing User A's private job dir must leave the shared hardlink readable.
	if err := os.RemoveAll(jobDir); err != nil {
		t.Fatal(err)
	}
	reader, err := cache.open(keyHex, published.generation, segName, published.binding.artifactIdentity)
	if err != nil {
		t.Fatalf("open shared artifact after source job removal failed: %v", err)
	}

	// Invalidating the source while a reader is open must keep the directory
	// alive until the reader closes, then delete it immediately.
	publishedDir := published.dir
	cache.invalidateSource("item-1", "src-1")
	if cache.has(key) {
		t.Fatal("invalidated source remained visible in cache")
	}
	if _, err := os.Stat(publishedDir); err != nil {
		t.Fatalf("pinned shared artifact directory was removed while reader remained open: %v", err)
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(publishedDir); !os.IsNotExist(err) {
		t.Fatalf("evicted shared artifact directory survived final reader close: %v", err)
	}

	// Closing the cache removes its ephemeral root directory cleanly.
	sharedRoot := cache.root
	cache.close(context.Background())
	if sharedRoot != "" {
		if _, err := os.Stat(sharedRoot); !os.IsNotExist(err) {
			t.Fatalf("shared cache root directory survived close: %v", err)
		}
	}
}

func TestGeneratedWindowSharedCacheLRUEvictionRespectsBounds(t *testing.T) {
	tmpRoot := t.TempDir()
	fakeCacheDir := filepath.Join(tmpRoot, "transcode")
	if err := os.MkdirAll(fakeCacheDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cache := newHLSGeneratedWindowSharedCache(fakeCacheDir, 1024)
	cache.maxEntries = 2
	cache.maxBytes = 200
	now := time.Now()
	cache.now = func() time.Time { return now }
	t.Cleanup(func() { cache.close(context.Background()) })

	publishSlot := func(number int) (hlsGeneratedWindowSharedKey, string) {
		t.Helper()
		now = now.Add(time.Second)
		plan := sharedCacheTestPlan(number, "mpegts")
		key, keyHex, ok := hlsGeneratedWindowSharedKeyFor("item-lru", "src-1", "etag-1", "id-1", plan, "")
		if !ok {
			t.Fatal("invalid key")
		}
		jobDir := filepath.Join(fakeCacheDir, "job-"+keyHex[:8])
		if err := os.MkdirAll(jobDir, 0o700); err != nil {
			t.Fatal(err)
		}
		segName := "segment-000000.ts"
		if err := os.WriteFile(filepath.Join(jobDir, segName), make([]byte, 80), 0o600); err != nil {
			t.Fatal(err)
		}
		binding := hlsGeneratedWindowBinding{
			plan:          plan,
			artifactName:  segName,
			artifactNames: [transcode.MaxHLSRenditions]string{segName},
		}
		entry, err := cache.publish(key, keyHex, binding, jobDir, nil)
		if err != nil || entry == nil {
			t.Fatalf("publish slot %d failed: %v", number, err)
		}
		return key, entry.dir
	}

	k0, dir0 := publishSlot(0)
	k1, _ := publishSlot(1)
	k2, _ := publishSlot(2)

	if cache.has(k0) || !cache.has(k1) || !cache.has(k2) {
		t.Fatalf("LRU eviction kept wrong entries: k0=%t k1=%t k2=%t", cache.has(k0), cache.has(k1), cache.has(k2))
	}
	if _, err := os.Stat(dir0); !os.IsNotExist(err) {
		t.Fatalf("evicted LRU entry directory was not removed: %v", err)
	}
	if cache.cachedBytes() != 160 {
		t.Fatalf("cachedBytes = %d, want 160", cache.cachedBytes())
	}
}

func TestGeneratedWindowSharedCacheLeaderAbortHandoff(t *testing.T) {
	tmpRoot := t.TempDir()
	fakeCacheDir := filepath.Join(tmpRoot, "transcode")
	if err := os.MkdirAll(fakeCacheDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cache := newHLSGeneratedWindowSharedCache(fakeCacheDir, 16<<20)
	t.Cleanup(func() { cache.close(context.Background()) })

	plan := sharedCacheTestPlan(7, "mpegts")
	key, _, ok := hlsGeneratedWindowSharedKeyFor("item-handoff", "src-1", "etag-1", "id-1", plan, "")
	if !ok {
		t.Fatal("failed to construct shared key")
	}
	existing, leaderFlight, active := cache.tryClaimInflight(key)
	if existing != nil || leaderFlight == nil || active != nil {
		t.Fatalf("leader did not claim inflight: existing=%v flight=%v active=%v", existing, leaderFlight, active)
	}

	var waiterEntry *hlsGeneratedWindowSharedEntry
	var waiterCoalesced, waiterHandedOff bool
	var waiterErr error
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		waiterEntry, waiterCoalesced, waiterHandedOff, waiterErr = cache.lookupOrWait(context.Background(), nil, key)
	}()

	// Leader cancels/fails without publishing -> waiter wakes with handedOff=true
	// and can cleanly claim leadership on its own quota/FD.
	time.Sleep(15 * time.Millisecond)
	cache.finishInflight(key, leaderFlight)
	wg.Wait()
	if waiterErr != nil || waiterEntry != nil || waiterCoalesced || !waiterHandedOff {
		t.Fatalf("waiter did not receive clean leader handoff: entry=%v coalesced=%t handedOff=%t err=%v", waiterEntry, waiterCoalesced, waiterHandedOff, waiterErr)
	}
	existing2, newFlight, active2 := cache.tryClaimInflight(key)
	if existing2 != nil || newFlight == nil || active2 != nil {
		t.Fatalf("handed-off waiter could not claim new leadership: existing=%v flight=%v active=%v", existing2, newFlight, active2)
	}
	cache.finishInflight(key, newFlight)
}

func TestGeneratedWindowSharedCacheGenerationMismatchAndCorruptSelfHeal(t *testing.T) {
	tmpRoot := t.TempDir()
	fakeCacheDir := filepath.Join(tmpRoot, "transcode")
	if err := os.MkdirAll(fakeCacheDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cache := newHLSGeneratedWindowSharedCache(fakeCacheDir, 16<<20)
	t.Cleanup(func() { cache.close(context.Background()) })

	plan := sharedCacheTestPlan(9, "mpegts")
	key, keyHex, ok := hlsGeneratedWindowSharedKeyFor("item-gen", "src-1", "etag-1", "id-1", plan, "")
	if !ok {
		t.Fatal("failed to construct shared key")
	}
	segName := "segment-000009.ts"
	publish := func(payload string) *hlsGeneratedWindowSharedEntry {
		jobDir := filepath.Join(fakeCacheDir, "job-"+randomSharedSuffix())
		if err := os.MkdirAll(jobDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(jobDir, segName), []byte(payload), 0o600); err != nil {
			t.Fatal(err)
		}
		binding := hlsGeneratedWindowBinding{plan: plan, artifactName: segName, artifactNames: [transcode.MaxHLSRenditions]string{segName}}
		entry, err := cache.publish(key, keyHex, binding, jobDir, nil)
		if err != nil || entry == nil {
			t.Fatalf("publish failed: entry=%v err=%v", entry, err)
		}
		return entry
	}

	gen1 := publish("generation-one-bytes")
	cache.invalidateSource("item-gen", "src-1")
	gen2 := publish("generation-two-bytes")
	if gen2.generation <= gen1.generation {
		t.Fatalf("republished generation did not advance: gen1=%d gen2=%d", gen1.generation, gen2.generation)
	}

	// Opening with stale gen1 must return ErrOutputUnavailable (cache miss)
	// WITHOUT evicting the healthy gen2 entry.
	if _, err := cache.open(keyHex, gen1.generation, segName, gen1.binding.artifactIdentity); err != transcode.ErrOutputUnavailable {
		t.Fatalf("stale generation open err = %v, want ErrOutputUnavailable", err)
	}
	if !cache.has(key) {
		t.Fatal("stale generation open evicted the healthy newer generation")
	}

	// Removing gen2's underlying file and opening gen2 must self-heal by
	// evicting the broken gen2 entry immediately.
	if err := os.Remove(filepath.Join(gen2.dir, segName)); err != nil {
		t.Fatal(err)
	}
	if _, err := cache.open(keyHex, gen2.generation, segName, gen2.binding.artifactIdentity); err != transcode.ErrOutputUnavailable {
		t.Fatalf("corrupt current generation open err = %v, want ErrOutputUnavailable", err)
	}
	if cache.has(key) {
		t.Fatal("corrupt current generation remained indexed after failed open")
	}
}
