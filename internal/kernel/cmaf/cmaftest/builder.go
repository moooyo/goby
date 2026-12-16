// Package cmaftest provides lightweight synthetic fMP4/GBRA fixture builders
// and ISO BMFF box inspection helpers for unit tests.
package cmaftest

import (
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/moooyo/goby/internal/kernel/cmaf"
)

// MP4Box describes one ISO BMFF box header and payload slice.
type MP4Box struct {
	Type    string
	Offset  int
	Size    int
	Payload []byte
}

// WalkMP4Boxes iterates sequentially over top-level ISO BMFF boxes in data.
func WalkMP4Boxes(data []byte, fn func(MP4Box) error) error {
	pos := 0
	for pos < len(data) {
		if pos+8 > len(data) {
			return fmt.Errorf("cmaftest: truncated box header at %d", pos)
		}
		sz := int(binary.BigEndian.Uint32(data[pos : pos+4]))
		typ := string(data[pos+4 : pos+8])
		hdr := 8
		if sz == 1 {
			if pos+16 > len(data) {
				return fmt.Errorf("cmaftest: truncated largesize box %q at %d", typ, pos)
			}
			sz = int(binary.BigEndian.Uint64(data[pos+8 : pos+16]))
			hdr = 16
		} else if sz == 0 {
			sz = len(data) - pos
		}
		if sz < hdr || pos+sz > len(data) {
			return fmt.Errorf("cmaftest: invalid box %q size %d at %d (len=%d)", typ, sz, pos, len(data))
		}
		if err := fn(MP4Box{
			Type:    typ,
			Offset:  pos,
			Size:    sz,
			Payload: data[pos+hdr : pos+sz],
		}); err != nil {
			return err
		}
		pos += sz
	}
	return nil
}

type boxBuf struct {
	b []byte
}

func (w *boxBuf) begin(typ string) int {
	off := len(w.b)
	w.b = append(w.b, 0, 0, 0, 0)
	w.b = append(w.b, typ[0], typ[1], typ[2], typ[3])
	return off
}

func (w *boxBuf) beginFull(typ string, ver byte, flags uint32) int {
	off := w.begin(typ)
	w.b = append(w.b, ver, byte(flags>>16), byte(flags>>8), byte(flags))
	return off
}

func (w *boxBuf) end(off int) {
	binary.BigEndian.PutUint32(w.b[off:off+4], uint32(len(w.b)-off))
}

func (w *boxBuf) u16(v uint16) { w.b = binary.BigEndian.AppendUint16(w.b, v) }
func (w *boxBuf) u32(v uint32) { w.b = binary.BigEndian.AppendUint32(w.b, v) }
func (w *boxBuf) u64(v uint64) { w.b = binary.BigEndian.AppendUint64(w.b, v) }
func (w *boxBuf) zeros(n int)  { w.b = append(w.b, make([]byte, n)...) }
func (w *boxBuf) raw(p []byte) { w.b = append(w.b, p...) }
func (w *boxBuf) fourCC(s string) {
	w.b = append(w.b, s[0], s[1], s[2], s[3])
}

func writeIdentityMatrix(w *boxBuf) {
	w.u32(0x00010000)
	w.zeros(12)
	w.u32(0x00010000)
	w.zeros(12)
	w.u32(0x40000000)
}

func appendMPEG4Descriptor(dst []byte, tag byte, body []byte) []byte {
	dst = append(dst, tag)
	n := len(body)
	var lb [4]byte
	cnt := 1
	lb[0] = byte(n & 0x7F)
	n >>= 7
	for n > 0 && cnt < 4 {
		lb[cnt] = byte(n&0x7F) | 0x80
		n >>= 7
		cnt++
	}
	for i := cnt - 1; i >= 0; i-- {
		dst = append(dst, lb[i])
	}
	return append(dst, body...)
}

