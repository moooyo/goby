package server

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/moooyo/goby/internal/diagnostics"
	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/library"
	"github.com/moooyo/goby/internal/playback"
	"github.com/moooyo/goby/internal/transcode"
)

func (s *Server) registerHLSRoutes(mux *http.ServeMux) {
	for _, kind := range []string{"Videos", "Audio"} {
		mux.HandleFunc("GET /emby/"+kind+"/{Id}/master.m3u8", s.requireEmbyOrMediaTicket(s.hlsPlaylist(kind == "Audio", true)))
		mux.HandleFunc("GET /emby/"+kind+"/{Id}/main.m3u8", s.requireEmbyOrMediaTicket(s.hlsPlaylist(kind == "Audio", false)))
		mux.HandleFunc("GET /emby/"+kind+"/{Id}/live.m3u8", s.requireEmbyOrMediaTicket(s.hlsPlaylist(kind == "Audio", false)))
		mux.HandleFunc("GET /emby/"+kind+"/{Id}/hls1/{PlaylistId}/{SegmentFile}", s.requireEmbyOrMediaTicket(s.hlsSegment(kind == "Audio")))
		mux.HandleFunc("GET /emby/"+kind+"/{Id}/hls2/{PlaylistId}/{Artifact}", s.requireEmbyOrMediaTicket(s.hlsArtifactWithRemoteWorker(kind == "Audio")))
	}
	// Dispatch /emby/Videos/{Id}/hls2/{PlaylistId}/multiaudio/... using wildcard
	// segment placeholders so Go's ServeMux keeps /emby/Videos/{Id}/{MediaSourceId}/
	// Subtitles/... and Attachments/... strictly more specific with zero conflicts.
	multiAudioMaster := s.requireEmbyOrMediaTicket(s.hlsNativeMultiAudioMaster)
	multiAudioTrackPlaylist := s.requireEmbyOrMediaTicket(s.hlsNativeMultiAudioTrackPlaylist)
	multiAudioArtifact := s.requireEmbyOrMediaTicket(s.hlsNativeMultiAudioArtifact)
	mux.HandleFunc("GET /emby/Videos/{Id}/{HLSKind}/{PlaylistId}/{HLSMode}/{Artifact}", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("HLSKind") == "hls2" && r.PathValue("HLSMode") == "multiaudio" && r.PathValue("Artifact") == "master.m3u8" {
			multiAudioMaster(w, r)
			return
		}
		apiError(w, r, http.StatusNotFound, "not_implemented", "This operation has not been implemented.")
	})
	mux.HandleFunc("GET /emby/Videos/{Id}/{HLSKind}/{PlaylistId}/{HLSMode}/{Track}/{Artifact}", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("HLSKind") == "hls2" && r.PathValue("HLSMode") == "multiaudio" {
			if r.PathValue("Artifact") == "main.m3u8" {
				multiAudioTrackPlaylist(w, r)
				return
			}
			multiAudioArtifact(w, r)
			return
		}
		apiError(w, r, http.StatusNotFound, "not_implemented", "This operation has not been implemented.")
	})
	mux.HandleFunc("POST /emby/Videos/{Id}/hls2/{PlaylistId}/startup-recovery/{AttemptId}", s.requireEmby(s.claimHLSStartupRecovery))
	mux.HandleFunc("DELETE /emby/Videos/ActiveEncodings", s.requirePlaybackControl(s.stopHLSEncodings))
	mux.HandleFunc("POST /emby/Videos/ActiveEncodings/Delete", s.requirePlaybackControl(s.stopHLSEncodings))
}

type mediaTicketAuthContextKey struct{}

type mediaTicketAuthContext struct {
	claims MediaTicketClaims
	token  string
}

func mediaTicketAuthFromContext(ctx context.Context) (mediaTicketAuthContext, bool) {
	if ctx == nil {
		return mediaTicketAuthContext{}, false
	}
	v, ok := ctx.Value(mediaTicketAuthContextKey{}).(mediaTicketAuthContext)
	return v, ok
}

