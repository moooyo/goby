package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/moooyo/goby/internal/core/ingest"
	"github.com/moooyo/goby/internal/kernel/probe"
	"github.com/moooyo/goby/internal/platform/storage"
)

const (
	defaultFFprobeBin     = "ffprobe"
	defaultFFprobeTimeout = 20 * time.Second
	maxFFprobeJSONBytes   = 8 << 20
	maxFFprobePipeBytes   = 16 << 20
)

// ffprobeFallbackProber implements ingest.FallbackProber by invoking ffprobe
// directly (zero shell wrappers) whenever the pure-Go kernel/probe returns
// ok=false (e.g., HDR/Dolby Vision streams, fragmented MP4, or exotic containers).
type ffprobeFallbackProber struct {
	FFprobeBin string
	Timeout    time.Duration
}

var _ ingest.FallbackProber = (*ffprobeFallbackProber)(nil)

func resolveFFprobeBin(configuredFFprobe, configuredFFmpeg string) string {
	if s := strings.TrimSpace(configuredFFprobe); s != "" {
		return s
	}
	if ff := strings.TrimSpace(configuredFFmpeg); ff != "" && strings.ContainsRune(ff, filepath.Separator) {
		return filepath.Join(filepath.Dir(ff), defaultFFprobeBin)
	}
	return defaultFFprobeBin
}

func (p *ffprobeFallbackProber) ProbeFallback(ctx context.Context, backend storage.Backend, relPath string) (probe.AssetFacts, error) {
	if backend == nil {
		return probe.AssetFacts{}, fmt.Errorf("ffprobe: nil storage backend")
	}
	timeout := p.Timeout
	if timeout <= 0 {
		timeout = defaultFFprobeTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	bin := strings.TrimSpace(p.FFprobeBin)
	if bin == "" {
		bin = defaultFFprobeBin
	}

	inputPath, err := resolvePOSIXInputPath(backend, relPath)
	if err != nil {
		return probe.AssetFacts{}, fmt.Errorf("ffprobe: resolve %s: %w", relPath, err)
	}
	var stdin io.ReadCloser
	if inputPath == "" {
		rc, err := backend.OpenRange(runCtx, relPath, 0, maxFFprobePipeBytes)
		if err != nil {
			return probe.AssetFacts{}, fmt.Errorf("ffprobe: open %s: %w", relPath, err)
		}
		defer func() { _ = rc.Close() }()
		stdin = rc
		inputPath = "pipe:0"
	}

	args := []string{
		"-v", "error",
		"-print_format", "json",
		"-show_format",
		"-show_streams",
		"-show_chapters",
		inputPath,
	}
	cmd := exec.CommandContext(runCtx, bin, args...)
	if stdin != nil {
		cmd.Stdin = stdin
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &limitedWriter{w: &stdout, max: maxFFprobeJSONBytes}
	cmd.Stderr = &limitedWriter{w: &stderr, max: 64 << 10}

	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return probe.AssetFacts{}, fmt.Errorf("ffprobe %s failed: %w: %s", relPath, err, msg)
		}
		return probe.AssetFacts{}, fmt.Errorf("ffprobe %s failed: %w", relPath, err)
	}

	return parseFFprobeJSON(stdout.Bytes(), ingest.ContainerHint(relPath))
}

type limitedWriter struct {
	w   *bytes.Buffer
	max int
}

func (l *limitedWriter) Write(p []byte) (int, error) {
	rem := l.max - l.w.Len()
	if rem > 0 {
		if len(p) > rem {
			_, _ = l.w.Write(p[:rem])
		} else {
			_, _ = l.w.Write(p)
		}
	}
	return len(p), nil
}

type ffprobeOutput struct {
	Format   ffprobeFormat    `json:"format"`
	Streams  []ffprobeStream  `json:"streams"`
	Chapters []ffprobeChapter `json:"chapters"`
}

type ffprobeFormat struct {
	FormatName string `json:"format_name"`
	Duration   string `json:"duration"`
	BitRate    string `json:"bit_rate"`
}

type ffprobeStream struct {
	Index           int               `json:"index"`
	CodecType       string            `json:"codec_type"`
	CodecName       string            `json:"codec_name"`
	Profile         string            `json:"profile"`
	PixFmt          string            `json:"pix_fmt"`
	BitsPerRaw      string            `json:"bits_per_raw_sample"`
	Width           int               `json:"width"`
	Height          int               `json:"height"`
	FieldOrder      string            `json:"field_order"`
	ColorSpace      string            `json:"color_space"`
	ColorTransfer   string            `json:"color_transfer"`
	Channels        int               `json:"channels"`
	ChannelLayout   string            `json:"channel_layout"`
	SampleRate      string            `json:"sample_rate"`
	Tags            map[string]string `json:"tags"`
	Disposition     ffprobeDispo      `json:"disposition"`
	SideDataList    []ffprobeSideData `json:"side_data_list"`
}

type ffprobeDispo struct {
	Default int `json:"default"`
	Forced  int `json:"forced"`
}

type ffprobeSideData struct {
	SideDataType string `json:"side_data_type"`
	DVProfile    int    `json:"dv_profile"`
}

type ffprobeChapter struct {
	StartTime string            `json:"start_time"`
	EndTime   string            `json:"end_time"`
	Tags      map[string]string `json:"tags"`
}

