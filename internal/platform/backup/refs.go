package backup

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/moooyo/goby/internal/platform/blob"
)

const (
	// BackupModeFull identifies a self-contained snapshot archive that includes
	// both persistent PostgreSQL tables and referenced CAS blobs.
	BackupModeFull = "full"

	// BackupModeMetadataOnly identifies a metadata-only snapshot archive that
	// exports PostgreSQL tables without embedding CAS blobs.
	BackupModeMetadataOnly = "metadata_only"

	// DatasetGenerationKeyKind is the row key in goby_security_key_rings storing
	// the cluster-wide transactional dataset generation rotated on every Restore.
	DatasetGenerationKeyKind = "dataset_generation"

	// Named remediations for missing rebuildable derived artifacts.
	RemediationRebuildMediaIndex       = "rebuild_media_index"
	RemediationRebuildTrickplay        = "rebuild_trickplay"
	RemediationExtractEmbeddedSubtitle = "extract_embedded_subtitle"
	RemediationExtractMediaAttachments = "extract_media_attachments"
)

var (
	// ErrIncompleteBackup is returned when a full backup export cannot capture
	// one or more required (non-reproducible) referenced blobs.
	ErrIncompleteBackup = errors.New("backup: incomplete full export: missing required blobs")

	// ErrMissingRequiredBlobs is returned during verification or restore when
	// one or more required blobs referenced by the database snapshot are absent.
	ErrMissingRequiredBlobs = errors.New("restore: missing required referenced blobs")
)

// BackupMissingBlob explicitly records a rebuildable derived blob that was
// absent during export or restore along with its named remediation obligation.
type BackupMissingBlob struct {
	Key         string   `json:"key"`
	Sources     []string `json:"sources,omitempty"`
	Remediation string   `json:"remediation"`
}

type blobRefSummary struct {
	Key         string
	Required    bool
	Sources     []string
	Remediation string
}

type blobRefEntry struct {
	required     bool
	sources      map[string]struct{}
	remediations map[string]struct{}
}

type blobRefAccumulator struct {
	byKey map[string]*blobRefEntry
}

func newBlobRefAccumulator() *blobRefAccumulator {
	return &blobRefAccumulator{
		byKey: make(map[string]*blobRefEntry),
	}
}

func (a *blobRefAccumulator) add(key, source string, required bool, remediation string) {
	if !blob.IsValidKey(key) {
		return
	}
	e := a.byKey[key]
	if e == nil {
		e = &blobRefEntry{
			sources:      make(map[string]struct{}),
			remediations: make(map[string]struct{}),
		}
		a.byKey[key] = e
	}
	if required {
		e.required = true
	}
	if source != "" {
		e.sources[source] = struct{}{}
	}
	if remediation != "" {
		e.remediations[remediation] = struct{}{}
	}
}

func (a *blobRefAccumulator) extractFromTableRow(table string, rawRow []byte) error {
	switch table {
	case "catalog_metadata":
		var row struct {
			Artwork map[string]any `json:"artwork"`
		}
		if err := json.Unmarshal(rawRow, &row); err != nil {
			return err
		}
		for slot, val := range row.Artwork {
			if key, ok := val.(string); ok {
				a.add(key, "catalog_metadata.artwork:"+slot, true, "")
			}
		}

	case "entities":
		var row struct {
			ImageBlobKey string `json:"image_blob_key"`
		}
		if err := json.Unmarshal(rawRow, &row); err != nil {
			return err
		}
		a.add(row.ImageBlobKey, "entities.image_blob_key", true, "")

	case "collections":
		var row struct {
			PosterBlobKey string `json:"poster_blob_key"`
		}
		if err := json.Unmarshal(rawRow, &row); err != nil {
			return err
		}
		a.add(row.PosterBlobKey, "collections.poster_blob_key", true, "")

	case "media_streams":
		var row struct {
			BlobKey    string `json:"blob_key"`
			IsExternal bool   `json:"is_external"`
		}
		if err := json.Unmarshal(rawRow, &row); err != nil {
			return err
		}
		if row.IsExternal {
			a.add(row.BlobKey, "media_streams.external_subtitle", true, "")
		} else {
			a.add(row.BlobKey, "media_streams.embedded_subtitle", false, RemediationExtractEmbeddedSubtitle)
		}

	case "media_attachments":
		var row struct {
			Filename string `json:"filename"`
			MimeType string `json:"mime_type"`
			BlobKey  string `json:"blob_key"`
		}
		if err := json.Unmarshal(rawRow, &row); err != nil {
			return err
		}
		if strings.EqualFold(row.Filename, "trickplay.bif") || strings.EqualFold(row.MimeType, "application/x-bif") {
			a.add(row.BlobKey, "media_attachments.trickplay", false, RemediationRebuildTrickplay)
		} else {
			a.add(row.BlobKey, "media_attachments.attachment", false, RemediationExtractMediaAttachments)
		}

	case "media_assets":
		var row struct {
			IndexBlobKey string `json:"index_blob_key"`
		}
		if err := json.Unmarshal(rawRow, &row); err != nil {
			return err
		}
		a.add(row.IndexBlobKey, "media_assets.index_blob_key", false, RemediationRebuildMediaIndex)
	}
	return nil
}

