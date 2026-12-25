package testutil

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
)

// BenchCPUPhase snapshots Linux cgroup v2 CPU usage deltas for server/driver
// and PostgreSQL when GOBY_BENCH_PG_CPU_STAT is configured.
func BenchCPUPhase(t testing.TB, name string) func() {
	t.Helper()
	pgStat := os.Getenv("GOBY_BENCH_PG_CPU_STAT")
	if pgStat == "" {
		return func() {}
	}
	read := func(path string) int64 {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for line := range strings.SplitSeq(string(raw), "\n") {
			if value, ok := strings.CutPrefix(line, "usage_usec "); ok {
				n, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
				if err != nil {
					t.Fatal(err)
				}
				return n
			}
		}
		t.Fatalf("missing cgroup usage_usec: %s", path)
		return 0
	}
	const localStat = "/sys/fs/cgroup/cpu.stat"
	local, pg := read(localStat), read(pgStat)
	return func() {
		fmt.Printf("BENCH_CPU phase=%s server_and_driver_us=%d pg_us=%d\n", name, read(localStat)-local, read(pgStat)-pg)
	}
}

// SHA256Bytes returns the raw 32-byte SHA-256 digest of data.
func SHA256Bytes(data []byte) []byte {
	sum := sha256.Sum256(data)
	return sum[:]
}

// ChunkedSequenceStride matches the canonical mfhd.sequence_number stride
// per deterministic segment stamped by the Rust helper mediaframe pipeline.
const ChunkedSequenceStride uint32 = 1024

// FMP4Fragment holds parsed primary-track timing fields from an fMP4 moof fragment.
type FMP4Fragment struct {
	Sequence       uint32
	Timescale      uint32
	BaseDecodeTime uint64
	DurationUnits  uint64
}

func walkMP4Boxes(data []byte, fn func(typ string, payload []byte) error) error {
	pos := 0
	for pos < len(data) {
		if pos+8 > len(data) {
			return fmt.Errorf("truncated mp4 box header at %d", pos)
		}
		size := int64(binary.BigEndian.Uint32(data[pos : pos+4]))
		typ := string(data[pos+4 : pos+8])
		hdrLen := 8
		switch {
		case size == 1:
			if pos+16 > len(data) {
				return fmt.Errorf("truncated extended mp4 box %q at %d", typ, pos)
			}
			size = int64(binary.BigEndian.Uint64(data[pos+8 : pos+16]))
			hdrLen = 16
		case size == 0:
			size = int64(len(data) - pos)
		}
		if size < int64(hdrLen) || pos+int(size) > len(data) {
			return fmt.Errorf("invalid mp4 box %q size %d at %d", typ, size, pos)
		}
		if err := fn(typ, data[pos+hdrLen:pos+int(size)]); err != nil {
			return err
		}
		pos += int(size)
	}
	return nil
}

