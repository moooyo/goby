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

const nativeRemuxTrackModeMuxed = "muxed"

type nativeRemuxCachedIndex struct {
	container  string
	index      *fmp4.Index
	timeline   transcode.Timeline
	segments   []fmp4.SegmentSpec
	sourceStat os.FileInfo
	sourceSize int64
	sourceMod  time.Time
}

type hlsNativeRemuxState struct {
	key                hlsruntime.NativeIndexKey
	container          string
	index              *fmp4.Index
	initSegment        []byte
	codecs             string
	timeline           transcode.Timeline
	segments           []fmp4.SegmentSpec
	sourceStat         os.FileInfo
	sourceSize         int64
	sourceMod          time.Time
	initETag           string
	multiAudio         *hlsNativeMultiAudioState
	multiAudioFallback bool
}

// nativeRemuxEligible reports whether plan and source media file can be served
// by the zero-FFmpeg pure-Go in-memory CMAF/fMP4 remux pipeline.
func nativeRemuxEligible(plan transcode.Plan, file library.MediaFile) bool {
	if !transcode.IsRemuxPlan(plan) {
		return false
	}
	if plan.HLS.SegmentType != "fmp4" ||
		plan.OutputMode != "" ||
		plan.SourceMode != "" ||
		plan.HLS.RenditionCount != 0 ||
		plan.HLS.Window != (transcode.HLSWindow{}) ||
		transcode.HasHLSSubtitles(plan) ||
		plan.Subtitle.Mode == "burn" {
		return false
	}
	if plan.VideoStreamIndex < 0 && plan.AudioStreamIndex < 0 {
		return false
	}
	if file.Item.Media == nil {
		return false
	}
	if nativeRemuxContainerKind(file) == "" {
		return false
	}

	if plan.VideoStreamIndex >= 0 {
		if plan.VideoCopyCodec != "" && !isSupportedNativeRemuxVideoCodec(plan.VideoCopyCodec) {
			return false
		}
		vStream, ok := findMediaStream(file.Item.Media.Streams, plan.VideoStreamIndex, "video")
		if !ok || vStream.IsAttachedPicture {
			return false
		}
		if streamHasDolbyVision(vStream) {
			return false
		}
		if !isSupportedNativeRemuxVideoCodec(vStream.Codec) {
			return false
		}
	}

	if plan.AudioStreamIndex >= 0 {
		if plan.AudioCopyCodec != "" && !isSupportedNativeRemuxAudioCodec(plan.AudioCopyCodec) {
			return false
		}
		aStream, ok := findMediaStream(file.Item.Media.Streams, plan.AudioStreamIndex, "audio")
		if !ok {
			return false
		}
		if !isSupportedNativeRemuxAudioCodec(aStream.Codec) {
			return false
		}
	}

	return true
}

func nativeRemuxContainerKind(file library.MediaFile) string {
	if file.Item.Media != nil {
		if kind := classifyNativeRemuxContainer(file.Item.Media.Container); kind != "" {
			return kind
		}
	}
	return classifyNativeRemuxContainer(file.Container)
}

func classifyNativeRemuxContainer(raw string) string {
	for _, token := range strings.Split(strings.ToLower(raw), ",") {
		switch strings.TrimSpace(token) {
		case "mp4", "mov", "m4v", "m4a", "fmp4":
			return "mp4"
		case "mkv", "matroska", "webm":
			return "mkv"
		}
	}
	return ""
}

func findMediaStream(streams []media.Stream, index int, codecType string) (media.Stream, bool) {
	for _, stream := range streams {
		if stream.Index == index && strings.EqualFold(stream.CodecType, codecType) {
			return stream, true
		}
	}
	return media.Stream{}, false
}

func streamHasDolbyVision(stream media.Stream) bool {
	if stream.DolbyVision != nil {
		return true
	}
	vr := strings.ToLower(strings.TrimSpace(stream.VideoRange))
	if vr == "dovi" || strings.Contains(vr, "dolby") {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(stream.CodecTagString)) {
	case "dvhe", "dvh1", "dva1", "dvav", "dav1":
		return true
	}
	return false
}

