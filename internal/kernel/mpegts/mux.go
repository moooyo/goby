package mpegts

import (
	"encoding/binary"
	"fmt"
	"math/bits"

	"github.com/moooyo/goby/internal/kernel/cmaf"
)

const (
	// PacketSize is the fixed ISO/IEC 13818-1 MPEG-TS transport packet size in bytes.
	PacketSize = 188

	// SyncByte is the mandatory first byte of every 188-byte MPEG-TS packet.
	SyncByte byte = 0x47

	// Fixed self-contained PID layout per segment.
	PIDPAT   uint16 = 0x0000
	PIDPMT   uint16 = 0x1000
	PIDVideo uint16 = 0x0100
	PIDAudio uint16 = 0x0101

	// ISO/IEC 13818-1 / ATSC PMT stream_type constants.
	StreamTypeH264 byte = 0x1B
	StreamTypeHEVC byte = 0x24
	StreamTypeAAC  byte = 0x0F
	StreamTypeAC3  byte = 0x81
	StreamTypeEAC3 byte = 0x87

	// PES stream_id assignments.
	StreamIDVideo   byte = 0xE0
	StreamIDAudio   byte = 0xC0
	StreamIDPrivate byte = 0xBD

	// ClockRate90k is the standard MPEG-TS 90 kHz PTS/DTS/PCR clock frequency.
	ClockRate90k int64 = 90_000

	// PrerollTicks90k is the fixed 1.400s preroll added to all 90 kHz timestamps
	// so negative B-frame CTS offsets near t=0 never underflow DTS below 0.
	PrerollTicks90k int64 = 126_000

	// PCRInterval90k is the 40ms maximum interval between consecutive PCR emissions.
	PCRInterval90k int64 = 3_600

	// PTSMask33 masks timestamps cleanly to 33-bit MPEG-TS PTS/DTS/PCR base width.
	PTSMask33 uint64 = (uint64(1) << 33) - 1
)

// mpeg2CRC32Table is the precomputed MSB-first MPEG-2 CRC32 table (poly 0x04C11DB7).
var mpeg2CRC32Table = func() [256]uint32 {
	var tbl [256]uint32
	for i := 0; i < 256; i++ {
		c := uint32(i) << 24
		for j := 0; j < 8; j++ {
			if (c & 0x80000000) != 0 {
				c = (c << 1) ^ 0x04C11DB7
			} else {
				c <<= 1
			}
		}
		tbl[i] = c
	}
	return tbl
}()

// MPEG2CRC32 computes ISO/IEC 13818-1 MPEG-2 CRC-32 (polynomial 0x04C11DB7,
// initial value 0xFFFFFFFF, MSB-first, no final XOR).
func MPEG2CRC32(data []byte) uint32 {
	crc := uint32(0xFFFFFFFF)
	for _, b := range data {
		crc = (crc << 8) ^ mpeg2CRC32Table[byte(crc>>24)^b]
	}
	return crc
}

// RescaleTo90k converts val in source track timescale to 90 kHz ticks using
// exact 128-bit integer arithmetic with round-to-nearest ties up (zero float drift).
func RescaleTo90k(val int64, timescale uint32) int64 {
	if val == 0 || timescale == 0 {
		return 0
	}
	if timescale == uint32(ClockRate90k) {
		return val
	}

	neg := val < 0
	var uv uint64
	if neg {
		uv = uint64(-val)
	} else {
		uv = uint64(val)
	}
	ud := uint64(timescale)

	hi, lo := bits.Mul64(uv, uint64(ClockRate90k))
	lo, carry := bits.Add64(lo, ud>>1, 0)
	hi += carry

	var q uint64
	if hi >= ud {
		remHi := hi % ud
		q, _ = bits.Div64(remHi, lo, ud)
	} else {
		q, _ = bits.Div64(hi, lo, ud)
	}
	if neg {
		return -int64(q)
	}
	return int64(q)
}

type muxFrame struct {
	isVideo bool
	isSync  bool
	dts90k  int64
	pts90k  int64
	payload []byte
}

