package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/library"
	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/playback"
	"github.com/moooyo/goby/internal/settings"
	"github.com/moooyo/goby/internal/transcode"
)

func playbackOwner(principal identity.Principal) library.PlaybackOwner {
	return library.PlaybackOwner{UserID: principal.User.ID, SessionID: principal.SessionID, DeviceID: principal.Client.DeviceID,
		PeerIP: principal.PeerIP, ApplicationKey: principal.IsApplicationKey(), ApplicationClientID: principal.ClientSessionID}
}

func (s *Server) registerPlaybackRoutes(mux *http.ServeMux) {
	s.registerExtendedUserStateRoutes(mux)
	mux.HandleFunc("GET /emby/Items/{Id}/PlaybackInfo", s.requireEmby(s.playbackInfo))
	mux.HandleFunc("POST /emby/Items/{Id}/PlaybackInfo", s.requireEmby(s.playbackInfo))
	for _, event := range []struct{ route, name string }{
		{"/emby/Sessions/Playing", "Started"},
		{"/emby/Sessions/Playing/Progress", "Progress"},
		{"/emby/Sessions/Playing/Stopped", "Stopped"},
	} {
		handler := s.requireEmby(s.playbackReport(event.name))
		switch event.name {
		case "Progress":
			handler = s.playbackProgressWithFastPath(handler)
		case "Stopped":
			handler = s.requirePlaybackControl(s.playbackReport(event.name))
		}
		mux.HandleFunc("POST "+event.route, handler)
	}
	mux.HandleFunc("POST /emby/Sessions/Playing/Ping", s.requirePlaybackControl(s.playbackPing))
	mux.HandleFunc("GET /emby/Users/{UserId}/Items/Resume", s.requireEmby(s.resumeItems))
	for _, action := range []struct {
		path     string
		favorite bool
	}{{"PlayedItems", false}, {"FavoriteItems", true}} {
		base := "/emby/Users/{UserId}/" + action.path + "/{Id}"
		mux.HandleFunc("POST "+base, s.requireEmby(s.setUserFlag(action.favorite, true)))
		mux.HandleFunc("DELETE "+base, s.requireEmby(s.setUserFlag(action.favorite, false)))
		mux.HandleFunc("POST "+base+"/Delete", s.requireEmby(s.setUserFlag(action.favorite, false)))
	}
}

func mergePlaybackQuery(request *playback.Request, values map[string]string) error {
	for _, field := range []struct {
		name   string
		target *string
	}{
		{"id", &request.ID}, {"userid", &request.UserID}, {"mediasourceid", &request.MediaSourceID},
		{"livestreamid", &request.LiveStreamID}, {"currentplaysessionid", &request.CurrentPlaySessionID},
	} {
		if value, exists := values[field.name]; exists {
			if *field.target != "" && *field.target != value {
				return fmt.Errorf("conflicting playback identifiers")
			}
			*field.target = value
		}
	}
	for _, field := range []struct {
		name   string
		target **int64
	}{
		{"maxstreamingbitrate", &request.MaxStreamingBitrate}, {"starttimeticks", &request.StartTimeTicks},
	} {
		if raw, exists := values[field.name]; exists {
			value, err := strconv.ParseInt(raw, 10, 64)
			if err != nil || (*field.target != nil && **field.target != value) {
				return fmt.Errorf("invalid or conflicting playback integer")
			}
			*field.target = &value
		}
	}
	for _, field := range []struct {
		name   string
		target **int
	}{
		{"audiostreamindex", &request.AudioStreamIndex}, {"subtitlestreamindex", &request.SubtitleStreamIndex}, {"maxaudiochannels", &request.MaxAudioChannels},
	} {
		if raw, exists := values[field.name]; exists {
			parsed, err := strconv.ParseInt(raw, 10, 32)
			value := int(parsed)
			if err != nil || (*field.target != nil && **field.target != value) {
				return fmt.Errorf("invalid or conflicting playback stream selection")
			}
			*field.target = &value
		}
	}
	for _, field := range []struct {
		name   string
		target **bool
	}{
		{"enabledirectplay", &request.EnableDirectPlay}, {"enabledirectstream", &request.EnableDirectStream}, {"enabletranscoding", &request.EnableTranscoding},
		{"allowinterlacedvideostreamcopy", &request.AllowInterlacedVideoStreamCopy}, {"allowvideostreamcopy", &request.AllowVideoStreamCopy},
		{"allowvideoseekalignment", &request.AllowVideoSeekAlignment},
		{"allowaudiostreamcopy", &request.AllowAudioStreamCopy}, {"isplayback", &request.IsPlayback}, {"autoopenlivestream", &request.AutoOpenLiveStream},
	} {
		if raw, exists := values[field.name]; exists {
			value, err := strconv.ParseBool(raw)
			if err != nil || (*field.target != nil && **field.target != value) {
				return fmt.Errorf("invalid or conflicting playback boolean")
			}
			*field.target = &value
		}
	}
	return nil
}

