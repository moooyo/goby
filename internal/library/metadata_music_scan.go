package library

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/moooyo/goby/internal/media"
)

func (state *scanState) queueMusicParent(id string) {
	if id == "" {
		return
	}
	if state.musicParents == nil {
		state.musicParents = make(map[string]bool)
	}
	state.musicParents[id] = true
}

func musicSourceFromProbe(probe *media.Info) (musicMetadataSource, bool) {
	if probe == nil || probe.EmbeddedMusic == nil || !validTrackMusic(*probe.EmbeddedMusic) {
		return musicMetadataSource{}, false
	}
	facts := probe.EmbeddedMusic
	source := musicMetadataSource{Version: musicSourceVersion, Name: facts.Title, Album: facts.Album,
		Artists: probeMusicCredits(facts.Artists, facts.Artist), AlbumArtists: probeMusicCredits(facts.AlbumArtists, facts.AlbumArtist)}
	extendedMusicSource(*facts, &source)
	return source, true
}

func validTrackMusic(facts media.MusicMetadata) bool {
	return media.ValidateMusicMetadata(facts) == nil
}

func encodeAcceptedMusicSource(source musicMetadataSource) ([]byte, error) {
	encoded, err := json.Marshal(source)
	if err != nil {
		return nil, fmt.Errorf("encode accepted music source: %w", err)
	}
	if _, extracted, err := decodeAcceptedMusicSource(encoded); err != nil || !extracted {
		return nil, fmt.Errorf("accepted music source is invalid")
	}
	return encoded, nil
}

func acceptedTrackMusic(raw []byte) (media.MusicMetadata, bool) {
	if len(raw) > musicSourceMaxBytes {
		return media.MusicMetadata{}, false
	}
	object, err := metadataSourceObject(raw)
	if err != nil || len(object) == 0 {
		return media.MusicMetadata{}, false
	}
	for field := range object {
		switch field {
		case "Version", "Title", "Album", "Artist", "AlbumArtist", "Artists", "AlbumArtists", "Composers", "Genres",
			"TrackNumber", "TrackTotal", "DiscNumber", "DiscTotal", "Year", "Date", "ProviderIDs":
		default:
			return media.MusicMetadata{}, false
		}
	}
	var facts media.MusicMetadata
	if json.Unmarshal(raw, &facts) != nil || facts.Version != media.CurrentMusicMetadataVersion {
		return media.MusicMetadata{}, false
	}
	for _, field := range []string{"Artists", "AlbumArtists", "Composers", "Genres", "TrackNumber", "TrackTotal", "DiscNumber", "DiscTotal", "Year", "ProviderIDs"} {
		if value, present := object[field]; present && bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			return media.MusicMetadata{}, false
		}
	}
	for _, field := range []struct {
		name  string
		value *string
	}{
		{name: "Title", value: &facts.Title},
		{name: "Album", value: &facts.Album},
		{name: "Artist", value: &facts.Artist},
		{name: "AlbumArtist", value: &facts.AlbumArtist},
		{name: "Date", value: &facts.Date},
	} {
		if value, exists := object[field.name]; exists {
			text, err := acceptedMusicText(value)
			if err != nil {
				return media.MusicMetadata{}, false
			}
			*field.value = text
		}
	}
	if !validTrackMusic(facts) {
		return media.MusicMetadata{}, false
	}
	return facts, true
}

func writeScannedMusicSource(ctx context.Context, tx pgx.Tx, itemID, itemType string, probe *media.Info) error {
	var encoded []byte
	if itemType == "Audio" {
		source, read := musicSourceFromProbe(probe)
		if !read {
			return nil
		}
		var err error
		encoded, err = encodeAcceptedMusicSource(source)
		if err != nil {
			return err
		}
	} else {
		encoded = []byte(`{}`)
	}
	if _, err := tx.Exec(ctx, `UPDATE item_metadata_state SET music_source = $2::jsonb
		WHERE item_id = $1 AND music_source IS DISTINCT FROM $2::jsonb`, itemID, encoded); err != nil {
		return fmt.Errorf("retain accepted music source: %w", err)
	}
	return nil
}

const acceptedMusicAlbumParentBatch = 128
const musicAlbumRefreshBatchSize = 16

