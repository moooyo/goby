package adminapi

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"path"
	"slices"
	"strings"

	"github.com/moooyo/goby/internal/api/httpedge"
	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/platform/storage"
)

// Identity graph admin error aliases pointing directly to core/catalog sentinels.
var (
	ErrIdentityItemNotFound = catalog.ErrNotFound
	ErrInvalidMergeRequest  = catalog.ErrInvalidMerge
	ErrCannotSplitVersion   = catalog.ErrCannotSplitSingleVersion
)

// MergeItemsRequest is the JSON payload for POST /admin/v1/items/merge.
type MergeItemsRequest struct {
	TargetItemID  int64   `json:"target_item_id"`
	SourceItemIDs []int64 `json:"source_item_ids"`
}

// MergeItemsResult reuses catalog.MergeResult directly.
type MergeItemsResult = catalog.MergeResult

// SplitVersionRequest is the JSON payload for POST /admin/v1/items/{itemId}/split.
type SplitVersionRequest struct {
	VersionID int64  `json:"version_id"`
	Title     string `json:"title,omitempty"`
}

// SplitVersionResult reuses catalog.SplitResult directly.
type SplitVersionResult = catalog.SplitResult

// IdentityGraphAdmin is satisfied directly by *catalog.Service (and unit test fakes).
type IdentityGraphAdmin interface {
	MergeItems(ctx context.Context, targetItemID int64, sourceItemIDs []int64) (catalog.MergeResult, error)
	SplitVersion(ctx context.Context, sourceItemID int64, versionID int64, title string) (catalog.SplitResult, error)
	UpdateEdition(ctx context.Context, itemID, versionID, revision int64, key string, undo bool) (catalog.EditionState, error)
}

// WebhookIngestRequest accepts either Goby's native targeted ingest payload
// ({library_id, paths, deleted_paths}) or Sonarr/Radarr/Lidarr event webhook JSON payloads.
type WebhookIngestRequest struct {
	LibraryID    int64             `json:"library_id,omitempty"`
	Paths        []string          `json:"paths,omitempty"`
	DeletedPaths []string          `json:"deleted_paths,omitempty"`
	EventType    string            `json:"eventType,omitempty"`
	Movie        *webhookFolderRef `json:"movie,omitempty"`
	MovieFile    *webhookFileRef   `json:"movieFile,omitempty"`
	Series       *webhookPathRef   `json:"series,omitempty"`
	EpisodeFile  *webhookFileRef   `json:"episodeFile,omitempty"`
	EpisodeFiles []webhookFileRef  `json:"episodeFiles,omitempty"`
	DeletedFiles []webhookFileRef  `json:"deletedFiles,omitempty"`
	Artist       *webhookPathRef   `json:"artist,omitempty"`
	TrackFiles   []webhookFileRef  `json:"trackFiles,omitempty"`
}

type webhookFolderRef struct {
	FolderPath string `json:"folderPath,omitempty"`
}

type webhookPathRef struct {
	Path string `json:"path,omitempty"`
}

type webhookFileRef struct {
	RelativePath string `json:"relativePath,omitempty"`
	Path         string `json:"path,omitempty"`
}

// WebhookIngestResponse is returned by POST /admin/v1/webhooks/ingest (202 Accepted).
type WebhookIngestResponse struct {
	JobsEnqueued int      `json:"jobs_enqueued"`
	Prefixes     []string `json:"prefixes"`
	LibraryID    int64    `json:"library_id"`
}

func (h *Handler) handleMergeItems(_ http.ResponseWriter, r *http.Request, _ identity.Principal, req MergeItemsRequest, audit *httpedge.AuditScope) (catalog.MergeResult, error) {
	if h.identityGraph == nil {
		return catalog.MergeResult{}, httpedge.ServiceUnavailable("identity graph service unavailable")
	}
	if req.TargetItemID <= 0 || len(req.SourceItemIDs) == 0 {
		return catalog.MergeResult{}, httpedge.BadRequest("target_item_id and non-empty source_item_ids are required")
	}
	audit.SetTarget(fmt.Sprintf("item:%d", req.TargetItemID))
	res, err := h.identityGraph.MergeItems(r.Context(), req.TargetItemID, req.SourceItemIDs)
	if err != nil {
		switch {
		case errors.Is(err, ErrIdentityItemNotFound):
			return catalog.MergeResult{}, httpedge.NotFound("catalog item not found")
		case errors.Is(err, ErrInvalidMergeRequest):
			return catalog.MergeResult{}, httpedge.NewError(http.StatusBadRequest, "invalid_merge", "items cannot be merged (must be distinct items of the same library and kind)")
		default:
			return catalog.MergeResult{}, httpedge.InternalError("failed to merge items")
		}
	}
	if res.MergedSourceIDs == nil {
		res.MergedSourceIDs = []int64{}
	}
	return res, nil
}

