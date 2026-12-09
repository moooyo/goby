package ingest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/kernel/probe"
	"github.com/moooyo/goby/internal/platform/bus"
	"github.com/moooyo/goby/internal/platform/storage"
)

// --- In-memory Repository matching RFC v1.2 relational semantics ---

type memCatalogItem struct {
	ID           int64
	LibraryID    int64
	Kind         string
	CanonicalKey string
	Title        string
	SortTitle    string
	ReleaseYear  int16
}

type memOrdering struct {
	ItemID   int64
	Scheme   string
	ParentID int64
	SeriesID int64
	GroupNum int
	ItemNum  int
}

type memVersion struct {
	ID        int64
	ItemID    int64
	Label     string
	IsDefault bool
}

type memAsset struct {
	ID               int64
	LibraryID        int64
	VersionID        int64
	PartIndex        int
	RelPath          string
	FileSize         int64
	MtimeNS          int64
	Fingerprint      string
	MediaRevision    int32
	Status           string
	ProbeSource      string
	DurationMS       int64
	Streams          []probe.StreamFacts
	SidecarSubtitles []string
}

type memoryRepo struct {
	mu              sync.Mutex
	nextID          int64
	itemsByKey      map[string]*memCatalogItem
	itemsByID       map[int64]*memCatalogItem
	orderings       map[int64]memOrdering
	versionsByID    map[int64]*memVersion
	versionsByItem  map[int64][]*memVersion
	assetsByLibPath map[string]*memAsset
	upsertCalls     int
	batchSizes      []int
}

func newMemoryRepo() *memoryRepo {
	return &memoryRepo{
		itemsByKey:      make(map[string]*memCatalogItem),
		itemsByID:       make(map[int64]*memCatalogItem),
		orderings:       make(map[int64]memOrdering),
		versionsByID:    make(map[int64]*memVersion),
		versionsByItem:  make(map[int64][]*memVersion),
		assetsByLibPath: make(map[string]*memAsset),
	}
}

func (r *memoryRepo) allocID() int64 {
	r.nextID++
	return r.nextID
}

func (r *memoryRepo) LoadExistingAssets(_ context.Context, libraryID int64) (map[string]ExistingAsset, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[string]ExistingAsset)
	for _, a := range r.assetsByLibPath {
		if a.LibraryID == libraryID && (a.Status == "active" || (a.Status == "missing" && a.Fingerprint != "")) {
			out[a.RelPath] = ExistingAsset{
				AssetID:       a.ID,
				RelPath:       a.RelPath,
				FileSize:      a.FileSize,
				MtimeNS:       a.MtimeNS,
				MediaRevision: a.MediaRevision,
				Fingerprint:   a.Fingerprint,
				Status:        a.Status,
			}
		}
	}
	return out, nil
}

func (r *memoryRepo) upsertItemLocked(libraryID int64, kind, canonicalKey, title, sortTitle string, year int16) int64 {
	scoped := dbScopedCanonicalKey(libraryID, canonicalKey)
	if it, ok := r.itemsByKey[scoped]; ok {
		return it.ID
	}
	id := r.allocID()
	it := &memCatalogItem{
		ID:           id,
		LibraryID:    libraryID,
		Kind:         kind,
		CanonicalKey: canonicalKey,
		Title:        title,
		SortTitle:    sortTitle,
		ReleaseYear:  year,
	}
	r.itemsByKey[scoped] = it
	r.itemsByID[id] = it
	return id
}

func (r *memoryRepo) ensureVersionLocked(itemID int64, label string) int64 {
	if label == "" {
		label = DefaultVersionLabel
	}
	for _, v := range r.versionsByItem[itemID] {
		if v.Label == label {
			return v.ID
		}
	}
	id := r.allocID()
	v := &memVersion{
		ID:        id,
		ItemID:    itemID,
		Label:     label,
		IsDefault: len(r.versionsByItem[itemID]) == 0,
	}
	r.versionsByID[id] = v
	r.versionsByItem[itemID] = append(r.versionsByItem[itemID], v)
	return id
}

func (r *memoryRepo) UpsertBatch(_ context.Context, libraryID int64, batch IngestBatch) ([]UpsertedRecord, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.upsertCalls++
	r.batchSizes = append(r.batchSizes, len(batch.Assets))

	records := make([]UpsertedRecord, 0, len(batch.Assets))
	for _, asset := range batch.Assets {
		var itemID int64
		switch asset.Parsed.Kind {
		case ItemKindEpisode:
			seriesID := r.upsertItemLocked(libraryID, ItemKindSeries, asset.Parsed.SeriesCanonicalKey, asset.Parsed.SeriesTitle, asset.Parsed.SeriesSortTitle, asset.Parsed.ReleaseYear)
			seasonID := r.upsertItemLocked(libraryID, ItemKindSeason, asset.Parsed.SeasonCanonicalKey, asset.Parsed.SeasonTitle, fmt.Sprintf("Season %04d", asset.Parsed.SeasonNumber), 0)
			r.orderings[seasonID] = memOrdering{
				ItemID:   seasonID,
				Scheme:   DefaultOrderingScheme,
				ParentID: seriesID,
				SeriesID: seriesID,
				GroupNum: asset.Parsed.SeasonNumber,
				ItemNum:  asset.Parsed.SeasonNumber,
			}
			itemID = r.upsertItemLocked(libraryID, ItemKindEpisode, asset.Parsed.CanonicalKey, asset.Parsed.Title, asset.Parsed.SortTitle, asset.Parsed.ReleaseYear)
			r.orderings[itemID] = memOrdering{
				ItemID:   itemID,
				Scheme:   DefaultOrderingScheme,
				ParentID: seasonID,
				SeriesID: seriesID,
				GroupNum: asset.Parsed.SeasonNumber,
				ItemNum:  asset.Parsed.EpisodeNumber,
			}
		default:
			itemID = r.upsertItemLocked(libraryID, asset.Parsed.Kind, asset.Parsed.CanonicalKey, asset.Parsed.Title, asset.Parsed.SortTitle, asset.Parsed.ReleaseYear)
		}

		versionID := r.ensureVersionLocked(itemID, asset.Parsed.VersionLabel)
		mapKey := fmt.Sprintf("%d:%s", libraryID, asset.RelPath)
		existing := r.assetsByLibPath[mapKey]
		var assetID int64
		rev := asset.MediaRevision
		if rev < 1 {
			rev = 1
		}
		if existing != nil {
			assetID = existing.ID
			if existing.MediaRevision+1 > rev {
				rev = existing.MediaRevision + 1
			}
		} else {
			assetID = r.allocID()
		}

		r.assetsByLibPath[mapKey] = &memAsset{
			ID:               assetID,
			LibraryID:        libraryID,
			VersionID:        versionID,
			PartIndex:        asset.Parsed.PartIndex,
			RelPath:          asset.RelPath,
			FileSize:         asset.FileSize,
			MtimeNS:          asset.MtimeNS,
			Fingerprint:      asset.Fingerprint,
			MediaRevision:    rev,
			Status:           "active",
			ProbeSource:      asset.Facts.ProbeSource,
			DurationMS:       asset.Facts.DurationMS,
			Streams:          append([]probe.StreamFacts(nil), asset.Facts.Streams...),
			SidecarSubtitles: append([]string(nil), asset.SidecarSubtitles...),
		}

		records = append(records, UpsertedRecord{
			ItemID:        itemID,
			VersionID:     versionID,
			AssetID:       assetID,
			RelPath:       asset.RelPath,
			MediaRevision: rev,
		})
	}
	return records, nil
}

func (r *memoryRepo) MarkMissing(_ context.Context, libraryID int64, relPaths []string) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	marked := 0
	for _, p := range relPaths {
		key := fmt.Sprintf("%d:%s", libraryID, p)
		if a, ok := r.assetsByLibPath[key]; ok && a.Status == "active" {
			a.Status = "missing"
			marked++
		}
	}
	return marked, nil
}

func (r *memoryRepo) RelocateAssets(_ context.Context, libraryID int64, moves []RelocateRequest) ([]UpsertedRecord, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	records := make([]UpsertedRecord, 0, len(moves))
	for _, m := range moves {
		var oldKey string
		var target *memAsset
		for k, a := range r.assetsByLibPath {
			if a.LibraryID == libraryID && a.ID == m.AssetID {
				oldKey = k
				target = a
				break
			}
		}
		if target == nil {
			continue
		}
		delete(r.assetsByLibPath, oldKey)
		target.RelPath = m.NewRelPath
		target.MtimeNS = m.MtimeNS
		target.Status = "active"
		newKey := fmt.Sprintf("%d:%s", libraryID, m.NewRelPath)
		r.assetsByLibPath[newKey] = target

		var itemID int64
		if v := r.versionsByID[target.VersionID]; v != nil {
			itemID = v.ItemID
		}
		records = append(records, UpsertedRecord{
			ItemID:        itemID,
			VersionID:     target.VersionID,
			AssetID:       target.ID,
			RelPath:       target.RelPath,
			MediaRevision: target.MediaRevision,
		})
	}
	return records, nil
}

// --- Spy FallbackProber ---

type spyFallbackProber struct {
	calls atomic.Int64
	facts probe.AssetFacts
}

func (s *spyFallbackProber) ProbeFallback(_ context.Context, _ storage.Backend, _ string) (probe.AssetFacts, error) {
	s.calls.Add(1)
	return s.facts, nil
}

// --- Synthetic MP4 & MKV builders (parsed natively by kernel/probe) ---

type testBitWriter struct {
	buf []byte
	bit int
}

func (w *testBitWriter) writeBits(val uint32, n int) {
	for i := n - 1; i >= 0; i-- {
		if w.bit%8 == 0 {
			w.buf = append(w.buf, 0)
		}
		if (val>>i)&1 != 0 {
			w.buf[len(w.buf)-1] |= 1 << (7 - (w.bit % 8))
		}
		w.bit++
	}
}

func (w *testBitWriter) writeUE(val uint32) {
	code := val + 1
	bitsLen := 0
	for tmp := code; tmp > 0; tmp >>= 1 {
		bitsLen++
	}
	for i := 0; i < bitsLen-1; i++ {
		w.writeBits(0, 1)
	}
	w.writeBits(code, bitsLen)
}

func buildTestH264AVCC(width, height int) []byte {
	var bw testBitWriter
	bw.writeBits(100, 8) // High profile
	bw.writeBits(0, 8)
	bw.writeBits(40, 8) // Level 4.0
	bw.writeUE(0)
	bw.writeUE(1) // 4:2:0
	bw.writeUE(0) // 8-bit luma
	bw.writeUE(0) // 8-bit chroma
	bw.writeBits(0, 1)
	bw.writeBits(0, 1)
	bw.writeUE(0)
	bw.writeUE(0)
	bw.writeUE(0)
	bw.writeUE(4)
	bw.writeBits(0, 1)

	mbW := (width + 15) / 16
	mbH := (height + 15) / 16
	bw.writeUE(uint32(mbW - 1))
	bw.writeUE(uint32(mbH - 1))
	bw.writeBits(1, 1)
	bw.writeBits(1, 1)

	cropR := (mbW*16 - width) / 2
	cropB := (mbH*16 - height) / 2
	if cropR > 0 || cropB > 0 {
		bw.writeBits(1, 1)
		bw.writeUE(0)
		bw.writeUE(uint32(cropR))
		bw.writeUE(0)
		bw.writeUE(uint32(cropB))
	} else {
		bw.writeBits(0, 1)
	}

	bw.writeBits(1, 1) // VUI present
	bw.writeBits(0, 1)
	bw.writeBits(0, 1)
	bw.writeBits(1, 1)
	bw.writeBits(5, 3)
	bw.writeBits(0, 1)
	bw.writeBits(1, 1)
	bw.writeBits(1, 8) // bt709 primaries
	bw.writeBits(1, 8) // bt709 transfer (SDR)
	bw.writeBits(1, 8) // bt709 matrix
	bw.writeBits(1, 1)

	spsNAL := append([]byte{0x67}, bw.buf...)
	avcc := []byte{1, 100, 0, 40, 0xFF, 0xE1}
	avcc = binary.BigEndian.AppendUint16(avcc, uint16(len(spsNAL)))
	avcc = append(avcc, spsNAL...)
	avcc = append(avcc, 0)
	return avcc
}

