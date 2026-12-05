package library

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/moooyo/goby/internal/introdetect"
	"github.com/moooyo/goby/internal/introskipper"
	"github.com/moooyo/goby/internal/media"
)

const (
	analysisMaximumAdmissionSources = 100000
	analysisAdmissionBatchSize      = 64
)

func analysisOpaque(value string, maximum int) bool {
	if value == "" || len(value) > maximum || !utf8.ValidString(value) || strings.TrimSpace(value) != value {
		return false
	}
	for _, character := range value {
		if unicode.IsControl(character) {
			return false
		}
	}
	return true
}

func analysisSHA(value string) bool {
	if len(value) != 64 || strings.ToLower(value) != value {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

// ValidateAnalysisExecutionProfile validates a closed, path-free tool inventory.
// Unavailable execution records contain no fabricated tool identities.
func ValidateAnalysisExecutionProfile(value AnalysisExecutionProfile) error {
	if value.Version != AnalysisExecutionProfileVersion {
		return ErrInvalidInput
	}
	if !value.Available {
		switch value.UnavailableReason {
		case "disabled", "not_configured", "dependencies_unavailable", "cache_unavailable", "unsupported_platform":
		default:
			return ErrInvalidInput
		}
		expected := AnalysisExecutionProfile{Version: AnalysisExecutionProfileVersion, UnavailableReason: value.UnavailableReason}
		if !reflect.DeepEqual(value, expected) {
			return ErrInvalidInput
		}
		return nil
	}
	if value.UnavailableReason != "" || !analysisSHA(value.FFmpegSHA256) {
		return ErrInvalidInput
	}
	if value.IntroProfile != "" {
		if value.DetectorVersion == introskipper.CreditsVersion {
			// Credits combine the main visual tools and the independently pinned
			// Chromaprint-capable FFmpeg. Their identities need not be equal.
			if !analysisSHA(value.FingerprintSHA256) || !analysisSHA(value.FFprobeSHA256) || !analysisOpaque(value.IntroProfile, 512) || value.DetectorOptions != (introdetect.Options{}) || introskipper.ValidateOptions(value.IntroSkipperOptions) != nil || value.VisualIntervalTicks != 0 || value.PreviewProfile != "" || len(value.PreviewWidths) != 0 {
				return ErrInvalidInput
			}
		} else if value.FingerprintSHA256 != value.FFmpegSHA256 || value.FFprobeSHA256 != "" || !analysisOpaque(value.IntroProfile, 512) || value.DetectorVersion != introskipper.Version || value.DetectorOptions != (introdetect.Options{}) || introskipper.ValidateOptions(value.IntroSkipperOptions) != nil || value.VisualIntervalTicks != 0 || value.PreviewProfile != "" || len(value.PreviewWidths) != 0 {
			return ErrInvalidInput
		}
	} else if !analysisSHA(value.FFprobeSHA256) || value.FingerprintSHA256 != "" || value.DetectorVersion != "" || value.DetectorOptions != (introdetect.Options{}) || value.IntroSkipperOptions != (introskipper.Options{}) || value.VisualIntervalTicks != 0 || value.PreviewProfile != media.PreviewAnalysisProfile || !reflect.DeepEqual(value.PreviewWidths, []int{240, 320, 400}) {
		return ErrInvalidInput
	}
	return nil
}

// Version 6 retains its exact JSON shape. The task key seals the detector mode
// so an intro profile cannot be admitted or replayed as credits, or vice versa.
func ValidateAnalysisExecutionForTask(taskKey string, value AnalysisExecutionProfile) error {
	if taskKey != TaskIntroAnalysisKey && taskKey != TaskCreditsAnalysisKey && taskKey != TaskPreviewGenerationKey {
		return ErrInvalidInput
	}
	if err := ValidateAnalysisExecutionProfile(value); err != nil {
		return err
	}
	if !value.Available {
		return nil
	}
	switch taskKey {
	case TaskIntroAnalysisKey:
		if value.IntroProfile == "" || value.DetectorVersion != introskipper.Version {
			return ErrInvalidInput
		}
	case TaskCreditsAnalysisKey:
		if value.IntroProfile == "" || value.DetectorVersion != introskipper.CreditsVersion {
			return ErrInvalidInput
		}
	case TaskPreviewGenerationKey:
		if value.IntroProfile != "" {
			return ErrInvalidInput
		}
	}
	return nil
}

// analysisStrictJSON checks exact field spelling, required fields and duplicate
// keys recursively, before typed decoding. Stored JSONB has no order contract.
func analysisStrictJSON(raw []byte, output any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	var read func(reflect.Type) error
	read = func(kind reflect.Type) error {
		nullable := kind.Kind() == reflect.Pointer
		if nullable {
			kind = kind.Elem()
		}
		token, err := decoder.Token()
		if err != nil {
			return err
		}
		if token == nil {
			if !nullable && kind.Kind() != reflect.Slice {
				return ErrInvalidInput
			}
			return nil
		}
		switch kind.Kind() {
		case reflect.Struct:
			if token != json.Delim('{') {
				return ErrInvalidInput
			}
			fields := map[string]reflect.Type{}
			required := map[string]bool{}
			for index := 0; index < kind.NumField(); index++ {
				field := kind.Field(index)
				if !field.IsExported() {
					continue
				}
				tag := strings.Split(field.Tag.Get("json"), ",")
				name := tag[0]
				if name == "-" {
					continue
				}
				if name == "" {
					name = field.Name
				}
				fields[name] = field.Type
				required[name] = true
				for _, option := range tag[1:] {
					if option == "omitempty" {
						required[name] = false
					}
				}
			}
			seen := map[string]bool{}
			for decoder.More() {
				key, err := decoder.Token()
				if err != nil {
					return err
				}
				name, ok := key.(string)
				field, found := fields[name]
				if !ok || !found || seen[name] {
					return ErrInvalidInput
				}
				seen[name] = true
				if err := read(field); err != nil {
					return err
				}
			}
			for name, needed := range required {
				if needed && !seen[name] {
					return ErrInvalidInput
				}
			}
			end, err := decoder.Token()
			if err != nil || end != json.Delim('}') {
				return ErrInvalidInput
			}
		case reflect.Slice, reflect.Array:
			if token != json.Delim('[') {
				return ErrInvalidInput
			}
			for decoder.More() {
				if err := read(kind.Elem()); err != nil {
					return err
				}
			}
			end, err := decoder.Token()
			if err != nil || end != json.Delim(']') {
				return ErrInvalidInput
			}
		default:
			if _, ok := token.(json.Delim); ok {
				return ErrInvalidInput
			}
		}
		return nil
	}
	if err := read(reflect.TypeOf(output).Elem()); err != nil {
		return ErrInvalidInput
	}
	if _, err := decoder.Token(); err != io.EOF {
		return ErrInvalidInput
	}
	if err := json.Unmarshal(raw, output); err != nil {
		return ErrInvalidInput
	}
	return nil
}

func analysisAdmissionFingerprint(profile AnalysisProfile, execution AnalysisExecutionProfile, revision, epoch int64) string {
	profileRaw, _ := json.Marshal(profile)
	executionRaw, _ := json.Marshal(execution)
	return analysisAdmissionFingerprintFromRaw(profileRaw, executionRaw, revision, epoch)
}

func analysisAdmissionFingerprintFromRaw(profileRaw, executionRaw json.RawMessage, revision, epoch int64) string {
	raw, _ := json.Marshal(struct {
		Version         int
		Revision, Epoch int64
		Profile         json.RawMessage
		Execution       json.RawMessage
	}{AnalysisExecutionProfileVersion, revision, epoch, profileRaw, executionRaw})
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:])
}

