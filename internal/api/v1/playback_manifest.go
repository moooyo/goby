package apiv1

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/url"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/playback"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/mediaplane"
)

func buildNativeStreamManifest(asset catalog.MediaAsset, plan playback.MediaPlan, client playback.ClientCapability, signedTicket string, durationMS int64) *NativeStreamManifestDTO {
	if plan.Tier == playback.TierDirectPlay {
		return nil
	}
	if plan.Tier != playback.TierCMAFRemux && plan.Tier != playback.TierDemuxedHybrid && plan.Tier != playback.TierWindowTranscode {
		return nil
	}

	qTicket := ticket.QueryParam + "=" + url.QueryEscape(signedTicket)
	desc := playback.BuildAssetDescriptor(asset)
	m := &NativeStreamManifestDTO{
		DurationMS:     durationMS,
		GridDurationMS: plan.GridDurationMS,
	}

	if variants := playback.BuildVideoVariantLadder(desc, plan); len(variants) > 0 {
		m.VideoVariants = make([]NativeStreamVideoVariantDTO, 0, len(variants))
		for _, v := range variants {
			urls := nativeVideoVariantURLs(asset.ID, qTicket, v)
			m.VideoVariants = append(m.VideoVariants, NativeStreamVideoVariantDTO{
				ID:                 v.ID,
				Label:              v.Label,
				Width:              v.Width,
				Height:             v.Height,
				BitrateBPS:         v.BitrateBPS,
				Codec:              v.Codec,
				InitURL:            urls.initURL,
				SegmentURLTemplate: urls.segTemplate,
				SeekURLTemplate:    urls.seekTemplate,
			})
		}
		m.Video = &NativeStreamTrackDTO{
			Codec:              m.VideoVariants[0].Codec,
			InitURL:            m.VideoVariants[0].InitURL,
			SegmentURLTemplate: m.VideoVariants[0].SegmentURLTemplate,
			SeekURLTemplate:    m.VideoVariants[0].SeekURLTemplate,
		}
	}

	if spec, ok := playback.PrimaryCMAFAudioTrack(desc, plan); ok {
		urls := nativeAudioTrackURLs(asset.ID, qTicket, spec)
		m.Audio = &NativeStreamTrackDTO{
			Codec:              spec.Codec,
			InitURL:            urls.initURL,
			SegmentURLTemplate: urls.segTemplate,
			SeekURLTemplate:    urls.seekTemplate,
			WasmRaw:            spec.WasmRaw,
			Channels:           spec.Channels,
		}
	}

	audioSpecs := playback.FilterCMAFAudioTracks(desc, plan, client)
	m.AudioTracks = make([]NativeStreamAudioTrackDTO, 0, len(audioSpecs))
	for _, spec := range audioSpecs {
		urls := nativeAudioTrackURLs(asset.ID, qTicket, spec)
		m.AudioTracks = append(m.AudioTracks, NativeStreamAudioTrackDTO{
			Index:              spec.Index,
			Codec:              spec.Codec,
			Channels:           spec.Channels,
			Language:           spec.Language,
			Title:              spec.Title,
			IsDefault:          spec.IsDefault,
			InitURL:            urls.initURL,
			SegmentURLTemplate: urls.segTemplate,
			SeekURLTemplate:    urls.seekTemplate,
			WasmRaw:            spec.WasmRaw,
		})
	}
	return m
}

func (m *NativeStreamManifestDTO) setWindowAnchor(start, anchor int64) {
	m.PrerollMS = start - anchor
	if m.Video != nil {
		m.Video.TimestampOffsetMS = -anchor
	}
	if m.Audio != nil {
		m.Audio.TimestampOffsetMS = -anchor
	}
	for i := range m.VideoVariants {
		m.VideoVariants[i].TimestampOffsetMS = -anchor
	}
	for i := range m.AudioTracks {
		m.AudioTracks[i].TimestampOffsetMS = -anchor
	}
}

type cmafTrackURLs struct {
	initURL      string
	segTemplate  string
	seekTemplate string
}

func buildCMAFTrackURLs(basePath, qTicket string, variableGOP bool) cmafTrackURLs {
	u := cmafTrackURLs{
		initURL:     fmt.Sprintf("%s/init.mp4?%s", basePath, qTicket),
		segTemplate: fmt.Sprintf("%s/seg/{index}.m4s?%s", basePath, qTicket),
	}
	if variableGOP {
		u.seekTemplate = fmt.Sprintf("%s/seg/at.m4s?from_ms={ms}&%s", basePath, qTicket)
	}
	return u
}

