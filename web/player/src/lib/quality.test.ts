import assert from 'node:assert/strict';
import test from 'node:test';
import type { ItemDetail, PlaybackSessionResponse, PlaybackSubtitleTrack } from '@goby/shared/nativeSdk';
import {
  buildQualityOptions,
  DEFAULT_RENDITION_LADDER,
  extractSourceVideoMeta,
  formatQualityLabel,
  resolveSubtitleSwitchAction,
} from './quality.ts';
import { formatQualityOptionParts } from '../pages/player/playerLabels.ts';

function makeSession(overrides: Partial<PlaybackSessionResponse> = {}): PlaybackSessionResponse {
  return {
    playback_id: '1200000000000', intent_revision: 1, plan_revision: 1,
    session_id: 1,
    item_id: 10,
    asset_id: 100,
    media_revision: 1,
    tier: 'direct_play',
    profile_hash: 'direct',
    stream_url: '/media/v1/assets/100/direct?ticket=abc',
    ticket: 'abc',
    expires_at_unix_ms: Date.now() + 6 * 3600 * 1000,
    duration_ms: 16_000,
    position_ms: 0,
    grid_duration_ms: 2000,
    selected_audio_idx: 1,
    selected_sub_idx: -1,
    subtitle_delivery: 'none',
    audio_tracks: [],
    subtitle_tracks: [],
    markers: [],
    ...overrides,
  };
}

test('extractSourceVideoMeta picks the active asset video stream', () => {
  const detail: ItemDetail = {
    id: 10,
    library_id: 1,
    kind: 'movie',
    title: 'Dune',
    sort_title: 'dune',
    user_state: {
      watched: false,
      position_ms: 0,
      play_count: 0,
      favorite: false,
      last_played_unix: 0,
      unplayed_count: 0,
      played_percent: 0,
    },
    versions: [
      {
        id: 1,
        item_id: 10,
        label: '1080p',
        is_default: true,
        edition_key: '',
        edition_revision: 0,
        can_undo_edition: false,
        assets: [
          {
            id: 100,
            version_id: 1,
            part_index: 0,
            library_id: 1,
            rel_path: 'dune.mp4',
            file_size: 1000,
            mtime_ns: 1,
            duration_ms: 16_000,
            bitrate_bps: 6_500_000,
            media_revision: 1,
            status: 'active',
            probe_source: 'native',
            streams: [
              { asset_id: 100, stream_index: 0, kind: 'video', codec: 'h264', width: 1920, height: 800 },
              { asset_id: 100, stream_index: 1, kind: 'audio', codec: 'aac', channels: 2 },
            ],
          },
        ],
      },
    ],
  };

  assert.deepEqual(extractSourceVideoMeta(detail, 100), {
    width: 1920,
    height: 800,
    bitrateBps: 6_500_000,
  });
});

test('buildQualityOptions keeps widescreen 1920x800 on 1080p tier and avoids 4K upscaling', () => {
  const opts = buildQualityOptions({
    ladder: DEFAULT_RENDITION_LADDER,
    source: { width: 1920, height: 800, bitrateBps: 6_500_000 },
    session: makeSession({ tier: 'direct_play' }),
    hlsLevels: [],
    activeHlsLevelIdx: -1,
    hasManualCap: false,
  });

  assert.equal(opts[0]?.id, 'auto');
  assert.equal(opts[0]?.label, '自动（800p 原画）');
  const ids = opts.slice(1).map((o) => o.id);
  assert.deepEqual(ids, [
    'rung:1080p-8m',
    'rung:1080p-4m',
    'rung:720p-3m',
    'rung:480p-1500k',
  ]);
});

test('buildQualityOptions binds loaded HLS ABR levels for zero-renegotiation instant switches', () => {
  const opts = buildQualityOptions({
    ladder: DEFAULT_RENDITION_LADDER,
    source: { width: 1280, height: 720, bitrateBps: 3_500_000 },
    session: makeSession({ tier: 'window_transcode' }),
    hlsLevels: [
      { index: 0, width: 1280, height: 720, bitrate: 3_000_000 },
      { index: 1, width: 854, height: 480, bitrate: 1_500_000 },
    ],
    activeHlsLevelIdx: 1,
    hasManualCap: false,
  });

  assert.equal(opts[0]?.label, '自动（480p）');
  const rung720 = opts.find((o) => o.id === 'rung:720p-3m');
  const rung480 = opts.find((o) => o.id === 'rung:480p-1500k');
  assert.equal(rung720?.hlsLevelIndex, 0);
  assert.equal(rung480?.hlsLevelIndex, 1);
});

test('formatQualityOptionParts parses both Chinese and ASCII parenthesized labels without English leakage', () => {
  assert.equal(formatQualityLabel(undefined, undefined), '自动');
  assert.deepEqual(
    formatQualityOptionParts({ id: 'auto', label: '自动（1080p 原画）' }, false),
    { title: '原画', detail: '1080p 原画' },
  );
  assert.deepEqual(
    formatQualityOptionParts({ id: 'auto', label: '自动（原画）' }, false),
    { title: '原画', detail: '最高可用画质' },
  );
  assert.deepEqual(
    formatQualityOptionParts({ id: 'auto', label: 'Auto (1080p Original)' }, false),
    { title: '原画', detail: '1080p 原画' },
  );
  assert.deepEqual(
    formatQualityOptionParts({ id: 'auto', label: '自动（720p）' }, true),
    { title: '自动', detail: '720p' },
  );
});

