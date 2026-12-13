package cmaf

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strings"
)

// RawAudioFormatVersion is the wire format version of Goby's GBRA raw-audio
// segment envelope delivered to browser WASM audio decoders.
const (
	RawAudioFormatVersion uint8 = 1
	rawAudioHeaderSize          = 32
	maxRawAudioCodecCfg         = 1 << 20
	maxRawAudioSamples          = 250_000
	maxRawAudioPacketBytes      = 4 << 20
)

// RawAudioMagic identifies a Goby raw audio segment envelope ("GBRA").
var RawAudioMagic = [4]byte{'G', 'B', 'R', 'A'}

// RawAudioCodecID is the 1-byte codec tag in a GBRA v1 header.
type RawAudioCodecID uint8

const (
	RawAudioCodecUnknown RawAudioCodecID = 0
	RawAudioCodecAC3     RawAudioCodecID = 1
	RawAudioCodecEAC3    RawAudioCodecID = 2
	RawAudioCodecDTS     RawAudioCodecID = 3
	RawAudioCodecTrueHD  RawAudioCodecID = 4
	RawAudioCodecMLP     RawAudioCodecID = 5
	RawAudioCodecFLAC    RawAudioCodecID = 6
	RawAudioCodecPCM     RawAudioCodecID = 7
)

// RawAudioCodecIDFromCodec maps a normalized CMAF Codec (or CodecID) to its
// GBRA v1 wire tag.
func RawAudioCodecIDFromCodec(codec Codec, codecID string) RawAudioCodecID {
	switch codec {
	case CodecAC3:
		return RawAudioCodecAC3
	case CodecEAC3:
		return RawAudioCodecEAC3
	case CodecDTS:
		return RawAudioCodecDTS
	case CodecTrueHD:
		if strings.Contains(strings.ToLower(strings.TrimSpace(codecID)), "mlp") {
			return RawAudioCodecMLP
		}
		return RawAudioCodecTrueHD
	case CodecFLAC:
		return RawAudioCodecFLAC
	case CodecPCM:
		return RawAudioCodecPCM
	default:
		low := strings.ToLower(strings.TrimSpace(codecID))
		switch {
		case strings.Contains(low, "truehd"):
			return RawAudioCodecTrueHD
		case strings.Contains(low, "mlp"):
			return RawAudioCodecMLP
		case strings.Contains(low, "dts") || strings.Contains(low, "dca"):
			return RawAudioCodecDTS
		case strings.Contains(low, "eac3") || strings.Contains(low, "ec-3"):
			return RawAudioCodecEAC3
		case strings.Contains(low, "ac3") || strings.Contains(low, "ac-3"):
			return RawAudioCodecAC3
		case strings.Contains(low, "flac"):
			return RawAudioCodecFLAC
		default:
			return RawAudioCodecUnknown
		}
	}
}

// RawAudioPacket is one container-demuxed encoded audio packet inside a GBRA segment.
type RawAudioPacket struct {
	Duration uint32
	Data     []byte
}

// RawAudioSegment is the decoded representation of a GBRA v1 envelope.
type RawAudioSegment struct {
	Version        uint8
	CodecID        RawAudioCodecID
	Channels       uint16
	SampleRate     uint32
	Timescale      uint32
	BaseDecodeTime uint64
	CodecConfig    []byte
	Packets        []RawAudioPacket
}

// ReadRawAudioSegment extracts raw encoded audio samples for any indexed audio
// track (including non-CMAF tracks such as TrueHD, MLP, and DTS) without
// requiring CMAFMuxable == true.
func (idx *MultiAudioIndex) ReadRawAudioSegment(r io.ReaderAt, audioPos int, seg SegmentSpec) (SegmentTrack, error) {
	return idx.ReadRawAudioSegmentWithPolicy(r, audioPos, seg, DefaultCoalescePolicy())
}

