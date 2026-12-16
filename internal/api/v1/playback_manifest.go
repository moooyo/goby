package apiv1

import (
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

	if plan.SelectedAudioIdx >= 0 {
		urls := nativePrimaryAudioURLs(asset.ID, qTicket, plan)
		m.Audio = &NativeStreamTrackDTO{
			Codec:              playback.SelectedAudioRFC6381Codec(desc, plan),
			InitURL:            urls.initURL,
			SegmentURLTemplate: urls.segTemplate,
			SeekURLTemplate:    urls.seekTemplate,
			WasmRaw:            plan.ClientWasmAudio,
			Channels:           plan.TargetChannels,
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

func nativePrimaryAudioURLs(assetID int64, qTicket string, plan playback.MediaPlan) cmafTrackURLs {
	if plan.Tier == playback.TierWindowTranscode && plan.AudioAction == playback.TrackActionCopy {
		return buildCMAFTrackURLs(mediaplane.RemuxTrackBase(assetID, fmt.Sprintf("audio-%d", plan.SelectedAudioIdx)), qTicket, true)
	}
	if plan.ClientWasmAudio && plan.SelectedAudioIdx >= 0 {
		return buildRawAudioTrackURLs(mediaplane.RemuxTrackBase(assetID, fmt.Sprintf("raw-audio-%d", plan.SelectedAudioIdx)), qTicket)
	}
	track := fmt.Sprintf("audio-%d", plan.SelectedAudioIdx)
	if plan.SelectedAudioIdx < 0 {
		track = "audio"
	}
	switch plan.Tier {
	case playback.TierCMAFRemux:
		return buildCMAFTrackURLs(mediaplane.RemuxTrackBase(assetID, track), qTicket, true)
	case playback.TierDemuxedHybrid:
		return buildCMAFTrackURLs(mediaplane.HybridAudioBase(assetID, plan.ProfileHash, track), qTicket, true)
	default:
		audioProfile := plan.AudioProfileHash
		if audioProfile == "" {
			audioProfile = plan.ProfileHash
		}
		return buildCMAFTrackURLs(mediaplane.HybridAudioBase(assetID, audioProfile, track), qTicket, true)
	}
}

func nativeAudioTrackURLs(assetID int64, qTicket string, spec playback.AudioTrackSpec) cmafTrackURLs {
	if spec.WasmRaw && spec.Index >= 0 {
		return buildRawAudioTrackURLs(mediaplane.RemuxTrackBase(assetID, fmt.Sprintf("raw-audio-%d", spec.Index)), qTicket)
	}
	track := fmt.Sprintf("audio-%d", spec.Index)
	if spec.Index < 0 {
		track = "audio"
	}
	switch spec.Tier {
	case playback.TierCMAFRemux:
		return buildCMAFTrackURLs(mediaplane.RemuxTrackBase(assetID, track), qTicket, true)
	default:
		return buildCMAFTrackURLs(mediaplane.HybridAudioBase(assetID, spec.ProfileHash, track), qTicket, true)
	}
}
