package emby

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/playback"
	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/kernel/idcodec"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/mediaplane"
)

// --- Emby PlaybackInfo DTOs ---

type flexInt int

func (fi *flexInt) UnmarshalJSON(b []byte) error {
	s := strings.TrimSpace(string(b))
	if s == "" || s == "null" || s == `""` {
		*fi = 0
		return nil
	}
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		s = s[1 : len(s)-1]
	}
	v, err := strconv.Atoi(s)
	if err != nil {
		*fi = 0
		return nil
	}
	*fi = flexInt(v)
	return nil
}

type embyProfileCondition struct {
	Condition  string `json:"Condition"`
	Property   string `json:"Property"`
	Value      string `json:"Value"`
	IsRequired bool   `json:"IsRequired"`
}

type embyDirectPlayProfile struct {
	Container  string `json:"Container"`
	AudioCodec string `json:"AudioCodec"`
	VideoCodec string `json:"VideoCodec"`
	Type       string `json:"Type"`
}

type embyTranscodingProfile struct {
	Container        string  `json:"Container"`
	Type             string  `json:"Type"`
	VideoCodec       string  `json:"VideoCodec"`
	AudioCodec       string  `json:"AudioCodec"`
	Protocol         string  `json:"Protocol"`
	MaxAudioChannels flexInt `json:"MaxAudioChannels"`
}

type embyCodecProfile struct {
	Type       string                 `json:"Type"`
	Codec      string                 `json:"Codec"`
	Conditions []embyProfileCondition `json:"Conditions"`
}

type embyContainerProfile struct {
	Type       string                 `json:"Type"`
	Container  string                 `json:"Container"`
	Conditions []embyProfileCondition `json:"Conditions"`
}

type embySubtitleProfile struct {
	Format    string `json:"Format"`
	Method    string `json:"Method"`
	Language  string `json:"Language,omitempty"`
	Container string `json:"Container,omitempty"`
}

type embyDeviceProfile struct {
	Name                string                   `json:"Name"`
	MaxStreamingBitrate int64                    `json:"MaxStreamingBitrate"`
	MaxStaticBitrate    int64                    `json:"MaxStaticBitrate"`
	DirectPlayProfiles  []embyDirectPlayProfile  `json:"DirectPlayProfiles"`
	TranscodingProfiles []embyTranscodingProfile `json:"TranscodingProfiles"`
	ContainerProfiles   []embyContainerProfile   `json:"ContainerProfiles"`
	CodecProfiles       []embyCodecProfile       `json:"CodecProfiles"`
	SubtitleProfiles    []embySubtitleProfile    `json:"SubtitleProfiles"`
}

type playbackInfoRequest struct {
	UserID              string             `json:"UserId"`
	MaxStreamingBitrate int64              `json:"MaxStreamingBitrate"`
	StartTimeTicks      int64              `json:"StartTimeTicks"`
	AudioStreamIndex    *int               `json:"AudioStreamIndex"`
	SubtitleStreamIndex *int               `json:"SubtitleStreamIndex"`
	MediaSourceID       string             `json:"MediaSourceId"`
	EnableDirectPlay    *bool              `json:"EnableDirectPlay"`
	EnableDirectStream  *bool              `json:"EnableDirectStream"`
	EnableTranscoding   *bool              `json:"EnableTranscoding"`
	DeviceProfile       *embyDeviceProfile `json:"DeviceProfile"`
}

type mediaStreamDto struct {
	Codec                  string `json:"Codec,omitempty"`
	Language               string `json:"Language,omitempty"`
	Title                  string `json:"Title,omitempty"`
	DisplayTitle           string `json:"DisplayTitle,omitempty"`
	Type                   string `json:"Type"` // Video, Audio, Subtitle
	Index                  int32  `json:"Index"`
	IsDefault              bool   `json:"IsDefault"`
	IsForced               bool   `json:"IsForced"`
	IsExternal             bool   `json:"IsExternal"`
	IsTextSubtitleStream   bool   `json:"IsTextSubtitleStream,omitempty"`
	SupportsExternalStream bool   `json:"SupportsExternalStream,omitempty"`
	Height                 int32  `json:"Height,omitempty"`
	Width                  int32  `json:"Width,omitempty"`
	Profile                string `json:"Profile,omitempty"`
	BitDepth               int16  `json:"BitDepth,omitempty"`
	Channels               int16  `json:"Channels,omitempty"`
	ChannelLayout          string `json:"ChannelLayout,omitempty"`
	SampleRate             int32  `json:"SampleRate,omitempty"`
	ColorSpace             string `json:"ColorSpace,omitempty"`
	ColorTransfer          string `json:"ColorTransfer,omitempty"`
	DeliveryMethod         string `json:"DeliveryMethod,omitempty"`
	DeliveryURL            string `json:"DeliveryUrl,omitempty"`
	IsExternalURL          bool   `json:"IsExternalUrl,omitempty"`
}

type mediaSourceDto struct {
	Protocol               string           `json:"Protocol"`
	ID                     string           `json:"Id"`
	Path                   string           `json:"Path,omitempty"`
	Type                   string           `json:"Type"`
	Container              string           `json:"Container,omitempty"`
	Size                   int64            `json:"Size,omitempty"`
	Name                   string           `json:"Name,omitempty"`
	RunTimeTicks           int64            `json:"RunTimeTicks,omitempty"`
	Bitrate                int64            `json:"Bitrate,omitempty"`
	SupportsDirectPlay     bool             `json:"SupportsDirectPlay"`
	SupportsDirectStream   bool             `json:"SupportsDirectStream"`
	SupportsTranscoding    bool             `json:"SupportsTranscoding"`
	DirectStreamURL        string           `json:"DirectStreamUrl,omitempty"`
	TranscodingURL         string           `json:"TranscodingUrl,omitempty"`
	TranscodingSubProtocol string           `json:"TranscodingSubProtocol,omitempty"`
	TranscodingContainer   string           `json:"TranscodingContainer,omitempty"`
	DefaultAudioStreamIdx  *int             `json:"DefaultAudioStreamIndex,omitempty"`
	DefaultSubStreamIdx    *int             `json:"DefaultSubtitleStreamIndex,omitempty"`
	MediaStreams           []mediaStreamDto `json:"MediaStreams,omitempty"`
}

type playbackInfoResponse struct {
	MediaSources  []mediaSourceDto `json:"MediaSources"`
	PlaySessionID string           `json:"PlaySessionId"`
}

// --- PlaybackInfo Handler ---

// POST /emby/Items/{itemId}/PlaybackInfo
func (a *Adapter) handlePlaybackInfo(w http.ResponseWriter, r *http.Request) {
	if a.catalog == nil || a.mediaPlane == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "playback services unavailable")
		return
	}
	principal, _ := principalFromContext(r.Context())

	itemID, err := idcodec.ParseFlexibleID(r.PathValue("itemId"))
	if err != nil {
		writeEmbyError(w, http.StatusBadRequest, "invalid itemId")
		return
	}

	var req playbackInfoRequest
	if r.Body != nil {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			writeEmbyError(w, http.StatusBadRequest, "invalid PlaybackInfo JSON body")
			return
		}
	}

	// Merge query parameters (Emby clients pass fields in either query or body).
	q := r.URL.Query()
	if req.UserID == "" {
		req.UserID = queryParam(q, "UserId")
	}
	if req.MaxStreamingBitrate <= 0 {
		req.MaxStreamingBitrate = queryInt64(q, "MaxStreamingBitrate", 0)
	}
	if req.StartTimeTicks <= 0 {
		req.StartTimeTicks = queryInt64(q, "StartTimeTicks", 0)
	}
	if req.AudioStreamIndex == nil {
		req.AudioStreamIndex = queryIntPtr(q, "AudioStreamIndex")
	}
	if req.SubtitleStreamIndex == nil {
		req.SubtitleStreamIndex = queryIntPtr(q, "SubtitleStreamIndex")
	}
	if req.MediaSourceID == "" {
		req.MediaSourceID = queryParam(q, "MediaSourceId")
	}
	if req.EnableDirectPlay == nil {
		req.EnableDirectPlay = queryBoolPtr(q, "EnableDirectPlay")
	}
	if req.EnableDirectStream == nil {
		req.EnableDirectStream = queryBoolPtr(q, "EnableDirectStream")
	}
	if req.EnableTranscoding == nil {
		req.EnableTranscoding = queryBoolPtr(q, "EnableTranscoding")
	}

	_, access, status, msg := a.resolveUserAccess(r.Context(), principal, req.UserID)
	if status != 0 {
		writeEmbyError(w, status, msg)
		return
	}

	now := a.now().UTC()
	if a.playstate != nil && principal.User.MaxActiveSessions > 0 {
		activeCount := a.playstate.ActiveCountForUser(principal.User.ID, now)
		if activeCount >= principal.User.MaxActiveSessions {
			sameSessionActive := false
			for _, st := range a.playstate.ActiveStreams(now) {
				if st.UserID == principal.User.ID && st.SessionID == principal.SessionID {
					sameSessionActive = true
					break
				}
			}
			if !sameSessionActive {
				w.Header().Set("Retry-After", "5")
				writeEmbyError(w, http.StatusTooManyRequests, "maximum concurrent playback sessions reached")
				return
			}
		}
	}

	detail, err := a.catalog.GetDetail(r.Context(), access, itemID)
	if err != nil {
		writeCatalogError(w, err)
		return
	}

	var requestedAssetID int64
	if strings.TrimSpace(req.MediaSourceID) != "" {
		if parsed, err := idcodec.ParseFlexibleID(req.MediaSourceID); err == nil {
			requestedAssetID = parsed
		}
	}

	clientCap := translateDeviceProfile(req.DeviceProfile, req)
	allowTranscode := principal.User.AllowTranscode
	if req.EnableTranscoding != nil && !*req.EnableTranscoding {
		allowTranscode = false
	}
	startMS := ticksToMS(req.StartTimeTicks)

	var subProfiles []embySubtitleProfile
	if req.DeviceProfile != nil {
		subProfiles = req.DeviceProfile.SubtitleProfiles
	}

	mediaSources := make([]mediaSourceDto, 0)
	signBlob := func(blobKey string) string {
		return a.mintSubtitleBlobTicket(principal, blobKey)
	}

	for _, version := range detail.Versions {
		for _, asset := range version.Assets {
			if requestedAssetID > 0 && asset.ID != requestedAssetID {
				continue
			}

			segStartMS, segEndMS, hasSubWindow := resolveVersionAssetWindow(version, asset)
			desc := buildAssetDescriptor(asset)
			assetCap := clientCap
			assetForDTO := asset
			if hasSubWindow {
				assetCap.PreferCMAFHLS = true
				if segEndMS > segStartMS {
					desc.DurationMS = segEndMS - segStartMS
					assetForDTO.DurationMS = segEndMS - segStartMS
				}
			}
			serverVideoCodecs := a.serverVideoCodecs
			if a.serverVideoCodecsProvider != nil {
				serverVideoCodecs = a.serverVideoCodecsProvider()
			}
			planStart := time.Now()
			plan, err := playback.Plan(playback.PlanRequest{
				Asset:             desc,
				Client:            assetCap,
				PreferredAudioIdx: req.AudioStreamIndex,
				PreferredSubIdx:   req.SubtitleStreamIndex,
				UserMaxBitrateBPS: principal.User.MaxBitrateBPS,
				AllowTranscode:    allowTranscode,
				ServerVideoCodecs: serverVideoCodecs,
				GridDurationMS:    a.gridDurationMS,
			})
			planDur := time.Since(planStart)
			if err != nil {
				writeEmbyError(w, http.StatusForbidden, err.Error())
				return
			}
			a.diagnostics.Record(playback.TraceFromPlan("emby", principal.User.ID, principal.SessionID, detail.ID, desc, plan, planDur, a.now().UTC()))

			allowedPrefix := ""
			if plan.Tier == playback.TierCMAFRemux && plan.DeliveryContainer == playback.ContainerMPEGTS {
				allowedPrefix = fmt.Sprintf("/emby/videos/%s/remux-ts/", strings.ToLower(idcodec.EncodeHex32(detail.ID)))
			}
			claims := ticket.Claims{
				UserID:         principal.User.ID,
				SessionID:      principal.SessionID,
				AssetID:        asset.ID,
				MediaRevision:  asset.MediaRevision,
				PolicyVersion:  principal.User.PolicyVersion,
				AuthGen:        principal.User.AuthGen,
				AllowedPrefix:  allowedPrefix,
				AllowDirect:    plan.Tier == playback.TierDirectPlay || principal.User.AllowDownload,
				AllowTranscode: allowTranscode && plan.Tier != playback.TierDirectPlay,
				AllowDownload:  principal.User.AllowDownload,
			}
			if hasSubWindow {
				claims.SegmentStartMS = segStartMS
				claims.SegmentEndMS = segEndMS
			}
			switch plan.Tier {
			case playback.TierWindowTranscode:
				claims.MaxVideoWidth = plan.TargetWidth
				claims.MaxVideoHeight = plan.TargetHeight
				claims.MaxBitrateBPS = plan.TargetBitrateBPS
				if principal.User.MaxBitrateBPS > 0 && (claims.MaxBitrateBPS == 0 || principal.User.MaxBitrateBPS < claims.MaxBitrateBPS) {
					claims.MaxBitrateBPS = principal.User.MaxBitrateBPS
				}
				if plan.SubtitleDelivery == playback.SubtitleBurnIn {
					claims.AllowedProfile = plan.ProfileHash
				}
			case playback.TierDemuxedHybrid, playback.TierCMAFRemux:
				claims.MaxVideoWidth = plan.TargetWidth
				claims.MaxVideoHeight = plan.TargetHeight
				claims.MaxBitrateBPS = principal.User.MaxBitrateBPS
			}
			assetTok, _, err := a.mediaPlane.MintAssetTicket(claims, a.ticketTTL)
			if err != nil {
				writeEmbyError(w, http.StatusInternalServerError, "failed to sign media ticket")
				return
			}

			ms := buildPlannedMediaSource(detail.ID, version.Label, assetForDTO, plan, subProfiles, assetTok, signBlob, startMS)
			mediaSources = append(mediaSources, ms)
		}
	}

	writeJSON(w, http.StatusOK, playbackInfoResponse{
		MediaSources:  mediaSources,
		PlaySessionID: idcodec.EncodeHex32(principal.SessionID),
	})
}

