package adminapi

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"net/http"
	"path"
	"sort"
	"strings"

	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/platform/storage"
)

// Identity graph admin errors mapped to deterministic HTTP status codes.
var (
	ErrIdentityItemNotFound = errors.New("adminapi: catalog item not found")
	ErrInvalidMergeRequest  = errors.New("adminapi: invalid merge request")
	ErrCannotSplitVersion   = errors.New("adminapi: cannot split item with fewer than two versions")
)

// MergeItemsRequest is the JSON payload for POST /admin/v1/items/merge.
type MergeItemsRequest struct {
	TargetItemID  int64   `json:"target_item_id"`
	SourceItemIDs []int64 `json:"source_item_ids"`
}

// MergeItemsResult is returned by POST /admin/v1/items/merge.
type MergeItemsResult struct {
	TargetItemID     int64   `json:"target_item_id"`
	MergedSourceIDs  []int64 `json:"merged_source_ids"`
	MovedVersions    int     `json:"moved_versions"`
	MergedPlaystates int     `json:"merged_playstates"`
	LibraryID        int64   `json:"library_id"`
}

// SplitVersionRequest is the JSON payload for POST /admin/v1/items/{itemId}/split.
type SplitVersionRequest struct {
	VersionID int64  `json:"version_id"`
	Title     string `json:"title,omitempty"`
}

// SplitVersionResult is returned by POST /admin/v1/items/{itemId}/split.
type SplitVersionResult struct {
	SourceItemID     int64 `json:"source_item_id"`
	NewItemID        int64 `json:"new_item_id"`
	MovedVersionID   int64 `json:"moved_version_id"`
	CopiedPlaystates int   `json:"copied_playstates"`
	LibraryID        int64 `json:"library_id"`
}

// IdentityGraphAdmin abstracts transactional catalog identity merge and split
// operations without coupling adminapi to SQL or concrete catalog repositories.
type IdentityGraphAdmin interface {
	MergeItems(ctx context.Context, targetItemID int64, sourceItemIDs []int64) (MergeItemsResult, error)
	SplitVersion(ctx context.Context, sourceItemID int64, versionID int64, title string) (SplitVersionResult, error)
}

// WebhookIngestRequest accepts either Goby's native targeted ingest payload
// ({library_id, paths}) or Sonarr/Radarr/Lidarr event webhook JSON payloads.
type WebhookIngestRequest struct {
	LibraryID    int64             `json:"library_id,omitempty"`
	Paths        []string          `json:"paths,omitempty"`
	EventType    string            `json:"eventType,omitempty"`
	Movie        *webhookFolderRef `json:"movie,omitempty"`
	MovieFile    *webhookFileRef   `json:"movieFile,omitempty"`
	Series       *webhookPathRef   `json:"series,omitempty"`
	EpisodeFile  *webhookFileRef   `json:"episodeFile,omitempty"`
	EpisodeFiles []webhookFileRef  `json:"episodeFiles,omitempty"`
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

func (h *Handler) requireAdminOrWebhookToken(next adminHandler) http.HandlerFunc {
	adminChecked := h.requireAdmin(next)
	return func(w http.ResponseWriter, r *http.Request) {
		if h.webhookToken != "" {
			if tok, ok := extractWebhookToken(r); ok {
				if subtle.ConstantTimeCompare([]byte(tok), []byte(h.webhookToken)) == 1 {
					next(w, r, identity.Principal{})
					return
				}
			}
		}
		adminChecked(w, r)
	}
}

func extractWebhookToken(r *http.Request) (string, bool) {
	if tok, ok := extractBearerToken(r.Header.Get("Authorization")); ok {
		return tok, true
	}
	for _, hdr := range []string{"X-Webhook-Token", "X-Api-Key"} {
		if tok := strings.TrimSpace(r.Header.Get(hdr)); tok != "" {
			return tok, true
		}
	}
	return "", false
}

func (h *Handler) handleMergeItems(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if h.identityGraph == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "identity graph service unavailable")
		h.audit(w, r, principal, "items.merge", "", http.StatusServiceUnavailable)
		return
	}
	var req MergeItemsRequest
	if err := decodeJSONBody(w, r, &req, false); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid merge request payload")
		h.audit(w, r, principal, "items.merge", "", http.StatusBadRequest)
		return
	}
	if req.TargetItemID <= 0 || len(req.SourceItemIDs) == 0 {
		writeError(w, http.StatusBadRequest, "invalid_request", "target_item_id and non-empty source_item_ids are required")
		h.audit(w, r, principal, "items.merge", "", http.StatusBadRequest)
		return
	}
	target := fmt.Sprintf("item:%d", req.TargetItemID)
	res, err := h.identityGraph.MergeItems(r.Context(), req.TargetItemID, req.SourceItemIDs)
	if err != nil {
		switch {
		case errors.Is(err, ErrIdentityItemNotFound):
			writeError(w, http.StatusNotFound, "not_found", "catalog item not found")
			h.audit(w, r, principal, "items.merge", target, http.StatusNotFound)
		case errors.Is(err, ErrInvalidMergeRequest):
			writeError(w, http.StatusBadRequest, "invalid_merge", "items cannot be merged (must be distinct items of the same library and kind)")
			h.audit(w, r, principal, "items.merge", target, http.StatusBadRequest)
		default:
			writeError(w, http.StatusInternalServerError, "internal_error", "failed to merge items")
			h.audit(w, r, principal, "items.merge", target, http.StatusInternalServerError)
		}
		return
	}
	if res.MergedSourceIDs == nil {
		res.MergedSourceIDs = []int64{}
	}
	writeJSON(w, http.StatusOK, res)
	h.audit(w, r, principal, "items.merge", target, http.StatusOK)
}

