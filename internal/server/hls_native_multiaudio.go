package server

import (
	"strings"

	"github.com/moooyo/goby/internal/hlsmanifest"
	"github.com/moooyo/goby/internal/library"
	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/transcode"
)

const (
	nativeMultiAudioGroupID          = hlsmanifest.DefaultAudioGroupID
	nativeMultiAudioDefaultBandwidth = hlsmanifest.DefaultBandwidth
)

// NativeVideoRendition describes the demuxed video-only variant for a native
// multi-audio HLS v7 master playlist.
type NativeVideoRendition = hlsmanifest.VideoRendition

// NativeAudioRendition describes one demuxed audio-only rendition in the
// HLS v7 "audio" EXT-X-MEDIA group.
type NativeAudioRendition = hlsmanifest.AudioRendition

// nativeMultiAudioEligible reports whether plan and file can be served as a
// demuxed multi-audio CMAF/HLS v7 presentation (1 video + >=2 native fMP4
// audio tracks) without invoking FFmpeg.
func nativeMultiAudioEligible(plan transcode.Plan, file library.MediaFile) bool {
	if !transcode.IsRemuxPlan(plan) {
		return false
	}
	if plan.HLS.SegmentType != "fmp4" ||
		plan.OutputMode != "" ||
		plan.SourceMode != "" ||
		plan.HLS.RenditionCount != 0 ||
		plan.HLS.Window != (transcode.HLSWindow{}) ||
		transcode.HasHLSSubtitles(plan) ||
		plan.Subtitle.Mode == "burn" {
		return false
	}
	if plan.VideoStreamIndex < 0 {
		return false
	}
	if file.Item.Media == nil {
		return false
	}
	if nativeRemuxContainerKind(file) == "" {
		return false
	}

	if plan.VideoCopyCodec != "" && !isSupportedNativeRemuxVideoCodec(plan.VideoCopyCodec) {
		return false
	}
	vStream, ok := findMediaStream(file.Item.Media.Streams, plan.VideoStreamIndex, "video")
	if !ok || vStream.IsAttachedPicture || streamHasDolbyVision(vStream) {
		return false
	}
	if !isSupportedNativeRemuxVideoCodec(vStream.Codec) {
		return false
	}

	audioStreams := nativeMultiAudioEligibleStreams(file)
	if len(audioStreams) < 2 {
		return false
	}
	if plan.AudioStreamIndex >= 0 {
		if plan.AudioCopyCodec != "" && !isSupportedNativeRemuxAudioCodec(plan.AudioCopyCodec) {
			return false
		}
		foundSelected := false
		for _, a := range audioStreams {
			if a.Index == plan.AudioStreamIndex {
				foundSelected = true
				break
			}
		}
		if !foundSelected {
			return false
		}
	}
	return true
}

// nativeMultiAudioEligibleStreams returns all embedded audio streams in file
// whose codecs are supported by the pure-Go CMAF/fMP4 muxer.
func nativeMultiAudioEligibleStreams(file library.MediaFile) []media.Stream {
	if file.Item.Media == nil {
		return nil
	}
	var out []media.Stream
	for _, s := range file.Item.Media.Streams {
		if !strings.EqualFold(s.CodecType, "audio") || s.IsExternal {
			continue
		}
		if !isSupportedNativeRemuxAudioCodec(s.Codec) {
			continue
		}
		out = append(out, s)
	}
	return out
}

// renderNativeMultiAudioMasterPlaylist renders an RFC 8216 HLS v7 master
// playlist referencing independent video-only and per-track audio-only CMAF
// media playlists.
func renderNativeMultiAudioMasterPlaylist(videoTrack NativeVideoRendition, audioTracks []NativeAudioRendition, query string) string {
	return hlsmanifest.RenderMultiAudioMasterPlaylist(videoTrack, audioTracks, query)
}

// renderNativeMultiAudioMasterPlaylistWithBase renders an RFC 8216 HLS v7
// master playlist, prepending basePath to relative rendition URIs when
// non-empty (for example, "hls2/{PlaylistId}/multiaudio/" when served from
// /emby/Videos/{Id}/master.m3u8).
func renderNativeMultiAudioMasterPlaylistWithBase(videoTrack NativeVideoRendition, audioTracks []NativeAudioRendition, basePath, query string) string {
	return hlsmanifest.RenderMultiAudioMasterPlaylistWithBase(videoTrack, audioTracks, basePath, query)
}

func buildMultiAudioCodecList(videoCodec string, audioTracks []NativeAudioRendition, defaultIdx int) string {
	return hlsmanifest.BuildCodecList(videoCodec, audioTracks, defaultIdx)
}

func sanitizeHLSQuotedAttr(s string) string {
	return hlsmanifest.SanitizeQuotedAttr(s)
}

func appendHLSQuery(uri, cleanQuery string) string {
	return hlsmanifest.AppendQuery(uri, cleanQuery)
}
