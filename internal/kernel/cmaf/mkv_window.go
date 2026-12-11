package cmaf

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"sort"
	"strings"
)

const (
	defaultSubtitleCueDurationMS int64 = 2_000
	mkvWindowCopyChunkBytes      int64 = 256 << 10
)

// MKVWindowSpan describes the cue-aligned raw Matroska Cluster range covering
// a requested presentation time window [startMS, endMS).
type MKVWindowSpan struct {
	StartCue    int
	EndCue      int // exclusive cue index (len(cues) means through last cluster)
	StartMS     int64
	PreRollMS   int64
	StartOffset int64
	EndOffset   int64
}

// ResolveMKVWindowSpan computes the keyframe-aligned cue and byte span covering [startMS, endMS).
func ResolveMKVWindowSpan(idx *MultiAudioIndex, startMS, endMS int64) (MKVWindowSpan, error) {
	return ResolveMKVWindowSpanWithExtraCues(idx, startMS, endMS, 0)
}

// ResolveMKVWindowSpanWithExtraCues computes the cue/byte span for [startMS, endMS),
// backing up by up to extraLeadingCues preceding CuePoints (clamped to 0) for subtitle burn-in.
func ResolveMKVWindowSpanWithExtraCues(idx *MultiAudioIndex, startMS, endMS int64, extraLeadingCues int) (MKVWindowSpan, error) {
	if idx == nil || idx.Container != "mkv" || idx.mkv == nil {
		return MKVWindowSpan{}, ErrFallback{Reason: "mkv_not_indexed"}
	}
	m := idx.mkv
	if len(m.cues) == 0 {
		return MKVWindowSpan{}, ErrFallback{Reason: "mkv_no_cues"}
	}
	if len(m.rawHeader) == 0 {
		return MKVWindowSpan{}, ErrFallback{Reason: "mkv_missing_raw_header"}
	}
	startMS = max(startMS, 0)
	extraLeadingCues = max(extraLeadingCues, 0)

	startCue := max(sort.Search(len(m.cues), func(i int) bool { return m.cues[i].timeMS > startMS })-1-extraLeadingCues, 0)

	endCue := len(m.cues)
	if endMS > 0 {
		cand := max(sort.Search(len(m.cues), func(i int) bool { return m.cues[i].timeMS >= endMS }), startCue+1)
		if cand < len(m.cues) {
			endCue = cand
		}
	}

	actualStartMS := m.cues[startCue].timeMS
	preRollMS := max(startMS-actualStartMS, 0)
	startOff, endOff := m.cues[startCue].clusterOffset, m.segEndOffset
	if endCue < len(m.cues) {
		endOff = m.cues[endCue].clusterOffset
	}
	return MKVWindowSpan{
		StartCue: startCue, EndCue: endCue, StartMS: actualStartMS,
		PreRollMS: preRollMS, StartOffset: startOff, EndOffset: endOff,
	}, nil
}

// WriteMKVRawWindow writes a self-contained Matroska stream (raw header + Cluster spans) for [startMS, endMS).
func WriteMKVRawWindow(ctx context.Context, r io.ReaderAt, idx *MultiAudioIndex, startMS, endMS int64, w io.Writer) error {
	return WriteMKVRawWindowWithExtraCues(ctx, r, idx, startMS, endMS, 0, w)
}

// WriteMKVRawWindowWithExtraCues writes a self-contained Matroska stream backing up extraLeadingCues CuePoints.
func WriteMKVRawWindowWithExtraCues(ctx context.Context, r io.ReaderAt, idx *MultiAudioIndex, startMS, endMS int64, extraLeadingCues int, w io.Writer) error {
	if r == nil || w == nil {
		return ErrFallback{Reason: "nil_index_or_reader"}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	span, err := ResolveMKVWindowSpanWithExtraCues(idx, startMS, endMS, extraLeadingCues)
	if err != nil {
		return err
	}
	m := idx.mkv

	if _, err := w.Write(m.rawHeader); err != nil {
		return err
	}

	for cueIdx := span.StartCue; cueIdx < span.EndCue; cueIdx++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		spanStart := m.cues[cueIdx].clusterOffset
		spanEnd := m.segEndOffset
		isLastCue := cueIdx+1 >= len(m.cues)
		if !isLastCue && m.cues[cueIdx+1].clusterOffset > spanStart {
			spanEnd = m.cues[cueIdx+1].clusterOffset
		}
		if spanEnd <= spanStart {
			continue
		}

		spanLen := spanEnd - spanStart
		if spanLen <= mkvClusterSingleReadCap {
			buf := make([]byte, spanLen)
			if _, err := readFullAt(r, buf, spanStart); err != nil {
				return err
			}
			writeBytes := buf
			if isLastCue {
				// Trim trailing non-Cluster top-level elements (Cues, Tags, SeekHead, etc.)
				// whose byte offsets belong to the original un-sliced file.
				writeBytes = trimTrailingNonClusters(buf)
			}
			if len(writeBytes) > 0 {
				if _, err := w.Write(writeBytes); err != nil {
					return err
				}
			}
			continue
		}

		// Large cue span (>8 MiB): stream top-level Cluster elements in bounded chunks.
		if err := streamRawMKVClusters(ctx, r, spanStart, spanEnd, w); err != nil {
			return err
		}
	}
	return nil
}