// ValidateStoredAnalysisAdmission validates preserved historical profiles without
// consulting current tool paths or requiring an old worker to remain authorized.
func ValidateStoredAnalysisAdmission(profileRaw, executionRaw []byte, revision, epoch int64, fingerprint string) error {
	var wire struct{ Version int }
	if len(profileRaw) > 32768 || len(executionRaw) > 32768 || json.Unmarshal(executionRaw, &wire) != nil {
		return ErrInvalidInput
	}
	if wire.Version == AnalysisExecutionProfileVersion {
		_, _, err := decodeCurrentAnalysisAdmission(profileRaw, executionRaw, revision, epoch, fingerprint)
		return err
	}
	if revision < 1 || epoch < 1 || !analysisSHA(fingerprint) {
		return ErrInvalidInput
	}
	if wire.Version == analysisStoredExecutionVersionV1 {
		var profile analysisStoredProfileV1
		var execution analysisStoredExecutionV1
		if analysisStrictJSON(profileRaw, &profile) != nil || analysisStrictJSON(executionRaw, &execution) != nil ||
			validateAnalysisProfileV1(profile) != nil || validateAnalysisExecutionProfileV1(execution) != nil ||
			analysisAdmissionFingerprintV1(profile, execution, revision, epoch) != fingerprint {
			return ErrInvalidInput
		}
		return nil
	}
	if wire.Version == analysisStoredExecutionVersionV2 {
		var profile analysisStoredProfileV2
		var execution analysisStoredExecutionV2
		if analysisStrictJSON(profileRaw, &profile) != nil || analysisStrictJSON(executionRaw, &execution) != nil ||
			validateAnalysisProfileV2(profile) != nil || validateAnalysisExecutionProfileV2(execution) != nil ||
			analysisAdmissionFingerprintV2(profile, execution, revision, epoch) != fingerprint {
			return ErrInvalidInput
		}
		return nil
	}
	if wire.Version == analysisStoredExecutionVersionV3 {
		var profile analysisStoredProfileV3
		var execution analysisStoredExecutionV3
		if analysisStrictJSON(profileRaw, &profile) != nil || analysisStrictJSON(executionRaw, &execution) != nil ||
			validateAnalysisProfileV3(profile) != nil || validateAnalysisExecutionProfileV3(execution) != nil ||
			analysisAdmissionFingerprintV3(profile, execution, revision, epoch) != fingerprint {
			return ErrInvalidInput
		}
		return nil
	}
	if wire.Version == analysisStoredExecutionVersionV4 {
		var profile analysisStoredProfileV4
		var execution analysisStoredExecutionV4
		if analysisStrictJSON(profileRaw, &profile) != nil || analysisStrictJSON(executionRaw, &execution) != nil ||
			validateAnalysisProfileV4(profile) != nil || validateAnalysisExecutionProfileV4(execution) != nil ||
			analysisAdmissionFingerprintV4(profile, execution, revision, epoch) != fingerprint {
			return ErrInvalidInput
		}
		return nil
	}
	if wire.Version == analysisStoredExecutionVersionV5 {
		var profile analysisStoredProfileV5
		var execution analysisStoredExecutionV5
		if analysisStrictJSON(profileRaw, &profile) != nil || analysisStrictJSON(executionRaw, &execution) != nil ||
			validateAnalysisProfileV5(profile) != nil || validateAnalysisExecutionProfileV5(execution) != nil ||
			analysisAdmissionFingerprintV5(profile, execution, revision, epoch) != fingerprint {
			return ErrInvalidInput
		}
		return nil
	}
	return ErrInvalidInput
}

