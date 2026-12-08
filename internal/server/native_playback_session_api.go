package server

import (
	"context"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/library"
	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/playback"
	"github.com/moooyo/goby/internal/transcode"
)

const (
	nativePlaybackModeDirectPlay    = "direct_play"
	nativePlaybackModeNativeFMP4HLS = "native_fmp4_hls"
	nativePlaybackModeTranscodeHLS  = "transcode_hls"
)

type nativePlaybackSessionRequest struct {
	ItemID              string `json:"ItemId"`
	MediaSourceID       string `json:"MediaSourceId,omitempty"`
	AudioStreamIndex    *int   `json:"AudioStreamIndex,omitempty"`
	SubtitleStreamIndex *int   `json:"SubtitleStreamIndex,omitempty"`
	MaxStreamingBitrate int64  `json:"MaxStreamingBitrate,omitempty"`
	SupportsNativeFMP4  *bool  `json:"SupportsNativeFMP4,omitempty"`
	SupportsClientASS   bool   `json:"SupportsClientASS,omitempty"`
	SupportsClientPGS   bool   `json:"SupportsClientPGS,omitempty"`
	TicketTTLSeconds    int    `json:"TicketTtlSeconds,omitempty"`
}

type nativePlaybackSessionTicket struct {
	Ticket      string `json:"Ticket"`
	PathPrefix  string `json:"PathPrefix"`
	ExpiresUnix int64  `json:"ExpiresUnix"`
	TTLSeconds  int    `json:"TtlSeconds"`
}

type nativePlaybackAudioTrack struct {
	Index        int    `json:"Index"`
	Language     string `json:"Language,omitempty"`
	DisplayTitle string `json:"DisplayTitle"`
	Codec        string `json:"Codec,omitempty"`
	Channels     int    `json:"Channels,omitempty"`
	IsDefault    bool   `json:"IsDefault"`
	IsSelected   bool   `json:"IsSelected"`
}

type nativePlaybackSubtitleTrack struct {
	Index          int    `json:"Index"`
	Language       string `json:"Language,omitempty"`
	DisplayTitle   string `json:"DisplayTitle"`
	Codec          string `json:"Codec,omitempty"`
	IsDefault      bool   `json:"IsDefault"`
	IsForced       bool   `json:"IsForced"`
	IsExternal     bool   `json:"IsExternal"`
	DeliveryMethod string `json:"DeliveryMethod"`
	ExternalURL    string `json:"ExternalUrl,omitempty"`
}

type nativePlaybackMarker struct {
	Type       string `json:"Type"`
	StartTicks int64  `json:"StartTicks"`
	EndTicks   int64  `json:"EndTicks"`
}

type nativePlaybackSessionResponse struct {
	PlaySessionID       string                        `json:"PlaySessionId"`
	ItemID              string                        `json:"ItemId"`
	MediaSourceID       string                        `json:"MediaSourceId"`
	Container           string                        `json:"Container"`
	RunTimeTicks        int64                         `json:"RunTimeTicks"`
	ResumePositionTicks int64                         `json:"ResumePositionTicks"`
	PlaybackMode        string                        `json:"PlaybackMode"`
	StreamURL           string                        `json:"StreamUrl"`
	Ticket              nativePlaybackSessionTicket   `json:"Ticket"`
	AudioTracks         []nativePlaybackAudioTrack    `json:"AudioTracks"`
	SubtitleTracks      []nativePlaybackSubtitleTrack `json:"SubtitleTracks"`
	Markers             []nativePlaybackMarker        `json:"Markers,omitempty"`
}

