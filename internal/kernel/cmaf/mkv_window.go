package cmaf

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"sort"
	"strings"
)

const (
	defaultSubtitleCueDurationMS int64 = 2_000
	mkvWindowCopyChunkBytes      int64 = 256 << 10
	maxMKVPGSFrameBytes          int64 = 4 << 20 // 4 MiB decompressed single-block cap
	maxMKVPGSWindowBytes         int   = 16 << 20 // 16 MiB cap for one 60s window
	mkvPGSTailMarginMS           int64 = 2_000
	mkvPGSExtraLeadingCues             = 3

	mkvIDSegment             uint32 = 0x18538067
	mkvIDTrackEntry          uint32 = 0xAE
	mkvIDTrackNumber         uint32 = 0xD7
	mkvIDContentEncodings    uint32 = 0x6D80
	mkvIDContentEncoding     uint32 = 0x6240
	mkvIDContentEncodingType uint32 = 0x5033
	mkvIDContentCompression  uint32 = 0x5034
	mkvIDContentCompAlgo     uint32 = 0x4254
	mkvIDContentCompSettings uint32 = 0x4255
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
			buf, err := borrowSpanAt(r, spanStart, spanLen)
			if err != nil {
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

type mkvTrackCompression struct {
	hasCompression bool
	algo           uint64 // 0 = zlib, 3 = header stripping
	settings       []byte
	encrypted      bool
}

func readEBMLUint(buf []byte) uint64 {
	var v uint64
	for _, b := range buf {
		v = (v << 8) | uint64(b)
	}
	return v
}

// parseMKVTrackCompression inspects idx.mkv.rawHeader for ContentEncodings on
// trackNumber so compressed Matroska subtitle tracks (e.g. zlib-compressed
// S_HDMV/PGS blocks written by mkvmerge/FFmpeg) are decoded transparently.
func parseMKVTrackCompression(rawHeader []byte, trackNumber uint64) (mkvTrackCompression, error) {
	pos := 0
	for pos < len(rawHeader) {
		elID, elSize, hdrLen, unknown, ok := readEBMLHeader(rawHeader, pos)
		if !ok {
			break
		}
		if elID == mkvIDSegment {
			pos += hdrLen
			continue
		}
		if unknown || elSize < 0 {
			break
		}
		bodyStart := pos + hdrLen
		bodyEnd := bodyStart + int(elSize)
		if bodyEnd > len(rawHeader) {
			break
		}
		if elID == mkvIDTracks {
			return parseTracksCompression(rawHeader[bodyStart:bodyEnd], trackNumber)
		}
		pos = bodyEnd
	}
	return mkvTrackCompression{}, nil
}

func parseTracksCompression(tracksBuf []byte, targetTrack uint64) (mkvTrackCompression, error) {
	pos := 0
	for pos < len(tracksBuf) {
		elID, elSize, hdrLen, unknown, ok := readEBMLHeader(tracksBuf, pos)
		if !ok || unknown || elSize < 0 {
			break
		}
		bodyStart := pos + hdrLen
		bodyEnd := bodyStart + int(elSize)
		if bodyEnd > len(tracksBuf) {
			break
		}
		if elID == mkvIDTrackEntry {
			comp, matched, err := parseTrackEntryCompression(tracksBuf[bodyStart:bodyEnd], targetTrack)
			if err != nil {
				return mkvTrackCompression{}, err
			}
			if matched {
				return comp, nil
			}
		}
		pos = bodyEnd
	}
	return mkvTrackCompression{}, nil
}

func parseTrackEntryCompression(entryBuf []byte, targetTrack uint64) (mkvTrackCompression, bool, error) {
	var (
		tNum    uint64
		encBody []byte
	)
	pos := 0
	for pos < len(entryBuf) {
		elID, elSize, hdrLen, unknown, ok := readEBMLHeader(entryBuf, pos)
		if !ok || unknown || elSize < 0 {
			break
		}
		bodyStart := pos + hdrLen
		bodyEnd := bodyStart + int(elSize)
		if bodyEnd > len(entryBuf) {
			break
		}
		switch elID {
		case mkvIDTrackNumber:
			tNum = readEBMLUint(entryBuf[bodyStart:bodyEnd])
		case mkvIDContentEncodings:
			encBody = entryBuf[bodyStart:bodyEnd]
		}
		pos = bodyEnd
	}
	if tNum != targetTrack {
		return mkvTrackCompression{}, false, nil
	}
	if len(encBody) == 0 {
		return mkvTrackCompression{}, true, nil
	}

	var comp mkvTrackCompression
	ep := 0
	for ep < len(encBody) {
		elID, elSize, hdrLen, unknown, ok := readEBMLHeader(encBody, ep)
		if !ok || unknown || elSize < 0 {
			break
		}
		bodyStart := ep + hdrLen
		bodyEnd := bodyStart + int(elSize)
		if bodyEnd > len(encBody) {
			break
		}
		if elID == mkvIDContentEncoding {
			var (
				encType  uint64
				compBody []byte
			)
			cp := bodyStart
			for cp < bodyEnd {
				cid, csz, chl, cunk, cok := readEBMLHeader(encBody, cp)
				if !cok || cunk || csz < 0 {
					break
				}
				cs := cp + chl
				ce := cs + int(csz)
				if ce > bodyEnd {
					break
				}
				switch cid {
				case mkvIDContentEncodingType:
					encType = readEBMLUint(encBody[cs:ce])
				case mkvIDContentCompression:
					compBody = encBody[cs:ce]
				}
				cp = ce
			}
			if encType == 1 {
				comp.encrypted = true
				return comp, true, ErrFallback{Reason: "mkv_pgs_encrypted"}
			}
			if len(compBody) > 0 {
				comp.hasCompression = true
				comp.algo = 0 // RFC 9559 default ContentCompAlgo = 0 (zlib)
				pp := 0
				for pp < len(compBody) {
					pid, psz, phl, punk, pok := readEBMLHeader(compBody, pp)
					if !pok || punk || psz < 0 {
						break
					}
					ps := pp + phl
					pe := ps + int(psz)
					if pe > len(compBody) {
						break
					}
					switch pid {
					case mkvIDContentCompAlgo:
						comp.algo = readEBMLUint(compBody[ps:pe])
					case mkvIDContentCompSettings:
						comp.settings = append([]byte(nil), compBody[ps:pe]...)
					}
					pp = pe
				}
			}
		}
		ep = bodyEnd
	}
	return comp, true, nil
}

func decodeMKVPGSFrame(frame []byte, comp mkvTrackCompression) ([]byte, error) {
	if comp.encrypted {
		return nil, ErrFallback{Reason: "mkv_pgs_encrypted"}
	}
	if !comp.hasCompression {
		return frame, nil
	}
	switch comp.algo {
	case 0: // zlib
		zr, err := zlib.NewReader(bytes.NewReader(frame))
		if err != nil {
			return nil, fmt.Errorf("cmaf: open zlib PGS block: %w", err)
		}
		raw, err := io.ReadAll(io.LimitReader(zr, maxMKVPGSFrameBytes+1))
		_ = zr.Close()
		if err != nil {
			return nil, fmt.Errorf("cmaf: inflate zlib PGS block: %w", err)
		}
		if int64(len(raw)) > maxMKVPGSFrameBytes {
			return nil, ErrFallback{Reason: "mkv_pgs_frame_too_large"}
		}
		return raw, nil
	case 3: // header stripping
		out := make([]byte, len(comp.settings)+len(frame))
		copy(out, comp.settings)
		copy(out[len(comp.settings):], frame)
		return out, nil
	default:
		return nil, ErrFallback{Reason: "mkv_pgs_unsupported_compression"}
	}
}

func isValidPGSSegmentType(segType byte) bool {
	switch segType {
	case 0x14, 0x15, 0x16, 0x17, 0x80:
		return true
	default:
		return false
	}
}

// ExtractMKVPGSSubtitleWindow extracts a self-contained, Epoch-aligned Blu-ray
// PGS (.sup) byte slice covering [startMS, endMS) directly from Matroska
// clusters without scanning the entire file or spawning FFmpeg. It handles
// raw and zlib-compressed (ContentCompAlgo=0) S_HDMV/PGS tracks and backs up
// to the nearest preceding Epoch Start / Acquisition Point display set so
// every window decodes independently after arbitrary seeks.
func ExtractMKVPGSSubtitleWindow(
	r io.ReaderAt,
	idx *MultiAudioIndex,
	trackNumber uint64,
	startMS, endMS int64,
) ([]byte, error) {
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
	if subTrack.NormalizedCodec() != "pgs" {
		return nil, ErrFallback{Reason: "mkv_subtitle_not_pgs"}
	}

	comp, err := parseMKVTrackCompression(m.rawHeader, trackNumber)
	if err != nil {
		return nil, err
	}

	startMS = max(int64(0), startMS)
	spanEndMS := endMS
	if spanEndMS > 0 {
		spanEndMS += mkvPGSTailMarginMS
	}
	span, err := ResolveMKVWindowSpanWithExtraCues(idx, startMS, spanEndMS, mkvPGSExtraLeadingCues)
	if err != nil {
		return nil, err
	}

	type pgsDS struct {
		ptsMS     int64
		startByte int
		endByte   int
		isKey     bool
		isClear   bool
	}

	var (
		supBuf  []byte
		sets    []pgsDS
		dsStart = -1
		dsPTSMS int64
		dsKey   bool
		dsClear bool
		dsPCS   bool
		walkErr error
	)

	appendPGSPacket := func(ptsMS int64, pts90k uint32, segType byte, segData []byte) {
		if len(supBuf)+13+len(segData) > maxMKVPGSWindowBytes {
			walkErr = ErrFallback{Reason: "mkv_pgs_window_too_large"}
			return
		}
		pktStart := len(supBuf)
		var hdr [13]byte
		hdr[0] = 'P'
		hdr[1] = 'G'
		binary.BigEndian.PutUint32(hdr[2:6], pts90k)
		// DTS = 0 (4 bytes)
		hdr[10] = segType
		binary.BigEndian.PutUint16(hdr[11:13], uint16(len(segData)))
		supBuf = append(supBuf, hdr[:]...)
		supBuf = append(supBuf, segData...)

		if dsStart < 0 {
			dsStart = pktStart
			dsPTSMS = ptsMS
			dsKey = false
			dsClear = false
			dsPCS = false
		}
		if segType == 0x16 && len(segData) >= 11 { // PCS
			dsPCS = true
			compState := segData[7]
			dsKey = compState == 0x80 || compState == 0x40
			dsClear = segData[10] == 0
		}
		if segType == 0x80 { // END
			sets = append(sets, pgsDS{
				ptsMS:     dsPTSMS,
				startByte: dsStart,
				endByte:   len(supBuf),
				isKey:     dsKey || !dsPCS,
				isClear:   dsClear,
			})
			dsStart = -1
		}
	}

	onClusterTS := func(clusterTS int64) bool {
		return spanEndMS > 0 && mkvTimeToMS(clusterTS, m.timestampScale) >= spanEndMS
	}
	onBlock := func(blk MKVDecodedBlock, clusterTS int64, _ uint64, _ int64) bool {
		if walkErr != nil {
			return true
		}
		if blk.TrackNumber != trackNumber {
			return false
		}
		ptsNs := (clusterTS + int64(blk.RelativeTS)) * int64(m.timestampScale)
		if ptsNs < 0 {
			ptsNs = 0
		}
		ptsMS := nsToMS(ptsNs)
		pts90k := uint32((ptsNs * 90) / 1_000_000)

		for _, frame := range blk.Frames {
			if len(frame) == 0 {
				continue
			}
			decoded, decErr := decodeMKVPGSFrame(frame, comp)
			if decErr != nil {
				walkErr = decErr
				return true
			}
			off := 0
			for off+3 <= len(decoded) {
				segType := decoded[off]
				if !isValidPGSSegmentType(segType) {
					break
				}
				segLen := int(binary.BigEndian.Uint16(decoded[off+1 : off+3]))
				if off+3+segLen > len(decoded) {
					break
				}
				appendPGSPacket(ptsMS, pts90k, segType, decoded[off+3:off+3+segLen])
				if walkErr != nil {
					return true
				}
				off += 3 + segLen
			}
		}
		return false
	}

	for cueIdx := span.StartCue; cueIdx < span.EndCue; cueIdx++ {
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
		if walkErr != nil {
			return nil, walkErr
		}
		if stopped {
			break
		}
	}

	if dsStart >= 0 && dsStart < len(supBuf) {
		sets = append(sets, pgsDS{
			ptsMS:     dsPTSMS,
			startByte: dsStart,
			endByte:   len(supBuf),
			isKey:     dsKey || !dsPCS,
			isClear:   dsClear,
		})
	}
	if len(sets) == 0 {
		return []byte{}, nil
	}

	// Select display sets intersecting [startMS, endMS) and rewind to the nearest
	// Epoch Start / Acquisition Point key display set.
	lastIdx := len(sets) - 1
	if endMS > 0 {
		lastIdx = -1
		for i := range sets {
			if sets[i].ptsMS < endMS {
				lastIdx = i
			} else {
				break
			}
		}
		if lastIdx < 0 {
			return []byte{}, nil
		}
	}

	firstInWin := len(sets)
	for i := 0; i <= lastIdx; i++ {
		if sets[i].ptsMS >= startMS {
			firstInWin = i
			break
		}
	}

	anchor := -1
	if firstInWin > 0 && !sets[firstInWin-1].isClear {
		// Previous display set started before startMS and remains visible into this window.
		anchor = firstInWin - 1
	} else if firstInWin <= lastIdx {
		anchor = firstInWin
	} else {
		return []byte{}, nil
	}

	startIdx := anchor
	for startIdx > 0 && !sets[startIdx].isKey {
		startIdx--
	}

	out := make([]byte, sets[lastIdx].endByte-sets[startIdx].startByte)
	copy(out, supBuf[sets[startIdx].startByte:sets[lastIdx].endByte])
	return out, nil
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
