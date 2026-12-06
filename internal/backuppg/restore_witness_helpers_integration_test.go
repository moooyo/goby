//go:build linux

package backuppg

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

func seedSelectedPhase2ArchiveWitness(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()
	picture := image.NewNRGBA(image.Rect(0, 0, 2, 1))
	picture.SetNRGBA(0, 0, color.NRGBA{R: 255, G: 127, B: 63, A: 255})
	picture.SetNRGBA(1, 0, color.NRGBA{R: 15, G: 31, B: 63, A: 127})
	var imageBytes bytes.Buffer
	if err := png.Encode(&imageBytes, picture); err != nil {
		t.Fatalf("encode the private cue and cover storage witness: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO libraries(id,name,collection_type)
		VALUES('phase2-library','Media Operation Archive','movies');
		INSERT INTO library_roots(id,library_id,path,allowed_path,relative_path)
		VALUES('phase2-root','phase2-library','/synthetic/phase2','/synthetic','phase2');
		INSERT INTO items(id,library_id,root_id,name,sort_name,type,path,relative_path,file_identity,file_size,modified_at,media)
		SELECT 'phase2-'||name,'phase2-library','phase2-root',name,name,kind,
		 '/synthetic/phase2/'||name||'.mkv',name||'.mkv','retained-'||name,4096,'2020-01-03T00:00:00Z',
		 '{"ProbeVersion":6,"DurationTicks":90000000,"Container":"mkv","Streams":[]}'::jsonb
		FROM (VALUES('review','Movie'),('published','Movie'),('prepared','Movie'),('committed','Movie'),
		 ('running','Movie'),('cover','Audio'),('no-cover','Audio'),('failed-cover','Audio')) AS fixture(name,kind);
		INSERT INTO media_operations(id,kind,revision,item_id,library_id,root_id,source_item_id,source_library_id,source_root_id,
		 request_actor_id,request_credential_id,request_id,request_fingerprint,media_source_id,source_revision,stream_index,
		 parameters,source_snapshot,execution_snapshot,state,worker_token,progress_stage,processed,total,
		 result_summary,result_hash,publication_phase,journal,apply_actor_id,apply_credential_id,
		 apply_request_id,apply_fingerprint,apply_revision,created_at,updated_at,started_at,finished_at)
		SELECT repeat(letter,32),kind,9007199254740993,'phase2-'||name,'phase2-library','phase2-root',
		 'phase2-'||name,'phase2-library','phase2-root','backup-admin','old-native-credential','archive-'||name,
		 decode(repeat(letter,64),'hex'),'mediasource_phase2-'||name,'retained-source-'||name,2,
		 CASE WHEN kind='subtitle_ocr' THEN '{"ModelIds":["eng"],"OutputFormat":"srt","Language":"en","Title":"Reviewed caption"}'::jsonb
		 ELSE '{"Profile":"matroska-v1"}'::jsonb END,
		 jsonb_build_object('ItemID','phase2-'||name,'RelativePath',name||'.mkv','FileIdentity','retained-'||name,
		  'Media',jsonb_build_object('DurationTicks',90000000),'ExactInteger',9007199254740993),
		 '{"Tool":"private-execution-witness","Version":1}'::jsonb,state,
		 CASE WHEN state IN ('running','applying') THEN repeat('f',32) ELSE '' END,'retained-stage',2,3,
		 '{"Retained":[null,true,"exact"]}'::jsonb,repeat(letter,64),phase,
		 CASE WHEN kind='remove_embedded_subtitle' THEN jsonb_build_object('Version',1,'StageName','.goby-retained-'||name,
		  'Host',repeat('1',64),'SourceHash',repeat('2',64),'CandidateHash',repeat('3',64),'ExactInteger',9007199254740993)
		 ELSE '{}'::jsonb END,
		 CASE WHEN state='applying' THEN 'backup-admin' ELSE '' END,
		 CASE WHEN state='applying' THEN 'old-native-credential' ELSE '' END,
		 CASE WHEN state='applying' THEN 'old-apply-'||name ELSE '' END,
		 CASE WHEN state='applying' THEN decode(repeat('a1',32),'hex') ELSE NULL END,
		 CASE WHEN state='applying' THEN 9007199254740991 ELSE NULL END,
		 '2020-01-04T00:00:00Z','2020-01-05T00:00:00Z','2020-01-04T00:00:01Z',
		 CASE WHEN state='completed' THEN '2020-01-05T00:00:00Z'::timestamptz ELSE NULL END
		FROM (VALUES('a','review','subtitle_ocr','ready','none'),('b','published','subtitle_ocr','completed','none'),
		 ('c','prepared','remove_embedded_subtitle','applying','prepared'),
		 ('d','committed','remove_embedded_subtitle','applying','catalog_committed'),
		 ('e','running','subtitle_ocr','running','none')) AS fixture(letter,name,kind,state,phase)`); err != nil {
		t.Fatalf("seed retained operation revisions and publication journals: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO media_operation_cues(operation_id,ordinal,original_start_ticks,original_end_ticks,
		 original_text,start_ticks,end_ticks,text,included,confidence,warnings,image_sha256,image_png,is_forced,is_hearing_impaired)
		VALUES(repeat('a',32),0,10000000,20000000,'Original OCR line',11000000,22000000,'Reviewed OCR line',true,91.25,
		 '["low_contrast"]',encode(sha256($1::bytea),'hex'),$1,true,false),
		 (repeat('a',32),1,30000000,40000000,'Original excluded line',31000000,42000000,'Reviewed excluded line',false,NULL,
		 '[]','',decode('','hex'),false,true)`, imageBytes.Bytes()); err != nil {
		t.Fatalf("seed exact original and reviewed OCR cue bytes: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO item_owned_subtitles(item_id,root_id,stream_index,operation_id,source_revision,active,codec,language,title,
		 is_default,is_forced,is_hearing_impaired,content,content_sha256,created_at,updated_at,retired_at)
		VALUES('phase2-published','phase2-root',7,repeat('b',32),'retained-owned-source',true,'srt','en','Final reviewed caption',
		 true,true,false,$1,encode(sha256($1::bytea),'hex'),'2020-01-06T00:00:00Z','2020-01-07T00:00:00Z',NULL),
		 ('phase2-published','phase2-root',8,NULL,'outdated-owned-source',false,'srt','en','Retired caption',
		 false,false,true,$1,encode(sha256($1::bytea),'hex'),'2020-01-06T00:00:00Z','2020-01-07T00:00:00Z','2020-01-07T00:00:00Z')`,
		[]byte("1\n00:00:01,100 --> 00:00:02,200\nReviewed caption with \\N retained.\n\n")); err != nil {
		t.Fatalf("seed exact published and retired owned subtitle bytes: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO item_embedded_artwork(item_id,source_revision,probe_version,extraction_version,status,
		 stream_index,picture_type,source_hash,mime_type,width,height,content,inspected_at)
		VALUES('phase2-cover','embedded-source-v1-'||repeat('1',32),6,1,'ready',3,'Front',
		 encode(sha256($1::bytea),'hex'),'image/png',2,1,$1,'2020-01-08T00:00:00.123456Z')`, imageBytes.Bytes()); err != nil {
		t.Fatalf("seed exact embedded cover payload and provenance: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO item_embedded_artwork(item_id,source_revision,probe_version,extraction_version,status,failure_code,inspected_at)
		VALUES('phase2-no-cover','embedded-source-v1-'||repeat('2',32),6,1,'none','','2020-01-08T00:00:01.234567Z'),
		 ('phase2-failed-cover','embedded-source-v1-'||repeat('3',32),6,1,'failed','extraction_failed','2020-01-08T00:00:02.345678Z')`); err != nil {
		t.Fatalf("seed retained missing and failed cover decisions: %v", err)
	}
}

func seedThemeSnapshotWitness(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()
	if _, err := pool.Exec(ctx, `INSERT INTO libraries(id,name,collection_type) VALUES
		('theme-library','Theme snapshot','movies'),('theme-foreign-library','Other theme snapshot','movies');
		INSERT INTO library_roots(id,library_id,path,allowed_path,relative_path) VALUES
		('theme-root','theme-library','/synthetic/theme','/synthetic','theme'),
		('theme-second-root','theme-library','/synthetic/theme-second','/synthetic','theme-second'),
		('theme-foreign-root','theme-foreign-library','/synthetic/theme-foreign','/synthetic','theme-foreign');
		INSERT INTO items(id,library_id,name,sort_name,type,is_folder) VALUES
		('theme-library','theme-library','Theme library root','theme library root','CollectionFolder',true);
		INSERT INTO items(id,library_id,root_id,parent_id,name,sort_name,type,is_folder,relative_path) VALUES
		('theme-owner','theme-library','theme-root','theme-library','Theme owner','theme owner','Movie',false,'Owner/film.mp4'),
		('theme-other-owner','theme-library','theme-root','theme-library','Other owner','other owner','Movie',false,'Other/film.mp4'),
		('theme-fake-root','theme-library','theme-root','theme-library','Nested collection','nested collection','CollectionFolder',true,'Nested');
		INSERT INTO items(id,library_id,root_id,parent_id,name,sort_name,type,relative_path,media) VALUES
		('theme-song','theme-library','theme-root','theme-owner','Theme song','theme song','Audio','Owner/theme.mp3',
		'{"ProbeVersion":6,"EmbeddedMusic":{"Version":2,"Title":"Theme song","AlbumArtist":"Retained ensemble"}}'::jsonb),
		('theme-video','theme-library','theme-root','theme-owner','Theme video','theme video','Video','Owner/backdrops/video.mp4','{"ProbeVersion":6}'::jsonb),
		('theme-inactive','theme-library','theme-root','theme-owner','Inactive theme','inactive theme','Audio','Owner/theme-music/inactive.flac','{"ProbeVersion":6}'::jsonb),
		('theme-root-song','theme-library','theme-second-root','theme-library','Root theme','root theme','Audio','theme.mp3','{"ProbeVersion":6}'::jsonb),
		('theme-hidden-legacy','theme-library','theme-root','theme-owner','Legacy reserved file','legacy reserved file','Video','Owner/backdrops/nested/legacy.bin','{"ProbeVersion":6}'::jsonb);
		INSERT INTO theme_reserved_paths(root_id,relative_path,is_directory) VALUES
		('theme-root','Owner/theme.mp3',false),('theme-root','Owner/backdrops',true),
		('theme-root','Owner/theme-music',true),('theme-second-root','theme.mp3',false);
		INSERT INTO item_theme_resources(resource_item_id,owner_item_id,kind,active) VALUES
		('theme-song','theme-owner','song',true),('theme-video','theme-owner','video',true),
		('theme-inactive','theme-owner','song',false),('theme-root-song','theme-library','song',true);
		INSERT INTO user_item_data(user_id,item_id,playback_position_ticks,play_count,is_favorite,updated_at)
		VALUES('backup-admin','theme-song',9007199254740993,7,true,'2020-01-09T00:00:00Z')`); err != nil {
		t.Fatalf("seed persistent theme classifications and independent owner identities: %v", err)
	}
}

func seedMusicSnapshotWitness(t *testing.T, ctx context.Context, pool *pgxpool.Pool) string {
	t.Helper()
	if _, err := pool.Exec(ctx, `INSERT INTO libraries(id,name,collection_type) VALUES('music-snapshot-library','Music snapshot','music');
		INSERT INTO items(id,library_id,name,sort_name,type,is_folder) VALUES
		('music-snapshot-album','music-snapshot-library','Accepted album','accepted album','MusicAlbum',true);
		INSERT INTO items(id,library_id,parent_id,name,sort_name,type) VALUES
		('music-snapshot-track','music-snapshot-library','music-snapshot-album','Accepted title','accepted title','Audio');
		UPDATE item_metadata_state SET music_source=jsonb_build_object('Version',1,'Name',
		CASE item_id WHEN 'music-snapshot-track' THEN 'Accepted title' ELSE 'Accepted album' END,
		'Album','Accepted album','Artists',jsonb_build_array('Snapshot artist','Featured artist'),
		'AlbumArtists',jsonb_build_array('Snapshot artist')),
		overrides='{"Overview":"Retained music override"}'::jsonb,locked_values='{"Tags":["Retained tag"]}'::jsonb,
		revision=9007199254740993,last_edited_by='backup-admin',last_edited_at='2020-01-04T00:00:00Z',
		updated_at='2020-01-04T00:00:00Z' WHERE item_id IN ('music-snapshot-track','music-snapshot-album');
		UPDATE item_metadata_state SET automatic=(music_source - 'Version') || '{"Genres":["Music genre"],"Tags":["Retained tag"],"Studios":[],"People":[{"Name":"Snapshot artist","Type":"Composer"}]}'::jsonb,
		source_key=source_key || jsonb_build_object('MusicSourceHash',encode(sha256(convert_to(music_source::text,'UTF8')),'hex'))
		WHERE item_id IN ('music-snapshot-track','music-snapshot-album');
		UPDATE item_metadata_state SET effective=automatic || overrides || locked_values
		WHERE item_id IN ('music-snapshot-track','music-snapshot-album');
		SELECT sync_catalog_item_entities(item_id,effective) FROM item_metadata_state
		WHERE item_id IN ('music-snapshot-track','music-snapshot-album') ORDER BY item_id`); err != nil {
		t.Fatalf("seed accepted music source and durable catalog associations: %v", err)
	}
	assertMusicSnapshotIdentity(t, ctx, pool)
	return musicSnapshotState(t, ctx, pool)
}

func musicSnapshotState(t *testing.T, ctx context.Context, pool *pgxpool.Pool) string {
	t.Helper()
	var state string
	if err := pool.QueryRow(ctx, `SELECT jsonb_build_object(
		'items',(SELECT jsonb_agg(to_jsonb(i) ORDER BY id) FROM items i WHERE library_id='music-snapshot-library'),
		'metadata',(SELECT jsonb_agg(to_jsonb(m)-'online_source'-'online_type'-'online_base'-'automatic_sort_name_explicit' ORDER BY item_id) FROM item_metadata_state m WHERE item_id IN ('music-snapshot-track','music-snapshot-album')),
		'associations',(SELECT jsonb_agg(to_jsonb(a) ORDER BY item_id,entity_id,credit_group,position) FROM item_entities a WHERE item_id IN ('music-snapshot-track','music-snapshot-album')),
		'entities',(SELECT jsonb_agg(to_jsonb(e) ORDER BY id) FROM catalog_entities e WHERE id IN
			(SELECT entity_id FROM item_entities WHERE item_id IN ('music-snapshot-track','music-snapshot-album'))))::text`).Scan(&state); err != nil {
		t.Fatalf("read complete music snapshot rows: %v", err)
	}
	return state
}

func assertMusicSnapshotIdentity(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()
	var valid bool
	if err := pool.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM item_entities a JOIN catalog_entities e ON e.id=a.entity_id
		 WHERE a.item_id='music-snapshot-track' AND e.kind='MusicArtist' AND e.normalized_name='snapshot artist'
		 AND a.position=1 AND ((a.credit_group=1 AND a.credit_type='Artist') OR (a.credit_group=2 AND a.credit_type='AlbumArtist')))=2
		AND (SELECT count(DISTINCT a.entity_id) FROM item_entities a JOIN catalog_entities e ON e.id=a.entity_id
		 WHERE a.item_id IN ('music-snapshot-track','music-snapshot-album') AND e.kind='MusicArtist' AND e.normalized_name='snapshot artist')=1
		AND (SELECT count(*) FROM catalog_entities WHERE normalized_name='snapshot artist' AND kind IN ('Person','MusicArtist'))=2
		AND NOT EXISTS(SELECT 1 FROM item_entities a LEFT JOIN items i ON i.id=a.item_id
		 LEFT JOIN catalog_entities e ON e.id=a.entity_id WHERE i.id IS NULL OR e.id IS NULL)`).Scan(&valid); err != nil || !valid {
		t.Fatalf("music snapshot lost shared artist identity, distinct Person identity, dual-role position, or foreign keys: %v", err)
	}
}
