package server

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/library"
	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/playback"
	"github.com/moooyo/goby/internal/transcode"
)

var errHLSPausedProducerUnavailable = fmt.Errorf("paused generated HLS has no usable producer: %w", transcode.ErrOutputUnavailable)

type hlsPausedProducerError struct {
	jobID, reason string
}

func (err *hlsPausedProducerError) Error() string { return errHLSPausedProducerUnavailable.Error() }
func (err *hlsPausedProducerError) Unwrap() error { return errHLSPausedProducerUnavailable }

func hlsArtifactURL(session *hlsSession, resource, name, token string, start int64) string {
	return hlsSessionURL(session, resource, "hls2/"+session.id+"/"+name, token, start)
}

func hlsGeneratedMaster(session *hlsSession, resource, token string, start int64) ([]byte, error) {
	view, err := hlsSubtitleRequestView(nil, session)
	if err != nil {
		return nil, err
	}
	return hlsGeneratedMasterView(session, resource, token, start, view, "")
}

func hlsGeneratedMasterView(session *hlsSession, resource, token string, start int64, view playback.HLSSubtitleView, startupAttempt string) ([]byte, error) {
	plan := session.key.plan
	var result strings.Builder
	result.WriteString("#EXTM3U\n#EXT-X-VERSION:7\n")
	if err := writeHLSSubtitleRenditions(&result, session, resource, token, start, view); err != nil {
		return nil, err
	}
	for index := 0; index < max(1, plan.HLS.RenditionCount); index++ {
		bandwidth, width, height := session.output.Info.Bitrate, plan.Width, plan.Height
		if width == 0 {
			for _, stream := range session.output.Info.Streams {
				if stream.CodecType == "video" && !stream.IsAttachedPicture {
					width, height = stream.Width, stream.Height
					break
				}
			}
		}
		if plan.HLS.RenditionCount > 0 {
			r := plan.HLS.Renditions[index]
			width, height = r.Width, r.Height
			bandwidth = (r.VideoBitrate + max(plan.AudioBitrate, hlsOutputAudioBitrate(session))) * 10 / 9
		}
		if bandwidth <= 0 {
			return nil, errInvalidHLSManifest
		}
		child := hlsArtifactURL(session, resource, transcode.HLSPlaylistName(index, plan.HLS.RenditionCount), token, start)
		if transcode.HasHLSSubtitles(plan) {
			child = hlsSubtitleURLView(child, view)
		} else if plan.HLS.RenditionCount == 0 && startupAttempt != "" {
			child = hlsStartupAttemptURL(child, startupAttempt)
		}
		if !validHLSManifestURL(child) {
			return nil, errInvalidHLSManifest
		}
		fmt.Fprintf(&result, "#EXT-X-STREAM-INF:BANDWIDTH=%d", bandwidth)
		if width > 0 && height > 0 {
			fmt.Fprintf(&result, ",RESOLUTION=%dx%d", width, height)
		}
		if plan.FrameRate > 0 {
			fmt.Fprintf(&result, ",FRAME-RATE=%.3f", plan.FrameRate)
		}
		if transcode.HasHLSSubtitles(plan) {
			result.WriteString(",SUBTITLES=\"subs\"")
		}
		fmt.Fprintf(&result, "\n%s\n", child)
	}
	return []byte(result.String()), nil
}

func hlsOutputAudioBitrate(session *hlsSession) int64 {
	for _, stream := range session.output.Info.Streams {
		if stream.CodecType == "audio" {
			return max(stream.Bitrate, session.output.Info.Bitrate*9/10-session.key.plan.VideoBitrate)
		}
	}
	return 0
}