func translateDeviceProfile(dp *embyDeviceProfile, req playbackInfoRequest) playback.ClientCapability {
	if dp == nil {
		cap := playback.ClientCapability{
			Containers:    []string{"mp4"},
			VideoCodecs:   []string{"h264"},
			AudioCodecs:   []string{"aac"},
			MaxBitrateBPS: req.MaxStreamingBitrate,
			ClientVTT:     true,
		}
		if req.EnableDirectPlay != nil && !*req.EnableDirectPlay {
			cap.PreferCMAFHLS = true
		}
		return cap
	}

	cap := playback.ClientCapability{
		MaxBitrateBPS: minPositiveInt64(req.MaxStreamingBitrate, dp.MaxStreamingBitrate),
	}
	if cap.MaxBitrateBPS <= 0 {
		cap.MaxBitrateBPS = dp.MaxStaticBitrate
	}

	var videoDPCount int
	for _, p := range dp.DirectPlayProfiles {
		if p.Type != "" && !strings.EqualFold(p.Type, "Video") {
			continue
		}
		videoDPCount++
		containers := appendSplitLower(nil, p.Container)
		var videoCodecs []string
		if strings.TrimSpace(p.VideoCodec) == "" && len(containers) > 0 {
			videoCodecs = []string{"h264", "hevc", "av1", "vp9"}
		} else {
			videoCodecs = appendSplitLower(nil, p.VideoCodec)
		}
		var audioCodecs []string
		if strings.TrimSpace(p.AudioCodec) == "" && len(containers) > 0 {
			audioCodecs = []string{"aac", "opus", "ac3", "eac3", "flac", "mp3"}
		} else {
			audioCodecs = appendSplitLower(nil, p.AudioCodec)
		}
		if len(containers) > 0 || len(videoCodecs) > 0 || len(audioCodecs) > 0 {
			cap.DirectPlayProfiles = append(cap.DirectPlayProfiles, playback.ContainerProfile{
				Containers:  containers,
				VideoCodecs: videoCodecs,
				AudioCodecs: audioCodecs,
			})
		}
		cap.Containers = appendUnique(cap.Containers, containers...)
		cap.VideoCodecs = appendUnique(cap.VideoCodecs, videoCodecs...)
		cap.AudioCodecs = appendUnique(cap.AudioCodecs, audioCodecs...)
	}

	// Fallback to TranscodingProfiles when DirectPlayProfiles omit video/audio codecs,
	// and detect legacy TS-only HLS clients (e.g. Samsung Tizen, older webOS, Roku).
	var hasTSHLS, hasCMAFHLS bool
	for _, tp := range dp.TranscodingProfiles {
		if tp.Type != "" && !strings.EqualFold(tp.Type, "Video") {
			continue
		}
		if len(cap.VideoCodecs) == 0 {
			cap.VideoCodecs = appendSplitLower(cap.VideoCodecs, tp.VideoCodec)
		}
		if len(cap.AudioCodecs) == 0 {
			cap.AudioCodecs = appendSplitLower(cap.AudioCodecs, tp.AudioCodec)
		}
		if int(tp.MaxAudioChannels) > 0 && (cap.MaxAudioChannels == 0 || int(tp.MaxAudioChannels) < cap.MaxAudioChannels) {
			cap.MaxAudioChannels = int(tp.MaxAudioChannels)
		}
		if strings.EqualFold(tp.Protocol, "hls") {
			if videoDPCount == 0 {
				cap.PreferCMAFHLS = true
			}
			for _, c := range appendSplitLower(nil, tp.Container) {
				switch c {
				case "ts", "mpegts":
					hasTSHLS = true
				case "mp4", "fmp4", "cmaf", "m4s":
					hasCMAFHLS = true
				}
			}
		}
	}
	if hasTSHLS && !hasCMAFHLS {
		cap.PreferMPEGTS = true
	}

	if req.EnableDirectPlay != nil && !*req.EnableDirectPlay {
		cap.PreferCMAFHLS = true
	}

	// Parse ContainerProfiles constraints (container/codec exclusions and limits).
	var globalDenials codecDenials
	for _, cp := range dp.ContainerProfiles {
		if cp.Type != "" && !strings.EqualFold(cp.Type, "Video") {
			continue
		}
		applyContainerProfile(&cap, cp, &globalDenials)
	}

	// Parse CodecProfiles conditions (resolution, bit depth, level, profile, bitrate,
	// interlaced, HDR/DV, NotEquals exclusions, audio channels/bitrate).
	// Codec-specific profiles populate VideoConstraints/AudioConstraints so limits on
	// one codec (e.g. H.264 1080p 8-bit SDR) never leak onto another (e.g. 4K HEVC HDR).
	codecDenialMap := make(map[string]*codecDenials)
	for _, cp := range dp.CodecProfiles {
		codecs := appendSplitLower(nil, cp.Codec)
		if len(codecs) == 0 {
			for _, cond := range cp.Conditions {
				applyGlobalCodecCondition(&cap, cond, &globalDenials)
			}
			continue
		}

		cpType := strings.ToLower(strings.TrimSpace(cp.Type))
		var target map[string]playback.CodecConstraint
		switch cpType {
		case "", "video":
			if cap.VideoConstraints == nil {
				cap.VideoConstraints = make(map[string]playback.CodecConstraint)
			}
			target = cap.VideoConstraints
		case "videoaudio", "audio":
			if cap.AudioConstraints == nil {
				cap.AudioConstraints = make(map[string]playback.CodecConstraint)
			}
			target = cap.AudioConstraints
		default:
			continue
		}

		for _, rawCodec := range codecs {
			norm := normalizeEmbyCodec(rawCodec)
			if norm == "" {
				continue
			}
			constraint := target[norm]
			denials := codecDenialMap[norm]
			if denials == nil {
				denials = &codecDenials{}
				codecDenialMap[norm] = denials
			}
			for _, cond := range cp.Conditions {
				applyCodecCondition(&constraint, &cap, norm, cond, denials)
			}
			target[norm] = constraint
		}
	}

	// Parse SubtitleProfiles for client-side ASS / PGS / VTT capabilities,
	// honoring Method, Format, Language, and Container.
	for _, sp := range dp.SubtitleProfiles {
		method := strings.ToLower(strings.TrimSpace(sp.Method))
		if method != "external" && method != "embed" && method != "hls" {
			continue
		}
		if method == "embed" && strings.TrimSpace(sp.Container) != "" && len(cap.Containers) > 0 {
			if !containerListOverlaps(sp.Container, cap.Containers) {
				continue
			}
		}
		switch strings.ToLower(strings.TrimSpace(sp.Format)) {
		case "ass", "ssa":
			cap.ClientASS = true
		case "pgs", "pgssub", "hdmv_pgs_subtitle":
			cap.ClientPGS = true
		case "vtt", "webvtt", "srt", "subrip":
			cap.ClientVTT = true
		}
	}

	return cap
}

func buildAssetDescriptor(asset catalog.MediaAsset) playback.AssetDescriptor {
	desc := playback.AssetDescriptor{
		AssetID:       asset.ID,
		MediaRevision: asset.MediaRevision,
		Container:     asset.Container,
		DurationMS:    asset.DurationMS,
		BitrateBPS:    asset.BitrateBPS,
	}
	for _, st := range asset.Streams {
		switch strings.ToLower(st.Kind) {
		case "video":
			if desc.Video == nil {
				ct := strings.ToLower(st.ColorTransfer)
				isHDR := ct == "smpte2084" || ct == "arib-std-b67" || ct == "pq" || ct == "hlg"
				desc.Video = &playback.VideoStream{
					Index:       int(st.StreamIndex),
					Codec:       st.Codec,
					Profile:     st.Profile,
					BitDepth:    int(st.BitDepth),
					Chroma:      st.Chroma,
					Width:       int(st.Width),
					Height:      int(st.Height),
					HDR:         isHDR,
					DolbyVision: st.DVProfile > 0,
					Interlaced:  st.IsInterlaced,
					BitrateBPS:  asset.BitrateBPS,
				}
			}
		case "audio":
			desc.AudioStreams = append(desc.AudioStreams, playback.AudioStream{
				Index:      int(st.StreamIndex),
				Codec:      st.Codec,
				Channels:   int(st.Channels),
				SampleRate: int(st.SampleRate),
				Language:   st.Language,
				Title:      st.Title,
				IsDefault:  st.IsDefault,
			})
		case "subtitle":
			desc.Subtitles = append(desc.Subtitles, playback.SubtitleStream{
				Index:      int(st.StreamIndex),
				Codec:      st.Codec,
				Language:   st.Language,
				Title:      st.Title,
				IsDefault:  st.IsDefault,
				IsForced:   st.IsForced,
				IsExternal: st.IsExternal || st.BlobKey != "",
			})
		}
	}
	return desc
}

