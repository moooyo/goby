package playback

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/kernel/ticket"
)

// Domain errors returned by SessionFacade so protocol edges map them cleanly
// to HTTP responses without duplicating business logic.
var (
	ErrServiceUnavailable     = errors.New("playback: services unavailable")
	ErrConcurrencyLimit       = errors.New("playback: maximum concurrent sessions reached")
	ErrNotPlayable            = errors.New("playback: catalog item is not directly playable")
	ErrIncompletePresentation = errors.New("playback: ordered version has missing or invalid parts")
	ErrAssetNotFound          = errors.New("playback: no playable media asset found for item")
	ErrTranscodeDisallowed    = errors.New("playback: transcoding is disallowed for user")
	ErrUnplayableProfile      = errors.New("playback: no playable delivery profile")
	ErrTicketSignFailed       = errors.New("playback: failed to sign media ticket")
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
	ReleaseSessionIntent      func(playbackID, intentRevision int64)
	ServerVideoCodecs         []string
	ServerVideoCodecsProvider func() []string
	GridDurationMS            int64
	TicketTTL                 time.Duration
	Now                       func() time.Time
	OnDemandProber            func(ctx context.Context, detail *catalog.ItemDetail) bool
}

// SessionFacade is the single protocol-neutral orchestrator for playback session
// admission, asset/window selection, delivery planning, decision-bound ticket
// minting, diagnostics recording, and release cleanup across all protocol edges.
type SessionFacade struct {
	catalog                   *catalog.Service
	playstate                 *playstate.Service
	tickets                   TicketMinter
	diagnostics               *DecisionLog
	releaseSession            func(sessionID int64)
	releaseSessionIntent      func(playbackID, intentRevision int64)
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
		releaseSessionIntent:      cfg.ReleaseSessionIntent,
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
	return hasPendingProbeAssetForTarget(detail, 0, 0)
}

func hasPendingProbeAssetForTarget(detail *catalog.ItemDetail, versionID, assetID int64) bool {
	if detail == nil {
		return false
	}
	for i := range detail.Versions {
		v := &detail.Versions[i]
		if versionID > 0 && assetID <= 0 && v.ID != versionID {
			continue
		}
		for j := range v.Assets {
			a := &v.Assets[j]
			if assetID > 0 && a.ID != assetID {
				continue
			}
			if a.Status == "active" && a.ProbeSource == "pending" {
				return true
			}
		}
	}
	return false
}

func filterDetailForProbeTarget(detail *catalog.ItemDetail, versionID, assetID int64) *catalog.ItemDetail {
	if detail == nil || (versionID <= 0 && assetID <= 0) {
		return detail
	}
	filtered := *detail
	filtered.Versions = make([]catalog.MediaVersion, 0, 1)
	for _, v := range detail.Versions {
		if versionID > 0 && assetID <= 0 && v.ID != versionID {
			continue
		}
		if assetID > 0 {
			var matched []catalog.MediaAsset
			for _, a := range v.Assets {
				if a.ID == assetID {
					matched = append(matched, a)
				}
			}
			if len(matched) == 0 {
				continue
			}
			vCopy := v
			vCopy.Assets = matched
			filtered.Versions = append(filtered.Versions, vCopy)
			continue
		}
		filtered.Versions = append(filtered.Versions, v)
	}
	return &filtered
}

func (f *SessionFacade) probePendingForPlayback(
	ctx context.Context,
	access catalog.UserAccess,
	itemID int64,
	detail *catalog.ItemDetail,
	reload func(context.Context, catalog.UserAccess, int64) (*catalog.ItemDetail, error),
	versionID, assetID int64,
) *catalog.ItemDetail {
	if !hasPendingProbeAssetForTarget(detail, versionID, assetID) {
		return detail
	}
	prober := f.getOnDemandProber()
	if prober == nil {
		return detail
	}
	updated := prober(ctx, filterDetailForProbeTarget(detail, versionID, assetID))
	if !updated && ctx.Err() != nil {
		return detail
	}
	// Always evict and reload after an on-demand probe attempt (while ctx is still
	// active) so a stale cached 'pending' entry refreshes to 'failed' or 'rust'
	// even when MarkAssetProbeFailed/UpdateAssetProbeFacts matched 0 rows because
	// PostgreSQL had already transitioned out of 'pending'. RefreshAssetItems
	// evicts only itemID from DetailCache without wiping global/library caches.
	f.catalog.RefreshAssetItems(detail.LibraryID, []int64{itemID})
	reloaded, err := reload(ctx, access, itemID)
	if err == nil && reloaded != nil {
		return reloaded
	}
	return detail
}

// SelectionMode controls whether single-source planning may automatically select
// among proven-equivalent versions or is strictly bound to one chosen source.
type SelectionMode string

const (
	SelectionAuto   SelectionMode = "auto"
	SelectionPinned SelectionMode = "pinned"
)

// RejectedSource captures why a candidate asset was excluded during planning.
type RejectedSource struct {
	VersionID    int64
	VersionLabel string
	AssetID      int64
	Reason       string
	Err          error
}

// SingleSessionRequest requests planning and ticket minting for one chosen asset
// of an item (used by Native POST /api/v1/playback/sessions).
type SingleSessionRequest struct {
	TrackSourceAssetID   int64
	StartPositionMS      *int64
	IntentRevision       int64
	Protocol             string
	Principal            identity.Principal
	Access               catalog.UserAccess
	ItemID               int64
	VersionID            int64
	AssetID              int64
	PlaybackID           int64
	SelectionMode        SelectionMode // "" defaults to SelectionPinned when VersionID/AssetID > 0, else SelectionAuto
	Client               ClientCapability
	PreferredAudioIdx    *int
	PreferredSubIdx      *int
	PreferredAudioLang   string
	PreferredSubLang     string
	PreferredSubDisabled bool
	RequireSubtitle      bool
	AllowTranscode       *bool // nil uses principal.User.AllowTranscode; may only narrow policy, never broaden it
	ForceTranscode       bool  // skips Tier 0/1/2 (e.g., cue-less MKV fallback after HTTP 422)
	// SkipConcurrencyCheck bypasses the in-memory pre-planning concurrency check
	// when the caller performs atomic durable admission after planning.
	SkipConcurrencyCheck bool
	AllowedPrefixFn      func(itemID, assetID int64, plan MediaPlan) string
}

