package ingest

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// canUseFlatMovieBulkUpsert reports whether all assets in a batch are flat
// movies with unique canonical keys and no container chapters, allowing a
// 4-statement bulk UNNEST transaction instead of ~450 single-row round-trips.
func canUseFlatMovieBulkUpsert(assets []ScannedAsset) bool {
	if len(assets) < 2 {
		return false
	}
	seen := make(map[string]struct{}, len(assets))
	for _, a := range assets {
		if a.Parsed.Kind != ItemKindMovie || a.Parsed.CanonicalKey == "" {
			return false
		}
		if len(a.Facts.Chapters) > 0 || len(a.SidecarSubtitles) > 0 {
			return false
		}
		if _, dup := seen[a.Parsed.CanonicalKey]; dup {
			return false
		}
		seen[a.Parsed.CanonicalKey] = struct{}{}
	}
	return true
}

func (r *PGRepository) upsertFlatMovieBatchBulk(
	ctx context.Context,
	tx pgx.Tx,
	libraryID int64,
	assets []ScannedAsset,
) ([]UpsertedRecord, error) {
	n := len(assets)
	canonicalKeys := make([]string, n)
	titles := make([]string, n)
	sortTitles := make([]string, n)
	years := make([]*int16, n)
	labels := make([]string, n)
	for i, a := range assets {
		canonicalKeys[i] = a.Parsed.CanonicalKey
		titles[i] = a.Parsed.Title
		sortTitles[i] = a.Parsed.SortTitle
		if a.Parsed.ReleaseYear > 0 {
			y := a.Parsed.ReleaseYear
			years[i] = &y
		}
		lbl := a.Parsed.VersionLabel
		if lbl == "" {
			lbl = DefaultVersionLabel
		}
		labels[i] = lbl
	}

	// 1. Bulk UNNEST upsert catalog_items.
	itemIDsByKey := make(map[string]int64, n)
	rows, err := tx.Query(ctx, `
		INSERT INTO catalog_items (library_id, kind, canonical_key, title, sort_title, release_year)
		SELECT $1, 'movie', ck, t, st, ry
		FROM unnest($2::text[], $3::text[], $4::text[], $5::smallint[]) AS u(ck, t, st, ry)
		ON CONFLICT (library_id, canonical_key) DO UPDATE SET
			title = COALESCE(NULLIF(catalog_items.title, ''), EXCLUDED.title),
			sort_title = COALESCE(NULLIF(catalog_items.sort_title, ''), EXCLUDED.sort_title),
			release_year = COALESCE(catalog_items.release_year, EXCLUDED.release_year),
			updated_at = now()
		RETURNING canonical_key, id`,
		libraryID, canonicalKeys, titles, sortTitles, years,
	)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var ck string
		var id int64
		if err := rows.Scan(&ck, &id); err != nil {
			rows.Close()
			return nil, err
		}
		itemIDsByKey[ck] = id
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	itemIDs := make([]int64, n)
	for i, ck := range canonicalKeys {
		itemIDs[i] = itemIDsByKey[ck]
	}

	// 2. Bulk lookup existing media_versions, then bulk insert only missing ones.
	versionIDs := make([]int64, n)
	existingVer := make(map[versionCacheKey]int64, n)
	vRows, err := tx.Query(ctx, `
		SELECT item_id, label, min(id)
		FROM media_versions
		WHERE item_id = ANY($1::bigint[])
		GROUP BY item_id, label`,
		itemIDs,
	)
	if err != nil {
		return nil, err
	}
	for vRows.Next() {
		var iid, vid int64
		var lbl string
		if err := vRows.Scan(&iid, &lbl, &vid); err != nil {
			vRows.Close()
			return nil, err
		}
		existingVer[versionCacheKey{itemID: iid, label: lbl}] = vid
	}
	vRows.Close()
	if err := vRows.Err(); err != nil {
		return nil, err
	}

	var insItemIDs []int64
	var insLabels []string
	var insIdx []int
	for i := 0; i < n; i++ {
		key := versionCacheKey{itemID: itemIDs[i], label: labels[i]}
		if vid, ok := existingVer[key]; ok {
			versionIDs[i] = vid
		} else {
			insItemIDs = append(insItemIDs, itemIDs[i])
			insLabels = append(insLabels, labels[i])
			insIdx = append(insIdx, i)
		}
	}
	if len(insItemIDs) > 0 {
		ivRows, err := tx.Query(ctx, `
			INSERT INTO media_versions (item_id, label, is_default)
			SELECT iid, lbl, true
			FROM unnest($1::bigint[], $2::text[]) AS u(iid, lbl)
			RETURNING id`,
			insItemIDs, insLabels,
		)
		if err != nil {
			return nil, err
		}
		pos := 0
		for ivRows.Next() {
			var vid int64
			if err := ivRows.Scan(&vid); err != nil {
				ivRows.Close()
				return nil, err
			}
			versionIDs[insIdx[pos]] = vid
			pos++
		}
		ivRows.Close()
		if err := ivRows.Err(); err != nil {
			return nil, err
		}
	}

	// 3. Bulk UNNEST upsert media_assets.
	partIdx := make([]int, n)
	relPaths := make([]string, n)
	fileSizes := make([]int64, n)
	mtimes := make([]int64, n)
	fps := make([]string, n)
	containers := make([]string, n)
	durations := make([]int64, n)
	bitrates := make([]int64, n)
	revs := make([]int32, n)
	probeSrcs := make([]string, n)
	for i, a := range assets {
		partIdx[i] = a.Parsed.PartIndex
		relPaths[i] = a.RelPath
		fileSizes[i] = a.FileSize
		mtimes[i] = a.MtimeNS
		fps[i] = a.Fingerprint
		containers[i] = a.Facts.Container
		durations[i] = a.Facts.DurationMS
		bitrates[i] = a.Facts.BitrateBPS
		rev := a.MediaRevision
		if rev <= 0 {
			rev = 1
		}
		revs[i] = rev
		ps := a.Facts.ProbeSource
		if ps != "ffprobe" {
			ps = "native"
		}
		probeSrcs[i] = ps
	}

	assetIDByPath := make(map[string]int64, n)
	revByPath := make(map[string]int32, n)
	aRows, err := tx.Query(ctx, `
		INSERT INTO media_assets (
			version_id, part_index, library_id, rel_path, file_size, mtime_ns,
			fingerprint, container, duration_ms, bitrate_bps, media_revision, status, probe_source
		)
		SELECT vid, pi, $1, rp, fs, mt, fp, c, dur, br, rev, 'active', ps
		FROM unnest(
			$2::bigint[], $3::integer[], $4::text[], $5::bigint[], $6::bigint[],
			$7::text[], $8::text[], $9::bigint[], $10::bigint[], $11::integer[], $12::text[]
		) AS u(vid, pi, rp, fs, mt, fp, c, dur, br, rev, ps)
		ON CONFLICT (library_id, rel_path) DO UPDATE SET
			version_id = EXCLUDED.version_id,
			part_index = EXCLUDED.part_index,
			file_size = EXCLUDED.file_size,
			mtime_ns = EXCLUDED.mtime_ns,
			fingerprint = EXCLUDED.fingerprint,
			container = EXCLUDED.container,
			duration_ms = EXCLUDED.duration_ms,
			bitrate_bps = EXCLUDED.bitrate_bps,
			media_revision = GREATEST(media_assets.media_revision + 1, EXCLUDED.media_revision),
			status = 'active',
			probe_source = EXCLUDED.probe_source,
			updated_at = now()
		RETURNING rel_path, id, media_revision`,
		libraryID, versionIDs, partIdx, relPaths, fileSizes, mtimes,
		fps, containers, durations, bitrates, revs, probeSrcs,
	)
	if err != nil {
		return nil, err
	}
	for aRows.Next() {
		var rp string
		var aid int64
		var rev int32
		if err := aRows.Scan(&rp, &aid, &rev); err != nil {
			aRows.Close()
			return nil, err
		}
		assetIDByPath[rp] = aid
		revByPath[rp] = rev
	}
	aRows.Close()
	if err := aRows.Err(); err != nil {
		return nil, err
	}

	// 4. Bulk replace media_streams only when streams exist.
	var sAssetIDs []int64
	var sIdx []int
	var sKinds, sCodecs, sProfiles, sChromas, sColorSp, sColorTr, sChLay, sLangs, sTitles []string
	var sDepths, sDV, sChs []int16
	var sWidths, sHeights, sRates []int
	var sDefs, sForced []bool
	allAssetIDs := make([]int64, n)
	for i, a := range assets {
		aid := assetIDByPath[a.RelPath]
		allAssetIDs[i] = aid
		for _, st := range a.Facts.Streams {
			sAssetIDs = append(sAssetIDs, aid)
			sIdx = append(sIdx, st.Index)
			sKinds = append(sKinds, string(st.Kind))
			sCodecs = append(sCodecs, st.Codec)
			sProfiles = append(sProfiles, st.Profile)
			sDepths = append(sDepths, int16(st.BitDepth))
			sChromas = append(sChromas, st.Chroma)
			sWidths = append(sWidths, st.Width)
			sHeights = append(sHeights, st.Height)
			sColorSp = append(sColorSp, st.ColorSpace)
			sColorTr = append(sColorTr, st.ColorTransfer)
			sDV = append(sDV, int16(st.DVProfile))
			sChs = append(sChs, int16(st.Channels))
			sChLay = append(sChLay, st.ChannelLayout)
			sRates = append(sRates, st.SampleRate)
			sLangs = append(sLangs, st.Language)
			sTitles = append(sTitles, st.Title)
			sDefs = append(sDefs, st.IsDefault)
			sForced = append(sForced, st.IsForced)
		}
	}
	if len(sAssetIDs) > 0 {
		if _, err := tx.Exec(ctx, `DELETE FROM media_streams WHERE asset_id = ANY($1::bigint[])`, allAssetIDs); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO media_streams (
				asset_id, stream_index, kind, codec, profile, bit_depth, chroma,
				width, height, color_space, color_transfer, dv_profile, channels,
				channel_layout, sample_rate, language, title, is_default, is_forced, is_external, blob_key
			)
			SELECT aid, idx, k, c, pr, bd, chm, w, h, cs, ct, dv, ch, cl, sr, lang, ttl, def, frc, false, ''
			FROM unnest(
				$1::bigint[], $2::integer[], $3::text[], $4::text[], $5::text[],
				$6::smallint[], $7::text[], $8::integer[], $9::integer[], $10::text[],
				$11::text[], $12::smallint[], $13::smallint[], $14::text[], $15::integer[],
				$16::text[], $17::text[], $18::boolean[], $19::boolean[]
			) AS u(aid, idx, k, c, pr, bd, chm, w, h, cs, ct, dv, ch, cl, sr, lang, ttl, def, frc)`,
			sAssetIDs, sIdx, sKinds, sCodecs, sProfiles, sDepths, sChromas,
			sWidths, sHeights, sColorSp, sColorTr, sDV, sChs, sChLay, sRates,
			sLangs, sTitles, sDefs, sForced,
		); err != nil {
			return nil, err
		}
	}

	records := make([]UpsertedRecord, n)
	for i, a := range assets {
		records[i] = UpsertedRecord{
			ItemID:        itemIDs[i],
			VersionID:     versionIDs[i],
			AssetID:       assetIDByPath[a.RelPath],
			RelPath:       a.RelPath,
			MediaRevision: revByPath[a.RelPath],
		}
	}
	return records, nil
}
