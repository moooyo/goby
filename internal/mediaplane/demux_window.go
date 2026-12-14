package mediaplane

import (
	"context"
	"errors"
	"io"
	"strings"

	"github.com/moooyo/goby/internal/core/media"
	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/platform/segcache"
	"github.com/moooyo/goby/internal/platform/storage"
)

// BuildTranscodeRequest resolves AssetMeta, read-only storage.Backend, and any
// precomputed goby.idx.v1 index locally on this node so a Compute Owner can
// execute a peer-forwarded segment request with zero media bytes on the wire.
func (s *Service) BuildTranscodeRequest(ctx context.Context, p InternalTranscodeParams) (TranscodeRequest, error) {
	if p.AssetID <= 0 || !isValidProfileHash(p.ProfileHash) || strings.TrimSpace(p.Track) == "" {
		return TranscodeRequest{}, ErrInvalidRequest
	}
	if p.SegmentIndex < -1 {
		return TranscodeRequest{}, ErrInvalidSegment
	}
	if p.Mode != TranscodeModeWindowCMAF && p.Mode != TranscodeModeAudioCMAF {
		return TranscodeRequest{}, ErrInvalidRequest
	}

	asset, backend, err := s.resolveAsset(ctx, p.AssetID)
	if err != nil {
		return TranscodeRequest{}, err
	}
	if p.MediaRevision > 0 && asset.MediaRevision == 0 {
		asset.MediaRevision = p.MediaRevision
	}

	gridMS := p.GridMS
	if gridMS <= 0 {
		gridMS = s.gridMS
	}

	specPtr := p.Spec
	if specPtr == nil {
		if spec, ok := s.LookupTranscodeSpec(p.ProfileHash); ok {
			specCopy := spec
			specPtr = &specCopy
		}
	}

	claims := ticket.Claims{
		SessionID:     p.SessionID,
		UserID:        p.UserID,
		PolicyVersion: p.PolicyVersion,
		AuthGen:       p.AuthGen,
		AssetID:       asset.AssetID,
		MediaRevision: asset.MediaRevision,
	}
	if rc, ok := requestClaimsFromContext(ctx); ok {
		if claims.PolicyVersion == 0 {
			claims.PolicyVersion = rc.PolicyVersion
		}
		if claims.AuthGen == 0 {
			claims.AuthGen = rc.AuthGen
		}
	}

	switch p.Mode {
	case TranscodeModeAudioCMAF:
		audioIdx := p.AudioTrackIdx
		canonicalTrack := strings.TrimSpace(p.Track)
		if parsedIdx, parsedTrack, parseErr := parseHybridAudioTrack(canonicalTrack); parseErr == nil {
			if audioIdx < 0 {
				audioIdx = parsedIdx
			}
			canonicalTrack = parsedTrack
		}

		var (
			cached   *cachedMediaIndex
			schedule []cmaf.SegmentSpec
			startMS  = p.StartMS
			durMS    = p.DurationMS
		)
		if idxCached, idxErr := s.getOrLoadIndex(ctx, asset); idxErr == nil && len(idxCached.segments) > 0 {
			cached = idxCached
			schedule = idxCached.segments
			if p.SegmentIndex >= 0 {
				if p.SegmentIndex >= len(schedule) {
					return TranscodeRequest{}, ErrInvalidSegment
				}
				if durMS <= 0 {
					startMS = schedule[p.SegmentIndex].StartMS
					durMS = schedule[p.SegmentIndex].DurationMS()
				}
			}
		} else if p.SegmentIndex >= 0 && durMS <= 0 {
			startMS, durMS, err = s.gridSlotBounds(asset.DurationMS, p.SegmentIndex)
			if err != nil {
				return TranscodeRequest{}, err
			}
		}

		req := TranscodeRequest{
			Mode:            TranscodeModeAudioCMAF,
			Asset:           asset,
			Backend:         backend,
			Claims:          claims,
			ProfileHash:     p.ProfileHash,
			Track:           canonicalTrack,
			AudioTrackIdx:   audioIdx,
			SegmentIndex:    p.SegmentIndex,
			GridMS:          gridMS,
			StartMS:         startMS,
			DurationMS:      durMS,
			Spec:            specPtr,
			SegmentSchedule: schedule,
		}
		if cached != nil && isCMAFIndexableContainer(asset.Container, asset.RelPath) {
			s.attachDemuxWindowReader(&req, cached, asset, backend, false, audioIdx, false)
		}
		return req, nil

	default: // TranscodeModeWindowCMAF
		startMS := p.StartMS
		durMS := p.DurationMS
		if p.SegmentIndex >= 0 && durMS <= 0 {
			startMS, durMS, err = s.gridSlotBounds(asset.DurationMS, p.SegmentIndex)
			if err != nil {
				return TranscodeRequest{}, err
			}
		}
		trackName := strings.TrimSpace(p.Track)
		isVideoOnlyTrack := trackName == "video" || strings.HasPrefix(trackName, "video@")
		audioIdx := p.AudioTrackIdx
		if isVideoOnlyTrack {
			audioIdx = -1
			if specPtr != nil {
				specCopy := *specPtr
				specCopy.AudioCodec = ""
				specCopy.AudioChannels = 0
				specCopy.SelectedAudioIdx = -1
				specPtr = &specCopy
			}
		} else if audioIdx < 0 && len(asset.AudioTracks) > 0 {
			audioIdx = defaultAudioTrackIndex(asset)
			if specPtr != nil && specPtr.SelectedAudioIdx >= 0 && hasAudioTrackIndex(asset, specPtr.SelectedAudioIdx) {
				audioIdx = specPtr.SelectedAudioIdx
			}
		}
		req := TranscodeRequest{
			Mode:          TranscodeModeWindowCMAF,
			Asset:         asset,
			Backend:       backend,
			Claims:        claims,
			ProfileHash:   p.ProfileHash,
			Track:         trackName,
			AudioTrackIdx: audioIdx,
			SegmentIndex:  p.SegmentIndex,
			GridMS:        gridMS,
			StartMS:       startMS,
			DurationMS:    durMS,
			Spec:          specPtr,
		}
		needsEmbeddedSub := specPtr != nil && specPtr.BurnSubtitleIdx >= 0 && !isExternalSubtitleIndex(asset, specPtr.BurnSubtitleIdx)
		if isCMAFIndexableContainer(asset.Container, asset.RelPath) && (!needsEmbeddedSub || isMKVContainer(asset.Container, asset.RelPath)) {
			if cached, idxErr := s.getOrLoadIndex(ctx, asset); idxErr == nil && cached.index.VideoTrack != nil && len(cached.segments) > 0 {
				s.attachDemuxWindowReader(&req, cached, asset, backend, true, audioIdx, needsEmbeddedSub)
			}
		}
		return req, nil
	}
}

