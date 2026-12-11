package mpegts

import (
	"encoding/binary"
	"fmt"

	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/cmaf/stream"
)

const (
	fmp4TFHDBaseDataOffsetPresent         uint32 = 0x000001
	fmp4TFHDSampleDescriptionIndexPresent uint32 = 0x000002
	fmp4TFHDDefaultSampleDurationPresent  uint32 = 0x000008
	fmp4TFHDDefaultSampleSizePresent      uint32 = 0x000010
	fmp4TFHDDefaultSampleFlagsPresent     uint32 = 0x000020

	fmp4TRUNDataOffsetPresent       uint32 = 0x000001
	fmp4TRUNFirstSampleFlagsPresent uint32 = 0x000004
	fmp4TRUNSampleDurationPresent   uint32 = 0x000100
	fmp4TRUNSampleSizePresent       uint32 = 0x000200
	fmp4TRUNSampleFlagsPresent      uint32 = 0x000400
	fmp4TRUNSampleCTOPresent        uint32 = 0x000800
)

// ExtractFMP4Track parses a single-track CMAF initialization segment (ftyp+moov)
// and one or more media fragments (moof+mdat) into a cmaf.TrackConfig and
// cmaf.SegmentTrack suitable for pure-Go BuildSegment MPEG-TS final muxing.
func ExtractFMP4Track(initBytes, segBytes []byte) (cmaf.TrackConfig, cmaf.SegmentTrack, error) {
	cfg, defaultFlags, err := parseFMP4InitTrack(initBytes)
	if err != nil {
		return cmaf.TrackConfig{}, cmaf.SegmentTrack{}, err
	}
	track, err := parseFMP4SegmentSamples(cfg, defaultFlags, segBytes)
	if err != nil {
		return cmaf.TrackConfig{}, cmaf.SegmentTrack{}, err
	}
	return cfg, track, nil
}

func nextFMP4Box(buf []byte, off int) (typ string, raw []byte, hdrLen int, next int, err error) {
	if off+8 > len(buf) {
		return "", nil, 0, 0, fmt.Errorf("%w: truncated mp4 box header", stream.ErrStreamMalformed)
	}
	size := uint64(binary.BigEndian.Uint32(buf[off : off+4]))
	typ = string(buf[off+4 : off+8])
	hdrLen = 8
	if size == 1 {
		if off+16 > len(buf) {
			return "", nil, 0, 0, fmt.Errorf("%w: truncated mp4 largesize box", stream.ErrStreamMalformed)
		}
		size = binary.BigEndian.Uint64(buf[off+8 : off+16])
		hdrLen = 16
	} else if size == 0 {
		size = uint64(len(buf) - off)
	}
	if size < uint64(hdrLen) || size > uint64(len(buf)-off) {
		return "", nil, 0, 0, fmt.Errorf("%w: invalid mp4 box %q size %d", stream.ErrStreamMalformed, typ, size)
	}
	end := off + int(size)
	return typ, buf[off:end], hdrLen, end, nil
}

func parseFMP4InitTrack(initBytes []byte) (cmaf.TrackConfig, uint32, error) {
	var moovPayload []byte
	for pos := 0; pos < len(initBytes); {
		typ, raw, hdrLen, nextPos, err := nextFMP4Box(initBytes, pos)
		if err != nil {
			return cmaf.TrackConfig{}, 0, err
		}
		if typ == "moov" {
			moovPayload = raw[hdrLen:]
			break
		}
		pos = nextPos
	}
	if len(moovPayload) == 0 {
		return cmaf.TrackConfig{}, 0, fmt.Errorf("%w: init segment missing moov", stream.ErrStreamMalformed)
	}

	var (
		cfg          cmaf.TrackConfig
		foundTrak    bool
		defaultFlags uint32
	)
	type trexDefaults struct {
		dur   uint32
		size  uint32
		flags uint32
	}
	trexByID := make(map[uint32]trexDefaults)

	for mpos := 0; mpos < len(moovPayload); {
		typ, raw, hdrLen, nextPos, err := nextFMP4Box(moovPayload, mpos)
		if err != nil {
			return cmaf.TrackConfig{}, 0, err
		}
		payload := raw[hdrLen:]
		switch typ {
		case "trak":
			if !foundTrak {
				parsed, err := parseFMP4InitTrak(payload)
				if err != nil {
					return cmaf.TrackConfig{}, 0, err
				}
				cfg = parsed
				foundTrak = true
			}
		case "mvex":
			for epos := 0; epos < len(payload); {
				etyp, eraw, ehdr, enext, err := nextFMP4Box(payload, epos)
				if err != nil {
					return cmaf.TrackConfig{}, 0, err
				}
				epay := eraw[ehdr:]
				if etyp == "trex" && len(epay) >= 24 {
					tid := binary.BigEndian.Uint32(epay[4:8])
					trexByID[tid] = trexDefaults{
						dur:   binary.BigEndian.Uint32(epay[12:16]),
						size:  binary.BigEndian.Uint32(epay[16:20]),
						flags: binary.BigEndian.Uint32(epay[20:24]),
					}
				}
				epos = enext
			}
		}
		mpos = nextPos
	}
	if !foundTrak {
		return cmaf.TrackConfig{}, 0, fmt.Errorf("%w: init moov missing trak", stream.ErrStreamMalformed)
	}
	if td, ok := trexByID[cfg.TrackID]; ok {
		cfg.DefaultSampleDuration = td.dur
		cfg.DefaultSampleSize = td.size
		defaultFlags = td.flags
	}
	return cfg, defaultFlags, nil
}