// AllSourcesRequest requests planning and ticket minting across all matching
// versions/assets of an item for multi-source playback negotiation.
type AllSourcesRequest struct {
	Protocol             string
	Principal            identity.Principal
	Access               catalog.UserAccess
	ItemID               int64
	RequestedAssetID     int64
	PlaybackID           int64
	Client               ClientCapability
	PreferredAudioIdx    *int
	PreferredSubIdx      *int
	PreferredAudioLang   string
	PreferredSubLang     string
	PreferredSubDisabled bool
	RequireSubtitle      bool
	AllowTranscode       *bool // nil uses principal.User.AllowTranscode; may only narrow policy, never broaden it
	SkipConcurrencyCheck bool
	ProbeOnly            bool // skip ticket minting and diagnostics recording for metadata-only probes
	AllowedPrefixFn      func(itemID, assetID int64, plan MediaPlan) string
}

// AdmitPlaybackRequest describes a protocol-neutral durable admission request
// for an already-planned playback source.
type AdmitPlaybackRequest struct {
	Principal         identity.Principal
	PlaybackID        int64
	Renegotiate       bool
	CreateOpID        string
	ItemID            int64
	AssetID           int64
	Tier              string
	LogicalDurationMS int64
	PositionMS        int64
	IntentRevision    int64
	Claims            *ticket.Claims
}

// AdmitPlaybackResult returns the committed admission receipt plus an optional
// re-minted ticket when CreateOpID replayed an existing PlaybackID.
type AdmitPlaybackResult struct {
	Admission      playstate.AdmitPlaybackResult
	RemintedTicket string
}

// PlannedSource represents one planned and ticket-signed playable media source.
type PlannedSource struct {
	Part         *PresentationPart
	Detail       *catalog.ItemDetail
	VersionLabel string
	Asset        catalog.MediaAsset
	Descriptor   AssetDescriptor
	Plan         MediaPlan
	Claims       ticket.Claims
	Ticket       string
	ExpiresAtMS  int64
	SegStartMS   int64
	SegEndMS     int64
	HasSubWindow bool
	Rejections   []RejectedSource
}

// PlannedItem aggregates all planned playable sources for an item.
type PlannedItem struct {
	Detail     *catalog.ItemDetail
	Sources    []PlannedSource
	Rejections []RejectedSource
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
	return f.CheckPlaybackConcurrency(principal, 0, now)
}

// CheckPlaybackConcurrency enforces principal.User.MaxActiveSessions while
// permitting the already-active playback instance (when playbackID > 0) or
// login session (when playbackID <= 0) to renegotiate tracks, quality, or subtitles.
func (f *SessionFacade) CheckPlaybackConcurrency(principal identity.Principal, playbackID int64, now time.Time) error {
	if f.playstate == nil || principal.User.MaxActiveSessions <= 0 {
		return nil
	}
	activeStreams := f.playstate.ActiveStreamsForUser(principal.User.ID, now)
	userCount := len(activeStreams)
	sameInstanceActive := false
	for _, st := range activeStreams {
		if playbackID > 0 {
			if st.PlaybackID == playbackID || (st.PlaybackID == 0 && st.SessionID == playbackID) {
				sameInstanceActive = true
				break
			}
		} else if st.PlaybackID == 0 && st.SessionID == principal.SessionID {
			sameInstanceActive = true
			break
		}
	}
	if !sameInstanceActive && userCount >= principal.User.MaxActiveSessions {
		return ErrConcurrencyLimit
	}
	return nil
}

func clampAllowTranscode(userPolicy bool, requested *bool) bool {
	if !userPolicy {
		return false
	}
	if requested != nil && !*requested {
		return false
	}
	return true
}

func isPlayableAsset(a catalog.MediaAsset) bool {
	return a.ID > 0 && (a.Status == "" || strings.EqualFold(a.Status, "active"))
}

