package backup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/moooyo/goby/internal/platform/blob"
)

const (
	// Existing distributed job kinds consumed by internal/core/jobs/handlers.
	restoreJobKindSubtitleExtract = "subtitle_extract"
	restoreJobKindBuildMediaIndex = "build_media_index"
	restoreJobKindMediaAnalysis   = "media_analysis"

	// Priorities aligned with internal/core/ingest and background analysis workers.
	restorePrioritySubtitleExtract int16 = 120
	restorePriorityBuildMediaIndex int16 = 130
	restorePriorityMediaAnalysis   int16 = 140

	restoreDefaultJobMaxAttempts = 5
	maxRestoreJobBatchRows       = 4096

	restoreEnqueueJobsBatchSQL = `
		INSERT INTO jobs (kind, resource_key, priority, payload, max_attempts, run_after)
		SELECT k, rk, p, pl::jsonb, ma, now()
		FROM unnest($1::text[], $2::text[], $3::smallint[], $4::text[], $5::integer[])
		     AS t(k, rk, p, pl, ma)
		ON CONFLICT (kind, resource_key) WHERE state = 'queued'
		DO NOTHING`
)

// RestoreScheduledJob summarizes one durable background rebuild job persisted
// in the PostgreSQL jobs table during Restore.
type RestoreScheduledJob struct {
	Kind         string   `json:"kind"`
	ResourceKey  string   `json:"resource_key"`
	AssetID      int64    `json:"asset_id"`
	Remediations []string `json:"remediations,omitempty"`
}

type restoreBuildMediaIndexPayload struct {
	RestoreRequired bool   `json:"restore_required"`
	LibraryID       int64  `json:"library_id"`
	AssetID         int64  `json:"asset_id"`
	RelPath         string `json:"rel_path"`
	MediaRevision   int32  `json:"media_revision"`
}

type restoreMediaAnalysisPayload struct {
	MediaRevision   int32  `json:"media_revision"`
	RestoreRequired bool   `json:"restore_required"`
	AssetID         int64  `json:"asset_id"`
	LibraryID       int64  `json:"library_id,omitempty"`
	RelPath         string `json:"rel_path,omitempty"`
}

type restoreSubtitleExtractPayload struct {
	RestoreRequired       bool     `json:"restore_required"`
	LibraryID             int64    `json:"library_id"`
	ItemID                int64    `json:"item_id,omitempty"`
	AssetID               int64    `json:"asset_id,omitempty"`
	RelPath               string   `json:"rel_path"`
	MediaRevision         int32    `json:"media_revision"`
	EmbeddedStreamIndices []int    `json:"embedded_stream_indices,omitempty"`
	RequiredAttachments   []string `json:"required_attachments,omitempty"`
}

type restoreIndexObligation struct {
	AssetID       int64
	LibraryID     int64
	RelPath       string
	MediaRevision int32
	BlobKey       string
}

type restoreTrickplayObligation struct {
	AssetID       int64
	LibraryID     int64
	RelPath       string
	MediaRevision int32
	BlobKey       string
}

type restoreEmbeddedSubObligation struct {
	AssetID       int64
	LibraryID     int64
	ItemID        int64
	RelPath       string
	MediaRevision int32
	StreamIndex   int
	BlobKey       string
}

type restoreAttachmentObligation struct {
	Filename      string
	AssetID       int64
	LibraryID     int64
	ItemID        int64
	RelPath       string
	MediaRevision int32
	BlobKey       string
}

type restoreRebuildObligationRows struct {
	MediaIndexes     []restoreIndexObligation
	Trickplays       []restoreTrickplayObligation
	EmbeddedSubs     []restoreEmbeddedSubObligation
	MediaAttachments []restoreAttachmentObligation
}

type restoreJobSpec struct {
	Kind        string
	ResourceKey string
	Priority    int16
	PayloadJSON string
	MaxAttempts int
	Summary     RestoreScheduledJob
}