// decodeCurrentAnalysisAdmission returns the validated worker profiles from one
// decoding pass. Historical admissions remain archive facts, not worker authority.
func decodeCurrentAnalysisAdmission(profileRaw, executionRaw []byte, revision, epoch int64, fingerprint string) (AnalysisProfile, AnalysisExecutionProfile, error) {
	var profile AnalysisProfile
	var execution AnalysisExecutionProfile
	if len(profileRaw) > 32768 || len(executionRaw) > 32768 || revision < 1 || epoch < 1 || !analysisSHA(fingerprint) ||
		analysisStrictJSON(profileRaw, &profile) != nil || analysisStrictJSON(executionRaw, &execution) != nil ||
		ValidateAnalysisProfile(profile) != nil || ValidateAnalysisExecutionProfile(execution) != nil ||
		execution.Available && execution.IntroProfile != "" && execution.IntroSkipperOptions != profile.IntroSkipper ||
		analysisAdmissionFingerprint(profile, execution, revision, epoch) != fingerprint {
		return AnalysisProfile{}, AnalysisExecutionProfile{}, ErrInvalidInput
	}
	return profile, execution, nil
}

// AnalysisAdmissionOptions controls optional admission filtering without
// changing the immutable snapshot contract for admitted children.
type AnalysisAdmissionOptions struct {
	// SkipSettled omits targets that already have a complete, current published
	// result bound to the same source revision, configuration fingerprint,
	// profile revision, publication epoch, and (for cohort tasks) cohort
	// revision. Ignored when selection.Force is true or execution is unavailable.
	SkipSettled bool
	// PreviewCached optionally reports whether a sealed preview generation is
	// still live in memory without performing filesystem I/O. When non-nil, a
	// preview item is considered settled only when every required width variant
	// references a currently live cache generation.
	PreviewCached func(cacheKey, seal string) bool
}