func (s *Service) getOrEnsureTranscodedSegment(
	ctx context.Context,
	key segcache.SegmentKey,
	computeFn func(context.Context) ([]byte, error),
) ([]byte, error) {
	if cacher, ok := s.transcoder.(segmentCachingTranscoder); ok && cacher.CachesSegments() {
		// The outer demand lookup already checked L2. Scheduling rechecks L1.
		return computeFn(ctx)
	}
	return s.segments.GetOrCompute(ctx, key, computeFn)
}

func isMKVContainer(container, relPath string) bool {
	return media.IsMKVContainer(container, relPath)
}

func isCMAFIndexableContainer(container, relPath string) bool {
	return media.IsCMAFIndexableContainer(container, relPath)
}

func findAudioTrackPos(idx *cmaf.MultiAudioIndex, containerTrackIdx int) int {
	if idx == nil || containerTrackIdx < 0 {
		return -1
	}
	for pos, tr := range idx.AudioTracks {
		if tr.ContainerTrackIndex == containerTrackIdx && tr.CMAFMuxable {
			return pos
		}
	}
	return -1
}

// attachDemuxWindowReader attaches a Demux-at-Edge bounded GOP window reader to
// req. For Matroska/WebM assets with a pre-assembled raw header in goby.idx.v2,
// it attaches a raw Matroska window stream ("matroska") supporting ALL audio
// codecs (including TrueHD, DTS-HD, PCM, Vorbis, MP3) and embedded subtitles
// (PGS, VobSub, ASS, SRT) with zero re-muxing. For MP4 assets, it attaches a
// remuxed fMP4 window stream ("mp4") when the selected audio track is CMAF-muxable.
func (s *Service) attachDemuxWindowReader(
	req *TranscodeRequest,
	cached *cachedMediaIndex,
	asset AssetMeta,
	backend storage.Backend,
	includeVideo bool,
	audioIdx int,
	needsEmbeddedSub bool,
) {
	if req == nil || cached == nil || cached.index == nil || len(cached.segments) == 0 {
		return
	}
	if cached.index.Container == "mkv" && cached.index.HasMKVRawHeader() {
		extraLeadingCues := 0
		if needsEmbeddedSub {
			// Back up one additional CuePoint so embedded subtitle cues that began
			// before the immediately preceding keyframe cluster and span into the
			// window are preserved for burn-in.
			extraLeadingCues = 1
		}
		req.DemuxInputFormat = "matroska"
		req.DemuxWindowReader = func(readCtx context.Context, winStartMS, winMS int64) (io.ReadCloser, int64, error) {
			return s.streamMKVRawWindow(readCtx, asset, backend, cached, winStartMS, winMS, extraLeadingCues)
		}
		return
	}
	if !includeVideo {
		if audioPos := findAudioTrackPos(cached.index, audioIdx); audioPos >= 0 {
			req.DemuxInputFormat = "mp4"
			req.DemuxWindowReader = func(readCtx context.Context, winStartMS, winMS int64) (io.ReadCloser, int64, error) {
				return s.streamDemuxWindow(readCtx, asset, backend, cached, false, audioPos, winStartMS, winMS)
			}
		}
		return
	}
	if needsEmbeddedSub || cached.index.VideoTrack == nil {
		return
	}
	audioPos := -1
	if audioIdx >= 0 {
		audioPos = findAudioTrackPos(cached.index, audioIdx)
		if audioPos < 0 {
			return
		}
	}
	req.DemuxInputFormat = "mp4"
	req.DemuxWindowReader = func(readCtx context.Context, winStartMS, winMS int64) (io.ReadCloser, int64, error) {
		return s.streamDemuxWindow(readCtx, asset, backend, cached, true, audioPos, winStartMS, winMS)
	}
}