type restorePGExecer interface {
	Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error)
}

func formatAssetRevisionResourceKey(assetID int64, mediaRevision int32) string {
	return fmt.Sprintf("asset:%d:rev:%d", assetID, mediaRevision)
}

func planRestoreRebuildJobs(missing []BackupMissingBlob, rows restoreRebuildObligationRows) ([]restoreJobSpec, []RestoreScheduledJob, error) {
	if len(missing) == 0 {
		return nil, nil, nil
	}

	missingSet := make(map[string]struct{}, len(missing))
	for _, mb := range missing {
		if !blob.IsValidKey(mb.Key) {
			return nil, nil, fmt.Errorf("restore: invalid missing rebuildable blob key %q", mb.Key)
		}
		missingSet[mb.Key] = struct{}{}
	}
	coveredKeys := make(map[string]struct{}, len(missingSet))

	// 1. Merge embedded subtitle + non-trickplay attachment obligations per asset
	//    so both map cleanly onto one deduplicated subtitle_extract job.
	type subExtractAcc struct {
		assetID        int64
		libraryID      int64
		itemID         int64
		relPath        string
		mediaRevision  int32
		streamIndexSet map[int]struct{}
		attachments    []string
		hasEmbeddedSub bool
	}
	subByAsset := make(map[int64]*subExtractAcc)
	ensureSubAcc := func(assetID, libraryID, itemID int64, relPath string, mediaRevision int32) *subExtractAcc {
		acc := subByAsset[assetID]
		if acc == nil {
			acc = &subExtractAcc{
				assetID:        assetID,
				libraryID:      libraryID,
				itemID:         itemID,
				relPath:        relPath,
				mediaRevision:  mediaRevision,
				streamIndexSet: make(map[int]struct{}),
			}
			subByAsset[assetID] = acc
			return acc
		}
		if acc.itemID <= 0 && itemID > 0 {
			acc.itemID = itemID
		}
		if acc.libraryID <= 0 && libraryID > 0 {
			acc.libraryID = libraryID
		}
		if acc.relPath == "" && relPath != "" {
			acc.relPath = relPath
		}
		if acc.mediaRevision == 0 && mediaRevision != 0 {
			acc.mediaRevision = mediaRevision
		}
		return acc
	}

	for _, row := range rows.EmbeddedSubs {
		if _, ok := missingSet[row.BlobKey]; !ok {
			continue
		}
		if row.AssetID <= 0 {
			return nil, nil, fmt.Errorf("restore: embedded subtitle obligation for blob %s has invalid asset_id %d", row.BlobKey, row.AssetID)
		}
		coveredKeys[row.BlobKey] = struct{}{}
		acc := ensureSubAcc(row.AssetID, row.LibraryID, row.ItemID, row.RelPath, row.MediaRevision)
		acc.streamIndexSet[row.StreamIndex] = struct{}{}
		acc.hasEmbeddedSub = true
	}

	for _, row := range rows.MediaAttachments {
		if _, ok := missingSet[row.BlobKey]; !ok {
			continue
		}
		if row.AssetID <= 0 {
			return nil, nil, fmt.Errorf("restore: attachment obligation for blob %s has invalid asset_id %d", row.BlobKey, row.AssetID)
		}
		coveredKeys[row.BlobKey] = struct{}{}
		acc := ensureSubAcc(row.AssetID, row.LibraryID, row.ItemID, row.RelPath, row.MediaRevision)
		if strings.TrimSpace(row.Filename) == "" {
			return nil, nil, fmt.Errorf("restore: missing attachment name for asset %d", row.AssetID)
		}
		acc.attachments = append(acc.attachments, row.Filename)
	}

	// 2. Deduplicate build_media_index obligations per asset.
	indexByAsset := make(map[int64]restoreIndexObligation)
	for _, row := range rows.MediaIndexes {
		if _, ok := missingSet[row.BlobKey]; !ok {
			continue
		}
		if row.AssetID <= 0 {
			return nil, nil, fmt.Errorf("restore: media index obligation for blob %s has invalid asset_id %d", row.BlobKey, row.AssetID)
		}
		coveredKeys[row.BlobKey] = struct{}{}
		if _, exists := indexByAsset[row.AssetID]; !exists {
			indexByAsset[row.AssetID] = row
		}
	}

	// 3. Deduplicate media_analysis (trickplay BIF) obligations per asset.
	trickplayByAsset := make(map[int64]restoreTrickplayObligation)
	for _, row := range rows.Trickplays {
		if _, ok := missingSet[row.BlobKey]; !ok {
			continue
		}
		if row.AssetID <= 0 {
			return nil, nil, fmt.Errorf("restore: trickplay obligation for blob %s has invalid asset_id %d", row.BlobKey, row.AssetID)
		}
		coveredKeys[row.BlobKey] = struct{}{}
		if _, exists := trickplayByAsset[row.AssetID]; !exists {
			trickplayByAsset[row.AssetID] = row
		}
	}

	// Enforce zero dropped obligations: every missing rebuildable blob key must
	// resolve to at least one scheduled rebuild job.
	if len(coveredKeys) != len(missingSet) {
		var uncovered []string
		for k := range missingSet {
			if _, ok := coveredKeys[k]; !ok {
				uncovered = append(uncovered, k)
			}
		}
		slices.Sort(uncovered)
		return nil, nil, fmt.Errorf("restore: missing rebuildable blobs have no resolvable rebuild job target: %s", strings.Join(uncovered, ", "))
	}

	specs := make([]restoreJobSpec, 0, len(subByAsset)+len(indexByAsset)+len(trickplayByAsset))

	// Emit subtitle_extract jobs ordered by asset_id ASC.
	subAssetIDs := make([]int64, 0, len(subByAsset))
	for id := range subByAsset {
		subAssetIDs = append(subAssetIDs, id)
	}
	slices.Sort(subAssetIDs)
	for _, assetID := range subAssetIDs {
		acc := subByAsset[assetID]
		var indices []int
		if len(acc.streamIndexSet) > 0 {
			indices = make([]int, 0, len(acc.streamIndexSet))
			for idx := range acc.streamIndexSet {
				indices = append(indices, idx)
			}
			slices.Sort(indices)
		}
		remediations := make([]string, 0, 2)
		if acc.hasEmbeddedSub {
			remediations = append(remediations, RemediationExtractEmbeddedSubtitle)
		}
		if len(acc.attachments) > 0 {
			slices.Sort(acc.attachments)
			remediations = append(remediations, RemediationExtractMediaAttachments)
		}
		slices.Sort(remediations)

		raw, err := json.Marshal(restoreSubtitleExtractPayload{
			RestoreRequired:       true,
			LibraryID:             acc.libraryID,
			ItemID:                acc.itemID,
			AssetID:               acc.assetID,
			RelPath:               acc.relPath,
			MediaRevision:         acc.mediaRevision,
			EmbeddedStreamIndices: indices,
			RequiredAttachments:   slices.Compact(acc.attachments),
		})
		if err != nil {
			return nil, nil, fmt.Errorf("restore: marshal subtitle_extract payload for asset %d: %w", assetID, err)
		}
		resKey := formatAssetRevisionResourceKey(acc.assetID, acc.mediaRevision)
		summary := RestoreScheduledJob{
			Kind:         restoreJobKindSubtitleExtract,
			ResourceKey:  resKey,
			AssetID:      acc.assetID,
			Remediations: remediations,
		}
		specs = append(specs, restoreJobSpec{
			Kind:        restoreJobKindSubtitleExtract,
			ResourceKey: resKey,
			Priority:    restorePrioritySubtitleExtract,
			PayloadJSON: string(raw),
			MaxAttempts: restoreDefaultJobMaxAttempts,
			Summary:     summary,
		})
	}

	// Emit build_media_index jobs ordered by asset_id ASC.
	indexAssetIDs := make([]int64, 0, len(indexByAsset))
	for id := range indexByAsset {
		indexAssetIDs = append(indexAssetIDs, id)
	}
	slices.Sort(indexAssetIDs)
	for _, assetID := range indexAssetIDs {
		row := indexByAsset[assetID]
		raw, err := json.Marshal(restoreBuildMediaIndexPayload{
			RestoreRequired: true,
			LibraryID:       row.LibraryID,
			AssetID:         row.AssetID,
			RelPath:         row.RelPath,
			MediaRevision:   row.MediaRevision,
		})
		if err != nil {
			return nil, nil, fmt.Errorf("restore: marshal build_media_index payload for asset %d: %w", assetID, err)
		}
		resKey := formatAssetRevisionResourceKey(row.AssetID, row.MediaRevision)
		summary := RestoreScheduledJob{
			Kind:         restoreJobKindBuildMediaIndex,
			ResourceKey:  resKey,
			AssetID:      row.AssetID,
			Remediations: []string{RemediationRebuildMediaIndex},
		}
		specs = append(specs, restoreJobSpec{
			Kind:        restoreJobKindBuildMediaIndex,
			ResourceKey: resKey,
			Priority:    restorePriorityBuildMediaIndex,
			PayloadJSON: string(raw),
			MaxAttempts: restoreDefaultJobMaxAttempts,
			Summary:     summary,
		})
	}

	// Emit media_analysis (trickplay BIF) jobs ordered by asset_id ASC.
	trickplayAssetIDs := make([]int64, 0, len(trickplayByAsset))
	for id := range trickplayByAsset {
		trickplayAssetIDs = append(trickplayAssetIDs, id)
	}
	slices.Sort(trickplayAssetIDs)
	for _, assetID := range trickplayAssetIDs {
		row := trickplayByAsset[assetID]
		raw, err := json.Marshal(restoreMediaAnalysisPayload{
			MediaRevision:   row.MediaRevision,
			RestoreRequired: true,
			AssetID:         row.AssetID,
			LibraryID:       row.LibraryID,
			RelPath:         row.RelPath,
		})
		if err != nil {
			return nil, nil, fmt.Errorf("restore: marshal media_analysis payload for asset %d: %w", assetID, err)
		}
		resKey := formatAssetRevisionResourceKey(row.AssetID, row.MediaRevision)
		summary := RestoreScheduledJob{
			Kind:         restoreJobKindMediaAnalysis,
			ResourceKey:  resKey,
			AssetID:      row.AssetID,
			Remediations: []string{RemediationRebuildTrickplay},
		}
		specs = append(specs, restoreJobSpec{
			Kind:        restoreJobKindMediaAnalysis,
			ResourceKey: resKey,
			Priority:    restorePriorityMediaAnalysis,
			PayloadJSON: string(raw),
			MaxAttempts: restoreDefaultJobMaxAttempts,
			Summary:     summary,
		})
	}

	summaries := make([]RestoreScheduledJob, len(specs))
	for i, sp := range specs {
		summaries[i] = sp.Summary
	}
	return specs, summaries, nil
}