func (h *Handler) handleSplitVersion(_ http.ResponseWriter, r *http.Request, _ identity.Principal, req SplitVersionRequest, audit *httpedge.AuditScope) (SplitVersionResult, error) {
	if h.identityGraph == nil {
		return SplitVersionResult{}, httpedge.ServiceUnavailable("identity graph service unavailable")
	}
	itemID, ok := httpedge.ParsePositiveID(r.PathValue("itemId"))
	if !ok {
		return SplitVersionResult{}, httpedge.BadRequest("invalid itemId")
	}
	audit.SetTarget(fmt.Sprintf("item:%d", itemID))
	if req.VersionID <= 0 {
		return SplitVersionResult{}, httpedge.BadRequest("positive version_id is required")
	}
	res, err := h.identityGraph.SplitVersion(r.Context(), itemID, req.VersionID, req.Title)
	if err != nil {
		switch {
		case errors.Is(err, ErrIdentityItemNotFound):
			return SplitVersionResult{}, httpedge.NotFound("catalog item or version not found")
		case errors.Is(err, ErrCannotSplitVersion):
			return SplitVersionResult{}, httpedge.Conflict("cannot_split", "item must have at least two versions to split")
		default:
			return SplitVersionResult{}, httpedge.InternalError("failed to split item version")
		}
	}
	return res, nil
}

const maxWebhookPrefixes = 256

func (h *Handler) handleWebhookIngest(_ http.ResponseWriter, r *http.Request, _ identity.Principal, req WebhookIngestRequest, audit *httpedge.AuditScope) (WebhookIngestResponse, error) {
	if h.jobs == nil {
		return WebhookIngestResponse{}, httpedge.ServiceUnavailable("job runner unavailable")
	}

	rawChanged, rawDeleted, err := extractWebhookRawPaths(req)
	if err != nil {
		return WebhookIngestResponse{}, httpedge.BadRequest(err.Error())
	}
	if len(rawChanged) == 0 && len(rawDeleted) == 0 {
		if strings.EqualFold(strings.TrimSpace(req.EventType), "Test") {
			audit.SetTarget("test")
			return WebhookIngestResponse{
				JobsEnqueued: 0,
				Prefixes:     []string{},
				LibraryID:    req.LibraryID,
			}, nil
		}
		return WebhookIngestResponse{}, httpedge.BadRequest("webhook payload contains no ingest paths")
	}

	var libs []LibrarySummary
	if h.libraries != nil {
		libs, err = h.libraries.ListLibraries(r.Context())
		if err != nil {
			return WebhookIngestResponse{}, httpedge.InternalError("failed to list libraries")
		}
		if libs == nil {
			libs = []LibrarySummary{}
		}
	}

	target, err := resolveWebhookTarget(req.LibraryID, rawChanged, rawDeleted, libs)
	if err != nil {
		audit.SetTarget(fmt.Sprintf("library:%d", req.LibraryID))
		return WebhookIngestResponse{}, err
	}

	audit.SetTarget(fmt.Sprintf("library:%d", target.libraryID))
	jobsEnqueued, err := h.jobs.EnqueueBatch(r.Context(), target.scanJobs())
	if err != nil {
		return WebhookIngestResponse{}, httpedge.InternalError("failed to enqueue targeted library scan")
	}
	return WebhookIngestResponse{
		JobsEnqueued: jobsEnqueued,
		Prefixes:     target.prefixes,
		LibraryID:    target.libraryID,
	}, nil
}

func isWebhookDeleteEvent(eventType string) bool {
	switch strings.ToLower(strings.TrimSpace(eventType)) {
	case "delete", "moviefiledelete", "episodefiledelete", "moviedelete", "seriesdelete", "trackfiledelete":
		return true
	default:
		return false
	}
}