func parseFMP4InitTrak(trakPayload []byte) (cmaf.TrackConfig, error) {
	var (
		cfg         cmaf.TrackConfig
		handlerType string
		stsdPayload []byte
	)
	for pos := 0; pos < len(trakPayload); {
		typ, raw, hdrLen, nextPos, err := nextFMP4Box(trakPayload, pos)
		if err != nil {
			return cmaf.TrackConfig{}, err
		}
		payload := raw[hdrLen:]
		switch typ {
		case "tkhd":
			if len(payload) >= 20 {
				if payload[0] == 1 && len(payload) >= 32 {
					cfg.TrackID = binary.BigEndian.Uint32(payload[20:24])
				} else if payload[0] == 0 {
					cfg.TrackID = binary.BigEndian.Uint32(payload[12:16])
				}
			}
		case "mdia":
			for mpos := 0; mpos < len(payload); {
				mtyp, mraw, mhdr, mnext, err := nextFMP4Box(payload, mpos)
				if err != nil {
					return cmaf.TrackConfig{}, err
				}
				mpay := mraw[mhdr:]
				switch mtyp {
				case "mdhd":
					if len(mpay) >= 24 {
						if mpay[0] == 1 && len(mpay) >= 32 {
							cfg.Timescale = binary.BigEndian.Uint32(mpay[20:24])
						} else if mpay[0] == 0 {
							cfg.Timescale = binary.BigEndian.Uint32(mpay[12:16])
						}
					}
				case "hdlr":
					if len(mpay) >= 12 {
						handlerType = string(mpay[8:12])
					}
				case "minf":
					stsdPayload = findNestedFMP4Box(mpay, "stbl", "stsd")
				}
				mpos = mnext
			}
		}
		pos = nextPos
	}
	if cfg.TrackID == 0 {
		cfg.TrackID = 1
	}
	if cfg.Timescale == 0 {
		return cmaf.TrackConfig{}, fmt.Errorf("%w: init trak missing mdhd timescale", stream.ErrStreamMalformed)
	}
	if len(stsdPayload) < 16 {
		return cmaf.TrackConfig{}, fmt.Errorf("%w: init trak missing stsd", stream.ErrStreamMalformed)
	}
	if err := parseFMP4STSD(stsdPayload, handlerType, &cfg); err != nil {
		return cmaf.TrackConfig{}, err
	}
	return cfg, nil
}

func findNestedFMP4Box(parent []byte, childA, childB string) []byte {
	for pos := 0; pos < len(parent); {
		typ, raw, hdrLen, nextPos, err := nextFMP4Box(parent, pos)
		if err != nil {
			return nil
		}
		if typ == childA {
			sub := raw[hdrLen:]
			for spos := 0; spos < len(sub); {
				styp, sraw, shdr, snext, err := nextFMP4Box(sub, spos)
				if err != nil {
					return nil
				}
				if styp == childB {
					return sraw[shdr:]
				}
				spos = snext
			}
		}
		pos = nextPos
	}
	return nil
}