func nativeVideoVariantURLs(assetID int64, qTicket string, v playback.VideoVariantSpec) cmafTrackURLs {
	switch v.Tier {
	case playback.TierCMAFRemux, playback.TierDemuxedHybrid:
		return buildCMAFTrackURLs(mediaplane.RemuxTrackBase(assetID, "video"), qTicket, true)
	default:
		return buildCMAFTrackURLs(mediaplane.TranscodeProfileBase(assetID, v.ProfileHash), qTicket, true)
	}
}

func buildRawAudioTrackURLs(basePath, qTicket string) cmafTrackURLs {
	return cmafTrackURLs{
		initURL:      "",
		segTemplate:  fmt.Sprintf("%s/seg/{index}.gbra?%s", basePath, qTicket),
		seekTemplate: fmt.Sprintf("%s/seg/at.gbra?from_ms={ms}&%s", basePath, qTicket),
	}
}

func nativeAudioTrackURLs(assetID int64, qTicket string, spec playback.AudioTrackSpec) cmafTrackURLs {
	base := mediaplane.AudioTrackBase(assetID, spec)
	if spec.WasmRaw {
		return buildRawAudioTrackURLs(base, qTicket)
	}
	return buildCMAFTrackURLs(base, qTicket, true)
}

// populateInlineInitSegments attaches base64-encoded init.mp4 bytes directly on
// the primary video and audio tracks when already warm in mediaplane's RAM
// segcache, eliminating the cold-start GET init.mp4 RTT without ever blocking
// on origin storage or transcode execution.
func populateInlineInitSegments(
	ctx context.Context,
	mp *mediaplane.Service,
	m *NativeStreamManifestDTO,
	asset catalog.MediaAsset,
	plan playback.MediaPlan,
	hasSubWindow bool,
	segStartMS, segEndMS int64,
) {
	if mp == nil || m == nil || asset.ID <= 0 {
		return
	}

	windowTrack := func(base string) string {
		if !hasSubWindow {
			return base
		}
		end := segEndMS
		if end <= 0 || (asset.DurationMS > 0 && end > asset.DurationMS) {
			end = asset.DurationMS
		}
		if segStartMS > 0 || (asset.DurationMS > 0 && end > 0 && end < asset.DurationMS) {
			return fmt.Sprintf("%s@%d-%d", base, max(int64(0), segStartMS), end)
		}
		return base
	}

	if m.Video != nil && m.Video.InitURL != "" {
		var (
			profile = "cmaf-remux"
			track   = "video"
			natural = true
		)
		if plan.Tier == playback.TierWindowTranscode {
			profile = plan.ProfileHash
			natural = false
			track = windowTrack("video")
		}
		if raw, ok := mp.LookupCachedInitSegment(ctx, asset.ID, asset.MediaRevision, profile, track, natural); ok {
			b64 := base64.StdEncoding.EncodeToString(raw)
			m.Video.InitMP4B64 = b64
			if len(m.VideoVariants) > 0 && m.VideoVariants[0].InitURL == m.Video.InitURL {
				m.VideoVariants[0].InitMP4B64 = b64
			}
		}
	}

	if m.Audio != nil && !m.Audio.WasmRaw && m.Audio.InitURL != "" && plan.SelectedAudioIdx >= 0 {
		baseTrack := fmt.Sprintf("audio-%d", plan.SelectedAudioIdx)
		var (
			profile = "cmaf-remux"
			track   = baseTrack
			natural = true
		)
		switch {
		case plan.Tier == playback.TierCMAFRemux,
			plan.Tier == playback.TierWindowTranscode && plan.AudioAction == playback.TrackActionCopy:
			profile = "cmaf-remux"
		case plan.Tier == playback.TierDemuxedHybrid:
			profile = plan.ProfileHash
		default:
			profile = plan.AudioProfileHash
			if profile == "" {
				profile = plan.ProfileHash
			}
			natural = false
			track = windowTrack(baseTrack)
		}
		if raw, ok := mp.LookupCachedInitSegment(ctx, asset.ID, asset.MediaRevision, profile, track, natural); ok {
			b64 := base64.StdEncoding.EncodeToString(raw)
			m.Audio.InitMP4B64 = b64
			for i := range m.AudioTracks {
				if m.AudioTracks[i].Index == plan.SelectedAudioIdx && m.AudioTracks[i].InitURL == m.Audio.InitURL {
					m.AudioTracks[i].InitMP4B64 = b64
					break
				}
			}
		}
	}
}
