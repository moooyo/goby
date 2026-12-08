package media

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestBitmapSubtitleExtractFormatBoundary(t *testing.T) {
	if MaxBitmapSubtitleExtractionBytes != 64<<20 {
		t.Fatalf("MaxBitmapSubtitleExtractionBytes = %d, want %d", MaxBitmapSubtitleExtractionBytes, 64<<20)
	}
	for codec, want := range map[string]string{
		"hdmv_pgs_subtitle": "sup",
		"HDMV_PGS_SUBTITLE": "sup",
		"dvd_subtitle":      "",
		"dvb_subtitle":      "",
		"ass":               "",
		"ssa":               "",
		"subrip":            "",
		"srt":               "",
		"webvtt":            "",
		"sup":               "",
		"":                  "",
	} {
		if got := BitmapSubtitleExtractFormat(codec); got != want {
			t.Errorf("BitmapSubtitleExtractFormat(%q) = %q, want %q", codec, got, want)
		}
	}
	if got := SubtitleExtractFormat("hdmv_pgs_subtitle"); got != "" {
		t.Fatalf("SubtitleExtractFormat accepted bitmap codec: %q", got)
	}
}

func TestResolveBitmapFormatWhitelist(t *testing.T) {
	got, ok := resolveBitmapFormatWhitelist(nil)
	if !ok || got != probeFormats {
		t.Fatalf("empty whitelist = (%q, %t), want default probeFormats", got, ok)
	}
	got, ok = resolveBitmapFormatWhitelist([]string{"matroska", "mpegts", "MATROSKA"})
	if !ok || got != "matroska,mpegts" {
		t.Fatalf("subset whitelist = (%q, %t), want (\"matroska,mpegts\", true)", got, ok)
	}
	for _, invalid := range [][]string{
		{""},
		{"hls"},
		{"matroska", "concat"},
		{"matroska,dash"},
		{" "},
	} {
		if value, ok := resolveBitmapFormatWhitelist(invalid); ok || value != "" {
			t.Errorf("invalid whitelist %v accepted as %q", invalid, value)
		}
	}
}

func TestExtractBitmapSubtitleValidationBounds(t *testing.T) {
	tempDir := t.TempDir()
	regularPath := filepath.Join(tempDir, "sample.mkv")
	if err := os.WriteFile(regularPath, []byte("placeholder"), 0600); err != nil {
		t.Fatal(err)
	}
	regularFile, err := os.Open(regularPath)
	if err != nil {
		t.Fatal(err)
	}
	defer regularFile.Close()

	dirFile, err := os.Open(tempDir)
	if err != nil {
		t.Fatal(err)
	}
	defer dirFile.Close()

	validStream := Stream{Index: 2, CodecType: "subtitle", Codec: "hdmv_pgs_subtitle"}

	for _, test := range []struct {
		name       string
		ctx        context.Context
		executable string
		input      *os.File
		stream     Stream
		formats    []string
	}{
		{"nil context", nil, "ffmpeg", regularFile, validStream, nil},
		{"nil file", context.Background(), "ffmpeg", nil, validStream, nil},
		{"empty executable", context.Background(), "  ", regularFile, validStream, nil},
		{"control char executable", context.Background(), "ffmpeg\n", regularFile, validStream, nil},
		{"negative index", context.Background(), "ffmpeg", regularFile, Stream{Index: -1, CodecType: "subtitle", Codec: "hdmv_pgs_subtitle"}, nil},
		{"overflow index", context.Background(), "ffmpeg", regularFile, Stream{Index: 4096, CodecType: "subtitle", Codec: "hdmv_pgs_subtitle"}, nil},
		{"non-subtitle stream", context.Background(), "ffmpeg", regularFile, Stream{Index: 2, CodecType: "video", Codec: "hdmv_pgs_subtitle"}, nil},
		{"external stream", context.Background(), "ffmpeg", regularFile, Stream{Index: 2, CodecType: "subtitle", Codec: "hdmv_pgs_subtitle", IsExternal: true}, nil},
		{"text codec rejected", context.Background(), "ffmpeg", regularFile, Stream{Index: 2, CodecType: "subtitle", Codec: "ass", IsTextSubtitleStream: true}, nil},
		{"dvd bitmap rejected", context.Background(), "ffmpeg", regularFile, Stream{Index: 2, CodecType: "subtitle", Codec: "dvd_subtitle"}, nil},
		{"disallowed format whitelist", context.Background(), "ffmpeg", regularFile, validStream, []string{"hls"}},
		{"non-regular file", context.Background(), "ffmpeg", dirFile, validStream, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			data, err := ExtractBitmapSubtitle(test.ctx, test.executable, test.input, test.stream, test.formats)
			if !errors.Is(err, ErrSubtitleExtraction) || len(data) != 0 {
				t.Fatalf("ExtractBitmapSubtitle = (%d bytes, %v), want ErrSubtitleExtraction", len(data), err)
			}
		})
	}
}
