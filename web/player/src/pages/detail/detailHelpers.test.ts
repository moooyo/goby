import assert from 'node:assert/strict';
import test from 'node:test';
import {
  arrayBufferToBase64,
  automaticPlaybackAsset,
  availableSeasons,
  defaultVersion,
  deriveSubtitleDisplayTitle,
  extractSupportedSubtitleExtension,
  filterCalibratableMarkers,
  formatAudioMark,
  formatCharacterRole,
  formatChineseEpisodeSuffix,
  formatChineseMediaSubtitle,
  formatDurationZh,
  formatDynamicRangeMark,
  formatParentalCertificate,
  formatResolutionMark,
  isPlayableDetailKind,
  playbackAsset,
} from './detailHelpers.ts';
import { sampleTimelineFrames } from './mediaTimelineData.ts';
import type { BifArchive } from '../../lib/bif.ts';
import type { ItemDetail, ItemSummary, MediaAsset, MediaStream, MediaVersion } from '../../lib/api.ts';

test('defaultVersion prefers is_default version and falls back to first version', () => {
  const base = {
    id: 1,
    library_id: 1,
    kind: 'movie',
    title: 'Test',
    user_state: { watched: false, favorite: false, position_ms: 0, play_count: 0 },
  } as ItemDetail;

  assert.equal(defaultVersion({ ...base, versions: [] }), undefined);
  assert.equal(
    defaultVersion({
      ...base,
      versions: [
        { id: 10, item_id: 1, label: '1080p', is_default: false, edition_key: '', edition_revision: 0, can_undo_edition: false },
        { id: 11, item_id: 1, label: '4K', is_default: true, edition_key: '', edition_revision: 0, can_undo_edition: false },
      ],
    })?.id,
    11,
  );
  assert.equal(
    defaultVersion({
      ...base,
      versions: [
        { id: 10, item_id: 1, label: '1080p', is_default: false, edition_key: '', edition_revision: 0, can_undo_edition: false },
        { id: 11, item_id: 1, label: '4K', is_default: false, edition_key: '', edition_revision: 0, can_undo_edition: false },
      ],
    })?.id,
    10,
  );
});

test('automatic playback skips missing assets and falls back from the default version', () => {
  const missing = { id: 5, status: 'missing' } as MediaAsset;
  const active = { id: 6, status: 'active' } as MediaAsset;
  const primary = { id: 10, is_default: true, assets: [missing] } as MediaVersion;
  const alternate = { id: 11, is_default: false, assets: [missing, active] } as MediaVersion;

  assert.equal(playbackAsset(primary), undefined);
  assert.equal(playbackAsset(alternate), active);
  assert.equal(automaticPlaybackAsset({ versions: [primary, alternate] } as ItemDetail), active);
});

test('season picker only includes seasons containing listed episodes', () => {
  const empty = { id: 10, kind: 'season' } as ItemSummary;
  const available = { id: 11, kind: 'season' } as ItemSummary;
  const episode = { id: 12, kind: 'episode', parent_id: 11 } as ItemSummary;

  assert.deepEqual(availableSeasons([empty, available], [episode]), [available]);
  assert.deepEqual(availableSeasons([empty, available], []), []);
});

test('isPlayableDetailKind classifies playable vs container kinds accurately', () => {
  assert.equal(isPlayableDetailKind('movie'), true);
  assert.equal(isPlayableDetailKind('episode'), true);
  assert.equal(isPlayableDetailKind('track'), true);
  assert.equal(isPlayableDetailKind('other'), true);
  assert.equal(isPlayableDetailKind('series'), false);
  assert.equal(isPlayableDetailKind('season'), false);
  assert.equal(isPlayableDetailKind('album'), false);
});

test('subtitle upload helpers validate extensions, derive display title, and base64-encode buffers', () => {
  assert.equal(extractSupportedSubtitleExtension('movie.zh.ASS'), 'ass');
  assert.equal(extractSupportedSubtitleExtension('track.sup'), 'sup');
  assert.equal(extractSupportedSubtitleExtension('notes.txt'), null);
  assert.equal(extractSupportedSubtitleExtension('noext'), null);

  assert.equal(deriveSubtitleDisplayTitle('  Chinese  ', 'movie.srt'), 'Chinese');
  assert.equal(deriveSubtitleDisplayTitle('   ', 'movie.zh.srt'), 'movie.zh');

  const bytes = new TextEncoder().encode('WEBVTT\n');
  assert.equal(arrayBufferToBase64(bytes.buffer), btoa('WEBVTT\n'));
});