func isSupportedNativeRemuxVideoCodec(codec string) bool {
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "h264", "avc", "avc1", "hevc", "h265", "hvc1", "hev1", "av1", "av01":
		return true
	default:
		return false
	}
}

func isSupportedNativeRemuxAudioCodec(codec string) bool {
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "aac", "opus", "ac3", "ac-3", "eac3", "ec-3", "flac":
		return true
	default:
		return false
	}
}

func sameNativeSourceStat(a, b os.FileInfo) bool {
	if a == nil || b == nil {
		return false
	}
	return a.Size() == b.Size() && a.ModTime().Equal(b.ModTime()) && os.SameFile(a, b)
}

func (session *hlsSession) isNativeRemuxCandidate() bool {
	if session == nil {
		return false
	}
	session.mu.Lock()
	defer session.mu.Unlock()
	if session.closed || session.nativeRemuxFallback {
		return false
	}
	if session.nativeRemux != nil && session.nativeRemux.index != nil {
		return true
	}
	return nativeRemuxEligible(session.key.plan, session.sourceFile)
}

func (session *hlsSession) getNativeRemux() *hlsNativeRemuxState {
	if session == nil {
		return nil
	}
	session.mu.Lock()
	defer session.mu.Unlock()
	if session.closed || session.nativeRemuxFallback || session.nativeRemux == nil || session.nativeRemux.index == nil {
		return nil
	}
	return session.nativeRemux
}

func nativeRemuxSourceIdentity(session *hlsSession) string {
	if session.key.stamp != "" {
		return session.key.stamp
	}
	if session.sourceFile.ETag != "" {
		return session.sourceFile.ETag
	}
	return session.key.scope.ItemID + ":" + session.key.scope.SourceID
}

