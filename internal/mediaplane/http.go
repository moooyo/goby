package mediaplane

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/ticket"
)

// Handler returns a stdlib net/http ServeMux exposing all /media/v1/ delivery
// routes behind stateless HMAC capability ticket verification.
func (s *Service) Handler() http.Handler {
	mux := http.NewServeMux()

	// Tier 0: Direct Play & Authorized Original File Download
	mux.HandleFunc("GET /media/v1/assets/{assetId}/direct", s.handleDirect)
	mux.HandleFunc("GET /media/v1/assets/{assetId}/download", s.handleDownload)

	// Tier 1: Pure-Go CMAF Remux
	mux.HandleFunc("GET /media/v1/assets/{assetId}/remux/master.m3u8", s.handleRemuxMaster)
	mux.HandleFunc("GET /media/v1/assets/{assetId}/remux/{track}/main.m3u8", s.handleRemuxPlaylist)
	mux.HandleFunc("GET /media/v1/assets/{assetId}/remux/{track}/init.mp4", s.handleRemuxInit)
	mux.HandleFunc("GET /media/v1/assets/{assetId}/remux/{track}/seg/{segment}", s.handleRemuxSegment)

	// Tier 1: Pure-Go Zero-Transcode MPEG-TS Remux (legacy TV HLS v3)
	mux.HandleFunc("GET /media/v1/assets/{assetId}/remux-ts/master.m3u8", s.handleRemuxTSMaster)
	mux.HandleFunc("GET /media/v1/assets/{assetId}/remux-ts/{track}/main.m3u8", s.handleRemuxTSPlaylist)
	mux.HandleFunc("GET /media/v1/assets/{assetId}/remux-ts/{track}/seg/{segment}", s.handleRemuxTSSegment)

	// Tier 2: Demuxed Hybrid (Pure-Go video + Audio-only transcode)
	mux.HandleFunc("GET /media/v1/assets/{assetId}/hybrid/{profile}/master.m3u8", s.handleHybridMaster)
	mux.HandleFunc("GET /media/v1/assets/{assetId}/hybrid/{profile}/audio/{track}/main.m3u8", s.handleHybridAudioPlaylist)
	mux.HandleFunc("GET /media/v1/assets/{assetId}/hybrid/{profile}/audio/{track}/init.mp4", s.handleHybridAudioInit)
	mux.HandleFunc("GET /media/v1/assets/{assetId}/hybrid/{profile}/audio/{track}/seg/{segment}", s.handleHybridAudioSegment)

	// Tier 2: Demuxed Hybrid MPEG-TS (Pure-Go video + transcoded audio muxed to TS for legacy TVs)
	mux.HandleFunc("GET /media/v1/assets/{assetId}/hybrid-ts/{profile}/master.m3u8", s.handleHybridTSMaster)
	mux.HandleFunc("GET /media/v1/assets/{assetId}/hybrid-ts/{profile}/{track}/main.m3u8", s.handleHybridTSPlaylist)
	mux.HandleFunc("GET /media/v1/assets/{assetId}/hybrid-ts/{profile}/{track}/seg/{segment}", s.handleHybridTSSegment)

	// Tier 3: Windowed Deterministic Transcode (decoupled video-only track + audio/subtitle groups)
	mux.HandleFunc("GET /media/v1/assets/{assetId}/transcode/{profile}/master.m3u8", s.handleTranscodeMaster)
	mux.HandleFunc("GET /media/v1/assets/{assetId}/transcode/{profile}/main.m3u8", s.handleTranscodePlaylist)
	mux.HandleFunc("GET /media/v1/assets/{assetId}/transcode/{profile}/init.mp4", s.handleTranscodeInit)
	mux.HandleFunc("GET /media/v1/assets/{assetId}/transcode/{profile}/seg/{segment}", s.handleTranscodeSegment)
	mux.HandleFunc("GET /media/v1/assets/{assetId}/transcode/{profile}/video/main.m3u8", s.handleTranscodePlaylist)
	mux.HandleFunc("GET /media/v1/assets/{assetId}/transcode/{profile}/video/init.mp4", s.handleTranscodeInit)
	mux.HandleFunc("GET /media/v1/assets/{assetId}/transcode/{profile}/video/seg/{segment}", s.handleTranscodeSegment)

	// Tier 3: Windowed Deterministic Transcode MPEG-TS (shared CMAF segcache muxed to TS for legacy TVs)
	mux.HandleFunc("GET /media/v1/assets/{assetId}/transcode-ts/{profile}/master.m3u8", s.handleTranscodeTSMaster)
	mux.HandleFunc("GET /media/v1/assets/{assetId}/transcode-ts/{profile}/{track}/main.m3u8", s.handleTranscodeTSPlaylist)
	mux.HandleFunc("GET /media/v1/assets/{assetId}/transcode-ts/{profile}/{track}/seg/{segment}", s.handleTranscodeTSSegment)

	// WebVTT HLS subtitle playlists, subsetted ASS fonts & chunked PGS streaming
	mux.HandleFunc("GET /media/v1/assets/{assetId}/sub/{track}/main.m3u8", s.handleSubtitlePlaylist)
	mux.HandleFunc("GET /media/v1/assets/{assetId}/sub/{track}/sub.vtt", s.handleSubtitleVTT)
	mux.HandleFunc("GET /media/v1/assets/{assetId}/sub/{track}/fonts/{blobKey}", s.handleSubtitleFont)
	mux.HandleFunc("GET /media/v1/assets/{assetId}/sub/{track}/pgs/manifest.json", s.handlePGSManifest)
	mux.HandleFunc("GET /media/v1/assets/{assetId}/sub/{track}/pgs/{window}", s.handlePGSWindow)

	// Trickplay BIF scrub thumbnails (authenticated via asset capability ticket)
	mux.HandleFunc("GET /media/v1/assets/{assetId}/trickplay.bif", s.handleTrickplayBIF)

	// Content-addressed immutable Blobs & quantized resized Images (per-object scoped b1 tickets)
	mux.HandleFunc("GET /media/v1/blobs/{blobKey}", s.handleBlob)
	mux.HandleFunc("GET /media/v1/images/{blobKey}", s.handleImage)

	return mux
}