func buildMinimalESDS(asc []byte) []byte {
	if len(asc) >= 8 && asc[0] == 0 && asc[1] == 0 && asc[2] == 0 && asc[3] == 0 && asc[4] == 0x03 {
		return asc
	}
	decSpec := appendMPEG4Descriptor(nil, 0x05, asc)
	decCfg := append([]byte{0x40, 0x15, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}, decSpec...)
	esBody := append([]byte{0, 0, 0}, appendMPEG4Descriptor(nil, 0x04, decCfg)...)
	esBody = append(esBody, appendMPEG4Descriptor(nil, 0x06, []byte{0x02})...)
	return append([]byte{0, 0, 0, 0}, appendMPEG4Descriptor(nil, 0x03, esBody)...)
}

// BuildInitSegment constructs a minimal valid CMAF init.mp4 (ftyp + moov) for unit tests.
func BuildInitSegment(tracks []cmaf.TrackConfig) ([]byte, error) {
	if len(tracks) == 0 {
		return nil, errors.New("cmaftest: no tracks")
	}
	var w boxBuf
	ftyp := w.begin("ftyp")
	w.fourCC("iso6")
	w.u32(1)
	w.fourCC("cmfc")
	w.fourCC("iso6")
	w.end(ftyp)

	moov := w.begin("moov")
	mvhd := w.beginFull("mvhd", 0, 0)
	w.u32(0)
	w.u32(0)
	w.u32(1000)
	w.u32(0)
	w.u32(0x00010000)
	w.u16(0x0100)
	w.zeros(10)
	writeIdentityMatrix(&w)
	w.zeros(24)
	w.u32(uint32(len(tracks) + 1))
	w.end(mvhd)

	for i, tr := range tracks {
		tid := tr.TrackID
		if tid == 0 {
			tid = uint32(i + 1)
		}
		ts := tr.Timescale
		if ts == 0 {
			if tr.Codec.IsVideo() {
				ts = 90000
			} else {
				ts = 48000
			}
		}

		trak := w.begin("trak")
		tkhd := w.beginFull("tkhd", 0, 0x000003)
		w.u32(0)
		w.u32(0)
		w.u32(tid)
		w.u32(0)
		w.u32(0)
		w.zeros(8)
		w.u16(0)
		w.u16(0)
		if tr.Codec.IsAudio() {
			w.u16(0x0100)
		} else {
			w.u16(0)
		}
		w.u16(0)
		writeIdentityMatrix(&w)
		w.u32(uint32(tr.Width) << 16)
		w.u32(uint32(tr.Height) << 16)
		w.end(tkhd)

		mdia := w.begin("mdia")
		mdhd := w.beginFull("mdhd", 0, 0)
		w.u32(0)
		w.u32(0)
		w.u32(ts)
		w.u32(0)
		w.u16(0x55C4) // "und"
		w.u16(0)
		w.end(mdhd)

		hdlr := w.beginFull("hdlr", 0, 0)
		w.u32(0)
		if tr.Codec.IsVideo() {
			w.fourCC("vide")
		} else {
			w.fourCC("soun")
		}
		w.zeros(12)
		w.raw([]byte("goby\x00"))
		w.end(hdlr)

		minf := w.begin("minf")
		if tr.Codec.IsVideo() {
			vmhd := w.beginFull("vmhd", 0, 1)
			w.zeros(8)
			w.end(vmhd)
		} else {
			smhd := w.beginFull("smhd", 0, 0)
			w.zeros(4)
			w.end(smhd)
		}
		dinf := w.begin("dinf")
		dref := w.beginFull("dref", 0, 0)
		w.u32(1)
		url := w.beginFull("url ", 0, 1)
		w.end(url)
		w.end(dref)
		w.end(dinf)

		stbl := w.begin("stbl")
		stsd := w.beginFull("stsd", 0, 0)
		w.u32(1)
		if tr.Codec.IsVideo() {
			entryTyp, cfgTyp := "avc1", "avcC"
			switch tr.Codec {
			case cmaf.CodecHEVC:
				entryTyp, cfgTyp = "hvc1", "hvcC"
			case cmaf.CodecAV1:
				entryTyp, cfgTyp = "av01", "av1C"
			}
			ent := w.begin(entryTyp)
			w.zeros(6)
			w.u16(1)
			w.zeros(16)
			w.u16(max(tr.Width, uint16(16)))
			w.u16(max(tr.Height, uint16(16)))
			w.u32(0x00480000)
			w.u32(0x00480000)
			w.u32(0)
			w.u16(1)
			w.zeros(32)
			w.u16(0x0018)
			w.u16(0xFFFF)
			if len(tr.CodecConfig) > 0 {
				cb := w.begin(cfgTyp)
				w.raw(tr.CodecConfig)
				w.end(cb)
			}
			w.end(ent)
		} else {
			entryTyp, cfgTyp := "mp4a", "esds"
			cfgPay := buildMinimalESDS(tr.CodecConfig)
			switch tr.Codec {
			case cmaf.CodecOpus:
				entryTyp, cfgTyp, cfgPay = "Opus", "dOps", tr.CodecConfig
			case cmaf.CodecAC3:
				entryTyp, cfgTyp, cfgPay = "ac-3", "dac3", tr.CodecConfig
			case cmaf.CodecEAC3:
				entryTyp, cfgTyp, cfgPay = "ec-3", "dec3", tr.CodecConfig
			case cmaf.CodecFLAC:
				entryTyp, cfgTyp, cfgPay = "fLaC", "dfLa", tr.CodecConfig
			}
			ch := max(tr.Channels, uint16(2))
			sr := tr.SampleRate
			if sr == 0 {
				sr = 48000
			}
			ent := w.begin(entryTyp)
			w.zeros(6)
			w.u16(1)
			w.zeros(8)
			w.u16(ch)
			w.u16(16)
			w.u32(0)
			w.u32(sr << 16)
			if len(cfgPay) > 0 {
				cb := w.begin(cfgTyp)
				w.raw(cfgPay)
				w.end(cb)
			}
			w.end(ent)
		}
		w.end(stsd)
		for _, empty := range []string{"stts", "stsc", "stsz", "stco"} {
			b := w.beginFull(empty, 0, 0)
			if empty == "stsz" {
				w.u32(0)
			}
			w.u32(0)
			w.end(b)
		}
		w.end(stbl)
		w.end(minf)
		w.end(mdia)
		w.end(trak)
	}

	mvex := w.begin("mvex")
	for i, tr := range tracks {
		tid := tr.TrackID
		if tid == 0 {
			tid = uint32(i + 1)
		}
		trex := w.beginFull("trex", 0, 0)
		w.u32(tid)
		w.u32(1)
		w.u32(tr.DefaultSampleDuration)
		w.u32(tr.DefaultSampleSize)
		w.u32(0)
		w.end(trex)
	}
	w.end(mvex)
	w.end(moov)
	return w.b, nil
}