// nativePlaybackSessionDeps isolates database/runtime lookups for unit tests
// while keeping production calls bound directly to Server's authorized helpers.
type nativePlaybackSessionDeps struct {
	openPlaybackMedia       func(ctx context.Context, subject library.Subject, itemID, mediaSourceID string) (*os.File, library.MediaFile, error)
	getPlaybackPreferences  func(ctx context.Context, subject library.Subject, itemID, mediaSourceID string) (library.PlaybackPreferences, error)
	preparePlayback         func(ctx context.Context, owner library.PlaybackOwner, itemID, mediaSourceID string) (library.PlaySession, error)
	resolveMarkers          func(ctx context.Context, subject library.Subject, source *library.MediaFile)
	validateExternalSub     func(ctx context.Context, principal identity.Principal, source library.MediaFile, index int) error
	validatePlannedSub      func(ctx context.Context, principal identity.Principal, scope transcode.Scope, plan transcode.Plan) error
	authorizeHLSSubtitles   func(ctx context.Context, principal identity.Principal, scope transcode.Scope, source library.MediaFile, plan transcode.Plan) error
	resolveHardwareEncoding func(ctx context.Context, limits playback.ConversionLimits, decision playback.ConversionDecision, allowProbe bool) (playback.ConversionDecision, error)
	registerHLS             func(ctx context.Context, principal identity.Principal, source library.MediaFile, playID string, decision playback.ConversionDecision, start int64) (*hlsSession, error)
	hlsAvailable            bool
}

func (s *Server) defaultNativePlaybackSessionDeps() nativePlaybackSessionDeps {
	return nativePlaybackSessionDeps{
		openPlaybackMedia: func(ctx context.Context, subject library.Subject, itemID, mediaSourceID string) (*os.File, library.MediaFile, error) {
			if s.library == nil {
				return nil, library.MediaFile{}, library.ErrUnavailable
			}
			return s.library.OpenPlaybackMediaFor(ctx, subject, itemID, mediaSourceID)
		},
		getPlaybackPreferences: func(ctx context.Context, subject library.Subject, itemID, mediaSourceID string) (library.PlaybackPreferences, error) {
			if s.library == nil {
				return library.PlaybackPreferences{}, nil
			}
			return s.library.GetPlaybackPreferencesFor(ctx, subject, itemID, mediaSourceID)
		},
		preparePlayback: func(ctx context.Context, owner library.PlaybackOwner, itemID, mediaSourceID string) (library.PlaySession, error) {
			if s.library == nil {
				return library.PlaySession{}, library.ErrUnavailable
			}
			return s.library.PreparePlayback(ctx, owner, itemID, mediaSourceID, "")
		},
		resolveMarkers:          s.resolveNativePlaybackMarkers,
		validateExternalSub:     s.validatePlaybackExternalSubtitle,
		validatePlannedSub:      s.validatePlannedExternalSubtitle,
		authorizeHLSSubtitles:   s.authorizeHLSSubtitles,
		resolveHardwareEncoding: s.resolveHardwareEncoding,
		registerHLS: func(ctx context.Context, principal identity.Principal, source library.MediaFile, playID string, decision playback.ConversionDecision, start int64) (*hlsSession, error) {
			if s.hls == nil {
				return nil, library.ErrUnavailable
			}
			return s.hls.registerVerified(ctx, principal, source, playID, decision, start)
		},
		hlsAvailable: s.hls != nil,
	}
}

func (s *Server) createNativePlaybackSession(w http.ResponseWriter, r *http.Request) {
	s.handleNativePlaybackSession(w, r, s.defaultNativePlaybackSessionDeps())
}

