package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/library"
	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/subtitle"
	"github.com/moooyo/goby/internal/subtitlecache"
)

const subtitlePreparingHeader = "X-Goby-Subtitle-Preparing"

func (s *Server) registerSubtitleRoutes(mux *http.ServeMux) {
	for _, resource := range []string{"Videos", "Items"} {
		base := "/emby/" + resource + "/{Id}/{MediaSourceId}/Subtitles/{Index}/"
		mux.HandleFunc("GET "+base+"{SubtitleFileName}", s.requireEmbyOrMediaTicket(s.subtitleStream))
		mux.HandleFunc("GET "+base+"{StartPositionTicks}/{SubtitleFileName}", s.requireEmbyOrMediaTicket(s.subtitleStream))
		mux.HandleFunc("GET /emby/"+resource+"/{Id}/{MediaSourceId}/Attachments/{Index}/Stream", s.requireEmbyOrMediaTicket(s.subtitleAttachment))
		management := "/emby/" + resource + "/{Id}/Subtitles/{Index}"
		mux.HandleFunc("DELETE "+management, s.requireEmby(s.deleteSubtitle))
		mux.HandleFunc("POST "+management+"/Delete", s.requireEmby(s.deleteSubtitle))
	}
}

func readSubtitleOptionsWithValues(r *http.Request) (int, subtitle.Options, map[string]string, error) {
	options := subtitle.Options{PreserveSource: true}
	name := strings.ToLower(r.PathValue("SubtitleFileName"))
	if !strings.HasPrefix(name, "stream.") {
		return 0, options, nil, subtitle.ErrUnsupportedFormat
	}
	format, err := subtitle.NormalizeFormat(strings.TrimPrefix(name, "stream."))
	if err != nil {
		return 0, options, nil, subtitle.ErrUnsupportedFormat
	}
	options.Format = format
	index, err := strconv.ParseInt(r.PathValue("Index"), 10, 32)
	if err != nil || index < 0 {
		return 0, options, nil, subtitle.ErrInvalidRange
	}
	values, err := streamValues(r)
	if err != nil {
		return 0, options, nil, subtitle.ErrInvalidRange
	}
	parseTicks := func(raw string) (int64, error) {
		ticks, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || ticks < 0 {
			return 0, subtitle.ErrInvalidRange
		}
		return ticks, nil
	}
	pathStart := r.PathValue("StartPositionTicks")
	if pathStart != "" {
		options.StartTicks, err = parseTicks(pathStart)
		if err != nil {
			return 0, options, nil, err
		}
	}
	if raw, supplied := values["startpositionticks"]; supplied {
		value, err := parseTicks(raw)
		if err != nil {
			return 0, options, nil, subtitle.ErrInvalidRange
		}
		// The reference applies an explicit query value after the path value.
		options.StartTicks = value
	}
	if raw, supplied := values["endpositionticks"]; supplied {
		value, err := parseTicks(raw)
		if err != nil {
			return 0, options, nil, err
		}
		options.EndTicks = &value
	}
	if raw, supplied := values["copytimestamps"]; supplied {
		value, err := strconv.ParseBool(raw)
		if err != nil {
			return 0, options, nil, subtitle.ErrInvalidRange
		}
		options.CopyTimestamps = value
	}
	if raw, supplied := values["subtitleoffsetticks"]; supplied {
		value, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || value < -subtitle.MaxOffsetTicks || value > subtitle.MaxOffsetTicks {
			return 0, options, nil, subtitle.ErrInvalidRange
		}
		options.OffsetTicks = value
	}
	return int(index), options, values, nil
}

