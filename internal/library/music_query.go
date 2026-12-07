package library

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// The album filter follows the same physical relationship as the Audio DTO.
// A MusicAlbum itself is its album scope; an Audio item uses its nearest
// same-library album, without crossing a corrupt parent cycle.
var physicalMusicAlbumIDSQL = `(CASE WHEN i.type = 'MusicAlbum' AND i.is_folder THEN i.id
	WHEN i.type IN ('Audio', 'MusicVideo') THEN COALESCE(
		(SELECT p.id FROM items p WHERE p.id = i.parent_id AND p.library_id = i.library_id AND p.id <> i.id
			AND p.type = 'MusicAlbum' AND p.is_folder AND ` + ordinaryItemSQL("p") + `),
		(` + itemAlbumAncestorsSQL + `
		SELECT id FROM album_ancestors WHERE type = 'MusicAlbum' AND is_folder ORDER BY depth LIMIT 1))
	END)`

// fastItemAlbumColumn resolves a track's physical album in one primary-key
// lookup when the direct parent is a visible MusicAlbum folder, falling back
// to the recursive album_ancestors CTE only for nested disc/subfolder layouts.
var fastItemAlbumColumn = `CASE WHEN i.type IN ('Audio', 'MusicVideo') THEN COALESCE(
	(SELECT jsonb_build_object('ID', p.id, 'Name', p.name, 'AlbumArtists', (
		SELECT COALESCE(jsonb_agg(jsonb_build_object('ID', entity.id, 'Name', association.display_name)
			ORDER BY association.position, entity.id), '[]'::jsonb)
		FROM item_entities association JOIN catalog_entities entity ON entity.id = association.entity_id
		WHERE association.item_id = p.id AND entity.kind = 'MusicArtist'
			AND association.credit_group = 2 AND association.credit_type = 'AlbumArtist'
	)) FROM items p WHERE p.id = i.parent_id AND p.library_id = i.library_id AND p.id <> i.id
		AND p.type = 'MusicAlbum' AND p.is_folder AND ` + ordinaryItemSQL("p") + `),
	(` + itemAlbumAncestorsSQL + `
	SELECT jsonb_build_object('ID', id, 'Name', name, 'AlbumArtists', (
		SELECT COALESCE(jsonb_agg(jsonb_build_object('ID', entity.id, 'Name', association.display_name)
			ORDER BY association.position, entity.id), '[]'::jsonb)
		FROM item_entities association JOIN catalog_entities entity ON entity.id = association.entity_id
		WHERE association.item_id = album_ancestors.id AND entity.kind = 'MusicArtist'
			AND association.credit_group = 2 AND association.credit_type = 'AlbumArtist'
	)) FROM album_ancestors
	WHERE type = 'MusicAlbum' AND is_folder ORDER BY depth LIMIT 1)
) END`

func withFastMusicAlbumColumn(columns string) string {
	return strings.Replace(columns, itemAlbumColumn, fastItemAlbumColumn, 1)
}

// Choose the complete effective album-artist group before matching an artist.
// Own persisted music credits take precedence; only their absence inherits the
// nearest physical album. Other item types never gain music membership.
var effectiveMusicAlbumArtistItemSQL = `(CASE WHEN i.type IN ('Audio', 'MusicVideo', 'MusicAlbum') THEN
	CASE WHEN EXISTS (SELECT 1 FROM item_entities own_album_credit
		JOIN catalog_entities own_album_artist ON own_album_artist.id = own_album_credit.entity_id
		WHERE own_album_credit.item_id = i.id AND own_album_artist.kind = 'MusicArtist'
		AND own_album_credit.credit_group = 2 AND own_album_credit.credit_type = 'AlbumArtist')
	THEN i.id ELSE ` + physicalMusicAlbumIDSQL + ` END
	END)`

func normalizeMusicFilters(query Query) (Query, error) {
	for _, value := range []string{query.ArtistStartsWithOrGreater, query.AlbumArtistStartsWithOrGreater} {
		if len(value) > 256 || !utf8.ValidString(value) || strings.IndexFunc(value, unicode.IsControl) >= 0 {
			return Query{}, ErrInvalidInput
		}
	}
	for _, values := range [][]int64{query.ArtistIds, query.AlbumArtistIds} {
		if len(values) > 1024 {
			return Query{}, ErrInvalidInput
		}
		for _, id := range values {
			if id <= 0 {
				return Query{}, ErrInvalidInput
			}
		}
	}
	for _, values := range [][]string{query.AlbumIds, query.ExcludeItemIds, query.ListItemIds} {
		if len(values) > 1024 {
			return Query{}, ErrInvalidInput
		}
		for _, id := range values {
			if id == "" || len(id) > 256 || !utf8.ValidString(id) || strings.TrimSpace(id) != id || strings.IndexFunc(id, unicode.IsControl) >= 0 {
				return Query{}, ErrInvalidInput
			}
		}
	}
	query.ArtistIds = append([]int64(nil), query.ArtistIds...)
	query.AlbumArtistIds = append([]int64(nil), query.AlbumArtistIds...)
	query.AlbumIds = append([]string(nil), query.AlbumIds...)
	query.ExcludeItemIds = append([]string(nil), query.ExcludeItemIds...)
	query.ListItemIds = append([]string(nil), query.ListItemIds...)
	return query, nil
}

func addMusicConditions(query Query, conditions []string, args []any) ([]string, []any) {
	for _, bound := range []struct{ role, value string }{
		{"Artist", query.ArtistStartsWithOrGreater}, {"AlbumArtist", query.AlbumArtistStartsWithOrGreater},
	} {
		if bound.value != "" {
			args = append(args, bound.value)
			conditions = append(conditions, fmt.Sprintf("%s >= lower($%d::text)", itemMusicArtistSortSQL(bound.role), len(args)))
		}
	}
	if len(query.ArtistIds) != 0 {
		args = append(args, query.ArtistIds)
		conditions = append(conditions, fmt.Sprintf(`EXISTS (SELECT 1 FROM item_entities association
			JOIN catalog_entities entity ON entity.id = association.entity_id
			WHERE association.item_id = i.id AND entity.kind = 'MusicArtist'
			AND association.credit_group = 1 AND association.credit_type = 'Artist' AND entity.id = ANY($%d::bigint[]))`, len(args)))
	}
	if len(query.AlbumArtistIds) != 0 {
		args = append(args, query.AlbumArtistIds)
		conditions = append(conditions, fmt.Sprintf(`EXISTS (SELECT 1 FROM item_entities association
			JOIN catalog_entities entity ON entity.id = association.entity_id
			WHERE association.item_id = `+effectiveMusicAlbumArtistItemSQL+` AND entity.kind = 'MusicArtist'
			AND association.credit_group = 2 AND association.credit_type = 'AlbumArtist' AND entity.id = ANY($%d::bigint[]))`, len(args)))
	}
	if len(query.AlbumIds) != 0 {
		args = append(args, query.AlbumIds)
		conditions = append(conditions, fmt.Sprintf(physicalMusicAlbumIDSQL+" = ANY($%d::text[])", len(args)))
	}
	if len(query.ExcludeItemIds) != 0 {
		args = append(args, query.ExcludeItemIds)
		conditions = append(conditions, fmt.Sprintf("NOT (i.id = ANY($%d::text[]))", len(args)))
	}
	return conditions, args
}
