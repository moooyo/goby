-- Disposable fixture database only. Use psql -XqAt -v ON_ERROR_STOP=1.
SELECT a.id, a.file_size, a.index_blob_key,
       (SELECT blob_key FROM media_streams WHERE asset_id = a.id AND kind = 'subtitle'),
       (SELECT blob_key FROM media_attachments WHERE asset_id = a.id AND filename = 'DejaVuSans.ttf'),
       (SELECT blob_key FROM media_attachments WHERE asset_id = a.id AND filename = 'trickplay.bif')
FROM media_assets a
WHERE a.probe_source = 'rust'
ORDER BY a.id;
