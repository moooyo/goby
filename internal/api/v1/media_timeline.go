package apiv1

import (
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/moooyo/goby/internal/api/httpedge"
	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/mediaplane"
)

// MediaTimelineMarker is a point or an interval on the selected part's clock.
type MediaTimelineMarker struct {
	Kind    string `json:"kind"`
	StartMS int64  `json:"start_ms"`
	EndMS   int64  `json:"end_ms"`
	Title   string `json:"title,omitempty"`
}

// MediaTimelineSubtitle points to an existing, materialized text subtitle.
type MediaTimelineSubtitle struct {
	StreamIndex int32  `json:"stream_index"`
	Codec       string `json:"codec"`
	URL         string `json:"url"`
}

// MediaTimelineResponse combines the selected part clock and existing view-only
// derivatives. It never negotiates playback, generates media, or mutates progress.
type MediaTimelineResponse struct {
	AssetID                int64                   `json:"asset_id"`
	DurationMS             int64                   `json:"duration_ms"`
	SourceOffsetMS         int64                   `json:"source_offset_ms"`
	PresentationOffsetMS   int64                   `json:"presentation_offset_ms"`
	PresentationDurationMS int64                   `json:"presentation_duration_ms"`
	ResumeMS               *int64                  `json:"resume_ms,omitempty"`
	Markers                []MediaTimelineMarker   `json:"markers"`
	TrickplayURL           string                  `json:"trickplay_url,omitempty"`
	AnalysisURL            string                  `json:"analysis_url,omitempty"`
	Subtitles              []MediaTimelineSubtitle `json:"subtitles"`
}

func (h *Handler) registerMediaTimelineRoutes(reg *httpedge.Registry, idParam func(string) httpedge.ParamSpec) {
	httpedge.HandleAuthed(reg, httpedge.OpMeta{
		OperationID: "getItemMediaTimeline",
		Method:      http.MethodGet,
		Path:        "/api/v1/items/{itemId}/media-timeline",
		Summary:     "Get the selected media part's timeline, containing only existing signed preview derivatives",
		Tags:        []string{"Catalog"},
		Auth:        httpedge.AuthBearer,
		PathParams:  []httpedge.ParamSpec{idParam("itemId")},
		QueryParams: []httpedge.ParamSpec{
			{Name: "asset_id", Type: "integer", Format: "int64", Required: true},
			{Name: "version_id", Type: "integer", Format: "int64", Required: true},
			{Name: "part_index", Type: "integer"},
		},
		Responses: []httpedge.ResponseSpec{
			{Status: http.StatusOK, Body: MediaTimelineResponse{}},
			{Status: http.StatusBadRequest, Body: httpedge.ErrorEnvelope{}},
			{Status: http.StatusNotFound, Body: httpedge.ErrorEnvelope{}},
		},
	}, h.handleMediaTimeline)
}

func (h *Handler) handleMediaTimeline(w http.ResponseWriter, r *http.Request, principal identity.Principal, _ httpedge.NoBody) (MediaTimelineResponse, error) {
	w.Header().Set("Cache-Control", "private, no-store")
	if h.catalog == nil {
		return MediaTimelineResponse{}, httpedge.ServiceUnavailable("catalog service unavailable")
	}
	q := r.URL.Query()
	itemID, itemOK := httpedge.ParsePositiveID(r.PathValue("itemId"))
	assetID, assetOK := httpedge.ParsePositiveID(q.Get("asset_id"))
	versionID, versionOK := httpedge.ParsePositiveID(q.Get("version_id"))
	partIndex := -1
	if raw, found := q["part_index"]; found {
		if len(raw) != 1 {
			return MediaTimelineResponse{}, httpedge.BadRequest("invalid timeline part")
		}
		value, err := strconv.ParseUint(raw[0], 10, 31)
		if err != nil {
			return MediaTimelineResponse{}, httpedge.BadRequest("invalid timeline part")
		}
		partIndex = int(value)
	}
	if !itemOK || !assetOK || !versionOK || len(q["asset_id"]) != 1 || len(q["version_id"]) != 1 {
		return MediaTimelineResponse{}, httpedge.BadRequest("invalid timeline source")
	}
	access := userAccessFromPrincipal(principal)
	detail, err := h.catalog.GetDetail(r.Context(), access, itemID)
	if err != nil {
		return MediaTimelineResponse{}, err
	}
	part, ok := selectTimelinePart(detail, access, versionID, assetID, partIndex)
	if !ok {
		return MediaTimelineResponse{}, catalog.ErrNotFound
	}
	response := buildMediaTimeline(detail, part)
	if h.mediaPlane == nil {
		return response, nil
	}
	claims := blobClaimsForPrincipal(principal)
	ttl := h.blobTicketTTL()
	if key := part.asset.TimelineAnalysisBlobKey; key != "" {
		response.AnalysisURL, _ = h.mediaPlane.SignedDerivedBlobURL(key, claims, ttl)
	}
	for _, attachment := range part.asset.Attachments {
		if strings.EqualFold(attachment.Filename, mediaplane.TrickplayBIFFilename) && attachment.BlobKey != "" {
			response.TrickplayURL, _ = h.mediaPlane.SignedDerivedBlobURL(attachment.BlobKey, claims, ttl)
			break
		}
	}
	for _, stream := range part.asset.Streams {
		if stream.Kind != "subtitle" || stream.BlobKey == "" {
			continue
		}
		codec := strings.ToLower(strings.TrimSpace(stream.Codec))
		switch codec {
		case "srt", "subrip", "vtt", "webvtt", "ass", "ssa":
			url, err := h.mediaPlane.SignedSubtitleBlobURL(r.Context(), stream.BlobKey, stream.IsExternal, claims, ttl)
			if err == nil {
				response.Subtitles = append(response.Subtitles, MediaTimelineSubtitle{StreamIndex: stream.StreamIndex, Codec: codec, URL: url})
			}
		}
	}
	return response, nil
}

