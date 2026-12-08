package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/moooyo/goby/internal/fmp4"
	"github.com/moooyo/goby/internal/hlsruntime"
	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/library"
	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/transcode"
)

const (
	nativeMultiAudioTrackMode       = "multiaudio"
	nativeMultiAudioVideoTrackMode  = "video"
	nativeMultiAudioAudioModePrefix = "audio:"
	nativeMultiAudioVideoTrackKey   = "video"
)

type nativeMultiAudioTrackState struct {
	audioPos     int
	streamIndex  int
	trackKey     string
	segTrackMode string
	rendition    NativeAudioRendition
	initSegment  []byte
	initETag     string
}

type nativeMultiAudioCachedIndex struct {
	container      string
	index          *fmp4.MultiAudioIndex
	timeline       transcode.Timeline
	segments       []fmp4.SegmentSpec
	videoRendition NativeVideoRendition
	videoInit      []byte
	videoInitETag  string
	audioTracks    []nativeMultiAudioTrackState
	audioByKey     map[string]int
	sourceStat     os.FileInfo
	sourceSize     int64
	sourceMod      time.Time
}

type hlsNativeMultiAudioState struct {
	key             hlsruntime.NativeIndexKey
	container       string
	index           *fmp4.MultiAudioIndex
	timeline        transcode.Timeline
	segments        []fmp4.SegmentSpec
	videoRendition  NativeVideoRendition
	videoInit       []byte
	videoInitETag   string
	audioTracks     []nativeMultiAudioTrackState
	audioRenditions []NativeAudioRendition
	audioByKey      map[string]int
	sourceStat      os.FileInfo
	sourceSize      int64
	sourceMod       time.Time
}

func (session *hlsSession) getNativeMultiAudioLocked() *hlsNativeMultiAudioState {
	if session.closed || session.nativeRemux == nil || session.nativeRemux.multiAudioFallback {
		return nil
	}
	return session.nativeRemux.multiAudio
}

func (session *hlsSession) getNativeMultiAudio() *hlsNativeMultiAudioState {
	if session == nil {
		return nil
	}
	session.mu.Lock()
	defer session.mu.Unlock()
	return session.getNativeMultiAudioLocked()
}

func (session *hlsSession) setNativeMultiAudioFallback() {
	if session == nil {
		return
	}
	session.mu.Lock()
	defer session.mu.Unlock()
	if session.nativeRemux == nil {
		session.nativeRemux = &hlsNativeRemuxState{}
	}
	session.nativeRemux.multiAudioFallback = true
	session.nativeRemux.multiAudio = nil
}

func (session *hlsSession) clearNativeMultiAudio() {
	if session == nil {
		return
	}
	session.mu.Lock()
	defer session.mu.Unlock()
	if session.nativeRemux == nil {
		return
	}
	session.nativeRemux.multiAudio = nil
	if session.nativeRemux.index == nil && !session.nativeRemux.multiAudioFallback {
		session.nativeRemux = nil
	}
}