type analysisSettledContext struct {
	fingerprint   string
	revision      int64
	epoch         int64
	previewWidths []int
	options       AnalysisAdmissionOptions
}

// PrepareAnalysis performs only SQL and pure computation. Both returned closures
// must run inside the same task admission transaction that called this method.
func PrepareAnalysis(tx OwnedTx, taskKey string, selection AnalysisSelection, execution AnalysisExecutionProfile) (AnalysisAdmissionBinding, error) {
	return PrepareAnalysisWithOptions(tx, taskKey, selection, execution, AnalysisAdmissionOptions{})
}

// PrepareAnalysisWithOptions behaves like PrepareAnalysis and optionally skips
// already-settled targets on non-forced automatic runs.
func PrepareAnalysisWithOptions(tx OwnedTx, taskKey string, selection AnalysisSelection, execution AnalysisExecutionProfile, options AnalysisAdmissionOptions) (AnalysisAdmissionBinding, error) {
	if tx == nil || taskKey != TaskIntroAnalysisKey && taskKey != TaskCreditsAnalysisKey && taskKey != TaskPreviewGenerationKey {
		return AnalysisAdmissionBinding{}, ErrInvalidInput
	}
	selection, err := NormalizeAnalysisSelection(selection)
	if err != nil {
		return AnalysisAdmissionBinding{}, err
	}
	if err := ValidateAnalysisExecutionForTask(taskKey, execution); err != nil {
		return AnalysisAdmissionBinding{}, err
	}
	configuration, err := scanAnalysisConfiguration(tx.QueryRow(`SELECT ` + analysisConfigurationColumns + ` FROM analysis_settings WHERE id=1 FOR SHARE`))
	if err != nil {
		return AnalysisAdmissionBinding{}, err
	}
	// Admission binds the persisted options under the same configuration lock;
	// tool discovery may have captured defaults before this transaction began.
	if execution.Available && (taskKey == TaskIntroAnalysisKey || taskKey == TaskCreditsAnalysisKey) {
		execution.IntroSkipperOptions = configuration.Profile.IntroSkipper
		if err := ValidateAnalysisExecutionForTask(taskKey, execution); err != nil {
			return AnalysisAdmissionBinding{}, err
		}
	}
	revision, _ := strconv.ParseInt(configuration.Revision, 10, 64)
	var epoch int64
	if err := tx.QueryRow(`SELECT publication_epoch FROM analysis_settings WHERE id=1`).Scan(&epoch); err != nil {
		return AnalysisAdmissionBinding{}, err
	}
	execution.PreviewWidths = append([]int(nil), execution.PreviewWidths...)
	profileRaw, _ := json.Marshal(configuration.Profile)
	executionRaw, _ := json.Marshal(execution)
	fingerprint := analysisAdmissionFingerprintFromRaw(profileRaw, executionRaw, revision, epoch)
	binding := AnalysisAdmissionBinding{ConfigurationFingerprint: fingerprint}
	binding.Bind = func(target OwnedTx, runID string) error {
		if target != tx || !analysisOpaque(runID, 128) {
			return ErrInvalidInput
		}
		_, err := target.Exec(`INSERT INTO analysis_run_profiles(run_id,configuration_revision,publication_epoch,fingerprint,profile,execution) VALUES($1,$2,$3,$4,$5,$6)`, runID, revision, epoch, fingerprint, profileRaw, executionRaw)
		return err
	}
	settled := analysisSettledContext{
		fingerprint:   fingerprint,
		revision:      revision,
		epoch:         epoch,
		previewWidths: execution.PreviewWidths,
		options:       options,
	}
	if !execution.Available || selection.Force {
		settled.options.SkipSettled = false
	}
	binding.SnapshotChildren = func(target OwnedTx, runID string) (int64, error) {
		if target != tx {
			return 0, ErrInvalidInput
		}
		return snapshotAnalysisChildrenWithSettled(target, runID, taskKey, selection, configuration.Profile, settled)
	}
	return binding, nil
}

func analysisCohortHash(sources []AnalysisSource) string {
	type fact struct{ ItemID, Source, Hierarchy, Episode string }
	facts := make([]fact, len(sources))
	for index, source := range sources {
		facts[index] = fact{source.ItemID, source.SourceRevision, source.HierarchyRevision, source.EpisodeKey}
	}
	sort.Slice(facts, func(i, j int) bool { return facts[i].ItemID < facts[j].ItemID })
	raw, _ := json.Marshal(facts)
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:])
}