func mp4Box(typ string, payload []byte) []byte {
	out := make([]byte, 8+len(payload))
	binary.BigEndian.PutUint32(out[0:4], uint32(len(out)))
	copy(out[4:8], typ)
	copy(out[8:], payload)
	return out
}

func mp4FullBox(typ string, version byte, flags uint32, payload []byte) []byte {
	body := make([]byte, 4+len(payload))
	body[0] = version
	body[1] = byte(flags >> 16)
	body[2] = byte(flags >> 8)
	body[3] = byte(flags)
	copy(body[4:], payload)
	return mp4Box(typ, body)
}

func buildTestESDS(asc []byte) []byte {
	decSpec := append([]byte{0x05, byte(len(asc))}, asc...)
	decCfgBody := append([]byte{0x40, 0x15, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}, decSpec...)
	decCfg := append([]byte{0x04, byte(len(decCfgBody))}, decCfgBody...)
	esBody := append([]byte{0, 0, 0}, decCfg...)
	es := append([]byte{0x03, byte(len(esBody))}, esBody...)
	return append([]byte{0, 0, 0, 0}, es...)
}

func buildSyntheticMP4(durationMS uint32, padBytes int, withSub bool) []byte {
	encodeLang := func(lang string) uint16 {
		return uint16(lang[0]-0x60)<<10 | uint16(lang[1]-0x60)<<5 | uint16(lang[2]-0x60)
	}

	ftypPayload := append([]byte("isom"), 0, 0, 0, 0)
	ftypPayload = append(ftypPayload, []byte("isom")...)
	ftyp := mp4Box("ftyp", ftypPayload)

	mvhdBody := make([]byte, 96)
	binary.BigEndian.PutUint32(mvhdBody[8:12], 1000)
	binary.BigEndian.PutUint32(mvhdBody[12:16], durationMS)
	mvhd := mp4FullBox("mvhd", 0, 0, mvhdBody)

	makeTKHD := func(trackID uint32, w, h uint16, enabled bool) []byte {
		body := make([]byte, 80)
		binary.BigEndian.PutUint32(body[8:12], trackID)
		binary.BigEndian.PutUint32(body[16:20], durationMS)
		binary.BigEndian.PutUint32(body[36:40], 0x00010000)
		binary.BigEndian.PutUint32(body[52:56], 0x00010000)
		binary.BigEndian.PutUint32(body[68:72], 0x40000000)
		binary.BigEndian.PutUint32(body[72:76], uint32(w)<<16)
		binary.BigEndian.PutUint32(body[76:80], uint32(h)<<16)
		var flags uint32
		if enabled {
			flags = 3
		}
		return mp4FullBox("tkhd", 0, flags, body)
	}
	makeMDHD := func(ts, dur uint32, lang string) []byte {
		body := make([]byte, 20)
		binary.BigEndian.PutUint32(body[8:12], ts)
		binary.BigEndian.PutUint32(body[12:16], dur)
		binary.BigEndian.PutUint16(body[16:18], encodeLang(lang))
		return mp4FullBox("mdhd", 0, 0, body)
	}
	makeHDLR := func(handler string) []byte {
		body := make([]byte, 21)
		copy(body[4:8], handler)
		return mp4FullBox("hdlr", 0, 0, body)
	}

	avcc := buildTestH264AVCC(1920, 1080)
	vEntry := make([]byte, 78)
	binary.BigEndian.PutUint16(vEntry[24:26], 1920)
	binary.BigEndian.PutUint16(vEntry[26:28], 1080)
	vEntry = append(vEntry, mp4Box("avcC", avcc)...)
	vSTSD := mp4FullBox("stsd", 0, 0, append([]byte{0, 0, 0, 1}, mp4Box("avc1", vEntry)...))
	vTrak := mp4Box("trak", bytes.Join([][]byte{
		makeTKHD(1, 1920, 1080, true),
		mp4Box("mdia", bytes.Join([][]byte{
			makeMDHD(90000, 900000, "und"),
			makeHDLR("vide"),
			mp4Box("minf", mp4Box("stbl", vSTSD)),
		}, nil)),
	}, nil))

	asc := []byte{0x11, 0x90}
	aEntry := make([]byte, 28)
	binary.BigEndian.PutUint16(aEntry[16:18], 2)
	binary.BigEndian.PutUint16(aEntry[18:20], 16)
	binary.BigEndian.PutUint32(aEntry[24:28], 48000<<16)
	aEntry = append(aEntry, mp4Box("esds", buildTestESDS(asc))...)
	aSTSD := mp4FullBox("stsd", 0, 0, append([]byte{0, 0, 0, 1}, mp4Box("mp4a", aEntry)...))
	aTrak := mp4Box("trak", bytes.Join([][]byte{
		makeTKHD(2, 0, 0, true),
		mp4Box("mdia", bytes.Join([][]byte{
			makeMDHD(48000, 480000, "eng"),
			makeHDLR("soun"),
			mp4Box("minf", mp4Box("stbl", aSTSD)),
		}, nil)),
	}, nil))

	moovParts := [][]byte{mvhd, vTrak, aTrak}
	if withSub {
		sSTSD := mp4FullBox("stsd", 0, 0, append([]byte{0, 0, 0, 1}, mp4Box("tx3g", make([]byte, 16))...))
		sTrak := mp4Box("trak", bytes.Join([][]byte{
			makeTKHD(3, 0, 0, false),
			mp4Box("mdia", bytes.Join([][]byte{
				makeMDHD(1000, durationMS, "eng"),
				makeHDLR("sbtl"),
				mp4Box("minf", mp4Box("stbl", sSTSD)),
			}, nil)),
		}, nil))
		moovParts = append(moovParts, sTrak)
	}

	moov := mp4Box("moov", bytes.Join(moovParts, nil))
	mdat := mp4Box("mdat", make([]byte, 512+padBytes))
	return bytes.Join([][]byte{ftyp, moov, mdat}, nil)
}

func ebmlElem(id uint32, payload []byte) []byte {
	var out []byte
	switch {
	case id <= 0xFF:
		out = append(out, byte(id))
	case id <= 0xFFFF:
		out = binary.BigEndian.AppendUint16(out, uint16(id))
	case id <= 0xFFFFFF:
		out = append(out, byte(id>>16), byte(id>>8), byte(id))
	default:
		out = binary.BigEndian.AppendUint32(out, id)
	}
	v := uint64(len(payload))
	switch {
	case v < (1<<7)-1:
		out = append(out, byte(v)|0x80)
	case v < (1<<14)-1:
		out = append(out, byte(v>>8)|0x40, byte(v))
	default:
		out = append(out, byte(v>>16)|0x20, byte(v>>8), byte(v))
	}
	return append(out, payload...)
}

func ebmlUint(id uint32, v uint64) []byte {
	if v == 0 {
		return ebmlElem(id, []byte{0})
	}
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], v)
	i := 0
	for i < 7 && buf[i] == 0 {
		i++
	}
	return ebmlElem(id, buf[i:])
}

func ebmlFloat64(id uint32, v float64) []byte {
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], math.Float64bits(v))
	return ebmlElem(id, buf[:])
}

func buildSyntheticMKV(durationMS float64, width, height uint64, withSub bool) []byte {
	hvcc := make([]byte, 23)
	hvcc[0] = 1
	hvcc[1] = 1 // Main
	hvcc[12] = 150
	hvcc[16] = 0xFD // 4:2:0
	hvcc[17] = 0xF8 // 8-bit luma
	hvcc[18] = 0xF8 // 8-bit chroma
	hvcc[21] = 0xFF

	ac3 := make([]byte, 32)
	ac3[0], ac3[1] = 0x0b, 0x77
	ac3[4] = 0x1c
	ac3[5] = 8 << 3
	ac3[6] = 0xe1

	infoEl := ebmlElem(0x1549A966, append(
		ebmlUint(0x2AD7B1, 1_000_000),
		ebmlFloat64(0x4489, durationMS)...,
	))

	videoTrack := ebmlElem(0xAE, bytes.Join([][]byte{
		ebmlUint(0xD7, 1),
		ebmlUint(0x83, 1),
		ebmlElem(0x86, []byte("V_MPEGH/ISO/HEVC")),
		ebmlElem(0x63A2, hvcc),
		ebmlElem(0xE0, bytes.Join([][]byte{
			ebmlUint(0xB0, width),
			ebmlUint(0xBA, height),
			ebmlElem(0x55B0, bytes.Join([][]byte{
				ebmlUint(0x55BB, 1),
				ebmlUint(0x55BA, 1),
				ebmlUint(0x55B1, 1),
			}, nil)),
		}, nil)),
	}, nil))

	audioTrack := ebmlElem(0xAE, bytes.Join([][]byte{
		ebmlUint(0xD7, 2),
		ebmlUint(0x83, 2),
		ebmlElem(0x22B59C, []byte("eng")),
		ebmlElem(0x86, []byte("A_AC3")),
		ebmlElem(0xE1, append(ebmlFloat64(0xB5, 48000), ebmlUint(0x9F, 6)...)),
	}, nil))

	trackList := [][]byte{videoTrack, audioTrack}
	if withSub {
		subTrack := ebmlElem(0xAE, bytes.Join([][]byte{
			ebmlUint(0xD7, 3),
			ebmlUint(0x83, 0x11),
			ebmlUint(0x88, 0),
			ebmlUint(0x55AA, 1),
			ebmlElem(0x536E, []byte("Signs")),
			ebmlElem(0x22B59C, []byte("eng")),
			ebmlElem(0x86, []byte("S_TEXT/ASS")),
		}, nil))
		trackList = append(trackList, subTrack)
	}

	tracksEl := ebmlElem(0x1654AE6B, bytes.Join(trackList, nil))
	ac3Block := append([]byte{0x82, 0x00, 0x00, 0x80}, ac3...)
	clusterEl := ebmlElem(0x1F43B675, append(
		ebmlUint(0xE7, 0),
		ebmlElem(0xA3, ac3Block)...,
	))

	return append(
		ebmlElem(0x1A45DFA3, ebmlElem(0x4282, []byte("matroska"))),
		ebmlElem(0x18538067, bytes.Join([][]byte{infoEl, tracksEl, clusterEl}, nil))...,
	)
}

// --- Unit Tests ---