// BuildSegment muxes optional video and/or audio SegmentTracks into a single
// self-contained MPEG-TS segment starting with PAT + PMT followed by DTS-ordered
// video and audio PES packets.
func BuildSegment(
	videoCfg *cmaf.TrackConfig,
	videoTrack *cmaf.SegmentTrack,
	audioCfg *cmaf.TrackConfig,
	audioTrack *cmaf.SegmentTrack,
) ([]byte, error) {
	hasVideo := videoCfg != nil && videoTrack != nil && len(videoTrack.Samples) > 0
	hasAudio := audioCfg != nil && audioTrack != nil && len(audioTrack.Samples) > 0
	if !hasVideo && !hasAudio {
		return nil, fmt.Errorf("%w: segment requires at least one video or audio sample", ErrInvalidBitstream)
	}

	var videoFrames []muxFrame
	var audioFrames []muxFrame

	if hasVideo {
		if !SupportsVideoCodec(videoCfg.Codec) {
			return nil, fmt.Errorf("%w: video codec %q", ErrUnsupported, videoCfg.Codec)
		}
		if videoCfg.Timescale == 0 {
			return nil, fmt.Errorf("%w: video timescale must be positive", ErrInvalidBitstream)
		}
		var err error
		videoFrames, err = prepareVideoFrames(videoCfg, videoTrack)
		if err != nil {
			return nil, err
		}
	}

	if hasAudio {
		if !SupportsAudioCodec(audioCfg.Codec) {
			return nil, fmt.Errorf("%w: audio codec %q", ErrUnsupported, audioCfg.Codec)
		}
		if audioCfg.Timescale == 0 {
			return nil, fmt.Errorf("%w: audio timescale must be positive", ErrInvalidBitstream)
		}
		var err error
		audioFrames, err = prepareAudioFrames(audioCfg, audioTrack)
		if err != nil {
			return nil, err
		}
	}

	// Estimate output capacity to minimize reallocations.
	estPayload := 0
	for i := range videoFrames {
		estPayload += len(videoFrames[i].payload) + 32
	}
	for i := range audioFrames {
		estPayload += len(audioFrames[i].payload) + 32
	}
	estPackets := 2 + (estPayload/180) + len(videoFrames) + len(audioFrames) + 8

	m := &tsWriter{
		buf: make([]byte, 0, estPackets*PacketSize),
	}

	// Emit PAT and PMT at the start of every self-contained segment.
	m.writePAT()
	var vCodec, aCodec cmaf.Codec
	if hasVideo {
		vCodec = videoCfg.Codec
	}
	if hasAudio {
		aCodec = audioCfg.Codec
	}
	m.writePMT(hasVideo, vCodec, hasAudio, aCodec)

	audioStreamID := StreamIDAudio
	if hasAudio && (audioCfg.Codec == cmaf.CodecAC3 || audioCfg.Codec == cmaf.CodecEAC3) {
		audioStreamID = StreamIDPrivate
	}

	pcrIsVideo := hasVideo
	var pcrEmitted bool
	var lastPCR90k int64

	emitFrame := func(f muxFrame) {
		pid := PIDAudio
		streamID := audioStreamID
		unbounded := false
		if f.isVideo {
			pid = PIDVideo
			streamID = StreamIDVideo
			unbounded = true
		}

		writePCR := false
		if f.isVideo == pcrIsVideo {
			if !pcrEmitted || f.dts90k-lastPCR90k >= PCRInterval90k {
				writePCR = true
				pcrEmitted = true
				lastPCR90k = f.dts90k
			}
		}

		randomAccess := (f.isVideo && f.isSync) || (!hasVideo && !f.isVideo && f.isSync)
		m.writePES(pid, streamID, unbounded, f.pts90k, f.dts90k, writePCR, randomAccess, f.payload)
	}

	// Merge-interleave video and audio frames in monotonic 90 kHz DTS order.
	vi, ai := 0, 0
	for vi < len(videoFrames) && ai < len(audioFrames) {
		if videoFrames[vi].dts90k <= audioFrames[ai].dts90k {
			emitFrame(videoFrames[vi])
			vi++
		} else {
			emitFrame(audioFrames[ai])
			ai++
		}
	}
	for vi < len(videoFrames) {
		emitFrame(videoFrames[vi])
		vi++
	}
	for ai < len(audioFrames) {
		emitFrame(audioFrames[ai])
		ai++
	}

	return m.buf, nil
}