func analysisCohortKey(source AnalysisSource) string {
	if source.EpisodeKey == "" {
		return "item:" + source.ItemID
	}
	raw, _ := json.Marshal([]string{"season", source.LibraryID, source.SeriesID, source.SeasonID})
	return string(raw)
}

const analysisAutomaticMaxFailures = 2

type settledDetectionKey struct {
	itemID         string
	sourceRevision string
	cohortRevision string
}

type settledPreviewKey struct {
	itemID         string
	sourceRevision string
}

func loadSettledAnalysisTargets(tx OwnedTx, refresh func() error, taskKey string, settled analysisSettledContext, targetIDs []string) (detections map[settledDetectionKey]bool, previews map[settledPreviewKey]bool, err error) {
	if !settled.options.SkipSettled || len(targetIDs) == 0 {
		return nil, nil, nil
	}
	if err := refresh(); err != nil {
		return nil, nil, err
	}
	switch taskKey {
	case TaskIntroAnalysisKey, TaskCreditsAnalysisKey:
		table := "analysis_detections"
		if taskKey == TaskCreditsAnalysisKey {
			table = "analysis_credits_detections"
		}
		rows, err := tx.Query(`SELECT item_id,source_revision,cohort_revision FROM `+table+`
			WHERE item_id=ANY($1::text[]) AND profile_fingerprint=$2 AND profile_revision=$3 AND publication_epoch=$4`,
			targetIDs, settled.fingerprint, settled.revision, settled.epoch)
		if err != nil {
			return nil, nil, err
		}
		detections = make(map[settledDetectionKey]bool, len(targetIDs))
		for rows.Next() {
			var key settledDetectionKey
			if err := rows.Scan(&key.itemID, &key.sourceRevision, &key.cohortRevision); err != nil {
				rows.Close()
				return nil, nil, err
			}
			detections[key] = true
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, nil, err
		}
		if err := refresh(); err != nil {
			return nil, nil, err
		}
		failedRows, err := tx.Query(`SELECT ws.item_id,ws.source_revision,w.cohort_revision
			FROM analysis_work_sources ws
			JOIN analysis_work w ON w.child_id=ws.child_id
			JOIN analysis_run_profiles p ON p.run_id=w.run_id
			JOIN task_run_children c ON c.id=w.child_id
			WHERE ws.item_id=ANY($1::text[]) AND ws.target AND w.task_key=$2
			  AND p.fingerprint=$3 AND p.configuration_revision=$4 AND p.publication_epoch=$5
			  AND c.state='failed'
			GROUP BY ws.item_id,ws.source_revision,w.cohort_revision
			HAVING count(*)>=$6`,
			targetIDs, taskKey, settled.fingerprint, settled.revision, settled.epoch, analysisAutomaticMaxFailures)
		if err != nil {
			return nil, nil, err
		}
		for failedRows.Next() {
			var key settledDetectionKey
			if err := failedRows.Scan(&key.itemID, &key.sourceRevision, &key.cohortRevision); err != nil {
				failedRows.Close()
				return nil, nil, err
			}
			detections[key] = true
		}
		failedRows.Close()
		return detections, nil, failedRows.Err()
	case TaskPreviewGenerationKey:
		if len(settled.previewWidths) == 0 {
			return nil, nil, nil
		}
		allowedWidths := make(map[int]bool, len(settled.previewWidths))
		for _, width := range settled.previewWidths {
			allowedWidths[width] = true
		}
		rows, err := tx.Query(`SELECT item_id,width,source_revision,cache_key,seal FROM analysis_previews
			WHERE item_id=ANY($1::text[]) AND profile_fingerprint=$2 AND profile_revision=$3 AND publication_epoch=$4`,
			targetIDs, settled.fingerprint, settled.revision, settled.epoch)
		if err != nil {
			return nil, nil, err
		}
		type previewTrack struct {
			sourceRevision string
			widths         map[int]bool
			mismatch       bool
		}
		tracks := make(map[string]*previewTrack, len(targetIDs))
		for rows.Next() {
			var itemID, sourceRevision, cacheKey, seal string
			var width int
			if err := rows.Scan(&itemID, &width, &sourceRevision, &cacheKey, &seal); err != nil {
				rows.Close()
				return nil, nil, err
			}
			if !allowedWidths[width] {
				continue
			}
			if settled.options.PreviewCached != nil && !settled.options.PreviewCached(cacheKey, seal) {
				continue
			}
			track := tracks[itemID]
			if track == nil {
				track = &previewTrack{sourceRevision: sourceRevision, widths: make(map[int]bool, len(settled.previewWidths))}
				tracks[itemID] = track
			} else if track.sourceRevision != sourceRevision {
				track.mismatch = true
				continue
			}
			track.widths[width] = true
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, nil, err
		}
		previews = make(map[settledPreviewKey]bool, len(tracks))
		for itemID, track := range tracks {
			if !track.mismatch && len(track.widths) == len(allowedWidths) {
				previews[settledPreviewKey{itemID: itemID, sourceRevision: track.sourceRevision}] = true
			}
		}
		if err := refresh(); err != nil {
			return nil, nil, err
		}
		failedRows, err := tx.Query(`SELECT ws.item_id,ws.source_revision
			FROM analysis_work_sources ws
			JOIN analysis_work w ON w.child_id=ws.child_id
			JOIN analysis_run_profiles p ON p.run_id=w.run_id
			JOIN task_run_children c ON c.id=w.child_id
			WHERE ws.item_id=ANY($1::text[]) AND ws.target AND w.task_key=$2
			  AND p.fingerprint=$3 AND p.configuration_revision=$4 AND p.publication_epoch=$5
			  AND c.state='failed'
			GROUP BY ws.item_id,ws.source_revision
			HAVING count(*)>=$6`,
			targetIDs, taskKey, settled.fingerprint, settled.revision, settled.epoch, analysisAutomaticMaxFailures)
		if err != nil {
			return nil, nil, err
		}
		for failedRows.Next() {
			var key settledPreviewKey
			if err := failedRows.Scan(&key.itemID, &key.sourceRevision); err != nil {
				failedRows.Close()
				return nil, nil, err
			}
			previews[key] = true
		}
		failedRows.Close()
		return nil, previews, failedRows.Err()
	default:
		return nil, nil, nil
	}
}