func buildPlannedMediaSource(
	itemID int64,
	label string,
	asset catalog.MediaAsset,
	plan playback.MediaPlan,
	subProfiles []embySubtitleProfile,
	assetToken string,
	signBlob func(blobKey string) string,
	startMS int64,
) mediaSourceDto {
	escapedTok := url.QueryEscape(assetToken)
	ms := mediaSourceDto{
		Protocol:     "File",
		ID:           idcodec.EncodeHex32(asset.ID),
		Path:         asset.RelPath,
		Type:         "Default",
		Container:    asset.Container,
		Size:         asset.FileSize,
		Name:         label,
		RunTimeTicks: msToTicks(asset.DurationMS),
		Bitrate:      asset.BitrateBPS,
		MediaStreams: buildEmbyMediaStreams(itemID, asset.ID, asset.Container, asset.Streams, &plan, subProfiles, signBlob),
	}
	if plan.SelectedAudioIdx >= 0 {
		idx := plan.SelectedAudioIdx
		ms.DefaultAudioStreamIdx = &idx
	}
	if plan.SelectedSubIdx >= 0 {
		idx := plan.SelectedSubIdx
		ms.DefaultSubStreamIdx = &idx
	}

	startParam := ""
	if startMS > 0 {
		startParam = fmt.Sprintf("&start_ms=%d", startMS)
	}

	switch plan.Tier {
	case playback.TierDirectPlay:
		ms.SupportsDirectPlay = true
		ms.SupportsDirectStream = true
		ms.SupportsTranscoding = false
		ms.DirectStreamURL = fmt.Sprintf("/media/v1/assets/%d/direct?%s=%s", asset.ID, ticket.QueryParam, escapedTok)

	case playback.TierCMAFRemux:
		if plan.DeliveryContainer == playback.ContainerMPEGTS {
			itemHex := idcodec.EncodeHex32(itemID)
			assetHex := idcodec.EncodeHex32(asset.ID)
			tsURL := fmt.Sprintf("/emby/Videos/%s/remux-ts/master.m3u8?MediaSourceId=%s&%s=%s%s",
				itemHex, assetHex, ticket.QueryParam, escapedTok, startParam)
			if plan.SelectedAudioIdx >= 0 {
				tsURL += fmt.Sprintf("&AudioStreamIndex=%d", plan.SelectedAudioIdx)
			}
			ms.SupportsDirectPlay = false
			ms.SupportsDirectStream = true
			ms.SupportsTranscoding = true
			ms.DirectStreamURL = tsURL
			ms.TranscodingURL = tsURL
			ms.TranscodingSubProtocol = "hls"
			ms.TranscodingContainer = "ts"
		} else {
			remuxURL := fmt.Sprintf("/media/v1/assets/%d/remux/master.m3u8?%s=%s%s", asset.ID, ticket.QueryParam, escapedTok, startParam)
			ms.SupportsDirectPlay = false
			ms.SupportsDirectStream = true
			ms.SupportsTranscoding = true
			ms.DirectStreamURL = remuxURL
			ms.TranscodingURL = remuxURL
			ms.TranscodingSubProtocol = "hls"
			ms.TranscodingContainer = "mp4"
		}

	case playback.TierDemuxedHybrid:
		if plan.DeliveryContainer == playback.ContainerMPEGTS {
			hybridTSURL := fmt.Sprintf("/media/v1/assets/%d/hybrid-ts/%s/master.m3u8?%s=%s%s",
				asset.ID, url.PathEscape(plan.ProfileHash), ticket.QueryParam, escapedTok, startParam)
			if plan.SelectedAudioIdx >= 0 {
				hybridTSURL += fmt.Sprintf("&AudioStreamIndex=%d", plan.SelectedAudioIdx)
			}
			ms.SupportsDirectPlay = false
			ms.SupportsDirectStream = true
			ms.SupportsTranscoding = true
			ms.TranscodingURL = hybridTSURL
			ms.TranscodingSubProtocol = "hls"
			ms.TranscodingContainer = "ts"
		} else {
			hybridURL := fmt.Sprintf("/media/v1/assets/%d/hybrid/%s/master.m3u8?%s=%s%s",
				asset.ID, url.PathEscape(plan.ProfileHash), ticket.QueryParam, escapedTok, startParam)
			ms.SupportsDirectPlay = false
			ms.SupportsDirectStream = true
			ms.SupportsTranscoding = true
			ms.TranscodingURL = hybridURL
			ms.TranscodingSubProtocol = "hls"
			ms.TranscodingContainer = "mp4"
		}

	default: // playback.TierWindowTranscode
		audioParam := ""
		if plan.AudioProfileHash != "" {
			audioParam = "&audio_profile=" + url.QueryEscape(plan.AudioProfileHash)
		}
		if plan.DeliveryContainer == playback.ContainerMPEGTS {
			transcodeTSURL := fmt.Sprintf("/media/v1/assets/%d/transcode-ts/%s/master.m3u8?%s=%s%s%s",
				asset.ID, url.PathEscape(plan.ProfileHash), ticket.QueryParam, escapedTok, startParam, audioParam)
			ms.SupportsDirectPlay = false
			ms.SupportsDirectStream = false
			ms.SupportsTranscoding = true
			ms.TranscodingURL = transcodeTSURL
			ms.TranscodingSubProtocol = "hls"
			ms.TranscodingContainer = "ts"
		} else {
			transcodeURL := fmt.Sprintf("/media/v1/assets/%d/transcode/%s/master.m3u8?%s=%s%s%s",
				asset.ID, url.PathEscape(plan.ProfileHash), ticket.QueryParam, escapedTok, startParam, audioParam)
			ms.SupportsDirectPlay = false
			ms.SupportsDirectStream = false
			ms.SupportsTranscoding = true
			ms.TranscodingURL = transcodeURL
			ms.TranscodingSubProtocol = "hls"
			ms.TranscodingContainer = "mp4"
		}
	}

	return ms
}

func buildEmbyMediaStreams(
	itemID int64,
	assetID int64,
	container string,
	streams []catalog.MediaStream,
	plan *playback.MediaPlan,
	subProfiles []embySubtitleProfile,
	signBlob func(blobKey string) string,
) []mediaStreamDto {
	out := make([]mediaStreamDto, 0, len(streams))
	itemHex := idcodec.EncodeHex32(itemID)
	assetHex := idcodec.EncodeHex32(assetID)
	for _, st := range streams {
		dto := mediaStreamDto{
			Codec:         st.Codec,
			Language:      st.Language,
			Title:         st.Title,
			Type:          mapStreamKindToEmby(st.Kind),
			Index:         st.StreamIndex,
			IsDefault:     st.IsDefault,
			IsForced:      st.IsForced,
			IsExternal:    st.IsExternal || st.BlobKey != "",
			Height:        st.Height,
			Width:         st.Width,
			Profile:       st.Profile,
			BitDepth:      st.BitDepth,
			Channels:      st.Channels,
			ChannelLayout: st.ChannelLayout,
			SampleRate:    st.SampleRate,
			ColorSpace:    st.ColorSpace,
			ColorTransfer: st.ColorTransfer,
		}
		if strings.EqualFold(st.Kind, "subtitle") {
			isText := isTextSubtitleCodec(st.Codec)
			dto.DisplayTitle = buildSubtitleDisplayTitle(st)
			dto.IsTextSubtitleStream = isText
			dto.SupportsExternalStream = isText || st.IsExternal || st.BlobKey != ""
			if plan != nil && plan.SelectedSubIdx == int(st.StreamIndex) && plan.SubtitleDelivery == playback.SubtitleBurnIn {
				dto.DeliveryMethod = "Encode"
			} else if st.BlobKey != "" {
				dto.DeliveryMethod = "External"
				fmtExt := chooseExternalSubtitleFormat(st.Codec, st.Language, container, subProfiles)
				deliveryURL := fmt.Sprintf("/emby/Videos/%s/%s/Subtitles/%d/Stream.%s", itemHex, assetHex, st.StreamIndex, fmtExt)
				if signBlob != nil {
					if tok := signBlob(st.BlobKey); tok != "" {
						deliveryURL += "?" + ticket.QueryParam + "=" + url.QueryEscape(tok)
					}
				}
				dto.DeliveryURL = deliveryURL
				dto.IsExternalURL = false
			}
		}
		out = append(out, dto)
	}
	return out
}

func mapStreamKindToEmby(kind string) string {
	switch strings.ToLower(kind) {
	case "video":
		return "Video"
	case "audio":
		return "Audio"
	case "subtitle":
		return "Subtitle"
	default:
		return "Data"
	}
}

// --- Direct In-Process Zero-Copy MediaPlane Delegation (Zero 302 Redirects) ---

// GET /emby/Videos/{itemId}/stream (and /stream.{ext})
func (a *Adapter) handleVideoStream(w http.ResponseWriter, r *http.Request) {
	streamFile := r.PathValue("streamFile")
	if streamFile != "stream" && !strings.HasPrefix(streamFile, "stream.") {
		writeEmbyError(w, http.StatusNotFound, "not found")
		return
	}
	if a.catalog == nil || a.mediaPlane == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "media service unavailable")
		return
	}

	principal, _ := principalFromContext(r.Context())
	itemID, err := idcodec.ParseFlexibleID(r.PathValue("itemId"))
	if err != nil {
		writeEmbyError(w, http.StatusBadRequest, "invalid itemId")
		return
	}

	access := userAccessFromUser(principal.User)
	detail, err := a.catalog.GetDetail(r.Context(), access, itemID)
	if err != nil {
		writeCatalogError(w, err)
		return
	}

	q := r.URL.Query()
	assetID := selectAssetID(detail.Versions, queryParam(q, "MediaSourceId"))
	if assetID <= 0 {
		writeEmbyError(w, http.StatusNotFound, "no playable asset found")
		return
	}

	staticParam := strings.ToLower(strings.TrimSpace(queryParam(q, "Static")))
	wantVideoCodec := strings.TrimSpace(queryParam(q, "VideoCodec"))
	wantAudioCodec := strings.TrimSpace(queryParam(q, "AudioCodec"))
	wantBitrate := queryInt64(q, "MaxStreamingBitrate", 0)
	if wantBitrate <= 0 {
		wantBitrate = queryInt64(q, "VideoBitRate", 0)
	}
	needsProgressive := staticParam == "false" ||
		(staticParam != "true" && (wantVideoCodec != "" || wantAudioCodec != "" || wantBitrate > 0))

	if !needsProgressive {
		// Direct in-process zero-copy delegation (NO HTTP 302 redirect).
		if err := a.mediaPlane.ServeDirect(r.Context(), w, r, assetID); err != nil {
			writeMediaPlaneError(w, err)
		}
		return
	}

	if !principal.User.AllowTranscode {
		writeEmbyError(w, http.StatusForbidden, "transcoding disallowed for user")
		return
	}

	container := ""
	if ext, ok := strings.CutPrefix(streamFile, "stream."); ok && ext != "" {
		container = strings.ToLower(strings.TrimSpace(ext))
	}
	if container == "" {
		container = strings.ToLower(strings.TrimSpace(queryParam(q, "Container")))
	}
	if container == "" {
		container = "mp4"
	}

	audioIdx := -1
	if p := queryIntPtr(q, "AudioStreamIndex"); p != nil && *p >= 0 {
		audioIdx = *p
	}

	vcodec := normalizeEmbyCodec(wantVideoCodec)
	if vcodec == "" {
		vcodec = "h264"
	}
	acodec := normalizeEmbyCodec(wantAudioCodec)
	if acodec == "" {
		acodec = "aac"
	}
	targetW := queryInt(q, "MaxWidth", 0)
	if targetW <= 0 {
		targetW = queryInt(q, "Width", 0)
	}
	targetH := queryInt(q, "MaxHeight", 0)
	if targetH <= 0 {
		targetH = queryInt(q, "Height", 0)
	}
	targetBitrate := wantBitrate
	if principal.User.MaxBitrateBPS > 0 && (targetBitrate <= 0 || principal.User.MaxBitrateBPS < targetBitrate) {
		targetBitrate = principal.User.MaxBitrateBPS
	}
	audioCh := queryInt(q, "MaxAudioChannels", 0)
	if audioCh <= 0 {
		audioCh = queryInt(q, "AudioChannels", 2)
	}
	profileHash := playback.EncodeProfileToken(playback.ProfileSpec{
		Label:            "prog",
		VideoCodec:       vcodec,
		AudioCodec:       acodec,
		TargetWidth:      targetW,
		TargetHeight:     targetH,
		VideoBitrateBPS:  targetBitrate,
		AudioChannels:    audioCh,
		TargetBitDepth:   8,
		SelectedAudioIdx: audioIdx,
		BurnSubtitleIdx:  -1,
	})

	startMS := ticksToMS(queryInt64(q, "StartTimeTicks", 0))
	claims := ticket.Claims{
		UserID:         principal.User.ID,
		SessionID:      principal.SessionID,
		AssetID:        assetID,
		PolicyVersion:  principal.User.PolicyVersion,
		AuthGen:        principal.User.AuthGen,
		AllowTranscode: true,
		MaxVideoWidth:  targetW,
		MaxVideoHeight: targetH,
		MaxBitrateBPS:  targetBitrate,
	}
	progReq := mediaplane.ProgressiveRequest{
		ProfileHash:   profileHash,
		AudioTrackIdx: audioIdx,
		StartMS:       startMS,
		Container:     container,
	}
	if err := a.mediaPlane.ServeProgressive(r.Context(), w, r, claims, assetID, progReq); err != nil {
		writeMediaPlaneError(w, err)
	}
}