func TestParsePathAndSidecars(t *testing.T) {
	// Media and sidecar extension recognition.
	for _, p := range []string{"a.mp4", "a.m4v", "a.mkv", "a.webm", "a.mov", "a.avi", "a.ts", "a.m2ts", "a.flac", "a.mp3", "a.ogg", "a.opus", "a.m4a"} {
		if !IsMediaFile(p) {
			t.Errorf("IsMediaFile(%q) = false, want true", p)
		}
	}
	for _, p := range []string{"a.srt", "a.ass", "a.ssa", "a.vtt"} {
		if !IsSubtitleSidecar(p) || !IsSidecarFile(p) {
			t.Errorf("IsSubtitleSidecar(%q) = false, want true", p)
		}
	}
	for _, p := range []string{"movie.nfo", "Dune (2024).goby.json"} {
		if !IsMetadataSidecar(p) || !IsSidecarFile(p) {
			t.Errorf("IsMetadataSidecar(%q) = false, want true", p)
		}
	}

	// Multi-version movie grouping: 4K and 1080p must share the exact same CanonicalKey.
	m4k := ParsePath(LibraryKindMovie, "Movies/Dune (2024)/Dune (2024) - 4K.mkv")
	m1080 := ParsePath(LibraryKindMovie, "Movies/Dune (2024)/Dune (2024) - 1080p.mkv")
	mRemux := ParsePath(LibraryKindMovie, "Movies/Dune (2024)/Dune (2024) [4K REMUX].mkv")

	if m4k.Kind != ItemKindMovie || m4k.Title != "Dune" || m4k.ReleaseYear != 2024 || m4k.VersionLabel != "4K" {
		t.Fatalf("unexpected m4k parse: %+v", m4k)
	}
	if m1080.VersionLabel != "1080p" || mRemux.VersionLabel != "4K REMUX" {
		t.Fatalf("unexpected version labels: 1080p=%q remux=%q", m1080.VersionLabel, mRemux.VersionLabel)
	}
	if m4k.CanonicalKey != m1080.CanonicalKey || m4k.CanonicalKey != mRemux.CanonicalKey {
		t.Fatalf("multi-version canonical keys differ: %q vs %q vs %q", m4k.CanonicalKey, m1080.CanonicalKey, mRemux.CanonicalKey)
	}

	// Multi-disc parts share CanonicalKey and default version label while incrementing PartIndex.
	cd1 := ParsePath(LibraryKindMovie, "The Lord of the Rings (2001)/The Lord of the Rings (2001) - CD1.mkv")
	cd2 := ParsePath(LibraryKindMovie, "The Lord of the Rings (2001)/The Lord of the Rings (2001) - Part 2.mkv")
	if cd1.PartIndex != 1 || cd2.PartIndex != 2 {
		t.Fatalf("unexpected part indices: cd1=%d cd2=%d", cd1.PartIndex, cd2.PartIndex)
	}
	if cd1.CanonicalKey != cd2.CanonicalKey || cd1.VersionLabel != DefaultVersionLabel || cd2.VersionLabel != DefaultVersionLabel {
		t.Fatalf("multi-part grouping mismatch: cd1=%+v cd2=%+v", cd1, cd2)
	}
	if cd1.SortTitle != "Lord of the Rings" {
		t.Fatalf("SortTitle = %q, want %q", cd1.SortTitle, "Lord of the Rings")
	}

	// Parent folder year inheritance and CJK title preservation.
	inherited := ParsePath(LibraryKindMovie, "Interstellar (2014)/Interstellar - 4K.mkv")
	if inherited.ReleaseYear != 2014 || inherited.Title != "Interstellar" || inherited.VersionLabel != "4K" {
		t.Fatalf("unexpected inherited parse: %+v", inherited)
	}
	cjk := ParsePath(LibraryKindMovie, "千と千尋の神隠し (2001) - 1080p.mkv")
	if cjk.Title != "千と千尋の神隠し" || cjk.ReleaseYear != 2001 || cjk.CanonicalKey != "movie:千と千尋の神隠し:2001" {
		t.Fatalf("unexpected CJK parse: %+v", cjk)
	}

	// TV Series / Season / Episode parsing.
	ep1 := ParsePath(LibraryKindTV, "Breaking Bad (2008)/Season 1/Breaking Bad - S01E01 - Pilot [4K].mkv")
	ep1Alt := ParsePath(LibraryKindTV, "Breaking Bad (2008)/Season 1/Breaking Bad - S01E01 - Pilot [1080p].mp4")
	ep2 := ParsePath(LibraryKindTV, "Breaking Bad (2008)/Season 1/Breaking Bad - S01E02 - Cat's in the Bag.mkv")
	if ep1.Kind != ItemKindEpisode || ep1.SeriesTitle != "Breaking Bad" || ep1.SeasonNumber != 1 || ep1.EpisodeNumber != 1 || ep1.Title != "Pilot" || ep1.VersionLabel != "4K" {
		t.Fatalf("unexpected ep1 parse: %+v", ep1)
	}
	if ep1.CanonicalKey != ep1Alt.CanonicalKey || ep1Alt.VersionLabel != "1080p" {
		t.Fatalf("multi-version episode grouping mismatch: ep1=%+v ep1Alt=%+v", ep1, ep1Alt)
	}
	if ep1.SeriesCanonicalKey != ep2.SeriesCanonicalKey || ep1.SeasonCanonicalKey != ep2.SeasonCanonicalKey || ep2.EpisodeNumber != 2 {
		t.Fatalf("episode hierarchy mismatch: ep1=%+v ep2=%+v", ep1, ep2)
	}

	// Subtitle sidecar language & forced/default flag parsing.
	subInfo, ok := ParseSubtitleSidecar("Dune (2024)/Dune (2024) - 4K.mkv", "Dune (2024)/Dune (2024) - 4K.zh.forced.ass")
	if !ok || subInfo.Codec != "ass" || subInfo.Language != "zh" || !subInfo.IsForced || subInfo.IsDefault {
		t.Fatalf("unexpected subtitle sidecar parse: ok=%v info=%+v", ok, subInfo)
	}
	if _, ok := ParseSubtitleSidecar("Dune (2024)/Dune (2024) - 1080p.mkv", "Dune (2024)/Dune (2024) - 4K.zh.forced.ass"); ok {
		t.Fatal("sidecar matched wrong movie version")
	}
}