func snapshotAnalysisChildren(tx OwnedTx, runID, taskKey string, selection AnalysisSelection, profile AnalysisProfile) (int64, error) {
	return snapshotAnalysisChildrenWithSettled(tx, runID, taskKey, selection, profile, analysisSettledContext{})
}

func snapshotAnalysisChildrenWithSettled(tx OwnedTx, runID, taskKey string, selection AnalysisSelection, profile AnalysisProfile, settled analysisSettledContext) (total int64, resultErr error) {
	refresh, restore, err := analysisAdmissionSQLBudget(tx)
	if err != nil {
		return 0, err
	}
	defer func() {
		if resultErr == nil {
			resultErr = restore()
		}
		// This transaction shields caller cancellation. A PostgreSQL cancellation
		// during the bounded snapshot is retryable unless ownership was lost.
		var sqlError *pgconn.PgError
		if !errors.Is(resultErr, ErrUnavailable) && errors.As(resultErr, &sqlError) && sqlError.Code == "57014" {
			resultErr = errors.Join(ErrAnalysisAdmissionBudget, resultErr)
		}
	}()
	if err := refresh(); err != nil {
		return 0, err
	}
	// One bounded population read also includes support episodes for a leaf request.
	rows, err := tx.Query(`SELECT `+analysisSourceColumnsForTask(taskKey)+` FROM items i `+analysisSourceJoins+`
  JOIN libraries l ON l.id=i.library_id WHERE `+analysisPhysicalSQL+`
  AND l.collection_type IN ('movies','tvshows','mixed') AND (cardinality($1::text[])=0 OR i.library_id=ANY($1))
  ORDER BY i.library_id,COALESCE(p.parent_id,''),COALESCE(i.parent_id,''),i.index_number NULLS LAST,i.id LIMIT 100001`, selection.LibraryIDs)
	if err != nil {
		return 0, err
	}
	sources := make([]AnalysisSource, 0)
	count := 0
	for rows.Next() {
		count++
		source, err := scanAnalysisSource(rows)
		if err != nil {
			rows.Close()
			return 0, err
		}
		if source.Size <= profile.MaxSourceBytes {
			sources = append(sources, source)
		}
		if count > analysisMaximumAdmissionSources {
			rows.Close()
			return 0, fmt.Errorf("%w: analysis admission population limit", ErrInvalidInput)
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return 0, err
	}
	selected := map[string]bool{}
	for _, id := range selection.ItemIDs {
		selected[id] = false
	}
	groups := map[string][]AnalysisSource{}
	order := []string{}
	for _, source := range sources {
		_, explicit := selected[source.ItemID]
		if taskKey == TaskCreditsAnalysisKey && source.ItemType != "Movie" && source.ItemType != "Episode" {
			if explicit {
				return 0, ErrInvalidInput
			}
			continue
		}
		source.Target = len(selected) == 0 || explicit
		if explicit {
			selected[source.ItemID] = true
		}
		if taskKey == TaskIntroAnalysisKey && len(selected) == 0 && source.ItemType != "Episode" {
			continue
		}
		key := analysisCohortKey(source)
		if taskKey == TaskPreviewGenerationKey {
			key = "item:" + source.ItemID
		}
		if _, exists := groups[key]; !exists {
			order = append(order, key)
		}
		groups[key] = append(groups[key], source)
	}
	for _, found := range selected {
		if !found {
			return 0, ErrNotFound
		}
	}
	var settledDetections map[settledDetectionKey]bool
	var settledPreviews map[settledPreviewKey]bool
	if settled.options.SkipSettled {
		targetIDs := make([]string, 0, len(sources))
		for _, key := range order {
			for _, source := range groups[key] {
				if source.Target {
					targetIDs = append(targetIDs, source.ItemID)
				}
			}
		}
		var err error
		settledDetections, settledPreviews, err = loadSettledAnalysisTargets(tx, refresh, taskKey, settled, targetIDs)
		if err != nil {
			return 0, err
		}
	}
	ordinal := int64(0)
	batch := make([]analysisAdmissionChild, 0, analysisAdmissionBatchSize)
	for _, key := range order {
		population := groups[key]
		cohort := analysisCohortHash(population)
		targets := []int{}
		for index, source := range population {
			if !source.Target {
				continue
			}
			if settled.options.SkipSettled {
				if taskKey == TaskPreviewGenerationKey {
					if settledPreviews[settledPreviewKey{itemID: source.ItemID, sourceRevision: source.SourceRevision}] {
						continue
					}
				} else if settledDetections[settledDetectionKey{itemID: source.ItemID, sourceRevision: source.SourceRevision, cohortRevision: cohort}] {
					continue
				}
			}
			targets = append(targets, index)
		}
		for first := 0; first < len(targets); {
			last := first + 1
			if taskKey == TaskIntroAnalysisKey || taskKey == TaskCreditsAnalysisKey && population[targets[first]].EpisodeKey != "" {
				for last < len(targets) && last-first < 16 && targets[last]-targets[first] < 16 {
					last++
				}
			}
			start := max(0, targets[first]-8)
			end := min(len(population), start+32)
			start = max(0, end-32)
			if taskKey == TaskPreviewGenerationKey {
				start = targets[first]
				end = start + 1
			}
			window := append([]AnalysisSource(nil), population[start:end]...)
			targetSet := map[string]bool{}
			for _, index := range targets[first:last] {
				targetSet[population[index].ItemID] = true
			}
			for index := range window {
				window[index].Position = index
				window[index].Target = targetSet[window[index].ItemID]
			}
			reason := ""
			if taskKey == TaskIntroAnalysisKey {
				if population[targets[first]].ItemType != "Episode" {
					reason = "unsupported_item_type"
				} else if population[targets[first]].EpisodeKey == "" {
					reason = "unsupported_hierarchy"
				} else {
					independent := map[string]bool{}
					for _, source := range window {
						independent[source.EpisodeKey] = true
					}
					if len(independent) < 2 {
						reason = "insufficient_cohort"
					}
				}
			}
			scopeDigest := sha256.Sum256([]byte(key + ":" + strconv.Itoa(first)))
			scope := "analysis:" + hex.EncodeToString(scopeDigest[:])
			childDigest := sha256.Sum256([]byte(runID + ":" + scope))
			childID := hex.EncodeToString(childDigest[:16])
			batch = append(batch, analysisAdmissionChild{
				ID: childID, LibraryID: window[0].LibraryID, Ordinal: ordinal, Scope: scope,
				Cohort: cohort, Reason: reason, Sources: window,
			})
			if len(batch) == cap(batch) {
				if err := insertAnalysisAdmissionBatch(tx, refresh, runID, taskKey, selection.Force, batch); err != nil {
					return 0, err
				}
				batch = batch[:0]
			}
			ordinal++
			first = last
		}
	}
	if len(batch) > 0 {
		if err := insertAnalysisAdmissionBatch(tx, refresh, runID, taskKey, selection.Force, batch); err != nil {
			return 0, err
		}
	}
	return ordinal, nil
}

type analysisAdmissionChild struct {
	ID, LibraryID, Scope, Cohort, Reason string
	Ordinal                              int64
	Sources                              []AnalysisSource
}

// Keep all batches in the admission transaction. Separate statements preserve
// foreign-key order while bounding round trips and the size of each payload.
func insertAnalysisAdmissionBatch(tx OwnedTx, refresh func() error, runID, taskKey string, force bool, batch []analysisAdmissionChild) error {
	encoded, err := json.Marshal(batch)
	if err != nil {
		return err
	}
	if err := refresh(); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO task_run_children(id,run_id,library_id,library_name,ordinal,analysis_scope_key)
 SELECT c."ID",$2,c."LibraryID",(SELECT name FROM libraries WHERE id=c."LibraryID"),c."Ordinal",c."Scope"
 FROM jsonb_to_recordset($1::jsonb) c("ID" text,"LibraryID" text,"Ordinal" integer,"Scope" text)`, encoded, runID); err != nil {
		return err
	}
	if err := refresh(); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO analysis_work(child_id,run_id,task_key,library_id,scope_key,cohort_revision,force,reason)
 SELECT c."ID",$2,$3,c."LibraryID",c."Scope",c."Cohort",$4,c."Reason"
 FROM jsonb_to_recordset($1::jsonb) c("ID" text,"LibraryID" text,"Scope" text,"Cohort" text,"Reason" text)`, encoded, runID, taskKey, force); err != nil {
		return err
	}
	if err := refresh(); err != nil {
		return err
	}
	_, err = tx.Exec(`INSERT INTO analysis_work_sources(child_id,item_id,position,target,library_id,root_id,series_id,season_id,episode_key,item_type,source_revision,hierarchy_revision,duration_ticks,size,manual_revision,decision_revision,preview_revision)
 SELECT c."ID",v."ItemId",v."Position",v."Target",v."LibraryId",v."RootId",v."SeriesId",v."SeasonId",v."EpisodeKey",v."ItemType",v."SourceRevision",v."HierarchyRevision",v."DurationTicks",v."Size",v."ManualRevision"::bigint,v."DecisionRevision"::bigint,v."PreviewRevision"::bigint
 FROM jsonb_to_recordset($1::jsonb) c("ID" text,"Sources" jsonb)
 CROSS JOIN LATERAL jsonb_to_recordset(c."Sources") v("ItemId" text,"Position" integer,"Target" boolean,"LibraryId" text,"RootId" text,"SeriesId" text,"SeasonId" text,"EpisodeKey" text,"ItemType" text,"SourceRevision" text,"HierarchyRevision" text,"DurationTicks" bigint,"Size" bigint,"ManualRevision" text,"DecisionRevision" text,"PreviewRevision" text)`, encoded)
	return err
}