func parseFMP4STSD(stsd []byte, handlerType string, cfg *cmaf.TrackConfig) error {
	if len(stsd) < 16 {
		return fmt.Errorf("%w: truncated stsd", stream.ErrStreamMalformed)
	}
	entrySize := int(binary.BigEndian.Uint32(stsd[8:12]))
	fourCC := string(stsd[12:16])
	if entrySize < 8 || 8+entrySize > len(stsd) {
		return fmt.Errorf("%w: invalid stsd entry", stream.ErrStreamMalformed)
	}
	entry := stsd[16 : 8+entrySize]

	switch handlerType {
	case "vide":
		if len(entry) < 78 {
			return fmt.Errorf("%w: truncated video sample entry", stream.ErrStreamMalformed)
		}
		cfg.Width = binary.BigEndian.Uint16(entry[24:26])
		cfg.Height = binary.BigEndian.Uint16(entry[26:28])
		children := entry[78:]
		for pos := 0; pos < len(children); {
			ctyp, craw, chdr, cnext, err := nextFMP4Box(children, pos)
			if err != nil {
				return err
			}
			cpay := craw[chdr:]
			switch ctyp {
			case "avcC":
				cfg.Codec = cmaf.CodecH264
				cfg.CodecConfig = append([]byte(nil), cpay...)
			case "hvcC":
				cfg.Codec = cmaf.CodecHEVC
				cfg.CodecConfig = append([]byte(nil), cpay...)
			}
			pos = cnext
		}
		if cfg.Codec == "" {
			return fmt.Errorf("%w: unsupported mpegts video sample entry %q", ErrUnsupported, fourCC)
		}
		return nil

	case "soun":
		if len(entry) < 28 {
			return fmt.Errorf("%w: truncated audio sample entry", stream.ErrStreamMalformed)
		}
		cfg.Channels = binary.BigEndian.Uint16(entry[16:18])
		cfg.SampleSize = binary.BigEndian.Uint16(entry[18:20])
		cfg.SampleRate = uint32(binary.BigEndian.Uint16(entry[24:26]))
		children := entry[28:]
		switch fourCC {
		case "mp4a":
			cfg.Codec = cmaf.CodecAAC
		case "ac-3":
			cfg.Codec = cmaf.CodecAC3
		case "ec-3":
			cfg.Codec = cmaf.CodecEAC3
		default:
			return fmt.Errorf("%w: unsupported mpegts audio sample entry %q", ErrUnsupported, fourCC)
		}
		for pos := 0; pos < len(children); {
			ctyp, craw, chdr, cnext, err := nextFMP4Box(children, pos)
			if err != nil {
				return err
			}
			cpay := craw[chdr:]
			switch ctyp {
			case "esds":
				if cfg.Codec == cmaf.CodecAAC {
					cfg.CodecConfig = append([]byte(nil), cpay...)
				}
			case "dac3":
				if cfg.Codec == cmaf.CodecAC3 {
					cfg.CodecConfig = append([]byte(nil), cpay...)
				}
			case "dec3":
				if cfg.Codec == cmaf.CodecEAC3 {
					cfg.CodecConfig = append([]byte(nil), cpay...)
				}
			}
			pos = cnext
		}
		return nil

	default:
		return fmt.Errorf("%w: unsupported handler %q", ErrUnsupported, handlerType)
	}
}

func parseFMP4SegmentSamples(cfg cmaf.TrackConfig, trexFlags uint32, segBytes []byte) (cmaf.SegmentTrack, error) {
	track := cmaf.SegmentTrack{
		TrackID: cfg.TrackID,
		Codec:   cfg.Codec,
	}
	var (
		hasBaseDTS bool
		curMoofOff int
		curMoofRaw []byte
		curMoofHdr int
	)

	for pos := 0; pos < len(segBytes); {
		typ, raw, hdrLen, nextPos, err := nextFMP4Box(segBytes, pos)
		if err != nil {
			return cmaf.SegmentTrack{}, err
		}
		switch typ {
		case "moof":
			curMoofOff = pos
			curMoofRaw = raw
			curMoofHdr = hdrLen
		case "mdat":
			if len(curMoofRaw) == 0 {
				return cmaf.SegmentTrack{}, fmt.Errorf("%w: mdat without preceding moof", stream.ErrStreamMalformed)
			}
			if err := appendFMP4MoofSamples(cfg, trexFlags, curMoofRaw[curMoofHdr:], segBytes, curMoofOff, pos+hdrLen, nextPos, &track, &hasBaseDTS); err != nil {
				return cmaf.SegmentTrack{}, err
			}
			curMoofRaw = nil
		}
		pos = nextPos
	}
	if len(track.Samples) == 0 {
		return cmaf.SegmentTrack{}, fmt.Errorf("%w: media segment contains no samples", stream.ErrStreamMalformed)
	}
	return track, nil
}