func prepareVideoFrames(cfg *cmaf.TrackConfig, track *cmaf.SegmentTrack) ([]muxFrame, error) {
	var h264Params H264ParamSets
	var hevcParams HEVCParamSets
	var err error

	switch cfg.Codec {
	case cmaf.CodecH264:
		h264Params, err = ParseAVCC(cfg.CodecConfig)
		if err != nil {
			return nil, err
		}
		if cfg.NALLengthSize >= 1 && cfg.NALLengthSize <= 4 {
			h264Params.NALLengthSize = cfg.NALLengthSize
		}
	case cmaf.CodecHEVC:
		hevcParams, err = ParseHVCC(cfg.CodecConfig)
		if err != nil {
			return nil, err
		}
		if cfg.NALLengthSize >= 1 && cfg.NALLengthSize <= 4 {
			hevcParams.NALLengthSize = cfg.NALLengthSize
		}
	default:
		return nil, fmt.Errorf("%w: video codec %q", ErrUnsupported, cfg.Codec)
	}

	// Shift decode timestamps down when negative B-frame CTS offsets exist
	// (e.g. MP4 edit-list shifted composition offsets) so DTS <= PTS for every
	// frame while keeping PTS aligned with the shared timeline and PrerollTicks90k
	// preventing DTS from underflowing below zero.
	var minCTS int32
	for _, s := range track.Samples {
		if s.CTSOffset < minCTS {
			minCTS = s.CTSOffset
		}
	}

	frames := make([]muxFrame, 0, len(track.Samples))
	dtsUnits := int64(track.BaseMediaDecodeTime)
	for _, s := range track.Samples {
		var annexB []byte
		switch cfg.Codec {
		case cmaf.CodecH264:
			annexB, err = H264ToAnnexB(s.Data, h264Params, s.IsSync)
		case cmaf.CodecHEVC:
			annexB, err = HEVCToAnnexB(s.Data, hevcParams, s.IsSync)
		}
		if err != nil {
			return nil, err
		}

		sampleDTS := dtsUnits + int64(minCTS)
		samplePTS := dtsUnits + int64(s.CTSOffset)
		dts90k := RescaleTo90k(sampleDTS, cfg.Timescale) + PrerollTicks90k
		pts90k := RescaleTo90k(samplePTS, cfg.Timescale) + PrerollTicks90k
		if pts90k < dts90k {
			dts90k = pts90k
		}

		frames = append(frames, muxFrame{
			isVideo: true,
			isSync:  s.IsSync,
			dts90k:  dts90k,
			pts90k:  pts90k,
			payload: annexB,
		})
		dtsUnits += int64(s.Duration)
	}
	return frames, nil
}

func prepareAudioFrames(cfg *cmaf.TrackConfig, track *cmaf.SegmentTrack) ([]muxFrame, error) {
	var aacCfg AACConfig
	if cfg.Codec == cmaf.CodecAAC {
		var err error
		aacCfg, err = ParseAACConfig(cfg.CodecConfig, cfg.SampleRate, cfg.Channels)
		if err != nil {
			return nil, err
		}
	}

	var minCTS int32
	for _, s := range track.Samples {
		if s.CTSOffset < minCTS {
			minCTS = s.CTSOffset
		}
	}

	frames := make([]muxFrame, 0, len(track.Samples))
	dtsUnits := int64(track.BaseMediaDecodeTime)
	for i, s := range track.Samples {
		var payload []byte
		switch cfg.Codec {
		case cmaf.CodecAAC:
			var err error
			payload, err = AACToADTS(s.Data, aacCfg)
			if err != nil {
				return nil, err
			}
		case cmaf.CodecAC3, cmaf.CodecEAC3:
			if len(s.Data) == 0 {
				return nil, fmt.Errorf("%w: empty %s sample", ErrInvalidBitstream, cfg.Codec)
			}
			payload = s.Data
		default:
			return nil, fmt.Errorf("%w: audio codec %q", ErrUnsupported, cfg.Codec)
		}

		sampleDTS := dtsUnits + int64(minCTS)
		samplePTS := dtsUnits + int64(s.CTSOffset)
		dts90k := RescaleTo90k(sampleDTS, cfg.Timescale) + PrerollTicks90k
		pts90k := RescaleTo90k(samplePTS, cfg.Timescale) + PrerollTicks90k
		if pts90k < dts90k {
			dts90k = pts90k
		}

		frames = append(frames, muxFrame{
			isVideo: false,
			isSync:  i == 0 || s.IsSync,
			dts90k:  dts90k,
			pts90k:  pts90k,
			payload: payload,
		})
		dtsUnits += int64(s.Duration)
	}
	return frames, nil
}

