package library

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/moooyo/goby/internal/media"
)

const (
	analysisFeaturesMagic           = "GAFB"
	analysisFeaturesMaxPayloadBytes = 512 << 10
	analysisFeaturesMaxProfileBytes = 512
	analysisFeatureCacheMaxRows     = 8192
)

// EncodeAnalysisFeatures encodes a bounded raw Intro Skipper feature snapshot
// (GAFB v4) for the supplied source duration.
func EncodeAnalysisFeatures(value AnalysisFeatures, sourceDuration int64) ([]byte, error) {
	return encodeRawAnalysisFeatures(value, sourceDuration)
}

// DecodeAnalysisFeatures validates and decodes a complete GAFB v4 snapshot.
func DecodeAnalysisFeatures(payload []byte, sourceDuration int64) (AnalysisFeatures, error) {
	return readAnalysisFeatures(payload, sourceDuration, true)
}

// ValidateStoredAnalysisFeatures checks a stored snapshot without allocating
// sample slices. Backups must use the duration associated with its source.
func ValidateStoredAnalysisFeatures(payload []byte, sourceDuration int64) error {
	_, err := readAnalysisFeatures(payload, sourceDuration, false)
	return err
}

func readAnalysisFeatures(payload []byte, sourceDuration int64, materialize bool) (AnalysisFeatures, error) {
	if _, err := analysisFeaturesWindow(sourceDuration); err != nil {
		return AnalysisFeatures{}, err
	}
	if len(payload) < analysisFeaturesRawHeaderSize || len(payload) > analysisFeaturesMaxPayloadBytes {
		return AnalysisFeatures{}, fmt.Errorf("%w: invalid analysis feature payload size", ErrInvalidInput)
	}
	if string(payload[:4]) != analysisFeaturesMagic || binary.LittleEndian.Uint16(payload[4:6]) != analysisFeaturesVersionV4 {
		return AnalysisFeatures{}, fmt.Errorf("%w: unsupported analysis feature format", ErrInvalidInput)
	}
	return readRawAnalysisFeatures(payload, sourceDuration, materialize)
}

func analysisFeaturesWindow(sourceDuration int64) (int64, error) {
	if sourceDuration <= 0 || sourceDuration > media.MaxAnalysisDurationTicks {
		return 0, fmt.Errorf("%w: analysis source duration must be positive and at most 12 hours", ErrInvalidInput)
	}
	return min(sourceDuration, 600*media.TicksPerSecond), nil
}

func validateAnalysisFeaturesMetadata(profile string, uncertainty int64) error {
	if len(profile) == 0 || len(profile) > analysisFeaturesMaxProfileBytes ||
		!utf8.ValidString(profile) || strings.TrimSpace(profile) == "" {
		return fmt.Errorf("%w: invalid analysis algorithm profile", ErrInvalidInput)
	}
	for _, character := range profile {
		if unicode.IsControl(character) {
			return fmt.Errorf("%w: analysis algorithm profile contains a control character", ErrInvalidInput)
		}
	}
	if uncertainty < 0 || uncertainty > 30*media.TicksPerSecond {
		return fmt.Errorf("%w: invalid analysis audio boundary uncertainty", ErrInvalidInput)
	}
	return nil
}

func analysisFeatureCacheKey(source AnalysisSource, profileFingerprint string) string {
	hash := sha256.New()
	_, _ = hash.Write([]byte("goby.analysis.feature-cache.v1"))
	for _, value := range []string{source.ItemID, source.SourceRevision, profileFingerprint} {
		var size [8]byte
		binary.LittleEndian.PutUint64(size[:], uint64(len(value)))
		_, _ = hash.Write(size[:])
		_, _ = hash.Write([]byte(value))
	}
	return hex.EncodeToString(hash.Sum(nil))
}