// requireEmbyOrMediaTicket authenticates a media request via either a signed,
// path-bound ?goby_ticket=... resolved against an active HLS session or live
// identity session, or standard Emby credentials. When ?goby_ticket=... is
// present, it is verified strictly and never silently downgraded.
func (s *Server) requireEmbyOrMediaTicket(next http.HandlerFunc) http.HandlerFunc {
	embyAuth := s.requireEmby(next)
	return func(w http.ResponseWriter, r *http.Request) {
		ticket, present, valid := extractMediaTicketQueryParam(r)
		if !present {
			embyAuth(w, r)
			return
		}
		if !valid {
			embyTextError(w, r, http.StatusUnauthorized, embyInvalidTokenMessage)
			return
		}
		claims, ok := s.authenticateMediaTicketToken(r, ticket)
		if !ok {
			embyTextError(w, r, http.StatusUnauthorized, embyInvalidTokenMessage)
			return
		}
		var (
			authEpoch    uint64
			hasAuthEpoch bool
		)
		if s.originals != nil {
			authEpoch = s.originals.currentAuthEpoch()
			hasAuthEpoch = true
		}
		principal, err := s.resolveMediaTicketPrincipal(r.Context(), r, claims)
		if err != nil {
			s.identityError(w, r, err)
			return
		}
		if principal.IsApplicationKey() && s.identity != nil {
			r = r.WithContext(context.WithValue(r.Context(), keyPlaybackBindingContextKey{}, &keyPlaybackBinding{}))
			if playID := playbackContextHint(r); playID != "" {
				principal, err = s.bindKeyPlaybackContext(r, principal, playID)
				if err != nil {
					s.identityError(w, r, err)
					return
				}
			}
		}
		ctx := context.WithValue(r.Context(), principalKey, principal)
		ctx = context.WithValue(ctx, mediaTicketAuthContextKey{}, mediaTicketAuthContext{
			claims: claims,
			token:  ticket,
		})
		if hasAuthEpoch {
			ctx = context.WithValue(ctx, embyAuthEpochKey{}, authEpoch)
		}
		next(w, r.WithContext(ctx))
	}
}

const hlsMediaTicketTokenPrefix = "\x00goby_ticket:"

func hlsRequestAuthToken(r *http.Request) string {
	if ticketAuth, ok := mediaTicketAuthFromContext(r.Context()); ok && ticketAuth.token != "" {
		return hlsMediaTicketTokenPrefix + ticketAuth.token
	}
	token, _, _ := parseEmbyCredentials(r)
	return token
}

func applyHLSAuthQuery(values url.Values, token string) {
	if ticket, ok := strings.CutPrefix(token, hlsMediaTicketTokenPrefix); ok {
		values.Del("api_key")
		values.Set(MediaTicketQueryParam, ticket)
		return
	}
	values.Set("api_key", token)
}

func hlsSessionURL(session *hlsSession, resource, file, token string, start int64) string {
	values := url.Values{"GobyHlsId": {session.id}, "PlaySessionId": {session.key.scope.PlaySessionID},
		"MediaSourceId": {session.key.scope.SourceID}, "DeviceId": {session.key.scope.DeviceID}}
	applyHLSAuthQuery(values, token)
	values.Set("StartTimeTicks", strconv.FormatInt(start, 10))
	for name, value := range hlsVideoEncodingQuery(session) {
		values[name] = value
	}
	raw := "/emby/" + resource + "/" + url.PathEscape(session.key.scope.ItemID) + "/" + file + "?" + values.Encode()
	if transcode.HasHLSSubtitles(session.key.plan) {
		if view, err := hlsSubtitleRequestView(nil, session); err == nil {
			return hlsSubtitleURLView(raw, view)
		}
	}
	return raw
}