test('resolveSubtitleSwitchAction routes VTT/SRT/ASS client-side and PGS/burn-in to renegotiation', () => {
  const subVtt: PlaybackSubtitleTrack = {
    index: 2,
    codec: 'webvtt',
    language: 'eng',
    is_default: false,
    is_forced: false,
    is_external: true,
    url: '/media/v1/blobs/vtt1?ticket=t',
  };
  const subAss: PlaybackSubtitleTrack = {
    index: 3,
    codec: 'ass',
    language: 'jpn',
    is_default: false,
    is_forced: false,
    is_external: true,
    url: '/media/v1/blobs/ass1?ticket=t',
  };
  const subPgs: PlaybackSubtitleTrack = {
    index: 4,
    codec: 'hdmv_pgs_subtitle',
    language: 'eng',
    is_default: false,
    is_forced: false,
    is_external: false,
    url: '/media/v1/blobs/pgs1?ticket=t',
  };
  const subNoUrl: PlaybackSubtitleTrack = {
    index: 5,
    codec: 'subrip',
    language: 'zho',
    is_default: false,
    is_forced: false,
    is_external: false,
  };
  const subPgsNoUrl: PlaybackSubtitleTrack = {
    index: 6,
    codec: 'pgs',
    language: 'jpn',
    is_default: false,
    is_forced: false,
    is_external: false,
  };
  const subVobSub: PlaybackSubtitleTrack = {
    index: 7,
    codec: 'vobsub',
    language: 'eng',
    is_default: false,
    is_forced: false,
    is_external: false,
    url: '/media/v1/blobs/vob1?ticket=t',
  };

  const extSession = makeSession({
    subtitle_delivery: 'external',
    subtitle_tracks: [subVtt, subAss, subPgs, subNoUrl, subPgsNoUrl, subVobSub],
  });

  assert.deepEqual(
    resolveSubtitleSwitchAction({ nextIdx: 2, session: extSession, clientAssEnabled: true }),
    { mode: 'client' },
  );
  assert.deepEqual(
    resolveSubtitleSwitchAction({ nextIdx: 3, session: extSession, clientAssEnabled: true }),
    { mode: 'client' },
  );
  assert.deepEqual(
    resolveSubtitleSwitchAction({ nextIdx: 3, session: extSession, clientAssEnabled: false }),
    { mode: 'renegotiate', reason: 'server_burn_in' },
  );
  assert.deepEqual(
    resolveSubtitleSwitchAction({
      nextIdx: 4,
      session: extSession,
      clientAssEnabled: true,
      clientPgsEnabled: true,
    }),
    { mode: 'client' },
  );
  assert.deepEqual(
    resolveSubtitleSwitchAction({
      nextIdx: 4,
      session: extSession,
      clientAssEnabled: true,
      clientPgsEnabled: false,
    }),
    { mode: 'renegotiate', reason: 'server_burn_in' },
  );
  assert.deepEqual(
    resolveSubtitleSwitchAction({ nextIdx: 4, session: extSession, clientAssEnabled: true }),
    { mode: 'renegotiate', reason: 'server_burn_in' },
  );
  assert.deepEqual(
    resolveSubtitleSwitchAction({ nextIdx: 5, session: extSession, clientAssEnabled: true }),
    { mode: 'renegotiate', reason: 'missing_external_url' },
  );
  assert.deepEqual(
    resolveSubtitleSwitchAction({
      nextIdx: 6,
      session: extSession,
      clientAssEnabled: true,
      clientPgsEnabled: true,
    }),
    { mode: 'renegotiate', reason: 'missing_external_url' },
  );
  assert.deepEqual(
    resolveSubtitleSwitchAction({
      nextIdx: 7,
      session: extSession,
      clientAssEnabled: true,
      clientVobSubEnabled: true,
    }),
    { mode: 'client' },
  );
  assert.deepEqual(
    resolveSubtitleSwitchAction({
      nextIdx: 7,
      session: extSession,
      clientAssEnabled: true,
      clientVobSubEnabled: false,
    }),
    { mode: 'renegotiate', reason: 'server_burn_in' },
  );
  assert.deepEqual(
    resolveSubtitleSwitchAction({ nextIdx: -1, session: extSession, clientAssEnabled: true }),
    { mode: 'off' },
  );

  // Leaving burn-in must renegotiate whether turning off or switching to an external VTT/PGS track.
  const burnSession = makeSession({
    subtitle_delivery: 'burn_in',
    selected_sub_idx: 4,
    subtitle_tracks: [subVtt, subPgs],
  });
  assert.deepEqual(
    resolveSubtitleSwitchAction({ nextIdx: -1, session: burnSession, clientAssEnabled: true }),
    { mode: 'renegotiate', reason: 'disable_burn_in' },
  );
  assert.deepEqual(
    resolveSubtitleSwitchAction({ nextIdx: 2, session: burnSession, clientAssEnabled: true }),
    { mode: 'renegotiate', reason: 'disable_burn_in' },
  );
  assert.deepEqual(
    resolveSubtitleSwitchAction({
      nextIdx: 4,
      session: burnSession,
      clientAssEnabled: true,
      clientPgsEnabled: true,
    }),
    { mode: 'renegotiate', reason: 'disable_burn_in' },
  );
});