func (s *Service) authorizeAssetRequest(r *http.Request) (ticket.Claims, int64, error) {
	claims, err := s.AuthorizeRequest(r)
	if err != nil {
		return ticket.Claims{}, 0, err
	}
	assetID, err := parseAssetID(r.PathValue("assetId"))
	if err != nil {
		return ticket.Claims{}, 0, err
	}
	if claims.AssetID != assetID {
		return ticket.Claims{}, 0, ErrForbidden
	}
	if claims.MediaRevision > 0 && s.assets != nil {
		if meta, rErr := s.resolveAssetMeta(r.Context(), assetID); rErr == nil {
			if revErr := validateTicketAssetRevision(claims, meta); revErr != nil {
				return ticket.Claims{}, 0, revErr
			}
		}
	}
	return claims, assetID, nil
}

func (s *Service) handleDirect(w http.ResponseWriter, r *http.Request) {
	claims, assetID, err := s.authorizeAssetRequest(r)
	if err != nil {
		writeError(w, err)
		return
	}
	if !claims.AllowDirect {
		writeError(w, ErrForbidden)
		return
	}
	if err := s.ServeDirect(r.Context(), w, r, assetID); err != nil {
		writeError(w, err)
	}
}

func (s *Service) handleDownload(w http.ResponseWriter, r *http.Request) {
	claims, assetID, err := s.authorizeAssetRequest(r)
	if err != nil {
		writeError(w, err)
		return
	}
	if !claims.AllowDownload {
		writeError(w, ErrForbidden)
		return
	}
	if err := s.ServeDownload(r.Context(), w, r, assetID); err != nil {
		writeError(w, err)
	}
}

