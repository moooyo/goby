import assert from 'node:assert/strict';
import test from 'node:test';
import {
  CODEC_FORMATS,
  csvToList,
  describeMediaVersion,
  formatConfidencePercent,
  formatExternalIds,
  listToCsv,
  METADATA_WORKSPACE_TABS,
  parsePositiveIdList,
  shouldAutoSearchCatalog,
  stepSearchSelectionIndex,
} from './pages/metadata/metadataHelpers.ts';

test('parsePositiveIdList deduplicates positive IDs and rejects invalid tokens', () => {
  assert.deepEqual(parsePositiveIdList(' 11, 12  11, 42 '), [11, 12, 42]);
  assert.equal(parsePositiveIdList(''), null);
  assert.equal(parsePositiveIdList('10, -2'), null);
  assert.equal(parsePositiveIdList('10, abc'), null);
  assert.equal(parsePositiveIdList('0'), null);
});

test('formatConfidencePercent normalizes [0..1] and [0..100] scores into badge tiers', () => {
  assert.deepEqual(formatConfidencePercent(0.94), { label: '94% match', badgeClass: 'badge-ok' });
  assert.deepEqual(formatConfidencePercent(62), { label: '62% match', badgeClass: 'badge-warn' });
  assert.deepEqual(formatConfidencePercent(0.35), { label: '35% match', badgeClass: 'badge-neutral' });
  assert.equal(formatConfidencePercent(0), null);
  assert.equal(formatConfidencePercent(undefined), null);
});

test('listToCsv, csvToList, and formatExternalIds format cleanly', () => {
  assert.equal(listToCsv(['Sci-Fi', 'Adventure']), 'Sci-Fi, Adventure');
  assert.deepEqual(csvToList(' Sci-Fi , , Adventure '), ['Sci-Fi', 'Adventure']);
  assert.equal(formatExternalIds({ tmdb: '438631', imdb: 'tt1160419' }), 'imdb=tt1160419\ntmdb=438631');
  assert.equal(formatExternalIds(undefined), '');
});

test('describeMediaVersion formats HDR/DV streams, audio channels, bitrate, and multi-part suffix', () => {
  const hdr = describeMediaVersion({
    edition_key: '', edition_revision: 0, can_undo_edition: false,
    id: 301,
    item_id: 42,
    label: '4K HDR Remux',
    is_default: true,
    assets: [
      {
        id: 1,
        version_id: 301,
        part_index: 0,
        library_id: 1,
        rel_path: 'Movies/Dune.mkv',
        container: 'mkv',
        file_size: 40 * 1024 * 1024 * 1024,
        mtime_ns: 0,
        duration_ms: 9_300_000,
        bitrate_bps: 60_000_000,
        media_revision: 1,
        status: 'ready',
        probe_source: 'ffprobe',
        streams: [
          {
            asset_id: 1,
            stream_index: 0,
            kind: 'video',
            codec: 'hevc',
            width: 3840,
            height: 2160,
            bit_depth: 10,
            color_transfer: 'smpte2084',
          },
          { asset_id: 1, stream_index: 1, kind: 'audio', codec: 'truehd', channels: 8 },
        ],
      },
      {
        id: 2,
        version_id: 301,
        part_index: 1,
        library_id: 1,
        rel_path: 'Movies/Dune.part2.mkv',
        container: 'mkv',
        file_size: 1000,
        mtime_ns: 0,
        duration_ms: 1000,
        bitrate_bps: 0,
        media_revision: 1,
        status: 'ready',
        probe_source: 'ffprobe',
        streams: [],
      },
    ],
  });
  assert.ok(hdr.summary.includes('3840×2160 · HEVC · 10-bit · HDR'));
  assert.ok(hdr.summary.includes('TRUEHD 8ch'));
  assert.ok(hdr.summary.includes('(+1 part)'));
  assert.equal(hdr.filePath, 'Movies/Dune.mkv');

  const empty = describeMediaVersion({
    edition_key: '', edition_revision: 0, can_undo_edition: false,
    id: 302,
    item_id: 42,
    label: 'Empty',
    is_default: false,
    assets: [],
  });
  assert.equal(empty.summary, 'No probed media asset');
  assert.equal(empty.filePath, '—');
});

test('shouldAutoSearchCatalog requires at least 2 trimmed characters', () => {
  assert.equal(shouldAutoSearchCatalog(''), false);
  assert.equal(shouldAutoSearchCatalog('   '), false);
  assert.equal(shouldAutoSearchCatalog(' d '), false);
  assert.equal(shouldAutoSearchCatalog('du'), true);
  assert.equal(shouldAutoSearchCatalog('  dune  '), true);
});

test('stepSearchSelectionIndex cycles cleanly with ArrowDown/ArrowUp and handles empty results', () => {
  assert.equal(stepSearchSelectionIndex(-1, 0, 'next'), -1);
  assert.equal(stepSearchSelectionIndex(0, 0, 'prev'), -1);

  assert.equal(stepSearchSelectionIndex(-1, 3, 'next'), 0);
  assert.equal(stepSearchSelectionIndex(0, 3, 'next'), 1);
  assert.equal(stepSearchSelectionIndex(1, 3, 'next'), 2);
  assert.equal(stepSearchSelectionIndex(2, 3, 'next'), 0);

  assert.equal(stepSearchSelectionIndex(-1, 3, 'prev'), 2);
  assert.equal(stepSearchSelectionIndex(2, 3, 'prev'), 1);
  assert.equal(stepSearchSelectionIndex(1, 3, 'prev'), 0);
  assert.equal(stepSearchSelectionIndex(0, 3, 'prev'), 2);
});

test('METADATA_WORKSPACE_TABS defines all 4 workspace tabs in order', () => {
  assert.deepEqual(
    METADATA_WORKSPACE_TABS.map((t) => t.id),
    ['details', 'match', 'versions', 'codec'],
  );
});

test('CODEC_FORMATS exposes only read-only emby_nfo import', () => {
  assert.deepEqual(CODEC_FORMATS, [
    { id: 'emby_nfo', label: 'NFO XML Codec (emby_nfo)', ext: '.nfo' },
  ]);
});
