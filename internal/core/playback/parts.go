package playback

import (
	"math"
	"slices"

	"github.com/moooyo/goby/internal/core/catalog"
)

// PresentationPart describes the current half-open interval on the version
// timeline. Only this part receives a ticket; moving to a sibling replans it.
type PresentationPart struct {
	VersionID  int64
	OffsetMS   int64
	DurationMS int64
	TotalMS    int64
}

// An explicit physical asset pin must never silently switch files. Only an
// ordered version mapping, not adjacency or similarity of filenames, defines
// an assembly. Never skip an unavailable part or compress the timeline.
func resolvePresentationPart(version catalog.MediaVersion, position int64) (PresentationPart, sourceCandidate, error) {
	var part PresentationPart
	var selected sourceCandidate
	assets := make(map[int64]catalog.MediaAsset, len(version.Assets))
	for _, asset := range version.Assets {
		if isPlayableAsset(asset) {
			assets[asset.ID] = asset
		}
	}
	segments := slices.Clone(version.Segments)
	slices.SortFunc(segments, func(a, b catalog.PlayableSegment) int { return int(a.PartIndex) - int(b.PartIndex) })
	var total int64
	for i, seg := range segments {
		asset, ok := assets[seg.AssetID]
		if !ok || version.ID <= 0 || seg.VersionID != version.ID || seg.PlaylistRef != "" || asset.DurationMS <= 0 || seg.StartMS < 0 || seg.EndMS < 0 ||
			(i == 0 && (seg.PartIndex < 0 || seg.PartIndex > 1)) || int64(seg.PartIndex) != int64(segments[0].PartIndex)+int64(i) {
			return PresentationPart{}, sourceCandidate{}, ErrIncompletePresentation
		}
		end := seg.EndMS
		if end == 0 {
			end = asset.DurationMS
		}
		if end <= seg.StartMS || end > asset.DurationMS || end-seg.StartMS > math.MaxInt64-total {
			return PresentationPart{}, sourceCandidate{}, ErrIncompletePresentation
		}
		duration := end - seg.StartMS
		if i == 0 || position >= total {
			part = PresentationPart{VersionID: version.ID, OffsetMS: total, DurationMS: duration}
			selected = sourceCandidate{version: version, asset: asset, isPrimary: true}
			if seg.StartMS != 0 || end != asset.DurationMS {
				selected.segStartMS, selected.segEndMS, selected.hasSubWindow = seg.StartMS, end, true
			}
		}
		total += duration
	}
	if total == 0 {
		return PresentationPart{}, sourceCandidate{}, ErrIncompletePresentation
	}
	part.TotalMS = total
	return part, selected, nil
}

func (f *SessionFacade) planOrderedVersion(req SingleSessionRequest, detail *catalog.ItemDetail, allowTranscode bool) (*PlannedSource, error) {
	if req.AssetID != 0 || req.Protocol != "native" {
		return nil, nil
	}
	var version catalog.MediaVersion
	if req.VersionID > 0 {
		for _, v := range detail.Versions {
			if v.ID == req.VersionID {
				version = v
				break
			}
		}
	} else {
		// Do not repeat candidate selection for ordinary single-file titles.
		if !slices.ContainsFunc(detail.Versions, func(v catalog.MediaVersion) bool { return len(v.Segments) > 1 }) {
			return nil, nil
		}
		if primary, ok := selectPrimaryCandidate(detail); ok {
			version = primary.version
		}
	}
	if len(version.Segments) < 2 {
		return nil, nil
	}
	position := detail.UserState.PositionMS
	if req.StartPositionMS != nil && *req.StartPositionMS >= 0 {
		position = *req.StartPositionMS
	}
	part, selected, err := resolvePresentationPart(version, position)
	if err != nil {
		return nil, err
	}
	if req.TrackSourceAssetID > 0 && req.TrackSourceAssetID != selected.asset.ID {
		if err := remapPartTracks(&req, version, selected.asset); err != nil {
			return nil, err
		}
	}
	src, err := f.planAndMintSource(req.Protocol, req.Principal, req.PlaybackID, req.IntentRevision, detail, version.Label, selected.asset,
		selected.segStartMS, selected.segEndMS, selected.hasSubWindow, req.Client, req.PreferredAudioIdx, req.PreferredSubIdx,
		req.PreferredAudioLang, req.PreferredSubLang, req.PreferredSubDisabled, req.RequireSubtitle,
		allowTranscode, req.ForceTranscode, req.AllowedPrefixFn, f.now().UTC())
	if err != nil {
		return nil, err
	}
	src.Part = &part
	return &src, nil
}

// Track indices are scoped to one physical file. A user-requested track
// cannot be silently replaced by an unrelated stream at the same index.
func remapPartTracks(req *SingleSessionRequest, version catalog.MediaVersion, target catalog.MediaAsset) error {
	var previous catalog.MediaAsset
	for _, a := range version.Assets {
		if a.ID == req.TrackSourceAssetID {
			previous = a
			break
		}
	}
	if !isPlayableAsset(previous) {
		return ErrIncompletePresentation
	}
	src, dst := BuildAssetDescriptor(previous), BuildAssetDescriptor(target)
	if req.PreferredAudioIdx != nil && *req.PreferredAudioIdx >= 0 {
		want := findAudioByIndex(src.AudioStreams, *req.PreferredAudioIdx)
		if want == nil {
			return ErrUnplayableProfile
		}
		mapped, ok := matchSemanticAudio(dst.AudioStreams, *want, req.Client)
		if !ok {
			return ErrUnplayableProfile
		}
		req.PreferredAudioIdx = &mapped.Index
	}
	if req.PreferredSubIdx != nil && *req.PreferredSubIdx >= 0 {
		want := findSubtitleByIndex(src.Subtitles, *req.PreferredSubIdx)
		if want == nil {
			return ErrUnplayableProfile
		}
		mapped, ok := matchSemanticSubtitle(dst.Subtitles, *want, req.Client)
		if !ok && req.RequireSubtitle {
			return ErrUnplayableProfile
		}
		if !ok {
			req.PreferredSubIdx = nil
		} else {
			req.PreferredSubIdx = &mapped.Index
		}
	}
	return nil
}