// tryPrepareNativeRemux attempts to prepare or reuse the pure-Go fMP4 remux
// index and init segment for session via NativeIndexCache. If the container or
// bitstream triggers fmp4.ErrUnsupported (any fmp4.ErrFallback), it marks
// session.nativeRemuxFallback = true and returns (nil, false, nil) so callers
// fall cleanly through to FFmpeg with zero side effects.
func (h *hlsRuntime) tryPrepareNativeRemux(
	ctx context.Context,
	session *hlsSession,
	openSource func(context.Context) (*os.File, library.MediaFile, func(), error),
) (*hlsNativeRemuxState, bool, error) {
	if h == nil || session == nil {
		return nil, false, transcode.ErrJobNotFound
	}
	session.mu.Lock()
	if session.closed {
		session.mu.Unlock()
		return nil, false, transcode.ErrJobNotFound
	}
	if session.nativeRemuxFallback {
		session.mu.Unlock()
		return nil, false, nil
	}
	if session.nativeRemux != nil && session.nativeRemux.index != nil {
		state := session.nativeRemux
		session.mu.Unlock()
		return state, true, nil
	}
	plan := session.key.plan
	sourceFile := session.sourceFile
	if !nativeRemuxEligible(plan, sourceFile) {
		session.nativeRemuxFallback = true
		session.mu.Unlock()
		return nil, false, nil
	}
	session.mu.Unlock()

	container := nativeRemuxContainerKind(sourceFile)
	if container == "" {
		session.mu.Lock()
		session.nativeRemuxFallback = true
		session.mu.Unlock()
		return nil, false, nil
	}

	segSeconds := plan.SegmentSeconds
	if segSeconds <= 0 {
		segSeconds = 4
	}
	key := hlsruntime.NativeIndexKey{
		SourceIdentity:   nativeRemuxSourceIdentity(session),
		VideoStreamIndex: plan.VideoStreamIndex,
		AudioStreamIndex: plan.AudioStreamIndex,
		TrackMode:        nativeRemuxTrackModeMuxed,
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
		if mf.Item.Media != nil && !nativeRemuxEligible(plan, mf) {
			return hlsruntime.NativeIndexValue{}, fmp4.ErrFallback{Reason: "ineligible_source"}
		}
		loadContainer := nativeRemuxContainerKind(mf)
		if loadContainer == "" {
			loadContainer = container
		}

		beforeStat, statErr := f.Stat()
		if statErr != nil {
			return hlsruntime.NativeIndexValue{}, statErr
		}

		var idx *fmp4.Index
		var idxErr error
		switch loadContainer {
		case "mp4":
			idx, idxErr = fmp4.IndexMP4(f, beforeStat.Size(), plan.VideoStreamIndex, plan.AudioStreamIndex)
		case "mkv":
			idx, idxErr = fmp4.IndexMKV(f, beforeStat.Size(), plan.VideoStreamIndex, plan.AudioStreamIndex)
		default:
			idxErr = fmp4.ErrFallback{Reason: "unsupported_container"}
		}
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

		tracks := idx.Tracks()
		initSeg, initErr := fmp4.BuildInitSegment(tracks)
		if initErr != nil {
			return hlsruntime.NativeIndexValue{}, initErr
		}

		codecsList := make([]string, 0, len(tracks))
		for _, tr := range tracks {
			if cs, csErr := fmp4.CodecString(tr); csErr == nil && cs != "" {
				codecsList = append(codecsList, cs)
			}
		}

		timeline, specs, tlErr := buildNativeRemuxTimeline(idx, plan, segSeconds)
		if tlErr != nil {
			return hlsruntime.NativeIndexValue{}, tlErr
		}

		cached := &nativeRemuxCachedIndex{
			container:  loadContainer,
			index:      idx,
			timeline:   timeline,
			segments:   specs,
			sourceStat: afterStat,
			sourceSize: afterStat.Size(),
			sourceMod:  afterStat.ModTime(),
		}
		byteSize := idx.MemoryBytes() + int64(len(initSeg)) + int64(len(specs)*48) + 256
		return hlsruntime.NativeIndexValue{
			Index:       cached,
			InitSegment: initSeg,
			Codecs:      strings.Join(codecsList, ","),
			ByteSize:    byteSize,
			ModTime:     afterStat.ModTime(),
		}, nil
	})
	if err != nil {
		if errors.Is(err, fmp4.ErrUnsupported) {
			session.mu.Lock()
			session.nativeRemuxFallback = true
			session.mu.Unlock()
			return nil, false, nil
		}
		if errors.Is(err, library.ErrSourceChanged) {
			h.invalidateNativeRemuxSource(key.SourceIdentity)
		}
		return nil, false, err
	}

	cached, ok := val.Index.(*nativeRemuxCachedIndex)
	if !ok || cached == nil || cached.index == nil || len(cached.segments) == 0 || len(val.InitSegment) == 0 {
		session.mu.Lock()
		session.nativeRemuxFallback = true
		session.mu.Unlock()
		return nil, false, nil
	}

	state := &hlsNativeRemuxState{
		key:         key,
		container:   cached.container,
		index:       cached.index,
		initSegment: val.InitSegment,
		codecs:      val.Codecs,
		timeline:    cached.timeline,
		segments:    cached.segments,
		sourceStat:  cached.sourceStat,
		sourceSize:  cached.sourceSize,
		sourceMod:   cached.sourceMod,
		initETag:    nativeRemuxInitETag(key, len(val.InitSegment), val.ModTime),
	}

	session.mu.Lock()
	if session.closed {
		session.mu.Unlock()
		return nil, false, transcode.ErrJobNotFound
	}
	if session.nativeRemuxFallback {
		session.mu.Unlock()
		return nil, false, nil
	}
	if session.nativeRemux == nil {
		session.nativeRemux = state
		tl := cached.timeline
		session.timeline = &tl
	} else if session.nativeRemux.index == nil {
		state.multiAudio = session.nativeRemux.multiAudio
		state.multiAudioFallback = session.nativeRemux.multiAudioFallback
		session.nativeRemux = state
		if session.timeline == nil {
			tl := cached.timeline
			session.timeline = &tl
		}
	}
	result := session.nativeRemux
	session.mu.Unlock()
	return result, true, nil
}

