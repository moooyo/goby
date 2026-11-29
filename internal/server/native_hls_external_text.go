package server

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"

	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/library"
	"github.com/moooyo/goby/internal/playback"
	"github.com/moooyo/goby/internal/subtitle"
)

type nativeHLSExternalTextTrackDTO struct {
	StreamIndex int    `json:"StreamIndex"`
	DeliveryURL string `json:"DeliveryUrl"`
}

type nativeHLSExternalTextViewDTO struct {
	SelectedStreamIndex int                             `json:"SelectedStreamIndex"`
	Tracks              []nativeHLSExternalTextTrackDTO `json:"Tracks"`
}

func nativeHLSExternalTextDTO(session *hlsSession, view playback.NativeHLSExternalText, token string) nativeHLSExternalTextViewDTO {
	scope := session.key.scope
	dto := nativeHLSExternalTextViewDTO{SelectedStreamIndex: view.SelectedStreamIndex}
	query := url.Values{"GobyHlsId": {session.id}, "PlaySessionId": {scope.PlaySessionID}, "DeviceId": {scope.DeviceID}, "api_key": {token}}.Encode()
	for _, index := range view.TrackIndexes() {
		if !session.allowsNativeExternalText(index) {
			continue
		}
		path := "/Videos/" + url.PathEscape(scope.ItemID) + "/" + url.PathEscape(scope.SourceID) +
			"/Subtitles/" + strconv.Itoa(index) + "/0/Stream.vtt"
		dto.Tracks = append(dto.Tracks, nativeHLSExternalTextTrackDTO{StreamIndex: index, DeliveryURL: path + "?" + query})
	}
	return dto
}

func (session *hlsSession) allowsNativeExternalText(index int) bool {
	return index >= 0 && index <= 4095 && slices.Contains(session.key.nativeExternalTextTracks[:], uint16(index+1))
}

func (s *Server) nativeExternalTextSession(r *http.Request, principal identity.Principal, values map[string]string, index int, options subtitle.Options) (*hlsSession, error) {
	// The issued URLs carry one whole-source WebVTT document, not a mutable
	// HLS presentation view or a request to choose a different time window.
	if r.PathValue("StartPositionTicks") != "0" || r.PathValue("SubtitleFileName") != "Stream.vtt" ||
		options.StartTicks != 0 || options.EndTicks != nil || options.OffsetTicks != 0 || options.CopyTimestamps {
		return nil, library.ErrInvalidInput
	}
	for _, key := range []string{"startpositionticks", "endpositionticks", "subtitleoffsetticks", "copytimestamps", "gobysubtitletag"} {
		if _, supplied := values[key]; supplied {
			return nil, library.ErrInvalidInput
		}
	}
	if s.hls == nil || values["gobyhlsid"] == "" || len(values["gobyhlsid"]) != 32 || principal.IsApplicationKey() {
		return nil, library.ErrNotFound
	}
	session, err := s.hls.find(values["gobyhlsid"], principal, r.PathValue("Id"))
	if err != nil {
		return nil, library.ErrNotFound
	}
	scope := session.key.scope
	if r.PathValue("MediaSourceId") != scope.SourceID || values["playsessionid"] != scope.PlaySessionID ||
		values["deviceid"] != scope.DeviceID || !session.allowsNativeExternalText(index) {
		return nil, library.ErrNotFound
	}
	return session, nil
}

// Check the live playback/source binding without admitting an A/V delivery or
// retaining a source descriptor during subtitle preparation. In particular a
// subtitle-only error must not run the HLS producer retirement path.
func (s *Server) verifyNativeExternalText(ctx context.Context, principal identity.Principal, session *hlsSession, index int) error {
	if session.ctx.Err() != nil {
		return library.ErrNotFound
	}
	scope := session.key.scope
	file, current, err := s.library.AuthorizePlaybackMediaForChecked(ctx, principal, scope.PlaySessionID, scope.ItemID, scope.SourceID, false,
		func(current library.PlaybackMediaAuthorization) error {
			return s.validateHLSPlaybackAuthorization(current, scope, session.key.plan, false)
		})
	if err != nil {
		return err
	}
	stream, found := embeddedSubtitleStream(current.Source, index)
	if current.Source.ETag != session.key.stamp || !found || stream.CodecType != "subtitle" ||
		!stream.IsTextSubtitleStream || session.ctx.Err() != nil {
		return errors.Join(library.ErrNotFound, file.Close())
	}
	return file.Close()
}

func (s *Server) nativeExternalTextError(w http.ResponseWriter, r *http.Request, session *hlsSession, err error) {
	if session.ctx.Err() != nil || errors.Is(err, library.ErrSourceChanged) {
		err = library.ErrNotFound
	}
	s.playbackError(w, r, err)
}