// GetAnalysisFeatures admits only a current target or support source from the
// fenced child. Forced work cannot silently reuse an earlier extraction.
func (s *Store) GetAnalysisFeatures(ctx context.Context, childID, itemID string, fence AnalysisFence) (AnalysisFeatures, bool, error) {
	if err := analysisContext(ctx); err != nil {
		return AnalysisFeatures{}, false, err
	}
	if s == nil || s.pool == nil {
		return AnalysisFeatures{}, false, ErrUnavailable
	}
	if !metadataIdentifier(childID) || !metadataIdentifier(itemID) {
		return AnalysisFeatures{}, false, ErrInvalidInput
	}
	var result AnalysisFeatures
	var found bool
	err := s.withAnalysisWork(ctx, childID, fence, func(tx OwnedTx, work AnalysisWork) error {
		if work.TaskKey != TaskIntroAnalysisKey || !work.Execution.Available {
			return ErrInvalidInput
		}
		source, allowed := FindAnalysisSource(work, itemID)
		if !allowed {
			return ErrAnalysisSourceChanged
		}
		if work.Force {
			return nil
		}
		var err error
		var key string
		result, key, found, err = loadAnalysisFeatureCacheWithKey(tx, source, work.ConfigurationFingerprint)
		if err == nil && found && !analysisFeaturesMatchWork(result, source, work) {
			_, err = tx.Exec(`DELETE FROM analysis_feature_cache WHERE cache_key=$1`, key)
			result, found = AnalysisFeatures{}, false
		}
		return err
	})
	if err != nil {
		return AnalysisFeatures{}, false, err
	}
	return result, found, nil
}

func loadAnalysisFeatureCacheWithKey(tx OwnedTx, source AnalysisSource, profileFingerprint string) (AnalysisFeatures, string, bool, error) {
	key := analysisFeatureCacheKey(source, profileFingerprint)
	var itemID, revision, storedProfile, content, algorithm string
	var payload []byte
	var size, duration int64
	// Avoid transferring an unexpectedly oversized stored bytea before checking
	// its format. Such cache corruption is recoverable by a fresh extraction.
	err := tx.QueryRow(`SELECT item_id,source_revision,profile_fingerprint,content_sha256,algorithm_profile,
		CASE WHEN octet_length(payload)<=$2 THEN payload ELSE NULL END,bytes,duration_ticks
		FROM analysis_feature_cache WHERE cache_key=$1`, key, analysisFeaturesMaxPayloadBytes).
		Scan(&itemID, &revision, &storedProfile, &content, &algorithm, &payload, &size, &duration)
	if errors.Is(err, pgx.ErrNoRows) {
		return AnalysisFeatures{}, key, false, nil
	}
	if err != nil {
		return AnalysisFeatures{}, key, false, err
	}
	var value AnalysisFeatures
	mismatch := itemID != source.ItemID || revision != source.SourceRevision || storedProfile != profileFingerprint ||
		size != int64(len(payload)) || duration != source.DurationTicks
	if !mismatch {
		var decodeErr error
		value, decodeErr = DecodeAnalysisFeatures(payload, duration)
		mismatch = decodeErr != nil || value.ContentSHA256 != content || value.AlgorithmProfile != algorithm
	}
	if mismatch {
		if _, err := tx.Exec(`DELETE FROM analysis_feature_cache WHERE cache_key=$1`, key); err != nil {
			return AnalysisFeatures{}, key, false, err
		}
		return AnalysisFeatures{}, key, false, nil
	}
	if _, err := tx.Exec(`UPDATE analysis_feature_cache SET last_used_at=clock_timestamp() WHERE cache_key=$1`, key); err != nil {
		return AnalysisFeatures{}, key, false, err
	}
	return value, key, true, nil
}