func trimTrailingNonClusters(buf []byte) []byte {
	pos := 0
	for pos < len(buf) {
		elID, elSize, hdrLen, unknown, ok := readEBMLHeader(buf, pos)
		if !ok {
			break
		}
		if elID == mkvIDCluster {
			if unknown || elSize < 0 {
				// Scan forward inside unknown-size cluster until any trailing top-level ID.
				endPos := findUnknownClusterEnd(buf, pos+hdrLen)
				pos = endPos
				continue
			}
			next := pos + hdrLen + int(elSize)
			if next > len(buf) {
				return buf
			}
			pos = next
			continue
		}
		if (elID == mkvIDVoid || elID == mkvIDCRC32) && !unknown && elSize >= 0 && pos+hdrLen+int(elSize) <= len(buf) {
			pos += hdrLen + int(elSize)
			continue
		}
		// Hit trailing Cues / Tags / Chapters / SeekHead / Attachments.
		return buf[:pos]
	}
	return buf[:pos]
}

func findUnknownClusterEnd(buf []byte, start int) int {
	pos := start
	for pos < len(buf) {
		cid, csz, chl, cunk, ok := readEBMLHeader(buf, pos)
		if !ok {
			return len(buf)
		}
		if isMKVTopLevelID(cid) {
			return pos
		}
		if cunk || csz < 0 || pos+chl+int(csz) > len(buf) {
			return len(buf)
		}
		pos += chl + int(csz)
	}
	return len(buf)
}

func streamRawMKVClusters(ctx context.Context, r io.ReaderAt, spanStart, spanEnd int64, w io.Writer) error {
	copyBuf := make([]byte, mkvWindowCopyChunkBytes)
	off := spanStart
	for off < spanEnd {
		if err := ctx.Err(); err != nil {
			return err
		}
		elID, elSize, hdrLen, unknown, ok := readEBMLHeaderAt(r, spanEnd, nil, off)
		if !ok {
			break
		}
		if elID == mkvIDVoid || elID == mkvIDCRC32 {
			if !unknown && elSize >= 0 {
				off += int64(hdrLen) + elSize
				continue
			}
			break
		}
		if elID != mkvIDCluster {
			break
		}
		elemEnd := spanEnd
		if !unknown && elSize >= 0 && off+int64(hdrLen)+elSize < elemEnd {
			elemEnd = off + int64(hdrLen) + elSize
		}
		cur := off
		for cur < elemEnd {
			if err := ctx.Err(); err != nil {
				return err
			}
			chunk := min(elemEnd-cur, int64(len(copyBuf)))
			if _, err := readFullAt(r, copyBuf[:chunk], cur); err != nil {
				return err
			}
			if _, err := w.Write(copyBuf[:chunk]); err != nil {
				return err
			}
			cur += chunk
		}
		off = elemEnd
	}
	return nil
}