// findByMediaTicket resolves an active HLS session bound to the verified
// SessionID, UserID, and ItemID claims of a signed media ticket.
func (h *hlsRuntime) findByMediaTicket(id string, claims MediaTicketClaims, itemID string) (*hlsSession, error) {
	if h == nil || id == "" || itemID == "" || claims.ItemID != itemID {
		return nil, transcode.ErrJobNotFound
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	session := h.sessions[id]
	if h.closing || session == nil ||
		session.key.scope.AuthSessionID != claims.SessionID ||
		session.key.scope.UserID != claims.UserID ||
		session.key.scope.ItemID != claims.ItemID {
		return nil, transcode.ErrJobNotFound
	}
	session.mu.Lock()
	defer session.mu.Unlock()
	if session.closed {
		return nil, transcode.ErrJobNotFound
	}
	session.accessed = time.Now()
	return session, nil
}

// tryPrepareNativeMultiAudio prepares or reuses a pure-Go demuxed multi-audio
// CMAF index (1 video + N eligible audio tracks), independent init segments,
// and shared keyframe-aligned timeline via NativeIndexCache. On any
// fmp4.ErrUnsupported error it marks multi-audio fallback on session and
// returns (nil, false, nil) cleanly.
func (h *hlsRuntime) tryPrepareNativeMultiAudio(
	ctx context.Context,
	session *hlsSession,
	openSource func(context.Context) (*os.File, library.MediaFile, func(), error),
) (*hlsNativeMultiAudioState, bool, error) {
	if h == nil || session == nil {
		return nil, false, transcode.ErrJobNotFound
	}

	session.mu.Lock()
	if session.closed {
		session.mu.Unlock()
		return nil, false, transcode.ErrJobNotFound
	}
	if session.nativeRemux != nil && session.nativeRemux.multiAudioFallback {
		session.mu.Unlock()
		return nil, false, nil
	}
	if state := session.getNativeMultiAudioLocked(); state != nil {
		session.mu.Unlock()
		return state, true, nil
	}
	plan := session.key.plan
	sourceFile := session.sourceFile
	if !nativeMultiAudioEligible(plan, sourceFile) {
		if session.nativeRemux == nil {
			session.nativeRemux = &hlsNativeRemuxState{}
		}
		session.nativeRemux.multiAudioFallback = true
		session.mu.Unlock()
		return nil, false, nil
	}
	session.mu.Unlock()

	segSeconds := plan.SegmentSeconds
	if segSeconds <= 0 {
		segSeconds = 4
	}
	key := hlsruntime.NativeIndexKey{
		SourceIdentity:   nativeRemuxSourceIdentity(session),
		VideoStreamIndex: plan.VideoStreamIndex,
		AudioStreamIndex: -1,
		TrackMode:        nativeMultiAudioTrackMode,
		SegmentSeconds:   segSeconds,
	}

	val, _, err := h.nativeIndex.GetOrLoad(ctx, key, func(loadCtx context.Context) (hlsruntime.NativeIndexValue, error) {
		if openSource == nil {
			return hlsruntime.NativeIndexValue{}, transcode.ErrOutputUnavailable
		}
		f, mf, release, openErr := openSource(loadCtx)
		if openErr != nil {
			return hlsruntime.NativeIndexValue{}, openErr
		}
		if release != nil {
			defer release()
		}
		if f == nil {
			return hlsruntime.NativeIndexValue{}, transcode.ErrOutputUnavailable
		}
		effectiveFile := mf
		if effectiveFile.Item.Media == nil {
			effectiveFile = sourceFile
		}
		if !nativeMultiAudioEligible(plan, effectiveFile) {
			return hlsruntime.NativeIndexValue{}, fmp4.ErrFallback{Reason: "ineligible_multiaudio_source"}
		}

		eligibleAudios := nativeMultiAudioEligibleStreams(effectiveFile)
		if len(eligibleAudios) < 2 {
			return hlsruntime.NativeIndexValue{}, fmp4.ErrFallback{Reason: "insufficient_eligible_audio_tracks"}
		}
		audioTrackIdxs := make([]int, len(eligibleAudios))
		for i, a := range eligibleAudios {
			audioTrackIdxs[i] = a.Index
		}

		beforeStat, statErr := f.Stat()
		if statErr != nil {
			return hlsruntime.NativeIndexValue{}, statErr
		}

		idx, idxErr := fmp4.IndexMultiAudio(f, beforeStat.Size(), plan.VideoStreamIndex, audioTrackIdxs)
		if idxErr != nil {
			return hlsruntime.NativeIndexValue{}, idxErr
		}

		afterStat, statErr := f.Stat()
		if statErr != nil {
			return hlsruntime.NativeIndexValue{}, statErr
		}
		if !sameNativeSourceStat(beforeStat, afterStat) {
			return hlsruntime.NativeIndexValue{}, library.ErrSourceChanged
		}

		videoInit, vInitErr := idx.BuildVideoInitSegment()
		if vInitErr != nil {
			return hlsruntime.NativeIndexValue{}, vInitErr
		}
		videoCodec, _ := fmp4.CodecString(*idx.VideoTrack)

		vStream, _ := findMediaStream(effectiveFile.Item.Media.Streams, plan.VideoStreamIndex, "video")
		width := vStream.Width
		if width <= 0 {
			width = int(idx.VideoTrack.Width)
		}
		height := vStream.Height
		if height <= 0 {
			height = int(idx.VideoTrack.Height)
		}
		bandwidth := vStream.Bitrate
		if bandwidth <= 0 && effectiveFile.Item.Media != nil {
			bandwidth = effectiveFile.Item.Media.Bitrate
		}
		frameRate := parseHLSFrameRate(vStream.AverageFrameRate)
		if frameRate <= 0 {
			frameRate = parseHLSFrameRate(vStream.RealFrameRate)
		}
		videoRendition := NativeVideoRendition{
			StreamIndex: plan.VideoStreamIndex,
			Bandwidth:   bandwidth,
			Width:       width,
			Height:      height,
			FrameRate:   frameRate,
			Codec:       videoCodec,
			URI:         nativeMultiAudioVideoTrackKey + "/main.m3u8",
		}

		audioTracks := make([]nativeMultiAudioTrackState, len(idx.AudioTracks))
		audioByKey := make(map[string]int, len(idx.AudioTracks))
		var audioInitBytes int64
		for pos, tr := range idx.AudioTracks {
			aInit, aInitErr := idx.BuildAudioInitSegment(pos)
			if aInitErr != nil {
				return hlsruntime.NativeIndexValue{}, aInitErr
			}
			audioInitBytes += int64(len(aInit))
			aCodec, _ := fmp4.CodecString(tr.Config)
			stream := eligibleAudios[pos]
			lang := strings.TrimSpace(stream.Language)
			if lang == "" {
				lang = tr.Config.Language
			}
			channels := stream.Channels
			if channels <= 0 {
				channels = int(tr.Config.Channels)
			}
			trackKey := fmt.Sprintf("audio-%d", stream.Index)
			rendition := NativeAudioRendition{
				Index:       stream.Index,
				StreamIndex: stream.Index,
				Name:        formatNativeAudioRenditionName(stream, lang, pos),
				Language:    lang,
				Channels:    channels,
				Bandwidth:   stream.Bitrate,
				Codec:       aCodec,
				Default:     stream.IsDefault,
				URI:         trackKey + "/main.m3u8",
			}
			audioTracks[pos] = nativeMultiAudioTrackState{
				audioPos:     pos,
				streamIndex:  stream.Index,
				trackKey:     trackKey,
				segTrackMode: nativeMultiAudioAudioModePrefix + strconv.Itoa(stream.Index),
				rendition:    rendition,
				initSegment:  aInit,
				initETag:     nativeMultiAudioInitETag(key, trackKey, len(aInit), afterStat.ModTime()),
			}
			audioByKey[trackKey] = pos
		}

		timeline, specs, tlErr := buildNativeMultiAudioTimeline(idx, plan, segSeconds)
		if tlErr != nil {
			return hlsruntime.NativeIndexValue{}, tlErr
		}

		cached := &nativeMultiAudioCachedIndex{
			container:      idx.Container,
			index:          idx,
			timeline:       timeline,
			segments:       specs,
			videoRendition: videoRendition,
			videoInit:      videoInit,
			videoInitETag:  nativeMultiAudioInitETag(key, nativeMultiAudioVideoTrackKey, len(videoInit), afterStat.ModTime()),
			audioTracks:    audioTracks,
			audioByKey:     audioByKey,
			sourceStat:     afterStat,
			sourceSize:     afterStat.Size(),
			sourceMod:      afterStat.ModTime(),
		}
		byteSize := idx.MemoryBytes() + int64(len(videoInit)) + audioInitBytes + int64(len(specs)*48) + 512
		return hlsruntime.NativeIndexValue{
			Index:       cached,
			InitSegment: videoInit,
			Codecs:      videoCodec,
			ByteSize:    byteSize,
			ModTime:     afterStat.ModTime(),
		}, nil
	})
	if err != nil {
		if errors.Is(err, fmp4.ErrUnsupported) {
			session.setNativeMultiAudioFallback()
			return nil, false, nil
		}
		if errors.Is(err, library.ErrSourceChanged) {
			h.invalidateNativeRemuxSource(key.SourceIdentity)
		}
		return nil, false, err
	}

	cached, ok := val.Index.(*nativeMultiAudioCachedIndex)
	if !ok || cached == nil || cached.index == nil || len(cached.segments) == 0 || len(cached.videoInit) == 0 || len(cached.audioTracks) < 2 {
		session.setNativeMultiAudioFallback()
		return nil, false, nil
	}

	renditions := buildSessionAudioRenditions(cached.audioTracks, plan.AudioStreamIndex)
	state := &hlsNativeMultiAudioState{
		key:             key,
		container:       cached.container,
		index:           cached.index,
		timeline:        cached.timeline,
		segments:        cached.segments,
		videoRendition:  cached.videoRendition,
		videoInit:       cached.videoInit,
		videoInitETag:   cached.videoInitETag,
		audioTracks:     cached.audioTracks,
		audioRenditions: renditions,
		audioByKey:      cached.audioByKey,
		sourceStat:      cached.sourceStat,
		sourceSize:      cached.sourceSize,
		sourceMod:       cached.sourceMod,
	}

	session.mu.Lock()
	if session.closed {
		session.mu.Unlock()
		return nil, false, transcode.ErrJobNotFound
	}
	if session.nativeRemux == nil {
		session.nativeRemux = &hlsNativeRemuxState{}
	}
	if session.nativeRemux.multiAudioFallback {
		session.mu.Unlock()
		return nil, false, nil
	}
	if session.nativeRemux.multiAudio == nil {
		session.nativeRemux.multiAudio = state
		if session.timeline == nil {
			tl := cached.timeline
			session.timeline = &tl
		}
	}
	result := session.nativeRemux.multiAudio
	session.mu.Unlock()
	return result, true, nil
}

func buildSessionAudioRenditions(tracks []nativeMultiAudioTrackState, selectedStreamIndex int) []NativeAudioRendition {
	renditions := make([]NativeAudioRendition, len(tracks))
	hasSelected := false
	if selectedStreamIndex >= 0 {
		for _, tr := range tracks {
			if tr.streamIndex == selectedStreamIndex {
				hasSelected = true
				break
			}
		}
	}
	for i, tr := range tracks {
		r := tr.rendition
		if hasSelected {
			r.Default = tr.streamIndex == selectedStreamIndex
		}
		renditions[i] = r
	}
	return renditions
}

func buildNativeMultiAudioTimeline(idx *fmp4.MultiAudioIndex, plan transcode.Plan, segSeconds int) (transcode.Timeline, []fmp4.SegmentSpec, error) {
	if idx == nil || idx.VideoTrack == nil {
		return transcode.Timeline{}, nil, fmp4.ErrFallback{Reason: "missing_video_track"}
	}
	durationTicks := idx.DurationTicks
	if durationTicks <= 0 {
		durationTicks = plan.DurationTicks
	}
	if durationTicks <= 0 {
		return transcode.Timeline{}, nil, fmp4.ErrFallback{Reason: "zero_duration"}
	}
	if segSeconds < 1 {
		segSeconds = 1
	} else if segSeconds > 10 {
		segSeconds = 10
	}
	if len(idx.Keyframes) == 0 {
		return transcode.Timeline{}, nil, fmp4.ErrFallback{Reason: "no_video_keyframes"}
	}

	kfTicks := make([]int64, 0, len(idx.Keyframes))
	kfIndexByTick := make(map[int64]int, len(idx.Keyframes))
	for i, kf := range idx.Keyframes {
		if kf.TimeTicks < 0 {
			return transcode.Timeline{}, nil, fmp4.ErrFallback{Reason: "negative_keyframe_time"}
		}
		if kf.TimeTicks >= durationTicks {
			continue
		}
		if len(kfTicks) > 0 && kf.TimeTicks <= kfTicks[len(kfTicks)-1] {
			continue
		}
		kfTicks = append(kfTicks, kf.TimeTicks)
		kfIndexByTick[kf.TimeTicks] = i
	}
	if len(kfTicks) == 0 {
		return transcode.Timeline{}, nil, fmp4.ErrFallback{Reason: "no_valid_keyframes"}
	}

	timeline, err := transcode.BuildTimeline(durationTicks, segSeconds, kfTicks, true)
	if err != nil {
		return transcode.Timeline{}, nil, fmp4.ErrFallback{Reason: "timeline_build_failed"}
	}

	totalVideoSamples := 0
	if rawSpecs := idx.Segments(int64(segSeconds) * fmp4.TicksPerSecond); len(rawSpecs) > 0 {
		totalVideoSamples = rawSpecs[len(rawSpecs)-1].EndVideoSample
	}

	startKFs := make([]int, len(timeline.Segments))
	for i, seg := range timeline.Segments {
		if i == 0 {
			startKFs[i] = kfIndexByTick[kfTicks[0]]
			continue
		}
		kfIdx, ok := kfIndexByTick[seg.StartTicks]
		if !ok {
			return transcode.Timeline{}, nil, fmp4.ErrFallback{Reason: "unmapped_keyframe_cut"}
		}
		startKFs[i] = kfIdx
	}

	specs := make([]fmp4.SegmentSpec, len(timeline.Segments))
	for i, seg := range timeline.Segments {
		startKF := startKFs[i]
		spec := fmp4.SegmentSpec{
			StartVideoSample: idx.Keyframes[startKF].SampleIndex,
			StartTicks:       seg.StartTicks,
			EndTicks:         seg.StartTicks + seg.DurationTicks,
			StartCueIndex:    startKF,
		}
		if i+1 < len(timeline.Segments) {
			endKF := startKFs[i+1]
			spec.EndVideoSample = idx.Keyframes[endKF].SampleIndex
			spec.EndCueIndex = endKF
		} else {
			spec.EndVideoSample = totalVideoSamples
			spec.EndCueIndex = len(idx.Keyframes)
		}
		specs[i] = spec
	}
	return timeline, specs, nil
}

// serveNativeMultiAudioMaster emits an RFC 8216 HLS v7 master.m3u8 playlist
// declaring the demuxed audio renditions and video variant.
func (h *hlsRuntime) serveNativeMultiAudioMaster(w http.ResponseWriter, r *http.Request, state *hlsNativeMultiAudioState, query string) error {
	if state == nil || len(state.segments) == 0 || len(state.audioRenditions) == 0 {
		return transcode.ErrJobNotFound
	}
	body := []byte(renderNativeMultiAudioMasterPlaylist(state.videoRendition, state.audioRenditions, query))
	writeGeneratedHLSManifest(w, r, body)
	return nil
}

// serveNativeMultiAudioTrackPlaylist emits an RFC 8216 HLS v7 VOD media
// playlist for either "video" or one of the indexed "audio-{idx}" renditions.
func (h *hlsRuntime) serveNativeMultiAudioTrackPlaylist(w http.ResponseWriter, r *http.Request, state *hlsNativeMultiAudioState, trackKey, query string) error {
	if state == nil || len(state.timeline.Segments) == 0 {
		return transcode.ErrJobNotFound
	}
	if trackKey != nativeMultiAudioVideoTrackKey {
		if _, ok := state.audioByKey[trackKey]; !ok {
			return library.ErrNotFound
		}
	}
	body := []byte(renderNativeMultiAudioTrackPlaylist(state.timeline, query))
	writeGeneratedHLSManifest(w, r, body)
	return nil
}

func renderNativeMultiAudioTrackPlaylist(timeline transcode.Timeline, query string) string {
	if len(timeline.Segments) == 0 {
		return ""
	}
	targetDuration := timeline.TargetDuration
	if targetDuration < 1 {
		targetDuration = 1
	}
	suffix := ""
	if q := strings.TrimPrefix(strings.TrimSpace(query), "?"); q != "" {
		suffix = "?" + q
	}

	var b strings.Builder
	fmt.Fprintf(&b, "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:%d\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-PLAYLIST-TYPE:VOD\n#EXT-X-INDEPENDENT-SEGMENTS\n", targetDuration)
	fmt.Fprintf(&b, "#EXT-X-MAP:URI=\"init.mp4%s\"\n", suffix)
	for _, seg := range timeline.Segments {
		fmt.Fprintf(&b, "#EXTINF:%d.%07d,\nseg%d.m4s%s\n",
			seg.DurationTicks/media.TicksPerSecond,
			seg.DurationTicks%media.TicksPerSecond,
			seg.Number,
			suffix,
		)
	}
	b.WriteString("#EXT-X-ENDLIST\n")
	return b.String()
}

// serveNativeMultiAudioArtifact serves a demuxed track's init.mp4 from RAM or
// seg{N}.m4s from NativeSegmentRing, revalidating source Stat before and after
// container reads and invalidating caches on ErrSourceChanged.
func (h *hlsRuntime) serveNativeMultiAudioArtifact(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	session *hlsSession,
	trackKey string,
	artifact string,
	openSource func(context.Context) (*os.File, library.MediaFile, func(), error),
) error {
	return h.serveNativeMultiAudioArtifactWithState(ctx, w, r, session, nil, trackKey, artifact, openSource)
}

func (h *hlsRuntime) serveNativeMultiAudioArtifactWithState(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	session *hlsSession,
	state *hlsNativeMultiAudioState,
	trackKey string,
	artifact string,
	openSource func(context.Context) (*os.File, library.MediaFile, func(), error),
) error {
	if h == nil || session == nil {
		return transcode.ErrJobNotFound
	}
	if state == nil {
		session.mu.Lock()
		if session.closed {
			session.mu.Unlock()
			return transcode.ErrJobNotFound
		}
		state = session.getNativeMultiAudioLocked()
		session.accessed = time.Now()
		session.mu.Unlock()
		if state == nil {
			return transcode.ErrJobNotFound
		}
	} else if session.ctx != nil && session.ctx.Err() != nil {
		return transcode.ErrJobNotFound
	}

	var (
		isVideo           bool
		audioTrack        nativeMultiAudioTrackState
		contentType       string
		initBytes         []byte
		initETag          string
		segTrackMode      string
		segAudioStreamIdx int
	)

	if trackKey == nativeMultiAudioVideoTrackKey {
		isVideo = true
		contentType = "video/mp4"
		initBytes = state.videoInit
		initETag = state.videoInitETag
		segTrackMode = nativeMultiAudioVideoTrackMode
		segAudioStreamIdx = -1
	} else {
		pos, ok := state.audioByKey[trackKey]
		if !ok {
			return library.ErrNotFound
		}
		audioTrack = state.audioTracks[pos]
		contentType = "audio/mp4"
		initBytes = audioTrack.initSegment
		initETag = audioTrack.initETag
		segTrackMode = audioTrack.segTrackMode
		if segTrackMode == "" {
			segTrackMode = nativeMultiAudioAudioModePrefix + strconv.Itoa(audioTrack.streamIndex)
		}
		segAudioStreamIdx = audioTrack.streamIndex
	}

	if artifact == "init.mp4" {
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("ETag", initETag)
		w.Header().Set("Cache-Control", "private, max-age=3600")
		serveReq := r
		if ctx != r.Context() {
			serveReq = r.WithContext(ctx)
		}
		http.ServeContent(w, serveReq, "init.mp4", state.sourceMod, bytes.NewReader(initBytes))
		return nil
	}

	segNum, ok := parseNativeRemuxSegmentNumber(artifact)
	if !ok || segNum < 0 || segNum >= len(state.segments) {
		return library.ErrNotFound
	}

	segKey := hlsruntime.NativeSegmentKey{
		SourceIdentity:   state.key.SourceIdentity,
		VideoStreamIndex: state.key.VideoStreamIndex,
		AudioStreamIndex: segAudioStreamIdx,
		TrackMode:        segTrackMode,
		SegmentSeconds:   state.key.SegmentSeconds,
		SegmentNumber:    segNum,
	}

	var segVal hlsruntime.NativeSegmentValue
	if cachedVal, hit := h.nativeSegments.Peek(segKey); hit {
		segVal = cachedVal
	} else {
		buildWorkCtx := ctx
		if session.ctx != nil {
			var cancel context.CancelFunc
			buildWorkCtx, cancel = context.WithCancel(ctx)
			stop := context.AfterFunc(session.ctx, cancel)
			defer func() {
				stop()
				cancel()
			}()
		}
		segSpec := state.segments[segNum]
		var err error
		segVal, _, err = h.nativeSegments.GetOrBuild(buildWorkCtx, segKey, func(buildCtx context.Context) (hlsruntime.NativeSegmentValue, error) {
			if openSource == nil {
				return hlsruntime.NativeSegmentValue{}, transcode.ErrOutputUnavailable
			}
			f, _, release, openErr := openSource(buildCtx)
			if openErr != nil {
				return hlsruntime.NativeSegmentValue{}, openErr
			}
			if release != nil {
				defer release()
			}
			if f == nil {
				return hlsruntime.NativeSegmentValue{}, transcode.ErrOutputUnavailable
			}

			beforeStat, statErr := f.Stat()
			if statErr != nil {
				return hlsruntime.NativeSegmentValue{}, statErr
			}
			if !sameNativeSourceStat(state.sourceStat, beforeStat) {
				return hlsruntime.NativeSegmentValue{}, library.ErrSourceChanged
			}

			var (
				segBytes []byte
				muxErr   error
			)
			if isVideo {
				segBytes, muxErr = state.index.BuildVideoMediaSegment(f, uint32(segNum+1), segSpec)
			} else {
				segBytes, muxErr = state.index.BuildAudioMediaSegment(f, audioTrack.audioPos, uint32(segNum+1), segSpec)
			}
			if muxErr != nil {
				return hlsruntime.NativeSegmentValue{}, muxErr
			}

			afterStat, statErr := f.Stat()
			if statErr != nil {
				return hlsruntime.NativeSegmentValue{}, statErr
			}
			if !sameNativeSourceStat(beforeStat, afterStat) {
				return hlsruntime.NativeSegmentValue{}, library.ErrSourceChanged
			}

			return hlsruntime.NativeSegmentValue{
				Data:    segBytes,
				ETag:    nativeRemuxSegmentETag(segKey, len(segBytes), afterStat.ModTime()),
				ModTime: afterStat.ModTime(),
			}, nil
		})
		if err != nil {
			if errors.Is(err, library.ErrSourceChanged) {
				h.invalidateNativeRemuxSource(state.key.SourceIdentity)
				session.clearNativeMultiAudio()
			} else if errors.Is(err, fmp4.ErrUnsupported) {
				session.setNativeMultiAudioFallback()
			}
			return err
		}
	}

	session.mu.Lock()
	if !session.closed {
		session.lastAsked = segNum
		session.accessed = time.Now()
	}
	session.mu.Unlock()

	w.Header().Set("Content-Type", contentType)
	w.Header().Set("ETag", segVal.ETag)
	w.Header().Set("Cache-Control", "private, max-age=3600")
	serveReq := r
	if ctx != r.Context() {
		serveReq = r.WithContext(ctx)
	}
	http.ServeContent(w, serveReq, artifact, segVal.ModTime, bytes.NewReader(segVal.Data))
	return nil
}

func nativeMultiAudioInitETag(key hlsruntime.NativeIndexKey, trackKey string, size int, modTime time.Time) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("ma-init|%s|%d|%s|%s|%d|%d|%d",
		key.SourceIdentity, key.VideoStreamIndex, key.TrackMode, trackKey, key.SegmentSeconds, size, modTime.UnixNano())))
	return `"native-ma-init-` + hex.EncodeToString(sum[:8]) + `"`
}