// PlanSingle executes concurrency admission, catalog hydration, playable asset
// and sub-window selection, delivery planning, diagnostics tracing, and
// decision-bound ticket minting for a single chosen source.
func (f *SessionFacade) PlanSingle(ctx context.Context, req SingleSessionRequest) (*PlannedSource, error) {
	if f == nil || f.catalog == nil || f.tickets == nil {
		return nil, ErrServiceUnavailable
	}
	now := f.now().UTC()
	if !req.SkipConcurrencyCheck {
		if err := f.CheckPlaybackConcurrency(req.Principal, req.PlaybackID, now); err != nil {
			return nil, err
		}
	}

	// An explicit logical position supersedes resume state, including zero.
	// Static hydration still checks library, rating and tag restrictions.
	withPlaystate := req.StartPositionMS == nil || *req.StartPositionMS < 0
	load := func(ctx context.Context, access catalog.UserAccess, id int64) (*catalog.ItemDetail, error) {
		return f.catalog.Presentation(ctx, access, id, withPlaystate)
	}
	detail, err := load(ctx, req.Access, req.ItemID)
	if err != nil {
		return nil, err
	}
	if !detail.Kind.IsPlayable() {
		return nil, ErrNotPlayable
	}
	detail = f.probePendingForPlayback(ctx, req.Access, req.ItemID, detail, load, req.VersionID, req.AssetID)

	allowTranscode := clampAllowTranscode(req.Principal.User.AllowTranscode, req.AllowTranscode)
	if src, err := f.planOrderedVersion(req, detail, allowTranscode); src != nil || err != nil {
		return src, err
	}
	pinned := req.SelectionMode == SelectionPinned || req.AssetID > 0 || req.VersionID > 0
	if pinned {
		asset, versionLabel, segStartMS, segEndMS, hasSubWindow, ok := SelectPlayableAssetWithWindow(detail, req.VersionID, req.AssetID)
		if !ok {
			return nil, ErrAssetNotFound
		}
		src, err := f.planAndMintSource(
			req.Protocol, req.Principal, req.PlaybackID, req.IntentRevision, detail, versionLabel, asset,
			segStartMS, segEndMS, hasSubWindow,
			req.Client, req.PreferredAudioIdx, req.PreferredSubIdx,
			req.PreferredAudioLang, req.PreferredSubLang, req.PreferredSubDisabled,
			req.RequireSubtitle, allowTranscode, req.ForceTranscode, req.AllowedPrefixFn, now,
		)
		if err != nil {
			return nil, err
		}
		return &src, nil
	}

	primary, ok := selectPrimaryCandidate(detail)
	if !ok {
		return nil, ErrAssetNotFound
	}

	candidates := collectAutoCandidates(detail, primary)
	type feasibleCandidate struct {
		cand       sourceCandidate
		planned    plannedCandidate
		catalogIdx int
	}
	var (
		feasible   []feasibleCandidate
		rejections []RejectedSource
		primaryErr error
	)

	for idx, cand := range candidates {
		audioIdx := req.PreferredAudioIdx
		subIdx := req.PreferredSubIdx
		audioLang := req.PreferredAudioLang
		subLang := req.PreferredSubLang
		subDisabled := req.PreferredSubDisabled
		if !cand.isPrimary {
			mappedAudio, mappedSub, reason, equiv := resolveEquivalentCandidate(
				primary, cand, req.Client,
				req.PreferredAudioIdx, req.PreferredSubIdx,
				req.PreferredAudioLang, req.PreferredSubLang, req.PreferredSubDisabled,
			)
			if !equiv {
				rejections = append(rejections, RejectedSource{
					VersionID:    cand.version.ID,
					VersionLabel: cand.version.Label,
					AssetID:      cand.asset.ID,
					Reason:       reason,
				})
				continue
			}
			audioIdx = mappedAudio
			subIdx = mappedSub
			if mappedAudio != nil {
				audioLang = ""
			}
			if mappedSub != nil {
				subLang = ""
			}
		}

		planned, planErr := f.planCandidate(
			req.Principal, cand.asset,
			cand.segStartMS, cand.segEndMS, cand.hasSubWindow,
			req.Client, audioIdx, subIdx,
			audioLang, subLang, subDisabled,
			req.RequireSubtitle, allowTranscode, req.ForceTranscode,
		)
		if planErr != nil {
			if cand.isPrimary {
				primaryErr = planErr
			}
			rejections = append(rejections, RejectedSource{
				VersionID:    cand.version.ID,
				VersionLabel: cand.version.Label,
				AssetID:      cand.asset.ID,
				Reason:       "plan_incompatible",
				Err:          planErr,
			})
			continue
		}
		feasible = append(feasible, feasibleCandidate{
			cand:       cand,
			planned:    planned,
			catalogIdx: idx,
		})
	}

	if len(feasible) == 0 {
		if primaryErr != nil {
			return nil, primaryErr
		}
		if len(rejections) > 0 && rejections[0].Err != nil {
			return nil, rejections[0].Err
		}
		return nil, ErrUnplayableProfile
	}

	best := feasible[0]
	for _, fc := range feasible[1:] {
		if betterFeasiblePlan(fc.planned.plan, fc.planned.desc, fc.cand.isPrimary, fc.catalogIdx,
			best.planned.plan, best.planned.desc, best.cand.isPrimary, best.catalogIdx) {
			best = fc
		}
	}
	src, err := f.mintPlannedSource(
		req.Protocol, req.Principal, req.PlaybackID, req.IntentRevision, detail, best.cand.version.Label,
		best.planned, best.cand.segStartMS, best.cand.segEndMS, best.cand.hasSubWindow,
		allowTranscode, req.AllowedPrefixFn, now,
	)
	if err != nil {
		return nil, err
	}
	src.Rejections = rejections
	return &src, nil
}

// PlanAllSources executes concurrency admission, catalog hydration, and plans
// + mints tickets for all feasible matching versions/assets of an item.
// Candidate-local planning incompatibility skips only that candidate instead of
// aborting other playable sources; non-local system errors abort immediately.
func (f *SessionFacade) PlanAllSources(ctx context.Context, req AllSourcesRequest) (*PlannedItem, error) {
	if f == nil || f.catalog == nil || (!req.ProbeOnly && f.tickets == nil) {
		return nil, ErrServiceUnavailable
	}
	now := f.now().UTC()
	if !req.SkipConcurrencyCheck {
		if err := f.CheckPlaybackConcurrency(req.Principal, req.PlaybackID, now); err != nil {
			return nil, err
		}
	}

	detail, err := f.catalog.PlaybackSources(ctx, req.Access, req.ItemID)
	if err != nil {
		return nil, err
	}
	if !req.ProbeOnly {
		detail = f.probePendingForPlayback(ctx, req.Access, req.ItemID, detail, f.catalog.PlaybackSources, 0, req.RequestedAssetID)
	}

	allowTranscode := clampAllowTranscode(req.Principal.User.AllowTranscode, req.AllowTranscode)

	sources := make([]PlannedSource, 0, len(detail.Versions))
	var rejections []RejectedSource
	for _, version := range detail.Versions {
		for _, asset := range version.Assets {
			if !isPlayableAsset(asset) {
				continue
			}
			if req.RequestedAssetID > 0 && asset.ID != req.RequestedAssetID {
				continue
			}
			segStartMS, segEndMS, hasSubWindow := ResolveVersionAssetWindow(version, asset)
			planned, planErr := f.planCandidate(
				req.Principal, asset,
				segStartMS, segEndMS, hasSubWindow,
				req.Client, req.PreferredAudioIdx, req.PreferredSubIdx,
				req.PreferredAudioLang, req.PreferredSubLang, req.PreferredSubDisabled,
				req.RequireSubtitle, allowTranscode, false,
			)
			if planErr != nil {
				if isCandidateLocalPlanError(planErr) {
					rejections = append(rejections, RejectedSource{
						VersionID:    version.ID,
						VersionLabel: version.Label,
						AssetID:      asset.ID,
						Reason:       "plan_incompatible",
						Err:          planErr,
					})
					continue
				}
				return nil, planErr
			}
			if req.ProbeOnly {
				sources = append(sources, PlannedSource{
					Detail:       detail,
					VersionLabel: version.Label,
					Asset:        planned.effectiveAsset,
					Descriptor:   planned.desc,
					Plan:         planned.plan,
					SegStartMS:   segStartMS,
					SegEndMS:     segEndMS,
					HasSubWindow: hasSubWindow,
				})
				continue
			}
			src, mintErr := f.mintPlannedSource(
				req.Protocol, req.Principal, req.PlaybackID, 0, detail, version.Label,
				planned, segStartMS, segEndMS, hasSubWindow,
				allowTranscode, req.AllowedPrefixFn, now,
			)
			if mintErr != nil {
				return nil, mintErr
			}
			sources = append(sources, src)
		}
	}

	if len(sources) == 0 && len(rejections) > 0 {
		return nil, rejections[0].Err
	}

	return &PlannedItem{
		Detail:     detail,
		Sources:    sources,
		Rejections: rejections,
	}, nil
}

