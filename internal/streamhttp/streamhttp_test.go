package streamhttp_test

import (
	"bytes"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/streamhttp"
)

func TestParseFastSingleRangeAndContentRange(t *testing.T) {
	cases := []struct {
		name       string
		header     string
		size       int64
		wantStatus int
		wantStart  int64
		wantLen    int64
		wantOK     bool
	}{
		{"empty-range", "", 100, http.StatusOK, 0, 100, true},
		{"closed", "bytes=10-19", 100, http.StatusPartialContent, 10, 10, true},
		{"clamped-end", "bytes=90-500", 100, http.StatusPartialContent, 90, 10, true},
		{"open-end", "bytes=75-", 100, http.StatusPartialContent, 75, 25, true},
		{"suffix", "bytes=-15", 100, http.StatusPartialContent, 85, 15, true},
		{"suffix-clamped", "bytes=-500", 100, http.StatusPartialContent, 0, 100, true},
		{"zero-size", "bytes=0-0", 0, 0, 0, 0, false},
		{"wrong-unit", "items=0-10", 100, 0, 0, 0, false},
		{"multi-range", "bytes=0-1,2-3", 100, 0, 0, 0, false},
		{"suffix-zero", "bytes=-0", 100, 0, 0, 0, false},
		{"negative-suffix", "bytes=--5", 100, 0, 0, 0, false},
		{"out-of-bounds", "bytes=100-110", 100, 0, 0, 0, false},
		{"inverted", "bytes=20-10", 100, 0, 0, 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, start, length, ok := streamhttp.ParseFastSingleRange(tc.header, tc.size)
			if status != tc.wantStatus || start != tc.wantStart || length != tc.wantLen || ok != tc.wantOK {
				t.Fatalf("ParseFastSingleRange(%q, %d) = (%d, %d, %d, %t), want (%d, %d, %d, %t)",
					tc.header, tc.size, status, start, length, ok, tc.wantStatus, tc.wantStart, tc.wantLen, tc.wantOK)
			}
			if ok && status == http.StatusPartialContent {
				cr := streamhttp.FormatContentRange(start, length, tc.size)
				gotStart, gotLen, parsedOK := streamhttp.ParseContentRange(cr, tc.size)
				if !parsedOK || gotStart != start || gotLen != length {
					t.Fatalf("Content-Range round-trip failed for %q: (%d, %d, %t)", cr, gotStart, gotLen, parsedOK)
				}
			}
		})
	}

	if got := streamhttp.FormatUnsatisfiableContentRange(42); got != "bytes */42" {
		t.Fatalf("FormatUnsatisfiableContentRange = %q, want bytes */42", got)
	}
	if _, _, ok := streamhttp.ParseContentRange("bytes 0-5/99", 100); ok {
		t.Fatal("mismatched size in Content-Range should fail")
	}
}

func TestParseStrictSingleRange(t *testing.T) {
	if start, length, ok := streamhttp.ParseStrictSingleRange("bytes=2-5", 10); !ok || start != 2 || length != 4 {
		t.Fatalf("closed strict range = (%d, %d, %t)", start, length, ok)
	}
	if start, length, ok := streamhttp.ParseStrictSingleRange("bytes=-3", 10); !ok || start != 7 || length != 3 {
		t.Fatalf("suffix strict range = (%d, %d, %t)", start, length, ok)
	}
	for _, invalid := range []string{
		"bytes=", "bytes=-", "bytes=-0", "bytes=1--2", "bytes=2-1", "bytes=+1-2",
		"bytes=1-2 ", "bytes=0-1,2-3", "frames=0-1", "bytes=10-",
		"bytes=9223372036854775808-", "bytes=1-9223372036854775808",
	} {
		if _, _, ok := streamhttp.ParseStrictSingleRange(invalid, 10); ok {
			t.Errorf("ParseStrictSingleRange accepted invalid %q", invalid)
		}
	}
}