func (s *Server) handleNativePlaybackSession(w http.ResponseWriter, r *http.Request, deps nativePlaybackSessionDeps) {
	var req nativePlaybackSessionRequest
	if !decodeBody(w, r, &req) {
		return
	}
	if s.mediaTickets == nil {
		apiError(w, r, http.StatusServiceUnavailable, "media_tickets_unavailable", "Signed media tickets are unavailable.")
		return
	}
	principal, ok := r.Context().Value(principalKey).(identity.Principal)
	if !ok || strings.TrimSpace(principal.SessionID) == "" {
		embyTextError(w, r, http.StatusUnauthorized, embyInvalidTokenMessage)
		return
	}
	if !isValidNativeTicketItemID(req.ItemID) {
		apiError(w, r, http.StatusBadRequest, "invalid_item_id", "ItemId is required and must be a valid item identifier.")
		return
	}
	if req.MediaSourceID != "" && (len(req.MediaSourceID) > 256 || strings.ContainsAny(req.MediaSourceID, "\x00\r\n")) {
		apiError(w, r, http.StatusBadRequest, "invalid_media_source_id", "MediaSourceId must be a valid media source identifier.")
		return
	}
	if req.MaxStreamingBitrate < 0 {
		apiError(w, r, http.StatusBadRequest, "invalid_bitrate", "MaxStreamingBitrate must be non-negative.")
		return
	}

	ttl := mediaTicketDefaultTTL
	if req.TicketTTLSeconds != 0 {
		ttl = time.Duration(req.TicketTTLSeconds) * time.Second
		if ttl < mediaTicketMinTTL || ttl > mediaTicketMaxTTL {
			apiError(w, r, http.StatusBadRequest, "invalid_ttl", "TicketTtlSeconds must be between 1 and 1800.")
			return
		}
	}

	supportsNativeFMP4 := true
	if req.SupportsNativeFMP4 != nil {
		supportsNativeFMP4 = *req.SupportsNativeFMP4
	}

	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()

	s.notifySubtitlePreextractorForeground()

	subject := librarySubject(principal, principal.User.ID)
	file, source, err := deps.openPlaybackMedia(ctx, subject, req.ItemID, req.MediaSourceID)
	if err != nil {
		s.playbackError(w, r, err)
		return
	}
	if file != nil {
		_ = file.Close()
	}
	if source.Item.Media == nil {
		s.playbackError(w, r, library.ErrNotFound)
		return
	}
	if source.SourceID == "" {
		source.SourceID = media.SourceID(source.Item.ID)
	}

	var remembered library.PlaybackPreferences
	if !principal.IsApplicationKey() {
		if source.PlaybackPreferences != nil {
			remembered = *source.PlaybackPreferences
		} else if deps.getPlaybackPreferences != nil {
			remembered, err = deps.getPlaybackPreferences(ctx, subject, source.Item.ID, source.SourceID)
			if err != nil {
				s.playbackError(w, r, err)
				return
			}
		}
	}
	resumePositionTicks := remembered.ResumeTicks
	if resumePositionTicks < 0 {
		resumePositionTicks = 0
	}

	planning := s.requestPlanningConfig(r)
	transcoding := s.requestSettings(r).Transcoding
	limits := hlsPrincipalLimits(planning, principal)

	isPlayback := true
	enableTrue := true
	pbReq := playback.Request{
		ID:                  source.Item.ID,
		UserID:              principal.User.ID,
		MediaSourceID:       source.SourceID,
		AudioStreamIndex:    req.AudioStreamIndex,
		SubtitleStreamIndex: req.SubtitleStreamIndex,
		EnableDirectPlay:    &enableTrue,
		EnableDirectStream:  &enableTrue,
		EnableTranscoding:   &enableTrue,
		IsPlayback:          &isPlayback,
		DeviceProfile:       buildNativePlaybackDeviceProfile(supportsNativeFMP4, req.SupportsClientASS, req.SupportsClientPGS, req.MaxStreamingBitrate),
	}
	if req.MaxStreamingBitrate > 0 {
		bitrate := req.MaxStreamingBitrate
		pbReq.MaxStreamingBitrate = &bitrate
	}
	if !principal.IsApplicationKey() {
		applyPreferredStreams(identity.ProjectUserConfiguration(principal.User.Configuration), playbackMediaInfo(source.Item), remembered, &pbReq)
	}

	info := playbackMediaInfo(source.Item)
	input := playback.Source{
		ItemID:                    source.Item.ID,
		MediaSourceID:             source.SourceID,
		Path:                      source.Item.Path,
		ItemType:                  source.Item.Type,
		Info:                      info,
		DisableSubtitleExtraction: !transcoding.EnableSubtitleExtraction,
		DisableAssToText:          s.settingsForContext(ctx).DisableAssToText,
	}

	decision, err := playback.Evaluate(input, pbReq)
	if err != nil {
		apiError(w, r, http.StatusBadRequest, "invalid_playback_request", "The playback request or media facts cannot be evaluated.")
		return
	}
	if !principalOriginalBitrateAllowed(principal, source) {
		decision.DirectPlay, decision.DirectStream = false, false
	}

	var conversion playback.ConversionDecision
	if !decision.DirectPlay && !decision.DirectStream && deps.hlsAvailable && pbReq.DeviceProfile != nil && len(pbReq.DeviceProfile.TranscodingProfiles) > 0 {
		conversionInput := input
		if limits.AllowVideoTranscode && s.library != nil {
			conversionInput.Info = s.withIngestedDolbyVision(ctx, source, input.Info)
		}
		conversion, err = principalConversionDecision(principal, source, conversionInput, pbReq, limits)
		if err != nil {
			apiError(w, r, http.StatusBadRequest, "invalid_playback_request", "The requested conversion profile cannot be evaluated.")
			return
		}
		if conversion.Plan != nil && source.Item.Type == "Audio" && exactAudioCoverage(input.Info, conversion.Plan.AudioStreamIndex) == nil {
			conversion.Plan = nil
		}
		if conversion.Plan != nil && deps.resolveHardwareEncoding != nil {
			conversion, err = deps.resolveHardwareEncoding(ctx, limits, conversion, r.Method != http.MethodHead)
			if err != nil {
				s.hlsError(w, r, err)
				return
			}
		}
	}

	externalFormats := make(map[int]string)
	if decision.DirectPlay || decision.DirectStream {
		externalFormats = playback.ExternalSubtitleCandidateFormats(input, pbReq.DeviceProfile)
		if decision.SubtitleMethod == playback.SubtitleDeliveryMethodExternal && decision.DefaultSubtitleStreamIndex != nil {
			if deps.validateExternalSub != nil {
				if err := deps.validateExternalSub(ctx, principal, source, *decision.DefaultSubtitleStreamIndex); err != nil {
					s.playbackError(w, r, err)
					return
				}
			}
			externalFormats[*decision.DefaultSubtitleStreamIndex] = decision.SubtitleFormat
		}
	} else if conversion.Plan != nil {
		if conversion.Output.SubtitleMethod == playback.SubtitleDeliveryMethodExternal && conversion.Output.DefaultSubtitleStreamIndex != nil {
			index := *conversion.Output.DefaultSubtitleStreamIndex
			if deps.validateExternalSub != nil {
				if err := deps.validateExternalSub(ctx, principal, source, index); err != nil {
					s.playbackError(w, r, err)
					return
				}
			}
			externalFormats[index] = conversion.Output.SubtitleFormat
		}
		conversionCandidateSource := input
		if conversion.OutputSource.Info.Container != "" {
			conversionCandidateSource.Info.Container = conversion.OutputSource.Info.Container
		}
		if conversion.OutputSource.Path != "" {
			conversionCandidateSource.Path = conversion.OutputSource.Path
		}
		for index, format := range playback.ExternalSubtitleCandidateFormats(conversionCandidateSource, pbReq.DeviceProfile) {
			if conversion.Plan.Subtitle.Mode == "burn" && conversion.Plan.Subtitle.StreamIndex == index {
				continue
			}
			if _, exists := externalFormats[index]; !exists {
				externalFormats[index] = format
			}
		}
		if conversion.Plan.Subtitle.ExternalTag != "" && deps.validatePlannedSub != nil {
			if err := deps.validatePlannedSub(ctx, principal, transcode.Scope{ItemID: source.Item.ID, SourceID: source.SourceID}, *conversion.Plan); err != nil {
				s.playbackError(w, r, err)
				return
			}
		}
	}

	var playbackMode string
	switch {
	case decision.DirectPlay || decision.DirectStream:
		playbackMode = nativePlaybackModeDirectPlay
	case conversion.Plan != nil && supportsNativeFMP4 && nativeRemuxEligible(*conversion.Plan, source):
		playbackMode = nativePlaybackModeNativeFMP4HLS
	case conversion.Plan != nil:
		playbackMode = nativePlaybackModeTranscodeHLS
	default:
		apiError(w, r, http.StatusUnprocessableEntity, "no_compatible_stream", "No compatible playback stream is available for this item.")
		return
	}

	playSession, err := deps.preparePlayback(ctx, playbackOwner(principal), source.Item.ID, source.SourceID)
	if err != nil {
		s.playbackError(w, r, err)
		return
	}

	resource := "Videos"
	if source.Item.Type == "Audio" {
		resource = "Audio"
	}
	pathPrefix := "/emby/" + resource + "/" + source.Item.ID + "/"
	ticketToken, issued, err := s.mediaTickets.issueWithClaims(MediaTicketClaims{
		SessionID:  principal.SessionID,
		UserID:     principal.User.ID,
		ItemID:     source.Item.ID,
		PathPrefix: pathPrefix,
	}, ttl)
	if err != nil {
		apiError(w, r, http.StatusBadRequest, "invalid_ticket_request", "The media ticket request could not be signed.")
		return
	}

	var streamURL string
	if playbackMode == nativePlaybackModeDirectPlay {
		streamURL = buildNativeDirectPlayURL(resource, source, playSession.ID, principal.Client.DeviceID, ticketToken)
	} else {
		if deps.authorizeHLSSubtitles != nil {
			if err := deps.authorizeHLSSubtitles(r.Context(), principal, transcode.Scope{ItemID: source.Item.ID, SourceID: source.SourceID}, source, *conversion.Plan); err != nil {
				s.hlsError(w, r, err)
				return
			}
		}
		hls, err := deps.registerHLS(r.Context(), principal, source, playSession.ID, conversion, 0)
		if err != nil {
			s.hlsError(w, r, err)
			return
		}
		streamURL = hlsSessionURL(hls, resource, "master.m3u8", hlsMediaTicketTokenPrefix+ticketToken, 0)
		if playbackMode == nativePlaybackModeNativeFMP4HLS && nativeMultiAudioEligible(*conversion.Plan, source) {
			streamURL = appendHLSQuery(streamURL, "GobyMultiAudio=true")
		}
		if transcode.HasHLSSubtitles(*conversion.Plan) {
			streamURL = hlsSubtitleURLView(streamURL, conversion.SubtitleView)
		}
	}

	if deps.resolveMarkers != nil {
		deps.resolveMarkers(ctx, subject, &source)
	}

	selectedAudioIndex := decision.DefaultAudioStreamIndex
	if playbackMode != nativePlaybackModeDirectPlay && conversion.Plan != nil && conversion.Plan.AudioStreamIndex >= 0 {
		idx := conversion.Plan.AudioStreamIndex
		selectedAudioIndex = &idx
	}

	container := source.Container
	if container == "" {
		container = media.CanonicalContainer(*source.Item.Media, source.Item.Path)
	}

	resp := nativePlaybackSessionResponse{
		PlaySessionID:       playSession.ID,
		ItemID:              source.Item.ID,
		MediaSourceID:       source.SourceID,
		Container:           container,
		RunTimeTicks:        source.Item.Media.DurationTicks,
		ResumePositionTicks: resumePositionTicks,
		PlaybackMode:        playbackMode,
		StreamURL:           streamURL,
		Ticket: nativePlaybackSessionTicket{
			Ticket:      ticketToken,
			PathPrefix:  issued.PathPrefix,
			ExpiresUnix: issued.ExpiresUnix,
			TTLSeconds:  int(ttl / time.Second),
		},
		AudioTracks:    buildNativeAudioTracks(info.Streams, selectedAudioIndex),
		SubtitleTracks: buildNativeSubtitleTracks(source, info.Streams, externalFormats, conversion.Plan, ticketToken),
		Markers:        buildNativePlaybackMarkers(source.Item),
	}
	jsonResponse(w, http.StatusOK, resp)
}

