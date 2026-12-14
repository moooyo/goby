package playback

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/kernel/ticket"
)

// Domain errors returned by SessionFacade so protocol edges map them cleanly
// to Native /api/v1 or Emby HTTP responses without duplicating business logic.
var (
	ErrServiceUnavailable  = errors.New("playback: services unavailable")
	ErrConcurrencyLimit    = errors.New("playback: maximum concurrent sessions reached")
	ErrNotPlayable         = errors.New("playback: catalog item is not directly playable")
	ErrAssetNotFound       = errors.New("playback: no playable media asset found for item")
	ErrTranscodeDisallowed = errors.New("playback: transcoding is disallowed for user")
	ErrUnplayableProfile   = errors.New("playback: no playable delivery profile")
	ErrTicketSignFailed    = errors.New("playback: failed to sign media ticket")
)

// TicketMinter signs decision-bound media capability tickets (implemented by *mediaplane.Service).
type TicketMinter interface {
	MintAssetTicket(claims ticket.Claims, ttl time.Duration) (token string, signedPrefix string, err error)
}

// FacadeConfig wires protocol-neutral core services into SessionFacade.
type FacadeConfig struct {
	Catalog                   *catalog.Service
	Playstate                 *playstate.Service
	Tickets                   TicketMinter
	Diagnostics               *DecisionLog
	ReleaseSession            func(sessionID int64)
	ServerVideoCodecs         []string
	ServerVideoCodecsProvider func() []string
	GridDurationMS            int64
	TicketTTL                 time.Duration
	Now                       func() time.Time
	OnDemandProber            func(ctx context.Context, detail *catalog.ItemDetail) bool
}

// SessionFacade is the single protocol-neutral orchestrator for playback session
// admission, asset/window selection, delivery planning, decision-bound ticket
// minting, diagnostics recording, and stop/release cleanup across both Native
// /api/v1 and compat/emby edges.
type SessionFacade struct {
	catalog                   *catalog.Service
	playstate                 *playstate.Service
	tickets                   TicketMinter
	diagnostics               *DecisionLog
	releaseSession            func(sessionID int64)
	serverVideoCodecs         []string
	serverVideoCodecsProvider func() []string
	gridDurationMS            int64
	ticketTTL                 time.Duration
	now                       func() time.Time

	probeMu        sync.RWMutex
	onDemandProber func(ctx context.Context, detail *catalog.ItemDetail) bool
}

// NewSessionFacade constructs a SessionFacade with sensible defaults.
func NewSessionFacade(cfg FacadeConfig) *SessionFacade {
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	ttl := cfg.TicketTTL
	if ttl <= 0 {
		ttl = ticket.DefaultTTL
	}
	return &SessionFacade{
		catalog:                   cfg.Catalog,
		playstate:                 cfg.Playstate,
		tickets:                   cfg.Tickets,
		diagnostics:               cfg.Diagnostics,
		releaseSession:            cfg.ReleaseSession,
		serverVideoCodecs:         append([]string(nil), cfg.ServerVideoCodecs...),
		serverVideoCodecsProvider: cfg.ServerVideoCodecsProvider,
		gridDurationMS:            cfg.GridDurationMS,
		ticketTTL:                 ttl,
		now:                       nowFn,
		onDemandProber:            cfg.OnDemandProber,
	}
}

// SetOnDemandProber registers an optional playback-boundary fallback prober
// invoked only when a playback session/PlaybackInfo request targets an item
// with active assets still in probe_source='pending'. Pure catalog browsing
// never triggers origin media probing.
func (f *SessionFacade) SetOnDemandProber(fn func(ctx context.Context, detail *catalog.ItemDetail) bool) {
	if f == nil {
		return
	}
	f.probeMu.Lock()
	f.onDemandProber = fn
	f.probeMu.Unlock()
}

func (f *SessionFacade) getOnDemandProber() func(ctx context.Context, detail *catalog.ItemDetail) bool {
	if f == nil {
		return nil
	}
	f.probeMu.RLock()
	fn := f.onDemandProber
	f.probeMu.RUnlock()
	return fn
}

func hasPendingProbeAsset(detail *catalog.ItemDetail) bool {
	if detail == nil {
		return false
	}
	for i := range detail.Versions {
		for j := range detail.Versions[i].Assets {
			a := &detail.Versions[i].Assets[j]
			if a.Status == "active" && a.ProbeSource == "pending" {
				return true
			}
		}
	}
	return false
}