func TestScannerColdWarmDeltaAndMultiVersion(t *testing.T) {
	ctx := context.Background()

	movieBackend := storage.NewMemoryBackend()
	tvBackend := storage.NewMemoryBackend()
	repo := newMemoryRepo()
	queue := jobs.NewMemoryQueue()
	eventBus := bus.NewMemoryBus("test-node")
	defer func() { _ = eventBus.Close() }()
	fallback := &spyFallbackProber{}

	// Subscribe to bus.TopicCatalogDelta to verify delta notifications.
	var deltaMu sync.Mutex
	var deltaEvents []CatalogDeltaEvent
	unsub := eventBus.Subscribe(bus.TopicCatalogDelta, func(_ context.Context, ev bus.Event) {
		var d CatalogDeltaEvent
		if err := json.Unmarshal(ev.Payload, &d); err == nil {
			deltaMu.Lock()
			deltaEvents = append(deltaEvents, d)
			deltaMu.Unlock()
		}
	})
	defer unsub()

	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC).UnixNano()

	// Populate movie library: multi-version Dune (4K MKV + 1080p MP4) + sidecars + 2-part Matrix.
	dune4k := buildSyntheticMKV(155_000, 3840, 2160, true)
	dune1080 := buildSyntheticMP4(155_000, 0, false)
	matrixCD1 := buildSyntheticMP4(68_000, 0, false)
	matrixCD2 := buildSyntheticMP4(68_000, 64, false)

	mustPut := func(b *storage.MemoryBackend, rel string, data []byte, mtime int64) {
		t.Helper()
		if err := b.Put(rel, data, mtime, ""); err != nil {
			t.Fatalf("Put(%s): %v", rel, err)
		}
	}

	mustPut(movieBackend, "Dune (2024)/Dune (2024) - 4K.mkv", dune4k, t0)
	mustPut(movieBackend, "Dune (2024)/Dune (2024) - 1080p.mp4", dune1080, t0)
	mustPut(movieBackend, "Dune (2024)/Dune (2024) - 4K.en.srt", []byte("1\n00:00:01,000 --> 00:00:02,000\nHello\n"), t0)
	mustPut(movieBackend, "Dune (2024)/Dune (2024) - 4K.goby.json", []byte(`{"format_version":1}`), t0)
	mustPut(movieBackend, "Matrix (1999)/Matrix (1999) - CD1.mp4", matrixCD1, t0)
	mustPut(movieBackend, "Matrix (1999)/Matrix (1999) - CD2.mp4", matrixCD2, t0)

	// Populate TV library: Andor S01E01 (MKV with embedded ASS) + S01E02 (MP4 with tx3g).
	ep1Bytes := buildSyntheticMKV(42_000, 1920, 1080, true)
	ep2Bytes := buildSyntheticMP4(44_000, 0, true)
	mustPut(tvBackend, "Andor/Season 1/Andor - S01E01 - Kassa.mkv", ep1Bytes, t0)
	mustPut(tvBackend, "Andor/Season 1/Andor - S01E02 - That Would Be Me.mp4", ep2Bytes, t0)

	scanner := NewScanner(repo, queue, eventBus, fallback, ScannerConfig{
		Workers:   4,
		BatchSize: 64,
	})

	// --- 1. Cold scan (concurrent across both libraries) ---
	coldStats, err := scanner.ScanLibraries(ctx, []LibraryTarget{
		{LibraryID: 1, Kind: LibraryKindMovie, Backend: movieBackend},
		{LibraryID: 2, Kind: LibraryKindTV, Backend: tvBackend},
	})
	if err != nil {
		t.Fatalf("cold ScanLibraries failed: %v", err)
	}

	movieCold := coldStats[0]
	tvCold := coldStats[1]

	if movieCold.FilesVisited != 6 || movieCold.UnchangedSkipped != 0 || movieCold.ProbedNative != 4 || movieCold.ProbedFallback != 0 || movieCold.Upserted != 4 || movieCold.MarkedMissing != 0 {
		t.Fatalf("unexpected movie cold stats: %+v", movieCold)
	}
	if tvCold.FilesVisited != 2 || tvCold.UnchangedSkipped != 0 || tvCold.ProbedNative != 2 || tvCold.ProbedFallback != 0 || tvCold.Upserted != 2 || tvCold.MarkedMissing != 0 {
		t.Fatalf("unexpected tv cold stats: %+v", tvCold)
	}
	if fallback.calls.Load() != 0 {
		t.Fatalf("expected 0 fallback probe invocations, got %d", fallback.calls.Load())
	}

	// Verify multi-version movie grouping: Dune (2024) has 1 catalog_item and 2 media_versions (4K & 1080p).
	duneItem := repo.itemsByKey[dbScopedCanonicalKey(1, "movie:dune:2024")]
	if duneItem == nil {
		t.Fatal("missing canonical Dune (2024) catalog item")
	}
	duneVersions := repo.versionsByItem[duneItem.ID]
	if len(duneVersions) != 2 {
		t.Fatalf("Dune (2024) media_versions = %d, want 2", len(duneVersions))
	}

	// Verify multi-part Matrix (1999) has 1 catalog_item, 1 media_version, and 2 assets with part_index 1 and 2.
	matrixItem := repo.itemsByKey[dbScopedCanonicalKey(1, "movie:matrix:1999")]
	if matrixItem == nil {
		t.Fatal("missing canonical Matrix (1999) catalog item")
	}
	if len(repo.versionsByItem[matrixItem.ID]) != 1 {
		t.Fatalf("Matrix (1999) media_versions = %d, want 1", len(repo.versionsByItem[matrixItem.ID]))
	}

	// Verify sidecar subtitle attached to Dune 4K MKV.
	dune4kAsset := repo.assetsByLibPath["1:Dune (2024)/Dune (2024) - 4K.mkv"]
	if dune4kAsset == nil || len(dune4kAsset.SidecarSubtitles) != 1 || dune4kAsset.SidecarSubtitles[0] != "Dune (2024)/Dune (2024) - 4K.en.srt" {
		t.Fatalf("unexpected Dune 4K sidecar subtitles: %+v", dune4kAsset)
	}
	if dune4kAsset.DurationMS != 155_000 {
		t.Fatalf("Dune 4K DurationMS = %d, want 155000", dune4kAsset.DurationMS)
	}

	// Verify TV hierarchy: Series -> Season 1 -> S01E01 & S01E02.
	seriesItem := repo.itemsByKey[dbScopedCanonicalKey(2, "series:andor")]
	seasonItem := repo.itemsByKey[dbScopedCanonicalKey(2, "season:andor:s01")]
	ep1Item := repo.itemsByKey[dbScopedCanonicalKey(2, "episode:andor:s01e01")]
	ep2Item := repo.itemsByKey[dbScopedCanonicalKey(2, "episode:andor:s01e02")]
	if seriesItem == nil || seasonItem == nil || ep1Item == nil || ep2Item == nil {
		t.Fatalf("missing TV hierarchy items: series=%v season=%v ep1=%v ep2=%v", seriesItem, seasonItem, ep1Item, ep2Item)
	}
	if ord := repo.orderings[ep2Item.ID]; ord.SeriesID != seriesItem.ID || ord.ParentID != seasonItem.ID || ord.GroupNum != 1 || ord.ItemNum != 2 {
		t.Fatalf("unexpected ep2 ordering: %+v", ord)
	}

	// Verify async jobs enqueued:
	// MetadataImport: Dune (1, deduped across 2 versions), Matrix (1, deduped across 2 parts), Andor E1 (1), Andor E2 (1) = 4
	// SubtitleExtract: Dune 4K (embedded ASS + sidecar SRT), Andor E1 (embedded ASS), Andor E2 (embedded tx3g) = 3
	// Total = 7 jobs.
	totalColdJobs := movieCold.JobsEnqueued + tvCold.JobsEnqueued
	if totalColdJobs != 7 {
		t.Fatalf("total cold JobsEnqueued = %d, want 7 (movie=%d tv=%d)", totalColdJobs, movieCold.JobsEnqueued, tvCold.JobsEnqueued)
	}

	var metaJobs, subJobs int
	for {
		j, err := queue.ClaimNext(ctx, "test-worker", []string{jobs.KindMetadataImport, jobs.KindSubtitleExtract}, time.Minute)
		if err != nil {
			t.Fatalf("ClaimNext: %v", err)
		}
		if j == nil {
			break
		}
		switch j.Kind {
		case jobs.KindMetadataImport:
			metaJobs++
		case jobs.KindSubtitleExtract:
			subJobs++
		}
		_ = queue.Complete(ctx, j.ID, "test-worker")
	}
	if metaJobs != 4 || subJobs != 3 {
		t.Fatalf("claimed jobs: metadata_import=%d subtitle_extract=%d, want 4 and 3", metaJobs, subJobs)
	}

	// Verify TopicCatalogDelta published for both libraries.
	deltaMu.Lock()
	coldDeltaCount := len(deltaEvents)
	deltaEvents = nil
	deltaMu.Unlock()
	if coldDeltaCount != 2 {
		t.Fatalf("cold TopicCatalogDelta events = %d, want 2", coldDeltaCount)
	}

	// --- 2. Warm no-change rescan ---
	warmStats, err := scanner.ScanLibrary(ctx, LibraryTarget{
		LibraryID: 1,
		Kind:      LibraryKindMovie,
		Backend:   movieBackend,
	})
	if err != nil {
		t.Fatalf("warm ScanLibrary failed: %v", err)
	}
	if warmStats.FilesVisited != 6 || warmStats.UnchangedSkipped != 4 || warmStats.ProbedNative != 0 || warmStats.ProbedFallback != 0 || warmStats.Upserted != 0 || warmStats.MarkedMissing != 0 || warmStats.JobsEnqueued != 0 {
		t.Fatalf("unexpected warm rescan stats: %+v", warmStats)
	}
	deltaMu.Lock()
	warmDeltaCount := len(deltaEvents)
	deltaMu.Unlock()
	if warmDeltaCount != 0 {
		t.Fatalf("expected 0 TopicCatalogDelta events on no-change warm rescan, got %d", warmDeltaCount)
	}

	// --- 3. Incremental delta rescan (1 new, 1 modified, 1 deleted) ---
	t1 := t0 + int64(time.Minute)
	// Add 1 new file.
	mustPut(movieBackend, "Inception (2010)/Inception (2010) [4K REMUX].mkv", buildSyntheticMKV(148_000, 3840, 2160, true), t1)
	// Modify 1 existing file (different size and mtime).
	mustPut(movieBackend, "Dune (2024)/Dune (2024) - 1080p.mp4", buildSyntheticMP4(156_000, 256, true), t1)
	// Delete 1 existing file.
	if err := movieBackend.Delete("Dune (2024)/Dune (2024) - 4K.mkv"); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	deltaStats, err := scanner.ScanLibrary(ctx, LibraryTarget{
		LibraryID: 1,
		Kind:      LibraryKindMovie,
		Backend:   movieBackend,
	})
	if err != nil {
		t.Fatalf("delta ScanLibrary failed: %v", err)
	}

	if deltaStats.UnchangedSkipped != 2 || deltaStats.ProbedNative != 2 || deltaStats.ProbedFallback != 0 || deltaStats.Upserted != 2 || deltaStats.MarkedMissing != 1 {
		t.Fatalf("unexpected incremental delta stats: %+v", deltaStats)
	}
	if fallback.calls.Load() != 0 {
		t.Fatalf("expected 0 fallback probes after delta scan, got %d", fallback.calls.Load())
	}

	// Deleted asset is marked missing, while canonical Dune catalog_item remains intact.
	if a := repo.assetsByLibPath["1:Dune (2024)/Dune (2024) - 4K.mkv"]; a == nil || a.Status != "missing" {
		t.Fatalf("deleted asset status = %+v, want missing", a)
	}
	if repo.itemsByKey[dbScopedCanonicalKey(1, "movie:dune:2024")] == nil {
		t.Fatal("canonical Dune catalog_item was unexpectedly deleted")
	}

	// Modified asset bumped MediaRevision to 2.
	if a := repo.assetsByLibPath["1:Dune (2024)/Dune (2024) - 1080p.mp4"]; a == nil || a.MediaRevision != 2 || a.DurationMS != 156_000 {
		t.Fatalf("modified asset = %+v, want MediaRevision=2 DurationMS=156000", a)
	}

	// Verify TopicCatalogDelta published with exact delta counts.
	deltaMu.Lock()
	defer deltaMu.Unlock()
	if len(deltaEvents) != 1 || deltaEvents[0].LibraryID != 1 || deltaEvents[0].Upserted != 2 || deltaEvents[0].MarkedMissing != 1 {
		t.Fatalf("unexpected delta bus events: %+v", deltaEvents)
	}
	if deltaStats.JobsEnqueued != 4 {
		// 2 MetadataImport (Inception + Dune) + 2 SubtitleExtract (Inception + modified Dune 1080p with sub)
		t.Fatalf("delta JobsEnqueued = %d, want 4", deltaStats.JobsEnqueued)
	}
}

func TestScannerFallbackProberAndBatchFlushing(t *testing.T) {
	ctx := context.Background()
	backend := storage.NewMemoryBackend()
	repo := newMemoryRepo()
	fallback := &spyFallbackProber{
		facts: probe.AssetFacts{
			Container:   "avi",
			DurationMS:  95_000,
			BitrateBPS:  1_200_000,
			ProbeSource: "ffprobe",
			Streams: []probe.StreamFacts{
				{Index: 0, Kind: probe.KindVideo, Codec: "mpeg4", Width: 720, Height: 480},
			},
		},
	}

	t0 := time.Now().UnixNano()
	// 4 native MP4s + 1 exotic AVI that forces FallbackProber.
	for i := 1; i <= 4; i++ {
		name := fmt.Sprintf("Movie %d (202%d).mp4", i, i)
		if err := backend.Put(name, buildSyntheticMP4(uint32(10_000*i), 0, false), t0, ""); err != nil {
			t.Fatalf("Put(%s): %v", name, err)
		}
	}
	if err := backend.Put("Classic (1998).avi", []byte("RIFF\x00\x00\x00\x00AVI LISTstubpayload"), t0, ""); err != nil {
		t.Fatalf("Put(avi): %v", err)
	}

	scanner := NewScanner(repo, nil, nil, fallback, ScannerConfig{
		Workers:   2,
		BatchSize: 2,
	})
	stats, err := scanner.ScanLibrary(ctx, LibraryTarget{
		LibraryID: 9,
		Kind:      LibraryKindMovie,
		Backend:   backend,
	})
	if err != nil {
		t.Fatalf("ScanLibrary failed: %v", err)
	}

	if stats.ProbedNative != 4 || stats.ProbedFallback != 1 || stats.Upserted != 5 {
		t.Fatalf("unexpected stats: %+v", stats)
	}
	if fallback.calls.Load() != 1 {
		t.Fatalf("fallback calls = %d, want 1", fallback.calls.Load())
	}
	// BatchSize=2 with 5 files -> 3 UpsertBatch calls (2, 2, 1).
	if repo.upsertCalls != 3 {
		t.Fatalf("UpsertBatch calls = %d (batchSizes=%v), want 3", repo.upsertCalls, repo.batchSizes)
	}
	if a := repo.assetsByLibPath["9:Classic (1998).avi"]; a == nil || a.ProbeSource != "ffprobe" || a.DurationMS != 95_000 {
		t.Fatalf("unexpected fallback asset: %+v", a)
	}
}

func TestScannerMultiLibraryCanonicalKeyIsolation(t *testing.T) {
	ctx := context.Background()
	lib4kBackend := storage.NewMemoryBackend()
	lib1080Backend := storage.NewMemoryBackend()
	repo := newMemoryRepo()
	queue := jobs.NewMemoryQueue()

	t0 := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC).UnixNano()
	if err := lib4kBackend.Put("Dune (2024)/Dune (2024) - 4K.mkv", buildSyntheticMKV(155_000, 3840, 2160, false), t0, ""); err != nil {
		t.Fatalf("Put 4K: %v", err)
	}
	if err := lib1080Backend.Put("Dune (2024)/Dune (2024) - 1080p.mp4", buildSyntheticMP4(155_000, 0, false), t0, ""); err != nil {
		t.Fatalf("Put 1080p: %v", err)
	}

	scanner := NewScanner(repo, queue, nil, nil, ScannerConfig{Workers: 2, BatchSize: 16})
	stats, err := scanner.ScanLibraries(ctx, []LibraryTarget{
		{LibraryID: 10, Kind: LibraryKindMovie, Backend: lib4kBackend},
		{LibraryID: 20, Kind: LibraryKindMovie, Backend: lib1080Backend},
	})
	if err != nil {
		t.Fatalf("ScanLibraries failed: %v", err)
	}
	if stats[0].Upserted != 1 || stats[1].Upserted != 1 {
		t.Fatalf("unexpected multi-library stats: %+v", stats)
	}

	itemLib10 := repo.itemsByKey[dbScopedCanonicalKey(10, "movie:dune:2024")]
	itemLib20 := repo.itemsByKey[dbScopedCanonicalKey(20, "movie:dune:2024")]
	if itemLib10 == nil || itemLib20 == nil {
		t.Fatalf("expected isolated catalog items in both libraries: lib10=%v lib20=%v", itemLib10, itemLib20)
	}
	if itemLib10.ID == itemLib20.ID {
		t.Fatalf("separate libraries collided on item ID %d", itemLib10.ID)
	}
	if itemLib10.CanonicalKey != "movie:dune:2024" || itemLib20.CanonicalKey != "movie:dune:2024" {
		t.Fatalf("unexpected canonical keys: lib10=%q lib20=%q", itemLib10.CanonicalKey, itemLib20.CanonicalKey)
	}
	if itemLib10.LibraryID != 10 || itemLib20.LibraryID != 20 {
		t.Fatalf("unexpected library IDs: lib10=%d lib20=%d", itemLib10.LibraryID, itemLib20.LibraryID)
	}

	// Both libraries should enqueue independent metadata import jobs.
	if stats[0].JobsEnqueued != 1 || stats[1].JobsEnqueued != 1 {
		t.Fatalf("expected 1 metadata job per library, got lib10=%d lib20=%d", stats[0].JobsEnqueued, stats[1].JobsEnqueued)
	}
}

