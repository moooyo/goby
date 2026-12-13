package subtitle

import (
	"bytes"
	"encoding/binary"
	"slices"
	"testing"
	"unicode/utf16"
)

func TestAnalyzeASSExtractsFontsAndCodepoints(t *testing.T) {
	script := "\xEF\xBB\xBF" + `[Script Info]
Title: Anime Ep 01
ScriptType: v4.00+

[V4+ Styles]
Format: Name, Fontname, Fontsize, PrimaryColour, SecondaryColour, OutlineColour, BackColour, Bold, Italic, Underline, StrikeOut, ScaleX, ScaleY, Spacing, Angle, BorderStyle, Outline, Shadow, Alignment, MarginL, MarginR, MarginV, Encoding
Style: Default,方正兰亭黑_GBK,48,&H00FFFFFF,&H000000FF,&H00000000,&H00000000,0,0,0,0,100,100,0,0,1,2,0,2,10,10,10,1
Style: Sign,@思源宋体 CN,40,&H00FFFFFF,&H000000FF,&H00000000,&H00000000,0,0,0,0,100,100,0,0,1,2,0,2,10,10,10,1
Style: UnusedTemplate,UnusedFontShouldNotLoad,36,&H00FFFFFF,&H000000FF,&H00000000,&H00000000,0,0,0,0,100,100,0,0,1,2,0,2,10,10,10,1
Style: ResetTarget,Noto Sans CJK SC,42,&H00FFFFFF,&H000000FF,&H00000000,&H00000000,0,0,0,0,100,100,0,0,1,2,0,2,10,10,10,1

[Events]
Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text
Comment: 0,0:00:00.00,0:00:01.00,UnusedTemplate,,0,0,0,,这条注释里的字「龍」不该被收集
Dialogue: 0,0:00:01.00,0:00:04.00,Default,,0,0,0,,你好\N世界\h{\fn华文楷体}特效字{\rResetTarget}重置字
Dialogue: 0,0:00:05.00,0:00:08.00,Sign,,0,0,0,,{\pos(100,200)\p1}m 0 0 l 100 100 龥{\p0}看板
`

	got := AnalyzeASS([]byte(script))

	wantFonts := []string{
		"noto sans cjk sc",
		"华文楷体",
		"思源宋体 cn",
		"方正兰亭黑_gbk",
	}
	if !slices.Equal(got.ReferencedFonts, wantFonts) {
		t.Fatalf("ReferencedFonts = %#v, want %#v", got.ReferencedFonts, wantFonts)
	}

	// Verify visible Dialogue characters are included.
	for _, r := range []rune{'你', '好', '世', '界', '特', '效', '字', '重', '置', '看', '板', 'A', ' ', ' '} {
		if !slices.Contains(got.Codepoints, uint32(r)) {
			t.Errorf("missing expected codepoint %q (U+%04X)", r, r)
		}
	}

	// Verify Comment text and \p1 vector drawing text are excluded.
	for _, r := range []rune{'龍', '龥'} {
		if slices.Contains(got.Codepoints, uint32(r)) {
			t.Errorf("unexpected codepoint %q (U+%04X) from Comment or drawing block", r, r)
		}
	}

	if len(got.CodepointsHash) != 64 {
		t.Fatalf("CodepointsHash len = %d, want 64", len(got.CodepointsHash))
	}
	// Hash must be deterministic.
	got2 := AnalyzeASS([]byte(script))
	if got.CodepointsHash != got2.CodepointsHash {
		t.Fatalf("CodepointsHash not deterministic: %s != %s", got.CodepointsHash, got2.CodepointsHash)
	}
}

func TestAnalyzeASSUTF16LE(t *testing.T) {
	text := "[V4+ Styles]\r\nFormat: Name, Fontname\r\nStyle: Main,Source Han Sans SC\r\n[Events]\r\nFormat: Style, Text\r\nDialogue: Main,星辰大海\r\n"
	u16 := utf16.Encode([]rune(text))
	var buf bytes.Buffer
	buf.Write([]byte{0xFF, 0xFE})
	for _, c := range u16 {
		_ = binary.Write(&buf, binary.LittleEndian, c)
	}

	got := AnalyzeASS(buf.Bytes())
	if !slices.Equal(got.ReferencedFonts, []string{"source han sans sc"}) {
		t.Fatalf("ReferencedFonts = %#v, want [source han sans sc]", got.ReferencedFonts)
	}
	for _, r := range []rune{'星', '辰', '大', '海'} {
		if !slices.Contains(got.Codepoints, uint32(r)) {
			t.Errorf("missing UTF-16LE rune %q", r)
		}
	}
}

type testNameRec struct {
	platformID uint16
	encodingID uint16
	langID     uint16
	nameID     uint16
	text       string
}