func (s *Service) handleRemuxMaster(w http.ResponseWriter, r *http.Request) {
	claims, assetID, err := s.authorizeAssetRequest(r)
	if err != nil {
		writeError(w, err)
		return
	}
	if err := s.ServeRemuxMaster(withRequestClaims(r.Context(), claims), w, r, assetID, r.URL.RawQuery); err != nil {
		writeError(w, err)
	}
}

func (s *Service) handleRemuxPlaylist(w http.ResponseWriter, r *http.Request) {
	claims, assetID, err := s.authorizeAssetRequest(r)
	if err != nil {
		writeError(w, err)
		return
	}
	track := r.PathValue("track")
	if err := s.ServeRemuxPlaylist(withRequestClaims(r.Context(), claims), w, r, assetID, track, r.URL.RawQuery); err != nil {
		writeError(w, err)
	}
}

func (s *Service) handleRemuxInit(w http.ResponseWriter, r *http.Request) {
	claims, assetID, err := s.authorizeAssetRequest(r)
	if err != nil {
		writeError(w, err)
		return
	}
	track := r.PathValue("track")
	if err := s.ServeRemuxInit(withRequestClaims(r.Context(), claims), w, r, assetID, track); err != nil {
		writeError(w, err)
	}
}

func (s *Service) handleRemuxSegment(w http.ResponseWriter, r *http.Request) {
	claims, assetID, err := s.authorizeAssetRequest(r)
	if err != nil {
		writeError(w, err)
		return
	}
	track := r.PathValue("track")
	if strings.HasPrefix(track, "raw-audio-") {
		segIdx, pErr := parseGBRASegmentIndex(r.PathValue("segment"))
		if pErr != nil {
			writeError(w, pErr)
			return
		}
		if err := s.ServeRemuxRawAudioSegment(withRequestClaims(r.Context(), claims), w, r, assetID, track, segIdx); err != nil {
			writeError(w, err)
		}
		return
	}
	segIdx, err := parseM4SSegmentIndex(r.PathValue("segment"))
	if err != nil {
		writeError(w, err)
		return
	}
	if err := s.ServeRemuxSegment(withRequestClaims(r.Context(), claims), w, r, assetID, track, segIdx); err != nil {
		writeError(w, err)
	}
}

func (s *Service) handleRemuxTSMaster(w http.ResponseWriter, r *http.Request) {
	claims, assetID, err := s.authorizeAssetRequest(r)
	if err != nil {
		writeError(w, err)
		return
	}
	if err := s.ServeRemuxTSMaster(withRequestClaims(r.Context(), claims), w, r, assetID, r.URL.RawQuery); err != nil {
		writeError(w, err)
	}
}

func (s *Service) handleRemuxTSPlaylist(w http.ResponseWriter, r *http.Request) {
	claims, assetID, err := s.authorizeAssetRequest(r)
	if err != nil {
		writeError(w, err)
		return
	}
	track := r.PathValue("track")
	if err := s.ServeRemuxTSPlaylist(withRequestClaims(r.Context(), claims), w, r, assetID, track, r.URL.RawQuery); err != nil {
		writeError(w, err)
	}
}

func (s *Service) handleRemuxTSSegment(w http.ResponseWriter, r *http.Request) {
	claims, assetID, err := s.authorizeAssetRequest(r)
	if err != nil {
		writeError(w, err)
		return
	}
	track := r.PathValue("track")
	segIdx, err := ParseTSSegmentIndex(r.PathValue("segment"))
	if err != nil {
		writeError(w, err)
		return
	}
	if err := s.ServeRemuxTSSegment(withRequestClaims(r.Context(), claims), w, r, assetID, track, segIdx); err != nil {
		writeError(w, err)
	}
}