func isCandidateLocalPlanError(err error) bool {
	return errors.Is(err, ErrTranscodeDisallowed) || errors.Is(err, ErrUnplayableProfile)
}

// AdmitPlayback performs atomic durable playback admission via playstate and,
// when an idempotent CreateOpID resolves to an already-admitted PlaybackID,
// verifies principal/asset ownership and re-mints the decision-bound ticket.
func (f *SessionFacade) AdmitPlayback(ctx context.Context, req AdmitPlaybackRequest) (AdmitPlaybackResult, error) {
	intentRev := max(int64(1), req.IntentRevision)
	if f == nil || f.playstate == nil {
		if req.Principal.User.MaxActiveSessions > 0 || req.Renegotiate {
			return AdmitPlaybackResult{}, playstate.ErrAdmissionUnavailable
		}
		return AdmitPlaybackResult{
			Admission: playstate.AdmitPlaybackResult{
				PlaybackID:     req.PlaybackID,
				IntentRevision: intentRev,
				PlanRevision:   1,
			},
		}, nil
	}
	admission, err := f.playstate.AdmitPlayback(ctx, playstate.AdmitPlaybackRequest{
		PlaybackID:        req.PlaybackID,
		Renegotiate:       req.Renegotiate,
		CreateOpID:        req.CreateOpID,
		AuthSessionID:     req.Principal.SessionID,
		UserID:            req.Principal.User.ID,
		ItemID:            req.ItemID,
		AssetID:           req.AssetID,
		LogicalDurationMS: req.LogicalDurationMS,
		Tier:              req.Tier,
		PositionMS:        req.PositionMS,
		IntentRevision:    intentRev,
		MaxActiveSessions: req.Principal.User.MaxActiveSessions,
		StrictAdmission:   req.Principal.User.MaxActiveSessions > 0,
		Now:               f.now().UTC(),
	})
	if err != nil {
		return AdmitPlaybackResult{}, err
	}
	out := AdmitPlaybackResult{Admission: admission}
	if admission.PlaybackID != req.PlaybackID && req.Claims != nil {
		if admission.AssetID != req.AssetID || admission.AuthSessionID != req.Principal.SessionID {
			return AdmitPlaybackResult{}, playstate.ErrPlaybackMismatch
		}
		if f.tickets == nil {
			return AdmitPlaybackResult{}, ErrServiceUnavailable
		}
		claims := *req.Claims
		claims.PlaybackID = admission.PlaybackID
		tok, _, mintErr := f.tickets.MintAssetTicket(claims, f.ticketTTL)
		if mintErr != nil {
			return AdmitPlaybackResult{}, fmt.Errorf("%w: %v", ErrTicketSignFailed, mintErr)
		}
		out.RemintedTicket = tok
	}
	return out, nil
}

// StopPlayback synchronously commits a terminal playback stop and releases any
// associated compute/transcode session resources unless the stop was deduplicated.
// When releaseFallbackSessionID > 0 and differs from req.PlaybackID, that session
// is also released (used by legacy Emby clients that omit PlaySessionId).
func (f *SessionFacade) StopPlayback(
	ctx context.Context,
	req playstate.StopPlaybackRequest,
	releaseFallbackSessionID int64,
) (playstate.StopPlaybackResult, error) {
	if f == nil || f.playstate == nil {
		return playstate.StopPlaybackResult{}, ErrServiceUnavailable
	}
	if req.Now.IsZero() {
		req.Now = f.now().UTC()
	}
	result, err := f.playstate.StopPlayback(ctx, req)
	if err != nil {
		return playstate.StopPlaybackResult{}, err
	}
	if !result.Deduplicated {
		if f.releaseSessionIntent != nil && result.Receipt.IntentRevision > 0 {
			f.releaseSessionIntent(req.PlaybackID, result.Receipt.IntentRevision)
		} else if f.releaseSession != nil {
			f.releaseSession(req.PlaybackID)
		}
	}
	if f.releaseSession != nil && releaseFallbackSessionID > 0 && releaseFallbackSessionID != req.PlaybackID {
		f.releaseSession(releaseFallbackSessionID)
	}
	return result, nil
}

// ReleasePlaybackSession releases active transcode/compute resources bound to sessionID.
func (f *SessionFacade) ReleasePlaybackSession(sessionID int64) {
	if f != nil && f.releaseSession != nil && sessionID > 0 {
		f.releaseSession(sessionID)
	}
}

// ReleaseLogin detaches all consumers of a revoked login, not sibling devices.
func (f *SessionFacade) ReleaseLogin(ctx context.Context, userID, authSessionID int64) {
	if f == nil || authSessionID <= 0 {
		return
	}
	if f.playstate != nil {
		if f.releaseSession != nil {
			now := f.now().UTC()
			var streams []playstate.ActiveStream
			if userID > 0 {
				streams = f.playstate.ActiveStreamsForUser(userID, now)
			} else {
				streams = f.playstate.ActiveStreams(now)
			}
			for _, st := range streams {
				if st.SessionID == authSessionID && st.PlaybackID > 0 {
					f.releaseSession(st.PlaybackID)
				}
			}
		}
		if userID > 0 {
			f.playstate.ClearActiveStreamsForUserSession(ctx, userID, authSessionID)
		} else {
			f.playstate.ClearActiveStreamsByAuthSession(ctx, authSessionID)
		}
	}
	if f.releaseSession != nil {
		f.releaseSession(authSessionID)
	}
}

// ReleaseUser detaches all active playback streams and compute sessions belonging
// to userID across every login/device (used when disabling a user or resetting a password).
func (f *SessionFacade) ReleaseUser(ctx context.Context, userID int64) {
	if f == nil || userID <= 0 || f.playstate == nil {
		return
	}
	streams := f.playstate.ActiveStreamsForUser(userID, f.now().UTC())
	if len(streams) == 0 {
		return
	}
	seenAuth := make(map[int64]struct{}, len(streams))
	seenReleased := make(map[int64]struct{}, len(streams)*2)
	for _, st := range streams {
		if st.PlaybackID > 0 {
			if f.releaseSession != nil {
				if _, dup := seenReleased[st.PlaybackID]; !dup {
					seenReleased[st.PlaybackID] = struct{}{}
					f.releaseSession(st.PlaybackID)
				}
			}
			f.playstate.ReleasePlayback(ctx, st.PlaybackID)
		}
		if st.SessionID > 0 {
			if _, dup := seenAuth[st.SessionID]; !dup {
				seenAuth[st.SessionID] = struct{}{}
				if f.releaseSession != nil {
					if _, rdup := seenReleased[st.SessionID]; !rdup {
						seenReleased[st.SessionID] = struct{}{}
						f.releaseSession(st.SessionID)
					}
				}
			}
		}
	}
}