// Album publication follows complete root enumeration. File transactions that
// succeeded before a later failure retain their own accepted probe facts, while
// incomplete roots retain their previous album source. Each album is published
// in its own owned transaction. Cancellation retains earlier committed albums
// as accepted facts and leaves albums not yet processed unchanged.
func (s *Store) refreshScannedMusicAlbums(ctx context.Context, libraryID string, parents, completeRoots map[string]bool) (int, error) {
	if len(parents) == 0 {
		return 0, nil
	}
	tx, err := s.beginOwnedTx(ctx)
	if err != nil {
		return 0, err
	}
	defer rollback(tx)
	parentIDs := make([]string, 0, len(parents))
	for id := range parents {
		parentIDs = append(parentIDs, id)
	}
	sort.Strings(parentIDs)
	albums := make(map[string]bool)
	for start := 0; start < len(parentIDs); start += acceptedMusicAlbumParentBatch {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		end := min(start+acceptedMusicAlbumParentBatch, len(parentIDs))
		var discovered, rootIDs []string
		// Each origin keeps its own path and stops at its nearest folder album.
		// At most one album per origin can reach the bounded result arrays. Use
		// QueryRow so the owned transaction retains its protected SQL context.
		err := tx.QueryRow(ctx, `WITH RECURSIVE music_album_ancestors AS (
			SELECT i.id AS origin_id, i.id, i.parent_id, i.library_id, i.root_id, i.type, i.is_folder, ARRAY[i.id] AS visited
			FROM items i WHERE i.id = ANY($1::text[]) AND i.library_id = $2 AND `+ordinaryItemSQL("i")+`
			UNION ALL
			SELECT child.origin_id, parent.id, parent.parent_id, parent.library_id, parent.root_id, parent.type, parent.is_folder,
				child.visited || parent.id FROM music_album_ancestors child JOIN items parent
				ON parent.id = child.parent_id AND parent.library_id = child.library_id
			WHERE NOT (child.type = 'MusicAlbum' AND child.is_folder) AND NOT parent.id = ANY(child.visited) AND `+ordinaryItemSQL("parent")+`
		), albums AS (
			SELECT DISTINCT id, COALESCE(root_id, '') AS root_id FROM music_album_ancestors
			WHERE type = 'MusicAlbum' AND is_folder
		) SELECT COALESCE(array_agg(id ORDER BY id), '{}'::text[]),
			COALESCE(array_agg(root_id ORDER BY id), '{}'::text[]) FROM albums`,
			parentIDs[start:end], libraryID).Scan(&discovered, &rootIDs)
		if err != nil {
			return 0, fmt.Errorf("resolve accepted music albums: %w", err)
		}
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		for index, albumID := range discovered {
			if completeRoots[rootIDs[index]] {
				albums[albumID] = true
			}
		}
	}
	albumIDs := make([]string, 0, len(albums))
	for id := range albums {
		albumIDs = append(albumIDs, id)
	}
	sort.Strings(albumIDs)
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("complete music album discovery: %w", err)
	}
	warnings := 0
	if len(albumIDs) > 0 {
		if err := ctx.Err(); err != nil {
			return warnings, err
		}
		// Publish the first album independently so first-album metadata appears
		// promptly and remains committed if the scan is cancelled shortly after,
		// then micro-batch remaining albums to amortize transaction fsync cost.
		ready, err := s.refreshOwnedMusicAlbum(ctx, libraryID, albumIDs[0])
		if err != nil {
			return warnings, err
		}
		if !ready {
			warnings++
		}
		albumIDs = albumIDs[1:]
	}
	for start := 0; start < len(albumIDs); start += musicAlbumRefreshBatchSize {
		if err := ctx.Err(); err != nil {
			return warnings, err
		}
		end := min(start+musicAlbumRefreshBatchSize, len(albumIDs))
		batch := albumIDs[start:end]
		if len(batch) == 1 {
			ready, err := s.refreshOwnedMusicAlbum(ctx, libraryID, batch[0])
			if err != nil {
				return warnings, err
			}
			if !ready {
				warnings++
			}
			continue
		}
		batchWarnings, err := s.refreshOwnedMusicAlbumBatch(ctx, libraryID, batch)
		if err == nil {
			warnings += batchWarnings
			continue
		}
		if ctx.Err() != nil {
			return warnings, err
		}
		// Batch failed and rolled back; isolate by refreshing each album individually.
		for _, albumID := range batch {
			ready, itemErr := s.refreshOwnedMusicAlbum(ctx, libraryID, albumID)
			if itemErr != nil {
				return warnings, itemErr
			}
			if !ready {
				warnings++
			}
		}
	}
	return warnings, nil
}