type spyStreamBackend struct {
	*storage.MemoryBackend
	walkCalls       atomic.Int32
	walkStreamCalls atomic.Int32
}

func (b *spyStreamBackend) Walk(ctx context.Context, prefix, cursor string, pageSize int) (storage.WalkPage, error) {
	b.walkCalls.Add(1)
	return b.MemoryBackend.Walk(ctx, prefix, cursor, pageSize)
}

func (b *spyStreamBackend) WalkStream(ctx context.Context, prefix string, fn func(storage.FileEntry) error) error {
	b.walkStreamCalls.Add(1)
	return b.MemoryBackend.WalkStream(ctx, prefix, fn)
}

type walkOnlyBackend struct {
	inner     *storage.MemoryBackend
	walkCalls atomic.Int32
}

func (b *walkOnlyBackend) Walk(ctx context.Context, prefix, cursor string, pageSize int) (storage.WalkPage, error) {
	b.walkCalls.Add(1)
	return b.inner.Walk(ctx, prefix, cursor, pageSize)
}

func (b *walkOnlyBackend) Stat(ctx context.Context, relPath string) (storage.FileEntry, error) {
	return b.inner.Stat(ctx, relPath)
}

func (b *walkOnlyBackend) OpenRange(ctx context.Context, relPath string, offset, length int64) (io.ReadCloser, error) {
	return b.inner.OpenRange(ctx, relPath, offset, length)
}

func (b *walkOnlyBackend) OpenReaderAt(ctx context.Context, relPath string) (storage.ReaderAtCloser, int64, error) {
	return b.inner.OpenReaderAt(ctx, relPath)
}

func (b *walkOnlyBackend) Close() error {
	return b.inner.Close()
}

func TestScannerPrefersWalkStreamWithPaginatedFallback(t *testing.T) {
	ctx := context.Background()
	mem := storage.NewMemoryBackend()
	t0 := time.Now().UnixNano()
	for i := 1; i <= 5; i++ {
		name := fmt.Sprintf("Film %d (202%d).mp4", i, i)
		if err := mem.Put(name, buildSyntheticMP4(uint32(10_000*i), 0, false), t0, ""); err != nil {
			t.Fatalf("Put(%s): %v", name, err)
		}
	}

	// 1. Backend implementing storage.StreamWalker must use WalkStream in a single pass.
	streamSpy := &spyStreamBackend{MemoryBackend: mem}
	repoStream := newMemoryRepo()
	scannerStream := NewScanner(repoStream, nil, nil, nil, ScannerConfig{Workers: 2, BatchSize: 16, WalkPageSize: 2})
	stStream, err := scannerStream.ScanLibrary(ctx, LibraryTarget{
		LibraryID: 1,
		Kind:      LibraryKindMovie,
		Backend:   streamSpy,
	})
	if err != nil {
		t.Fatalf("ScanLibrary (WalkStream): %v", err)
	}
	if streamSpy.walkStreamCalls.Load() != 1 || streamSpy.walkCalls.Load() != 0 {
		t.Fatalf("expected WalkStream=1 Walk=0, got WalkStream=%d Walk=%d", streamSpy.walkStreamCalls.Load(), streamSpy.walkCalls.Load())
	}
	if stStream.FilesVisited != 5 || stStream.Upserted != 5 {
		t.Fatalf("unexpected WalkStream stats: %+v", stStream)
	}

	// 2. Backend without storage.StreamWalker must fall back cleanly to paginated Walk.
	walkOnly := &walkOnlyBackend{inner: mem}
	repoWalk := newMemoryRepo()
	scannerWalk := NewScanner(repoWalk, nil, nil, nil, ScannerConfig{Workers: 2, BatchSize: 16, WalkPageSize: 2})
	stWalk, err := scannerWalk.ScanLibrary(ctx, LibraryTarget{
		LibraryID: 1,
		Kind:      LibraryKindMovie,
		Backend:   walkOnly,
	})
	if err != nil {
		t.Fatalf("ScanLibrary (Walk fallback): %v", err)
	}
	if walkOnly.walkCalls.Load() != 3 {
		t.Fatalf("expected 3 paginated Walk calls (pageSize=2 for 5 files), got %d", walkOnly.walkCalls.Load())
	}
	if stWalk.FilesVisited != stStream.FilesVisited || stWalk.Upserted != stStream.Upserted {
		t.Fatalf("Walk fallback stats %+v != WalkStream stats %+v", stWalk, stStream)
	}
}

type countingReaderAt struct {
	inner     io.ReaderAt
	bytesRead atomic.Int64
}

func (c *countingReaderAt) ReadAt(p []byte, off int64) (int, error) {
	n, err := c.inner.ReadAt(p, off)
	c.bytesRead.Add(int64(n))
	return n, err
}

func TestComputeFingerprintDeterminismAndSensitivity(t *testing.T) {
	// 1. Empty file (size == 0) produces deterministic "pf1:" + sha256(size=0)[:16].
	var zeroSize [8]byte
	wantZeroSum := sha256.Sum256(zeroSize[:])
	wantZeroFP := "pf1:" + hex.EncodeToString(wantZeroSum[:16])

	fpZero, err := ComputeFingerprint(bytes.NewReader(nil), 0)
	if err != nil {
		t.Fatalf("ComputeFingerprint(size=0): %v", err)
	}
	if fpZero != wantZeroFP || len(fpZero) != 36 {
		t.Fatalf("empty fingerprint = %q (len=%d), want %q (len=36)", fpZero, len(fpZero), wantZeroFP)
	}

	makePayload := func(n int) []byte {
		b := make([]byte, n)
		for i := range b {
			b[i] = byte((i*31 + 17) & 0xFF)
		}
		return b
	}

	// 2. Small file (<= 64 KiB): deterministic and sensitive to any byte flip.
	small := makePayload(4 * 1024)
	fpSmall1, err := ComputeFingerprint(bytes.NewReader(small), int64(len(small)))
	if err != nil {
		t.Fatalf("ComputeFingerprint(small): %v", err)
	}
	fpSmall2, err := ComputeFingerprint(bytes.NewReader(small), int64(len(small)))
	if err != nil {
		t.Fatalf("ComputeFingerprint(small repeat): %v", err)
	}
	if fpSmall1 != fpSmall2 || !strings.HasPrefix(fpSmall1, "pf1:") || len(fpSmall1) != 36 {
		t.Fatalf("small fingerprint mismatch or bad format: %q vs %q", fpSmall1, fpSmall2)
	}
	smallFlip := append([]byte(nil), small...)
	smallFlip[len(smallFlip)/2] ^= 0x01
	fpSmallFlip, err := ComputeFingerprint(bytes.NewReader(smallFlip), int64(len(smallFlip)))
	if err != nil {
		t.Fatalf("ComputeFingerprint(small flip): %v", err)
	}
	if fpSmallFlip == fpSmall1 {
		t.Fatalf("single-byte flip in small file did not change fingerprint (%q)", fpSmall1)
	}

	// 3. Medium file (64 KiB < size <= 128 KiB): head + tail windows cover full file.
	med := makePayload(96 * 1024)
	fpMed, err := ComputeFingerprint(bytes.NewReader(med), int64(len(med)))
	if err != nil {
		t.Fatalf("ComputeFingerprint(medium): %v", err)
	}
	for _, pos := range []int{0, 1024, len(med) / 2, len(med) - 1} {
		mut := append([]byte(nil), med...)
		mut[pos] ^= 0x80
		fpMut, err := ComputeFingerprint(bytes.NewReader(mut), int64(len(mut)))
		if err != nil {
			t.Fatalf("ComputeFingerprint(medium flip @%d): %v", pos, err)
		}
		if fpMut == fpMed {
			t.Fatalf("single-byte flip at %d in medium file did not change fingerprint", pos)
		}
	}

	// 4. Large file (> 512 KiB): bounded <= 192 KiB I/O, sensitive in head/mid/tail.
	const largeSize = 600 * 1024
	large := makePayload(largeSize)
	cra := &countingReaderAt{inner: bytes.NewReader(large)}
	fpLarge, err := ComputeFingerprint(cra, largeSize)
	if err != nil {
		t.Fatalf("ComputeFingerprint(large): %v", err)
	}
	if len(fpLarge) != 36 || !strings.HasPrefix(fpLarge, "pf1:") {
		t.Fatalf("unexpected large fingerprint format: %q", fpLarge)
	}
	if cra.bytesRead.Load() > 3*FingerprintWindowBytes {
		t.Fatalf("ComputeFingerprint read %d bytes, want <= %d", cra.bytesRead.Load(), 3*FingerprintWindowBytes)
	}

	headPos := 123
	midPos := largeSize/2 + 7
	tailPos := largeSize - 17
	for name, pos := range map[string]int{"head": headPos, "middle": midPos, "tail": tailPos} {
		mut := append([]byte(nil), large...)
		mut[pos] ^= 0x42
		fpMut, err := ComputeFingerprint(bytes.NewReader(mut), largeSize)
		if err != nil {
			t.Fatalf("ComputeFingerprint(large %s flip): %v", name, err)
		}
		if fpMut == fpLarge {
			t.Fatalf("single-byte change in %s (offset %d) did not change fingerprint", name, pos)
		}
	}

	// Changing a byte in the unsampled gap between head (64 KiB) and middle (268 KiB)
	// leaves the partial fingerprint unchanged, confirming bounded sampling.
	gapMut := append([]byte(nil), large...)
	gapMut[100*1024] ^= 0xFF
	fpGap, err := ComputeFingerprint(bytes.NewReader(gapMut), largeSize)
	if err != nil {
		t.Fatalf("ComputeFingerprint(large gap): %v", err)
	}
	if fpGap != fpLarge {
		t.Fatalf("unexpected fingerprint change outside sampled windows: %q vs %q", fpGap, fpLarge)
	}
}