// Every subtitle response (including a cache hit) starts with a fresh source
// open. A bound HLS track keeps the extraction policy captured by its plan.
func (s *Server) readSubtitleContentWithParsedFor(ctx context.Context, principal identity.Principal, itemID, sourceID string, index int, format subtitle.Format, session *hlsSession, startExtraction bool, wait time.Duration, timing *subtitlecache.RequestTiming) (library.SubtitleContent, *subtitle.Document, string, error) {
	if index < 0 || sourceID == "" {
		return library.SubtitleContent{}, nil, "", library.ErrInvalidInput
	}
	if timing != nil {
		timing.Source.Begin()
		defer timing.Source.EndIfOpen()
	}
	subject := librarySubject(principal, principal.User.ID)
	if session == nil {
		content, handled, err := s.library.ReadExternalSubtitleIfPresentFor(ctx, subject, itemID, sourceID, index)
		if handled {
			if err != nil {
				s.logPlaybackFailure(ctx, "subtitle_input", err)
				return library.SubtitleContent{}, nil, "", err
			}
			verifiedDigest := ""
			if content.Info.Owned {
				verifiedDigest = content.Info.Tag
			}
			return content, nil, verifiedDigest, nil
		}
	}
	file, source, err := s.library.RevalidateMediaSourceFor(ctx, subject, itemID, sourceID, false)
	if err != nil {
		s.logPlaybackFailure(ctx, "subtitle_input", err)
		return library.SubtitleContent{}, nil, "", err
	}
	stream, found := embeddedSubtitleStream(source, index)
	if !found {
		if session != nil && session.allowsExternalHLSText(index) {
			return library.SubtitleContent{}, nil, "", errors.Join(library.ErrNotFound, file.Close())
		}
		if err := file.Close(); err != nil {
			return library.SubtitleContent{}, nil, "", err
		}
		content, err := s.library.ReadSubtitleFor(ctx, subject, itemID, sourceID, index)
		if err != nil {
			s.logPlaybackFailure(ctx, "subtitle_input", err)
			return library.SubtitleContent{}, nil, "", err
		}
		verifiedDigest := ""
		if content.Info.Owned {
			verifiedDigest = content.Info.Tag
		}
		return content, nil, verifiedDigest, nil
	}
	if stream.CodecType != "subtitle" {
		_ = file.Close()
		return library.SubtitleContent{}, nil, "", library.ErrNotFound
	}
	if session != nil && (session.ctx.Err() != nil || session.key.stamp != source.ETag) {
		_ = file.Close()
		return library.SubtitleContent{}, nil, "", library.ErrSourceChanged
	}
	if timing != nil {
		timing.Embedded = true
	}
	native := media.SubtitleExtractFormat(stream.Codec)
	if native == "" || session == nil && !s.settingsForContext(ctx).Transcoding.EnableSubtitleExtraction {
		_ = file.Close()
		return library.SubtitleContent{}, nil, "", subtitle.ErrUnsupportedFormat
	}
	// Always extract and cache embedded text tracks in their canonical native
	// representation so one pass serves every sibling track and output format.
	command := s.cfg.FFmpegPath
	toolPath, tool := subtitlecache.ExtractionTool(command)
	var data []byte
	var parsed *subtitle.Document
	var verifiedDigest string
	if tool != nil {
		if err := file.Close(); err != nil {
			return library.SubtitleContent{}, nil, "", err
		}
		version := source.ReadVersion()
		if version == (library.MediaSourceReadVersion{}) {
			return library.SubtitleContent{}, nil, "", library.ErrUnavailable
		}
		requestID, _ := ctx.Value(requestIDKey).(string)
		key := subtitlecache.Key{Item: itemID, Source: sourceID, Version: version, Index: index, Codec: stream.Codec, Format: native, Tool: toolPath}
		work := subtitleExtractionWork{key: key, tool: tool, command: command, actor: subtitleExtractionActor(principal), bound: session != nil, requestID: requestID}
		var load subtitlecache.BundleLoader
		if startExtraction {
			load = func(lifetime context.Context, timing *subtitlecache.ExtractionTiming) (subtitlecache.BundleResult, error) {
				return s.extractBackgroundSubtitleBundle(lifetime, work, timing)
			}
		}
		if timing != nil {
			timing.Source.EndNow()
			timing.Cache.Begin()
		}
		var observation subtitlecache.CacheObservation
		data, parsed, verifiedDigest, observation, err = s.subtitleExtractions.ReadBundleWithParsed(ctx, requestID, key, tool, "", wait, load)
		if timing != nil {
			timing.Cache.EndNow()
			timing.NoteCache(observation, err)
		}
		if err == nil && session == nil {
			// Waiting for shared work cannot borrow the admitting client's
			// authority. Verify the standalone caller again before delivery.
			if timing != nil {
				timing.Revalidate.Begin()
			}
			var current *os.File
			current, _, _, err = s.openSubtitleExtractionSource(ctx, work, false)
			if err == nil {
				err = current.Close()
			}
			if timing != nil {
				timing.Revalidate.EndNow()
			}
		}
	} else if !startExtraction {
		err = errors.Join(subtitlecache.ErrPreparing, file.Close())
	} else {
		if native != "ass" && format != "" {
			native = string(format)
		}
		var inline *subtitlecache.ExtractionTiming
		if timing != nil {
			timing.Source.EndNow()
			inline = &timing.Inline
		}
		data, err = s.extractUncacheableSubtitle(ctx, command, file, source, stream, native, inline)
		timing.NoteCache(subtitlecache.CacheObservation{Lookup: "inline"}, err)
	}
	if err != nil {
		return library.SubtitleContent{}, nil, "", err
	}
	return library.SubtitleContent{Data: data, Info: library.Subtitle{Index: index, Codec: native,
		Language: stream.Language, Title: stream.Title, IsDefault: stream.IsDefault, IsForced: stream.IsForced,
		Size: int64(len(data)), ModifiedAt: source.ModifiedAt}, ModifiedAt: source.ModifiedAt}, parsed, verifiedDigest, nil
}

