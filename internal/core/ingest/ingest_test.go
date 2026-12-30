package ingest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/kernel/probe"
	"github.com/moooyo/goby/internal/platform/pg"
	"github.com/moooyo/goby/internal/platform/storage"
)

// recordingJobQueue is a minimal test double for offline scanner unit tests.
type recordingJobQueue struct {
	mu     sync.Mutex
	nextID int64
	jobs   []jobs.Job
}

func newRecordingJobQueue() *recordingJobQueue {
	return &recordingJobQueue{}
}

func (q *recordingJobQueue) Enqueue(_ context.Context, req jobs.EnqueueRequest) (int64, bool, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for i := range q.jobs {
		if q.jobs[i].State == jobs.StateQueued && q.jobs[i].Kind == req.Kind && q.jobs[i].ResourceKey == req.ResourceKey {
			return q.jobs[i].ID, false, nil
		}
	}
	payload := json.RawMessage(`{}`)
	if req.Payload != nil {
		raw, err := json.Marshal(req.Payload)
		if err != nil {
			return 0, false, err
		}
		payload = raw
	}
	q.nextID++
	now := time.Now().UTC()
	q.jobs = append(q.jobs, jobs.Job{
		ID:          q.nextID,
		Kind:        req.Kind,
		ResourceKey: req.ResourceKey,
		Priority:    req.Priority,
		State:       jobs.StateQueued,
		Payload:     payload,
		MaxAttempts: req.MaxAttempts,
		CreatedAt:   now,
		UpdatedAt:   now,
	})
	return q.nextID, true, nil
}

func (q *recordingJobQueue) EnqueueBatch(ctx context.Context, reqs []jobs.EnqueueRequest) (int, error) {
	inserted := 0
	for _, req := range reqs {
		_, ok, err := q.Enqueue(ctx, req)
		if err != nil {
			return inserted, err
		}
		if ok {
			inserted++
		}
	}
	return inserted, nil
}

func (q *recordingJobQueue) ClaimNext(_ context.Context, workerID string, kinds []string, _ time.Duration) (*jobs.Job, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for i := range q.jobs {
		if q.jobs[i].State == jobs.StateQueued && slices.Contains(kinds, q.jobs[i].Kind) {
			q.jobs[i].State = jobs.StateRunning
			q.jobs[i].LeaseOwner = workerID
			cp := q.jobs[i]
			cp.Payload = append(json.RawMessage(nil), cp.Payload...)
			return &cp, nil
		}
	}
	return nil, nil
}

func (q *recordingJobQueue) Complete(_ context.Context, jobID int64, _ string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	for i := range q.jobs {
		if q.jobs[i].ID == jobID {
			q.jobs[i].State = jobs.StateDone
			return nil
		}
	}
	return nil
}

func (q *recordingJobQueue) ListRecent(_ context.Context, limit int, state jobs.JobState, kind string) ([]jobs.Job, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	var out []jobs.Job
	for i := len(q.jobs) - 1; i >= 0; i-- {
		j := q.jobs[i]
		if (state != "" && j.State != state) || (kind != "" && j.Kind != kind) {
			continue
		}
		out = append(out, j)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (q *recordingJobQueue) CountByState(_ context.Context) (queued, running, failed int64, err error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, j := range q.jobs {
		switch j.State {
		case jobs.StateQueued:
			queued++
		case jobs.StateRunning:
			running++
		case jobs.StateFailed:
			failed++
		}
	}
	return queued, running, failed, nil
}

func (q *recordingJobQueue) ExtendLease(context.Context, int64, string, time.Duration) error { return nil }
func (q *recordingJobQueue) CompleteWithResult(context.Context, int64, string, json.RawMessage) error {
	return nil
}
func (q *recordingJobQueue) Release(context.Context, int64, string) error                       { return nil }
func (q *recordingJobQueue) Fail(context.Context, int64, string, string, time.Duration) error   { return nil }
func (q *recordingJobQueue) ReclaimExpired(context.Context) (int64, error)                      { return 0, nil }

// --- In-memory Repository matching RFC v1.2 relational semantics ---

type memCatalogItem struct {
	ID            int64
	LibraryID     int64
	Kind          string
	CanonicalKey  string
	Title         string
	SortTitle     string
	ReleaseYear   int16
	ExternalIDs   map[string]string
	SidecarDigest string
}

type memOrdering struct {
	ItemID   int64
	Scheme   string
	ParentID int64
	SeriesID int64
	GroupNum int
	ItemNum  int
}

type memVersion struct {
	ID        int64
	ItemID    int64
	Label     string
	IsDefault bool
}

type memAsset struct {
	ID                  int64
	LibraryID           int64
	VersionID           int64
	PartIndex           int
	RelPath             string
	FileSize            int64
	MtimeNS             int64
	ETag                string
	Fingerprint         string
	SourceKey           string
	MediaRevision       int32
	LocalIngestRevision int32
	Status              string
	ProbeSource         string
	DurationMS          int64
	Streams             []probe.StreamFacts
	SidecarSubtitles    []string
	SidecarDigest       string
	LocalIngestHints    AssetLocalIngestHints
}

type memSegKey struct {
	VersionID int64
	PartIndex int
}

type memoryRepo struct {
	mu                 sync.Mutex
	nextID             int64
	itemsByKey         map[string]*memCatalogItem
	itemsByID          map[int64]*memCatalogItem
	orderings          map[int64]memOrdering
	versionsByID       map[int64]*memVersion
	versionsByItem     map[int64][]*memVersion
	assetsByLibPath    map[string]*memAsset
	segments           map[memSegKey]int64 // (versionID, partIndex) -> assetID
	upsertCalls        int
	batchSizes         []int
	loadFullCalls      int
	loadPrefixCalls    int
	loadPageCalls      int
	loadRelocCandCalls int
	loadCursorCalls    int
	saveCursorCalls    int
	maxPageReturned    int
	scanCursors        map[int64]string
}

func newMemoryRepo() *memoryRepo {
	return &memoryRepo{
		itemsByKey:      make(map[string]*memCatalogItem),
		itemsByID:       make(map[int64]*memCatalogItem),
		orderings:       make(map[int64]memOrdering),
		versionsByID:    make(map[int64]*memVersion),
		versionsByItem:  make(map[int64][]*memVersion),
		assetsByLibPath: make(map[string]*memAsset),
		segments:        make(map[memSegKey]int64),
		scanCursors:     make(map[int64]string),
	}
}

func (r *memoryRepo) allocID() int64 {
	r.nextID++
	return r.nextID
}

func (r *memoryRepo) toExistingAssetLocked(a *memAsset) ExistingAsset {
	var itemID int64
	if v := r.versionsByID[a.VersionID]; v != nil {
		itemID = v.ItemID
	}
	return ExistingAsset{
		ItemID:              itemID,
		AssetID:             a.ID,
		VersionID:           a.VersionID,
		PartIndex:           a.PartIndex,
		SourceKey:           a.SourceKey,
		RelPath:             a.RelPath,
		FileSize:            a.FileSize,
		MtimeNS:             a.MtimeNS,
		ETag:                a.ETag,
		MediaRevision:       a.MediaRevision,
		LocalIngestRevision: a.LocalIngestRevision,
		Fingerprint:         a.Fingerprint,
		Status:              a.Status,
		ProbeSource:         a.ProbeSource,
		SidecarDigest:       a.SidecarDigest,
	}
}

func (r *memoryRepo) HasAnyAssets(_ context.Context, libraryID int64) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, a := range r.assetsByLibPath {
		if a.LibraryID == libraryID {
			return true, nil
		}
	}
	return false, nil
}

func (r *memoryRepo) LoadExistingAssets(_ context.Context, libraryID int64) (map[string]ExistingAsset, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.loadFullCalls++
	out := make(map[string]ExistingAsset)
	for _, a := range r.assetsByLibPath {
		if a.LibraryID == libraryID && (a.Status == "active" || (a.Status == "missing" && a.Fingerprint != "")) {
			out[a.RelPath] = r.toExistingAssetLocked(a)
		}
	}
	return out, nil
}

func (r *memoryRepo) LoadExistingAssetsByPrefix(_ context.Context, libraryID int64, prefix string) (map[string]ExistingAsset, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.loadPrefixCalls++
	clean := normalizeRelPath(prefix)
	out := make(map[string]ExistingAsset)
	for _, a := range r.assetsByLibPath {
		if a.LibraryID != libraryID {
			continue
		}
		if !(a.Status == "active" || (a.Status == "missing" && a.Fingerprint != "")) {
			continue
		}
		if matchesRelPathPrefix(a.RelPath, clean) {
			out[a.RelPath] = r.toExistingAssetLocked(a)
		}
	}
	return out, nil
}

func (r *memoryRepo) LoadExistingAssetsPage(_ context.Context, libraryID int64, prefix, afterRelPath string, limit int) (ExistingAssetPage, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.loadPageCalls++
	clean := normalizeRelPath(prefix)
	if clean != "" {
		r.loadPrefixCalls++
	}
	after := normalizeRelPath(afterRelPath)
	if limit <= 0 {
		limit = defaultScanDBPageSize
	}

	var matched []ExistingAsset
	for _, a := range r.assetsByLibPath {
		if a.LibraryID != libraryID {
			continue
		}
		if !(a.Status == "active" || (a.Status == "missing" && a.Fingerprint != "")) {
			continue
		}
		if clean != "" && !matchesRelPathPrefix(a.RelPath, clean) {
			continue
		}
		if after != "" && a.RelPath <= after {
			continue
		}
		matched = append(matched, r.toExistingAssetLocked(a))
	}
	slices.SortFunc(matched, func(a, b ExistingAsset) int {
		return strings.Compare(a.RelPath, b.RelPath)
	})
	if len(matched) > limit {
		pageAssets := matched[:limit]
		if len(pageAssets) > r.maxPageReturned {
			r.maxPageReturned = len(pageAssets)
		}
		return ExistingAssetPage{
			Assets:     pageAssets,
			NextCursor: pageAssets[len(pageAssets)-1].RelPath,
			Done:       false,
		}, nil
	}
	if len(matched) > r.maxPageReturned {
		r.maxPageReturned = len(matched)
	}
	return ExistingAssetPage{
		Assets: matched,
		Done:   true,
	}, nil
}

func (r *memoryRepo) LoadExistingAssetsByPaths(_ context.Context, libraryID int64, relPaths []string) (map[string]ExistingAsset, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[string]ExistingAsset, len(relPaths))
	for _, rp := range relPaths {
		clean := normalizeRelPath(rp)
		if clean == "" {
			continue
		}
		if a := r.assetsByLibPath[fmt.Sprintf("%d:%s", libraryID, clean)]; a != nil {
			out[a.RelPath] = r.toExistingAssetLocked(a)
		}
	}
	return out, nil
}

func (r *memoryRepo) LoadScanCursor(_ context.Context, libraryID int64) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.loadCursorCalls++
	return r.scanCursors[libraryID], nil
}

func (r *memoryRepo) SaveScanCursor(_ context.Context, libraryID int64, cursor string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.saveCursorCalls++
	r.scanCursors[libraryID] = cursor
	return nil
}

func (r *memoryRepo) LoadRelocationCandidates(_ context.Context, libraryID int64, keys []FingerprintSizeKey) ([]ExistingAsset, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.loadRelocCandCalls++
	want := make(map[fpSizeKey]struct{}, len(keys))
	for _, k := range keys {
		want[fpSizeKey{fingerprint: k.Fingerprint, fileSize: k.FileSize}] = struct{}{}
	}
	var out []ExistingAsset
	for _, a := range r.assetsByLibPath {
		if a.LibraryID != libraryID || a.Fingerprint == "" {
			continue
		}
		if a.Status != "active" && a.Status != "missing" {
			continue
		}
		if _, ok := want[fpSizeKey{fingerprint: a.Fingerprint, fileSize: a.FileSize}]; ok {
			out = append(out, r.toExistingAssetLocked(a))
		}
	}
	return out, nil
}

func (r *memoryRepo) LoadActiveAssetsPage(ctx context.Context, libraryID int64, afterRelPath string, limit int) (ActiveAssetPage, error) {
	p, err := r.LoadExistingAssetsPage(ctx, libraryID, "", afterRelPath, limit)
	if err != nil {
		return ActiveAssetPage{}, err
	}
	refs := make([]ActiveAssetRef, 0, len(p.Assets))
	for _, a := range p.Assets {
		if isAssetActive(a.Status) {
			refs = append(refs, ActiveAssetRef{AssetID: a.AssetID, RelPath: a.RelPath})
		}
	}
	return ActiveAssetPage{
		Assets:     refs,
		NextCursor: p.NextCursor,
		Done:       p.Done,
	}, nil
}

func (r *memoryRepo) TouchAssets(_ context.Context, libraryID int64, touches []TouchRequest) ([]UpsertedRecord, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var restored []UpsertedRecord
	for _, t := range touches {
		for _, a := range r.assetsByLibPath {
			if a.LibraryID == libraryID && a.ID == t.AssetID {
				wasActive := isAssetActive(a.Status)
				a.MtimeNS = t.MtimeNS
				a.ETag = t.ETag
				a.Status = "active"
				if !wasActive {
					var itemID int64
					if v := r.versionsByID[a.VersionID]; v != nil {
						itemID = v.ItemID
					}
					restored = append(restored, UpsertedRecord{
						ItemID:        itemID,
						VersionID:     a.VersionID,
						AssetID:       a.ID,
						RelPath:       a.RelPath,
						MediaRevision: a.MediaRevision,
					})
				}
				break
			}
		}
	}
	return restored, nil
}

func (r *memoryRepo) ResolveAssetPrimaryItemIDs(_ context.Context, assetIDs []int64) (map[int64]int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	want := make(map[int64]struct{}, len(assetIDs))
	for _, id := range assetIDs {
		if id > 0 {
			want[id] = struct{}{}
		}
	}
	out := make(map[int64]int64, len(want))
	for _, a := range r.assetsByLibPath {
		if _, ok := want[a.ID]; !ok {
			continue
		}
		if v := r.versionsByID[a.VersionID]; v != nil && v.ItemID > 0 {
			out[a.ID] = v.ItemID
		}
	}
	return out, nil
}

func (r *memoryRepo) FilterAndUpdateContainerSidecarDigests(_ context.Context, libraryID int64, digestsByCanonicalKey map[string]string) (map[string]bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	changed := make(map[string]bool, len(digestsByCanonicalKey))
	for ck, digest := range digestsByCanonicalKey {
		it := r.itemsByKey[dbScopedCanonicalKey(libraryID, ck)]
		if it == nil {
			continue
		}
		if it.SidecarDigest != digest {
			it.SidecarDigest = digest
			changed[ck] = true
		}
	}
	return changed, nil
}

func (r *memoryRepo) UpsertBatchWithQueue(
	ctx context.Context,
	libraryID int64,
	batch IngestBatch,
	queue jobs.Queue,
	buildJobs func(records []UpsertedRecord) []jobs.EnqueueRequest,
) ([]UpsertedRecord, int, error) {
	txEnq, ok := queue.(jobs.TxBatchEnqueuer)
	if !ok {
		return nil, 0, errors.New("queue does not implement TxBatchEnqueuer")
	}
	r.mu.Lock()
	snapshot := make(map[string]*memAsset, len(r.assetsByLibPath))
	for k, v := range r.assetsByLibPath {
		cp := *v
		snapshot[k] = &cp
	}
	itemDigestSnapshot := make(map[string]string, len(r.itemsByKey))
	for k, it := range r.itemsByKey {
		itemDigestSnapshot[k] = it.SidecarDigest
	}
	r.mu.Unlock()

	rollback := func() {
		r.mu.Lock()
		r.assetsByLibPath = snapshot
		for k, d := range itemDigestSnapshot {
			if it := r.itemsByKey[k]; it != nil {
				it.SidecarDigest = d
			}
		}
		r.mu.Unlock()
	}

	recs, err := r.UpsertBatch(ctx, libraryID, batch)
	if err != nil {
		return nil, 0, err
	}
	hook, _ := ctx.Value(containerDigestTxHookKey{}).(*containerDigestTxHook)
	if hook != nil {
		hook.filter = func(digests map[string]string) (map[string]bool, error) {
			return r.FilterAndUpdateContainerSidecarDigests(ctx, libraryID, digests)
		}
	}
	var reqs []jobs.EnqueueRequest
	if buildJobs != nil {
		reqs = buildJobs(recs)
	}
	if hook != nil && hook.err != nil {
		rollback()
		return nil, 0, hook.err
	}
	inserted, err := txEnq.EnqueueBatchTx(ctx, nil, reqs)
	if err != nil {
		rollback()
		return nil, 0, err
	}
	return recs, inserted, nil
}

func (r *memoryRepo) UpdateSidecarDigestsWithQueue(
	ctx context.Context,
	libraryID int64,
	updates []SidecarDigestUpdate,
	queue jobs.Queue,
	reqs []jobs.EnqueueRequest,
) (int, error) {
	txEnq, ok := queue.(jobs.TxBatchEnqueuer)
	if !ok {
		return 0, errors.New("queue does not implement TxBatchEnqueuer")
	}
	inserted, err := txEnq.EnqueueBatchTx(ctx, nil, reqs)
	if err != nil {
		return 0, err
	}
	if err := r.UpdateSidecarDigests(ctx, libraryID, updates); err != nil {
		return 0, err
	}
	return inserted, nil
}

func (r *memoryRepo) upsertItemLocked(libraryID int64, kind, canonicalKey, title, sortTitle string, year int16) int64 {
	scoped := dbScopedCanonicalKey(libraryID, canonicalKey)
	if it, ok := r.itemsByKey[scoped]; ok {
		return it.ID
	}
	id := r.allocID()
	it := &memCatalogItem{
		ID:           id,
		LibraryID:    libraryID,
		Kind:         kind,
		CanonicalKey: canonicalKey,
		Title:        title,
		SortTitle:    sortTitle,
		ReleaseYear:  year,
	}
	r.itemsByKey[scoped] = it
	r.itemsByID[id] = it
	return id
}

func (r *memoryRepo) mergeExternalIDsLocked(itemID int64, raw map[string]string) {
	it := r.itemsByID[itemID]
	if it == nil {
		return
	}
	norm := normalizeExternalIDs(raw)
	if len(norm) == 0 {
		return
	}
	if it.ExternalIDs == nil {
		it.ExternalIDs = make(map[string]string, len(norm))
	}
	for k, v := range norm {
		it.ExternalIDs[k] = v
	}
}

func (r *memoryRepo) ensureVersionLocked(itemID int64, label string) int64 {
	if label == "" {
		label = DefaultVersionLabel
	}
	for _, v := range r.versionsByItem[itemID] {
		if v.Label == label {
			return v.ID
		}
	}
	id := r.allocID()
	v := &memVersion{
		ID:        id,
		ItemID:    itemID,
		Label:     label,
		IsDefault: len(r.versionsByItem[itemID]) == 0,
	}
	r.versionsByID[id] = v
	r.versionsByItem[itemID] = append(r.versionsByItem[itemID], v)
	return id
}

func (r *memoryRepo) existingBindingLocked(libraryID int64, a *memAsset) (existingAssetBinding, bool) {
	if a == nil {
		return existingAssetBinding{}, false
	}
	v := r.versionsByID[a.VersionID]
	var it *memCatalogItem
	if v != nil {
		it = r.itemsByID[v.ItemID]
	}
	segVersions := make(map[int64]struct{})
	for sk, aid := range r.segments {
		if aid == a.ID {
			segVersions[sk.VersionID] = struct{}{}
		}
	}
	b := existingAssetBinding{
		AssetID:             a.ID,
		RelPath:             a.RelPath,
		VersionID:           a.VersionID,
		PartIndex:           a.PartIndex,
		SourceKey:           a.SourceKey,
		SegmentVersionCount: len(segVersions),
	}
	if v != nil {
		b.ItemID = v.ItemID
		b.VersionLabel = v.Label
	}
	if it != nil {
		b.ItemKind = normalizeCatalogKind(it.Kind)
		b.ItemCanonicalKey = it.CanonicalKey
		b.ItemActive = true
		b.ItemExternalIDs = it.ExternalIDs
		if ord, ok := r.orderings[it.ID]; ok {
			b.SeriesID = ord.SeriesID
			if parent := r.itemsByID[ord.ParentID]; parent != nil && parent.Kind == ItemKindSeason {
				b.SeasonID = ord.ParentID
			}
		}
	}
	_ = libraryID
	return b, true
}

func (r *memoryRepo) UpsertBatch(_ context.Context, libraryID int64, batch IngestBatch) ([]UpsertedRecord, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.upsertCalls++
	r.batchSizes = append(r.batchSizes, len(batch.Assets))

	lookupSet := make(map[string]struct{}, len(batch.Assets))
	for _, p := range selectBindingLookupPaths(batch.Assets, batch.LibraryWasEmpty) {
		lookupSet[p] = struct{}{}
	}

	records := make([]UpsertedRecord, 0, len(batch.Assets))
	seenSidecarKey := make(map[string]struct{})
	for _, asset := range batch.Assets {
		mapKey := fmt.Sprintf("%d:%s", libraryID, asset.RelPath)
		existing := r.assetsByLibPath[mapKey]

		var (
			itemID, seriesID, seasonID, versionID int64
			partIdx                               int
			canonicalKey                          string
			sourceKey                             string
			preserved                             bool
		)
		if _, checkBinding := lookupSet[asset.RelPath]; checkBinding && existing != nil {
			if exBinding, ok := r.existingBindingLocked(libraryID, existing); ok {
				scoped := dbScopedCanonicalKey(libraryID, asset.Parsed.CanonicalKey)
				activeItem, hasActive := r.itemsByKey[scoped]
				conflictingActive := hasActive && activeItem != nil && activeItem.ID != exBinding.ItemID
				if shouldPreserveExistingAssetBinding(asset, exBinding, conflictingActive) {
					preserved = true
					itemID = exBinding.ItemID
					seriesID = exBinding.SeriesID
					seasonID = exBinding.SeasonID
					versionID = exBinding.VersionID
					partIdx = max(exBinding.PartIndex, 0)
					canonicalKey = exBinding.ItemCanonicalKey
					sourceKey = exBinding.SourceKey
					if sourceKey == "" {
						sourceKey = asset.Parsed.CanonicalKey
					}
					if len(asset.Parsed.ExternalIDs) > 0 {
						r.mergeExternalIDsLocked(itemID, asset.Parsed.ExternalIDs)
					}
				}
			}
		}

		if !preserved {
			switch asset.Parsed.Kind {
			case ItemKindEpisode:
				seriesID = r.upsertItemLocked(libraryID, ItemKindSeries, asset.Parsed.SeriesCanonicalKey, asset.Parsed.SeriesTitle, asset.Parsed.SeriesSortTitle, asset.Parsed.ReleaseYear)
				seasonID = r.upsertItemLocked(libraryID, ItemKindSeason, asset.Parsed.SeasonCanonicalKey, asset.Parsed.SeasonTitle, fmt.Sprintf("Season %04d", asset.Parsed.SeasonNumber), 0)
				r.orderings[seasonID] = memOrdering{
					ItemID:   seasonID,
					Scheme:   DefaultOrderingScheme,
					ParentID: seriesID,
					SeriesID: seriesID,
					GroupNum: asset.Parsed.SeasonNumber,
					ItemNum:  asset.Parsed.SeasonNumber,
				}
				itemID = r.upsertItemLocked(libraryID, ItemKindEpisode, asset.Parsed.CanonicalKey, asset.Parsed.Title, asset.Parsed.SortTitle, asset.Parsed.ReleaseYear)
				r.orderings[itemID] = memOrdering{
					ItemID:   itemID,
					Scheme:   DefaultOrderingScheme,
					ParentID: seasonID,
					SeriesID: seriesID,
					GroupNum: asset.Parsed.SeasonNumber,
					ItemNum:  asset.Parsed.EpisodeNumber,
				}
				if len(asset.Parsed.ExternalIDs) > 0 {
					targetID := seriesID
					if targetID <= 0 {
						targetID = itemID
					}
					r.mergeExternalIDsLocked(targetID, asset.Parsed.ExternalIDs)
				}
			default:
				itemID = r.upsertItemLocked(libraryID, asset.Parsed.Kind, asset.Parsed.CanonicalKey, asset.Parsed.Title, asset.Parsed.SortTitle, asset.Parsed.ReleaseYear)
				if len(asset.Parsed.ExternalIDs) > 0 {
					r.mergeExternalIDsLocked(itemID, asset.Parsed.ExternalIDs)
				}
			}
			versionID = r.ensureVersionLocked(itemID, asset.Parsed.VersionLabel)
			partIdx = max(asset.Parsed.PartIndex, 0)
			canonicalKey = asset.Parsed.CanonicalKey
			sourceKey = asset.Parsed.CanonicalKey
		}

		var assetID int64
		rev := asset.MediaRevision
		if rev < 1 {
			rev = 1
		}
		if existing != nil {
			assetID = existing.ID
			if existing.MediaRevision+1 > rev {
				rev = existing.MediaRevision + 1
			}
			if !preserved && (existing.VersionID != versionID || existing.PartIndex != partIdx) {
				for sk, aid := range r.segments {
					if aid == assetID && sk.VersionID == existing.VersionID {
						delete(r.segments, sk)
					}
				}
			}
		} else {
			assetID = r.allocID()
		}

		pa := bulkPhysicalAsset{
			Asset:          asset,
			PrimaryItemKey: canonicalKey,
		}
		if preserved {
			pa.PreservedItemID = itemID
			pa.PreservedCanonicalKey = canonicalKey
			pa.PreservedVersionID = versionID
			pa.PreservedPartIndex = partIdx
		}
		hints := buildAssetLocalIngestHints(libraryID, &pa, map[string]int64{canonicalKey: itemID}, seenSidecarKey)

		r.assetsByLibPath[mapKey] = &memAsset{
			ID:               assetID,
			LibraryID:        libraryID,
			VersionID:        versionID,
			PartIndex:        partIdx,
			RelPath:          asset.RelPath,
			FileSize:         asset.FileSize,
			MtimeNS:          asset.MtimeNS,
			ETag:             asset.ETag,
			Fingerprint:      asset.Fingerprint,
			SourceKey:        sourceKey,
			MediaRevision:    rev,
			Status:           "active",
			ProbeSource:      asset.Facts.ProbeSource,
			DurationMS:       asset.Facts.DurationMS,
			Streams:          append([]probe.StreamFacts(nil), asset.Facts.Streams...),
			SidecarSubtitles: append([]string(nil), asset.SidecarSubtitles...),
			SidecarDigest:    asset.SidecarDigest,
			LocalIngestHints: hints,
		}
		r.segments[memSegKey{VersionID: versionID, PartIndex: partIdx}] = assetID

		records = append(records, UpsertedRecord{
			ItemID:        itemID,
			SeriesID:      seriesID,
			SeasonID:      seasonID,
			VersionID:     versionID,
			AssetID:       assetID,
			RelPath:       asset.RelPath,
			MediaRevision: rev,
			CanonicalKey:  canonicalKey,
		})
	}
	return records, nil
}

// simulateSplitVersion mirrors catalog.PGRepository.SplitVersion semantics in memoryRepo.
func (r *memoryRepo) simulateSplitVersion(sourceItemID, versionID int64, newTitle string) int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	src := r.itemsByID[sourceItemID]
	v := r.versionsByID[versionID]
	if src == nil || v == nil || v.ItemID != sourceItemID {
		panic("invalid simulateSplitVersion args")
	}
	newID := r.allocID()
	ck := fmt.Sprintf("split:%d:%d", sourceItemID, versionID)
	splitItem := &memCatalogItem{
		ID:           newID,
		LibraryID:    src.LibraryID,
		Kind:         src.Kind,
		CanonicalKey: ck,
		Title:        newTitle,
		SortTitle:    makeSortTitle(newTitle),
		ReleaseYear:  src.ReleaseYear,
	}
	if len(src.ExternalIDs) > 0 {
		splitItem.ExternalIDs = make(map[string]string, len(src.ExternalIDs))
		for k, val := range src.ExternalIDs {
			splitItem.ExternalIDs[k] = val
		}
	}
	r.itemsByID[newID] = splitItem
	r.itemsByKey[dbScopedCanonicalKey(src.LibraryID, ck)] = splitItem

	// Move version from source to split item.
	kept := make([]*memVersion, 0, len(r.versionsByItem[sourceItemID]))
	for _, cur := range r.versionsByItem[sourceItemID] {
		if cur.ID != versionID {
			kept = append(kept, cur)
		}
	}
	r.versionsByItem[sourceItemID] = kept
	v.ItemID = newID
	v.IsDefault = true
	r.versionsByItem[newID] = []*memVersion{v}
	return newID
}

// simulateMergeItems mirrors catalog.PGRepository.MergeItems semantics in memoryRepo.
func (r *memoryRepo) simulateMergeItems(targetItemID, sourceItemID int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	target := r.itemsByID[targetItemID]
	src := r.itemsByID[sourceItemID]
	if target == nil || src == nil {
		panic("invalid simulateMergeItems args")
	}
	used := make(map[string]struct{}, len(r.versionsByItem[targetItemID]))
	for _, tv := range r.versionsByItem[targetItemID] {
		used[tv.Label] = struct{}{}
	}
	for _, sv := range r.versionsByItem[sourceItemID] {
		newLabel := sv.Label
		if _, dup := used[newLabel]; dup {
			for n := 2; ; n++ {
				cand := fmt.Sprintf("%s (%d)", sv.Label, n)
				if _, d := used[cand]; !d {
					newLabel = cand
					break
				}
			}
		}
		used[newLabel] = struct{}{}
		sv.ItemID = targetItemID
		sv.Label = newLabel
		sv.IsDefault = false
		r.versionsByItem[targetItemID] = append(r.versionsByItem[targetItemID], sv)
	}
	if len(src.ExternalIDs) > 0 {
		r.mergeExternalIDsLocked(targetItemID, src.ExternalIDs)
	}
	delete(r.versionsByItem, sourceItemID)
	delete(r.itemsByID, sourceItemID)
	delete(r.itemsByKey, dbScopedCanonicalKey(src.LibraryID, src.CanonicalKey))
}

func (r *memoryRepo) MarkMissing(_ context.Context, libraryID int64, relPaths []string) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	marked := 0
	for _, p := range relPaths {
		key := fmt.Sprintf("%d:%s", libraryID, p)
		if a, ok := r.assetsByLibPath[key]; ok && a.Status == "active" {
			a.Status = "missing"
			marked++
		}
	}
	return marked, nil
}

func (r *memoryRepo) UpdateSidecarDigests(_ context.Context, libraryID int64, updates []SidecarDigestUpdate) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	byID := make(map[int64]string, len(updates))
	for _, u := range updates {
		byID[u.AssetID] = u.SidecarDigest
	}
	for _, a := range r.assetsByLibPath {
		if a.LibraryID != libraryID {
			continue
		}
		if d, ok := byID[a.ID]; ok {
			a.SidecarDigest = d
		}
	}
	return nil
}

func (r *memoryRepo) RelocateAssets(_ context.Context, libraryID int64, moves []RelocateRequest) ([]UpsertedRecord, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	records := make([]UpsertedRecord, 0, len(moves))
	for _, m := range moves {
		var oldKey string
		var target *memAsset
		for k, a := range r.assetsByLibPath {
			if a.LibraryID == libraryID && a.ID == m.AssetID {
				oldKey = k
				target = a
				break
			}
		}
		if target == nil {
			continue
		}
		delete(r.assetsByLibPath, oldKey)
		target.RelPath = m.NewRelPath
		target.MtimeNS = m.MtimeNS
		target.ETag = m.ETag
		if m.SourceKey != "" {
			target.SourceKey = m.SourceKey
		}
		target.Status = "active"
		newKey := fmt.Sprintf("%d:%s", libraryID, m.NewRelPath)
		r.assetsByLibPath[newKey] = target

		var itemID int64
		if v := r.versionsByID[target.VersionID]; v != nil {
			itemID = v.ItemID
		}
		records = append(records, UpsertedRecord{
			ItemID:        itemID,
			VersionID:     target.VersionID,
			AssetID:       target.ID,
			RelPath:       target.RelPath,
			MediaRevision: target.MediaRevision,
		})
	}
	return records, nil
}

// --- Spy Prober ---

type spyProber struct {
	calls atomic.Int64
	facts probe.AssetFacts
}

func (s *spyProber) Probe(_ context.Context, _ storage.Backend, _ string) (probe.AssetFacts, error) {
	s.calls.Add(1)
	return s.facts, nil
}

// --- Synthetic MP4 & MKV builders (parsed natively by kernel/probe) ---

type testBitWriter struct {
	buf []byte
	bit int
}

func (w *testBitWriter) writeBits(val uint32, n int) {
	for i := n - 1; i >= 0; i-- {
		if w.bit%8 == 0 {
			w.buf = append(w.buf, 0)
		}
		if (val>>i)&1 != 0 {
			w.buf[len(w.buf)-1] |= 1 << (7 - (w.bit % 8))
		}
		w.bit++
	}
}

func (w *testBitWriter) writeUE(val uint32) {
	code := val + 1
	bitsLen := 0
	for tmp := code; tmp > 0; tmp >>= 1 {
		bitsLen++
	}
	for i := 0; i < bitsLen-1; i++ {
		w.writeBits(0, 1)
	}
	w.writeBits(code, bitsLen)
}

func buildTestH264AVCC(width, height int) []byte {
	var bw testBitWriter
	bw.writeBits(100, 8) // High profile
	bw.writeBits(0, 8)
	bw.writeBits(40, 8) // Level 4.0
	bw.writeUE(0)
	bw.writeUE(1) // 4:2:0
	bw.writeUE(0) // 8-bit luma
	bw.writeUE(0) // 8-bit chroma
	bw.writeBits(0, 1)
	bw.writeBits(0, 1)
	bw.writeUE(0)
	bw.writeUE(0)
	bw.writeUE(0)
	bw.writeUE(4)
	bw.writeBits(0, 1)

	mbW := (width + 15) / 16
	mbH := (height + 15) / 16
	bw.writeUE(uint32(mbW - 1))
	bw.writeUE(uint32(mbH - 1))
	bw.writeBits(1, 1)
	bw.writeBits(1, 1)

	cropR := (mbW*16 - width) / 2
	cropB := (mbH*16 - height) / 2
	if cropR > 0 || cropB > 0 {
		bw.writeBits(1, 1)
		bw.writeUE(0)
		bw.writeUE(uint32(cropR))
		bw.writeUE(0)
		bw.writeUE(uint32(cropB))
	} else {
		bw.writeBits(0, 1)
	}

	bw.writeBits(1, 1) // VUI present
	bw.writeBits(0, 1)
	bw.writeBits(0, 1)
	bw.writeBits(1, 1)
	bw.writeBits(5, 3)
	bw.writeBits(0, 1)
	bw.writeBits(1, 1)
	bw.writeBits(1, 8) // bt709 primaries
	bw.writeBits(1, 8) // bt709 transfer (SDR)
	bw.writeBits(1, 8) // bt709 matrix
	bw.writeBits(1, 1)

	spsNAL := append([]byte{0x67}, bw.buf...)
	avcc := []byte{1, 100, 0, 40, 0xFF, 0xE1}
	avcc = binary.BigEndian.AppendUint16(avcc, uint16(len(spsNAL)))
	avcc = append(avcc, spsNAL...)
	avcc = append(avcc, 0)
	return avcc
}

func mp4Box(typ string, payload []byte) []byte {
	out := make([]byte, 8+len(payload))
	binary.BigEndian.PutUint32(out[0:4], uint32(len(out)))
	copy(out[4:8], typ)
	copy(out[8:], payload)
	return out
}

func mp4FullBox(typ string, version byte, flags uint32, payload []byte) []byte {
	body := make([]byte, 4+len(payload))
	body[0] = version
	body[1] = byte(flags >> 16)
	body[2] = byte(flags >> 8)
	body[3] = byte(flags)
	copy(body[4:], payload)
	return mp4Box(typ, body)
}

func buildTestESDS(asc []byte) []byte {
	decSpec := append([]byte{0x05, byte(len(asc))}, asc...)
	decCfgBody := append([]byte{0x40, 0x15, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}, decSpec...)
	decCfg := append([]byte{0x04, byte(len(decCfgBody))}, decCfgBody...)
	esBody := append([]byte{0, 0, 0}, decCfg...)
	es := append([]byte{0x03, byte(len(esBody))}, esBody...)
	return append([]byte{0, 0, 0, 0}, es...)
}

func buildSyntheticMP4(durationMS uint32, padBytes int, withSub bool) []byte {
	encodeLang := func(lang string) uint16 {
		return uint16(lang[0]-0x60)<<10 | uint16(lang[1]-0x60)<<5 | uint16(lang[2]-0x60)
	}

	ftypPayload := append([]byte("isom"), 0, 0, 0, 0)
	ftypPayload = append(ftypPayload, []byte("isom")...)
	ftyp := mp4Box("ftyp", ftypPayload)

	mvhdBody := make([]byte, 96)
	binary.BigEndian.PutUint32(mvhdBody[8:12], 1000)
	binary.BigEndian.PutUint32(mvhdBody[12:16], durationMS)
	mvhd := mp4FullBox("mvhd", 0, 0, mvhdBody)

	makeTKHD := func(trackID uint32, w, h uint16, enabled bool) []byte {
		body := make([]byte, 80)
		binary.BigEndian.PutUint32(body[8:12], trackID)
		binary.BigEndian.PutUint32(body[16:20], durationMS)
		binary.BigEndian.PutUint32(body[36:40], 0x00010000)
		binary.BigEndian.PutUint32(body[52:56], 0x00010000)
		binary.BigEndian.PutUint32(body[68:72], 0x40000000)
		binary.BigEndian.PutUint32(body[72:76], uint32(w)<<16)
		binary.BigEndian.PutUint32(body[76:80], uint32(h)<<16)
		var flags uint32
		if enabled {
			flags = 3
		}
		return mp4FullBox("tkhd", 0, flags, body)
	}
	makeMDHD := func(ts, dur uint32, lang string) []byte {
		body := make([]byte, 20)
		binary.BigEndian.PutUint32(body[8:12], ts)
		binary.BigEndian.PutUint32(body[12:16], dur)
		binary.BigEndian.PutUint16(body[16:18], encodeLang(lang))
		return mp4FullBox("mdhd", 0, 0, body)
	}
	makeHDLR := func(handler string) []byte {
		body := make([]byte, 21)
		copy(body[4:8], handler)
		return mp4FullBox("hdlr", 0, 0, body)
	}

	avcc := buildTestH264AVCC(1920, 1080)
	vEntry := make([]byte, 78)
	binary.BigEndian.PutUint16(vEntry[24:26], 1920)
	binary.BigEndian.PutUint16(vEntry[26:28], 1080)
	vEntry = append(vEntry, mp4Box("avcC", avcc)...)
	vSTSD := mp4FullBox("stsd", 0, 0, append([]byte{0, 0, 0, 1}, mp4Box("avc1", vEntry)...))
	vTrak := mp4Box("trak", bytes.Join([][]byte{
		makeTKHD(1, 1920, 1080, true),
		mp4Box("mdia", bytes.Join([][]byte{
			makeMDHD(90000, 900000, "und"),
			makeHDLR("vide"),
			mp4Box("minf", mp4Box("stbl", vSTSD)),
		}, nil)),
	}, nil))

	asc := []byte{0x11, 0x90}
	aEntry := make([]byte, 28)
	binary.BigEndian.PutUint16(aEntry[16:18], 2)
	binary.BigEndian.PutUint16(aEntry[18:20], 16)
	binary.BigEndian.PutUint32(aEntry[24:28], 48000<<16)
	aEntry = append(aEntry, mp4Box("esds", buildTestESDS(asc))...)
	aSTSD := mp4FullBox("stsd", 0, 0, append([]byte{0, 0, 0, 1}, mp4Box("mp4a", aEntry)...))
	aTrak := mp4Box("trak", bytes.Join([][]byte{
		makeTKHD(2, 0, 0, true),
		mp4Box("mdia", bytes.Join([][]byte{
			makeMDHD(48000, 480000, "eng"),
			makeHDLR("soun"),
			mp4Box("minf", mp4Box("stbl", aSTSD)),
		}, nil)),
	}, nil))

	moovParts := [][]byte{mvhd, vTrak, aTrak}
	if withSub {
		sSTSD := mp4FullBox("stsd", 0, 0, append([]byte{0, 0, 0, 1}, mp4Box("tx3g", make([]byte, 16))...))
		sTrak := mp4Box("trak", bytes.Join([][]byte{
			makeTKHD(3, 0, 0, false),
			mp4Box("mdia", bytes.Join([][]byte{
				makeMDHD(1000, durationMS, "eng"),
				makeHDLR("sbtl"),
				mp4Box("minf", mp4Box("stbl", sSTSD)),
			}, nil)),
		}, nil))
		moovParts = append(moovParts, sTrak)
	}

	moov := mp4Box("moov", bytes.Join(moovParts, nil))
	mdat := mp4Box("mdat", make([]byte, 512+padBytes))
	return bytes.Join([][]byte{ftyp, moov, mdat}, nil)
}

func ebmlElem(id uint32, payload []byte) []byte {
	var out []byte
	switch {
	case id <= 0xFF:
		out = append(out, byte(id))
	case id <= 0xFFFF:
		out = binary.BigEndian.AppendUint16(out, uint16(id))
	case id <= 0xFFFFFF:
		out = append(out, byte(id>>16), byte(id>>8), byte(id))
	default:
		out = binary.BigEndian.AppendUint32(out, id)
	}
	v := uint64(len(payload))
	switch {
	case v < (1<<7)-1:
		out = append(out, byte(v)|0x80)
	case v < (1<<14)-1:
		out = append(out, byte(v>>8)|0x40, byte(v))
	default:
		out = append(out, byte(v>>16)|0x20, byte(v>>8), byte(v))
	}
	return append(out, payload...)
}

func ebmlUint(id uint32, v uint64) []byte {
	if v == 0 {
		return ebmlElem(id, []byte{0})
	}
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], v)
	i := 0
	for i < 7 && buf[i] == 0 {
		i++
	}
	return ebmlElem(id, buf[i:])
}

func ebmlFloat64(id uint32, v float64) []byte {
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], math.Float64bits(v))
	return ebmlElem(id, buf[:])
}

func buildSyntheticMKV(durationMS float64, width, height uint64, withSub bool) []byte {
	hvcc := make([]byte, 23)
	hvcc[0] = 1
	hvcc[1] = 1 // Main
	hvcc[12] = 150
	hvcc[16] = 0xFD // 4:2:0
	hvcc[17] = 0xF8 // 8-bit luma
	hvcc[18] = 0xF8 // 8-bit chroma
	hvcc[21] = 0xFF

	ac3 := make([]byte, 32)
	ac3[0], ac3[1] = 0x0b, 0x77
	ac3[4] = 0x1c
	ac3[5] = 8 << 3
	ac3[6] = 0xe1

	infoEl := ebmlElem(0x1549A966, append(
		ebmlUint(0x2AD7B1, 1_000_000),
		ebmlFloat64(0x4489, durationMS)...,
	))

	videoTrack := ebmlElem(0xAE, bytes.Join([][]byte{
		ebmlUint(0xD7, 1),
		ebmlUint(0x83, 1),
		ebmlElem(0x86, []byte("V_MPEGH/ISO/HEVC")),
		ebmlElem(0x63A2, hvcc),
		ebmlElem(0xE0, bytes.Join([][]byte{
			ebmlUint(0xB0, width),
			ebmlUint(0xBA, height),
			ebmlElem(0x55B0, bytes.Join([][]byte{
				ebmlUint(0x55BB, 1),
				ebmlUint(0x55BA, 1),
				ebmlUint(0x55B1, 1),
			}, nil)),
		}, nil)),
	}, nil))

	audioTrack := ebmlElem(0xAE, bytes.Join([][]byte{
		ebmlUint(0xD7, 2),
		ebmlUint(0x83, 2),
		ebmlElem(0x22B59C, []byte("eng")),
		ebmlElem(0x86, []byte("A_AC3")),
		ebmlElem(0xE1, append(ebmlFloat64(0xB5, 48000), ebmlUint(0x9F, 6)...)),
	}, nil))

	trackList := [][]byte{videoTrack, audioTrack}
	if withSub {
		subTrack := ebmlElem(0xAE, bytes.Join([][]byte{
			ebmlUint(0xD7, 3),
			ebmlUint(0x83, 0x11),
			ebmlUint(0x88, 0),
			ebmlUint(0x55AA, 1),
			ebmlElem(0x536E, []byte("Signs")),
			ebmlElem(0x22B59C, []byte("eng")),
			ebmlElem(0x86, []byte("S_TEXT/ASS")),
		}, nil))
		trackList = append(trackList, subTrack)
	}

	tracksEl := ebmlElem(0x1654AE6B, bytes.Join(trackList, nil))
	ac3Block := append([]byte{0x82, 0x00, 0x00, 0x80}, ac3...)
	clusterEl := ebmlElem(0x1F43B675, append(
		ebmlUint(0xE7, 0),
		ebmlElem(0xA3, ac3Block)...,
	))

	return append(
		ebmlElem(0x1A45DFA3, ebmlElem(0x4282, []byte("matroska"))),
		ebmlElem(0x18538067, bytes.Join([][]byte{infoEl, tracksEl, clusterEl}, nil))...,
	)
}

// --- Unit Tests ---

func TestParsePathAndSidecars(t *testing.T) {
	// Media and sidecar extension recognition.
	for _, p := range []string{"a.mp4", "a.m4v", "a.mkv", "a.webm", "a.mov", "a.avi", "a.ts", "a.m2ts", "a.flac", "a.mp3", "a.ogg", "a.opus", "a.m4a"} {
		if !IsMediaFile(p) {
			t.Errorf("IsMediaFile(%q) = false, want true", p)
		}
	}
	for _, p := range []string{"a.srt", "a.ass", "a.ssa", "a.vtt"} {
		if !IsSubtitleSidecar(p) || !IsSidecarFile(p) {
			t.Errorf("IsSubtitleSidecar(%q) = false, want true", p)
		}
	}
	for _, p := range []string{"movie.nfo", "tvshow.nfo"} {
		if !IsMetadataSidecar(p) || !IsSidecarFile(p) {
			t.Errorf("IsMetadataSidecar(%q) = false, want true", p)
		}
	}

	// Multi-version movie grouping: 4K and 1080p must share the exact same CanonicalKey.
	m4k := ParsePath(LibraryKindMovie, "Movies/Dune (2024)/Dune (2024) - 4K.mkv")
	m1080 := ParsePath(LibraryKindMovie, "Movies/Dune (2024)/Dune (2024) - 1080p.mkv")
	mRemux := ParsePath(LibraryKindMovie, "Movies/Dune (2024)/Dune (2024) [4K REMUX].mkv")

	if m4k.Kind != ItemKindMovie || m4k.Title != "Dune" || m4k.ReleaseYear != 2024 || m4k.VersionLabel != "4K" {
		t.Fatalf("unexpected m4k parse: %+v", m4k)
	}
	if m1080.VersionLabel != "1080p" || mRemux.VersionLabel != "4K REMUX" {
		t.Fatalf("unexpected version labels: 1080p=%q remux=%q", m1080.VersionLabel, mRemux.VersionLabel)
	}
	if m4k.CanonicalKey != m1080.CanonicalKey || m4k.CanonicalKey != mRemux.CanonicalKey {
		t.Fatalf("multi-version canonical keys differ: %q vs %q vs %q", m4k.CanonicalKey, m1080.CanonicalKey, mRemux.CanonicalKey)
	}

	// Multi-disc parts share CanonicalKey and default version label while incrementing PartIndex.
	cd1 := ParsePath(LibraryKindMovie, "The Lord of the Rings (2001)/The Lord of the Rings (2001) - CD1.mkv")
	cd2 := ParsePath(LibraryKindMovie, "The Lord of the Rings (2001)/The Lord of the Rings (2001) - Part 2.mkv")
	if cd1.PartIndex != 1 || cd2.PartIndex != 2 {
		t.Fatalf("unexpected part indices: cd1=%d cd2=%d", cd1.PartIndex, cd2.PartIndex)
	}
	if cd1.CanonicalKey != cd2.CanonicalKey || cd1.VersionLabel != DefaultVersionLabel || cd2.VersionLabel != DefaultVersionLabel {
		t.Fatalf("multi-part grouping mismatch: cd1=%+v cd2=%+v", cd1, cd2)
	}
	if cd1.SortTitle != "Lord of the Rings" {
		t.Fatalf("SortTitle = %q, want %q", cd1.SortTitle, "Lord of the Rings")
	}

	// Parent folder year inheritance and CJK title preservation.
	inherited := ParsePath(LibraryKindMovie, "Interstellar (2014)/Interstellar - 4K.mkv")
	if inherited.ReleaseYear != 2014 || inherited.Title != "Interstellar" || inherited.VersionLabel != "4K" {
		t.Fatalf("unexpected inherited parse: %+v", inherited)
	}
	cjk := ParsePath(LibraryKindMovie, "千と千尋の神隠し (2001) - 1080p.mkv")
	if cjk.Title != "千と千尋の神隠し" || cjk.ReleaseYear != 2001 || cjk.CanonicalKey != "movie:千と千尋の神隠し:2001" {
		t.Fatalf("unexpected CJK parse: %+v", cjk)
	}

	// TV Series / Season / Episode parsing.
	ep1 := ParsePath(LibraryKindTV, "Breaking Bad (2008)/Season 1/Breaking Bad - S01E01 - Pilot [4K].mkv")
	ep1Alt := ParsePath(LibraryKindTV, "Breaking Bad (2008)/Season 1/Breaking Bad - S01E01 - Pilot [1080p].mp4")
	ep2 := ParsePath(LibraryKindTV, "Breaking Bad (2008)/Season 1/Breaking Bad - S01E02 - Cat's in the Bag.mkv")
	if ep1.Kind != ItemKindEpisode || ep1.SeriesTitle != "Breaking Bad" || ep1.SeasonNumber != 1 || ep1.EpisodeNumber != 1 || ep1.Title != "Pilot" || ep1.VersionLabel != "4K" {
		t.Fatalf("unexpected ep1 parse: %+v", ep1)
	}
	if ep1.CanonicalKey != ep1Alt.CanonicalKey || ep1Alt.VersionLabel != "1080p" {
		t.Fatalf("multi-version episode grouping mismatch: ep1=%+v ep1Alt=%+v", ep1, ep1Alt)
	}
	if ep1.SeriesCanonicalKey != ep2.SeriesCanonicalKey || ep1.SeasonCanonicalKey != ep2.SeasonCanonicalKey || ep2.EpisodeNumber != 2 {
		t.Fatalf("episode hierarchy mismatch: ep1=%+v ep2=%+v", ep1, ep2)
	}

	// Subtitle sidecar language & forced/default flag parsing.
	subInfo, ok := ParseSubtitleSidecar("Dune (2024)/Dune (2024) - 4K.mkv", "Dune (2024)/Dune (2024) - 4K.zh.forced.ass")
	if !ok || subInfo.Codec != "ass" || subInfo.Language != "zh" || !subInfo.IsForced || subInfo.IsDefault {
		t.Fatalf("unexpected subtitle sidecar parse: ok=%v info=%+v", ok, subInfo)
	}
	if _, ok := ParseSubtitleSidecar("Dune (2024)/Dune (2024) - 1080p.mkv", "Dune (2024)/Dune (2024) - 4K.zh.forced.ass"); ok {
		t.Fatal("sidecar matched wrong movie version")
	}
}

func TestScannerColdWarmDeltaAndMultiVersion(t *testing.T) {
	ctx := context.Background()

	movieBackend := storage.NewMemoryBackend()
	tvBackend := storage.NewMemoryBackend()
	repo := newMemoryRepo()
	queue := newRecordingJobQueue()
	prober := &spyProber{}

	// Capture OnCatalogDelta callback events to verify delta notifications.
	var deltaMu sync.Mutex
	var deltaEvents []CatalogDeltaEvent
	onDelta := func(_ context.Context, d CatalogDeltaEvent) {
		deltaMu.Lock()
		deltaEvents = append(deltaEvents, d)
		deltaMu.Unlock()
	}

	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC).UnixNano()

	// Populate movie library: multi-version Dune (4K MKV + 1080p MP4) + sidecars + 2-part Matrix.
	dune4k := buildSyntheticMKV(155_000, 3840, 2160, true)
	dune1080 := buildSyntheticMP4(155_000, 0, false)
	matrixCD1 := buildSyntheticMP4(68_000, 0, false)
	matrixCD2 := buildSyntheticMP4(68_000, 64, false)

	mustPut := func(b *storage.MemoryBackend, rel string, data []byte, mtime int64) {
		t.Helper()
		if err := b.Put(rel, data, mtime, ""); err != nil {
			t.Fatalf("Put(%s): %v", rel, err)
		}
	}

	mustPut(movieBackend, "Dune (2024)/Dune (2024) - 4K.mkv", dune4k, t0)
	mustPut(movieBackend, "Dune (2024)/Dune (2024) - 1080p.mp4", dune1080, t0)
	mustPut(movieBackend, "Dune (2024)/Dune (2024) - 4K.en.srt", []byte("1\n00:00:01,000 --> 00:00:02,000\nHello\n"), t0)
	mustPut(movieBackend, "Dune (2024)/Dune (2024) - 4K.goby.json", []byte(`{"format_version":1}`), t0)
	mustPut(movieBackend, "Matrix (1999)/Matrix (1999) - CD1.mp4", matrixCD1, t0)
	mustPut(movieBackend, "Matrix (1999)/Matrix (1999) - CD2.mp4", matrixCD2, t0)

	// Populate TV library: Andor S01E01 (MKV with embedded ASS) + S01E02 (MP4 with tx3g).
	ep1Bytes := buildSyntheticMKV(42_000, 1920, 1080, true)
	ep2Bytes := buildSyntheticMP4(44_000, 0, true)
	mustPut(tvBackend, "Andor/Season 1/Andor - S01E01 - Kassa.mkv", ep1Bytes, t0)
	mustPut(tvBackend, "Andor/Season 1/Andor - S01E02 - That Would Be Me.mp4", ep2Bytes, t0)

	scanner := NewScanner(repo, queue, prober, ScannerConfig{
		Workers:        4,
		BatchSize:      64,
		OnCatalogDelta: onDelta,
	})

	// --- 1. Cold scan (Phase 1 fast scan, concurrent across both libraries) ---
	coldStats, err := scanner.ScanLibraries(ctx, []LibraryTarget{
		{LibraryID: 1, Kind: LibraryKindMovie, Backend: movieBackend},
		{LibraryID: 2, Kind: LibraryKindTV, Backend: tvBackend},
	})
	if err != nil {
		t.Fatalf("cold ScanLibraries failed: %v", err)
	}

	movieCold := coldStats[0]
	tvCold := coldStats[1]

	if movieCold.FilesVisited != 6 || movieCold.UnchangedSkipped != 0 || movieCold.Probed != 0 || movieCold.PendingProbe != 4 || movieCold.Upserted != 4 || movieCold.MarkedMissing != 0 {
		t.Fatalf("unexpected movie cold stats: %+v", movieCold)
	}
	if tvCold.FilesVisited != 2 || tvCold.UnchangedSkipped != 0 || tvCold.Probed != 0 || tvCold.PendingProbe != 2 || tvCold.Upserted != 2 || tvCold.MarkedMissing != 0 {
		t.Fatalf("unexpected tv cold stats: %+v", tvCold)
	}
	if prober.calls.Load() != 0 {
		t.Fatalf("expected 0 synchronous probe invocations in Phase 1 fast scan, got %d", prober.calls.Load())
	}

	// Verify multi-version movie grouping: Dune (2024) has 1 catalog_item and 2 media_versions (4K & 1080p).
	duneItem := repo.itemsByKey[dbScopedCanonicalKey(1, "movie:dune:2024")]
	if duneItem == nil {
		t.Fatal("missing canonical Dune (2024) catalog item")
	}
	duneVersions := repo.versionsByItem[duneItem.ID]
	if len(duneVersions) != 2 {
		t.Fatalf("Dune (2024) media_versions = %d, want 2", len(duneVersions))
	}

	// Verify multi-part Matrix (1999) has 1 catalog_item, 1 media_version, and 2 assets with part_index 1 and 2.
	matrixItem := repo.itemsByKey[dbScopedCanonicalKey(1, "movie:matrix:1999")]
	if matrixItem == nil {
		t.Fatal("missing canonical Matrix (1999) catalog item")
	}
	if len(repo.versionsByItem[matrixItem.ID]) != 1 {
		t.Fatalf("Matrix (1999) media_versions = %d, want 1", len(repo.versionsByItem[matrixItem.ID]))
	}

	// Verify sidecar subtitle attached to Dune 4K MKV and pending probe state.
	dune4kAsset := repo.assetsByLibPath["1:Dune (2024)/Dune (2024) - 4K.mkv"]
	if dune4kAsset == nil || len(dune4kAsset.SidecarSubtitles) != 1 || dune4kAsset.SidecarSubtitles[0] != "Dune (2024)/Dune (2024) - 4K.en.srt" {
		t.Fatalf("unexpected Dune 4K sidecar subtitles: %+v", dune4kAsset)
	}
	if dune4kAsset.ProbeSource != probe.SourcePending {
		t.Fatalf("Dune 4K ProbeSource = %q, want %q", dune4kAsset.ProbeSource, probe.SourcePending)
	}

	// Verify TV hierarchy: Series -> Season 1 -> S01E01 & S01E02.
	seriesItem := repo.itemsByKey[dbScopedCanonicalKey(2, "series:andor")]
	seasonItem := repo.itemsByKey[dbScopedCanonicalKey(2, "season:andor:s01")]
	ep1Item := repo.itemsByKey[dbScopedCanonicalKey(2, "episode:andor:s01e01")]
	ep2Item := repo.itemsByKey[dbScopedCanonicalKey(2, "episode:andor:s01e02")]
	if seriesItem == nil || seasonItem == nil || ep1Item == nil || ep2Item == nil {
		t.Fatalf("missing TV hierarchy items: series=%v season=%v ep1=%v ep2=%v", seriesItem, seasonItem, ep1Item, ep2Item)
	}
	if ord := repo.orderings[ep2Item.ID]; ord.SeriesID != seriesItem.ID || ord.ParentID != seasonItem.ID || ord.GroupNum != 1 || ord.ItemNum != 2 {
		t.Fatalf("unexpected ep2 ordering: %+v", ord)
	}

	// Verify async jobs enqueued in Phase 1:
	// MetadataScrape: Dune (1, deduped across 2 versions), Matrix (1, deduped across 2 parts),
	//                 Andor Series (1), Andor Season 1 (1), Andor E1 (1), Andor E2 (1) = 6
	// Local ingest (probe + sidecar subtitle/metadata/artwork) runs via AssetLocalIngestSweeper
	// reading media_assets.local_ingest_hints with 0 jobs-table rows.
	totalColdJobs := movieCold.JobsEnqueued + tvCold.JobsEnqueued
	if totalColdJobs != 6 {
		t.Fatalf("total cold JobsEnqueued = %d, want 6 (movie=%d tv=%d)", totalColdJobs, movieCold.JobsEnqueued, tvCold.JobsEnqueued)
	}

	var metaJobs int
	for {
		j, err := queue.ClaimNext(ctx, "test-worker", []string{jobs.KindSidecarImport, jobs.KindMetadataScrape}, time.Minute)
		if err != nil {
			t.Fatalf("ClaimNext: %v", err)
		}
		if j == nil {
			break
		}
		metaJobs++
		_ = queue.Complete(ctx, j.ID, "test-worker")
	}
	var localWithSubs int
	for _, a := range repo.assetsByLibPath {
		if len(a.LocalIngestHints.SidecarSubtitles) > 0 {
			localWithSubs++
		}
	}
	if metaJobs != 6 || len(repo.assetsByLibPath) != 6 || localWithSubs != 1 {
		t.Fatalf("cold scan: metadataJobs=%d assets=%d (withSubs=%d), want 6, 6, 1", metaJobs, len(repo.assetsByLibPath), localWithSubs)
	}

	// Verify TopicCatalogWakeup published for both libraries.
	deltaMu.Lock()
	coldDeltaCount := len(deltaEvents)
	deltaEvents = nil
	deltaMu.Unlock()
	if coldDeltaCount != 2 {
		t.Fatalf("cold TopicCatalogWakeup events = %d, want 2", coldDeltaCount)
	}

	// --- 2. Warm no-change rescan ---
	warmStats, err := scanner.ScanLibrary(ctx, LibraryTarget{
		LibraryID: 1,
		Kind:      LibraryKindMovie,
		Backend:   movieBackend,
	})
	if err != nil {
		t.Fatalf("warm ScanLibrary failed: %v", err)
	}
	if warmStats.FilesVisited != 6 || warmStats.UnchangedSkipped != 4 || warmStats.Probed != 0 || warmStats.PendingProbe != 0 || warmStats.Upserted != 0 || warmStats.MarkedMissing != 0 || warmStats.JobsEnqueued != 0 {
		t.Fatalf("unexpected warm rescan stats: %+v", warmStats)
	}
	deltaMu.Lock()
	warmDeltaCount := len(deltaEvents)
	deltaMu.Unlock()
	if warmDeltaCount != 0 {
		t.Fatalf("expected 0 TopicCatalogWakeup events on no-change warm rescan, got %d", warmDeltaCount)
	}

	// --- 3. Incremental delta rescan (1 new, 1 modified, 1 deleted) ---
	t1 := t0 + int64(time.Minute)
	// Add 1 new file.
	mustPut(movieBackend, "Inception (2010)/Inception (2010) [4K REMUX].mkv", buildSyntheticMKV(148_000, 3840, 2160, true), t1)
	// Modify 1 existing file (different size and mtime).
	mustPut(movieBackend, "Dune (2024)/Dune (2024) - 1080p.mp4", buildSyntheticMP4(156_000, 256, true), t1)
	// Delete 1 existing file.
	if err := movieBackend.Delete("Dune (2024)/Dune (2024) - 4K.mkv"); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	deltaStats, err := scanner.ScanLibrary(ctx, LibraryTarget{
		LibraryID: 1,
		Kind:      LibraryKindMovie,
		Backend:   movieBackend,
	})
	if err != nil {
		t.Fatalf("delta ScanLibrary failed: %v", err)
	}

	if deltaStats.UnchangedSkipped != 2 || deltaStats.Probed != 0 || deltaStats.PendingProbe != 2 || deltaStats.Upserted != 2 || deltaStats.MarkedMissing != 1 {
		t.Fatalf("unexpected incremental delta stats: %+v", deltaStats)
	}
	if prober.calls.Load() != 0 {
		t.Fatalf("expected 0 synchronous probes after delta scan, got %d", prober.calls.Load())
	}

	// Deleted asset is marked missing, while canonical Dune catalog_item remains intact.
	if a := repo.assetsByLibPath["1:Dune (2024)/Dune (2024) - 4K.mkv"]; a == nil || a.Status != "missing" {
		t.Fatalf("deleted asset status = %+v, want missing", a)
	}
	if repo.itemsByKey[dbScopedCanonicalKey(1, "movie:dune:2024")] == nil {
		t.Fatal("canonical Dune catalog_item was unexpectedly deleted")
	}

	// Modified asset bumped MediaRevision to 2 and reset probe_source to pending.
	if a := repo.assetsByLibPath["1:Dune (2024)/Dune (2024) - 1080p.mp4"]; a == nil || a.MediaRevision != 2 || a.ProbeSource != probe.SourcePending {
		t.Fatalf("modified asset = %+v, want MediaRevision=2 ProbeSource=%q", a, probe.SourcePending)
	}

	// Verify TopicCatalogWakeup published with exact delta counts.
	deltaMu.Lock()
	defer deltaMu.Unlock()
	if len(deltaEvents) != 1 || deltaEvents[0].LibraryID != 1 || deltaEvents[0].Upserted != 2 || deltaEvents[0].MarkedMissing != 1 {
		t.Fatalf("unexpected delta bus events: %+v", deltaEvents)
	}
	if deltaStats.JobsEnqueued != 2 {
		// 2 MetadataScrape (Inception + Dune); Phase 2 probing runs via AssetLocalIngestSweeper.
		t.Fatalf("delta JobsEnqueued = %d, want 2", deltaStats.JobsEnqueued)
	}
}

func TestScannerSyncProberAndBatchFlushing(t *testing.T) {
	ctx := context.Background()
	backend := storage.NewMemoryBackend()
	repo := newMemoryRepo()
	prober := &spyProber{
		facts: probe.AssetFacts{
			Container:   "avi",
			DurationMS:  95_000,
			BitrateBPS:  1_200_000,
			ProbeSource: probe.SourceRust,
			Streams: []probe.StreamFacts{
				{Index: 0, Kind: probe.KindVideo, Codec: "mpeg4", Width: 720, Height: 480},
			},
		},
	}

	t0 := time.Now().UnixNano()
	for i := 1; i <= 4; i++ {
		name := fmt.Sprintf("Movie %d (202%d).mp4", i, i)
		if err := backend.Put(name, buildSyntheticMP4(uint32(10_000*i), 0, false), t0, ""); err != nil {
			t.Fatalf("Put(%s): %v", name, err)
		}
	}
	if err := backend.Put("Classic (1998).avi", []byte("RIFF\x00\x00\x00\x00AVI LISTstubpayload"), t0, ""); err != nil {
		t.Fatalf("Put(avi): %v", err)
	}

	scanner := NewScanner(repo, nil, prober, ScannerConfig{
		Workers:   2,
		BatchSize: 2,
		SyncProbe: true,
	})
	stats, err := scanner.ScanLibrary(ctx, LibraryTarget{
		LibraryID: 9,
		Kind:      LibraryKindMovie,
		Backend:   backend,
	})
	if err != nil {
		t.Fatalf("ScanLibrary failed: %v", err)
	}

	if stats.Probed != 5 || stats.PendingProbe != 0 || stats.Upserted != 5 {
		t.Fatalf("unexpected stats: %+v", stats)
	}
	if prober.calls.Load() != 5 {
		t.Fatalf("prober calls = %d, want 5", prober.calls.Load())
	}
	// BatchSize=2 with 5 files -> 3 UpsertBatch calls (2, 2, 1).
	if repo.upsertCalls != 3 {
		t.Fatalf("UpsertBatch calls = %d (batchSizes=%v), want 3", repo.upsertCalls, repo.batchSizes)
	}
	if a := repo.assetsByLibPath["9:Classic (1998).avi"]; a == nil || a.ProbeSource != probe.SourceRust || a.DurationMS != 95_000 {
		t.Fatalf("unexpected probed asset: %+v", a)
	}
}

func TestScannerMultiLibraryCanonicalKeyIsolation(t *testing.T) {
	ctx := context.Background()
	lib4kBackend := storage.NewMemoryBackend()
	lib1080Backend := storage.NewMemoryBackend()
	repo := newMemoryRepo()
	queue := newRecordingJobQueue()

	t0 := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC).UnixNano()
	if err := lib4kBackend.Put("Dune (2024)/Dune (2024) - 4K.mkv", buildSyntheticMKV(155_000, 3840, 2160, false), t0, ""); err != nil {
		t.Fatalf("Put 4K: %v", err)
	}
	if err := lib1080Backend.Put("Dune (2024)/Dune (2024) - 1080p.mp4", buildSyntheticMP4(155_000, 0, false), t0, ""); err != nil {
		t.Fatalf("Put 1080p: %v", err)
	}

	scanner := NewScanner(repo, queue, nil, ScannerConfig{Workers: 2, BatchSize: 16})
	stats, err := scanner.ScanLibraries(ctx, []LibraryTarget{
		{LibraryID: 10, Kind: LibraryKindMovie, Backend: lib4kBackend},
		{LibraryID: 20, Kind: LibraryKindMovie, Backend: lib1080Backend},
	})
	if err != nil {
		t.Fatalf("ScanLibraries failed: %v", err)
	}
	if stats[0].Upserted != 1 || stats[1].Upserted != 1 {
		t.Fatalf("unexpected multi-library stats: %+v", stats)
	}

	itemLib10 := repo.itemsByKey[dbScopedCanonicalKey(10, "movie:dune:2024")]
	itemLib20 := repo.itemsByKey[dbScopedCanonicalKey(20, "movie:dune:2024")]
	if itemLib10 == nil || itemLib20 == nil {
		t.Fatalf("expected isolated catalog items in both libraries: lib10=%v lib20=%v", itemLib10, itemLib20)
	}
	if itemLib10.ID == itemLib20.ID {
		t.Fatalf("separate libraries collided on item ID %d", itemLib10.ID)
	}
	if itemLib10.CanonicalKey != "movie:dune:2024" || itemLib20.CanonicalKey != "movie:dune:2024" {
		t.Fatalf("unexpected canonical keys: lib10=%q lib20=%q", itemLib10.CanonicalKey, itemLib20.CanonicalKey)
	}
	if itemLib10.LibraryID != 10 || itemLib20.LibraryID != 20 {
		t.Fatalf("unexpected library IDs: lib10=%d lib20=%d", itemLib10.LibraryID, itemLib20.LibraryID)
	}

	// Both libraries should enqueue independent metadata_scrape jobs (local probe runs via sweeper).
	if stats[0].JobsEnqueued != 1 || stats[1].JobsEnqueued != 1 {
		t.Fatalf("expected 1 metadata job per library, got lib10=%d lib20=%d", stats[0].JobsEnqueued, stats[1].JobsEnqueued)
	}
}

type spyStreamBackend struct {
	*storage.MemoryBackend
	walkCalls       atomic.Int32
	walkStreamCalls atomic.Int32
}

func (b *spyStreamBackend) Walk(ctx context.Context, prefix, cursor string, pageSize int) (storage.WalkPage, error) {
	b.walkCalls.Add(1)
	return b.MemoryBackend.Walk(ctx, prefix, cursor, pageSize)
}

func (b *spyStreamBackend) WalkStream(ctx context.Context, prefix string, fn func(storage.FileEntry) error) error {
	b.walkStreamCalls.Add(1)
	return b.MemoryBackend.WalkStream(ctx, prefix, fn)
}

type walkOnlyBackend struct {
	inner     *storage.MemoryBackend
	walkCalls atomic.Int32
}

func (b *walkOnlyBackend) Walk(ctx context.Context, prefix, cursor string, pageSize int) (storage.WalkPage, error) {
	b.walkCalls.Add(1)
	return b.inner.Walk(ctx, prefix, cursor, pageSize)
}

func (b *walkOnlyBackend) Stat(ctx context.Context, relPath string) (storage.FileEntry, error) {
	return b.inner.Stat(ctx, relPath)
}

func (b *walkOnlyBackend) OpenRange(ctx context.Context, relPath string, offset, length int64) (io.ReadCloser, error) {
	return b.inner.OpenRange(ctx, relPath, offset, length)
}

func (b *walkOnlyBackend) OpenReaderAt(ctx context.Context, relPath string) (storage.ReaderAtCloser, int64, error) {
	return b.inner.OpenReaderAt(ctx, relPath)
}

func (b *walkOnlyBackend) Close() error {
	return b.inner.Close()
}

func TestScannerPrefersWalkStreamWithPaginatedFallback(t *testing.T) {
	ctx := context.Background()
	mem := storage.NewMemoryBackend()
	t0 := time.Now().UnixNano()
	for i := 1; i <= 5; i++ {
		name := fmt.Sprintf("Film %d (202%d).mp4", i, i)
		if err := mem.Put(name, buildSyntheticMP4(uint32(10_000*i), 0, false), t0, ""); err != nil {
			t.Fatalf("Put(%s): %v", name, err)
		}
	}

	// 1. Backend implementing storage.StreamWalker must use WalkStream in a single pass.
	streamSpy := &spyStreamBackend{MemoryBackend: mem}
	repoStream := newMemoryRepo()
	scannerStream := NewScanner(repoStream, nil, nil, ScannerConfig{Workers: 2, BatchSize: 16, WalkPageSize: 2})
	stStream, err := scannerStream.ScanLibrary(ctx, LibraryTarget{
		LibraryID: 1,
		Kind:      LibraryKindMovie,
		Backend:   streamSpy,
	})
	if err != nil {
		t.Fatalf("ScanLibrary (WalkStream): %v", err)
	}
	if streamSpy.walkStreamCalls.Load() != 1 || streamSpy.walkCalls.Load() != 0 {
		t.Fatalf("expected WalkStream=1 Walk=0, got WalkStream=%d Walk=%d", streamSpy.walkStreamCalls.Load(), streamSpy.walkCalls.Load())
	}
	if stStream.FilesVisited != 5 || stStream.Upserted != 5 {
		t.Fatalf("unexpected WalkStream stats: %+v", stStream)
	}

	// 2. Backend without storage.StreamWalker must fall back cleanly to paginated Walk.
	walkOnly := &walkOnlyBackend{inner: mem}
	repoWalk := newMemoryRepo()
	scannerWalk := NewScanner(repoWalk, nil, nil, ScannerConfig{Workers: 2, BatchSize: 16, WalkPageSize: 2})
	stWalk, err := scannerWalk.ScanLibrary(ctx, LibraryTarget{
		LibraryID: 1,
		Kind:      LibraryKindMovie,
		Backend:   walkOnly,
	})
	if err != nil {
		t.Fatalf("ScanLibrary (Walk fallback): %v", err)
	}
	if walkOnly.walkCalls.Load() != 3 {
		t.Fatalf("expected 3 paginated Walk calls (pageSize=2 for 5 files), got %d", walkOnly.walkCalls.Load())
	}
	if stWalk.FilesVisited != stStream.FilesVisited || stWalk.Upserted != stStream.Upserted {
		t.Fatalf("Walk fallback stats %+v != WalkStream stats %+v", stWalk, stStream)
	}
}

type countingReaderAt struct {
	inner     io.ReaderAt
	bytesRead atomic.Int64
}

func (c *countingReaderAt) ReadAt(p []byte, off int64) (int, error) {
	n, err := c.inner.ReadAt(p, off)
	c.bytesRead.Add(int64(n))
	return n, err
}

func TestComputeFingerprintDeterminismAndSensitivity(t *testing.T) {
	// 1. Empty file (size == 0) produces deterministic "pf1:" + sha256(size=0)[:16].
	var zeroSize [8]byte
	wantZeroSum := sha256.Sum256(zeroSize[:])
	wantZeroFP := "pf1:" + hex.EncodeToString(wantZeroSum[:16])

	fpZero, err := ComputeFingerprint(bytes.NewReader(nil), 0)
	if err != nil {
		t.Fatalf("ComputeFingerprint(size=0): %v", err)
	}
	if fpZero != wantZeroFP || len(fpZero) != 36 {
		t.Fatalf("empty fingerprint = %q (len=%d), want %q (len=36)", fpZero, len(fpZero), wantZeroFP)
	}

	makePayload := func(n int) []byte {
		b := make([]byte, n)
		for i := range b {
			b[i] = byte((i*31 + 17) & 0xFF)
		}
		return b
	}

	// 2. Small file (<= 64 KiB): deterministic and sensitive to any byte flip.
	small := makePayload(4 * 1024)
	fpSmall1, err := ComputeFingerprint(bytes.NewReader(small), int64(len(small)))
	if err != nil {
		t.Fatalf("ComputeFingerprint(small): %v", err)
	}
	fpSmall2, err := ComputeFingerprint(bytes.NewReader(small), int64(len(small)))
	if err != nil {
		t.Fatalf("ComputeFingerprint(small repeat): %v", err)
	}
	if fpSmall1 != fpSmall2 || !strings.HasPrefix(fpSmall1, "pf1:") || len(fpSmall1) != 36 {
		t.Fatalf("small fingerprint mismatch or bad format: %q vs %q", fpSmall1, fpSmall2)
	}
	smallFlip := append([]byte(nil), small...)
	smallFlip[len(smallFlip)/2] ^= 0x01
	fpSmallFlip, err := ComputeFingerprint(bytes.NewReader(smallFlip), int64(len(smallFlip)))
	if err != nil {
		t.Fatalf("ComputeFingerprint(small flip): %v", err)
	}
	if fpSmallFlip == fpSmall1 {
		t.Fatalf("single-byte flip in small file did not change fingerprint (%q)", fpSmall1)
	}

	// 3. Medium file (64 KiB < size <= 128 KiB): head + tail windows cover full file.
	med := makePayload(96 * 1024)
	fpMed, err := ComputeFingerprint(bytes.NewReader(med), int64(len(med)))
	if err != nil {
		t.Fatalf("ComputeFingerprint(medium): %v", err)
	}
	for _, pos := range []int{0, 1024, len(med) / 2, len(med) - 1} {
		mut := append([]byte(nil), med...)
		mut[pos] ^= 0x80
		fpMut, err := ComputeFingerprint(bytes.NewReader(mut), int64(len(mut)))
		if err != nil {
			t.Fatalf("ComputeFingerprint(medium flip @%d): %v", pos, err)
		}
		if fpMut == fpMed {
			t.Fatalf("single-byte flip at %d in medium file did not change fingerprint", pos)
		}
	}

	// 4. Large file (> 512 KiB): bounded <= 192 KiB I/O, sensitive in head/mid/tail.
	const largeSize = 600 * 1024
	large := makePayload(largeSize)
	cra := &countingReaderAt{inner: bytes.NewReader(large)}
	fpLarge, err := ComputeFingerprint(cra, largeSize)
	if err != nil {
		t.Fatalf("ComputeFingerprint(large): %v", err)
	}
	if len(fpLarge) != 36 || !strings.HasPrefix(fpLarge, "pf1:") {
		t.Fatalf("unexpected large fingerprint format: %q", fpLarge)
	}
	if cra.bytesRead.Load() > 3*FingerprintWindowBytes {
		t.Fatalf("ComputeFingerprint read %d bytes, want <= %d", cra.bytesRead.Load(), 3*FingerprintWindowBytes)
	}

	headPos := 123
	midPos := largeSize/2 + 7
	tailPos := largeSize - 17
	for name, pos := range map[string]int{"head": headPos, "middle": midPos, "tail": tailPos} {
		mut := append([]byte(nil), large...)
		mut[pos] ^= 0x42
		fpMut, err := ComputeFingerprint(bytes.NewReader(mut), largeSize)
		if err != nil {
			t.Fatalf("ComputeFingerprint(large %s flip): %v", name, err)
		}
		if fpMut == fpLarge {
			t.Fatalf("single-byte change in %s (offset %d) did not change fingerprint", name, pos)
		}
	}

	// Changing a byte in the unsampled gap between head (64 KiB) and middle (268 KiB)
	// leaves the partial fingerprint unchanged, confirming bounded sampling.
	gapMut := append([]byte(nil), large...)
	gapMut[100*1024] ^= 0xFF
	fpGap, err := ComputeFingerprint(bytes.NewReader(gapMut), largeSize)
	if err != nil {
		t.Fatalf("ComputeFingerprint(large gap): %v", err)
	}
	if fpGap != fpLarge {
		t.Fatalf("unexpected fingerprint change outside sampled windows: %q vs %q", fpGap, fpLarge)
	}
}

func TestScannerRelocatesRenamedAndMovedAssetPreservingAssetID(t *testing.T) {
	ctx := context.Background()
	backend := storage.NewMemoryBackend()
	repo := newMemoryRepo()
	queue := newRecordingJobQueue()

	var deltaMu sync.Mutex
	var deltaEvents []CatalogDeltaEvent
	onDelta := func(_ context.Context, d CatalogDeltaEvent) {
		deltaMu.Lock()
		deltaEvents = append(deltaEvents, d)
		deltaMu.Unlock()
	}

	t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC).UnixNano()
	origPath := "SciFi/Dune (2024)/Dune (2024) - 4K.mkv"
	mkvBytes := buildSyntheticMKV(155_000, 3840, 2160, true) // includes embedded subtitle stream
	if err := backend.Put(origPath, mkvBytes, t0, ""); err != nil {
		t.Fatalf("Put(orig): %v", err)
	}

	scanner := NewScanner(repo, queue, nil, ScannerConfig{Workers: 2, BatchSize: 16, OnCatalogDelta: onDelta})

	// 1. Initial cold scan.
	coldStats, err := scanner.ScanLibrary(ctx, LibraryTarget{
		LibraryID: 1,
		Kind:      LibraryKindMovie,
		Backend:   backend,
	})
	if err != nil {
		t.Fatalf("cold ScanLibrary: %v", err)
	}
	if coldStats.Upserted != 1 || coldStats.Relocated != 0 || coldStats.MarkedMissing != 0 {
		t.Fatalf("unexpected cold stats: %+v", coldStats)
	}
	// Expect 1 MetadataScrape job on initial ingest (local probe runs via AssetLocalIngestSweeper).
	if coldStats.JobsEnqueued != 1 {
		t.Fatalf("cold JobsEnqueued = %d, want 1", coldStats.JobsEnqueued)
	}

	origAsset := repo.assetsByLibPath["1:"+origPath]
	if origAsset == nil {
		t.Fatalf("missing initial asset at %s", origPath)
	}
	origAssetID := origAsset.ID
	origVersionID := origAsset.VersionID
	origItemID := repo.versionsByID[origVersionID].ItemID
	if !strings.HasPrefix(origAsset.Fingerprint, "pf1:") || len(origAsset.Fingerprint) != 36 {
		t.Fatalf("unexpected persisted fingerprint: %q", origAsset.Fingerprint)
	}

	// Drain initial jobs and clear delta events before moving the file.
	for {
		j, err := queue.ClaimNext(ctx, "worker-1", []string{jobs.KindSidecarImport, jobs.KindMetadataScrape, jobs.KindSubtitleExtract, jobs.KindProbeMedia}, time.Minute)
		if err != nil {
			t.Fatalf("ClaimNext: %v", err)
		}
		if j == nil {
			break
		}
		_ = queue.Complete(ctx, j.ID, "worker-1")
	}
	deltaMu.Lock()
	deltaEvents = nil
	deltaMu.Unlock()

	// 2. Move file to a new folder and rename it (with updated mtime).
	t1 := t0 + int64(5*time.Minute)
	movedPath := "Favorites/4K/Dune Part Two (2024) [REMUX].mkv"
	if err := backend.Delete(origPath); err != nil {
		t.Fatalf("Delete(orig): %v", err)
	}
	if err := backend.Put(movedPath, mkvBytes, t1, ""); err != nil {
		t.Fatalf("Put(moved): %v", err)
	}

	relocStats, err := scanner.ScanLibrary(ctx, LibraryTarget{
		LibraryID: 1,
		Kind:      LibraryKindMovie,
		Backend:   backend,
	})
	if err != nil {
		t.Fatalf("relocate ScanLibrary: %v", err)
	}
	if relocStats.Relocated != 1 || relocStats.Upserted != 0 || relocStats.MarkedMissing != 0 || relocStats.Probed != 0 || relocStats.PendingProbe != 0 {
		t.Fatalf("unexpected relocate stats: %+v", relocStats)
	}
	if relocStats.JobsEnqueued != 0 {
		t.Fatalf("expected 0 redundant jobs (no subtitle re-extraction) on move/rename, got %d", relocStats.JobsEnqueued)
	}

	if _, stillAtOld := repo.assetsByLibPath["1:"+origPath]; stillAtOld {
		t.Fatalf("old path %s still present in repo after relocation", origPath)
	}
	movedAsset := repo.assetsByLibPath["1:"+movedPath]
	if movedAsset == nil {
		t.Fatalf("moved asset missing at %s", movedPath)
	}
	if movedAsset.ID != origAssetID || movedAsset.VersionID != origVersionID || movedAsset.Status != "active" || movedAsset.MtimeNS != t1 {
		t.Fatalf("relocated asset did not preserve identity: got %+v, want ID=%d VersionID=%d Status=active MtimeNS=%d",
			movedAsset, origAssetID, origVersionID, t1)
	}

	// Verify delta event fired with targeted ItemIDs.
	deltaMu.Lock()
	if len(deltaEvents) != 1 || deltaEvents[0].Relocated != 1 || deltaEvents[0].Upserted != 0 || deltaEvents[0].MarkedMissing != 0 {
		deltaMu.Unlock()
		t.Fatalf("unexpected relocation delta events: %+v", deltaEvents)
	}
	if len(deltaEvents[0].ItemIDs) != 1 || deltaEvents[0].ItemIDs[0] != origItemID {
		deltaMu.Unlock()
		t.Fatalf("relocation delta ItemIDs = %v, want [%d]", deltaEvents[0].ItemIDs, origItemID)
	}
	deltaEvents = nil
	deltaMu.Unlock()

	// 3. Cross-scan relocation: delete -> scan (marks missing) -> place at third path -> scan (relocates back to active).
	if err := backend.Delete(movedPath); err != nil {
		t.Fatalf("Delete(moved): %v", err)
	}
	missStats, err := scanner.ScanLibrary(ctx, LibraryTarget{
		LibraryID: 1,
		Kind:      LibraryKindMovie,
		Backend:   backend,
	})
	if err != nil {
		t.Fatalf("missing ScanLibrary: %v", err)
	}
	if missStats.MarkedMissing != 1 || missStats.Relocated != 0 {
		t.Fatalf("unexpected missing scan stats: %+v", missStats)
	}
	if a := repo.assetsByLibPath["1:"+movedPath]; a == nil || a.Status != "missing" {
		t.Fatalf("expected missing status after delete, got %+v", a)
	}

	t2 := t1 + int64(5*time.Minute)
	thirdPath := "Archive/Dune_2024_Final.mkv"
	if err := backend.Put(thirdPath, mkvBytes, t2, ""); err != nil {
		t.Fatalf("Put(third): %v", err)
	}
	reappearStats, err := scanner.ScanLibrary(ctx, LibraryTarget{
		LibraryID: 1,
		Kind:      LibraryKindMovie,
		Backend:   backend,
	})
	if err != nil {
		t.Fatalf("cross-scan relocate ScanLibrary: %v", err)
	}
	if reappearStats.Relocated != 1 || reappearStats.Upserted != 0 || reappearStats.MarkedMissing != 0 || reappearStats.JobsEnqueued != 0 {
		t.Fatalf("unexpected cross-scan relocate stats: %+v", reappearStats)
	}
	thirdAsset := repo.assetsByLibPath["1:"+thirdPath]
	if thirdAsset == nil || thirdAsset.ID != origAssetID || thirdAsset.Status != "active" {
		t.Fatalf("cross-scan relocated asset = %+v, want ID=%d Status=active", thirdAsset, origAssetID)
	}
}

func TestScannerCatalogDeltaEventIncludesItemIDsForSmallScans(t *testing.T) {
	ctx := context.Background()

	var deltaMu sync.Mutex
	var deltaEvents []CatalogDeltaEvent
	onDelta := func(_ context.Context, d CatalogDeltaEvent) {
		deltaMu.Lock()
		deltaEvents = append(deltaEvents, d)
		deltaMu.Unlock()
	}

	t0 := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC).UnixNano()

	// 1. Small 1-item scan populates ItemIDs with the exact item ID.
	smallBackend := storage.NewMemoryBackend()
	smallRepo := newMemoryRepo()
	if err := smallBackend.Put("Arrival (2016)/Arrival (2016).mp4", buildSyntheticMP4(116_000, 0, false), t0, ""); err != nil {
		t.Fatalf("Put(Arrival): %v", err)
	}
	smallScanner := NewScanner(smallRepo, nil, nil, ScannerConfig{Workers: 2, BatchSize: 16, OnCatalogDelta: onDelta})
	stSmall, err := smallScanner.ScanLibrary(ctx, LibraryTarget{
		LibraryID: 101,
		Kind:      LibraryKindMovie,
		Backend:   smallBackend,
	})
	if err != nil {
		t.Fatalf("small ScanLibrary: %v", err)
	}
	if stSmall.Upserted != 1 {
		t.Fatalf("small Upserted = %d, want 1", stSmall.Upserted)
	}
	arrivalItem := smallRepo.itemsByKey[dbScopedCanonicalKey(101, "movie:arrival:2016")]
	if arrivalItem == nil {
		t.Fatal("missing Arrival catalog item")
	}

	deltaMu.Lock()
	if len(deltaEvents) != 1 {
		deltaMu.Unlock()
		t.Fatalf("expected 1 delta event for small scan, got %d", len(deltaEvents))
	}
	if len(deltaEvents[0].ItemIDs) != 1 || deltaEvents[0].ItemIDs[0] != arrivalItem.ID {
		deltaMu.Unlock()
		t.Fatalf("small scan delta ItemIDs = %v, want [%d]", deltaEvents[0].ItemIDs, arrivalItem.ID)
	}
	deltaEvents = nil
	deltaMu.Unlock()

	// 2. Boundary scan of 32 items still populates ItemIDs.
	boundaryBackend := storage.NewMemoryBackend()
	boundaryRepo := newMemoryRepo()
	for i := 1; i <= 32; i++ {
		name := fmt.Sprintf("Boundary Film %02d (2020).mp4", i)
		if err := boundaryBackend.Put(name, buildSyntheticMP4(uint32(60_000+i*100), 0, false), t0, ""); err != nil {
			t.Fatalf("Put(%s): %v", name, err)
		}
	}
	boundaryScanner := NewScanner(boundaryRepo, nil, nil, ScannerConfig{Workers: 4, BatchSize: 16, OnCatalogDelta: onDelta})
	if _, err := boundaryScanner.ScanLibrary(ctx, LibraryTarget{
		LibraryID: 102,
		Kind:      LibraryKindMovie,
		Backend:   boundaryBackend,
	}); err != nil {
		t.Fatalf("boundary ScanLibrary: %v", err)
	}
	deltaMu.Lock()
	if len(deltaEvents) != 1 || len(deltaEvents[0].ItemIDs) != 32 {
		deltaMu.Unlock()
		t.Fatalf("32-item scan delta events = %+v, want 1 event with 32 ItemIDs", deltaEvents)
	}
	deltaEvents = nil
	deltaMu.Unlock()

	// 3. Large scan (>32 items) omits ItemIDs to trigger a full CQRS shard rebuild.
	largeBackend := storage.NewMemoryBackend()
	largeRepo := newMemoryRepo()
	for i := 1; i <= 33; i++ {
		name := fmt.Sprintf("Bulk Film %02d (2021).mp4", i)
		if err := largeBackend.Put(name, buildSyntheticMP4(uint32(60_000+i*100), 0, false), t0, ""); err != nil {
			t.Fatalf("Put(%s): %v", name, err)
		}
	}
	largeScanner := NewScanner(largeRepo, nil, nil, ScannerConfig{Workers: 4, BatchSize: 16, OnCatalogDelta: onDelta})
	stLarge, err := largeScanner.ScanLibrary(ctx, LibraryTarget{
		LibraryID: 103,
		Kind:      LibraryKindMovie,
		Backend:   largeBackend,
	})
	if err != nil {
		t.Fatalf("large ScanLibrary: %v", err)
	}
	if stLarge.Upserted != 33 {
		t.Fatalf("large Upserted = %d, want 33", stLarge.Upserted)
	}
	deltaMu.Lock()
	if len(deltaEvents) != 1 || deltaEvents[0].Upserted != 33 || len(deltaEvents[0].ItemIDs) != 0 {
		deltaMu.Unlock()
		t.Fatalf(">32-item scan delta events = %+v, want 1 event with empty ItemIDs", deltaEvents)
	}
	deltaEvents = nil
	deltaMu.Unlock()

	// 4. Small scan that also marks an asset missing omits ItemIDs.
	if err := smallBackend.Delete("Arrival (2016)/Arrival (2016).mp4"); err != nil {
		t.Fatalf("Delete(Arrival): %v", err)
	}
	if err := smallBackend.Put("Blade Runner (1982)/Blade Runner (1982).mp4", buildSyntheticMP4(117_000, 128, false), t0+int64(time.Minute), ""); err != nil {
		t.Fatalf("Put(Blade Runner): %v", err)
	}
	stMixed, err := smallScanner.ScanLibrary(ctx, LibraryTarget{
		LibraryID: 101,
		Kind:      LibraryKindMovie,
		Backend:   smallBackend,
	})
	if err != nil {
		t.Fatalf("mixed ScanLibrary: %v", err)
	}
	if stMixed.Upserted != 1 || stMixed.MarkedMissing != 1 {
		t.Fatalf("mixed stats = %+v, want Upserted=1 MarkedMissing=1", stMixed)
	}
	deltaMu.Lock()
	defer deltaMu.Unlock()
	if len(deltaEvents) != 1 || len(deltaEvents[0].ItemIDs) != 0 {
		t.Fatalf("mixed scan with MarkedMissing>0 should omit ItemIDs, got %+v", deltaEvents)
	}
}

func TestUnifiedBulkGraphTVHierarchyAndOrdering(t *testing.T) {
	// Deliberately construct an unsorted multi-series, multi-season batch that
	// includes:
	//  - multiple episodes sharing series and seasons
	//  - an episode whose series metadata is initially partial and enriched by a later episode
	//  - an episode without an explicit season (parent must fall back to series)
	//  - multiple ordering schemes on the same season (aired + dvd)
	assets := []ScannedAsset{
		{
			RelPath: "Severance (2022)/Season 1/Severance - S01E02.mkv",
			Parsed: ParsedMedia{
				Kind:               ItemKindEpisode,
				CanonicalKey:       "episode:severance:2022:s01e02",
				Title:              "Half Loop",
				SortTitle:          "Half Loop",
				ReleaseYear:        2022,
				OrderingScheme:     "", // defaults to aired
				SeriesTitle:        "Severance",
				SeriesSortTitle:    "Severance",
				SeriesCanonicalKey: "series:severance:2022",
				SeasonNumber:       1,
				HasSeason:          true,
				SeasonTitle:        "Season 1",
				SeasonCanonicalKey: "season:severance:2022:s01",
				EpisodeNumber:      2,
			},
		},
		{
			RelPath: "Andor (2022)/Season 2/Andor - S02E01.mkv",
			Parsed: ParsedMedia{
				Kind:               ItemKindEpisode,
				CanonicalKey:       "episode:andor:2022:s02e01",
				Title:              "One Year Later",
				OrderingScheme:     "aired",
				SeriesTitle:        "", // missing on first sight; enriched by next Andor episode
				SeriesCanonicalKey: "series:andor:2022",
				SeasonNumber:       2,
				HasSeason:          true,
				SeasonCanonicalKey: "season:andor:2022:s02",
				EpisodeNumber:      1,
			},
		},
		{
			RelPath: "MiniSeries/Part 01.mkv",
			Parsed: ParsedMedia{
				Kind:               ItemKindEpisode,
				CanonicalKey:       "episode:mini:e01",
				Title:              "Part One",
				OrderingScheme:     "aired",
				SeriesTitle:        "The Mini",
				SeriesCanonicalKey: "series:mini",
				HasSeason:          false,
				SeasonCanonicalKey: "",
				SeasonNumber:       0,
				EpisodeNumber:      1,
			},
		},
		{
			RelPath: "Andor (2022)/Season 1/Andor - S01E02.mkv",
			Parsed: ParsedMedia{
				Kind:               ItemKindEpisode,
				CanonicalKey:       "episode:andor:2022:s01e02",
				Title:              "That Would Be Me",
				ReleaseYear:        2022,
				OrderingScheme:     "dvd",
				SeriesTitle:        "Andor",
				SeriesSortTitle:    "Andor",
				SeriesCanonicalKey: "series:andor:2022",
				SeasonNumber:       1,
				HasSeason:          true,
				SeasonTitle:        "Season 1",
				SeasonCanonicalKey: "season:andor:2022:s01",
				EpisodeNumber:      2,
			},
		},
		{
			RelPath: "Andor (2022)/Season 1/Andor - S01E01.mkv",
			Parsed: ParsedMedia{
				Kind:               ItemKindEpisode,
				CanonicalKey:       "episode:andor:2022:s01e01",
				Title:              "Kassa",
				ReleaseYear:        2022,
				OrderingScheme:     "aired",
				SeriesTitle:        "Andor",
				SeriesSortTitle:    "Andor",
				SeriesCanonicalKey: "series:andor:2022",
				SeasonNumber:       1,
				HasSeason:          true,
				SeasonTitle:        "Season 1",
				SeasonCanonicalKey: "season:andor:2022:s01",
				EpisodeNumber:      1,
			},
		},
		{
			RelPath: "Severance (2022)/Season 1/Severance - S01E01.mkv",
			Parsed: ParsedMedia{
				Kind:               ItemKindEpisode,
				CanonicalKey:       "episode:severance:2022:s01e01",
				Title:              "Good News About Hell",
				ReleaseYear:        2022,
				OrderingScheme:     "aired",
				SeriesTitle:        "Severance",
				SeriesSortTitle:    "Severance",
				SeriesCanonicalKey: "series:severance:2022",
				SeasonNumber:       1,
				HasSeason:          true,
				SeasonTitle:        "Season 1",
				SeasonCanonicalKey: "season:severance:2022:s01",
				EpisodeNumber:      1,
			},
		},
	}

	graph := buildIngestBatchGraph(assets)

	// Partition items by level and verify strict (Level ASC, CanonicalKey ASC) lock order.
	for i := 1; i < len(graph.items); i++ {
		prev, cur := graph.items[i-1], graph.items[i]
		if prev.Level > cur.Level || (prev.Level == cur.Level && prev.CanonicalKey >= cur.CanonicalKey) {
			t.Fatalf("graph.items not strictly sorted at %d: prev=%+v cur=%+v", i, prev, cur)
		}
	}

	var series, seasons, episodes []bulkCatalogItem
	for _, it := range graph.items {
		switch it.Kind {
		case ItemKindSeries:
			series = append(series, it)
		case ItemKindSeason:
			seasons = append(seasons, it)
		case ItemKindEpisode:
			episodes = append(episodes, it)
		default:
			t.Fatalf("unexpected kind %q in TV batch", it.Kind)
		}
	}

	// Series must be deduplicated to 3 and strictly sorted by CanonicalKey ASC.
	if len(series) != 3 {
		t.Fatalf("series count = %d, want 3 (%+v)", len(series), series)
	}
	wantSeriesKeys := []string{"series:andor:2022", "series:mini", "series:severance:2022"}
	for i, want := range wantSeriesKeys {
		if series[i].CanonicalKey != want || series[i].Level != catalogLevelRoot {
			t.Fatalf("series[%d] = %+v, want key=%q level=%d", i, series[i], want, catalogLevelRoot)
		}
	}
	// Verify Andor was enriched with explicit title and release year from later episode.
	if series[0].Title != "Andor" || series[0].ReleaseYear != 2022 {
		t.Fatalf("series[0] = %+v, want Title=Andor ReleaseYear=2022", series[0])
	}
	// Verify sort title fallback strips leading article ("The Mini" -> "Mini").
	if series[1].SortTitle != "Mini" {
		t.Fatalf("series[1].SortTitle = %q, want %q", series[1].SortTitle, "Mini")
	}

	// Seasons must be deduplicated to 3 (no season for seasonless MiniSeries) and sorted ASC.
	if len(seasons) != 3 {
		t.Fatalf("seasons count = %d, want 3 (%+v)", len(seasons), seasons)
	}
	wantSeasonKeys := []string{"season:andor:2022:s01", "season:andor:2022:s02", "season:severance:2022:s01"}
	for i, want := range wantSeasonKeys {
		if seasons[i].CanonicalKey != want || seasons[i].Level != catalogLevelSub {
			t.Fatalf("seasons[%d] = %+v, want key=%q level=%d", i, seasons[i], want, catalogLevelSub)
		}
		if seasons[i].ReleaseYear != 0 {
			t.Fatalf("seasons[%d].ReleaseYear = %d, want 0", i, seasons[i].ReleaseYear)
		}
	}
	if seasons[1].Title != "Season 2" || seasons[1].SortTitle != "Season 0002" {
		t.Fatalf("seasons[1] = %+v, want Title='Season 2' SortTitle='Season 0002'", seasons[1])
	}

	// Episodes must contain all 6 items sorted strictly by CanonicalKey ASC.
	if len(episodes) != 6 {
		t.Fatalf("episodes count = %d, want 6", len(episodes))
	}

	// Assign synthetic DB IDs and verify unified Season + Episode ordering rows.
	itemIDByKey := map[string]int64{
		"series:andor:2022":             100,
		"series:mini":                   200,
		"series:severance:2022":         300,
		"season:andor:2022:s01":         1010,
		"season:andor:2022:s02":         1020,
		"season:severance:2022:s01":     3010,
		"episode:andor:2022:s01e01":     10101,
		"episode:andor:2022:s01e02":     10102,
		"episode:andor:2022:s02e01":     10201,
		"episode:mini:e01":              20001,
		"episode:severance:2022:s01e01": 30101,
		"episode:severance:2022:s01e02": 30102,
	}

	// Total orderings = 4 season rows + 6 episode rows = 10 rows, strictly sorted by (ItemID ASC, Scheme ASC).
	allOrds := resolveBulkCatalogOrderings(graph.orderingSpecs, itemIDByKey)
	if len(allOrds) != 10 {
		t.Fatalf("resolved orderings count = %d, want 10 (%+v)", len(allOrds), allOrds)
	}
	for i := 1; i < len(allOrds); i++ {
		prev, cur := allOrds[i-1], allOrds[i]
		if prev.ItemID > cur.ItemID || (prev.ItemID == cur.ItemID && prev.Scheme >= cur.Scheme) {
			t.Fatalf("orderings not strictly sorted at %d: prev=%+v cur=%+v", i, prev, cur)
		}
	}

	type ordLookup struct {
		id     int64
		scheme string
	}
	ordMap := make(map[ordLookup]bulkCatalogOrdering, len(allOrds))
	for _, o := range allOrds {
		ordMap[ordLookup{id: o.ItemID, scheme: o.Scheme}] = o
	}

	// Verify season orderings (including dual schemes aired + dvd on season 1010).
	if o, ok := ordMap[ordLookup{1010, "aired"}]; !ok || o.ParentID == nil || *o.ParentID != 100 || o.SeriesID == nil || *o.SeriesID != 100 || o.GroupNum != 1 || o.ItemNum != 1 {
		t.Fatalf("unexpected season 1010 aired ordering: %+v", o)
	}
	if _, ok := ordMap[ordLookup{1010, "dvd"}]; !ok {
		t.Fatal("missing season 1010 dvd ordering")
	}
	if o, ok := ordMap[ordLookup{1020, "aired"}]; !ok || o.GroupNum != 2 || o.ItemNum != 2 {
		t.Fatalf("unexpected season 1020 ordering: %+v", o)
	}
	if o, ok := ordMap[ordLookup{3010, "aired"}]; !ok || o.ParentID == nil || *o.ParentID != 300 || o.SeriesID == nil || *o.SeriesID != 300 {
		t.Fatalf("unexpected season 3010 ordering: %+v", o)
	}

	// Verify episode orderings (normal episode parents to season; seasonless episode parents directly to series).
	if o := ordMap[ordLookup{10101, "aired"}]; o.ParentID == nil || *o.ParentID != 1010 || o.SeriesID == nil || *o.SeriesID != 100 || o.GroupNum != 1 || o.ItemNum != 1 {
		t.Fatalf("unexpected Andor S01E01 ordering: %+v", o)
	}
	if o := ordMap[ordLookup{10102, "dvd"}]; o.ParentID == nil || *o.ParentID != 1010 || o.SeriesID == nil || *o.SeriesID != 100 || o.GroupNum != 1 || o.ItemNum != 2 {
		t.Fatalf("unexpected Andor S01E02 ordering: %+v", o)
	}
	if o := ordMap[ordLookup{20001, "aired"}]; o.ParentID == nil || *o.ParentID != 200 || o.SeriesID == nil || *o.SeriesID != 200 || o.GroupNum != 0 || o.ItemNum != 1 {
		t.Fatalf("seasonless episode must parent directly to series (200): got %+v", o)
	}
	if o := ordMap[ordLookup{30102, "aired"}]; o.ParentID == nil || *o.ParentID != 3010 || o.SeriesID == nil || *o.SeriesID != 300 || o.GroupNum != 1 || o.ItemNum != 2 {
		t.Fatalf("unexpected Severance S01E02 ordering: %+v", o)
	}
}

func TestUnifiedBulkGraphAllMediaShapesAndColumns(t *testing.T) {
	// Empty input produces an empty graph safely.
	if empty := buildIngestBatchGraph(nil); len(empty.items) != 0 || len(empty.entries) != 0 || len(empty.physicalAssets) != 0 {
		t.Fatalf("expected empty graph for nil input, got %+v", empty)
	}

	// Construct one mixed batch exercising every supported shape:
	//  1. Flat movie with external IDs, streams, sidecar subtitle, and chapters
	//  2. Multi-version movie (4K + 1080p) with merged external IDs
	//  3. Multi-part movie (CD1 + CD2) sharing item & version
	//  4. TV episode with series + season and external IDs (must attach to series)
	//  5. TV episode without series or season and external IDs (must attach to episode, NULL parent/series)
	//  6. Multi-episode TV file (S01E02-E03) with chapter-aligned slices
	//  7. Music album with 2 tracks (DiscNumber/TrackNumber ordering, track external IDs, Album -> SeriesKey)
	movieFlat := ScannedAsset{
		RelPath: "Movies/Arrival (2016)/Arrival (2016) [tmdbid=329865].mkv",
		Parsed:  ParsePath(LibraryKindMovie, "Movies/Arrival (2016)/Arrival (2016) [tmdbid=329865].mkv"),
		Facts: probe.AssetFacts{
			Container:  "mkv",
			DurationMS: 6_960_000,
			Streams: []probe.StreamFacts{
				{Index: 0, Kind: probe.KindVideo, Codec: "hevc", Width: 3840, Height: 2160},
				{Index: 1, Kind: probe.KindAudio, Codec: "aac", Channels: 6, SampleRate: 48000, Language: "eng"},
			},
			Chapters: []probe.ChapterFacts{
				{StartMS: 0, EndMS: 600_000, Title: "Opening"},
				{StartMS: 600_000, EndMS: 1_200_000, Title: "First Contact"},
				// Duplicate start_ms overwrites previous entry deterministically.
				{StartMS: 600_000, EndMS: 1_250_000, Title: "First Contact (Revised)"},
			},
		},
		SidecarSubtitles: []string{"Movies/Arrival (2016)/Arrival (2016) [tmdbid=329865].en.srt"},
	}

	movieV4K := ScannedAsset{
		RelPath: "Movies/Dune (2024)/Dune (2024) [tmdbid=693134] - 4K.mkv",
		Parsed:  ParsePath(LibraryKindMovie, "Movies/Dune (2024)/Dune (2024) [tmdbid=693134] - 4K.mkv"),
		Facts:   probe.AssetFacts{Container: "mkv", DurationMS: 9_960_000},
	}
	movieV1080 := ScannedAsset{
		RelPath: "Movies/Dune (2024)/Dune (2024) [tmdbid=693134] [imdbid=TT15239678] - 1080p.mp4",
		Parsed:  ParsePath(LibraryKindMovie, "Movies/Dune (2024)/Dune (2024) [tmdbid=693134] [imdbid=TT15239678] - 1080p.mp4"),
		Facts:   probe.AssetFacts{Container: "mp4", DurationMS: 9_960_000},
	}

	part1 := ScannedAsset{
		RelPath: "Movies/Matrix (1999)/Matrix (1999) - CD1.mp4",
		Parsed:  ParsePath(LibraryKindMovie, "Movies/Matrix (1999)/Matrix (1999) - CD1.mp4"),
		Facts:   probe.AssetFacts{Container: "mp4", DurationMS: 4_000_000},
	}
	part2 := ScannedAsset{
		RelPath: "Movies/Matrix (1999)/Matrix (1999) - CD2.mp4",
		Parsed:  ParsePath(LibraryKindMovie, "Movies/Matrix (1999)/Matrix (1999) - CD2.mp4"),
		Facts:   probe.AssetFacts{Container: "mp4", DurationMS: 4_200_000},
	}

	tvSingle := ScannedAsset{
		RelPath: "TV/Andor (2022) {tvdb-393189}/Season 1/Andor - S01E01 - Kassa.mkv",
		Parsed:  ParsePath(LibraryKindTV, "TV/Andor (2022) {tvdb-393189}/Season 1/Andor - S01E01 - Kassa.mkv"),
		Facts:   probe.AssetFacts{Container: "mkv", DurationMS: 2_520_000},
	}
	tvMulti := ScannedAsset{
		RelPath: "TV/Andor (2022) {tvdb-393189}/Season 1/Andor - S01E02-E03 - Double Feature.mkv",
		Parsed:  ParsePath(LibraryKindTV, "TV/Andor (2022) {tvdb-393189}/Season 1/Andor - S01E02-E03 - Double Feature.mkv"),
		Facts: probe.AssetFacts{
			Container:  "mkv",
			DurationMS: 5_000_000,
			Chapters: []probe.ChapterFacts{
				{StartMS: 0, EndMS: 2_400_000, Title: "Part 1"},
				{StartMS: 2_400_000, EndMS: 5_000_000, Title: "Part 2"},
			},
		},
	}
	tvOrphan := ScannedAsset{
		RelPath: "TV/Standalone/Special.mkv",
		Parsed: ParsedMedia{
			Kind:          ItemKindEpisode,
			CanonicalKey:  "episode:standalone:e01",
			Title:         "Standalone Special",
			SeasonNumber:  0,
			EpisodeNumber: 1,
			ExternalIDs:   map[string]string{"tmdb": "999001"},
		},
		Facts: probe.AssetFacts{Container: "mkv", DurationMS: 1_800_000},
	}

	track1 := ScannedAsset{
		RelPath: "Music/Daft Punk/Discovery/01 - One More Time.flac",
		Parsed: ParsedMedia{
			Kind:              ItemKindTrack,
			CanonicalKey:      "track:daft:discovery:1:1",
			Title:             "One More Time",
			SortTitle:         "one more time",
			AlbumCanonicalKey: "album:daft:discovery",
			AlbumTitle:        "Discovery",
			AlbumSortTitle:    "discovery",
			DiscNumber:        1,
			TrackNumber:       1,
			ReleaseYear:       2001,
			ExternalIDs:       map[string]string{"musicbrainz": "mb-track-1"},
		},
		Facts: probe.AssetFacts{Container: "flac", DurationMS: 320_000},
	}
	track2 := ScannedAsset{
		RelPath: "Music/Daft Punk/Discovery/02 - Aerodynamic.flac",
		Parsed: ParsedMedia{
			Kind:              ItemKindTrack,
			CanonicalKey:      "track:daft:discovery:1:2",
			Title:             "Aerodynamic",
			SortTitle:         "aerodynamic",
			AlbumCanonicalKey: "album:daft:discovery",
			AlbumTitle:        "Discovery",
			AlbumSortTitle:    "discovery",
			DiscNumber:        1,
			TrackNumber:       2,
			ReleaseYear:       2001,
		},
		Facts: probe.AssetFacts{Container: "flac", DurationMS: 212_000},
	}

	graph := buildIngestBatchGraph([]ScannedAsset{
		track2, movieV4K, tvMulti, part2, movieFlat, tvOrphan, movieV1080, track1, tvSingle, part1,
	})

	// 10 physical files -> 10 physicalAssets sorted strictly by RelPath ASC.
	if len(graph.physicalAssets) != 10 {
		t.Fatalf("physicalAssets = %d, want 10", len(graph.physicalAssets))
	}
	for i := 1; i < len(graph.physicalAssets); i++ {
		if graph.physicalAssets[i-1].Asset.RelPath >= graph.physicalAssets[i].Asset.RelPath {
			t.Fatalf("physicalAssets not sorted by RelPath ASC at %d: %q >= %q",
				i, graph.physicalAssets[i-1].Asset.RelPath, graph.physicalAssets[i].Asset.RelPath)
		}
	}

	// 10 physical files where tvMulti expands to 2 episodes -> 11 logical entries.
	if len(graph.entries) != 11 {
		t.Fatalf("logical entries = %d, want 11", len(graph.entries))
	}

	// Verify catalog items count & level ordering:
	//   Root (level 0): 1 album (album:daft:discovery) + 1 series (series:ext:tvdb:393189) = 2
	//   Sub  (level 1): 1 season (season:ext:tvdb:393189:s01) = 1
	//   Leaf (level 2): 3 movies (arrival, dune, matrix) + 4 episodes (s01e01, s01e02, s01e03, standalone) + 2 tracks = 9
	//   Total = 12 unique catalog_items.
	if len(graph.items) != 12 {
		t.Fatalf("graph.items = %d, want 12 (%+v)", len(graph.items), graph.items)
	}
	itemIDByKey := make(map[string]int64, len(graph.items))
	for i, it := range graph.items {
		itemIDByKey[it.CanonicalKey] = int64(1000 + i)
		if i > 0 {
			prev := graph.items[i-1]
			if prev.Level > it.Level || (prev.Level == it.Level && prev.CanonicalKey >= it.CanonicalKey) {
				t.Fatalf("items not sorted by (Level, CanonicalKey) at %d: prev=%+v cur=%+v", i, prev, it)
			}
		}
	}

	// Verify external IDs target & merging:
	//  - Dune movie merges tmdb=693134 + imdb=tt15239678 (lowercased!)
	//  - Andor episode attaches tvdb=393189 to series item (NOT episode)
	//  - Standalone orphan episode attaches tmdb=999001 to episode item itself
	//  - Music track attaches musicbrainz=mb-track-1 to track item
	extByItem := resolveBulkExternalIDs(graph.externalIDsByKey, itemIDByKey)
	duneID := itemIDByKey[movieV4K.Parsed.CanonicalKey]
	if extByItem[duneID]["tmdb"] != "693134" || extByItem[duneID]["imdb"] != "tt15239678" {
		t.Fatalf("Dune merged external IDs = %v, want tmdb=693134 imdb=tt15239678", extByItem[duneID])
	}
	andorSeriesID := itemIDByKey[tvSingle.Parsed.SeriesCanonicalKey]
	if extByItem[andorSeriesID]["tvdb"] != "393189" {
		t.Fatalf("Andor series external IDs = %v, want tvdb=393189", extByItem[andorSeriesID])
	}
	if _, onEp := extByItem[itemIDByKey[tvSingle.Parsed.CanonicalKey]]; onEp {
		t.Fatal("TV episode with series should attach external IDs to series, not episode")
	}
	if extByItem[itemIDByKey["episode:standalone:e01"]]["tmdb"] != "999001" {
		t.Fatalf("standalone episode external IDs = %v, want tmdb=999001", extByItem[itemIDByKey["episode:standalone:e01"]])
	}
	if extByItem[itemIDByKey["track:daft:discovery:1:1"]]["musicbrainz"] != "mb-track-1" {
		t.Fatalf("track external IDs = %v, want musicbrainz=mb-track-1", extByItem[itemIDByKey["track:daft:discovery:1:1"]])
	}

	// Verify catalog_orderings cover season (1), episodes (4, incl. orphan with NULL parent/series), and music tracks (2) = 7 rows.
	orderings := resolveBulkCatalogOrderings(graph.orderingSpecs, itemIDByKey)
	if len(orderings) != 7 {
		t.Fatalf("orderings = %d, want 7 (%+v)", len(orderings), orderings)
	}
	ordByItem := make(map[int64]bulkCatalogOrdering, len(orderings))
	for _, o := range orderings {
		ordByItem[o.ItemID] = o
	}
	if o := ordByItem[itemIDByKey["episode:standalone:e01"]]; o.ParentID != nil || o.SeriesID != nil || o.ItemNum != 1 {
		t.Fatalf("orphan episode ordering should have nil parent/series: %+v", o)
	}
	albumID := itemIDByKey["album:daft:discovery"]
	if o := ordByItem[itemIDByKey["track:daft:discovery:1:2"]]; o.ParentID == nil || *o.ParentID != albumID || o.SeriesID == nil || *o.SeriesID != albumID || o.GroupNum != 1 || o.ItemNum != 2 {
		t.Fatalf("track 2 ordering = %+v, want parent/series=%d disc=1 track=2", o, albumID)
	}

	// Verify playable_segments across multi-episode (chapter slices, part_index=0),
	// multi-part (part_index=1 & 2 on same version), and multi-version (distinct versions).
	versionIDByKey := make(map[versionCacheKey]int64)
	nextVerID := int64(2000)
	for _, e := range graph.entries {
		vk := versionCacheKey{itemID: itemIDByKey[e.ItemKey], label: e.VersionLabel}
		if _, ok := versionIDByKey[vk]; !ok {
			nextVerID++
			versionIDByKey[vk] = nextVerID
		}
	}
	// Matrix CD1 + CD2 share 1 version; Dune 4K + 1080p get 2 distinct versions.
	matrixID := itemIDByKey[part1.Parsed.CanonicalKey]
	if len(versionIDByKey) != 10 {
		t.Fatalf("distinct versions = %d, want 10 (11 entries minus 1 shared Matrix version)", len(versionIDByKey))
	}
	if versionIDByKey[versionCacheKey{itemID: duneID, label: "4K"}] == versionIDByKey[versionCacheKey{itemID: duneID, label: "1080p"}] {
		t.Fatal("multi-version Dune must resolve to two distinct version IDs")
	}

	assetIDByPath := make(map[string]int64, len(graph.physicalAssets))
	physAssets := make([]ScannedAsset, len(graph.physicalAssets))
	for i, pa := range graph.physicalAssets {
		assetIDByPath[pa.Asset.RelPath] = int64(3000 + i)
		physAssets[i] = pa.Asset
	}

	segs := buildBulkPlayableSegments(graph.entries, itemIDByKey, versionIDByKey, assetIDByPath)
	if len(segs) != 11 {
		t.Fatalf("playable_segments = %d, want 11", len(segs))
	}
	for i := 1; i < len(segs); i++ {
		if segs[i-1].VersionID > segs[i].VersionID ||
			(segs[i-1].VersionID == segs[i].VersionID && segs[i-1].PartIndex >= segs[i].PartIndex) {
			t.Fatalf("playable_segments not sorted by (VersionID, PartIndex) at %d: %+v >= %+v", i, segs[i-1], segs[i])
		}
	}
	// Multi-episode S01E02 & S01E03 share the same physical asset ID with chapter-aligned non-overlapping windows.
	ep2Key := ExpandMultiEpisodeParsed(tvMulti.Parsed, 2).CanonicalKey
	ep3Key := ExpandMultiEpisodeParsed(tvMulti.Parsed, 3).CanonicalKey
	ep2Ver := versionIDByKey[versionCacheKey{itemID: itemIDByKey[ep2Key], label: DefaultVersionLabel}]
	ep3Ver := versionIDByKey[versionCacheKey{itemID: itemIDByKey[ep3Key], label: DefaultVersionLabel}]
	multiAssetID := assetIDByPath[tvMulti.RelPath]
	var ep2Seg, ep3Seg bulkPlayableSegment
	var matrixParts []int
	matrixVer := versionIDByKey[versionCacheKey{itemID: matrixID, label: DefaultVersionLabel}]
	for _, s := range segs {
		switch s.VersionID {
		case ep2Ver:
			ep2Seg = s
		case ep3Ver:
			ep3Seg = s
		case matrixVer:
			matrixParts = append(matrixParts, s.PartIndex)
		}
	}
	if ep2Seg.AssetID != multiAssetID || ep2Seg.PartIndex != 0 || ep2Seg.StartMS != 0 || ep2Seg.EndMS != 2_400_000 {
		t.Fatalf("unexpected multi-ep E02 segment: %+v", ep2Seg)
	}
	if ep3Seg.AssetID != multiAssetID || ep3Seg.PartIndex != 0 || ep3Seg.StartMS != 2_400_000 || ep3Seg.EndMS != 5_000_000 {
		t.Fatalf("unexpected multi-ep E03 segment: %+v", ep3Seg)
	}
	if !slices.Equal(matrixParts, []int{1, 2}) {
		t.Fatalf("multi-part Matrix segment part indices = %v, want [1 2]", matrixParts)
	}

	// Verify streams (2 embedded + 1 external sidecar on Arrival) and chapters
	// (2 deduped on Arrival + 1 promoted Opening intro + 2 on tvMulti = 4 chapters + 1 intro).
	var totalStreams, totalChapters, promotedIntros int
	var arrivalExtStream pg.AssetStreamJSON
	foundArrivalRevised := false
	for i := range physAssets {
		rawStreams, err := encodeScannedAssetStreams(&physAssets[i])
		if err != nil {
			t.Fatalf("encodeScannedAssetStreams(%s): %v", physAssets[i].RelPath, err)
		}
		decodedStreams, err := pg.DecodeAssetStreams([]byte(rawStreams))
		if err != nil {
			t.Fatalf("DecodeAssetStreams(%s): %v", physAssets[i].RelPath, err)
		}
		totalStreams += len(decodedStreams)
		if physAssets[i].RelPath == movieFlat.RelPath && len(decodedStreams) == 3 {
			arrivalExtStream = decodedStreams[2]
		}

		rawChaps, err := encodeScannedAssetChapters(&physAssets[i])
		if err != nil {
			t.Fatalf("encodeScannedAssetChapters(%s): %v", physAssets[i].RelPath, err)
		}
		decodedChaps, err := pg.DecodeAssetMarkers([]byte(rawChaps))
		if err != nil {
			t.Fatalf("DecodeAssetMarkers(%s): %v", physAssets[i].RelPath, err)
		}
		for _, ch := range decodedChaps {
			switch ch.Kind {
			case "chapter":
				totalChapters++
			case "intro":
				promotedIntros++
			}
		}
		if physAssets[i].RelPath == movieFlat.RelPath {
			for _, ch := range decodedChaps {
				if ch.Kind == "chapter" && ch.StartMS == 600_000 {
					if ch.EndMS != 1_250_000 || ch.Title != "First Contact (Revised)" {
						t.Fatalf("duplicate chapter start_ms not overwritten: end=%d title=%q", ch.EndMS, ch.Title)
					}
					foundArrivalRevised = true
				}
			}
		}
	}
	if totalStreams != 3 {
		t.Fatalf("total decoded streams = %d, want 3", totalStreams)
	}
	if !arrivalExtStream.IsExternal || arrivalExtStream.StreamIndex != 2 || arrivalExtStream.Language != "en" {
		t.Fatalf("unexpected external sidecar stream: idx=%d ext=%v lang=%q", arrivalExtStream.StreamIndex, arrivalExtStream.IsExternal, arrivalExtStream.Language)
	}

	// Verify buildProbedMediaStreamRows preserves external blob_key and re-indexes past embedded streams.
	probedRows := buildProbedMediaStreamRows(
		999,
		[]probe.StreamFacts{{Index: 0, Kind: probe.KindVideo, Codec: "hevc"}, {Index: 2, Kind: probe.KindAudio, Codec: "eac3"}},
		[]preservedExternalStream{{kind: "subtitle", codec: "ass", language: "zh", title: "Chinese", isForced: true, blobKey: "subs/999/zh.ass"}},
	)
	if len(probedRows) != 3 || probedRows[2].StreamIndex != 3 || !probedRows[2].IsExternal || probedRows[2].BlobKey != "subs/999/zh.ass" {
		t.Fatalf("unexpected probedRows external stream: %+v", probedRows)
	}

	if totalChapters != 4 || promotedIntros != 1 {
		t.Fatalf("decoded markers: chapters=%d promotedIntros=%d, want (4, 1)", totalChapters, promotedIntros)
	}
	if !foundArrivalRevised {
		t.Fatal("missing Arrival revised chapter at 600_000ms")
	}

	// Verify duplicate RelPath in a single batch is safely deduplicated in physicalAssets.
	dupGraph := buildIngestBatchGraph([]ScannedAsset{movieFlat, movieFlat})
	if len(dupGraph.physicalAssets) != 1 {
		t.Fatalf("duplicate RelPath physicalAssets = %d, want 1", len(dupGraph.physicalAssets))
	}
}

func TestBulkMediaStreamColumnsPreservesInterlaced(t *testing.T) {
	assets := []ScannedAsset{
		{
			RelPath: "Interlaced (2004).mkv",
			Facts: probe.AssetFacts{
				Streams: []probe.StreamFacts{
					{Index: 0, Kind: probe.KindVideo, Codec: "h264", Width: 1920, Height: 1080, Interlaced: false},
					// Duplicate stream index 0 should overwrite prior entry including Interlaced.
					{Index: 0, Kind: probe.KindVideo, Codec: "hevc", Width: 1920, Height: 1080, Interlaced: true},
					{Index: 1, Kind: probe.KindAudio, Codec: "aac", Channels: 2, SampleRate: 48000, Interlaced: false},
				},
			},
		},
		{
			RelPath: "Progressive (2024).mp4",
			Facts: probe.AssetFacts{
				Streams: []probe.StreamFacts{
					{Index: 0, Kind: probe.KindVideo, Codec: "h264", Width: 1920, Height: 1080, Interlaced: false},
				},
			},
		},
	}
	raw0, err := encodeScannedAssetStreams(&assets[0])
	if err != nil {
		t.Fatalf("encodeScannedAssetStreams(0): %v", err)
	}
	s0, err := pg.DecodeAssetStreams([]byte(raw0))
	if err != nil {
		t.Fatalf("DecodeAssetStreams(0): %v", err)
	}
	raw1, err := encodeScannedAssetStreams(&assets[1])
	if err != nil {
		t.Fatalf("encodeScannedAssetStreams(1): %v", err)
	}
	s1, err := pg.DecodeAssetStreams([]byte(raw1))
	if err != nil {
		t.Fatalf("DecodeAssetStreams(1): %v", err)
	}
	if len(s0) != 2 || len(s1) != 1 {
		t.Fatalf("expected (2, 1) streams, got (%d, %d)", len(s0), len(s1))
	}
	if s0[0].Codec != "hevc" || !s0[0].IsInterlaced {
		t.Fatalf("s0[0] expected codec=hevc interlaced=true, got codec=%q interlaced=%v", s0[0].Codec, s0[0].IsInterlaced)
	}
	if s0[1].Codec != "aac" || s0[1].IsInterlaced {
		t.Fatalf("s0[1] expected codec=aac interlaced=false, got codec=%q interlaced=%v", s0[1].Codec, s0[1].IsInterlaced)
	}
	if s1[0].Codec != "h264" || s1[0].IsInterlaced {
		t.Fatalf("s1[0] expected codec=h264 interlaced=false, got codec=%q interlaced=%v", s1[0].Codec, s1[0].IsInterlaced)
	}
}

func TestMatcherRobustness(t *testing.T) {
	// 1. Multi-episode files: S01E01E02, S01E01-E02, S01E01-02 (no -E02 leak into title).
	for _, tc := range []struct {
		path      string
		wantEp    int
		wantEndEp int
		wantTitle string
	}{
		{"Show/Season 1/Show.S01E01E02.Pilot.1080p.mkv", 1, 2, "Pilot"},
		{"Show/Season 1/Show - S01E01-E02 - The Beginning.mkv", 1, 2, "The Beginning"},
		{"Show/Season 1/Show.S01E01-02.mkv", 1, 2, "Episode 1"},
		{"Show/Season 1/Show.S01E03-E05.Three.Part.mkv", 3, 5, "Three Part"},
	} {
		got := ParsePath(LibraryKindTV, tc.path)
		if got.Kind != ItemKindEpisode || got.SeasonNumber != 1 || got.EpisodeNumber != tc.wantEp || got.EndEpisodeNumber != tc.wantEndEp || got.Title != tc.wantTitle {
			t.Errorf("ParsePath(%q) = {kind=%s s=%d e=%d end=%d title=%q}, want {s=1 e=%d end=%d title=%q}",
				tc.path, got.Kind, got.SeasonNumber, got.EpisodeNumber, got.EndEpisodeNumber, got.Title,
				tc.wantEp, tc.wantEndEp, tc.wantTitle)
		}
	}

	// 2. Anime absolute numbering.
	anime1 := ParsePath(LibraryKindMixed, "[SubsPlease] Frieren - 01 [1080p].mkv")
	if anime1.Kind != ItemKindEpisode || anime1.SeriesTitle != "Frieren" || anime1.EpisodeNumber != 1 || anime1.VersionLabel != "1080p" {
		t.Fatalf("unexpected anime1 parse: %+v", anime1)
	}
	anime2 := ParsePath(LibraryKindTV, "One Piece - 012 (1080p).mkv")
	if anime2.Kind != ItemKindEpisode || anime2.SeriesTitle != "One Piece" || anime2.EpisodeNumber != 12 || anime2.VersionLabel != "1080p" {
		t.Fatalf("unexpected anime2 parse: %+v", anime2)
	}

	// 3. Date-based TV episodes.
	date1 := ParsePath(LibraryKindMixed, "Daily.Show.2024.05.01.mkv")
	if date1.Kind != ItemKindEpisode || date1.SeriesTitle != "Daily Show" || date1.AirDate != "2024-05-01" || date1.SeasonNumber != 2024 || date1.EpisodeNumber != 501 {
		t.Fatalf("unexpected date1 parse: %+v", date1)
	}
	date2 := ParsePath(LibraryKindTV, "Late Night/Late Night - 2024-05-01 - Special Guest [1080p].mkv")
	if date2.Kind != ItemKindEpisode || date2.SeriesTitle != "Late Night" || date2.AirDate != "2024-05-01" || date2.Title != "Special Guest" || date2.VersionLabel != "1080p" {
		t.Fatalf("unexpected date2 parse: %+v", date2)
	}

	// 4. Provider ID tags stripped cleanly from Title and VersionLabel into ExternalIDs.
	prov1 := ParsePath(LibraryKindMovie, "The Matrix (1999) {tmdb-603} {imdb-tt0133093}/The Matrix (1999) [tmdbid=603] - 4K.mkv")
	if prov1.Title != "The Matrix" || prov1.ReleaseYear != 1999 || prov1.VersionLabel != "4K" ||
		prov1.ExternalIDs["tmdb"] != "603" || prov1.ExternalIDs["imdb"] != "tt0133093" {
		t.Fatalf("unexpected prov1 parse: %+v", prov1)
	}
	prov2 := ParsePath(LibraryKindMovie, "Inception (2010) [tmdb-27205] [imdbid-tt1375666].mkv")
	if prov2.Title != "Inception" || prov2.ReleaseYear != 2010 || prov2.VersionLabel != DefaultVersionLabel ||
		prov2.ExternalIDs["tmdb"] != "27205" || prov2.ExternalIDs["imdb"] != "tt1375666" {
		t.Fatalf("unexpected prov2 parse: %+v", prov2)
	}
	provTV := ParsePath(LibraryKindTV, "Breaking Bad (2008) {tvdb-81189}/Season 1/Breaking Bad - S01E01 {tmdb-1396}.mkv")
	if provTV.SeriesTitle != "Breaking Bad" || provTV.ReleaseYear != 2008 || provTV.VersionLabel != DefaultVersionLabel ||
		provTV.ExternalIDs["tvdb"] != "81189" || provTV.ExternalIDs["tmdb"] != "1396" {
		t.Fatalf("unexpected provTV parse: %+v", provTV)
	}

	// 5. Bare-year false positives vs valid scene bare years.
	ww1 := ParsePath(LibraryKindMovie, "Wonder Woman 1984 (2020).mkv")
	if ww1.Title != "Wonder Woman 1984" || ww1.ReleaseYear != 2020 {
		t.Fatalf("unexpected ww1 parse: %+v", ww1)
	}
	ww2 := ParsePath(LibraryKindMovie, "Wonder.Woman.1984.mkv")
	if ww2.Title != "Wonder Woman 1984" || ww2.ReleaseYear != 0 {
		t.Fatalf("unexpected ww2 parse: %+v", ww2)
	}
	ww3 := ParsePath(LibraryKindMovie, "Wonder Woman 1984 (2020)/Wonder.Woman.1984.mkv")
	if ww3.Title != "Wonder Woman 1984" || ww3.ReleaseYear != 2020 {
		t.Fatalf("unexpected ww3 parse: %+v", ww3)
	}
	br1 := ParsePath(LibraryKindMovie, "Blade.Runner.2049.mkv")
	if br1.Title != "Blade Runner 2049" || br1.ReleaseYear != 0 {
		t.Fatalf("unexpected br1 parse: %+v", br1)
	}
	br2 := ParsePath(LibraryKindMovie, "Blade.Runner.2049.2017.2160p.REMUX.mkv")
	if br2.Title != "Blade Runner 2049" || br2.ReleaseYear != 2017 || br2.VersionLabel != "2160p REMUX" {
		t.Fatalf("unexpected br2 parse: %+v", br2)
	}
	duneScene := ParsePath(LibraryKindMovie, "Dune.2021.2160p.WEB-DL.mkv")
	if duneScene.Title != "Dune" || duneScene.ReleaseYear != 2021 || duneScene.VersionLabel != "2160p WEB-DL" {
		t.Fatalf("unexpected duneScene parse: %+v", duneScene)
	}

	// 6. Ignore raw Blu-ray/DVD disc fragments.
	for _, discPath := range []string{
		"Movies/Avatar/BDMV/STREAM/00001.m2ts",
		"Movies/Avatar/BDMV/BACKUP/00001.m2ts",
		"Movies/Avatar/CERTIFICATE/id.bdmv",
		"Movies/Classic/VIDEO_TS/VTS_01_1.ts",
	} {
		if !IsDiscFragment(discPath) || IsMediaFile(discPath) {
			t.Errorf("expected %q to be treated as ignored disc fragment", discPath)
		}
	}
	if IsDiscFragment("Movies/Avatar/Avatar.m2ts") || !IsMediaFile("Movies/Avatar/Avatar.m2ts") {
		t.Error("regular .m2ts outside BDMV must remain a valid media file")
	}

	// 6b. Ignore auxiliary media-server and NAS system subtrees (backdrops, trailers, @eaDir, #recycle).
	for _, ignoredPath := range []string{
		"Movies/Dune (2024)/backdrops/goby/021997e47369fa9d1976aab21e608561a6a259c114a85ad221fda452c74855f4/gen-00e0db73.mp4",
		"Shows/Andor (2022)/Season 1/backdrops/goby/abcdef/gen-1234.mp4",
		"Movies/Dune (2024)/Trailers/trailer.mp4",
		"Movies/Dune (2024)/@eaDir/Dune.mkv/poster.jpg",
		"#recycle/Old Movie (2020)/Old Movie (2020).mkv",
		"@Recycle/Old Movie (2020)/Old Movie (2020).mkv",
		"Movies/Dune (2024)/extrafanart/fanart1.jpg",
		"Shows/Andor (2022)/theme-music/theme.mp3",
	} {
		if IsMediaFile(ignoredPath) {
			t.Errorf("expected %q not to be treated as a media file", ignoredPath)
		}
		if got := classifyCleanPath(normalizeRelPath(ignoredPath)); got != scanFileNone {
			t.Errorf("expected classifyCleanPath(%q) = scanFileNone, got %v", ignoredPath, got)
		}
	}
	if !IsMediaFile("Movies/Backdrops (2020)/Backdrops (2020).mkv") {
		t.Error("movie folder merely containing 'Backdrops' with year must remain a valid media file")
	}

	// 7. Parent-directory tvshow.nfo matching.
	if !matchesMetadataSidecar("Andor/Season 1/Andor - S01E01.mkv", "Andor/tvshow.nfo") {
		t.Error("expected Andor/tvshow.nfo to match episode in Andor/Season 1/")
	}
	if matchesMetadataSidecar("Andor/Season 1/Andor - S01E01.mkv", "OtherShow/tvshow.nfo") {
		t.Error("unrelated parent tvshow.nfo must not match")
	}
}

type failingOpenBackend struct {
	storage.Backend
	failPaths map[string]error
}

func (b *failingOpenBackend) OpenReaderAt(ctx context.Context, relPath string) (storage.ReaderAtCloser, int64, error) {
	if err, ok := b.failPaths[relPath]; ok {
		return nil, 0, err
	}
	return b.Backend.OpenReaderAt(ctx, relPath)
}

type failingProber struct {
	failPath string
	err      error
}

func (p *failingProber) Probe(_ context.Context, _ storage.Backend, relPath string) (probe.AssetFacts, error) {
	if relPath == p.failPath {
		return probe.AssetFacts{}, p.err
	}
	return probe.AssetFacts{Container: "mkv", ProbeSource: probe.SourceRust}, nil
}

func TestScannerSingleFileErrorToleranceAndDiscFragmentSkip(t *testing.T) {
	ctx := context.Background()
	mem := storage.NewMemoryBackend()
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC).UnixNano()

	goodMP4 := buildSyntheticMP4(60_000, 0, false)
	for i := 1; i <= 4; i++ {
		_ = mem.Put(fmt.Sprintf("Movies/Healthy %d (2024).mp4", i), goodMP4, t0, "")
	}
	_ = mem.Put("Movies/Unreadable (2024).mp4", goodMP4, t0, "")
	_ = mem.Put("Movies/CorruptFallback (2024).avi", []byte("not-a-valid-container"), t0, "")
	// Raw Blu-ray fragments must be ignored without probing or errors.
	_ = mem.Put("Movies/Bluray/BDMV/STREAM/00001.m2ts", []byte("raw-stream"), t0, "")
	_ = mem.Put("Movies/Bluray/BDMV/BACKUP/00002.m2ts", []byte("raw-backup"), t0, "")
	_ = mem.Put("Movies/DVD/VIDEO_TS/VTS_01_1.ts", []byte("raw-dvd"), t0, "")
	_ = mem.Put(storage.StagePreviewDir+"/10/theme.mp4", goodMP4, t0, "")
	_ = mem.Put(storage.StagePreviewDir+"/10/theme.mp3", []byte("theme-only audio"), t0, "")
	_ = mem.Put("Movies/Healthy 1 (2024)/backdrops/goby/deadbeef/gen-1234.mp4", goodMP4, t0, "")
	_ = mem.Put("Movies/Healthy 1 (2024)/@eaDir/Healthy 1 (2024).mp4/thumb.mp4", goodMP4, t0, "")
	_ = mem.Put("#recycle/Deleted (2020)/Deleted (2020).mp4", goodMP4, t0, "")

	backend := &failingOpenBackend{
		Backend: mem,
		failPaths: map[string]error{
			"Movies/Unreadable (2024).mp4": errors.New("simulated EIO"),
		},
	}
	prober := &failingProber{
		failPath: "Movies/CorruptFallback (2024).avi",
		err:      errors.New("simulated rust probe failure"),
	}

	repo := newMemoryRepo()
	scanner := NewScanner(repo, nil, prober, ScannerConfig{Workers: 4, BatchSize: 2, SyncProbe: true})

	stats, err := scanner.ScanLibrary(ctx, LibraryTarget{
		LibraryID: 1,
		Kind:      LibraryKindMovie,
		Backend:   backend,
	})
	if err != nil {
		t.Fatalf("ScanLibrary must tolerate per-file errors, got err=%v", err)
	}
	if stats.Upserted != 4 || stats.Errors != 2 {
		t.Fatalf("unexpected stats: upserted=%d errors=%d (want 4 and 2)", stats.Upserted, stats.Errors)
	}
	if len(stats.ItemIDs) != 4 {
		t.Fatalf("expected 4 touched ItemIDs, got %v", stats.ItemIDs)
	}

	// Context cancellation must still abort and return context.Canceled.
	cancelBackend := &failingOpenBackend{
		Backend: mem,
		failPaths: map[string]error{
			"Movies/Healthy 1 (2024).mp4": context.Canceled,
		},
	}
	repo2 := newMemoryRepo()
	scanner2 := NewScanner(repo2, nil, nil, ScannerConfig{Workers: 2, BatchSize: 4})
	if _, err := scanner2.ScanLibrary(ctx, LibraryTarget{LibraryID: 2, Kind: LibraryKindMovie, Backend: cancelBackend}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled to abort scan, got %v", err)
	}
}

func TestScannerParallelRelocationAndSidecarChangeDetection(t *testing.T) {
	ctx := context.Background()
	mem := storage.NewMemoryBackend()
	repo := newMemoryRepo()
	queue := newRecordingJobQueue()
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC).UnixNano()
	t1 := t0 + int64(time.Minute)

	// 1. Cold scan TV show with parent tvshow.nfo/poster/fanart and season.nfo.
	ep1 := buildSyntheticMKV(42_000, 1920, 1080, false)
	ep2 := buildSyntheticMP4(43_000, 32, false)
	_ = mem.Put("Andor (2022)/tvshow.nfo", []byte("<tvshow><title>Andor</title></tvshow>"), t0, "")
	_ = mem.Put("Andor (2022)/poster.jpg", []byte("poster"), t0, "")
	_ = mem.Put("Andor (2022)/fanart.jpg", []byte("fanart"), t0, "")
	_ = mem.Put("Andor (2022)/Season 1/season.nfo", []byte("<season><seasonnumber>1</seasonnumber></season>"), t0, "")
	_ = mem.Put("Andor (2022)/Season 1/Andor - S01E01.mkv", ep1, t0, "")
	_ = mem.Put("Andor (2022)/Season 1/Andor - S01E02.mp4", ep2, t0, "")

	scanner := NewScanner(repo, queue, nil, ScannerConfig{Workers: 4, BatchSize: 64})
	coldStats, err := scanner.ScanLibrary(ctx, LibraryTarget{LibraryID: 7, Kind: LibraryKindTV, Backend: mem})
	if err != nil {
		t.Fatalf("cold scan: %v", err)
	}
	if coldStats.Upserted != 2 || coldStats.JobsEnqueued != 2 {
		t.Fatalf("expected 2 upserts and 2 jobs (series+season sidecar; episode sidecars on media_assets.local_ingest_hints), got %+v", coldStats)
	}

	// Inspect claimed container sidecar jobs + episode local_ingest_hints with SidecarHintsKnown=true.
	jobsByKind := make(map[string][]MetadataImportPayload)
	for {
		j, err := queue.ClaimNext(ctx, "w1", []string{jobs.KindSidecarImport, jobs.KindMetadataScrape}, time.Minute)
		if err != nil || j == nil {
			break
		}
		var p MetadataImportPayload
		if err := json.Unmarshal(j.Payload, &p); err != nil {
			t.Fatalf("unmarshal payload: %v", err)
		}
		jobsByKind[p.Kind] = append(jobsByKind[p.Kind], p)
		_ = queue.Complete(ctx, j.ID, "w1")
	}
	for _, a := range repo.assetsByLibPath {
		for _, item := range a.LocalIngestHints.SidecarItems {
			jobsByKind[item.Kind] = append(jobsByKind[item.Kind], item)
		}
	}
	if len(jobsByKind[ItemKindSeries]) != 1 || len(jobsByKind[ItemKindSeason]) != 1 || len(jobsByKind[ItemKindEpisode]) != 2 {
		t.Fatalf("unexpected job kinds: series=%d season=%d episode=%d",
			len(jobsByKind[ItemKindSeries]), len(jobsByKind[ItemKindSeason]), len(jobsByKind[ItemKindEpisode]))
	}
	seriesJob := jobsByKind[ItemKindSeries][0]
	if !seriesJob.SidecarHintsKnown ||
		!slices.Equal(seriesJob.SidecarMetadata, []string{"Andor (2022)/tvshow.nfo"}) ||
		!slices.Equal(seriesJob.SidecarPosters, []string{"Andor (2022)/poster.jpg"}) ||
		!slices.Equal(seriesJob.SidecarBackdrops, []string{"Andor (2022)/fanart.jpg"}) {
		t.Fatalf("unexpected series job sidecar hints: %+v", seriesJob)
	}
	seasonJob := jobsByKind[ItemKindSeason][0]
	if !seasonJob.SidecarHintsKnown || !slices.Equal(seasonJob.SidecarMetadata, []string{"Andor (2022)/Season 1/season.nfo"}) {
		t.Fatalf("unexpected season job sidecar hints: %+v", seasonJob)
	}

	// 2. Sidecar edit on unchanged media file triggers MetadataImport with hints.
	_ = mem.Put("Andor (2022)/Season 1/Andor - S01E01.nfo", []byte("<episodedetails><title>Kassa</title></episodedetails>"), t1, "")
	sidecarStats, err := scanner.ScanLibrary(ctx, LibraryTarget{LibraryID: 7, Kind: LibraryKindTV, Backend: mem})
	if err != nil {
		t.Fatalf("sidecar change scan: %v", err)
	}
	if sidecarStats.UnchangedSkipped != 2 || sidecarStats.Upserted != 0 || sidecarStats.JobsEnqueued != 1 {
		t.Fatalf("expected 2 unchanged, 0 upserts, 1 sidecar re-import job, got %+v", sidecarStats)
	}
	j, err := queue.ClaimNext(ctx, "w1", []string{jobs.KindSidecarImport}, time.Minute)
	if err != nil || j == nil {
		t.Fatalf("expected sidecar metadata job, got j=%v err=%v", j, err)
	}
	var sp MetadataImportPayload
	_ = json.Unmarshal(j.Payload, &sp)
	if !sp.SidecarHintsKnown || len(sp.SidecarMetadata) == 0 || sp.SidecarMetadata[0] != "Andor (2022)/Season 1/Andor - S01E01.nfo" {
		t.Fatalf("unexpected sidecar re-import hints: %+v", sp)
	}
	_ = queue.Complete(ctx, j.ID, "w1")

	// 3. Parallel Phase 1.5 relocation of multiple moved files with 1 failing unreadable candidate.
	_ = mem.Delete("Andor (2022)/Season 1/Andor - S01E01.mkv")
	_ = mem.Delete("Andor (2022)/Season 1/Andor - S01E02.mp4")
	_ = mem.Put("Archive/Andor (2022)/Season 1/Andor - S01E01.mkv", ep1, t1, "")
	_ = mem.Put("Archive/Andor (2022)/Season 1/Andor - S01E02.mp4", ep2, t1, "")
	_ = mem.Put("Archive/Broken.mkv", ep1, t1, "") // same size as ep1, will fail OpenReaderAt

	relocBackend := &failingOpenBackend{
		Backend: mem,
		failPaths: map[string]error{
			"Archive/Broken.mkv": errors.New("simulated EIO during relocation fingerprint"),
		},
	}
	relocStats, err := scanner.ScanLibrary(ctx, LibraryTarget{LibraryID: 7, Kind: LibraryKindTV, Backend: relocBackend})
	if err != nil {
		t.Fatalf("parallel relocation scan failed: %v", err)
	}
	if relocStats.Relocated != 2 || relocStats.Errors != 1 || relocStats.MarkedMissing != 0 {
		t.Fatalf("unexpected parallel relocation stats: %+v", relocStats)
	}
}

func TestMultiEpisodeSpanSliceComputationAndExpansion(t *testing.T) {
	// 1. ParsePath extracts S01E01-E02 multi-episode span and unified bulk graph expands it natively.
	parsed := ParsePath(LibraryKindTV, "My Show/Season 01/My.Show.S01E01-E02.mkv")
	if parsed.Kind != ItemKindEpisode || parsed.SeasonNumber != 1 || parsed.EpisodeNumber != 1 || parsed.EndEpisodeNumber != 2 {
		t.Fatalf("unexpected parsed multi-episode: %+v", parsed)
	}
	if span := MultiEpisodeSpan(parsed); span != 2 {
		t.Fatalf("MultiEpisodeSpan = %d, want 2", span)
	}

	single := ParsePath(LibraryKindTV, "My Show/Season 01/My.Show.S01E03.mkv")
	graph := buildIngestBatchGraph([]ScannedAsset{
		{RelPath: parsed.RelPath, Parsed: parsed, Facts: probe.AssetFacts{DurationMS: 5_400_000}},
		{RelPath: single.RelPath, Parsed: single, Facts: probe.AssetFacts{DurationMS: 2_700_000}},
	})
	if len(graph.physicalAssets) != 2 || len(graph.entries) != 3 {
		t.Fatalf("unified bulk graph for multi-ep + single = (%d physical, %d entries), want (2, 3)",
			len(graph.physicalAssets), len(graph.entries))
	}
	if graph.entries[0].RelPath != parsed.RelPath || graph.entries[1].RelPath != parsed.RelPath ||
		graph.entries[0].EpisodeNumber != 1 || graph.entries[1].EpisodeNumber != 2 ||
		graph.entries[0].SegmentEndMS != 2_700_000 || graph.entries[1].SegmentStartMS != 2_700_000 {
		t.Fatalf("unexpected expanded multi-episode graph entries: %+v", graph.entries[:2])
	}

	// 2. Span capping: <= maxMultiEpisodeSpan allowed, > maxMultiEpisodeSpan clamped to 1.
	parsedCap := ParsePath(LibraryKindTV, "My Show/Season 01/My.Show.S01E01-E08.mkv")
	if span := MultiEpisodeSpan(parsedCap); span != 8 {
		t.Fatalf("MultiEpisodeSpan(E01-E08) = %d, want 8", span)
	}
	parsedOver := ParsePath(LibraryKindTV, "My Show/Season 01/My.Show.S01E01-E12.mkv")
	if span := MultiEpisodeSpan(parsedOver); span != 1 {
		t.Fatalf("MultiEpisodeSpan(E01-E12) = %d, want 1 (clamped)", span)
	}

	// 3. Proportional slice computation (even, odd, zero, tiny).
	even := ComputeMultiEpisodeSlices(5400000, nil, 2)
	if len(even) != 2 || even[0] != (EpisodeSegmentSlice{StartMS: 0, EndMS: 2700000}) || even[1] != (EpisodeSegmentSlice{StartMS: 2700000, EndMS: 5400000}) {
		t.Fatalf("unexpected even slices: %+v", even)
	}
	odd := ComputeMultiEpisodeSlices(1001, nil, 3)
	if len(odd) != 3 || odd[0].StartMS != 0 || odd[0].EndMS != odd[1].StartMS || odd[1].EndMS != odd[2].StartMS || odd[2].EndMS != 1001 {
		t.Fatalf("unexpected odd slices: %+v", odd)
	}
	zero := ComputeMultiEpisodeSlices(0, nil, 2)
	if len(zero) != 2 || zero[0] != (EpisodeSegmentSlice{}) || zero[1] != (EpisodeSegmentSlice{}) {
		t.Fatalf("unexpected zero slices: %+v", zero)
	}
	tiny := ComputeMultiEpisodeSlices(1, nil, 2)
	if len(tiny) != 2 || tiny[0] != (EpisodeSegmentSlice{}) || tiny[1] != (EpisodeSegmentSlice{}) {
		t.Fatalf("unexpected tiny slices: %+v", tiny)
	}

	// 4. Chapter-aligned slice computation when chapters cleanly partition into span.
	chapters := []probe.ChapterFacts{
		{StartMS: 0, EndMS: 2520000, Title: "Episode 1"},
		{StartMS: 2520000, EndMS: 5400000, Title: "Episode 2"},
	}
	chSlices := ComputeMultiEpisodeSlices(5400000, chapters, 2)
	if len(chSlices) != 2 || chSlices[0] != (EpisodeSegmentSlice{StartMS: 0, EndMS: 2520000}) || chSlices[1] != (EpisodeSegmentSlice{StartMS: 2520000, EndMS: 5400000}) {
		t.Fatalf("expected chapter-aligned slices, got %+v", chSlices)
	}
	// Overlapping chapters fall back to proportional split.
	badChapters := []probe.ChapterFacts{
		{StartMS: 0, EndMS: 3000000},
		{StartMS: 2000000, EndMS: 5400000},
	}
	fbSlices := ComputeMultiEpisodeSlices(5400000, badChapters, 2)
	if len(fbSlices) != 2 || fbSlices[0].EndMS != 2700000 || fbSlices[1].StartMS != 2700000 {
		t.Fatalf("expected proportional fallback for overlapping chapters, got %+v", fbSlices)
	}

	// 5. Per-episode canonical key and title expansion matches single-episode key format.
	ep1 := ExpandMultiEpisodeParsed(parsed, 1)
	ep2 := ExpandMultiEpisodeParsed(parsed, 2)
	singleEp1 := ParsePath(LibraryKindTV, "My Show/Season 01/My.Show.S01E01.mkv")
	singleEp2 := ParsePath(LibraryKindTV, "My Show/Season 01/My.Show.S01E02.mkv")
	if ep1.CanonicalKey != singleEp1.CanonicalKey {
		t.Fatalf("ep1 CanonicalKey = %q, want %q", ep1.CanonicalKey, singleEp1.CanonicalKey)
	}
	if ep2.CanonicalKey != singleEp2.CanonicalKey {
		t.Fatalf("ep2 CanonicalKey = %q, want %q", ep2.CanonicalKey, singleEp2.CanonicalKey)
	}
	if ep1.EndEpisodeNumber != 0 || ep2.EndEpisodeNumber != 0 || ep1.Title != "Episode 01" || ep2.Title != "Episode 02" {
		t.Fatalf("unexpected expanded episodes: ep1=%+v ep2=%+v", ep1, ep2)
	}
}

func TestScannerSidecarDigestPreventsInfiniteRescanStorm(t *testing.T) {
	ctx := context.Background()
	mem := storage.NewMemoryBackend()
	repo := newMemoryRepo()
	queue := newRecordingJobQueue()

	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC).UnixNano()
	t1 := t0 + int64(5*time.Minute)
	t2 := t1 + int64(5*time.Minute)

	movieBytes := buildSyntheticMKV(90_000, 1920, 1080, false)
	_ = mem.Put("Dune (2024)/Dune (2024).mkv", movieBytes, t0, "")
	// Both NFO and SRT are strictly newer than the media file (t1 > t0).
	_ = mem.Put("Dune (2024)/Dune (2024).nfo", []byte("<movie><title>Dune</title></movie>"), t1, "")
	_ = mem.Put("Dune (2024)/Dune (2024).en.srt", []byte("1\n00:00:01,000 --> 00:00:02,000\nHello\n"), t1, "")

	scanner := NewScanner(repo, queue, nil, ScannerConfig{Workers: 2, BatchSize: 16})
	target := LibraryTarget{LibraryID: 11, Kind: LibraryKindMovie, Backend: mem}

	drainAll := func() (metaCnt, subCnt int) {
		for {
			j, err := queue.ClaimNext(ctx, "w1", []string{jobs.KindSidecarImport, jobs.KindMetadataScrape, jobs.KindSubtitleExtract, jobs.KindProbeMedia}, time.Minute)
			if err != nil || j == nil {
				break
			}
			switch j.Kind {
			case jobs.KindSidecarImport, jobs.KindMetadataScrape:
				metaCnt++
			case jobs.KindSubtitleExtract:
				subCnt++
			}
			_ = queue.Complete(ctx, j.ID, "w1")
		}
		return metaCnt, subCnt
	}

	// Scan 1: cold ingest persists probe + sidecar NFO + sidecar SRT hints on media_assets.local_ingest_hints (0 jobs).
	s1, err := scanner.ScanLibrary(ctx, target)
	if err != nil {
		t.Fatalf("scan 1: %v", err)
	}
	meta1, sub1 := drainAll()
	duneAsset := repo.assetsByLibPath["11:Dune (2024)/Dune (2024).mkv"]
	if s1.Upserted != 1 || s1.JobsEnqueued != 0 || meta1 != 0 || sub1 != 0 ||
		duneAsset == nil || len(duneAsset.LocalIngestHints.SidecarItems) != 1 || len(duneAsset.LocalIngestHints.SidecarSubtitles) != 1 {
		t.Fatalf("scan 1 unexpected: stats=%+v meta=%d sub=%d asset=%+v", s1, meta1, sub1, duneAsset)
	}

	// Scan 2: unchanged media and unchanged sidecars (even though sidecars have mtime t1 > media t0)
	// MUST enqueue ZERO duplicate jobs!
	s2, err := scanner.ScanLibrary(ctx, target)
	if err != nil {
		t.Fatalf("scan 2: %v", err)
	}
	meta2, sub2 := drainAll()
	if s2.UnchangedSkipped != 1 || s2.JobsEnqueued != 0 || meta2 != 0 || sub2 != 0 {
		t.Fatalf("scan 2 triggered rescan storm: stats=%+v meta=%d sub=%d", s2, meta2, sub2)
	}

	// Scan 3: edit ONLY the NFO (changed size, even at the same mtime t1) -> enqueues ONLY 1 metadata_import.
	_ = mem.Put("Dune (2024)/Dune (2024).nfo", []byte("<movie><title>Dune: Part Two</title></movie>"), t1, "")
	s3, err := scanner.ScanLibrary(ctx, target)
	if err != nil {
		t.Fatalf("scan 3: %v", err)
	}
	meta3, sub3 := drainAll()
	if s3.UnchangedSkipped != 1 || s3.JobsEnqueued != 1 || meta3 != 1 || sub3 != 0 {
		t.Fatalf("scan 3 expected 1 metadata_import and 0 subtitle_extract: stats=%+v meta=%d sub=%d", s3, meta3, sub3)
	}

	// Scan 4: immediate rescan after NFO edit -> 0 jobs.
	s4, err := scanner.ScanLibrary(ctx, target)
	if err != nil {
		t.Fatalf("scan 4: %v", err)
	}
	meta4, sub4 := drainAll()
	if s4.JobsEnqueued != 0 || meta4 != 0 || sub4 != 0 {
		t.Fatalf("scan 4 re-enqueued duplicate jobs: stats=%+v meta=%d sub=%d", s4, meta4, sub4)
	}

	// Scan 5: edit ONLY the subtitle -> enqueues ONLY 1 subtitle_extract (0 metadata_import).
	_ = mem.Put("Dune (2024)/Dune (2024).en.srt", []byte("1\n00:00:01,000 --> 00:00:03,000\nUpdated\n"), t2, "")
	s5, err := scanner.ScanLibrary(ctx, target)
	if err != nil {
		t.Fatalf("scan 5: %v", err)
	}
	meta5, sub5 := drainAll()
	if s5.JobsEnqueued != 1 || meta5 != 0 || sub5 != 1 {
		t.Fatalf("scan 5 expected 0 metadata_import and 1 subtitle_extract: stats=%+v meta=%d sub=%d", s5, meta5, sub5)
	}

	// Scan 6: immediate rescan after subtitle edit -> 0 jobs.
	s6, err := scanner.ScanLibrary(ctx, target)
	if err != nil {
		t.Fatalf("scan 6: %v", err)
	}
	if s6.JobsEnqueued != 0 {
		t.Fatalf("scan 6 re-enqueued duplicate jobs: %+v", s6)
	}
}

func TestScannerTwoPhasePendingAndAllContainerJobs(t *testing.T) {
	ctx := context.Background()
	backend := storage.NewMemoryBackend()
	repo := newMemoryRepo()
	queue := newRecordingJobQueue()
	prober := &spyProber{
		facts: probe.AssetFacts{Container: "mp4", DurationMS: 1000, ProbeSource: probe.SourceRust},
	}

	t0 := time.Now().UnixNano()
	if err := backend.Put("Dune HDR DV (2024).mp4", []byte("synthetic-mp4-payload-bytes"), t0, ""); err != nil {
		t.Fatalf("Put mp4: %v", err)
	}
	if err := backend.Put("Classic Film (1998).avi", []byte("RIFF\x00\x00\x00\x00AVI stub-payload"), t0, ""); err != nil {
		t.Fatalf("Put avi: %v", err)
	}

	scanner := NewScanner(repo, queue, prober, ScannerConfig{Workers: 2, BatchSize: 8})
	stats, err := scanner.ScanLibrary(ctx, LibraryTarget{
		LibraryID: 42,
		Kind:      LibraryKindMovie,
		Backend:   backend,
	})
	if err != nil {
		t.Fatalf("ScanLibrary: %v", err)
	}
	if stats.Probed != 0 || stats.PendingProbe != 2 || prober.calls.Load() != 0 {
		t.Fatalf("expected Probed=0 PendingProbe=2 proberCalls=0, got stats=%+v calls=%d", stats, prober.calls.Load())
	}
	for _, rel := range []string{"42:Dune HDR DV (2024).mp4", "42:Classic Film (1998).avi"} {
		a := repo.assetsByLibPath[rel]
		if a == nil || a.ProbeSource != probe.SourcePending {
			t.Fatalf("asset %s = %+v, want probe_source=%q", rel, a, probe.SourcePending)
		}
	}

	// Both the MP4 and the non-CMAF AVI are marked ProbeSource=pending so
	// AssetLocalIngestSweeper runs Phase 2 probing (NeedsProbe=true) with 0 local-ingest jobs.
	var pendingCount int
	for _, rel := range []string{"42:Dune HDR DV (2024).mp4", "42:Classic Film (1998).avi"} {
		a := repo.assetsByLibPath[rel]
		p := PendingLocalIngestAsset{
			AssetID:       a.ID,
			LibraryID:     a.LibraryID,
			RelPath:       a.RelPath,
			MediaRevision: a.MediaRevision,
			ProbeSource:   a.ProbeSource,
			Hints:         a.LocalIngestHints,
		}.ToPayload()
		if p.NeedsProbe {
			pendingCount++
		}
	}
	if pendingCount != 2 {
		t.Fatalf("pending Phase 2 probe assets = %d, want 2 (MP4 + AVI)", pendingCount)
	}
}

func TestExternalIDCanonicalMatchingAndPersistence(t *testing.T) {
	// 1. Two localized movie filenames sharing [tmdbid=129] must produce the exact same CanonicalKey.
	jp := ParsePath(LibraryKindMovie, "千と千尋の神隠し [tmdbid=129].mp4")
	en := ParsePath(LibraryKindMovie, "Spirited Away (2001) [tmdbid=129].mp4")
	if jp.CanonicalKey != "movie:ext:tmdb:129" {
		t.Fatalf("jp.CanonicalKey = %q, want %q", jp.CanonicalKey, "movie:ext:tmdb:129")
	}
	if en.CanonicalKey != jp.CanonicalKey {
		t.Fatalf("localized movies diverged: jp=%q en=%q", jp.CanonicalKey, en.CanonicalKey)
	}
	if jp.ExternalIDs["tmdb"] != "129" || en.ExternalIDs["tmdb"] != "129" {
		t.Fatalf("expected tmdb=129 on both parsed movies, got jp=%v en=%v", jp.ExternalIDs, en.ExternalIDs)
	}

	// 2. Provider precedence order: tmdb > imdb > tvdb > anidb.
	if got, ok := ExternalCanonicalKey(ItemKindMovie, map[string]string{"imdb": "tt0245429", "tmdb": "129"}); !ok || got != "movie:ext:tmdb:129" {
		t.Fatalf("tmdb precedence failed: got=(%q, %v)", got, ok)
	}
	if got, ok := ExternalCanonicalKey(ItemKindMovie, map[string]string{"imdb": "TT0245429", "tvdb": "555"}); !ok || got != "movie:ext:imdb:tt0245429" {
		t.Fatalf("imdb precedence failed: got=(%q, %v)", got, ok)
	}
	if got, ok := ExternalCanonicalKey(ItemKindSeries, map[string]string{"anidb": "112", "tvdb": "81189"}); !ok || got != "series:ext:tvdb:81189" {
		t.Fatalf("tvdb precedence failed: got=(%q, %v)", got, ok)
	}
	if got, ok := ExternalCanonicalKey(ItemKindSeries, map[string]string{"anidb": "112"}); !ok || got != "series:ext:anidb:112" {
		t.Fatalf("anidb key failed: got=(%q, %v)", got, ok)
	}
	if got, ok := ExternalCanonicalKey(ItemKindMovie, nil); ok || got != "" {
		t.Fatalf("expected empty key for nil ExternalIDs, got=(%q, %v)", got, ok)
	}

	// Filename without external ID retains filename-based canonical key unchanged.
	plain := ParsePath(LibraryKindMovie, "Spirited Away (2001).mp4")
	if plain.CanonicalKey != "movie:spirited-away:2001" {
		t.Fatalf("plain.CanonicalKey = %q, want %q", plain.CanonicalKey, "movie:spirited-away:2001")
	}

	// 3. Localized TV series sharing {tvdb-81189} resolve to identical series/season/episode keys.
	tvJP := ParsePath(LibraryKindTV, "ブレイキング・バッド {tvdb-81189}/Season 1/S01E01.mkv")
	tvEN := ParsePath(LibraryKindTV, "Breaking Bad (2008) [tvdbid=81189]/Season 1/Breaking Bad - S01E01 - Pilot.mkv")
	if tvJP.SeriesCanonicalKey != "series:ext:tvdb:81189" || tvEN.SeriesCanonicalKey != tvJP.SeriesCanonicalKey {
		t.Fatalf("localized TV series keys diverged: jp=%q en=%q", tvJP.SeriesCanonicalKey, tvEN.SeriesCanonicalKey)
	}
	if tvJP.SeasonCanonicalKey != "season:ext:tvdb:81189:s01" || tvEN.SeasonCanonicalKey != tvJP.SeasonCanonicalKey {
		t.Fatalf("localized TV season keys diverged: jp=%q en=%q", tvJP.SeasonCanonicalKey, tvEN.SeasonCanonicalKey)
	}
	if tvJP.CanonicalKey != "episode:ext:tvdb:81189:s01e01" || tvEN.CanonicalKey != tvJP.CanonicalKey {
		t.Fatalf("localized TV episode keys diverged: jp=%q en=%q", tvJP.CanonicalKey, tvEN.CanonicalKey)
	}

	// Anime [anidbid=...] tag support.
	ani := ParsePath(LibraryKindTV, "Frieren [anidb-17617]/Season 1/Frieren - S01E01.mkv")
	if ani.SeriesCanonicalKey != "series:ext:anidb:17617" || ani.ExternalIDs["anidb"] != "17617" {
		t.Fatalf("unexpected anidb parse: %+v", ani)
	}

	// 4. End-to-end Stage-1 scan: two localized versions of Spirited Away with [tmdbid=129]
	//    group under 1 catalog_item with 2 media_versions and persist tmdb=129 in ExternalIDs.
	ctx := context.Background()
	backend := storage.NewMemoryBackend()
	repo := newMemoryRepo()
	t0 := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC).UnixNano()

	if err := backend.Put("千と千尋の神隠し [tmdbid=129] [1080p].mp4", buildSyntheticMP4(125_000, 0, false), t0, ""); err != nil {
		t.Fatalf("Put jp: %v", err)
	}
	if err := backend.Put("Spirited Away (2001) [tmdbid=129] [imdbid=tt0245429] - 4K.mp4", buildSyntheticMP4(125_000, 64, false), t0, ""); err != nil {
		t.Fatalf("Put en: %v", err)
	}

	scanner := NewScanner(repo, nil, nil, ScannerConfig{Workers: 2, BatchSize: 16})
	stats, err := scanner.ScanLibrary(ctx, LibraryTarget{
		LibraryID: 55,
		Kind:      LibraryKindMovie,
		Backend:   backend,
	})
	if err != nil {
		t.Fatalf("ScanLibrary: %v", err)
	}
	if stats.Upserted != 2 {
		t.Fatalf("Upserted = %d, want 2", stats.Upserted)
	}
	if len(repo.itemsByID) != 1 {
		t.Fatalf("catalog_items count = %d, want 1 (localized versions must group under one work)", len(repo.itemsByID))
	}
	item := repo.itemsByKey[dbScopedCanonicalKey(55, "movie:ext:tmdb:129")]
	if item == nil {
		t.Fatal("missing catalog_item keyed by movie:ext:tmdb:129")
	}
	if len(repo.versionsByItem[item.ID]) != 2 {
		t.Fatalf("media_versions count = %d, want 2", len(repo.versionsByItem[item.ID]))
	}
	if item.ExternalIDs["tmdb"] != "129" || item.ExternalIDs["imdb"] != "tt0245429" {
		t.Fatalf("persisted ExternalIDs = %v, want tmdb=129 and imdb=tt0245429", item.ExternalIDs)
	}
}

func TestUnifiedBulkGraphMixedAndMultiVersion(t *testing.T) {
	m1 := ScannedAsset{RelPath: "m1.mkv", Parsed: ParsedMedia{Kind: ItemKindMovie, CanonicalKey: "movie:m1"}}
	m2 := ScannedAsset{RelPath: "m2.mkv", Parsed: ParsedMedia{Kind: ItemKindMovie, CanonicalKey: "movie:m2"}}
	mv1 := ScannedAsset{RelPath: "mv-1080p.mkv", Parsed: ParsedMedia{Kind: ItemKindMovie, CanonicalKey: "movie:dup", VersionLabel: "1080p"}}
	mv2 := ScannedAsset{RelPath: "mv-4k.mkv", Parsed: ParsedMedia{Kind: ItemKindMovie, CanonicalKey: "movie:dup", VersionLabel: "4K"}}
	ep1 := ScannedAsset{RelPath: "s1e1.mkv", Parsed: ParsedMedia{Kind: ItemKindEpisode, CanonicalKey: "ep:s:1:1", SeriesCanonicalKey: "series:s", SeasonNumber: 1, EpisodeNumber: 1}}
	ep2 := ScannedAsset{RelPath: "s1e2.mkv", Parsed: ParsedMedia{Kind: ItemKindEpisode, CanonicalKey: "ep:s:1:2", SeriesCanonicalKey: "series:s", SeasonNumber: 1, EpisodeNumber: 2}}
	epMulti := ScannedAsset{RelPath: "s1e3e4.mkv", Parsed: ParsedMedia{Kind: ItemKindEpisode, CanonicalKey: "ep:s:1:3", SeriesCanonicalKey: "series:s", SeasonNumber: 1, EpisodeNumber: 3, EndEpisodeNumber: 4}}

	graph := buildIngestBatchGraph([]ScannedAsset{m1, m2, mv1, mv2, ep1, ep2, epMulti})
	// 7 physical files, 8 logical entries (epMulti expands to ep 3 & 4),
	// 8 catalog items (1 series + 3 unique movies + 4 episodes).
	if len(graph.physicalAssets) != 7 || len(graph.entries) != 8 || len(graph.items) != 8 {
		t.Fatalf("unified graph counts = (%d phys, %d entries, %d items), want (7, 8, 8)",
			len(graph.physicalAssets), len(graph.entries), len(graph.items))
	}

	// Single unique movie alongside 2 episodes also flows cleanly through the same unified graph.
	graph2 := buildIngestBatchGraph([]ScannedAsset{m1, ep1, ep2})
	if len(graph2.physicalAssets) != 3 || len(graph2.entries) != 3 || len(graph2.items) != 4 {
		t.Fatalf("mixed singleton graph counts = (%d phys, %d entries, %d items), want (3, 3, 4)",
			len(graph2.physicalAssets), len(graph2.entries), len(graph2.items))
	}
}

func TestScannerFilteredStreamWalkerSkipsIrrelevantFiles(t *testing.T) {
	ctx := context.Background()
	rootDir := t.TempDir()

	writeFile := func(rel string, data []byte) {
		t.Helper()
		full := filepath.Join(rootDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", full, err)
		}
		if err := os.WriteFile(full, data, 0o644); err != nil {
			t.Fatalf("write %s: %v", full, err)
		}
	}

	// Relevant media and sidecars (5 files total).
	writeFile("Dune (2024)/Dune (2024).mkv", buildSyntheticMKV(155_000, 3840, 2160, false))
	writeFile("Dune (2024)/Dune (2024).en.srt", []byte("1\n00:00:01,000 --> 00:00:02,000\nHi\n"))
	writeFile("Dune (2024)/Dune (2024).nfo", []byte("<movie><title>Dune</title></movie>"))
	writeFile("Dune (2024)/poster.jpg", []byte("jpeg"))
	writeFile("Dune (2024)/Dune (2024)-fanart.png", []byte("png"))

	// Unrelated files that FilteredStreamWalker must skip before Stat.
	writeFile(".DS_Store", []byte("junk"))
	writeFile("Thumbs.db", []byte("junk"))
	writeFile("Dune (2024)/readme.txt", []byte("notes"))
	writeFile("Dune (2024)/booklet.pdf", []byte("pdf"))
	writeFile("Dune (2024)/extras.zip", []byte("zip"))
	writeFile("Dune (2024)/screenshot.jpg", []byte("not-artwork-sidecar"))

	backend, err := storage.NewPOSIXBackend(rootDir)
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}
	defer func() { _ = backend.Close() }()

	repo := newMemoryRepo()
	queue := newRecordingJobQueue()
	scanner := NewScanner(repo, queue, nil, ScannerConfig{
		Workers:     2,
		WalkWorkers: 2,
		BatchSize:   16,
	})

	stats, err := scanner.ScanLibrary(ctx, LibraryTarget{
		LibraryID: 1,
		Kind:      LibraryKindMovie,
		Backend:   backend,
	})
	if err != nil {
		t.Fatalf("ScanLibrary: %v", err)
	}
	if stats.FilesVisited != 5 || stats.Upserted != 1 {
		t.Fatalf("expected FilesVisited=5 (only media+sidecars) and Upserted=1, got %+v", stats)
	}

	asset := repo.assetsByLibPath["1:Dune (2024)/Dune (2024).mkv"]
	if asset == nil || !slices.Equal(asset.SidecarSubtitles, []string{"Dune (2024)/Dune (2024).en.srt"}) {
		t.Fatalf("expected sidecar subtitle attached on filtered walk, got %+v", asset)
	}

	// Verify persisted local_ingest_hints received NFO, poster, and fanart hints.
	hints := asset.LocalIngestHints
	if len(hints.SidecarItems) != 1 || len(hints.SidecarItems[0].SidecarMetadata) != 1 || len(hints.SidecarItems[0].SidecarPosters) != 1 || len(hints.SidecarItems[0].SidecarBackdrops) != 1 {
		t.Fatalf("expected 1 metadata, 1 poster, 1 backdrop sidecars in local_ingest_hints, got %+v", hints)
	}
}

type concurrencyTrackingBackend struct {
	*storage.MemoryBackend
	inFlight    *atomic.Int32
	maxInFlight *atomic.Int32
	delay       time.Duration
}

func (b *concurrencyTrackingBackend) WalkStream(ctx context.Context, prefix string, fn func(storage.FileEntry) error) error {
	cur := b.inFlight.Add(1)
	for {
		prev := b.maxInFlight.Load()
		if cur <= prev || b.maxInFlight.CompareAndSwap(prev, cur) {
			break
		}
	}
	defer b.inFlight.Add(-1)

	select {
	case <-time.After(b.delay):
	case <-ctx.Done():
		return ctx.Err()
	}
	return b.MemoryBackend.WalkStream(ctx, prefix, fn)
}

func TestScannerMaxConcurrentLibrariesSemaphore(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC).UnixNano()

	var inFlight, maxInFlight atomic.Int32
	targets := make([]LibraryTarget, 0, 6)
	for i := 1; i <= 6; i++ {
		mem := storage.NewMemoryBackend()
		name := fmt.Sprintf("Movie %d (2024).mp4", i)
		if err := mem.Put(name, buildSyntheticMP4(uint32(10_000*i), 0, false), t0, ""); err != nil {
			t.Fatalf("Put(%s): %v", name, err)
		}
		targets = append(targets, LibraryTarget{
			LibraryID: int64(i),
			Kind:      LibraryKindMovie,
			Backend: &concurrencyTrackingBackend{
				MemoryBackend: mem,
				inFlight:      &inFlight,
				maxInFlight:   &maxInFlight,
				delay:         25 * time.Millisecond,
			},
		})
	}

	repo := newMemoryRepo()
	scanner := NewScanner(repo, nil, nil, ScannerConfig{
		Workers:                2,
		BatchSize:              16,
		MaxConcurrentLibraries: 2,
	})

	results, err := scanner.ScanLibraries(ctx, targets)
	if err != nil {
		t.Fatalf("ScanLibraries: %v", err)
	}
	if len(results) != 6 {
		t.Fatalf("results len = %d, want 6", len(results))
	}
	for i, st := range results {
		if st.Upserted != 1 {
			t.Fatalf("library %d Upserted = %d, want 1", i+1, st.Upserted)
		}
	}
	if peak := maxInFlight.Load(); peak > 2 || peak < 1 {
		t.Fatalf("peak concurrent library scans = %d, want in [1, 2]", peak)
	}

	// Direct concurrent ScanLibrary calls on the same Scanner also honor MaxConcurrentLibraries=1.
	maxInFlight.Store(0)
	serialScanner := NewScanner(newMemoryRepo(), nil, nil, ScannerConfig{
		Workers:                2,
		BatchSize:              16,
		MaxConcurrentLibraries: 1,
	})
	var wg sync.WaitGroup
	for _, tgt := range targets[:3] {
		wg.Add(1)
		go func(lt LibraryTarget) {
			defer wg.Done()
			if _, err := serialScanner.ScanLibrary(ctx, lt); err != nil {
				t.Errorf("ScanLibrary(%d): %v", lt.LibraryID, err)
			}
		}(tgt)
	}
	wg.Wait()
	if peak := maxInFlight.Load(); peak != 1 {
		t.Fatalf("serial Scanner peak concurrent scans = %d, want 1", peak)
	}
}

func TestScannerMtimeToleranceAndETagUnchangedSkip(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC).UnixNano()
	mp4Bytes := buildSyntheticMP4(60_000, 0, false)
	mp4Modified := buildSyntheticMP4(60_000, 128, false)

	// 1. MtimeTolerance = 2s skips SMB/CIFS mtime rounding drift when size is unchanged.
	mem := storage.NewMemoryBackend()
	if err := mem.Put("Film (2024).mp4", mp4Bytes, t0, ""); err != nil {
		t.Fatalf("Put cold: %v", err)
	}
	repo := newMemoryRepo()
	scanner := NewScanner(repo, nil, nil, ScannerConfig{
		Workers:        2,
		BatchSize:      16,
		MtimeTolerance: 2 * time.Second,
	})
	target := LibraryTarget{LibraryID: 1, Kind: LibraryKindMovie, Backend: mem}

	stCold, err := scanner.ScanLibrary(ctx, target)
	if err != nil || stCold.Upserted != 1 {
		t.Fatalf("cold scan: stats=%+v err=%v", stCold, err)
	}

	// Shift mtime forward by +900ms (within 2s tolerance) -> must skip.
	_ = mem.Put("Film (2024).mp4", mp4Bytes, t0+int64(900*time.Millisecond), "")
	stWithinPos, err := scanner.ScanLibrary(ctx, target)
	if err != nil || stWithinPos.UnchangedSkipped != 1 || stWithinPos.Upserted != 0 {
		t.Fatalf("+900ms drift within 2s tolerance should skip: stats=%+v err=%v", stWithinPos, err)
	}

	// Shift mtime backward by -1500ms (within 2s tolerance) -> must skip.
	_ = mem.Put("Film (2024).mp4", mp4Bytes, t0-int64(1500*time.Millisecond), "")
	stWithinNeg, err := scanner.ScanLibrary(ctx, target)
	if err != nil || stWithinNeg.UnchangedSkipped != 1 || stWithinNeg.Upserted != 0 {
		t.Fatalf("-1500ms drift within 2s tolerance should skip: stats=%+v err=%v", stWithinNeg, err)
	}

	// Change file size even with mtime within tolerance -> must rescan.
	_ = mem.Put("Film (2024).mp4", mp4Modified, t0+int64(500*time.Millisecond), "")
	stSizeChanged, err := scanner.ScanLibrary(ctx, target)
	if err != nil || stSizeChanged.UnchangedSkipped != 0 || stSizeChanged.Upserted != 1 {
		t.Fatalf("size change within tolerance must rescan: stats=%+v err=%v", stSizeChanged, err)
	}

	// Shift mtime by +3s (exceeds 2s tolerance) with same size -> must rescan.
	_ = mem.Put("Film (2024).mp4", mp4Modified, t0+int64(3500*time.Millisecond), "")
	stOverTol, err := scanner.ScanLibrary(ctx, target)
	if err != nil || stOverTol.UnchangedSkipped != 0 || stOverTol.Upserted != 1 {
		t.Fatalf("mtime delta > 2s tolerance must rescan: stats=%+v err=%v", stOverTol, err)
	}

	// 2. Default MtimeTolerance = 0 requires exact mtime equality (even 1ns triggers rescan).
	memExact := storage.NewMemoryBackend()
	_ = memExact.Put("Exact (2024).mp4", mp4Bytes, t0, "")
	exactScanner := NewScanner(newMemoryRepo(), nil, nil, ScannerConfig{Workers: 2, BatchSize: 16})
	exactTarget := LibraryTarget{LibraryID: 2, Kind: LibraryKindMovie, Backend: memExact}
	if st, err := exactScanner.ScanLibrary(ctx, exactTarget); err != nil || st.Upserted != 1 {
		t.Fatalf("exact cold scan: stats=%+v err=%v", st, err)
	}
	_ = memExact.Put("Exact (2024).mp4", mp4Bytes, t0+1, "")
	if st, err := exactScanner.ScanLibrary(ctx, exactTarget); err != nil || st.UnchangedSkipped != 0 || st.Upserted != 1 {
		t.Fatalf("exact scanner should rescan on +1ns mtime delta: stats=%+v err=%v", st, err)
	}

	// 3. ETag comparison takes precedence when both persisted and storage entries supply ETag.
	memETag := storage.NewMemoryBackend()
	_ = memETag.Put("Remote (2024).mp4", mp4Bytes, t0, "etag-v1")
	etagScanner := NewScanner(newMemoryRepo(), nil, nil, ScannerConfig{Workers: 2, BatchSize: 16})
	etagTarget := LibraryTarget{LibraryID: 3, Kind: LibraryKindMovie, Backend: memETag}
	if st, err := etagScanner.ScanLibrary(ctx, etagTarget); err != nil || st.Upserted != 1 {
		t.Fatalf("etag cold scan: stats=%+v err=%v", st, err)
	}
	// Same size + same ETag with large mtime drift -> must skip.
	_ = memETag.Put("Remote (2024).mp4", mp4Bytes, t0+int64(10*time.Minute), "etag-v1")
	if st, err := etagScanner.ScanLibrary(ctx, etagTarget); err != nil || st.UnchangedSkipped != 1 || st.Upserted != 0 {
		t.Fatalf("matching ETag should skip unchanged file despite mtime drift: stats=%+v err=%v", st, err)
	}
	// Changed ETag with identical size and mtime -> must rescan.
	_ = memETag.Put("Remote (2024).mp4", mp4Bytes, t0, "etag-v2")
	if st, err := etagScanner.ScanLibrary(ctx, etagTarget); err != nil || st.UnchangedSkipped != 0 || st.Upserted != 1 {
		t.Fatalf("changed ETag must trigger rescan even with identical size and mtime: stats=%+v err=%v", st, err)
	}
}

func TestScannerPrefixScanScalingAndRenameFallback(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC).UnixNano()

	repo := newMemoryRepo()
	backend := storage.NewMemoryBackend()
	queue := newRecordingJobQueue()
	scanner := NewScanner(repo, queue, nil, ScannerConfig{Workers: 4, BatchSize: 64})

	targetBytes := []byte("target-scoped-movie-content-unique-001")
	movedBytes := []byte("cross-dir-moved-movie-content-unique-002")
	copiedBytes := []byte("cross-dir-copied-movie-content-unique-003")
	missingBytes := []byte("previously-missing-movie-content-unique-004")

	_ = backend.Put("Scoped/Target (2024).mkv", targetBytes, t0, "etag-target-1")
	_ = backend.Put("Scoped/Target (2024).en.srt", []byte("1\n00:00:01,000 --> 00:00:02,000\nHi\n"), t0, "")
	_ = backend.Put("Incoming/Moved (2024).mkv", movedBytes, t0, "etag-moved-1")
	_ = backend.Put("Other/Copied (2024).mkv", copiedBytes, t0, "etag-copied-1")
	_ = backend.Put("Archive/MissingOld (2024).mkv", missingBytes, t0, "etag-missing-1")

	if _, err := scanner.ScanLibrary(ctx, LibraryTarget{LibraryID: 1, Kind: LibraryKindMovie, Backend: backend}); err != nil {
		t.Fatalf("initial full scan: %v", err)
	}

	// Mark Archive/MissingOld missing via delete + full scan.
	_ = backend.Delete("Archive/MissingOld (2024).mkv")
	if st, err := scanner.ScanLibrary(ctx, LibraryTarget{LibraryID: 1, Kind: LibraryKindMovie, Backend: backend}); err != nil || st.MarkedMissing != 1 {
		t.Fatalf("mark missing scan: stats=%+v err=%v", st, err)
	}

	// Seed 5,000 synthetic assets in unrelated directories to model a large catalog.
	repo.mu.Lock()
	for i := 0; i < 5000; i++ {
		rp := fmt.Sprintf("Bulk/%03d/Synthetic %05d (2024).mkv", i/100, i)
		id := repo.allocID()
		repo.assetsByLibPath["1:"+rp] = &memAsset{
			ID:            id,
			LibraryID:     1,
			VersionID:     1,
			RelPath:       rp,
			FileSize:      1024,
			MtimeNS:       t0,
			Fingerprint:   fmt.Sprintf("pf1:%032x", i+10000),
			MediaRevision: 1,
			Status:        "active",
		}
	}
	repo.loadFullCalls = 0
	repo.loadPrefixCalls = 0
	repo.loadRelocCandCalls = 0
	origTargetAssetID := repo.assetsByLibPath["1:Scoped/Target (2024).mkv"].ID
	origTargetDigest := repo.assetsByLibPath["1:Scoped/Target (2024).mkv"].SidecarDigest
	origMovedAssetID := repo.assetsByLibPath["1:Incoming/Moved (2024).mkv"].ID
	origCopiedAssetID := repo.assetsByLibPath["1:Other/Copied (2024).mkv"].ID
	origMissingAssetID := repo.assetsByLibPath["1:Archive/MissingOld (2024).mkv"].ID
	repo.mu.Unlock()

	// 1a. Single-file unchanged prefix scan: must NEVER call LoadExistingAssets or
	//     LoadRelocationCandidates, and must preserve existing sidecar_digest.
	stSingle, err := scanner.ScanLibrary(ctx, LibraryTarget{
		LibraryID: 1,
		Kind:      LibraryKindMovie,
		Prefix:    "Scoped/Target (2024).mkv",
		Backend:   backend,
	})
	if err != nil {
		t.Fatalf("single-file prefix scan: %v", err)
	}
	if stSingle.UnchangedSkipped != 1 || stSingle.Upserted != 0 || stSingle.JobsEnqueued != 0 {
		t.Fatalf("single-file prefix scan stats = %+v, want UnchangedSkipped=1 Upserted=0 Jobs=0", stSingle)
	}
	if repo.loadFullCalls != 0 || repo.loadPrefixCalls != 1 || repo.loadRelocCandCalls != 0 {
		t.Fatalf("prefix scan repo calls = (full=%d, prefix=%d, reloc=%d), want (0, 1, 0)",
			repo.loadFullCalls, repo.loadPrefixCalls, repo.loadRelocCandCalls)
	}
	if gotDigest := repo.assetsByLibPath["1:Scoped/Target (2024).mkv"].SidecarDigest; gotDigest != origTargetDigest || gotDigest == "" {
		t.Fatalf("single-file prefix scan wiped sidecar_digest: got %q, want %q", gotDigest, origTargetDigest)
	}

	// 1b. In-prefix rename on a prefix scan (Scoped/Target -> Scoped/Target Remux).
	_ = backend.Delete("Scoped/Target (2024).mkv")
	_ = backend.Put("Scoped/Target Remux (2024).mkv", targetBytes, t0+1000, "etag-target-2")
	stInPrefix, err := scanner.ScanLibrary(ctx, LibraryTarget{
		LibraryID: 1,
		Kind:      LibraryKindMovie,
		Prefix:    "Scoped",
		Backend:   backend,
	})
	if err != nil {
		t.Fatalf("in-prefix rename scan: %v", err)
	}
	if stInPrefix.Relocated != 1 || stInPrefix.Upserted != 0 {
		t.Fatalf("in-prefix rename stats = %+v, want Relocated=1 Upserted=0", stInPrefix)
	}
	if a := repo.assetsByLibPath["1:Scoped/Target Remux (2024).mkv"]; a == nil || a.ID != origTargetAssetID || a.ETag != "etag-target-2" {
		t.Fatalf("in-prefix relocated asset = %+v, want ID=%d ETag=etag-target-2", a, origTargetAssetID)
	}

	// 1c. Cross-directory move of an active asset outside prefix -> confirmed via Stat.
	_ = backend.Delete("Incoming/Moved (2024).mkv")
	_ = backend.Put("Scoped/Moved (2024).mkv", movedBytes, t0+2000, "etag-moved-2")
	stCrossMove, err := scanner.ScanLibrary(ctx, LibraryTarget{
		LibraryID: 1,
		Kind:      LibraryKindMovie,
		Prefix:    "Scoped",
		Backend:   backend,
	})
	if err != nil {
		t.Fatalf("cross-dir move prefix scan: %v", err)
	}
	if stCrossMove.Relocated != 1 || stCrossMove.Upserted != 0 {
		t.Fatalf("cross-dir move stats = %+v, want Relocated=1 Upserted=0", stCrossMove)
	}
	if a := repo.assetsByLibPath["1:Scoped/Moved (2024).mkv"]; a == nil || a.ID != origMovedAssetID || a.ETag != "etag-moved-2" {
		t.Fatalf("cross-dir relocated asset = %+v, want ID=%d ETag=etag-moved-2", a, origMovedAssetID)
	}

	// 1d. Cross-directory COPY of an active asset (old path still exists) -> must NOT relocate.
	_ = backend.Put("Scoped/Copied (2024).mkv", copiedBytes, t0+3000, "etag-copied-copy")
	stCrossCopy, err := scanner.ScanLibrary(ctx, LibraryTarget{
		LibraryID: 1,
		Kind:      LibraryKindMovie,
		Prefix:    "Scoped",
		Backend:   backend,
	})
	if err != nil {
		t.Fatalf("cross-dir copy prefix scan: %v", err)
	}
	if stCrossCopy.Relocated != 0 || stCrossCopy.Upserted != 1 {
		t.Fatalf("cross-dir copy stats = %+v, want Relocated=0 Upserted=1", stCrossCopy)
	}
	if orig := repo.assetsByLibPath["1:Other/Copied (2024).mkv"]; orig == nil || orig.ID != origCopiedAssetID {
		t.Fatalf("original copied asset should remain untouched: %+v", orig)
	}
	if cp := repo.assetsByLibPath["1:Scoped/Copied (2024).mkv"]; cp == nil || cp.ID == origCopiedAssetID {
		t.Fatalf("copied file should get a distinct asset ID: %+v", cp)
	}

	// 1e. Cross-directory move of previously missing asset into prefix -> relocates back to active.
	_ = backend.Put("Scoped/MissingOld (2024).mkv", missingBytes, t0+4000, "etag-missing-2")
	stMissingMove, err := scanner.ScanLibrary(ctx, LibraryTarget{
		LibraryID: 1,
		Kind:      LibraryKindMovie,
		Prefix:    "Scoped",
		Backend:   backend,
	})
	if err != nil {
		t.Fatalf("missing cross-dir move prefix scan: %v", err)
	}
	if stMissingMove.Relocated != 1 || stMissingMove.Upserted != 0 {
		t.Fatalf("missing cross-dir move stats = %+v, want Relocated=1 Upserted=0", stMissingMove)
	}
	if a := repo.assetsByLibPath["1:Scoped/MissingOld (2024).mkv"]; a == nil || a.ID != origMissingAssetID || a.Status != "active" {
		t.Fatalf("relocated missing asset = %+v, want ID=%d active", a, origMissingAssetID)
	}
	if repo.loadFullCalls != 0 {
		t.Fatalf("prefix scans must never trigger full LoadExistingAssets, got %d calls", repo.loadFullCalls)
	}

	// 1f. Anti-hijack on relocation: colliding partial fingerprint with conflicting explicit
	//     provider IDs must NOT relocate Dune's asset onto Interstellar.
	collidingBytes := []byte("identical-bytes-different-tmdb-work-005")
	_ = backend.Put("Conflict/Dune (2021) [tmdb-438631].mkv", collidingBytes, t0, "etag-c1")
	if _, err := scanner.ScanLibrary(ctx, LibraryTarget{LibraryID: 1, Kind: LibraryKindMovie, Prefix: "Conflict", Backend: backend}); err != nil {
		t.Fatalf("conflict seed scan: %v", err)
	}
	duneAssetID := repo.assetsByLibPath["1:Conflict/Dune (2021) [tmdb-438631].mkv"].ID

	_ = backend.Delete("Conflict/Dune (2021) [tmdb-438631].mkv")
	_ = backend.Put("Conflict/Interstellar (2014) [tmdb-157336].mkv", collidingBytes, t0+5000, "etag-c2")
	stConflict, err := scanner.ScanLibrary(ctx, LibraryTarget{LibraryID: 1, Kind: LibraryKindMovie, Prefix: "Conflict", Backend: backend})
	if err != nil {
		t.Fatalf("conflict rescan: %v", err)
	}
	if stConflict.Relocated != 0 || stConflict.Upserted != 1 {
		t.Fatalf("conflicting external ID relocation stats = %+v, want Relocated=0 Upserted=1", stConflict)
	}
	if inter := repo.assetsByLibPath["1:Conflict/Interstellar (2014) [tmdb-157336].mkv"]; inter == nil || inter.ID == duneAssetID {
		t.Fatalf("Interstellar hijacked Dune's asset ID %d: got %+v", duneAssetID, inter)
	}
}

func TestScannerETagStrengthAndValidatorTransitions(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 14, 11, 0, 0, 0, time.UTC).UnixNano()
	payload := buildSyntheticMP4(60_000, 0, false)

	mem := storage.NewMemoryBackend()
	repo := newMemoryRepo()
	scanner := NewScanner(repo, nil, nil, ScannerConfig{Workers: 2, BatchSize: 16})
	target := LibraryTarget{LibraryID: 1, Kind: LibraryKindMovie, Backend: mem}

	// Start without ETag -> adding an ETag triggers one rescan to persist validator.
	_ = mem.Put("Validator (2024).mp4", payload, t0, "")
	if st, err := scanner.ScanLibrary(ctx, target); err != nil || st.Upserted != 1 {
		t.Fatalf("initial no-etag scan: stats=%+v err=%v", st, err)
	}
	_ = mem.Put("Validator (2024).mp4", payload, t0, `"strong-v1"`)
	if st, err := scanner.ScanLibrary(ctx, target); err != nil || st.Upserted != 1 || st.UnchangedSkipped != 0 {
		t.Fatalf("validator appearing must rescan: stats=%+v err=%v", st, err)
	}
	if got := repo.assetsByLibPath["1:Validator (2024).mp4"].ETag; got != `"strong-v1"` {
		t.Fatalf("persisted ETag = %q, want %q", got, `"strong-v1"`)
	}

	// Weak ETag change with identical size+mtime rescans; identical weak ETag with mtime drift ALSO rescans.
	_ = mem.Put("Validator (2024).mp4", payload, t0, `W/"weak-v1"`)
	if st, err := scanner.ScanLibrary(ctx, target); err != nil || st.Upserted != 1 {
		t.Fatalf("strong->weak transition must rescan: stats=%+v err=%v", st, err)
	}
	// Identical weak ETag + identical mtime skips.
	if st, err := scanner.ScanLibrary(ctx, target); err != nil || st.UnchangedSkipped != 1 || st.Upserted != 0 {
		t.Fatalf("identical weak ETag + identical mtime should skip: stats=%+v err=%v", st, err)
	}
	// Identical weak ETag + changed mtime MUST rescan (weak ETag does not guarantee byte identity).
	_ = mem.Put("Validator (2024).mp4", payload, t0+int64(time.Second), `W/"weak-v1"`)
	if st, err := scanner.ScanLibrary(ctx, target); err != nil || st.Upserted != 1 || st.UnchangedSkipped != 0 {
		t.Fatalf("identical weak ETag with changed mtime must rescan: stats=%+v err=%v", st, err)
	}
	// Changed weak ETag + identical mtime MUST rescan.
	_ = mem.Put("Validator (2024).mp4", payload, t0+int64(time.Second), `W/"weak-v2"`)
	if st, err := scanner.ScanLibrary(ctx, target); err != nil || st.Upserted != 1 || st.UnchangedSkipped != 0 {
		t.Fatalf("changed weak ETag must rescan: stats=%+v err=%v", st, err)
	}
	// Validator disappearing MUST rescan.
	_ = mem.Put("Validator (2024).mp4", payload, t0+int64(time.Second), "")
	if st, err := scanner.ScanLibrary(ctx, target); err != nil || st.Upserted != 1 || st.UnchangedSkipped != 0 {
		t.Fatalf("disappearing ETag must rescan: stats=%+v err=%v", st, err)
	}
}

type faultInjectingQueue struct {
	jobs.Queue
	failRemaining atomic.Int32
	failErr       error
}

func (f *faultInjectingQueue) Enqueue(ctx context.Context, req jobs.EnqueueRequest) (int64, bool, error) {
	if f.failRemaining.Load() > 0 {
		f.failRemaining.Add(-1)
		return 0, false, f.failErr
	}
	return f.Queue.Enqueue(ctx, req)
}

func (f *faultInjectingQueue) EnqueueBatch(ctx context.Context, reqs []jobs.EnqueueRequest) (int, error) {
	if f.failRemaining.Load() > 0 {
		f.failRemaining.Add(-1)
		return 0, f.failErr
	}
	if b, ok := f.Queue.(jobs.BatchEnqueuer); ok {
		return b.EnqueueBatch(ctx, reqs)
	}
	inserted := 0
	for _, r := range reqs {
		_, ok, err := f.Queue.Enqueue(ctx, r)
		if err != nil {
			return inserted, err
		}
		if ok {
			inserted++
		}
	}
	return inserted, nil
}

type fakeTxQueue struct {
	*recordingJobQueue
	failTx atomic.Bool
}

func (f *fakeTxQueue) EnqueueBatchTx(ctx context.Context, _ pgx.Tx, reqs []jobs.EnqueueRequest) (int, error) {
	if f.failTx.Load() {
		return 0, errors.New("injected tx enqueue failure")
	}
	return f.recordingJobQueue.EnqueueBatch(ctx, reqs)
}

type atomicMemoryRepo struct {
	*memoryRepo
}

func (a *atomicMemoryRepo) UpsertBatchWithQueue(
	ctx context.Context,
	libraryID int64,
	batch IngestBatch,
	queue jobs.Queue,
	buildJobs func(records []UpsertedRecord) []jobs.EnqueueRequest,
) ([]UpsertedRecord, int, error) {
	txEnq, ok := queue.(jobs.TxBatchEnqueuer)
	if !ok {
		return nil, 0, errors.New("queue does not implement TxBatchEnqueuer")
	}
	// Snapshot assets so a failed EnqueueBatchTx rolls back cleanly like a PG tx.
	a.mu.Lock()
	snapshot := make(map[string]*memAsset, len(a.assetsByLibPath))
	for k, v := range a.assetsByLibPath {
		cp := *v
		snapshot[k] = &cp
	}
	a.mu.Unlock()

	recs, err := a.memoryRepo.UpsertBatch(ctx, libraryID, batch)
	if err != nil {
		return nil, 0, err
	}
	reqs := buildJobs(recs)
	inserted, err := txEnq.EnqueueBatchTx(ctx, nil, reqs)
	if err != nil {
		a.mu.Lock()
		a.assetsByLibPath = snapshot
		a.mu.Unlock()
		return nil, 0, err
	}
		return recs, inserted, nil
	}

func TestScannerDurableJobRegistrationAfterQueueFailure(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC).UnixNano()

	// 3a. Atomic transactional path (Repository.UpsertBatchWithQueue + TxBatchEnqueuer):
	//     injected EnqueueBatchTx failure rolls back assets and leaves zero jobs;
	//     subsequent healthy scan commits assets and coalesced jobs atomically.
	mem := storage.NewMemoryBackend()
	_ = mem.Put("Andor/Season 01/Andor - S01E01.mkv", []byte("episode-1-content"), t0, "ep1-v1")
	_ = mem.Put("Andor/Season 01/Andor - S01E01.en.srt", []byte("1\n00:00:01,000 --> 00:00:02,000\nLine\n"), t0, "")

	repo := newMemoryRepo()
	txQ := &fakeTxQueue{recordingJobQueue: newRecordingJobQueue()}
	txQ.failTx.Store(true)

	scanner := NewScanner(repo, txQ, nil, ScannerConfig{Workers: 2, BatchSize: 16})
	target := LibraryTarget{LibraryID: 1, Kind: LibraryKindTV, Backend: mem}

	if _, err := scanner.ScanLibrary(ctx, target); err == nil {
		t.Fatal("expected ScanLibrary #1 to fail on injected EnqueueBatchTx error")
	}
	if len(repo.assetsByLibPath) != 0 {
		t.Fatalf("atomic rollback should leave 0 assets, got %d", len(repo.assetsByLibPath))
	}
	if queued, _, _, _ := txQ.CountByState(ctx); queued != 0 {
		t.Fatalf("expected 0 jobs queued after failure, got %d", queued)
	}

	// Scan #2: healthy atomic scan commits asset + series/season/episode metadata_scrape (local ingest handled via sweeper).
	txQ.failTx.Store(false)
	stRecover, err := scanner.ScanLibrary(ctx, target)
	if err != nil {
		t.Fatalf("healthy atomic scan #2 failed: %v", err)
	}
	if stRecover.JobsEnqueued != 3 {
		t.Fatalf("healthy atomic scan #2 JobsEnqueued = %d, want 3 (series+season+episode scrape)", stRecover.JobsEnqueued)
	}
	a := repo.assetsByLibPath["1:Andor/Season 01/Andor - S01E01.mkv"]
	if a == nil || a.MediaRevision != 1 {
		t.Fatalf("expected committed asset at rev 1 after healthy atomic scan, got %+v", a)
	}

	// Scan #3: ordinary unchanged rescan -> MUST skip with 0 duplicate jobs.
	stWarm, err := scanner.ScanLibrary(ctx, target)
	if err != nil {
		t.Fatalf("warm rescan #3 failed: %v", err)
	}
	if stWarm.UnchangedSkipped != 1 || stWarm.Upserted != 0 || stWarm.JobsEnqueued != 0 {
		t.Fatalf("warm rescan #3 stats = %+v, want UnchangedSkipped=1 Upserted=0 JobsEnqueued=0", stWarm)
	}

	// 3b. Replacing the file bumps media_revision -> re-enters AssetLocalIngestSweeper.
	_ = mem.Put("Andor/Season 01/Andor - S01E01.mkv", []byte("episode-1-content-updated-v2"), t0+1000, "ep1-v2")
	stRev2, err := scanner.ScanLibrary(ctx, target)
	if err != nil {
		t.Fatalf("rev2 rescan failed: %v", err)
	}
	a2 := repo.assetsByLibPath["1:Andor/Season 01/Andor - S01E01.mkv"]
	if stRev2.Upserted != 1 || a2 == nil || a2.MediaRevision != 2 {
		t.Fatalf("rev2 rescan should bump media_revision to 2 for sweeper, got stats=%+v asset=%+v", stRev2, a2)
	}

	// 3c. Phase 2.5 sidecar queue failure -> sidecar_digest must not advance; ordinary
	//     rescan recovers the sidecar job.
	_ = mem.Put("Andor/Season 01/Andor - S01E01.nfo", []byte("<episodedetails><title>Kassa</title></episodedetails>"), t0+2000, "")
	txQ.failTx.Store(true)
	if _, err := scanner.ScanLibrary(ctx, target); err == nil {
		t.Fatal("expected Phase 2.5 sidecar enqueue failure")
	}
	txQ.failTx.Store(false)
	stSidecarRecover, err := scanner.ScanLibrary(ctx, target)
	if err != nil {
		t.Fatalf("sidecar recovery rescan: %v", err)
	}
	if stSidecarRecover.JobsEnqueued != 1 {
		t.Fatalf("sidecar recovery JobsEnqueued = %d, want 1", stSidecarRecover.JobsEnqueued)
	}
	stSidecarWarm, err := scanner.ScanLibrary(ctx, target)
	if err != nil || stSidecarWarm.JobsEnqueued != 0 {
		t.Fatalf("sidecar warm rescan: stats=%+v err=%v", stSidecarWarm, err)
	}

	// 3d. Independent atomic repository test.
	atomicMem := storage.NewMemoryBackend()
	_ = atomicMem.Put("Atomic (2024).mkv", []byte("atomic-movie-bytes"), t0, "at-v1")
	atomicRepo := &atomicMemoryRepo{memoryRepo: newMemoryRepo()}
	txQ2 := &fakeTxQueue{recordingJobQueue: newRecordingJobQueue()}
	txQ2.failTx.Store(true)
	atomicScanner := NewScanner(atomicRepo, txQ2, nil, ScannerConfig{Workers: 2, BatchSize: 16})
	atomicTarget := LibraryTarget{LibraryID: 2, Kind: LibraryKindMovie, Backend: atomicMem}

	if _, err := atomicScanner.ScanLibrary(ctx, atomicTarget); err == nil {
		t.Fatal("expected atomic scan to fail on EnqueueBatchTx error")
	}
	if len(atomicRepo.assetsByLibPath) != 0 {
		t.Fatalf("atomic rollback should leave 0 assets, got %d", len(atomicRepo.assetsByLibPath))
	}
	if qCnt, _, _, _ := txQ2.CountByState(ctx); qCnt != 0 {
		t.Fatalf("atomic rollback should leave 0 jobs, got %d", qCnt)
	}

	txQ2.failTx.Store(false)
	stAtomicOK, err := atomicScanner.ScanLibrary(ctx, atomicTarget)
	if err != nil || stAtomicOK.Upserted != 1 || stAtomicOK.JobsEnqueued != 1 {
		t.Fatalf("atomic healthy scan = (%+v, %v), want Upserted=1 JobsEnqueued=1", stAtomicOK, err)
	}
	stAtomicWarm, err := atomicScanner.ScanLibrary(ctx, atomicTarget)
	if err != nil || stAtomicWarm.UnchangedSkipped != 1 || stAtomicWarm.JobsEnqueued != 0 {
		t.Fatalf("atomic warm scan = (%+v, %v), want UnchangedSkipped=1 JobsEnqueued=0", stAtomicWarm, err)
	}
}

func TestScannerPreservesManualSplitMergeAndBlocksWorkHijack(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 14, 13, 0, 0, 0, time.UTC).UnixNano()

	// 4a. Manual SplitVersion -> replace split file -> rescan twice -> split preserved.
	memSplit := storage.NewMemoryBackend()
	_ = memSplit.Put("Dune (2021)/Dune (2021) - 1080p.mkv", []byte("dune-1080p-original"), t0, "d-1080-v1")
	_ = memSplit.Put("Dune (2021)/Dune (2021) - 4K.mkv", []byte("dune-4k-original"), t0, "d-4k-v1")

	repoSplit := newMemoryRepo()
	qSplit := newRecordingJobQueue()
	scanSplit := NewScanner(repoSplit, qSplit, nil, ScannerConfig{Workers: 2, BatchSize: 16})
	targetSplit := LibraryTarget{LibraryID: 1, Kind: LibraryKindMovie, Backend: memSplit}

	if st, err := scanSplit.ScanLibrary(ctx, targetSplit); err != nil || st.Upserted != 2 {
		t.Fatalf("split cold scan: stats=%+v err=%v", st, err)
	}
	origAsset4K := repoSplit.assetsByLibPath["1:Dune (2021)/Dune (2021) - 4K.mkv"]
	origVer4K := origAsset4K.VersionID
	origItemID := repoSplit.versionsByID[origVer4K].ItemID

	splitItemID := repoSplit.simulateSplitVersion(origItemID, origVer4K, "Dune 4K Special")

	// Replace the 4K file (track repair: new bytes, size, mtime, etag).
	_ = memSplit.Put("Dune (2021)/Dune (2021) - 4K.mkv", []byte("dune-4k-repaired-remux-v2"), t0+1000, "d-4k-v2")
	stSplit1, err := scanSplit.ScanLibrary(ctx, targetSplit)
	if err != nil || stSplit1.Upserted != 1 || stSplit1.UnchangedSkipped != 1 {
		t.Fatalf("split replace rescan #1: stats=%+v err=%v", stSplit1, err)
	}
	stSplit2, err := scanSplit.ScanLibrary(ctx, targetSplit)
	if err != nil || stSplit2.Upserted != 0 || stSplit2.UnchangedSkipped != 2 || stSplit2.JobsEnqueued != 0 {
		t.Fatalf("split replace rescan #2: stats=%+v err=%v", stSplit2, err)
	}

	afterAsset4K := repoSplit.assetsByLibPath["1:Dune (2021)/Dune (2021) - 4K.mkv"]
	if afterAsset4K.VersionID != origVer4K || repoSplit.versionsByID[afterAsset4K.VersionID].ItemID != splitItemID {
		t.Fatalf("split curation was undone: asset.VersionID=%d item=%d, want ver=%d item=%d",
			afterAsset4K.VersionID, repoSplit.versionsByID[afterAsset4K.VersionID].ItemID, origVer4K, splitItemID)
	}
	if len(repoSplit.versionsByItem[origItemID]) != 1 {
		t.Fatalf("source item gained duplicate version after split rescan: %d versions", len(repoSplit.versionsByItem[origItemID]))
	}
	if afterAsset4K.ETag != "d-4k-v2" || afterAsset4K.MediaRevision != 2 {
		t.Fatalf("split asset physical facts not updated: %+v", afterAsset4K)
	}

	// 4b. Manual MergeItems -> replace merged source file -> rescan twice -> merge preserved.
	memMerge := storage.NewMemoryBackend()
	_ = memMerge.Put("Blade Runner (1982)/Blade Runner (1982).mkv", []byte("br-theatrical"), t0, "br-1")
	_ = memMerge.Put("Blade Runner Final Cut (1982)/Blade Runner Final Cut (1982).mkv", []byte("br-final-cut"), t0, "br-fc-1")

	repoMerge := newMemoryRepo()
	qMerge := newRecordingJobQueue()
	scanMerge := NewScanner(repoMerge, qMerge, nil, ScannerConfig{Workers: 2, BatchSize: 16})
	targetMerge := LibraryTarget{LibraryID: 2, Kind: LibraryKindMovie, Backend: memMerge}

	if st, err := scanMerge.ScanLibrary(ctx, targetMerge); err != nil || st.Upserted != 2 {
		t.Fatalf("merge cold scan: stats=%+v err=%v", st, err)
	}
	brAsset := repoMerge.assetsByLibPath["2:Blade Runner (1982)/Blade Runner (1982).mkv"]
	fcAsset := repoMerge.assetsByLibPath["2:Blade Runner Final Cut (1982)/Blade Runner Final Cut (1982).mkv"]
	targetItemID := repoMerge.versionsByID[brAsset.VersionID].ItemID
	mergedSrcItemID := repoMerge.versionsByID[fcAsset.VersionID].ItemID
	fcVerID := fcAsset.VersionID

	repoMerge.simulateMergeItems(targetItemID, mergedSrcItemID)

	// Replace merged source file and rescan twice.
	_ = memMerge.Put("Blade Runner Final Cut (1982)/Blade Runner Final Cut (1982).mkv", []byte("br-final-cut-repaired-v2"), t0+2000, "br-fc-2")
	stMerge1, err := scanMerge.ScanLibrary(ctx, targetMerge)
	if err != nil || stMerge1.Upserted != 1 || stMerge1.UnchangedSkipped != 1 {
		t.Fatalf("merge replace rescan #1: stats=%+v err=%v", stMerge1, err)
	}
	stMerge2, err := scanMerge.ScanLibrary(ctx, targetMerge)
	if err != nil || stMerge2.Upserted != 0 || stMerge2.UnchangedSkipped != 2 || stMerge2.JobsEnqueued != 0 {
		t.Fatalf("merge replace rescan #2: stats=%+v err=%v", stMerge2, err)
	}

	afterFC := repoMerge.assetsByLibPath["2:Blade Runner Final Cut (1982)/Blade Runner Final Cut (1982).mkv"]
	if afterFC.VersionID != fcVerID || repoMerge.versionsByID[afterFC.VersionID].ItemID != targetItemID {
		t.Fatalf("merge curation was undone: ver=%d item=%d, want ver=%d item=%d",
			afterFC.VersionID, repoMerge.versionsByID[afterFC.VersionID].ItemID, fcVerID, targetItemID)
	}
	if len(repoMerge.itemsByID) != 1 {
		t.Fatalf("deleted merged source item was recreated: itemsByID count = %d, want 1", len(repoMerge.itemsByID))
	}

	// 4c. Anti-hijack: replacing a curated path with a DIFFERENT work (conflicting external ID,
	//     different kind, or different parsed CanonicalKey) must NOT preserve the old binding
	//     and must remove the stale playable_segments row on the old version.
	repoHijack := newMemoryRepo()
	_, err = repoHijack.UpsertBatch(ctx, 3, IngestBatch{
		Assets: []ScannedAsset{
			{
				RelPath:     "Movies/Feature.mkv",
				FileSize:    1000,
				MtimeNS:     t0,
				Fingerprint: "fp-orig",
				Parsed: ParsedMedia{
					Kind:         ItemKindMovie,
					CanonicalKey: "movie:dune:2021",
					Title:        "Dune",
					VersionLabel: "4K",
					ExternalIDs:  map[string]string{"tmdb": "438631"},
				},
			},
			{
				RelPath:     "Movies/Feature-1080p.mkv",
				FileSize:    500,
				MtimeNS:     t0,
				Fingerprint: "fp-1080",
				Parsed: ParsedMedia{
					Kind:         ItemKindMovie,
					CanonicalKey: "movie:dune:2021",
					Title:        "Dune",
					VersionLabel: "1080p",
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("hijack seed UpsertBatch: %v", err)
	}
	featAsset := repoHijack.assetsByLibPath["3:Movies/Feature.mkv"]
	oldVerID := featAsset.VersionID
	oldItemID := repoHijack.versionsByID[oldVerID].ItemID
	hijackSplitID := repoHijack.simulateSplitVersion(oldItemID, oldVerID, "Dune Split")

	// Different work (conflicting TMDB ID + different canonical key) at Movies/Feature.mkv.
	recs, err := repoHijack.UpsertBatch(ctx, 3, IngestBatch{
		Assets: []ScannedAsset{
			{
				RelPath:     "Movies/Feature.mkv",
				FileSize:    2000,
				MtimeNS:     t0 + 1000,
				Fingerprint: "fp-interstellar",
				Parsed: ParsedMedia{
					Kind:         ItemKindMovie,
					CanonicalKey: "movie:interstellar:2014",
					Title:        "Interstellar",
					VersionLabel: "default",
					ExternalIDs:  map[string]string{"tmdb": "157336"},
				},
			},
		},
	})
	if err != nil || len(recs) != 1 {
		t.Fatalf("hijack replace UpsertBatch: recs=%+v err=%v", recs, err)
	}
	if recs[0].ItemID == hijackSplitID || recs[0].VersionID == oldVerID {
		t.Fatalf("different work hijacked split item %d / version %d: got %+v", hijackSplitID, oldVerID, recs[0])
	}
	// Stale playable_segments entry on oldVerID must be removed.
	if _, stale := repoHijack.segments[memSegKey{VersionID: oldVerID, PartIndex: 0}]; stale {
		t.Fatalf("stale playable_segments entry remained on old version %d after rebind", oldVerID)
	}
	// Original split item's external ID must remain untouched (438631, not 157336).
	if gotTMDB := repoHijack.itemsByID[hijackSplitID].ExternalIDs["tmdb"]; gotTMDB != "438631" {
		t.Fatalf("split item external ID corrupted: got %q, want 438631", gotTMDB)
	}

	// Direct matrix check on shouldPreserveExistingAssetBinding guards.
	baseEx := existingAssetBinding{
		AssetID:             10,
		RelPath:             "Movies/Dune.mkv",
		VersionID:           20,
		PartIndex:           0,
		SourceKey:           "movie:dune:2021",
		ItemID:              30,
		VersionLabel:        "4K",
		ItemKind:            ItemKindMovie,
		ItemCanonicalKey:    "split:1:20",
		ItemActive:          true,
		SegmentVersionCount: 1,
		ItemExternalIDs:     map[string]string{"tmdb": "438631"},
	}
	sameWork := ScannedAsset{Parsed: ParsedMedia{Kind: ItemKindMovie, CanonicalKey: "movie:dune:2021", VersionLabel: "4K", ExternalIDs: map[string]string{"tmdb": "438631"}}}
	if !shouldPreserveExistingAssetBinding(sameWork, baseEx, true) {
		t.Fatal("expected split item binding to be preserved for same work")
	}
	diffKind := ScannedAsset{Parsed: ParsedMedia{Kind: ItemKindEpisode, CanonicalKey: "movie:dune:2021"}}
	if shouldPreserveExistingAssetBinding(diffKind, baseEx, false) {
		t.Fatal("must reject different kind")
	}
	diffExtID := ScannedAsset{Parsed: ParsedMedia{Kind: ItemKindMovie, CanonicalKey: "movie:dune:2021", ExternalIDs: map[string]string{"tmdb": "999999"}}}
	if shouldPreserveExistingAssetBinding(diffExtID, baseEx, false) {
		t.Fatal("must reject conflicting external ID")
	}
	diffKey := ScannedAsset{Parsed: ParsedMedia{Kind: ItemKindMovie, CanonicalKey: "movie:other:2025"}}
	if shouldPreserveExistingAssetBinding(diffKey, baseEx, false) {
		t.Fatal("must reject changed canonical key against SourceKey")
	}
	mergedEx := baseEx
	mergedEx.ItemCanonicalKey = "movie:target:2021"
	mergedEx.SourceKey = ""
	if shouldPreserveExistingAssetBinding(sameWork, mergedEx, true) {
		t.Fatal("must reject unsplit binding when a separate active item exists for parsed canonical key")
	}
	if !shouldPreserveExistingAssetBinding(sameWork, mergedEx, false) {
		t.Fatal("expected merged item binding to be preserved when source item was deleted")
	}
}

func TestSidecarIndexLargeBucketAndFastDigestEquivalence(t *testing.T) {
	idx := newSidecarIndex()
	// Parent series metadata and season poster.
	idx.addMetadata("Show (2024)/tvshow.nfo", 512, 100)
	idx.addMetadata("Show (2024)/series.goby.json", 640, 110)
	idx.addArtwork("Show (2024)/poster.jpg", 4096, 120)
	idx.addArtwork("Show (2024)/season01-poster.png", 4096, 130)

	// Populate > sidecarIndexMapThreshold entries in one season directory to exercise indexed maps.
	dir := "Show (2024)/Season 01"
	idx.addMetadata(dir+"/season.nfo", 256, 200)
	idx.addMetadata(dir+"/movie.nfo", 300, 205)
	idx.addArtwork(dir+"/poster.jpg", 2048, 210)
	idx.addArtwork(dir+"/backdrop.webp", 8192, 220)

	var mediaPaths []string
	for i := 1; i <= 20; i++ {
		stem := fmt.Sprintf("%s/Show.2024.S01E%02d", dir, i)
		mediaPaths = append(mediaPaths, stem+".mkv")
		idx.addSubtitle(stem+".en.srt", int64(1000+i), int64(300+i))
		idx.addSubtitle(stem+".zh.forced.ass", int64(2000+i), int64(400+i))
		idx.addMetadata(stem+".nfo", int64(500+i), int64(500+i))
		idx.addArtwork(stem+"-poster.jpg", int64(3000+i), int64(600+i))
		idx.addArtwork(stem+"-fanart.png", int64(4000+i), int64(700+i))
	}
	// Edge case: media stem equals shared filename stem ("movie").
	mediaPaths = append(mediaPaths, dir+"/movie.mkv")

	idx.finalize()
	if !idx.dirSubtitles[dir].indexed || !idx.dirMetadata[dir].indexed || !idx.dirArtwork[dir].indexed {
		t.Fatal("expected large directory buckets to build stem lookup maps")
	}

	sc := newSidecarScratch()
	for _, mp := range mediaPaths {
		meta, posters, backdrops, _, metaDigest := idx.matchMediaSidecars(mp)
		subs, _, subDigest := idx.matchSubtitles(mp)
		combined := formatCombinedSidecarDigest(metaDigest, subDigest)
		if !idx.combinedDigestMatches(mp, combined, sc) {
			t.Fatalf("combinedDigestMatches returned false for %s (digest=%q)", mp, combined)
		}
		if idx.combinedDigestMatches(mp, combined+"x", sc) {
			t.Fatalf("combinedDigestMatches falsely matched mutated digest for %s", mp)
		}
		if mp == dir+"/movie.mkv" {
			// movie.nfo should rank 10 (exact stem match) ahead of season.nfo (25) and parent tvshow.nfo (55).
			if len(meta) < 3 || meta[0] != dir+"/movie.nfo" || meta[1] != dir+"/season.nfo" {
				t.Fatalf("unexpected movie.mkv metadata rank order: %v", meta)
			}
		} else {
			if len(subs) != 2 {
				t.Fatalf("expected 2 subtitles for %s, got %v", mp, subs)
			}
			if len(posters) != 2 || !strings.HasSuffix(posters[0], "-poster.jpg") {
				t.Fatalf("unexpected posters for %s: %v", mp, posters)
			}
			if len(backdrops) != 2 || !strings.HasSuffix(backdrops[0], "-fanart.png") {
				t.Fatalf("unexpected backdrops for %s: %v", mp, backdrops)
			}
		}
	}

	sMeta, sPosters, _ := idx.matchSeasonSidecars(mediaPaths[0], 1)
	if len(sMeta) != 1 || sMeta[0] != dir+"/season.nfo" {
		t.Fatalf("unexpected season metadata: %v", sMeta)
	}
	if len(sPosters) != 2 || sPosters[0] != "Show (2024)/season01-poster.png" {
		t.Fatalf("unexpected season posters: %v", sPosters)
	}
}

func TestScannerLargeFlatDirDeletionSidecarMultiVersionMultiPart(t *testing.T) {
	ctx := context.Background()
	mem := storage.NewMemoryBackend()
	t0 := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC).UnixNano()

	// Create 270 movie files in a single flat directory (> 256 to trigger parallel attach
	// and > 8 to trigger indexed sidecar buckets), including multi-version and multi-part.
	const totalSingle = 266
	for i := 1; i <= totalSingle; i++ {
		stem := fmt.Sprintf("FlatMovies/Feature %03d (2020)", i)
		_ = mem.Put(stem+".mkv", []byte(fmt.Sprintf("video-payload-%03d", i)), t0, "")
		_ = mem.Put(stem+".en.srt", []byte("1\n00:00:01,000 --> 00:00:02,000\nhi\n"), t0, "")
		_ = mem.Put(stem+".nfo", []byte("<movie><title>Feature</title></movie>"), t0, "")
	}
	// Multi-version work where only the 4K file has a local sidecar.
	_ = mem.Put("FlatMovies/MultiVer (2024) - 4K.mkv", []byte("mv-4k-payload"), t0, "")
	_ = mem.Put("FlatMovies/MultiVer (2024) - 4K.nfo", []byte("<movie><title>MultiVer</title></movie>"), t0, "")
	_ = mem.Put("FlatMovies/MultiVer (2024) - 1080p.mkv", []byte("mv-1080p-payload"), t0, "")
	// Multi-part work (CD1 + CD2).
	_ = mem.Put("FlatMovies/MultiPart (2023) - CD1.mkv", []byte("mp-cd1-payload"), t0, "")
	_ = mem.Put("FlatMovies/MultiPart (2023) - CD2.mkv", []byte("mp-cd2-payload"), t0, "")

	repo := newMemoryRepo()
	q := newRecordingJobQueue()
	scanner := NewScanner(repo, q, nil, ScannerConfig{Workers: 4, BatchSize: 64})
	target := LibraryTarget{LibraryID: 1, Kind: LibraryKindMovie, Backend: mem}

	// 1. Cold scan.
	stCold, err := scanner.ScanLibrary(ctx, target)
	if err != nil {
		t.Fatalf("cold ScanLibrary: %v", err)
	}
	if stCold.Upserted != totalSingle+4 {
		t.Fatalf("cold Upserted = %d, want %d", stCold.Upserted, totalSingle+4)
	}
	// Verify MultiVer coalesced sidecar import and did not enqueue a redundant metadata_scrape.
	recentJobs, err := q.ListRecent(ctx, 2000, "", "")
	if err != nil {
		t.Fatalf("ListRecent: %v", err)
	}
	mvSidecar, mvScrape := 0, 0
	for _, a := range repo.assetsByLibPath {
		for _, item := range a.LocalIngestHints.SidecarItems {
			if item.CanonicalKey == "movie:multiver:2024" {
				mvSidecar++
			}
		}
	}
	for _, j := range recentJobs {
		if j.ResourceKey == "lib:1:work:movie:multiver:2024" && j.Kind == jobs.KindMetadataScrape {
			mvScrape++
		}
	}
	if mvSidecar != 1 || mvScrape != 0 {
		t.Fatalf("MultiVer metadata jobs: sidecar=%d scrape=%d, want (1, 0)", mvSidecar, mvScrape)
	}

	// 2. Warm rescan must skip all files and enqueue zero jobs.
	stWarm, err := scanner.ScanLibrary(ctx, target)
	if err != nil {
		t.Fatalf("warm ScanLibrary: %v", err)
	}
	if stWarm.UnchangedSkipped != totalSingle+4 || stWarm.JobsEnqueued != 0 || stWarm.Upserted != 0 {
		t.Fatalf("unexpected warm stats: %+v", stWarm)
	}

	// 3. Modify one sidecar and delete two media files -> sidecar job enqueued + deletion detected.
	_ = mem.Put("FlatMovies/Feature 001 (2020).en.srt", []byte("1\n00:00:01,000 --> 00:00:03,000\nupdated\n"), t0+5000, "")
	_ = mem.Delete("FlatMovies/Feature 002 (2020).mkv")
	_ = mem.Delete("FlatMovies/MultiPart (2023) - CD2.mkv")

	stDelta, err := scanner.ScanLibrary(ctx, target)
	if err != nil {
		t.Fatalf("delta ScanLibrary: %v", err)
	}
	if stDelta.MarkedMissing != 2 || stDelta.JobsEnqueued != 1 || stDelta.UnchangedSkipped != totalSingle+2 {
		t.Fatalf("unexpected delta stats: %+v", stDelta)
	}
}

func TestBulkMediaStreamColumnsOutOfOrderAndDuplicateIndices(t *testing.T) {
	assets := []ScannedAsset{
		{
			RelPath: "a.mkv",
			Facts: probe.AssetFacts{
				Streams: []probe.StreamFacts{
					{Index: 0, Kind: probe.KindVideo, Codec: "h264", Width: 1920, Height: 1080},
					{Index: 2, Kind: probe.KindSubtitle, Codec: "subrip", Language: "eng"},
					{Index: 1, Kind: probe.KindAudio, Codec: "aac", Channels: 2},
					{Index: 2, Kind: probe.KindSubtitle, Codec: "ass", Language: "jpn"}, // duplicate overrides previous index 2
				},
			},
			SidecarSubtitles: []string{"a.en.srt"},
		},
	}
	rows := appendAssetStreamRows(nil, 42, &assets[0])
	if len(rows) != 4 {
		t.Fatalf("len(rows) = %d, want 4 (3 deduplicated embedded + 1 external)", len(rows))
	}
	// Index 2 (at position 1) must have been overwritten to ass / jpn.
	if rows[1].StreamIndex != 2 || rows[1].Codec != "ass" || rows[1].Language != "jpn" {
		t.Fatalf("duplicate stream index override failed: idx=%d codec=%q lang=%q", rows[1].StreamIndex, rows[1].Codec, rows[1].Language)
	}
	// External subtitle must follow max embedded index (2 + 1 = 3).
	if rows[3].StreamIndex != 3 || !rows[3].IsExternal {
		t.Fatalf("external stream index = %d isExternal = %v, want (3, true)", rows[3].StreamIndex, rows[3].IsExternal)
	}
}

func TestUnicodeFoldedSeasonMarkers(t *testing.T) {
	// Go's case-insensitive episode patterns accept the Unicode long s.
	if got := ParsePath("mixed", "电影 ſ01E02.mkv"); got.Kind != "episode" || got.SeasonNumber != 1 || got.EpisodeNumber != 2 {
		t.Fatalf("season marker: %+v", got)
	}
	if season, ok := seasonFromDirs([]string{"ſeason 02"}); !ok || season != 2 {
		t.Fatalf("season directory: %d %v", season, ok)
	}
}

type interruptingBackend struct {
	storage.Backend
	failAfter int
	failErr   error
}

func (b *interruptingBackend) WalkStream(ctx context.Context, prefix string, fn func(storage.FileEntry) error) error {
	seen := 0
	sw := b.Backend.(storage.StreamWalker)
	return sw.WalkStream(ctx, prefix, func(e storage.FileEntry) error {
		seen++
		if b.failAfter > 0 && seen > b.failAfter {
			return b.failErr
		}
		return fn(e)
	})
}

func (b *interruptingBackend) Walk(ctx context.Context, prefix, cursor string, pageSize int) (storage.WalkPage, error) {
	page, err := b.Backend.Walk(ctx, prefix, cursor, pageSize)
	if err != nil {
		return page, err
	}
	if b.failAfter > 0 && len(page.Entries) >= b.failAfter {
		return storage.WalkPage{}, b.failErr
	}
	return page, nil
}

type unorderedBackend struct {
	storage.Backend
	entries []storage.FileEntry
}

func (b *unorderedBackend) WalkStream(_ context.Context, _ string, fn func(storage.FileEntry) error) error {
	for _, e := range b.entries {
		if err := fn(e); err != nil {
			return err
		}
	}
	return nil
}

func TestScannerPartitionedBoundedPagesAndCrossDirMoves(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 15, 8, 0, 0, 0, time.UTC).UnixNano()

	mem := storage.NewMemoryBackend()
	// Multi-version movie (only 4K has local .nfo -> must NOT enqueue metadata_scrape).
	_ = mem.Put("Movies/Dune (2021)/Dune (2021) - 1080p.mkv", []byte("dune-1080p-bytes"), t0, "e1")
	_ = mem.Put("Movies/Dune (2021)/Dune (2021) - 4K.mkv", []byte("dune-4k-bytes"), t0, "e2")
	_ = mem.Put("Movies/Dune (2021)/Dune (2021) - 4K.nfo", []byte("<movie><title>Dune</title></movie>"), t0, "")
	// Multi-part movie.
	_ = mem.Put("Movies/LOTR (2001)/LOTR (2001) - CD1.mkv", []byte("lotr-cd1-bytes"), t0, "e3")
	_ = mem.Put("Movies/LOTR (2001)/LOTR (2001) - CD2.mkv", []byte("lotr-cd2-bytes-unique"), t0, "e4")
	_ = mem.Put("Movies/LOTR (2001)/LOTR (2001) - CD1.en.srt", []byte("1\n00:00:01,000 --> 00:00:02,000\nOne\n"), t0, "")
	// Multiple feature folders to force multiple bounded partitions and DB pages.
	for i := 1; i <= 8; i++ {
		dir := fmt.Sprintf("Movies/Feature %02d (2020)", i)
		_ = mem.Put(fmt.Sprintf("%s/Feature %02d (2020).mkv", dir, i), []byte(fmt.Sprintf("feature-%02d-unique-payload", i)), t0, fmt.Sprintf("f-%02d", i))
		_ = mem.Put(dir+"/movie.nfo", []byte("<movie><title>Feature</title></movie>"), t0, "")
	}
	// Multi-episode TV show with series/season sidecars.
	_ = mem.Put("TV/Andor (2022)/Season 01/Andor - S01E01.mkv", []byte("andor-e1-bytes"), t0, "tv1")
	_ = mem.Put("TV/Andor (2022)/Season 01/Andor - S01E02-E03.mkv", []byte("andor-e23-bytes-unique"), t0, "tv2")
	_ = mem.Put("TV/Andor (2022)/tvshow.nfo", []byte("<tvshow><title>Andor</title></tvshow>"), t0, "")
	_ = mem.Put("TV/Andor (2022)/poster.jpg", []byte("poster-bytes"), t0, "")
	_ = mem.Put("TV/Andor (2022)/season01-poster.jpg", []byte("s01-poster"), t0, "")
	// Late archive movie for backward cross-dir move test.
	_ = mem.Put("Z_Archive/Late Film (2019)/Late Film (2019).mkv", []byte("late-film-unique-bytes"), t0, "z1")

	const totalMedia = 15

	repo := newMemoryRepo()
	q := newRecordingJobQueue()
	scanner := NewScanner(repo, q, nil, ScannerConfig{
		Workers:       4,
		BatchSize:     2,
		PartitionSize: 4,
		DBPageSize:    3,
	})
	target := LibraryTarget{LibraryID: 1, Kind: LibraryKindMixed, Backend: mem}

	// 1. Cold partitioned scan: must never call LoadExistingAssets.
	stCold, err := scanner.ScanLibrary(ctx, target)
	if err != nil {
		t.Fatalf("cold partitioned scan: %v", err)
	}
	if stCold.Upserted != totalMedia || !stCold.CompleteEnumeration || stCold.Partitions < 3 {
		t.Fatalf("unexpected cold stats: %+v", stCold)
	}
	if repo.loadFullCalls != 0 {
		t.Fatalf("expected 0 full LoadExistingAssets calls, got %d", repo.loadFullCalls)
	}
	if got := repo.scanCursors[1]; got != "" {
		t.Fatalf("expected cleared scan_cursor after complete cold scan, got %q", got)
	}

	// Verify Dune multi-version suppressed duplicate metadata_scrape within partition.
	recentJobs, _ := q.ListRecent(ctx, 500, "", "")
	duneSidecar, duneScrape := 0, 0
	for _, a := range repo.assetsByLibPath {
		for _, item := range a.LocalIngestHints.SidecarItems {
			if item.CanonicalKey == "movie:dune:2021" {
				duneSidecar++
			}
		}
	}
	for _, j := range recentJobs {
		if j.ResourceKey == "lib:1:work:movie:dune:2021" && j.Kind == jobs.KindMetadataScrape {
			duneScrape++
		}
	}
	if duneSidecar != 1 || duneScrape != 0 {
		t.Fatalf("Dune multi-version jobs = (sidecar=%d, scrape=%d), want (1, 0)", duneSidecar, duneScrape)
	}

	// 2. Warm rescan: strictly bounded DB pages, 0 full loads, 0 checkpoint writes, 0 jobs.
	repo.loadFullCalls = 0
	repo.loadPageCalls = 0
	repo.maxPageReturned = 0
	repo.saveCursorCalls = 0
	stWarm, err := scanner.ScanLibrary(ctx, target)
	if err != nil {
		t.Fatalf("warm partitioned scan: %v", err)
	}
	if stWarm.UnchangedSkipped != totalMedia || stWarm.Upserted != 0 || stWarm.JobsEnqueued != 0 || !stWarm.CompleteEnumeration {
		t.Fatalf("unexpected warm stats: %+v", stWarm)
	}
	if repo.loadFullCalls != 0 || repo.maxPageReturned > 3 || repo.loadPageCalls < 5 || repo.saveCursorCalls != 0 {
		t.Fatalf("bounded warm repo counters = (full=%d maxPage=%d pages=%d saveCursor=%d)",
			repo.loadFullCalls, repo.maxPageReturned, repo.loadPageCalls, repo.saveCursorCalls)
	}

	// 3. Cross-directory moves across different partitions (both backward Z->A and forward A->Z),
	//    plus multi-part move, multi-episode move, cross-dir copy, and genuine deletion.
	lateID := repo.assetsByLibPath["1:Z_Archive/Late Film (2019)/Late Film (2019).mkv"].ID
	feat1ID := repo.assetsByLibPath["1:Movies/Feature 01 (2020)/Feature 01 (2020).mkv"].ID
	lotr2ID := repo.assetsByLibPath["1:Movies/LOTR (2001)/LOTR (2001) - CD2.mkv"].ID
	andor23ID := repo.assetsByLibPath["1:TV/Andor (2022)/Season 01/Andor - S01E02-E03.mkv"].ID
	feat3ID := repo.assetsByLibPath["1:Movies/Feature 03 (2020)/Feature 03 (2020).mkv"].ID

	// Backward move: Z_Archive -> A_Incoming (Partition 1 sees it before Z_Archive is walked).
	_ = mem.Delete("Z_Archive/Late Film (2019)/Late Film (2019).mkv")
	_ = mem.Put("A_Incoming/Late Film (2019)/Late Film (2019).mkv", []byte("late-film-unique-bytes"), t0+1000, "z2")

	// Forward move: Movies/Feature 01 -> Z_Moved (Partition 1 misses it; last partition relocates it).
	_ = mem.Delete("Movies/Feature 01 (2020)/Feature 01 (2020).mkv")
	_ = mem.Put("Z_Moved/Feature 01 (2020)/Feature 01 (2020).mkv", []byte("feature-01-unique-payload"), t0+1000, "f1-2")

	// Forward multi-part move: LOTR CD2 -> Z_Moved.
	_ = mem.Delete("Movies/LOTR (2001)/LOTR (2001) - CD2.mkv")
	_ = mem.Put("Z_Moved/LOTR (2001)/LOTR (2001) - CD2.mkv", []byte("lotr-cd2-bytes-unique"), t0+1000, "e4-2")

	// Backward multi-episode move: TV/Andor S01E02-E03 -> A_Incoming/Andor.
	_ = mem.Delete("TV/Andor (2022)/Season 01/Andor - S01E02-E03.mkv")
	_ = mem.Put("A_Incoming/Andor (2022)/Season 01/Andor - S01E02-E03.mkv", []byte("andor-e23-bytes-unique"), t0+1000, "tv2-2")

	// Cross-directory COPY of Feature 03 (source still exists -> must NOT relocate).
	_ = mem.Put("Z_Moved/Feature 03 Copy (2020)/Feature 03 Copy (2020).mkv", []byte("feature-03-unique-payload"), t0+1000, "f3-copy")

	// Genuine deletion of Feature 02.
	_ = mem.Delete("Movies/Feature 02 (2020)/Feature 02 (2020).mkv")

	repo.loadFullCalls = 0
	stMove, err := scanner.ScanLibrary(ctx, target)
	if err != nil {
		t.Fatalf("cross-partition move scan: %v", err)
	}
	if !stMove.CompleteEnumeration || stMove.Relocated != 4 || stMove.Upserted != 1 || stMove.MarkedMissing != 1 {
		t.Fatalf("unexpected move scan stats: %+v", stMove)
	}
	if repo.loadFullCalls != 0 {
		t.Fatalf("expected 0 full LoadExistingAssets calls on move scan, got %d", repo.loadFullCalls)
	}
	if got := repo.assetsByLibPath["1:A_Incoming/Late Film (2019)/Late Film (2019).mkv"]; got == nil || got.ID != lateID {
		t.Fatalf("backward move lost asset_id: got %+v want %d", got, lateID)
	}
	if got := repo.assetsByLibPath["1:Z_Moved/Feature 01 (2020)/Feature 01 (2020).mkv"]; got == nil || got.ID != feat1ID {
		t.Fatalf("forward move lost asset_id: got %+v want %d", got, feat1ID)
	}
	if got := repo.assetsByLibPath["1:Z_Moved/LOTR (2001)/LOTR (2001) - CD2.mkv"]; got == nil || got.ID != lotr2ID {
		t.Fatalf("multi-part move lost asset_id: got %+v want %d", got, lotr2ID)
	}
	if got := repo.assetsByLibPath["1:A_Incoming/Andor (2022)/Season 01/Andor - S01E02-E03.mkv"]; got == nil || got.ID != andor23ID {
		t.Fatalf("multi-episode move lost asset_id: got %+v want %d", got, andor23ID)
	}
	if orig := repo.assetsByLibPath["1:Movies/Feature 03 (2020)/Feature 03 (2020).mkv"]; orig == nil || orig.ID != feat3ID || orig.Status != "active" {
		t.Fatalf("copied source modified unexpectedly: %+v", orig)
	}
	if cp := repo.assetsByLibPath["1:Z_Moved/Feature 03 Copy (2020)/Feature 03 Copy (2020).mkv"]; cp == nil || cp.ID == feat3ID {
		t.Fatalf("copy should have distinct asset_id: %+v", cp)
	}
	if del := repo.assetsByLibPath["1:Movies/Feature 02 (2020)/Feature 02 (2020).mkv"]; del == nil || del.Status != "missing" {
		t.Fatalf("deleted feature 02 not marked missing: %+v", del)
	}
}

func TestScannerInterruptionSafeResumeAndNoFalseMissing(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC).UnixNano()

	mem := storage.NewMemoryBackend()
	for i := 1; i <= 12; i++ {
		dir := fmt.Sprintf("Movies/Film %02d (2020)", i)
		_ = mem.Put(fmt.Sprintf("%s/Film %02d (2020).mkv", dir, i), []byte(fmt.Sprintf("film-%02d-payload", i)), t0, fmt.Sprintf("e-%02d", i))
	}

	repo := newMemoryRepo()
	q := newRecordingJobQueue()
	scanner := NewScanner(repo, q, nil, ScannerConfig{
		Workers:       2,
		BatchSize:     2,
		PartitionSize: 3,
		DBPageSize:    3,
	})

	// 1. Interrupt cold scan after 5 files -> Partition 1 (3 films) commits safely with 0 false missing.
	intBackend := &interruptingBackend{Backend: mem, failAfter: 5, failErr: context.Canceled}
	stInt, err := scanner.ScanLibrary(ctx, LibraryTarget{LibraryID: 1, Kind: LibraryKindMovie, Backend: intBackend})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled on interrupted scan, got %v", err)
	}
	if stInt.Upserted != 3 || stInt.MarkedMissing != 0 || stInt.CompleteEnumeration {
		t.Fatalf("unexpected interrupted cold stats: %+v", stInt)
	}

	// While crashed: delete Film 01 and move Film 02 to Z_Late/.
	film02ID := repo.assetsByLibPath["1:Movies/Film 02 (2020)/Film 02 (2020).mkv"].ID
	_ = mem.Delete("Movies/Film 01 (2020)/Film 01 (2020).mkv")
	_ = mem.Delete("Movies/Film 02 (2020)/Film 02 (2020).mkv")
	_ = mem.Put("Z_Late/Film 02 (2020)/Film 02 (2020).mkv", []byte("film-02-payload"), t0+1000, "e-02-moved")

	// 2. Interrupt a full scan mid-way on a populated library -> ZERO false missing!
	intWarm := &interruptingBackend{Backend: mem, failAfter: 4, failErr: errors.New("nas timeout")}
	stIntWarm, err := scanner.ScanLibrary(ctx, LibraryTarget{LibraryID: 1, Kind: LibraryKindMovie, Backend: intWarm})
	if err == nil {
		t.Fatal("expected error from interrupted warm scan")
	}
	if stIntWarm.MarkedMissing != 0 || stIntWarm.CompleteEnumeration {
		t.Fatalf("interrupted warm scan must not mark missing: %+v", stIntWarm)
	}
	for _, a := range repo.assetsByLibPath {
		if a.LibraryID == 1 && a.Status != "active" {
			t.Fatalf("asset %s was falsely marked %q after interrupted walk", a.RelPath, a.Status)
		}
	}

	// 3. Complete full scan: skips unchanged Film 03, relocates Film 02 -> Z_Late preserving ID,
	//    upserts remaining films, and marks deleted Film 01 missing on clean EOF.
	stFull, err := scanner.ScanLibrary(ctx, LibraryTarget{
		LibraryID: 1,
		Kind:      LibraryKindMovie,
		Backend:   mem,
	})
	if err != nil {
		t.Fatalf("full recovery scan: %v", err)
	}
	if !stFull.CompleteEnumeration || stFull.Relocated != 1 || stFull.MarkedMissing != 1 {
		t.Fatalf("unexpected full recovery stats: %+v", stFull)
	}
	if got := repo.assetsByLibPath["1:Z_Late/Film 02 (2020)/Film 02 (2020).mkv"]; got == nil || got.ID != film02ID {
		t.Fatalf("cross-interruption move lost asset_id: got %+v want %d", got, film02ID)
	}
	if f1 := repo.assetsByLibPath["1:Movies/Film 01 (2020)/Film 01 (2020).mkv"]; f1 == nil || f1.Status != "missing" {
		t.Fatalf("Film 01 should be marked missing after complete enumeration: %+v", f1)
	}

	// 4. Atomic rollback on Partition 2 transactional queue failure, then clean recovery.
	mem2 := storage.NewMemoryBackend()
	for i := 1; i <= 6; i++ {
		dir := fmt.Sprintf("Movies/Batch %02d (2024)", i)
		_ = mem2.Put(fmt.Sprintf("%s/Batch %02d (2024).mkv", dir, i), []byte(fmt.Sprintf("batch-%02d", i)), t0, "")
	}
	repo2 := newMemoryRepo()
	txQ2 := &fakeTxQueue{recordingJobQueue: newRecordingJobQueue()}
	p2FailQ := &nthCallFailTxQueue{fakeTxQueue: txQ2, failOnCall: 2, failErr: errors.New("queue down on partition 2")}
	scanner2 := NewScanner(repo2, p2FailQ, nil, ScannerConfig{
		Workers:       2,
		BatchSize:     3,
		PartitionSize: 3,
		DBPageSize:    3,
	})
	if _, err := scanner2.ScanLibrary(ctx, LibraryTarget{LibraryID: 2, Kind: LibraryKindMovie, Backend: mem2}); err == nil {
		t.Fatal("expected queue failure on Partition 2")
	}
	// Partition 2 rolled back atomically -> Batch 04 is absent while Partition 1 committed.
	if b4 := repo2.assetsByLibPath["2:Movies/Batch 04 (2024)/Batch 04 (2024).mkv"]; b4 != nil {
		t.Fatalf("expected Partition 2 asset rolled back after atomic queue failure, got %+v", b4)
	}
	// Recovery scan skips Partition 1 in O(1) and ingests Partition 2 with all jobs.
	stRec2, err := scanner2.ScanLibrary(ctx, LibraryTarget{LibraryID: 2, Kind: LibraryKindMovie, Backend: mem2})
	if err != nil {
		t.Fatalf("recovery scan after Partition 2 queue failure: %v", err)
	}
	if !stRec2.CompleteEnumeration || stRec2.UnchangedSkipped != 3 || stRec2.JobsEnqueued < 3 {
		t.Fatalf("expected Partition 2 recovery (CompleteEnumeration=true UnchangedSkipped=3 Jobs>=3), got %+v", stRec2)
	}
	stWarm2, err := scanner2.ScanLibrary(ctx, LibraryTarget{LibraryID: 2, Kind: LibraryKindMovie, Backend: mem2})
	if err != nil || !stWarm2.CompleteEnumeration || stWarm2.UnchangedSkipped != 6 || stWarm2.JobsEnqueued != 0 {
		t.Fatalf("expected 0 duplicate jobs on warm rescan, got stats=%+v err=%v", stWarm2, err)
	}
}

type nthCallFailTxQueue struct {
	*fakeTxQueue
	calls      atomic.Int32
	failOnCall int32
	failErr    error
}

func (q *nthCallFailTxQueue) EnqueueBatchTx(ctx context.Context, tx pgx.Tx, reqs []jobs.EnqueueRequest) (int, error) {
	if q.calls.Add(1) == q.failOnCall {
		return 0, q.failErr
	}
	return q.fakeTxQueue.EnqueueBatchTx(ctx, tx, reqs)
}

type nthCallFailQueue struct {
	jobs.Queue
	calls      atomic.Int32
	failOnCall int32
	failErr    error
}

func (q *nthCallFailQueue) Enqueue(ctx context.Context, req jobs.EnqueueRequest) (int64, bool, error) {
	if q.calls.Add(1) == q.failOnCall {
		return 0, false, q.failErr
	}
	return q.Queue.Enqueue(ctx, req)
}

func (q *nthCallFailQueue) EnqueueBatch(ctx context.Context, reqs []jobs.EnqueueRequest) (int, error) {
	if q.calls.Add(1) == q.failOnCall {
		return 0, q.failErr
	}
	if b, ok := q.Queue.(jobs.BatchEnqueuer); ok {
		return b.EnqueueBatch(ctx, reqs)
	}
	inserted := 0
	for _, r := range reqs {
		_, ok, err := q.Queue.Enqueue(ctx, r)
		if err != nil {
			return inserted, err
		}
		if ok {
			inserted++
		}
	}
	return inserted, nil
}

func TestScannerMegaSeriesSidecarPrefetchRootCheckpointAndUnorderedGuard(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC).UnixNano()

	// 1. Mega-series whose Season 01 exceeds PartitionSize -> must prefetch Show/tvshow.nfo,
	//    Show/poster.jpg, and Show/season01-poster.jpg before Season 01 flushes.
	mem := storage.NewMemoryBackend()
	_ = mem.Put("BigShow (2022)/tvshow.nfo", []byte("<tvshow><title>BigShow</title></tvshow>"), t0, "")
	_ = mem.Put("BigShow (2022)/poster.jpg", []byte("show-poster"), t0, "")
	_ = mem.Put("BigShow (2022)/season01-poster.jpg", []byte("s01-poster"), t0, "")
	_ = mem.Put("BigShow (2022)/season02-poster.jpg", []byte("s02-poster"), t0, "")
	for sn := 1; sn <= 2; sn++ {
		for ep := 1; ep <= 5; ep++ {
			rel := fmt.Sprintf("BigShow (2022)/Season %02d/BigShow - S%02dE%02d.mkv", sn, sn, ep)
			_ = mem.Put(rel, []byte(fmt.Sprintf("ep-%d-%d", sn, ep)), t0, "")
		}
	}

	repo := newMemoryRepo()
	q := newRecordingJobQueue()
	scanner := NewScanner(repo, q, nil, ScannerConfig{
		Workers:       2,
		BatchSize:     4,
		PartitionSize: 4, // smaller than 5 eps in Season 01
		DBPageSize:    4,
	})
	target := LibraryTarget{LibraryID: 1, Kind: LibraryKindTV, Backend: mem}

	stCold, err := scanner.ScanLibrary(ctx, target)
	if err != nil {
		t.Fatalf("mega-series cold scan: %v", err)
	}
	if stCold.Upserted != 10 || stCold.Partitions < 2 {
		t.Fatalf("unexpected mega-series cold stats: %+v", stCold)
	}

	// Verify series job received tvshow.nfo + poster.jpg and season01 job received season01-poster.jpg.
	var gotSeriesMeta, gotSeriesPoster, gotSeason1Poster bool
	for {
		j, err := q.ClaimNext(ctx, "w", []string{jobs.KindSidecarImport}, time.Minute)
		if err != nil || j == nil {
			break
		}
		var p MetadataImportPayload
		_ = json.Unmarshal(j.Payload, &p)
		if p.Kind == ItemKindSeries {
			gotSeriesMeta = slices.Equal(p.SidecarMetadata, []string{"BigShow (2022)/tvshow.nfo"})
			gotSeriesPoster = slices.Equal(p.SidecarPosters, []string{"BigShow (2022)/poster.jpg"})
		}
		if p.Kind == ItemKindSeason && p.SeasonNumber == 1 {
			gotSeason1Poster = slices.Equal(p.SidecarPosters, []string{"BigShow (2022)/season01-poster.jpg"})
		}
		_ = q.Complete(ctx, j.ID, "w")
	}
	if !gotSeriesMeta || !gotSeriesPoster || !gotSeason1Poster {
		t.Fatalf("mega-series prefetched sidecars missing: seriesMeta=%v seriesPoster=%v s01Poster=%v",
			gotSeriesMeta, gotSeriesPoster, gotSeason1Poster)
	}

	// Warm rescan must see identical SidecarDigest and enqueue 0 duplicate jobs.
	stWarm, err := scanner.ScanLibrary(ctx, target)
	if err != nil {
		t.Fatalf("mega-series warm scan: %v", err)
	}
	if stWarm.UnchangedSkipped != 10 || stWarm.JobsEnqueued != 0 {
		t.Fatalf("expected 0 duplicate jobs on mega-series warm scan, got %+v", stWarm)
	}

	// 2. Root media file present before subdirectories: checkpoint must NOT advance
	//    past A_Root.mkv until root closes at EOF so interruption never drops A_Root.mkv.
	rootMem := storage.NewMemoryBackend()
	_ = rootMem.Put("A_Root (2024).mkv", []byte("root-movie"), t0, "")
	for i := 1; i <= 5; i++ {
		_ = rootMem.Put(fmt.Sprintf("Sub%02d/Movie %02d (2024).mkv", i, i), []byte(fmt.Sprintf("sub-%02d", i)), t0, "")
	}
	rootRepo := newMemoryRepo()
	rootScanner := NewScanner(rootRepo, nil, nil, ScannerConfig{
		Workers:       2,
		BatchSize:     2,
		PartitionSize: 2,
		DBPageSize:    2,
	})
	intRoot := &interruptingBackend{Backend: rootMem, failAfter: 4, failErr: context.Canceled}
	if _, err := rootScanner.ScanLibrary(ctx, LibraryTarget{LibraryID: 2, Kind: LibraryKindMovie, Backend: intRoot}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if rootRepo.scanCursors[2] != "" {
		t.Fatalf("scan_cursor must not advance past buffered root media file, got %q", rootRepo.scanCursors[2])
	}
	stRootFull, err := rootScanner.ScanLibrary(ctx, LibraryTarget{LibraryID: 2, Kind: LibraryKindMovie, Backend: rootMem})
	if err != nil || !stRootFull.CompleteEnumeration || rootRepo.assetsByLibPath["2:A_Root (2024).mkv"] == nil {
		t.Fatalf("root media file missing after full recovery: stats=%+v err=%v", stRootFull, err)
	}

	// 3. Out-of-order storage walk succeeds cleanly and produces identical catalog & absence results.
	var reverseEntries []storage.FileEntry
	_ = mem.WalkStream(ctx, "", func(e storage.FileEntry) error {
		reverseEntries = append(reverseEntries, e)
		return nil
	})
	slices.Reverse(reverseEntries)
	oooBackend := &unorderedBackend{
		Backend: mem,
		entries: reverseEntries,
	}
	stOOO, err := scanner.ScanLibrary(ctx, LibraryTarget{LibraryID: 1, Kind: LibraryKindTV, Backend: oooBackend})
	if err != nil {
		t.Fatalf("out-of-order warm scan failed: %v", err)
	}
	if !stOOO.CompleteEnumeration || stOOO.UnchangedSkipped != 10 || stOOO.MarkedMissing != 0 || stOOO.JobsEnqueued != 0 {
		t.Fatalf("unexpected out-of-order warm scan stats: %+v", stOOO)
	}
	for _, a := range repo.assetsByLibPath {
		if a.LibraryID == 1 && a.Status != "active" {
			t.Fatalf("asset %s was marked %q on out-of-order walk", a.RelPath, a.Status)
		}
	}
}

func TestScannerScanDeltaTrustedIncremental(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 15, 11, 0, 0, 0, time.UTC).UnixNano()

	mem := storage.NewMemoryBackend()
	_ = mem.Put("Movies/Keep (2024)/Keep (2024).mkv", []byte("keep-bytes"), t0, "k1")
	_ = mem.Put("Movies/Keep (2024)/Keep (2024).en.srt", []byte("1\n00:00:01,000 --> 00:00:02,000\nHi\n"), t0, "")
	_ = mem.Put("Movies/OldDir/Moved (2024).mkv", []byte("moved-delta-unique"), t0, "m1")
	_ = mem.Put("Movies/Gone (2024)/Gone (2024).mkv", []byte("gone-bytes"), t0, "g1")
	_ = mem.Put("Movies/GoneDir/Part1 (2024) - CD1.mkv", []byte("gonedir-cd1"), t0, "gd1")
	_ = mem.Put("Movies/GoneDir/Part1 (2024) - CD2.mkv", []byte("gonedir-cd2"), t0, "gd2")
	_ = mem.Put("TV/Andor (2022)/Season 01/Andor - S01E01.mkv", []byte("andor-delta-e1"), t0, "a1")
	_ = mem.Put("TV/Andor (2022)/tvshow.nfo", []byte("<tvshow><title>Andor v1</title></tvshow>"), t0, "")

	repo := newMemoryRepo()
	q := newRecordingJobQueue()
	scanner := NewScanner(repo, q, nil, ScannerConfig{Workers: 2, BatchSize: 8, PartitionSize: 4, DBPageSize: 4})

	if _, err := scanner.ScanLibrary(ctx, LibraryTarget{LibraryID: 1, Kind: LibraryKindMixed, Backend: mem}); err != nil {
		t.Fatalf("seed scan: %v", err)
	}
	movedOrigID := repo.assetsByLibPath["1:Movies/OldDir/Moved (2024).mkv"].ID
	keepOrigDigest := repo.assetsByLibPath["1:Movies/Keep (2024)/Keep (2024).mkv"].SidecarDigest

	repo.mu.Lock()
	repo.loadFullCalls = 0
	repo.mu.Unlock()

	// Apply filesystem changes:
	// 1. Add new movie + sidecar
	_ = mem.Put("Movies/NewFilm (2025)/NewFilm (2025).mkv", []byte("new-film-bytes"), t0+1000, "n1")
	_ = mem.Put("Movies/NewFilm (2025)/movie.nfo", []byte("<movie><title>NewFilm</title></movie>"), t0+1000, "")
	// 2. Cross-directory move OldDir/Moved -> NewDir/Moved
	_ = mem.Delete("Movies/OldDir/Moved (2024).mkv")
	_ = mem.Put("Movies/NewDir/Moved (2024).mkv", []byte("moved-delta-unique"), t0+1000, "m2")
	// 3. Edit TV/Andor/tvshow.nfo
	_ = mem.Put("TV/Andor (2022)/tvshow.nfo", []byte("<tvshow><title>Andor v2 updated</title></tvshow>"), t0+2000, "")
	// 4. Delete single file Gone + entire directory GoneDir + sidecar Keep.en.srt
	_ = mem.Delete("Movies/Gone (2024)/Gone (2024).mkv")
	_ = mem.Delete("Movies/GoneDir/Part1 (2024) - CD1.mkv")
	_ = mem.Delete("Movies/GoneDir/Part1 (2024) - CD2.mkv")
	_ = mem.Delete("Movies/Keep (2024)/Keep (2024).en.srt")

	// Reject traversal paths before touching repo.
	if _, err := scanner.ScanDelta(ctx, DeltaTarget{
		LibraryID:    1,
		Kind:         LibraryKindMixed,
		Backend:      mem,
		ChangedPaths: []string{"../escape.mkv"},
	}); err == nil {
		t.Fatal("expected error for traversal path in ScanDelta")
	}

	stDelta, err := scanner.ScanDelta(ctx, DeltaTarget{
		LibraryID: 1,
		Kind:      LibraryKindMixed,
		Backend:   mem,
		ChangedPaths: []string{
			"Movies/NewFilm (2025)/NewFilm (2025).mkv",
			"Movies/NewDir/Moved (2024).mkv",
			"TV/Andor (2022)/tvshow.nfo",
			"Movies/Keep (2024)/Keep (2024).mkv",
		},
		DeletedPaths: []string{
			"Movies/OldDir/Moved (2024).mkv",     // moved -> must NOT be marked missing
			"Movies/Keep (2024)/Keep (2024).mkv", // stale delete (still exists!) -> must NOT be marked missing
			"Movies/Gone (2024)/Gone (2024).mkv", // confirmed file delete -> marked missing
			"Movies/GoneDir",                     // confirmed dir delete -> 2 parts marked missing
			"Movies/Keep (2024)/Keep (2024).en.srt",
		},
	})
	if err != nil {
		t.Fatalf("ScanDelta: %v", err)
	}
	if repo.loadFullCalls != 0 {
		t.Fatalf("ScanDelta must never call LoadExistingAssets, got %d", repo.loadFullCalls)
	}
	if stDelta.Relocated != 1 || stDelta.MarkedMissing != 3 || stDelta.Upserted != 1 || stDelta.CompleteEnumeration {
		t.Fatalf("unexpected ScanDelta stats (want Relocated=1 MarkedMissing=3 Upserted=1): %+v", stDelta)
	}
	if moved := repo.assetsByLibPath["1:Movies/NewDir/Moved (2024).mkv"]; moved == nil || moved.ID != movedOrigID || moved.Status != "active" {
		t.Fatalf("ScanDelta cross-dir move lost asset_id: got %+v want %d", moved, movedOrigID)
	}
	if keep := repo.assetsByLibPath["1:Movies/Keep (2024)/Keep (2024).mkv"]; keep == nil || keep.Status != "active" {
		t.Fatalf("Keep should remain active: %+v", keep)
	} else if keep.SidecarDigest == keepOrigDigest || keep.SidecarDigest != "" {
		t.Fatalf("Keep sidecar_digest should clear after .en.srt deletion: got %q (orig %q)", keep.SidecarDigest, keepOrigDigest)
	}
	for _, gonePath := range []string{
		"1:Movies/Gone (2024)/Gone (2024).mkv",
		"1:Movies/GoneDir/Part1 (2024) - CD1.mkv",
		"1:Movies/GoneDir/Part1 (2024) - CD2.mkv",
	} {
		if a := repo.assetsByLibPath[gonePath]; a == nil || a.Status != "missing" {
			t.Fatalf("expected %s marked missing, got %+v", gonePath, a)
		}
	}
}

// S3 prefixes need not have a corresponding object. A stale directory
// deletion must not hide a surviving child.
type virtualPrefixStorage struct{ storage.Backend }

func (b virtualPrefixStorage) Stat(ctx context.Context, rel string) (storage.FileEntry, error) {
	if rel == "media" {
		return storage.FileEntry{}, storage.ErrNotFound
	}
	return b.Backend.Stat(ctx, rel)
}
func TestDeltaMissingPrefixDoesNotHideExistingChildren(t *testing.T) {
	mem := storage.NewMemoryBackend()
	defer mem.Close()
	const rel, sub = "media/Still (2024).mkv", "media/Still (2024).en.srt"
	if err := mem.Put(rel, []byte("still"), 1, ""); err != nil {
		t.Fatal(err)
	}
	if err := mem.Put(sub, []byte("subtitle"), 1, ""); err != nil {
		t.Fatal(err)
	}
	repo := newMemoryRepo()
	queue := newRecordingJobQueue()
	scanner := NewScanner(repo, queue, nil, ScannerConfig{})
	ctx := t.Context()
	if _, err := scanner.ScanLibrary(ctx, LibraryTarget{LibraryID: 1, Kind: LibraryKindMovie, Backend: mem}); err != nil {
		t.Fatal(err)
	}
	if err := mem.Delete(sub); err != nil {
		t.Fatal(err)
	}
	stats, err := scanner.ScanDelta(ctx, DeltaTarget{
		LibraryID: 1, Kind: LibraryKindMovie, Backend: virtualPrefixStorage{mem}, DeletedPaths: []string{"media", sub},
	})
	asset := repo.assetsByLibPath["1:"+rel]
	if err != nil || stats.MarkedMissing != 0 || asset.Status != "active" || asset.SidecarDigest != "" {
		t.Fatalf("virtual prefix delete: %+v asset=%+v err=%v", stats, asset, err)
	}
	queued, err := queue.ListRecent(ctx, 10, jobs.StateQueued, jobs.KindSubtitleExtract)
	if err != nil || len(queued) != 1 {
		t.Fatalf("queued subtitle refreshes = %d, err=%v", len(queued), err)
	}
	var payload SubtitleExtractPayload
	if err := json.Unmarshal(queued[0].Payload, &payload); err != nil || payload.SidecarSubtitles == nil || len(payload.SidecarSubtitles) != 0 {
		t.Fatalf("expected an explicit empty sidecar snapshot: %s (%v)", queued[0].Payload, err)
	}
}

type failedStatStorage struct {
	storage.Backend
	err error
}

func (b failedStatStorage) Stat(context.Context, string) (storage.FileEntry, error) {
	return storage.FileEntry{}, b.err
}

func TestScanDeltaRetriesUnverifiedDeletion(t *testing.T) {
	ctx := t.Context()
	mem := storage.NewMemoryBackend()
	defer mem.Close()
	const rel = "Gone (2024).mkv"
	if err := mem.Put(rel, []byte("synthetic media"), 1, ""); err != nil {
		t.Fatal(err)
	}
	repo := newMemoryRepo()
	scanner := NewScanner(repo, nil, nil, ScannerConfig{})
	if _, err := scanner.ScanLibrary(ctx, LibraryTarget{LibraryID: 1, Kind: LibraryKindMovie, Backend: mem}); err != nil {
		t.Fatal(err)
	}
	if err := mem.Delete(rel); err != nil {
		t.Fatal(err)
	}
	unavailable := errors.New("storage temporarily unavailable")
	delta := DeltaTarget{LibraryID: 1, Kind: LibraryKindMovie, Backend: failedStatStorage{mem, unavailable}, DeletedPaths: []string{rel}}
	if stats, err := scanner.ScanDelta(ctx, delta); !errors.Is(err, unavailable) || stats.MarkedMissing != 0 {
		t.Fatalf("unverified deletion: %+v %v", stats, err)
	}
	delta.Backend = mem
	if stats, err := scanner.ScanDelta(ctx, delta); err != nil || stats.MarkedMissing != 1 {
		t.Fatalf("retried deletion: %+v %v", stats, err)
	}
}

func TestSeenIDSetBitmapSemantics(t *testing.T) {
	var s seenIDSet

	// Zero, negative, and nil safety.
	var nilSet *seenIDSet
	nilSet.Add(1)
	if nilSet.Has(1) || nilSet.Len() != 0 {
		t.Fatal("nil seenIDSet should be a safe empty set")
	}
	s.Add(0)
	s.Add(-1)
	s.Add(-999999)
	if s.Has(0) || s.Has(-1) || s.Len() != 0 {
		t.Fatalf("non-positive IDs must be ignored: len=%d", s.Len())
	}

	// Chunk boundary and sparse high IDs (65,536 IDs per chunk).
	probeIDs := []int64{
		1, 2, 63, 64, 65,
		65535, 65536, 65537,
		131071, 131072,
		1_000_000_000,
		1_000_065_536,
		(1 << 40) + 42,
	}
	for _, id := range probeIDs {
		if s.Has(id) {
			t.Fatalf("unexpected Has(%d)=true before Add", id)
		}
		s.Add(id)
		s.Add(id) // idempotent duplicate
		if !s.Has(id) {
			t.Fatalf("expected Has(%d)=true after Add", id)
		}
	}
	if s.Len() != len(probeIDs) {
		t.Fatalf("Len() = %d, want %d", s.Len(), len(probeIDs))
	}
	if s.Has(65534) || s.Has(65538) || s.Has(1_000_000_001) {
		t.Fatal("neighboring unset IDs reported as present")
	}

	// Dense bulk count across multiple chunks.
	var bulk seenIDSet
	const total = 200_000
	for id := int64(1); id <= total; id += 2 {
		bulk.Add(id)
	}
	if bulk.Len() != total/2 {
		t.Fatalf("bulk Len() = %d, want %d", bulk.Len(), total/2)
	}
	if len(bulk.chunks) != (total>>seenIDChunkBits)+1 {
		t.Fatalf("bulk chunks = %d, want %d", len(bulk.chunks), (total>>seenIDChunkBits)+1)
	}
	for id := int64(1); id <= total; id++ {
		want := id%2 == 1
		if got := bulk.Has(id); got != want {
			t.Fatalf("bulk.Has(%d) = %v, want %v", id, got, want)
		}
	}
}

func TestScannerOutOfOrderWalkCatalogMovesAndAbsence(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 15, 13, 0, 0, 0, time.UTC).UnixNano()

	mem := storage.NewMemoryBackend()
	_ = mem.Put("TV/Show (2023)/tvshow.nfo", []byte("<tvshow><title>Show</title></tvshow>"), t0, "")
	_ = mem.Put("TV/Show (2023)/poster.jpg", []byte("show-poster"), t0, "")
	_ = mem.Put("TV/Show (2023)/season02-poster.jpg", []byte("s02-poster"), t0, "")
	_ = mem.Put("TV/Show (2023)/Season 02/Show - S02E01.mkv", []byte("show-s02e01-unique"), t0, "s2e1")
	_ = mem.Put("TV/Show (2023)/Season 01/Show - S01E01.mkv", []byte("show-s01e01-unique"), t0, "s1e1")
	_ = mem.Put("Movies/Alpha (2020)/Alpha (2020).mkv", []byte("alpha-unique-payload"), t0, "a1")
	_ = mem.Put("Movies/Zulu (2021)/Zulu (2021).mkv", []byte("zulu-unique-payload"), t0, "z1")
	_ = mem.Put("Movies/DeleteMe (2022)/DeleteMe (2022).mkv", []byte("deleteme-payload"), t0, "d1")

	collectReversed := func() []storage.FileEntry {
		var entries []storage.FileEntry
		_ = mem.WalkStream(ctx, "", func(e storage.FileEntry) error {
			entries = append(entries, e)
			return nil
		})
		slices.Reverse(entries)
		return entries
	}

	// 1. Cold scan with strictly reversed (out-of-order) storage stream.
	repoOOO := newMemoryRepo()
	qOOO := newRecordingJobQueue()
	scannerOOO := NewScanner(repoOOO, qOOO, nil, ScannerConfig{
		Workers:       4,
		BatchSize:     2,
		PartitionSize: 2,
		DBPageSize:    2,
	})
	stCold, err := scannerOOO.ScanLibrary(ctx, LibraryTarget{
		LibraryID: 1,
		Kind:      LibraryKindMixed,
		Backend:   &unorderedBackend{Backend: mem, entries: collectReversed()},
	})
	if err != nil {
		t.Fatalf("out-of-order cold scan: %v", err)
	}
	if !stCold.CompleteEnumeration || stCold.Upserted != 5 || stCold.MarkedMissing != 0 {
		t.Fatalf("unexpected out-of-order cold stats: %+v", stCold)
	}

	// Compare catalog results against an ordered cold scan.
	repoOrd := newMemoryRepo()
	scannerOrd := NewScanner(repoOrd, newRecordingJobQueue(), nil, ScannerConfig{
		Workers:       4,
		BatchSize:     2,
		PartitionSize: 2,
		DBPageSize:    2,
	})
	if _, err := scannerOrd.ScanLibrary(ctx, LibraryTarget{LibraryID: 1, Kind: LibraryKindMixed, Backend: mem}); err != nil {
		t.Fatalf("ordered cold scan: %v", err)
	}
	if len(repoOOO.assetsByLibPath) != len(repoOrd.assetsByLibPath) {
		t.Fatalf("asset count mismatch: ooo=%d ord=%d", len(repoOOO.assetsByLibPath), len(repoOrd.assetsByLibPath))
	}
	for k, ordA := range repoOrd.assetsByLibPath {
		oooA := repoOOO.assetsByLibPath[k]
		if oooA == nil || oooA.SidecarDigest != ordA.SidecarDigest || oooA.Fingerprint != ordA.Fingerprint {
			t.Fatalf("asset %s mismatch: ooo=%+v ord=%+v", k, oooA, ordA)
		}
	}

	// 2. Cross-directory moves (both directions) + genuine deletion under reversed walk order.
	alphaID := repoOOO.assetsByLibPath["1:Movies/Alpha (2020)/Alpha (2020).mkv"].ID
	zuluID := repoOOO.assetsByLibPath["1:Movies/Zulu (2021)/Zulu (2021).mkv"].ID
	_ = mem.Delete("Movies/Alpha (2020)/Alpha (2020).mkv")
	_ = mem.Put("Z_Relocated/Alpha (2020)/Alpha (2020).mkv", []byte("alpha-unique-payload"), t0+1000, "a2")
	_ = mem.Delete("Movies/Zulu (2021)/Zulu (2021).mkv")
	_ = mem.Put("A_Relocated/Zulu (2021)/Zulu (2021).mkv", []byte("zulu-unique-payload"), t0+1000, "z2")
	_ = mem.Delete("Movies/DeleteMe (2022)/DeleteMe (2022).mkv")

	stDelta, err := scannerOOO.ScanLibrary(ctx, LibraryTarget{
		LibraryID: 1,
		Kind:      LibraryKindMixed,
		Backend:   &unorderedBackend{Backend: mem, entries: collectReversed()},
	})
	if err != nil {
		t.Fatalf("out-of-order move+delete scan: %v", err)
	}
	if !stDelta.CompleteEnumeration || stDelta.Relocated != 2 || stDelta.MarkedMissing != 1 || stDelta.Upserted != 0 || stDelta.UnchangedSkipped != 2 {
		t.Fatalf("unexpected out-of-order move+delete stats: %+v", stDelta)
	}
	if got := repoOOO.assetsByLibPath["1:Z_Relocated/Alpha (2020)/Alpha (2020).mkv"]; got == nil || got.ID != alphaID || got.Status != "active" {
		t.Fatalf("Alpha move failed under out-of-order walk: %+v (want ID=%d)", got, alphaID)
	}
	if got := repoOOO.assetsByLibPath["1:A_Relocated/Zulu (2021)/Zulu (2021).mkv"]; got == nil || got.ID != zuluID || got.Status != "active" {
		t.Fatalf("Zulu move failed under out-of-order walk: %+v (want ID=%d)", got, zuluID)
	}
	if del := repoOOO.assetsByLibPath["1:Movies/DeleteMe (2022)/DeleteMe (2022).mkv"]; del == nil || del.Status != "missing" {
		t.Fatalf("DeleteMe not marked missing under out-of-order walk: %+v", del)
	}
}

func TestScannerPOSIXConcurrentWalkDirsEndToEnd(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()

	writeFile := func(rel, content string) {
		t.Helper()
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", full, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", full, err)
		}
	}

	writeFile("TV/Andor (2022)/tvshow.nfo", "<tvshow><title>Andor</title></tvshow>")
	writeFile("TV/Andor (2022)/poster.jpg", "andor-poster")
	writeFile("TV/Andor (2022)/season01-poster.jpg", "andor-s01")
	writeFile("TV/Andor (2022)/Season 01/Andor - S01E01.mkv", "andor-ep1-bytes-unique")
	writeFile("TV/Andor (2022)/Season 01/Andor - S01E02.mkv", "andor-ep2-bytes-unique")
	writeFile("Movies/Dune (2021)/Dune (2021).mkv", "dune-movie-bytes-unique")
	writeFile("Movies/Dune (2021)/Dune (2021).en.srt", "1\n00:00:01,000 --> 00:00:02,000\nHi\n")
	writeFile("Movies/RemoveMe (2020)/RemoveMe (2020).mkv", "removeme-bytes-unique")
	writeFile("Movies/Dune (2021)/README.txt", "ignored")

	posix, err := storage.NewPOSIXBackend(root)
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}
	defer posix.Close()

	repo := newMemoryRepo()
	q := newRecordingJobQueue()
	scanner := NewScanner(repo, q, nil, ScannerConfig{
		Workers:       4,
		WalkWorkers:   4,
		BatchSize:     4,
		PartitionSize: 2,
		DBPageSize:    2,
	})
	target := LibraryTarget{LibraryID: 1, Kind: LibraryKindMixed, Backend: posix}

	stCold, err := scanner.ScanLibrary(ctx, target)
	if err != nil {
		t.Fatalf("POSIX cold scan: %v", err)
	}
	if !stCold.CompleteEnumeration || stCold.Upserted != 4 || stCold.MarkedMissing != 0 {
		t.Fatalf("unexpected POSIX cold stats: %+v", stCold)
	}

	// Warm rescan must skip all 4 assets with 0 jobs.
	stWarm, err := scanner.ScanLibrary(ctx, target)
	if err != nil {
		t.Fatalf("POSIX warm scan: %v", err)
	}
	if !stWarm.CompleteEnumeration || stWarm.UnchangedSkipped != 4 || stWarm.JobsEnqueued != 0 {
		t.Fatalf("unexpected POSIX warm stats: %+v", stWarm)
	}

	// Move Dune to a new directory and delete RemoveMe.
	duneID := repo.assetsByLibPath["1:Movies/Dune (2021)/Dune (2021).mkv"].ID
	if err := os.MkdirAll(filepath.Join(root, "Archive", "SciFi"), 0o755); err != nil {
		t.Fatalf("mkdir archive: %v", err)
	}
	if err := os.Rename(
		filepath.Join(root, "Movies", "Dune (2021)", "Dune (2021).mkv"),
		filepath.Join(root, "Archive", "SciFi", "Dune (2021).mkv"),
	); err != nil {
		t.Fatalf("rename dune: %v", err)
	}
	if err := os.Remove(filepath.Join(root, "Movies", "RemoveMe (2020)", "RemoveMe (2020).mkv")); err != nil {
		t.Fatalf("remove RemoveMe: %v", err)
	}

	stMove, err := scanner.ScanLibrary(ctx, target)
	if err != nil {
		t.Fatalf("POSIX move+delete scan: %v", err)
	}
	if !stMove.CompleteEnumeration || stMove.Relocated != 1 || stMove.MarkedMissing != 1 || stMove.UnchangedSkipped != 2 {
		t.Fatalf("unexpected POSIX move+delete stats: %+v", stMove)
	}
	if moved := repo.assetsByLibPath["1:Archive/SciFi/Dune (2021).mkv"]; moved == nil || moved.ID != duneID {
		t.Fatalf("POSIX moved Dune lost asset_id: got %+v want %d", moved, duneID)
	}
	if del := repo.assetsByLibPath["1:Movies/RemoveMe (2020)/RemoveMe (2020).mkv"]; del == nil || del.Status != "missing" {
		t.Fatalf("POSIX deleted RemoveMe not marked missing: %+v", del)
	}
}

type activePageRepoWrapper struct {
	*memoryRepo
	activePageCalls  int
	markMissingSizes []int
}

func (w *activePageRepoWrapper) LoadActiveAssetsPage(ctx context.Context, libraryID int64, afterRelPath string, limit int) (ActiveAssetPage, error) {
	w.activePageCalls++
	return w.memoryRepo.LoadActiveAssetsPage(ctx, libraryID, afterRelPath, limit)
}

func (w *activePageRepoWrapper) MarkMissing(ctx context.Context, libraryID int64, relPaths []string) (int, error) {
	w.markMissingSizes = append(w.markMissingSizes, len(relPaths))
	return w.memoryRepo.MarkMissing(ctx, libraryID, relPaths)
}

func TestScannerBoundedActiveSweep(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 15, 14, 0, 0, 0, time.UTC).UnixNano()

	// 1. Root and nested directories cold + warm scan through cohesive Repository.
	mem := storage.NewMemoryBackend()
	_ = mem.Put("RootFilm (2024).mkv", []byte("root-film"), t0, "r1")
	_ = mem.Put("SubA/FilmA (2024).mkv", []byte("film-a"), t0, "a1")
	_ = mem.Put("SubB/FilmB (2024).mkv", []byte("film-b"), t0, "b1")

	baseRepo := newMemoryRepo()
	scannerBasic := NewScanner(baseRepo, nil, nil, ScannerConfig{Workers: 2, BatchSize: 4, PartitionSize: 2, DBPageSize: 2})
	target := LibraryTarget{LibraryID: 1, Kind: LibraryKindMovie, Backend: mem}

	stCold, err := scannerBasic.ScanLibrary(ctx, target)
	if err != nil || !stCold.CompleteEnumeration || stCold.Upserted != 3 {
		t.Fatalf("cold scan: stats=%+v err=%v", stCold, err)
	}
	stWarm, err := scannerBasic.ScanLibrary(ctx, target)
	if err != nil || !stWarm.CompleteEnumeration || stWarm.UnchangedSkipped != 3 || stWarm.MarkedMissing != 0 {
		t.Fatalf("warm scan: stats=%+v err=%v", stWarm, err)
	}

	// 2. LoadActiveAssetsPage fast path with > missingMarkBatchSize missing rows:
	//    verifies bounded MarkMissing batches (<= 2048) and exact seen-ID preservation.
	activeRepo := &activePageRepoWrapper{memoryRepo: newMemoryRepo()}
	const totalSeed = missingMarkBatchSize*2 + 5
	activeRepo.mu.Lock()
	for i := 0; i < totalSeed; i++ {
		id := activeRepo.allocID()
		rp := fmt.Sprintf("Bulk/%04d/Movie %04d (2024).mkv", i/50, i)
		activeRepo.assetsByLibPath["2:"+rp] = &memAsset{
			ID:            id,
			LibraryID:     2,
			VersionID:     1,
			RelPath:       rp,
			FileSize:      10,
			MtimeNS:       t0,
			MediaRevision: 1,
			Status:        "active",
		}
	}
	activeRepo.mu.Unlock()

	mem2 := storage.NewMemoryBackend()
	// Keep 1 file alive; the remaining 4100 should be marked missing in <= 2048-sized batches.
	_ = mem2.Put("Bulk/0000/Movie 0000 (2024).mkv", []byte("0123456789"), t0, "")

	scannerActive := NewScanner(activeRepo, nil, nil, ScannerConfig{Workers: 2, BatchSize: 64, DBPageSize: 512})
	stSweep, err := scannerActive.ScanLibrary(ctx, LibraryTarget{LibraryID: 2, Kind: LibraryKindMovie, Backend: mem2})
	if err != nil {
		t.Fatalf("active sweep scan: %v", err)
	}
	if !stSweep.CompleteEnumeration || stSweep.UnchangedSkipped != 1 || stSweep.MarkedMissing != totalSeed-1 {
		t.Fatalf("unexpected active sweep stats: %+v", stSweep)
	}
	if activeRepo.activePageCalls < 8 {
		t.Fatalf("expected paged LoadActiveAssetsPage calls >= 8, got %d", activeRepo.activePageCalls)
	}
	if len(activeRepo.markMissingSizes) != 3 {
		t.Fatalf("expected 3 bounded MarkMissing batches, got %v", activeRepo.markMissingSizes)
	}
	for _, sz := range activeRepo.markMissingSizes {
		if sz <= 0 || sz > missingMarkBatchSize {
			t.Fatalf("MarkMissing batch size %d out of bounds (1..%d)", sz, missingMarkBatchSize)
		}
	}
	if keep := activeRepo.assetsByLibPath["2:Bulk/0000/Movie 0000 (2024).mkv"]; keep == nil || keep.Status != "active" {
		t.Fatalf("surviving asset was falsely marked missing: %+v", keep)
	}
}

func TestMatcherFastPathEquivalence(t *testing.T) {
	// 1. findSeasonEpisode vs reSeasonEpisode equivalence across tricky cases.
	epCases := []string{
		"Show.S01E01.Pilot.1080p",
		"Andor - S01E02-E03 - Double Episode",
		"Show.S01E01E02E03.1080p",
		"Show.S01E02-03.1080p",
		"Show.S01E02-1080p",
		"Show.S1234E01.BadSeason",
		"[S01E01] Bracketed",
		"(s1.e2) Paren",
		"Show S01_E002-e4 End",
		"Show S01E01-1234 TooManyDigits",
		"Show.S01E01.Episode",
		"电影 ſ01E02",
		"Movie (2024) 1080p",
	}
	for _, s := range epCases {
		gotStart, gotEnd, gotS, gotE, gotExtra, gotOK := findSeasonEpisode(s)
		loc := reSeasonEpisode.FindStringSubmatchIndex(s)
		if (loc != nil) != gotOK {
			t.Fatalf("findSeasonEpisode(%q): ok=%v, regex matched=%v", s, gotOK, loc != nil)
		}
		if !gotOK {
			continue
		}
		wantS, _ := strconv.Atoi(s[loc[2]:loc[3]])
		wantE, _ := strconv.Atoi(s[loc[4]:loc[5]])
		var wantExtra string
		if loc[6] >= 0 && loc[7] > loc[6] {
			wantExtra = s[loc[6]:loc[7]]
		}
		if gotStart != loc[0] || gotEnd != loc[1] || gotS != wantS || gotE != wantE || gotExtra != wantExtra {
			t.Fatalf("findSeasonEpisode(%q) = (%d,%d,s=%d,e=%d,%q), want (%d,%d,s=%d,e=%d,%q)",
				s, gotStart, gotEnd, gotS, gotE, gotExtra, loc[0], loc[1], wantS, wantE, wantExtra)
		}
	}

	// 2. extractAndStripProviderIDs vs original regex equivalence.
	reProviderRef := regexp.MustCompile(`(?i)[\{\[\(]\s*(tmdb|imdb|tvdb|anidb)(?:id)?\s*[-:=]\s*(tt\d+|\d+)\s*[\}\]\)]`)
	providerCases := []string{
		"Dune (2021) [tmdb-438631]",
		"Matrix {imdbid:TT0133093}",
		"Show (tvdb=81189)",
		"Anime [anidb-1234] [tmdb-999]",
		"[[tmdb-123]]",
		"电影 [tmdb-456] 中文标题",
		"NoTag (2024)",
		"BadTag [tmdb-abc]",
		"Mixed [ IMDB - TT0099 ] (tMdBiD: 42)",
	}
	for _, s := range providerCases {
		gotClean, gotIDs := extractAndStripProviderIDs(s, nil)
		matches := reProviderRef.FindAllStringSubmatch(s, -1)
		var wantIDs map[string]string
		wantClean := s
		if len(matches) > 0 {
			wantIDs = make(map[string]string, len(matches))
			for _, m := range matches {
				p := strings.ToLower(strings.TrimSpace(m[1]))
				id := strings.TrimSpace(m[2])
				if p == "imdb" {
					id = strings.ToLower(id)
				}
				wantIDs[p] = id
			}
			wantClean = collapseSpaces(reProviderRef.ReplaceAllString(s, " "))
		}
		if gotClean != wantClean || !reflect.DeepEqual(gotIDs, wantIDs) {
			t.Fatalf("extractAndStripProviderIDs(%q) = (%q, %v), want (%q, %v)", s, gotClean, gotIDs, wantClean, wantIDs)
		}
	}

	// 3. findVersionTokenIndex vs original reVersionToken equivalence.
	reVersionRef := regexp.MustCompile(`(?i)\b(?:2160p|1080p|720p|576p|480p|4k|8k|uhd|fhd|hd|sd|remux|bluray|blu-ray|bdrip|brrip|web-dl|webdl|webrip|hdtv|dvdrip|hdr|hdr10|hdr10\+|dv|dovi|sdr|hevc|h\.?265|x265|h\.?264|x264|av1|vp9|atmos|truehd|dts|dts-hd|ac3|eac3|aac|flac|imax|3d|extended|unrated|theatrical|remastered|open[\s._\-]*matte|director'?s?[\s._\-]*cut|final[\s._\-]*cut|special[\s._\-]*edition)\b`)
	versionCases := []string{
		"Pilot.1080p.WEB-DL.x265",
		"Title.2160p.Blu-Ray.HDR10+.Atmos",
		"Title.720p.HDTV.H.264",
		"Title.576p.DVDRip.H265",
		"Title.480p.WEBRip.AV1",
		"Title 4K REMUX DoVi TrueHD",
		"Title 8K UHD FHD HD SD SDR",
		"Title BDRip BRRip WEBDL DTS-HD EAC3 AC3 AAC FLAC VP9",
		"Title IMAX 3D Extended Unrated Theatrical Remastered",
		"Title Open Matte",
		"Title Open_Matte",
		"Title Director's Cut",
		"Title Directors Cut",
		"Title Director Cut",
		"Title Final Cut",
		"Title Special Edition",
		"Shadow HDRoom Flacidity 3Days 4Kids Websters Plain Episode Name",
	}
	for _, s := range versionCases {
		gotIdx := findVersionTokenIndex(s)
		loc := reVersionRef.FindStringIndex(s)
		wantIdx := -1
		if loc != nil {
			wantIdx = loc[0]
		}
		if gotIdx != wantIdx {
			t.Fatalf("findVersionTokenIndex(%q) = %d, want %d", s, gotIdx, wantIdx)
		}
	}

	// 4. seasonFromDirName ASCII & Unicode cases.
	seasonCases := []struct {
		dir    string
		wantN  int
		wantOK bool
	}{
		{"Season 01", 1, true},
		{"season_2", 2, true},
		{"S03", 3, true},
		{"Specials", 0, true},
		{"ſeason 02", 2, true},
		{"Season 1234", 0, false},
		{"S 01", 0, false},
		{"Extras", 0, false},
	}
	for _, tc := range seasonCases {
		n, ok := seasonFromDirName(tc.dir)
		if n != tc.wantN || ok != tc.wantOK {
			t.Fatalf("seasonFromDirName(%q) = (%d, %v), want (%d, %v)", tc.dir, n, ok, tc.wantN, tc.wantOK)
		}
	}
}

func TestSidecarIndexBinarySearchSeparatorEdgeCases(t *testing.T) {
	idx := newSidecarIndex()
	dir := "Show/Season 01"
	// Populate > sidecarIndexMapThreshold subtitles including names with ' ' and '-'
	// (ASCII < '.') between exact stem "foo" and dot-prefixed "foo.en".
	subs := []string{
		dir + "/aaa.en.srt",
		dir + "/bbb.en.srt",
		dir + "/ccc.en.srt",
		dir + "/ddd.en.srt",
		dir + "/eee.en.srt",
		dir + "/foo.srt",
		dir + "/foo - commentary.srt",
		dir + "/foo extra.en.srt",
		dir + "/foo.en.srt",
		dir + "/foo.zh.forced.ass",
		dir + "/foo2.en.srt",
		dir + "/zzz.en.srt",
	}
	for i, p := range subs {
		idx.addSubtitle(p, int64(100+i), int64(200+i))
	}
	idx.finalize()
	if !idx.dirSubtitles[dir].indexed {
		t.Fatal("expected large subtitle bucket to be indexed")
	}

	got, _, digest := idx.matchSubtitles(dir + "/foo.mkv")
	want := []string{dir + "/foo.srt", dir + "/foo.en.srt", dir + "/foo.zh.forced.ass"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("matchSubtitles(foo.mkv) = %v, want %v", got, want)
	}
	sc := newSidecarScratch()
	combined := formatCombinedSidecarDigest("", digest)
	if !idx.combinedDigestMatches(dir+"/foo.mkv", combined, sc) {
		t.Fatalf("combinedDigestMatches returned false for %q", combined)
	}
}

type countingStreamBackend struct {
	storage.Backend
	customEntries []storage.FileEntry
	statCalls     atomic.Int64
}

func (b *countingStreamBackend) Stat(ctx context.Context, relPath string) (storage.FileEntry, error) {
	b.statCalls.Add(1)
	return b.Backend.Stat(ctx, relPath)
}

func (b *countingStreamBackend) WalkStream(ctx context.Context, prefix string, fn func(storage.FileEntry) error) error {
	if len(b.customEntries) > 0 {
		cleanPrefix := normalizeRelPath(prefix)
		for _, e := range b.customEntries {
			if err := ctx.Err(); err != nil {
				return err
			}
			if cleanPrefix != "" && !matchesRelPathPrefix(normalizeRelPath(e.RelPath), cleanPrefix) {
				continue
			}
			if err := fn(e); err != nil {
				return err
			}
		}
		return nil
	}
	if sw, ok := b.Backend.(storage.StreamWalker); ok {
		return sw.WalkStream(ctx, prefix, fn)
	}
	return errors.New("inner backend does not support WalkStream")
}

type countingReadDirBackend struct {
	*countingStreamBackend
	readDirCalls atomic.Int64
	readDirErr   error
}

func (b *countingReadDirBackend) ReadDir(ctx context.Context, dir string) ([]storage.FileEntry, error) {
	b.readDirCalls.Add(1)
	if b.readDirErr != nil {
		return nil, b.readDirErr
	}
	wantDir := normalizeRelPath(dir)
	if wantDir == "" {
		wantDir = "."
	}
	var direct []storage.FileEntry
	err := b.Backend.(storage.StreamWalker).WalkStream(ctx, dir, func(e storage.FileEntry) error {
		if cleanDir(normalizeRelPath(e.RelPath)) == wantDir {
			direct = append(direct, e)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return direct, nil
}

func TestScannerStreamingWalkNoParentStatStormAndReadDirFastPath(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC).UnixNano()

	mem := storage.NewMemoryBackend()
	_ = mem.Put("TV/Andor (2022)/tvshow.nfo", []byte("<tvshow><title>Andor</title></tvshow>"), t0, "")
	_ = mem.Put("TV/Andor (2022)/poster.jpg", []byte("andor-poster"), t0, "")
	_ = mem.Put("TV/Andor (2022)/fanart.jpg", []byte("andor-fanart"), t0, "")
	_ = mem.Put("TV/Andor (2022)/season01-poster.jpg", []byte("s01-poster"), t0, "")
	_ = mem.Put("TV/Andor (2022)/season02-poster.jpg", []byte("s02-poster"), t0, "")
	_ = mem.Put("TV/Andor (2022)/season03-poster.jpg", []byte("s03-poster"), t0, "")
	for sn := 1; sn <= 3; sn++ {
		for ep := 1; ep <= 4; ep++ {
			rel := fmt.Sprintf("TV/Andor (2022)/Season %02d/Andor - S%02dE%02d.mkv", sn, sn, ep)
			_ = mem.Put(rel, []byte(fmt.Sprintf("andor-s%02de%02d-unique", sn, ep)), t0, "")
		}
	}

	assertSeriesAndSeasonJobs := func(t *testing.T, q *recordingJobQueue, wantSeasons []int) {
		t.Helper()
		var gotSeriesMeta, gotSeriesPoster, gotSeriesBackdrop bool
		gotSeasonPosters := make(map[int]bool)
		for {
			j, err := q.ClaimNext(ctx, "w", []string{jobs.KindSidecarImport}, time.Minute)
			if err != nil || j == nil {
				break
			}
			var p MetadataImportPayload
			_ = json.Unmarshal(j.Payload, &p)
			if p.Kind == ItemKindSeries {
				gotSeriesMeta = slices.Equal(p.SidecarMetadata, []string{"TV/Andor (2022)/tvshow.nfo"})
				gotSeriesPoster = slices.Equal(p.SidecarPosters, []string{"TV/Andor (2022)/poster.jpg"})
				gotSeriesBackdrop = slices.Equal(p.SidecarBackdrops, []string{"TV/Andor (2022)/fanart.jpg"})
			}
			if p.Kind == ItemKindSeason {
				want := fmt.Sprintf("TV/Andor (2022)/season%02d-poster.jpg", p.SeasonNumber)
				if slices.Equal(p.SidecarPosters, []string{want}) {
					gotSeasonPosters[p.SeasonNumber] = true
				}
			}
			_ = q.Complete(ctx, j.ID, "w")
		}
		if !gotSeriesMeta || !gotSeriesPoster || !gotSeriesBackdrop {
			t.Fatalf("missing series sidecars: meta=%v poster=%v backdrop=%v", gotSeriesMeta, gotSeriesPoster, gotSeriesBackdrop)
		}
		for _, sn := range wantSeasons {
			if !gotSeasonPosters[sn] {
				t.Fatalf("missing season %02d poster in sidecar jobs: got=%v", sn, gotSeasonPosters)
			}
		}
	}

	// 1. Parent-first streaming walk without ReadDir: addStreamEntry populates
	//    completeDirSidecars when TV/Andor (2022) finishes, issuing ZERO Stat calls
	//    across all 3 Season partitions.
	t.Run("ParentFirstStreamZeroStats", func(t *testing.T) {
		var parentFirst []storage.FileEntry
		var seasonEntries []storage.FileEntry
		_ = mem.WalkStream(ctx, "", func(e storage.FileEntry) error {
			if cleanDir(e.RelPath) == "TV/Andor (2022)" {
				parentFirst = append(parentFirst, e)
			} else {
				seasonEntries = append(seasonEntries, e)
			}
			return nil
		})
		parentFirst = append(parentFirst, seasonEntries...)

		cb := &countingStreamBackend{Backend: mem, customEntries: parentFirst}
		repo := newMemoryRepo()
		q := newRecordingJobQueue()
		sc := NewScanner(repo, q, nil, ScannerConfig{Workers: 2, BatchSize: 4, PartitionSize: 3})

		st, err := sc.ScanLibrary(ctx, LibraryTarget{LibraryID: 1, Kind: LibraryKindTV, Backend: cb})
		if err != nil {
			t.Fatalf("parent-first stream scan: %v", err)
		}
		if st.Upserted != 12 || st.Partitions < 3 {
			t.Fatalf("unexpected stats: %+v", st)
		}
		if got := cb.statCalls.Load(); got != 0 {
			t.Fatalf("expected 0 Backend.Stat calls when parent dir already streamed, got %d", got)
		}
		assertSeriesAndSeasonJobs(t, q, []int{1, 2, 3})
	})

	// 2. Ascending lexical full streaming walk (Season 01..03 before tvshow.nfo):
	//    defers flushing season dirs until parent show closes, issuing 0 ReadDir
	//    and 0 Stat calls across all 3 seasons.
	t.Run("AscendingStreamZeroReadDirZeroStats", func(t *testing.T) {
		cb := &countingReadDirBackend{countingStreamBackend: &countingStreamBackend{Backend: mem}}
		repo := newMemoryRepo()
		q := newRecordingJobQueue()
		sc := NewScanner(repo, q, nil, ScannerConfig{Workers: 2, BatchSize: 4, PartitionSize: 3})

		st, err := sc.ScanLibrary(ctx, LibraryTarget{LibraryID: 1, Kind: LibraryKindTV, Backend: cb})
		if err != nil {
			t.Fatalf("ascending ReadDir stream scan: %v", err)
		}
		if st.Upserted != 12 || st.Partitions < 3 {
			t.Fatalf("unexpected stats: %+v", st)
		}
		if got := cb.statCalls.Load(); got != 0 {
			t.Fatalf("expected 0 Backend.Stat calls with deferred parent flush, got %d", got)
		}
		if got := cb.readDirCalls.Load(); got != 0 {
			t.Fatalf("expected 0 parent ReadDir calls on full ascending stream walk, got %d", got)
		}
		assertSeriesAndSeasonJobs(t, q, []int{1, 2, 3})
	})

	// 3. Prefix scan starting inside Season 02 with ReadDir: 1 parent ReadDir, 0 Stat calls.
	t.Run("SeasonPrefixScanSingleReadDirZeroStats", func(t *testing.T) {
		cb := &countingReadDirBackend{countingStreamBackend: &countingStreamBackend{Backend: mem}}
		repo := newMemoryRepo()
		q := newRecordingJobQueue()
		sc := NewScanner(repo, q, nil, ScannerConfig{Workers: 2, BatchSize: 4, PartitionSize: 3})

		st, err := sc.ScanLibrary(ctx, LibraryTarget{
			LibraryID: 1,
			Kind:      LibraryKindTV,
			Prefix:    "TV/Andor (2022)/Season 02",
			Backend:   cb,
		})
		if err != nil {
			t.Fatalf("season prefix scan: %v", err)
		}
		if st.Upserted != 4 {
			t.Fatalf("unexpected prefix stats: %+v", st)
		}
		if got := cb.statCalls.Load(); got != 0 {
			t.Fatalf("expected 0 Backend.Stat calls on season prefix scan with ReadDir, got %d", got)
		}
		if got := cb.readDirCalls.Load(); got != 1 {
			t.Fatalf("expected 1 parent ReadDir call on season prefix scan, got %d", got)
		}
		assertSeriesAndSeasonJobs(t, q, []int{2})
	})

	// 4. Warm rescan without ReadDir must NOT issue the 20 series/season artwork Stat calls
	//    (at most 1 tvshow.nfo Stat cached across all 3 seasons).
	t.Run("WarmRescanWithoutReadDirSkipsArtworkStats", func(t *testing.T) {
		cb := &countingStreamBackend{Backend: mem}
		repo := newMemoryRepo()
		q := newRecordingJobQueue()
		sc := NewScanner(repo, q, nil, ScannerConfig{Workers: 2, BatchSize: 4, PartitionSize: 3})
		target := LibraryTarget{LibraryID: 1, Kind: LibraryKindTV, Backend: cb}

		if _, err := sc.ScanLibrary(ctx, target); err != nil {
			t.Fatalf("cold seed scan: %v", err)
		}
		cb.statCalls.Store(0)
		stWarm, err := sc.ScanLibrary(ctx, target)
		if err != nil {
			t.Fatalf("warm scan: %v", err)
		}
		if stWarm.UnchangedSkipped != 12 || stWarm.JobsEnqueued != 0 {
			t.Fatalf("unexpected warm stats: %+v", stWarm)
		}
		if got := cb.statCalls.Load(); got > 1 {
			t.Fatalf("warm rescan issued %d Stat calls (want <= 1 tvshow.nfo probe, 0 artwork probes)", got)
		}
	})

	// 5. Ascending lexical stream where uppercase Show/Backdrop.jpg arrives BEFORE Season 01
	//    and Show/tvshow.nfo arrives AFTER Season 01 must NOT prematurely mark Show complete.
	t.Run("AscendingEarlyParentFileDoesNotDropTrailingSidecars", func(t *testing.T) {
		mem2 := storage.NewMemoryBackend()
		_ = mem2.Put("TV/Early (2024)/Backdrop.jpg", []byte("early-backdrop"), t0, "")
		_ = mem2.Put("TV/Early (2024)/tvshow.nfo", []byte("<tvshow><title>Early</title></tvshow>"), t0, "")
		_ = mem2.Put("TV/Early (2024)/poster.jpg", []byte("early-poster"), t0, "")
		_ = mem2.Put("TV/Early (2024)/season01-poster.jpg", []byte("early-s01"), t0, "")
		for ep := 1; ep <= 4; ep++ {
			rel := fmt.Sprintf("TV/Early (2024)/Season 01/Early - S01E%02d.mkv", ep)
			_ = mem2.Put(rel, []byte(fmt.Sprintf("early-e%02d", ep)), t0, "")
		}

		cb := &countingReadDirBackend{countingStreamBackend: &countingStreamBackend{Backend: mem2}}
		repo := newMemoryRepo()
		q := newRecordingJobQueue()
		sc := NewScanner(repo, q, nil, ScannerConfig{Workers: 2, BatchSize: 4, PartitionSize: 2})

		st, err := sc.ScanLibrary(ctx, LibraryTarget{LibraryID: 1, Kind: LibraryKindTV, Backend: cb})
		if err != nil {
			t.Fatalf("early parent file scan: %v", err)
		}
		if st.Upserted != 4 {
			t.Fatalf("unexpected stats: %+v", st)
		}
		var gotMeta, gotPoster, gotS01 bool
		for {
			j, err := q.ClaimNext(ctx, "w", []string{jobs.KindSidecarImport}, time.Minute)
			if err != nil || j == nil {
				break
			}
			var p MetadataImportPayload
			_ = json.Unmarshal(j.Payload, &p)
			if p.Kind == ItemKindSeries {
				gotMeta = slices.Equal(p.SidecarMetadata, []string{"TV/Early (2024)/tvshow.nfo"})
				gotPoster = slices.Equal(p.SidecarPosters, []string{"TV/Early (2024)/poster.jpg"})
			}
			if p.Kind == ItemKindSeason && p.SeasonNumber == 1 {
				gotS01 = slices.Equal(p.SidecarPosters, []string{"TV/Early (2024)/season01-poster.jpg"})
			}
			_ = q.Complete(ctx, j.ID, "w")
		}
		if !gotMeta || !gotPoster || !gotS01 {
			t.Fatalf("trailing parent sidecars lost after early Backdrop.jpg: meta=%v poster=%v s01=%v", gotMeta, gotPoster, gotS01)
		}
		if cb.readDirCalls.Load() != 0 || cb.statCalls.Load() != 0 {
			t.Fatalf("expected 0 ReadDir and 0 Stat calls on full ascending stream walk, got readDir=%d stat=%d", cb.readDirCalls.Load(), cb.statCalls.Load())
		}
	})
}

func TestSidecarCachesBoundedSIEVEWithoutCliffEviction(t *testing.T) {
	// treeScanState sidecar caches use kernel/cache.ShardedSIEVE so they stay
	// strictly bounded and keep hot series resident without cliff-wiping when
	// many leaf directories pass through.
	ctx := context.Background()
	mem := storage.NewMemoryBackend()
	t0 := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC).UnixNano()
	_ = mem.Put("TV/HotSeries/tvshow.nfo", []byte("<tvshow><title>Hot</title></tvshow>"), t0, "")
	_ = mem.Put("TV/HotSeries/poster.jpg", []byte("hot-poster"), t0, "")
	cb := &countingStreamBackend{Backend: mem}

	st := &treeScanState{
		scanner:               NewScanner(newMemoryRepo(), newRecordingJobQueue(), nil, ScannerConfig{}),
		target:                LibraryTarget{LibraryID: 1, Kind: LibraryKindTV, Backend: cb},
		parentSidecarCacheCap: 8,
	}

	st.recordCompleteDirSidecars("TV/HotSeries", []bufferedSidecar{
		{kind: sidecarKindMetadata, relPath: "TV/HotSeries/tvshow.nfo", size: 35, mtimeNS: t0},
		{kind: sidecarKindArtwork, relPath: "TV/HotSeries/poster.jpg", size: 10, mtimeNS: t0},
	})

	for i := 0; i < 40; i++ {
		// Simulate cold leaf movie folders filling the cache.
		st.recordCompleteDirSidecars(fmt.Sprintf("Movies/ColdMovie_%03d", i), nil)
		// Periodically access TV/HotSeries (like subsequent Season partitions do).
		if i%4 == 0 {
			seasonDir := fmt.Sprintf("TV/HotSeries/Season %02d", i/4+1)
			dirs := []*dirGroup{{
				dir: seasonDir,
				media: []storage.FileEntry{{
					RelPath: fmt.Sprintf("%s/Hot - S%02dE01.mkv", seasonDir, i/4+1),
					Size:    100,
					MtimeNS: t0,
				}},
				complete: true,
			}}
			idx, err := st.buildBatchSidecars(ctx, dirs, []bool{true}, 1)
			if err != nil {
				t.Fatalf("buildBatchSidecars step %d: %v", i, err)
			}
			meta, posters, _ := idx.matchSeriesSidecars(dirs[0].media[0].RelPath)
			if !slices.Equal(meta, []string{"TV/HotSeries/tvshow.nfo"}) || !slices.Equal(posters, []string{"TV/HotSeries/poster.jpg"}) {
				t.Fatalf("hot series evicted at step %d: meta=%v posters=%v", i, meta, posters)
			}
		}
		if st.completeDirSidecars.Len() > 8 {
			t.Fatalf("completeDirSidecars len=%d exceeded cap 8", st.completeDirSidecars.Len())
		}
	}
	if got := cb.statCalls.Load(); got != 0 {
		t.Fatalf("expected 0 Stat calls because TV/HotSeries stayed resident in LRU, got %d", got)
	}

	// Verify prefetch fallback caches (parentSharedCache, seriesSharedCache, seasonPosterCache)
	// also stay strictly bounded at cap without cliff-clearing.
	for i := 0; i < 20; i++ {
		dir := fmt.Sprintf("TV/ColdShow_%02d", i)
		if _, err := st.prefetchParentShared(ctx, dir); err != nil {
			t.Fatalf("prefetchParentShared: %v", err)
		}
		if _, err := st.prefetchSeriesShared(ctx, dir); err != nil {
			t.Fatalf("prefetchSeriesShared: %v", err)
		}
		if _, err := st.prefetchSeasonPosters(ctx, dir, 1); err != nil {
			t.Fatalf("prefetchSeasonPosters: %v", err)
		}
		// Keep HotSeries warm in all three caches.
		_, _ = st.prefetchParentShared(ctx, "TV/HotSeries")
		_, _ = st.prefetchSeriesShared(ctx, "TV/HotSeries")
		_, _ = st.prefetchSeasonPosters(ctx, "TV/HotSeries", 1)
	}
	if st.parentSharedCache.Len() != 8 || st.seriesSharedCache.Len() != 8 || st.seasonPosterCache.Len() != 8 {
		t.Fatalf("bounded cache sizes = (%d, %d, %d), want (8, 8, 8)",
			st.parentSharedCache.Len(), st.seriesSharedCache.Len(), st.seasonPosterCache.Len())
	}
	if _, ok := st.seriesSharedCache.Get("TV/HotSeries", 0); !ok {
		t.Fatal("TV/HotSeries was evicted from seriesSharedCache")
	}
}

type flatDirSpyRepo struct {
	*memoryRepo
	mu                 sync.Mutex
	maxLoadByPathsLen  int
	upsertAssetsByPath map[string]ScannedAsset
}

func (r *flatDirSpyRepo) LoadExistingAssetsByPaths(ctx context.Context, libraryID int64, relPaths []string) (map[string]ExistingAsset, error) {
	r.mu.Lock()
	if len(relPaths) > r.maxLoadByPathsLen {
		r.maxLoadByPathsLen = len(relPaths)
	}
	r.mu.Unlock()
	return r.memoryRepo.LoadExistingAssetsByPaths(ctx, libraryID, relPaths)
}

func (r *flatDirSpyRepo) UpsertBatch(ctx context.Context, libraryID int64, batch IngestBatch) ([]UpsertedRecord, error) {
	r.mu.Lock()
	if r.upsertAssetsByPath == nil {
		r.upsertAssetsByPath = make(map[string]ScannedAsset, len(batch.Assets))
	}
	for _, a := range batch.Assets {
		r.upsertAssetsByPath[a.RelPath] = a
	}
	r.mu.Unlock()
	return r.memoryRepo.UpsertBatch(ctx, libraryID, batch)
}

type singleFlatDirWalkerBackend struct {
	storage.Backend
	dir     string
	entries []storage.FileEntry
}

func (b *singleFlatDirWalkerBackend) WalkDirs(
	_ context.Context,
	_ string,
	_ storage.WalkOptions,
	fn func(dir string, entries []storage.FileEntry) error,
) error {
	return fn(b.dir, b.entries)
}

func TestScannerHugeFlatDirectoryBoundedMemoryAndSidecars(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 16, 11, 0, 0, 0, time.UTC).UnixNano()

	const (
		totalMedia    = 5000
		partitionSize = 1024
	)

	mem := storage.NewMemoryBackend()
	_ = mem.Put("FlatMovies/movie.nfo", []byte("<movie><title>Shared</title></movie>"), t0, "")
	for i := 1; i <= totalMedia; i++ {
		stem := fmt.Sprintf("FlatMovies/Film %04d (2022)", i)
		_ = mem.Put(stem+".mkv", []byte(fmt.Sprintf("flat-film-%04d", i)), t0, "")
		// Attach per-file sidecars around partition boundaries (and sampled across the dir)
		// to verify both pre-media (-poster.jpg, .en.srt) and post-media (.nfo, .srt) matching.
		if i%256 == 0 || i%256 == 1 || i == totalMedia {
			_ = mem.Put(stem+"-poster.jpg", []byte("poster"), t0, "")
			_ = mem.Put(stem+".en.srt", []byte("1\n00:00:01,000 --> 00:00:02,000\nHi\n"), t0, "")
			_ = mem.Put(stem+".nfo", []byte("<movie><title>Exact</title></movie>"), t0, "")
		}
	}

	verifyBoundarySidecars := func(t *testing.T, repo *flatDirSpyRepo, expectShared bool) {
		t.Helper()
		for _, idx := range []int{1, 1024, 1025, 2048, 2049, 3072, 3073, 4096, 4097, totalMedia} {
			rel := fmt.Sprintf("FlatMovies/Film %04d (2022).mkv", idx)
			a, ok := repo.upsertAssetsByPath[rel]
			if !ok {
				t.Fatalf("missing upserted asset %s", rel)
			}
			wantSub := fmt.Sprintf("FlatMovies/Film %04d (2022).en.srt", idx)
			wantNFO := fmt.Sprintf("FlatMovies/Film %04d (2022).nfo", idx)
			wantPoster := fmt.Sprintf("FlatMovies/Film %04d (2022)-poster.jpg", idx)
			if !slices.Contains(a.SidecarSubtitles, wantSub) {
				t.Fatalf("asset %s missing subtitle %s: got %v", rel, wantSub, a.SidecarSubtitles)
			}
			if !slices.Contains(a.SidecarMetadata, wantNFO) {
				t.Fatalf("asset %s missing metadata %s: got %v", rel, wantNFO, a.SidecarMetadata)
			}
			if expectShared && !slices.Contains(a.SidecarMetadata, "FlatMovies/movie.nfo") {
				t.Fatalf("asset %s missing dir-shared movie.nfo: got %v", rel, a.SidecarMetadata)
			}
			if !slices.Contains(a.SidecarPosters, wantPoster) {
				t.Fatalf("asset %s missing poster %s: got %v", rel, wantPoster, a.SidecarPosters)
			}
			if a.SidecarDigest == "" {
				t.Fatalf("asset %s has empty SidecarDigest", rel)
			}
		}
	}

	// 1. Streaming walk (addStreamEntry) over 5,000 files in one flat directory.
	t.Run("StreamingWalkBoundedPartitions", func(t *testing.T) {
		repo := &flatDirSpyRepo{memoryRepo: newMemoryRepo()}
		q := newRecordingJobQueue()
		sc := NewScanner(repo, q, nil, ScannerConfig{
			Workers:       4,
			BatchSize:     1024,
			PartitionSize: partitionSize,
		})
		target := LibraryTarget{LibraryID: 1, Kind: LibraryKindMovie, Backend: mem}

		stCold, err := sc.ScanLibrary(ctx, target)
		if err != nil {
			t.Fatalf("huge flat stream cold scan: %v", err)
		}
		if stCold.Upserted != totalMedia || stCold.Partitions != 5 {
			t.Fatalf("cold stats = %+v, want Upserted=%d Partitions=5", stCold, totalMedia)
		}
		for i, bs := range repo.batchSizes {
			if bs > partitionSize {
				t.Fatalf("batch[%d] size = %d exceeded PartitionSize %d", i, bs, partitionSize)
			}
		}
		// In ascending lexical order, "movie.nfo" ('m') arrives after "Film 5000" ('F'),
		// so exact per-file sidecars (-poster.jpg, .en.srt, .nfo) must all match across
		// every chunk boundary.
		verifyBoundarySidecars(t, repo, false)

		// Warm rescan verifies peak LoadExistingAssetsByPaths batch <= PartitionSize and
		// identical SidecarDigest (0 duplicate jobs).
		stWarm, err := sc.ScanLibrary(ctx, target)
		if err != nil {
			t.Fatalf("huge flat stream warm scan: %v", err)
		}
		if stWarm.UnchangedSkipped != totalMedia || stWarm.JobsEnqueued != 0 || stWarm.Partitions != 5 {
			t.Fatalf("warm stats = %+v, want UnchangedSkipped=%d JobsEnqueued=0 Partitions=5", stWarm, totalMedia)
		}
		if repo.maxLoadByPathsLen > partitionSize {
			t.Fatalf("peak LoadExistingAssetsByPaths batch = %d, want <= %d", repo.maxLoadByPathsLen, partitionSize)
		}
	})

	// 2. Directory-grouped walk (addDirEntries) delivering all 5,000 media + sidecars in one slice.
	t.Run("WalkDirsChunkedWithSharedSidecars", func(t *testing.T) {
		var allEntries []storage.FileEntry
		_ = mem.WalkStream(ctx, "", func(e storage.FileEntry) error {
			allEntries = append(allEntries, e)
			return nil
		})
		dirBackend := &singleFlatDirWalkerBackend{
			Backend: mem,
			dir:     "FlatMovies",
			entries: allEntries,
		}

		repo := &flatDirSpyRepo{memoryRepo: newMemoryRepo()}
		q := newRecordingJobQueue()
		sc := NewScanner(repo, q, nil, ScannerConfig{
			Workers:       4,
			BatchSize:     1024,
			PartitionSize: partitionSize,
		})
		target := LibraryTarget{LibraryID: 1, Kind: LibraryKindMovie, Backend: dirBackend}

		stCold, err := sc.ScanLibrary(ctx, target)
		if err != nil {
			t.Fatalf("huge flat WalkDirs cold scan: %v", err)
		}
		if stCold.Upserted != totalMedia || stCold.Partitions != 5 {
			t.Fatalf("WalkDirs cold stats = %+v, want Upserted=%d Partitions=5", stCold, totalMedia)
		}
		for i, bs := range repo.batchSizes {
			if bs > partitionSize {
				t.Fatalf("WalkDirs batch[%d] size = %d exceeded PartitionSize %d", i, bs, partitionSize)
			}
		}
		// addDirEntries knows all directory sidecars up front, so every chunk also sees movie.nfo.
		verifyBoundarySidecars(t, repo, true)

		stWarm, err := sc.ScanLibrary(ctx, target)
		if err != nil {
			t.Fatalf("huge flat WalkDirs warm scan: %v", err)
		}
		if stWarm.UnchangedSkipped != totalMedia || stWarm.JobsEnqueued != 0 || stWarm.Partitions != 5 {
			t.Fatalf("WalkDirs warm stats = %+v, want UnchangedSkipped=%d JobsEnqueued=0 Partitions=5", stWarm, totalMedia)
		}
		if repo.maxLoadByPathsLen > partitionSize {
			t.Fatalf("WalkDirs peak LoadExistingAssetsByPaths batch = %d, want <= %d", repo.maxLoadByPathsLen, partitionSize)
		}
	})
}

type bindingInspectRepo struct {
	*memoryRepo
	mu                 sync.Mutex
	batches            []IngestBatch
	loadByPathsCalls   int
	requiredLookupList [][]string
	beforeUpsert       func()
}

func (r *bindingInspectRepo) LoadExistingAssetsByPaths(ctx context.Context, libraryID int64, relPaths []string) (map[string]ExistingAsset, error) {
	r.mu.Lock()
	r.loadByPathsCalls++
	r.mu.Unlock()
	return r.memoryRepo.LoadExistingAssetsByPaths(ctx, libraryID, relPaths)
}

func (r *bindingInspectRepo) UpsertBatch(ctx context.Context, libraryID int64, batch IngestBatch) ([]UpsertedRecord, error) {
	r.mu.Lock()
	hook := r.beforeUpsert
	r.beforeUpsert = nil
	r.mu.Unlock()
	if hook != nil {
		hook()
	}
	queryPaths := selectBindingLookupPaths(batch.Assets, batch.LibraryWasEmpty)
	r.mu.Lock()
	r.batches = append(r.batches, batch)
	r.requiredLookupList = append(r.requiredLookupList, queryPaths)
	r.mu.Unlock()
	return r.memoryRepo.UpsertBatch(ctx, libraryID, batch)
}

func TestSelectBindingLookupPathsAndSingleQueryReuse(t *testing.T) {
	// 1. Direct unit tests on selectBindingLookupPaths.
	t.Run("UnitSelectionRules", func(t *testing.T) {
		newAsset := ScannedAsset{
			RelPath: "Movies/New (2024).mkv",
			Parsed:  ParsedMedia{Kind: ItemKindMovie, CanonicalKey: "movie:new:2024"},
		}
		normalExisting := ScannedAsset{
			RelPath: "Movies/Normal (2021).mkv",
			Parsed:  ParsedMedia{Kind: ItemKindMovie, CanonicalKey: "movie:normal:2021", VersionLabel: "4K"},
		}
		multiEpExisting := ScannedAsset{
			RelPath: "TV/Show/S01E01-E02.mkv",
			Parsed: ParsedMedia{
				Kind:             ItemKindEpisode,
				CanonicalKey:     "episode:show:s01e01",
				EpisodeNumber:    1,
				EndEpisodeNumber: 2,
			},
		}
		splitExisting := ScannedAsset{
			RelPath: "Movies/Split (2021) - 4K.mkv",
			Parsed:  ParsedMedia{Kind: ItemKindMovie, CanonicalKey: "movie:split:2021", VersionLabel: "4K"},
		}

		// Verified empty library: ZERO in-tx binding lookups.
		if qEmpty := selectBindingLookupPaths([]ScannedAsset{newAsset, normalExisting, multiEpExisting, splitExisting}, true); len(qEmpty) != 0 {
			t.Fatalf("empty library lookup paths = %v, want 0", qEmpty)
		}

		// Non-empty library: EVERY path (including multi-episode spans) must be
		// pre-locked FOR UPDATE in Stage 0 before Stage 1 touches catalog_items
		// to prevent 40P01 lock-order deadlocks, while multi-episode assets still
		// skip preserved-binding partitioning.
		qNonEmpty := selectBindingLookupPaths([]ScannedAsset{newAsset, normalExisting, multiEpExisting, splitExisting}, false)
		wantNonEmpty := []string{newAsset.RelPath, normalExisting.RelPath, multiEpExisting.RelPath, splitExisting.RelPath}
		if !slices.Equal(qNonEmpty, wantNonEmpty) {
			t.Fatalf("non-empty lookup paths = %v, want %v", qNonEmpty, wantNonEmpty)
		}
		if shouldPreserveExistingAssetBinding(multiEpExisting, existingAssetBinding{
			AssetID:          77,
			RelPath:          multiEpExisting.RelPath,
			VersionID:        88,
			ItemID:           99,
			ItemKind:         ItemKindEpisode,
			ItemCanonicalKey: "split:show:s01e01",
			ItemActive:       true,
		}, false) {
			t.Fatal("multi-episode asset must never be partitioned into preserved bindings")
		}
	})

	// 2. End-to-end Scanner flow verifying:
	//    - cold library skip (0 in-tx binding lookups when truly empty)
	//    - non-empty library always checks bindings in-tx (zero TOCTOU on concurrent SplitVersion)
	//    - status='missing' AND fingerprint='' row prevents false empty-library skip & preserves split binding.
	t.Run("EndToEndScannerBindingSafetyAndColdSkip", func(t *testing.T) {
		ctx := context.Background()
		t0 := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC).UnixNano()

		mem := storage.NewMemoryBackend()
		_ = mem.Put("Dune (2021)/Dune (2021) - 1080p.mkv", []byte("dune-1080p-v1"), t0, `"v1"`)
		_ = mem.Put("Dune (2021)/Dune (2021) - 4K.mkv", []byte("dune-4k-v1"), t0, `"v1"`)

		repo := &bindingInspectRepo{memoryRepo: newMemoryRepo()}
		sc := NewScanner(repo, nil, nil, ScannerConfig{Workers: 2, BatchSize: 16, PartitionSize: 16})
		target := LibraryTarget{LibraryID: 1, Kind: LibraryKindMovie, Backend: mem}

		// (a) Cold scan on truly empty library: LibraryWasEmpty=true -> 0 in-tx binding lookups.
		if st, err := sc.ScanLibrary(ctx, target); err != nil || st.Upserted != 2 {
			t.Fatalf("cold scan: stats=%+v err=%v", st, err)
		}
		if len(repo.batches) != 1 || !repo.batches[0].LibraryWasEmpty {
			t.Fatalf("expected 1 empty-library batch on cold scan, got %+v", repo.batches)
		}
		if len(repo.requiredLookupList[0]) != 0 {
			t.Fatalf("cold scan required in-tx binding lookups %v, want 0", repo.requiredLookupList[0])
		}

		// (b) Concurrent SplitVersion between pre-probe LoadExistingAssetsByPaths and
		//     in-transaction UpsertBatch MUST be preserved (zero TOCTOU race).
		_ = mem.Put("Dune (2021)/Dune (2021) - 4K.mkv", []byte("dune-4k-v2-concurrent"), t0+1000, `"v2"`)
		_ = mem.Put("Arrival (2016)/Arrival (2016).mkv", []byte("arrival-v1"), t0+1000, `"a1"`)
		repo.batches = nil
		repo.requiredLookupList = nil
		repo.loadByPathsCalls = 0
		var concurrentSplitItemID int64
		repo.beforeUpsert = func() {
			repo.memoryRepo.mu.Lock()
			a4k := repo.assetsByLibPath["1:Dune (2021)/Dune (2021) - 4K.mkv"]
			v4k := repo.versionsByID[a4k.VersionID]
			repo.memoryRepo.mu.Unlock()
			concurrentSplitItemID = repo.simulateSplitVersion(v4k.ItemID, v4k.ID, "Dune 4K Concurrent Split")
		}

		if st, err := sc.ScanLibrary(ctx, target); err != nil || st.Upserted != 2 || st.UnchangedSkipped != 1 {
			t.Fatalf("concurrent split scan: stats=%+v err=%v", st, err)
		}
		if repo.loadByPathsCalls != 1 {
			t.Fatalf("LoadExistingAssetsByPaths calls = %d, want 1", repo.loadByPathsCalls)
		}
		if len(repo.batches) != 1 || repo.batches[0].LibraryWasEmpty {
			t.Fatalf("non-empty library must pass LibraryWasEmpty=false, got %+v", repo.batches)
		}
		if len(repo.requiredLookupList[0]) != 2 {
			t.Fatalf("non-empty library must run in-tx binding lookup for all single-version paths, got %v", repo.requiredLookupList[0])
		}
		if gotItem := repo.versionsByID[repo.assetsByLibPath["1:Dune (2021)/Dune (2021) - 4K.mkv"].VersionID].ItemID; gotItem != concurrentSplitItemID {
			t.Fatalf("concurrent SplitVersion binding lost (TOCTOU): got item %d, want %d", gotItem, concurrentSplitItemID)
		}

		// (c) Library with ONLY a status='missing' AND fingerprint='' manually split row:
		//     HasAnyAssets MUST detect it so LibraryWasEmpty is false and the split binding
		//     is preserved when the file reappears on disk!
		memMissing := storage.NewMemoryBackend()
		_ = memMissing.Put("Solo (2024)/Solo (2024) - 4K.mkv", []byte("solo-v1"), t0, `"s1"`)
		repoMissing := &bindingInspectRepo{memoryRepo: newMemoryRepo()}
		scMissing := NewScanner(repoMissing, nil, nil, ScannerConfig{Workers: 2, BatchSize: 16, PartitionSize: 16})
		targetMissing := LibraryTarget{LibraryID: 2, Kind: LibraryKindMovie, Backend: memMissing}
		if _, err := scMissing.ScanLibrary(ctx, targetMissing); err != nil {
			t.Fatalf("solo initial scan: %v", err)
		}
		soloAsset := repoMissing.assetsByLibPath["2:Solo (2024)/Solo (2024) - 4K.mkv"]
		soloVer := repoMissing.versionsByID[soloAsset.VersionID]
		soloSplitItemID := repoMissing.simulateSplitVersion(soloVer.ItemID, soloVer.ID, "Solo 4K Split")
		// Simulate status='missing' AND fingerprint='' (invisible to LoadExistingAssetsPage!).
		soloAsset.Status = "missing"
		soloAsset.Fingerprint = ""

		// Sanity-check: LoadExistingAssetsPage sees 0 rows, while HasAnyAssets sees true!
		if page, err := repoMissing.LoadExistingAssetsPage(ctx, 2, "", "", 1); err != nil || len(page.Assets) != 0 {
			t.Fatalf("expected LoadExistingAssetsPage to skip missing+empty-fingerprint row, got (%+v, %v)", page, err)
		}
		if hasAny, err := repoMissing.HasAnyAssets(ctx, 2); err != nil || !hasAny {
			t.Fatalf("expected HasAnyAssets=true for missing+empty-fingerprint row, got (%v, %v)", hasAny, err)
		}

		_ = memMissing.Put("Solo (2024)/Solo (2024) - 4K.mkv", []byte("solo-v2-reappeared"), t0+3000, `"s2"`)
		repoMissing.batches = nil
		repoMissing.requiredLookupList = nil
		if st, err := scMissing.ScanLibrary(ctx, targetMissing); err != nil || st.Upserted != 1 {
			t.Fatalf("solo reappear scan: stats=%+v err=%v", st, err)
		}
		if len(repoMissing.batches) != 1 || repoMissing.batches[0].LibraryWasEmpty {
			t.Fatalf("missing+empty-fingerprint library must NOT set LibraryWasEmpty=true")
		}
		if gotItem := repoMissing.versionsByID[repoMissing.assetsByLibPath["2:Solo (2024)/Solo (2024) - 4K.mkv"].VersionID].ItemID; gotItem != soloSplitItemID {
			t.Fatalf("missing+empty-fingerprint split binding destroyed: got %d, want %d", gotItem, soloSplitItemID)
		}
	})
}

type statCountingDirReaderBackend struct {
	storage.Backend
	statCalls atomic.Int64
	readDirs  atomic.Int64
}

func (b *statCountingDirReaderBackend) Stat(ctx context.Context, relPath string) (storage.FileEntry, error) {
	b.statCalls.Add(1)
	return b.Backend.Stat(ctx, relPath)
}

func (b *statCountingDirReaderBackend) ReadDir(ctx context.Context, relDir string) ([]storage.FileEntry, error) {
	b.readDirs.Add(1)
	return b.Backend.(storage.DirReader).ReadDir(ctx, relDir)
}

func TestTryListParentDirUsesRealPOSIXAndMemoryReadDir(t *testing.T) {
	ctx := context.Background()

	t.Run("POSIXBackend", func(t *testing.T) {
		root := t.TempDir()
		if err := os.MkdirAll(filepath.Join(root, "Andor (2022)", "Season 01"), 0o755); err != nil {
			t.Fatal(err)
		}
		for rel, body := range map[string]string{
			"Andor (2022)/tvshow.nfo":                    "<tvshow/>",
			"Andor (2022)/poster.jpg":                    "jpg",
			"Andor (2022)/season01-poster.jpg":           "s01",
			"Andor (2022)/Season 01/Andor - S01E01.mkv":  "ep1",
		} {
			if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(rel)), []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		pb, err := storage.NewPOSIXBackend(root)
		if err != nil {
			t.Fatal(err)
		}
		defer pb.Close()

		wrapped := &statCountingDirReaderBackend{Backend: pb}
		st := &treeScanState{
			scanner: NewScanner(newMemoryRepo(), nil, nil, ScannerConfig{}),
			target:  LibraryTarget{LibraryID: 1, Kind: LibraryKindTV, Backend: wrapped},
		}
		sidecars, listed, err := st.tryListParentDir(ctx, "Andor (2022)")
		if err != nil || !listed {
			t.Fatalf("tryListParentDir(POSIX) = (listed=%v, err=%v), want listed=true", listed, err)
		}
		if wrapped.readDirs.Load() != 1 || wrapped.statCalls.Load() != 0 {
			t.Fatalf("expected 1 ReadDir and 0 Stat calls, got readDirs=%d stats=%d", wrapped.readDirs.Load(), wrapped.statCalls.Load())
		}
		if len(sidecars) != 3 {
			t.Fatalf("expected 3 parent-inheritable sidecars, got %+v", sidecars)
		}
	})

	t.Run("MemoryBackend", func(t *testing.T) {
		mem := storage.NewMemoryBackend()
		_ = mem.Put("Severance (2022)/tvshow.nfo", []byte("<tvshow/>"), 100, "")
		_ = mem.Put("Severance (2022)/fanart.jpg", []byte("art"), 100, "")
		_ = mem.Put("Severance (2022)/Season 01/S01E01.mkv", []byte("ep1"), 100, "")

		wrapped := &statCountingDirReaderBackend{Backend: mem}
		st := &treeScanState{
			scanner: NewScanner(newMemoryRepo(), nil, nil, ScannerConfig{}),
			target:  LibraryTarget{LibraryID: 1, Kind: LibraryKindTV, Backend: wrapped},
		}
		sidecars, listed, err := st.tryListParentDir(ctx, "Severance (2022)")
		if err != nil || !listed {
			t.Fatalf("tryListParentDir(Memory) = (listed=%v, err=%v), want listed=true", listed, err)
		}
		if wrapped.readDirs.Load() != 1 || wrapped.statCalls.Load() != 0 {
			t.Fatalf("expected 1 ReadDir and 0 Stat calls, got readDirs=%d stats=%d", wrapped.readDirs.Load(), wrapped.statCalls.Load())
		}
		if len(sidecars) != 2 {
			t.Fatalf("expected 2 parent-inheritable sidecars, got %+v", sidecars)
		}
	})
}

func TestAddStreamEntryMidDirFlushKeepsSiblingMediaAndSidecars(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC).UnixNano()

	mem := storage.NewMemoryBackend()
	// PartitionSize = 2: Alpha.mkv (#1), Film.mkv (#2 hits partSize), followed by
	// same-stem Film.mp4, Film.nfo, Film.srt, then Gamma.mkv (#3 starts next batch).
	// Film.mkv, Film.mp4, Film.nfo, and Film.srt MUST stay in the same batch!
	_ = mem.Put("Flat/Alpha (2020).mkv", []byte("alpha"), t0, "")
	_ = mem.Put("Flat/Film (2021).mkv", []byte("film-mkv"), t0, "")
	_ = mem.Put("Flat/Film (2021).mp4", []byte("film-mp4"), t0, "")
	_ = mem.Put("Flat/Film (2021).nfo", []byte("<movie/>"), t0, "")
	_ = mem.Put("Flat/Film (2021).en.srt", []byte("1\n00:00:01,000 --> 00:00:02,000\nhi\n"), t0, "")
	_ = mem.Put("Flat/Gamma (2022).mkv", []byte("gamma"), t0, "")

	repo := &bindingInspectRepo{memoryRepo: newMemoryRepo()}
	sc := NewScanner(repo, nil, nil, ScannerConfig{Workers: 1, BatchSize: 16, PartitionSize: 2})
	if st, err := sc.ScanLibrary(ctx, LibraryTarget{LibraryID: 1, Kind: LibraryKindMovie, Backend: mem}); err != nil || st.Upserted != 4 {
		t.Fatalf("ScanLibrary: stats=%+v err=%v", st, err)
	}

	var mkvAsset, mp4Asset *ScannedAsset
	for bi := range repo.batches {
		for ai := range repo.batches[bi].Assets {
			a := &repo.batches[bi].Assets[ai]
			switch a.RelPath {
			case "Flat/Film (2021).mkv":
				mkvAsset = a
			case "Flat/Film (2021).mp4":
				mp4Asset = a
			}
		}
	}
	if mkvAsset == nil || mp4Asset == nil {
		t.Fatalf("missing Film assets in batches: %+v", repo.batches)
	}
	if len(mkvAsset.SidecarMetadata) != 1 || len(mkvAsset.SidecarSubtitles) != 1 {
		t.Fatalf("Film.mkv lost sidecars across mid-dir flush: meta=%v subs=%v", mkvAsset.SidecarMetadata, mkvAsset.SidecarSubtitles)
	}
	if len(mp4Asset.SidecarMetadata) != 1 || len(mp4Asset.SidecarSubtitles) != 1 {
		t.Fatalf("Film.mp4 lost sidecars across mid-dir flush: meta=%v subs=%v", mp4Asset.SidecarMetadata, mp4Asset.SidecarSubtitles)
	}
}

func TestPreindexedDirSidecarsPerChunk(t *testing.T) {
	sidecars := []bufferedSidecar{
		{kind: sidecarKindMetadata, relPath: "Flat/movie.nfo"},
		{kind: sidecarKindArtwork, relPath: "Flat/poster.jpg"},
		{kind: sidecarKindMetadata, relPath: "Flat/Film.2021.1080p.nfo"},
		{kind: sidecarKindArtwork, relPath: "Flat/Film.2021.1080p-poster.jpg"},
		{kind: sidecarKindSubtitle, relPath: "Flat/Film.2021.1080p.srt"},
		{kind: sidecarKindSubtitle, relPath: "Flat/Film.2021.1080p.en.forced.srt"},
		{kind: sidecarKindMetadata, relPath: "Flat/Other.2022.nfo"},
		{kind: sidecarKindSubtitle, relPath: "Flat/Other.2022.en.srt"},
	}
	idx := newDirSidecarIndex(sidecars)

	chunk1 := idx.collectBufferedForDirChunk("Flat", []storage.FileEntry{{RelPath: "Flat/Film.2021.1080p.mkv"}})
	got1 := make([]string, 0, len(chunk1))
	for _, sc := range chunk1 {
		got1 = append(got1, sc.relPath)
	}
	slices.Sort(got1)
	want1 := []string{
		"Flat/Film.2021.1080p-poster.jpg",
		"Flat/Film.2021.1080p.en.forced.srt",
		"Flat/Film.2021.1080p.nfo",
		"Flat/Film.2021.1080p.srt",
		"Flat/movie.nfo",
		"Flat/poster.jpg",
	}
	if !slices.Equal(got1, want1) {
		t.Fatalf("chunk1 sidecars = %v, want %v", got1, want1)
	}

	chunk2 := idx.collectBufferedForDirChunk("Flat", []storage.FileEntry{{RelPath: "Flat/Other.2022.mkv"}})
	got2 := make([]string, 0, len(chunk2))
	for _, sc := range chunk2 {
		got2 = append(got2, sc.relPath)
	}
	slices.Sort(got2)
	want2 := []string{
		"Flat/Other.2022.en.srt",
		"Flat/Other.2022.nfo",
		"Flat/movie.nfo",
		"Flat/poster.jpg",
	}
	if !slices.Equal(got2, want2) {
		t.Fatalf("chunk2 sidecars = %v, want %v", got2, want2)
	}
}

type dirFilterSpyBackend struct {
	*storage.MemoryBackend
	gotFilter   func(string) bool
	prunedDirs  []string
	visitedDirs []string
}

func (b *dirFilterSpyBackend) WalkDirs(ctx context.Context, prefix string, opts storage.WalkOptions, fn func(dir string, entries []storage.FileEntry) error) error {
	b.gotFilter = opts.DirFilter
	byDir := make(map[string][]storage.FileEntry)
	var dirs []string
	if err := b.MemoryBackend.WalkStream(ctx, prefix, func(e storage.FileEntry) error {
		rel := normalizeRelPath(e.RelPath)
		for _, seg := range strings.Split(cleanDir(rel), "/") {
			if seg != "" && seg != "." && opts.DirFilter != nil && !opts.DirFilter(seg) {
				b.prunedDirs = append(b.prunedDirs, seg)
				return nil
			}
		}
		dir := cleanDir(rel)
		if dir == "." {
			dir = ""
		}
		if _, ok := byDir[dir]; !ok {
			dirs = append(dirs, dir)
		}
		if opts.NameFilter == nil || opts.NameFilter(cleanBase(rel)) {
			byDir[dir] = append(byDir[dir], e)
		}
		return nil
	}); err != nil {
		return err
	}
	for _, d := range dirs {
		b.visitedDirs = append(b.visitedDirs, d)
		if err := fn(d, byDir[d]); err != nil {
			return err
		}
	}
	return nil
}

type filteredStreamDirSpyBackend struct {
	*storage.MemoryBackend
	gotDirFilter  func(string) bool
	gotNameFilter func(string) bool
	stattedNames  []string
	prunedDirs    []string
}

func (b *filteredStreamDirSpyBackend) OpenSeekable(context.Context, string) (storage.ReadSeekCloser, int64, error) {
	return nil, 0, errors.New("unused")
}

func (b *filteredStreamDirSpyBackend) WalkStreamFiltered(ctx context.Context, prefix string, opts storage.WalkOptions, fn func(storage.FileEntry) error) error {
	b.gotDirFilter = opts.DirFilter
	b.gotNameFilter = opts.NameFilter
	return b.MemoryBackend.WalkStream(ctx, prefix, func(e storage.FileEntry) error {
		rel := normalizeRelPath(e.RelPath)
		dir := cleanDir(rel)
		if dir != "." && opts.DirFilter != nil {
			for _, seg := range strings.Split(dir, "/") {
				if !opts.DirFilter(seg) {
					b.prunedDirs = append(b.prunedDirs, seg)
					return nil
				}
			}
		}
		base := cleanBase(rel)
		if opts.NameFilter != nil && !opts.NameFilter(base) {
			return nil
		}
		b.stattedNames = append(b.stattedNames, rel)
		return fn(e)
	})
}

func TestIsRelevantScanDirNameAndPreDescentPruning(t *testing.T) {
	pruned := []string{
		"backdrops", "BACKDROPS", "extrafanart", "extrathumbs", "theme-music",
		"trailers", "@eaDir", "#recycle", "@recycle",
		"BDMV", "bdmv", "VIDEO_TS", "AUDIO_TS", "CERTIFICATE",
	}
	for _, name := range pruned {
		if isRelevantScanDirName(name) {
			t.Fatalf("isRelevantScanDirName(%q) = true, want false", name)
		}
	}
	kept := []string{"Movies", "Season 01", "Dune (2024)", storage.StagePreviewDir}
	for _, name := range kept {
		if !isRelevantScanDirName(name) {
			t.Fatalf("isRelevantScanDirName(%q) = false, want true", name)
		}
	}

	ctx := context.Background()
	mem := storage.NewMemoryBackend()
	t0 := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC).UnixNano()
	_ = mem.Put("Movies/Dune (2024)/Dune (2024).mkv", []byte("dune-bytes"), t0, "")
	_ = mem.Put("Movies/Dune (2024)/backdrops/bg.mp4", []byte("bg"), t0, "")
	_ = mem.Put("Movies/Dune (2024)/@eaDir/thumb.mkv", []byte("thumb"), t0, "")
	_ = mem.Put("Movies/Bluray/BDMV/STREAM/00001.m2ts", []byte("raw"), t0, "")
	_ = mem.Put(storage.StagePreviewDir+"/42/theme.mp4", []byte("preview"), t0, "")

	// WalkDirs propagates DirFilter, prunes ignored/disc dirs, and still discovers .goby-previews.
	spyDirs := &dirFilterSpyBackend{MemoryBackend: mem}
	sc := NewScanner(newMemoryRepo(), nil, nil, ScannerConfig{Workers: 2, BatchSize: 8})
	st, err := sc.ScanLibrary(ctx, LibraryTarget{LibraryID: 1, Kind: LibraryKindMovie, Backend: spyDirs})
	if err != nil {
		t.Fatalf("WalkDirs scan: %v", err)
	}
	if spyDirs.gotFilter == nil {
		t.Fatal("WalkDirs did not receive DirFilter")
	}
	if st.Upserted != 1 || len(st.StagePreviews) != 1 || st.StagePreviews[0].ItemID != 42 {
		t.Fatalf("unexpected WalkDirs stats: %+v", st)
	}
	if len(spyDirs.prunedDirs) < 3 {
		t.Fatalf("expected >= 3 pruned dirs, got %v", spyDirs.prunedDirs)
	}

	// WalkStreamFiltered also propagates DirFilter.
	spyStream := &filteredStreamDirSpyBackend{MemoryBackend: mem}
	sc2 := NewScanner(newMemoryRepo(), nil, nil, ScannerConfig{Workers: 2, BatchSize: 8})
	st2, err := sc2.ScanLibrary(ctx, LibraryTarget{LibraryID: 2, Kind: LibraryKindMovie, Backend: spyStream})
	if err != nil {
		t.Fatalf("WalkStreamFiltered scan: %v", err)
	}
	if spyStream.gotDirFilter == nil || st2.Upserted != 1 || len(st2.StagePreviews) != 1 || len(spyStream.prunedDirs) < 3 {
		t.Fatalf("unexpected WalkStreamFiltered result: stats=%+v pruned=%v", st2, spyStream.prunedDirs)
	}
}

func TestScannerZeroRedundantParentReadDirAcrossStreamAndLibraryKinds(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC).UnixNano()

	// 1. Movie library never calls parent ReadDir or Stat even across nested folders.
	t.Run("MovieLibraryZeroParentReadDir", func(t *testing.T) {
		mem := storage.NewMemoryBackend()
		for i := 1; i <= 10; i++ {
			dir := fmt.Sprintf("Movies/Group%02d/Film %02d (2024)", i%3, i)
			_ = mem.Put(fmt.Sprintf("%s/Film %02d (2024).mkv", dir, i), []byte(fmt.Sprintf("movie-%02d", i)), t0, "")
		}
		cb := &countingReadDirBackend{countingStreamBackend: &countingStreamBackend{Backend: mem}}
		sc := NewScanner(newMemoryRepo(), newRecordingJobQueue(), nil, ScannerConfig{Workers: 2, BatchSize: 4, PartitionSize: 3})
		st, err := sc.ScanLibrary(ctx, LibraryTarget{LibraryID: 1, Kind: LibraryKindMovie, Backend: cb})
		if err != nil || st.Upserted != 10 {
			t.Fatalf("movie scan: stats=%+v err=%v", st, err)
		}
		if cb.readDirCalls.Load() != 0 || cb.statCalls.Load() != 0 {
			t.Fatalf("movie scan issued readDir=%d stat=%d, want (0, 0)", cb.readDirCalls.Load(), cb.statCalls.Load())
		}
	})

	// 2. TV full ascending stream walk with both sidecarless and sidecar-bearing shows
	//    issues ZERO ReadDir and ZERO Stat calls.
	t.Run("TVFullStreamSidecarlessAndWithSidecarsZeroReadDir", func(t *testing.T) {
		mem := storage.NewMemoryBackend()
		// Sidecarless show A
		for ep := 1; ep <= 5; ep++ {
			_ = mem.Put(fmt.Sprintf("TV/Alpha (2023)/Season 01/Alpha - S01E%02d.mkv", ep), []byte(fmt.Sprintf("alpha-e%02d", ep)), t0, "")
		}
		// Show B with sidecars arriving after Season 02
		for sn := 1; sn <= 2; sn++ {
			for ep := 1; ep <= 4; ep++ {
				_ = mem.Put(fmt.Sprintf("TV/Beta (2024)/Season %02d/Beta - S%02dE%02d.mkv", sn, sn, ep), []byte(fmt.Sprintf("beta-s%02de%02d", sn, ep)), t0, "")
			}
		}
		_ = mem.Put("TV/Beta (2024)/tvshow.nfo", []byte("<tvshow><title>Beta</title></tvshow>"), t0, "")
		_ = mem.Put("TV/Beta (2024)/poster.jpg", []byte("beta-poster"), t0, "")
		// Sidecarless show C (at EOF)
		for ep := 1; ep <= 3; ep++ {
			_ = mem.Put(fmt.Sprintf("TV/Gamma (2025)/Season 01/Gamma - S01E%02d.mkv", ep), []byte(fmt.Sprintf("gamma-e%02d", ep)), t0, "")
		}

		cb := &countingReadDirBackend{countingStreamBackend: &countingStreamBackend{Backend: mem}}
		q := newRecordingJobQueue()
		sc := NewScanner(newMemoryRepo(), q, nil, ScannerConfig{Workers: 2, BatchSize: 4, PartitionSize: 3})
		st, err := sc.ScanLibrary(ctx, LibraryTarget{LibraryID: 1, Kind: LibraryKindTV, Backend: cb})
		if err != nil || st.Upserted != 16 {
			t.Fatalf("tv full stream scan: stats=%+v err=%v", st, err)
		}
		if cb.readDirCalls.Load() != 0 || cb.statCalls.Load() != 0 {
			t.Fatalf("full ascending TV stream issued readDir=%d stat=%d, want (0, 0)", cb.readDirCalls.Load(), cb.statCalls.Load())
		}
		// Verify Beta's series sidecars were attached properly.
		var sawBetaSeries bool
		for {
			j, err := q.ClaimNext(ctx, "w", []string{jobs.KindSidecarImport}, time.Minute)
			if err != nil || j == nil {
				break
			}
			var p MetadataImportPayload
			_ = json.Unmarshal(j.Payload, &p)
			if p.Kind == ItemKindSeries && slices.Equal(p.SidecarMetadata, []string{"TV/Beta (2024)/tvshow.nfo"}) {
				sawBetaSeries = true
			}
			_ = q.Complete(ctx, j.ID, "w")
		}
		if !sawBetaSeries {
			t.Fatal("expected Beta series sidecar job with tvshow.nfo")
		}
	})

	// 3. Deferred parent cap bounds memory on huge shows and falls back cleanly to 1 ReadDir.
	t.Run("DeferredParentCapFallsBackToSingleReadDir", func(t *testing.T) {
		mem := storage.NewMemoryBackend()
		for ep := 1; ep <= 10; ep++ {
			_ = mem.Put(fmt.Sprintf("TV/Mega (2024)/Season 01/Mega - S01E%02d.mkv", ep), []byte(fmt.Sprintf("mega-%02d", ep)), t0, "")
		}
		_ = mem.Put("TV/Mega (2024)/tvshow.nfo", []byte("<tvshow><title>Mega</title></tvshow>"), t0, "")

		cb := &countingReadDirBackend{countingStreamBackend: &countingStreamBackend{Backend: mem}}
		repo := newMemoryRepo()
		q := newRecordingJobQueue()
		sc := NewScanner(repo, q, nil, ScannerConfig{Workers: 2, BatchSize: 4, PartitionSize: 3})

		var touched touchedItemSet
		var seen seenIDSet
		stats := &ScanStats{LibraryID: 1}
		st := &treeScanState{
			scanner:                sc,
			target:                 LibraryTarget{LibraryID: 1, Kind: LibraryKindTV, Backend: cb},
			libraryWasEmpty:        true,
			libraryTrulyEmpty:      true,
			stats:                  stats,
			touchedItemIDs:         &touched,
			seenIDs:                &seen,
			relocatedOld:           make(map[string]struct{}),
			enqueuedParents:        make(map[string]struct{}),
			isStreamWalk:           true,
			streamAscending:        true,
			maxDeferredParentMedia: 4,
		}
		if err := mem.WalkStream(ctx, "", func(e storage.FileEntry) error {
			return st.addStreamEntry(ctx, e)
		}); err != nil {
			t.Fatalf("walk mega: %v", err)
		}
		if err := st.finishStreamDirs(ctx); err != nil {
			t.Fatalf("finishStreamDirs: %v", err)
		}
		if err := st.flushPending(ctx); err != nil {
			t.Fatalf("flushPending: %v", err)
		}
		if stats.Upserted != 10 {
			t.Fatalf("Upserted = %d, want 10", stats.Upserted)
		}
		if cb.readDirCalls.Load() != 1 || cb.statCalls.Load() != 0 {
			t.Fatalf("mega cap overflow expected 1 ReadDir and 0 Stats, got readDir=%d stat=%d", cb.readDirCalls.Load(), cb.statCalls.Load())
		}
	})
}

func TestScannerSamePathMtimeDriftAndReturnFromMissingPreservesProbeFacts(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC).UnixNano()
	t1 := t0 + int64(10*time.Minute)
	t2 := t1 + int64(10*time.Minute)
	t3 := t2 + int64(10*time.Minute)

	mem := storage.NewMemoryBackend()
	payload := buildSyntheticMP4(90_000, 0, false)
	modifiedSameSize := append([]byte(nil), payload...)
	modifiedSameSize[0] ^= 0xff

	_ = mem.Put("Movies/Blade Runner (1982).mp4", payload, t0, "e1")

	repo := newMemoryRepo()
	prober := &spyProber{
		facts: probe.AssetFacts{
			Container:   "mp4",
			DurationMS:  7_020_000,
			ProbeSource: probe.SourceRust,
			Streams: []probe.StreamFacts{
				{Index: 0, Kind: probe.KindVideo, Codec: "hevc", Width: 3840, Height: 2160},
			},
		},
	}
	var deltaMu sync.Mutex
	var deltas []CatalogDeltaEvent
	sc := NewScanner(repo, newRecordingJobQueue(), prober, ScannerConfig{
		Workers:   2,
		BatchSize: 8,
		SyncProbe: true,
		OnCatalogDelta: func(_ context.Context, ev CatalogDeltaEvent) {
			deltaMu.Lock()
			deltas = append(deltas, ev)
			deltaMu.Unlock()
		},
	})
	target := LibraryTarget{LibraryID: 1, Kind: LibraryKindMovie, Backend: mem}

	// 1. Cold scan probes once -> probe_source=rust, media_revision=1.
	stCold, err := sc.ScanLibrary(ctx, target)
	if err != nil || stCold.Probed != 1 || stCold.Upserted != 1 {
		t.Fatalf("cold scan: stats=%+v err=%v", stCold, err)
	}
	orig := repo.assetsByLibPath["1:Movies/Blade Runner (1982).mp4"]
	if orig == nil || orig.ProbeSource != probe.SourceRust || orig.MediaRevision != 1 || orig.DurationMS != 7_020_000 {
		t.Fatalf("unexpected cold asset: %+v", orig)
	}
	origID := orig.ID
	deltas = nil

	// 2. Large mtime + ETag drift with identical content -> TouchAssets preserves probe facts and rev=1!
	_ = mem.Put("Movies/Blade Runner (1982).mp4", payload, t1, "e2")
	stDrift, err := sc.ScanLibrary(ctx, target)
	if err != nil {
		t.Fatalf("mtime drift scan: %v", err)
	}
	if stDrift.UnchangedSkipped != 1 || stDrift.Upserted != 0 || stDrift.Probed != 0 || stDrift.PendingProbe != 0 || stDrift.MarkedMissing != 0 {
		t.Fatalf("mtime drift should preserve probe facts without upsert: %+v", stDrift)
	}
	if prober.calls.Load() != 1 {
		t.Fatalf("prober calls = %d, want 1 (no re-probe on mtime drift)", prober.calls.Load())
	}
	afterDrift := repo.assetsByLibPath["1:Movies/Blade Runner (1982).mp4"]
	if afterDrift.ID != origID || afterDrift.MediaRevision != 1 || afterDrift.ProbeSource != probe.SourceRust ||
		afterDrift.MtimeNS != t1 || afterDrift.ETag != "e2" || afterDrift.DurationMS != 7_020_000 {
		t.Fatalf("asset after mtime drift: %+v", afterDrift)
	}
	if len(deltas) != 0 {
		t.Fatalf("active mtime drift should emit 0 catalog deltas, got %+v", deltas)
	}

	// 3. Delete -> scan marks missing -> put exact same bytes back at exact same path -> restored in-place!
	_ = mem.Delete("Movies/Blade Runner (1982).mp4")
	if stMiss, err := sc.ScanLibrary(ctx, target); err != nil || stMiss.MarkedMissing != 1 {
		t.Fatalf("missing scan: stats=%+v err=%v", stMiss, err)
	}
	deltas = nil
	_ = mem.Put("Movies/Blade Runner (1982).mp4", payload, t2, "e3")
	stReturn, err := sc.ScanLibrary(ctx, target)
	if err != nil {
		t.Fatalf("return from missing scan: %v", err)
	}
	if stReturn.Relocated != 1 || stReturn.Upserted != 0 || stReturn.Probed != 0 || stReturn.MarkedMissing != 0 {
		t.Fatalf("return from missing stats = %+v, want Relocated=1 Upserted=0 Probed=0", stReturn)
	}
	if prober.calls.Load() != 1 {
		t.Fatalf("prober calls = %d, want 1 (no re-probe on returning identical file)", prober.calls.Load())
	}
	afterReturn := repo.assetsByLibPath["1:Movies/Blade Runner (1982).mp4"]
	if afterReturn.ID != origID || afterReturn.Status != "active" || afterReturn.MediaRevision != 1 ||
		afterReturn.ProbeSource != probe.SourceRust || afterReturn.MtimeNS != t2 || afterReturn.ETag != "e3" {
		t.Fatalf("asset after return from missing: %+v", afterReturn)
	}
	if len(deltas) != 1 || deltas[0].Relocated != 1 || len(deltas[0].ItemIDs) != 1 {
		t.Fatalf("expected targeted CatalogDelta on missing->active restore, got %+v", deltas)
	}

	// 4. Genuine byte change with SAME file size -> fingerprint differs -> MUST re-probe & bump rev=2!
	_ = mem.Put("Movies/Blade Runner (1982).mp4", modifiedSameSize, t3, "e4")
	stRealChange, err := sc.ScanLibrary(ctx, target)
	if err != nil || stRealChange.Upserted != 1 || stRealChange.Probed != 1 {
		t.Fatalf("same-size content change should re-probe and upsert: stats=%+v err=%v", stRealChange, err)
	}
	if prober.calls.Load() != 2 {
		t.Fatalf("prober calls = %d, want 2 after real content change", prober.calls.Load())
	}
	if got := repo.assetsByLibPath["1:Movies/Blade Runner (1982).mp4"].MediaRevision; got != 2 {
		t.Fatalf("MediaRevision = %d, want 2 after real content change", got)
	}
}

func TestSidecarDigestRelocationStabilityWinningSlotStampsRemuxAndContainerTracking(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC).UnixNano()
	t1 := t0 + int64(time.Minute)
	t2 := t1 + int64(time.Minute)

	// 1. Dir-relative sidecar digest: moving Movies/Dune/ -> Movies/Sci-Fi/Dune/ produces 0 sidecar jobs.
	t.Run("DirRelativeDigestStableAcrossFolderMove", func(t *testing.T) {
		mem := storage.NewMemoryBackend()
		movieBytes := []byte("dune-relocation-stable-bytes")
		nfoBytes := []byte("<movie><title>Dune</title></movie>")
		srtBytes := []byte("1\n00:00:01,000 --> 00:00:02,000\nHi\n")
		_ = mem.Put("Movies/Dune (2024)/Dune (2024).mkv", movieBytes, t0, "")
		_ = mem.Put("Movies/Dune (2024)/Dune (2024).nfo", nfoBytes, t0, "")
		_ = mem.Put("Movies/Dune (2024)/Dune (2024).en.srt", srtBytes, t0, "")

		repo := newMemoryRepo()
		q := newRecordingJobQueue()
		sc := NewScanner(repo, q, nil, ScannerConfig{Workers: 2, BatchSize: 8})
		target := LibraryTarget{LibraryID: 1, Kind: LibraryKindMovie, Backend: mem}

		st1, err := sc.ScanLibrary(ctx, target)
		if err != nil || st1.Upserted != 1 {
			t.Fatalf("cold scan: stats=%+v err=%v", st1, err)
		}
		origAsset := repo.assetsByLibPath["1:Movies/Dune (2024)/Dune (2024).mkv"]
		origDigest := origAsset.SidecarDigest
		// Verify SidecarStamps populated in local_ingest_hints.
		if got := origAsset.LocalIngestHints.SidecarStamps["Movies/Dune (2024)/Dune (2024).en.srt"]; got != (SidecarFileStamp{Size: int64(len(srtBytes)), MtimeNS: t0}) {
			t.Fatalf("missing subtitle stamp in local_ingest_hints: %+v", origAsset.LocalIngestHints.SidecarStamps)
		}
		if len(origAsset.LocalIngestHints.SidecarItems) != 1 ||
			origAsset.LocalIngestHints.SidecarItems[0].SidecarStamps["Movies/Dune (2024)/Dune (2024).nfo"] != (SidecarFileStamp{Size: int64(len(nfoBytes)), MtimeNS: t0}) {
			t.Fatalf("missing NFO stamp in local_ingest_hints.SidecarItems: %+v", origAsset.LocalIngestHints.SidecarItems)
		}

		// Move entire folder to Movies/Sci-Fi/Dune (2024)/ preserving sidecar mtimes.
		_ = mem.Delete("Movies/Dune (2024)/Dune (2024).mkv")
		_ = mem.Delete("Movies/Dune (2024)/Dune (2024).nfo")
		_ = mem.Delete("Movies/Dune (2024)/Dune (2024).en.srt")
		_ = mem.Put("Movies/Sci-Fi/Dune (2024)/Dune (2024).mkv", movieBytes, t0, "")
		_ = mem.Put("Movies/Sci-Fi/Dune (2024)/Dune (2024).nfo", nfoBytes, t0, "")
		_ = mem.Put("Movies/Sci-Fi/Dune (2024)/Dune (2024).en.srt", srtBytes, t0, "")

		st2, err := sc.ScanLibrary(ctx, target)
		if err != nil {
			t.Fatalf("move scan: %v", err)
		}
		if st2.Relocated != 1 || st2.Upserted != 0 || st2.JobsEnqueued != 0 {
			t.Fatalf("folder move should keep identical sidecar digest (0 redundant jobs): %+v", st2)
		}
		if got := repo.assetsByLibPath["1:Movies/Sci-Fi/Dune (2024)/Dune (2024).mkv"].SidecarDigest; got != origDigest {
			t.Fatalf("moved digest = %q, want %q", got, origDigest)
		}
	})

	// 2. Winning-slot hashing: editing tvshow.nfo does NOT invalidate episodes with their own S01E01.nfo,
	//    while episodes without their own NFO DO refresh.
	//    Also verifies ContainerSidecarDigestStore skips redundant Series/Season KindSidecarImport jobs
	//    when a weekly episode arrives under unchanged show/season sidecars.
	t.Run("WinningSlotAndContainerSidecarDigest", func(t *testing.T) {
		mem := storage.NewMemoryBackend()
		_ = mem.Put("TV/Andor (2022)/tvshow.nfo", []byte("<tvshow><title>Andor v1</title></tvshow>"), t0, "")
		_ = mem.Put("TV/Andor (2022)/poster.jpg", []byte("andor-poster-v1"), t0, "")
		_ = mem.Put("TV/Andor (2022)/Season 01/season.nfo", []byte("<season><seasonnumber>1</seasonnumber></season>"), t0, "")
		_ = mem.Put("TV/Andor (2022)/Season 01/Andor - S01E01.mkv", []byte("ep1-bytes"), t0, "")
		_ = mem.Put("TV/Andor (2022)/Season 01/Andor - S01E01.nfo", []byte("<episodedetails><title>Ep1</title></episodedetails>"), t0, "")
		_ = mem.Put("TV/Andor (2022)/Season 01/Andor - S01E02.mkv", []byte("ep2-bytes"), t0, "")

		repo := newMemoryRepo()
		q := newRecordingJobQueue()
		sc := NewScanner(repo, q, nil, ScannerConfig{Workers: 2, BatchSize: 8})
		target := LibraryTarget{LibraryID: 1, Kind: LibraryKindTV, Backend: mem}

		drainSidecarJobs := func() []MetadataImportPayload {
			var out []MetadataImportPayload
			for {
				j, err := q.ClaimNext(ctx, "w", []string{jobs.KindSidecarImport}, time.Minute)
				if err != nil || j == nil {
					break
				}
				var p MetadataImportPayload
				_ = json.Unmarshal(j.Payload, &p)
				out = append(out, p)
				_ = q.Complete(ctx, j.ID, "w")
			}
			return out
		}

		stCold, err := sc.ScanLibrary(ctx, target)
		if err != nil || stCold.Upserted != 2 || stCold.JobsEnqueued != 2 {
			t.Fatalf("cold tv scan: stats=%+v err=%v", stCold, err)
		}
		coldJobs := drainSidecarJobs()
		if len(coldJobs) != 2 {
			t.Fatalf("cold container jobs = %d, want 2 (series + season)", len(coldJobs))
		}
		for _, p := range coldJobs {
			if len(p.SidecarStamps) == 0 {
				t.Fatalf("expected non-empty SidecarStamps on container job %+v", p)
			}
		}

		// Add weekly episode S01E03 with unchanged tvshow.nfo / poster.jpg / season.nfo -> 0 Series/Season jobs!
		_ = mem.Put("TV/Andor (2022)/Season 01/Andor - S01E03.mkv", []byte("ep3-bytes"), t1, "")
		_ = mem.Put("TV/Andor (2022)/Season 01/Andor - S01E03.nfo", []byte("<episodedetails><title>Ep3</title></episodedetails>"), t1, "")
		stWeekly, err := sc.ScanLibrary(ctx, target)
		if err != nil {
			t.Fatalf("weekly episode scan: %v", err)
		}
		if stWeekly.Upserted != 1 || stWeekly.JobsEnqueued != 0 {
			t.Fatalf("weekly episode with unchanged show/season sidecars should enqueue 0 container jobs, got %+v", stWeekly)
		}

		// Edit tvshow.nfo: S01E01 & S01E03 have exact-stem NFOs (rank 10), S01E02 has season.nfo (rank 25) ->
		// ALL 3 episodes have winning slots ahead of parent tvshow.nfo (rank 55), so 0 episode jobs trigger!
		_ = mem.Put("TV/Andor (2022)/tvshow.nfo", []byte("<tvshow><title>Andor v2 edited</title></tvshow>"), t2, "")
		stEditShow, err := sc.ScanLibrary(ctx, target)
		if err != nil {
			t.Fatalf("edit tvshow.nfo scan: %v", err)
		}
		if stEditShow.JobsEnqueued != 0 {
			t.Fatalf("editing lower-ranked tvshow.nfo invalidated episodes with higher-ranked NFOs: %+v", stEditShow)
		}

		// Adding S01E04 now sees the changed tvshow.nfo digest -> enqueues ONLY Series (not unchanged Season)!
		_ = mem.Put("TV/Andor (2022)/Season 01/Andor - S01E04.mkv", []byte("ep4-bytes"), t2, "")
		_ = mem.Put("TV/Andor (2022)/Season 01/Andor - S01E04.nfo", []byte("<episodedetails><title>Ep4</title></episodedetails>"), t2, "")
		stAfterShowEdit, err := sc.ScanLibrary(ctx, target)
		if err != nil {
			t.Fatalf("scan after show edit + S01E04: %v", err)
		}
		if stAfterShowEdit.Upserted != 1 || stAfterShowEdit.JobsEnqueued != 1 {
			t.Fatalf("expected 1 Series KindSidecarImport (0 Season), got %+v", stAfterShowEdit)
		}
		jobsAfter := drainSidecarJobs()
		if len(jobsAfter) != 1 || jobsAfter[0].Kind != ItemKindSeries {
			t.Fatalf("expected only Series job after tvshow.nfo edit, got %+v", jobsAfter)
		}

		// Editing S01E01.nfo (the winning slot for S01E01) DOES enqueue 1 episode KindSidecarImport with stamps.
		_ = mem.Put("TV/Andor (2022)/Season 01/Andor - S01E01.nfo", []byte("<episodedetails><title>Ep1 v2</title></episodedetails>"), t2, "")
		stEpEdit, err := sc.ScanLibrary(ctx, target)
		if err != nil || stEpEdit.JobsEnqueued != 1 {
			t.Fatalf("editing winning S01E01.nfo: stats=%+v err=%v", stEpEdit, err)
		}
		epJobs := drainSidecarJobs()
		if len(epJobs) != 1 || epJobs[0].Kind != ItemKindEpisode || len(epJobs[0].SidecarStamps) == 0 {
			t.Fatalf("unexpected episode refresh job: %+v", epJobs)
		}
	})

	// 3. Remux with unchanged sidecars after LocalIngestRevision caught up omits SidecarItems and SidecarSubtitles.
	t.Run("RemuxSkipsUnchangedSidecarsInLocalIngestHints", func(t *testing.T) {
		mem := storage.NewMemoryBackend()
		_ = mem.Put("Movies/Arrival (2016)/Arrival (2016).mkv", []byte("arrival-v1"), t0, "v1")
		_ = mem.Put("Movies/Arrival (2016)/Arrival (2016).nfo", []byte("<movie><title>Arrival</title></movie>"), t0, "")
		_ = mem.Put("Movies/Arrival (2016)/Arrival (2016).en.srt", []byte("1\n00:00:01,000 --> 00:00:02,000\nHi\n"), t0, "")

		repo := newMemoryRepo()
		sc := NewScanner(repo, newRecordingJobQueue(), nil, ScannerConfig{Workers: 2, BatchSize: 8})
		target := LibraryTarget{LibraryID: 1, Kind: LibraryKindMovie, Backend: mem}

		if st, err := sc.ScanLibrary(ctx, target); err != nil || st.Upserted != 1 {
			t.Fatalf("cold scan: stats=%+v err=%v", st, err)
		}
		// Simulate AssetLocalIngestSweeper completing rev 1.
		a1 := repo.assetsByLibPath["1:Movies/Arrival (2016)/Arrival (2016).mkv"]
		a1.LocalIngestRevision = a1.MediaRevision

		// Remux media file (different size/bytes) while NFO and SRT are untouched.
		_ = mem.Put("Movies/Arrival (2016)/Arrival (2016).mkv", []byte("arrival-v2-remuxed-larger"), t1, "v2")
		if st, err := sc.ScanLibrary(ctx, target); err != nil || st.Upserted != 1 {
			t.Fatalf("remux scan: stats=%+v err=%v", st, err)
		}
		a2 := repo.assetsByLibPath["1:Movies/Arrival (2016)/Arrival (2016).mkv"]
		if len(a2.LocalIngestHints.SidecarItems) != 0 || len(a2.LocalIngestHints.SidecarSubtitles) != 0 {
			t.Fatalf("remux with unchanged sidecars should omit SidecarItems and SidecarSubtitles, got %+v", a2.LocalIngestHints)
		}

		// Verify SQL preserves from_sidecar streams on equal subtitle digest and omits placeholder rows.
		if !strings.Contains(bulkUpsertMediaAssetsSQL, "split_part(media_assets.sidecar_digest, '|', 2)") {
			t.Fatalf("bulkUpsertMediaAssetsSQL missing subtitle digest preservation clause")
		}
		if rows := appendAssetStreamRows(nil, 1, &ScannedAsset{
			RelPath:            "Movies/Arrival (2016)/Arrival (2016).mkv",
			SidecarSubtitles:   []string{"Movies/Arrival (2016)/Arrival (2016).en.srt"},
			SkipSubLocalIngest: true,
		}); len(rows) != 0 {
			t.Fatalf("expected 0 placeholder sidecar stream rows when SkipSubLocalIngest=true, got %+v", rows)
		}
	})
}

type statWalkCountingBackend struct {
	storage.Backend
	statPaths map[string]int
	walkCalls atomic.Int64
	mu        sync.Mutex
}

func (b *statWalkCountingBackend) OpenSeekable(context.Context, string) (storage.ReadSeekCloser, int64, error) {
	return nil, 0, errors.New("unused")
}

func (b *statWalkCountingBackend) Stat(ctx context.Context, relPath string) (storage.FileEntry, error) {
	b.mu.Lock()
	if b.statPaths == nil {
		b.statPaths = make(map[string]int)
	}
	b.statPaths[relPath]++
	b.mu.Unlock()
	return b.Backend.Stat(ctx, relPath)
}

func (b *statWalkCountingBackend) Walk(ctx context.Context, prefix, cursor string, limit int) (storage.WalkPage, error) {
	b.walkCalls.Add(1)
	return b.Backend.Walk(ctx, prefix, cursor, limit)
}

type remoteStatWalkCountingBackend struct {
	storage.Backend
	statPaths map[string]int
	walkCalls atomic.Int64
	mu        sync.Mutex
}

func (b *remoteStatWalkCountingBackend) Stat(ctx context.Context, relPath string) (storage.FileEntry, error) {
	b.mu.Lock()
	if b.statPaths == nil {
		b.statPaths = make(map[string]int)
	}
	b.statPaths[relPath]++
	b.mu.Unlock()
	return b.Backend.Stat(ctx, relPath)
}

func (b *remoteStatWalkCountingBackend) Walk(ctx context.Context, prefix, cursor string, limit int) (storage.WalkPage, error) {
	b.walkCalls.Add(1)
	return b.Backend.Walk(ctx, prefix, cursor, limit)
}

func TestScanDeltaSingleStatMissingZeroStatDirDeleteAndNonRecursiveRoot(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC).UnixNano()

	// 1. Local backend: ChangedPaths missing file statted once; deleted dir marks children with 0 child Stats.
	t.Run("LocalSingleStatAndZeroStatDirDelete", func(t *testing.T) {
		mem := storage.NewMemoryBackend()
		_ = mem.Put("Movies/GoneOne (2024).mkv", []byte("gone-1"), t0, "")
		for i := 1; i <= 5; i++ {
			_ = mem.Put(fmt.Sprintf("Movies/DeletedDir/Clip %02d (2024).mkv", i), []byte(fmt.Sprintf("clip-%02d", i)), t0, "")
		}
		repo := newMemoryRepo()
		sc := NewScanner(repo, nil, nil, ScannerConfig{Workers: 2, BatchSize: 8})
		if _, err := sc.ScanLibrary(ctx, LibraryTarget{LibraryID: 1, Kind: LibraryKindMovie, Backend: mem}); err != nil {
			t.Fatalf("seed scan: %v", err)
		}

		_ = mem.Delete("Movies/GoneOne (2024).mkv")
		for i := 1; i <= 5; i++ {
			_ = mem.Delete(fmt.Sprintf("Movies/DeletedDir/Clip %02d (2024).mkv", i))
		}

		spy := &statWalkCountingBackend{Backend: mem}
		if storage.BackendProfile(spy) != storage.ProfileLocal {
			t.Fatalf("expected ProfileLocal for spy, got %q", storage.BackendProfile(spy))
		}
		st, err := sc.ScanDelta(ctx, DeltaTarget{
			LibraryID:    1,
			Kind:         LibraryKindMovie,
			Backend:      spy,
			ChangedPaths: []string{"Movies/GoneOne (2024).mkv"},
			DeletedPaths: []string{"Movies/DeletedDir"},
		})
		if err != nil {
			t.Fatalf("ScanDelta local: %v", err)
		}
		if st.MarkedMissing != 6 {
			t.Fatalf("MarkedMissing = %d, want 6", st.MarkedMissing)
		}
		if got := spy.statPaths["Movies/GoneOne (2024).mkv"]; got != 1 {
			t.Fatalf("missing ChangedPath statted %d times, want 1", got)
		}
		for i := 1; i <= 5; i++ {
			child := fmt.Sprintf("Movies/DeletedDir/Clip %02d (2024).mkv", i)
			if got := spy.statPaths[child]; got != 0 {
				t.Fatalf("deleted local dir child %s statted %d times, want 0", child, got)
			}
		}
	})

	// 2. Remote backend: deleted empty directory issues 1 Walk(d, "", 1) and 0 per-asset Stat calls.
	t.Run("RemoteDeletedDirSingleWalkZeroChildStats", func(t *testing.T) {
		mem := storage.NewMemoryBackend()
		for i := 1; i <= 4; i++ {
			_ = mem.Put(fmt.Sprintf("Shows/GoneShow/S01E%02d.mkv", i), []byte(fmt.Sprintf("ep-%02d", i)), t0, "")
		}
		repo := newMemoryRepo()
		sc := NewScanner(repo, nil, nil, ScannerConfig{Workers: 2, BatchSize: 8})
		if _, err := sc.ScanLibrary(ctx, LibraryTarget{LibraryID: 1, Kind: LibraryKindTV, Backend: mem}); err != nil {
			t.Fatalf("seed scan: %v", err)
		}
		for i := 1; i <= 4; i++ {
			_ = mem.Delete(fmt.Sprintf("Shows/GoneShow/S01E%02d.mkv", i))
		}

		remoteSpy := &remoteStatWalkCountingBackend{Backend: mem}
		if storage.BackendProfile(remoteSpy) != storage.ProfileRemoteObject {
			t.Fatalf("expected ProfileRemoteObject, got %q", storage.BackendProfile(remoteSpy))
		}
		st, err := sc.ScanDelta(ctx, DeltaTarget{
			LibraryID:    1,
			Kind:         LibraryKindTV,
			Backend:      remoteSpy,
			DeletedPaths: []string{"Shows/GoneShow"},
		})
		if err != nil {
			t.Fatalf("ScanDelta remote: %v", err)
		}
		if st.MarkedMissing != 4 {
			t.Fatalf("MarkedMissing = %d, want 4", st.MarkedMissing)
		}
		if remoteSpy.walkCalls.Load() != 1 {
			t.Fatalf("remote Walk calls = %d, want 1", remoteSpy.walkCalls.Load())
		}
		for i := 1; i <= 4; i++ {
			child := fmt.Sprintf("Shows/GoneShow/S01E%02d.mkv", i)
			if got := remoteSpy.statPaths[child]; got != 0 {
				t.Fatalf("deleted remote child %s statted %d times, want 0", child, got)
			}
		}
	})

	// 3. Root-level media change on local FilteredStreamWalker skips unrelated root movies and subdirs.
	t.Run("LocalRootMediaDeltaUsesNonRecursiveFilteredWalk", func(t *testing.T) {
		mem := storage.NewMemoryBackend()
		_ = mem.Put("Target (2024).mkv", []byte("target-bytes"), t0, "")
		_ = mem.Put("Target (2024).en.srt", []byte("1\n00:00:01,000 --> 00:00:02,000\nHi\n"), t0, "")
		for i := 1; i <= 20; i++ {
			_ = mem.Put(fmt.Sprintf("Unrelated %02d (2024).mkv", i), []byte(fmt.Sprintf("unrel-%02d", i)), t0, "")
		}
		_ = mem.Put("SubDir/Nested (2024).mkv", []byte("nested-bytes"), t0, "")

		spy := &filteredStreamDirSpyBackend{MemoryBackend: mem}
		repo := newMemoryRepo()
		sc := NewScanner(repo, newRecordingJobQueue(), nil, ScannerConfig{Workers: 2, BatchSize: 8})
		st, err := sc.ScanDelta(ctx, DeltaTarget{
			LibraryID:    1,
			Kind:         LibraryKindMovie,
			Backend:      spy,
			ChangedPaths: []string{"Target (2024).mkv"},
		})
		if err != nil {
			t.Fatalf("ScanDelta root: %v", err)
		}
		if st.Upserted != 1 {
			t.Fatalf("Upserted = %d, want 1", st.Upserted)
		}
		if spy.gotDirFilter == nil || spy.gotDirFilter("SubDir") {
			t.Fatal("expected non-recursive DirFilter returning false for subdirectories")
		}
		for _, name := range spy.stattedNames {
			if strings.HasPrefix(name, "Unrelated ") || strings.HasPrefix(name, "SubDir/") {
				t.Fatalf("root delta should not stat unrelated/nested file %q (got %v)", name, spy.stattedNames)
			}
		}
		a := repo.assetsByLibPath["1:Target (2024).mkv"]
		if a == nil || !slices.Equal(a.SidecarSubtitles, []string{"Target (2024).en.srt"}) {
			t.Fatalf("root delta did not attach sibling subtitle: %+v", a)
		}
	})
}

type joinFreeAndCountingRepo struct {
	*memoryRepo
	resolveCalls     atomic.Int64
	countActiveCalls atomic.Int64
	activePageCalls  atomic.Int64
}

func (r *joinFreeAndCountingRepo) LoadExistingAssetsByPaths(ctx context.Context, libraryID int64, relPaths []string) (map[string]ExistingAsset, error) {
	out, err := r.memoryRepo.LoadExistingAssetsByPaths(ctx, libraryID, relPaths)
	for k, v := range out {
		v.ItemID = 0 // Simulate join-free PGRepository lookup.
		out[k] = v
	}
	return out, err
}

func (r *joinFreeAndCountingRepo) ResolveAssetPrimaryItemIDs(ctx context.Context, assetIDs []int64) (map[int64]int64, error) {
	r.resolveCalls.Add(1)
	return r.memoryRepo.ResolveAssetPrimaryItemIDs(ctx, assetIDs)
}

func (r *joinFreeAndCountingRepo) CountActiveAssets(_ context.Context, libraryID int64) (int64, error) {
	r.countActiveCalls.Add(1)
	r.mu.Lock()
	defer r.mu.Unlock()
	var n int64
	for _, a := range r.assetsByLibPath {
		if a.LibraryID == libraryID && isAssetActive(a.Status) {
			n++
		}
	}
	return n, nil
}

func (r *joinFreeAndCountingRepo) LoadActiveAssetsPage(ctx context.Context, libraryID int64, afterRelPath string, limit int) (ActiveAssetPage, error) {
	r.activePageCalls.Add(1)
	return r.memoryRepo.LoadActiveAssetsPage(ctx, libraryID, afterRelPath, limit)
}

func TestUnchangedRescanJoinFreeLazyItemResolveAndCountActiveShortCircuit(t *testing.T) {
	// Verify PGRepository SQL constants for LoadExistingAssetsByPaths/Page have zero joins.
	if strings.Contains(existingAssetBareSelectPrefixSQL, "JOIN") {
		t.Fatalf("existingAssetBareSelectPrefixSQL must be join-free:\n%s", existingAssetBareSelectPrefixSQL)
	}
	if !strings.Contains(existingAssetBareColumnsSQL, "a.probe_source") || !strings.Contains(existingAssetBareColumnsSQL, "a.local_ingest_revision") {
		t.Fatalf("existingAssetBareColumnsSQL missing probe_source/local_ingest_revision:\n%s", existingAssetBareColumnsSQL)
	}

	ctx := context.Background()
	t0 := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC).UnixNano()
	t1 := t0 + int64(time.Minute)

	mem := storage.NewMemoryBackend()
	for i := 1; i <= 5; i++ {
		_ = mem.Put(fmt.Sprintf("Movies/Film %02d (2024)/Film %02d (2024).mkv", i, i), []byte(fmt.Sprintf("film-%02d", i)), t0, "")
	}

	repo := &joinFreeAndCountingRepo{memoryRepo: newMemoryRepo()}
	q := newRecordingJobQueue()
	sc := NewScanner(repo, q, nil, ScannerConfig{Workers: 2, BatchSize: 8, DBPageSize: 2})
	target := LibraryTarget{LibraryID: 1, Kind: LibraryKindMovie, Backend: mem}

	if st, err := sc.ScanLibrary(ctx, target); err != nil || st.Upserted != 5 {
		t.Fatalf("cold scan: stats=%+v err=%v", st, err)
	}

	// 1. Unchanged full rescan: 0 ResolveAssetPrimaryItemIDs calls, 1 CountActiveAssets call, 0 LoadActiveAssetsPage calls!
	repo.resolveCalls.Store(0)
	repo.countActiveCalls.Store(0)
	repo.activePageCalls.Store(0)
	stWarm, err := sc.ScanLibrary(ctx, target)
	if err != nil || stWarm.UnchangedSkipped != 5 || stWarm.JobsEnqueued != 0 || !stWarm.CompleteEnumeration {
		t.Fatalf("warm scan: stats=%+v err=%v", stWarm, err)
	}
	if repo.resolveCalls.Load() != 0 {
		t.Fatalf("unchanged rescan resolved ItemIDs %d times, want 0", repo.resolveCalls.Load())
	}
	if repo.countActiveCalls.Load() != 1 || repo.activePageCalls.Load() != 0 {
		t.Fatalf("expected CountActiveAssets=1 and LoadActiveAssetsPage=0, got count=%d pages=%d",
			repo.countActiveCalls.Load(), repo.activePageCalls.Load())
	}

	// 2. Add a sidecar to 1 unchanged movie: resolves ItemID lazily in 1 batch and enqueues 1 job!
	_ = mem.Put("Movies/Film 02 (2024)/Film 02 (2024).en.srt", []byte("1\n00:00:01,000 --> 00:00:02,000\nSub\n"), t1, "")
	repo.resolveCalls.Store(0)
	repo.activePageCalls.Store(0)
	stSub, err := sc.ScanLibrary(ctx, target)
	if err != nil || stSub.JobsEnqueued != 1 {
		t.Fatalf("sidecar add scan: stats=%+v err=%v", stSub, err)
	}
	if repo.resolveCalls.Load() != 1 || repo.activePageCalls.Load() != 0 {
		t.Fatalf("expected ResolveAssetPrimaryItemIDs=1 and LoadActiveAssetsPage=0, got resolve=%d pages=%d",
			repo.resolveCalls.Load(), repo.activePageCalls.Load())
	}

	// 3. Delete 1 file: CountActiveAssets (5) != seenIDs (4) -> falls back to LoadActiveAssetsPage and marks missing!
	_ = mem.Delete("Movies/Film 05 (2024)/Film 05 (2024).mkv")
	repo.activePageCalls.Store(0)
	stDel, err := sc.ScanLibrary(ctx, target)
	if err != nil || stDel.MarkedMissing != 1 {
		t.Fatalf("delete scan: stats=%+v err=%v", stDel, err)
	}
	if repo.activePageCalls.Load() == 0 {
		t.Fatal("expected paged LoadActiveAssetsPage sweep when active count != seen count")
	}
}

