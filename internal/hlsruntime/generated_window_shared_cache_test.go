package hlsruntime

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

type testSharedBinding struct {
	plan             transcode.Plan
	producerID       string
	sharedKey        string
	sharedGen        uint64
	artifactName     string
	artifactIdentity string
}

func generatedWindowSharedKeyFor(itemID, sourceID, sourceStamp, sourceIdentity string, plan transcode.Plan, ffmpeg string) (GeneratedWindowSharedKey, string, bool) {
	key, ok := GeneratedWindowSharedLookupKeyFor(itemID, sourceID, sourceStamp, sourceIdentity, plan, ffmpeg)
	if !ok {
		return GeneratedWindowSharedKey{}, "", false
	}
	digest, ok := key.HexDigest()
	if !ok {
		return GeneratedWindowSharedKey{}, "", false
	}
	return key, digest, true
}

func acquireOrWait[T any](c *GeneratedWindowSharedCache[T], ctx, sessionCtx context.Context, key GeneratedWindowSharedKey) (entry *GeneratedWindowSharedEntry[T], flight *GeneratedWindowSharedInflight, coalesced, handedOff bool, err error) {
	if c == nil {
		return nil, nil, false, false, nil
	}
	waited := false
	for {
		existing, waitedNow, handoffNow, waitErr := c.LookupOrWait(ctx, sessionCtx, key)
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
		existing, claimed, active := c.TryClaimInflight(key)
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
		if waitErr := WaitSharedInflight(ctx, sessionCtx, active.Done()); waitErr != nil {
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
	keyA, hexA, okA := generatedWindowSharedKeyFor("item-1", "src-1", "etag-1", "id-1", base, "")
	if !okA || hexA == "" {
		t.Fatal("eligible V3 slot plan was rejected")
	}

	// Sidecar subtitle metadata and transient seek candidates must canonicalize
	// to the exact same shared key.
	withSidecar := base
	withSidecar.HLS.Subtitles = transcode.HLSSubtitlePlan{Count: 1}
	withSidecar.VideoSeekCandidate = "seek-hint-a"
	withSidecar.VideoCopySeekCandidate = "copy-hint-a"
	keyB, hexB, okB := generatedWindowSharedKeyFor("item-1", "src-1", "etag-1", "id-1", withSidecar, "")
	if !okB || keyA != keyB || hexA != hexB {
		t.Fatalf("sidecar/seek hints changed canonical shared key: %q vs %q", hexA, hexB)
	}

	// Embedded and external subtitle burn-in slots are eligible and must stay
	// isolated from non-burn-in slots and from different tracks/tags.
	withBurnPGS := base
	withBurnPGS.Subtitle = transcode.SubtitlePlan{Mode: "burn", Codec: "hdmv_pgs_subtitle", StreamIndex: 2}
	_, hexBurnPGS, okBurnPGS := generatedWindowSharedKeyFor("item-1", "src-1", "etag-1", "id-1", withBurnPGS, "")
	if !okBurnPGS || hexBurnPGS == "" || hexBurnPGS == hexA {
		t.Fatalf("embedded burn-in PGS key invalid or collided with plain slot: ok=%t hex=%q", okBurnPGS, hexBurnPGS)
	}
	withBurnExtA := base
	withBurnExtA.Subtitle = transcode.SubtitlePlan{Mode: "burn", Codec: "srt", StreamIndex: 3, ExternalTag: "aaaa"}
	withBurnExtB := base
	withBurnExtB.Subtitle = transcode.SubtitlePlan{Mode: "burn", Codec: "srt", StreamIndex: 3, ExternalTag: "bbbb"}
	_, hexExtA, okExtA := generatedWindowSharedKeyFor("item-1", "src-1", "etag-1", "id-1", withBurnExtA, "")
	_, hexExtB, okExtB := generatedWindowSharedKeyFor("item-1", "src-1", "etag-1", "id-1", withBurnExtB, "")
	if !okExtA || !okExtB || hexExtA == hexExtB || hexExtA == hexBurnPGS || hexExtA == hexA {
		t.Fatalf("external burn-in tag keys collided: extA=%q extB=%q pgs=%q plain=%q", hexExtA, hexExtB, hexBurnPGS, hexA)
	}
	// Non-burn subtitle modes remain ineligible.
	withNonBurn := base
	withNonBurn.Subtitle = transcode.SubtitlePlan{Mode: "hls", Codec: "srt", StreamIndex: 3}
	if _, _, ok := generatedWindowSharedKeyFor("item-1", "src-1", "etag-1", "id-1", withNonBurn, ""); ok {
		t.Fatal("non-burn subtitle mode was unexpectedly accepted")
	}

	// Different source identity or slot number must produce a distinct key.
	_, hexDiffSrc, okDiffSrc := generatedWindowSharedKeyFor("item-1", "src-1", "etag-1", "id-2", base, "")
	if !okDiffSrc || hexDiffSrc == hexA {
		t.Fatal("different source identity collided with existing shared key")
	}
	_, hexDiffSlot, okDiffSlot := generatedWindowSharedKeyFor("item-1", "src-1", "etag-1", "id-1", sharedCacheTestPlan(16, "mpegts"), "")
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
	cache := NewGeneratedWindowSharedCache[testSharedBinding](fakeCacheDir, 16<<20)
	t.Cleanup(func() { cache.Close(context.Background()) })

	plan := sharedCacheTestPlan(5, "mpegts")
	key, keyHex, ok := generatedWindowSharedKeyFor("item-1", "src-1", "etag-1", "id-1", plan, "")
	if !ok {
		t.Fatal("failed to construct shared key")
	}

	// Leader acquires flight; concurrent waiter must block until leader publishes.
	entry, flight, coalesced, handedOff, err := acquireOrWait(cache, context.Background(), nil, key)
	if err != nil || entry != nil || flight == nil || coalesced || handedOff {
		t.Fatalf("unexpected leader acquisition: entry=%v flight=%v coalesced=%v handedOff=%v err=%v", entry, flight, coalesced, handedOff, err)
	}

	var waiterEntry *GeneratedWindowSharedEntry[testSharedBinding]
	var waiterCoalesced bool
	var waiterErr error
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		waiterEntry, _, waiterCoalesced, _, waiterErr = acquireOrWait(cache, context.Background(), nil, key)
	}()

	// Create a fake completed job output file and publish.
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
	published, pubErr := cache.Publish(key, keyHex, []string{segName}, jobDir, nil, func(meta SharedPublishMeta) testSharedBinding {
		return testSharedBinding{
			plan:             plan,
			producerID:       meta.ProducerID,
			sharedKey:        meta.KeyHex,
			sharedGen:        meta.Generation,
			artifactName:     segName,
			artifactIdentity: meta.Identities[segName],
		}
	})
	cache.FinishInflight(key, flight)
	if pubErr != nil || published == nil {
		t.Fatalf("Publish failed: entry=%v err=%v", published, pubErr)
	}

	wg.Wait()
	if waiterErr != nil || waiterEntry == nil || !waiterCoalesced || waiterEntry.KeyHex() != keyHex {
		t.Fatalf("waiter did not coalesce onto published entry: entry=%v coalesced=%v err=%v", waiterEntry, waiterCoalesced, waiterErr)
	}

	// Removing User A's private job dir must leave the shared copy readable.
	if err := os.RemoveAll(jobDir); err != nil {
		t.Fatal(err)
	}
	reader, err := cache.Open(keyHex, published.Generation(), segName, published.Payload().artifactIdentity)
	if err != nil {
		t.Fatalf("Open shared artifact after source job removal failed: %v", err)
	}

	// Invalidating the source while a reader is open must keep the directory
	// alive until the reader closes, then delete it immediately.
	publishedDir := published.dir
	cache.InvalidateSource("item-1", "src-1")
	if cache.Has(key) {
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
	cache.Close(context.Background())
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
	cache := NewGeneratedWindowSharedCache[testSharedBinding](fakeCacheDir, 1024)
	cache.maxEntries = 2
	cache.maxBytes = 200
	now := time.Now()
	cache.now = func() time.Time { return now }
	t.Cleanup(func() { cache.Close(context.Background()) })

	publishSlot := func(number int) (GeneratedWindowSharedKey, string) {
		t.Helper()
		now = now.Add(time.Second)
		plan := sharedCacheTestPlan(number, "mpegts")
		key, keyHex, ok := generatedWindowSharedKeyFor("item-lru", "src-1", "etag-1", "id-1", plan, "")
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
		entry, err := cache.Publish(key, keyHex, []string{segName}, jobDir, nil, func(meta SharedPublishMeta) testSharedBinding {
			return testSharedBinding{plan: plan, artifactName: segName, artifactIdentity: meta.Identities[segName]}
		})
		if err != nil || entry == nil {
			t.Fatalf("Publish slot %d failed: %v", number, err)
		}
		return key, entry.dir
	}

	k0, dir0 := publishSlot(0)
	k1, _ := publishSlot(1)
	k2, _ := publishSlot(2)

	if cache.Has(k0) || !cache.Has(k1) || !cache.Has(k2) {
		t.Fatalf("LRU eviction kept wrong entries: k0=%t k1=%t k2=%t", cache.Has(k0), cache.Has(k1), cache.Has(k2))
	}
	if _, err := os.Stat(dir0); !os.IsNotExist(err) {
		t.Fatalf("evicted LRU entry directory was not removed: %v", err)
	}
	if cache.CachedBytes() != 160 {
		t.Fatalf("CachedBytes = %d, want 160", cache.CachedBytes())
	}
}

func TestGeneratedWindowSharedCacheLeaderAbortHandoff(t *testing.T) {
	tmpRoot := t.TempDir()
	fakeCacheDir := filepath.Join(tmpRoot, "transcode")
	if err := os.MkdirAll(fakeCacheDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cache := NewGeneratedWindowSharedCache[testSharedBinding](fakeCacheDir, 16<<20)
	t.Cleanup(func() { cache.Close(context.Background()) })

	plan := sharedCacheTestPlan(7, "mpegts")
	key, _, ok := generatedWindowSharedKeyFor("item-handoff", "src-1", "etag-1", "id-1", plan, "")
	if !ok {
		t.Fatal("failed to construct shared key")
	}
	existing, leaderFlight, active := cache.TryClaimInflight(key)
	if existing != nil || leaderFlight == nil || active != nil {
		t.Fatalf("leader did not claim inflight: existing=%v flight=%v active=%v", existing, leaderFlight, active)
	}

	var waiterEntry *GeneratedWindowSharedEntry[testSharedBinding]
	var waiterCoalesced, waiterHandedOff bool
	var waiterErr error
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		waiterEntry, waiterCoalesced, waiterHandedOff, waiterErr = cache.LookupOrWait(context.Background(), nil, key)
	}()

	// Leader cancels/fails without publishing -> waiter wakes with handedOff=true
	// and can cleanly claim leadership on its own quota/FD.
	time.Sleep(15 * time.Millisecond)
	cache.FinishInflight(key, leaderFlight)
	wg.Wait()
	if waiterErr != nil || waiterEntry != nil || waiterCoalesced || !waiterHandedOff {
		t.Fatalf("waiter did not receive clean leader handoff: entry=%v coalesced=%t handedOff=%t err=%v", waiterEntry, waiterCoalesced, waiterHandedOff, waiterErr)
	}
	existing2, newFlight, active2 := cache.TryClaimInflight(key)
	if existing2 != nil || newFlight == nil || active2 != nil {
		t.Fatalf("handed-off waiter could not claim new leadership: existing=%v flight=%v active=%v", existing2, newFlight, active2)
	}
	cache.FinishInflight(key, newFlight)
}

func TestGeneratedWindowSharedCacheGenerationMismatchAndCorruptSelfHeal(t *testing.T) {
	tmpRoot := t.TempDir()
	fakeCacheDir := filepath.Join(tmpRoot, "transcode")
	if err := os.MkdirAll(fakeCacheDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cache := NewGeneratedWindowSharedCache[testSharedBinding](fakeCacheDir, 16<<20)
	t.Cleanup(func() { cache.Close(context.Background()) })

	plan := sharedCacheTestPlan(9, "mpegts")
	key, keyHex, ok := generatedWindowSharedKeyFor("item-gen", "src-1", "etag-1", "id-1", plan, "")
	if !ok {
		t.Fatal("failed to construct shared key")
	}
	segName := "segment-000009.ts"
	publish := func(payload string) *GeneratedWindowSharedEntry[testSharedBinding] {
		jobDir := filepath.Join(fakeCacheDir, "job-"+randomSharedSuffix())
		if err := os.MkdirAll(jobDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(jobDir, segName), []byte(payload), 0o600); err != nil {
			t.Fatal(err)
		}
		entry, err := cache.Publish(key, keyHex, []string{segName}, jobDir, nil, func(meta SharedPublishMeta) testSharedBinding {
			return testSharedBinding{plan: plan, artifactName: segName, artifactIdentity: meta.Identities[segName]}
		})
		if err != nil || entry == nil {
			t.Fatalf("Publish failed: entry=%v err=%v", entry, err)
		}
		return entry
	}

	gen1 := publish("generation-one-bytes")
	cache.InvalidateSource("item-gen", "src-1")
	gen2 := publish("generation-two-bytes")
	if gen2.Generation() <= gen1.Generation() {
		t.Fatalf("republished generation did not advance: gen1=%d gen2=%d", gen1.Generation(), gen2.Generation())
	}

	// Opening with stale gen1 must return ErrOutputUnavailable (cache miss)
	// WITHOUT evicting the healthy gen2 entry.
	if _, err := cache.Open(keyHex, gen1.Generation(), segName, gen1.Payload().artifactIdentity); err != transcode.ErrOutputUnavailable {
		t.Fatalf("stale generation Open err = %v, want ErrOutputUnavailable", err)
	}
	if !cache.Has(key) {
		t.Fatal("stale generation Open evicted the healthy newer generation")
	}

	// Removing gen2's underlying file and opening gen2 must self-heal by
	// evicting the broken gen2 entry immediately.
	if err := os.Remove(filepath.Join(gen2.dir, segName)); err != nil {
		t.Fatal(err)
	}
	if _, err := cache.Open(keyHex, gen2.Generation(), segName, gen2.Payload().artifactIdentity); err != transcode.ErrOutputUnavailable {
		t.Fatalf("corrupt current generation Open err = %v, want ErrOutputUnavailable", err)
	}
	if cache.Has(key) {
		t.Fatal("corrupt current generation remained indexed after failed Open")
	}
}