func (s *Server) resolveNativePlaybackMarkers(ctx context.Context, subject library.Subject, source *library.MediaFile) {
	if s.library == nil || source == nil || source.Item.Media == nil {
		return
	}
	needIntro := source.Item.Type == "Episode" && source.Item.AnalysisSourceRevision != "" &&
		(!source.Item.AnalysisProjectionChecked || source.Item.HasDetectedIntro)
	needCredits := (source.Item.Type == "Movie" || source.Item.Type == "Episode") && source.Item.Credits == nil &&
		source.Item.AnalysisSourceRevision != "" && (!source.Item.AnalysisProjectionChecked || source.Item.HasDetectedCredits)
	if needIntro && needCredits {
		analysisCtx, cancelAnalysis := context.WithTimeout(ctx, 5*time.Second)
		introItem := source.Item
		creditsItem := source.Item
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			s.resolveItemAnalysisIntro(analysisCtx, subject, &introItem, source.SourceID)
		}()
		go func() {
			defer wg.Done()
			s.resolveItemAnalysisCredits(analysisCtx, subject, &creditsItem, source.SourceID)
		}()
		wg.Wait()
		cancelAnalysis()
		source.Item.Intro = introItem.Intro
		source.Item.DetectedCredits = creditsItem.DetectedCredits
		return
	}
	s.resolvePlaybackAnalysisIntro(ctx, subject, source)
	s.resolveItemAnalysisCredits(ctx, subject, &source.Item, source.SourceID)
}