func parseHLSFrameRate(raw string) float64 {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	if numStr, denStr, ok := strings.Cut(raw, "/"); ok {
		num, err1 := strconv.ParseFloat(strings.TrimSpace(numStr), 64)
		den, err2 := strconv.ParseFloat(strings.TrimSpace(denStr), 64)
		if err1 != nil || err2 != nil || den <= 0 || num <= 0 {
			return 0
		}
		return num / den
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil || v <= 0 {
		return 0
	}
	return v
}

func formatNativeAudioRenditionName(stream media.Stream, lang string, pos int) string {
	if title := strings.TrimSpace(stream.Title); title != "" {
		return title
	}
	if lang != "" && !strings.EqualFold(lang, "und") {
		return strings.ToUpper(lang)
	}
	return fmt.Sprintf("Audio %d", pos+1)
}

func hlsNativeMultiAudioQuery(r *http.Request, session *hlsSession) string {
	values := url.Values{
		"PlaySessionId": {session.key.scope.PlaySessionID},
		"MediaSourceId": {session.key.scope.SourceID},
		"DeviceId":      {session.key.scope.DeviceID},
	}
	for name, value := range hlsVideoEncodingQuery(session) {
		values[name] = value
	}
	if ticketAuth, ok := mediaTicketAuthFromContext(r.Context()); ok && ticketAuth.token != "" {
		values.Set(MediaTicketQueryParam, ticketAuth.token)
	} else if token, _, err := parseEmbyCredentials(r); err == nil && token != "" {
		values.Set("api_key", token)
	}
	return values.Encode()
}

type simpleNativeHLSQuery struct {
	deviceID      string
	playSessionID string
	mediaSourceID string
}

// parseSimpleNativeHLSQuery parses common native CMAF HLS segment queries
// containing only unescaped allowlisted keys without allocating a map.
// Returns ok=false for any query with escaping, duplicate keys, or extra keys,
// letting the caller fall back to full hlsValues parsing.
func parseSimpleNativeHLSQuery(raw string) (simpleNativeHLSQuery, bool) {
	if len(raw) > 64*1024 || strings.IndexAny(raw, "%+;") >= 0 {
		return simpleNativeHLSQuery{}, false
	}
	var out simpleNativeHLSQuery
	var seenDevice, seenPlay, seenSource, seenTicket bool
	for rest := raw; rest != ""; {
		var pair string
		if idx := strings.IndexByte(rest, '&'); idx >= 0 {
			pair = rest[:idx]
			rest = rest[idx+1:]
		} else {
			pair = rest
			rest = ""
		}
		if pair == "" {
			continue
		}
		key, val, _ := strings.Cut(pair, "=")
		switch {
		case strings.EqualFold(key, MediaTicketQueryParam):
			if seenTicket {
				return simpleNativeHLSQuery{}, false
			}
			seenTicket = true
		case strings.EqualFold(key, "deviceid"):
			if seenDevice {
				return simpleNativeHLSQuery{}, false
			}
			seenDevice = true
			out.deviceID = val
		case strings.EqualFold(key, "playsessionid"):
			if seenPlay {
				return simpleNativeHLSQuery{}, false
			}
			seenPlay = true
			out.playSessionID = val
		case strings.EqualFold(key, "mediasourceid"):
			if seenSource {
				return simpleNativeHLSQuery{}, false
			}
			seenSource = true
			out.mediaSourceID = val
		default:
			return simpleNativeHLSQuery{}, false
		}
	}
	return out, true
}

func (s *Server) resolveExistingNativeHLSSession(ctx context.Context, r *http.Request) (*hlsSession, error) {
	playlistID := r.PathValue("PlaylistId")
	if hlsStartupID(ctx) == "" {
		if q, ok := parseSimpleNativeHLSQuery(r.URL.RawQuery); ok {
			principal := r.Context().Value(principalKey).(identity.Principal)
			if q.deviceID != "" && !principal.IsApplicationKey() && q.deviceID != principal.Client.DeviceID {
				return nil, library.ErrForbidden
			}
			if playlistID == "" {
				return nil, errHLSRequestInvalid
			}
			session, err := s.hls.find(playlistID, principal, r.PathValue("Id"))
			if err != nil {
				return nil, err
			}
			if session.key.plan.OutputMode != "" {
				return nil, library.ErrNotFound
			}
			if q.playSessionID != "" && q.playSessionID != session.key.scope.PlaySessionID {
				canonical, err := s.library.ResolvePlaybackReference(ctx, playbackOwner(principal), q.playSessionID)
				if err != nil {
					return nil, err
				}
				if canonical != session.key.scope.PlaySessionID {
					return nil, library.ErrNotFound
				}
			}
			if q.mediaSourceID != "" && q.mediaSourceID != session.key.scope.SourceID {
				return nil, library.ErrNotFound
			}
			return session, nil
		}
	}
	values, err := hlsValues(r)
	if err != nil || values["gobyhlsproducerid"] != "" || values["gobyhlswindowgraphid"] != "" {
		return nil, errHLSRequestInvalid
	}
	values["gobyhlsid"] = playlistID
	return s.resolveExistingHLSSession(ctx, r, values)
}

func (s *Server) serveNativeMultiAudioRequest(
	w http.ResponseWriter,
	r *http.Request,
	serve func(work context.Context, session *hlsSession, state *hlsNativeMultiAudioState, openSource func(context.Context) (*os.File, library.MediaFile, func(), error)) error,
) {
	ctx, done, ok := s.beginHLS(w, r)
	if !ok {
		return
	}
	defer done()

	session, err := s.resolveExistingNativeHLSSession(ctx, r)
	if err != nil {
		s.hlsError(w, r, err)
		return
	}

	principal := r.Context().Value(principalKey).(identity.Principal)
	var openSource func(context.Context) (*os.File, library.MediaFile, func(), error)
	getOpenSource := func() func(context.Context) (*os.File, library.MediaFile, func(), error) {
		if openSource == nil {
			openSource = s.openNativeRemuxSource(principal, session)
		}
		return openSource
	}

	work := ctx
	var cancel context.CancelFunc
	var stop func() bool
	ensureSessionLinked := func() {
		if cancel != nil {
			return
		}
		work, cancel = context.WithCancel(ctx)
		stop = context.AfterFunc(session.ctx, cancel)
	}
	defer func() {
		if stop != nil {
			stop()
		}
		if cancel != nil {
			cancel()
		}
	}()

	state := session.getNativeMultiAudio()
	if state == nil {
		ensureSessionLinked()
		var used bool
		state, used, err = s.hls.tryPrepareNativeMultiAudio(work, session, getOpenSource())
		if err != nil {
			if permanentHLSError(err) {
				if errors.Is(err, library.ErrSourceChanged) {
					s.hls.invalidateNativeRemuxSource(nativeRemuxSourceIdentity(session))
				}
				s.retireHLSAuthorizationFailure(work, session)
			}
			s.hlsError(w, r, err)
			return
		}
		if !used || state == nil {
			s.hlsError(w, r, errHLSRequestUnsupported)
			return
		}
	} else if session.ctx.Err() != nil {
		s.hlsError(w, r, transcode.ErrJobNotFound)
		return
	}

	source, authErr := s.authorizeNativeRemuxRequest(work, principal, session)
	if authErr != nil {
		if permanentHLSError(authErr) {
			if errors.Is(authErr, library.ErrSourceChanged) {
				s.hls.invalidateNativeRemuxSource(nativeRemuxSourceIdentity(session))
			}
			s.retireHLSAuthorizationFailure(work, session)
		}
		s.hlsError(w, r, authErr)
		return
	}
	if source.Item.Type == "Audio" {
		s.hlsError(w, r, library.ErrNotFound)
		return
	}

	policyDelivered := false
	if r.Method != http.MethodHead {
		policyContext, release, policyErr := s.acquireHLSArtifactMediaPolicy(work, principal, session)
		if policyErr != nil {
			s.hlsError(w, r, policyErr)
			return
		}
		defer release()
		work = policyContext
		defer func() {
			if work.Err() == nil && policyDelivered {
				s.touchMediaPolicy(work, principal, session.key.scope)
			} else {
				s.failHLSMediaPolicy(work, session)
			}
		}()
	}

	if serveErr := serve(work, session, state, getOpenSource()); serveErr != nil {
		if errors.Is(serveErr, library.ErrSourceChanged) {
			s.hls.invalidateNativeRemuxSource(nativeRemuxSourceIdentity(session))
			s.retireHLSAuthorizationFailure(work, session)
		} else if errors.Is(serveErr, library.ErrForbidden) || errors.Is(serveErr, identity.ErrUnauthorized) {
			s.retireHLSAuthorizationFailure(work, session)
		}
		s.hlsError(w, r, serveErr)
		return
	}
	policyDelivered = true
}

func (s *Server) hlsNativeMultiAudioMaster(w http.ResponseWriter, r *http.Request) {
	s.serveNativeMultiAudioRequest(w, r, func(_ context.Context, session *hlsSession, state *hlsNativeMultiAudioState, _ func(context.Context) (*os.File, library.MediaFile, func(), error)) error {
		return s.hls.serveNativeMultiAudioMaster(w, r, state, hlsNativeMultiAudioQuery(r, session))
	})
}

func (s *Server) hlsNativeMultiAudioTrackPlaylist(w http.ResponseWriter, r *http.Request) {
	trackKey := r.PathValue("Track")
	s.serveNativeMultiAudioRequest(w, r, func(_ context.Context, session *hlsSession, state *hlsNativeMultiAudioState, _ func(context.Context) (*os.File, library.MediaFile, func(), error)) error {
		return s.hls.serveNativeMultiAudioTrackPlaylist(w, r, state, trackKey, hlsNativeMultiAudioQuery(r, session))
	})
}

var (
	headerVideoMP4     = []string{"video/mp4"}
	headerAudioMP4     = []string{"audio/mp4"}
	headerCachePrivate = []string{"private, max-age=3600"}
)

// tryServeNativeMultiAudioArtifactFast serves RAM-cached init.mp4 and
// NativeSegmentRing-hit seg*.m4s responses without allocating a 2-minute
// runtime timer, context.AfterFunc watchers, ResponseController deadline
// syscalls, or source-open closures. Returns handled=false on any cold miss
// or non-trivial state so hlsNativeMultiAudioArtifact falls back to the full
// beginHLS + serveNativeMultiAudioRequest path.
func (s *Server) tryServeNativeMultiAudioArtifactFast(w http.ResponseWriter, r *http.Request, trackKey, artifact string) bool {
	if s.hls == nil || !s.hls.enter() {
		return false
	}
	select {
	case s.hls.slots <- struct{}{}:
	default:
		s.hls.requests.Done()
		w.Header().Set("Retry-After", "2")
		apiError(w, r, http.StatusTooManyRequests, "hls_request_limit", "The HLS request limit has been reached.")
		return true
	}
	released := false
	releaseSlot := func() {
		if !released {
			released = true
			<-s.hls.slots
			s.hls.requests.Done()
		}
	}
	defer releaseSlot()

	reqCtx := r.Context()
	if s.hls.ctx.Err() != nil || reqCtx.Err() != nil {
		return false
	}
	session, err := s.resolveExistingNativeHLSSession(reqCtx, r)
	if err != nil {
		s.hlsError(w, r, err)
		return true
	}
	if session.ctx != nil && session.ctx.Err() != nil {
		s.hlsError(w, r, transcode.ErrJobNotFound)
		return true
	}
	state := session.getNativeMultiAudio()
	if state == nil {
		releaseSlot()
		return false
	}

	principal := reqCtx.Value(principalKey).(identity.Principal)
	source, authErr := s.authorizeNativeRemuxRequest(reqCtx, principal, session)
	if authErr != nil {
		if permanentHLSError(authErr) {
			if errors.Is(authErr, library.ErrSourceChanged) {
				s.hls.invalidateNativeRemuxSource(nativeRemuxSourceIdentity(session))
			}
			s.retireHLSAuthorizationFailure(reqCtx, session)
		}
		s.hlsError(w, r, authErr)
		return true
	}
	if source.Item.Type == "Audio" {
		s.hlsError(w, r, library.ErrNotFound)
		return true
	}

	var (
		contentTypeHdr []string
		etag           string
		modTime        time.Time
		data           []byte
		segNum         int
		isSegment      bool
	)
	if trackKey == nativeMultiAudioVideoTrackKey {
		contentTypeHdr = headerVideoMP4
		if artifact == "init.mp4" {
			etag = state.videoInitETag
			modTime = state.sourceMod
			data = state.videoInit
		} else {
			n, ok := parseNativeRemuxSegmentNumber(artifact)
			if !ok || n < 0 || n >= len(state.segments) {
				s.hlsError(w, r, library.ErrNotFound)
				return true
			}
			segKey := hlsruntime.NativeSegmentKey{
				SourceIdentity:   state.key.SourceIdentity,
				VideoStreamIndex: state.key.VideoStreamIndex,
				AudioStreamIndex: -1,
				TrackMode:        nativeMultiAudioVideoTrackMode,
				SegmentSeconds:   state.key.SegmentSeconds,
				SegmentNumber:    n,
			}
			val, hit := s.hls.nativeSegments.Peek(segKey)
			if !hit {
				releaseSlot()
				return false
			}
			etag = val.ETag
			modTime = val.ModTime
			data = val.Data
			segNum = n
			isSegment = true
		}
	} else {
		pos, ok := state.audioByKey[trackKey]
		if !ok {
			s.hlsError(w, r, library.ErrNotFound)
			return true
		}
		audioTrack := state.audioTracks[pos]
		contentTypeHdr = headerAudioMP4
		if artifact == "init.mp4" {
			etag = audioTrack.initETag
			modTime = state.sourceMod
			data = audioTrack.initSegment
		} else {
			n, ok := parseNativeRemuxSegmentNumber(artifact)
			if !ok || n < 0 || n >= len(state.segments) {
				s.hlsError(w, r, library.ErrNotFound)
				return true
			}
			segTrackMode := audioTrack.segTrackMode
			if segTrackMode == "" {
				segTrackMode = nativeMultiAudioAudioModePrefix + strconv.Itoa(audioTrack.streamIndex)
			}
			segKey := hlsruntime.NativeSegmentKey{
				SourceIdentity:   state.key.SourceIdentity,
				VideoStreamIndex: state.key.VideoStreamIndex,
				AudioStreamIndex: audioTrack.streamIndex,
				TrackMode:        segTrackMode,
				SegmentSeconds:   state.key.SegmentSeconds,
				SegmentNumber:    n,
			}
			val, hit := s.hls.nativeSegments.Peek(segKey)
			if !hit {
				releaseSlot()
				return false
			}
			etag = val.ETag
			modTime = val.ModTime
			data = val.Data
			segNum = n
			isSegment = true
		}
	}

	work := reqCtx
	policyDelivered := false
	if r.Method != http.MethodHead {
		policyContext, releasePolicy, policyErr := s.acquireHLSArtifactMediaPolicy(work, principal, session)
		if policyErr != nil {
			s.hlsError(w, r, policyErr)
			return true
		}
		defer releasePolicy()
		work = policyContext
		defer func() {
			if work.Err() == nil && policyDelivered {
				s.touchMediaPolicy(work, principal, session.key.scope)
			} else {
				s.failHLSMediaPolicy(work, session)
			}
		}()
	}

	if isSegment {
		session.mu.Lock()
		if !session.closed {
			session.lastAsked = segNum
			session.accessed = time.Now()
		}
		session.mu.Unlock()
	}

	hdr := w.Header()
	hdr["Content-Type"] = contentTypeHdr
	hdr["Etag"] = []string{etag}
	hdr["Cache-Control"] = headerCachePrivate
	serveReq := r
	if work != reqCtx {
		serveReq = r.WithContext(work)
	}
	http.ServeContent(w, serveReq, artifact, modTime, bytes.NewReader(data))
	policyDelivered = true
	return true
}

func (s *Server) hlsNativeMultiAudioArtifact(w http.ResponseWriter, r *http.Request) {
	trackKey := r.PathValue("Track")
	artifact := r.PathValue("Artifact")
	if s.tryServeNativeMultiAudioArtifactFast(w, r, trackKey, artifact) {
		return
	}
	s.serveNativeMultiAudioRequest(w, r, func(work context.Context, session *hlsSession, state *hlsNativeMultiAudioState, openSource func(context.Context) (*os.File, library.MediaFile, func(), error)) error {
		return s.hls.serveNativeMultiAudioArtifactWithState(work, w, r, session, state, trackKey, artifact, openSource)
	})
}