// ExtractMKVTextSubtitles extracts decoded text subtitle cues for trackNumber
// directly from Matroska clusters covering [startMS, endMS) without spawning
// FFmpeg. Passing startMS <= 0 and endMS <= 0 extracts all cues in the file.
// Supports S_TEXT/UTF8 (SRT), S_TEXT/ASCII, S_TEXT/WEBVTT, S_TEXT/ASS, and
// S_TEXT/SSA tracks.
func ExtractMKVTextSubtitles(
	r io.ReaderAt,
	idx *MultiAudioIndex,
	trackNumber uint64,
	startMS, endMS int64,
) ([]SubtitleCue, error) {
	if r == nil || idx == nil || idx.Container != "mkv" || idx.mkv == nil {
		return nil, ErrFallback{Reason: "mkv_not_indexed"}
	}
	m := idx.mkv
	if len(m.cues) == 0 {
		return nil, ErrFallback{Reason: "mkv_no_cues"}
	}

	var (
		subTrack SubtitleTrack
		found    bool
	)
	for _, st := range idx.SubtitleTracks {
		if st.TrackNumber == trackNumber {
			subTrack = st
			found = true
			break
		}
	}
	if !found {
		return nil, ErrFallback{Reason: "mkv_subtitle_track_not_found"}
	}
	if !subTrack.IsText() {
		return nil, ErrFallback{Reason: "mkv_subtitle_not_text"}
	}

	startCue := 0
	endCue := len(m.cues)
	if startMS > 0 {
		pos := sort.Search(len(m.cues), func(i int) bool {
			return m.cues[i].timeMS > startMS
		}) - 1
		if pos > 0 {
			// Back up one cue so subtitles starting before startMS and overlapping
			// into [startMS, endMS) are captured.
			startCue = pos - 1
		}
	}
	if endMS > 0 {
		cand := sort.Search(len(m.cues), func(i int) bool {
			return m.cues[i].timeMS >= endMS
		})
		if cand < endCue {
			endCue = cand
			if endCue <= startCue {
				endCue = min(len(m.cues), startCue+1)
			}
		}
	}

	type rawSubCue struct {
		startMS int64
		endMS   int64
		hasDur  bool
		text    string
	}
	var rawCues []rawSubCue

	addBlock := func(blk MKVDecodedBlock, clusterTS int64, blockDur uint64) {
		if blk.TrackNumber != trackNumber {
			return
		}
		baseNs := (clusterTS + int64(blk.RelativeTS)) * int64(m.timestampScale)
		cueStartMS := nsToMS(baseNs)
		if cueStartMS < 0 {
			cueStartMS = 0
		}

		var durMS int64
		hasDur := false
		if blockDur > 0 {
			durMS = nsToMS(int64(blockDur) * int64(m.timestampScale))
			hasDur = true
		} else if subTrack.DefaultDurationNs > 0 {
			durMS = nsToMS(int64(subTrack.DefaultDurationNs))
			hasDur = true
		} else {
			durMS = defaultSubtitleCueDurationMS
		}
		if durMS < 0 {
			durMS = 0
		}

		for _, frame := range blk.Frames {
			text := strings.TrimRight(string(bytes.TrimRight(frame, "\x00")), "\r\n")
			if strings.TrimSpace(text) == "" {
				continue
			}
			rawCues = append(rawCues, rawSubCue{
				startMS: cueStartMS,
				endMS:   cueStartMS + durMS,
				hasDur:  hasDur,
				text:    text,
			})
		}
	}

	onClusterTS := func(clusterTS int64) bool {
		return endMS > 0 && mkvTimeToMS(clusterTS, m.timestampScale) >= endMS
	}
	onBlock := func(blk MKVDecodedBlock, clusterTS int64, blockDur uint64, _ int64) bool {
		addBlock(blk, clusterTS, blockDur)
		return false
	}

	for cueIdx := startCue; cueIdx < endCue; cueIdx++ {
		spanStart := m.cues[cueIdx].clusterOffset
		spanEnd := m.segEndOffset
		if cueIdx+1 < len(m.cues) && m.cues[cueIdx+1].clusterOffset > spanStart {
			spanEnd = m.cues[cueIdx+1].clusterOffset
		}
		if spanEnd <= spanStart {
			continue
		}
		stopped, err := walkMKVClusterSpan(r, spanStart, spanEnd, m.segEndOffset, onClusterTS, onBlock)
		if err != nil {
			return nil, err
		}
		if stopped {
			break
		}
	}

	sort.SliceStable(rawCues, func(i, j int) bool {
		if rawCues[i].startMS != rawCues[j].startMS {
			return rawCues[i].startMS < rawCues[j].startMS
		}
		return rawCues[i].endMS < rawCues[j].endMS
	})

	// Clamp fallback durations for SimpleBlock cues without BlockDuration so they
	// do not overlap the following cue.
	for i := 0; i+1 < len(rawCues); i++ {
		if !rawCues[i].hasDur && rawCues[i].endMS > rawCues[i+1].startMS && rawCues[i+1].startMS > rawCues[i].startMS {
			rawCues[i].endMS = rawCues[i+1].startMS
		}
	}

	cues := make([]SubtitleCue, 0, len(rawCues))
	for _, rc := range rawCues {
		if endMS > 0 {
			if rc.endMS <= startMS || rc.startMS >= endMS {
				continue
			}
		} else if startMS > 0 && rc.endMS <= startMS {
			continue
		}
		cues = append(cues, SubtitleCue{
			StartMS: rc.startMS,
			EndMS:   rc.endMS,
			Text:    rc.text,
		})
	}
	return cues, nil
}