// GET/HEAD /emby/Audio/{itemId}/stream, /stream.{ext}, and /universal
func (a *Adapter) handleAudioStream(w http.ResponseWriter, r *http.Request) {
	streamFile := r.PathValue("streamFile")
	if streamFile != "stream" && !strings.HasPrefix(streamFile, "stream.") && streamFile != "universal" {
		writeEmbyError(w, http.StatusNotFound, "not found")
		return
	}
	if a.catalog == nil || a.mediaPlane == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "media service unavailable")
		return
	}

	principal, _ := principalFromContext(r.Context())
	itemID, err := idcodec.ParseFlexibleID(r.PathValue("itemId"))
	if err != nil {
		writeEmbyError(w, http.StatusBadRequest, "invalid itemId")
		return
	}

	access := userAccessFromUser(principal.User)
	detail, err := a.catalog.GetDetail(r.Context(), access, itemID)
	if err != nil {
		writeCatalogError(w, err)
		return
	}

	assetID := selectAssetID(detail.Versions, queryParam(r.URL.Query(), "MediaSourceId"))
	if assetID <= 0 {
		writeEmbyError(w, http.StatusNotFound, "no playable asset found")
		return
	}

	if err := a.mediaPlane.ServeDirect(r.Context(), w, r, assetID); err != nil {
		writeMediaPlaneError(w, err)
	}
}

// GET/HEAD /emby/Videos/{itemId}/remux-ts/master.m3u8
func (a *Adapter) handleVideoRemuxTSMaster(w http.ResponseWriter, r *http.Request) {
	assetID, claims, hasClaims, status, msg := a.resolveEmbyRemuxTSAsset(r)
	if status != 0 {
		writeEmbyError(w, status, msg)
		return
	}
	ctx := r.Context()
	if hasClaims {
		ctx = mediaplane.WithTicketClaims(ctx, claims)
	}
	if err := a.mediaPlane.ServeRemuxTSMaster(ctx, w, r, assetID, r.URL.RawQuery); err != nil {
		writeMediaPlaneError(w, err)
	}
}

// GET/HEAD /emby/Videos/{itemId}/remux-ts/{track}/main.m3u8
func (a *Adapter) handleVideoRemuxTSPlaylist(w http.ResponseWriter, r *http.Request) {
	assetID, claims, hasClaims, status, msg := a.resolveEmbyRemuxTSAsset(r)
	if status != 0 {
		writeEmbyError(w, status, msg)
		return
	}
	ctx := r.Context()
	if hasClaims {
		ctx = mediaplane.WithTicketClaims(ctx, claims)
	}
	track := r.PathValue("track")
	if err := a.mediaPlane.ServeRemuxTSPlaylist(ctx, w, r, assetID, track, r.URL.RawQuery); err != nil {
		writeMediaPlaneError(w, err)
	}
}

// GET/HEAD /emby/Videos/{itemId}/remux-ts/{track}/seg/{segment}
func (a *Adapter) handleVideoRemuxTSSegment(w http.ResponseWriter, r *http.Request) {
	assetID, claims, hasClaims, status, msg := a.resolveEmbyRemuxTSAsset(r)
	if status != 0 {
		writeEmbyError(w, status, msg)
		return
	}
	ctx := r.Context()
	if hasClaims {
		ctx = mediaplane.WithTicketClaims(ctx, claims)
	}
	track := r.PathValue("track")
	segIdx, err := mediaplane.ParseTSSegmentIndex(r.PathValue("segment"))
	if err != nil {
		writeMediaPlaneError(w, err)
		return
	}
	if err := a.mediaPlane.ServeRemuxTSSegment(ctx, w, r, assetID, track, segIdx); err != nil {
		writeMediaPlaneError(w, err)
	}
}

func (a *Adapter) resolveEmbyRemuxTSAsset(r *http.Request) (int64, ticket.Claims, bool, int, string) {
	if a.catalog == nil || a.mediaPlane == nil || a.identity == nil {
		return 0, ticket.Claims{}, false, http.StatusServiceUnavailable, "media service unavailable"
	}
	itemID, err := idcodec.ParseFlexibleID(r.PathValue("itemId"))
	if err != nil {
		return 0, ticket.Claims{}, false, http.StatusBadRequest, "invalid itemId"
	}

	if ticket.ExtractQueryParam(r.URL.RawQuery, ticket.QueryParam) != "" {
		claims, err := a.mediaPlane.AuthorizeRequest(r)
		if err != nil {
			if errors.Is(err, mediaplane.ErrForbidden) {
				return 0, ticket.Claims{}, false, http.StatusForbidden, "ticket scope mismatch"
			}
			return 0, ticket.Claims{}, false, http.StatusUnauthorized, "invalid or expired ticket"
		}
		u, err := a.identity.GetUser(r.Context(), claims.UserID)
		if err != nil {
			return 0, ticket.Claims{}, false, http.StatusUnauthorized, "invalid ticket user"
		}
		if u.Disabled {
			return 0, ticket.Claims{}, false, http.StatusForbidden, "user account disabled"
		}
		if claims.PolicyVersion < u.PolicyVersion {
			return 0, ticket.Claims{}, false, http.StatusUnauthorized, "stale ticket policy"
		}
		detail, err := a.catalog.GetDetail(r.Context(), userAccessFromUser(u), itemID)
		if err != nil {
			if errors.Is(err, catalog.ErrForbidden) {
				return 0, ticket.Claims{}, false, http.StatusForbidden, "access denied"
			}
			if errors.Is(err, catalog.ErrNotFound) {
				return 0, ticket.Claims{}, false, http.StatusNotFound, "item not found"
			}
			return 0, ticket.Claims{}, false, http.StatusInternalServerError, "catalog error"
		}
		if !detailContainsAsset(detail.Versions, claims.AssetID) {
			return 0, ticket.Claims{}, false, http.StatusForbidden, "asset does not belong to item"
		}
		if rawMSID := strings.TrimSpace(queryParam(r.URL.Query(), "MediaSourceId")); rawMSID != "" {
			if reqAssetID, parseErr := idcodec.ParseFlexibleID(rawMSID); parseErr == nil && reqAssetID > 0 && reqAssetID != claims.AssetID {
				return 0, ticket.Claims{}, false, http.StatusForbidden, "ticket asset mismatch"
			}
		}
		return claims.AssetID, claims, true, 0, ""
	}

	tok := extractEmbyToken(r)
	if tok == "" {
		return 0, ticket.Claims{}, false, http.StatusUnauthorized, "missing authentication token"
	}
	p, err := a.identity.ResolveToken(r.Context(), tok)
	if err != nil {
		if errors.Is(err, identity.ErrDisabled) {
			return 0, ticket.Claims{}, false, http.StatusForbidden, "user account disabled"
		}
		return 0, ticket.Claims{}, false, http.StatusUnauthorized, "invalid or expired token"
	}
	detail, err := a.catalog.GetDetail(r.Context(), userAccessFromUser(p.User), itemID)
	if err != nil {
		if errors.Is(err, catalog.ErrForbidden) {
			return 0, ticket.Claims{}, false, http.StatusForbidden, "access denied"
		}
		if errors.Is(err, catalog.ErrNotFound) {
			return 0, ticket.Claims{}, false, http.StatusNotFound, "item not found"
		}
		return 0, ticket.Claims{}, false, http.StatusInternalServerError, "catalog error"
	}
	assetID := selectAssetID(detail.Versions, queryParam(r.URL.Query(), "MediaSourceId"))
	if assetID <= 0 {
		return 0, ticket.Claims{}, false, http.StatusNotFound, "no playable asset found"
	}
	return assetID, ticket.Claims{}, false, 0, ""
}

func resolveVersionAssetWindow(version catalog.MediaVersion, asset catalog.MediaAsset) (startMS, endMS int64, active bool) {
	for _, seg := range version.Segments {
		if seg.AssetID != asset.ID {
			continue
		}
		end := seg.EndMS
		if end <= 0 && asset.DurationMS > seg.StartMS {
			end = asset.DurationMS
		}
		if seg.StartMS > 0 || (end > 0 && asset.DurationMS > 0 && end < asset.DurationMS) {
			return seg.StartMS, end, true
		}
		return 0, 0, false
	}
	return 0, 0, false
}

func detailContainsAsset(versions []catalog.MediaVersion, assetID int64) bool {
	if assetID <= 0 {
		return false
	}
	for _, v := range versions {
		for _, a := range v.Assets {
			if a.ID == assetID {
				return true
			}
		}
	}
	return false
}