func buildNativeRemuxTimeline(idx *fmp4.Index, plan transcode.Plan, segSeconds int) (transcode.Timeline, []fmp4.SegmentSpec, error) {
	if idx == nil {
		return transcode.Timeline{}, nil, fmp4.ErrFallback{Reason: "nil_index"}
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

	if idx.VideoTrack == nil {
		timeline, err := transcode.BuildTimeline(durationTicks, segSeconds, nil, false)
		if err != nil {
			return transcode.Timeline{}, nil, fmp4.ErrFallback{Reason: "audio_timeline_failed"}
		}
		specs := make([]fmp4.SegmentSpec, len(timeline.Segments))
		for i, seg := range timeline.Segments {
			specs[i] = fmp4.SegmentSpec{
				StartTicks: seg.StartTicks,
				EndTicks:   seg.StartTicks + seg.DurationTicks,
			}
		}
		return timeline, specs, nil
	}

	if len(idx.Keyframes) == 0 {
		return transcode.Timeline{}, nil, fmp4.ErrFallback{Reason: "no_video_keyframes"}
	}

	// Collect strictly increasing keyframes in [0, durationTicks) alongside their
	// original index in idx.Keyframes so every timeline boundary maps back to its
	// exact sample/cue index.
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

	// Discover totalVideoSamples for MP4 via idx.Segments so the final segment
	// has an explicit [StartVideoSample, EndVideoSample) span.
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

// renderNativeRemuxPlaylist renders a valid HLS v7 VOD fMP4 media playlist
// referencing init.mp4 and seg{N}.m4s with optional query string.
func renderNativeRemuxPlaylist(state *hlsNativeRemuxState, query string) string {
	return renderNativeRemuxPlaylistWithBase(state, "", query, 0)
}

func renderNativeRemuxPlaylistWithBase(state *hlsNativeRemuxState, basePath, query string, startTicks int64) string {
	if state == nil || len(state.timeline.Segments) == 0 {
		return ""
	}
	targetDuration := state.timeline.TargetDuration
	if targetDuration < 1 {
		targetDuration = 1
	}
	suffix := ""
	if q := strings.TrimPrefix(query, "?"); q != "" {
		suffix = "?" + q
	}

	var b strings.Builder
	fmt.Fprintf(&b, "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:%d\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-PLAYLIST-TYPE:VOD\n#EXT-X-INDEPENDENT-SEGMENTS\n", targetDuration)
	if startTicks > 0 {
		fmt.Fprintf(&b, "#EXT-X-START:TIME-OFFSET=%d.%07d,PRECISE=YES\n", startTicks/media.TicksPerSecond, startTicks%media.TicksPerSecond)
	}
	fmt.Fprintf(&b, "#EXT-X-MAP:URI=\"%sinit.mp4%s\"\n", basePath, suffix)
	for _, seg := range state.timeline.Segments {
		fmt.Fprintf(&b, "#EXTINF:%d.%07d,\n%sseg%d.m4s%s\n",
			seg.DurationTicks/media.TicksPerSecond,
			seg.DurationTicks%media.TicksPerSecond,
			basePath,
			seg.Number,
			suffix,
		)
	}
	b.WriteString("#EXT-X-ENDLIST\n")
	return b.String()
}

func parseNativeRemuxSegmentNumber(artifactName string) (int, bool) {
	var raw string
	switch {
	case strings.HasPrefix(artifactName, "segment-") && strings.HasSuffix(artifactName, ".m4s"):
		raw = strings.TrimSuffix(strings.TrimPrefix(artifactName, "segment-"), ".m4s")
	case strings.HasPrefix(artifactName, "seg") && strings.HasSuffix(artifactName, ".m4s"):
		raw = strings.TrimSuffix(strings.TrimPrefix(artifactName, "seg"), ".m4s")
	default:
		return 0, false
	}
	if raw == "" || len(raw) > 10 {
		return 0, false
	}
	for _, ch := range raw {
		if ch < '0' || ch > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

func isNativeRemuxArtifactName(name string) bool {
	if name == "main.m3u8" || name == "init.mp4" {
		return true
	}
	_, ok := parseNativeRemuxSegmentNumber(name)
	return ok
}

func nativeRemuxInitETag(key hlsruntime.NativeIndexKey, size int, modTime time.Time) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("init|%s|%d|%d|%s|%d|%d|%d",
		key.SourceIdentity, key.VideoStreamIndex, key.AudioStreamIndex, key.TrackMode, key.SegmentSeconds, size, modTime.UnixNano())))
	return `"native-init-` + hex.EncodeToString(sum[:8]) + `"`
}

func nativeRemuxSegmentETag(key hlsruntime.NativeSegmentKey, size int, modTime time.Time) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("seg|%s|%d|%d|%s|%d|%d|%d|%d",
		key.SourceIdentity, key.VideoStreamIndex, key.AudioStreamIndex, key.TrackMode, key.SegmentSeconds, key.SegmentNumber, size, modTime.UnixNano())))
	return `"native-seg-` + hex.EncodeToString(sum[:8]) + `"`
}

