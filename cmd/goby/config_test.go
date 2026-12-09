package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/mediaplane"
	"github.com/moooyo/goby/internal/platform/storage"
)

func TestLoadConfigTranscodeGridMS(t *testing.T) {
	t.Run("default_2000ms", func(t *testing.T) {
		cfg, err := LoadConfig(func(string) string { return "" })
		if err != nil {
			t.Fatalf("LoadConfig default: %v", err)
		}
		if cfg.TranscodeGridMS != 2000 {
			t.Fatalf("expected default TranscodeGridMS=2000, got %d", cfg.TranscodeGridMS)
		}
	})

	for _, tc := range []struct {
		raw  string
		want int64
	}{
		{raw: "1000", want: 1000},
		{raw: "2000", want: 2000},
		{raw: "4000", want: 4000},
		{raw: "10000", want: 10000},
	} {
		t.Run("valid_"+tc.raw, func(t *testing.T) {
			cfg, err := LoadConfig(func(k string) string {
				if k == "GOBY_TRANSCODE_GRID_MS" {
					return tc.raw
				}
				return ""
			})
			if err != nil {
				t.Fatalf("LoadConfig(%s): %v", tc.raw, err)
			}
			if cfg.TranscodeGridMS != tc.want {
				t.Fatalf("expected TranscodeGridMS=%d, got %d", tc.want, cfg.TranscodeGridMS)
			}
		})
	}

	for _, raw := range []string{"0", "-1000", "999", "10001", "not-a-number"} {
		t.Run("invalid_"+raw, func(t *testing.T) {
			if _, err := LoadConfig(func(k string) string {
				if k == "GOBY_TRANSCODE_GRID_MS" {
					return raw
				}
				return ""
			}); err == nil {
				t.Fatalf("expected error for GOBY_TRANSCODE_GRID_MS=%q, got nil", raw)
			}
		})
	}
}

func TestConfigWithDefaultsAndValidateTranscodeGridMS(t *testing.T) {
	cfg := (Config{NodeID: "n1"}).withDefaults()
	if cfg.TranscodeGridMS != defaultTranscodeGridMS {
		t.Fatalf("withDefaults() TranscodeGridMS=%d, want %d", cfg.TranscodeGridMS, defaultTranscodeGridMS)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate() after withDefaults(): %v", err)
	}

	low := cfg
	low.TranscodeGridMS = 500
	if err := low.Validate(); err == nil {
		t.Fatal("expected Validate() error for TranscodeGridMS=500")
	}

	high := cfg
	high.TranscodeGridMS = 12000
	if err := high.Validate(); err == nil {
		t.Fatal("expected Validate() error for TranscodeGridMS=12000")
	}
}

type staticGridAssetResolver struct {
	meta    mediaplane.AssetMeta
	backend storage.Backend
}

func (r staticGridAssetResolver) ResolveAsset(_ context.Context, assetID int64) (mediaplane.AssetMeta, storage.Backend, error) {
	if assetID != r.meta.AssetID {
		return mediaplane.AssetMeta{}, nil, mediaplane.ErrAssetNotFound
	}
	return r.meta, r.backend, nil
}

func TestNewNodeWiresTranscodeGridDurationMS(t *testing.T) {
	cases := []struct {
		name          string
		gridMS        int64
		wantTargetDur string
		wantExtInf    string
		wantSegCount  int
	}{
		{
			name:          "default_2s_grid",
			gridMS:        0, // defaults to 2000ms
			wantTargetDur: "#EXT-X-TARGETDURATION:2",
			wantExtInf:    "#EXTINF:2.000,",
			wantSegCount:  5, // 10,000ms / 2,000ms = 5 segments
		},
		{
			name:          "override_4s_grid",
			gridMS:        4000,
			wantTargetDur: "#EXT-X-TARGETDURATION:4",
			wantExtInf:    "#EXTINF:4.000,",
			wantSegCount:  3, // 4s + 4s + 2s = 3 segments
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			backend, err := storage.NewPOSIXBackend(t.TempDir())
			if err != nil {
				t.Fatalf("NewPOSIXBackend: %v", err)
			}
			defer func() { _ = backend.Close() }()

			resolver := staticGridAssetResolver{
				backend: backend,
				meta: mediaplane.AssetMeta{
					AssetID:       77,
					LibraryID:     1,
					RelPath:       "clip.avi", // non-CMAF-indexable -> deterministic fixed grid
					Container:     "avi",
					DurationMS:    10_000,
					MediaRevision: 1,
					Video: &mediaplane.VideoTrackMeta{
						Index:  0,
						Codec:  "h264",
						Width:  1920,
						Height: 1080,
					},
					AudioTracks: []mediaplane.TrackMeta{
						{Index: 1, Codec: "aac", Channels: 2, IsDefault: true},
					},
				},
			}

			node, err := NewNode(Config{
				NodeID:          "node-grid-" + tc.name,
				TicketSecret:    strings.Repeat("g", 32),
				TranscodeGridMS: tc.gridMS,
			}, Dependencies{
				AssetResolver: resolver,
			})
			if err != nil {
				t.Fatalf("NewNode: %v", err)
			}
			defer func() { _ = node.Close(context.Background()) }()

			tok, _, err := node.MediaPlane().MintAssetTicket(ticket.Claims{
				UserID:        1,
				SessionID:     10,
				AssetID:       77,
				MediaRevision: 1,
				PolicyVersion: 1,
			}, 5*time.Minute)
			if err != nil {
				t.Fatalf("MintAssetTicket: %v", err)
			}

			srv := httptest.NewServer(node.Handler())
			defer srv.Close()

			resp, err := http.Get(srv.URL + "/media/v1/assets/77/transcode/1080p-h264/main.m3u8?ticket=" + tok)
			if err != nil {
				t.Fatalf("GET main.m3u8: %v", err)
			}
			bodyBytes, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("GET main.m3u8 status=%d body=%s", resp.StatusCode, string(bodyBytes))
			}

			playlist := string(bodyBytes)
			if !strings.Contains(playlist, tc.wantTargetDur) {
				t.Fatalf("expected %q in playlist:\n%s", tc.wantTargetDur, playlist)
			}
			if !strings.Contains(playlist, tc.wantExtInf) {
				t.Fatalf("expected %q in playlist:\n%s", tc.wantExtInf, playlist)
			}
			if got := strings.Count(playlist, "#EXTINF:"); got != tc.wantSegCount {
				t.Fatalf("expected %d segments, got %d:\n%s", tc.wantSegCount, got, playlist)
			}
		})
	}
}