func (h *Handler) handleSplitVersion(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if h.identityGraph == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "identity graph service unavailable")
		h.audit(w, r, principal, "items.split", "", http.StatusServiceUnavailable)
		return
	}
	itemID, ok := parsePositiveID(r.PathValue("itemId"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid itemId")
		h.audit(w, r, principal, "items.split", "", http.StatusBadRequest)
		return
	}
	target := fmt.Sprintf("item:%d", itemID)
	var req SplitVersionRequest
	if err := decodeJSONBody(w, r, &req, false); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid split request payload")
		h.audit(w, r, principal, "items.split", target, http.StatusBadRequest)
		return
	}
	if req.VersionID <= 0 {
		writeError(w, http.StatusBadRequest, "invalid_request", "positive version_id is required")
		h.audit(w, r, principal, "items.split", target, http.StatusBadRequest)
		return
	}
	res, err := h.identityGraph.SplitVersion(r.Context(), itemID, req.VersionID, req.Title)
	if err != nil {
		switch {
		case errors.Is(err, ErrIdentityItemNotFound):
			writeError(w, http.StatusNotFound, "not_found", "catalog item or version not found")
			h.audit(w, r, principal, "items.split", target, http.StatusNotFound)
		case errors.Is(err, ErrCannotSplitVersion):
			writeError(w, http.StatusConflict, "cannot_split", "item must have at least two versions to split")
			h.audit(w, r, principal, "items.split", target, http.StatusConflict)
		default:
			writeError(w, http.StatusInternalServerError, "internal_error", "failed to split item version")
			h.audit(w, r, principal, "items.split", target, http.StatusInternalServerError)
		}
		return
	}
	writeJSON(w, http.StatusCreated, res)
	h.audit(w, r, principal, "items.split", target, http.StatusCreated)
}