// Keep aliases with unwitnessed invocation dependencies out of the shared cache.
func (s *Server) extractUncacheableSubtitle(ctx context.Context, command string, file *os.File, source library.MediaFile, stream media.Stream, format string, timing *subtitlecache.ExtractionTiming) (data []byte, resultErr error) {
	stage := "subtitle_input"
	defer func() { s.logPlaybackFailure(ctx, stage, resultErr) }()
	if timing != nil {
		timing.ReadSetup.Begin()
	}
	read, err := s.library.PrepareMediaSourceIO(ctx, source)
	if timing != nil {
		timing.ReadSetup.EndNow()
	}
	defer func() {
		timing.CleanupStarted()
		resultErr = errors.Join(resultErr, closePrimaryMediaSource(file, read))
		timing.CleanupFinished()
	}()
	if err != nil {
		return nil, err
	}
	err = timing.RunRead(ctx, read.Run, func(work context.Context) error {
		stage = "subtitle_extraction"
		var err error
		data, err = media.ExtractSubtitle(work, command, file, stream, format)
		timing.CleanupStarted()
		return err
	})
	return data, err
}

// Negotiation validates sidecars but never waits for embedded subtitle bytes.
// A real subtitle GET schedules the selected track if its cache is cold.
func (s *Server) validatePlaybackExternalSubtitle(ctx context.Context, principal identity.Principal, source library.MediaFile, index int) error {
	if _, embedded := embeddedSubtitleStream(source, index); embedded {
		return nil
	}
	for _, track := range source.Item.BitmapSubtitles {
		if track.Index == index {
			return s.library.WithBitmapSubtitleFor(ctx, librarySubject(principal, principal.User.ID), source.Item.ID, source.SourceID, index, nil)
		}
	}
	_, err := s.library.ReadSubtitleFor(ctx, librarySubject(principal, principal.User.ID), source.Item.ID, source.SourceID, index)
	return err
}

