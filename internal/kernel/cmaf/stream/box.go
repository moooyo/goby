package stream

const (
	// tfhd flags (ISO/IEC 14496-12 Section 8.8.7).
	tfhdFlagBaseDataOffsetPresent         uint32 = 0x000001
	tfhdFlagSampleDescriptionIndexPresent uint32 = 0x000002
	tfhdFlagDefaultSampleDurationPresent  uint32 = 0x000008
	tfhdFlagDefaultSampleSizePresent      uint32 = 0x000010
	tfhdFlagDefaultSampleFlagsPresent     uint32 = 0x000020

	// trun flags (ISO/IEC 14496-12 Section 8.8.8).
	trunFlagDataOffsetPresent       uint32 = 0x000001
	trunFlagFirstSampleFlagsPresent uint32 = 0x000004
	trunFlagSampleDurationPresent   uint32 = 0x000100
	trunFlagSampleSizePresent       uint32 = 0x000200
	trunFlagSampleFlagsPresent      uint32 = 0x000400
	trunFlagSampleCTOPresent        uint32 = 0x000800
)

type mp4Box struct {
	typ     string
	payload []byte
}

func walkMP4Boxes(data []byte, fn func(box mp4Box) error) error {
	pos := 0
	for pos+8 <= len(data) {
		typ, boxRaw, hdrLen, nextPos, err := nextRawBox(data, pos)
		if err != nil {
			return err
		}
		if err := fn(mp4Box{typ: typ, payload: boxRaw[hdrLen:]}); err != nil {
			return err
		}
		pos = nextPos
	}
	return nil
}