// BuildMediaSegment constructs a minimal valid CMAF media segment (styp + moof + mdat)
// for unit tests.
func BuildMediaSegment(seq uint32, tracks []cmaf.SegmentTrack) ([]byte, error) {
	return buildFragment(seq, tracks, true)
}

// BuildSingleTrackMediaSegmentWithBudget splits track into one or more minimal
// CMAF fragments honoring budget.TargetBytes (used by browser Playwright fixture).
func BuildSingleTrackMediaSegmentWithBudget(seq uint32, track cmaf.SegmentTrack, budget cmaf.FragmentBudget) ([]byte, error) {
	if len(track.Samples) == 0 {
		return nil, errors.New("cmaftest: empty samples")
	}
	target := budget.TargetBytes
	if target <= 0 {
		target = cmaf.DefaultFragmentTargetBytes
	}
	var out []byte
	curDTS := track.BaseMediaDecodeTime
	curSeq := seq
	for i := 0; i < len(track.Samples); {
		j := i
		var bytesAcc int64
		for j < len(track.Samples) {
			sLen := int64(len(track.Samples[j].Data))
			if j > i && bytesAcc+sLen > target {
				break
			}
			bytesAcc += sLen
			j++
		}
		sub := track
		sub.BaseMediaDecodeTime = curDTS
		sub.Samples = track.Samples[i:j]
		frag, err := buildFragment(curSeq, []cmaf.SegmentTrack{sub}, i == 0)
		if err != nil {
			return nil, err
		}
		out = append(out, frag...)
		for _, s := range sub.Samples {
			curDTS += uint64(s.Duration)
		}
		curSeq++
		i = j
	}
	return out, nil
}

