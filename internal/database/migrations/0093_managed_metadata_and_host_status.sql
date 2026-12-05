-- Preserve historical runtime override shapes (including the 19-group shape
-- from migration 0088) and their raw rows. New writes add MetadataDir,
-- HostStatusEnabled, and HostStatusMediaStorage as independently managed
-- runtime controls.
DO $migration$
DECLARE legacy_definition text;
        projected_definition text;
        current_definition text := $current$
    jsonb_typeof(runtime_overrides) = 'object'
    AND runtime_overrides ?& ARRAY['Network','Hardware','Threads','H264','HEVC','SoftwareToneMapping','VulkanToneMapping','Transcoding','TranscodingTempPath','SoftwareToneMapOptions','CodecConfigurations','EnableThrottling','ExtractionThreadCount','CodecProfileLimits','SubtitleOptions','GeneratedHLSWindows','EnableVideoPlaybackTranscoding','EnableAudioPlaybackTranscoding','EnablePlaybackRemuxing','MetadataDir','HostStatusEnabled','HostStatusMediaStorage']
    AND runtime_overrides - ARRAY['Network','Hardware','Threads','H264','HEVC','SoftwareToneMapping','VulkanToneMapping','Transcoding','TranscodingTempPath','SoftwareToneMapOptions','CodecConfigurations','EnableThrottling','ExtractionThreadCount','CodecProfileLimits','SubtitleOptions','GeneratedHLSWindows','EnableVideoPlaybackTranscoding','EnableAudioPlaybackTranscoding','EnablePlaybackRemuxing','MetadataDir','HostStatusEnabled','HostStatusMediaStorage']::text[] = '{}'::jsonb
    AND octet_length(runtime_overrides::text) <= 16384
    AND (runtime_overrides->'MetadataDir' = 'null'::jsonb OR (
        jsonb_typeof(runtime_overrides->'MetadataDir') = 'string'
        AND octet_length(runtime_overrides->>'MetadataDir') <= 4096
        AND (runtime_overrides->>'MetadataDir' = '' OR (
            runtime_overrides->>'MetadataDir' LIKE '/%'
            AND runtime_overrides->>'MetadataDir' <> '/'
            AND runtime_overrides->>'MetadataDir' = btrim(runtime_overrides->>'MetadataDir')
            AND position(chr(92) in runtime_overrides->>'MetadataDir') = 0
            AND runtime_overrides->>'MetadataDir' !~ '[[:cntrl:]]|//|/[.](/|$)|/[.][.](/|$)|/$'))))
    AND jsonb_typeof(runtime_overrides->'HostStatusEnabled') IN ('boolean','null')
    AND jsonb_typeof(runtime_overrides->'HostStatusMediaStorage') IN ('boolean','null')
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
        '(runtime_overrides - ARRAY[''MetadataDir'',''HostStatusEnabled'',''HostStatusMediaStorage'']::text[])');
    ALTER TABLE managed_settings DROP CONSTRAINT managed_runtime_overrides_shape;
    EXECUTE format('ALTER TABLE managed_settings ADD CONSTRAINT managed_runtime_overrides_shape CHECK ((%s) OR ((%s) AND (%s)))',
        substring(legacy_definition FROM 7), current_definition, projected_definition);
END $migration$;

ALTER TABLE managed_settings ALTER COLUMN runtime_overrides SET DEFAULT
    '{"Network":null,"Hardware":null,"Threads":null,"H264":null,"HEVC":null,"SoftwareToneMapping":null,"VulkanToneMapping":null,"Transcoding":null,"TranscodingTempPath":null,"SoftwareToneMapOptions":null,"CodecConfigurations":null,"EnableThrottling":null,"ExtractionThreadCount":null,"CodecProfileLimits":null,"SubtitleOptions":null,"GeneratedHLSWindows":null,"EnableVideoPlaybackTranscoding":null,"EnableAudioPlaybackTranscoding":null,"EnablePlaybackRemuxing":null,"MetadataDir":null,"HostStatusEnabled":null,"HostStatusMediaStorage":null}'::jsonb;
