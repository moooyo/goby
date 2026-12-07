package server

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/moooyo/goby/internal/database"
	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/library"
	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/playback"
	"github.com/moooyo/goby/internal/transcode"
)

type directOriginalQueryFast struct {
	mediaSourceID string
	playSessionID string
	userID        string
	deviceID      string
	staticSet     bool
	staticTrue    bool
	container     string
}

// parseDirectOriginalQueryFast parses common Direct Play query strings without
// allocating url.Values or lowercased maps. Any percent-encoding, duplicate
// parameter, or non-Direct-Play parameter returns ok=false so the caller falls
// back cleanly to hlsValues + classifyVideoOriginalRequest.
func parseDirectOriginalQueryFast(rawQuery string) (directOriginalQueryFast, bool) {
	var out directOriginalQueryFast
	if rawQuery == "" {
		return out, true
	}
	var seen uint8
	const (
		seenStatic uint8 = 1 << iota
		seenMediaSource
		seenPlaySession
		seenUserID
		seenDeviceID
		seenAPIKey
		seenContainer
	)
	for len(rawQuery) > 0 {
		var part string
		if amp := strings.IndexByte(rawQuery, '&'); amp >= 0 {
			part = rawQuery[:amp]
			rawQuery = rawQuery[amp+1:]
		} else {
			part = rawQuery
			rawQuery = ""
		}
		if part == "" {
			continue
		}
		eq := strings.IndexByte(part, '=')
		if eq <= 0 {
			return directOriginalQueryFast{}, false
		}
		k := part[:eq]
		v := part[eq+1:]
		if strings.IndexByte(k, '%') >= 0 || strings.IndexByte(k, '+') >= 0 ||
			strings.IndexByte(v, '%') >= 0 || strings.IndexByte(v, '+') >= 0 ||
			strings.IndexByte(v, ';') >= 0 {
			return directOriginalQueryFast{}, false
		}
		switch {
		case strings.EqualFold(k, "static"):
			if seen&seenStatic != 0 {
				return directOriginalQueryFast{}, false
			}
			seen |= seenStatic
			b, err := strconv.ParseBool(v)
			if err != nil {
				return directOriginalQueryFast{}, false
			}
			out.staticSet = true
			out.staticTrue = b
		case strings.EqualFold(k, "mediasourceid"):
			if seen&seenMediaSource != 0 {
				return directOriginalQueryFast{}, false
			}
			seen |= seenMediaSource
			out.mediaSourceID = v
		case strings.EqualFold(k, "playsessionid"):
			if seen&seenPlaySession != 0 {
				return directOriginalQueryFast{}, false
			}
			seen |= seenPlaySession
			out.playSessionID = v
		case strings.EqualFold(k, "userid"):
			if seen&seenUserID != 0 {
				return directOriginalQueryFast{}, false
			}
			seen |= seenUserID
			out.userID = v
		case strings.EqualFold(k, "deviceid"):
			if seen&seenDeviceID != 0 {
				return directOriginalQueryFast{}, false
			}
			seen |= seenDeviceID
			out.deviceID = v
		case strings.EqualFold(k, "api_key") || strings.EqualFold(k, "token"):
			if seen&seenAPIKey != 0 {
				return directOriginalQueryFast{}, false
			}
			seen |= seenAPIKey
		case strings.EqualFold(k, "container"):
			if seen&seenContainer != 0 {
				return directOriginalQueryFast{}, false
			}
			seen |= seenContainer
			out.container = v
		default:
			return directOriginalQueryFast{}, false
		}
	}
	return out, true
}