func buildNativePlaybackDeviceProfile(supportsNativeFMP4, supportsClientASS, supportsClientPGS bool, maxStreamingBitrate int64) *playback.DeviceProfile {
	boolPtr := func(v bool) *bool { return &v }
	intPtr := func(v int) *int { return &v }

	var features []string
	if supportsClientASS {
		features = append(features, playback.FeatureClientASSV1)
	}
	if supportsClientPGS {
		features = append(features, playback.FeatureClientPGSV1)
	}

	subtitleProfiles := []playback.SubtitleProfile{
		{Format: "vtt", Method: playback.SubtitleDeliveryMethodExternal},
	}
	if supportsClientASS {
		subtitleProfiles = append(subtitleProfiles, playback.SubtitleProfile{
			Format: "ass,ssa",
			Method: playback.SubtitleDeliveryMethodExternal,
		})
	}
	if supportsClientPGS {
		subtitleProfiles = append(subtitleProfiles, playback.SubtitleProfile{
			Format: "hdmv_pgs_subtitle",
			Method: playback.SubtitleDeliveryMethodExternal,
		})
	}
	subtitleProfiles = append(subtitleProfiles,
		playback.SubtitleProfile{Format: "vtt", Method: playback.SubtitleDeliveryMethodHls, Container: "ts", Protocol: "hls"},
		playback.SubtitleProfile{Format: "hdmv_pgs_subtitle,dvd_subtitle,ass,ssa", Method: playback.SubtitleDeliveryMethodEncode, Container: "ts", Protocol: "hls"},
	)

	fmp4Profile := playback.TranscodingProfile{
		Type:                playback.DlnaProfileTypeVideo,
		Container:           "fmp4",
		Protocol:            "hls",
		VideoCodec:          "h264,hevc,av1",
		AudioCodec:          "aac,opus,ac3,eac3,flac",
		Context:             playback.EncodingContextStreaming,
		MinSegments:         intPtr(1),
		SegmentLength:       intPtr(4),
		BreakOnNonKeyFrames: boolPtr(false),
	}
	tsProfile := playback.TranscodingProfile{
		Type:                playback.DlnaProfileTypeVideo,
		Container:           "ts",
		Protocol:            "hls",
		VideoCodec:          "h264",
		AudioCodec:          "aac",
		Context:             playback.EncodingContextStreaming,
		MaxAudioChannels:    "2",
		MinSegments:         intPtr(1),
		SegmentLength:       intPtr(6),
		BreakOnNonKeyFrames: boolPtr(false),
		ManifestSubtitles:   "vtt",
	}
	audioProfile := playback.TranscodingProfile{
		Type:             playback.DlnaProfileTypeAudio,
		Container:        "ts",
		Protocol:         "hls",
		AudioCodec:       "aac",
		Context:          playback.EncodingContextStreaming,
		MaxAudioChannels: "2",
		MinSegments:      intPtr(1),
		SegmentLength:    intPtr(6),
	}

	var transcodingProfiles []playback.TranscodingProfile
	if supportsNativeFMP4 {
		transcodingProfiles = []playback.TranscodingProfile{fmp4Profile, tsProfile, audioProfile}
	} else {
		transcodingProfiles = []playback.TranscodingProfile{tsProfile, audioProfile}
	}

	profile := &playback.DeviceProfile{
		Name:                "GobyNativePlaybackV1",
		SupportedMediaTypes: "Video,Audio",
		DeclaredFeatures:    features,
		DirectPlayProfiles: []playback.DirectPlayProfile{
			{Type: playback.DlnaProfileTypeVideo, Container: "mp4,m4v,mov", VideoCodec: "h264", AudioCodec: "aac,mp3"},
			{Type: playback.DlnaProfileTypeVideo, Container: "webm", VideoCodec: "vp8,vp9", AudioCodec: "opus,vorbis"},
			{Type: playback.DlnaProfileTypeAudio, Container: "mp3,aac,m4a,flac,ogg,opus,wav", AudioCodec: "mp3,aac,flac,vorbis,opus,pcm_s16le"},
		},
		TranscodingProfiles: transcodingProfiles,
		CodecProfiles: []playback.CodecProfile{
			{
				Type:  playback.CodecTypeVideo,
				Codec: "h264",
				Conditions: []playback.ProfileCondition{
					{Condition: playback.ProfileConditionTypeLessThanEqual, Property: playback.ProfileConditionValueVideoBitDepth, Value: "8", IsRequired: boolPtr(false)},
					{Condition: playback.ProfileConditionTypeEquals, Property: playback.ProfileConditionValueVideoRangeType, Value: "SDR", IsRequired: boolPtr(false)},
				},
			},
		},
		SubtitleProfiles: subtitleProfiles,
	}
	if maxStreamingBitrate > 0 {
		bitrate := maxStreamingBitrate
		profile.MaxStreamingBitrate = &bitrate
	}
	return profile
}

