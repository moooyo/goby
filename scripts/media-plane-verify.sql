-- Disposable fixture database only. Use psql -XqAt -v ON_ERROR_STOP=1.
SELECT a.id, a.file_size,
       (SELECT s_t.s->>'blob_key' FROM jsonb_array_elements(a.streams) AS s_t(s) WHERE s_t.s->>'kind' = 'subtitle' LIMIT 1),
       (SELECT a_t.att->>'blob_key' FROM jsonb_array_elements(a.attachments) AS a_t(att) WHERE a_t.att->>'filename' = 'DejaVuSans.ttf' LIMIT 1),
       (SELECT a_t.att->>'blob_key' FROM jsonb_array_elements(a.attachments) AS a_t(att) WHERE a_t.att->>'filename' = 'trickplay.bif' LIMIT 1)
FROM media_assets a
WHERE a.probe_source = 'rust'
ORDER BY a.id;
