package library

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/systemevents"
)

const audioWaveformStreamCountSQL = `(SELECT count(*) FROM jsonb_array_elements(
 CASE WHEN jsonb_typeof(i.media->'Streams')='array' THEN i.media->'Streams' ELSE '[]'::jsonb END) stream
 WHERE stream->>'CodecType'='audio' AND stream->'IsExternal' IS DISTINCT FROM 'true'::jsonb)`

var audioWaveformEligibleSQL = analysisPhysicalSQL + ` AND ` + audioWaveformStreamCountSQL + `>0`

var audioWaveformQueueSpec = sidecarQueueSpec{
	queueTable:     "audio_waveform_queue",
	requestsTable:  "audio_waveform_requests",
	optionKey:      "EnableAudioWaveformGeneration",
	taskKey:        TaskAudioWaveformGenerationKey,
	event:          systemevents.AudioWaveformGenerationRequested,
	eligibleSQL:    audioWaveformEligibleSQL,
	streamCountSQL: audioWaveformStreamCountSQL,
	conflictErr:    ErrAudioWaveformConflict,
	conflictLabel:  "audio waveform",
}

func scanAudioWaveformDetail(row rowScanner) (AudioWaveformDetail, error) {
	var value AudioWaveformDetail
	err := row.Scan(&value.ItemID, &value.LibraryID, &value.Name, &value.SourceRevision, &value.DurationTicks, &value.AudioStreamCount,
		&value.State, &value.RequestedRevision, &value.CompletedRevision, &value.RunID, &value.Reused, &value.ErrorCode, &value.RequestedAt, &value.StartedAt, &value.FinishedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return value, ErrNotFound
	}
	return value, err
}

func (s *Store) GetAudioWaveformItem(ctx context.Context, actor identity.Principal, itemID string) (AudioWaveformDetail, error) {
	return getSidecarAdminItem(s, ctx, actor, audioWaveformQueueSpec, itemID, scanAudioWaveformDetail)
}

// This inventory contains indexed facts only. Missing/changed local files never
// silently delete a previously generated bundle or trigger regeneration.
func (s *Store) GetAudioWaveformItems(ctx context.Context, actor identity.Principal, libraryID, search, state string, start, limit int) (AudioWaveformPage, error) {
	items, total, err := getSidecarAdminPage(s, ctx, actor, audioWaveformQueueSpec, libraryID, search, state, start, limit, scanAudioWaveformDetail)
	if err != nil {
		return AudioWaveformPage{}, err
	}
	return AudioWaveformPage{Items: items, TotalRecordCount: total, StartIndex: start, Limit: limit}, nil
}
