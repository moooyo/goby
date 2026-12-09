package subtitle

import (
	"errors"
	"strings"
	"testing"
)

func TestParseSidecarFilename(t *testing.T) {
	tests := []struct {
		name      string
		mediaPath string
		subPath   string
		want      SidecarInfo
	}{
		{
			name:      "simplified chinese chs default ass",
			mediaPath: "/movies/Interstellar (2014).mkv",
			subPath:   "/movies/Interstellar (2014).chs.default.ass",
			want: SidecarInfo{
				Codec:     "ass",
				Language:  "zh",
				Title:     "Simplified Chinese",
				IsDefault: true,
			},
		},
		{
			name:      "traditional chinese cht forced srt",
			mediaPath: "Dune.2021.2160p.mkv",
			subPath:   "Dune.2021.2160p.cht.forced.srt",
			want: SidecarInfo{
				Codec:    "srt",
				Language: "zh",
				Title:    "Traditional Chinese",
				IsForced: true,
			},
		},
		{
			name:      "zh-Hans BCP-47 tag",
			mediaPath: "Movie.mp4",
			subPath:   "Movie.zh-Hans.srt",
			want: SidecarInfo{
				Codec:    "srt",
				Language: "zh",
				Title:    "Simplified Chinese",
			},
		},
		{
			name:      "zh-Hant BCP-47 tag",
			mediaPath: "Movie.mp4",
			subPath:   "Movie.zh-Hant.vtt",
			want: SidecarInfo{
				Codec:    "vtt",
				Language: "zh",
				Title:    "Traditional Chinese",
			},
		},
		{
			name:      "zh-cn and zh-tw tags",
			mediaPath: "Film.mkv",
			subPath:   "Film.zh-CN.default.srt",
			want: SidecarInfo{
				Codec:     "srt",
				Language:  "zh",
				Title:     "Simplified Chinese",
				IsDefault: true,
			},
		},
		{
			name:      "sc bracketed and forced",
			mediaPath: "Anime.S01E01.mkv",
			subPath:   "Anime.S01E01.[SC][Forced].ass",
			want: SidecarInfo{
				Codec:    "ass",
				Language: "zh",
				Title:    "Simplified Chinese",
				IsForced: true,
			},
		},
		{
			name:      "tc and generic zh refinement",
			mediaPath: "Show.S01E02.mkv",
			subPath:   "Show.S01E02.zh.tc.srt",
			want: SidecarInfo{
				Codec:    "srt",
				Language: "zh",
				Title:    "Traditional Chinese",
			},
		},
		{
			name:      "chi generic chinese",
			mediaPath: "Show.S01E02.mkv",
			subPath:   "Show.S01E02.chi.srt",
			want: SidecarInfo{
				Codec:    "srt",
				Language: "zh",
				Title:    "Chinese",
			},
		},
		{
			name:      "zho generic chinese",
			mediaPath: "Show.S01E02.mkv",
			subPath:   "Show.S01E02.zho.vtt",
			want: SidecarInfo{
				Codec:    "vtt",
				Language: "zh",
				Title:    "Chinese",
			},
		},
		{
			name:      "english eng sdh forced",
			mediaPath: "/tv/Andor.S01E01.mkv",
			subPath:   "/tv/Andor.S01E01.eng.sdh.forced.srt",
			want: SidecarInfo{
				Codec:    "srt",
				Language: "en",
				Title:    "English",
				IsForced: true,
				IsSDH:    true,
			},
		},
		{
			name:      "english hi sdh hyphen separated",
			mediaPath: "Movie.mp4",
			subPath:   "Movie-en-hi.vtt",
			want: SidecarInfo{
				Codec:    "vtt",
				Language: "en",
				Title:    "English",
				IsSDH:    true,
			},
		},
		{
			name:      "japanese underscore paren with descriptor",
			mediaPath: "Episode01.mkv",
			subPath:   "Episode01_(jpn)_Commentary.ssa",
			want: SidecarInfo{
				Codec:    "ssa",
				Language: "ja",
				Title:    "Japanese (Commentary)",
			},
		},
		{
			name:      "korean french spanish codes",
			mediaPath: "Movie.mkv",
			subPath:   "Movie.kor.srt",
			want: SidecarInfo{
				Codec:    "srt",
				Language: "ko",
				Title:    "Korean",
			},
		},
		{
			name:      "bilingual chs&eng",
			mediaPath: "Movie.mkv",
			subPath:   "Movie.chs&eng.default.ass",
			want: SidecarInfo{
				Codec:     "ass",
				Language:  "zh",
				Title:     "Simplified Chinese & English",
				IsDefault: true,
			},
		},
		{
			name:      "descriptor only without language",
			mediaPath: "Movie.mkv",
			subPath:   "Movie.DirectorsCut.srt",
			want: SidecarInfo{
				Codec: "srt",
				Title: "DirectorsCut",
			},
		},
		{
			name:      "exact same stem bare sidecar",
			mediaPath: "/media/Movie.mkv",
			subPath:   "/media/Movie.srt",
			want: SidecarInfo{
				Codec: "srt",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ParseSidecarFilename(tc.mediaPath, tc.subPath)
			if got != tc.want {
				t.Fatalf("ParseSidecarFilename(%q, %q) = %+v, want %+v", tc.mediaPath, tc.subPath, got, tc.want)
			}
		})
	}
}