func (s *Server) beginHLS(w http.ResponseWriter, r *http.Request) (context.Context, func(), bool) {
	if s.hls == nil || !s.hls.enter() {
		s.logHLSUnavailable(r, "conversion_unavailable", diagnostics.PlaybackFailure{Stage: "hls_runtime", ErrorClass: "runtime_unavailable"})
		apiError(w, r, http.StatusServiceUnavailable, "conversion_unavailable", "HLS conversion is unavailable.")
		return nil, nil, false
	}
	select {
	case s.hls.slots <- struct{}{}:
	default:
		s.hls.requests.Done()
		w.Header().Set("Retry-After", "2")
		apiError(w, r, http.StatusTooManyRequests, "hls_request_limit", "The HLS request limit has been reached.")
		return nil, nil, false
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	stop := context.AfterFunc(s.hls.ctx, cancel)
	controller := http.NewResponseController(w)
	_ = controller.SetWriteDeadline(time.Now().Add(2 * time.Minute))
	interrupted := make(chan struct{})
	stopTransport := context.AfterFunc(ctx, func() {
		_ = controller.SetWriteDeadline(time.Now())
		close(interrupted)
	})
	return ctx, func() {
		if !stopTransport() {
			<-interrupted
		}
		_ = controller.SetWriteDeadline(time.Time{})
		stop()
		cancel()
		<-s.hls.slots
		s.hls.requests.Done()
	}, true
}

func hlsValues(r *http.Request) (map[string]string, error) {
	if len(r.URL.RawQuery) > 64*1024 {
		return nil, errHLSRequestInvalid
	}
	values, err := streamValues(r)
	if err == nil {
		if id, supplied := values["gobyhlsproducerid"]; supplied && id == "" {
			return nil, errHLSRequestInvalid
		}
		if id, supplied := values["gobyhlswindowgraphid"]; supplied && id == "" {
			return nil, errHLSRequestInvalid
		}
	}
	return values, err
}

func hlsStart(values map[string]string, fallback, duration int64) (int64, error) {
	if value, ok := values["starttimeticks"]; ok {
		parsed, err := strconv.ParseInt(value, 10, 64)
		if err != nil {
			return 0, errHLSRequestInvalid
		}
		fallback = parsed
	}
	if fallback < 0 || fallback >= duration {
		return 0, errHLSRequestInvalid
	}
	return fallback, nil
}

func (s *Server) resolveExistingHLSSession(ctx context.Context, r *http.Request, values map[string]string) (*hlsSession, error) {
	principal := r.Context().Value(principalKey).(identity.Principal)
	if device := values["deviceid"]; !principal.IsApplicationKey() && device != "" && device != principal.Client.DeviceID {
		return nil, library.ErrForbidden
	}
	id := values["gobyhlsid"]
	if id == "" {
		return nil, errHLSRequestInvalid
	}
	session, err := s.hls.find(id, principal, r.PathValue("Id"))
	if err != nil {
		return nil, err
	}
	if session.key.plan.OutputMode != "" {
		return nil, library.ErrNotFound
	}
	if startup := hlsStartupID(ctx); startup != "" {
		if err := session.checkStartupURL(startup, values); err != nil {
			return nil, err
		}
	}
	if values["gobyhlsproducerid"] != "" && (!transcode.GeneratedHLS(session.key.plan) || session.key.plan.SourceMode != "") {
		return nil, errHLSRequestInvalid
	}
	if graphID := values["gobyhlswindowgraphid"]; graphID != "" &&
		(!transcode.GeneratedHLS(session.key.plan) || session.key.plan.SourceMode != "" || graphID != session.id) {
		return nil, errHLSRequestInvalid
	}
	if reference := values["playsessionid"]; reference != "" && reference != session.key.scope.PlaySessionID {
		canonical, err := s.library.ResolvePlaybackReference(ctx, playbackOwner(principal), reference)
		if err != nil {
			return nil, err
		}
		if canonical != session.key.scope.PlaySessionID {
			return nil, library.ErrNotFound
		}
	}
	if values["mediasourceid"] != "" && values["mediasourceid"] != session.key.scope.SourceID {
		return nil, library.ErrNotFound
	}
	// A/V settings identify an immutable producer. Subtitle presentation
	// views are separate and may select any track in its bound rendition set.
	if !hlsVideoEncodingMatches(session, values) {
		return nil, errHLSRequestInvalid
	}
	for _, key := range []string{"audiocodec", "videobitrate", "audiobitrate", "width", "height", "maxwidth", "maxheight",
		"audiostreamindex", "segmentlength", "allowvideostreamcopy", "allowaudiostreamcopy", "enableautostreamcopy",
		"audiochannels", "maxaudiochannels", "transcodingmaxaudiochannels", "audiosamplerate", "framerate", "maxframerate",
		"maxstreamingbitrate", "container", "segmentcontainer", "protocol", "copytimestamps", "minsegments", "breakonnonkeyframes", "manifestsubtitles", "maxmanifestsubtitles", "enableadaptivebitrate", "adaptivebitrate", "burnsubtitles", "burninsubtitles", "deinterlace", "deinterlacevideo", "tonemapping", "enabletonemapping"} {
		if _, supplied := values[key]; supplied {
			return nil, errHLSRequestInvalid
		}
	}
	if _, err := hlsSubtitleRequestView(values, session); err != nil {
		return nil, err
	}
	return session, nil
}

func (s *Server) resolveHLS(ctx context.Context, r *http.Request, values map[string]string) (*hlsSession, *hlsPlaybackSource, library.MediaFile, error) {
	principal := r.Context().Value(principalKey).(identity.Principal)
	if device := values["deviceid"]; !principal.IsApplicationKey() && device != "" && device != principal.Client.DeviceID {
		return nil, nil, library.MediaFile{}, library.ErrForbidden
	}
	if values["gobyhlsid"] != "" {
		session, err := s.resolveExistingHLSSession(ctx, r, values)
		if err != nil {
			return nil, nil, library.MediaFile{}, err
		}
		loan, source, err := s.hls.authorizePlaybackSource(ctx, principal, session)
		if permanentHLSError(err) {
			if errors.Is(err, library.ErrSourceChanged) {
				s.hls.invalidateNativeRemuxSource(session.key.stamp)
			}
			s.retireHLSAuthorizationFailure(ctx, session)
		}
		return session, loan, source, err
	}
	if values["playsessionid"] == "" {
		return nil, nil, library.MediaFile{}, errHLSRequestInvalid
	}
	if values["gobyhlsproducerid"] != "" || values["gobyhlswindowgraphid"] != "" {
		return nil, nil, library.MediaFile{}, errHLSRequestInvalid
	}
	play, err := s.library.GetPlaybackSession(ctx, playbackOwner(principal), values["playsessionid"])
	if err != nil {
		return nil, nil, library.MediaFile{}, err
	}
	if play.ItemID != r.PathValue("Id") || values["mediasourceid"] != "" && values["mediasourceid"] != play.MediaSourceID ||
		!time.Now().Before(play.ExpiresAt) || (play.State != "Prepared" && play.State != "Playing" && play.State != "Paused") {
		return nil, nil, library.MediaFile{}, library.ErrNotFound
	}
	file, source, err := s.library.OpenMediaFor(ctx, librarySubject(principal, principal.User.ID), play.ItemID, play.MediaSourceID)
	if err != nil {
		return nil, nil, library.MediaFile{}, err
	}
	planning := s.requestPlanningConfig(r)
	input := playback.Source{ItemID: source.Item.ID, MediaSourceID: source.SourceID,
		Path: source.Item.Path, ItemType: source.Item.Type, Info: playbackMediaInfo(source.Item)}
	limits := hlsPrincipalLimits(planning, principal)
	if limits.AllowVideoTranscode {
		input.Info = s.withIngestedDolbyVision(ctx, source, input.Info)
	}
	decision, err := hlsRequestConversion(values, input, limits)
	if err == nil && decision.Plan != nil && !principalPlanBitrateAllowed(principal, source, *decision.Plan) {
		decision, err = hlsRequestConversion(remoteBitrateEncodingValues(values), input, limits)
	}
	if err != nil || decision.Plan == nil {
		_ = file.Close()
		if err == nil {
			err = errHLSRequestUnsupported
		}
		return nil, nil, library.MediaFile{}, err
	}
	if source.Item.Type == "Audio" && exactAudioCoverage(*source.Item.Media, decision.Plan.AudioStreamIndex) == nil {
		_ = file.Close()
		return nil, nil, library.MediaFile{}, errHLSRequestUnsupported
	}
	if !principalPlanBitrateAllowed(principal, source, *decision.Plan) {
		_ = file.Close()
		return nil, nil, library.MediaFile{}, library.ErrForbidden
	}
	start, err := hlsStart(values, 0, source.Item.Media.DurationTicks)
	if err != nil {
		_ = file.Close()
		return nil, nil, library.MediaFile{}, err
	}
	if decision.Plan.Subtitle.ExternalTag != "" {
		if err := s.validatePlannedExternalSubtitle(ctx, principal, transcode.Scope{ItemID: source.Item.ID, SourceID: source.SourceID}, *decision.Plan); err != nil {
			_ = file.Close()
			return nil, nil, library.MediaFile{}, err
		}
	}
	if err := s.authorizeHLSSubtitles(ctx, principal, transcode.Scope{ItemID: source.Item.ID, SourceID: source.SourceID}, source, *decision.Plan); err != nil {
		_ = file.Close()
		return nil, nil, library.MediaFile{}, err
	}
	decision, err = s.resolveHardwareEncoding(ctx, limits, decision, r.Method != http.MethodHead)
	if err != nil {
		_ = file.Close()
		return nil, nil, library.MediaFile{}, err
	}
	session, err := s.hls.registerVerified(ctx, principal, source, play.ID, decision, start)
	if err != nil {
		_ = file.Close()
		return nil, nil, library.MediaFile{}, err
	}
	if s.hls.usesPlaybackOwnership(session.key.plan) {
		// The old planning FD has no independent Ensure capability. Close it
		// before borrowing a fresh scoped source under the owned registration.
		_ = file.Close()
		loan, current, err := s.hls.authorizePlaybackSource(ctx, principal, session)
		return session, loan, current, err
	}
	read, err := s.library.PrepareMediaSourceIO(ctx, source)
	if err != nil {
		_ = file.Close()
		return nil, nil, library.MediaFile{}, err
	}
	return session, &hlsPlaybackSource{runtime: s.hls, file: file, read: read, work: ctx}, source, nil
}

func (s *Server) hlsPlaylist(audioOnly, master bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, done, ok := s.beginHLS(w, r)
		if !ok {
			return
		}
		defer done()
		values, err := hlsValues(r)
		if err != nil {
			s.hlsError(w, r, errHLSRequestInvalid)
			return
		}
		if master && !audioOnly {
			ctx, err = bindHLSStartupURL(ctx, values, values["gobyhlsid"])
			if err != nil {
				s.hlsError(w, r, err)
				return
			}
		}
		session, loan, source, err := s.resolveHLS(ctx, r, values)
		if err != nil {
			s.logPlaybackFailure(ctx, "hls_source", err)
			s.hlsError(w, r, err)
			return
		}
		defer func() {
			if loan != nil {
				_ = loan.close()
			}
		}()
		file := loan.file
		ctx = loan.context(ctx)
		view, err := hlsSubtitleRequestView(values, session)
		if err != nil {
			s.hlsError(w, r, err)
			return
		}
		if (source.Item.Type == "Audio") != audioOnly {
			s.hlsError(w, r, library.ErrNotFound)
			return
		}
		startHint := session.startHint
		if values["gobyhlsid"] == "" {
			// An omitted start in a manual request means the source beginning,
			// even when registration reuses a revision first opened after a seek.
			startHint = 0
		}
		start, err := hlsStart(values, startHint, session.key.plan.DurationTicks)
		if session.key.plan.SourceMode == "stream" {
			start, err = 0, nil
		}
		if err != nil {
			s.hlsError(w, r, err)
			return
		}
		token := hlsRequestAuthToken(r)
		resource := "Videos"
		if audioOnly {
			resource = "Audio"
		}
		if r.Method == http.MethodHead && !master && transcode.GeneratedHLS(session.key.plan) {
			name := transcode.HLSPlaylistName(0, session.key.plan.HLS.RenditionCount)
			if err := s.hls.checkGeneratedWindowHead(ctx, session, name, values["gobyhlsproducerid"], values["gobyhlswindowgraphid"], start); err != nil {
				s.hlsError(w, r, err)
				return
			}
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusOK)
			return
		}
		var body []byte
		if transcode.GeneratedHLS(session.key.plan) {
			if master {
				if values["gobyhlsproducerid"] != "" || values["gobyhlswindowgraphid"] != "" {
					s.hlsError(w, r, errHLSRequestInvalid)
					return
				}
				var usedMultiAudio bool
				if !audioOnly && strings.EqualFold(strings.TrimSpace(values["gobymultiaudio"]), "true") && nativeMultiAudioEligible(session.key.plan, source) {
					principal := r.Context().Value(principalKey).(identity.Principal)
					var maState *hlsNativeMultiAudioState
					maState, usedMultiAudio, err = s.hls.tryPrepareNativeMultiAudio(ctx, session, s.openNativeRemuxSource(principal, session))
					if err == nil && usedMultiAudio && maState != nil {
						basePath := "hls2/" + session.id + "/multiaudio/"
						body = []byte(renderNativeMultiAudioMasterPlaylistWithBase(maState.videoRendition, maState.audioRenditions, basePath, hlsNativeMultiAudioQuery(r, session)))
					}
				}
				if !usedMultiAudio && err == nil {
					body, err = hlsGeneratedMasterView(session, resource, token, start, view, hlsStartupID(ctx))
				}
			} else {
				if r.Method != http.MethodHead {
					policyContext, release, policyErr := s.acquireMediaPolicy(ctx, r.Context().Value(principalKey).(identity.Principal), session.key.scope)
					if policyErr != nil {
						s.hlsError(w, r, policyErr)
						return
					}
					defer release()
					ctx = policyContext
				}
				var usedNative bool
				if values["gobyhlsproducerid"] == "" && values["gobyhlswindowgraphid"] == "" && session.isNativeRemuxCandidate() {
					principal := r.Context().Value(principalKey).(identity.Principal)
					var nativeState *hlsNativeRemuxState
					nativeState, usedNative, err = s.hls.tryPrepareNativeRemux(ctx, session, s.openNativeRemuxSource(principal, session))
					if err == nil && usedNative && nativeState != nil {
						basePath := "/emby/" + resource + "/" + url.PathEscape(session.key.scope.ItemID) + "/hls2/" + session.id + "/"
						body = []byte(renderNativeRemuxPlaylistWithBase(nativeState, basePath, hlsNativeRemuxQuery(session, token, start), start))
					}
				}
				var usedRemoteWorker bool
				if !usedNative && err == nil && values["gobyhlsproducerid"] == "" && values["gobyhlswindowgraphid"] == "" {
					_, explicitStart := values["starttimeticks"]
					body, usedRemoteWorker, err = s.tryRenderRemoteWorkerHLSPlaylist(ctx, r, session, source, resource, token, start, explicitStart || values["gobyhlsid"] == "")
				}
				var usedPipeFMP4 bool
				if !usedNative && !usedRemoteWorker && err == nil && values["gobyhlsproducerid"] == "" && values["gobyhlswindowgraphid"] == "" {
					_, explicitStart := values["starttimeticks"]
					body, usedPipeFMP4, err = s.tryRenderPipeFMP4Playlist(ctx, session, source, resource, token, start, explicitStart || values["gobyhlsid"] == "")
				}
				if !usedNative && !usedRemoteWorker && !usedPipeFMP4 && err == nil {
					playlistCtx := ctx
					if s.hls.waitsForWholeTSAccounting(r, session, audioOnly, values) {
						playlistCtx = transcode.WithCacheAccountingWait(ctx)
					}
					body, err = s.hls.generatedPlaylistFromCurrentSource(playlistCtx, session, file, playbackMediaInfo(source.Item), transcode.HLSPlaylistName(0, session.key.plan.HLS.RenditionCount), resource, token, start, values["gobyhlsproducerid"], values["gobyhlswindowgraphid"], view)
					if s.writeHLSAccountingResult(w, r, ctx, session, loan, err, "hls_media_manifest") {
						loan = nil
						return
					}
				}
				if err != nil && r.Method != http.MethodHead {
					s.failHLSMediaPolicy(ctx, session)
				}
				if usedRemoteWorker && err != nil {
					s.logPlaybackFailure(ctx, "hls_media_manifest", err)
					s.writeRemoteWorkerHLSError(w, r, err)
					return
				}
				if usedPipeFMP4 && err != nil {
					s.logPlaybackFailure(ctx, "hls_media_manifest", err)
					s.writePipeFMP4Error(w, r, err)
					return
				}
				if err == nil && r.Method != http.MethodHead {
					s.touchMediaPolicy(ctx, r.Context().Value(principalKey).(identity.Principal), session.key.scope)
				}
			}
		} else if master {
			var width, height int
			for _, stream := range session.output.Info.Streams {
				if stream.CodecType == "video" && !stream.IsAttachedPicture {
					width, height = stream.Width, stream.Height
					break
				}
			}
			body, err = hlsMasterPlaylist(hlsSessionURL(session, resource, "main.m3u8", token, start), session.output.Info.Bitrate, width, height)
		} else {
			var timeline transcode.Timeline
			timeline, err = s.hls.timeline(ctx, session, file)
			if err == nil {
				body, err = hlsVODPlaylist(timeline, start, func(segment transcode.TimelineSegment) string {
					query := url.Values{"PlaySessionId": {session.key.scope.PlaySessionID}}
					applyHLSAuthQuery(query, token)
					return "/emby/" + resource + "/" + url.PathEscape(source.Item.ID) + "/hls1/" + session.id + "/" + strconv.Itoa(segment.Number) + ".ts?" + query.Encode()
				})
			}
		}
		if err != nil {
			s.logPlaybackFailure(ctx, "hls_media_manifest", err)
			s.hlsError(w, r, err)
			return
		}
		// Timeline discovery can take time. Revalidate again before returning a
		// credential-bearing manifest after account, library, or source changes.
		principal := r.Context().Value(principalKey).(identity.Principal)
		verify := s.authorizeHLS
		if s.hls.verify != nil {
			verify = s.hls.verify
		}
		verified, _, err := verify(ctx, principal, session.key.scope, session.key.stamp, session.key.plan)
		if err != nil {
			if permanentHLSError(err) {
				if errors.Is(err, library.ErrSourceChanged) {
					s.hls.invalidateNativeRemuxSource(session.key.stamp)
				}
				s.retireHLSAuthorizationFailure(ctx, session)
			}
			s.logPlaybackFailure(ctx, "hls_source", err)
			s.hlsError(w, r, err)
			return
		}
		_ = verified.Close()
		if id := hlsStartupID(ctx); id != "" && !session.hasStartupAttempt(id) {
			s.hlsError(w, r, library.ErrNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = w.Write(body)
		}
	}
}