// ReadRawAudioSegmentWithPolicy extracts raw encoded audio samples for any
// indexed audio track using the supplied MP4 read coalescing policy.
func (idx *MultiAudioIndex) ReadRawAudioSegmentWithPolicy(
	r io.ReaderAt,
	audioPos int,
	seg SegmentSpec,
	policy CoalescePolicy,
) (SegmentTrack, error) {
	if idx == nil || r == nil {
		return SegmentTrack{}, ErrFallback{Reason: "nil_index_or_reader"}
	}
	if audioPos < 0 || audioPos >= len(idx.AudioTracks) {
		return SegmentTrack{}, ErrFallback{Reason: "audio_track_not_found"}
	}
	switch idx.Container {
	case "mp4":
		return idx.readMP4AudioSegmentWithPolicy(r, audioPos, seg, policy)
	case "mkv":
		return idx.readMKVAudioSegment(r, audioPos, seg)
	default:
		return SegmentTrack{}, ErrFallback{Reason: "unknown_container"}
	}
}

// BuildRawAudioSegment reads and serializes one GBRA v1 raw audio segment for
// the audio track at 0-based position audioPos within idx.AudioTracks.
func (idx *MultiAudioIndex) BuildRawAudioSegment(r io.ReaderAt, audioPos int, seg SegmentSpec) ([]byte, error) {
	return idx.BuildRawAudioSegmentWithPolicy(r, audioPos, seg, DefaultCoalescePolicy())
}

// BuildRawAudioSegmentWithPolicy reads and serializes one GBRA v1 raw audio
// segment using the supplied read coalescing policy.
func (idx *MultiAudioIndex) BuildRawAudioSegmentWithPolicy(
	r io.ReaderAt,
	audioPos int,
	seg SegmentSpec,
	policy CoalescePolicy,
) ([]byte, error) {
	if idx == nil || audioPos < 0 || audioPos >= len(idx.AudioTracks) {
		return nil, ErrFallback{Reason: "audio_track_not_found"}
	}
	tr, err := idx.ReadRawAudioSegmentWithPolicy(r, audioPos, seg, policy)
	if err != nil {
		return nil, err
	}
	at := idx.AudioTracks[audioPos]
	return MarshalRawAudioSegment(at.Config, at.CodecID, tr)
}

// MarshalRawAudioSegment encodes cfg and track into the deterministic GBRA v1
// binary envelope:
//
//	[0:4]   "GBRA" magic
//	[4]     version (1)
//	[5]     RawAudioCodecID
//	[6:8]   channels (uint16 BE)
//	[8:12]  sampleRate (uint32 BE)
//	[12:16] timescale (uint32 BE)
//	[16:24] baseDecodeTime (uint64 BE, in timescale ticks)
//	[24:28] packetCount (uint32 BE)
//	[28:32] codecConfigLen (uint32 BE)
//	[32..]  codecConfig bytes, then packetCount * (duration u32 BE, size u32 BE, payload)
func MarshalRawAudioSegment(cfg TrackConfig, containerCodecID string, track SegmentTrack) ([]byte, error) {
	cid := RawAudioCodecIDFromCodec(cfg.Codec, containerCodecID)
	if cid == RawAudioCodecUnknown {
		return nil, ErrFallback{Reason: "raw_audio_codec_unsupported"}
	}
	if len(cfg.CodecConfig) > maxRawAudioCodecCfg {
		return nil, ErrFallback{Reason: "raw_audio_codec_config_too_large"}
	}
	if len(track.Samples) > maxRawAudioSamples {
		return nil, ErrFallback{Reason: "raw_audio_too_many_samples"}
	}
	sampleRate := cfg.Timescale
	if sampleRate == 0 {
		sampleRate = 48000
	}
	timescale := cfg.Timescale
	if timescale == 0 {
		timescale = sampleRate
	}
	channels := cfg.Channels
	if channels == 0 {
		channels = 2
	}

	totalBytes := rawAudioHeaderSize + len(cfg.CodecConfig)
	for _, s := range track.Samples {
		if len(s.Data) > maxRawAudioPacketBytes {
			return nil, ErrFallback{Reason: "raw_audio_packet_too_large"}
		}
		totalBytes += 8 + len(s.Data)
	}

	buf := make([]byte, totalBytes)
	copy(buf[0:4], RawAudioMagic[:])
	buf[4] = RawAudioFormatVersion
	buf[5] = byte(cid)
	binary.BigEndian.PutUint16(buf[6:8], channels)
	binary.BigEndian.PutUint32(buf[8:12], sampleRate)
	binary.BigEndian.PutUint32(buf[12:16], timescale)
	binary.BigEndian.PutUint64(buf[16:24], track.BaseMediaDecodeTime)
	binary.BigEndian.PutUint32(buf[24:28], uint32(len(track.Samples)))
	binary.BigEndian.PutUint32(buf[28:32], uint32(len(cfg.CodecConfig)))

	pos := rawAudioHeaderSize
	pos += copy(buf[pos:], cfg.CodecConfig)
	for _, s := range track.Samples {
		binary.BigEndian.PutUint32(buf[pos:pos+4], s.Duration)
		binary.BigEndian.PutUint32(buf[pos+4:pos+8], uint32(len(s.Data)))
		pos += 8
		pos += copy(buf[pos:], s.Data)
	}
	return buf, nil
}