func TestToWebVTT_SRT(t *testing.T) {
	// Include UTF-8 BOM, CRLF line endings, numeric text inside cue, and multi-line cues.
	srt := "\xEF\xBB\xBF1\r\n" +
		"00:00:01,250 --> 00:00:04,500\r\n" +
		"The year was\r\n" +
		"1984\r\n" +
		"\r\n" +
		"2\r\n" +
		"01:02:03,050 --> 01:02:06,999\r\n" +
		"Hello, world!\r\n"

	got, err := ToWebVTT("srt", []byte(srt))
	if err != nil {
		t.Fatalf("ToWebVTT(srt): %v", err)
	}
	want := "WEBVTT\n\n" +
		"00:00:01.250 --> 00:00:04.500\n" +
		"The year was\n" +
		"1984\n\n" +
		"01:02:03.050 --> 01:02:06.999\n" +
		"Hello, world!\n"
	if string(got) != want {
		t.Fatalf("SRT -> WebVTT mismatch:\ngot:\n%q\nwant:\n%q", string(got), want)
	}

	// Subrip alias should work identically.
	gotAlias, err := ToWebVTT("SubRip", []byte(srt))
	if err != nil {
		t.Fatalf("ToWebVTT(SubRip): %v", err)
	}
	if string(gotAlias) != want {
		t.Fatalf("SubRip alias mismatch: got %q", string(gotAlias))
	}
}

func TestToWebVTT_ASSAndSSA(t *testing.T) {
	// Custom Format column layout (8 columns, out-of-order start times, override tags,
	// commas in text, vector drawing, \N/\n/\h, Comment line, and empty override-only line).
	ass := "\xEF\xBB\xBF[Script Info]\r\n" +
		"Title: Test Anime\r\n" +
		"ScriptType: v4.00+\r\n" +
		"\r\n" +
		"[Events]\r\n" +
		"Format: Layer, Start, End, Style, Name, Effect, Text\r\n" +
		"Comment: 0,0:00:00.00,0:00:05.00,Default,,Comment,Should be ignored\r\n" +
		"Dialogue: 0,0:00:10.50,0:00:13.25,Default,Hero,,{\\an8\\pos(320,50)}Second\\NLine\\hHere, with comma!\r\n" +
		"Dialogue: 0,0:00:02.05,0:00:04.10,Default,Villain,,{\\i1}First\\nCue{\\i0}\r\n" +
		"Dialogue: 0,0:00:05.00,0:00:06.00,Default,,,{\\p1}m 0 0 l 100 0 100 100{\\p0}\r\n" +
		"Dialogue: 0,0:00:07.00,0:00:08.00,Default,,,{\\b1}   {\\b0}\r\n"

	got, err := ToWebVTT("ass", []byte(ass))
	if err != nil {
		t.Fatalf("ToWebVTT(ass): %v", err)
	}
	want := "WEBVTT\n\n" +
		"00:00:02.050 --> 00:00:04.100\n" +
		"First\n" +
		"Cue\n\n" +
		"00:00:10.500 --> 00:00:13.250\n" +
		"Second\n" +
		"Line Here, with comma!\n"
	if string(got) != want {
		t.Fatalf("ASS -> WebVTT mismatch:\ngot:\n%q\nwant:\n%q", string(got), want)
	}

	// Verify SSA with classic v4 Marked column layout also works dynamically.
	ssa := "[Events]\n" +
		"Format: Marked, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\n" +
		"Dialogue: Marked=0,1:02:03.04,1:02:05.90,Default,,0000,0000,0000,,Hello\\hSSA\n"
	gotSSA, err := ToWebVTT("ssa", []byte(ssa))
	if err != nil {
		t.Fatalf("ToWebVTT(ssa): %v", err)
	}
	wantSSA := "WEBVTT\n\n01:02:03.040 --> 01:02:05.900\nHello SSA\n"
	if string(gotSSA) != wantSSA {
		t.Fatalf("SSA -> WebVTT mismatch:\ngot:\n%q\nwant:\n%q", string(gotSSA), wantSSA)
	}
}

func TestToWebVTT_VTTAndErrors(t *testing.T) {
	validVTT := "WEBVTT\n\n00:00:00.000 --> 00:00:03.000\nHello!\n"
	got, err := ToWebVTT("vtt", []byte(validVTT))
	if err != nil {
		t.Fatalf("ToWebVTT(vtt): %v", err)
	}
	if string(got) != validVTT {
		t.Fatalf("valid VTT altered:\ngot:  %q\nwant: %q", string(got), validVTT)
	}

	bomCRLFNoHeader := "\xEF\xBB\xBF00:00:01.000 --> 00:00:02.000\r\nLine\r\n"
	got2, err := ToWebVTT("webvtt", []byte(bomCRLFNoHeader))
	if err != nil {
		t.Fatalf("ToWebVTT(webvtt): %v", err)
	}
	if !strings.HasPrefix(string(got2), "WEBVTT\n\n") || strings.Contains(string(got2), "\r") {
		t.Fatalf("expected normalized WEBVTT header and LF endings, got %q", string(got2))
	}

	if _, err := ToWebVTT("pgs", []byte("binary")); !errors.Is(err, ErrUnsupportedCodec) {
		t.Fatalf("expected ErrUnsupportedCodec for pgs, got %v", err)
	}
}

func TestContentType(t *testing.T) {
	cases := map[string]string{
		"vtt":    "text/vtt; charset=utf-8",
		"WEBVTT": "text/vtt; charset=utf-8",
		".vtt":   "text/vtt; charset=utf-8",
		"srt":    "application/x-subrip; charset=utf-8",
		"subrip": "application/x-subrip; charset=utf-8",
		"ass":    "text/x-ssa; charset=utf-8",
		"SSA":    "text/x-ssa; charset=utf-8",
	}
	for in, want := range cases {
		if got := ContentType(in); got != want {
			t.Errorf("ContentType(%q) = %q, want %q", in, got, want)
		}
	}
}