func buildSyntheticSFNT(records []testNameRec) []byte {
	var strBuf bytes.Buffer
	type encodedRec struct {
		platformID uint16
		encodingID uint16
		langID     uint16
		nameID     uint16
		length     uint16
		offset     uint16
	}
	enc := make([]encodedRec, 0, len(records))
	for _, r := range records {
		off := uint16(strBuf.Len())
		var raw []byte
		if r.platformID == 3 || r.platformID == 0 {
			u16 := utf16.Encode([]rune(r.text))
			raw = make([]byte, len(u16)*2)
			for i, v := range u16 {
				binary.BigEndian.PutUint16(raw[i*2:i*2+2], v)
			}
		} else {
			raw = []byte(r.text)
		}
		strBuf.Write(raw)
		enc = append(enc, encodedRec{
			platformID: r.platformID,
			encodingID: r.encodingID,
			langID:     r.langID,
			nameID:     r.nameID,
			length:     uint16(len(raw)),
			offset:     off,
		})
	}

	var nameTbl bytes.Buffer
	_ = binary.Write(&nameTbl, binary.BigEndian, uint16(0))                   // format
	_ = binary.Write(&nameTbl, binary.BigEndian, uint16(len(enc)))            // count
	_ = binary.Write(&nameTbl, binary.BigEndian, uint16(6+len(enc)*12))       // stringOffset
	for _, r := range enc {
		_ = binary.Write(&nameTbl, binary.BigEndian, r.platformID)
		_ = binary.Write(&nameTbl, binary.BigEndian, r.encodingID)
		_ = binary.Write(&nameTbl, binary.BigEndian, r.langID)
		_ = binary.Write(&nameTbl, binary.BigEndian, r.nameID)
		_ = binary.Write(&nameTbl, binary.BigEndian, r.length)
		_ = binary.Write(&nameTbl, binary.BigEndian, r.offset)
	}
	nameTbl.Write(strBuf.Bytes())

	// Single-table SFNT: 12B offset table + 16B table record + name table.
	const tableOffset = 12 + 16
	var sfnt bytes.Buffer
	_ = binary.Write(&sfnt, binary.BigEndian, sfntTagTrueType1)
	_ = binary.Write(&sfnt, binary.BigEndian, uint16(1)) // numTables
	_ = binary.Write(&sfnt, binary.BigEndian, uint16(16))
	_ = binary.Write(&sfnt, binary.BigEndian, uint16(0))
	_ = binary.Write(&sfnt, binary.BigEndian, uint16(0))
	// Table record for "name"
	_ = binary.Write(&sfnt, binary.BigEndian, sfntTagName)
	_ = binary.Write(&sfnt, binary.BigEndian, uint32(0)) // checksum
	_ = binary.Write(&sfnt, binary.BigEndian, uint32(tableOffset))
	_ = binary.Write(&sfnt, binary.BigEndian, uint32(nameTbl.Len()))
	sfnt.Write(nameTbl.Bytes())
	return sfnt.Bytes()
}

func buildSyntheticTTC(faceNameTables [][]testNameRec) []byte {
	numFonts := uint32(len(faceNameTables))
	headerLen := 12 + int(numFonts)*4
	var out bytes.Buffer
	out.Write(make([]byte, headerLen))

	offsets := make([]uint32, numFonts)
	for i, recs := range faceNameTables {
		// Align to 4 bytes
		for out.Len()%4 != 0 {
			out.WriteByte(0)
		}
		faceOff := uint32(out.Len())
		offsets[i] = faceOff

		sfnt := buildSyntheticSFNT(recs)
		// Patch tableOffset inside the face record from relative (28) to absolute (faceOff+28).
		relOff := binary.BigEndian.Uint32(sfnt[12+8 : 12+12])
		binary.BigEndian.PutUint32(sfnt[12+8:12+12], faceOff+relOff)
		out.Write(sfnt)
	}

	buf := out.Bytes()
	binary.BigEndian.PutUint32(buf[0:4], sfntTagTTC)
	binary.BigEndian.PutUint32(buf[4:8], 0x00010000)
	binary.BigEndian.PutUint32(buf[8:12], numFonts)
	for i, off := range offsets {
		binary.BigEndian.PutUint32(buf[12+i*4:16+i*4], off)
	}
	return buf
}

func TestParseSFNTNamesSingleAndTTC(t *testing.T) {
	ttf := buildSyntheticSFNT([]testNameRec{
		{platformID: 3, encodingID: 1, langID: 0x0409, nameID: 1, text: "FZLanTingHei-R-GBK"},
		{platformID: 3, encodingID: 1, langID: 0x0804, nameID: 1, text: "方正兰亭黑_GBK"},
		{platformID: 1, encodingID: 0, langID: 0, nameID: 6, text: "FZLTHJW--GB1-0"},
	})
	faces, ok := ParseSFNTNames(ttf)
	if !ok || len(faces) != 1 {
		t.Fatalf("ParseSFNTNames(ttf) = (%#v, %v), want 1 face", faces, ok)
	}
	matched := MatchReferencedFontFaces(faces, "FZLTHJW.TTF", []string{"方正兰亭黑_gbk"})
	if !slices.Equal(matched, []uint32{0}) {
		t.Fatalf("matched = %#v, want [0]", matched)
	}

	ttc := buildSyntheticTTC([][]testNameRec{
		{{platformID: 3, encodingID: 1, langID: 0x0409, nameID: 1, text: "Noto Sans CJK JP"}},
		{{platformID: 3, encodingID: 1, langID: 0x0409, nameID: 1, text: "Noto Sans CJK TC"}},
		{{platformID: 3, encodingID: 1, langID: 0x0409, nameID: 1, text: "Noto Sans CJK SC"}},
	})
	ttcFaces, ok := ParseSFNTNames(ttc)
	if !ok || len(ttcFaces) != 3 {
		t.Fatalf("ParseSFNTNames(ttc) = (%#v, %v), want 3 faces", ttcFaces, ok)
	}
	ttcMatched := MatchReferencedFontFaces(ttcFaces, "NotoSansCJK.ttc", []string{"noto sans cjk sc"})
	if !slices.Equal(ttcMatched, []uint32{2}) {
		t.Fatalf("ttcMatched = %#v, want [2]", ttcMatched)
	}

	// Non-SFNT (WOFF2 / garbage) safely returns false.
	if _, ok := ParseSFNTNames([]byte("wOF200010000garbage")); ok {
		t.Fatalf("expected WOFF2 payload to return ok=false")
	}
	if _, ok := ParseSFNTNames([]byte("short")); ok {
		t.Fatalf("expected short payload to return ok=false")
	}
}