type tsWriter struct {
	buf      []byte
	ccPAT    byte
	ccPMT    byte
	ccVideo  byte
	ccAudio  byte
	pesHdr   [19]byte
}

func (w *tsWriter) nextCC(pid uint16) byte {
	switch pid {
	case PIDPAT:
		c := w.ccPAT
		w.ccPAT = (w.ccPAT + 1) & 0x0F
		return c
	case PIDPMT:
		c := w.ccPMT
		w.ccPMT = (w.ccPMT + 1) & 0x0F
		return c
	case PIDVideo:
		c := w.ccVideo
		w.ccVideo = (w.ccVideo + 1) & 0x0F
		return c
	default:
		c := w.ccAudio
		w.ccAudio = (w.ccAudio + 1) & 0x0F
		return c
	}
}

func (w *tsWriter) writePAT() {
	var pkt [PacketSize]byte
	for i := range pkt {
		pkt[i] = 0xFF
	}

	pkt[0] = SyncByte
	pkt[1] = 0x40 | byte((PIDPAT>>8)&0x1F) // PUSI=1
	pkt[2] = byte(PIDPAT & 0xFF)
	pkt[3] = 0x10 | w.nextCC(PIDPAT) // payload only
	pkt[4] = 0x00                    // pointer_field = 0

	sec := pkt[5:]
	sec[0] = 0x00 // table_id = PAT
	sec[1] = 0xB0 // section_syntax_indicator=1, '0', reserved=11
	sec[2] = 0x0D // section_length = 13 (9 + 4 CRC)
	sec[3] = 0x00 // transport_stream_id high
	sec[4] = 0x01 // transport_stream_id low
	sec[5] = 0xC1 // reserved=11, version=0, current_next=1
	sec[6] = 0x00 // section_number
	sec[7] = 0x00 // last_section_number
	sec[8] = 0x00 // program_number = 1 (high)
	sec[9] = 0x01 // program_number = 1 (low)
	sec[10] = 0xE0 | byte((PIDPMT>>8)&0x1F)
	sec[11] = byte(PIDPMT & 0xFF)

	crc := MPEG2CRC32(sec[:12])
	binary.BigEndian.PutUint32(sec[12:16], crc)

	w.buf = append(w.buf, pkt[:]...)
}