func hasAudioTrackIndex(asset AssetMeta, idx int) bool {
	if len(asset.AudioTracks) == 0 {
		return false
	}
	for _, tr := range asset.AudioTracks {
		if tr.Index == idx {
			return true
		}
	}
	return false
}

func isExternalSubtitleIndex(asset AssetMeta, idx int) bool {
	for _, sub := range asset.Subtitles {
		if sub.Index == idx {
			return sub.IsExternal || sub.BlobKey != ""
		}
	}
	return false
}

// selectWindowSegments returns the keyframe-aligned natural GOP segments
// covering [startMS, startMS + windowMS), or [startMS, EOF) when windowMS <= 0.
func selectWindowSegments(segments []cmaf.SegmentSpec, startMS, windowMS int64) []cmaf.SegmentSpec {
	if len(segments) == 0 {
		return nil
	}
	if startMS < 0 {
		startMS = 0
	}
	hasEnd := windowMS > 0
	endMS := startMS + windowMS

	out := make([]cmaf.SegmentSpec, 0, min(len(segments), 8))
	for _, seg := range segments {
		if seg.EndMS <= startMS && !(seg.StartMS == startMS && seg.EndMS == startMS) {
			continue
		}
		if hasEnd && seg.StartMS >= endMS {
			break
		}
		out = append(out, seg)
	}
	if len(out) == 0 {
		if startMS < segments[0].StartMS {
			return segments[:1]
		}
		return segments[len(segments)-1:]
	}
	return out
}