// DELETE /emby/Videos/ActiveEncodings
func (a *Adapter) handleDeleteActiveEncodings(w http.ResponseWriter, r *http.Request) {
	principal, ok := principalFromContext(r.Context())
	if !ok {
		writeEmbyError(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	q := r.URL.Query()
	targetSessionID := principal.SessionID

	if rawPlaySessionID := strings.TrimSpace(queryParam(q, "PlaySessionId")); rawPlaySessionID != "" {
		if parsedID, err := idcodec.ParseFlexibleID(rawPlaySessionID); err == nil && parsedID > 0 {
			if !a.canControlSession(principal, parsedID) {
				writeEmbyError(w, http.StatusForbidden, "cannot cancel another user's encoding session")
				return
			}
			targetSessionID = parsedID
		}
	} else if rawDeviceID := strings.TrimSpace(queryParam(q, "DeviceId")); rawDeviceID != "" && !strings.EqualFold(rawDeviceID, principal.DeviceID) {
		now := a.now().UTC()
		var matchedOwn int64
		var matchedOther int64
		a.remoteMu.RLock()
		for sid, rc := range a.remoteCaps {
			if a.isRemoteCapExpired(rc, now) {
				continue
			}
			if !strings.EqualFold(rc.DeviceID, rawDeviceID) {
				continue
			}
			if rc.UserID == principal.User.ID || principal.User.IsAdmin() {
				matchedOwn = sid
				break
			}
			matchedOther = sid
		}
		a.remoteMu.RUnlock()

		if matchedOwn > 0 {
			targetSessionID = matchedOwn
		} else if matchedOther > 0 {
			writeEmbyError(w, http.StatusForbidden, "cannot cancel another user's encoding session")
			return
		}
	}

	if a.releaseSession != nil && targetSessionID > 0 {
		a.releaseSession(targetSessionID)
	}
	w.WriteHeader(http.StatusNoContent)
}

// GET/HEAD /emby/Items/{itemId}/Images/{imageType}
func (a *Adapter) handleItemImage(w http.ResponseWriter, r *http.Request) {
	if a.catalog == nil || a.mediaPlane == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "media service unavailable")
		return
	}

	itemID, err := idcodec.ParseFlexibleID(r.PathValue("itemId"))
	if err != nil {
		writeEmbyError(w, http.StatusBadRequest, "invalid itemId")
		return
	}

	imageType := strings.ToLower(strings.TrimSpace(r.PathValue("imageType")))
	extractBlobKey := func(sum catalog.ItemSummary) (string, bool) {
		switch imageType {
		case "primary", "thumb", "logo", "banner", "box", "disc":
			return sum.PosterBlobKey, true
		case "backdrop", "art":
			return sum.BackdropBlobKey, true
		default:
			return "", false
		}
	}

	if tok := extractEmbyToken(r); tok != "" {
		if a.identity == nil {
			writeEmbyError(w, http.StatusServiceUnavailable, "identity service unavailable")
			return
		}
		p, err := a.identity.ResolveToken(r.Context(), tok)
		if err != nil {
			if errors.Is(err, identity.ErrDisabled) {
				writeEmbyError(w, http.StatusForbidden, "user account disabled")
				return
			}
			writeEmbyError(w, http.StatusUnauthorized, "invalid or expired token")
			return
		}
		access := userAccessFromUser(p.User)
		summary, err := a.resolveItemSummary(r.Context(), access, itemID)
		if err != nil {
			if errors.Is(err, catalog.ErrNotFound) {
				if entity, entErr := a.catalog.GetEntity(r.Context(), itemID); entErr == nil {
					if imageType != "primary" && imageType != "thumb" {
						writeEmbyError(w, http.StatusNotFound, "unsupported image type")
						return
					}
					if entity.ImageBlobKey == "" {
						writeEmbyError(w, http.StatusNotFound, "image not found")
						return
					}
					if err := a.mediaPlane.ServeImage(r.Context(), w, r, parseImageRequest(r, entity.ImageBlobKey)); err != nil {
						writeMediaPlaneError(w, err)
					}
					return
				}
			}
			writeCatalogError(w, err)
			return
		}
		blobKey, supported := extractBlobKey(summary)
		if !supported {
			writeEmbyError(w, http.StatusNotFound, "unsupported image type")
			return
		}
		if blobKey == "" {
			writeEmbyError(w, http.StatusNotFound, "image not found")
			return
		}
		if err := a.mediaPlane.ServeImage(r.Context(), w, r, parseImageRequest(r, blobKey)); err != nil {
			writeMediaPlaneError(w, err)
		}
		return
	}

	if ticket.ExtractQueryParam(r.URL.RawQuery, ticket.QueryParam) == "" {
		writeEmbyError(w, http.StatusUnauthorized, "missing authentication token")
		return
	}
	if a.identity == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "identity service unavailable")
		return
	}

	// Fast-reject malformed, unknown-epoch, and expired b1 tickets BEFORE any
	// catalog or identity lookup to prevent pre-auth DB lookup amplification.
	if !a.precheckBlobTicket(r) {
		writeEmbyError(w, http.StatusUnauthorized, "invalid or expired ticket")
		return
	}

	// Resolve target blobKey from catalog index (UserID=0 avoids user hydration)
	// and verify the object-bound HMAC + revocation cache BEFORE any identity DB lookup.
	var (
		summary      catalog.ItemSummary
		blobKey      string
		supported    bool
		isEntityImg  bool
	)
	summary, err = a.resolveItemSummary(r.Context(), catalog.UserAccess{AllLibraries: true}, itemID)
	if err != nil {
		if errors.Is(err, catalog.ErrNotFound) {
			if entity, entErr := a.catalog.GetEntity(r.Context(), itemID); entErr == nil && (imageType == "primary" || imageType == "thumb") && entity.ImageBlobKey != "" {
				blobKey = entity.ImageBlobKey
				supported = true
				isEntityImg = true
			}
		}
		if !isEntityImg {
			writeEmbyError(w, http.StatusUnauthorized, "invalid or expired ticket")
			return
		}
	} else {
		blobKey, supported = extractBlobKey(summary)
	}
	if !supported || blobKey == "" {
		writeEmbyError(w, http.StatusUnauthorized, "invalid or expired ticket")
		return
	}

	claims, err := a.mediaPlane.AuthorizeBlobRequest(r, blobKey)
	if err != nil {
		if errors.Is(err, mediaplane.ErrForbidden) {
			writeEmbyError(w, http.StatusForbidden, "ticket scope mismatch")
			return
		}
		writeEmbyError(w, http.StatusUnauthorized, "invalid or expired ticket")
		return
	}

	u, err := a.identity.GetUser(r.Context(), claims.UserID)
	if err != nil {
		writeEmbyError(w, http.StatusUnauthorized, "invalid ticket user")
		return
	}
	if u.Disabled {
		writeEmbyError(w, http.StatusForbidden, "user account disabled")
		return
	}
	if claims.PolicyVersion < u.PolicyVersion {
		writeEmbyError(w, http.StatusUnauthorized, "stale ticket policy")
		return
	}
	if !isEntityImg && !userAccessFromUser(u).AllowsItem(&summary) {
		writeEmbyError(w, http.StatusForbidden, "forbidden")
		return
	}

	// Direct in-process image/blob delivery via unified mediaplane imaging (NO HTTP 302 redirect).
	if err := a.mediaPlane.ServeImage(r.Context(), w, r, parseImageRequest(r, blobKey)); err != nil {
		writeMediaPlaneError(w, err)
	}
}

func (a *Adapter) resolveItemSummary(ctx context.Context, access catalog.UserAccess, itemID int64) (catalog.ItemSummary, error) {
	summary, err := a.catalog.GetItemSummary(ctx, access, itemID)
	if err == nil {
		return summary, nil
	}
	if errors.Is(err, catalog.ErrForbidden) {
		return catalog.ItemSummary{}, err
	}
	detail, detErr := a.catalog.GetDetail(ctx, access, itemID)
	if detErr != nil {
		return catalog.ItemSummary{}, detErr
	}
	return detail.ItemSummary, nil
}

// GET/HEAD /emby/Items/{itemId}/Download and /emby/Items/{itemId}/File
func (a *Adapter) handleItemDownload(w http.ResponseWriter, r *http.Request) {
	if a.catalog == nil || a.mediaPlane == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "media service unavailable")
		return
	}

	principal, _ := principalFromContext(r.Context())
	if !principal.User.AllowDownload {
		writeEmbyError(w, http.StatusForbidden, "content downloading is disabled for this user")
		return
	}

	itemID, err := idcodec.ParseFlexibleID(r.PathValue("itemId"))
	if err != nil {
		writeEmbyError(w, http.StatusBadRequest, "invalid itemId")
		return
	}

	detail, err := a.catalog.GetDetail(r.Context(), userAccessFromUser(principal.User), itemID)
	if err != nil {
		writeCatalogError(w, err)
		return
	}

	asset, ok := selectAsset(detail.Versions, queryParam(r.URL.Query(), "MediaSourceId"))
	if !ok || asset.ID <= 0 {
		writeEmbyError(w, http.StatusNotFound, "no downloadable asset found")
		return
	}

	filename := strings.TrimSpace(path.Base(strings.ReplaceAll(asset.RelPath, "\\", "/")))
	if filename == "" || filename == "." || filename == "/" {
		ext := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(asset.Container)), ".")
		if ext == "" {
			ext = "bin"
		}
		filename = fmt.Sprintf("item-%d.%s", itemID, ext)
	}
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": filename}))

	if err := a.mediaPlane.ServeDirect(r.Context(), w, r, asset.ID); err != nil {
		w.Header().Del("Content-Disposition")
		writeMediaPlaneError(w, err)
	}
}

// GET/HEAD /emby/Videos/{itemId}/Trickplay/{width}/{index}.bif
// GET/HEAD /emby/Videos/{itemId}/Trickplay.bif
// GET/HEAD /emby/Videos/{itemId}/index.bif
// GET/HEAD /emby/Items/{itemId}/Trickplay.bif
func (a *Adapter) handleTrickplayBIF(w http.ResponseWriter, r *http.Request) {
	if a.catalog == nil || a.mediaPlane == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "media service unavailable")
		return
	}

	if rawWidth := strings.TrimSpace(r.PathValue("width")); rawWidth != "" {
		wVal, err := strconv.Atoi(rawWidth)
		if err != nil || wVal <= 0 {
			writeEmbyError(w, http.StatusBadRequest, "invalid trickplay width")
			return
		}
	}
	if bifFile := strings.ToLower(strings.TrimSpace(r.PathValue("bifFile"))); bifFile != "" {
		if !strings.HasSuffix(bifFile, ".bif") {
			writeEmbyError(w, http.StatusNotFound, "not found")
			return
		}
	}

	itemID, err := idcodec.ParseFlexibleID(r.PathValue("itemId"))
	if err != nil {
		writeEmbyError(w, http.StatusBadRequest, "invalid itemId")
		return
	}

	var assetID int64
	if tok := extractEmbyToken(r); tok != "" {
		if a.identity == nil {
			writeEmbyError(w, http.StatusServiceUnavailable, "identity service unavailable")
			return
		}
		p, err := a.identity.ResolveToken(r.Context(), tok)
		if err != nil {
			if errors.Is(err, identity.ErrDisabled) {
				writeEmbyError(w, http.StatusForbidden, "user account disabled")
				return
			}
			writeEmbyError(w, http.StatusUnauthorized, "invalid or expired token")
			return
		}
		detail, err := a.catalog.GetDetail(r.Context(), userAccessFromUser(p.User), itemID)
		if err != nil {
			writeCatalogError(w, err)
			return
		}
		assetID = selectAssetID(detail.Versions, queryParam(r.URL.Query(), "MediaSourceId"))
	} else if ticket.ExtractQueryParam(r.URL.RawQuery, ticket.QueryParam) != "" {
		claims, err := a.mediaPlane.AuthorizeRequest(r)
		if err != nil {
			if errors.Is(err, mediaplane.ErrForbidden) {
				writeEmbyError(w, http.StatusForbidden, "ticket scope mismatch")
				return
			}
			writeEmbyError(w, http.StatusUnauthorized, "invalid or expired ticket")
			return
		}
		access := catalog.UserAccess{AllLibraries: true}
		if a.identity != nil && claims.UserID > 0 {
			u, err := a.identity.GetUser(r.Context(), claims.UserID)
			if err != nil {
				writeEmbyError(w, http.StatusUnauthorized, "invalid ticket user")
				return
			}
			if u.Disabled {
				writeEmbyError(w, http.StatusForbidden, "user account disabled")
				return
			}
			access = userAccessFromUser(u)
		}
		detail, err := a.catalog.GetDetail(r.Context(), access, itemID)
		if err != nil {
			writeCatalogError(w, err)
			return
		}
		if claims.AssetID > 0 {
			if !assetBelongsToVersions(detail.Versions, claims.AssetID) {
				writeEmbyError(w, http.StatusForbidden, "ticket asset does not belong to item")
				return
			}
			assetID = claims.AssetID
		} else {
			assetID = selectAssetID(detail.Versions, queryParam(r.URL.Query(), "MediaSourceId"))
		}
	} else {
		writeEmbyError(w, http.StatusUnauthorized, "missing authentication token")
		return
	}

	if assetID <= 0 {
		writeEmbyError(w, http.StatusNotFound, "no playable asset found")
		return
	}

	if err := a.mediaPlane.ServeTrickplayBIF(r.Context(), w, r, assetID); err != nil {
		writeMediaPlaneError(w, err)
	}
}

func assetBelongsToVersions(versions []catalog.MediaVersion, assetID int64) bool {
	for _, v := range versions {
		for _, asset := range v.Assets {
			if asset.ID == assetID {
				return true
			}
		}
	}
	return false
}

func selectAsset(versions []catalog.MediaVersion, rawMediaSourceID string) (catalog.MediaAsset, bool) {
	var wantID int64
	if strings.TrimSpace(rawMediaSourceID) != "" {
		if id, err := idcodec.ParseFlexibleID(rawMediaSourceID); err == nil {
			wantID = id
		}
	}
	var fallback catalog.MediaAsset
	var hasFallback bool
	for _, v := range versions {
		for _, asset := range v.Assets {
			if wantID > 0 && asset.ID == wantID {
				return asset, true
			}
			if !hasFallback || v.IsDefault {
				fallback = asset
				hasFallback = true
			}
		}
	}
	return fallback, hasFallback
}

func selectAssetID(versions []catalog.MediaVersion, rawMediaSourceID string) int64 {
	asset, ok := selectAsset(versions, rawMediaSourceID)
	if !ok {
		return 0
	}
	return asset.ID
}