func (f *SessionFacade) probePendingForPlayback(
	ctx context.Context,
	access catalog.UserAccess,
	itemID int64,
	detail *catalog.ItemDetail,
	withPlaystate bool,
) *catalog.ItemDetail {
	if !hasPendingProbeAsset(detail) {
		return detail
	}
	prober := f.getOnDemandProber()
	if prober == nil || !prober(ctx, detail) {
		return detail
	}
	f.catalog.InvalidateDetail(itemID)
	var (
		reloaded *catalog.ItemDetail
		err      error
	)
	if withPlaystate {
		reloaded, err = f.catalog.GetDetail(ctx, access, itemID)
	} else {
		reloaded, err = f.catalog.GetDetailStatic(ctx, access, itemID)
	}
	if err == nil && reloaded != nil {
		return reloaded
	}
	return detail
}

// SingleSessionRequest requests planning and ticket minting for one chosen asset
// of an item (used by Native POST /api/v1/playback/sessions).
type SingleSessionRequest struct {
	Protocol          string
	Principal         identity.Principal
	Access            catalog.UserAccess
	ItemID            int64
	VersionID         int64
	AssetID           int64
	Client            ClientCapability
	PreferredAudioIdx *int
	PreferredSubIdx   *int
	AllowTranscode    *bool // nil uses principal.User.AllowTranscode
	ForceTranscode    bool  // skips Tier 0/1/2 (e.g., cue-less MKV fallback after HTTP 422)
	AllowedPrefixFn   func(itemID, assetID int64, plan MediaPlan) string
}

// AllSourcesRequest requests planning and ticket minting across all matching
// versions/assets of an item (used by Emby POST /Items/{id}/PlaybackInfo).
type AllSourcesRequest struct {
	Protocol          string
	Principal         identity.Principal
	Access            catalog.UserAccess
	ItemID            int64
	RequestedAssetID  int64
	Client            ClientCapability
	PreferredAudioIdx *int
	PreferredSubIdx   *int
	AllowTranscode    *bool
	AllowedPrefixFn   func(itemID, assetID int64, plan MediaPlan) string
}

// PlannedSource represents one planned and ticket-signed playable media source.
type PlannedSource struct {
	Detail       *catalog.ItemDetail
	VersionLabel string
	Asset        catalog.MediaAsset
	Descriptor   AssetDescriptor
	Plan         MediaPlan
	Ticket       string
	ExpiresAtMS  int64
	SegStartMS   int64
	SegEndMS     int64
	HasSubWindow bool
}

// PlannedItem aggregates all planned playable sources for an item.
type PlannedItem struct {
	Detail  *catalog.ItemDetail
	Sources []PlannedSource
}

func (f *SessionFacade) effectiveVideoCodecs() []string {
	if f.serverVideoCodecsProvider != nil {
		return f.serverVideoCodecsProvider()
	}
	return f.serverVideoCodecs
}

func (f *SessionFacade) effectiveGridMS() int64 {
	if f.gridDurationMS > 0 {
		return f.gridDurationMS
	}
	return 4000
}

// CheckConcurrency enforces principal.User.MaxActiveSessions while permitting
// the already-active session to renegotiate tracks, quality, or subtitles.
func (f *SessionFacade) CheckConcurrency(principal identity.Principal, now time.Time) error {
	if f.playstate == nil || principal.User.MaxActiveSessions <= 0 {
		return nil
	}
	activeStreams := f.playstate.ActiveStreams(now)
	userCount := 0
	sameSessionActive := false
	for _, st := range activeStreams {
		if st.UserID == principal.User.ID {
			userCount++
			if st.SessionID == principal.SessionID {
				sameSessionActive = true
			}
		}
	}
	if !sameSessionActive && userCount >= principal.User.MaxActiveSessions {
		return ErrConcurrencyLimit
	}
	return nil
}

// PlanSingle executes concurrency admission, catalog hydration, playable asset
// and sub-window selection, delivery planning, diagnostics tracing, and
// decision-bound ticket minting for a single chosen source.
func (f *SessionFacade) PlanSingle(ctx context.Context, req SingleSessionRequest) (*PlannedSource, error) {
	if f == nil || f.catalog == nil || f.tickets == nil {
		return nil, ErrServiceUnavailable
	}
	now := f.now().UTC()
	if err := f.CheckConcurrency(req.Principal, now); err != nil {
		return nil, err
	}

	detail, err := f.catalog.GetDetail(ctx, req.Access, req.ItemID)
	if err != nil {
		return nil, err
	}
	if !detail.Kind.IsPlayable() {
		return nil, ErrNotPlayable
	}
	detail = f.probePendingForPlayback(ctx, req.Access, req.ItemID, detail, true)

	asset, versionLabel, segStartMS, segEndMS, hasSubWindow, ok := SelectPlayableAssetWithWindow(detail, req.VersionID, req.AssetID)
	if !ok {
		return nil, ErrAssetNotFound
	}

	allowTranscode := req.Principal.User.AllowTranscode
	if req.AllowTranscode != nil {
		allowTranscode = *req.AllowTranscode
	}

	src, err := f.planAndMintSource(
		req.Protocol, req.Principal, detail, versionLabel, asset,
		segStartMS, segEndMS, hasSubWindow,
		req.Client, req.PreferredAudioIdx, req.PreferredSubIdx,
		allowTranscode, req.ForceTranscode, req.AllowedPrefixFn, now,
	)
	if err != nil {
		return nil, err
	}
	return &src, nil
}