// openDemuxWindowStream opens a bounded GOP window stream covering
// [startMS, startMS + windowMS) (or [startMS, EOF) when windowMS <= 0) for an
// indexable MP4/MKV asset so FFmpeg only reads the requested GOP window,
// returning the stream reader and exact keyframe preRollMS before startMS.
// For MKV assets, it streams a raw Matroska window preserving all audio and
// subtitle codecs verbatim; for MP4 assets, it streams a remuxed fMP4 window.
func (s *Service) openDemuxWindowStream(
	ctx context.Context,
	asset AssetMeta,
	backend storage.Backend,
	audioTrackIdx int,
	startMS, windowMS int64,
) (io.ReadCloser, int64, error) {
	if !isCMAFIndexableContainer(asset.Container, asset.RelPath) {
		return nil, 0, cmaf.ErrUnsupported
	}
	cached, err := s.getOrLoadIndex(ctx, asset)
	if err != nil {
		return nil, 0, err
	}
	if cached.index.Container == "mkv" && cached.index.HasMKVRawHeader() {
		return s.streamMKVRawWindow(ctx, asset, backend, cached, startMS, windowMS, 0)
	}
	if cached.index.VideoTrack == nil || len(cached.segments) == 0 {
		return nil, 0, ErrTrackNotFound
	}
	audioPos := -1
	if audioTrackIdx >= 0 {
		audioPos = findAudioTrackPos(cached.index, audioTrackIdx)
		if audioPos < 0 {
			return nil, 0, cmaf.ErrUnsupported
		}
	}
	return s.streamDemuxWindow(ctx, asset, backend, cached, true, audioPos, startMS, windowMS)
}

type cancelPipeReader struct {
	*io.PipeReader
	cancel context.CancelFunc
}

func (r *cancelPipeReader) Close() error {
	r.cancel()
	return r.PipeReader.Close()
}

func (s *Service) streamMKVRawWindow(
	ctx context.Context,
	asset AssetMeta,
	backend storage.Backend,
	cached *cachedMediaIndex,
	startMS, windowMS int64,
	extraLeadingCues int,
) (io.ReadCloser, int64, error) {
	if cached == nil || cached.index == nil || !cached.index.HasMKVRawHeader() {
		return nil, 0, ErrInvalidSegment
	}
	var endMS int64
	if windowMS > 0 {
		endMS = startMS + windowMS
	}
	span, err := cmaf.ResolveMKVWindowSpanWithExtraCues(cached.index, startMS, endMS, extraLeadingCues)
	if err != nil {
		return nil, 0, err
	}

	pipeCtx, cancelPipe := context.WithCancel(ctx)
	var (
		ra      io.ReaderAt
		closeRA func()
	)
	if s.blockCache != nil {
		bcra := s.newMKVReaderAt(pipeCtx, backend, asset)
		ra = wrapContextReaderAt(pipeCtx, bcra)
		closeRA = func() { _ = bcra.Close() }
	} else {
		rac, _, openErr := backend.OpenReaderAt(pipeCtx, asset.RelPath)
		if openErr != nil {
			cancelPipe()
			return nil, 0, mapStorageError(openErr)
		}
		ra = wrapContextReaderAt(pipeCtx, rac)
		closeRA = func() { _ = rac.Close() }
	}

	pr, pw := io.Pipe()
	done := make(chan struct{})
	go func() {
		select {
		case <-pipeCtx.Done():
			_ = pw.CloseWithError(pipeCtx.Err())
		case <-done:
		}
	}()

	go func() {
		defer cancelPipe()
		defer close(done)
		defer closeRA()

		if wErr := cmaf.WriteMKVRawWindowWithExtraCues(pipeCtx, ra, cached.index, startMS, endMS, extraLeadingCues, pw); wErr != nil {
			_ = pw.CloseWithError(wErr)
			return
		}
		_ = pw.Close()
	}()

	return &cancelPipeReader{PipeReader: pr, cancel: cancelPipe}, span.PreRollMS, nil
}