func extractWebhookRawPaths(req WebhookIngestRequest) (changed []string, deleted []string, err error) {
	if len(req.Paths) > 0 || len(req.DeletedPaths) > 0 {
		if len(req.Paths) > 0 {
			changed = make([]string, 0, len(req.Paths))
			for _, p := range req.Paths {
				trimmed := strings.TrimSpace(p)
				if err := validateRawWebhookPath(trimmed); err != nil {
					return nil, nil, err
				}
				changed = append(changed, trimmed)
			}
		}
		if len(req.DeletedPaths) > 0 {
			deleted = make([]string, 0, len(req.DeletedPaths))
			for _, p := range req.DeletedPaths {
				trimmed := strings.TrimSpace(p)
				if err := validateRawWebhookPath(trimmed); err != nil {
					return nil, nil, err
				}
				deleted = append(deleted, trimmed)
			}
		}
		return changed, deleted, nil
	}

	var primary []string
	joinChecked := func(base, rel string) (string, error) {
		base = strings.TrimSpace(base)
		rel = strings.TrimSpace(rel)
		if base != "" {
			if err := validateRawWebhookPath(base); err != nil {
				return "", err
			}
		}
		if rel != "" {
			if err := validateRawWebhookPath(rel); err != nil {
				return "", err
			}
			if strings.HasPrefix(rel, "/") {
				return rel, nil
			}
			if base != "" {
				return strings.TrimRight(base, "/") + "/" + rel, nil
			}
			return rel, nil
		}
		return base, nil
	}

	var defaultBase string

	// Radarr payload: movie.folderPath + movieFile.relativePath / movieFile.path
	if req.Movie != nil || req.MovieFile != nil {
		base := ""
		if req.Movie != nil {
			base = req.Movie.FolderPath
			defaultBase = base
		}
		if req.MovieFile != nil && strings.TrimSpace(req.MovieFile.Path) != "" {
			p, err := joinChecked("", req.MovieFile.Path)
			if err != nil {
				return nil, nil, err
			}
			primary = append(primary, p)
		} else if req.MovieFile != nil && strings.TrimSpace(req.MovieFile.RelativePath) != "" {
			p, err := joinChecked(base, req.MovieFile.RelativePath)
			if err != nil {
				return nil, nil, err
			}
			primary = append(primary, p)
		} else if strings.TrimSpace(base) != "" {
			p, err := joinChecked(base, "")
			if err != nil {
				return nil, nil, err
			}
			primary = append(primary, p)
		}
	}

	// Sonarr payload: series.path + episodeFile / episodeFiles
	if req.Series != nil || req.EpisodeFile != nil || len(req.EpisodeFiles) > 0 {
		base := ""
		if req.Series != nil {
			base = req.Series.Path
			defaultBase = base
		}
		var refs []webhookFileRef
		if req.EpisodeFile != nil {
			refs = append(refs, *req.EpisodeFile)
		}
		refs = append(refs, req.EpisodeFiles...)

		added := 0
		for _, ef := range refs {
			if strings.TrimSpace(ef.Path) != "" {
				p, err := joinChecked("", ef.Path)
				if err != nil {
					return nil, nil, err
				}
				primary = append(primary, p)
				added++
			} else if strings.TrimSpace(ef.RelativePath) != "" {
				p, err := joinChecked(base, ef.RelativePath)
				if err != nil {
					return nil, nil, err
				}
				primary = append(primary, p)
				added++
			}
		}
		if added == 0 && strings.TrimSpace(base) != "" {
			p, err := joinChecked(base, "")
			if err != nil {
				return nil, nil, err
			}
			primary = append(primary, p)
		}
	}

	// Lidarr payload: artist.path + trackFiles
	if req.Artist != nil || len(req.TrackFiles) > 0 {
		base := ""
		if req.Artist != nil {
			base = req.Artist.Path
			defaultBase = base
		}
		added := 0
		for _, tf := range req.TrackFiles {
			if strings.TrimSpace(tf.Path) != "" {
				p, err := joinChecked("", tf.Path)
				if err != nil {
					return nil, nil, err
				}
				primary = append(primary, p)
				added++
			} else if strings.TrimSpace(tf.RelativePath) != "" {
				p, err := joinChecked(base, tf.RelativePath)
				if err != nil {
					return nil, nil, err
				}
				primary = append(primary, p)
				added++
			}
		}
		if added == 0 && strings.TrimSpace(base) != "" {
			p, err := joinChecked(base, "")
			if err != nil {
				return nil, nil, err
			}
			primary = append(primary, p)
		}
	}

	// Sonarr/Radarr upgrade payloads may also include replaced files in deletedFiles.
	for _, df := range req.DeletedFiles {
		if strings.TrimSpace(df.Path) != "" {
			p, err := joinChecked("", df.Path)
			if err != nil {
				return nil, nil, err
			}
			deleted = append(deleted, p)
		} else if strings.TrimSpace(df.RelativePath) != "" {
			p, err := joinChecked(defaultBase, df.RelativePath)
			if err != nil {
				return nil, nil, err
			}
			deleted = append(deleted, p)
		}
	}

	if isWebhookDeleteEvent(req.EventType) {
		deleted = append(deleted, primary...)
	} else {
		changed = primary
	}
	return changed, deleted, nil
}