func (w *tsWriter) writePMT(hasVideo bool, vCodec cmaf.Codec, hasAudio bool, aCodec cmaf.Codec) {
	var pkt [PacketSize]byte
	for i := range pkt {
		pkt[i] = 0xFF
	}

	pkt[0] = SyncByte
	pkt[1] = 0x40 | byte((PIDPMT>>8)&0x1F) // PUSI=1
	pkt[2] = byte(PIDPMT & 0xFF)
	pkt[3] = 0x10 | w.nextCC(PIDPMT) // payload only
	pkt[4] = 0x00                    // pointer_field = 0

	pcrPID := PIDVideo
	if !hasVideo {
		pcrPID = PIDAudio
	}

	var esInfo [32]byte
	esLen := 0
	if hasVideo {
		st := StreamTypeH264
		if vCodec == cmaf.CodecHEVC {
			st = StreamTypeHEVC
		}
		esInfo[esLen] = st
		esInfo[esLen+1] = 0xE0 | byte((PIDVideo>>8)&0x1F)
		esInfo[esLen+2] = byte(PIDVideo & 0xFF)
		esInfo[esLen+3] = 0xF0
		esInfo[esLen+4] = 0x00 // ES_info_length = 0
		esLen += 5
	}
	if hasAudio {
		switch aCodec {
		case cmaf.CodecAAC:
			esInfo[esLen] = StreamTypeAAC
			esInfo[esLen+1] = 0xE0 | byte((PIDAudio>>8)&0x1F)
			esInfo[esLen+2] = byte(PIDAudio & 0xFF)
			esInfo[esLen+3] = 0xF0
			esInfo[esLen+4] = 0x00
			esLen += 5
		case cmaf.CodecAC3:
			esInfo[esLen] = StreamTypeAC3
			esInfo[esLen+1] = 0xE0 | byte((PIDAudio>>8)&0x1F)
			esInfo[esLen+2] = byte(PIDAudio & 0xFF)
			esInfo[esLen+3] = 0xF0
			esInfo[esLen+4] = 0x06 // registration descriptor (6 bytes)
			esInfo[esLen+5] = 0x05 // descriptor_tag = registration_descriptor
			esInfo[esLen+6] = 0x04 // descriptor_length = 4
			esInfo[esLen+7] = 'A'
			esInfo[esLen+8] = 'C'
			esInfo[esLen+9] = '-'
			esInfo[esLen+10] = '3'
			esLen += 11
		case cmaf.CodecEAC3:
			esInfo[esLen] = StreamTypeEAC3
			esInfo[esLen+1] = 0xE0 | byte((PIDAudio>>8)&0x1F)
			esInfo[esLen+2] = byte(PIDAudio & 0xFF)
			esInfo[esLen+3] = 0xF0
			esInfo[esLen+4] = 0x06 // registration descriptor (6 bytes)
			esInfo[esLen+5] = 0x05 // descriptor_tag = registration_descriptor
			esInfo[esLen+6] = 0x04 // descriptor_length = 4
			esInfo[esLen+7] = 'E'
			esInfo[esLen+8] = 'A'
			esInfo[esLen+9] = 'C'
			esInfo[esLen+10] = '3'
			esLen += 11
		}
	}

	sectionLen := 9 + esLen + 4
	sec := pkt[5:]
	sec[0] = 0x02 // table_id = PMT
	sec[1] = 0xB0 | byte((sectionLen>>8)&0x0F)
	sec[2] = byte(sectionLen & 0xFF)
	sec[3] = 0x00 // program_number = 1 (high)
	sec[4] = 0x01 // program_number = 1 (low)
	sec[5] = 0xC1 // reserved=11, version=0, current_next=1
	sec[6] = 0x00 // section_number
	sec[7] = 0x00 // last_section_number
	sec[8] = 0xE0 | byte((pcrPID>>8)&0x1F)
	sec[9] = byte(pcrPID & 0xFF)
	sec[10] = 0xF0 // reserved=1111, program_info_length high=0
	sec[11] = 0x00 // program_info_length low=0
	copy(sec[12:12+esLen], esInfo[:esLen])

	crc := MPEG2CRC32(sec[:12+esLen])
	binary.BigEndian.PutUint32(sec[12+esLen:16+esLen], crc)

	w.buf = append(w.buf, pkt[:]...)
}

