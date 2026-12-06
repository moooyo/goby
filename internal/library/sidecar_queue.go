package library

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/systemevents"
)

const sidecarAdminItemSQL = `NOT i.is_folder AND i.type IN ('Movie','Episode') AND i.root_id IS NOT NULL`

type sidecarQueueSpec struct {
	queueTable             string
	requestsTable          string
	optionKey              string
	taskKey                string
	event                  systemevents.Event
	eligibleSQL            string
	streamCountSQL         string
	detailColumnsOverride  string
	detailJoinsOverride    string
	conflictErr            error
	conflictLabel          string
	allowForceWithoutActor bool
	beforeQueue            func(tx OwnedTx) error
	extraQueueWhere        func(*Store) string
	loadExtraClaim         func(tx OwnedTx, itemID, rootID string) (string, error)
	effectiveSource        func(sourceRevision, extra string) string
}

func (s sidecarQueueSpec) detailColumns() string {
	if s.detailColumnsOverride != "" {
		return s.detailColumnsOverride
	}
	return `i.id,i.library_id,i.name,` + introSourceRevisionSQL + `,
 COALESCE((i.media->>'DurationTicks')::bigint,0),` + s.streamCountSQL + `,
 COALESCE(queue.state,'missing'),COALESCE(queue.requested_revision,0)::text,COALESCE(queue.completed_revision,0)::text,
 COALESCE(queue.run_id,''),COALESCE(queue.reused,false),COALESCE(queue.error_code,''),queue.requested_at,queue.started_at,queue.finished_at`
}

func (s sidecarQueueSpec) detailJoins() string {
	if s.detailJoinsOverride != "" {
		return s.detailJoinsOverride
	}
	return ` LEFT JOIN ` + s.queueTable + ` queue ON queue.item_id=i.id `
}

func (s sidecarQueueSpec) revisionString(sourceRevision, extra string) string {
	if s.effectiveSource != nil {
		return s.effectiveSource(sourceRevision, extra)
	}
	return sourceRevision
}

func getSidecarAdminItem[T any](store *Store, ctx context.Context, actor identity.Principal, spec sidecarQueueSpec, itemID string, scan func(rowScanner) (T, error)) (T, error) {
	var result T
	if !metadataIdentifier(itemID) {
		return result, ErrInvalidInput
	}
	err := store.withNativeAdministratorTx(ctx, actor, func(tx OwnedTx) error {
		var err error
		result, err = scan(tx.QueryRow(`SELECT `+spec.detailColumns()+` FROM items i `+spec.detailJoins()+` WHERE i.id=$1 AND `+sidecarAdminItemSQL, itemID))
		return err
	})
	return result, err
}

func getSidecarAdminPage[T any](store *Store, ctx context.Context, actor identity.Principal, spec sidecarQueueSpec, libraryID, search, state string, start, limit int, scan func(rowScanner) (T, error)) ([]T, int64, error) {
	if start < 0 || start > 1000000 || limit < 1 || limit > 200 || len(search) > 256 || !utf8.ValidString(search) || strings.ContainsRune(search, 0) || libraryID != "" && !metadataIdentifier(libraryID) {
		return nil, 0, ErrInvalidInput
	}
	if state != "" && state != "missing" && state != "pending" && state != "running" && state != "ready" && state != "failed" && state != "cancelled" {
		return nil, 0, ErrInvalidInput
	}
	items := []T{}
	var total int64
	err := store.withNativeAdministratorTx(ctx, actor, func(tx OwnedTx) error {
		population := ` FROM items i ` + spec.detailJoins() + ` WHERE ` + sidecarAdminItemSQL + ` AND ($1='' OR i.library_id=$1)
   AND ($2='' OR strpos(lower(i.name),$2)>0) AND ($3='' OR COALESCE(queue.state,'missing')=$3)`
		if err := tx.QueryRow(`SELECT count(*)`+population, libraryID, strings.ToLower(search), state).Scan(&total); err != nil {
			return err
		}
		rows, err := tx.Query(`SELECT `+spec.detailColumns()+population+` ORDER BY i.sort_name COLLATE "C",i.id LIMIT $4 OFFSET $5`, libraryID, strings.ToLower(search), state, limit, start)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			value, err := scan(rows)
			if err != nil {
				return err
			}
			items = append(items, value)
		}
		return rows.Err()
	})
	return items, total, err
}