// directVideoStreamWithFastPath collapses Emby credential authentication,
// primary media revalidation, and optional PlaySession correlation into one
// read-only statement-cached PG query (or linearizable epoch-verified hot cache
// hit) for steady-state Direct Play video GETs. Any non-standard condition falls
// back transparently to requireEmby + videoStream.
func (s *Server) directVideoStreamWithFastPath(standard http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || database.IsPlaybackControl(r.Context()) {
			standard(w, r)
			return
		}
		container, original, valid := streamAlias(r.PathValue("StreamFileName"))
		if !valid {
			standard(w, r)
			return
		}
		var (
			fast          videoOriginalFastPath
			mediaSourceID string
			playSessionID string
			userID        string
			deviceID      string
		)
		if q, ok := parseDirectOriginalQueryFast(r.URL.RawQuery); ok && q.container == "" {
			if original {
				if q.staticSet && !q.staticTrue {
					standard(w, r)
					return
				}
				q.staticSet = true
				q.staticTrue = true
			}
			if q.staticSet && !q.staticTrue {
				standard(w, r)
				return
			}
			normContainer := videoContainer(container)
			fast = videoOriginalFastPath{
				eligible:  true,
				forced:    q.staticTrue || normContainer == "",
				container: normContainer,
			}
			mediaSourceID = q.mediaSourceID
			playSessionID = q.playSessionID
			userID = q.userID
			deviceID = q.deviceID
		} else {
			values, err := hlsValues(r)
			if err != nil {
				standard(w, r)
				return
			}
			if original {
				if value, exists := values["static"]; exists {
					static, err := strconv.ParseBool(value)
					if err != nil || !static {
						standard(w, r)
						return
					}
				}
				values["static"] = "true"
			}
			var fastErr error
			fast, fastErr = classifyVideoOriginalRequest(values, container)
			if fastErr != nil || !fast.eligible {
				standard(w, r)
				return
			}
			mediaSourceID = values["mediasourceid"]
			playSessionID = values["playsessionid"]
			userID = values["userid"]
			deviceID = values["deviceid"]
		}
		token, _, err := parseEmbyCredentials(r)
		if err != nil || token == "" {
			standard(w, r)
			return
		}
		digest, ok := identity.EmbyTokenDigest(token)
		if !ok {
			standard(w, r)
			return
		}
		select {
		case s.streamSlots <- struct{}{}:
		default:
			standard(w, r)
			return
		}
		slotHeld := true
		releaseSlot := func() {
			if slotHeld {
				<-s.streamSlots
				slotHeld = false
			}
		}
		defer releaseSlot()

		prepare, cancel := context.WithTimeout(r.Context(), 20*time.Second)
		defer cancel()

		authEpoch := s.originals.currentAuthEpoch()
		peer := s.policyClientAddress(r)
		var preLease *preRegisteredOriginalLease
		var leaseErr error
		beforeOpen := func(res library.DirectOriginalStreamTokenResult, src library.MediaFile) error {
			lease, err := s.originals.enterSourcePreRegistered(res.Principal, src.Item.ID, src.SourceID, authEpoch)
			if err != nil {
				leaseErr = err
				return err
			}
			lease.playSessionID = res.PlaySessionID
			lease.playSessionResolved = res.PlaySessionResolved
			preLease = lease
			return nil
		}
		tokenRes, file, source, content, handled, err := s.library.OpenDirectOriginalMediaByToken(
			prepare, r.Context(), digest, peer, r.PathValue("Id"), mediaSourceID,
			playSessionID, userID, deviceID, beforeOpen,
		)
		if err != nil {
			if preLease != nil {
				preLease.leave()
			}
			if leaseErr != nil {
				if fast.forced {
					if errors.Is(leaseErr, identity.ErrUnauthorized) {
						s.identityError(w, r, leaseErr)
					} else if errors.Is(leaseErr, library.ErrBusy) {
						w.Header().Set("Retry-After", "2")
						apiError(w, r, http.StatusTooManyRequests, "stream_limit", "The authenticated owner has reached its active media stream limit.")
					} else if errors.Is(leaseErr, context.Canceled) {
						if r.Context().Err() == nil {
							apiError(w, r, http.StatusServiceUnavailable, "media_cancelled", "The original media response was cancelled.")
						}
					} else {
						s.libraryError(w, r, leaseErr)
					}
					return
				}
				releaseSlot()
				standard(w, r)
				return
			}
			if errors.Is(err, library.ErrBusy) {
				w.Header().Set("Retry-After", "2")
				apiError(w, r, http.StatusTooManyRequests, "stream_limit", "The active original media response limit has been reached.")
			} else if r.Context().Err() == nil {
				s.videoError(w, r, err)
			}
			return
		}
		if !handled {
			if preLease != nil {
				preLease.leave()
			}
			releaseSlot()
			standard(w, r)
			return
		}
		originalContainer := videoContainer(media.CanonicalContainer(playbackMediaInfo(source.Item), source.Item.Path))
		if fast.container != "" && fast.container != originalContainer {
			if preLease != nil {
				preLease.leave()
			}
			_ = content.Close()
			if fast.forced {
				s.videoError(w, r, errVideoRequestUnsupported)
				return
			}
			releaseSlot()
			standard(w, r)
			return
		}
		if preLease != nil {
			preLease.bindSource(source.Item.ID, source.SourceID)
		}
		if tokenRes.TouchDue && s.identity != nil {
			s.originals.enqueueSessionTouch(s.identity, tokenRes.Principal, peer)
		}
		ctx := context.WithValue(r.Context(), principalKey, tokenRes.Principal)
		ctx = context.WithValue(ctx, embyAuthEpochKey{}, authEpoch)
		s.serveOriginalMediaWithLease(w, r.WithContext(ctx), file, source, content, preLease)
	}
}