// PlanAllSources executes concurrency admission, catalog hydration, and plans
// + mints tickets for all matching versions/assets of an item.
func (f *SessionFacade) PlanAllSources(ctx context.Context, req AllSourcesRequest) (*PlannedItem, error) {
	if f == nil || f.catalog == nil || f.tickets == nil {
		return nil, ErrServiceUnavailable
	}
	now := f.now().UTC()
	if err := f.CheckConcurrency(req.Principal, now); err != nil {
		return nil, err
	}

	detail, err := f.catalog.GetDetailStatic(ctx, req.Access, req.ItemID)
	if err != nil {
		return nil, err
	}
	detail = f.probePendingForPlayback(ctx, req.Access, req.ItemID, detail, false)

	allowTranscode := req.Principal.User.AllowTranscode
	if req.AllowTranscode != nil {
		allowTranscode = *req.AllowTranscode
	}

	sources := make([]PlannedSource, 0, len(detail.Versions))
	for _, version := range detail.Versions {
		for _, asset := range version.Assets {
			if req.RequestedAssetID > 0 && asset.ID != req.RequestedAssetID {
				continue
			}
			segStartMS, segEndMS, hasSubWindow := ResolveVersionAssetWindow(version, asset)
			src, err := f.planAndMintSource(
				req.Protocol, req.Principal, detail, version.Label, asset,
				segStartMS, segEndMS, hasSubWindow,
				req.Client, req.PreferredAudioIdx, req.PreferredSubIdx,
				allowTranscode, false, req.AllowedPrefixFn, now,
			)
			if err != nil {
				return nil, err
			}
			sources = append(sources, src)
		}
	}

	return &PlannedItem{
		Detail:  detail,
		Sources: sources,
	}, nil
}

// StopSession commits synchronous playback stop/completion playstate and
// releases any active compute scheduler transcode resources for the session.
func (f *SessionFacade) StopSession(
	ctx context.Context,
	principal identity.Principal,
	access catalog.UserAccess,
	itemID, positionMS, durationMS int64,
) (playstate.ItemState, error) {
	if f == nil || f.playstate == nil {
		return playstate.ItemState{}, ErrServiceUnavailable
	}
	if f.catalog != nil {
		sum, err := f.catalog.GetItemStaticSummary(ctx, access, itemID)
		if err != nil {
			return playstate.ItemState{}, err
		}
		if durationMS <= 0 {
			durationMS = sum.DurationMS
		}
	}
	st, err := f.playstate.ReportStopped(
		ctx,
		principal.SessionID,
		principal.User.ID,
		itemID,
		positionMS,
		durationMS,
		f.now().UTC(),
	)
	if err != nil {
		return playstate.ItemState{}, err
	}
	if f.releaseSession != nil && principal.SessionID > 0 {
		f.releaseSession(principal.SessionID)
	}
	return st, nil
}