func buildFragment(seq uint32, tracks []cmaf.SegmentTrack, includeStyp bool) ([]byte, error) {
	if len(tracks) == 0 {
		return nil, errors.New("cmaftest: no segment tracks")
	}
	var w boxBuf
	if includeStyp {
		styp := w.begin("styp")
		w.fourCC("cmfc")
		w.u32(0)
		w.fourCC("msdh")
		w.fourCC("msix")
		w.end(styp)
	}

	moofStart := len(w.b)
	moof := w.begin("moof")
	mfhd := w.beginFull("mfhd", 0, 0)
	w.u32(max(seq, uint32(1)))
	w.end(mfhd)

	dataOffPos := make([]int, len(tracks))
	for i, tr := range tracks {
		tid := tr.TrackID
		if tid == 0 {
			tid = uint32(i + 1)
		}
		traf := w.begin("traf")
		tfhd := w.beginFull("tfhd", 0, 0x020020) // default-base-is-moof | default-sample-flags-present
		w.u32(tid)
		w.u32(0x01010000) // non-sync default
		w.end(tfhd)

		tfdt := w.beginFull("tfdt", 1, 0)
		w.u64(tr.BaseMediaDecodeTime)
		w.end(tfdt)

		// flags: data-offset(0x001) | sample-dur(0x100) | sample-size(0x200) | sample-flags(0x400) | cts(0x800)
		trun := w.beginFull("trun", 1, 0x000F01)
		w.u32(uint32(len(tr.Samples)))
		dataOffPos[i] = len(w.b)
		w.u32(0) // patched once moof size is known
		for _, s := range tr.Samples {
			w.u32(s.Duration)
			w.u32(uint32(len(s.Data)))
			if s.IsSync {
				w.u32(0x02000000)
			} else {
				w.u32(0x01010000)
			}
			w.u32(uint32(s.CTSOffset))
		}
		w.end(trun)
		w.end(traf)
	}
	w.end(moof)

	moofSize := len(w.b) - moofStart
	mdatPayloadOff := moofSize + 8
	mdat := w.begin("mdat")
	curRel := mdatPayloadOff
	for i, tr := range tracks {
		binary.BigEndian.PutUint32(w.b[dataOffPos[i]:dataOffPos[i]+4], uint32(curRel))
		for _, s := range tr.Samples {
			w.raw(s.Data)
			curRel += len(s.Data)
		}
	}
	w.end(mdat)
	return w.b, nil
}

// MarshalRawAudioSegment serializes a GBRA v1 binary envelope for unit tests.
func MarshalRawAudioSegment(seg cmaf.RawAudioSegment) []byte {
	ver := seg.Version
	if ver == 0 {
		ver = cmaf.RawAudioFormatVersion
	}
	total := 32 + len(seg.CodecConfig)
	for _, p := range seg.Packets {
		total += 8 + len(p.Data)
	}
	out := make([]byte, 0, total)
	out = append(out, cmaf.RawAudioMagic[:]...)
	out = append(out, ver, byte(seg.CodecID))
	out = binary.BigEndian.AppendUint16(out, seg.Channels)
	out = binary.BigEndian.AppendUint32(out, seg.SampleRate)
	out = binary.BigEndian.AppendUint32(out, seg.Timescale)
	out = binary.BigEndian.AppendUint64(out, seg.BaseDecodeTime)
	out = binary.BigEndian.AppendUint32(out, uint32(len(seg.Packets)))
	out = binary.BigEndian.AppendUint32(out, uint32(len(seg.CodecConfig)))
	out = append(out, seg.CodecConfig...)
	for _, p := range seg.Packets {
		out = binary.BigEndian.AppendUint32(out, p.Duration)
		out = binary.BigEndian.AppendUint32(out, uint32(len(p.Data)))
		out = append(out, p.Data...)
	}
	return out
}
