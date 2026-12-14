package playback

import (
	"sync"
	"testing"
	"time"
)

func TestDecisionLogNilSafety(t *testing.T) {
	var log *DecisionLog
	log.Record(DecisionTrace{ItemID: 1, Tier: TierDirectPlay})

	recent := log.Recent(10)
	if len(recent) != 0 {
		t.Fatalf("expected empty recent slice on nil log, got %d", len(recent))
	}
	sum := log.Summary()
	if sum.TotalPlans != 0 || len(sum.ByTier) != 0 || len(sum.ByReason) != 0 {
		t.Fatalf("expected zero summary on nil log, got %+v", sum)
	}
}

func TestDecisionLogRingWrapAroundAndOrdering(t *testing.T) {
	log := NewDecisionLog(3)
	base := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)

	tiers := []DeliveryTier{
		TierDirectPlay,
		TierCMAFRemux,
		TierDemuxedHybrid,
		TierWindowTranscode,
		TierWindowTranscode,
	}
	reasons := []string{
		"",
		"",
		"audio_codec_incompatible",
		"subtitle_burn_in",
		"video_incompatible_or_bitrate",
	}

	for i := 0; i < 5; i++ {
		log.Record(DecisionTrace{
			Timestamp:       base.Add(time.Duration(i) * time.Second),
			Protocol:        "native",
			ItemID:          int64(100 + i),
			AssetID:         int64(200 + i),
			Tier:            tiers[i],
			TranscodeReason: reasons[i],
		})
	}

	// Ring capacity is 3 -> should retain items 104, 103, 102 in newest-first order.
	all := log.Recent(0)
	if len(all) != 3 {
		t.Fatalf("expected 3 buffered traces, got %d", len(all))
	}
	wantIDs := []int64{104, 103, 102}
	for i, want := range wantIDs {
		if all[i].ItemID != want {
			t.Fatalf("all[%d].ItemID = %d, want %d", i, all[i].ItemID, want)
		}
	}

	// Limit smaller than buffered count.
	top2 := log.Recent(2)
	if len(top2) != 2 || top2[0].ItemID != 104 || top2[1].ItemID != 103 {
		t.Fatalf("unexpected top2: %+v", top2)
	}

	// Limit larger than buffered count.
	top10 := log.Recent(10)
	if len(top10) != 3 {
		t.Fatalf("expected 3 traces for limit=10, got %d", len(top10))
	}

	// Summary retains cumulative totals across evicted entries.
	sum := log.Summary()
	if sum.TotalPlans != 5 {
		t.Fatalf("TotalPlans = %d, want 5", sum.TotalPlans)
	}
	if sum.ByTier[string(TierDirectPlay)] != 1 ||
		sum.ByTier[string(TierCMAFRemux)] != 1 ||
		sum.ByTier[string(TierDemuxedHybrid)] != 1 ||
		sum.ByTier[string(TierWindowTranscode)] != 2 {
		t.Fatalf("unexpected ByTier counts: %+v", sum.ByTier)
	}
	if sum.ByReason["audio_codec_incompatible"] != 1 ||
		sum.ByReason["subtitle_burn_in"] != 1 ||
		sum.ByReason["video_incompatible_or_bitrate"] != 1 ||
		len(sum.ByReason) != 3 {
		t.Fatalf("unexpected ByReason counts: %+v", sum.ByReason)
	}

	// Mutating returned summary maps must not affect internal counters.
	sum.ByTier[string(TierDirectPlay)] = 999
	sum.ByReason["tampered"] = 1
	fresh := log.Summary()
	if fresh.ByTier[string(TierDirectPlay)] != 1 {
		t.Fatalf("internal ByTier mutated via returned map: %+v", fresh.ByTier)
	}
	if _, leaked := fresh.ByReason["tampered"]; leaked {
		t.Fatalf("internal ByReason mutated via returned map: %+v", fresh.ByReason)
	}
}

func TestDecisionLogDefaultCapacity(t *testing.T) {
	log := NewDecisionLog(0)
	for i := 0; i < DefaultDecisionLogCapacity+20; i++ {
		log.Record(DecisionTrace{ItemID: int64(i + 1), Tier: TierDirectPlay})
	}
	all := log.Recent(-1)
	if len(all) != DefaultDecisionLogCapacity {
		t.Fatalf("expected default capacity %d, got %d", DefaultDecisionLogCapacity, len(all))
	}
	if all[0].ItemID != int64(DefaultDecisionLogCapacity+20) {
		t.Fatalf("newest item = %d, want %d", all[0].ItemID, DefaultDecisionLogCapacity+20)
	}
	if sum := log.Summary(); sum.TotalPlans != int64(DefaultDecisionLogCapacity+20) {
		t.Fatalf("TotalPlans = %d, want %d", sum.TotalPlans, DefaultDecisionLogCapacity+20)
	}
}