func (h *Handler) handleWebhookIngest(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if h.jobs == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "job runner unavailable")
		h.audit(w, r, principal, "webhooks.ingest", "", http.StatusServiceUnavailable)
		return
	}
	var req WebhookIngestRequest
	if err := decodeJSONBody(w, r, &req, false); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid webhook payload")
		h.audit(w, r, principal, "webhooks.ingest", "", http.StatusBadRequest)
		return
	}

	rawPaths, err := extractWebhookRawPaths(req)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		h.audit(w, r, principal, "webhooks.ingest", "", http.StatusBadRequest)
		return
	}
	if len(rawPaths) == 0 {
		if strings.EqualFold(strings.TrimSpace(req.EventType), "Test") {
			writeJSON(w, http.StatusAccepted, WebhookIngestResponse{
				JobsEnqueued: 0,
				Prefixes:     []string{},
				LibraryID:    req.LibraryID,
			})
			h.audit(w, r, principal, "webhooks.ingest", "test", http.StatusAccepted)
			return
		}
		writeError(w, http.StatusBadRequest, "invalid_request", "webhook payload contains no ingest paths")
		h.audit(w, r, principal, "webhooks.ingest", "", http.StatusBadRequest)
		return
	}

	var libs []LibrarySummary
	if h.libraries != nil {
		libs, err = h.libraries.ListLibraries(r.Context())
		if err != nil {
			writeError(w, http.StatusInternalServerError, "internal_error", "failed to list libraries")
			h.audit(w, r, principal, "webhooks.ingest", "", http.StatusInternalServerError)
			return
		}
	}

	libraryID, prefixes, statusErr, code, msg := resolveWebhookTarget(req.LibraryID, rawPaths, libs)
	if statusErr != 0 {
		writeError(w, statusErr, code, msg)
		h.audit(w, r, principal, "webhooks.ingest", fmt.Sprintf("library:%d", req.LibraryID), statusErr)
		return
	}

	jobsEnqueued := 0
	for _, pfx := range prefixes {
		resourceKey := fmt.Sprintf("library:%d:prefix:%s", libraryID, pfx)
		_, inserted, err := h.jobs.Enqueue(r.Context(), jobs.EnqueueRequest{
			Kind:        jobs.KindLibraryScan,
			ResourceKey: resourceKey,
			Priority:    50,
			Payload: map[string]any{
				"library_id": libraryID,
				"prefix":     pfx,
			},
		})
		if err != nil {
			writeError(w, http.StatusInternalServerError, "internal_error", "failed to enqueue targeted library scan")
			h.audit(w, r, principal, "webhooks.ingest", fmt.Sprintf("library:%d", libraryID), http.StatusInternalServerError)
			return
		}
		if inserted {
			jobsEnqueued++
		}
	}

	writeJSON(w, http.StatusAccepted, WebhookIngestResponse{
		JobsEnqueued: jobsEnqueued,
		Prefixes:     prefixes,
		LibraryID:    libraryID,
	})
	h.audit(w, r, principal, "webhooks.ingest", fmt.Sprintf("library:%d", libraryID), http.StatusAccepted)
}