type sidecarJobRecord struct {
	itemID, libraryID, name, runID, childID string
	operationID                             string
	actorUserID, actorSessionID             string
	revision                                int64
	force                                   bool
	sourceRevision, mediaSourceID           string
	extraRevision                           string
}

func (s *Store) queueSidecars(ctx context.Context, actor identity.Principal, spec sidecarQueueSpec, selection AnalysisSelection, requestID string) (int64, bool, error) {
	selection, err := NormalizeAnalysisSelection(selection)
	if err != nil {
		return 0, false, err
	}
	if requestID != "" && !analysisOpaque(requestID, 128) {
		return 0, false, ErrInvalidInput
	}
	var fingerprint string
	if requestID != "" {
		raw, _ := json.Marshal(struct {
			Actor     string
			Selection AnalysisSelection
		}{actor.User.ID, selection})
		hash := sha256.Sum256(raw)
		fingerprint = hex.EncodeToString(hash[:])
	}
	var queued int64
	var replayed bool
	err = s.withNativeAdministratorTx(ctx, actor, func(tx OwnedTx) error {
		if spec.beforeQueue != nil {
			if err := spec.beforeQueue(tx); err != nil {
				return err
			}
		}
		if requestID != "" {
			var previous string
			err := tx.QueryRow(`SELECT fingerprint,queued FROM `+spec.requestsTable+` WHERE request_id=$1`, requestID).Scan(&previous, &queued)
			if err == nil {
				if previous != fingerprint {
					return spec.conflictErr
				}
				replayed = true
				return nil
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		}
		if len(selection.LibraryIDs) > 0 {
			var count int
			if err := tx.QueryRow(`SELECT count(*) FROM libraries WHERE id=ANY($1::text[]) AND collection_type IN ('movies','tvshows','mixed') AND id<>$2`, selection.LibraryIDs, CollectionsLibraryID).Scan(&count); err != nil {
				return err
			}
			if count != len(selection.LibraryIDs) {
				return ErrNotFound
			}
		}
		if len(selection.ItemIDs) > 0 {
			var count int
			if err := tx.QueryRow(`SELECT count(*) FROM items i JOIN libraries l ON l.id=i.library_id WHERE i.id=ANY($1::text[])
    AND (cardinality($2::text[])=0 OR i.library_id=ANY($2::text[])) AND i.type IN ('Movie','Episode') AND `+spec.eligibleSQL+`
    AND l.collection_type IN ('movies','tvshows','mixed')`, selection.ItemIDs, selection.LibraryIDs).Scan(&count); err != nil {
				return err
			}
			if count != len(selection.ItemIDs) {
				return ErrNotFound
			}
		}
		t := spec.queueTable
		var libraryIDs []string
		if err := tx.QueryRow(`WITH queued AS (INSERT INTO `+t+`(item_id,force,manual,actor_user_id,actor_session_id)
   SELECT i.id,$3,true,$4,$5 FROM items i JOIN libraries l ON l.id=i.library_id
   WHERE `+spec.eligibleSQL+` AND i.type IN ('Movie','Episode') AND l.collection_type IN ('movies','tvshows','mixed')
    AND (cardinality($1::text[])=0 OR i.library_id=ANY($1::text[]))
    AND (cardinality($2::text[])=0 OR i.id=ANY($2::text[])) ORDER BY i.id
   ON CONFLICT(item_id) DO UPDATE SET
    operation_id=CASE WHEN $3 OR `+t+`.requested_revision=`+t+`.completed_revision
      OR `+t+`.actor_user_id<>$4 OR `+t+`.actor_session_id<>$5
      OR EXISTS(SELECT 1 FROM task_runs r WHERE r.task_key=$6 AND r.state='stopping')
      THEN EXCLUDED.operation_id ELSE `+t+`.operation_id END,
    requested_revision=CASE WHEN $3 OR `+t+`.requested_revision=`+t+`.completed_revision
      OR `+t+`.actor_user_id<>$4 OR `+t+`.actor_session_id<>$5
      OR EXISTS(SELECT 1 FROM task_runs r WHERE r.task_key=$6 AND r.state='stopping')
      THEN `+t+`.requested_revision+1 ELSE `+t+`.requested_revision END,
    force=CASE WHEN `+t+`.requested_revision=`+t+`.completed_revision
      OR `+t+`.actor_user_id<>$4 OR `+t+`.actor_session_id<>$5
      OR EXISTS(SELECT 1 FROM task_runs r WHERE r.task_key=$6 AND r.state='stopping') THEN $3 ELSE `+t+`.force OR $3 END,
    manual=true,actor_user_id=$4,actor_session_id=$5,
    state=CASE WHEN `+t+`.state='running' THEN 'running' ELSE 'pending' END,
    requested_at=clock_timestamp(),error_code=''
   RETURNING item_id)
   SELECT count(*)::bigint, COALESCE(array_agg(DISTINCT i.library_id ORDER BY i.library_id), '{}'::text[])
   FROM queued q JOIN items i ON i.id=q.item_id`, selection.LibraryIDs, selection.ItemIDs, selection.Force, actor.User.ID, actor.SessionID, spec.taskKey).Scan(&queued, &libraryIDs); err != nil {
			return err
		}
		if requestID != "" {
			if _, err := tx.Exec(`INSERT INTO `+spec.requestsTable+`(request_id,fingerprint,queued) VALUES($1,$2,$3)`, requestID, fingerprint, queued); err != nil {
				return err
			}
		}
		if queued > 0 {
			return systemevents.RecordForLibraries(tx.Exec, spec.event, libraryIDs)
		}
		return nil
	})
	return queued, replayed, err
}

func (s *Store) prepareAutomaticSidecarQueue(ctx context.Context, fence AnalysisFence, spec sidecarQueueSpec, libraryID string) error {
	return s.prepareAutomaticSidecars(ctx, fence, libraryID, spec.taskKey, `INSERT INTO `+spec.queueTable+`(item_id)
   SELECT i.id FROM items i JOIN libraries l ON l.id=i.library_id WHERE i.library_id=$1
    AND l.options->'`+spec.optionKey+`'='true'::jsonb
    AND l.collection_type IN ('movies','tvshows','mixed') AND i.type IN ('Movie','Episode') AND `+spec.eligibleSQL+`
   ORDER BY i.id ON CONFLICT(item_id) DO NOTHING`)
}

func (s *Store) requestSidecarContinuation(ctx context.Context, fence AnalysisFence, spec sidecarQueueSpec, libraryID string) error {
	return s.withAnalysisFence(ctx, fence, func(tx OwnedTx) error {
		extra := ""
		if spec.extraQueueWhere != nil {
			extra = ` AND ` + spec.extraQueueWhere(s)
		}
		var pending bool
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM `+spec.queueTable+` q JOIN items i ON i.id=q.item_id
   JOIN libraries l ON l.id=i.library_id WHERE i.library_id=$1 AND q.requested_revision>q.completed_revision
    AND (q.manual OR l.options->'`+spec.optionKey+`'='true'::jsonb)`+extra+`)`, libraryID).Scan(&pending); err != nil {
			return err
		}
		if pending {
			return systemevents.RecordForLibrary(tx.Exec, spec.event, libraryID)
		}
		return nil
	})
}

func (s *Store) sidecarBatchCanYield(ctx context.Context, fence AnalysisFence, spec sidecarQueueSpec) (bool, error) {
	var allowed bool
	err := s.withAnalysisFence(ctx, fence, func(tx OwnedTx) error {
		return tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM task_definitions d JOIN task_triggers t ON t.task_id=d.id
   WHERE d.key=$1 AND d.enabled AND t.retired_at IS NULL AND t.calculation_error=''
    AND t.kind='system_event' AND t.system_event=$2)`, spec.taskKey, string(spec.event)).Scan(&allowed)
	})
	return allowed, err
}