func appendFMP4MoofSamples(
	cfg cmaf.TrackConfig,
	trexFlags uint32,
	moofPayload, segBytes []byte,
	moofStart, mdatPayloadStart, mdatEnd int,
	out *cmaf.SegmentTrack,
	hasBaseDTS *bool,
) error {
	for mpos := 0; mpos < len(moofPayload); {
		typ, raw, hdrLen, nextPos, err := nextFMP4Box(moofPayload, mpos)
		if err != nil {
			return err
		}
		if typ == "traf" {
			if err := appendFMP4TrafSamples(cfg, trexFlags, raw[hdrLen:], segBytes, moofStart, mdatPayloadStart, mdatEnd, out, hasBaseDTS); err != nil {
				return err
			}
		}
		mpos = nextPos
	}
	return nil
}

func appendFMP4TrafSamples(
	cfg cmaf.TrackConfig,
	trexFlags uint32,
	trafPayload, segBytes []byte,
	moofStart, mdatPayloadStart, mdatEnd int,
	out *cmaf.SegmentTrack,
	hasBaseDTS *bool,
) error {
	var (
		hasTFHD      bool
		tfhdTrackID  uint32
		defaultDur   = cfg.DefaultSampleDuration
		defaultSize  = cfg.DefaultSampleSize
		defaultFlags = trexFlags
		hasTFDT      bool
		tfdtVal      uint64
		truns        [][]byte
	)

	for tpos := 0; tpos < len(trafPayload); {
		typ, raw, hdrLen, nextPos, err := nextFMP4Box(trafPayload, tpos)
		if err != nil {
			return err
		}
		pay := raw[hdrLen:]
		switch typ {
		case "tfhd":
			if len(pay) < 8 {
				return fmt.Errorf("%w: truncated tfhd", stream.ErrStreamMalformed)
			}
			flags := uint32(pay[1])<<16 | uint32(pay[2])<<8 | uint32(pay[3])
			tfhdTrackID = binary.BigEndian.Uint32(pay[4:8])
			off := 8
			if flags&fmp4TFHDBaseDataOffsetPresent != 0 {
				if off+8 > len(pay) {
					return fmt.Errorf("%w: truncated tfhd base_data_offset", stream.ErrStreamMalformed)
				}
				off += 8
			}
			if flags&fmp4TFHDSampleDescriptionIndexPresent != 0 {
				if off+4 > len(pay) {
					return fmt.Errorf("%w: truncated tfhd sample_description_index", stream.ErrStreamMalformed)
				}
				off += 4
			}
			if flags&fmp4TFHDDefaultSampleDurationPresent != 0 {
				if off+4 > len(pay) {
					return fmt.Errorf("%w: truncated tfhd default_sample_duration", stream.ErrStreamMalformed)
				}
				defaultDur = binary.BigEndian.Uint32(pay[off : off+4])
				off += 4
			}
			if flags&fmp4TFHDDefaultSampleSizePresent != 0 {
				if off+4 > len(pay) {
					return fmt.Errorf("%w: truncated tfhd default_sample_size", stream.ErrStreamMalformed)
				}
				defaultSize = binary.BigEndian.Uint32(pay[off : off+4])
				off += 4
			}
			if flags&fmp4TFHDDefaultSampleFlagsPresent != 0 {
				if off+4 > len(pay) {
					return fmt.Errorf("%w: truncated tfhd default_sample_flags", stream.ErrStreamMalformed)
				}
				defaultFlags = binary.BigEndian.Uint32(pay[off : off+4])
				off += 4
			}
			hasTFHD = true
		case "tfdt":
			if len(pay) < 8 {
				return fmt.Errorf("%w: truncated tfdt", stream.ErrStreamMalformed)
			}
			if pay[0] == 1 {
				if len(pay) < 12 {
					return fmt.Errorf("%w: truncated v1 tfdt", stream.ErrStreamMalformed)
				}
				tfdtVal = binary.BigEndian.Uint64(pay[4:12])
			} else {
				tfdtVal = uint64(binary.BigEndian.Uint32(pay[4:8]))
			}
			hasTFDT = true
		case "trun":
			truns = append(truns, pay)
		}
		tpos = nextPos
	}
	if !hasTFHD {
		return fmt.Errorf("%w: traf missing tfhd", stream.ErrStreamMalformed)
	}
	if cfg.TrackID != 0 && tfhdTrackID != cfg.TrackID {
		return nil
	}
	if !*hasBaseDTS && hasTFDT {
		out.BaseMediaDecodeTime = tfdtVal
		*hasBaseDTS = true
	}

	dataPos := mdatPayloadStart
	for _, trun := range truns {
		if len(trun) < 8 {
			return fmt.Errorf("%w: truncated trun", stream.ErrStreamMalformed)
		}
		flags := uint32(trun[1])<<16 | uint32(trun[2])<<8 | uint32(trun[3])
		sampleCount := binary.BigEndian.Uint32(trun[4:8])
		off := 8

		if flags&fmp4TRUNDataOffsetPresent != 0 {
			if off+4 > len(trun) {
				return fmt.Errorf("%w: truncated trun data_offset", stream.ErrStreamMalformed)
			}
			dataOff := int32(binary.BigEndian.Uint32(trun[off : off+4]))
			dataPos = moofStart + int(dataOff)
			if dataPos < mdatPayloadStart || dataPos > mdatEnd {
				return fmt.Errorf("%w: trun data_offset outside mdat", stream.ErrStreamMalformed)
			}
			off += 4
		}
		var (
			hasFirstFlags bool
			firstFlags    uint32
		)
		if flags&fmp4TRUNFirstSampleFlagsPresent != 0 {
			if off+4 > len(trun) {
				return fmt.Errorf("%w: truncated trun first_sample_flags", stream.ErrStreamMalformed)
			}
			firstFlags = binary.BigEndian.Uint32(trun[off : off+4])
			hasFirstFlags = true
			off += 4
		}

		hasDur := flags&fmp4TRUNSampleDurationPresent != 0
		hasSize := flags&fmp4TRUNSampleSizePresent != 0
		hasFlags := flags&fmp4TRUNSampleFlagsPresent != 0
		hasCTO := flags&fmp4TRUNSampleCTOPresent != 0

		entryBytes := 0
		if hasDur {
			entryBytes += 4
		}
		if hasSize {
			entryBytes += 4
		}
		if hasFlags {
			entryBytes += 4
		}
		if hasCTO {
			entryBytes += 4
		}
		if uint64(sampleCount)*uint64(entryBytes) > uint64(len(trun)-off) {
			return fmt.Errorf("%w: truncated trun sample entries", stream.ErrStreamMalformed)
		}

		for i := uint32(0); i < sampleCount; i++ {
			dur := defaultDur
			if hasDur {
				dur = binary.BigEndian.Uint32(trun[off : off+4])
				off += 4
			}
			sz := defaultSize
			if hasSize {
				sz = binary.BigEndian.Uint32(trun[off : off+4])
				off += 4
			}
			sflags := defaultFlags
			if hasFlags {
				sflags = binary.BigEndian.Uint32(trun[off : off+4])
				off += 4
			} else if i == 0 && hasFirstFlags {
				sflags = firstFlags
			}
			var cto int32
			if hasCTO {
				cto = int32(binary.BigEndian.Uint32(trun[off : off+4]))
				off += 4
			}
			if dataPos+int(sz) > mdatEnd {
				return fmt.Errorf("%w: sample exceeds mdat bounds", stream.ErrStreamMalformed)
			}
			isSync := !cfg.Codec.IsVideo() || ((sflags & 0x00010000) == 0)
			dataCopy := make([]byte, sz)
			copy(dataCopy, segBytes[dataPos:dataPos+int(sz)])
			dataPos += int(sz)

			out.Samples = append(out.Samples, cmaf.Sample{
				Data:      dataCopy,
				Duration:  dur,
				CTSOffset: cto,
				IsSync:    isSync,
			})
		}
	}
	return nil
}