func (s *Service) handleHybridMaster(w http.ResponseWriter, r *http.Request) {
	claims, assetID, err := s.authorizeAssetRequest(r)
	if err != nil {
		writeError(w, err)
		return
	}
	profile := r.PathValue("profile")
	if err := s.authorizeTranscodeProfile(claims, profile); err != nil {
		writeError(w, err)
		return
	}
	if err := s.ServeHybridMaster(withRequestClaims(r.Context(), claims), w, r, assetID, profile, r.URL.RawQuery); err != nil {
		writeError(w, err)
	}
}

func (s *Service) handleHybridAudioPlaylist(w http.ResponseWriter, r *http.Request) {
	claims, assetID, err := s.authorizeAssetRequest(r)
	if err != nil {
		writeError(w, err)
		return
	}
	profile := r.PathValue("profile")
	if err := s.authorizeTranscodeProfile(claims, profile); err != nil {
		writeError(w, err)
		return
	}
	track := r.PathValue("track")
	if err := s.ServeHybridAudioPlaylist(withRequestClaims(r.Context(), claims), w, r, assetID, profile, track, r.URL.RawQuery); err != nil {
		writeError(w, err)
	}
}

func (s *Service) handleHybridAudioInit(w http.ResponseWriter, r *http.Request) {
	claims, assetID, err := s.authorizeAssetRequest(r)
	if err != nil {
		writeError(w, err)
		return
	}
	profile := r.PathValue("profile")
	track := r.PathValue("track")
	if err := s.ServeHybridAudioSegment(withRequestClaims(r.Context(), claims), w, r, claims, assetID, profile, track, -1); err != nil {
		writeError(w, err)
	}
}

func (s *Service) handleHybridAudioSegment(w http.ResponseWriter, r *http.Request) {
	claims, assetID, err := s.authorizeAssetRequest(r)
	if err != nil {
		writeError(w, err)
		return
	}
	profile := r.PathValue("profile")
	track := r.PathValue("track")
	segIdx, err := parseM4SSegmentIndex(r.PathValue("segment"))
	if err != nil {
		writeError(w, err)
		return
	}
	if err := s.ServeHybridAudioSegment(withRequestClaims(r.Context(), claims), w, r, claims, assetID, profile, track, segIdx); err != nil {
		writeError(w, err)
	}
}

func (s *Service) handleTranscodeMaster(w http.ResponseWriter, r *http.Request) {
	claims, assetID, err := s.authorizeAssetRequest(r)
	if err != nil {
		writeError(w, err)
		return
	}
	profile := r.PathValue("profile")
	if err := s.authorizeTranscodeProfile(claims, profile); err != nil {
		writeError(w, err)
		return
	}
	if err := s.ServeTranscodeMaster(withRequestClaims(r.Context(), claims), w, r, assetID, profile, r.URL.RawQuery); err != nil {
		writeError(w, err)
	}
}

func (s *Service) handleTranscodePlaylist(w http.ResponseWriter, r *http.Request) {
	claims, assetID, err := s.authorizeAssetRequest(r)
	if err != nil {
		writeError(w, err)
		return
	}
	profile := r.PathValue("profile")
	if err := s.authorizeTranscodeProfile(claims, profile); err != nil {
		writeError(w, err)
		return
	}
	if err := s.ServeTranscodePlaylist(withRequestClaims(r.Context(), claims), w, r, assetID, profile, r.URL.RawQuery); err != nil {
		writeError(w, err)
	}
}

func (s *Service) handleTranscodeInit(w http.ResponseWriter, r *http.Request) {
	claims, assetID, err := s.authorizeAssetRequest(r)
	if err != nil {
		writeError(w, err)
		return
	}
	profile := r.PathValue("profile")
	if err := s.ServeTranscodeSegment(withRequestClaims(r.Context(), claims), w, r, claims, assetID, profile, -1); err != nil {
		writeError(w, err)
	}
}

