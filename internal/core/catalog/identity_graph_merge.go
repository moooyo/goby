package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/moooyo/goby/internal/platform/pg"
)

type rawUserState struct {
	userID            int64
	watched           bool
	positionMS        int64
	playCount         int32
	favorite          bool
	lastPlayedAt      *time.Time
	positionUpdatedAt *time.Time
	watchedUpdatedAt  *time.Time
	favoriteUpdatedAt *time.Time
}

func maxTimePtr(a, b *time.Time) *time.Time {
	switch {
	case a == nil:
		return b
	case b == nil:
		return a
	case b.After(*a):
		return b
	default:
		return a
	}
}

func coalesceTimePtr(primary, fallback *time.Time) *time.Time {
	if primary != nil {
		return primary
	}
	return fallback
}

func mergeUserPlaystates(states []rawUserState) rawUserState {
	if len(states) == 0 {
		return rawUserState{}
	}
	var watched, favorite bool
	var playCount int32
	var posUpdatedAt, watUpdatedAt, favUpdatedAt *time.Time
	latest := states[0]
	for i, st := range states {
		watched = watched || st.watched
		favorite = favorite || st.favorite
		playCount += st.playCount
		posUpdatedAt = maxTimePtr(posUpdatedAt, coalesceTimePtr(st.positionUpdatedAt, st.lastPlayedAt))
		watUpdatedAt = maxTimePtr(watUpdatedAt, st.watchedUpdatedAt)
		favUpdatedAt = maxTimePtr(favUpdatedAt, st.favoriteUpdatedAt)
		if i > 0 && isNewerPlaystate(st.lastPlayedAt, st.positionMS, latest.lastPlayedAt, latest.positionMS) {
			latest = st
		}
	}
	posMS := latest.positionMS
	if watched {
		posMS = 0
	}
	return rawUserState{
		userID:            states[0].userID,
		watched:           watched,
		positionMS:        posMS,
		playCount:         playCount,
		favorite:          favorite,
		lastPlayedAt:      latest.lastPlayedAt,
		positionUpdatedAt: posUpdatedAt,
		watchedUpdatedAt:  watUpdatedAt,
		favoriteUpdatedAt: favUpdatedAt,
	}
}

type rawCatalogMetadata struct {
	itemID       int64
	overview     string
	tagline      string
	studioNames  []string
	genres       []string
	tags         []string
	ratings      map[string]any
	artwork      map[string]any
	extra        map[string]any
	lockedFields []string
}