test('filterCalibratableMarkers filters by asset ID and intro/credits/recap kinds', () => {
  const markers = [
    { asset_id: 5, kind: 'intro', start_ms: 1000, end_ms: 5000 },
    { asset_id: 5, kind: 'chapter', start_ms: 0, end_ms: 60000 },
    { asset_id: 6, kind: 'credits', start_ms: 90000, end_ms: 120000 },
    { asset_id: 5, kind: 'recap', start_ms: 0, end_ms: 1000 },
  ];
  assert.deepEqual(
    filterCalibratableMarkers(markers, 5).map((m) => m.kind),
    ['intro', 'recap'],
  );
});

test('formatDurationZh formats durations in natural Simplified Chinese', () => {
  assert.equal(formatDurationZh(undefined), '');
  assert.equal(formatDurationZh(0), '');
  assert.equal(formatDurationZh(29 * 60_000), '29 分钟');
  assert.equal(formatDurationZh(120 * 60_000), '2 小时');
  assert.equal(formatDurationZh(128 * 60_000), '2 小时 08 分');
  assert.equal(formatDurationZh(10_000), '1 分钟');
});

test('formatParentalCertificate maps numeric parental ratings to certificate badges', () => {
  assert.equal(formatParentalCertificate(undefined, 'movie'), '');
  assert.equal(formatParentalCertificate(0, 'movie'), '');
  assert.equal(formatParentalCertificate(14, 'series'), 'TV-14');
  assert.equal(formatParentalCertificate(13, 'movie'), 'PG-13');
  assert.equal(formatParentalCertificate(18, 'series'), 'TV-MA');
  assert.equal(formatParentalCertificate(18, 'movie'), 'NC-17');
  assert.equal(formatParentalCertificate(16, 'movie'), '16+');
});

test('formatCharacterRole prefixes character names with 饰 without doubling', () => {
  assert.equal(formatCharacterRole('邮差 林昭', 'actor'), '饰 邮差 林昭');
  assert.equal(formatCharacterRole('饰 守灯人', 'actor'), '饰 守灯人');
  assert.equal(formatCharacterRole(undefined, 'director'), '导演');
  assert.equal(formatCharacterRole('', 'writer'), '编剧');
});

test('Chinese episode suffix and media subtitle helpers avoid SxxExx codes', () => {
  assert.equal(formatChineseEpisodeSuffix({ item_num: 3, title: '暗潮' }), ' 第 3 集');
  assert.equal(formatChineseMediaSubtitle({ group_num: 2, item_num: 3, title: '暗潮' }), '第 2 季第 3 集 · 暗潮');
  assert.equal(formatChineseMediaSubtitle(undefined, '潮汐之外'), '潮汐之外');
});

test('media format mark helpers derive resolution, dynamic range, and audio marks', () => {
  const video = {
    codec: 'hevc',
    width: 3840,
    height: 2160,
    bit_depth: 10,
    color_transfer: 'smpte2084',
  } as MediaStream;
  const audio = {
    codec: 'eac3',
    channels: 6,
    sample_rate: 48000,
  } as MediaStream;

  assert.deepEqual(formatResolutionMark(video), { title: '4K UHD', spec: '3840 × 2160 · 16 : 9' });
  assert.deepEqual(formatDynamicRangeMark(video), { title: 'HDR10', spec: 'BT.2020 · 10-bit' });
  assert.deepEqual(formatAudioMark(audio), { title: 'Dolby Digital Plus', spec: 'EAC3 5.1 · 48 kHz' });
});

test('sampleTimelineFrames samples 12 frames by default', () => {
  const archive: BifArchive = {
    version: 0,
    intervalMs: 1000,
    frames: Array.from({ length: 30 }, (_, index) => ({
      index,
      timestamp: index,
      timestampMs: index * 1000,
      offset: index * 10,
      length: 10,
      data: new Uint8Array(10),
    })),
  };
  assert.equal(sampleTimelineFrames(archive, 0, 30_000).length, 12);
});