func (s *Service) streamDemuxWindow(
	ctx context.Context,
	asset AssetMeta,
	backend storage.Backend,
	cached *cachedMediaIndex,
	includeVideo bool,
	audioPos int,
	startMS, windowMS int64,
) (io.ReadCloser, int64, error) {
	if cached == nil || cached.index == nil || len(cached.segments) == 0 {
		return nil, 0, ErrInvalidSegment
	}
	if includeVideo && cached.index.VideoTrack == nil {
		return nil, 0, ErrTrackNotFound
	}
	if !includeVideo && (audioPos < 0 || audioPos >= len(cached.index.AudioTracks)) {
		return nil, 0, ErrTrackNotFound
	}

	selected := selectWindowSegments(cached.segments, startMS, windowMS)
	if len(selected) == 0 {
		return nil, 0, ErrInvalidSegment
	}
	preRollMS := max(int64(0), startMS-selected[0].StartMS)

	var (
		initBytes []byte
		err       error
	)
	switch {
	case includeVideo && audioPos >= 0:
		vCfg := *cached.index.VideoTrack
		vCfg.TrackID = 1
		aCfg := cached.index.AudioTracks[audioPos].Config
		aCfg.TrackID = 2
		initBytes, err = cmaf.BuildInitSegment([]cmaf.TrackConfig{vCfg, aCfg})
	case includeVideo:
		initBytes, err = cached.index.BuildVideoInitSegment()
	default:
		initBytes, err = cached.index.BuildAudioInitSegment(audioPos)
	}
	if err != nil {
		return nil, 0, err
	}

	pipeCtx, cancelPipe := context.WithCancel(ctx)
	var (
		ra      io.ReaderAt
		closeRA func()
		policy  = cmaf.DefaultCoalescePolicy()
	)
	isRemoteBackend := false
	switch backend.(type) {
	case *storage.S3Backend, *storage.WebDAVBackend:
		isRemoteBackend = true
	}
	if isRemoteBackend && s.blockCache != nil {
		bcra := s.blockCache.WrapReaderAt(pipeCtx, asset.AssetID, asset.MediaRevision, asset.FileSize, backend, asset.RelPath)
		ra = wrapContextReaderAt(pipeCtx, bcra)
		closeRA = func() { _ = bcra.Close() }
	} else {
		rac, _, openErr := backend.OpenReaderAt(pipeCtx, asset.RelPath)
		if openErr != nil {
			cancelPipe()
			return nil, 0, mapStorageError(openErr)
		}
		ra = wrapContextReaderAt(pipeCtx, rac)
		closeRA = func() { _ = rac.Close() }
	}

	pr, pw := io.Pipe()
	done := make(chan struct{})
	go func() {
		select {
		case <-pipeCtx.Done():
			_ = pw.CloseWithError(pipeCtx.Err())
		case <-done:
		}
	}()

	go func() {
		defer cancelPipe()
		defer close(done)
		defer closeRA()

		if _, wErr := pw.Write(initBytes); wErr != nil {
			_ = pw.CloseWithError(wErr)
			return
		}

		seq := uint32(1)
		for _, seg := range selected {
			if err := pipeCtx.Err(); err != nil {
				_ = pw.CloseWithError(err)
				return
			}
			tracks := make([]cmaf.SegmentTrack, 0, 2)
			if includeVideo {
				video, err := cached.index.ReadVideoSegmentWithPolicy(ra, seg, policy)
				if err != nil {
					_ = pw.CloseWithError(err)
					return
				}
				video.TrackID = 1
				tracks = append(tracks, video)
			}
			if audioPos >= 0 {
				audio, err := cached.index.ReadAudioSegmentWithPolicy(ra, audioPos, seg, policy)
				// An audio track can end before the video. Do not mask malformed data or I/O failures.
				if err != nil && (!includeVideo || !errors.Is(err, cmaf.ErrFallback{Reason: "segment_empty"})) {
					_ = pw.CloseWithError(err)
					return
				}
				if len(audio.Samples) > 0 {
					audio.TrackID = uint32(len(tracks) + 1)
					tracks = append(tracks, audio)
				}
			}
			result, err := cmaf.BuildMediaSegmentFragments(seq, tracks, cmaf.DefaultFragmentBudget(), func(data []byte, _ cmaf.FragmentMeta) error {
				_, err := pw.Write(data)
				return err
			})
			if err != nil {
				_ = pw.CloseWithError(err)
				return
			}
			seq = result.NextSequenceNumber
		}
		_ = pw.Close()
	}()

	return &cancelPipeReader{PipeReader: pr, cancel: cancelPipe}, preRollMS, nil
}