func (s *Server) hlsSegment(audioOnly bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, done, ok := s.beginHLS(w, r)
		if !ok {
			return
		}
		defer done()
		values, err := hlsValues(r)
		name := r.PathValue("SegmentFile")
		if err != nil || !strings.HasSuffix(strings.ToLower(name), ".ts") {
			s.hlsError(w, r, errHLSRequestInvalid)
			return
		}
		number, err := strconv.ParseUint(name[:len(name)-3], 10, 14)
		if err != nil {
			s.hlsError(w, r, errHLSRequestInvalid)
			return
		}
		values["gobyhlsid"] = r.PathValue("PlaylistId")
		var failure diagnostics.PlaybackFailure
		principal := r.Context().Value(principalKey).(identity.Principal)
		var session *hlsSession
		var loan *hlsPlaybackSource
		var source library.MediaFile
		var handle *transcode.ReadHandle
		cachedHit := false
		if s.hls.verifyCached != nil {
			resolved, resolveErr := s.resolveExistingHLSSession(ctx, r, values)
			if resolveErr != nil {
				s.writeHLSError(w, r, resolveErr, "hls_segment_source", failure)
				return
			}
			if cachedHandle, hit := s.hls.tryCachedSegment(resolved, int(number)); hit {
				cachedHit = true
				session = resolved
				handle = cachedHandle
				defer handle.Close()
				source, err = s.hls.verifyCached(ctx, principal, session.key.scope, session.key.stamp, session.key.plan, session.sourceFile)
				if err != nil {
					if permanentHLSError(err) {
						s.retireHLSAuthorizationFailure(ctx, session)
					}
					s.writeHLSError(w, r, err, "hls_segment_source", failure)
					return
				}
			}
		}
		if !cachedHit {
			session, loan, source, err = s.resolveHLS(ctx, r, values)
			if err != nil {
				s.writeHLSError(w, r, err, "hls_segment_source", failure)
				return
			}
			defer func() {
				if loan != nil {
					_ = loan.close()
				}
			}()
			ctx = loan.context(ctx)
		}
		if (source.Item.Type == "Audio") != audioOnly {
			s.hlsError(w, r, library.ErrNotFound)
			return
		}
		if r.Method != http.MethodHead {
			policyContext, release, policyErr := s.acquireMediaPolicy(ctx, principal, session.key.scope)
			if policyErr != nil {
				s.writeHLSError(w, r, policyErr, "hls_segment_policy", failure)
				return
			}
			defer release()
			ctx = policyContext
		}
		work, cancel := context.WithTimeout(ctx, 45*time.Second)
		stopSession := context.AfterFunc(session.ctx, cancel)
		defer func() { stopSession(); cancel() }()
		if cachedHit {
			if session.ctx.Err() != nil || work.Err() != nil {
				if r.Method != http.MethodHead {
					s.failHLSMediaPolicy(work, session)
				}
				err = work.Err()
				if err == nil {
					err = transcode.ErrJobNotFound
				}
				s.writeHLSError(w, r, err, "hls_segment_read", failure)
				return
			}
			s.hls.touchCachedSegment(session, int(number))
		} else {
			file := loan.file
			waitAccounting := r.Method == http.MethodGet && !audioOnly && !transcode.GeneratedHLS(session.key.plan)
			if r.Method == http.MethodHead {
				handle, err = s.hls.segmentHeader(work, session, file, int(number))
			} else {
				segmentCtx := diagnostics.WithPlaybackFailureCapture(work, &failure)
				if waitAccounting {
					segmentCtx = transcode.WithCacheAccountingWait(segmentCtx)
				}
				handle, err = s.hls.segment(segmentCtx, session, file, int(number))
			}
			if err != nil {
				if s.writeHLSAccountingResult(w, r, work, session, loan, err, "hls_segment_read") {
					loan = nil
					return
				}
				if r.Method != http.MethodHead {
					s.failHLSMediaPolicy(work, session)
				}
				s.writeHLSError(w, r, err, "hls_segment_read", failure)
				return
			}
			if handle != nil {
				defer handle.Close()
			}
			verified, _, err := s.authorizeHLS(work, principal, session.key.scope, session.key.stamp, session.key.plan)
			if err != nil {
				if permanentHLSError(err) {
					s.hls.retire(session)
				}
				s.writeHLSError(w, r, err, "hls_segment_reauthorize", failure)
				return
			}
			_ = verified.Close()
		}
		if handle == nil {
			w.Header().Set("Content-Type", "video/mp2t")
			w.Header().Set("Cache-Control", "private, no-transform")
			w.WriteHeader(http.StatusOK)
			return
		}
		info, err := handle.Stat()
		if err != nil {
			s.writeHLSError(w, r, err, "hls_segment_stat", failure)
			return
		}
		w.Header().Set("Content-Type", "video/mp2t")
		w.Header().Set("Cache-Control", "private, no-transform")
		w.Header().Set("ETag", `"hls-`+session.id+"-"+name+"-"+strconv.FormatInt(info.Size(), 10)+"-"+strconv.FormatInt(info.ModTime().UnixNano(), 10)+`"`)
		w.Header().Set("Access-Control-Expose-Headers", "Accept-Ranges, Content-Length, Content-Range, ETag, Last-Modified")
		// Keep the fixed content deadline while flushing under cancellation-aware
		// write deadlines, including errors from a concurrently closed descriptor.
		contentCtx, cancelContent := context.WithTimeout(work, 30*time.Second)
		defer cancelContent()
		interrupt := context.AfterFunc(contentCtx, func() { _ = handle.Close() })
		defer interrupt()
		if s.cfg.FastLibraryIngest && s.cfg.Transcoding.Enabled && r.Method == http.MethodGet && !audioOnly && number == 0 {
			w = seekIndexStartupWriter{ResponseWriter: w, runtime: s.hls, scope: session.key.scope}
		}
		writer, err := newIdleResponseWriter(w, contentCtx, mediaWriteIdle)
		if err != nil {
			panic(http.ErrAbortHandler)
		}
		defer writer.finish()
		http.ServeContent(writer, r.WithContext(contentCtx), "segment.ts", info.ModTime(), handle)
		if contentCtx.Err() != nil {
			panic(http.ErrAbortHandler)
		}
		if work.Err() == nil && r.Method != http.MethodHead {
			s.touchMediaPolicy(work, principal, session.key.scope)
		}
	}
}

