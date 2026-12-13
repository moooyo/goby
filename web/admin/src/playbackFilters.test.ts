import assert from 'node:assert/strict';
import test from 'node:test';
import type { ActiveStream } from './api/adminClient';
import {
  countStreamsByTier,
  filterActiveStreams,
  normalizeStreamTierFilter,
} from './playbackFilters.ts';

const SAMPLE_STREAMS: ActiveStream[] = [
  {
    session_id: 101,
    user_id: 1,
    item_id: 50,
    asset_id: 500,
    tier: 'direct_play',
    position_ms: 120_000,
    paused: false,
    node_id: 'node-a',
    updated_at: 1700000001,
  },
  {
    session_id: 202,
    user_id: 2,
    item_id: 60,
    asset_id: 600,
    tier: 'cmaf_remux',
    position_ms: 45_000,
    paused: true,
    node_id: 'node-b',
    updated_at: 1700000002,
  },
  {
    session_id: 303,
    user_id: 3,
    item_id: 70,
    asset_id: 700,
    tier: 'window_transcode',
    position_ms: 90_000,
    paused: false,
    node_id: 'node-a',
    updated_at: 1700000003,
  },
];

test('countStreamsByTier groups active streams accurately', () => {
  assert.equal(normalizeStreamTierFilter('demuxed_hybrid'), 'demuxed_hybrid');
  const counts = countStreamsByTier(SAMPLE_STREAMS);
  assert.deepEqual(counts, {
    all: 3,
    direct_play: 1,
    cmaf_remux: 1,
    demuxed_hybrid: 0,
    window_transcode: 1,
  });
});

test('filterActiveStreams filters by tier and search query across session, node, item, and state', () => {
  assert.equal(filterActiveStreams(SAMPLE_STREAMS, 'all', '').length, 3);
  assert.equal(filterActiveStreams(SAMPLE_STREAMS, 'cmaf_remux', '').length, 1);
  assert.equal(filterActiveStreams(SAMPLE_STREAMS, 'all', 'node-a').length, 2);
  assert.equal(filterActiveStreams(SAMPLE_STREAMS, 'all', 'paused')[0]?.session_id, 202);
  assert.equal(filterActiveStreams(SAMPLE_STREAMS, 'window_transcode', 'node-a')[0]?.session_id, 303);
  assert.equal(filterActiveStreams(SAMPLE_STREAMS, 'direct_play', 'node-b').length, 0);
});