func (f *SessionFacade) planAndMintSource(
	protocol string,
	principal identity.Principal,
	detail *catalog.ItemDetail,
	versionLabel string,
	asset catalog.MediaAsset,
	segStartMS, segEndMS int64,
	hasSubWindow bool,
	clientCap ClientCapability,
	preferredAudioIdx *int,
	preferredSubIdx *int,
	allowTranscode bool,
	forceTranscode bool,
	allowedPrefixFn func(itemID, assetID int64, plan MediaPlan) string,
	now time.Time,
) (PlannedSource, error) {
	desc := BuildAssetDescriptor(asset)
	assetCap := clientCap
	effectiveAsset := asset
	if hasSubWindow {
		assetCap.PreferCMAFHLS = true
		if segEndMS > segStartMS {
			desc.DurationMS = segEndMS - segStartMS
			effectiveAsset.DurationMS = segEndMS - segStartMS
		}
	}

	planStart := time.Now()
	plan, err := Plan(PlanRequest{
		Asset:             desc,
		Client:            assetCap,
		PreferredAudioIdx: preferredAudioIdx,
		PreferredSubIdx:   preferredSubIdx,
		UserMaxBitrateBPS: principal.User.MaxBitrateBPS,
		AllowTranscode:    allowTranscode,
		ForceTranscode:    forceTranscode,
		ServerVideoCodecs: f.effectiveVideoCodecs(),
		GridDurationMS:    f.effectiveGridMS(),
	})
	planDur := time.Since(planStart)
	if err != nil {
		if !allowTranscode {
			return PlannedSource{}, fmt.Errorf("%w: %v", ErrTranscodeDisallowed, err)
		}
		return PlannedSource{}, fmt.Errorf("%w: %v", ErrUnplayableProfile, err)
	}

	if f.diagnostics != nil {
		f.diagnostics.Record(TraceFromPlan(protocol, principal.User.ID, principal.SessionID, detail.ID, desc, plan, planDur, now))
	}

	allowedPrefix := ""
	if allowedPrefixFn != nil {
		allowedPrefix = allowedPrefixFn(detail.ID, asset.ID, plan)
	}
	claims := BuildTicketClaims(principal, asset.ID, asset.MediaRevision, plan, allowTranscode, allowedPrefix)
	if hasSubWindow {
		claims.SegmentStartMS = segStartMS
		claims.SegmentEndMS = segEndMS
	}
	tok, _, err := f.tickets.MintAssetTicket(claims, f.ticketTTL)
	if err != nil {
		return PlannedSource{}, fmt.Errorf("%w: %v", ErrTicketSignFailed, err)
	}

	return PlannedSource{
		Detail:       detail,
		VersionLabel: versionLabel,
		Asset:        effectiveAsset,
		Descriptor:   desc,
		Plan:         plan,
		Ticket:       tok,
		ExpiresAtMS:  now.Add(f.ticketTTL).UnixMilli(),
		SegStartMS:   segStartMS,
		SegEndMS:     segEndMS,
		HasSubWindow: hasSubWindow,
	}, nil
}

// ResolveVersionAssetWindow extracts an optional logical sub-window [startMS, endMS)
// when version.Segments maps a multi-episode/multi-part slice onto asset.
func ResolveVersionAssetWindow(version catalog.MediaVersion, asset catalog.MediaAsset) (startMS, endMS int64, active bool) {
	for _, seg := range version.Segments {
		if seg.AssetID != asset.ID {
			continue
		}
		end := seg.EndMS
		if end <= 0 && asset.DurationMS > seg.StartMS {
			end = asset.DurationMS
		}
		if seg.StartMS > 0 || (end > 0 && asset.DurationMS > 0 && end < asset.DurationMS) {
			return seg.StartMS, end, true
		}
		return 0, 0, false
	}
	return 0, 0, false
}

// SelectPlayableAssetWithWindow selects the requested or default active playable
// MediaAsset from detail alongside any logical PlayableSegment sub-window.
func SelectPlayableAssetWithWindow(
	detail *catalog.ItemDetail,
	versionID, assetID int64,
) (asset catalog.MediaAsset, versionLabel string, segStartMS, segEndMS int64, hasSubWindow bool, ok bool) {
	if detail == nil || len(detail.Versions) == 0 {
		return catalog.MediaAsset{}, "", 0, 0, false, false
	}
	isPlayable := func(a catalog.MediaAsset) bool {
		return a.ID > 0 && (a.Status == "" || strings.EqualFold(a.Status, "active"))
	}
	firstPlayable := func(assets []catalog.MediaAsset) (catalog.MediaAsset, bool) {
		for _, a := range assets {
			if isPlayable(a) {
				return a, true
			}
		}
		return catalog.MediaAsset{}, false
	}
	if assetID > 0 {
		for _, v := range detail.Versions {
			for _, a := range v.Assets {
				if a.ID == assetID && isPlayable(a) {
					s, e, sub := ResolveVersionAssetWindow(v, a)
					return a, v.Label, s, e, sub, true
				}
			}
		}
		return catalog.MediaAsset{}, "", 0, 0, false, false
	}
	if versionID > 0 {
		for _, v := range detail.Versions {
			if v.ID == versionID {
				if a, found := firstPlayable(v.Assets); found {
					s, e, sub := ResolveVersionAssetWindow(v, a)
					return a, v.Label, s, e, sub, true
				}
				return catalog.MediaAsset{}, "", 0, 0, false, false
			}
		}
		return catalog.MediaAsset{}, "", 0, 0, false, false
	}
	for _, v := range detail.Versions {
		if v.IsDefault {
			if a, found := firstPlayable(v.Assets); found {
				s, e, sub := ResolveVersionAssetWindow(v, a)
				return a, v.Label, s, e, sub, true
			}
		}
	}
	for _, v := range detail.Versions {
		if a, found := firstPlayable(v.Assets); found {
			s, e, sub := ResolveVersionAssetWindow(v, a)
			return a, v.Label, s, e, sub, true
		}
	}
	return catalog.MediaAsset{}, "", 0, 0, false, false
}