func (s *Store) refreshOwnedMusicAlbumBatch(ctx context.Context, libraryID string, albumIDs []string) (int, error) {
	tx, err := s.beginOwnedTx(ctx)
	if err != nil {
		return 0, err
	}
	defer rollback(tx)
	warnings := 0
	for _, albumID := range albumIDs {
		ready, err := refreshOwnedMusicAlbumTx(ctx, tx, libraryID, albumID)
		if err != nil {
			return 0, err
		}
		if !ready {
			warnings++
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit accepted music album batch: %w", err)
	}
	return warnings, nil
}

func (s *Store) refreshOwnedMusicAlbum(ctx context.Context, libraryID, albumID string) (bool, error) {
	tx, err := s.beginOwnedTx(ctx)
	if err != nil {
		return false, err
	}
	defer rollback(tx)
	ready, err := refreshOwnedMusicAlbumTx(ctx, tx, libraryID, albumID)
	if err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("commit accepted music album source: %w", err)
	}
	return ready, nil
}

func refreshOwnedMusicAlbumTx(ctx context.Context, tx pgx.Tx, libraryID, albumID string) (bool, error) {
	before, err := readScanCatalogItem(ctx, tx, albumID)
	if err != nil {
		return false, err
	}
	ready, err := refreshAcceptedMusicAlbum(ctx, tx, libraryID, albumID)
	if err != nil {
		return false, err
	}
	if ready && before.present && before.change.LibraryID == libraryID {
		after, err := readScanCatalogItem(ctx, tx, albumID)
		if err != nil {
			return false, err
		}
		before, err = musicAlbumCatalogSnapshot(before)
		if err != nil {
			return false, err
		}
		after, err = musicAlbumCatalogSnapshot(after)
		if err != nil {
			return false, err
		}
		// A changed accepted source can remain hidden by administrator controls.
		// Only the effective album and entity projection invalidates the catalog.
		if err := recordScanCatalogChange(tx, libraryID, before, after, false); err != nil {
			return false, err
		}
		if err := recordMusicAlbumReferenceChanges(ctx, tx, libraryID, albumID, before, after); err != nil {
			return false, err
		}
	}
	return ready, nil
}

func refreshAcceptedMusicAlbum(ctx context.Context, tx pgx.Tx, libraryID, albumID string) (bool, error) {
	var path, rootPath, existingName string
	var localSource []byte
	err := tx.QueryRow(ctx, `SELECT i.path, COALESCE(root.path, ''), i.name, i.local_metadata
		FROM items i JOIN item_metadata_state ms ON ms.item_id = i.id
		LEFT JOIN library_roots root ON root.id = i.root_id AND root.library_id = i.library_id
		WHERE i.id = $1 AND i.library_id = $2 AND i.type = 'MusicAlbum' AND i.is_folder AND `+ordinaryItemSQL("i")+`
		FOR UPDATE OF i, ms`, albumID, libraryID).Scan(&path, &rootPath, &existingName, &localSource)
	if errors.Is(err, pgx.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("lock accepted music album: %w", err)
	}
	queryCtx := ctx
	if owned, ok := tx.(*ownedTx); ok {
		// Finish the current accepted album on the ownership transaction's bounded
		// context, matching Exec/QueryRow without cancelling its lock connection.
		queryCtx = owned.ctx
	}
	encoded, ready, err := readAcceptedMusicAlbumSource(queryCtx, tx, libraryID, albumID, nil, nil)
	if err != nil || !ready {
		return false, err
	}
	result, err := tx.Exec(ctx, `UPDATE item_metadata_state SET music_source = $2::jsonb
		WHERE item_id = $1 AND music_source IS DISTINCT FROM $2::jsonb`, albumID, encoded)
	if err != nil {
		return false, fmt.Errorf("store accepted album source: %w", err)
	}
	if result.RowsAffected() == 0 {
		return true, nil
	}
	physicalPath := path
	if physicalPath == "" {
		physicalPath = rootPath
	}
	fallbackName := existingName
	if physicalPath != "" {
		fallbackName = cleanName(filepath.Base(physicalPath))
	}
	var local localMetadata
	if err := decodeLocalMetadata(localSource, &local); err != nil {
		return false, err
	}
	name, sortName, overview := describeFromLocal(fallbackName, local)
	if err := syncScannedMetadata(ctx, tx, albumID, scannedMetadataOptions{Base: &scannedMetadataBase{
		Name: name, SortName: sortName, Overview: overview,
	}}); err != nil {
		return false, err
	}
	return true, nil
}