func (s *Server) videoStream(w http.ResponseWriter, r *http.Request) {
	container, original, valid := streamAlias(r.PathValue("StreamFileName"))
	if !valid {
		apiError(w, r, http.StatusNotFound, "not_found", "The requested video route is not available.")
		return
	}
	values, err := hlsValues(r)
	if err != nil {
		s.videoError(w, r, errVideoRequestInvalid)
		return
	}
	if original {
		if value, exists := values["static"]; exists {
			static, err := strconv.ParseBool(value)
			if err != nil || !static {
				s.videoError(w, r, errVideoRequestInvalid)
				return
			}
		}
		values["static"] = "true"
	}
	principal := r.Context().Value(principalKey).(identity.Principal)
	if !principal.IsApplicationKey() && (values["userid"] != "" && values["userid"] != principal.User.ID || values["deviceid"] != "" && values["deviceid"] != principal.Client.DeviceID) {
		s.videoError(w, r, library.ErrForbidden)
		return
	}
	select {
	case s.streamSlots <- struct{}{}:
		defer func() { <-s.streamSlots }()
	default:
		w.Header().Set("Retry-After", "2")
		apiError(w, r, http.StatusTooManyRequests, "stream_limit", "The active media stream limit has been reached.")
		return
	}
	prepare, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	// Direct Play requests register their original-stream lease before opening
	// and verifying the media file once, preserving the revocation/publication
	// barrier without duplicating session or catalog queries before headers.
	if fast, fastErr := classifyVideoOriginalRequest(values, container); fastErr == nil && fast.eligible {
		var preLease *preRegisteredOriginalLease
		if authEpoch, hasEpoch := r.Context().Value(embyAuthEpochKey{}).(uint64); hasEpoch && !principal.IsApplicationKey() {
			var leaseErr error
			preLease, leaseErr = s.originals.enterSourcePreRegistered(principal, r.PathValue("Id"), values["mediasourceid"], authEpoch)
			if leaseErr != nil {
				if fast.forced {
					if errors.Is(leaseErr, identity.ErrUnauthorized) {
						s.identityError(w, r, leaseErr)
					} else if errors.Is(leaseErr, library.ErrBusy) {
						w.Header().Set("Retry-After", "2")
						apiError(w, r, http.StatusTooManyRequests, "stream_limit", "The authenticated owner has reached its active media stream limit.")
					} else if errors.Is(leaseErr, context.Canceled) {
						if r.Context().Err() == nil {
							apiError(w, r, http.StatusServiceUnavailable, "media_cancelled", "The original media response was cancelled.")
						}
					} else {
						s.libraryError(w, r, leaseErr)
					}
					return
				}
			}
		} else if fast.forced {
			if capErr := s.originals.checkOwnerCapacity(principal); capErr != nil {
				if errors.Is(capErr, identity.ErrUnauthorized) {
					s.identityError(w, r, capErr)
				} else if errors.Is(capErr, library.ErrBusy) {
					w.Header().Set("Retry-After", "2")
					apiError(w, r, http.StatusTooManyRequests, "stream_limit", "The authenticated owner has reached its active media stream limit.")
				} else if errors.Is(capErr, context.Canceled) {
					if r.Context().Err() == nil {
						apiError(w, r, http.StatusServiceUnavailable, "media_cancelled", "The original media response was cancelled.")
					}
				} else {
					s.libraryError(w, r, capErr)
				}
				return
			}
		}
		file, source, content, err := s.library.OpenDirectOriginalMediaFor(prepare, r.Context(), librarySubject(principal, principal.User.ID), r.PathValue("Id"), values["mediasourceid"])
		if err != nil {
			if preLease != nil {
				preLease.leave()
			}
			if errors.Is(err, library.ErrBusy) {
				w.Header().Set("Retry-After", "2")
				apiError(w, r, http.StatusTooManyRequests, "stream_limit", "The active original media response limit has been reached.")
			} else if r.Context().Err() == nil {
				s.videoError(w, r, err)
			}
			return
		}
		if strings.EqualFold(source.Item.Type, "Audio") {
			if preLease != nil {
				preLease.leave()
			}
			_ = content.Close()
			s.videoError(w, r, library.ErrNotFound)
			return
		}
		originalContainer := videoContainer(media.CanonicalContainer(playbackMediaInfo(source.Item), source.Item.Path))
		if fast.container == "" || fast.container == originalContainer {
			if preLease != nil {
				preLease.bindSource(source.Item.ID, source.SourceID)
			}
			s.serveOriginalMediaWithLease(w, r, file, source, content, preLease)
			return
		}
		if preLease != nil {
			preLease.leave()
		}
		_ = content.Close()
		if fast.forced {
			s.videoError(w, r, errVideoRequestUnsupported)
			return
		}
	}
	file, source, err := s.library.OpenMediaFor(prepare, librarySubject(principal, principal.User.ID), r.PathValue("Id"), values["mediasourceid"])
	if err != nil {
		s.videoError(w, r, err)
		return
	}
	defer func() {
		if file != nil {
			_ = file.Close()
		}
	}()
	if strings.EqualFold(source.Item.Type, "Audio") {
		s.videoError(w, r, library.ErrNotFound)
		return
	}
	input := playback.Source{ItemID: source.Item.ID, MediaSourceID: source.SourceID,
		Path: source.Item.Path, ItemType: source.Item.Type, Info: playbackMediaInfo(source.Item)}
	planning := s.requestPlanningConfig(r)
	limits := hlsPrincipalLimits(planning, principal)
	// A bitrate-policy fallback must use the same evidence as the first plan.
	planningInfo := sync.OnceValue(func() media.Info {
		return s.withIngestedDolbyVision(prepare, source, input.Info)
	})
	decision, err := videoRequestDecisionWithPlanningInfo(input, values, container, limits, planningInfo)
	if err == nil && !decision.Original && decision.Conversion.Plan != nil && !principalPlanBitrateAllowed(principal, source, *decision.Conversion.Plan) {
		decision, err = videoRequestDecisionWithPlanningInfo(input, remoteBitrateEncodingValues(values), container, limits, planningInfo)
	}
	if err != nil {
		s.videoError(w, r, err)
		return
	}
	if decision.Original {
		planningFile := file
		file = nil
		s.serveOriginalMediaSnapshot(w, r, planningFile, source)
		return
	}
	if s.hls == nil || decision.Conversion.Plan == nil {
		s.videoError(w, r, errVideoRequestUnsupported)
		return
	}
	if !principalPlanBitrateAllowed(principal, source, *decision.Conversion.Plan) {
		s.videoError(w, r, library.ErrForbidden)
		return
	}
	var play library.PlaySession
	if reference := values["playsessionid"]; reference != "" {
		play, err = s.library.PrepareCorrelatedPlayback(prepare, playbackOwner(principal), source.Item.ID, source.SourceID, reference)
	} else {
		play, err = s.library.PreparePlayback(prepare, playbackOwner(principal), source.Item.ID, source.SourceID, "")
	}
	if err != nil {
		s.videoError(w, r, err)
		return
	}
	if decision.Conversion.Plan.Subtitle.ExternalTag != "" {
		err := s.validatePlannedExternalSubtitle(prepare, principal, transcode.Scope{ItemID: source.Item.ID, SourceID: source.SourceID}, *decision.Conversion.Plan)
		if err != nil {
			s.videoError(w, r, err)
			return
		}
	}
	decision.Conversion, err = s.resolveHardwareEncoding(prepare, limits, decision.Conversion, r.Method != http.MethodHead)
	if err != nil {
		s.videoError(w, r, err)
		return
	}
	plan := decision.Conversion.Plan
	if plan.StartTicks > 0 && plan.VideoSeekCandidate == "" &&
		transcode.VideoEncodingSupported(plan.VideoCodec) && (plan.Hardware.Decode == "" || plan.Hardware.Decode == "software") &&
		plan.VideoFilters.Deinterlace == "" && len(input.Info.VideoSeekIndexes) == 0 {
		playback.ApplyIngestedVideoSeek(input, plan, s.library.IngestedVideoSeekIndexes(prepare, source))
	}
	session, err := s.hls.registerVerified(r.Context(), principal, source, play.ID, decision.Conversion, decision.StartTicks)
	if err != nil {
		s.videoError(w, r, err)
		return
	}
	owned := file
	file = nil
	requestedStart, _ := strconv.ParseInt(values["starttimeticks"], 10, 64)
	setVideoStartHeaders(w.Header(), session.key.plan.StartTicks, requestedStart)
	s.serveProgressiveMedia(w, r, session, owned)
}