func parseFFprobeJSON(raw []byte, containerHint string) (probe.AssetFacts, error) {
	var doc ffprobeOutput
	if err := json.Unmarshal(raw, &doc); err != nil {
		return probe.AssetFacts{}, fmt.Errorf("ffprobe: decode JSON: %w", err)
	}

	facts := probe.AssetFacts{
		Container:   normalizeFFprobeContainer(doc.Format.FormatName, containerHint),
		DurationMS:  parseSecondsToMS(doc.Format.Duration),
		BitrateBPS:  parseInt64String(doc.Format.BitRate),
		ProbeSource: "ffprobe",
	}

	for _, st := range doc.Streams {
		var kind string
		switch strings.ToLower(strings.TrimSpace(st.CodecType)) {
		case "video":
			kind = probe.KindVideo
		case "audio":
			kind = probe.KindAudio
		case "subtitle":
			kind = probe.KindSubtitle
		default:
			continue
		}

		bitDepth, chroma := inferBitDepthAndChroma(st.PixFmt, st.BitsPerRaw)
		dvProfile := 0
		for _, sd := range st.SideDataList {
			if sd.DVProfile > 0 {
				dvProfile = sd.DVProfile
				break
			}
			if strings.Contains(strings.ToLower(sd.SideDataType), "dovi") && dvProfile == 0 {
				dvProfile = 5
			}
		}

		lang := lookupTagCI(st.Tags, "language")
		if strings.EqualFold(lang, "und") {
			lang = ""
		}
		title := lookupTagCI(st.Tags, "title")

		facts.Streams = append(facts.Streams, probe.StreamFacts{
			Index:         st.Index,
			Kind:          kind,
			Codec:         strings.ToLower(strings.TrimSpace(st.CodecName)),
			Profile:       strings.TrimSpace(st.Profile),
			BitDepth:      bitDepth,
			Chroma:        chroma,
			Width:         st.Width,
			Height:        st.Height,
			ColorSpace:    strings.ToLower(strings.TrimSpace(st.ColorSpace)),
			ColorTransfer: strings.ToLower(strings.TrimSpace(st.ColorTransfer)),
			DVProfile:     dvProfile,
			Interlaced:    kind == probe.KindVideo && isInterlacedFieldOrder(st.FieldOrder),
			Channels:      st.Channels,
			ChannelLayout: strings.TrimSpace(st.ChannelLayout),
			SampleRate:    int(parseInt64String(st.SampleRate)),
			Language:      strings.ToLower(strings.TrimSpace(lang)),
			Title:         strings.TrimSpace(title),
			IsDefault:     st.Disposition.Default != 0,
			IsForced:      st.Disposition.Forced != 0,
		})
	}

	for _, ch := range doc.Chapters {
		startMS := parseSecondsToMS(ch.StartTime)
		endMS := parseSecondsToMS(ch.EndTime)
		if endMS < startMS {
			endMS = startMS
		}
		facts.Chapters = append(facts.Chapters, probe.ChapterFacts{
			StartMS: startMS,
			EndMS:   endMS,
			Title:   strings.TrimSpace(lookupTagCI(ch.Tags, "title")),
		})
	}

	return facts, nil
}

func isInterlacedFieldOrder(fieldOrder string) bool {
	switch strings.ToLower(strings.TrimSpace(fieldOrder)) {
	case "tt", "bb", "tb", "bt":
		return true
	default:
		return false
	}
}

func normalizeFFprobeContainer(formatName, hint string) string {
	lower := strings.ToLower(strings.TrimSpace(formatName))
	switch {
	case strings.Contains(lower, "matroska"):
		if strings.EqualFold(hint, "webm") {
			return "webm"
		}
		return "mkv"
	case strings.Contains(lower, "mp4"), strings.Contains(lower, "mov"):
		if strings.EqualFold(hint, "mov") {
			return "mov"
		}
		return "mp4"
	case strings.Contains(lower, "mpegts"):
		return "mpegts"
	case strings.Contains(lower, "flac"):
		return "flac"
	case strings.Contains(lower, "ogg"):
		return "ogg"
	case strings.Contains(lower, "avi"):
		return "avi"
	}
	if hint != "" {
		return strings.ToLower(strings.TrimSpace(hint))
	}
	if first, _, ok := strings.Cut(lower, ","); ok && first != "" {
		return first
	}
	return lower
}

func inferBitDepthAndChroma(pixFmt, bitsPerRaw string) (int, string) {
	lower := strings.ToLower(strings.TrimSpace(pixFmt))
	bitDepth := int(parseInt64String(bitsPerRaw))
	if bitDepth <= 0 {
		switch {
		case strings.Contains(lower, "12le"), strings.Contains(lower, "12be"), strings.Contains(lower, "p012"):
			bitDepth = 12
		case strings.Contains(lower, "10le"), strings.Contains(lower, "10be"), strings.Contains(lower, "p010"):
			bitDepth = 10
		case lower != "":
			bitDepth = 8
		}
	}

	chroma := ""
	switch {
	case strings.Contains(lower, "444"):
		chroma = "4:4:4"
	case strings.Contains(lower, "422"):
		chroma = "4:2:2"
	case strings.Contains(lower, "420"), strings.Contains(lower, "nv12"), strings.Contains(lower, "p010"), strings.Contains(lower, "p012"):
		chroma = "4:2:0"
	case strings.HasPrefix(lower, "gray"):
		chroma = "4:0:0"
	}
	return bitDepth, chroma
}

func parseSecondsToMS(raw string) int64 {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	f, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || f < 0 {
		return 0
	}
	return int64(math.Round(f * 1000))
}

func parseInt64String(raw string) int64 {
	v, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || v < 0 {
		return 0
	}
	return v
}

func lookupTagCI(tags map[string]string, key string) string {
	for k, v := range tags {
		if strings.EqualFold(k, key) {
			return v
		}
	}
	return ""
}