func writeMediaPlaneError(w http.ResponseWriter, err error) {
	if err == nil || errors.Is(err, context.Canceled) {
		return
	}
	switch {
	case errors.Is(err, mediaplane.ErrUnauthorized), errors.Is(err, mediaplane.ErrTicketRevoked):
		writeEmbyError(w, http.StatusUnauthorized, "unauthorized")
	case errors.Is(err, mediaplane.ErrForbidden):
		writeEmbyError(w, http.StatusForbidden, "forbidden")
	case errors.Is(err, mediaplane.ErrAssetNotFound), errors.Is(err, mediaplane.ErrBlobNotFound), errors.Is(err, mediaplane.ErrTrackNotFound), errors.Is(err, mediaplane.ErrInvalidSegment):
		writeEmbyError(w, http.StatusNotFound, "not found")
	case errors.Is(err, mediaplane.ErrInvalidRequest):
		writeEmbyError(w, http.StatusBadRequest, "invalid request")
	case errors.Is(err, mediaplane.ErrPoolExhausted), errors.Is(err, mediaplane.ErrNoTranscoder):
		w.Header().Set("Retry-After", "2")
		writeEmbyError(w, http.StatusServiceUnavailable, "transcode service unavailable")
	default:
		writeEmbyError(w, http.StatusInternalServerError, "media delivery error")
	}
}

// --- Playstate Write-Through Endpoints (ms <-> 100ns ticks at edge) ---

type playbackProgressRequest struct {
	ItemID        string `json:"ItemId"`
	MediaSourceID string `json:"MediaSourceId"`
	PositionTicks int64  `json:"PositionTicks"`
	IsPaused      bool   `json:"IsPaused"`
	PlayMethod    string `json:"PlayMethod"`
	PlaySessionID string `json:"PlaySessionId"`
	EventName     string `json:"EventName"`
}

// POST /emby/Sessions/Playing
func (a *Adapter) handleSessionPlaying(w http.ResponseWriter, r *http.Request) {
	a.handlePlaybackHeartbeat(w, r)
}

// POST /emby/Sessions/Playing/Progress
func (a *Adapter) handleSessionPlayingProgress(w http.ResponseWriter, r *http.Request) {
	a.handlePlaybackHeartbeat(w, r)
}

func (a *Adapter) handlePlaybackHeartbeat(w http.ResponseWriter, r *http.Request) {
	if a.playstate == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "playstate service unavailable")
		return
	}
	principal, _ := principalFromContext(r.Context())

	var req playbackProgressRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeEmbyError(w, http.StatusBadRequest, "invalid progress body")
		return
	}
	itemID, err := idcodec.ParseFlexibleID(req.ItemID)
	if err != nil {
		writeEmbyError(w, http.StatusBadRequest, "invalid ItemId")
		return
	}

	if a.catalog != nil {
		access := userAccessFromUser(principal.User)
		if _, err := a.catalog.GetItemStaticSummary(r.Context(), access, itemID); err != nil {
			writeCatalogError(w, err)
			return
		}
	}

	var assetID int64
	if strings.TrimSpace(req.MediaSourceID) != "" {
		if id, err := idcodec.ParseFlexibleID(req.MediaSourceID); err == nil {
			assetID = id
		}
	}

	a.playstate.ReportHeartbeat(r.Context(), playstate.ActiveStream{
		SessionID:  principal.SessionID,
		UserID:     principal.User.ID,
		ItemID:     itemID,
		AssetID:    assetID,
		Tier:       mapPlayMethodToTier(req.PlayMethod),
		PositionMS: ticksToMS(req.PositionTicks),
		Paused:     req.IsPaused,
	}, a.now().UTC())

	w.WriteHeader(http.StatusNoContent)
}

// POST /emby/Sessions/Playing/Stopped
func (a *Adapter) handleSessionPlayingStopped(w http.ResponseWriter, r *http.Request) {
	if a.playstate == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "playstate service unavailable")
		return
	}
	principal, _ := principalFromContext(r.Context())

	var req playbackProgressRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeEmbyError(w, http.StatusBadRequest, "invalid stopped body")
		return
	}
	itemID, err := idcodec.ParseFlexibleID(req.ItemID)
	if err != nil {
		writeEmbyError(w, http.StatusBadRequest, "invalid ItemId")
		return
	}

	var durationMS int64
	if a.catalog != nil {
		access := userAccessFromUser(principal.User)
		summary, err := a.catalog.GetItemStaticSummary(r.Context(), access, itemID)
		if err != nil {
			writeCatalogError(w, err)
			return
		}
		durationMS = summary.DurationMS
	}

	if _, err := a.playstate.ReportStopped(
		r.Context(),
		principal.SessionID,
		principal.User.ID,
		itemID,
		ticksToMS(req.PositionTicks),
		durationMS,
		a.now().UTC(),
	); err != nil {
		writeEmbyError(w, http.StatusInternalServerError, "failed to record playback stop")
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// POST /emby/Users/{userId}/PlayedItems/{itemId}
func (a *Adapter) handleMarkPlayed(w http.ResponseWriter, r *http.Request) {
	a.handleSetWatched(w, r, true)
}

// DELETE /emby/Users/{userId}/PlayedItems/{itemId}
func (a *Adapter) handleUnmarkPlayed(w http.ResponseWriter, r *http.Request) {
	a.handleSetWatched(w, r, false)
}

func (a *Adapter) handleSetWatched(w http.ResponseWriter, r *http.Request, watched bool) {
	if a.playstate == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "playstate service unavailable")
		return
	}
	principal, _ := principalFromContext(r.Context())
	targetUserID, access, status, msg := a.resolveUserAccess(r.Context(), principal, r.PathValue("userId"))
	if status != 0 {
		writeEmbyError(w, status, msg)
		return
	}
	itemID, err := idcodec.ParseFlexibleID(r.PathValue("itemId"))
	if err != nil {
		writeEmbyError(w, http.StatusBadRequest, "invalid itemId")
		return
	}
	if a.catalog != nil {
		if _, err := a.catalog.GetItemSummary(r.Context(), access, itemID); err != nil {
			writeCatalogError(w, err)
			return
		}
	}

	st, err := a.playstate.SetWatched(r.Context(), targetUserID, itemID, watched, a.now().UTC())
	if err != nil {
		writeEmbyError(w, http.StatusInternalServerError, "failed to update played state")
		return
	}
	writeJSON(w, http.StatusOK, playstateToUserItemDataDto(st))
}

// POST /emby/Users/{userId}/FavoriteItems/{itemId}
func (a *Adapter) handleMarkFavorite(w http.ResponseWriter, r *http.Request) {
	a.handleSetFavorite(w, r, true)
}

// DELETE /emby/Users/{userId}/FavoriteItems/{itemId}
func (a *Adapter) handleUnmarkFavorite(w http.ResponseWriter, r *http.Request) {
	a.handleSetFavorite(w, r, false)
}

func (a *Adapter) handleSetFavorite(w http.ResponseWriter, r *http.Request, favorite bool) {
	if a.playstate == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "playstate service unavailable")
		return
	}
	principal, _ := principalFromContext(r.Context())
	targetUserID, access, status, msg := a.resolveUserAccess(r.Context(), principal, r.PathValue("userId"))
	if status != 0 {
		writeEmbyError(w, status, msg)
		return
	}
	itemID, err := idcodec.ParseFlexibleID(r.PathValue("itemId"))
	if err != nil {
		writeEmbyError(w, http.StatusBadRequest, "invalid itemId")
		return
	}
	if a.catalog != nil {
		if _, err := a.catalog.GetItemSummary(r.Context(), access, itemID); err != nil {
			writeCatalogError(w, err)
			return
		}
	}

	st, err := a.playstate.SetFavorite(r.Context(), targetUserID, itemID, favorite)
	if err != nil {
		writeEmbyError(w, http.StatusInternalServerError, "failed to update favorite state")
		return
	}
	writeJSON(w, http.StatusOK, playstateToUserItemDataDto(st))
}

func playstateToUserItemDataDto(st playstate.ItemState) userItemDataDto {
	return userItemDataDto{
		PlaybackPositionTicks: msToTicks(st.PositionMS),
		PlayCount:             st.PlayCount,
		IsFavorite:            st.Favorite,
		Played:                st.Watched,
		LastPlayedDate:        formatUnixTimestamp(st.LastPlayedUnix),
		Key:                   idcodec.EncodeHex32(st.ItemID),
	}
}

// --- Sessions & Emby-Local Remote Control over Bus ---

type playerStateInfoDto struct {
	PositionTicks int64  `json:"PositionTicks,omitempty"`
	IsPaused      bool   `json:"IsPaused"`
	PlayMethod    string `json:"PlayMethod,omitempty"`
}

type sessionInfoDto struct {
	ID                    string              `json:"Id"`
	UserID                string              `json:"UserId"`
	UserName              string              `json:"UserName,omitempty"`
	Client                string              `json:"Client,omitempty"`
	DeviceID              string              `json:"DeviceId,omitempty"`
	DeviceName            string              `json:"DeviceName,omitempty"`
	ServerID              string              `json:"ServerId"`
	SupportsRemoteControl bool                `json:"SupportsRemoteControl"`
	PlayableMediaTypes    []string            `json:"PlayableMediaTypes,omitempty"`
	SupportedCommands     []string            `json:"SupportedCommands,omitempty"`
	NowPlayingItem        *baseItemDto        `json:"NowPlayingItem,omitempty"`
	PlayState             *playerStateInfoDto `json:"PlayState,omitempty"`
	LastActivityDate      string              `json:"LastActivityDate,omitempty"`
}

type capabilitiesRequest struct {
	PlayableMediaTypes   []string `json:"PlayableMediaTypes"`
	SupportedCommands    []string `json:"SupportedCommands"`
	SupportsMediaControl bool     `json:"SupportsMediaControl"`
}

// GET /emby/Sessions
func (a *Adapter) handleGetSessions(w http.ResponseWriter, r *http.Request) {
	principal, _ := principalFromContext(r.Context())
	out := a.collectAuthorizedSessions(r.Context(), principal)
	writeJSON(w, http.StatusOK, out)
}

func (a *Adapter) collectAuthorizedSessions(ctx context.Context, principal identity.Principal) []sessionInfoDto {
	now := a.now().UTC()
	access := userAccessFromUser(principal.User)

	seen := make(map[int64]struct{})
	out := make([]sessionInfoDto, 0)

	if a.playstate != nil {
		for _, st := range a.playstate.ActiveStreams(now) {
			if !principal.User.IsAdmin() && st.UserID != principal.User.ID {
				continue
			}
			seen[st.SessionID] = struct{}{}
			dto := sessionInfoDto{
				ID:               idcodec.EncodeHex32(st.SessionID),
				UserID:           idcodec.EncodeHex32(st.UserID),
				ServerID:         a.serverID,
				LastActivityDate: formatUnixTimestamp(st.UpdatedAt),
				PlayState: &playerStateInfoDto{
					PositionTicks: msToTicks(st.PositionMS),
					IsPaused:      st.Paused,
					PlayMethod:    mapTierToPlayMethod(st.Tier),
				},
			}
			if st.UserID == principal.User.ID {
				dto.UserName = principal.User.Username
				dto.Client = principal.ClientName
				dto.DeviceID = principal.DeviceID
			}
			a.applyRemoteCaps(&dto, st.SessionID)
			if a.catalog != nil && st.ItemID > 0 {
				if summary, err := a.catalog.GetItemSummary(ctx, access, st.ItemID); err == nil {
					itemDto := a.toBaseItemDtoFromSummary(&summary, requestedFields{})
					dto.NowPlayingItem = &itemDto
				}
			}
			out = append(out, dto)
		}
	}

	// Include Emby sessions registered with remote-control capabilities even when idle.
	a.remoteMu.RLock()
	for sid, rc := range a.remoteCaps {
		if a.isRemoteCapExpired(rc, now) {
			continue
		}
		if _, already := seen[sid]; already {
			continue
		}
		if !principal.User.IsAdmin() && rc.UserID != principal.User.ID {
			continue
		}
		out = append(out, sessionInfoDto{
			ID:                    idcodec.EncodeHex32(rc.SessionID),
			UserID:                idcodec.EncodeHex32(rc.UserID),
			Client:                rc.Client,
			DeviceID:              rc.DeviceID,
			DeviceName:            rc.DeviceName,
			ServerID:              a.serverID,
			SupportsRemoteControl: rc.SupportsMediaControl,
			PlayableMediaTypes:    slices.Clone(rc.PlayableMediaTypes),
			SupportedCommands:     slices.Clone(rc.SupportedCommands),
			LastActivityDate:      formatUnixTimestamp(rc.UpdatedAtUnix),
		})
	}
	a.remoteMu.RUnlock()

	return out
}