func (s *Service) handleTranscodeSegment(w http.ResponseWriter, r *http.Request) {
	claims, assetID, err := s.authorizeAssetRequest(r)
	if err != nil {
		writeError(w, err)
		return
	}
	profile := r.PathValue("profile")
	segment := r.PathValue("segment")
	segIdx, err := parseM4SSegmentIndex(segment)
	if err != nil {
		writeError(w, err)
		return
	}
	if err := s.ServeTranscodeSegment(withRequestClaims(r.Context(), claims), w, r, claims, assetID, profile, segIdx); err != nil {
		writeError(w, err)
	}
}

func (s *Service) handleHybridTSMaster(w http.ResponseWriter, r *http.Request) {
	claims, assetID, err := s.authorizeAssetRequest(r)
	if err != nil {
		writeError(w, err)
		return
	}
	profile := r.PathValue("profile")
	if err := s.authorizeTranscodeProfile(claims, profile); err != nil {
		writeError(w, err)
		return
	}
	if err := s.ServeHybridTSMaster(withRequestClaims(r.Context(), claims), w, r, assetID, profile, r.URL.RawQuery); err != nil {
		writeError(w, err)
	}
}

func (s *Service) handleHybridTSPlaylist(w http.ResponseWriter, r *http.Request) {
	claims, assetID, err := s.authorizeAssetRequest(r)
	if err != nil {
		writeError(w, err)
		return
	}
	profile := r.PathValue("profile")
	if err := s.authorizeTranscodeProfile(claims, profile); err != nil {
		writeError(w, err)
		return
	}
	track := r.PathValue("track")
	if err := s.ServeHybridTSPlaylist(withRequestClaims(r.Context(), claims), w, r, assetID, profile, track, r.URL.RawQuery); err != nil {
		writeError(w, err)
	}
}

func (s *Service) handleHybridTSSegment(w http.ResponseWriter, r *http.Request) {
	claims, assetID, err := s.authorizeAssetRequest(r)
	if err != nil {
		writeError(w, err)
		return
	}
	profile := r.PathValue("profile")
	track := r.PathValue("track")
	segIdx, err := ParseTSSegmentIndex(r.PathValue("segment"))
	if err != nil {
		writeError(w, err)
		return
	}
	if err := s.ServeHybridTSSegment(withRequestClaims(r.Context(), claims), w, r, claims, assetID, profile, track, segIdx); err != nil {
		writeError(w, err)
	}
}

func (s *Service) handleTranscodeTSMaster(w http.ResponseWriter, r *http.Request) {
	claims, assetID, err := s.authorizeAssetRequest(r)
	if err != nil {
		writeError(w, err)
		return
	}
	profile := r.PathValue("profile")
	if err := s.authorizeTranscodeProfile(claims, profile); err != nil {
		writeError(w, err)
		return
	}
	if err := s.ServeTranscodeTSMaster(withRequestClaims(r.Context(), claims), w, r, assetID, profile, r.URL.RawQuery); err != nil {
		writeError(w, err)
	}
}

func (s *Service) handleTranscodeTSPlaylist(w http.ResponseWriter, r *http.Request) {
	claims, assetID, err := s.authorizeAssetRequest(r)
	if err != nil {
		writeError(w, err)
		return
	}
	profile := r.PathValue("profile")
	if err := s.authorizeTranscodeProfile(claims, profile); err != nil {
		writeError(w, err)
		return
	}
	track := r.PathValue("track")
	if err := s.ServeTranscodeTSPlaylist(withRequestClaims(r.Context(), claims), w, r, assetID, profile, track, r.URL.RawQuery); err != nil {
		writeError(w, err)
	}
}

