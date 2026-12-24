import assert from 'node:assert/strict';
import test from 'node:test';
import { LOCKABLE_METADATA_FIELDS } from './lib/presets.ts';
import {
  artworkBrokenSlotKey,
  clearBrokenArtworkSlot,
  CODEC_FORMATS,
  csvToList,
  describeMediaVersion,
  formatArtworkSlot,
  formatConfidencePercent,
  formatExternalIds,
  formatExternalIdsError,
  formatItemKind,
  formatMetadataFieldLabel,
  listToCsv,
  METADATA_WORKSPACE_TABS,
  parsePositiveIdList,
  shouldAutoSearchCatalog,
  stepSearchSelectionIndex,
} from './pages/metadata/metadataHelpers.ts';

test('parsePositiveIdList deduplicates positive IDs and rejects invalid tokens', () => {
  assert.deepEqual(parsePositiveIdList(' 11, 12  11， 42 '), [11, 12, 42]);
  assert.equal(parsePositiveIdList(''), null);
  assert.equal(parsePositiveIdList('10, -2'), null);
  assert.equal(parsePositiveIdList('10, abc'), null);
  assert.equal(parsePositiveIdList('0'), null);
});

test('formatConfidencePercent normalizes [0..1] and [0..100] scores into badge tiers', () => {
  assert.deepEqual(formatConfidencePercent(0.94), { label: '94% 匹配', badgeClass: 'badge-ok' });
  assert.deepEqual(formatConfidencePercent(62), { label: '62% 匹配', badgeClass: 'badge-warn' });
  assert.deepEqual(formatConfidencePercent(0.35), {
    label: '35% 匹配',
    badgeClass: 'badge-neutral',
  });
  assert.equal(formatConfidencePercent(0), null);
  assert.equal(formatConfidencePercent(undefined), null);
});

test('listToCsv, csvToList, and formatExternalIds format cleanly', () => {
  assert.equal(listToCsv(['科幻', '冒险']), '科幻, 冒险');
  assert.deepEqual(csvToList(' 科幻 , ， 冒险 '), ['科幻', '冒险']);
  assert.equal(
    formatExternalIds({ tmdb: '438631', imdb: 'tt1160419' }),
    'imdb=tt1160419\ntmdb=438631',
  );
  assert.equal(formatExternalIds(undefined), '');
});

test('formatMetadataFieldLabel maps all 17 lockable keys to Simplified Chinese with no raw snake_case', () => {
  for (const key of LOCKABLE_METADATA_FIELDS) {
    const label = formatMetadataFieldLabel(key);
    assert.ok(label.length > 0, `expected non-empty label for ${key}`);
    assert.ok(!label.includes('_'), `label for ${key} must not contain snake_case: ${label}`);
    assert.notEqual(label, '自定义字段', `expected explicit Chinese label for ${key}`);
  }
  assert.equal(formatMetadataFieldLabel('title'), '片名');
  assert.equal(formatMetadataFieldLabel('sort_title'), '排序名');
  assert.equal(formatMetadataFieldLabel('parental_rating'), '内容分级');
  assert.equal(formatMetadataFieldLabel('credits'), '演职员');
  assert.equal(formatMetadataFieldLabel('poster'), '海报');
  assert.equal(formatMetadataFieldLabel('backdrop'), '背景图');
  assert.equal(formatMetadataFieldLabel('logo'), '标志图');
});

test('formatItemKind and formatArtworkSlot map all kinds and slots to Simplified Chinese', () => {
  assert.equal(formatItemKind('movie'), '电影');
  assert.equal(formatItemKind('series'), '剧集');
  assert.equal(formatItemKind('season'), '季');
  assert.equal(formatItemKind('episode'), '单集');
  assert.equal(formatItemKind('album'), '专辑');
  assert.equal(formatItemKind('track'), '曲目');
  assert.equal(formatItemKind('other'), '其他');
  assert.equal(formatItemKind(undefined), '其他');

  assert.equal(formatArtworkSlot('poster'), '海报');
  assert.equal(formatArtworkSlot('backdrop'), '背景图');
  assert.equal(formatArtworkSlot('logo'), '标志图');
  assert.equal(formatArtworkSlot('thumb'), '缩略图');
  assert.equal(formatArtworkSlot('banner'), '横幅图');
  assert.equal(formatArtworkSlot('clearart'), '艺术图');
});

test('formatExternalIdsError localizes strict parser diagnostics into Chinese', () => {
  assert.match(
    formatExternalIdsError('Line 2: missing "=" separator (expected key=value, got "abc").'),
    /第 2 行：缺少「=」分隔符/,
  );
  assert.match(
    formatExternalIdsError('Line 3: external ID provider key before "=" cannot be empty.'),
    /第 3 行：「=」左侧/,
  );
  assert.match(
    formatExternalIdsError('Line 4: external ID value after "=" for "tmdb" cannot be empty.'),
    /第 4 行：「=」右侧/,
  );
});

test('describeMediaVersion formats HDR/DV streams, audio channels, bitrate, and multi-part suffix', () => {
  const hdr = describeMediaVersion({
    edition_key: '',
    edition_revision: 0,
    can_undo_edition: false,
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
  assert.ok(hdr.summary.includes('（+1 段）'));
  assert.equal(hdr.filePath, 'Movies/Dune.mkv');

  const empty = describeMediaVersion({
    edition_key: '',
    edition_revision: 0,
    can_undo_edition: false,
    id: 302,
    item_id: 42,
    label: 'Empty',
    is_default: false,
    assets: [],
  });
  assert.equal(empty.summary, '尚未探测到媒体文件');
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

test('CODEC_FORMATS exposes only read-only NFO import without internal jargon', () => {
  assert.deepEqual(CODEC_FORMATS, [
    { id: 'emby_nfo', label: '标准 NFO 元数据文件 (.nfo)', ext: '.nfo' },
  ]);
});

test('clearBrokenArtworkSlot clears broken flag matching artworkBrokenSlotKey without affecting sibling slots', () => {
  const posterKey = artworkBrokenSlotKey(42, 'poster', '/media/v1/images/p1?ticket=a');
  const backdropKey = artworkBrokenSlotKey(42, 'backdrop', '/media/v1/images/b1?ticket=a');
  const otherItemKey = artworkBrokenSlotKey(99, 'poster', '/media/v1/images/p2?ticket=b');
  const broken: Record<string, boolean> = {
    [posterKey]: true,
    [backdropKey]: true,
    [otherItemKey]: true,
  };

  const cleared = clearBrokenArtworkSlot(broken, 42, 'poster');
  assert.equal(Boolean(cleared[posterKey]), false);
  assert.equal(cleared[backdropKey], true);
  assert.equal(cleared[otherItemKey], true);

  // Calling again when nothing is broken returns the same reference (no redundant re-render).
  assert.equal(clearBrokenArtworkSlot(cleared, 42, 'poster'), cleared);
});