// generatedArtifact borrows input and shares one producer across every variant
// and map. Only an independently owned descriptor is transferred to Ensure.
// Scope remains in every lookup, and retirement cancels the complete graph.
func (h *hlsRuntime) generatedArtifact(ctx context.Context, session *hlsSession, input *os.File, name string, producerIDs ...string) (*transcode.ReadHandle, error) {
	if len(producerIDs) > 1 {
		return nil, transcode.ErrJobNotFound
	}
	if len(producerIDs) == 1 && producerIDs[0] != "" {
		return h.generatedProducerArtifact(ctx, session, producerIDs[0], name)
	}
	if !strings.HasSuffix(name, ".m3u8") {
		if err := h.selectManualGeneratedMode(session); err != nil {
			return nil, err
		}
	}
	if !hlsPlanArtifact(session.key.plan, name) {
		return nil, transcode.ErrJobNotFound
	}
	var gate *hlsAdmissionGate
	var retryFrom *hlsAdmission
	staleRetries := 0
	releaseReservation := func() {
		if gate != nil {
			reserved := gate
			gate = nil
			h.releaseAdmission(session.key, reserved)
		}
	}
	defer releaseReservation()
	startupID := hlsStartupID(ctx)
	for {
		session.mu.Lock()
		if startupID != "" && !session.matchesStartupAttemptLocked(startupID) {
			session.mu.Unlock()
			return nil, errHLSAccountingSuperseded
		}
		if session.closed || ctx.Err() != nil {
			session.mu.Unlock()
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			return nil, transcode.ErrJobNotFound
		}
		if retryFrom != nil && session.admissionRevision != retryFrom.revision {
			session.mu.Unlock()
			return nil, context.Canceled
		}
		var unavailable hlsPausedProducerError
		for _, producer := range session.producers {
			if producer.first != -1 || h.producerReleased(producer) {
				continue
			}
			state, err := h.manager.Snapshot(session.key.scope, producer.id)
			if err == nil && (state.State == "queued" || state.State == "running" || state.State == "completed") {
				session.accessed = time.Now()
				session.mu.Unlock()
				releaseReservation()
				return h.manager.Open(ctx, session.key.scope, producer.id, name)
			}
			unavailable = hlsPausedProducerError{jobID: producer.id, reason: state.ErrorCode}
		}
		if session.demand.paused {
			session.mu.Unlock()
			return nil, &unavailable
		}
		if pending := session.admission; pending != nil && pending.ctx.Err() == nil {
			session.accessed = time.Now()
			session.mu.Unlock()
			releaseReservation()
			record, err := waitHLSAdmission(ctx, session, pending)
			if err != nil {
				if retryHLSAdmission(ctx, session, pending, err) {
					if err == errHLSAdmissionStale {
						if staleRetries != 0 {
							return nil, transcode.ErrJobNotFound
						}
						staleRetries++
					}
					retryFrom = pending
					continue
				}
				return nil, err
			}
			return h.manager.Open(ctx, session.key.scope, record.ID, name)
		}
		if gate == nil {
			// Take runtime worker ownership without reversing the retirement
			// lock order, then repeat selection in case another caller won.
			session.mu.Unlock()
			var err error
			gate, err = h.reserveAdmission(session.key)
			if err != nil {
				return nil, err
			}
			continue
		}
		producerInput, playbackInput, playbackWorker, err := h.duplicateAdmissionInputLocked(session, input)
		if err != nil {
			session.mu.Unlock()
			return nil, err
		}
		pending := newHLSAdmission(ctx, session, transcode.Spec{Scope: session.key.scope, SourceStamp: session.key.stamp, Plan: session.key.plan}, -1, -1)
		pending.installPlaybackInput(playbackInput, playbackWorker)
		if attempt := session.startupAttempt; attempt != nil && attempt.id == startupID && pending.revision == attempt.firstAdmissionRevision {
			attempt.firstAdmission = true
		}
		if prior := session.admission; prior != nil {
			prior.cancel()
		}
		session.admission, session.accessed = pending, time.Now()
		session.mu.Unlock()
		workerGate := gate
		gate = nil
		go h.runAdmission(session, pending, workerGate, producerInput)
		record, err := waitHLSAdmission(ctx, session, pending)
		if err != nil {
			if err == errHLSAdmissionStale && retryHLSAdmission(ctx, session, pending, err) {
				if staleRetries != 0 {
					return nil, transcode.ErrJobNotFound
				}
				staleRetries++
				retryFrom = pending
				continue
			}
			return nil, err
		}
		return h.manager.Open(ctx, session.key.scope, record.ID, name)
	}
}