func (s *Store) claimSidecarJob(ctx context.Context, fence AnalysisFence, spec sidecarQueueSpec, libraryID, runID, childID string) (*sidecarJobRecord, error) {
	if !metadataIdentifier(libraryID) || !analysisOpaque(runID, 128) || !analysisOpaque(childID, 128) {
		return nil, ErrInvalidInput
	}
	var job *sidecarJobRecord
	err := s.withAnalysisFence(ctx, fence, func(tx OwnedTx) error {
		value := sidecarJobRecord{libraryID: libraryID, runID: runID, childID: childID}
		err := tx.QueryRow(`SELECT q.item_id,q.requested_revision,q.operation_id,q.force,i.name,q.actor_user_id,q.actor_session_id
   FROM `+spec.queueTable+` q JOIN items i ON i.id=q.item_id JOIN libraries l ON l.id=i.library_id
   WHERE i.library_id=$1 AND q.requested_revision>q.completed_revision
    AND (q.manual OR l.options->'`+spec.optionKey+`'='true'::jsonb)
    AND (q.state<>'running' OR NOT EXISTS(SELECT 1 FROM task_run_children c JOIN task_runs r ON r.id=c.run_id
      WHERE c.id=q.child_id AND c.state='running' AND r.state IN ('pending','running','stopping')))
   ORDER BY q.requested_at,q.item_id LIMIT 1 FOR UPDATE OF q`, libraryID).Scan(&value.itemID, &value.revision, &value.operationID, &value.force, &value.name, &value.actorUserID, &value.actorSessionID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := checkSidecarQueueActor(ctx, tx, value.actorUserID, value.actorSessionID, value.force, true); err != nil {
			if !errors.Is(err, ErrForbidden) {
				return err
			}
			if _, err := tx.Exec(`UPDATE `+spec.queueTable+` SET completed_revision=requested_revision,state='cancelled',error_code='request_authority_revoked',
    run_id=$2,child_id=$3,finished_at=clock_timestamp() WHERE item_id=$1`, value.itemID, runID, childID); err != nil {
				return err
			}
			job = &value
			return nil
		}
		source, err := readAnalysisSource(tx, value.itemID, true)
		if err != nil {
			if _, updateErr := tx.Exec(`UPDATE `+spec.queueTable+` SET completed_revision=requested_revision,state='failed',error_code='source_unavailable',
    run_id=$2,child_id=$3,finished_at=clock_timestamp() WHERE item_id=$1`, value.itemID, runID, childID); updateErr != nil {
				return updateErr
			}
			value.sourceRevision = ""
			job = &value
			return nil
		}
		value.sourceRevision, value.mediaSourceID = source.SourceRevision, source.MediaSourceID
		if spec.loadExtraClaim != nil {
			value.extraRevision, err = spec.loadExtraClaim(tx, value.itemID, source.RootID)
			if err != nil {
				return err
			}
		}
		if _, err := tx.Exec(`UPDATE `+spec.queueTable+` SET state='running',claimed_revision=$2,run_id=$3,child_id=$4,
   source_revision=$5,reused=false,error_code='',started_at=clock_timestamp(),finished_at=NULL WHERE item_id=$1`, value.itemID, value.revision, runID, childID, spec.revisionString(value.sourceRevision, value.extraRevision)); err != nil {
			return err
		}
		job = &value
		return nil
	})
	return job, err
}

func validateSidecarJobRecord(tx OwnedTx, spec sidecarQueueSpec, job sidecarJobRecord) (AnalysisSource, error) {
	var revision, claimed int64
	var forced bool
	var state, runID, childID, sourceRevision, operationID, actorUserID, actorSessionID string
	requireActor := job.force && !spec.allowForceWithoutActor
	if err := checkSidecarQueueActor(context.Background(), tx, job.actorUserID, job.actorSessionID, requireActor, true); err != nil {
		return AnalysisSource{}, err
	}
	if err := tx.QueryRow(`SELECT requested_revision,claimed_revision,state,run_id,child_id,source_revision,operation_id,actor_user_id,actor_session_id,force FROM `+spec.queueTable+`
  WHERE item_id=$1 FOR UPDATE`, job.itemID).Scan(&revision, &claimed, &state, &runID, &childID, &sourceRevision, &operationID, &actorUserID, &actorSessionID, &forced); err != nil {
		return AnalysisSource{}, err
	}
	if state != "running" || revision != job.revision || claimed != job.revision || runID != job.runID || childID != job.childID || sourceRevision != spec.revisionString(job.sourceRevision, job.extraRevision) || operationID != job.operationID || actorUserID != job.actorUserID || actorSessionID != job.actorSessionID || (!spec.allowForceWithoutActor && forced != job.force) {
		return AnalysisSource{}, spec.conflictErr
	}
	source, err := readAnalysisSource(tx, job.itemID, true)
	if err != nil {
		return source, err
	}
	if source.LibraryID != job.libraryID || source.SourceRevision != job.sourceRevision || source.MediaSourceID != job.mediaSourceID {
		return AnalysisSource{}, ErrAnalysisSourceChanged
	}
	if spec.loadExtraClaim != nil {
		extra, err := spec.loadExtraClaim(tx, job.itemID, source.RootID)
		if err != nil {
			return AnalysisSource{}, err
		}
		if extra != job.extraRevision {
			return AnalysisSource{}, ErrAnalysisSourceChanged
		}
	}
	if err := checkSidecarQueueActor(context.Background(), tx, job.actorUserID, job.actorSessionID, requireActor, false); err != nil {
		return AnalysisSource{}, err
	}
	return source, nil
}

func (s *Store) withSidecarPublication(ctx context.Context, fence AnalysisFence, spec sidecarQueueSpec, job sidecarJobRecord, publish func() error) error {
	if publish == nil {
		return ErrInvalidInput
	}
	requireActor := job.force && !spec.allowForceWithoutActor
	return s.withAnalysisFence(ctx, fence, func(tx OwnedTx) error {
		if _, err := validateSidecarJobRecord(tx, spec, job); err != nil {
			return err
		}
		if err := publish(); err != nil {
			return err
		}
		return checkSidecarQueueActor(ctx, tx, job.actorUserID, job.actorSessionID, requireActor, false)
	})
}

func (s *Store) completeSidecarJob(ctx context.Context, fence AnalysisFence, spec sidecarQueueSpec, job sidecarJobRecord, reused bool, errorCode string) error {
	if len(errorCode) > 128 || strings.ContainsAny(errorCode, "\r\n\x00") {
		return ErrInvalidInput
	}
	return s.withAnalysisFence(ctx, fence, func(tx OwnedTx) error {
		state := "ready"
		if errorCode != "" {
			state = "failed"
		}
		tag, err := tx.Exec(`UPDATE `+spec.queueTable+` SET completed_revision=GREATEST(completed_revision,$2),
   state=CASE WHEN requested_revision>$2 THEN 'pending' ELSE $5 END,
   force=CASE WHEN requested_revision>$2 THEN force ELSE false END,reused=$6,error_code=$7,finished_at=clock_timestamp()
   WHERE item_id=$1 AND claimed_revision=$2 AND run_id=$3 AND child_id=$4 AND state='running'`, job.itemID, job.revision, job.runID, job.childID, state, reused, errorCode)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return fmt.Errorf("%w: %s item claim is no longer active", spec.conflictErr, spec.conflictLabel)
		}
		return nil
	})
}
