package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/moooyo/goby/internal/library"
	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/settings"
)

func TestPGSExternalSubtitleDTOProjectionAndLegacyIsolation(t *testing.T) {
	item := library.Item{
		ID:   "movie",
		Path: "/media/movie.mkv",
		Media: &media.Info{Streams: []media.Stream{
			{Index: 0, CodecType: "video", Codec: "h264"},
			{Index: 1, CodecType: "audio", Codec: "aac"},
			{Index: 2, CodecType: "subtitle", Codec: "hdmv_pgs_subtitle", Language: "eng"},
		}},
		BitmapSubtitles: []library.BitmapSubtitle{
			{Index: 65536, SourceStreamIndex: 0, Codec: "hdmv_pgs_subtitle", Format: "sup", Language: "zho", Filename: "movie.zho.sup", Tag: strings.Repeat("a", 64)},
			{Index: 65537, SourceStreamIndex: 0, Codec: "dvd_subtitle", Format: "vobsub", Language: "eng", Filename: "movie.idx", Tag: strings.Repeat("b", 64)},
		},
	}

	t.Run("legacy client leaves PGS unchanged", func(t *testing.T) {
		streams := itemMediaStreamsDTO(item)
		addSubtitleDeliveryCredentials(map[string]any{"MediaStreams": streams}, item.ID, "tok", nil, settings.TranscodingPolicy{EnableSubtitleExtraction: true})
		if streams[2]["SupportsExternalStream"] == true {
			t.Fatalf("legacy embedded PGS advertised external stream: %+v", streams[2])
		}
		if _, exists := streams[2]["DeliveryUrl"]; exists {
			t.Fatalf("legacy embedded PGS exposed DeliveryUrl: %+v", streams[2])
		}
		if streams[3]["SupportsExternalStream"] != false || streams[3]["DeliveryMethod"] != "Encode" {
			t.Fatalf("legacy sidecar PGS did not stay Encode: %+v", streams[3])
		}
		if _, exists := streams[3]["DeliveryUrl"]; exists {
			t.Fatalf("legacy sidecar PGS exposed DeliveryUrl: %+v", streams[3])
		}
	})

	t.Run("sup format promotes PGS and ignores dvd_subtitle", func(t *testing.T) {
		streams := itemMediaStreamsDTO(item)
		formats := map[int]string{2: "sup", 65536: "sup", 65537: "sup"}
		addSubtitleDeliveryCredentials(map[string]any{"MediaStreams": streams}, item.ID, "tok", formats, settings.TranscodingPolicy{EnableSubtitleExtraction: true})

		for _, tc := range []struct {
			pos   int
			index int
		}{{2, 2}, {3, 65536}} {
			s := streams[tc.pos]
			if s["SupportsExternalStream"] != true || s["DeliveryMethod"] != "External" {
				t.Fatalf("PGS stream %d not promoted to External: %+v", tc.index, s)
			}
			gotURL, _ := s["DeliveryUrl"].(string)
			wantSuffix := fmt.Sprintf("/Subtitles/%d/0/Stream.sup?api_key=tok", tc.index)
			if !strings.HasSuffix(gotURL, wantSuffix) {
				t.Fatalf("PGS stream %d DeliveryUrl = %q, want suffix %q", tc.index, gotURL, wantSuffix)
			}
		}

		dvd := streams[4]
		if dvd["SupportsExternalStream"] != false || dvd["DeliveryMethod"] != "Encode" {
			t.Fatalf("dvd_subtitle must remain Encode even if formats contains sup: %+v", dvd)
		}
		if _, exists := dvd["DeliveryUrl"]; exists {
			t.Fatalf("dvd_subtitle must not receive Stream.sup DeliveryUrl: %+v", dvd)
		}
	})

	t.Run("disabled extraction blocks embedded PGS but allows sidecar sup", func(t *testing.T) {
		streams := itemMediaStreamsDTO(item)
		formats := map[int]string{2: "sup", 65536: "sup"}
		addSubtitleDeliveryCredentials(map[string]any{"MediaStreams": streams}, item.ID, "tok", formats, settings.TranscodingPolicy{EnableSubtitleExtraction: false})

		if streams[2]["SupportsExternalStream"] != false {
			t.Fatalf("embedded PGS should remain disabled when extraction is off: %+v", streams[2])
		}
		if _, exists := streams[2]["DeliveryUrl"]; exists {
			t.Fatalf("embedded PGS exposed DeliveryUrl when extraction is off: %+v", streams[2])
		}
		if streams[3]["SupportsExternalStream"] != true || streams[3]["DeliveryMethod"] != "External" {
			t.Fatalf("sidecar sup should remain External when extraction is off: %+v", streams[3])
		}
	})
}

