package subtitle

import (
	"slices"
	"testing"
)

func TestNormalizeASSFontName(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"  @Noto Sans CJK SC  ", "noto sans cjk sc"},
		{"Arial", "arial"},
		{"@方正兰亭黑_GBK", "方正兰亭黑_gbk"},
		{"   ", ""},
		{"@", ""},
	}
	for _, tc := range cases {
		if got := NormalizeASSFontName(tc.in); got != tc.want {
			t.Errorf("NormalizeASSFontName(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestCollectScriptCodepointsAndHashDeterminism(t *testing.T) {
	script := []byte("[Events]\nDialogue: 0,0:00:01.00,0:00:03.00,Default,,0,0,0,,你好，世界！\n")
	cps1 := CollectScriptCodepoints(script)
	cps2 := CollectScriptCodepoints(script)
	if !slices.Equal(cps1, cps2) {
		t.Fatal("CollectScriptCodepoints not deterministic")
	}
	for _, r := range []rune{' ', '~', 0x00A0, '你', '好', '世', '界'} {
		if !slices.Contains(cps1, uint32(r)) {
			t.Errorf("missing expected codepoint U+%04X", r)
		}
	}
	h1 := HashCodepoints(cps1)
	h2 := HashCodepoints(cps2)
	if len(h1) != 64 || h1 != h2 {
		t.Fatalf("unexpected CodepointsHash: %q vs %q", h1, h2)
	}
}

func TestMatchReferencedFontFaces(t *testing.T) {
	ttcFaces := []FontFaceNames{
		{FaceIndex: 0, Names: []string{"noto sans cjk jp"}},
		{FaceIndex: 1, Names: []string{"noto sans cjk tc"}},
		{FaceIndex: 2, Names: []string{"noto sans cjk sc"}},
	}
	matched := MatchReferencedFontFaces(ttcFaces, "NotoSansCJK.ttc", []string{"@Noto Sans CJK SC"})
	if !slices.Equal(matched, []uint32{2}) {
		t.Fatalf("MatchReferencedFontFaces(TTC) = %v, want [2]", matched)
	}

	// Single-face filename stem fallback.
	stemMatch := MatchReferencedFontFaces(nil, "MyCustomFont.ttf", []string{"MyCustomFont"})
	if !slices.Equal(stemMatch, []uint32{0}) {
		t.Fatalf("MatchReferencedFontFaces(stem) = %v, want [0]", stemMatch)
	}
}

func TestIsFontAttachmentAndCanonicalBitmapCodec(t *testing.T) {
	if !IsFontAttachment("a.ttf", "") || !IsFontAttachment("noext", "font/otf") || !IsFontAttachment("a.bin", "application/x-font-otf") {
		t.Fatal("expected valid font attachments to be recognized")
	}
	if IsFontAttachment("cover.jpg", "image/jpeg") {
		t.Fatal("expected cover.jpg not to be recognized as font attachment")
	}
	if got := CanonicalBitmapSubtitleCodec("hdmv_pgs_subtitle"); got != "pgs" {
		t.Fatalf("CanonicalBitmapSubtitleCodec(pgs) = %q", got)
	}
	if got := CanonicalBitmapSubtitleCodec("vobsub"); got != "dvdsub" {
		t.Fatalf("CanonicalBitmapSubtitleCodec(vobsub) = %q", got)
	}
	if got := CanonicalBitmapSubtitleCodec("dvb_subtitle"); got != "dvbsub" {
		t.Fatalf("CanonicalBitmapSubtitleCodec(dvb) = %q", got)
	}
	if got := CanonicalBitmapSubtitleCodec("ass"); got != "" {
		t.Fatalf("CanonicalBitmapSubtitleCodec(ass) = %q, want empty", got)
	}
}