// ParseFMP4Fragment parses an init segment and first moof fragment to verify
// sequence numbering, timescale, baseMediaDecodeTime, and sample durations.
func ParseFMP4Fragment(t testing.TB, initSeg, fragBytes []byte) FMP4Fragment {
	t.Helper()
	type trackInfo struct {
		timescale  uint32
		handler    string
		defaultDur uint32
	}
	tracks := make(map[uint32]*trackInfo)
	getTrack := func(id uint32) *trackInfo {
		if tracks[id] == nil {
			tracks[id] = &trackInfo{}
		}
		return tracks[id]
	}

	if err := walkMP4Boxes(initSeg, func(typ string, payload []byte) error {
		if typ != "moov" {
			return nil
		}
		return walkMP4Boxes(payload, func(ctyp string, cpay []byte) error {
			switch ctyp {
			case "trak":
				var trackID, ts uint32
				var handler string
				if err := walkMP4Boxes(cpay, func(ttyp string, tpay []byte) error {
					switch ttyp {
					case "tkhd":
						if len(tpay) >= 16 && tpay[0] == 0 {
							trackID = binary.BigEndian.Uint32(tpay[12:16])
						} else if len(tpay) >= 24 && tpay[0] == 1 {
							trackID = binary.BigEndian.Uint32(tpay[20:24])
						}
					case "mdia":
						return walkMP4Boxes(tpay, func(mtyp string, mpay []byte) error {
							switch mtyp {
							case "mdhd":
								if len(mpay) >= 16 && mpay[0] == 0 {
									ts = binary.BigEndian.Uint32(mpay[12:16])
								} else if len(mpay) >= 24 && mpay[0] == 1 {
									ts = binary.BigEndian.Uint32(mpay[20:24])
								}
							case "hdlr":
								if len(mpay) >= 12 {
									handler = string(mpay[8:12])
								}
							}
							return nil
						})
					}
					return nil
				}); err != nil {
					return err
				}
				if trackID != 0 {
					ti := getTrack(trackID)
					if ts > 0 {
						ti.timescale = ts
					}
					if handler != "" {
						ti.handler = handler
					}
				}
			case "mvex":
				return walkMP4Boxes(cpay, func(mtyp string, mpay []byte) error {
					if mtyp == "trex" && len(mpay) >= 24 {
						if id := binary.BigEndian.Uint32(mpay[4:8]); id != 0 {
							getTrack(id).defaultDur = binary.BigEndian.Uint32(mpay[12:16])
						}
					}
					return nil
				})
			}
			return nil
		})
	}); err != nil {
		t.Fatalf("ParseFMP4Fragment init: %v", err)
	}

	var (
		hasFrag bool
		frag    FMP4Fragment
	)
	if err := walkMP4Boxes(fragBytes, func(typ string, payload []byte) error {
		if typ != "moof" || hasFrag {
			return nil
		}
		var seq uint32
		type parsedTraf struct {
			trackID     uint32
			bdt         uint64
			dur         uint64
			sampleCount uint64
			isVideo     bool
			timescale   uint32
		}
		var trafs []parsedTraf
		if err := walkMP4Boxes(payload, func(ctyp string, cpay []byte) error {
			switch ctyp {
			case "mfhd":
				if len(cpay) >= 8 {
					seq = binary.BigEndian.Uint32(cpay[4:8])
				}
			case "traf":
				var tr parsedTraf
				var tfhdDefaultDur uint32
				var hasTFHDDefaultDur bool
				var trunDurSum, defaultDurSamples uint64
				if err := walkMP4Boxes(cpay, func(ttyp string, tpay []byte) error {
					switch ttyp {
					case "tfhd":
						if len(tpay) < 8 {
							return fmt.Errorf("truncated tfhd")
						}
						flags := uint32(tpay[1])<<16 | uint32(tpay[2])<<8 | uint32(tpay[3])
						tr.trackID = binary.BigEndian.Uint32(tpay[4:8])
						off := 8
						if flags&0x000001 != 0 {
							off += 8
						}
						if flags&0x000002 != 0 {
							off += 4
						}
						if flags&0x000008 != 0 && off+4 <= len(tpay) {
							tfhdDefaultDur = binary.BigEndian.Uint32(tpay[off : off+4])
							hasTFHDDefaultDur = true
						}
					case "tfdt":
						if len(tpay) >= 8 && tpay[0] == 0 {
							tr.bdt = uint64(binary.BigEndian.Uint32(tpay[4:8]))
						} else if len(tpay) >= 12 && tpay[0] == 1 {
							tr.bdt = binary.BigEndian.Uint64(tpay[4:12])
						}
					case "trun":
						if len(tpay) < 8 {
							return fmt.Errorf("truncated trun")
						}
						flags := uint32(tpay[1])<<16 | uint32(tpay[2])<<8 | uint32(tpay[3])
						sc := binary.BigEndian.Uint32(tpay[4:8])
						off := 8
						if flags&0x000001 != 0 {
							off += 4
						}
						if flags&0x000004 != 0 {
							off += 4
						}
						stride := 0
						if flags&0x000100 != 0 {
							stride += 4
						}
						if flags&0x000200 != 0 {
							stride += 4
						}
						if flags&0x000400 != 0 {
							stride += 4
						}
						if flags&0x000800 != 0 {
							stride += 4
						}
						tr.sampleCount += uint64(sc)
						if flags&0x000100 != 0 {
							for i := uint32(0); i < sc && off+4 <= len(tpay); i++ {
								trunDurSum += uint64(binary.BigEndian.Uint32(tpay[off : off+4]))
								off += stride
							}
						} else {
							defaultDurSamples += uint64(sc)
						}
					}
					return nil
				}); err != nil {
					return err
				}
				ti := tracks[tr.trackID]
				defDur := tfhdDefaultDur
				if !hasTFHDDefaultDur && ti != nil {
					defDur = ti.defaultDur
				}
				tr.dur = trunDurSum + defaultDurSamples*uint64(defDur)
				if ti != nil {
					tr.timescale = ti.timescale
					tr.isVideo = ti.handler == "vide"
				}
				trafs = append(trafs, tr)
			}
			return nil
		}); err != nil {
			return err
		}
		if len(trafs) == 0 {
			return fmt.Errorf("moof has no traf")
		}
		primary := trafs[0]
		if !(primary.isVideo && primary.sampleCount > 0) {
			for _, cand := range trafs[1:] {
				if cand.isVideo && cand.sampleCount > 0 {
					primary = cand
					break
				}
			}
		}
		frag = FMP4Fragment{
			Sequence:       seq,
			Timescale:      primary.timescale,
			BaseDecodeTime: primary.bdt,
			DurationUnits:  primary.dur,
		}
		hasFrag = true
		return nil
	}); err != nil {
		t.Fatalf("ParseFMP4Fragment frag: %v", err)
	}
	if !hasFrag {
		t.Fatal("ParseFMP4Fragment: no moof box found")
	}
	return frag
}