func setVideoStartHeaders(header http.Header, actual, requested int64) {
	header.Set("X-Goby-Start-Time-Ticks", strconv.FormatInt(actual, 10))
	header.Del("X-Goby-Seek-Aligned")
	if actual != requested {
		header.Set("X-Goby-Seek-Aligned", "true")
	}
	exposed := strings.Join(header.Values("Access-Control-Expose-Headers"), ", ")
	for _, name := range []string{"X-Goby-Start-Time-Ticks", "X-Goby-Seek-Aligned"} {
		found := false
		for _, existing := range strings.Split(exposed, ",") {
			found = found || strings.EqualFold(strings.TrimSpace(existing), name)
		}
		if !found {
			if exposed != "" {
				exposed += ", "
			}
			exposed += name
		}
	}
	header.Set("Access-Control-Expose-Headers", exposed)
}

func videoPlaybackURL(itemID, sourceID, playID, deviceID, token string, plan transcode.Plan) string {
	query := url.Values{"DeviceId": {deviceID}, "MediaSourceId": {sourceID}, "PlaySessionId": {playID}, "api_key": {token},
		"Static": {"false"}, "StartTimeTicks": {strconv.FormatInt(plan.StartTicks, 10)},
		"VideoStreamIndex": {strconv.Itoa(plan.VideoStreamIndex)}, "VideoCodec": {plan.VideoCodec},
		"AllowVideoStreamCopy": {strconv.FormatBool(plan.VideoCodec == "copy")},
		"SubtitleStreamIndex":  {"-1"}}
	if plan.CopyTimestamps {
		query.Set("CopyTimestamps", "true")
	}
	if plan.Subtitle.Mode == "burn" {
		query.Set("SubtitleStreamIndex", strconv.Itoa(plan.Subtitle.StreamIndex))
		query.Set("SubtitleDeliveryMethod", "Encode")
		if plan.Subtitle.OffsetTicks != 0 {
			query.Set("SubtitleOffsetTicks", strconv.FormatInt(plan.Subtitle.OffsetTicks, 10))
		}
	}
	if plan.VideoCodec != "copy" {
		setVideoEncodingQuery(query, plan)
		query.Set("Width", strconv.Itoa(plan.Width))
		query.Set("Height", strconv.Itoa(plan.Height))
		query.Set("VideoBitrate", strconv.FormatInt(plan.VideoBitrate, 10))
		if plan.FrameRate > 0 {
			query.Set("Framerate", strconv.FormatFloat(plan.FrameRate, 'f', -1, 64))
		}
	}
	if plan.AudioStreamIndex >= 0 {
		query.Set("AudioStreamIndex", strconv.Itoa(plan.AudioStreamIndex))
		query.Set("AudioCodec", plan.AudioCodec)
		query.Set("AllowAudioStreamCopy", strconv.FormatBool(plan.AudioCodec == "copy"))
		if plan.AudioCodec != "copy" {
			query.Set("AudioBitrate", strconv.FormatInt(plan.AudioBitrate, 10))
			query.Set("AudioChannels", strconv.Itoa(plan.AudioChannels))
			query.Set("AudioSampleRate", strconv.Itoa(plan.AudioSampleRate))
		}
	}
	return "/emby/Videos/" + url.PathEscape(itemID) + "/stream.mp4?" + query.Encode()
}

