package library

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

type scannedMetadataBase struct {
	Name, SortName, Overview string
	IndexNumber              *int
}

type scannedMetadataOptions struct {
	Base          *scannedMetadataBase
	ForceEntities bool
	Auxiliary     bool
}

// syncScannedMetadata runs after the scanner has written its newly accepted
// automatic fields, inside that same owned transaction. It reads administrator
// state only now, never from a stale snapshot taken before probing a file.
func syncScannedMetadata(ctx context.Context, tx pgx.Tx, itemID string, options ...scannedMetadataOptions) error {
	var automatic, sourceKey, localSource, musicSource, onlineSource, previousOnlineBase, rawOverrides, rawLocks []byte
	var itemType, name, sortName, overview string
	var indexNumber, parentIndexNumber int
	var sortNameExplicit bool
	err := tx.QueryRow(ctx, `SELECT i.name, i.sort_name, i.overview, i.type, i.index_number, i.parent_index_number,
		i.local_metadata, ms.music_source, CASE WHEN ms.online_type=i.type THEN ms.online_source ELSE '{}'::jsonb END,
		ms.overrides, ms.locked_values, catalog_metadata_source_key(i), ms.automatic_sort_name_explicit,
		COALESCE(ms.online_base, '{}'::jsonb)
		FROM items i JOIN item_metadata_state ms ON ms.item_id = i.id
		WHERE i.id = $1 FOR UPDATE OF ms`, itemID).
		Scan(&name, &sortName, &overview, &itemType, &indexNumber, &parentIndexNumber,
			&localSource, &musicSource, &onlineSource, &rawOverrides, &rawLocks, &sourceKey, &sortNameExplicit,
			&previousOnlineBase)
	if err != nil {
		return fmt.Errorf("read scanned metadata state: %w", err)
	}
	var selected scannedMetadataOptions
	if len(options) != 0 {
		selected = options[0]
	}
	if selected.Base != nil {
		name, sortName, overview = selected.Base.Name, selected.Base.SortName, selected.Base.Overview
		if selected.Base.IndexNumber != nil {
			indexNumber = *selected.Base.IndexNumber
		}
	}
	music, extracted, err := decodeAcceptedMusicSource(musicSource)
	if err != nil {
		return err
	}
	musicHash, err := acceptedMusicMetadataHash(music, extracted)
	if err != nil {
		return err
	}
	if musicHash != "" {
		chosenName, err := acceptedMusicMetadataName(localSource, music, name)
		if err != nil {
			return err
		}
		if chosenName != name {
			local, err := metadataSourceObject(localSource)
			if err != nil {
				return err
			}
			var localSortName string
			if raw, found := local["SortName"]; found {
				if err := json.Unmarshal(raw, &localSortName); err != nil {
					return fmt.Errorf("read local music sort name: %w", err)
				}
			}
			if localSortName == "" {
				sortName = strings.ToLower(chosenName)
			}
			name = chosenName
		}
		key, err := metadataSourceObject(sourceKey)
		if err != nil {
			return err
		}
		key["MusicSourceHash"], err = json.Marshal(musicHash)
		if err != nil {
			return err
		}
		sourceKey, err = json.Marshal(key)
		if err != nil {
			return err
		}
	}
	mergedSource, err := mergeAcceptedMusicMetadata(localSource, music, extracted)
	if err != nil {
		return err
	}
	automaticSorted := false
	if string(onlineSource) == "{}" && !sortNameExplicit {
		fields, fieldErr := metadataSourceObject(mergedSource)
		if fieldErr != nil {
			return fieldErr
		}
		var sortTitle string
		if raw, present := fields["SortName"]; present {
			if json.Unmarshal(raw, &sortTitle) != nil {
				return ErrInvalidInput
			}
		}
		if sortTitle == "" {
			if err := tx.QueryRow(ctx, `WITH base AS (
				SELECT catalog_metadata_automatic_values($1, $2, $3, $4, $5, $6, $7::jsonb) AS val
			)
			SELECT jsonb_set(base.val, '{SortName}', to_jsonb(goby_generated_sort_name(base.val->>'Name', sort_remove_words,
				$9 OR EXISTS(SELECT 1 FROM item_theme_resources role WHERE role.resource_item_id=$8)
				OR EXISTS(SELECT 1 FROM item_extra_resources role WHERE role.resource_item_id=$8))))
			FROM base, managed_settings WHERE id = 1`,
				name, sortName, overview, itemType, indexNumber, parentIndexNumber, mergedSource, itemID, selected.Auxiliary).Scan(&automatic); err != nil {
				return fmt.Errorf("compose scanned automatic metadata: %w", err)
			}
			automaticSorted = true
		}
	}
	if !automaticSorted {
		if err := tx.QueryRow(ctx, "SELECT catalog_metadata_automatic_values($1, $2, $3, $4, $5, $6, $7::jsonb)",
			name, sortName, overview, itemType, indexNumber, parentIndexNumber, mergedSource).Scan(&automatic); err != nil {
			return fmt.Errorf("compose scanned automatic metadata: %w", err)
		}
	}
	if string(onlineSource) != "{}" {
		prunedOnline, onlinePruned, err := pruneSupersededOnlineProviderIDs(automatic, previousOnlineBase, onlineSource)
		if err != nil {
			return err
		}
		if onlinePruned {
			onlineSource = prunedOnline
			if _, err := tx.Exec(ctx, `UPDATE item_metadata_state SET online_base=$2, online_source=$3 WHERE item_id=$1
				AND (online_base IS DISTINCT FROM $2::jsonb OR online_source IS DISTINCT FROM $3::jsonb)`, itemID, automatic, onlineSource); err != nil {
				return err
			}
		} else {
			if _, err := tx.Exec(ctx, `UPDATE item_metadata_state SET online_base=$2 WHERE item_id=$1
				AND online_base IS DISTINCT FROM $2::jsonb`, itemID, automatic); err != nil {
				return err
			}
		}
		automatic, err = mergeOnlineSource(automatic, onlineSource)
		if err != nil {
			return err
		}
		mergedSource, err = mergeOnlineSource(mergedSource, onlineSource)
		if err != nil {
			return err
		}
	}
	overrides, err := metadataSourceObject(rawOverrides)
	if err != nil {
		return err
	}
	locks, err := metadataSourceObject(rawLocks)
	if err != nil {
		return err
	}
	activeOverrides := activeMetadataControls(itemType, overrides)
	activeLocks := activeMetadataControls(itemType, locks)
	if !automaticSorted {
		automatic, err = applyAutomaticSorting(ctx, tx, itemID, automatic, mergedSource, selected.Auxiliary, &sortNameExplicit)
		if err != nil {
			return err
		}
	}
	effective, _, err := composeMetadataValues(automatic, activeOverrides, activeLocks)
	if err != nil {
		return err
	}
	projection, err := buildMetadataProjection(mergedSource, activeOverrides, activeLocks, effective)
	if err != nil {
		return err
	}
	var changed, projectionChanged bool
	if err := tx.QueryRow(ctx, `WITH current AS (
		SELECT automatic IS DISTINCT FROM $2::jsonb OR source_key IS DISTINCT FROM $3::jsonb AS changed,
			effective IS DISTINCT FROM $4::jsonb AS projection_changed
		FROM item_metadata_state WHERE item_id = $1
	), updated AS (
		UPDATE item_metadata_state ms
		SET automatic = $2, source_key = $3, effective = $4,
			revision = ms.revision + CASE WHEN current.changed THEN 1 ELSE 0 END,
			updated_at = CASE WHEN current.changed THEN clock_timestamp() ELSE ms.updated_at END
		FROM current
		WHERE ms.item_id = $1 AND (current.changed OR current.projection_changed)
	)
	SELECT changed, projection_changed FROM current`,
		itemID, automatic, sourceKey, projection).Scan(&changed, &projectionChanged); err != nil {
		return fmt.Errorf("update scanned metadata state: %w", err)
	}
	return writeEffectiveMetadata(ctx, tx, itemID, effective, projection, true, projectionChanged || selected.ForceEntities)
}

