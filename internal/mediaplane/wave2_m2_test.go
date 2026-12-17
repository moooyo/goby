package mediaplane

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/playback"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/segcache"
	"github.com/moooyo/goby/internal/platform/storage"
)

func TestWave2DecoupledTier3CrossAudioSegcacheSharingAndSubtitles(t *testing.T) {
	mp4Bytes := buildMultiGOPSyntheticAVMP4(4, 4, 1024, 256)
	memStore, err := storage.NewMemoryBackendFromMap(map[string][]byte{
		"movies/shared.mp4": mp4Bytes,
	})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	defer func() { _ = memStore.Close() }()

	blobStore := blob.NewMemoryStore()
	srtData := []byte("1\n00:00:01,000 --> 00:00:03,500\nHello world\n")
	subKey, _, err := blobStore.Put(context.Background(), bytes.NewReader(srtData))
	if err != nil {
		t.Fatalf("blob Put: %v", err)
	}

	segStore, err := segcache.NewRingStore(16<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	mockTC := &mockTranscodeProvider{nodeTag: "node-1"}

	svc, err := NewService(Config{
		Signer:       newTestSigner(t),
		Segments:     segStore,
		DerivedBlobs: blobStore,
		Transcoder:   mockTC,
		RemuxEngine:  newTestRemuxEngine(),
		Assets: &mapAssetResolver{
			assets: map[int64]AssetMeta{
				9501: {
					AssetID:       9501,
					LibraryID:     1,
					RelPath:       "movies/shared.mp4",
					FileSize:      int64(len(mp4Bytes)),
					Container:     "mp4",
					DurationMS:    16_000,
					MediaRevision: 1,
					Video:         &VideoTrackMeta{Index: 0, Codec: "hevc", Width: 3840, Height: 2160, BitDepth: 10},
					AudioTracks: []TrackMeta{
						{Index: 1, Codec: "aac", Language: "eng", Title: "English", Channels: 2, IsDefault: false},
						{Index: 2, Codec: "truehd", Language: "jpn", Title: "Japanese", Channels: 8, IsDefault: true},
					},
					Subtitles: []SubtitleMeta{
						{Index: 3, Codec: "srt", Language: "en", Title: "English", IsDefault: true, IsExternal: true, BlobKey: subKey},
					},
				},
			},
			backend: memStore,
		},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	assetDesc := playback.AssetDescriptor{
		AssetID:    9501,
		Container:  "mp4",
		DurationMS: 16_000,
		BitrateBPS: 30_000_000,
		Video:      &playback.VideoStream{Index: 0, Codec: "hevc", Width: 3840, Height: 2160, BitDepth: 10},
		AudioStreams: []playback.AudioStream{
			{Index: 1, Codec: "aac", Channels: 2, Language: "eng", IsDefault: false},
			{Index: 2, Codec: "truehd", Channels: 8, Language: "jpn", IsDefault: true},
		},
	}
	client := playback.ClientCapability{
		Containers:       []string{"mp4"},
		VideoCodecs:      []string{"h264"},
		AudioCodecs:      []string{"aac"},
		MaxWidth:         1920,
		MaxHeight:        1080,
		MaxBitrateBPS:    8_000_000,
		MaxAudioChannels: 2,
	}

	engIdx, jpnIdx := 1, 2
	planEng, err := playback.Plan(playback.PlanRequest{Asset: assetDesc, Client: client, PreferredAudioIdx: &engIdx, AllowTranscode: true})
	if err != nil {
		t.Fatalf("Plan(eng): %v", err)
	}
	planJpn, err := playback.Plan(playback.PlanRequest{Asset: assetDesc, Client: client, PreferredAudioIdx: &jpnIdx, AllowTranscode: true})
	if err != nil {
		t.Fatalf("Plan(jpn): %v", err)
	}
	if planEng.ProfileHash != planJpn.ProfileHash {
		t.Fatalf("English and Japanese sessions must share exact video ProfileHash: eng=%q jpn=%q", planEng.ProfileHash, planJpn.ProfileHash)
	}

	handler := svc.Handler()
	tokEng, _, _ := svc.MintAssetTicket(ticket.Claims{UserID: 1, SessionID: 101, AssetID: 9501, MediaRevision: 1, AllowTranscode: true}, time.Hour)
	tokJpn, _, _ := svc.MintAssetTicket(ticket.Claims{UserID: 2, SessionID: 202, AssetID: 9501, MediaRevision: 1, AllowTranscode: true}, time.Hour)

	// 1. Both users fetch master.m3u8 with their own audio_profile -> English gets a1 default (reusing Tier 1 Pure-Go /remux/audio-1/),
	//    Japanese gets a2 default; the incompatible TrueHD track uses the same audio profile as Native.
	recEngMaster := httptest.NewRecorder()
	handler.ServeHTTP(recEngMaster, httptest.NewRequest(http.MethodGet,
		fmt.Sprintf("/media/v1/assets/9501/transcode/%s/master.m3u8?ticket=%s&audio_profile=%s", planEng.ProfileHash, tokEng, planEng.AudioProfileHash), nil))
	if recEngMaster.Code != http.StatusOK {
		t.Fatalf("GET English master status=%d body=%s", recEngMaster.Code, recEngMaster.Body.String())
	}
	engMaster := recEngMaster.Body.String()
	if !strings.Contains(engMaster, `NAME="English",LANGUAGE="eng",DEFAULT=YES,AUTOSELECT=YES,CHANNELS="2",URI="/media/v1/assets/9501/remux/audio-1/main.m3u8`) {
		t.Fatalf("expected compatible AAC English track to reuse Tier 1 /remux/audio-1/ as DEFAULT=YES:\n%s", engMaster)
	}
	if !strings.Contains(engMaster, `NAME="Japanese",LANGUAGE="jpn",DEFAULT=NO,AUTOSELECT=YES,CHANNELS="2",URI="/media/v1/assets/9501/hybrid/audio-aac-c2-a2/audio/audio-2/main.m3u8`) {
		t.Fatalf("expected incompatible TrueHD Japanese track to route to Tier 2 audio-only transcode:\n%s", engMaster)
	}
	if !strings.Contains(engMaster, `#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID="subs",NAME="English",LANGUAGE="en",DEFAULT=YES`) ||
		!strings.Contains(engMaster, `SUBTITLES="subs"`) {
		t.Fatalf("expected WebVTT SUBTITLES group in Tier 3 master playlist:\n%s", engMaster)
	}

	for _, force := range []bool{false, true} {
		t.Run(fmt.Sprintf("signed_route_parity_force_%t", force), func(t *testing.T) {
			plan, err := playback.Plan(playback.PlanRequest{
				Asset: assetDesc, Client: client, PreferredAudioIdx: &engIdx, AllowTranscode: true, ForceTranscode: force,
			})
			if err != nil {
				t.Fatal(err)
			}
			principal := identity.Principal{SessionID: 101, User: identity.User{ID: 1, AllowTranscode: true}}
			claims := playback.BuildTicketClaims(principal, assetDesc.AssetID, 1, plan, true, AssetPrefix(assetDesc.AssetID))
			signed, _, err := svc.MintAssetTicket(claims, time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			masterURL := BuildStreamURL(assetDesc.AssetID, plan, signed, 2500)
			// An HLS request may choose presentation offsets, not a different negotiated audio profile.
			masterURL = strings.Replace(masterURL, plan.AudioProfileHash, "audio-opus-c6-a2", 1)
			master := fetchHLSBody(t, handler, masterURL)
			variants := parseMasterVariants(master)
			nativeVariants := playback.BuildVideoVariantLadder(assetDesc, plan)
			if len(variants) != len(nativeVariants) {
				t.Fatalf("HLS has %d variants, Native has %d", len(variants), len(nativeVariants))
			}
			for i, v := range nativeVariants {
				wantURL := TranscodeProfileBase(assetDesc.AssetID, v.ProfileHash) + "/video/main.m3u8?"
				if !strings.HasPrefix(resolveHLSURI(t, masterURL, variants[i].uri), wantURL) ||
					!strings.Contains(variants[i].streamInf, `CODECS="`+v.Codec+`,`) {
					t.Fatalf("HLS video %+v does not project Native %+v", variants[i], v)
				}
			}
			tracks := playback.FilterCMAFAudioTracks(assetDesc, plan, client)
			if len(tracks) != 2 || !tracks[0].IsDefault || strings.Contains(master, "audio-opus") {
				t.Fatalf("unexpected audio routes: %+v\n%s", tracks, master)
			}
			for _, audio := range tracks {
				base := AudioTrackBase(assetDesc.AssetID, audio)
				if !strings.Contains(master, `URI="`+base+`/main.m3u8?`) {
					t.Fatalf("HLS does not expose Native track %+v:\n%s", audio, master)
				}
				child := fetchHLSBody(t, handler, base+"/main.m3u8?ticket="+signed+"&start_ms=2500")
				if !strings.Contains(child, "#EXT-X-START:TIME-OFFSET=2.500,PRECISE=YES") {
					t.Fatalf("audio playlist lost resume position:\n%s", child)
				}
			}
		})
	}

	// 2. Fetch video seg/0.m4s for English session (cold miss -> 1 video transcode call),
	//    then fetch video seg/0.m4s for Japanese session -> MUST HIT SHARED SEGCACHE (0 additional transcode calls)!
	recVidEng := httptest.NewRecorder()
	handler.ServeHTTP(recVidEng, httptest.NewRequest(http.MethodGet,
		fmt.Sprintf("/media/v1/assets/9501/transcode/%s/video/seg/0.m4s?ticket=%s", planEng.ProfileHash, tokEng), nil))
	if recVidEng.Code != http.StatusOK {
		t.Fatalf("GET eng video seg/0.m4s status=%d", recVidEng.Code)
	}
	if mockTC.callCount() != 1 {
		t.Fatalf("expected 1 video transcode call on cold miss, got %d", mockTC.callCount())
	}

	recVidJpn := httptest.NewRecorder()
	handler.ServeHTTP(recVidJpn, httptest.NewRequest(http.MethodGet,
		fmt.Sprintf("/media/v1/assets/9501/transcode/%s/video/seg/0.m4s?ticket=%s", planJpn.ProfileHash, tokJpn), nil))
	if recVidJpn.Code != http.StatusOK {
		t.Fatalf("GET jpn video seg/0.m4s status=%d", recVidJpn.Code)
	}
	if mockTC.callCount() != 1 {
		t.Fatalf("expected Japanese session to hit shared video segcache (still 1 call), got %d", mockTC.callCount())
	}
	if !bytes.Equal(recVidEng.Body.Bytes(), recVidJpn.Body.Bytes()) {
		t.Fatalf("shared video seg/0.m4s bytes differed between English and Japanese sessions")
	}

	// 3. Verify WebVTT HLS subtitle playlist + sub.vtt endpoint work end-to-end.
	recSubPl := httptest.NewRecorder()
	handler.ServeHTTP(recSubPl, httptest.NewRequest(http.MethodGet,
		fmt.Sprintf("/media/v1/assets/9501/sub/3/main.m3u8?ticket=%s", tokEng), nil))
	if recSubPl.Code != http.StatusOK || !strings.Contains(recSubPl.Body.String(), "sub.vtt?ticket="+tokEng) {
		t.Fatalf("GET sub/3/main.m3u8 status=%d body=%s", recSubPl.Code, recSubPl.Body.String())
	}
	recSubVTT := httptest.NewRecorder()
	handler.ServeHTTP(recSubVTT, httptest.NewRequest(http.MethodGet,
		fmt.Sprintf("/media/v1/assets/9501/sub/3/sub.vtt?ticket=%s", tokEng), nil))
	if recSubVTT.Code != http.StatusOK || !strings.Contains(recSubVTT.Body.String(), "WEBVTT") || !strings.Contains(recSubVTT.Body.String(), "Hello world") {
		t.Fatalf("GET sub/3/sub.vtt status=%d body=%s", recSubVTT.Code, recSubVTT.Body.String())
	}

	// 4. Verify Tier 2 ServeHybridMaster honors IsDefault==true on track 1 (does NOT force track 0 to DEFAULT=YES).
	recHyb := httptest.NewRecorder()
	handler.ServeHTTP(recHyb, httptest.NewRequest(http.MethodGet,
		fmt.Sprintf("/media/v1/assets/9501/hybrid/audio-aac-c2-an/master.m3u8?ticket=%s", tokEng), nil))
	if recHyb.Code != http.StatusOK {
		t.Fatalf("GET hybrid master status=%d body=%s", recHyb.Code, recHyb.Body.String())
	}
	hybBody := recHyb.Body.String()
	if !strings.Contains(hybBody, `NAME="English",LANGUAGE="eng",DEFAULT=NO`) ||
		!strings.Contains(hybBody, `NAME="Japanese",LANGUAGE="jpn",DEFAULT=YES`) {
		t.Fatalf("Tier 2 ServeHybridMaster must honor IsDefault==true on track 1:\n%s", hybBody)
	}

	// 5. Verify burn-in ticket with AllowedProfile=<videoProfile> STILL permits companion audio-only profile!
	burnTok, _, _ := svc.MintAssetTicket(ticket.Claims{
		UserID:         3,
		SessionID:      303,
		AssetID:        9501,
		MediaRevision:  1,
		AllowTranscode: true,
		AllowedProfile: planEng.ProfileHash,
	}, time.Hour)
	recAudioBurn := httptest.NewRecorder()
	handler.ServeHTTP(recAudioBurn, httptest.NewRequest(http.MethodGet,
		fmt.Sprintf("/media/v1/assets/9501/hybrid/audio-aac-c2-an/audio/audio-2/main.m3u8?ticket=%s", burnTok), nil))
	if recAudioBurn.Code != http.StatusOK {
		t.Fatalf("companion audio-only playlist during burn-in status=%d, want 200 (body=%s)", recAudioBurn.Code, recAudioBurn.Body.String())
	}
}

func TestWave2PlayableSegmentsWindowAcrossAllTiers(t *testing.T) {
	// Build a 60-second (15 x 4s GOP) synthetic MP4 representing a 2-episode file S01E01-E02.mp4.
	mp4Bytes := buildMultiGOPSyntheticAVMP4(15, 4, 512, 128)
	memStore, err := storage.NewMemoryBackendFromMap(map[string][]byte{
		"shows/S01E01-E02.mp4": mp4Bytes,
	})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	defer func() { _ = memStore.Close() }()

	blobStore := blob.NewMemoryStore()
	vttData := []byte("WEBVTT\n\n00:00:35.000 --> 00:00:38.000\nEpisode Two Line\n")
	subKey, _, err := blobStore.Put(context.Background(), bytes.NewReader(vttData))
	if err != nil {
		t.Fatalf("blob Put: %v", err)
	}

	mockTC := &mockTranscodeProvider{nodeTag: "win-node"}
	svc, err := NewService(Config{
		Signer:         newTestSigner(t),
		DerivedBlobs:   blobStore,
		Transcoder:     mockTC,
		GridDurationMS: 4000,
		RemuxEngine:    newTestRemuxEngine(),
		Assets: &mapAssetResolver{
			assets: map[int64]AssetMeta{
				9601: {
					AssetID:       9601,
					LibraryID:     1,
					RelPath:       "shows/S01E01-E02.mp4",
					FileSize:      int64(len(mp4Bytes)),
					Container:     "mp4",
					DurationMS:    60_000,
					MediaRevision: 1,
					Video:         &VideoTrackMeta{Index: 0, Codec: "h264", Width: 1920, Height: 1080, BitDepth: 8},
					AudioTracks:   []TrackMeta{{Index: 1, Codec: "aac", Language: "eng", Channels: 2, IsDefault: true}},
					Subtitles:     []SubtitleMeta{{Index: 2, Codec: "vtt", Language: "en", IsExternal: true, BlobKey: subKey}},
				},
			},
			backend: memStore,
		},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	handler := svc.Handler()
	ep1Tok, _, err := svc.MintAssetTicket(ticket.Claims{
		UserID: 1, SessionID: 1, AssetID: 9601, MediaRevision: 1,
		AllowTranscode: true, SegmentStartMS: 0, SegmentEndMS: 30_000,
	}, time.Hour)
	if err != nil {
		t.Fatalf("MintAssetTicket(ep1): %v", err)
	}
	ep2Tok, _, err := svc.MintAssetTicket(ticket.Claims{
		UserID: 1, SessionID: 2, AssetID: 9601, MediaRevision: 1,
		AllowTranscode: true, SegmentStartMS: 30_000, SegmentEndMS: 60_000,
	}, time.Hour)
	if err != nil {
		t.Fatalf("MintAssetTicket(ep2): %v", err)
	}

	// 1. Tier 3 Transcode playlist for [30000ms, 60000ms) MUST be 30.000s (8 segments: 7x 4s + 1x 2s), NOT 60s!
	recT3Pl := httptest.NewRecorder()
	handler.ServeHTTP(recT3Pl, httptest.NewRequest(http.MethodGet,
		"/media/v1/assets/9601/transcode/720p-h264-none-1280x720-b3000-c0-d8-tm0-an-sn/video/main.m3u8?ticket="+ep2Tok, nil))
	if recT3Pl.Code != http.StatusOK {
		t.Fatalf("GET T3 ep2 playlist status=%d body=%s", recT3Pl.Code, recT3Pl.Body.String())
	}
	plBody := recT3Pl.Body.String()
	if segCount := strings.Count(plBody, "#EXTINF:"); segCount != 8 {
		t.Fatalf("expected 8 segments (30s) in windowed T3 playlist, got %d:\n%s", segCount, plBody)
	}
	if !strings.Contains(plBody, "#EXTINF:2.000,\nseg/7.m4s") {
		t.Fatalf("expected 2.000s tail segment at seg/7.m4s for 30s window:\n%s", plBody)
	}

	// 2. Tier 3 seg/0.m4s for Ep2 MUST offset StartMS by 30000ms AND NOT collide with Ep1 seg/0.m4s in segcache!
	recEp1Seg0 := httptest.NewRecorder()
	handler.ServeHTTP(recEp1Seg0, httptest.NewRequest(http.MethodGet,
		"/media/v1/assets/9601/transcode/720p-h264-none-1280x720-b3000-c0-d8-tm0-an-sn/video/seg/0.m4s?ticket="+ep1Tok, nil))
	if recEp1Seg0.Code != http.StatusOK || !strings.Contains(recEp1Seg0.Body.String(), "start=0|dur=4000") {
		t.Fatalf("Ep1 T3 seg/0.m4s = (%d, %q), want start=0|dur=4000", recEp1Seg0.Code, recEp1Seg0.Body.String())
	}
	recEp2Seg0 := httptest.NewRecorder()
	handler.ServeHTTP(recEp2Seg0, httptest.NewRequest(http.MethodGet,
		"/media/v1/assets/9601/transcode/720p-h264-none-1280x720-b3000-c0-d8-tm0-an-sn/video/seg/0.m4s?ticket="+ep2Tok, nil))
	if recEp2Seg0.Code != http.StatusOK || !strings.Contains(recEp2Seg0.Body.String(), "start=30000|dur=4000") {
		t.Fatalf("Ep2 T3 seg/0.m4s = (%d, %q), want start=30000|dur=4000", recEp2Seg0.Code, recEp2Seg0.Body.String())
	}

	// 3. Tier 1 CMAF Remux playlist for [30000ms, 60000ms) slices natural-GOP segments (8 segments covering [28s..60s), NOT all 15)!
	recRemuxPl := httptest.NewRecorder()
	handler.ServeHTTP(recRemuxPl, httptest.NewRequest(http.MethodGet,
		"/media/v1/assets/9601/remux/video/main.m3u8?ticket="+ep2Tok, nil))
	if recRemuxPl.Code != http.StatusOK {
		t.Fatalf("GET Remux ep2 playlist status=%d body=%s", recRemuxPl.Code, recRemuxPl.Body.String())
	}
	if segCount := strings.Count(recRemuxPl.Body.String(), "#EXTINF:"); segCount != 8 {
		t.Fatalf("expected 8 natural-GOP segments covering [30s,60s), got %d:\n%s", segCount, recRemuxPl.Body.String())
	}
	recRemuxSeg0 := httptest.NewRecorder()
	handler.ServeHTTP(recRemuxSeg0, httptest.NewRequest(http.MethodGet,
		"/media/v1/assets/9601/remux/video/seg/0.m4s?ticket="+ep2Tok, nil))
	if recRemuxSeg0.Code != http.StatusOK {
		t.Fatalf("GET Remux ep2 seg/0.m4s status=%d", recRemuxSeg0.Code)
	}
	if tfdt, ok := firstTFDTBaseDecodeTime(extractFirstTopLevelBox(recRemuxSeg0.Body.Bytes(), "moof")); !ok || tfdt < 28_000 {
		t.Fatalf("expected Ep2 Remux seg/0.m4s tfdt >= 28000ms (offset to Ep2 window), got (%d, %v)", tfdt, ok)
	}

	// 4. Tier 2 Hybrid Audio playlist & segment for [30000ms, 60000ms) slices natural-GOP & offsets startMS!
	recHybPl := httptest.NewRecorder()
	handler.ServeHTTP(recHybPl, httptest.NewRequest(http.MethodGet,
		"/media/v1/assets/9601/hybrid/audio-aac-c2-an/audio/audio-1/main.m3u8?ticket="+ep2Tok, nil))
	if recHybPl.Code != http.StatusOK || strings.Count(recHybPl.Body.String(), "#EXTINF:") != 8 {
		t.Fatalf("GET Hybrid ep2 audio playlist status=%d body=%s", recHybPl.Code, recHybPl.Body.String())
	}

	// 5. WebVTT subtitle for Ep2 shifts 00:00:35.000 -> 00:00:05.000!
	recSubVTT := httptest.NewRecorder()
	handler.ServeHTTP(recSubVTT, httptest.NewRequest(http.MethodGet,
		"/media/v1/assets/9601/sub/2/sub.vtt?ticket="+ep2Tok, nil))
	if recSubVTT.Code != http.StatusOK || !strings.Contains(recSubVTT.Body.String(), "00:00:05.000 --> 00:00:08.000") {
		t.Fatalf("expected Ep2 WebVTT cues shifted by -30s to 00:00:05.000, got (%d, %q)", recSubVTT.Code, recSubVTT.Body.String())
	}
}