type plannedCandidate struct {
	shadowAssetID  int64
	shadowTier     DeliveryTier
	effectiveAsset catalog.MediaAsset
	desc           AssetDescriptor
	plan           MediaPlan
	planDur        time.Duration
}

func (f *SessionFacade) planCandidate(
	principal identity.Principal,
	asset catalog.MediaAsset,
	segStartMS, segEndMS int64,
	hasSubWindow bool,
	clientCap ClientCapability,
	preferredAudioIdx *int,
	preferredSubIdx *int,
	preferredAudioLang string,
	preferredSubLang string,
	preferredSubDisabled bool,
	requireSubtitle bool,
	allowTranscode bool,
	forceTranscode bool,
) (plannedCandidate, error) {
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
	input := PlanRequest{
		Asset:                desc,
		Client:               assetCap,
		PreferredAudioIdx:    preferredAudioIdx,
		PreferredSubIdx:      preferredSubIdx,
		PreferredAudioLang:   preferredAudioLang,
		PreferredSubLang:     preferredSubLang,
		PreferredSubDisabled: preferredSubDisabled,
		RequireSubtitle:      requireSubtitle,
		UserMaxBitrateBPS:    principal.User.MaxBitrateBPS,
		AllowTranscode:       allowTranscode,
		ForceTranscode:       forceTranscode,
		HasSubWindow:         hasSubWindow,
		ServerVideoCodecs:    f.effectiveVideoCodecs(),
		GridDurationMS:       f.effectiveGridMS(),
	}
	plan, err := Plan(input)
	shadowTier := DeliveryTier("")
	// Prefer independent requests only if the alternative is a pure remux.
	// A buffering preference must never turn direct playback into a transcode.
	preferRemux := clientCap.PreferParallelBuffering && desc.Video != nil && !clientCap.SupportsDirectRanges
	if err == nil && preferRemux && plan.Tier == TierDirectPlay && slices.Contains(clientCap.Containers, "cmaf") {
		input.Client.PreferCMAFHLS = true
		if remux, e := Plan(input); e == nil && remux.Tier == TierCMAFRemux {
			shadowTier = plan.Tier
			plan = remux
		}
	}
	planDur := time.Since(planStart)
	if err != nil {
		if !allowTranscode {
			return plannedCandidate{}, fmt.Errorf("%w: %w", ErrTranscodeDisallowed, err)
		}
		return plannedCandidate{}, fmt.Errorf("%w: %w", ErrUnplayableProfile, err)
	}

	return plannedCandidate{
		shadowTier:     shadowTier,
		effectiveAsset: effectiveAsset,
		desc:           desc,
		plan:           plan,
		planDur:        planDur,
	}, nil
}

func (f *SessionFacade) mintPlannedSource(
	protocol string,
	principal identity.Principal,
	playbackID, intentRevision int64,
	detail *catalog.ItemDetail,
	versionLabel string,
	planned plannedCandidate,
	segStartMS, segEndMS int64,
	hasSubWindow bool,
	allowTranscode bool,
	allowedPrefixFn func(itemID, assetID int64, plan MediaPlan) string,
	now time.Time,
) (PlannedSource, error) {
	if f.diagnostics != nil {
		trace := TraceFromPlan(protocol, principal.User.ID, principal.SessionID, detail.ID, planned.desc, planned.plan, planned.planDur, now)
		trace.PlaybackID = playbackID
		trace.IntentRevision = intentRevision
		trace.ShadowAssetID = planned.shadowAssetID
		trace.ShadowTier = planned.shadowTier
		f.diagnostics.Record(trace)
	}

	allowedPrefix := ""
	if allowedPrefixFn != nil {
		allowedPrefix = allowedPrefixFn(detail.ID, planned.effectiveAsset.ID, planned.plan)
	}
	claims := BuildTicketClaims(principal, planned.effectiveAsset.ID, planned.effectiveAsset.MediaRevision, planned.plan, allowTranscode, allowedPrefix)
	populateAssetRouteClaims(&claims, detail.LibraryID, planned.effectiveAsset)
	if playbackID > 0 {
		claims.PlaybackID = playbackID
		claims.IntentRevision = intentRevision
	}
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
		Asset:        planned.effectiveAsset,
		Descriptor:   planned.desc,
		Plan:         planned.plan,
		Claims:       claims,
		Ticket:       tok,
		ExpiresAtMS:  now.Add(f.ticketTTL).UnixMilli(),
		SegStartMS:   segStartMS,
		SegEndMS:     segEndMS,
		HasSubWindow: hasSubWindow,
	}, nil
}

func (f *SessionFacade) planAndMintSource(
	protocol string,
	principal identity.Principal,
	playbackID, intentRevision int64,
	detail *catalog.ItemDetail,
	versionLabel string,
	asset catalog.MediaAsset,
	segStartMS, segEndMS int64,
	hasSubWindow bool,
	clientCap ClientCapability,
	preferredAudioIdx *int,
	preferredSubIdx *int,
	preferredAudioLang string,
	preferredSubLang string,
	preferredSubDisabled bool,
	requireSubtitle bool,
	allowTranscode bool,
	forceTranscode bool,
	allowedPrefixFn func(itemID, assetID int64, plan MediaPlan) string,
	now time.Time,
) (PlannedSource, error) {
	planned, err := f.planCandidate(
		principal, asset, segStartMS, segEndMS, hasSubWindow,
		clientCap, preferredAudioIdx, preferredSubIdx,
		preferredAudioLang, preferredSubLang, preferredSubDisabled,
		requireSubtitle, allowTranscode, forceTranscode,
	)
	if err != nil {
		return PlannedSource{}, err
	}
	return f.mintPlannedSource(
		protocol, principal, playbackID, intentRevision, detail, versionLabel,
		planned, segStartMS, segEndMS, hasSubWindow,
		allowTranscode, allowedPrefixFn, now,
	)
}