func (s *Server) stopHLSEncodings(w http.ResponseWriter, r *http.Request) {
	values, err := hlsValues(r)
	if err != nil || values["playsessionid"] == "" {
		s.hlsError(w, r, errHLSRequestInvalid)
		return
	}
	principal := r.Context().Value(principalKey).(identity.Principal)
	if device, supplied := values["deviceid"]; !principal.IsApplicationKey() && (!supplied || device != principal.Client.DeviceID) {
		s.hlsError(w, r, library.ErrForbidden)
		return
	}
	// Unknown/foreign keys are inert and idempotent; no ownership is disclosed.
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	canonical, err := s.library.ResolvePlaybackReference(ctx, playbackOwner(principal), values["playsessionid"])
	if err != nil && !errors.Is(err, library.ErrNotFound) && !errors.Is(err, library.ErrForbidden) {
		s.hlsError(w, r, err)
		return
	}
	if err == nil {
		s.cancelPlaybackResources(principal.SessionID, canonical)
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) hlsError(w http.ResponseWriter, r *http.Request, err error) {
	s.writeHLSError(w, r, err, "", diagnostics.PlaybackFailure{})
}

var hlsErrorRules = []domainErrorRule{
	errorRule(http.StatusBadRequest, "invalid_hls_request", "Check HLS parameters and stream identifiers.", errHLSRequestInvalid, library.ErrInvalidInput, transcode.ErrInvalidPlan, transcode.ErrInvalidTimeline),
	errorRule(http.StatusUnsupportedMediaType, "NoCompatibleStream", "This source does not support the requested HLS output.", errHLSRequestUnsupported, transcode.ErrUnsupportedTimeline, transcode.ErrTimelineLimit),
	retryErrorRule("2", http.StatusTooManyRequests, "RateLimitExceeded", "HLS conversion capacity is unavailable.", transcode.ErrBusy, transcode.ErrQuota),
	errorRule(http.StatusForbidden, "playback_denied", "The requested playback is not permitted.", library.ErrForbidden),
	errorRule(http.StatusNotFound, "hls_not_found", "The HLS resource is no longer available.", library.ErrNotFound, transcode.ErrJobNotFound, transcode.ErrJobCancelled),
}

func (s *Server) writeHLSError(w http.ResponseWriter, r *http.Request, err error, fallbackStage string, observed diagnostics.PlaybackFailure) {
	switch {
	case errors.Is(err, context.Canceled):
		if r.Context().Err() == nil {
			apiError(w, r, http.StatusNotFound, "hls_not_found", "The HLS request was cancelled.")
		}
	case errors.Is(err, identity.ErrUnauthorized):
		s.identityError(w, r, err)
	case writeMappedError(w, r, err, hlsErrorRules):
	default:
		if fallbackStage != "" {
			if observed.Stage == "" {
				observed = diagnostics.PlaybackFailure{Stage: fallbackStage, ErrorClass: playbackFailureClass(err)}
			}
			s.logHLSUnavailable(r, "hls_unavailable", observed)
		}
		apiError(w, r, http.StatusServiceUnavailable, "hls_unavailable", "The HLS output could not be prepared.")
	}
}