func queryRestoreRebuildObligationsTx(ctx context.Context, tx pgx.Tx, missingKeys []string) (restoreRebuildObligationRows, error) {
	var out restoreRebuildObligationRows
	if len(missingKeys) == 0 {
		return out, nil
	}

	// 1. Missing precomputed CMAF media indexes.
	idxRows, err := tx.Query(ctx, `
		SELECT a.id, a.library_id, a.rel_path, a.media_revision, a.index_blob_key
		FROM media_assets a
		WHERE a.index_blob_key = ANY($1::text[])
		ORDER BY a.id ASC
	`, missingKeys)
	if err != nil {
		return out, fmt.Errorf("restore: query missing media index obligations: %w", err)
	}
	for idxRows.Next() {
		var r restoreIndexObligation
		if err := idxRows.Scan(&r.AssetID, &r.LibraryID, &r.RelPath, &r.MediaRevision, &r.BlobKey); err != nil {
			idxRows.Close()
			return out, fmt.Errorf("restore: scan media index obligation: %w", err)
		}
		out.MediaIndexes = append(out.MediaIndexes, r)
	}
	idxRows.Close()
	if err := idxRows.Err(); err != nil {
		return out, fmt.Errorf("restore: iterate media index obligations: %w", err)
	}

	// 2. Missing trickplay BIF attachments.
	bifRows, err := tx.Query(ctx, `
		SELECT DISTINCT a.id, a.library_id, a.rel_path, a.media_revision, att.blob_key
		FROM media_attachments att
		JOIN media_assets a ON a.id = att.asset_id
		WHERE att.blob_key = ANY($1::text[])
		  AND (lower(att.filename) = 'trickplay.bif' OR lower(att.mime_type) = 'application/x-bif')
		ORDER BY a.id ASC, att.blob_key ASC
	`, missingKeys)
	if err != nil {
		return out, fmt.Errorf("restore: query missing trickplay obligations: %w", err)
	}
	for bifRows.Next() {
		var r restoreTrickplayObligation
		if err := bifRows.Scan(&r.AssetID, &r.LibraryID, &r.RelPath, &r.MediaRevision, &r.BlobKey); err != nil {
			bifRows.Close()
			return out, fmt.Errorf("restore: scan trickplay obligation: %w", err)
		}
		out.Trickplays = append(out.Trickplays, r)
	}
	bifRows.Close()
	if err := bifRows.Err(); err != nil {
		return out, fmt.Errorf("restore: iterate trickplay obligations: %w", err)
	}

	// 3. Missing embedded subtitle blobs.
	subRows, err := tx.Query(ctx, `
		SELECT a.id, a.library_id, COALESCE(mv.item_id, 0), a.rel_path, a.media_revision, s.stream_index, s.blob_key
		FROM media_streams s
		JOIN media_assets a ON a.id = s.asset_id
		LEFT JOIN media_versions mv ON mv.id = a.version_id
		WHERE s.blob_key = ANY($1::text[])
		  AND NOT s.is_external
		ORDER BY a.id ASC, s.stream_index ASC
	`, missingKeys)
	if err != nil {
		return out, fmt.Errorf("restore: query missing embedded subtitle obligations: %w", err)
	}
	for subRows.Next() {
		var r restoreEmbeddedSubObligation
		if err := subRows.Scan(&r.AssetID, &r.LibraryID, &r.ItemID, &r.RelPath, &r.MediaRevision, &r.StreamIndex, &r.BlobKey); err != nil {
			subRows.Close()
			return out, fmt.Errorf("restore: scan embedded subtitle obligation: %w", err)
		}
		out.EmbeddedSubs = append(out.EmbeddedSubs, r)
	}
	subRows.Close()
	if err := subRows.Err(); err != nil {
		return out, fmt.Errorf("restore: iterate embedded subtitle obligations: %w", err)
	}

	// 4. Missing non-trickplay media attachments (e.g., embedded fonts).
	attRows, err := tx.Query(ctx, `
		SELECT DISTINCT a.id, a.library_id, COALESCE(mv.item_id, 0), a.rel_path, a.media_revision, att.blob_key, att.filename
		FROM media_attachments att
		JOIN media_assets a ON a.id = att.asset_id
		LEFT JOIN media_versions mv ON mv.id = a.version_id
		WHERE att.blob_key = ANY($1::text[])
		  AND NOT (lower(att.filename) = 'trickplay.bif' OR lower(att.mime_type) = 'application/x-bif')
		ORDER BY a.id ASC, att.blob_key ASC
	`, missingKeys)
	if err != nil {
		return out, fmt.Errorf("restore: query missing media attachment obligations: %w", err)
	}
	for attRows.Next() {
		var r restoreAttachmentObligation
		if err := attRows.Scan(&r.AssetID, &r.LibraryID, &r.ItemID, &r.RelPath, &r.MediaRevision, &r.BlobKey, &r.Filename); err != nil {
			attRows.Close()
			return out, fmt.Errorf("restore: scan media attachment obligation: %w", err)
		}
		out.MediaAttachments = append(out.MediaAttachments, r)
	}
	attRows.Close()
	if err := attRows.Err(); err != nil {
		return out, fmt.Errorf("restore: iterate media attachment obligations: %w", err)
	}

	return out, nil
}

