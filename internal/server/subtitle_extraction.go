package server

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"

	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/library"
	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/subtitle"
	"github.com/moooyo/goby/internal/subtitlecache"
)

func (s *Server) observeSubtitlePreparation(record subtitlecache.PreparationSettlement) {
	if s.diagnostics == nil {
		return
	}
	s.diagnostics.TrySubtitlePreparation(record.At, record.Attrs()...)
}

// A queued job carries no HTTP context, media descriptor, token or path to
// the source. It must reopen the indexed source after independent admission.
type subtitleExtractionWork struct {
	key       subtitlecache.Key
	tool      os.FileInfo
	command   string
	actor     identity.Principal
	bound     bool
	requestID string
}

func subtitleExtractionActor(principal identity.Principal) identity.Principal {
	return identity.Principal{Kind: principal.Kind, SessionID: principal.SessionID, PeerIP: principal.PeerIP,
		ClientSessionID: principal.ClientSessionID, ApplicationKeyID: principal.ApplicationKeyID,
		User: identity.User{ID: principal.User.ID}}
}

func embeddedSubtitleStream(source library.MediaFile, index int) (media.Stream, bool) {
	if source.Item.Media != nil {
		for _, stream := range source.Item.Media.Streams {
			if stream.Index == index && !stream.IsExternal {
				return stream, true
			}
		}
	}
	return media.Stream{}, false
}

// embeddedTextSubtitleTargets selects the requested stream plus up to 30
// sibling embedded text subtitle streams so one FFmpeg pass populates all of
// them within the 32-ExtraFiles budget.
func embeddedTextSubtitleTargets(source library.MediaFile, requested media.Stream, requestedFormat string) []media.SubtitleExtractTarget {
	targets := []media.SubtitleExtractTarget{{Stream: requested, Format: requestedFormat}}
	if source.Item.Media == nil {
		return targets
	}
	for _, stream := range source.Item.Media.Streams {
		if len(targets) >= media.MaxMultiTrackSubtitleExtractionTracks {
			break
		}
		if stream.Index == requested.Index || stream.IsExternal || stream.CodecType != "subtitle" {
			continue
		}
		native := media.SubtitleExtractFormat(stream.Codec)
		if native == "" {
			continue
		}
		targets = append(targets, media.SubtitleExtractTarget{Stream: stream, Format: native})
	}
	return targets
}

func (s *Server) recheckSubtitleExtractionAuthority(ctx context.Context, previous identity.Principal) error {
	current, err := s.identity.RevalidateSessionAuthority(ctx, previous)
	if err != nil {
		return err
	}
	if current.User.IsAdministrator != previous.User.IsAdministrator || !bytes.Equal(current.User.Policy, previous.User.Policy) {
		return library.ErrForbidden
	}
	return nil
}

func (s *Server) openSubtitleExtractionSource(ctx context.Context, work subtitleExtractionWork, background bool) (*os.File, library.MediaFile, media.Stream, error) {
	fresh, err := s.identity.RevalidateSessionAuthority(ctx, work.actor)
	if err != nil {
		return nil, library.MediaFile{}, media.Stream{}, err
	}
	if !work.bound && !s.currentSettingsSnapshot().Transcoding.EnableSubtitleExtraction {
		return nil, library.MediaFile{}, media.Stream{}, subtitle.ErrUnsupportedFormat
	}
	key := work.key
	var file *os.File
	var source library.MediaFile
	subject := librarySubject(fresh, fresh.User.ID)
	if background {
		file, source, err = s.library.RevalidateBackgroundMediaSourceFor(ctx, subject, key.Item, key.Source)
	} else {
		file, source, err = s.library.RevalidateMediaSourceFor(ctx, subject, key.Item, key.Source, false)
	}
	if err != nil {
		return nil, library.MediaFile{}, media.Stream{}, err
	}
	// The source open can block after its account and catalog checks. Reject
	// a revoked credential or a policy change instead of using a stale grant.
	if err := s.recheckSubtitleExtractionAuthority(ctx, fresh); err != nil {
		return nil, library.MediaFile{}, media.Stream{}, errors.Join(err, file.Close())
	}
	if !work.bound && !s.currentSettingsSnapshot().Transcoding.EnableSubtitleExtraction {
		return nil, library.MediaFile{}, media.Stream{}, errors.Join(subtitle.ErrUnsupportedFormat, file.Close())
	}
	stream, found := embeddedSubtitleStream(source, key.Index)
	if source.ReadVersion() != key.Version || !found || stream.CodecType != "subtitle" || stream.Codec != key.Codec {
		return nil, library.MediaFile{}, media.Stream{}, errors.Join(library.ErrSourceChanged, file.Close())
	}
	return file, source, stream, nil
}