// PutAnalysisFeatures preserves whole-content identity supplied by the bounded
// source reader. The cache key never substitutes a prefix fingerprint for it.
func (s *Store) PutAnalysisFeatures(ctx context.Context, childID, itemID string, fence AnalysisFence, value AnalysisFeatures) error {
	if err := analysisContext(ctx); err != nil {
		return err
	}
	if s == nil || s.pool == nil {
		return ErrUnavailable
	}
	if !metadataIdentifier(childID) || !metadataIdentifier(itemID) {
		return ErrInvalidInput
	}
	return s.withAnalysisWork(ctx, childID, fence, func(tx OwnedTx, work AnalysisWork) error {
		if work.TaskKey != TaskIntroAnalysisKey || !work.Execution.Available || value.AlgorithmProfile != work.Execution.IntroProfile {
			return ErrInvalidInput
		}
		source, allowed := FindAnalysisSource(work, itemID)
		if !allowed {
			return ErrAnalysisSourceChanged
		}
		if !analysisFeaturesMatchWork(value, source, work) {
			return ErrInvalidInput
		}
		return putAnalysisFeatureCache(tx, source, work.ConfigurationFingerprint, work.Profile, value)
	})
}

func putAnalysisFeatureCache(tx OwnedTx, source AnalysisSource, profileFingerprint string, profile AnalysisProfile, value AnalysisFeatures) error {
	if err := ValidateAnalysisProfile(profile); err != nil {
		return err
	}
	payload, err := EncodeAnalysisFeatures(value, source.DurationTicks)
	if err != nil {
		return err
	}
	key := analysisFeatureCacheKey(source, profileFingerprint)
	// Superseded revisions for this item no longer serve any current work.
	if _, err := tx.Exec(`DELETE FROM analysis_feature_cache WHERE item_id=$1 AND cache_key<>$2`, source.ItemID, key); err != nil {
		return err
	}
	tag, err := tx.Exec(`INSERT INTO analysis_feature_cache
		(cache_key,item_id,source_revision,profile_fingerprint,content_sha256,algorithm_profile,duration_ticks,payload,bytes,last_used_at)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,clock_timestamp()) ON CONFLICT(cache_key) DO UPDATE
		SET payload=EXCLUDED.payload,bytes=EXCLUDED.bytes,last_used_at=EXCLUDED.last_used_at
		WHERE analysis_feature_cache.item_id=EXCLUDED.item_id
		AND analysis_feature_cache.source_revision=EXCLUDED.source_revision
		AND analysis_feature_cache.profile_fingerprint=EXCLUDED.profile_fingerprint
		AND analysis_feature_cache.content_sha256=EXCLUDED.content_sha256
		AND analysis_feature_cache.algorithm_profile=EXCLUDED.algorithm_profile
		AND analysis_feature_cache.duration_ticks=EXCLUDED.duration_ticks`, key, source.ItemID,
		source.SourceRevision, profileFingerprint, value.ContentSHA256, value.AlgorithmProfile,
		source.DurationTicks, payload, len(payload))
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return ErrAnalysisSourceChanged
	}
	return trimAnalysisFeatureCache(tx, profile.FeatureCacheMaxBytes)
}

func trimAnalysisFeatureCache(tx OwnedTx, maximumBytes int64) error {
	// The catalog owner serializes cache writes with configuration changes.
	// Deterministic ties make eviction reproducible without exceeding either
	// the current profile's byte budget or the independent hard row bound.
	_, err := tx.Exec(`WITH ranked AS MATERIALIZED (
		SELECT cache_key,row_number() OVER (ORDER BY last_used_at DESC,cache_key) AS position,
			sum(bytes) OVER (ORDER BY last_used_at DESC,cache_key ROWS UNBOUNDED PRECEDING) AS retained_bytes
		FROM analysis_feature_cache)
		DELETE FROM analysis_feature_cache cache USING ranked
		WHERE cache.cache_key=ranked.cache_key AND (ranked.position>$1 OR ranked.retained_bytes>$2)`,
		analysisFeatureCacheMaxRows, maximumBytes)
	return err
}