func buildNativeDirectPlayURL(resource string, source library.MediaFile, playSessionID, deviceID, ticket string) string {
	query := url.Values{
		"Static":              {"true"},
		"MediaSourceId":       {source.SourceID},
		"PlaySessionId":       {playSessionID},
		MediaTicketQueryParam: {ticket},
	}
	if deviceID != "" {
		query.Set("DeviceId", deviceID)
	}
	streamFile := "stream"
	if ext := strings.TrimSpace(source.Container); ext != "" {
		if _, _, valid := streamAlias("original." + ext); valid {
			streamFile = "original." + ext
		}
	}
	return "/emby/" + resource + "/" + url.PathEscape(source.Item.ID) + "/" + streamFile + "?" + query.Encode()
}

func nativeExternalSubtitleURL(itemID, mediaSourceID string, index int, format, ownedTag, ticket string) string {
	if mediaSourceID == "" {
		mediaSourceID = media.SourceID(itemID)
	}
	path := "/emby/Videos/" + url.PathEscape(itemID) + "/" + url.PathEscape(mediaSourceID) +
		"/Subtitles/" + strconv.Itoa(index) + "/0/Stream." + url.PathEscape(format)
	query := url.Values{}
	if ownedTag != "" {
		query.Set("GobySubtitleTag", ownedTag)
	}
	if ticket != "" {
		query.Set(MediaTicketQueryParam, ticket)
	}
	if encoded := query.Encode(); encoded != "" {
		path += "?" + encoded
	}
	return path
}