func TestScannerRelocatesRenamedAndMovedAssetPreservingAssetID(t *testing.T) {
	ctx := context.Background()
	backend := storage.NewMemoryBackend()
	repo := newMemoryRepo()
	queue := jobs.NewMemoryQueue()
	eventBus := bus.NewMemoryBus("test-node")
	defer func() { _ = eventBus.Close() }()

	var deltaMu sync.Mutex
	var deltaEvents []CatalogDeltaEvent
	unsub := eventBus.Subscribe(bus.TopicCatalogDelta, func(_ context.Context, ev bus.Event) {
		var d CatalogDeltaEvent
		if err := json.Unmarshal(ev.Payload, &d); err == nil {
			deltaMu.Lock()
			deltaEvents = append(deltaEvents, d)
			deltaMu.Unlock()
		}
	})
	defer unsub()

	t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC).UnixNano()
	origPath := "SciFi/Dune (2024)/Dune (2024) - 4K.mkv"
	mkvBytes := buildSyntheticMKV(155_000, 3840, 2160, true) // includes embedded subtitle stream
	if err := backend.Put(origPath, mkvBytes, t0, ""); err != nil {
		t.Fatalf("Put(orig): %v", err)
	}

	scanner := NewScanner(repo, queue, eventBus, nil, ScannerConfig{Workers: 2, BatchSize: 16})

	// 1. Initial cold scan.
	coldStats, err := scanner.ScanLibrary(ctx, LibraryTarget{
		LibraryID: 1,
		Kind:      LibraryKindMovie,
		Backend:   backend,
	})
	if err != nil {
		t.Fatalf("cold ScanLibrary: %v", err)
	}
	if coldStats.Upserted != 1 || coldStats.Relocated != 0 || coldStats.MarkedMissing != 0 {
		t.Fatalf("unexpected cold stats: %+v", coldStats)
	}
	// Expect 1 MetadataImport + 1 SubtitleExtract job on initial ingest.
	if coldStats.JobsEnqueued != 2 {
		t.Fatalf("cold JobsEnqueued = %d, want 2", coldStats.JobsEnqueued)
	}

	origAsset := repo.assetsByLibPath["1:"+origPath]
	if origAsset == nil {
		t.Fatalf("missing initial asset at %s", origPath)
	}
	origAssetID := origAsset.ID
	origVersionID := origAsset.VersionID
	origItemID := repo.versionsByID[origVersionID].ItemID
	if !strings.HasPrefix(origAsset.Fingerprint, "pf1:") || len(origAsset.Fingerprint) != 36 {
		t.Fatalf("unexpected persisted fingerprint: %q", origAsset.Fingerprint)
	}

	// Drain initial jobs and clear delta events before moving the file.
	for {
		j, err := queue.ClaimNext(ctx, "worker-1", []string{jobs.KindMetadataImport, jobs.KindSubtitleExtract}, time.Minute)
		if err != nil {
			t.Fatalf("ClaimNext: %v", err)
		}
		if j == nil {
			break
		}
		_ = queue.Complete(ctx, j.ID, "worker-1")
	}
	deltaMu.Lock()
	deltaEvents = nil
	deltaMu.Unlock()

	// 2. Move file to a new folder and rename it (with updated mtime).
	t1 := t0 + int64(5*time.Minute)
	movedPath := "Favorites/4K/Dune Part Two (2024) [REMUX].mkv"
	if err := backend.Delete(origPath); err != nil {
		t.Fatalf("Delete(orig): %v", err)
	}
	if err := backend.Put(movedPath, mkvBytes, t1, ""); err != nil {
		t.Fatalf("Put(moved): %v", err)
	}

	relocStats, err := scanner.ScanLibrary(ctx, LibraryTarget{
		LibraryID: 1,
		Kind:      LibraryKindMovie,
		Backend:   backend,
	})
	if err != nil {
		t.Fatalf("relocate ScanLibrary: %v", err)
	}
	if relocStats.Relocated != 1 || relocStats.Upserted != 0 || relocStats.MarkedMissing != 0 || relocStats.ProbedNative != 0 {
		t.Fatalf("unexpected relocate stats: %+v", relocStats)
	}
	if relocStats.JobsEnqueued != 0 {
		t.Fatalf("expected 0 redundant jobs (no subtitle re-extraction) on move/rename, got %d", relocStats.JobsEnqueued)
	}

	if _, stillAtOld := repo.assetsByLibPath["1:"+origPath]; stillAtOld {
		t.Fatalf("old path %s still present in repo after relocation", origPath)
	}
	movedAsset := repo.assetsByLibPath["1:"+movedPath]
	if movedAsset == nil {
		t.Fatalf("moved asset missing at %s", movedPath)
	}
	if movedAsset.ID != origAssetID || movedAsset.VersionID != origVersionID || movedAsset.Status != "active" || movedAsset.MtimeNS != t1 {
		t.Fatalf("relocated asset did not preserve identity: got %+v, want ID=%d VersionID=%d Status=active MtimeNS=%d",
			movedAsset, origAssetID, origVersionID, t1)
	}

	// Verify delta event fired with targeted ItemIDs.
	deltaMu.Lock()
	if len(deltaEvents) != 1 || deltaEvents[0].Relocated != 1 || deltaEvents[0].Upserted != 0 || deltaEvents[0].MarkedMissing != 0 {
		deltaMu.Unlock()
		t.Fatalf("unexpected relocation delta events: %+v", deltaEvents)
	}
	if len(deltaEvents[0].ItemIDs) != 1 || deltaEvents[0].ItemIDs[0] != origItemID {
		deltaMu.Unlock()
		t.Fatalf("relocation delta ItemIDs = %v, want [%d]", deltaEvents[0].ItemIDs, origItemID)
	}
	deltaEvents = nil
	deltaMu.Unlock()

	// 3. Cross-scan relocation: delete -> scan (marks missing) -> place at third path -> scan (relocates back to active).
	if err := backend.Delete(movedPath); err != nil {
		t.Fatalf("Delete(moved): %v", err)
	}
	missStats, err := scanner.ScanLibrary(ctx, LibraryTarget{
		LibraryID: 1,
		Kind:      LibraryKindMovie,
		Backend:   backend,
	})
	if err != nil {
		t.Fatalf("missing ScanLibrary: %v", err)
	}
	if missStats.MarkedMissing != 1 || missStats.Relocated != 0 {
		t.Fatalf("unexpected missing scan stats: %+v", missStats)
	}
	if a := repo.assetsByLibPath["1:"+movedPath]; a == nil || a.Status != "missing" {
		t.Fatalf("expected missing status after delete, got %+v", a)
	}

	t2 := t1 + int64(5*time.Minute)
	thirdPath := "Archive/Dune_2024_Final.mkv"
	if err := backend.Put(thirdPath, mkvBytes, t2, ""); err != nil {
		t.Fatalf("Put(third): %v", err)
	}
	reappearStats, err := scanner.ScanLibrary(ctx, LibraryTarget{
		LibraryID: 1,
		Kind:      LibraryKindMovie,
		Backend:   backend,
	})
	if err != nil {
		t.Fatalf("cross-scan relocate ScanLibrary: %v", err)
	}
	if reappearStats.Relocated != 1 || reappearStats.Upserted != 0 || reappearStats.MarkedMissing != 0 || reappearStats.JobsEnqueued != 0 {
		t.Fatalf("unexpected cross-scan relocate stats: %+v", reappearStats)
	}
	thirdAsset := repo.assetsByLibPath["1:"+thirdPath]
	if thirdAsset == nil || thirdAsset.ID != origAssetID || thirdAsset.Status != "active" {
		t.Fatalf("cross-scan relocated asset = %+v, want ID=%d Status=active", thirdAsset, origAssetID)
	}
}

func TestScannerCatalogDeltaEventIncludesItemIDsForSmallScans(t *testing.T) {
	ctx := context.Background()
	eventBus := bus.NewMemoryBus("test-node")
	defer func() { _ = eventBus.Close() }()

	var deltaMu sync.Mutex
	var deltaEvents []CatalogDeltaEvent
	unsub := eventBus.Subscribe(bus.TopicCatalogDelta, func(_ context.Context, ev bus.Event) {
		var d CatalogDeltaEvent
		if err := json.Unmarshal(ev.Payload, &d); err == nil {
			deltaMu.Lock()
			deltaEvents = append(deltaEvents, d)
			deltaMu.Unlock()
		}
	})
	defer unsub()

	t0 := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC).UnixNano()

	// 1. Small 1-item scan populates ItemIDs with the exact item ID.
	smallBackend := storage.NewMemoryBackend()
	smallRepo := newMemoryRepo()
	if err := smallBackend.Put("Arrival (2016)/Arrival (2016).mp4", buildSyntheticMP4(116_000, 0, false), t0, ""); err != nil {
		t.Fatalf("Put(Arrival): %v", err)
	}
	smallScanner := NewScanner(smallRepo, nil, eventBus, nil, ScannerConfig{Workers: 2, BatchSize: 16})
	stSmall, err := smallScanner.ScanLibrary(ctx, LibraryTarget{
		LibraryID: 101,
		Kind:      LibraryKindMovie,
		Backend:   smallBackend,
	})
	if err != nil {
		t.Fatalf("small ScanLibrary: %v", err)
	}
	if stSmall.Upserted != 1 {
		t.Fatalf("small Upserted = %d, want 1", stSmall.Upserted)
	}
	arrivalItem := smallRepo.itemsByKey[dbScopedCanonicalKey(101, "movie:arrival:2016")]
	if arrivalItem == nil {
		t.Fatal("missing Arrival catalog item")
	}

	deltaMu.Lock()
	if len(deltaEvents) != 1 {
		deltaMu.Unlock()
		t.Fatalf("expected 1 delta event for small scan, got %d", len(deltaEvents))
	}
	if len(deltaEvents[0].ItemIDs) != 1 || deltaEvents[0].ItemIDs[0] != arrivalItem.ID {
		deltaMu.Unlock()
		t.Fatalf("small scan delta ItemIDs = %v, want [%d]", deltaEvents[0].ItemIDs, arrivalItem.ID)
	}
	deltaEvents = nil
	deltaMu.Unlock()

	// 2. Boundary scan of 32 items still populates ItemIDs.
	boundaryBackend := storage.NewMemoryBackend()
	boundaryRepo := newMemoryRepo()
	for i := 1; i <= 32; i++ {
		name := fmt.Sprintf("Boundary Film %02d (2020).mp4", i)
		if err := boundaryBackend.Put(name, buildSyntheticMP4(uint32(60_000+i*100), 0, false), t0, ""); err != nil {
			t.Fatalf("Put(%s): %v", name, err)
		}
	}
	boundaryScanner := NewScanner(boundaryRepo, nil, eventBus, nil, ScannerConfig{Workers: 4, BatchSize: 16})
	if _, err := boundaryScanner.ScanLibrary(ctx, LibraryTarget{
		LibraryID: 102,
		Kind:      LibraryKindMovie,
		Backend:   boundaryBackend,
	}); err != nil {
		t.Fatalf("boundary ScanLibrary: %v", err)
	}
	deltaMu.Lock()
	if len(deltaEvents) != 1 || len(deltaEvents[0].ItemIDs) != 32 {
		deltaMu.Unlock()
		t.Fatalf("32-item scan delta events = %+v, want 1 event with 32 ItemIDs", deltaEvents)
	}
	deltaEvents = nil
	deltaMu.Unlock()

	// 3. Large scan (>32 items) omits ItemIDs to trigger a full CQRS shard rebuild.
	largeBackend := storage.NewMemoryBackend()
	largeRepo := newMemoryRepo()
	for i := 1; i <= 33; i++ {
		name := fmt.Sprintf("Bulk Film %02d (2021).mp4", i)
		if err := largeBackend.Put(name, buildSyntheticMP4(uint32(60_000+i*100), 0, false), t0, ""); err != nil {
			t.Fatalf("Put(%s): %v", name, err)
		}
	}
	largeScanner := NewScanner(largeRepo, nil, eventBus, nil, ScannerConfig{Workers: 4, BatchSize: 16})
	stLarge, err := largeScanner.ScanLibrary(ctx, LibraryTarget{
		LibraryID: 103,
		Kind:      LibraryKindMovie,
		Backend:   largeBackend,
	})
	if err != nil {
		t.Fatalf("large ScanLibrary: %v", err)
	}
	if stLarge.Upserted != 33 {
		t.Fatalf("large Upserted = %d, want 33", stLarge.Upserted)
	}
	deltaMu.Lock()
	if len(deltaEvents) != 1 || deltaEvents[0].Upserted != 33 || len(deltaEvents[0].ItemIDs) != 0 {
		deltaMu.Unlock()
		t.Fatalf(">32-item scan delta events = %+v, want 1 event with empty ItemIDs", deltaEvents)
	}
	deltaEvents = nil
	deltaMu.Unlock()

	// 4. Small scan that also marks an asset missing omits ItemIDs.
	if err := smallBackend.Delete("Arrival (2016)/Arrival (2016).mp4"); err != nil {
		t.Fatalf("Delete(Arrival): %v", err)
	}
	if err := smallBackend.Put("Blade Runner (1982)/Blade Runner (1982).mp4", buildSyntheticMP4(117_000, 128, false), t0+int64(time.Minute), ""); err != nil {
		t.Fatalf("Put(Blade Runner): %v", err)
	}
	stMixed, err := smallScanner.ScanLibrary(ctx, LibraryTarget{
		LibraryID: 101,
		Kind:      LibraryKindMovie,
		Backend:   smallBackend,
	})
	if err != nil {
		t.Fatalf("mixed ScanLibrary: %v", err)
	}
	if stMixed.Upserted != 1 || stMixed.MarkedMissing != 1 {
		t.Fatalf("mixed stats = %+v, want Upserted=1 MarkedMissing=1", stMixed)
	}
	deltaMu.Lock()
	defer deltaMu.Unlock()
	if len(deltaEvents) != 1 || len(deltaEvents[0].ItemIDs) != 0 {
		t.Fatalf("mixed scan with MarkedMissing>0 should omit ItemIDs, got %+v", deltaEvents)
	}
}