// serveNativeRemuxArtifact serves init.mp4 or a CMAF media segment (seg{N}.m4s
// or segment-{N}.m4s) directly from RAM, using NativeSegmentRing on segment
// requests and revalidating source Stat before and after reading.
func (h *hlsRuntime) serveNativeRemuxArtifact(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	session *hlsSession,
	artifactName string,
	openSource func(context.Context) (*os.File, library.MediaFile, func(), error),
) error {
	if h == nil || session == nil {
		return transcode.ErrJobNotFound
	}
	session.mu.Lock()
	if session.closed {
		session.mu.Unlock()
		return transcode.ErrJobNotFound
	}
	state := session.nativeRemux
	session.accessed = time.Now()
	session.mu.Unlock()
	if state == nil || state.index == nil {
		return transcode.ErrJobNotFound
	}

	contentType := "video/mp4"
	if session.key.plan.VideoStreamIndex < 0 {
		contentType = "audio/mp4"
	}

	if artifactName == "init.mp4" {
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("ETag", state.initETag)
		w.Header().Set("Cache-Control", "private, max-age=3600")
		http.ServeContent(w, r.WithContext(ctx), "init.mp4", state.sourceMod, bytes.NewReader(state.initSegment))
		return nil
	}

	segNum, ok := parseNativeRemuxSegmentNumber(artifactName)
	if !ok || segNum < 0 || segNum >= len(state.segments) {
		return library.ErrNotFound
	}

	segKey := hlsruntime.NativeSegmentKey{
		SourceIdentity:   state.key.SourceIdentity,
		VideoStreamIndex: state.key.VideoStreamIndex,
		AudioStreamIndex: state.key.AudioStreamIndex,
		TrackMode:        state.key.TrackMode,
		SegmentSeconds:   state.key.SegmentSeconds,
		SegmentNumber:    segNum,
	}
	segSpec := state.segments[segNum]

	segVal, _, err := h.nativeSegments.GetOrBuild(ctx, segKey, func(buildCtx context.Context) (hlsruntime.NativeSegmentValue, error) {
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

		tracks, readErr := state.index.ReadSegment(f, segSpec)
		if readErr != nil {
			return hlsruntime.NativeSegmentValue{}, readErr
		}
		segBytes, muxErr := fmp4.BuildMediaSegment(uint32(segNum+1), tracks)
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
			session.mu.Lock()
			session.nativeRemux = nil
			session.mu.Unlock()
		} else if errors.Is(err, fmp4.ErrUnsupported) {
			session.mu.Lock()
			session.nativeRemuxFallback = true
			session.nativeRemux = nil
			session.mu.Unlock()
		}
		return err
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
	http.ServeContent(w, r.WithContext(ctx), artifactName, segVal.ModTime, bytes.NewReader(segVal.Data))
	return nil
}

func hlsNativeRemuxQuery(session *hlsSession, token string, start int64) string {
	values := url.Values{
		"GobyHlsId":      {session.id},
		"PlaySessionId":  {session.key.scope.PlaySessionID},
		"MediaSourceId":  {session.key.scope.SourceID},
		"DeviceId":       {session.key.scope.DeviceID},
		"StartTimeTicks": {strconv.FormatInt(start, 10)},
	}
	applyHLSAuthQuery(values, token)
	for name, value := range hlsVideoEncodingQuery(session) {
		values[name] = value
	}
	return values.Encode()
}

func (s *Server) openNativeRemuxSource(principal identity.Principal, session *hlsSession) func(context.Context) (*os.File, library.MediaFile, func(), error) {
	return func(loadCtx context.Context) (*os.File, library.MediaFile, func(), error) {
		loan, source, err := s.hls.authorizePlaybackSource(loadCtx, principal, session)
		if err != nil {
			return nil, library.MediaFile{}, nil, err
		}
		return loan.file, source, func() { _ = loan.close() }, nil
	}
}

func (s *Server) authorizeNativeRemuxRequest(ctx context.Context, principal identity.Principal, session *hlsSession) (library.MediaFile, error) {
	if s.hls.verifyCached != nil {
		return s.hls.verifyCached(ctx, principal, session.key.scope, session.key.stamp, session.key.plan, session.sourceFile)
	}
	if s.hls.verify != nil {
		f, source, err := s.hls.verify(ctx, principal, session.key.scope, session.key.stamp, session.key.plan)
		if f != nil {
			_ = f.Close()
		}
		return source, err
	}
	f, source, err := s.authorizeHLS(ctx, principal, session.key.scope, session.key.stamp, session.key.plan)
	if f != nil {
		_ = f.Close()
	}
	return source, err
}

type hlsTicketManifestWriter struct {
	dst    http.ResponseWriter
	header http.Header
	status int
	buf    bytes.Buffer
}

func (w *hlsTicketManifestWriter) Header() http.Header         { return w.header }
func (w *hlsTicketManifestWriter) Unwrap() http.ResponseWriter { return w.dst }
func (w *hlsTicketManifestWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
}
func (w *hlsTicketManifestWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.buf.Write(p)
}

func rewriteEmptyAPIKeyToMediaTicket(body []byte, ticket string) []byte {
	escaped := MediaTicketQueryParam + "=" + url.QueryEscape(ticket)
	s := string(body)
	var b strings.Builder
	b.Grow(len(s) + 64)
	for i := 0; i < len(s); {
		if strings.HasPrefix(s[i:], "api_key=") {
			prevOK := i > 0 && (s[i-1] == '?' || s[i-1] == '&')
			end := i + len("api_key=")
			nextOK := end == len(s) || s[end] == '&' || s[end] == '"' || s[end] == '\n' || s[end] == '\r'
			if prevOK && nextOK {
				b.WriteString(escaped)
				i = end
				continue
			}
		}
		b.WriteByte(s[i])
		i++
	}
	return []byte(b.String())
}

func (s *Server) hlsArtifactWithNativeRemux(audioOnly bool) http.HandlerFunc {
	fallback := s.hlsArtifact(audioOnly)
	return func(w http.ResponseWriter, r *http.Request) {
		if s.tryServeNativeRemuxArtifact(w, r, audioOnly) {
			return
		}
		if r.Method != http.MethodHead && strings.HasSuffix(r.PathValue("Artifact"), ".m3u8") {
			if ticketAuth, ok := mediaTicketAuthFromContext(r.Context()); ok && ticketAuth.token != "" {
				capture := &hlsTicketManifestWriter{dst: w, header: make(http.Header)}
				fallback(capture, r)
				if capture.status == 0 {
					return
				}
				body := capture.buf.Bytes()
				if capture.status == http.StatusOK && strings.Contains(strings.ToLower(capture.header.Get("Content-Type")), "mpegurl") {
					body = rewriteEmptyAPIKeyToMediaTicket(body, ticketAuth.token)
					capture.header.Set("Content-Length", strconv.Itoa(len(body)))
				}
				for k, vals := range capture.header {
					w.Header()[k] = vals
				}
				w.WriteHeader(capture.status)
				_, _ = w.Write(body)
				return
			}
		}
		fallback(w, r)
	}
}

func (s *Server) tryServeNativeRemuxArtifact(w http.ResponseWriter, r *http.Request, audioOnly bool) bool {
	if s.hls == nil {
		return false
	}
	name := r.PathValue("Artifact")
	if !isNativeRemuxArtifactName(name) {
		return false
	}
	values, err := hlsValues(r)
	if err != nil || values["gobyhlsproducerid"] != "" || values["gobyhlswindowgraphid"] != "" {
		return false
	}
	values["gobyhlsid"] = r.PathValue("PlaylistId")
	session, err := s.resolveExistingHLSSession(r.Context(), r, values)
	if err != nil || !session.isNativeRemuxCandidate() {
		return false
	}

	ctx, done, ok := s.beginHLS(w, r)
	if !ok {
		return true
	}
	if !audioOnly && name == "main.m3u8" {
		ctx, err = bindHLSStartupURL(ctx, values, r.PathValue("PlaylistId"))
		if err != nil {
			done()
			s.hlsError(w, r, err)
			return true
		}
		if startup := hlsStartupID(ctx); startup != "" {
			if err := session.checkStartupURL(startup, values); err != nil {
				done()
				s.hlsError(w, r, err)
				return true
			}
		}
	}

	principal := r.Context().Value(principalKey).(identity.Principal)
	openSource := s.openNativeRemuxSource(principal, session)

	work, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(session.ctx, cancel)

	state := session.getNativeRemux()
	if state == nil {
		var usedNative bool
		state, usedNative, err = s.hls.tryPrepareNativeRemux(work, session, openSource)
		if err != nil {
			stop()
			cancel()
			done()
			if permanentHLSError(err) {
				if errors.Is(err, library.ErrSourceChanged) {
					s.hls.invalidateNativeRemuxSource(session.key.stamp)
				}
				s.retireHLSAuthorizationFailure(ctx, session)
			}
			if name == "main.m3u8" {
				s.logPlaybackFailure(ctx, "hls_media_manifest", err)
			}
			s.hlsError(w, r, err)
			return true
		}
		if !usedNative || state == nil {
			stop()
			cancel()
			done()
			return false
		}
	}
	defer func() {
		stop()
		cancel()
		done()
	}()

	source, authErr := s.authorizeNativeRemuxRequest(work, principal, session)
	if authErr != nil {
		if permanentHLSError(authErr) {
			if errors.Is(authErr, library.ErrSourceChanged) {
				s.hls.invalidateNativeRemuxSource(session.key.stamp)
			}
			s.retireHLSAuthorizationFailure(work, session)
		}
		if name == "main.m3u8" {
			s.logPlaybackFailure(work, "hls_source", authErr)
		}
		s.hlsError(w, r, authErr)
		return true
	}
	if (source.Item.Type == "Audio") != audioOnly {
		s.hlsError(w, r, library.ErrNotFound)
		return true
	}
	start, startErr := hlsStart(values, session.startHint, session.key.plan.DurationTicks)
	if startErr != nil {
		s.hlsError(w, r, startErr)
		return true
	}
	if id := hlsStartupID(work); id != "" && !session.hasStartupAttempt(id) {
		s.hlsError(w, r, library.ErrNotFound)
		return true
	}

	policyDelivered := false
	if r.Method != http.MethodHead {
		policyContext, release, policyErr := s.acquireHLSArtifactMediaPolicy(work, principal, session)
		if policyErr != nil {
			s.hlsError(w, r, policyErr)
			return true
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

	if name == "main.m3u8" {
		resource := "Videos"
		if audioOnly {
			resource = "Audio"
		}
		token := hlsRequestAuthToken(r)
		basePath := "/emby/" + resource + "/" + url.PathEscape(session.key.scope.ItemID) + "/hls2/" + session.id + "/"
		body := []byte(renderNativeRemuxPlaylistWithBase(state, basePath, hlsNativeRemuxQuery(session, token, start), start))
		policyDelivered = true
		writeGeneratedHLSManifest(w, r, body)
		return true
	}

	if serveErr := s.hls.serveNativeRemuxArtifact(work, w, r, session, name, openSource); serveErr != nil {
		if permanentHLSError(serveErr) {
			if errors.Is(serveErr, library.ErrSourceChanged) {
				s.hls.invalidateNativeRemuxSource(session.key.stamp)
			}
			s.retireHLSAuthorizationFailure(work, session)
		}
		s.hlsError(w, r, serveErr)
		return true
	}
	policyDelivered = true
	return true
}