func hlsPlanArtifact(plan transcode.Plan, name string) bool {
	_, valid := transcode.HLSArtifact(name)
	if !valid || !transcode.GeneratedHLS(plan) {
		return false
	}
	count := plan.HLS.RenditionCount
	if strings.HasSuffix(name, ".m3u8") {
		for index := 0; index < max(1, count); index++ {
			if name == transcode.HLSPlaylistName(index, count) {
				return true
			}
		}
		return false
	}
	prefix := ""
	if count > 0 {
		if len(name) < 3 || name[0] != 'v' || name[1] < '0' || int(name[1]-'0') >= count || name[2] != '-' {
			return false
		}
		prefix = name[:3]
	} else if strings.HasPrefix(name, "v") {
		return false
	}
	if name == prefix+"init.mp4" {
		return plan.HLS.SegmentType == "fmp4"
	}
	ext := ".ts"
	if plan.HLS.SegmentType == "fmp4" {
		ext = ".m4s"
	}
	if plan.HLS.SegmentType == "packed" {
		ext = "." + plan.AudioCodec
	}
	return strings.HasPrefix(name, prefix+"segment-") && strings.HasSuffix(name, ext)
}

func (h *hlsRuntime) generatedPlaylist(ctx context.Context, session *hlsSession, input *os.File, name, resource, token string, start int64, views ...playback.HLSSubtitleView) ([]byte, error) {
	return h.generatedPlaylistFromProducer(ctx, session, input, name, resource, token, start, "", views...)
}

func (h *hlsRuntime) generatedPlaylistFromProducer(ctx context.Context, session *hlsSession, input *os.File, name, resource, token string, start int64, producerID string, views ...playback.HLSSubtitleView) ([]byte, error) {
	view, err := hlsSubtitleRequestView(nil, session)
	if err != nil {
		return nil, err
	}
	if len(views) != 0 {
		view = views[0]
	}
	handle, err := h.generatedArtifact(ctx, session, input, name, producerID)
	if err != nil {
		return nil, err
	}
	bound := producerID != ""
	producerID = handle.EncodingID()
	if producerID == "" {
		_ = handle.Close()
		return nil, transcode.ErrOutputUnavailable
	}
	playlist, err := readGeneratedMediaPlaylist(handle)
	if err != nil {
		return nil, err
	}
	if !bound && resource == "Videos" && name == "main.m3u8" && hlsStartupID(ctx) != "" {
		playlist, err = h.waitStartupCoverage(ctx, session, producerID, name, start, playlist)
		if err != nil {
			return nil, err
		}
	}
	prefix := ""
	if name != "main.m3u8" {
		prefix = strings.TrimSuffix(name, ".m3u8") + "-"
	}
	data, err := playlist.RewriteURLs(func(segment transcode.MediaSegment) string {
		if !hlsPlanArtifact(session.key.plan, segment.Name) || !strings.HasPrefix(segment.Name, prefix+"segment-") {
			return ""
		}
		child := hlsProducerArtifactURL(session, resource, segment.Name, token, start, producerID)
		if transcode.HasHLSSubtitles(session.key.plan) {
			child = hlsSubtitleURLView(child, view)
		}
		return child
	}, func(init string) string {
		if !hlsPlanArtifact(session.key.plan, init) || init != prefix+"init.mp4" {
			return ""
		}
		child := hlsProducerArtifactURL(session, resource, init, token, start, producerID)
		if transcode.HasHLSSubtitles(session.key.plan) {
			child = hlsSubtitleURLView(child, view)
		}
		return child
	})
	if err == nil {
		data = withGeneratedHLSStartHint(data, session.key.plan, start)
	}
	if len(data) > maxHLSManifestBytes {
		return nil, errHLSManifestLimit
	}
	return data, err
}