func (s *Server) extractBackgroundSubtitleBundle(ctx context.Context, work subtitleExtractionWork, timing *subtitlecache.ExtractionTiming) (_ subtitlecache.BundleResult, resultErr error) {
	if work.requestID != "" {
		ctx = context.WithValue(ctx, requestIDKey, work.requestID)
	}
	stage := "subtitle_input"
	defer func() { s.logPlaybackFailure(ctx, stage, resultErr) }()
	timing.Source.Begin()
	defer timing.Source.EndIfOpen()
	if s.serverPolicy != nil {
		watched, release, allowed := s.serverPolicy.Watch(ctx, work.actor.PeerIP)
		if !allowed {
			return subtitlecache.BundleResult{}, library.ErrForbidden
		}
		defer release()
		ctx = watched
	}
	matchesTool := func() bool {
		path, info := subtitlecache.ExtractionTool(work.command)
		return path == work.key.Tool && subtitlecache.SameExtractionTool(info, work.tool)
	}
	if !matchesTool() {
		return subtitlecache.BundleResult{}, library.ErrUnavailable
	}
	file, source, stream, err := s.openSubtitleExtractionSource(ctx, work, true)
	timing.Source.EndNow()
	if err != nil {
		return subtitlecache.BundleResult{}, err
	}
	targets := embeddedTextSubtitleTargets(source, stream, work.key.Format)
	timing.ReadSetup.Begin()
	read, err := s.library.PrepareMediaSourceIO(ctx, source)
	timing.ReadSetup.EndNow()
	defer timing.CleanupFinished()
	if err != nil {
		timing.CleanupStarted()
		return subtitlecache.BundleResult{}, errors.Join(err, file.Close())
	}
	var extracted []media.ExtractedSubtitleTrack
	fallbackSingle := false
	err = func() (result error) {
		defer func() {
			if file != nil {
				timing.CleanupStarted()
				result = errors.Join(result, closePrimaryMediaSource(file, read))
			}
		}()
		return timing.RunRead(ctx, read.Run, func(execution context.Context) (result error) {
			// Close the descriptor before returning the active background lease.
			defer func() {
				timing.CleanupStarted()
				result = errors.Join(result, closePrimaryMediaSource(file, read))
				file = nil
			}()
			stage = "subtitle_extraction"
			extracted, result = media.ExtractBackgroundSubtitles(execution, work.command, file, targets)
			if result != nil && len(targets) > 1 && execution.Err() == nil &&
				!errors.Is(result, media.ErrProcessRetirementUnknown) &&
				!errors.Is(result, library.ErrSourceChanged) {
				// If a broken sibling track fails multi-track extraction, rewind
				// and isolate only the requested track so healthy tracks succeed.
				if _, seekErr := file.Seek(0, io.SeekStart); seekErr == nil {
					singleData, singleErr := media.ExtractBackgroundSubtitle(execution, work.command, file, stream, work.key.Format)
					if singleErr == nil {
						extracted = []media.ExtractedSubtitleTrack{{
							Index:  stream.Index,
							Codec:  stream.Codec,
							Format: work.key.Format,
							Data:   singleData,
						}}
						fallbackSingle = true
						result = nil
					}
				}
			}
			return result
		})
	}()
	timing.CleanupFinished()
	if err != nil {
		return subtitlecache.BundleResult{}, err
	}

	stage = "subtitle_render"
	timing.Validate.Begin()
	validTracks := make([]subtitlecache.Track, 0, len(extracted))
	var requestedValid bool
	var requestedErr error
	for _, tr := range extracted {
		if _, parseErr := subtitle.Parse(tr.Data, subtitle.Format(tr.Format)); parseErr != nil {
			if tr.Index == work.key.Index {
				requestedErr = parseErr
			}
			continue
		}
		if tr.Index == work.key.Index {
			requestedValid = true
		}
		validTracks = append(validTracks, subtitlecache.Track{
			Index:  tr.Index,
			Codec:  tr.Codec,
			Format: tr.Format,
			Data:   tr.Data,
		})
	}
	timing.Validate.EndNow()
	if requestedErr != nil {
		return subtitlecache.BundleResult{}, requestedErr
	}
	if !requestedValid {
		return subtitlecache.BundleResult{}, media.ErrSubtitleExtraction
	}

	stage = "subtitle_input"
	// Verify the current catalog entry after closing the original descriptor.
	// The same still-open inode alone would not detect a replaced directory entry.
	timing.Revalidate.Begin()
	defer timing.Revalidate.EndNow()
	file, _, _, err = s.openSubtitleExtractionSource(ctx, work, true)
	if err != nil {
		return subtitlecache.BundleResult{}, err
	}
	if err := file.Close(); err != nil {
		return subtitlecache.BundleResult{}, err
	}
	if !matchesTool() {
		return subtitlecache.BundleResult{}, library.ErrUnavailable
	}
	return subtitlecache.BundleResult{Tracks: validTracks, FallbackSingle: fallbackSingle}, ctx.Err()
}