func enqueueRestoreRebuildJobsExec(ctx context.Context, execer restorePGExecer, specs []restoreJobSpec) (int, error) {
	if len(specs) == 0 {
		return 0, nil
	}
	if execer == nil {
		return 0, errors.New("restore: nil pg execer for rebuild job enqueue")
	}

	kinds := make([]string, len(specs))
	keys := make([]string, len(specs))
	prios := make([]int16, len(specs))
	payloads := make([]string, len(specs))
	maxAtts := make([]int, len(specs))
	for i, sp := range specs {
		if sp.Kind == "" || sp.ResourceKey == "" {
			return 0, fmt.Errorf("restore: rebuild job %d missing kind or resource_key", i)
		}
		if sp.PayloadJSON == "" || !json.Valid([]byte(sp.PayloadJSON)) {
			return 0, fmt.Errorf("restore: rebuild job %s/%s has invalid JSON payload", sp.Kind, sp.ResourceKey)
		}
		maxAtt := sp.MaxAttempts
		if maxAtt <= 0 {
			maxAtt = restoreDefaultJobMaxAttempts
		}
		kinds[i] = sp.Kind
		keys[i] = sp.ResourceKey
		prios[i] = sp.Priority
		payloads[i] = sp.PayloadJSON
		maxAtts[i] = maxAtt
	}

	totalInserted := 0
	for start := 0; start < len(specs); start += maxRestoreJobBatchRows {
		end := min(start+maxRestoreJobBatchRows, len(specs))
		tag, err := execer.Exec(ctx, restoreEnqueueJobsBatchSQL,
			kinds[start:end],
			keys[start:end],
			prios[start:end],
			payloads[start:end],
			maxAtts[start:end],
		)
		if err != nil {
			return totalInserted, fmt.Errorf("restore: enqueue rebuild jobs batch: %w", err)
		}
		totalInserted += int(tag.RowsAffected())
	}
	if totalInserted != len(specs) {
		return totalInserted, fmt.Errorf("restore: enqueued %d rebuild jobs, want %d", totalInserted, len(specs))
	}
	return totalInserted, nil
}

func scheduleRestoreRebuildJobsTx(ctx context.Context, tx pgx.Tx, missing []BackupMissingBlob) ([]RestoreScheduledJob, error) {
	if len(missing) == 0 {
		return nil, nil
	}
	missingKeys := make([]string, 0, len(missing))
	seen := make(map[string]struct{}, len(missing))
	for _, mb := range missing {
		if _, dup := seen[mb.Key]; dup {
			continue
		}
		seen[mb.Key] = struct{}{}
		missingKeys = append(missingKeys, mb.Key)
	}
	slices.Sort(missingKeys)

	rows, err := queryRestoreRebuildObligationsTx(ctx, tx, missingKeys)
	if err != nil {
		return nil, err
	}
	specs, summaries, err := planRestoreRebuildJobs(missing, rows)
	if err != nil {
		return nil, err
	}
	if _, err := enqueueRestoreRebuildJobsExec(ctx, tx, specs); err != nil {
		return nil, err
	}
	return summaries, nil
}
