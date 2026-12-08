package media

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
)

const MaxSubtitleExtractionBytes = 8 << 20
const MaxBitmapSubtitleExtractionBytes = 64 << 20
const MaxFontAttachmentBytes = 16 << 20

const (
	inlineSubtitleExtractionTimeout     = 20 * time.Second
	BackgroundSubtitleExtractionTimeout = 3 * time.Minute
)

var ErrSubtitleExtraction = errors.New("subtitle extraction unavailable")
var subtitleExtractionSlots = make(chan struct{}, 4)

// SubtitleExtractFormat returns the native, style-preserving text format that
// the bounded extractor can produce for an indexed codec.
func SubtitleExtractFormat(codec string) string {
	switch strings.ToLower(codec) {
	case "ass", "ssa":
		return "ass"
	case "srt", "subrip", "text", "mov_text":
		return "srt"
	case "vtt", "webvtt":
		return "vtt"
	default:
		return ""
	}
}

// BitmapSubtitleExtractFormat returns the raw packet container format that the
// bounded bitmap extractor can copy for an indexed bitmap subtitle codec.
func BitmapSubtitleExtractFormat(codec string) string {
	switch strings.ToLower(codec) {
	case "hdmv_pgs_subtitle":
		return "sup"
	default:
		return ""
	}
}

// ExtractBitmapSubtitle borrows an authorized source descriptor and copies one
// embedded bitmap subtitle track (such as PGS) into its raw packet format
// within bounded memory and time limits. Paths, remote protocols, and arbitrary
// output arguments never enter this API. The source is rechecked after extraction.
func ExtractBitmapSubtitle(ctx context.Context, executable string, input *os.File, stream Stream, allowedFormats []string) ([]byte, error) {
	if ctx == nil {
		return nil, ErrSubtitleExtraction
	}
	format := BitmapSubtitleExtractFormat(stream.Codec)
	if stream.CodecType != "subtitle" || stream.IsExternal || format == "" {
		return nil, ErrSubtitleExtraction
	}
	whitelist, ok := resolveBitmapFormatWhitelist(allowedFormats)
	if !ok {
		return nil, ErrSubtitleExtraction
	}
	args := []string{"-hide_banner", "-nostdin", "-v", "error", "-threads", "1",
		"-protocol_whitelist", "file,pipe", "-format_whitelist", whitelist,
		"-i", "/proc/self/fd/3", "-map", "0:" + strconv.Itoa(stream.Index), "-vn", "-an", "-dn",
		"-c:s", "copy", "-f", format, "pipe:1"}
	return extractSubtitleBytes(ctx, executable, input, stream.Index, MaxBitmapSubtitleExtractionBytes, BackgroundSubtitleExtractionTimeout, args, subtitleExtractionTiming(ctx))
}

func resolveBitmapFormatWhitelist(formats []string) (string, bool) {
	if len(formats) == 0 {
		return probeFormats, true
	}
	allowed := strings.Split(probeFormats, ",")
	selected := make([]string, 0, len(formats))
	for _, raw := range formats {
		for _, part := range strings.Split(raw, ",") {
			name := strings.ToLower(strings.TrimSpace(part))
			if name == "" || !slices.Contains(allowed, name) {
				return "", false
			}
			if !slices.Contains(selected, name) {
				selected = append(selected, name)
			}
		}
	}
	if len(selected) == 0 {
		return "", false
	}
	return strings.Join(selected, ","), true
}

// ExtractSubtitle borrows an authorized source descriptor and addresses an
// absolute catalog stream index. Paths, remote protocols and arbitrary output
// arguments never enter this API. The source is rechecked after extraction.
func ExtractSubtitle(ctx context.Context, executable string, input *os.File, stream Stream, format string) ([]byte, error) {
	return extractTextSubtitle(ctx, executable, input, stream, format, inlineSubtitleExtractionTimeout)
}

// ExtractBackgroundSubtitle uses a separate whole-track deadline. It shares the
// bounded helper and output limits; playback requests never wait for this budget.
func ExtractBackgroundSubtitle(ctx context.Context, executable string, input *os.File, stream Stream, format string) ([]byte, error) {
	return extractTextSubtitle(WithBackgroundProcess(ctx), executable, input, stream, format, BackgroundSubtitleExtractionTimeout)
}

func subtitleCodecAndMuxer(stream Stream, format string) (codec, muxer string, ok bool) {
	if stream.CodecType != "subtitle" || stream.IsExternal || SubtitleExtractFormat(stream.Codec) == "" {
		return "", "", false
	}
	switch format {
	case "srt":
		return "srt", "srt", true
	case "vtt":
		return "webvtt", "webvtt", true
	case "ass", "ssa":
		codec = "ass"
		if strings.EqualFold(stream.Codec, "ass") || strings.EqualFold(stream.Codec, "ssa") {
			codec = "copy"
		}
		return codec, "ass", true
	default:
		return "", "", false
	}
}