func TestBitmapSubtitleRequestValidation(t *testing.T) {
	makeReq := func(fileName, pathStart, rawQuery string) *http.Request {
		target := "/emby/Videos/item1/source1/Subtitles/5/" + fileName
		if rawQuery != "" {
			target += "?" + rawQuery
		}
		r := httptest.NewRequest(http.MethodGet, target, nil)
		r.SetPathValue("Id", "item1")
		r.SetPathValue("MediaSourceId", "source1")
		r.SetPathValue("Index", "5")
		r.SetPathValue("SubtitleFileName", fileName)
		if pathStart != "" {
			r.SetPathValue("StartPositionTicks", pathStart)
		}
		return r
	}

	for _, okCase := range []struct {
		name, file, start, query string
	}{
		{"plain", "Stream.sup", "", ""},
		{"zero path start", "Stream.sup", "0", ""},
		{"lowercase and zero query start", "stream.sup", "0", "StartPositionTicks=0"},
	} {
		t.Run("accept/"+okCase.name, func(t *testing.T) {
			index, err := parseBitmapSubtitleRequest(makeReq(okCase.file, okCase.start, okCase.query))
			if err != nil || index != 5 {
				t.Fatalf("parseBitmapSubtitleRequest = (%d, %v), want (5, nil)", index, err)
			}
		})
	}

	srv := &Server{subtitleSlots: make(chan struct{}, 1)}
	for _, badCase := range []struct {
		name, start, query string
	}{
		{"nonzero path start", "10000000", ""},
		{"nonzero query start", "0", "StartPositionTicks=10000000"},
		{"invalid query start", "0", "StartPositionTicks=abc"},
		{"endpositionticks", "0", "EndPositionTicks=20000000"},
		{"subtitleoffsetticks", "0", "SubtitleOffsetTicks=10000000"},
		{"subtitleoffsetticks zero", "0", "SubtitleOffsetTicks=0"},
		{"copytimestamps", "0", "CopyTimestamps=true"},
		{"copytimestamps false", "0", "CopyTimestamps=false"},
		{"gobysubtitletag", "0", "GobySubtitleTag=" + strings.Repeat("a", 64)},
		{"gobyhlsid", "0", "GobyHlsId=" + strings.Repeat("a", 32)},
	} {
		t.Run("reject/"+badCase.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			srv.subtitleStream(rec, makeReq("Stream.sup", badCase.start, badCase.query))
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want %d (body=%s)", rec.Code, http.StatusBadRequest, rec.Body.String())
			}
		})
	}

	t.Run("slot exhaustion returns 429", func(t *testing.T) {
		full := &Server{subtitleSlots: make(chan struct{}, 1)}
		full.subtitleSlots <- struct{}{}
		rec := httptest.NewRecorder()
		full.subtitleStream(rec, makeReq("Stream.sup", "0", ""))
		if rec.Code != http.StatusTooManyRequests {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusTooManyRequests)
		}
	})

	t.Run("oversized extraction error maps to 413", func(t *testing.T) {
		rec := httptest.NewRecorder()
		err := fmt.Errorf("%w: %w", media.ErrSubtitleExtraction, media.ErrOutputLimit)
		srv.subtitleError(rec, makeReq("Stream.sup", "0", ""), err)
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusRequestEntityTooLarge)
		}
	})
}