// Preserve rollback time on the reserved owner connection. Recalculate at every
// potentially waiting statement rather than reusing the initial time budget.
func analysisAdmissionSQLBudget(tx OwnedTx) (func() error, func() error, error) {
	view, ok := tx.(*ownedCallbackTx)
	if !ok || view == nil {
		return nil, nil, ErrInvalidInput
	}
	var previous string
	if err := tx.QueryRow(`SELECT current_setting('statement_timeout')`).Scan(&previous); err != nil {
		return nil, nil, err
	}
	refresh := func() error {
		budget := 5 * time.Second
		if deadline, ok := view.ctx.Deadline(); ok {
			budget = min(budget, time.Until(deadline)-2*time.Second)
		}
		if budget < time.Millisecond {
			return ErrAnalysisAdmissionBudget
		}
		_, err := tx.Exec(`SELECT set_config('statement_timeout',CASE WHEN setting::bigint=0 OR setting::bigint>$1::bigint THEN $2 ELSE current_setting('statement_timeout') END,true) FROM pg_settings WHERE name='statement_timeout'`, budget.Milliseconds(), strconv.FormatInt(budget.Milliseconds(), 10)+"ms")
		return err
	}
	restore := func() error {
		_, err := tx.Exec(`SELECT set_config('statement_timeout',$1,true)`, previous)
		return err
	}
	return refresh, restore, nil
}

func analysisReadError(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	return err
}