func (a *Adapter) applyRemoteCaps(dto *sessionInfoDto, sessionID int64) {
	now := a.now().UTC()
	a.remoteMu.RLock()
	rc, ok := a.remoteCaps[sessionID]
	a.remoteMu.RUnlock()
	if !ok || a.isRemoteCapExpired(rc, now) {
		return
	}
	dto.SupportsRemoteControl = rc.SupportsMediaControl
	if len(rc.PlayableMediaTypes) > 0 {
		dto.PlayableMediaTypes = slices.Clone(rc.PlayableMediaTypes)
	}
	if len(rc.SupportedCommands) > 0 {
		dto.SupportedCommands = slices.Clone(rc.SupportedCommands)
	}
	if rc.Client != "" {
		dto.Client = rc.Client
	}
	if rc.DeviceID != "" {
		dto.DeviceID = rc.DeviceID
	}
	if rc.DeviceName != "" {
		dto.DeviceName = rc.DeviceName
	}
}

// POST /emby/Sessions/Capabilities & /emby/Sessions/Capabilities/Full
func (a *Adapter) handlePostCapabilities(w http.ResponseWriter, r *http.Request) {
	principal, _ := principalFromContext(r.Context())
	var req capabilitiesRequest
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&req)
	}
	hdr := extractClientHeader(r)
	now := a.now().UTC()
	caps := sessionCapabilities{
		SessionID:            principal.SessionID,
		UserID:               principal.User.ID,
		Client:               firstNonEmpty(hdr.Client, principal.ClientName),
		DeviceID:             firstNonEmpty(hdr.DeviceID, principal.DeviceID),
		DeviceName:           firstNonEmpty(hdr.Device, principal.ClientName),
		SupportsMediaControl: req.SupportsMediaControl,
		PlayableMediaTypes:   req.PlayableMediaTypes,
		SupportedCommands:    req.SupportedCommands,
		UpdatedAtUnix:        now.Unix(),
		updatedAt:            now,
	}

	a.putRemoteCaps(caps)

	if a.eventBus != nil {
		_ = a.eventBus.Publish(r.Context(), topicEmbyRemoteControl, remoteControlBusMsg{
			Kind:         "capabilities",
			Capabilities: &caps,
		})
	}
	w.WriteHeader(http.StatusNoContent)
}