func validLowerSHA256Hex(value string) bool {
	if len(value) != sha256.Size*2 {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func parseBitmapSubtitleRequest(r *http.Request) (int, error) {
	if r.PathValue("Id") == "" || r.PathValue("MediaSourceId") == "" {
		return 0, subtitle.ErrInvalidRange
	}
	index, err := strconv.ParseInt(r.PathValue("Index"), 10, 32)
	if err != nil || index < 0 {
		return 0, subtitle.ErrInvalidRange
	}
	if pathStart := r.PathValue("StartPositionTicks"); pathStart != "" {
		ticks, err := strconv.ParseInt(pathStart, 10, 64)
		if err != nil || ticks != 0 {
			return 0, subtitle.ErrInvalidRange
		}
	}
	values, err := streamValues(r)
	if err != nil {
		return 0, subtitle.ErrInvalidRange
	}
	if raw, supplied := values["startpositionticks"]; supplied {
		ticks, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || ticks != 0 {
			return 0, subtitle.ErrInvalidRange
		}
	}
	for _, disallowed := range []string{"endpositionticks", "subtitleoffsetticks", "copytimestamps", "gobysubtitletag", "gobyhlsid"} {
		if _, supplied := values[disallowed]; supplied {
			return 0, subtitle.ErrInvalidRange
		}
	}
	return int(index), nil
}

func (s *Server) bitmapSubtitleStream(w http.ResponseWriter, r *http.Request) {
	index, err := parseBitmapSubtitleRequest(r)
	if err != nil {
		s.subtitleError(w, r, err)
		return
	}
	select {
	case s.subtitleSlots <- struct{}{}:
		defer func() { <-s.subtitleSlots }()
	default:
		w.Header().Set("Retry-After", "2")
		apiError(w, r, http.StatusTooManyRequests, "subtitle_limit", "The server has reached its active subtitle request limit.")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), media.BackgroundSubtitleExtractionTimeout)
	defer cancel()
	principal := r.Context().Value(principalKey).(identity.Principal)
	subject := librarySubject(principal, principal.User.ID)
	itemID, sourceID := r.PathValue("Id"), r.PathValue("MediaSourceId")

	var data []byte
	var modTime time.Time
	sidecarErr := s.library.WithBitmapSubtitleFor(ctx, subject, itemID, sourceID, index,
		func(work context.Context, info library.BitmapSubtitle, input media.ExternalSubtitleTimelineInput) error {
			if info.Format != "sup" || !strings.EqualFold(info.Codec, "hdmv_pgs_subtitle") || input.Input == nil {
				return subtitle.ErrUnsupportedFormat
			}
			before, err := input.Input.Stat()
			if err != nil || !before.Mode().IsRegular() || before.Size() <= 0 {
				return library.ErrUnavailable
			}
			if before.Size() > media.MaxBitmapSubtitleExtractionBytes {
				return media.ErrOutputLimit
			}
			raw, err := io.ReadAll(io.LimitReader(input.Input, media.MaxBitmapSubtitleExtractionBytes+1))
			if err != nil {
				return err
			}
			if len(raw) == 0 {
				return library.ErrUnavailable
			}
			if len(raw) > media.MaxBitmapSubtitleExtractionBytes {
				return media.ErrOutputLimit
			}
			after, err := input.Input.Stat()
			if err != nil || !os.SameFile(before, after) || before.Size() != after.Size() ||
				!before.ModTime().Equal(after.ModTime()) || media.FileChangeTime(before) != media.FileChangeTime(after) {
				return library.ErrSourceChanged
			}
			data = raw
			modTime = before.ModTime()
			return work.Err()
		})
	if sidecarErr != nil {
		if !errors.Is(sidecarErr, library.ErrNotFound) {
			s.logPlaybackFailure(ctx, "subtitle_input", sidecarErr)
			if errors.Is(sidecarErr, subtitle.ErrUnsupportedFormat) || errors.Is(sidecarErr, subtitle.ErrInvalidRange) ||
				errors.Is(sidecarErr, subtitle.ErrLimitExceeded) || errors.Is(sidecarErr, media.ErrOutputLimit) ||
				errors.Is(sidecarErr, media.ErrSubtitleExtraction) {
				s.subtitleError(w, r, sidecarErr)
			} else {
				s.playbackError(w, r, sidecarErr)
			}
			return
		}
		file, source, err := s.library.RevalidateMediaSourceFor(ctx, subject, itemID, sourceID, false)
		if err != nil {
			s.logPlaybackFailure(ctx, "subtitle_input", err)
			s.playbackError(w, r, err)
			return
		}
		stream, found := embeddedSubtitleStream(source, index)
		if !found || stream.CodecType != "subtitle" {
			_ = file.Close()
			s.playbackError(w, r, library.ErrNotFound)
			return
		}
		if media.BitmapSubtitleExtractFormat(stream.Codec) != "sup" || !s.settingsForContext(ctx).Transcoding.EnableSubtitleExtraction {
			_ = file.Close()
			s.subtitleError(w, r, subtitle.ErrUnsupportedFormat)
			return
		}
		read, err := s.library.PrepareMediaSourceIO(ctx, source)
		if err != nil {
			_ = file.Close()
			s.logPlaybackFailure(ctx, "subtitle_input", err)
			s.playbackError(w, r, err)
			return
		}
		extractErr := read.Run(ctx, func(work context.Context) error {
			var err error
			data, err = media.ExtractBitmapSubtitle(work, s.cfg.FFmpegPath, file, stream, nil)
			return err
		})
		closeErr := closePrimaryMediaSource(file, read)
		if extractErr != nil {
			s.logPlaybackFailure(ctx, "subtitle_extraction", extractErr)
			if errors.Is(extractErr, media.ErrOutputLimit) || errors.Is(extractErr, media.ErrSubtitleExtraction) ||
				errors.Is(extractErr, subtitle.ErrUnsupportedFormat) || errors.Is(extractErr, subtitle.ErrLimitExceeded) {
				s.subtitleError(w, r, extractErr)
			} else {
				s.playbackError(w, r, extractErr)
			}
			return
		}
		if closeErr != nil {
			s.logPlaybackFailure(ctx, "subtitle_input", closeErr)
			s.playbackError(w, r, closeErr)
			return
		}
		modTime = source.ModifiedAt
	}
	if ctx.Err() != nil {
		s.playbackError(w, r, ctx.Err())
		return
	}
	writer, err := newIdleResponseWriter(w, r.Context(), mediaWriteIdle)
	if err != nil {
		panic(http.ErrAbortHandler)
	}
	defer writer.finish()
	digest := sha256.Sum256(data)
	w.Header().Set("ETag", strconv.Quote(hex.EncodeToString(digest[:])))
	w.Header().Set("Content-Type", "application/x-pgs")
	w.Header().Set("Cache-Control", "private, no-cache, no-transform")
	w.Header().Set("Access-Control-Expose-Headers", "Accept-Ranges, Content-Length, Content-Range, ETag, Last-Modified")
	http.ServeContent(writer, r, "subtitle.sup", modTime, bytes.NewReader(data))
}

func (s *Server) subtitleStream(w http.ResponseWriter, r *http.Request) {
	if strings.EqualFold(r.PathValue("SubtitleFileName"), "stream.sup") {
		s.bitmapSubtitleStream(w, r)
		return
	}
	index, options, values, err := readSubtitleOptionsWithValues(r)
	if err != nil {
		s.subtitleError(w, r, err)
		return
	}
	ownedTag, ownedRequested := values["gobysubtitletag"]
	if ownedRequested && !validLowerSHA256Hex(ownedTag) {
		s.subtitleError(w, r, subtitle.ErrInvalidRange)
		return
	}
	select {
	case s.subtitleSlots <- struct{}{}:
		defer func() { <-s.subtitleSlots }()
	default:
		w.Header().Set("Retry-After", "2")
		apiError(w, r, http.StatusTooManyRequests, "subtitle_limit", "The server has reached its active subtitle request limit.")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	principal := r.Context().Value(principalKey).(identity.Principal)
	var timing *subtitlecache.RequestTiming
	if !ownedRequested {
		timing = beginSubtitleRequest(w, r)
	}
	var textSession *hlsSession
	if _, scoped := values["gobyhlsid"]; scoped {
		if timing != nil {
			timing.Precheck.Begin()
		}
		textSession, err = s.externalHLSTextSession(r, principal, values, index, options)
		if err != nil {
			s.playbackError(w, r, err)
			return
		}
		stop := context.AfterFunc(textSession.ctx, cancel)
		defer stop()
		err = s.verifyExternalHLSText(ctx, principal, textSession, index)
		if timing != nil {
			timing.Precheck.EndNow()
		}
		if err != nil {
			s.externalHLSTextError(w, r, textSession, err)
			return
		}
	}
	var content library.SubtitleContent
	var parsed *subtitle.Document
	var verifiedDigest string
	if ownedRequested {
		// A replaced source may introduce an embedded stream at an old external
		// index. An issued owned-track URL must never select that new stream.
		content, err = s.library.ReadSubtitleFor(ctx, librarySubject(principal, principal.User.ID), r.PathValue("Id"), r.PathValue("MediaSourceId"), index)
		if err == nil && (!content.Info.Owned || content.Info.Tag != ownedTag) {
			err = library.ErrNotFound
		} else if err == nil {
			verifiedDigest = content.Info.Tag
		}
	} else {
		content, parsed, verifiedDigest, err = s.readSubtitleContentWithParsedFor(ctx, principal, r.PathValue("Id"), r.PathValue("MediaSourceId"), index, options.Format, textSession, r.Method == http.MethodGet, subtitlecache.FastWait, timing)
	}
	if err != nil {
		if textSession != nil && (textSession.ctx.Err() != nil || errors.Is(err, library.ErrSourceChanged)) {
			s.externalHLSTextError(w, r, textSession, err)
		} else if subtitleExtractionPending(err) || errors.Is(err, subtitle.ErrUnsupportedFormat) || errors.Is(err, media.ErrSubtitleExtraction) || errors.Is(err, subtitle.ErrLimitExceeded) {
			s.subtitleError(w, r, err)
		} else {
			s.playbackError(w, r, err)
		}
		return
	}
	if timing != nil {
		timing.Parse.Begin()
	}
	var document subtitle.Document
	if parsed != nil {
		document = *parsed
	} else {
		document, err = subtitle.Parse(content.Data, subtitle.Format(content.Info.Codec))
	}
	if timing != nil {
		timing.Parse.EndNow()
	}
	if err != nil {
		s.logPlaybackFailure(ctx, "subtitle_render", err)
		s.subtitleError(w, r, err)
		return
	}
	if textSession != nil {
		options.SourceClockWebVTT = true
		options.CopyTimestamps = true
	}
	if timing != nil {
		timing.Render.Begin()
	}
	result, err := subtitle.Render(document, options)
	if timing != nil {
		timing.Render.EndNow()
	}
	if err != nil {
		s.logPlaybackFailure(ctx, "subtitle_render", err)
		s.subtitleError(w, r, err)
		return
	}
	if textSession != nil {
		if timing != nil {
			timing.Revalidate.Begin()
		}
		err := s.verifyExternalHLSText(ctx, principal, textSession, index)
		if timing != nil {
			timing.Revalidate.EndNow()
		}
		if err != nil {
			s.externalHLSTextError(w, r, textSession, err)
			return
		}
	}
	if ctx.Err() != nil {
		s.playbackError(w, r, ctx.Err())
		return
	}
	writer, err := newIdleResponseWriter(w, r.Context(), mediaWriteIdle)
	if err != nil {
		panic(http.ErrAbortHandler)
	}
	defer writer.finish()
	etagDigest := verifiedDigest
	if etagDigest == "" || !bytes.Equal(result.Data, content.Data) {
		digest := sha256.Sum256(result.Data)
		etagDigest = hex.EncodeToString(digest[:])
	}
	w.Header().Set("ETag", strconv.Quote(etagDigest))
	w.Header().Set("Content-Type", result.ContentType)
	w.Header().Set("Cache-Control", "private, no-cache, no-transform")
	w.Header().Set("Access-Control-Expose-Headers", "Accept-Ranges, Content-Length, Content-Range, ETag, Last-Modified")
	// The indexed source and its current permissions were checked before either
	// a cached/conditional response or the rendered representation is served.
	http.ServeContent(writer, r, "subtitle."+string(options.Format), content.ModifiedAt, bytes.NewReader(result.Data))
}

func (s *Server) subtitleAttachment(w http.ResponseWriter, r *http.Request) {
	index, err := strconv.Atoi(r.PathValue("Index"))
	if err != nil || index < 0 || index > 4095 || r.PathValue("MediaSourceId") == "" {
		s.subtitleError(w, r, subtitle.ErrInvalidRange)
		return
	}
	if !s.requestSettings(r).Transcoding.EnableOnTheFlyAttachmentExtraction {
		apiError(w, r, http.StatusServiceUnavailable, "subtitle_attachment_extraction_disabled", "On-the-fly attachment extraction is disabled.")
		return
	}
	select {
	case s.subtitleSlots <- struct{}{}:
		defer func() { <-s.subtitleSlots }()
	default:
		w.Header().Set("Retry-After", "2")
		apiError(w, r, http.StatusTooManyRequests, "subtitle_limit", "The server has reached its active subtitle request limit.")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	principal := r.Context().Value(principalKey).(identity.Principal)
	file, source, err := s.library.OpenMediaFor(ctx, librarySubject(principal, principal.User.ID), r.PathValue("Id"), r.PathValue("MediaSourceId"))
	if err != nil {
		s.playbackError(w, r, err)
		return
	}
	read, err := s.library.PrepareMediaSourceIO(ctx, source)
	if err != nil {
		_ = file.Close()
		s.subtitleError(w, r, err)
		return
	}
	defer closePrimaryMediaSource(file, read)
	ctx = read.Context(ctx)
	if source.Item.Media == nil {
		s.playbackError(w, r, library.ErrNotFound)
		return
	}
	for _, stream := range source.Item.Media.Streams {
		if stream.Index != index || !media.FontAttachment(stream) {
			continue
		}
		var data []byte
		err := media.RunSourceReadPhase(ctx, func(work context.Context) error {
			var err error
			data, err = media.ExtractFontAttachment(work, s.cfg.FFmpegPath, file, stream)
			return err
		})
		if err != nil {
			s.subtitleError(w, r, err)
			return
		}
		digest := sha256.Sum256(data)
		w.Header().Set("ETag", strconv.Quote(hex.EncodeToString(digest[:])))
		w.Header().Set("Content-Type", "font/ttf")
		if string(data[:4]) == "OTTO" {
			w.Header().Set("Content-Type", "font/otf")
		}
		w.Header().Set("Content-Disposition", `attachment; filename="font-`+strconv.Itoa(index)+`.ttf"`)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "private, no-cache, no-transform")
		writer, err := newIdleResponseWriter(w, r.Context(), mediaWriteIdle)
		if err != nil {
			panic(http.ErrAbortHandler)
		}
		defer writer.finish()
		http.ServeContent(writer, r, "font-"+strconv.Itoa(index)+".ttf", source.ModifiedAt, bytes.NewReader(data))
		return
	}
	s.playbackError(w, r, library.ErrNotFound)
}

func subtitleExtractionPending(err error) bool {
	return errors.Is(err, subtitlecache.ErrPreparing) || errors.Is(err, subtitlecache.ErrBusy)
}

var subtitleErrorRules = []domainErrorRule{
	errorRule(http.StatusServiceUnavailable, "subtitle_preparing", "The embedded subtitle is being prepared. Retry shortly.", subtitlecache.ErrPreparing),
	errorRule(http.StatusTooManyRequests, "subtitle_extraction_busy", "The embedded subtitle preparation queue is full. Retry shortly.", subtitlecache.ErrBusy),
	errorRule(http.StatusUnsupportedMediaType, "subtitle_format_unavailable", "The requested subtitle format is not supported.", subtitle.ErrUnsupportedFormat),
	errorRule(http.StatusBadRequest, "invalid_subtitle_request", "Check subtitle indexes, tick positions, and timestamp options.", subtitle.ErrInvalidRange),
	errorRule(http.StatusRequestEntityTooLarge, "subtitle_limit", "The subtitle representation exceeds its resource limit.", subtitle.ErrLimitExceeded, media.ErrOutputLimit),
}

func (s *Server) subtitleError(w http.ResponseWriter, r *http.Request, err error) {
	if subtitleExtractionPending(err) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Retry-After", "2")
		w.Header().Set(subtitlePreparingHeader, "1")
		w.Header().Set("Access-Control-Expose-Headers", "Retry-After, "+subtitlePreparingHeader)
	}
	writeMappedErrorWithFallback(w, r, err, subtitleErrorRules, http.StatusServiceUnavailable, "subtitle_unavailable", "The indexed subtitle cannot currently be rendered.")
}
