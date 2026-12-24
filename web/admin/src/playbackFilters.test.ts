import assert from 'node:assert/strict';
import test from 'node:test';
import type { ActiveStream, PlaybackDecisionTrace } from './api/adminClient.ts';
import {
  buildTracePipelineLines,
  countStreamsByTier,
  filterActiveStreams,
  filterDecisionTraces,
  formatPlaybackStateLabel,
  formatPlaybackTierLabel,
  formatTraceSessionMeta,
  formatTranscodeReasonLabel,
  formatUserDisplay,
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

const SAMPLE_TRACES: PlaybackDecisionTrace[] = [
  {
    timestamp: '2026-12-15T10:00:00Z',
    protocol: 'native',
    user_id: 1,
    session_id: 101,
    item_id: 50,
    asset_id: 500,
    tier: 'direct_play',
    profile_hash: 'abc',
    subtitle_delivery: 'none',
    plan_duration_us: 450,
  },
  {
    timestamp: '2026-12-15T10:01:00Z',
    protocol: 'native',
    user_id: 2,
    session_id: 202,
    item_id: 60,
    asset_id: 600,
    tier: 'window_transcode',
    profile_hash: 'def',
    transcode_reason: 'video_codec_unsupported',
    subtitle_delivery: 'sidecar',
    plan_duration_us: 1250,
  },
  {
    timestamp: '2026-12-15T10:02:00Z',
    protocol: 'native',
    user_id: 3,
    session_id: 303,
    item_id: 70,
    asset_id: 700,
    tier: 'window_transcode',
    profile_hash: 'ghi',
    transcode_reason: 'bitrate_cap',
    subtitle_delivery: 'none',
    plan_duration_us: 900,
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

test('filterActiveStreams filters by tier, search query, and resolved usernames', () => {
  const userNames = new Map<number, string>([
    [1, 'alice'],
    [2, 'bob'],
  ]);
  assert.equal(filterActiveStreams(SAMPLE_STREAMS, 'all', '', userNames).length, 3);
  assert.equal(filterActiveStreams(SAMPLE_STREAMS, 'cmaf_remux', '').length, 1);
  assert.equal(filterActiveStreams(SAMPLE_STREAMS, 'all', 'node-a').length, 2);
  assert.equal(filterActiveStreams(SAMPLE_STREAMS, 'all', 'paused')[0]?.session_id, 202);
  assert.equal(filterActiveStreams(SAMPLE_STREAMS, 'all', '已暂停')[0]?.session_id, 202);
  assert.equal(filterActiveStreams(SAMPLE_STREAMS, 'window_transcode', 'node-a')[0]?.session_id, 303);
  assert.equal(filterActiveStreams(SAMPLE_STREAMS, 'direct_play', 'node-b').length, 0);
  assert.equal(filterActiveStreams(SAMPLE_STREAMS, 'all', 'ALICE', userNames)[0]?.session_id, 101);
  assert.equal(filterActiveStreams(SAMPLE_STREAMS, 'cmaf_remux', 'bob', userNames)[0]?.session_id, 202);
  assert.equal(filterActiveStreams(SAMPLE_STREAMS, 'direct_play', 'bob', userNames).length, 0);
});

test('formatUserDisplay formats known usernames and falls back to #id', () => {
  const userNames = new Map<number, string>([[7, 'alice']]);
  assert.equal(formatUserDisplay(7, userNames), 'alice (#7)');
  assert.equal(formatUserDisplay(9, userNames), '#9');
  assert.equal(formatUserDisplay(7), '#7');
});

test('filterDecisionTraces filters by tier, transcode reason, or both', () => {
  assert.equal(filterDecisionTraces(SAMPLE_TRACES, null, null).length, 3);
  assert.equal(filterDecisionTraces(SAMPLE_TRACES, 'direct_play', null).length, 1);
  assert.equal(filterDecisionTraces(SAMPLE_TRACES, 'window_transcode', null).length, 2);
  assert.equal(filterDecisionTraces(SAMPLE_TRACES, null, 'bitrate_cap')[0]?.session_id, 303);
  assert.equal(
    filterDecisionTraces(SAMPLE_TRACES, 'window_transcode', 'video_codec_unsupported')[0]?.session_id,
    202,
  );
  assert.equal(filterDecisionTraces(SAMPLE_TRACES, 'direct_play', 'bitrate_cap').length, 0);
});

test('playback Chinese formatters omit empty observed/intent lines cleanly', () => {
  assert.equal(formatPlaybackTierLabel('direct_play'), '直通播放');
  assert.equal(formatPlaybackTierLabel('window_transcode'), '实时转码');
  assert.equal(formatPlaybackStateLabel(undefined, true), '已暂停');
  assert.equal(formatTranscodeReasonLabel('audio_codec_incompatible'), '音频编码不兼容');

  // When playback_id is set but observed routes & intent_revision are missing, never render empty dashes.
  const sparseTrace: PlaybackDecisionTrace = {
    ...SAMPLE_TRACES[0],
    playback_id: '901',
  };
  assert.equal(formatTraceSessionMeta(sparseTrace), '播放 #901');
  assert.deepEqual(buildTracePipelineLines(sparseTrace), []);

  // When present, format present fields cleanly in Chinese.
  const richTrace: PlaybackDecisionTrace = {
    ...SAMPLE_TRACES[1],
    playback_id: '902',
    intent_revision: 3,
    video_action: 'transcode',
    audio_action: 'copy',
    grid_duration_ms: 4000,
    observed_video_route: 'hls',
    presented: true,
  };
  assert.equal(formatTraceSessionMeta(richTrace), '播放 #902 · 意向 v3');
  assert.deepEqual(buildTracePipelineLines(richTrace), [
    '视频 转码 · 音频 直接复用 · 4000 ms 分片',
    '实际视频 hls · 已上报首帧',
    '字幕 外挂字幕',
  ]);
});