// BuildAssetDescriptor converts a catalog.MediaAsset into a protocol-neutral
// AssetDescriptor for Plan(), consistently detecting HDR, Dolby Vision,
// interlaced flags, audio tracks, and subtitles across all protocol edges.
func BuildAssetDescriptor(asset catalog.MediaAsset) AssetDescriptor {
	desc := AssetDescriptor{
		AssetID:       asset.ID,
		MediaRevision: asset.MediaRevision,
		Container:     asset.Container,
		DurationMS:    asset.DurationMS,
		BitrateBPS:    asset.BitrateBPS,
	}
	for _, st := range asset.Streams {
		switch strings.ToLower(strings.TrimSpace(st.Kind)) {
		case "video":
			if desc.Video == nil {
				desc.Video = &VideoStream{
					Index:       int(st.StreamIndex),
					Codec:       st.Codec,
					Profile:     st.Profile,
					BitDepth:    int(st.BitDepth),
					Chroma:      st.Chroma,
					Width:       int(st.Width),
					Height:      int(st.Height),
					HDR:         st.DVProfile > 0 || isHDRColorTransfer(st.ColorTransfer),
					DolbyVision: st.DVProfile > 0,
					Interlaced:  st.IsInterlaced,
					BitrateBPS:  asset.BitrateBPS,
				}
			}
		case "audio":
			desc.AudioStreams = append(desc.AudioStreams, AudioStream{
				Index:      int(st.StreamIndex),
				Codec:      st.Codec,
				Channels:   int(st.Channels),
				SampleRate: int(st.SampleRate),
				Language:   st.Language,
				Title:      st.Title,
				IsDefault:  st.IsDefault,
			})
		case "subtitle":
			desc.Subtitles = append(desc.Subtitles, SubtitleStream{
				Index:      int(st.StreamIndex),
				Codec:      st.Codec,
				Language:   st.Language,
				Title:      st.Title,
				IsDefault:  st.IsDefault,
				IsForced:   st.IsForced,
				IsExternal: st.IsExternal || st.BlobKey != "",
			})
		}
	}
	return desc
}

func isHDRColorTransfer(transfer string) bool {
	switch strings.ToLower(strings.TrimSpace(transfer)) {
	case "smpte2084", "pq", "arib-std-b67", "hlg", "hdr10", "hdr10+":
		return true
	default:
		return false
	}
}

// BuildTicketClaims constructs decision-bound HMAC capability ticket claims
// from the authenticated Principal and planned MediaPlan.
func BuildTicketClaims(
	principal identity.Principal,
	assetID int64,
	mediaRev int32,
	plan MediaPlan,
	allowTranscode bool,
	allowedPrefix string,
) ticket.Claims {
	claims := ticket.Claims{
		UserID:         principal.User.ID,
		SessionID:      principal.SessionID,
		AssetID:        assetID,
		MediaRevision:  mediaRev,
		PolicyVersion:  principal.User.PolicyVersion,
		AuthGen:        principal.User.AuthGen,
		AllowedPrefix:  allowedPrefix,
		AllowDirect:    plan.Tier == TierDirectPlay || principal.User.AllowDownload,
		AllowTranscode: allowTranscode && plan.Tier != TierDirectPlay,
		AllowDownload:  principal.User.AllowDownload,
	}
	switch plan.Tier {
	case TierWindowTranscode:
		claims.MaxVideoWidth = plan.TargetWidth
		claims.MaxVideoHeight = plan.TargetHeight
		claims.MaxBitrateBPS = plan.TargetBitrateBPS
		if principal.User.MaxBitrateBPS > 0 && (claims.MaxBitrateBPS == 0 || principal.User.MaxBitrateBPS < claims.MaxBitrateBPS) {
			claims.MaxBitrateBPS = principal.User.MaxBitrateBPS
		}
		if plan.SubtitleDelivery == SubtitleBurnIn {
			claims.AllowedProfile = plan.ProfileHash
		}
	case TierDemuxedHybrid, TierCMAFRemux:
		claims.MaxVideoWidth = plan.TargetWidth
		claims.MaxVideoHeight = plan.TargetHeight
		claims.MaxBitrateBPS = principal.User.MaxBitrateBPS
	}
	return claims
}