func buildNativeAudioTracks(streams []media.Stream, selectedAudioIndex *int) []nativePlaybackAudioTrack {
	tracks := make([]nativePlaybackAudioTrack, 0)
	for _, stream := range streams {
		if !strings.EqualFold(stream.CodecType, "audio") {
			continue
		}
		tracks = append(tracks, nativePlaybackAudioTrack{
			Index:        stream.Index,
			Language:     stream.Language,
			DisplayTitle: streamDisplayTitle(stream),
			Codec:        stream.Codec,
			Channels:     stream.Channels,
			IsDefault:    stream.IsDefault,
			IsSelected:   selectedAudioIndex != nil && *selectedAudioIndex == stream.Index,
		})
	}
	return tracks
}

func buildNativeSubtitleTracks(
	source library.MediaFile,
	streams []media.Stream,
	externalFormats map[int]string,
	plan *transcode.Plan,
	ticket string,
) []nativePlaybackSubtitleTrack {
	tracks := make([]nativePlaybackSubtitleTrack, 0)
	for _, stream := range streams {
		if !strings.EqualFold(stream.CodecType, "subtitle") {
			continue
		}
		displayTitle := streamDisplayTitle(stream)
		if stream.IsExternal {
			lang := externalSubtitleDisplayLanguage(stream.Language)
			displayTitle = externalSubtitleDisplayTitle(library.Subtitle{
				Codec:             stream.Codec,
				Language:          stream.Language,
				Title:             stream.Title,
				IsForced:          stream.IsForced,
				IsHearingImpaired: stream.IsHearingImpaired,
			}, lang)
		}

		deliveryMethod := string(playback.SubtitleDeliveryMethodEmbed)
		var externalURL string
		if format, ok := externalFormats[stream.Index]; ok && format != "" {
			deliveryMethod = string(playback.SubtitleDeliveryMethodExternal)
			externalURL = nativeExternalSubtitleURL(source.Item.ID, source.SourceID, stream.Index, format, stream.SubtitleTag, ticket)
		} else if plan != nil && plan.Subtitle.Mode == "burn" && plan.Subtitle.StreamIndex == stream.Index {
			deliveryMethod = string(playback.SubtitleDeliveryMethodEncode)
		} else if plan != nil && transcode.HasHLSSubtitles(*plan) {
			deliveryMethod = string(playback.SubtitleDeliveryMethodHls)
		} else if stream.IsExternal {
			deliveryMethod = string(playback.SubtitleDeliveryMethodEncode)
		}

		tracks = append(tracks, nativePlaybackSubtitleTrack{
			Index:          stream.Index,
			Language:       stream.Language,
			DisplayTitle:   displayTitle,
			Codec:          stream.Codec,
			IsDefault:      stream.IsDefault,
			IsForced:       stream.IsForced,
			IsExternal:     stream.IsExternal,
			DeliveryMethod: deliveryMethod,
			ExternalURL:    externalURL,
		})
	}
	return tracks
}

