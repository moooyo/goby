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
  isPlayableDetailKind,
  playbackAsset,
} from './detailHelpers.ts';
import type { ItemDetail, ItemSummary, MediaAsset, MediaVersion } from '../../lib/api.ts';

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
