-- Preserve historical runtime override shapes (including the 18-group shape
-- from migration 0087) and their raw rows. New writes split playback
-- transcoding into independent EnableVideoPlaybackTranscoding and
-- EnableAudioPlaybackTranscoding controls alongside EnablePlaybackRemuxing.
DO $migration$
DECLARE legacy_definition text;
        projected_definition text;
        current_definition text := $current$
    jsonb_typeof(runtime_overrides) = 'object'
    AND runtime_overrides ?& ARRAY['Network','Hardware','Threads','H264','HEVC','SoftwareToneMapping','VulkanToneMapping','Transcoding','TranscodingTempPath','SoftwareToneMapOptions','CodecConfigurations','EnableThrottling','ExtractionThreadCount','CodecProfileLimits','SubtitleOptions','GeneratedHLSWindows','EnableVideoPlaybackTranscoding','EnableAudioPlaybackTranscoding','EnablePlaybackRemuxing']
    AND runtime_overrides - ARRAY['Network','Hardware','Threads','H264','HEVC','SoftwareToneMapping','VulkanToneMapping','Transcoding','TranscodingTempPath','SoftwareToneMapOptions','CodecConfigurations','EnableThrottling','ExtractionThreadCount','CodecProfileLimits','SubtitleOptions','GeneratedHLSWindows','EnableVideoPlaybackTranscoding','EnableAudioPlaybackTranscoding','EnablePlaybackRemuxing']::text[] = '{}'::jsonb
    AND octet_length(runtime_overrides::text) <= 16384
    AND jsonb_typeof(runtime_overrides->'EnableVideoPlaybackTranscoding') IN ('boolean','null')
    AND jsonb_typeof(runtime_overrides->'EnableAudioPlaybackTranscoding') IN ('boolean','null')
    AND jsonb_typeof(runtime_overrides->'EnablePlaybackRemuxing') IN ('boolean','null')
$current$;
BEGIN
    SELECT pg_get_constraintdef(oid) INTO STRICT legacy_definition
    FROM pg_constraint WHERE conrelid = 'managed_settings'::regclass
        AND conname = 'managed_runtime_overrides_shape' AND contype = 'c';
    IF left(legacy_definition, 7) <> 'CHECK (' THEN
        RAISE EXCEPTION 'managed runtime legacy constraint cannot be extended';
    END IF;
    projected_definition := replace(substring(legacy_definition FROM 7),
        'runtime_overrides',
        '(runtime_overrides - ARRAY[''EnableVideoPlaybackTranscoding'',''EnableAudioPlaybackTranscoding'',''EnablePlaybackRemuxing'']::text[])');
    ALTER TABLE managed_settings DROP CONSTRAINT managed_runtime_overrides_shape;
    EXECUTE format('ALTER TABLE managed_settings ADD CONSTRAINT managed_runtime_overrides_shape CHECK ((%s) OR ((%s) AND (%s)))',
        substring(legacy_definition FROM 7), current_definition, projected_definition);
END $migration$;

ALTER TABLE managed_settings ALTER COLUMN runtime_overrides SET DEFAULT
    '{"Network":null,"Hardware":null,"Threads":null,"H264":null,"HEVC":null,"SoftwareToneMapping":null,"VulkanToneMapping":null,"Transcoding":null,"TranscodingTempPath":null,"SoftwareToneMapOptions":null,"CodecConfigurations":null,"EnableThrottling":null,"ExtractionThreadCount":null,"CodecProfileLimits":null,"SubtitleOptions":null,"GeneratedHLSWindows":null,"EnableVideoPlaybackTranscoding":null,"EnableAudioPlaybackTranscoding":null,"EnablePlaybackRemuxing":null}'::jsonb;