type sourceCandidate struct {
	version      catalog.MediaVersion
	asset        catalog.MediaAsset
	segStartMS   int64
	segEndMS     int64
	hasSubWindow bool
	isPrimary    bool
}

func selectPrimaryCandidate(detail *catalog.ItemDetail) (sourceCandidate, bool) {
	if detail == nil || len(detail.Versions) == 0 {
		return sourceCandidate{}, false
	}
	for _, v := range detail.Versions {
		if !v.IsDefault {
			continue
		}
		for _, a := range v.Assets {
			if isPlayableAsset(a) {
				s, e, sub := ResolveVersionAssetWindow(v, a)
				return sourceCandidate{
					version:      v,
					asset:        a,
					segStartMS:   s,
					segEndMS:     e,
					hasSubWindow: sub,
					isPrimary:    true,
				}, true
			}
		}
	}
	for _, v := range detail.Versions {
		for _, a := range v.Assets {
			if isPlayableAsset(a) {
				s, e, sub := ResolveVersionAssetWindow(v, a)
				return sourceCandidate{
					version:      v,
					asset:        a,
					segStartMS:   s,
					segEndMS:     e,
					hasSubWindow: sub,
					isPrimary:    true,
				}, true
			}
		}
	}
	return sourceCandidate{}, false
}

func collectAutoCandidates(detail *catalog.ItemDetail, primary sourceCandidate) []sourceCandidate {
	out := make([]sourceCandidate, 0, len(detail.Versions)+1)
	out = append(out, primary)
	for _, v := range detail.Versions {
		for _, a := range v.Assets {
			if !isPlayableAsset(a) {
				continue
			}
			if a.ID == primary.asset.ID && v.ID == primary.version.ID {
				continue
			}
			s, e, sub := ResolveVersionAssetWindow(v, a)
			out = append(out, sourceCandidate{
				version:      v,
				asset:        a,
				segStartMS:   s,
				segEndMS:     e,
				hasSubWindow: sub,
				isPrimary:    false,
			})
		}
	}
	return out
}

func resolveEquivalentCandidate(
	primary, alt sourceCandidate,
	client ClientCapability,
	preferredAudioIdx, preferredSubIdx *int,
	preferredAudioLang, preferredSubLang string,
	preferredSubDisabled bool,
) (mappedAudioIdx *int, mappedSubIdx *int, rejectReason string, ok bool) {
	// 1. Both candidates must be probed (never assume unprobed alternatives equivalent).
	if strings.EqualFold(primary.asset.ProbeSource, "pending") || strings.EqualFold(alt.asset.ProbeSource, "pending") {
		return nil, nil, "probe_pending", false
	}

	// 2. Single-part & logical window structure must match.
	if len(primary.version.Segments) > 1 || len(alt.version.Segments) > 1 {
		return nil, nil, "multi_part_not_equivalent", false
	}
	if primary.hasSubWindow != alt.hasSubWindow {
		return nil, nil, "window_mismatch", false
	}

	// Explicit edition groups are item-local. One-sided grouping must never
	// silently mix a reviewed edition with a guessed one. All subsequent
	// duration, track and policy checks still apply.
	if primary.version.Key != alt.version.Key || (primary.version.Key == "" &&
		editionSignature(primary.version.Label) != editionSignature(alt.version.Label)) {
		return nil, nil, "edition_mismatch", false
	}

	// 4. Effective logical duration must match within a tight container/padding tolerance.
	pDur := effectiveCandidateDurationMS(primary)
	aDur := effectiveCandidateDurationMS(alt)
	if pDur <= 0 || aDur <= 0 {
		return nil, nil, "duration_unknown", false
	}
	if pDur > 0 && aDur > 0 {
		diff := pDur - aDur
		if diff < 0 {
			diff = -diff
		}
		minDur := min(pDur, aDur)
		tol := min(int64(5000), max(int64(1000), minDur/20))
		if diff > tol {
			return nil, nil, "duration_mismatch", false
		}
	}

	primaryDesc := BuildAssetDescriptor(primary.asset)
	altDesc := BuildAssetDescriptor(alt.asset)

	// 5. Semantic audio track preservation (resolve by language + commentary role,
	// never by raw stream index across files).
	if preferredAudioIdx != nil {
		want := findAudioByIndex(primaryDesc.AudioStreams, *preferredAudioIdx)
		if want == nil {
			return nil, nil, "preferred_audio_not_found", false
		}
		matched, found := matchSemanticAudio(altDesc.AudioStreams, *want, client)
		if !found {
			return nil, nil, "preferred_audio_missing", false
		}
		idx := matched.Index
		mappedAudioIdx = &idx
	} else if primaryAudio := pickAudioWithLang(primaryDesc.AudioStreams, nil, preferredAudioLang); primaryAudio != nil {
		matched, found := matchSemanticAudio(altDesc.AudioStreams, *primaryAudio, client)
		if !found {
			return nil, nil, "default_audio_role_mismatch", false
		}
		// Only pin the mapped index when primary had a distinct language/role so
		// multi-track alternatives still preserve the user's intended language.
		if normalizeLanguage(primaryAudio.Language) != "" || isCommentaryTitle(primaryAudio.Title) {
			idx := matched.Index
			mappedAudioIdx = &idx
		}
	}

	// 6. Semantic subtitle / forced subtitle preservation.
	if preferredSubIdx != nil && *preferredSubIdx >= 0 {
		wantSub := findSubtitleByIndex(primaryDesc.Subtitles, *preferredSubIdx)
		if wantSub == nil {
			return nil, nil, "preferred_subtitle_not_found", false
		}
		matchedSub, found := matchSemanticSubtitle(altDesc.Subtitles, *wantSub, client)
		if !found {
			return nil, nil, "preferred_subtitle_missing", false
		}
		idx := matchedSub.Index
		mappedSubIdx = &idx
	} else if wantSub := pickSubtitleWithLang(primaryDesc.Subtitles, preferredSubIdx, preferredSubLang, preferredSubDisabled); wantSub != nil {
		matchedSub, found := matchSemanticSubtitle(altDesc.Subtitles, *wantSub, client)
		if !found {
			return nil, nil, "preferred_subtitle_missing", false
		}
		idx := matchedSub.Index
		mappedSubIdx = &idx
	} else {
		// If primary carries any forced subtitle, require a semantically matching forced
		// subtitle on the alternative so forced alien/foreign-dialogue tracks are not lost.
		for _, ps := range primaryDesc.Subtitles {
			if !ps.IsForced {
				continue
			}
			if _, found := matchSemanticSubtitle(altDesc.Subtitles, ps, client); !found {
				return nil, nil, "forced_subtitle_missing", false
			}
		}
	}

	return mappedAudioIdx, mappedSubIdx, "", true
}