// UnmarshalRawAudioSegment parses a GBRA v1 binary envelope.
func UnmarshalRawAudioSegment(data []byte) (RawAudioSegment, error) {
	if len(data) < rawAudioHeaderSize {
		return RawAudioSegment{}, errors.New("cmaf: raw audio segment truncated")
	}
	if data[0] != RawAudioMagic[0] || data[1] != RawAudioMagic[1] || data[2] != RawAudioMagic[2] || data[3] != RawAudioMagic[3] {
		return RawAudioSegment{}, errors.New("cmaf: invalid raw audio magic")
	}
	if data[4] != RawAudioFormatVersion {
		return RawAudioSegment{}, fmt.Errorf("cmaf: unsupported raw audio version %d", data[4])
	}
	pktCount := binary.BigEndian.Uint32(data[24:28])
	cfgLen := binary.BigEndian.Uint32(data[28:32])
	if pktCount > maxRawAudioSamples || cfgLen > maxRawAudioCodecCfg {
		return RawAudioSegment{}, errors.New("cmaf: raw audio counts exceed limits")
	}
	pos := rawAudioHeaderSize
	if pos+int(cfgLen) > len(data) {
		return RawAudioSegment{}, errors.New("cmaf: raw audio codec config truncated")
	}
	var codecCfg []byte
	if cfgLen > 0 {
		codecCfg = append([]byte(nil), data[pos:pos+int(cfgLen)]...)
		pos += int(cfgLen)
	}
	packets := make([]RawAudioPacket, pktCount)
	for i := uint32(0); i < pktCount; i++ {
		if pos+8 > len(data) {
			return RawAudioSegment{}, errors.New("cmaf: raw audio packet header truncated")
		}
		dur := binary.BigEndian.Uint32(data[pos : pos+4])
		sz := binary.BigEndian.Uint32(data[pos+4 : pos+8])
		pos += 8
		if sz > maxRawAudioPacketBytes || pos+int(sz) > len(data) {
			return RawAudioSegment{}, errors.New("cmaf: raw audio packet payload truncated")
		}
		packets[i] = RawAudioPacket{
			Duration: dur,
			Data:     append([]byte(nil), data[pos:pos+int(sz)]...),
		}
		pos += int(sz)
	}
	if pos != len(data) {
		return RawAudioSegment{}, errors.New("cmaf: trailing bytes in raw audio segment")
	}
	return RawAudioSegment{
		Version:        data[4],
		CodecID:        RawAudioCodecID(data[5]),
		Channels:       binary.BigEndian.Uint16(data[6:8]),
		SampleRate:     binary.BigEndian.Uint32(data[8:12]),
		Timescale:      binary.BigEndian.Uint32(data[12:16]),
		BaseDecodeTime: binary.BigEndian.Uint64(data[16:24]),
		CodecConfig:    codecCfg,
		Packets:        packets,
	}, nil
}
