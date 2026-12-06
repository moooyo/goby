package library

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/systemevents"
)

const subtitleTimelineStreamCountSQL = `((SELECT count(*) FROM jsonb_array_elements(
 CASE WHEN jsonb_typeof(i.media->'Streams')='array' THEN i.media->'Streams' ELSE '[]'::jsonb END) stream
 WHERE stream->>'CodecType'='subtitle' AND stream->>'Codec' IN ('hdmv_pgs_subtitle','dvd_subtitle')
 AND stream->'IsExternal' IS DISTINCT FROM 'true'::jsonb)
 + (SELECT count(*) FROM item_bitmap_subtitles bitmap WHERE bitmap.item_id=i.id AND bitmap.root_id=i.root_id AND bitmap.active
 AND bitmap.stream_index>COALESCE((SELECT max((stream->>'Index')::integer) FROM jsonb_array_elements(
 CASE WHEN jsonb_typeof(i.media->'Streams')='array' THEN i.media->'Streams' ELSE '[]'::jsonb END) stream),-1)))`

var subtitleTimelineEligibleSQL = analysisPhysicalSQL + `
 AND EXISTS(SELECT 1 FROM library_roots root WHERE root.id=i.root_id AND root.library_id=i.library_id)
 AND ` + subtitleTimelineStreamCountSQL + `>0`

var subtitleTimelineQueueSpec = sidecarQueueSpec{
	queueTable:     "subtitle_timeline_queue",
	requestsTable:  "subtitle_timeline_requests",
	optionKey:      "EnableSubtitleTimelineGeneration",
	taskKey:        TaskSubtitleTimelineGenerationKey,
	event:          systemevents.SubtitleTimelineGenerationRequested,
	eligibleSQL:    subtitleTimelineEligibleSQL,
	streamCountSQL: subtitleTimelineStreamCountSQL,
	conflictErr:    ErrSubtitleTimelineConflict,
	conflictLabel:  "subtitle timeline",
	loadExtraClaim: readSubtitleTimelineBitmapRevision,
	effectiveSource: func(sourceRevision, bitmapRevision string) string {
		return subtitleTimelineJobRevision(SubtitleTimelineJob{SourceRevision: sourceRevision, BitmapRevision: bitmapRevision})
	},
}

func scanSubtitleTimelineDetail(row rowScanner) (SubtitleTimelineDetail, error) {
	var value SubtitleTimelineDetail
	err := row.Scan(&value.ItemID, &value.LibraryID, &value.Name, &value.SourceRevision, &value.DurationTicks, &value.SubtitleStreamCount,
		&value.State, &value.RequestedRevision, &value.CompletedRevision, &value.RunID, &value.Reused, &value.ErrorCode, &value.RequestedAt, &value.StartedAt, &value.FinishedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return value, ErrNotFound
	}
	return value, err
}

func (s *Store) GetSubtitleTimelineItem(ctx context.Context, actor identity.Principal, itemID string) (SubtitleTimelineDetail, error) {
	return getSidecarAdminItem(s, ctx, actor, subtitleTimelineQueueSpec, itemID, scanSubtitleTimelineDetail)
}

// This inventory contains indexed facts only. Missing/changed local files never
// silently delete a previously generated bundle or trigger regeneration.
func (s *Store) GetSubtitleTimelineItems(ctx context.Context, actor identity.Principal, libraryID, search, state string, start, limit int) (SubtitleTimelinePage, error) {
	items, total, err := getSidecarAdminPage(s, ctx, actor, subtitleTimelineQueueSpec, libraryID, search, state, start, limit, scanSubtitleTimelineDetail)
	if err != nil {
		return SubtitleTimelinePage{}, err
	}
	return SubtitleTimelinePage{Items: items, TotalRecordCount: total, StartIndex: start, Limit: limit}, nil
}
