//go:build linux

package media

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
)

func TestExtractBitmapSubtitleCopiesSupAndEnforcesBounds(t *testing.T) {
	payload := []byte("PG\x00\x00\x00\x00\x00\x00\x00\x00\x80\x00\x00")
	file := subtitleExtractTestSource(t, payload)
	executable, directory := subtitleExtractTestTool(t, "cat /proc/self/fd/3")

	data, err := ExtractBitmapSubtitle(context.Background(), executable, file, Stream{
		Index:     7,
		CodecType: "subtitle",
		Codec:     "hdmv_pgs_subtitle",
	}, []string{"matroska", "mpegts"})
	if err != nil || !bytes.Equal(data, payload) {
		t.Fatalf("ExtractBitmapSubtitle = (%x, %v), want (%x, nil)", data, err, payload)
	}
	args := subtitleExtractTestArguments(t, directory)
	subtitleExtractAssertArgument(t, args, "-map", "0:7")
	subtitleExtractAssertArgument(t, args, "-i", "/proc/self/fd/3")
	subtitleExtractAssertArgument(t, args, "-protocol_whitelist", "file,pipe")
	subtitleExtractAssertArgument(t, args, "-format_whitelist", "matroska,mpegts")
	subtitleExtractAssertArgument(t, args, "-c:s", "copy")
	subtitleExtractAssertArgument(t, args, "-f", "sup")
	subtitleExtractAssertArgument(t, args, "-threads", "1")
	for _, required := range []string{"-nostdin", "-vn", "-an", "-dn"} {
		if !strings.Contains("\n"+strings.Join(args, "\n")+"\n", "\n"+required+"\n") {
			t.Fatalf("missing fixed restriction %s: %#v", required, args)
		}
	}
	if args[len(args)-1] != "pipe:1" {
		t.Fatalf("last argument = %q, want pipe:1", args[len(args)-1])
	}
	subtitleExtractAssertBorrowedOffset(t, file, 7)

	oversizeExec, _ := subtitleExtractTestTool(t, "dd if=/dev/zero bs=1048576 count=65 2>/dev/null")
	oversize, err := ExtractBitmapSubtitle(context.Background(), oversizeExec, file, Stream{
		Index:     7,
		CodecType: "subtitle",
		Codec:     "hdmv_pgs_subtitle",
	}, nil)
	if !errors.Is(err, ErrOutputLimit) || !errors.Is(err, ErrSubtitleExtraction) || len(oversize) != 0 {
		t.Fatalf("oversize ExtractBitmapSubtitle = (%d bytes, %v), want ErrOutputLimit + ErrSubtitleExtraction", len(oversize), err)
	}
}