func normalizeCuePlainText(text string, isASS bool) string {
	if isASS {
		return strings.TrimSpace(extractMKVASSTextForPlain(text))
	}
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	return strings.TrimSpace(text)
}

// RenderWebVTT renders extracted MKV SubtitleCues as a UTF-8 WebVTT document.
// For S_TEXT/ASS and S_TEXT/SSA tracks, Matroska ASS block fields and override
// tags are stripped cleanly into WebVTT cue text.
func RenderWebVTT(cues []SubtitleCue, codecID string) []byte {
	var sb strings.Builder
	sb.WriteString("WEBVTT\n\n")
	isASS := isMKVASSCodecID(codecID)
	for _, cue := range cues {
		text := normalizeCuePlainText(cue.Text, isASS)
		if text == "" {
			continue
		}
		endMS := cue.EndMS
		if endMS <= cue.StartMS {
			endMS = cue.StartMS + defaultSubtitleCueDurationMS
		}
		fmt.Fprintf(&sb, "%s --> %s\n%s\n\n", formatVTTTime(cue.StartMS), formatVTTTime(endMS), text)
	}
	return []byte(sb.String())
}

// RenderSRT renders extracted MKV SubtitleCues as a UTF-8 SubRip (.srt) document.
func RenderSRT(cues []SubtitleCue, codecID string) []byte {
	var sb strings.Builder
	isASS := isMKVASSCodecID(codecID)
	seq := 1
	for _, cue := range cues {
		text := normalizeCuePlainText(cue.Text, isASS)
		if text == "" {
			continue
		}
		endMS := cue.EndMS
		if endMS <= cue.StartMS {
			endMS = cue.StartMS + defaultSubtitleCueDurationMS
		}
		fmt.Fprintf(&sb, "%d\n%s --> %s\n%s\n\n", seq, formatSRTTime(cue.StartMS), formatSRTTime(endMS), text)
		seq++
	}
	return []byte(sb.String())
}

// RenderASS renders extracted MKV SubtitleCues as a complete ASS/SSA script,
// preserving the original Matroska CodecPrivate [Script Info] / [V4+ Styles]
// header and reconstructing standard Dialogue lines from Matroska ASS blocks.
func RenderASS(cues []SubtitleCue, codecPrivate []byte, codecID string) []byte {
	var sb strings.Builder
	hdr := strings.TrimRight(string(bytes.TrimRight(codecPrivate, "\x00")), "\r\n")
	if hdr != "" {
		hdr = strings.ReplaceAll(hdr, "\r\n", "\n")
		sb.WriteString(hdr)
		sb.WriteByte('\n')
		if !strings.Contains(hdr, "[Events]") {
			sb.WriteString("\n[Events]\nFormat: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\n")
		} else if !strings.Contains(hdr[strings.LastIndex(hdr, "[Events]"):], "Format:") {
			sb.WriteString("Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\n")
		}
	} else {
		sb.WriteString("[Script Info]\nScriptType: v4.00+\nPlayResX: 1920\nPlayResY: 1080\n\n")
		sb.WriteString("[V4+ Styles]\nFormat: Name, Fontname, Fontsize, PrimaryColour, SecondaryColour, OutlineColour, BackColour, Bold, Italic, Underline, StrikeOut, ScaleX, ScaleY, Spacing, Angle, BorderStyle, Outline, Shadow, Alignment, MarginL, MarginR, MarginV, Encoding\n")
		sb.WriteString("Style: Default,Arial,48,&H00FFFFFF,&H000000FF,&H00000000,&H64000000,0,0,0,0,100,100,0,0,1,2,1,2,10,10,10,1\n\n")
		sb.WriteString("[Events]\nFormat: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\n")
	}

	isASS := isMKVASSCodecID(codecID)
	for _, cue := range cues {
		endMS := cue.EndMS
		if endMS <= cue.StartMS {
			endMS = cue.StartMS + defaultSubtitleCueDurationMS
		}
		startStr := formatASSTime(cue.StartMS)
		endStr := formatASSTime(endMS)

		if isASS {
			if strings.HasPrefix(cue.Text, "Dialogue:") {
				sb.WriteString(cue.Text)
				sb.WriteByte('\n')
				continue
			}
			// Matroska S_TEXT/ASS block layout:
			// ReadOrder,Layer,Style,Name,MarginL,MarginR,MarginV,Effect,Text
			parts := strings.SplitN(cue.Text, ",", 3)
			if len(parts) == 3 {
				layer := strings.TrimSpace(parts[1])
				rest := parts[2]
				fmt.Fprintf(&sb, "Dialogue: %s,%s,%s,%s\n", layer, startStr, endStr, rest)
				continue
			}
		}

		// Plain text (SRT / WebVTT) -> ASS Dialogue line.
		plain := strings.ReplaceAll(cue.Text, "\r\n", "\n")
		plain = strings.ReplaceAll(plain, "\r", "\n")
		plain = strings.ReplaceAll(plain, "\n", `\N`)
		fmt.Fprintf(&sb, "Dialogue: 0,%s,%s,Default,,0,0,0,,%s\n", startStr, endStr, plain)
	}
	return []byte(sb.String())
}