// syncFreshOrdinaryNoNFOMetadata reconciles generated sort keys for a newly
// inserted ordinary non-Audio item with no local NFO metadata. The AFTER INSERT
// trigger already created item_metadata_state with empty controls, empty online
// and music sources, and a NULL effective projection; a fresh item also has no
// prior item_entities or auxiliary roles.
func syncFreshOrdinaryNoNFOMetadata(ctx context.Context, tx pgx.Tx, itemID, name string) error {
	var generated string
	if err := tx.QueryRow(ctx, `WITH generated AS (
			SELECT goby_generated_sort_name($2, sort_remove_words, false) AS sort_name
			FROM managed_settings WHERE id = 1
		), updated_meta AS (
			UPDATE item_metadata_state ms
			SET automatic = jsonb_set(ms.automatic, '{SortName}', to_jsonb(generated.sort_name)),
				automatic_sort_name_explicit = false,
				revision = ms.revision + CASE WHEN ms.automatic->>'SortName' IS DISTINCT FROM generated.sort_name THEN 1 ELSE 0 END,
				updated_at = CASE WHEN ms.automatic->>'SortName' IS DISTINCT FROM generated.sort_name THEN clock_timestamp() ELSE ms.updated_at END
			FROM generated
			WHERE ms.item_id = $1
			  AND (ms.automatic->>'SortName' IS DISTINCT FROM generated.sort_name OR ms.automatic_sort_name_explicit)
		), updated_item AS (
			UPDATE items i
			SET sort_name = generated.sort_name,
				updated_at = clock_timestamp()
			FROM generated
			WHERE i.id = $1 AND i.sort_name IS DISTINCT FROM generated.sort_name
		)
		SELECT sort_name FROM generated`, itemID, name).Scan(&generated); err != nil {
		return fmt.Errorf("sync fresh ordinary metadata: %w", err)
	}
	return nil
}