func (w *tsWriter) writePES(
	pid uint16,
	streamID byte,
	unbounded bool,
	pts90k int64,
	dts90k int64,
	writePCR bool,
	randomAccess bool,
	payload []byte,
) {
	pts33 := uint64(pts90k) & PTSMask33
	dts33 := uint64(dts90k) & PTSMask33
	hasDTS := pts33 != dts33

	hdrDataLen := byte(5)
	ptsDtsFlags := byte(0x80)
	if hasDTS {
		hdrDataLen = 10
		ptsDtsFlags = 0xC0
	}

	pesHdrLen := 9 + int(hdrDataLen)
	w.pesHdr[0] = 0x00
	w.pesHdr[1] = 0x00
	w.pesHdr[2] = 0x01
	w.pesHdr[3] = streamID

	var pesPktLen uint16
	if !unbounded {
		totalAfterLen := 3 + int(hdrDataLen) + len(payload)
		if totalAfterLen <= 0xFFFF {
			pesPktLen = uint16(totalAfterLen)
		}
	}
	binary.BigEndian.PutUint16(w.pesHdr[4:6], pesPktLen)
	w.pesHdr[6] = 0x80 // marker '10'
	w.pesHdr[7] = ptsDtsFlags
	w.pesHdr[8] = hdrDataLen

	if hasDTS {
		encodeTimestamp(w.pesHdr[9:14], 0x03, pts33)
		encodeTimestamp(w.pesHdr[14:19], 0x01, dts33)
	} else {
		encodeTimestamp(w.pesHdr[9:14], 0x02, pts33)
	}

	// Stream [w.pesHdr[:pesHdrLen] || payload] across 188-byte TS packets.
	hdrOff := 0
	payOff := 0
	totalRemaining := pesHdrLen + len(payload)
	first := true

	for totalRemaining > 0 {
		var pkt [PacketSize]byte
		pkt[0] = SyncByte
		pusi := byte(0)
		if first {
			pusi = 0x40
		}
		pkt[1] = pusi | byte((pid>>8)&0x1F)
		pkt[2] = byte(pid & 0xFF)

		emitPCR := first && writePCR
		emitRAI := first && randomAccess

		// Base adaptation field byte count (including the 1-byte length field).
		baseAF := 0
		if emitPCR {
			baseAF = 8 // 1 len + 1 flags + 6 PCR
		} else if emitRAI {
			baseAF = 2 // 1 len + 1 flags
		}

		maxPayload := PacketSize - 4 - baseAF
		stuffing := 0
		if totalRemaining < maxPayload {
			stuffing = maxPayload - totalRemaining
		}

		afTotal := baseAF + stuffing
		pos := 4
		if afTotal > 0 {
			pkt[3] = 0x30 | w.nextCC(pid) // adaptation field + payload
			if afTotal == 1 {
				pkt[4] = 0x00 // adaptation_field_length = 0 (1-byte stuffing)
				pos = 5
			} else {
				pkt[4] = byte(afTotal - 1)
				flags := byte(0x00)
				if emitRAI {
					flags |= 0x40 // random_access_indicator
				}
				if emitPCR {
					flags |= 0x10 // PCR_flag
				}
				pkt[5] = flags
				afPos := 6
				if emitPCR {
					encodePCR(pkt[afPos:afPos+6], dts33)
					afPos += 6
				}
				for afPos < 4+afTotal {
					pkt[afPos] = 0xFF
					afPos++
				}
				pos = 4 + afTotal
			}
		} else {
			pkt[3] = 0x10 | w.nextCC(pid) // payload only
		}

		toCopy := PacketSize - pos
		if hdrOff < pesHdrLen {
			n := min(toCopy, pesHdrLen-hdrOff)
			copy(pkt[pos:pos+n], w.pesHdr[hdrOff:hdrOff+n])
			pos += n
			hdrOff += n
			toCopy -= n
			totalRemaining -= n
		}
		if toCopy > 0 && payOff < len(payload) {
			n := min(toCopy, len(payload)-payOff)
			copy(pkt[pos:pos+n], payload[payOff:payOff+n])
			payOff += n
			totalRemaining -= n
		}

		w.buf = append(w.buf, pkt[:]...)
		first = false
	}
}

func encodeTimestamp(dst []byte, marker byte, ts33 uint64) {
	dst[0] = (marker << 4) | byte((ts33>>29)&0x0E) | 0x01
	dst[1] = byte((ts33 >> 22) & 0xFF)
	dst[2] = byte((ts33>>14)&0xFE) | 0x01
	dst[3] = byte((ts33 >> 7) & 0xFF)
	dst[4] = byte((ts33<<1)&0xFE) | 0x01
}

func encodePCR(dst []byte, base33 uint64) {
	dst[0] = byte(base33 >> 25)
	dst[1] = byte(base33 >> 17)
	dst[2] = byte(base33 >> 9)
	dst[3] = byte(base33 >> 1)
	dst[4] = byte((base33&1)<<7) | 0x7E
	dst[5] = 0x00
}