func TestCanUseTVEpisodeBulkUpsert(t *testing.T) {
	mkEp := func(relPath string) ScannedAsset {
		return ScannedAsset{
			RelPath: relPath,
			Parsed:  ParsePath(LibraryKindTV, relPath),
		}
	}

	epAndorS1E1 := mkEp("Andor (2022)/Season 1/Andor - S01E01 - Kassa.mkv")
	epAndorS1E2 := mkEp("Andor (2022)/Season 1/Andor - S01E02 - That Would Be Me.mkv")
	epAndorS2E1 := mkEp("Andor (2022)/Season 2/Andor - S02E01 - One Year Later.mkv")
	epSevS1E1 := mkEp("Severance (2022)/Season 1/Severance - S01E01 - Good News About Hell.mkv")

	// 1. Valid multi-series / multi-season batch.
	validBatch := []ScannedAsset{epAndorS1E1, epAndorS1E2, epAndorS2E1, epSevS1E1}
	if !canUseTVEpisodeBulkUpsert(validBatch) {
		t.Fatal("expected valid multi-series/multi-season TV batch to be eligible for bulk upsert")
	}
	if canUseFlatMovieBulkUpsert(validBatch) {
		t.Fatal("TV batch must not match flat movie bulk upsert")
	}

	// 2. Episode without explicit season (HasSeason=false, SeasonCanonicalKey="") is eligible.
	noSeasonEp := ScannedAsset{
		RelPath: "MiniSeries/MiniSeries - Ep 01.mkv",
		Parsed: ParsedMedia{
			Kind:               ItemKindEpisode,
			CanonicalKey:       "episode:miniseries:e01",
			Title:              "Part One",
			SeriesTitle:        "MiniSeries",
			SeriesCanonicalKey: "series:miniseries",
			HasSeason:          false,
			SeasonCanonicalKey: "",
			EpisodeNumber:      1,
		},
	}
	if !canUseTVEpisodeBulkUpsert([]ScannedAsset{epAndorS1E1, noSeasonEp}) {
		t.Fatal("expected TV batch containing episode without explicit season to be eligible")
	}

	// 3. Single episode or empty batch rejected.
	if canUseTVEpisodeBulkUpsert(nil) || canUseTVEpisodeBulkUpsert([]ScannedAsset{epAndorS1E1}) {
		t.Fatal("batches with < 2 episodes must not use bulk upsert")
	}

	// 4. Duplicate episode CanonicalKey (e.g. multi-version 4K + 1080p) rejected.
	epAndorS1E1Alt := mkEp("Andor (2022)/Season 1/Andor - S01E01 - Kassa [4K].mkv")
	if epAndorS1E1.Parsed.CanonicalKey != epAndorS1E1Alt.Parsed.CanonicalKey {
		t.Fatalf("expected matching canonical keys for multi-version episode: %q vs %q",
			epAndorS1E1.Parsed.CanonicalKey, epAndorS1E1Alt.Parsed.CanonicalKey)
	}
	if canUseTVEpisodeBulkUpsert([]ScannedAsset{epAndorS1E1, epAndorS1E1Alt}) {
		t.Fatal("duplicate episode CanonicalKey must be rejected")
	}

	// 5. Duplicate non-empty RelPath rejected.
	dupPath := epAndorS1E2
	dupPath.RelPath = epAndorS1E1.RelPath
	if canUseTVEpisodeBulkUpsert([]ScannedAsset{epAndorS1E1, dupPath}) {
		t.Fatal("duplicate RelPath must be rejected")
	}

	// 6. Missing SeriesCanonicalKey or CanonicalKey rejected.
	noSeriesKey := epAndorS1E2
	noSeriesKey.Parsed.SeriesCanonicalKey = ""
	if canUseTVEpisodeBulkUpsert([]ScannedAsset{epAndorS1E1, noSeriesKey}) {
		t.Fatal("episode with empty SeriesCanonicalKey must be rejected")
	}
	noEpKey := epAndorS1E2
	noEpKey.Parsed.CanonicalKey = ""
	if canUseTVEpisodeBulkUpsert([]ScannedAsset{epAndorS1E1, noEpKey}) {
		t.Fatal("episode with empty CanonicalKey must be rejected")
	}

	// 7. Container chapters rejected.
	withChapter := epAndorS1E2
	withChapter.Facts.Chapters = []probe.ChapterFacts{{StartMS: 0, EndMS: 60_000, Title: "Intro"}}
	if canUseTVEpisodeBulkUpsert([]ScannedAsset{epAndorS1E1, withChapter}) {
		t.Fatal("episode with container chapters must be rejected")
	}

	// 8. Sidecar subtitles rejected.
	withSidecar := epAndorS1E2
	withSidecar.SidecarSubtitles = []string{"Andor (2022)/Season 1/Andor - S01E02 - That Would Be Me.en.srt"}
	if canUseTVEpisodeBulkUpsert([]ScannedAsset{epAndorS1E1, withSidecar}) {
		t.Fatal("episode with sidecar subtitles must be rejected")
	}

	// 9. Mixed movie + episode batch rejected by both bulk paths.
	movie := ScannedAsset{
		RelPath: "Dune (2024)/Dune (2024).mkv",
		Parsed:  ParsePath(LibraryKindMovie, "Dune (2024)/Dune (2024).mkv"),
	}
	if canUseTVEpisodeBulkUpsert([]ScannedAsset{epAndorS1E1, movie}) {
		t.Fatal("mixed movie+episode batch must be rejected by TV bulk upsert")
	}
	if canUseFlatMovieBulkUpsert([]ScannedAsset{epAndorS1E1, movie}) {
		t.Fatal("mixed movie+episode batch must be rejected by movie bulk upsert")
	}
}