func (a *blobRefAccumulator) summaries() []blobRefSummary {
	if len(a.byKey) == 0 {
		return nil
	}
	keys := make([]string, 0, len(a.byKey))
	for k := range a.byKey {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	out := make([]blobRefSummary, 0, len(keys))
	for _, k := range keys {
		e := a.byKey[k]
		sources := make([]string, 0, len(e.sources))
		for s := range e.sources {
			sources = append(sources, s)
		}
		slices.Sort(sources)

		remediation := ""
		if !e.required && len(e.remediations) > 0 {
			rems := make([]string, 0, len(e.remediations))
			for r := range e.remediations {
				rems = append(rems, r)
			}
			slices.Sort(rems)
			remediation = strings.Join(rems, ",")
		}
		out = append(out, blobRefSummary{
			Key:         k,
			Required:    e.required,
			Sources:     sources,
			Remediation: remediation,
		})
	}
	return out
}

const backupPersistentBlobRefsQuery = `
	SELECT source, key, required, remediation FROM (
		SELECT 'catalog_metadata.artwork:' || kv.key AS source,
		       kv.value AS key,
		       TRUE AS required,
		       '' AS remediation
		FROM catalog_metadata, jsonb_each_text(artwork) AS kv(key, value)
		UNION ALL
		SELECT 'entities.image_blob_key' AS source,
		       image_blob_key AS key,
		       TRUE AS required,
		       '' AS remediation
		FROM entities
		WHERE image_blob_key <> ''
		UNION ALL
		SELECT 'collections.poster_blob_key' AS source,
		       poster_blob_key AS key,
		       TRUE AS required,
		       '' AS remediation
		FROM collections
		WHERE poster_blob_key <> ''
		UNION ALL
		SELECT CASE WHEN is_external THEN 'media_streams.external_subtitle' ELSE 'media_streams.embedded_subtitle' END AS source,
		       blob_key AS key,
		       is_external AS required,
		       CASE WHEN is_external THEN '' ELSE 'extract_embedded_subtitle' END AS remediation
		FROM media_streams
		WHERE blob_key <> ''
		UNION ALL
		SELECT CASE
		           WHEN lower(filename) = 'trickplay.bif' OR lower(mime_type) = 'application/x-bif'
		           THEN 'media_attachments.trickplay'
		           ELSE 'media_attachments.attachment'
		       END AS source,
		       blob_key AS key,
		       FALSE AS required,
		       CASE
		           WHEN lower(filename) = 'trickplay.bif' OR lower(mime_type) = 'application/x-bif'
		           THEN 'rebuild_trickplay'
		           ELSE 'extract_media_attachments'
		       END AS remediation
		FROM media_attachments
		WHERE blob_key <> ''
		UNION ALL
		SELECT 'media_assets.index_blob_key' AS source,
		       index_blob_key AS key,
		       FALSE AS required,
		       'rebuild_media_index' AS remediation
		FROM media_assets
		WHERE index_blob_key <> ''
	) refs
	WHERE key <> ''
`

func queryBackupBlobRefsTx(ctx context.Context, tx pgx.Tx) ([]blobRefSummary, error) {
	rows, err := tx.Query(ctx, backupPersistentBlobRefsQuery)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	acc := newBlobRefAccumulator()
	for rows.Next() {
		var (
			source      string
			key         string
			required    bool
			remediation string
		)
		if err := rows.Scan(&source, &key, &required, &remediation); err != nil {
			return nil, err
		}
		acc.add(key, source, required, remediation)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return acc.summaries(), nil
}

func formatDatasetGeneration(epoch int32, key []byte) string {
	if epoch <= 0 || len(key) == 0 {
		return ""
	}
	return fmt.Sprintf("g%d-%s", epoch, hex.EncodeToString(key))
}

func parseDatasetGenerationEpoch(gen string) int32 {
	gen = strings.TrimSpace(gen)
	if !strings.HasPrefix(gen, "g") {
		return 0
	}
	dash := strings.IndexByte(gen, '-')
	if dash <= 1 || dash == len(gen)-1 {
		return 0
	}
	v, err := strconv.ParseInt(gen[1:dash], 10, 32)
	if err != nil || v <= 0 {
		return 0
	}
	return int32(v)
}

func nextDatasetGenerationEpoch(prevEpoch, restoredEpoch, manifestEpoch int32) int32 {
	nextEpoch := max(prevEpoch, restoredEpoch, manifestEpoch) + 1
	if nextEpoch <= 0 {
		return 1
	}
	return nextEpoch
}

func loadDatasetGenerationRow(ctx context.Context, q interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}) (int32, string, error) {
	exists, err := pgTableExists(ctx, q, "goby_security_key_rings")
	if err != nil {
		return 0, "", err
	}
	if !exists {
		return 0, "", nil
	}
	var (
		epoch int32
		key   []byte
	)
	err = q.QueryRow(ctx, `
		SELECT active_epoch, active_key
		FROM goby_security_key_rings
		WHERE kind = $1
	`, DatasetGenerationKeyKind).Scan(&epoch, &key)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, "", nil
		}
		return 0, "", err
	}
	return epoch, formatDatasetGeneration(epoch, key), nil
}