func (s *Server) videoError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, context.Canceled):
		if r.Context().Err() == nil {
			apiError(w, r, http.StatusNotFound, "video_cancelled", "The video output was cancelled.")
		}
	case errors.Is(err, identity.ErrUnauthorized):
		s.identityError(w, r, err)
	case errors.Is(err, errVideoRequestInvalid), errors.Is(err, playback.ErrInvalidRequest), errors.Is(err, library.ErrInvalidInput):
		apiError(w, r, http.StatusBadRequest, "invalid_video_request", "Check video parameters and stream identifiers.")
	case errors.Is(err, errVideoRequestUnsupported), errors.Is(err, errHLSRequestUnsupported), errors.Is(err, transcode.ErrInvalidPlan), errors.Is(err, transcode.ErrUnsupportedTimeline):
		apiError(w, r, http.StatusUnsupportedMediaType, "NoCompatibleStream", "This source does not support the requested video output.")
	case errors.Is(err, transcode.ErrBusy), errors.Is(err, transcode.ErrQuota), errors.Is(err, library.ErrBusy):
		w.Header().Set("Retry-After", "2")
		apiError(w, r, http.StatusTooManyRequests, "RateLimitExceeded", "Video playback capacity is unavailable.")
	case errors.Is(err, library.ErrForbidden):
		apiError(w, r, http.StatusForbidden, "playback_denied", "The requested playback is not permitted.")
	case errors.Is(err, library.ErrNotFound):
		s.libraryError(w, r, err)
	case errors.Is(err, transcode.ErrJobNotFound), errors.Is(err, transcode.ErrJobCancelled):
		apiError(w, r, http.StatusNotFound, "video_not_found", "The video resource is no longer available.")
	default:
		apiError(w, r, http.StatusServiceUnavailable, "video_unavailable", "The video output could not be prepared.")
	}
}