// POST /emby/Sessions/{sessionId}/Playing/{command}
func (a *Adapter) handleRemotePlayCommand(w http.ResponseWriter, r *http.Request) {
	principal, ok := principalFromContext(r.Context())
	if !ok {
		writeEmbyError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	sessionID, err := idcodec.ParseFlexibleID(r.PathValue("sessionId"))
	if err != nil {
		writeEmbyError(w, http.StatusBadRequest, "invalid sessionId")
		return
	}
	command := strings.TrimSpace(r.PathValue("command"))
	if command == "" {
		writeEmbyError(w, http.StatusBadRequest, "missing command")
		return
	}
	if !a.canControlSession(principal, sessionID) {
		writeEmbyError(w, http.StatusForbidden, "cannot control another user's session")
		return
	}

	var seekTicks *int64
	if rawSeek := strings.TrimSpace(queryParam(r.URL.Query(), "SeekPositionTicks")); rawSeek != "" {
		if v, err := strconv.ParseInt(rawSeek, 10, 64); err == nil && v >= 0 {
			seekTicks = &v
		}
	}
	if seekTicks == nil && r.Body != nil {
		var body struct {
			SeekPositionTicks *int64 `json:"SeekPositionTicks"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err == nil && body.SeekPositionTicks != nil && *body.SeekPositionTicks >= 0 {
			seekTicks = body.SeekPositionTicks
		}
	}

	if a.eventBus != nil {
		_ = a.eventBus.Publish(r.Context(), topicEmbyRemoteControl, remoteControlBusMsg{
			Kind:              "command",
			SessionID:         sessionID,
			Command:           command,
			SeekPositionTicks: seekTicks,
			ControllingUserID: principal.User.ID,
		})
	} else {
		a.pushPlaystateCommand(sessionID, command, seekTicks, principal.User.ID)
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *Adapter) canControlSession(principal identity.Principal, sessionID int64) bool {
	if principal.User.IsAdmin() {
		return true
	}
	if sessionID <= 0 || principal.User.ID <= 0 {
		return false
	}
	if sessionID == principal.SessionID {
		return true
	}
	now := a.now().UTC()
	a.remoteMu.RLock()
	rc, ok := a.remoteCaps[sessionID]
	a.remoteMu.RUnlock()
	if ok && !a.isRemoteCapExpired(rc, now) && rc.UserID == principal.User.ID {
		return true
	}
	if a.playstate != nil {
		for _, st := range a.playstate.ActiveStreams(a.now().UTC()) {
			if st.SessionID == sessionID && st.UserID == principal.User.ID {
				return true
			}
		}
	}
	return false
}

// --- Helper Functions ---

func mapPlayMethodToTier(playMethod string) string {
	switch strings.ToLower(strings.TrimSpace(playMethod)) {
	case "directplay":
		return string(playback.TierDirectPlay)
	case "directstream":
		return string(playback.TierCMAFRemux)
	case "transcode":
		return "transcode"
	default:
		return string(playback.TierDirectPlay)
	}
}

func mapTierToPlayMethod(tier string) string {
	switch strings.ToLower(strings.TrimSpace(tier)) {
	case string(playback.TierDirectPlay):
		return "DirectPlay"
	case string(playback.TierCMAFRemux), string(playback.TierDemuxedHybrid):
		return "DirectStream"
	default:
		return "Transcode"
	}
}

func appendSplitLower(dst []string, raw string) []string {
	for _, part := range strings.Split(raw, ",") {
		v := strings.ToLower(strings.TrimSpace(part))
		if v == "" {
			continue
		}
		if !slices.Contains(dst, v) {
			dst = append(dst, v)
		}
	}
	return dst
}

func appendUnique(dst []string, vals ...string) []string {
	for _, v := range vals {
		if !slices.Contains(dst, v) {
			dst = append(dst, v)
		}
	}
	return dst
}

func minPositiveInt64(a, b int64) int64 {
	if a <= 0 {
		return b
	}
	if b <= 0 {
		return a
	}
	if a < b {
		return a
	}
	return b
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func normalizeEmbyCodec(codec string) string {
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "avc", "avc1":
		return "h264"
	case "h265", "hvc1", "hev1":
		return "hevc"
	default:
		return strings.ToLower(strings.TrimSpace(codec))
	}
}

type codecDenials struct {
	denyHDR   bool
	denyDV    bool
	deny10Bit bool
}

func applyContainerProfile(cap *playback.ClientCapability, cp embyContainerProfile, denials *codecDenials) {
	rawContainers := appendSplitLower(nil, cp.Container)
	normContainers := make([]string, 0, len(rawContainers))
	for _, c := range rawContainers {
		if nc := normalizeEmbyContainer(c); nc != "" {
			normContainers = appendUnique(normContainers, nc)
		}
	}

	for _, cond := range cp.Conditions {
		prop := strings.ToLower(strings.TrimSpace(cond.Property))
		op := strings.ToLower(strings.TrimSpace(cond.Condition))
		val := strings.TrimSpace(cond.Value)

		switch {
		case prop == "container" && op == "notequals":
			excluded := splitPipeOrCommaLower(val)
			excludeContainersFromCap(cap, excluded)

		case prop == "videocodec" && op == "notequals":
			excluded := splitPipeOrCommaLower(val)
			excludeVideoCodecsFromCap(cap, normContainers, excluded)

		case prop == "audiocodec" && op == "notequals":
			excluded := splitPipeOrCommaLower(val)
			excludeAudioCodecsFromCap(cap, normContainers, excluded)

		default:
			if len(normContainers) == 0 || len(cap.Containers) == 0 || containerListOverlaps(cp.Container, cap.Containers) {
				applyGlobalCodecCondition(cap, cond, denials)
			}
		}
	}
}

func containerListOverlaps(csv string, active []string) bool {
	for _, tok := range strings.FieldsFunc(csv, func(r rune) bool { return r == ',' || r == '|' }) {
		nc := normalizeEmbyContainer(tok)
		if nc == "" {
			continue
		}
		if nc == "*" {
			return true
		}
		for _, a := range active {
			if normalizeEmbyContainer(a) == nc {
				return true
			}
		}
	}
	return false
}

func splitPipeOrCommaLower(raw string) []string {
	var out []string
	for _, tok := range strings.FieldsFunc(raw, func(r rune) bool { return r == '|' || r == ',' }) {
		if s := strings.ToLower(strings.TrimSpace(tok)); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func excludeContainersFromCap(cap *playback.ClientCapability, excluded []string) {
	if len(excluded) == 0 {
		return
	}
	isExcluded := func(c string) bool {
		nc := normalizeEmbyContainer(c)
		for _, ex := range excluded {
			if normalizeEmbyContainer(ex) == nc {
				return true
			}
		}
		return false
	}
	filtered := cap.Containers[:0]
	for _, c := range cap.Containers {
		if !isExcluded(c) {
			filtered = append(filtered, c)
		}
	}
	cap.Containers = filtered

	keptProfiles := cap.DirectPlayProfiles[:0]
	for _, prof := range cap.DirectPlayProfiles {
		keptCont := prof.Containers[:0]
		for _, c := range prof.Containers {
			if !isExcluded(c) {
				keptCont = append(keptCont, c)
			}
		}
		prof.Containers = keptCont
		if len(prof.Containers) > 0 {
			keptProfiles = append(keptProfiles, prof)
		}
	}
	cap.DirectPlayProfiles = keptProfiles
}

func excludeVideoCodecsFromCap(cap *playback.ClientCapability, scopeContainers, excluded []string) {
	if len(excluded) == 0 {
		return
	}
	isExcluded := func(c string) bool {
		nc := normalizeEmbyCodec(c)
		for _, ex := range excluded {
			if normalizeEmbyCodec(ex) == nc {
				return true
			}
		}
		return false
	}
	if len(scopeContainers) == 0 {
		filtered := cap.VideoCodecs[:0]
		for _, c := range cap.VideoCodecs {
			if !isExcluded(c) {
				filtered = append(filtered, c)
			}
		}
		cap.VideoCodecs = filtered
	}
	for i := range cap.DirectPlayProfiles {
		if len(scopeContainers) > 0 && !profileHasAnyContainer(cap.DirectPlayProfiles[i].Containers, scopeContainers) {
			continue
		}
		kept := cap.DirectPlayProfiles[i].VideoCodecs[:0]
		for _, c := range cap.DirectPlayProfiles[i].VideoCodecs {
			if !isExcluded(c) {
				kept = append(kept, c)
			}
		}
		cap.DirectPlayProfiles[i].VideoCodecs = kept
	}
}

func excludeAudioCodecsFromCap(cap *playback.ClientCapability, scopeContainers, excluded []string) {
	if len(excluded) == 0 {
		return
	}
	isExcluded := func(c string) bool {
		nc := normalizeEmbyCodec(c)
		for _, ex := range excluded {
			if normalizeEmbyCodec(ex) == nc {
				return true
			}
		}
		return false
	}
	if len(scopeContainers) == 0 {
		filtered := cap.AudioCodecs[:0]
		for _, c := range cap.AudioCodecs {
			if !isExcluded(c) {
				filtered = append(filtered, c)
			}
		}
		cap.AudioCodecs = filtered
	}
	for i := range cap.DirectPlayProfiles {
		if len(scopeContainers) > 0 && !profileHasAnyContainer(cap.DirectPlayProfiles[i].Containers, scopeContainers) {
			continue
		}
		kept := cap.DirectPlayProfiles[i].AudioCodecs[:0]
		for _, c := range cap.DirectPlayProfiles[i].AudioCodecs {
			if !isExcluded(c) {
				kept = append(kept, c)
			}
		}
		cap.DirectPlayProfiles[i].AudioCodecs = kept
	}
}

func profileHasAnyContainer(profContainers, scopeContainers []string) bool {
	for _, pc := range profContainers {
		npc := normalizeEmbyContainer(pc)
		for _, sc := range scopeContainers {
			if npc == sc {
				return true
			}
		}
	}
	return false
}

func applyCodecCondition(dst *playback.CodecConstraint, cap *playback.ClientCapability, codec string, cond embyProfileCondition, denials *codecDenials) {
	prop := strings.ToLower(strings.TrimSpace(cond.Property))
	op := strings.ToLower(strings.TrimSpace(cond.Condition))
	val := strings.TrimSpace(cond.Value)
	switch prop {
	case "width":
		if w := parseConditionUpperBound(op, val); w > 0 && (dst.MaxWidth == 0 || w < dst.MaxWidth) {
			dst.MaxWidth = w
		}
	case "height":
		if h := parseConditionUpperBound(op, val); h > 0 && (dst.MaxHeight == 0 || h < dst.MaxHeight) {
			dst.MaxHeight = h
		}
	case "audiochannels":
		if ch := parseConditionUpperBound(op, val); ch > 0 && (dst.MaxAudioChannels == 0 || ch < dst.MaxAudioChannels) {
			dst.MaxAudioChannels = ch
		} else if op == "notequals" {
			for _, tok := range splitPipeOrCommaLower(val) {
				if v := parsePositiveInt(tok); v == 8 && (dst.MaxAudioChannels == 0 || dst.MaxAudioChannels > 6) {
					dst.MaxAudioChannels = 6
				}
			}
		}
	case "videobitdepth":
		if op == "notequals" {
			if excludesBitDepth10(val) {
				denials.deny10Bit = true
				if dst.MaxBitDepth == 0 || dst.MaxBitDepth > 8 {
					dst.MaxBitDepth = 8
				}
			}
			return
		}
		bd := parseConditionMaxInt(op, val)
		if bd > 0 {
			if bd < 10 {
				denials.deny10Bit = true
			}
			if dst.MaxBitDepth == 0 || bd < dst.MaxBitDepth {
				dst.MaxBitDepth = bd
			}
		}
	case "videolevel":
		if maxW, maxH, ok := parseVideoLevelResolutionCeiling(codec, op, val); ok {
			if maxW > 0 && (dst.MaxWidth == 0 || maxW < dst.MaxWidth) {
				dst.MaxWidth = maxW
			}
			if maxH > 0 && (dst.MaxHeight == 0 || maxH < dst.MaxHeight) {
				dst.MaxHeight = maxH
			}
		}
	case "videoprofile":
		switch op {
		case "equals", "equalsany":
			if profileListAllows10Bit(val) {
				if !denials.deny10Bit && dst.MaxBitDepth == 0 {
					dst.MaxBitDepth = 10
				}
			} else if strings.TrimSpace(val) != "" {
				denials.deny10Bit = true
				if dst.MaxBitDepth == 0 || dst.MaxBitDepth > 8 {
					dst.MaxBitDepth = 8
				}
			}
		case "notequals":
			if profileListAllows10Bit(val) {
				denials.deny10Bit = true
				if dst.MaxBitDepth == 0 || dst.MaxBitDepth > 8 {
					dst.MaxBitDepth = 8
				}
			}
		}
	case "videobitrate":
		if bps := parseConditionUpperBoundInt64(op, val); bps > 0 {
			cap.MaxBitrateBPS = minPositiveInt64(cap.MaxBitrateBPS, bps)
		}
	case "audiobitrate":
		if bps := parseConditionUpperBoundInt64(op, val); bps > 0 {
			if ch := audioChannelsForBitrate(bps); ch > 0 && (dst.MaxAudioChannels == 0 || ch < dst.MaxAudioChannels) {
				dst.MaxAudioChannels = ch
			}
		}
	case "isinterlaced":
		// Progressive-only enforcement is handled by playback.Plan (interlaced video
		// always transcodes); parse cleanly without short-circuiting.
	case "videorangetype":
		applyVideoRangeCondition(&dst.SupportsHDR, &dst.SupportsDV, op, val, denials)
	}
}

func applyGlobalCodecCondition(cap *playback.ClientCapability, cond embyProfileCondition, denials *codecDenials) {
	prop := strings.ToLower(strings.TrimSpace(cond.Property))
	op := strings.ToLower(strings.TrimSpace(cond.Condition))
	val := strings.TrimSpace(cond.Value)
	switch prop {
	case "width":
		if w := parseConditionUpperBound(op, val); w > 0 && (cap.MaxWidth == 0 || w < cap.MaxWidth) {
			cap.MaxWidth = w
		}
	case "height":
		if h := parseConditionUpperBound(op, val); h > 0 && (cap.MaxHeight == 0 || h < cap.MaxHeight) {
			cap.MaxHeight = h
		}
	case "audiochannels":
		if ch := parseConditionUpperBound(op, val); ch > 0 && (cap.MaxAudioChannels == 0 || ch < cap.MaxAudioChannels) {
			cap.MaxAudioChannels = ch
		} else if op == "notequals" {
			for _, tok := range splitPipeOrCommaLower(val) {
				if v := parsePositiveInt(tok); v == 8 && (cap.MaxAudioChannels == 0 || cap.MaxAudioChannels > 6) {
					cap.MaxAudioChannels = 6
				}
			}
		}
	case "videobitdepth":
		if op == "notequals" {
			if excludesBitDepth10(val) {
				denials.deny10Bit = true
				cap.Supports10Bit = false
			}
			return
		}
		if bd := parseConditionMaxInt(op, val); bd > 0 {
			if bd >= 10 && !denials.deny10Bit {
				cap.Supports10Bit = true
			} else if bd < 10 {
				denials.deny10Bit = true
				cap.Supports10Bit = false
			}
		}
	case "videolevel":
		if maxW, maxH, ok := parseVideoLevelResolutionCeiling("h264", op, val); ok {
			if maxW > 0 && (cap.MaxWidth == 0 || maxW < cap.MaxWidth) {
				cap.MaxWidth = maxW
			}
			if maxH > 0 && (cap.MaxHeight == 0 || maxH < cap.MaxHeight) {
				cap.MaxHeight = maxH
			}
		}
	case "videoprofile":
		switch op {
		case "equals", "equalsany":
			if profileListAllows10Bit(val) && !denials.deny10Bit {
				cap.Supports10Bit = true
			} else if strings.TrimSpace(val) != "" {
				denials.deny10Bit = true
				cap.Supports10Bit = false
			}
		case "notequals":
			if profileListAllows10Bit(val) {
				denials.deny10Bit = true
				cap.Supports10Bit = false
			}
		}
	case "videobitrate":
		if bps := parseConditionUpperBoundInt64(op, val); bps > 0 {
			cap.MaxBitrateBPS = minPositiveInt64(cap.MaxBitrateBPS, bps)
		}
	case "audiobitrate":
		if bps := parseConditionUpperBoundInt64(op, val); bps > 0 {
			if ch := audioChannelsForBitrate(bps); ch > 0 && (cap.MaxAudioChannels == 0 || ch < cap.MaxAudioChannels) {
				cap.MaxAudioChannels = ch
			}
		}
	case "isinterlaced":
		// Progressive-only enforcement is handled by playback.Plan.
	case "videorangetype":
		applyVideoRangeCondition(&cap.SupportsHDR, &cap.SupportsDV, op, val, denials)
	}
}

func applyVideoRangeCondition(supportsHDR, supportsDV *bool, op, val string, denials *codecDenials) {
	if op == "notequals" {
		for _, tok := range strings.FieldsFunc(strings.ToUpper(val), func(r rune) bool { return r == '|' || r == ',' }) {
			t := strings.TrimSpace(tok)
			if t == "" {
				continue
			}
			isDV := strings.Contains(t, "DOVI") || strings.Contains(t, "DOLBY")
			if isDV {
				*supportsDV = false
				denials.denyDV = true
				continue
			}
			if strings.Contains(t, "HDR") || strings.Contains(t, "HLG") || strings.Contains(t, "PQ") {
				*supportsHDR = false
				denials.denyHDR = true
			}
		}
		return
	}
	upper := strings.ToUpper(val)
	if (strings.Contains(upper, "HDR") || strings.Contains(upper, "HLG") || strings.Contains(upper, "PQ")) && !denials.denyHDR {
		*supportsHDR = true
	}
	if (strings.Contains(upper, "DOVI") || strings.Contains(upper, "DOLBY")) && !denials.denyDV {
		*supportsDV = true
	}
}

func excludesBitDepth10(val string) bool {
	for _, tok := range splitPipeOrCommaLower(val) {
		if parsePositiveInt(tok) >= 10 {
			return true
		}
	}
	return false
}

func profileListAllows10Bit(val string) bool {
	for _, tok := range splitPipeOrCommaLower(val) {
		if strings.Contains(tok, "10") || strings.Contains(tok, "rext") || tok == "profile 1" || tok == "profile 2" {
			return true
		}
	}
	return false
}

func audioChannelsForBitrate(bps int64) int {
	switch {
	case bps <= 192_000:
		return 2
	case bps <= 384_000:
		return 6
	default:
		return 0
	}
}

func parseVideoLevelResolutionCeiling(codec, op, val string) (maxW, maxH int, ok bool) {
	if op != "lessthanequal" && op != "lessthan" && op != "equals" && op != "equalsany" {
		return 0, 0, false
	}
	maxLvl := 0
	for _, tok := range strings.FieldsFunc(val, func(r rune) bool { return r == '|' || r == ',' }) {
		lvl := parseVideoLevelInt(codec, strings.TrimSpace(tok))
		if lvl > maxLvl {
			maxLvl = lvl
		}
	}
	if maxLvl <= 0 {
		return 0, 0, false
	}
	if op == "lessthan" && maxLvl > 1 {
		maxLvl--
	}

	switch normalizeEmbyCodec(codec) {
	case "hevc":
		switch {
		case maxLvl <= 93:
			return 1280, 720, true
		case maxLvl <= 123:
			return 1920, 1080, true
		case maxLvl <= 153:
			return 3840, 2160, true
		default:
			return 0, 0, false
		}
	default: // h264 and generic
		switch {
		case maxLvl <= 30:
			return 720, 576, true
		case maxLvl <= 31:
			return 1280, 720, true
		case maxLvl <= 42:
			return 1920, 1080, true
		case maxLvl <= 52:
			return 3840, 2160, true
		default:
			return 0, 0, false
		}
	}
}

func parseVideoLevelInt(codec, raw string) int {
	if raw == "" {
		return 0
	}
	if strings.Contains(raw, ".") {
		f, err := strconv.ParseFloat(raw, 64)
		if err != nil || f <= 0 {
			return 0
		}
		if normalizeEmbyCodec(codec) == "hevc" {
			return int(f*30 + 0.5)
		}
		return int(f*10 + 0.5)
	}
	return parsePositiveInt(raw)
}

func parseConditionUpperBound(op, val string) int {
	switch op {
	case "lessthanequal":
		return parsePositiveInt(val)
	case "lessthan":
		if v := parsePositiveInt(val); v > 1 {
			return v - 1
		}
		return 0
	default:
		return 0
	}
}

func parseConditionUpperBoundInt64(op, val string) int64 {
	if op != "lessthanequal" && op != "lessthan" {
		return 0
	}
	v, err := strconv.ParseInt(strings.TrimSpace(val), 10, 64)
	if err != nil || v <= 0 {
		return 0
	}
	if op == "lessthan" && v > 1 {
		return v - 1
	}
	return v
}

func parseConditionMaxInt(op, val string) int {
	switch op {
	case "lessthanequal":
		return parsePositiveInt(val)
	case "lessthan":
		if v := parsePositiveInt(val); v > 1 {
			return v - 1
		}
		return 0
	case "equals", "equalsany":
		maxVal := 0
		for _, part := range strings.Split(val, "|") {
			if v := parsePositiveInt(strings.TrimSpace(part)); v > maxVal {
				maxVal = v
			}
		}
		return maxVal
	default:
		return 0
	}
}
