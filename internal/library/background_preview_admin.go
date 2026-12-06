package library

import (
	"context"
	"errors"
	"strconv"

	"github.com/jackc/pgx/v5"
	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/systemevents"
)

const backgroundDetailColumns = `i.id,i.library_id,i.name,COALESCE(settings.revision,0)::text,` + introSourceRevisionSQL + `,
 COALESCE((i.media->>'DurationTicks')::bigint,0),settings.manual_start_ticks,
 COALESCE(queue.state,'missing'),COALESCE(queue.requested_revision,0)::text,COALESCE(queue.completed_revision,0)::text,
 COALESCE(queue.run_id,''),COALESCE(queue.reused,false),COALESCE(queue.error_code,''),queue.requested_at,queue.started_at,queue.finished_at`
const backgroundDetailJoins = ` LEFT JOIN item_background_preview_settings settings ON settings.item_id=i.id
 LEFT JOIN background_preview_queue queue ON queue.item_id=i.id `

var backgroundPreviewQueueSpec = sidecarQueueSpec{
	queueTable:             "background_preview_queue",
	requestsTable:          "background_preview_requests",
	optionKey:              "EnableBackgroundPreviewGeneration",
	taskKey:                TaskBackgroundPreviewGenerationKey,
	event:                  systemevents.BackgroundPreviewGenerationRequested,
	eligibleSQL:            analysisPhysicalSQL,
	detailColumnsOverride:  backgroundDetailColumns,
	detailJoinsOverride:    backgroundDetailJoins,
	conflictErr:            ErrBackgroundPreviewConflict,
	conflictLabel:          "background",
	allowForceWithoutActor: true,
	beforeQueue: func(tx OwnedTx) error {
		// Fix lock ordering with background_preview_settings before receipt admission.
		var singleton int
		return tx.QueryRow(`SELECT id FROM background_preview_settings WHERE id=1 FOR SHARE`).Scan(&singleton)
	},
	extraQueueWhere: func(s *Store) string {
		return s.backgroundPreviewDolbyVisionCondition()
	},
}

func scanBackgroundPreviewDetail(row rowScanner) (BackgroundPreviewDetail, error) {
	var value BackgroundPreviewDetail
	err := row.Scan(&value.ItemID, &value.LibraryID, &value.Name, &value.Revision, &value.SourceRevision, &value.DurationTicks, &value.StartTicks,
		&value.State, &value.RequestedRevision, &value.CompletedRevision, &value.RunID, &value.Reused, &value.ErrorCode, &value.RequestedAt, &value.StartedAt, &value.FinishedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return value, ErrNotFound
	}
	return value, err
}

func readBackgroundPreviewDetail(tx OwnedTx, itemID string) (BackgroundPreviewDetail, error) {
	return scanBackgroundPreviewDetail(tx.QueryRow(`SELECT `+backgroundDetailColumns+` FROM items i `+backgroundDetailJoins+` WHERE i.id=$1 AND `+sidecarAdminItemSQL, itemID))
}

func (s *Store) GetBackgroundPreviewAsAdministrator(ctx context.Context, actor identity.Principal, itemID string) (BackgroundPreviewDetail, error) {
	return getSidecarAdminItem(s, ctx, actor, backgroundPreviewQueueSpec, itemID, scanBackgroundPreviewDetail)
}

func (s *Store) UpdateBackgroundPreviewAsAdministrator(ctx context.Context, actor identity.Principal, itemID string, input BackgroundPreviewEdit) (BackgroundPreviewDetail, error) {
	revision, err := strconv.ParseInt(input.Revision, 10, 64)
	if err != nil || revision < 0 || strconv.FormatInt(revision, 10) != input.Revision || !metadataIdentifier(itemID) || !analysisOpaque(input.SourceRevision, 256) {
		return BackgroundPreviewDetail{}, ErrInvalidInput
	}
	var result BackgroundPreviewDetail
	err = s.withNativeAdministratorTx(ctx, actor, func(tx OwnedTx) error {
		var id string
		if err := tx.QueryRow(`SELECT i.id FROM items i WHERE i.id=$1 AND `+sidecarAdminItemSQL+` FOR UPDATE`, itemID).Scan(&id); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrNotFound
			}
			return err
		}
		current, err := readBackgroundPreviewDetail(tx, itemID)
		if err != nil {
			return err
		}
		if current.Revision != input.Revision || current.SourceRevision != input.SourceRevision {
			return ErrBackgroundPreviewConflict
		}
		if input.StartTicks != nil && (*input.StartTicks < 0 || *input.StartTicks >= current.DurationTicks) {
			return ErrInvalidInput
		}
		if revision == int64(^uint64(0)>>1) {
			return ErrBackgroundPreviewConflict
		}
		if _, err := tx.Exec(`INSERT INTO item_background_preview_settings(item_id,manual_start_ticks,updated_by) VALUES($1,$2,$3)
   ON CONFLICT(item_id) DO UPDATE SET revision=item_background_preview_settings.revision+1,
   manual_start_ticks=EXCLUDED.manual_start_ticks,updated_by=EXCLUDED.updated_by,updated_at=clock_timestamp()`, itemID, input.StartTicks, actor.User.ID); err != nil {
			return err
		}
		result, err = readBackgroundPreviewDetail(tx, itemID)
		return err
	})
	return result, err
}

// ListBackgroundPreviewItems is a database-only administrator inventory. Disk
// discovery and reads happen only in the dedicated sidecar API and worker.
func (s *Store) ListBackgroundPreviewItems(ctx context.Context, actor identity.Principal, libraryID, search, state string, start, limit int) (BackgroundPreviewPage, error) {
	items, total, err := getSidecarAdminPage(s, ctx, actor, backgroundPreviewQueueSpec, libraryID, search, state, start, limit, scanBackgroundPreviewDetail)
	if err != nil {
		return BackgroundPreviewPage{}, err
	}
	return BackgroundPreviewPage{Items: items, TotalRecordCount: total, StartIndex: start, Limit: limit}, nil
}