func (s *Service) handleTranscodeTSSegment(w http.ResponseWriter, r *http.Request) {
	claims, assetID, err := s.authorizeAssetRequest(r)
	if err != nil {
		writeError(w, err)
		return
	}
	profile := r.PathValue("profile")
	track := r.PathValue("track")
	segIdx, err := ParseTSSegmentIndex(r.PathValue("segment"))
	if err != nil {
		writeError(w, err)
		return
	}
	if err := s.ServeTranscodeTSSegment(withRequestClaims(r.Context(), claims), w, r, claims, assetID, profile, track, segIdx); err != nil {
		writeError(w, err)
	}
}

func (s *Service) handleSubtitlePlaylist(w http.ResponseWriter, r *http.Request) {
	claims, assetID, err := s.authorizeAssetRequest(r)
	if err != nil {
		writeError(w, err)
		return
	}
	track := r.PathValue("track")
	if err := s.ServeSubtitlePlaylist(withRequestClaims(r.Context(), claims), w, r, assetID, track, r.URL.RawQuery); err != nil {
		writeError(w, err)
	}
}

func (s *Service) handleSubtitleVTT(w http.ResponseWriter, r *http.Request) {
	claims, assetID, err := s.authorizeAssetRequest(r)
	if err != nil {
		writeError(w, err)
		return
	}
	track := r.PathValue("track")
	if err := s.ServeSubtitleVTT(withRequestClaims(r.Context(), claims), w, r, assetID, track); err != nil {
		writeError(w, err)
	}
}

func (s *Service) handleTrickplayBIF(w http.ResponseWriter, r *http.Request) {
	_, assetID, err := s.authorizeAssetRequest(r)
	if err != nil {
		writeError(w, err)
		return
	}
	if err := s.ServeTrickplayBIF(r.Context(), w, r, assetID); err != nil {
		writeError(w, err)
	}
}

func (s *Service) handleSubtitleFont(w http.ResponseWriter, r *http.Request) {
	_, assetID, err := s.authorizeAssetRequest(r)
	if err != nil {
		writeError(w, err)
		return
	}
	var faceIndex uint32
	if rawFace := strings.TrimSpace(r.URL.Query().Get("face")); rawFace != "" {
		v, pErr := strconv.ParseUint(rawFace, 10, 32)
		if pErr != nil || v >= maxFontSubsetFaceIndex {
			writeError(w, ErrInvalidRequest)
			return
		}
		faceIndex = uint32(v)
	}
	if err := s.ServeSubtitleFont(
		r.Context(),
		w,
		r,
		assetID,
		r.PathValue("track"),
		r.PathValue("blobKey"),
		faceIndex,
	); err != nil {
		writeError(w, err)
	}
}

func (s *Service) handlePGSManifest(w http.ResponseWriter, r *http.Request) {
	_, assetID, err := s.authorizeAssetRequest(r)
	if err != nil {
		writeError(w, err)
		return
	}
	if err := s.ServePGSManifest(r.Context(), w, r, assetID, r.PathValue("track")); err != nil {
		writeError(w, err)
	}
}

func (s *Service) handlePGSWindow(w http.ResponseWriter, r *http.Request) {
	_, assetID, err := s.authorizeAssetRequest(r)
	if err != nil {
		writeError(w, err)
		return
	}
	if err := s.ServePGSWindow(r.Context(), w, r, assetID, r.PathValue("track"), r.PathValue("window")); err != nil {
		writeError(w, err)
	}
}

func (s *Service) handleBlob(w http.ResponseWriter, r *http.Request) {
	blobKey := r.PathValue("blobKey")
	if _, err := s.AuthorizeBlobRequestScoped(r, blobKey, ticket.BlobScopeRaw); err != nil {
		writeError(w, err)
		return
	}
	if err := s.ServeBlob(r.Context(), w, r, blobKey); err != nil {
		writeError(w, err)
	}
}