func buildNativePlaybackMarkers(item library.Item) []nativePlaybackMarker {
	if item.Media == nil || item.IsFolder {
		return nil
	}
	duration := item.Media.DurationTicks
	var markers []nativePlaybackMarker
	if item.Intro != nil && item.Intro.StartTicks >= 0 && item.Intro.EndTicks > item.Intro.StartTicks {
		end := item.Intro.EndTicks
		if duration > 0 && end > duration {
			end = duration
		}
		if end > item.Intro.StartTicks {
			markers = append(markers, nativePlaybackMarker{
				Type:       "intro",
				StartTicks: item.Intro.StartTicks,
				EndTicks:   end,
			})
		}
	}
	if duration > 0 && (item.Type == "Movie" || item.Type == "Episode") {
		if item.Credits != nil {
			if item.Credits.StartTicks >= 0 && item.Credits.StartTicks < duration {
				markers = append(markers, nativePlaybackMarker{
					Type:       "credits",
					StartTicks: item.Credits.StartTicks,
					EndTicks:   duration,
				})
			}
		} else if len(item.DetectedCredits) > 0 {
			segments := append([]library.CreditsInterval(nil), item.DetectedCredits...)
			sort.SliceStable(segments, func(i, j int) bool { return segments[i].StartTicks < segments[j].StartTicks })
			var merged []library.CreditsInterval
			valid := true
			for _, seg := range segments {
				if seg.StartTicks < 0 || seg.EndTicks <= seg.StartTicks || seg.EndTicks > duration {
					valid = false
					break
				}
				if len(merged) > 0 && seg.StartTicks < merged[len(merged)-1].EndTicks {
					last := &merged[len(merged)-1]
					if seg.EndTicks > last.EndTicks {
						last.EndTicks = seg.EndTicks
					}
				} else {
					merged = append(merged, seg)
				}
			}
			if valid {
				for _, seg := range merged {
					markers = append(markers, nativePlaybackMarker{
						Type:       "credits",
						StartTicks: seg.StartTicks,
						EndTicks:   seg.EndTicks,
					})
				}
			}
		}
	}
	return markers
}