func TestTVBulkHierarchyDeduplicationAndOrdering(t *testing.T) {
	// Deliberately construct an unsorted multi-series, multi-season batch that
	// includes:
	//  - multiple episodes sharing series and seasons
	//  - an episode whose series metadata is initially partial and enriched by a later episode
	//  - an episode without an explicit season (parent must fall back to series)
	//  - multiple ordering schemes on the same season (aired + dvd)
	assets := []ScannedAsset{
		{
			RelPath: "Severance (2022)/Season 1/Severance - S01E02.mkv",
			Parsed: ParsedMedia{
				Kind:               ItemKindEpisode,
				CanonicalKey:       "episode:severance:2022:s01e02",
				Title:              "Half Loop",
				SortTitle:          "Half Loop",
				ReleaseYear:        2022,
				OrderingScheme:     "", // defaults to aired
				SeriesTitle:        "Severance",
				SeriesSortTitle:    "Severance",
				SeriesCanonicalKey: "series:severance:2022",
				SeasonNumber:       1,
				HasSeason:          true,
				SeasonTitle:        "Season 1",
				SeasonCanonicalKey: "season:severance:2022:s01",
				EpisodeNumber:      2,
			},
		},
		{
			RelPath: "Andor (2022)/Season 2/Andor - S02E01.mkv",
			Parsed: ParsedMedia{
				Kind:               ItemKindEpisode,
				CanonicalKey:       "episode:andor:2022:s02e01",
				Title:              "One Year Later",
				OrderingScheme:     "aired",
				SeriesTitle:        "", // missing on first sight; enriched by next Andor episode
				SeriesCanonicalKey: "series:andor:2022",
				SeasonNumber:       2,
				HasSeason:          true,
				SeasonCanonicalKey: "season:andor:2022:s02",
				EpisodeNumber:      1,
			},
		},
		{
			RelPath: "MiniSeries/Part 01.mkv",
			Parsed: ParsedMedia{
				Kind:               ItemKindEpisode,
				CanonicalKey:       "episode:mini:e01",
				Title:              "Part One",
				OrderingScheme:     "aired",
				SeriesTitle:        "The Mini",
				SeriesCanonicalKey: "series:mini",
				HasSeason:          false,
				SeasonCanonicalKey: "",
				SeasonNumber:       0,
				EpisodeNumber:      1,
			},
		},
		{
			RelPath: "Andor (2022)/Season 1/Andor - S01E02.mkv",
			Parsed: ParsedMedia{
				Kind:               ItemKindEpisode,
				CanonicalKey:       "episode:andor:2022:s01e02",
				Title:              "That Would Be Me",
				ReleaseYear:        2022,
				OrderingScheme:     "dvd",
				SeriesTitle:        "Andor",
				SeriesSortTitle:    "Andor",
				SeriesCanonicalKey: "series:andor:2022",
				SeasonNumber:       1,
				HasSeason:          true,
				SeasonTitle:        "Season 1",
				SeasonCanonicalKey: "season:andor:2022:s01",
				EpisodeNumber:      2,
			},
		},
		{
			RelPath: "Andor (2022)/Season 1/Andor - S01E01.mkv",
			Parsed: ParsedMedia{
				Kind:               ItemKindEpisode,
				CanonicalKey:       "episode:andor:2022:s01e01",
				Title:              "Kassa",
				ReleaseYear:        2022,
				OrderingScheme:     "aired",
				SeriesTitle:        "Andor",
				SeriesSortTitle:    "Andor",
				SeriesCanonicalKey: "series:andor:2022",
				SeasonNumber:       1,
				HasSeason:          true,
				SeasonTitle:        "Season 1",
				SeasonCanonicalKey: "season:andor:2022:s01",
				EpisodeNumber:      1,
			},
		},
		{
			RelPath: "Severance (2022)/Season 1/Severance - S01E01.mkv",
			Parsed: ParsedMedia{
				Kind:               ItemKindEpisode,
				CanonicalKey:       "episode:severance:2022:s01e01",
				Title:              "Good News About Hell",
				ReleaseYear:        2022,
				OrderingScheme:     "aired",
				SeriesTitle:        "Severance",
				SeriesSortTitle:    "Severance",
				SeriesCanonicalKey: "series:severance:2022",
				SeasonNumber:       1,
				HasSeason:          true,
				SeasonTitle:        "Season 1",
				SeasonCanonicalKey: "season:severance:2022:s01",
				EpisodeNumber:      1,
			},
		},
	}

	if !canUseTVEpisodeBulkUpsert(assets) {
		t.Fatal("expected test batch to be eligible for TV bulk upsert")
	}

	series, seasons, episodes := buildTVBulkHierarchyItems(assets)

	// Series must be deduplicated to 3 and strictly sorted by CanonicalKey ASC.
	if len(series) != 3 {
		t.Fatalf("series count = %d, want 3 (%+v)", len(series), series)
	}
	wantSeriesKeys := []string{"series:andor:2022", "series:mini", "series:severance:2022"}
	for i, want := range wantSeriesKeys {
		if series[i].CanonicalKey != want {
			t.Fatalf("series[%d].CanonicalKey = %q, want %q", i, series[i].CanonicalKey, want)
		}
	}
	// Verify Andor was enriched with explicit title and release year from later episode.
	if series[0].Title != "Andor" || series[0].ReleaseYear != 2022 {
		t.Fatalf("series[0] = %+v, want Title=Andor ReleaseYear=2022", series[0])
	}
	// Verify sort title fallback strips leading article ("The Mini" -> "Mini").
	if series[1].SortTitle != "Mini" {
		t.Fatalf("series[1].SortTitle = %q, want %q", series[1].SortTitle, "Mini")
	}

	// Seasons must be deduplicated to 3 (no season for seasonless MiniSeries) and sorted ASC.
	if len(seasons) != 3 {
		t.Fatalf("seasons count = %d, want 3 (%+v)", len(seasons), seasons)
	}
	wantSeasonKeys := []string{"season:andor:2022:s01", "season:andor:2022:s02", "season:severance:2022:s01"}
	for i, want := range wantSeasonKeys {
		if seasons[i].CanonicalKey != want {
			t.Fatalf("seasons[%d].CanonicalKey = %q, want %q", i, seasons[i].CanonicalKey, want)
		}
		if seasons[i].ReleaseYear != 0 {
			t.Fatalf("seasons[%d].ReleaseYear = %d, want 0", i, seasons[i].ReleaseYear)
		}
	}
	if seasons[1].Title != "Season 2" || seasons[1].SortTitle != "Season 0002" {
		t.Fatalf("seasons[1] = %+v, want Title='Season 2' SortTitle='Season 0002'", seasons[1])
	}

	// Episodes must contain all 6 items sorted strictly by CanonicalKey ASC.
	if len(episodes) != 6 {
		t.Fatalf("episodes count = %d, want 6", len(episodes))
	}
	for i := 1; i < len(episodes); i++ {
		if episodes[i-1].CanonicalKey >= episodes[i].CanonicalKey {
			t.Fatalf("episodes not strictly sorted at %d: %q >= %q", i, episodes[i-1].CanonicalKey, episodes[i].CanonicalKey)
		}
	}

	// Assign synthetic DB IDs and verify Season and Episode ordering rows.
	seriesIDs := map[string]int64{
		"series:andor:2022":     100,
		"series:mini":           200,
		"series:severance:2022": 300,
	}
	seasonIDs := map[string]int64{
		"season:andor:2022:s01":     1010,
		"season:andor:2022:s02":     1020,
		"season:severance:2022:s01": 3010,
	}
	epIDs := map[string]int64{
		"episode:andor:2022:s01e01":     10101,
		"episode:andor:2022:s01e02":     10102,
		"episode:andor:2022:s02e01":     10201,
		"episode:mini:e01":              20001,
		"episode:severance:2022:s01e01": 30101,
		"episode:severance:2022:s01e02": 30102,
	}

	// Season orderings:
	// - season:andor:2022:s01 (id=1010) has 2 distinct schemes: "aired" and "dvd"
	// - season:andor:2022:s02 (id=1020) has "aired"
	// - season:severance:2022:s01 (id=3010) has 2 episodes both "aired" -> deduplicated to 1 row
	// Total = 4 rows, strictly sorted by (ItemID ASC, Scheme ASC).
	seasonOrds := buildTVSeasonOrderings(assets, seriesIDs, seasonIDs)
	if len(seasonOrds) != 4 {
		t.Fatalf("seasonOrderings count = %d, want 4 (%+v)", len(seasonOrds), seasonOrds)
	}
	for i := 1; i < len(seasonOrds); i++ {
		prev, cur := seasonOrds[i-1], seasonOrds[i]
		if prev.ItemID > cur.ItemID || (prev.ItemID == cur.ItemID && prev.Scheme >= cur.Scheme) {
			t.Fatalf("seasonOrderings not strictly sorted at %d: prev=%+v cur=%+v", i, prev, cur)
		}
	}
	if seasonOrds[0].ItemID != 1010 || seasonOrds[0].Scheme != "aired" ||
		*seasonOrds[0].ParentID != 100 || *seasonOrds[0].SeriesID != 100 ||
		seasonOrds[0].GroupNum != 1 || seasonOrds[0].ItemNum != 1 {
		t.Fatalf("unexpected seasonOrds[0]: %+v", seasonOrds[0])
	}
	if seasonOrds[1].ItemID != 1010 || seasonOrds[1].Scheme != "dvd" {
		t.Fatalf("unexpected seasonOrds[1]: %+v", seasonOrds[1])
	}
	if seasonOrds[2].ItemID != 1020 || seasonOrds[2].GroupNum != 2 || seasonOrds[2].ItemNum != 2 {
		t.Fatalf("unexpected seasonOrds[2]: %+v", seasonOrds[2])
	}
	if seasonOrds[3].ItemID != 3010 || *seasonOrds[3].ParentID != 300 || *seasonOrds[3].SeriesID != 300 {
		t.Fatalf("unexpected seasonOrds[3]: %+v", seasonOrds[3])
	}

	// Episode orderings: 6 rows, strictly sorted by (ItemID ASC, Scheme ASC).
	epOrds := buildTVEpisodeOrderings(assets, seriesIDs, seasonIDs, epIDs)
	if len(epOrds) != 6 {
		t.Fatalf("epOrderings count = %d, want 6 (%+v)", len(epOrds), epOrds)
	}
	for i := 1; i < len(epOrds); i++ {
		prev, cur := epOrds[i-1], epOrds[i]
		if prev.ItemID > cur.ItemID || (prev.ItemID == cur.ItemID && prev.Scheme >= cur.Scheme) {
			t.Fatalf("epOrderings not strictly sorted at %d: prev=%+v cur=%+v", i, prev, cur)
		}
	}
	// Verify normal episode parents to season, and seasonless episode parents directly to series.
	epOrdByID := make(map[int64]bulkCatalogOrdering, len(epOrds))
	for _, o := range epOrds {
		epOrdByID[o.ItemID] = o
	}
	if o := epOrdByID[10101]; o.ParentID == nil || *o.ParentID != 1010 || o.SeriesID == nil || *o.SeriesID != 100 || o.GroupNum != 1 || o.ItemNum != 1 || o.Scheme != "aired" {
		t.Fatalf("unexpected Andor S01E01 ordering: %+v", o)
	}
	if o := epOrdByID[10102]; o.ParentID == nil || *o.ParentID != 1010 || o.SeriesID == nil || *o.SeriesID != 100 || o.GroupNum != 1 || o.ItemNum != 2 || o.Scheme != "dvd" {
		t.Fatalf("unexpected Andor S01E02 ordering: %+v", o)
	}
	if o := epOrdByID[20001]; o.ParentID == nil || *o.ParentID != 200 || o.SeriesID == nil || *o.SeriesID != 200 || o.GroupNum != 0 || o.ItemNum != 1 {
		t.Fatalf("seasonless episode must parent directly to series (200): got %+v", o)
	}
	if o := epOrdByID[30102]; o.ParentID == nil || *o.ParentID != 3010 || o.SeriesID == nil || *o.SeriesID != 300 || o.Scheme != "aired" || o.GroupNum != 1 || o.ItemNum != 2 {
		t.Fatalf("unexpected Severance S01E02 ordering: %+v", o)
	}
}

func TestBulkMediaStreamColumnsPreservesInterlaced(t *testing.T) {
	assets := []ScannedAsset{
		{
			RelPath: "Interlaced (2004).mkv",
			Facts: probe.AssetFacts{
				Streams: []probe.StreamFacts{
					{Index: 0, Kind: probe.KindVideo, Codec: "h264", Width: 1920, Height: 1080, Interlaced: false},
					// Duplicate stream index 0 should overwrite prior entry including Interlaced.
					{Index: 0, Kind: probe.KindVideo, Codec: "hevc", Width: 1920, Height: 1080, Interlaced: true},
					{Index: 1, Kind: probe.KindAudio, Codec: "aac", Channels: 2, SampleRate: 48000, Interlaced: false},
				},
			},
		},
		{
			RelPath: "Progressive (2024).mp4",
			Facts: probe.AssetFacts{
				Streams: []probe.StreamFacts{
					{Index: 0, Kind: probe.KindVideo, Codec: "h264", Width: 1920, Height: 1080, Interlaced: false},
				},
			},
		},
	}
	assetIDByPath := map[string]int64{
		"Interlaced (2004).mkv":  101,
		"Progressive (2024).mp4": 102,
	}
	revByPath := map[string]int32{
		"Interlaced (2004).mkv":  1,
		"Progressive (2024).mp4": 2,
	}

	cols, allIDs, anyUpdated := buildBulkMediaStreamColumns(assets, assetIDByPath, revByPath)
	if !anyUpdated || len(allIDs) != 2 {
		t.Fatalf("unexpected metadata: anyUpdated=%v allIDs=%v", anyUpdated, allIDs)
	}
	if len(cols.assetIDs) != 3 || len(cols.interlaced) != 3 {
		t.Fatalf("expected 3 stream rows, got assetIDs=%d interlaced=%d", len(cols.assetIDs), len(cols.interlaced))
	}
	if cols.codecs[0] != "hevc" || !cols.interlaced[0] {
		t.Fatalf("row 0 expected codec=hevc interlaced=true, got codec=%q interlaced=%v", cols.codecs[0], cols.interlaced[0])
	}
	if cols.codecs[1] != "aac" || cols.interlaced[1] {
		t.Fatalf("row 1 expected codec=aac interlaced=false, got codec=%q interlaced=%v", cols.codecs[1], cols.interlaced[1])
	}
	if cols.codecs[2] != "h264" || cols.interlaced[2] {
		t.Fatalf("row 2 expected codec=h264 interlaced=false, got codec=%q interlaced=%v", cols.codecs[2], cols.interlaced[2])
	}
}