func (s *Service) handleImage(w http.ResponseWriter, r *http.Request) {
	blobKey := r.PathValue("blobKey")
	req := parseImageQueryRequest(r, blobKey)
	qW := QuantizeImageDimension(req.MaxWidth)
	qH := QuantizeImageDimension(req.MaxHeight)
	qQ := 0
	if qW > 0 || qH > 0 {
		qQ = QuantizeImageQuality(req.Quality)
	}
	expectedScope := ticket.ImageBlobScope(qW, qH, qQ, req.Format)
	if _, err := s.AuthorizeBlobRequestScoped(r, blobKey, expectedScope); err != nil {
		writeError(w, err)
		return
	}
	if err := s.ServeImage(r.Context(), w, r, req); err != nil {
		writeError(w, err)
	}
}

func parseAssetID(raw string) (int64, error) {
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		return 0, ErrInvalidRequest
	}
	return id, nil
}

func parseM4SSegmentIndex(segment string) (int, error) {
	return parseSuffixedSegmentIndex(segment, ".m4s")
}

func parseGBRASegmentIndex(segment string) (int, error) {
	return parseSuffixedSegmentIndex(segment, ".gbra")
}

func parseSuffixedSegmentIndex(segment, suffix string) (int, error) {
	if segment == "at"+suffix {
		return seekByTimeSegmentIndex, nil
	}
	raw, ok := strings.CutSuffix(segment, suffix)
	if !ok || raw == "" {
		return -1, ErrInvalidSegment
	}
	idx, err := strconv.Atoi(raw)
	if err != nil || idx < 0 {
		return -1, ErrInvalidSegment
	}
	return idx, nil
}

func writeError(w http.ResponseWriter, err error) {
	if err == nil || errors.Is(err, context.Canceled) {
		return
	}
	var raErr retryAfterError
	var peErr poolExhaustedError
	var preemptErr requestPreemptedError
	var idleErr streamIdleError
	var workerErr workerUnavailableError
	switch {
	case errors.Is(err, ErrPoolExhausted),
		(errors.As(err, &peErr) && peErr.PoolExhausted()),
		(errors.As(err, &raErr) && raErr.RetryAfterSeconds() > 0):
		retrySec := defaultRetryAfterSeconds
		if errors.As(err, &raErr) && raErr.RetryAfterSeconds() > 0 {
			retrySec = raErr.RetryAfterSeconds()
		}
		w.Header().Set("Retry-After", strconv.Itoa(retrySec))
		http.Error(w, "service busy", http.StatusServiceUnavailable)
	case errors.Is(err, ErrNoTranscoder),
		errors.Is(err, ErrWorkerUnavailable),
		(errors.As(err, &workerErr) && workerErr.WorkerUnavailable()):
		w.Header().Set("Retry-After", strconv.Itoa(defaultRetryAfterSeconds))
		http.Error(w, "transcoder unavailable", http.StatusServiceUnavailable)
	case errors.Is(err, ErrRequestPreempted),
		(errors.As(err, &preemptErr) && preemptErr.RequestPreempted()):
		http.Error(w, "request preempted", http.StatusConflict)
	case errors.Is(err, ErrStreamIdle),
		(errors.As(err, &idleErr) && idleErr.StreamIdle()):
		http.Error(w, "stream idle timeout", http.StatusGatewayTimeout)
	case errors.Is(err, ErrUnauthorized), errors.Is(err, ErrTicketRevoked):
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	case errors.Is(err, ErrForbidden):
		http.Error(w, "forbidden", http.StatusForbidden)
	case errors.Is(err, ErrAssetNotFound), errors.Is(err, ErrBlobNotFound),
		errors.Is(err, ErrTrackNotFound), errors.Is(err, ErrInvalidSegment):
		http.Error(w, "not found", http.StatusNotFound)
	case errors.Is(err, ErrInvalidRequest):
		http.Error(w, "bad request", http.StatusBadRequest)
	case errors.Is(err, cmaf.ErrUnsupported):
		http.Error(w, "unsupported media container", http.StatusUnprocessableEntity)
	default:
		http.Error(w, "internal server error", http.StatusInternalServerError)
	}
}