func (s *Server) playbackInfo(w http.ResponseWriter, r *http.Request) {
	var request playback.Request
	if r.Method == http.MethodPost && !decodePlaybackInfoBody(w, r, &request) {
		return
	}
	values, err := streamValues(r)
	if err != nil || mergePlaybackQuery(&request, values) != nil {
		apiError(w, r, http.StatusBadRequest, "invalid_playback_request", "Check the playback query and matching body values.")
		return
	}
	principal := r.Context().Value(principalKey).(identity.Principal)
	principal, err = s.bindKeyPlaybackContext(r, principal, request.CurrentPlaySessionID)
	if err != nil {
		s.identityError(w, r, err)
		return
	}
	r = r.WithContext(context.WithValue(r.Context(), principalKey, principal))
	if !principal.IsApplicationKey() && request.UserID != "" && request.UserID != principal.User.ID {
		apiError(w, r, http.StatusForbidden, "access_denied", "Playback information is bound to the authenticated user.")
		return
	}
	if request.ID != "" && request.ID != r.PathValue("Id") {
		apiError(w, r, http.StatusBadRequest, "invalid_playback_request", "Playback item identifiers must agree.")
		return
	}
	if deviceID := values["deviceid"]; !principal.IsApplicationKey() && deviceID != "" && deviceID != principal.Client.DeviceID {
		apiError(w, r, http.StatusForbidden, "device_mismatch", "Playback belongs to the authenticated device.")
		return
	}
	if request.IsPlayback != nil && *request.IsPlayback {
		s.notifySubtitlePreextractorForeground()
	}
	request.ID = r.PathValue("Id")
	if !principal.IsApplicationKey() {
		request.UserID = principal.User.ID
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	var startupNegotiation uint64
	if s.hls != nil && request.IsPlayback != nil && *request.IsPlayback && r.Method != http.MethodHead {
		startupNegotiation = s.hls.startupNegotiations.Add(1)
	}
	planning := s.requestPlanningConfig(r)
	transcoding := s.requestSettings(r).Transcoding
	limits := hlsPrincipalLimits(planning, principal)
	targetConversionDisabled := false
	if principal.IsApplicationKey() {
		var targetPolicy json.RawMessage
		if request.UserID != "" {
			targetPolicy, err = s.identity.GetUserPolicy(ctx, request.UserID)
			if err != nil {
				s.identityError(w, r, err)
				return
			}
		}
		if request.DeviceProfile != nil {
			// Profile negotiation consumes target-user capabilities without turning
			// that target into the credential or the owner of a playback session.
			if request.UserID == "" && len(request.DeviceProfile.TranscodingProfiles) > 0 {
				apiError(w, r, http.StatusBadRequest, "playback_user_required", "Profile-based application playback requires an explicit UserId.")
				return
			}
			if request.UserID != "" {
				limits = hlsApplicationTargetLimits(planning, targetPolicy)
				targetConversionDisabled = !limits.AllowRemux && !limits.AllowAudioTranscode && !limits.AllowVideoTranscode
			}
		}
	}
	if s.tryDynamicPlaybackInfo(w, r, request) {
		return
	}
	file, source, err := s.library.OpenPlaybackMediaFor(ctx, librarySubject(principal, principal.User.ID), request.ID, request.MediaSourceID)
	if err != nil {
		s.playbackError(w, r, err)
		return
	}
	// Negotiation only needs the physical readability proof and indexed metadata;
	// close the descriptor immediately instead of holding it across DB/hardware work.
	_ = file.Close()
	request.MediaSourceID = source.SourceID
	if err := s.applyStaticPlaybackPreferences(ctx, r, principal, source, &request); err != nil {
		s.playbackError(w, r, err)
		return
	}
	input := playback.Source{ItemID: source.Item.ID, MediaSourceID: source.SourceID,
		Path: source.Item.Path, ItemType: source.Item.Type, Info: playbackMediaInfo(source.Item),
		DisableSubtitleExtraction: !transcoding.EnableSubtitleExtraction,
		DisableAssToText:          s.settingsForContext(ctx).DisableAssToText}
	decision, err := playback.Evaluate(input, request)
	if err != nil {
		apiError(w, r, http.StatusBadRequest, "invalid_playback_request", "The playback request or media facts cannot be evaluated.")
		return
	}
	if !principalOriginalBitrateAllowed(principal, source) {
		decision.DirectPlay, decision.DirectStream = false, false
	}
	var conversion playback.ConversionDecision
	if s.hls != nil && request.DeviceProfile != nil && len(request.DeviceProfile.TranscodingProfiles) > 0 {
		conversionInput := input
		if limits.AllowVideoTranscode && (request.EnableTranscoding == nil || *request.EnableTranscoding) {
			conversionInput.Info = s.withIngestedDolbyVision(ctx, source, input.Info)
		}
		if !principal.IsApplicationKey() && !decision.DirectPlay && !decision.DirectStream {
			if candidate, view, ok := playback.HLSExternalTextCandidate(conversionInput, request, limits); ok && (!view.MSE || !s.hls.generatedWindowsEnabledForContext(ctx)) {
				planned, planErr := principalConversionDecision(principal, source, conversionInput, candidate, limits)
				if planErr == nil && view.MatchesOutput(planned) {
					planned.ExternalText = view
					conversion = planned
				}
			}
		}
		if conversion.Plan == nil {
			conversion, err = principalConversionDecision(principal, source, conversionInput, request, limits)
		}
		if err != nil {
			apiError(w, r, http.StatusBadRequest, "invalid_playback_request", "The requested conversion profile cannot be evaluated.")
			return
		}
		if conversion.Plan != nil && source.Item.Type == "Audio" && exactAudioCoverage(input.Info, conversion.Plan.AudioStreamIndex) == nil {
			conversion.Plan = nil
		}
	}
	formats := map[int]string{}
	if request.DeviceProfile != nil && (decision.DirectPlay || decision.DirectStream) {
		// A client can switch external tracks without renegotiating playback.
		// Describe matching candidate formats while keeping the current choice
		// (including Off) and the original-file playback decision unchanged.
		formats = playback.ExternalSubtitleCandidateFormats(input, request.DeviceProfile)
	}
	// The original selection also describes a subtitle format when the original
	// file is unplayable. Do not read or extract that unused track before HLS
	// negotiation; the selected conversion or its subtitle requests validate it.
	if (decision.DirectPlay || decision.DirectStream) && decision.SubtitleMethod == playback.SubtitleDeliveryMethodExternal && decision.DefaultSubtitleStreamIndex != nil {
		if err := s.validatePlaybackExternalSubtitle(ctx, principal, source, *decision.DefaultSubtitleStreamIndex); err != nil {
			s.playbackError(w, r, err)
			return
		}
		formats[*decision.DefaultSubtitleStreamIndex] = decision.SubtitleFormat
	}
	if conversion.Plan != nil && conversion.Output.SubtitleMethod == playback.SubtitleDeliveryMethodExternal && conversion.Output.DefaultSubtitleStreamIndex != nil {
		if decision.DirectPlay || decision.DirectStream {
			if conversion.Output.SubtitleFormat != decision.SubtitleFormat {
				conversion.Plan = nil
			}
		} else {
			index := *conversion.Output.DefaultSubtitleStreamIndex
			if err := s.validatePlaybackExternalSubtitle(ctx, principal, source, index); err != nil {
				s.playbackError(w, r, err)
				return
			}
			formats[index] = conversion.Output.SubtitleFormat
		}
	}
	if conversion.Plan != nil && request.DeviceProfile != nil && !decision.DirectPlay && !decision.DirectStream {
		conversionCandidateSource := input
		conversionCandidateSource.Info.Container = conversion.OutputSource.Info.Container
		conversionCandidateSource.Path = conversion.OutputSource.Path
		for index, format := range playback.ExternalSubtitleCandidateFormats(conversionCandidateSource, request.DeviceProfile) {
			if format != "sup" {
				continue
			}
			if conversion.Plan.Subtitle.Mode == "burn" && conversion.Plan.Subtitle.StreamIndex == index {
				continue
			}
			if _, exists := formats[index]; !exists {
				formats[index] = format
			}
		}
	}
	if conversion.Plan != nil && conversion.Plan.Subtitle.ExternalTag != "" {
		if err := s.validatePlannedExternalSubtitle(ctx, principal, transcode.Scope{ItemID: source.Item.ID, SourceID: source.SourceID}, *conversion.Plan); err != nil {
			s.playbackError(w, r, err)
			return
		}
	}
	session, err := s.library.PreparePlayback(ctx, playbackOwner(principal), source.Item.ID, source.SourceID, request.CurrentPlaySessionID)
	if err != nil {
		s.playbackError(w, r, err)
		return
	}
	var hlsStartTicks int64
	if request.StartTimeTicks != nil {
		hlsStartTicks = *request.StartTimeTicks
	}
	recoveryOptIn := startupNegotiation != 0 && !decision.DirectPlay && !decision.DirectStream &&
		(request.EnableTranscoding == nil || *request.EnableTranscoding) && request.DeviceProfile != nil &&
		!conversion.ExternalText.MSE && conversion.ExternalText.MatchesOutput(conversion) &&
		slices.Contains(request.DeviceProfile.DeclaredFeatures, nativeHLSStartupRecoveryFeature)
	if recoveryOptIn && s.hls.canOfferStartupAttempt(ctx, session, *conversion.Plan, hlsStartTicks) {
		release, err := s.hls.holdStartupNegotiation(playbackScopeForSession(session))
		if err != nil {
			s.hlsError(w, r, err)
			return
		}
		defer release()
	}
	if conversion.Plan != nil && (request.EnableTranscoding == nil || *request.EnableTranscoding || (conversion.Method == "DirectStream" && !decision.DirectStream)) {
		conversion, err = s.resolveHardwareEncoding(ctx, limits, conversion, r.Method != http.MethodHead)
		if err != nil {
			s.hlsError(w, r, err)
			return
		}
	}
	token, _, _ := parseEmbyCredentials(r)
	if planning.NativeHLS3SPilot && recoveryOptIn && !principal.IsApplicationKey() {
		conversion = s.hls.withNativeHLS3SPilot(ctx, session, conversion, hlsStartTicks, token)
	}
	subject := librarySubject(principal, principal.User.ID)
	needIntro := source.Item.Type == "Episode" && source.Item.AnalysisSourceRevision != "" &&
		(!source.Item.AnalysisProjectionChecked || source.Item.HasDetectedIntro)
	needCredits := (source.Item.Type == "Movie" || source.Item.Type == "Episode") && source.Item.Credits == nil &&
		source.Item.AnalysisSourceRevision != "" && (!source.Item.AnalysisProjectionChecked || source.Item.HasDetectedCredits)
	if needIntro && needCredits {
		// Share one bounded budget and resolve intro and credits concurrently.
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
	} else {
		s.resolvePlaybackAnalysisIntro(ctx, subject, &source)
		s.resolveItemAnalysisCredits(ctx, subject, &source.Item, source.SourceID)
	}
	dto := originalSourceDTO(source.Item, transcoding)
	addSubtitleDeliveryCredentials(dto, source.Item.ID, token, formats, transcoding)
	dto["SupportsDirectPlay"] = decision.DirectPlay
	dto["SupportsDirectStream"] = decision.DirectStream
	includeDefaultAudio := !principal.IsApplicationKey() || request.UserID != "" || request.DeviceProfile != nil || request.AudioStreamIndex != nil
	if principal.IsApplicationKey() {
		delete(dto, "DefaultAudioStreamIndex")
	}
	if includeDefaultAudio && decision.DefaultAudioStreamIndex != nil {
		dto["DefaultAudioStreamIndex"] = *decision.DefaultAudioStreamIndex
	}
	if decision.DefaultSubtitleStreamIndex != nil && decision.SubtitleMethod != playback.SubtitleDeliveryMethodExternal {
		dto["DefaultSubtitleStreamIndex"] = *decision.DefaultSubtitleStreamIndex
	}
	if decision.DirectStream && (request.DeviceProfile != nil || request.EnableDirectPlay != nil || request.EnableDirectStream != nil || (request.IsPlayback != nil && *request.IsPlayback)) {
		token, _, _ := parseEmbyCredentials(r)
		resource := "videos"
		if source.Item.Type == "Audio" {
			resource = "audio"
		}
		query := url.Values{"DeviceId": {principal.Client.DeviceID}, "MediaSourceId": {source.SourceID}, "PlaySessionId": {session.ID}, "api_key": {token}}
		dto["DirectStreamUrl"] = "/" + resource + "/" + url.PathEscape(source.Item.ID) + "/original." + source.Container + "?" + query.Encode()
	}
	response := map[string]any{"MediaSources": []map[string]any{dto}, "PlaySessionId": session.ID}
	conversionAvailable := false
	var startupCandidate, seekIndexCandidate *hlsSession
	var streamURL string
	if conversion.Plan != nil && (request.EnableTranscoding == nil || *request.EnableTranscoding || (conversion.Method == "DirectStream" && !decision.DirectStream)) {
		var container, protocol string
		if conversion.Plan.OutputMode == "progressive" {
			// URLs preserve output choices across client-side seek edits. Each
			// later GET or HEAD builds a new plan from that request's effective
			// settings snapshot, current source facts, and policy. Negotiation
			// neither reserves capacity nor starts an encoder.
			if source.Item.Type == "Audio" {
				streamURL = audioPlaybackURL(source.Item.ID, source.SourceID, session.ID, principal.Client.DeviceID, token, *conversion.Plan)
			} else {
				streamURL = videoPlaybackURL(source.Item.ID, source.SourceID, session.ID, principal.Client.DeviceID, token, *conversion.Plan)
			}
			container, protocol = conversion.Plan.Container, "http"
		} else {
			if err := s.authorizeHLSSubtitles(r.Context(), principal, transcode.Scope{ItemID: source.Item.ID, SourceID: source.SourceID}, source, *conversion.Plan); err != nil {
				s.hlsError(w, r, err)
				return
			}
			hls, err := s.hls.registerVerified(r.Context(), principal, source, session.ID, conversion, hlsStartTicks)
			if err != nil {
				if !decision.DirectPlay && !decision.DirectStream {
					s.hlsError(w, r, err)
					return
				}
			} else {
				s.hls.seedGeneratedWindowInitialIntent(hls, session, hlsStartTicks)
				if s.cfg.FastLibraryIngest && s.cfg.Transcoding.Enabled && !decision.DirectPlay && !decision.DirectStream &&
					(request.EnableTranscoding == nil || *request.EnableTranscoding) &&
					seekIndexStartupEligible(r, principal, session, request, source.Item.Type, *conversion.Plan, hlsStartTicks) {
					seekIndexCandidate = hls
				}
				if view := conversion.ExternalText; view.MatchesOutput(conversion) {
					text := hlsExternalTextDTO(hls, view, token)
					if view.MSE {
						dto["GobyMSEHLSExternalText"] = text
					} else {
						dto["GobyNativeHLSExternalText"] = text
						if recoveryOptIn {
							startupCandidate = hls
						}
					}
				}
				resource := "Videos"
				if source.Item.Type == "Audio" {
					resource = "Audio"
				}
				streamURL = hlsSessionURL(hls, resource, "master.m3u8", token, hlsStartTicks)
				if transcode.HasHLSSubtitles(*conversion.Plan) {
					streamURL = hlsSubtitleURLView(streamURL, conversion.SubtitleView)
				}
				container, protocol = conversion.Plan.Container, "hls"
			}
		}
		if streamURL != "" {
			if request.EnableTranscoding == nil || *request.EnableTranscoding {
				dto["SupportsTranscoding"] = true
				dto["TranscodingUrl"] = streamURL
				dto["TranscodingContainer"] = container
				dto["TranscodingSubProtocol"] = protocol
				conversionAvailable = true
			} else if conversion.Method == "DirectStream" && !decision.DirectStream {
				dto["SupportsDirectStream"] = true
				dto["DirectStreamUrl"] = streamURL
				conversionAvailable = true
			}
		}
	}
	if startupNegotiation != 0 {
		id, superseded := s.hls.replaceStartupAttempt(ctx, startupNegotiation, session, startupCandidate, hlsStartTicks)
		if superseded && startupCandidate != nil {
			apiError(w, r, http.StatusConflict, "playback_negotiation_superseded", "A newer request negotiated this playback session.")
			return
		}
		if id != "" {
			dto["TranscodingUrl"] = hlsStartupAttemptURL(streamURL, id)
			dto["GobyNativeHLSStartupRecovery"] = hlsStartupRecoveryDTO{ClaimURL: hlsStartupClaimURL(startupCandidate, id)}
		}
	}
	allDisabled := request.EnableDirectPlay != nil && !*request.EnableDirectPlay && request.EnableDirectStream != nil && !*request.EnableDirectStream && request.EnableTranscoding != nil && !*request.EnableTranscoding
	if !decision.DirectPlay && !decision.DirectStream && !conversionAvailable && !allDisabled && !targetConversionDisabled {
		response["ErrorCode"] = "NoCompatibleStream"
	}
	if seekIndexCandidate != nil && ctx.Err() == nil {
		s.hls.holdSeekIndexStartup(seekIndexCandidate, s.library.SeekIndexStartupSource(source), session)
	}
	jsonResponse(w, http.StatusOK, response)
}

func originalSourceDTO(item library.Item, policies ...settings.TranscodingPolicy) map[string]any {
	info := item.Media
	name := strings.TrimSuffix(filepath.Base(item.Path), filepath.Ext(item.Path))
	if name == "" || name == "." {
		name = item.Name
	}
	available := item.CanPlay && info.ProbeVersion == media.CurrentProbeVersion && info.FileChangeTimeNs > 0
	dto := map[string]any{"Id": media.SourceID(item.ID), "ItemId": item.ID, "Name": name, "Path": item.Path,
		"Protocol": "File", "Type": "Default", "Container": media.CanonicalContainer(*info, item.Path), "Formats": []string{},
		"RunTimeTicks": info.DurationTicks, "Bitrate": info.Bitrate, "Size": info.Size, "MediaStreams": itemMediaStreamsDTO(item, policies...),
		"SupportsDirectPlay": available, "SupportsDirectStream": available, "SupportsTranscoding": false,
		"RequiresOpening": false, "RequiresClosing": false, "RequiresLooping": false, "IsInfiniteStream": false,
		"IsRemote": false, "HasMixedProtocols": false, "SupportsProbing": true, "RequiredHttpHeaders": map[string]string{},
		"AddApiKeyToDirectStreamUrl": false, "ReadAtNativeFramerate": false}
	var audio *media.Stream
	for index := range info.Streams {
		stream := &info.Streams[index]
		if stream.CodecType == "audio" && (audio == nil || stream.IsDefault) {
			audio = stream
			if stream.IsDefault {
				break
			}
		}
	}
	if audio != nil {
		dto["DefaultAudioStreamIndex"] = audio.Index
	}
	// The same source-bound markers reach both item-detail and PlaybackInfo
	// consumers. The client owns any skip; media delivery retains its timeline.
	dto["Chapters"] = itemChaptersDTO(item)
	dto["GobyCreditsIntervals"] = itemCreditsIntervalsDTO(item)
	return dto
}

var playbackErrorRules = []domainErrorRule{
	errorRule(http.StatusServiceUnavailable, "playback_timeout", "The playback request exceeded its time limit.", context.DeadlineExceeded),
	retryErrorRule("2", http.StatusTooManyRequests, "RateLimitExceeded", "The active playback session limit has been reached.", library.ErrBusy),
}

func (s *Server) playbackError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, context.Canceled) {
		return
	}
	s.writeLibraryError(w, r, err, playbackErrorRules)
}