func validateRawWebhookPath(p string) error {
	if p == "" {
		return errors.New("empty path in webhook payload")
	}
	if strings.ContainsRune(p, 0) {
		return errors.New("path contains NUL byte")
	}
	if strings.ContainsRune(p, '\\') {
		return errors.New("path contains invalid backslash")
	}
	for seg := range strings.SplitSeq(p, "/") {
		if seg == ".." {
			return errors.New("path traversal segment '..' is forbidden")
		}
	}
	return nil
}

type webhookTarget struct {
	libraryID    int64
	prefixes     []string
	scanPrefixes []string
	changedPaths []string
	deletedPaths []string
}

type webhookScanPayload struct {
	LibraryID    int64    `json:"library_id"`
	Prefix       string   `json:"prefix,omitempty"`
	ChangedPaths []string `json:"changed_paths,omitempty"`
	DeletedPaths []string `json:"deleted_paths,omitempty"`
}

func (t webhookTarget) scanJobs() []jobs.EnqueueRequest {
	reqs := make([]jobs.EnqueueRequest, 0, len(t.scanPrefixes)+1)
	if len(t.changedPaths) > 0 || len(t.deletedPaths) > 0 {
		// Only identical path sets can supersede each other in the queue. NUL
		// separates paths and the two sets unambiguously (no path contains NUL).
		intent := strings.Join(t.changedPaths, "\x00") + "\x00\x00" + strings.Join(t.deletedPaths, "\x00")
		sum := sha256.Sum256([]byte(intent))
		// Keep the delta together so ScanDelta can reconcile moves across
		// directories before marking absent paths.
		reqs = append(reqs, jobs.EnqueueRequest{
			Kind:        jobs.KindLibraryScan,
			ResourceKey: fmt.Sprintf("library:%d:delta:%x", t.libraryID, sum),
			Priority:    50,
			Payload: webhookScanPayload{
				LibraryID: t.libraryID, ChangedPaths: t.changedPaths, DeletedPaths: t.deletedPaths,
			},
		})
	}
	for _, prefix := range t.scanPrefixes {
		reqs = append(reqs, jobs.EnqueueRequest{
			Kind:        jobs.KindLibraryScan,
			ResourceKey: fmt.Sprintf("library:%d:prefix:%s", t.libraryID, prefix),
			Priority:    50,
			Payload:     webhookScanPayload{LibraryID: t.libraryID, Prefix: prefix},
		})
	}
	return reqs
}