const acceptedMusicAlbumReadBatch = 64

// Four accepted fields each contain at most metadataValueMaxName bytes. Even
// maximally escaped JSON fits this bound; larger jsonb projections are invalid.
const acceptedMusicAlbumTrackBytes = 32 << 10

// Reserve one bounded result page, source encoding, and query-array scratch in
// addition to retained rows. Per-row charges cover maps and decoded strings.
const acceptedMusicAlbumScratchBytes = 4 << 20

type acceptedMusicAlbumBudget struct {
	items int
	bytes int
}

func (budget *acceptedMusicAlbumBudget) retain(bytes int) bool {
	if bytes < 0 || budget.items >= scanReconciliationMaxItems || bytes > scanReconciliationMaxBytes-budget.bytes {
		return false
	}
	budget.items++
	budget.bytes += bytes
	return true
}

type acceptedMusicAlbumTrack struct {
	id                 string
	parentIndex, index int
	raw                []byte
}

// The caller has resolved a surviving ordinary MusicAlbum. Read the exact
// post-deletion membership when excluded is nonempty, without publishing it.
// Discovery and publication share these aggregation rules and bounded reads.
func readAcceptedMusicAlbumSource(ctx context.Context, tx pgx.Tx, libraryID, albumID string, excluded []string, budget *acceptedMusicAlbumBudget) ([]byte, bool, error) {
	if budget == nil {
		budget = &acceptedMusicAlbumBudget{bytes: acceptedMusicAlbumScratchBytes}
	}
	if excluded == nil {
		excluded = []string{}
	}
	queryCtx := ctx
	if owned, ok := tx.(*ownedTx); ok {
		queryCtx = owned.ctx
	}
	frontier := []string{albumID}
	seen := map[string]bool{albumID: true}
	var tracks []acceptedMusicAlbumTrack
	for depth := 0; len(frontier) != 0; depth++ {
		var next []string
		afterID := ""
		for {
			if err := ctx.Err(); err != nil {
				return nil, false, err
			}
			rows, err := tx.Query(queryCtx, `SELECT
				CASE WHEN octet_length(i.id)<=256 THEN i.id ELSE '' END,
				i.type='Audio' AND NOT i.is_folder,
				CASE WHEN i.type='Audio' AND NOT i.is_folder
					AND octet_length((i.media->'EmbeddedMusic')::text)<=$5
					THEN (i.media->'EmbeddedMusic')::text END,
				i.parent_index_number, i.index_number
				FROM items i WHERE i.parent_id=ANY($1::text[]) AND i.library_id=$2
				AND NOT (i.id=ANY($3::text[])) AND i.id>$4
				AND NOT (i.type='MusicAlbum' AND i.is_folder) AND `+ordinaryItemSQL("i")+`
				ORDER BY i.id LIMIT $6`, frontier, libraryID, excluded, afterID, acceptedMusicAlbumTrackBytes, acceptedMusicAlbumReadBatch)
			if err != nil {
				return nil, false, fmt.Errorf("read accepted album members: %w", err)
			}
			count, ready := 0, true
			for rows.Next() {
				var track acceptedMusicAlbumTrack
				var audio bool
				if err := rows.Scan(&track.id, &audio, &track.raw, &track.parentIndex, &track.index); err != nil {
					rows.Close()
					return nil, false, fmt.Errorf("scan accepted album member: %w", err)
				}
				count++
				afterID = track.id
				if !validCatalogLibraryIdentifier(track.id) || depth >= scanReconciliationMaxDepth ||
					!budget.retain(scanReconciliationItemBytes+len(track.id)+2*len(track.raw)) {
					ready = false
					continue
				}
				if seen[track.id] {
					continue
				}
				seen[track.id] = true
				next = append(next, track.id)
				if audio {
					tracks = append(tracks, track)
				}
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return nil, false, fmt.Errorf("finish accepted album member read: %w", err)
			}
			if err := ctx.Err(); err != nil {
				return nil, false, err
			}
			if !ready {
				return nil, false, nil
			}
			if count < acceptedMusicAlbumReadBatch {
				break
			}
		}
		frontier = next
	}
	if len(tracks) > 1 {
		// Preserve PostgreSQL's existing ID collation for equal track numbers,
		// including restored legacy IDs. Sort only the bounded facts already read.
		ids := make([]string, len(tracks))
		parentIndexes, indexes := make([]int32, len(tracks)), make([]int32, len(tracks))
		for index, track := range tracks {
			ids[index], parentIndexes[index], indexes[index] = track.id, int32(track.parentIndex), int32(track.index)
		}
		rows, err := tx.Query(queryCtx, `SELECT member.ordinal FROM
			unnest($1::text[],$2::integer[],$3::integer[]) WITH ORDINALITY
			AS member(id,parent_index_number,index_number,ordinal)
			ORDER BY member.parent_index_number,member.index_number,member.id`, ids, parentIndexes, indexes)
		if err != nil {
			return nil, false, fmt.Errorf("order accepted album members: %w", err)
		}
		ordered := make([]acceptedMusicAlbumTrack, 0, len(tracks))
		for rows.Next() {
			var position int
			if err := rows.Scan(&position); err != nil {
				rows.Close()
				return nil, false, fmt.Errorf("read accepted album member order: %w", err)
			}
			if position < 1 || position > len(tracks) || len(ordered) == len(tracks) {
				rows.Close()
				return nil, false, fmt.Errorf("accepted album member order is invalid")
			}
			ordered = append(ordered, tracks[position-1])
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, false, fmt.Errorf("finish accepted album member order: %w", err)
		}
		if len(ordered) != len(tracks) {
			return nil, false, fmt.Errorf("accepted album member order is incomplete")
		}
		tracks = ordered
	}
	source := musicMetadataSource{Version: musicSourceVersion, Artists: []string{}, AlbumArtists: []string{}}
	var extended albumMusicMetadata
	seenArtists := make(map[string]bool)
	var uniformAlbum string
	var uniformArtist, uniformAlbumArtist []string
	allAlbums, allArtists, readAll, withinBounds := true, true, true, true
	allAlbumArtists, noAlbumArtists := true, true
	memberCount := 0
	for _, track := range tracks {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		facts, accepted := acceptedTrackMusic(track.raw)
		if !accepted {
			readAll = false
			continue
		}
		if memberCount == 0 {
			uniformAlbum, uniformArtist, uniformAlbumArtist = facts.Album, probeMusicCredits(facts.Artists, facts.Artist), probeMusicCredits(facts.AlbumArtists, facts.AlbumArtist)
		}
		memberCount++
		withinBounds = extended.add(facts) && withinBounds
		allAlbums = allAlbums && strings.TrimSpace(facts.Album) != "" && facts.Album == uniformAlbum
		artists, albumArtists := probeMusicCredits(facts.Artists, facts.Artist), probeMusicCredits(facts.AlbumArtists, facts.AlbumArtist)
		allArtists = allArtists && len(artists) > 0 && slices.Equal(artists, uniformArtist)
		albumArtistPresent := len(albumArtists) > 0
		allAlbumArtists = allAlbumArtists && albumArtistPresent && slices.Equal(albumArtists, uniformAlbumArtist)
		noAlbumArtists = noAlbumArtists && !albumArtistPresent
		for _, artist := range artists {
			if !seenArtists[artist] {
				if len(source.Artists) == musicSourceMaxEntries {
					withinBounds = false
					continue
				}
				source.Artists = append(source.Artists, artist)
				seenArtists[artist] = true
			}
		}
	}
	if !readAll || !withinBounds {
		return nil, false, nil
	}
	if memberCount > 0 && allAlbums {
		source.Name, source.Album = uniformAlbum, uniformAlbum
	}
	// Explicit album artists win only with complete agreement. The historical
	// track-artist fallback applies only when no member supplies album_artist;
	// partial or conflicting explicit facts must not be hidden by that fallback.
	if memberCount > 0 {
		if allAlbumArtists {
			source.AlbumArtists = uniformAlbumArtist
		} else if noAlbumArtists && allArtists {
			source.AlbumArtists = uniformArtist
		}
	}
	extended.apply(&source)
	encoded, err := encodeAcceptedMusicSource(source)
	if err != nil {
		return nil, false, nil
	}
	return encoded, true, nil
}