func extractWebhookRawPaths(req WebhookIngestRequest) ([]string, error) {
	if len(req.Paths) > 0 {
		out := make([]string, 0, len(req.Paths))
		for _, p := range req.Paths {
			trimmed := strings.TrimSpace(p)
			if err := validateRawWebhookPath(trimmed); err != nil {
				return nil, err
			}
			out = append(out, trimmed)
		}
		return out, nil
	}

	var out []string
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

	// Radarr payload: movie.folderPath + movieFile.relativePath / movieFile.path
	if req.Movie != nil || req.MovieFile != nil {
		base := ""
		if req.Movie != nil {
			base = req.Movie.FolderPath
		}
		if req.MovieFile != nil && strings.TrimSpace(req.MovieFile.Path) != "" {
			p, err := joinChecked("", req.MovieFile.Path)
			if err != nil {
				return nil, err
			}
			out = append(out, p)
		} else if req.MovieFile != nil && strings.TrimSpace(req.MovieFile.RelativePath) != "" {
			p, err := joinChecked(base, req.MovieFile.RelativePath)
			if err != nil {
				return nil, err
			}
			out = append(out, p)
		} else if strings.TrimSpace(base) != "" {
			p, err := joinChecked(base, "")
			if err != nil {
				return nil, err
			}
			out = append(out, p)
		}
	}

	// Sonarr payload: series.path + episodeFile / episodeFiles
	if req.Series != nil || req.EpisodeFile != nil || len(req.EpisodeFiles) > 0 {
		base := ""
		if req.Series != nil {
			base = req.Series.Path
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
					return nil, err
				}
				out = append(out, p)
				added++
			} else if strings.TrimSpace(ef.RelativePath) != "" {
				p, err := joinChecked(base, ef.RelativePath)
				if err != nil {
					return nil, err
				}
				out = append(out, p)
				added++
			}
		}
		if added == 0 && strings.TrimSpace(base) != "" {
			p, err := joinChecked(base, "")
			if err != nil {
				return nil, err
			}
			out = append(out, p)
		}
	}

	// Lidarr payload: artist.path + trackFiles
	if req.Artist != nil || len(req.TrackFiles) > 0 {
		base := ""
		if req.Artist != nil {
			base = req.Artist.Path
		}
		added := 0
		for _, tf := range req.TrackFiles {
			if strings.TrimSpace(tf.Path) != "" {
				p, err := joinChecked("", tf.Path)
				if err != nil {
					return nil, err
				}
				out = append(out, p)
				added++
			} else if strings.TrimSpace(tf.RelativePath) != "" {
				p, err := joinChecked(base, tf.RelativePath)
				if err != nil {
					return nil, err
				}
				out = append(out, p)
				added++
			}
		}
		if added == 0 && strings.TrimSpace(base) != "" {
			p, err := joinChecked(base, "")
			if err != nil {
				return nil, err
			}
			out = append(out, p)
		}
	}

	return out, nil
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

func resolveWebhookTarget(
	requestedLibraryID int64,
	rawPaths []string,
	libs []LibrarySummary,
) (libraryID int64, prefixes []string, statusErr int, errCode string, errMsg string) {
	var selectedLib *LibrarySummary
	if requestedLibraryID > 0 {
		libraryID = requestedLibraryID
		if len(libs) > 0 {
			for i := range libs {
				if libs[i].ID == requestedLibraryID {
					selectedLib = &libs[i]
					break
				}
			}
			if selectedLib == nil {
				return 0, nil, http.StatusNotFound, "not_found", "library not found"
			}
		}
	}

	seen := make(map[string]struct{}, len(rawPaths))
	prefixes = make([]string, 0, len(rawPaths))

	for _, raw := range rawPaths {
		var rel string
		if strings.HasPrefix(raw, "/") {
			cleanAbs := path.Clean(raw)
			if selectedLib != nil {
				root := normalizeLibraryRoot(selectedLib.StorageURI)
				stripped, ok := stripLibraryRoot(cleanAbs, root)
				if !ok {
					return 0, nil, http.StatusBadRequest, "invalid_request", "path does not reside under target library storage_uri"
				}
				rel = stripped
			} else {
				matchedLib, stripped, ok := matchLibraryByAbsPath(libs, cleanAbs)
				if !ok {
					return 0, nil, http.StatusNotFound, "not_found", "no configured library matches webhook path"
				}
				if libraryID == 0 {
					libraryID = matchedLib.ID
					selectedLib = matchedLib
				} else if libraryID != matchedLib.ID {
					return 0, nil, http.StatusBadRequest, "invalid_request", "webhook paths must target a single library"
				}
				rel = stripped
			}
		} else {
			if libraryID <= 0 {
				return 0, nil, http.StatusBadRequest, "invalid_request", "library_id is required for relative paths"
			}
			rel = raw
		}

		cleanRel, err := storage.CleanRelPath(rel)
		if err != nil {
			return 0, nil, http.StatusBadRequest, "invalid_request", "invalid target ingest path"
		}
		pfx := targetPrefixFromRel(cleanRel)
		if _, dup := seen[pfx]; dup {
			continue
		}
		seen[pfx] = struct{}{}
		prefixes = append(prefixes, pfx)
	}

	if libraryID <= 0 || len(prefixes) == 0 {
		return 0, nil, http.StatusBadRequest, "invalid_request", "no valid target prefixes resolved"
	}
	sort.Strings(prefixes)
	return libraryID, prefixes, 0, "", ""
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