func resolveWebhookTarget(
	requestedLibraryID int64,
	rawChanged []string,
	rawDeleted []string,
	libs []LibrarySummary,
) (webhookTarget, error) {
	target := webhookTarget{libraryID: requestedLibraryID}
	var selectedLib *LibrarySummary
	if requestedLibraryID > 0 && libs != nil {
		for i := range libs {
			if libs[i].ID == requestedLibraryID {
				selectedLib = &libs[i]
				break
			}
		}
		if selectedLib == nil {
			return webhookTarget{}, httpedge.NotFound("library not found")
		}
	}

	resolveOne := func(raw string) (string, error) {
		rel := raw
		if strings.HasPrefix(raw, "/") {
			cleanAbs := path.Clean(raw)
			if selectedLib != nil {
				root := normalizeLibraryRoot(selectedLib.StorageURI)
				stripped, ok := stripLibraryRoot(cleanAbs, root)
				if !ok {
					return "", httpedge.BadRequest("path does not reside under target library storage_uri")
				}
				rel = stripped
			} else {
				matchedLib, stripped, ok := matchLibraryByAbsPath(libs, cleanAbs)
				if !ok {
					return "", httpedge.NotFound("no configured library matches webhook path")
				}
				if target.libraryID > 0 && target.libraryID != matchedLib.ID {
					return "", httpedge.BadRequest("webhook paths must target a single library")
				}
				target.libraryID = matchedLib.ID
				selectedLib = matchedLib
				rel = stripped
			}
		} else if target.libraryID <= 0 {
			return "", httpedge.BadRequest("library_id is required for relative paths")
		}

		cleanRel, err := storage.CleanRelPath(rel)
		if err != nil {
			return "", httpedge.BadRequest("invalid target ingest path")
		}
		return cleanRel, nil
	}

	for _, raw := range rawChanged {
		cleanRel, err := resolveOne(raw)
		if err != nil {
			return webhookTarget{}, err
		}
		prefix := targetPrefixFromRel(cleanRel)
		target.prefixes = append(target.prefixes, prefix)
		if isKnownMediaOrSidecarExt(strings.ToLower(path.Ext(cleanRel))) {
			target.changedPaths = append(target.changedPaths, cleanRel)
		} else {
			target.scanPrefixes = append(target.scanPrefixes, prefix)
		}
	}
	for _, raw := range rawDeleted {
		cleanRel, err := resolveOne(raw)
		if err != nil {
			return webhookTarget{}, err
		}
		target.prefixes = append(target.prefixes, targetPrefixFromRel(cleanRel))
		target.deletedPaths = append(target.deletedPaths, cleanRel)
	}

	for _, paths := range []*[]string{&target.prefixes, &target.scanPrefixes, &target.changedPaths, &target.deletedPaths} {
		slices.Sort(*paths)
		*paths = slices.Compact(*paths)
	}
	if len(target.prefixes) > maxWebhookPrefixes {
		return webhookTarget{}, httpedge.BadRequest(fmt.Sprintf("too many unique prefixes in webhook payload (maximum %d)", maxWebhookPrefixes))
	}
	return target, nil
}

func normalizeLibraryRoot(storageURI string) string {
	s := strings.TrimSpace(storageURI)
	if strings.HasPrefix(s, "file://") {
		s = strings.TrimPrefix(s, "file://")
	}
	if s == "" {
		return ""
	}
	return strings.TrimRight(path.Clean(s), "/")
}

func stripLibraryRoot(cleanAbs, root string) (string, bool) {
	if root == "" {
		return "", false
	}
	if !strings.HasPrefix(cleanAbs, root+"/") {
		return "", false
	}
	return strings.TrimPrefix(cleanAbs, root+"/"), true
}

func matchLibraryByAbsPath(libs []LibrarySummary, cleanAbs string) (*LibrarySummary, string, bool) {
	var bestLib *LibrarySummary
	bestRootLen := -1
	bestRel := ""
	for i := range libs {
		root := normalizeLibraryRoot(libs[i].StorageURI)
		if root == "" || len(root) <= bestRootLen {
			continue
		}
		if rel, ok := stripLibraryRoot(cleanAbs, root); ok {
			bestLib = &libs[i]
			bestRootLen = len(root)
			bestRel = rel
		}
	}
	if bestLib == nil {
		return nil, "", false
	}
	return bestLib, bestRel, true
}

func targetPrefixFromRel(cleanRel string) string {
	ext := strings.ToLower(path.Ext(cleanRel))
	if isKnownMediaOrSidecarExt(ext) {
		dir := path.Dir(cleanRel)
		if dir != "." && dir != "" && dir != "/" {
			return dir
		}
	}
	return cleanRel
}

func isKnownMediaOrSidecarExt(ext string) bool {
	switch ext {
	case ".mp4", ".m4v", ".mkv", ".webm", ".mov", ".avi", ".ts", ".m2ts", ".wmv", ".flv", ".mpg", ".mpeg",
		".flac", ".mp3", ".ogg", ".opus", ".m4a", ".wav", ".aac", ".alac", ".wma",
		".srt", ".ass", ".ssa", ".vtt", ".sub", ".idx", ".sup",
		".nfo", ".json", ".jpg", ".jpeg", ".png", ".webp":
		return true
	default:
		return false
	}
}