func mergeCatalogMetadataTx(ctx context.Context, tx pgx.Tx, targetItemID int64, allIDs []int64) error {
	rows, err := tx.Query(ctx, `
		SELECT
			id, overview, tagline, studio_names, genres, tags,
			ratings, artwork, extra, locked_fields
		FROM catalog_items
		WHERE id = ANY($1::bigint[])
		ORDER BY id ASC
		FOR UPDATE`, allIDs)
	if err != nil {
		return fmt.Errorf("catalog: load merge metadata: %w", err)
	}
	var targetMeta *rawCatalogMetadata
	var sourceMetas []rawCatalogMetadata
	for rows.Next() {
		var (
			m                               rawCatalogMetadata
			ratingsRaw, artworkRaw, extJSON []byte
		)
		if err := rows.Scan(
			&m.itemID, &m.overview, &m.tagline, &m.studioNames, &m.genres, &m.tags,
			&ratingsRaw, &artworkRaw, &extJSON, &m.lockedFields,
		); err != nil {
			rows.Close()
			return fmt.Errorf("catalog: scan merge metadata: %w", err)
		}
		if len(ratingsRaw) > 0 {
			_ = json.Unmarshal(ratingsRaw, &m.ratings)
		}
		if len(artworkRaw) > 0 {
			_ = json.Unmarshal(artworkRaw, &m.artwork)
		}
		if len(extJSON) > 0 {
			_ = json.Unmarshal(extJSON, &m.extra)
		}
		if m.itemID == targetItemID {
			cp := m
			targetMeta = &cp
		} else {
			sourceMetas = append(sourceMetas, m)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("catalog: iterate merge metadata: %w", err)
	}

	if targetMeta == nil && len(sourceMetas) == 0 {
		return nil
	}

	merged := mergeCatalogMetadata(targetMeta, sourceMetas)

	ratingsBytes := marshalJSONObject(merged.ratings)
	artworkBytes := marshalJSONObject(merged.artwork)
	extraBytes := marshalJSONObject(merged.extra)

	if _, err := tx.Exec(ctx, `
		UPDATE catalog_items
		SET overview            = $2,
		    tagline             = $3,
		    studio_names        = $4,
		    genres              = $5,
		    tags                = $6,
		    ratings             = $7::jsonb,
		    artwork             = $8::jsonb,
		    extra               = $9::jsonb,
		    locked_fields       = $10,
		    metadata_updated_at = now(),
		    updated_at          = now()
		WHERE id = $1`,
		targetItemID, merged.overview, merged.tagline,
		nonNilStrings(merged.studioNames), pg.NormalizeLowerTags(merged.genres), pg.NormalizeLowerTags(merged.tags),
		string(ratingsBytes), string(artworkBytes), string(extraBytes),
		nonNilStrings(merged.lockedFields),
	); err != nil {
		return fmt.Errorf("catalog: update merged metadata: %w", err)
	}
	return nil
}

func mergeCatalogMetadata(target *rawCatalogMetadata, sources []rawCatalogMetadata) rawCatalogMetadata {
	out := rawCatalogMetadata{
		ratings: make(map[string]any),
		artwork: make(map[string]any),
		extra:   make(map[string]any),
	}
	locked := make(map[string]struct{})
	if target != nil {
		out.overview = target.overview
		out.tagline = target.tagline
		out.studioNames = append([]string(nil), target.studioNames...)
		out.genres = append([]string(nil), target.genres...)
		out.tags = normalizeBlockedTagsLower(target.tags)
		out.lockedFields = append([]string(nil), target.lockedFields...)
		for _, f := range target.lockedFields {
			locked[strings.ToLower(strings.TrimSpace(f))] = struct{}{}
		}
		maps.Copy(out.ratings, target.ratings)
		maps.Copy(out.artwork, target.artwork)
		maps.Copy(out.extra, target.extra)
	}
	isLocked := func(names ...string) bool {
		if _, all := locked["all"]; all {
			return true
		}
		if _, star := locked["*"]; star {
			return true
		}
		for _, n := range names {
			if _, ok := locked[n]; ok {
				return true
			}
		}
		return false
	}

	for _, src := range sources {
		if out.overview == "" && src.overview != "" && !isLocked("overview") {
			out.overview = src.overview
		}
		if out.tagline == "" && src.tagline != "" && !isLocked("tagline") {
			out.tagline = src.tagline
		}
		if !isLocked("genres") {
			out.genres = unionStringsCI(out.genres, src.genres, false)
		}
		if !isLocked("tags") {
			out.tags = unionStringsCI(out.tags, src.tags, true)
		}
		if !isLocked("studios", "studio_names") {
			out.studioNames = unionStringsCI(out.studioNames, src.studioNames, false)
		}
		if !isLocked("artwork") {
			for k, v := range src.artwork {
				if existing, ok := out.artwork[k]; !ok || existing == nil || existing == "" {
					if v != nil && v != "" {
						out.artwork[k] = v
					}
				}
			}
		}
		if !isLocked("ratings") {
			for k, v := range src.ratings {
				if _, ok := out.ratings[k]; !ok {
					out.ratings[k] = v
				}
			}
		}
		if !isLocked("extra") {
			for k, v := range src.extra {
				if _, ok := out.extra[k]; !ok {
					out.extra[k] = v
				}
			}
		}
	}
	return out
}

func unionStringsCI(base, add []string, forceLower bool) []string {
	seen := make(map[string]struct{}, len(base)+len(add))
	out := make([]string, 0, len(base)+len(add))
	appendList := func(list []string) {
		for _, raw := range list {
			s := strings.TrimSpace(raw)
			if s == "" {
				continue
			}
			key := strings.ToLower(s)
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			if forceLower {
				out = append(out, key)
			} else {
				out = append(out, s)
			}
		}
	}
	appendList(base)
	appendList(add)
	return out
}

func nonNilStrings(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func marshalJSONObject(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil || len(b) == 0 || string(b) == "null" {
		return []byte("{}")
	}
	return b
}

func isNewerPlaystate(candTime *time.Time, candPos int64, bestTime *time.Time, bestPos int64) bool {
	switch {
	case candTime != nil && bestTime == nil:
		return true
	case candTime == nil && bestTime != nil:
		return false
	case candTime != nil && bestTime != nil:
		if candTime.After(*bestTime) {
			return true
		}
		if candTime.Before(*bestTime) {
			return false
		}
	}
	return candPos > bestPos
}

func makeIdentitySortTitle(title string) string {
	trimmed := strings.TrimSpace(title)
	lower := strings.ToLower(trimmed)
	for _, prefix := range []string{"the ", "an ", "a "} {
		if strings.HasPrefix(lower, prefix) && len(trimmed) > len(prefix) {
			return strings.TrimSpace(trimmed[len(prefix):])
		}
	}
	return trimmed
}