// A part has two distinct clocks: the source offset clips physical frames and
// subtitle cues, while the presentation offset maps logical markers and resume.
type mediaTimelinePart struct {
	asset        catalog.MediaAsset
	sourceStart  int64
	duration     int64
	presentation int64
	total        int64
}

func selectTimelinePart(detail *catalog.ItemDetail, access catalog.UserAccess, versionID, assetID int64, partIndex int) (mediaTimelinePart, bool) {
	for _, version := range detail.Versions {
		if version.ID != versionID {
			continue
		}
		assets := make(map[int64]catalog.MediaAsset, len(version.Assets))
		for _, asset := range version.Assets {
			if access.AllowsLibrary(asset.LibraryID) && (asset.Status == "" || asset.Status == "active") {
				assets[asset.ID] = asset
			}
		}
		if len(version.Segments) == 0 {
			asset, ok := assets[assetID]
			if !ok || (partIndex >= 0 && int(asset.PartIndex) != partIndex) {
				return mediaTimelinePart{}, false
			}
			return mediaTimelinePart{asset: asset, duration: asset.DurationMS, total: asset.DurationMS}, true
		}
		segments := slices.Clone(version.Segments)
		slices.SortFunc(segments, func(a, b catalog.PlayableSegment) int { return int(a.PartIndex) - int(b.PartIndex) })
		var selected mediaTimelinePart
		var elapsed int64
		for index, segment := range segments {
			asset, ok := assets[segment.AssetID]
			if !ok || segment.VersionID != version.ID || segment.PlaylistRef != "" || segment.StartMS < 0 ||
				(index == 0 && (segment.PartIndex < 0 || segment.PartIndex > 1)) ||
				(index > 0 && int64(segment.PartIndex) != int64(segments[0].PartIndex)+int64(index)) {
				return mediaTimelinePart{}, false
			}
			end := segment.EndMS
			if end == 0 {
				end = asset.DurationMS
			}
			if end <= segment.StartMS || end > asset.DurationMS || end-segment.StartMS > math.MaxInt64-elapsed {
				return mediaTimelinePart{}, false
			}
			duration := end - segment.StartMS
			if selected.asset.ID == 0 && segment.AssetID == assetID && (partIndex < 0 || int(segment.PartIndex) == partIndex) {
				selected = mediaTimelinePart{asset: asset, sourceStart: segment.StartMS, duration: duration, presentation: elapsed}
			}
			elapsed += duration
		}
		selected.total = elapsed
		return selected, selected.asset.ID > 0
	}
	return mediaTimelinePart{}, false
}

func buildMediaTimeline(detail *catalog.ItemDetail, part mediaTimelinePart) MediaTimelineResponse {
	out := MediaTimelineResponse{
		AssetID: part.asset.ID, DurationMS: part.duration, SourceOffsetMS: part.sourceStart,
		PresentationOffsetMS: part.presentation, PresentationDurationMS: part.total,
		Markers: []MediaTimelineMarker{}, Subtitles: []MediaTimelineSubtitle{},
	}
	position := detail.UserState.PositionMS
	if !detail.UserState.Watched && position > 0 && position >= part.presentation && position < part.presentation+part.duration {
		local := position - part.presentation
		out.ResumeMS = &local
	}
	for _, marker := range detail.Markers {
		if marker.AssetID != 0 && marker.AssetID != part.asset.ID {
			continue
		}
		offset := part.sourceStart
		if marker.AssetID == 0 {
			offset = part.presentation
		}
		start, end := marker.StartMS-offset, marker.EndMS-offset
		if start >= part.duration || (end <= 0 && start < 0) {
			continue
		}
		out.Markers = append(out.Markers, MediaTimelineMarker{
			Kind: marker.Kind, StartMS: max(0, start), EndMS: min(max(0, end), part.duration), Title: marker.Title,
		})
	}
	slices.SortStableFunc(out.Markers, func(a, b MediaTimelineMarker) int {
		if a.StartMS < b.StartMS {
			return -1
		}
		if a.StartMS > b.StartMS {
			return 1
		}
		return 0
	})
	return out
}