// LoadDatasetGeneration returns the current transactional dataset generation
// identifier persisted in PostgreSQL, initializing a fresh non-empty generation
// via INSERT ... ON CONFLICT DO NOTHING on a brand-new database that does not
// yet have one. Safe to call concurrently from multiple starting replicas.
func LoadDatasetGeneration(ctx context.Context, pool *pgxpool.Pool) (string, error) {
	if pool == nil {
		return "", errors.New("backup: nil postgres pool")
	}
	_, gen, err := loadDatasetGenerationRow(ctx, pool)
	if err != nil {
		return "", err
	}
	if gen != "" {
		return gen, nil
	}
	if err := ensureSecurityKeyRingsSchema(ctx, pool); err != nil {
		return "", fmt.Errorf("backup: ensure goby_security_key_rings for dataset generation: %w", err)
	}
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("backup: generate initial dataset generation id: %w", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO goby_security_key_rings (kind, active_epoch, active_key, updated_at)
		VALUES ($1, 1, $2, now())
		ON CONFLICT (kind) DO NOTHING
	`, DatasetGenerationKeyKind, raw[:]); err != nil {
		return "", fmt.Errorf("backup: seed initial dataset generation: %w", err)
	}
	_, gen, err = loadDatasetGenerationRow(ctx, pool)
	if err != nil {
		return "", err
	}
	if gen == "" {
		return "", errors.New("backup: dataset generation remained empty after initialization")
	}
	return gen, nil
}

// assignFreshDatasetGenerationTx allocates and persists a brand-new dataset
// generation token inside the Restore commit transaction so every replica
// detects the restore and invalidates obsolete search indexes and delivery
// namespaces.
func assignFreshDatasetGenerationTx(ctx context.Context, tx pgx.Tx, prevEpoch int32, manifestGen string) (string, error) {
	restoredEpoch, _, err := loadDatasetGenerationRow(ctx, tx)
	if err != nil {
		return "", fmt.Errorf("restore: load restored dataset generation: %w", err)
	}
	manifestEpoch := parseDatasetGenerationEpoch(manifestGen)
	nextEpoch := nextDatasetGenerationEpoch(prevEpoch, restoredEpoch, manifestEpoch)
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("restore: generate dataset generation id: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO goby_security_key_rings (kind, active_epoch, active_key, previous_epoch, previous_key, updated_at)
		VALUES ($1, $2, $3, NULL, NULL, now())
		ON CONFLICT (kind) DO UPDATE SET
			active_epoch   = EXCLUDED.active_epoch,
			active_key     = EXCLUDED.active_key,
			previous_epoch = NULL,
			previous_key   = NULL,
			updated_at     = now()
	`, DatasetGenerationKeyKind, nextEpoch, raw[:]); err != nil {
		return "", fmt.Errorf("restore: persist dataset generation: %w", err)
	}
	return formatDatasetGeneration(nextEpoch, raw[:]), nil
}
