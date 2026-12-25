package identitygraph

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

// RawUserState holds one user_item_state row participating in a lossless merge.
type RawUserState struct {
	UserID            int64
	Watched           bool
	PositionMS        int64
	PlayCount         int32
	Favorite          bool
	LastPlayedAt      *time.Time
	PositionUpdatedAt *time.Time
	WatchedUpdatedAt  *time.Time
	FavoriteUpdatedAt *time.Time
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

// MergeUserPlaystates losslessly combines multiple playstate records for one
// user across merged catalog items.
func MergeUserPlaystates(states []RawUserState) RawUserState {
	if len(states) == 0 {
		return RawUserState{}
	}
	var watched, favorite bool
	var playCount int32
	var posUpdatedAt, watUpdatedAt, favUpdatedAt *time.Time
	latest := states[0]
	for i, st := range states {
		watched = watched || st.Watched
		favorite = favorite || st.Favorite
		playCount += st.PlayCount
		posUpdatedAt = maxTimePtr(posUpdatedAt, coalesceTimePtr(st.PositionUpdatedAt, st.LastPlayedAt))
		watUpdatedAt = maxTimePtr(watUpdatedAt, st.WatchedUpdatedAt)
		favUpdatedAt = maxTimePtr(favUpdatedAt, st.FavoriteUpdatedAt)
		if i > 0 && isNewerPlaystate(st.LastPlayedAt, st.PositionMS, latest.LastPlayedAt, latest.PositionMS) {
			latest = st
		}
	}
	posMS := latest.PositionMS
	if watched {
		posMS = 0
	}
	return RawUserState{
		UserID:            states[0].UserID,
		Watched:           watched,
		PositionMS:        posMS,
		PlayCount:         playCount,
		Favorite:          favorite,
		LastPlayedAt:      latest.LastPlayedAt,
		PositionUpdatedAt: posUpdatedAt,
		WatchedUpdatedAt:  watUpdatedAt,
		FavoriteUpdatedAt: favUpdatedAt,
	}
}

// RawCatalogMetadata holds one catalog_items metadata snapshot participating in a merge.
type RawCatalogMetadata struct {
	ItemID       int64
	Overview     string
	Tagline      string
	StudioNames  []string
	Genres       []string
	Tags         []string
	Ratings      map[string]any
	Artwork      map[string]any
	Extra        map[string]any
	LockedFields []string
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
	var targetMeta *RawCatalogMetadata
	var sourceMetas []RawCatalogMetadata
	for rows.Next() {
		var (
			m                               RawCatalogMetadata
			ratingsRaw, artworkRaw, extJSON []byte
		)
		if err := rows.Scan(
			&m.ItemID, &m.Overview, &m.Tagline, &m.StudioNames, &m.Genres, &m.Tags,
			&ratingsRaw, &artworkRaw, &extJSON, &m.LockedFields,
		); err != nil {
			rows.Close()
			return fmt.Errorf("catalog: scan merge metadata: %w", err)
		}
		if len(ratingsRaw) > 0 {
			_ = json.Unmarshal(ratingsRaw, &m.Ratings)
		}
		if len(artworkRaw) > 0 {
			_ = json.Unmarshal(artworkRaw, &m.Artwork)
		}
		if len(extJSON) > 0 {
			_ = json.Unmarshal(extJSON, &m.Extra)
		}
		if m.ItemID == targetItemID {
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

	merged := MergeCatalogMetadata(targetMeta, sourceMetas)

	ratingsBytes := marshalJSONObject(merged.Ratings)
	artworkBytes := marshalJSONObject(merged.Artwork)
	extraBytes := marshalJSONObject(merged.Extra)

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
		targetItemID, merged.Overview, merged.Tagline,
		nonNilStrings(merged.StudioNames), pg.NormalizeLowerTags(merged.Genres), pg.NormalizeLowerTags(merged.Tags),
		string(ratingsBytes), string(artworkBytes), string(extraBytes),
		nonNilStrings(merged.LockedFields),
	); err != nil {
		return fmt.Errorf("catalog: update merged metadata: %w", err)
	}
	return nil
}

// MergeCatalogMetadata merges source metadata into target while preserving
// target's non-empty fields and locked_fields.
func MergeCatalogMetadata(target *RawCatalogMetadata, sources []RawCatalogMetadata) RawCatalogMetadata {
	out := RawCatalogMetadata{
		Ratings: make(map[string]any),
		Artwork: make(map[string]any),
		Extra:   make(map[string]any),
	}
	locked := make(map[string]struct{})
	if target != nil {
		out.Overview = target.Overview
		out.Tagline = target.Tagline
		out.StudioNames = append([]string(nil), target.StudioNames...)
		out.Genres = append([]string(nil), target.Genres...)
		out.Tags = pg.NormalizeLowerTags(target.Tags)
		out.LockedFields = append([]string(nil), target.LockedFields...)
		for _, f := range target.LockedFields {
			locked[strings.ToLower(strings.TrimSpace(f))] = struct{}{}
		}
		maps.Copy(out.Ratings, target.Ratings)
		maps.Copy(out.Artwork, target.Artwork)
		maps.Copy(out.Extra, target.Extra)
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
		if out.Overview == "" && src.Overview != "" && !isLocked("overview") {
			out.Overview = src.Overview
		}
		if out.Tagline == "" && src.Tagline != "" && !isLocked("tagline") {
			out.Tagline = src.Tagline
		}
		if !isLocked("genres") {
			out.Genres = unionStringsCI(out.Genres, src.Genres, false)
		}
		if !isLocked("tags") {
			out.Tags = unionStringsCI(out.Tags, src.Tags, true)
		}
		if !isLocked("studios", "studio_names") {
			out.StudioNames = unionStringsCI(out.StudioNames, src.StudioNames, false)
		}
		if !isLocked("artwork") {
			for k, v := range src.Artwork {
				if existing, ok := out.Artwork[k]; !ok || existing == nil || existing == "" {
					if v != nil && v != "" {
						out.Artwork[k] = v
					}
				}
			}
		}
		if !isLocked("ratings") {
			for k, v := range src.Ratings {
				if _, ok := out.Ratings[k]; !ok {
					out.Ratings[k] = v
				}
			}
		}
		if !isLocked("extra") {
			for k, v := range src.Extra {
				if _, ok := out.Extra[k]; !ok {
					out.Extra[k] = v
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