func effectiveCandidateDurationMS(c sourceCandidate) int64 {
	if c.hasSubWindow && c.segEndMS > c.segStartMS {
		return c.segEndMS - c.segStartMS
	}
	return c.asset.DurationMS
}

// editionSignature strips ONLY a strict allowlist of pure technical quality,
// resolution, source-format, codec, dynamic-range, and container tags from a
// MediaVersion label. Every non-technical or unrecognized word is preserved so
// different cuts/editions ("Director's Cut", "Extended", "Theatrical", "IMAX",
// "Commentary", "Unrated", "3D", etc.) never produce the same signature.
func editionSignature(label string) string {
	s := strings.ToLower(strings.TrimSpace(label))
	if s == "" || s == "default" {
		return ""
	}
	// Normalize common hyphenated/dotted technical compound tokens before splitting.
	replacer := strings.NewReplacer(
		"web-dl", " webdl ",
		"web.dl", " webdl ",
		"blu-ray", " bluray ",
		"blu.ray", " bluray ",
		"h.264", " h264 ",
		"h.265", " h265 ",
		"x.264", " x264 ",
		"x.265", " x265 ",
		"dts-hd", " dtshd ",
		"dts.hd", " dtshd ",
		"dts-x", " dtsx ",
		"hdr10+", " hdr10plus ",
		"10-bit", " 10bit ",
		"8-bit", " 8bit ",
		"12-bit", " 12bit ",
		"5.1", " 5ch ",
		"7.1", " 7ch ",
		"2.0", " 2ch ",
		"ac-3", " ac3 ",
		"e-ac-3", " eac3 ",
		"ec-3", " eac3 ",
		"dd+", " eac3 ",
		"ddp", " eac3 ",
	)
	s = replacer.Replace(s)

	tokens := strings.FieldsFunc(s, func(r rune) bool {
		return !((r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'))
	})
	kept := make([]string, 0, len(tokens))
	for _, tok := range tokens {
		if isPureTechnicalVersionToken(tok) {
			continue
		}
		kept = append(kept, tok)
	}
	return strings.Join(kept, " ")
}

func isPureTechnicalVersionToken(tok string) bool {
	switch tok {
	case "", "default",
		"4k", "8k", "uhd", "fhd", "hd", "sd",
		"2160p", "1440p", "1080p", "1080i", "720p", "576p", "480p", "360p",
		"remux", "bluray", "bdrip", "brrip", "webdl", "webrip", "web", "hdtv", "dvdrip",
		"hdr", "hdr10", "hdr10plus", "dv", "dovi", "dolby", "vision", "sdr", "hlg",
		"hevc", "h265", "x265", "h264", "avc", "x264", "av1", "vp9", "mpeg2",
		"10bit", "8bit", "12bit",
		"mp4", "mkv", "webm", "mov", "m4v", "ts",
		"aac", "ac3", "eac3", "dts", "dtshd", "dtsx", "ma", "truehd", "atmos", "flac", "opus", "pcm", "lpcm",
		"2ch", "5ch", "6ch", "7ch", "8ch", "stereo", "surround", "ddp51", "dd51":
		return true
	}
	// Bitrate tags such as "20m", "8m", "4mbps", "1500k", "1500kbps".
	if isBitrateTag(tok) {
		return true
	}
	return false
}

func isBitrateTag(tok string) bool {
	var suffix string
	for _, s := range []string{"mbps", "kbps", "m", "k"} {
		if strings.HasSuffix(tok, s) {
			suffix = s
			break
		}
	}
	if suffix == "" {
		return false
	}
	num := strings.TrimSuffix(tok, suffix)
	if len(num) == 0 {
		return false
	}
	for i := 0; i < len(num); i++ {
		if num[i] < '0' || num[i] > '9' {
			return false
		}
	}
	return true
}

func normalizeLanguage(lang string) string {
	s := strings.ToLower(strings.TrimSpace(lang))
	if s == "" || s == "und" || s == "unknown" || s == "zxx" || s == "mul" || s == "off" || s == "none" {
		return ""
	}
	if head, _, ok := strings.Cut(s, "-"); ok {
		s = head
	}
	if head, _, ok := strings.Cut(s, "_"); ok {
		s = head
	}
	switch s {
	case "en", "eng", "english":
		return "eng"
	case "ja", "jp", "jpn", "japanese":
		return "jpn"
	case "zh", "zho", "chi", "cmn", "yue", "chs", "cht", "chinese":
		return "zho"
	case "fr", "fra", "fre", "french":
		return "fra"
	case "de", "deu", "ger", "german":
		return "deu"
	case "es", "spa", "spanish":
		return "spa"
	case "ko", "kr", "kor", "korean":
		return "kor"
	case "it", "ita", "italian":
		return "ita"
	case "pt", "por", "portuguese":
		return "por"
	case "ru", "rus", "russian":
		return "rus"
	default:
		return s
	}
}

func isCommentaryTitle(title string) bool {
	t := strings.ToLower(strings.TrimSpace(title))
	if t == "" {
		return false
	}
	return strings.Contains(t, "commentary") ||
		strings.Contains(t, "audio description") ||
		strings.Contains(t, "descriptive") ||
		strings.Contains(t, "(ad)")
}

func isSDHTitle(title string) bool {
	t := strings.ToLower(strings.TrimSpace(title))
	if t == "" {
		return false
	}
	return strings.Contains(t, "sdh") ||
		strings.Contains(t, "hearing impaired") ||
		strings.Contains(t, "closed caption")
}

func findAudioByIndex(streams []AudioStream, idx int) *AudioStream {
	for i := range streams {
		if streams[i].Index == idx {
			return &streams[i]
		}
	}
	return nil
}

func findSubtitleByIndex(streams []SubtitleStream, idx int) *SubtitleStream {
	for i := range streams {
		if streams[i].Index == idx {
			return &streams[i]
		}
	}
	return nil
}

func matchSemanticAudio(streams []AudioStream, want AudioStream, client ClientCapability) (AudioStream, bool) {
	wantLang := normalizeLanguage(want.Language)
	wantComm := isCommentaryTitle(want.Title)

	var (
		best      AudioStream
		bestScore int
		found     bool
	)
	for _, st := range streams {
		if isCommentaryTitle(st.Title) != wantComm {
			continue
		}
		stLang := normalizeLanguage(st.Language)
		if wantLang != "" && stLang != wantLang {
			continue
		}
		score := 0
		if isDirectAudioCompatible(&st, client) || isOutputAudioCompatible(&st, client) {
			score += 4
		}
		if st.IsDefault {
			score += 2
		}
		if wantLang == "" && stLang == "" {
			score += 1
		}
		if !found || score > bestScore {
			best = st
			bestScore = score
			found = true
		}
	}
	return best, found
}

func matchSemanticSubtitle(streams []SubtitleStream, want SubtitleStream, client ClientCapability) (SubtitleStream, bool) {
	wantLang := normalizeLanguage(want.Language)
	wantComm := isCommentaryTitle(want.Title)
	wantSDH := isSDHTitle(want.Title)

	var (
		best      SubtitleStream
		bestScore int
		found     bool
	)
	for _, st := range streams {
		if st.IsForced != want.IsForced {
			continue
		}
		if isCommentaryTitle(st.Title) != wantComm {
			continue
		}
		if isSDHTitle(st.Title) != wantSDH {
			continue
		}
		stLang := normalizeLanguage(st.Language)
		if wantLang != "" && stLang != wantLang {
			continue
		}
		score := 0
		if negotiateSubtitle(st, client) != SubtitleBurnIn {
			score += 4
		}
		if st.IsDefault {
			score += 2
		}
		if normalize(st.Codec) == normalize(want.Codec) {
			score += 1
		}
		if !found || score > bestScore {
			best = st
			bestScore = score
			found = true
		}
	}
	return best, found
}

func planWorkRank(p MediaPlan) int {
	switch p.Tier {
	case TierDirectPlay:
		return 0
	case TierCMAFRemux:
		if p.ClientWasmAudio {
			return 2
		}
		return 1
	case TierDemuxedHybrid:
		return 3
	default: // TierWindowTranscode
		if p.AudioAction == TrackActionCopy {
			return 4
		}
		return 5
	}
}

func descriptorPixels(d AssetDescriptor) int64 {
	if d.Video == nil {
		return 0
	}
	return int64(d.Video.Width) * int64(d.Video.Height)
}

func betterFeasiblePlan(
	aPlan MediaPlan, aDesc AssetDescriptor, aPrimary bool, aIdx int,
	bPlan MediaPlan, bDesc AssetDescriptor, bPrimary bool, bIdx int,
) bool {
	aRank := planWorkRank(aPlan)
	bRank := planWorkRank(bPlan)
	if aRank != bRank {
		return aRank < bRank
	}
	if aPrimary != bPrimary {
		return aPrimary
	}
	aPx := descriptorPixels(aDesc)
	bPx := descriptorPixels(bDesc)
	if aPx != bPx {
		return aPx > bPx
	}
	return aIdx < bIdx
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
					Index:        int(st.StreamIndex),
					Codec:        st.Codec,
					Profile:      st.Profile,
					BitDepth:     int(st.BitDepth),
					Chroma:       st.Chroma,
					Width:        int(st.Width),
					Height:       int(st.Height),
					HDR:          st.DVProfile > 0 || isHDRColorTransfer(st.ColorTransfer),
					DolbyVision:  st.DVProfile > 0,
					DVProfile:    int(st.DVProfile),
					DVBLCompatID: int(st.DVBLCompatID),
					Interlaced:   st.IsInterlaced,
					BitrateBPS:   asset.BitrateBPS,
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
	effectiveAllowTranscode := principal.User.AllowTranscode && allowTranscode
	claims := ticket.Claims{
		UserID:         principal.User.ID,
		SessionID:      principal.SessionID,
		GridMS:         plan.GridDurationMS,
		FixedAudioGrid: plan.Tier == TierWindowTranscode,
		AssetID:        assetID,
		MediaRevision:  mediaRev,
		PolicyVersion:  principal.User.PolicyVersion,
		AuthGen:        principal.User.AuthGen,
		AllowedPrefix:  allowedPrefix,
		AllowDirect:    plan.Tier == TierDirectPlay || principal.User.AllowDownload,
		AllowTranscode: effectiveAllowTranscode && plan.Tier != TierDirectPlay,
		AllowDownload:  principal.User.AllowDownload,
	}
	switch plan.Tier {
	case TierWindowTranscode:
		claims.AudioProfile = plan.AudioProfileHash
		if plan.NoAudioCopy || plan.ForceTranscode || plan.HasSubWindow {
			claims.AudioMode = ticket.AudioModeEncodeAll
		} else if plan.AudioAction == TrackActionCopy || plan.AudioAction == TrackActionTranscode {
			claims.AudioMode = string(plan.AudioAction)
		}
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

// BuildDownloadClaims constructs stateless route-bound capability claims for
// signed original-file downloads so protocol edges do not duplicate route/ETag assembly.
func BuildDownloadClaims(principal identity.Principal, detailLibraryID int64, asset catalog.MediaAsset) ticket.Claims {
	claims := ticket.Claims{
		UserID:        principal.User.ID,
		SessionID:     principal.SessionID,
		AssetID:       asset.ID,
		MediaRevision: asset.MediaRevision,
		PolicyVersion: principal.User.PolicyVersion,
		AuthGen:       principal.User.AuthGen,
		AllowDirect:   true,
		AllowDownload: true,
	}
	populateAssetRouteClaims(&claims, detailLibraryID, asset)
	return claims
}

func populateAssetRouteClaims(claims *ticket.Claims, detailLibraryID int64, asset catalog.MediaAsset) {
	libID := asset.LibraryID
	if libID <= 0 {
		libID = detailLibraryID
	}
	claims.LibraryID = libID
	claims.RelPath = asset.RelPath
	claims.FileSize = asset.FileSize
	claims.Container = asset.Container
	if asset.ID > 0 && asset.MediaRevision > 0 && asset.FileSize > 0 {
		claims.ETag = ticket.DirectETag(asset.ID, asset.MediaRevision, asset.FileSize)
	}
}