func extractTextSubtitle(ctx context.Context, executable string, input *os.File, stream Stream, format string, timeout time.Duration) ([]byte, error) {
	codec, muxer, ok := subtitleCodecAndMuxer(stream, format)
	if !ok {
		return nil, ErrSubtitleExtraction
	}
	args := []string{"-hide_banner", "-nostdin", "-v", "error", "-threads", "1",
		"-protocol_whitelist", "file,pipe", "-format_whitelist", probeFormats,
		"-i", "/proc/self/fd/3", "-map", "0:" + strconv.Itoa(stream.Index), "-vn", "-an", "-dn",
		"-c:s", codec, "-f", muxer, "pipe:1"}
	return extractSubtitleBytes(ctx, executable, input, stream.Index, MaxSubtitleExtractionBytes, timeout, args, subtitleExtractionTiming(ctx))
}

// FontAttachment identifies only embedded OpenType/TrueType fonts. Metadata is
// advisory; ExtractFontAttachment also checks the actual font magic bytes.
func FontAttachment(stream Stream) bool {
	if stream.CodecType != "attachment" || stream.Index < 0 || stream.Index > 4095 {
		return false
	}
	switch strings.ToLower(stream.Codec) {
	case "ttf", "otf":
		return true
	}
	switch strings.ToLower(stream.MIMEType) {
	case "application/x-truetype-font", "application/vnd.ms-opentype", "application/x-font-ttf", "application/x-font-opentype", "font/ttf", "font/otf":
		return true
	}
	return false
}

// ExtractFontAttachment streams one bounded attachment into memory. It does not
// trust attachment filenames, write fonts to disk, or enumerate unrelated data.
func ExtractFontAttachment(ctx context.Context, executable string, input *os.File, stream Stream) ([]byte, error) {
	if !FontAttachment(stream) {
		return nil, ErrSubtitleExtraction
	}
	args := []string{"-hide_banner", "-nostdin", "-v", "error", "-threads", "1",
		"-dump_attachment:" + strconv.Itoa(stream.Index), "pipe:1",
		"-protocol_whitelist", "file,pipe", "-format_whitelist", probeFormats,
		"-i", "/proc/self/fd/3", "-map", "0:v:0?", "-map", "0:a:0?", "-t", "0", "-f", "null", "-"}
	data, err := extractSubtitleBytes(ctx, executable, input, stream.Index, MaxFontAttachmentBytes, inlineSubtitleExtractionTimeout, args, nil)
	if err != nil {
		return nil, err
	}
	if len(data) < 12 || !(string(data[:4]) == "\x00\x01\x00\x00" || string(data[:4]) == "OTTO" || string(data[:4]) == "ttcf" || string(data[:4]) == "true") {
		return nil, ErrSubtitleExtraction
	}
	return data, nil
}

func extractSubtitleBytes(ctx context.Context, executable string, input *os.File, index, limit int, timeout time.Duration, args []string, timing *SubtitleExtractionTiming) ([]byte, error) {
	if input == nil || index < 0 || index > 4095 || strings.TrimSpace(executable) == "" || strings.ContainsAny(executable, "\x00\r\n") {
		return nil, ErrSubtitleExtraction
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var started time.Time
	if timing != nil {
		started = time.Now()
	}
	select {
	case subtitleExtractionSlots <- struct{}{}:
		defer func() { <-subtitleExtractionSlots }()
	case <-ctx.Done():
		if timing != nil {
			timing.Slot.add(started)
		}
		return nil, ctx.Err()
	}
	if timing != nil {
		timing.Slot.add(started)
		started = time.Now()
	}
	before, err := input.Stat()
	if timing != nil {
		timing.DescriptorStat.add(started)
	}
	if err != nil || !before.Mode().IsRegular() {
		return nil, ErrSubtitleExtraction
	}
	if timing != nil {
		ctx = context.WithValue(ctx, subtitleProcessLaunchKey{}, timing)
	}
	data, err := runLimitedFiles(ctx, timeout, limit, executable, []*os.File{input}, args...)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrSubtitleExtraction, err)
	}
	if timing != nil {
		started = time.Now()
	}
	after, err := input.Stat()
	if timing != nil {
		timing.DescriptorStat.add(started)
	}
	if err != nil || !os.SameFile(before, after) || before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) || FileChangeTime(before) != FileChangeTime(after) {
		return nil, ErrSubtitleExtraction
	}
	if len(data) == 0 || len(data) > limit {
		return nil, ErrSubtitleExtraction
	}
	return data, nil
}