// The caller passes a rewritten, validated media playlist, which has canonical
// line endings and no EXT-X-START of its own.
func withGeneratedHLSStartHint(data []byte, plan transcode.Plan, start int64) []byte {
	// An unfinished finite video EVENT playlist can look live to a native
	// client. Spell out zero so the client does not choose a later segment.
	// Finished playlists already have a natural start, even if labeled EVENT.
	if start <= 0 {
		if start != 0 || plan.SourceMode != "" || plan.DurationTicks <= 0 || plan.VideoStreamIndex < 0 ||
			!bytes.Contains(data, []byte("\n#EXT-X-PLAYLIST-TYPE:EVENT\n")) || bytes.HasSuffix(data, []byte("#EXT-X-ENDLIST\n")) {
			return data
		}
	}
	const header = "#EXTM3U\n"
	withHint := make([]byte, 0, len(data)+72)
	withHint = append(withHint, header...)
	withHint = fmt.Appendf(withHint, "#EXT-X-START:TIME-OFFSET=%d.%07d,PRECISE=YES\n", start/media.TicksPerSecond, start%media.TicksPerSecond)
	return append(withHint, data[len(header):]...)
}

func (s *Server) hlsArtifact(audioOnly bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, done, ok := s.beginHLS(w, r)
		if !ok {
			return
		}
		defer done()
		values, err := hlsValues(r)
		if err != nil {
			s.hlsError(w, r, err)
			return
		}
		name := r.PathValue("Artifact")
		if !audioOnly && name == "main.m3u8" && values["gobyhlsproducerid"] == "" && values["gobyhlswindowgraphid"] == "" {
			ctx, err = bindHLSStartupURL(ctx, values, r.PathValue("PlaylistId"))
			if err != nil {
				s.hlsError(w, r, err)
				return
			}
		}
		values["gobyhlsid"] = r.PathValue("PlaylistId")
		// Bound media artifacts (whole-TS and V3 window segments addressed by
		// GobyHlsProducerId) only open already-published cache files and never read
		// the original source descriptor. Authorize once with Lstat verification
		// and skip opening the source file or running a duplicate post-open check.
		if s.hls.verifyCached != nil && r.Method == http.MethodGet &&
			values["gobyhlsproducerid"] != "" && values["gobyhlswindowgraphid"] == "" &&
			!strings.HasSuffix(name, ".m3u8") && !strings.HasSuffix(name, ".vtt") {
			session, resolveErr := s.resolveExistingHLSSession(ctx, r, values)
			if resolveErr != nil {
				s.hlsError(w, r, resolveErr)
				return
			}
			if transcode.GeneratedHLS(session.key.plan) {
				if _, logical := hlsGeneratedWindowResourceFromName(session.key.plan, name); !logical {
					view, viewErr := hlsSubtitleRequestView(values, session)
					if viewErr != nil {
						s.hlsError(w, r, viewErr)
						return
					}
					_, _, _, allowedSubtitle := hlsSubtitleArtifact(session.key.plan, name, view)
					if !allowedSubtitle && hlsPlanArtifact(session.key.plan, name) && !s.hls.waitsForWholeTSAccounting(r, session, audioOnly, values) {
						principal := r.Context().Value(principalKey).(identity.Principal)
						source, authErr := s.hls.verifyCached(ctx, principal, session.key.scope, session.key.stamp, session.key.plan, session.sourceFile)
						if authErr != nil {
							if permanentHLSError(authErr) {
								s.retireHLSAuthorizationFailure(ctx, session)
							}
							s.hlsError(w, r, authErr)
							return
						}
						if (source.Item.Type == "Audio") != audioOnly {
							s.hlsError(w, r, library.ErrNotFound)
							return
						}
						if _, startErr := hlsStart(values, session.startHint, session.key.plan.DurationTicks); startErr != nil && session.key.plan.SourceMode != "stream" {
							s.hlsError(w, r, startErr)
							return
						}
						work, cancel := context.WithCancel(ctx)
						stop := context.AfterFunc(session.ctx, cancel)
						defer func() { stop(); cancel() }()
						policyContext, release, policyErr := s.acquireHLSArtifactMediaPolicy(work, principal, session)
						if policyErr != nil {
							s.hlsError(w, r, policyErr)
							return
						}
						defer release()
						work = policyContext
						policyDelivered := false
						defer func() {
							if work.Err() == nil && policyDelivered {
								s.touchMediaPolicy(work, principal, session.key.scope)
							} else {
								s.failHLSMediaPolicy(work, session)
							}
						}()
						handle, openErr := s.hls.generatedProducerArtifact(work, session, values["gobyhlsproducerid"], name)
						if openErr != nil {
							s.hlsError(w, r, openErr)
							return
						}
						defer handle.Close()
						info, statErr := handle.Stat()
						if statErr != nil {
							s.hlsError(w, r, statErr)
							return
						}
						contentType := "video/mp2t"
						if strings.HasSuffix(name, ".mp4") || strings.HasSuffix(name, ".m4s") {
							contentType = "video/mp4"
						}
						if strings.HasSuffix(name, ".aac") {
							contentType = "audio/aac"
						}
						if strings.HasSuffix(name, ".mp3") {
							contentType = "audio/mpeg"
						}
						if audioOnly && contentType == "video/mp4" {
							contentType = "audio/mp4"
						}
						w.Header().Set("Content-Type", contentType)
						w.Header().Set("Cache-Control", "private, no-transform")
						interrupt := context.AfterFunc(work, func() { _ = handle.Close() })
						defer interrupt()
						writer, writerErr := newIdleResponseWriter(w, work, mediaWriteIdle)
						if writerErr != nil {
							panic(http.ErrAbortHandler)
						}
						defer writer.finish()
						http.ServeContent(writer, r.WithContext(work), name, info.ModTime(), handle)
						if work.Err() != nil {
							panic(http.ErrAbortHandler)
						}
						policyDelivered = writer.err == nil && (writer.status == http.StatusOK || writer.status == http.StatusPartialContent)
						return
					}
				}
			}
		}
		// Already-materialized V3 generated window segments only read completed
		// cache artifacts and never need the original source descriptor. Authorize
		// once via warm-root Lstat and stream the artifact directly in a single
		// HTTP response without a 307 redirect round-trip.
		if s.hls.verifyCached != nil && r.Method == http.MethodGet &&
			values["gobyhlsproducerid"] == "" && values["gobyhlswindowgraphid"] != "" {
			session, resolveErr := s.resolveExistingHLSSession(ctx, r, values)
			if resolveErr == nil && transcode.GeneratedHLS(session.key.plan) {
				if windowResource, logical := hlsGeneratedWindowResourceFromName(session.key.plan, name); logical {
					graphID := values["gobyhlswindowgraphid"]
					if nativeDuration, cached := s.hls.hasCachedGeneratedWindowSlot(session, graphID, windowResource); cached {
						principal := r.Context().Value(principalKey).(identity.Principal)
						source, authErr := s.hls.verifyCached(ctx, principal, session.key.scope, session.key.stamp, session.key.plan, session.sourceFile)
						if authErr != nil {
							if permanentHLSError(authErr) {
								s.retireHLSAuthorizationFailure(ctx, session)
							}
							s.hlsError(w, r, authErr)
							return
						}
						if (source.Item.Type == "Audio") != audioOnly {
							s.hlsError(w, r, library.ErrNotFound)
							return
						}
						start, startErr := hlsStart(values, session.startHint, session.key.plan.DurationTicks)
						if session.key.plan.SourceMode == "stream" {
							start, startErr = 0, nil
						}
						if startErr != nil {
							s.hlsError(w, r, startErr)
							return
						}
						if start < 0 || start >= nativeDuration {
							s.hlsError(w, r, errHLSRequestInvalid)
							return
						}
						work, cancel := context.WithCancel(ctx)
						stop := context.AfterFunc(session.ctx, cancel)
						policyContext, release, policyErr := s.acquireMediaPolicy(work, principal, session.key.scope)
						if policyErr != nil {
							stop()
							cancel()
							s.hlsError(w, r, policyErr)
							return
						}
						work = policyContext
						binding, pin, hit, openErr := s.hls.openCachedGeneratedWindowResource(work, session, graphID, windowResource)
						if openErr != nil {
							s.failMediaPolicy(work, session.key.scope)
							release()
							stop()
							cancel()
							s.hlsError(w, r, openErr)
							return
						}
						if hit {
							policyDelivered := false
							defer func() {
								_ = pin.Close()
								if work.Err() == nil && policyDelivered {
									s.touchMediaPolicy(work, principal, session.key.scope)
								} else {
									s.failMediaPolicy(work, session.key.scope)
								}
								release()
								stop()
								cancel()
							}()
							policyDelivered = s.serveGeneratedWindowDirectArtifact(w, r, work, session, graphID, binding, pin, audioOnly)
							return
						}
						// Cache slot was evicted concurrently; release policy and fall
						// through to the full admission path to rematerialize.
						release()
						stop()
						cancel()
					}
				}
			}
		}
		session, loan, source, err := s.resolveHLS(ctx, r, values)
		if err != nil {
			if strings.HasSuffix(r.PathValue("Artifact"), ".m3u8") {
				s.logPlaybackFailure(ctx, "hls_source", err)
			}
			s.hlsError(w, r, err)
			return
		}
		defer func() {
			if loan != nil {
				_ = loan.close()
			}
		}()
		input := loan.file
		ctx = loan.context(ctx)
		if (source.Item.Type == "Audio") != audioOnly || !transcode.GeneratedHLS(session.key.plan) {
			s.hlsError(w, r, library.ErrNotFound)
			return
		}
		resource := "Videos"
		if audioOnly {
			resource = "Audio"
		}
		token, _, _ := parseEmbyCredentials(r)
		start, err := hlsStart(values, session.startHint, session.key.plan.DurationTicks)
		if session.key.plan.SourceMode == "stream" {
			start, err = 0, nil
		}
		if err != nil {
			s.hlsError(w, r, err)
			return
		}
		work, cancel := context.WithCancel(ctx)
		stop := context.AfterFunc(session.ctx, cancel)
		defer func() { stop(); cancel() }()
		view, err := hlsSubtitleRequestView(values, session)
		if err != nil {
			s.hlsError(w, r, err)
			return
		}
		if windowResource, logical := hlsGeneratedWindowResourceFromName(session.key.plan, name); logical {
			if values["gobyhlsproducerid"] != "" {
				s.hlsError(w, r, errHLSRequestInvalid)
				return
			}
			s.serveGeneratedWindowResourceAdmission(w, r.WithContext(work), session, input, playbackMediaInfo(source.Item), values["gobyhlswindowgraphid"], windowResource, resource, token, start)
			return
		}
		if values["gobyhlswindowgraphid"] != "" && !strings.HasSuffix(name, ".m3u8") && !strings.HasSuffix(name, ".vtt") {
			s.hlsError(w, r, errHLSRequestInvalid)
			return
		}
		slot, sequence, subtitlePlaylist, allowedSubtitle := hlsSubtitleArtifact(session.key.plan, name, view)
		if !allowedSubtitle && !hlsPlanArtifact(session.key.plan, name) {
			s.hlsError(w, r, library.ErrNotFound)
			return
		}
		producerID := values["gobyhlsproducerid"]
		waitAccounting := s.hls.waitsForWholeTSAccounting(r, session, audioOnly, values)
		startupID := hlsStartupID(work)
		if waitAccounting && !strings.HasSuffix(name, ".m3u8") && !(allowedSubtitle && sequence == -1) {
			// Whole TS playlists always publish a producer binding on their
			// segments. Unbound requests cannot bootstrap that media or fail
			// the shared initial playlist's policy lease.
			s.hlsError(w, r, transcode.ErrJobNotFound)
			return
		}
		if r.Method == http.MethodHead {
			if err := s.hls.checkGeneratedWindowHead(work, session, name, producerID, values["gobyhlswindowgraphid"], start); err != nil {
				s.hlsError(w, r, err)
				return
			}
		}
		if r.Method == http.MethodHead {
			contentType := "video/mp2t"
			switch {
			case strings.HasSuffix(name, ".m3u8"):
				contentType = "application/vnd.apple.mpegurl"
			case strings.HasSuffix(name, ".vtt"):
				contentType = "text/vtt; charset=utf-8"
			case strings.HasSuffix(name, ".mp4"), strings.HasSuffix(name, ".m4s"):
				contentType = "video/mp4"
				if audioOnly {
					contentType = "audio/mp4"
				}
			case strings.HasSuffix(name, ".aac"):
				contentType = "audio/aac"
			case strings.HasSuffix(name, ".mp3"):
				contentType = "audio/mpeg"
			}
			w.Header().Set("Content-Type", contentType)
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusOK)
			return
		}
		policyDelivered, subtitleOnlyFailure, accountingHandled := false, false, false
		if r.Method != http.MethodHead {
			policyContext, release, policyErr := s.acquireHLSArtifactMediaPolicy(work, r.Context().Value(principalKey).(identity.Principal), session)
			if policyErr != nil {
				s.hlsError(w, r, policyErr)
				return
			}
			defer release()
			work = policyContext
			defer func() {
				if work.Err() == nil && policyDelivered {
					s.touchMediaPolicy(work, r.Context().Value(principalKey).(identity.Principal), session.key.scope)
				} else if !subtitleOnlyFailure && !accountingHandled {
					s.failHLSMediaPolicy(work, session)
				}
			}()
		}
		admissionCtx := work
		if waitAccounting {
			admissionCtx = transcode.WithCacheAccountingWait(work)
		}
		handleAccounting := func(err error, stage string) bool {
			if !s.writeHLSAccountingResult(w, r, admissionCtx, session, loan, err, stage) {
				return false
			}
			loan, accountingHandled = nil, true
			return true
		}
		if allowedSubtitle {
			if !subtitlePlaylist {
				var admissionErr error
				policyDelivered, subtitleOnlyFailure, admissionErr = s.serveGeneratedHLSSubtitle(w, r.WithContext(admissionCtx), session, input, playbackMediaInfo(source.Item), start, slot, sequence, view, producerID, values["gobyhlswindowgraphid"])
				if admissionErr != nil && !handleAccounting(admissionErr, "hls_subtitle_manifest") {
					s.logPlaybackFailure(work, "hls_subtitle_manifest", admissionErr)
					s.hlsError(w, r, admissionErr)
				}
				return
			}
			body, usedGraph, err := s.hls.generatedWindowSubtitleManifest(admissionCtx, session, input, playbackMediaInfo(source.Item), resource, token, start, slot, producerID, values["gobyhlswindowgraphid"], view)
			if err != nil {
				if !handleAccounting(err, "hls_subtitle_manifest") {
					s.logPlaybackFailure(work, "hls_subtitle_manifest", err)
					s.hlsError(w, r, err)
				}
				return
			}
			if !usedGraph {
				proof, err := s.hls.subtitleMediaWindowProof(admissionCtx, session, input, producerID)
				if err != nil {
					if !handleAccounting(err, "hls_subtitle_manifest") {
						s.logPlaybackFailure(work, "hls_subtitle_manifest", err)
						s.hlsError(w, r, err)
					}
					return
				}
				body, err = hlsSubtitleManifest(session, resource, token, start, slot, view, proof.list, proof.producerID)
				if err != nil {
					s.logPlaybackFailure(work, "hls_subtitle_manifest", err)
					s.hlsError(w, r, err)
					return
				}
			}
			if !s.revalidateGeneratedHLS(work, w, r, session) {
				return
			}
			policyDelivered = true
			writeGeneratedHLSManifest(w, r, body)
			return
		}
		if !hlsPlanArtifact(session.key.plan, name) {
			s.hlsError(w, r, library.ErrNotFound)
			return
		}
		if strings.HasSuffix(name, ".m3u8") {
			body, err := s.hls.generatedPlaylistFromCurrentSource(admissionCtx, session, input, playbackMediaInfo(source.Item), name, resource, token, start, producerID, values["gobyhlswindowgraphid"], view)
			if startupID != "" && !session.hasStartupAttempt(startupID) {
				// An older request must not roll back a replacement's shared media
				// lease, even if its cancelled worker returned a generic error.
				err = errHLSAccountingSuperseded
			}
			if err != nil {
				if !handleAccounting(err, "hls_media_manifest") {
					s.failHLSMediaPolicy(work, session)
					s.logPlaybackFailure(work, "hls_media_manifest", err)
					s.hlsError(w, r, err)
				}
				return
			}
			if !s.revalidateGeneratedHLS(work, w, r, session) {
				s.failHLSMediaPolicy(work, session)
				return
			}
			policyDelivered = true
			writeGeneratedHLSManifest(w, r, body)
			return
		}
		handle, err := s.hls.generatedArtifact(work, session, input, name, producerID)
		if err != nil {
			s.failHLSMediaPolicy(work, session)
			s.hlsError(w, r, err)
			return
		}
		defer handle.Close()
		if !s.revalidateGeneratedHLS(work, w, r, session) {
			s.failHLSMediaPolicy(work, session)
			return
		}
		info, err := handle.Stat()
		if err != nil {
			s.failHLSMediaPolicy(work, session)
			s.hlsError(w, r, err)
			return
		}
		contentType := "video/mp2t"
		if strings.HasSuffix(name, ".mp4") || strings.HasSuffix(name, ".m4s") {
			contentType = "video/mp4"
		}
		if strings.HasSuffix(name, ".aac") {
			contentType = "audio/aac"
		}
		if strings.HasSuffix(name, ".mp3") {
			contentType = "audio/mpeg"
		}
		if audioOnly && contentType == "video/mp4" {
			contentType = "audio/mp4"
		}
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Cache-Control", "private, no-transform")
		interrupt := context.AfterFunc(work, func() { _ = handle.Close() })
		defer interrupt()
		writer, err := newIdleResponseWriter(w, work, mediaWriteIdle)
		if err != nil {
			panic(http.ErrAbortHandler)
		}
		defer writer.finish()
		http.ServeContent(writer, r.WithContext(work), name, info.ModTime(), handle)
		if work.Err() != nil {
			panic(http.ErrAbortHandler)
		}
		policyDelivered = writer.err == nil && (writer.status == http.StatusOK || writer.status == http.StatusPartialContent)
	}
}

func writeGeneratedHLSManifest(w http.ResponseWriter, r *http.Request, body []byte) {
	w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(body)
	}
}

func (s *Server) revalidateGeneratedHLS(ctx context.Context, w http.ResponseWriter, r *http.Request, session *hlsSession) bool {
	principal := r.Context().Value(principalKey).(identity.Principal)
	file, _, err := s.authorizeHLS(ctx, principal, session.key.scope, session.key.stamp, session.key.plan)
	if err != nil {
		if permanentHLSError(err) {
			s.retireHLSAuthorizationFailure(ctx, session)
		}
		if strings.HasSuffix(r.PathValue("Artifact"), ".m3u8") {
			s.logPlaybackFailure(ctx, "hls_source", err)
		}
		s.hlsError(w, r, err)
		return false
	}
	_ = file.Close()
	if id := hlsStartupID(ctx); id != "" && !session.hasStartupAttempt(id) {
		s.hlsError(w, r, library.ErrNotFound)
		return false
	}
	return true
}