func TestTraceFromPlan(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 30, 0, 0, time.UTC)
	desc := AssetDescriptor{
		AssetID:       7001,
		MediaRevision: 2,
		Container:     "mkv",
		BitrateBPS:    25_000_000,
		Video: &VideoStream{
			Index:    0,
			Codec:    "H265",
			Width:    3840,
			Height:   2160,
			BitDepth: 10,
			HDR:      true,
		},
		AudioStreams: []AudioStream{
			{Index: 1, Codec: "dts", Channels: 6, IsDefault: true},
		},
	}
	plan, err := Plan(PlanRequest{
		Asset: desc,
		Client: ClientCapability{
			Containers:       []string{"mp4"},
			VideoCodecs:      []string{"h264"},
			AudioCodecs:      []string{"aac"},
			MaxWidth:         1920,
			MaxHeight:        1080,
			MaxBitrateBPS:    8_000_000,
			MaxAudioChannels: 2,
		},
		AllowTranscode: true,
	})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}

	trace := TraceFromPlan("emby", 11, 22, 33, desc, plan, 1500*time.Microsecond, now)
	if trace.Protocol != "emby" || trace.UserID != 11 || trace.SessionID != 22 || trace.ItemID != 33 || trace.AssetID != 7001 {
		t.Fatalf("unexpected identity fields: %+v", trace)
	}
	if trace.Timestamp != now {
		t.Fatalf("Timestamp = %v, want %v", trace.Timestamp, now)
	}
	if trace.Tier != TierWindowTranscode || trace.TranscodeReason != "video_incompatible_or_bitrate" {
		t.Fatalf("unexpected tier/reason: %+v", trace)
	}
	if trace.SourceVideoCodec != "hevc" || trace.SourceWidth != 3840 || trace.SourceHeight != 2160 || !trace.SourceHDR {
		t.Fatalf("unexpected source video fields: %+v", trace)
	}
	if trace.TargetVideoCodec != "h264" || trace.TargetWidth != 1920 || trace.TargetHeight != 1080 ||
		trace.TargetBitrateBPS != 8_000_000 || trace.TargetAudioCodec != "aac" ||
		trace.TargetBitDepth != 8 || !trace.ToneMapSDR {
		t.Fatalf("unexpected target fields: %+v", trace)
	}
	if trace.PlanDurationUS != 1500 {
		t.Fatalf("PlanDurationUS = %d, want 1500", trace.PlanDurationUS)
	}
}

func TestDecisionLogConcurrentRace(t *testing.T) {
	log := NewDecisionLog(32)
	const (
		writers   = 8
		perWriter = 100
		readers   = 4
	)

	var wg sync.WaitGroup
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < perWriter; i++ {
				tier := TierDirectPlay
				reason := ""
				if i%3 == 0 {
					tier = TierDemuxedHybrid
					reason = "audio_codec_incompatible"
				}
				log.Record(DecisionTrace{
					Timestamp:       time.Now().UTC(),
					Protocol:        "native",
					UserID:          int64(id + 1),
					ItemID:          int64(id*1000 + i),
					Tier:            tier,
					TranscodeReason: reason,
				})
			}
		}(w)
	}

	stop := make(chan struct{})
	var readWG sync.WaitGroup
	for r := 0; r < readers; r++ {
		readWG.Add(1)
		go func() {
			defer readWG.Done()
			for {
				select {
				case <-stop:
					return
				default:
					_ = log.Recent(10)
					_ = log.Summary()
				}
			}
		}()
	}

	wg.Wait()
	close(stop)
	readWG.Wait()

	sum := log.Summary()
	if sum.TotalPlans != writers*perWriter {
		t.Fatalf("TotalPlans = %d, want %d", sum.TotalPlans, writers*perWriter)
	}
	if got := len(log.Recent(0)); got != 32 {
		t.Fatalf("buffered count = %d, want 32", got)
	}
}

func TestNodeLocalDeliveryObservationsDoNotCrossIntentsOrEviction(t *testing.T) {
	log := NewDecisionLog(2)
	for _, rev := range []int64{1, 2} {
		log.Record(DecisionTrace{PlaybackID: 12, AssetID: 42, IntentRevision: rev})
	}
	log.Observe(12, 2, 42, "remux", "", false)
	log.Observe(12, 2, 42, "", "raw audio", false)
	log.Observe(12, 1, 42, "file", "", true)
	log.Observe(12, 2, 99, "transcode", "", true)
	traces := log.Recent(2)
	if traces[0].VideoRoute != "remux" || traces[0].AudioRoute != "raw audio" || traces[0].Presented || !traces[1].Presented {
		t.Fatalf("misattributed trace: %+v", traces)
	}
	log.Record(DecisionTrace{PlaybackID: 13, AssetID: 42, IntentRevision: 1})
	log.Observe(12, 1, 42, "transcode", "", true)
	if log.Recent(1)[0].VideoRoute != "" || len(log.byInstance) != 2 {
		t.Fatal("expired observation mutated a new slot")
	}
}