func isMKVASSCodecID(codecID string) bool {
	switch strings.ToUpper(strings.TrimSpace(codecID)) {
	case "S_TEXT/ASS", "S_TEXT/SSA", "S_ASS", "S_SSA":
		return true
	default:
		return false
	}
}

func extractMKVASSTextForPlain(block string) string {
	text := block
	if strings.HasPrefix(block, "Dialogue:") {
		// Full Dialogue line: Dialogue: Layer,Start,End,Style,Name,MarginL,MarginR,MarginV,Effect,Text (9 commas before Text)
		if parts := strings.SplitN(strings.TrimPrefix(block, "Dialogue:"), ",", 10); len(parts) == 10 {
			text = parts[9]
		}
	} else if parts := strings.SplitN(block, ",", 9); len(parts) == 9 {
		// Standard Matroska ASS block: ReadOrder,Layer,Style,Name,MarginL,MarginR,MarginV,Effect,Text (8 commas before Text)
		text = parts[8]
	}

	var out strings.Builder
	out.Grow(len(text))
	inTag := false
	for i := 0; i < len(text); i++ {
		c := text[i]
		if c == '{' {
			inTag = true
			continue
		}
		if c == '}' {
			inTag = false
			continue
		}
		if inTag {
			continue
		}
		if c == '\\' && i+1 < len(text) {
			next := text[i+1]
			switch next {
			case 'N', 'n':
				out.WriteByte('\n')
				i++
				continue
			case 'h':
				out.WriteByte(' ')
				i++
				continue
			}
		}
		out.WriteByte(c)
	}
	return strings.TrimSpace(out.String())
}

func formatVTTTime(ms int64) string {
	if ms < 0 {
		ms = 0
	}
	h := ms / 3_600_000
	ms %= 3_600_000
	m := ms / 60_000
	ms %= 60_000
	s := ms / 1_000
	rem := ms % 1_000
	return fmt.Sprintf("%02d:%02d:%02d.%03d", h, m, s, rem)
}

func formatSRTTime(ms int64) string {
	if ms < 0 {
		ms = 0
	}
	h := ms / 3_600_000
	ms %= 3_600_000
	m := ms / 60_000
	ms %= 60_000
	s := ms / 1_000
	rem := ms % 1_000
	return fmt.Sprintf("%02d:%02d:%02d,%03d", h, m, s, rem)
}

func formatASSTime(ms int64) string {
	if ms < 0 {
		ms = 0
	}
	cs := (ms + 5) / 10 // centiseconds, rounded
	h := cs / 360_000
	cs %= 360_000
	m := cs / 6_000
	cs %= 6_000
	s := cs / 100
	rem := cs % 100
	return fmt.Sprintf("%d:%02d:%02d.%02d", h, m, s, rem)
}