func TestParseRangesAndMultipartSize(t *testing.T) {
	ranges, err := streamhttp.ParseRanges("bytes=,0-3, 10-14, 999-, -2", 20)
	if err != nil {
		t.Fatalf("ParseRanges: %v", err)
	}
	want := []streamhttp.ByteRange{{Start: 0, Length: 4}, {Start: 10, Length: 5}, {Start: 18, Length: 2}}
	if len(ranges) != len(want) {
		t.Fatalf("len(ranges) = %d, want %d (%+v)", len(ranges), len(want), ranges)
	}
	for i := range want {
		if ranges[i] != want[i] {
			t.Fatalf("ranges[%d] = %+v, want %+v", i, ranges[i], want[i])
		}
	}

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for _, r := range ranges {
		part, err := mw.CreatePart(streamhttp.RangePartHeaders(r, "video/mp4", 20))
		if err != nil {
			t.Fatal(err)
		}
		_, _ = part.Write(bytes.Repeat([]byte("a"), int(r.Length)))
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	gotSize, err := streamhttp.MultipartRangesSize(mw.Boundary(), "video/mp4", 20, ranges)
	if err != nil {
		t.Fatalf("MultipartRangesSize: %v", err)
	}
	if gotSize != int64(buf.Len()) {
		t.Fatalf("MultipartRangesSize = %d, want %d", gotSize, buf.Len())
	}

	if _, err := streamhttp.ParseRanges("bytes=broken,0-1", 20); err == nil {
		t.Fatal("expected error for invalid multi-range part")
	}
}

func TestConditionalAndETagHelpers(t *testing.T) {
	h := make(http.Header)
	if streamhttp.HasConditionalRequestHeaders(h) {
		t.Fatal("empty header must not report conditional")
	}
	h.Set("If-Range", `"abc"`)
	if !streamhttp.HasConditionalRequestHeaders(h) {
		t.Fatal("If-Range must report conditional")
	}

	if !streamhttp.IfRangeMatchesETag(nil, `"abc"`) {
		t.Fatal("absent If-Range should allow range")
	}
	if !streamhttp.IfRangeMatchesETag([]string{`"abc"`}, `"abc"`) {
		t.Fatal("exact strong If-Range should match")
	}
	if streamhttp.IfRangeMatchesETag([]string{`W/"abc"`}, `"abc"`) {
		t.Fatal("weak If-Range must not match")
	}

	etag := streamhttp.FormatQuotedETag("v1")
	if etag != `"v1"` {
		t.Fatalf("FormatQuotedETag = %q", etag)
	}
	if !streamhttp.MatchETagWeak(`"other", W/"v1"`, etag) || !streamhttp.MatchETagWeak("*", etag) {
		t.Fatal("weak ETag matching failed")
	}
	if streamhttp.MatchETagStrong(`W/"v1"`, etag) {
		t.Fatal("weak ETag must not satisfy strong comparison")
	}
	if !streamhttp.MatchETagStrong(`"other", "v1"`, etag) || !streamhttp.MatchETagStrong("*", etag) {
		t.Fatal("strong ETag matching failed")
	}

	reqHeaders := make(http.Header)
	reqHeaders.Add("If-None-Match", `"old"`)
	reqHeaders.Add("If-None-Match", `W/"v1"`)
	if !streamhttp.IfNoneMatch(reqHeaders, etag) {
		t.Fatal("IfNoneMatch failed across multi-value header")
	}
	reqHeaders.Set("If-Match", `W/"v1"`)
	if present, matched := streamhttp.IfMatchStrong(reqHeaders, etag); !present || matched {
		t.Fatalf("IfMatchStrong = (%t, %t), want (true, false)", present, matched)
	}

	digest := streamhttp.SHA256Hex([]byte("hello"))
	if !streamhttp.ValidLowerSHA256Hex(digest) {
		t.Fatalf("ValidLowerSHA256Hex rejected valid digest %q", digest)
	}
	if streamhttp.ValidLowerSHA256Hex(strings.ToUpper(digest)) || streamhttp.ValidLowerSHA256Hex("short") {
		t.Fatal("ValidLowerSHA256Hex accepted invalid digest")
	}
	if streamhttp.SHA256ETag([]byte("hello")) != `"`+digest+`"` {
		t.Fatalf("SHA256ETag mismatch: %q", streamhttp.SHA256ETag([]byte("hello")))
	}
}

func TestDispositionAndSanitization(t *testing.T) {
	if got := streamhttp.PathBasename("/a/b/Movie (2024).mkv"); got != "Movie (2024).mkv" {
		t.Fatalf("PathBasename unix = %q", got)
	}
	if got := streamhttp.PathBasename(`C:\media\clip.mp4`); got != "clip.mp4" {
		t.Fatalf("PathBasename windows = %q", got)
	}
	if got := streamhttp.SanitizeFilename("/secret/evil\r\nname.mkv"); got != "evilname.mkv" {
		t.Fatalf("SanitizeFilename = %q", got)
	}
	if got := streamhttp.SanitizeFilename("../../"); got != "download" {
		t.Fatalf("SanitizeFilename traversal = %q, want download", got)
	}

	dl := streamhttp.DownloadDisposition("/emby/Items/1/Download", "/srv/media/Test Movie.mkv")
	disp, params, err := mime.ParseMediaType(dl)
	if err != nil || disp != "attachment" || params["filename"] != "Test Movie.mkv" {
		t.Fatalf("DownloadDisposition = %q (%v)", dl, err)
	}
	inline := streamhttp.DownloadDisposition("/emby/Items/1/File", "/srv/media/Test Movie.mkv")
	disp, params, err = mime.ParseMediaType(inline)
	if err != nil || disp != "inline" || params["filename"] != "Test Movie.mkv" {
		t.Fatalf("DownloadDisposition inline = %q (%v)", inline, err)
	}
	if got := streamhttp.FontAttachmentDisposition(4); got != `attachment; filename="font-4.ttf"` {
		t.Fatalf("FontAttachmentDisposition = %q", got)
	}
}

func TestMIMEHeadersAliasQueryAndDownloadValidation(t *testing.T) {
	if got := streamhttp.ContainerMIMEType("mp4", false); got != "video/mp4" {
		t.Fatalf("mp4 video MIME = %q", got)
	}
	if got := streamhttp.ContainerMIMEType(".m4a", true); got != "audio/mp4" {
		t.Fatalf("m4a audio MIME = %q", got)
	}
	if got := streamhttp.ContainerMIMEType("mov", false); got != "video/quicktime" {
		t.Fatalf("mov MIME = %q", got)
	}
	if got := streamhttp.ContainerMIMEType("unknown", false); got != "application/octet-stream" {
		t.Fatalf("unknown container MIME = %q", got)
	}
	if got := streamhttp.SubtitleMIMEType("vtt"); got != "text/vtt" {
		t.Fatalf("vtt MIME = %q", got)
	}
	if got := streamhttp.SubtitleMIMEType("sup"); got != "application/x-pgs" {
		t.Fatalf("sup MIME = %q", got)
	}
	if got := streamhttp.SubtitleMIMEType("srt"); got != "text/plain" {
		t.Fatalf("srt MIME = %q", got)
	}
	if got := streamhttp.FontAttachmentMIMEType([]byte("OTTO\x00\x01")); got != "font/otf" {
		t.Fatalf("otf MIME = %q", got)
	}
	if got := streamhttp.FontAttachmentMIMEType([]byte("\x00\x01")); got != "font/ttf" {
		t.Fatalf("short font MIME = %q", got)
	}
	if got := streamhttp.ImageResponseMIMEType("image/webp", "jpeg"); got != "image/jpeg" {
		t.Fatalf("ImageResponseMIMEType = %q", got)
	}
	if got := streamhttp.ImageResponseMIMEType("image/webp", ""); got != "image/webp" {
		t.Fatalf("ImageResponseMIMEType fallback = %q", got)
	}
	if typ, ok := streamhttp.ImageTypeFromParam("clearart"); !ok || typ != "Art" {
		t.Fatalf("ImageTypeFromParam(clearart) = (%q, %t)", typ, ok)
	}
	if _, ok := streamhttp.ImageTypeFromParam("UnknownType"); ok {
		t.Fatal("unknown image type accepted")
	}

	if got := streamhttp.ImageCacheControl("tag1", "tag1"); got != streamhttp.CacheControlPrivateImmutable {
		t.Fatalf("matching tag cache-control = %q", got)
	}
	if got := streamhttp.ImageCacheControl("old", "tag1"); got != streamhttp.CacheControlPrivateNoCache {
		t.Fatalf("mismatched tag cache-control = %q", got)
	}

	h := make(http.Header)
	h.Set("Access-Control-Expose-Headers", "ETag, Content-Length")
	streamhttp.AppendExposedHeaders(h, "etag", "X-Goby-Start-Time-Ticks", "X-Goby-Seek-Aligned")
	if got := h.Get("Access-Control-Expose-Headers"); got != "ETag, Content-Length, X-Goby-Start-Time-Ticks, X-Goby-Seek-Aligned" {
		t.Fatalf("AppendExposedHeaders = %q", got)
	}

	ext, orig, ok := streamhttp.ParseStreamAlias("original.mkv")
	if !ok || !orig || ext != "mkv" {
		t.Fatalf("ParseStreamAlias(original.mkv) = (%q, %t, %t)", ext, orig, ok)
	}
	if _, _, ok := streamhttp.ParseStreamAlias("other.mkv"); ok {
		t.Fatal("invalid alias prefix accepted")
	}

	q, err := streamhttp.ParseUniqueLowerQuery(url.Values{"Width": {"100"}, "width": {"100"}})
	if err != nil || q["width"] != "100" {
		t.Fatalf("ParseUniqueLowerQuery identical duplicate failed: %v %v", q, err)
	}
	if _, err := streamhttp.ParseUniqueLowerQuery(url.Values{"Width": {"100"}, "width": {"200"}}); err == nil {
		t.Fatal("conflicting query values must fail")
	}

	req := httptest.NewRequest(http.MethodGet, "/emby/Items/abc/Download?api_key=tok", nil)
	if !streamhttp.ValidateDownloadRequest(req, "abc") {
		t.Fatal("valid download request rejected")
	}
	badReq := httptest.NewRequest(http.MethodGet, "/emby/Items/abc/Download?MediaSourceId=1", nil)
	if streamhttp.ValidateDownloadRequest(badReq, "abc") {
		t.Fatal("download request with extra selector accepted")
	}

	base := time.Unix(1700000000, 0).UTC()
	later := base.Add(10 * time.Second)
	if got := streamhttp.EffectiveModifiedTime(base, later.UnixNano()); !got.Equal(later) {
		t.Fatalf("EffectiveModifiedTime = %v, want %v", got, later)
	}
	if got := streamhttp.EffectiveModifiedTime(later, base.UnixNano()); !got.Equal(later) {
		t.Fatalf("EffectiveModifiedTime should keep later mtime, got %v", got)
	}

	dst := http.Header{"Old": {"1"}}
	src := http.Header{"New": {"a", "b"}}
	streamhttp.ApplyHeaders(dst, src)
	if dst.Get("Old") != "" || len(dst["New"]) != 2 {
		t.Fatalf("ApplyHeaders unexpected dst: %v", dst)
	}
}
