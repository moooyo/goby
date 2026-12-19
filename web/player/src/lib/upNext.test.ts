import assert from 'node:assert/strict';
import test from 'node:test';
import type { ItemSummary, MediaVersion } from '@goby/shared/nativeSdk';
import {
  formatPlaybackSpeedLabel,
  formatVersionOptionLabel,
  PLAYBACK_SPEED_OPTIONS,
  resolveNextEpisode,
  resolvePreviousEpisode,
  shouldShowUpNext,
  shouldTickUpNextCountdown,
  stepPlaybackSpeed,
} from './upNext.ts';

function makeEpisode(id: number, season: number, ep: number, seriesId = 100): ItemSummary {
  return {
    id,
    library_id: 1,
    kind: 'episode',
    title: `Episode ${season}x${ep}`,
    sort_title: `episode ${season}x${ep}`,
    series_id: seriesId,
    group_num: season,
    item_num: ep,
    user_state: {
      watched: false,
      position_ms: 0,
      play_count: 0,
      favorite: false,
      last_played_unix: 0,
      unplayed_count: 0,
      played_percent: 0,
    },
  };
}

test('formatVersionOptionLabel includes label, resolution, codec, and bitrate', () => {
  const version: MediaVersion = {
    id: 1,
    item_id: 42,
    label: '4K HDR REMUX',
    is_default: true,
    edition_key: '',
    edition_revision: 0,
    can_undo_edition: false,
    assets: [
      {
        id: 101,
        version_id: 1,
        part_index: 0,
        library_id: 1,
        rel_path: 'movies/demo-4k.mkv',
        file_size: 40_000_000_000,
        mtime_ns: 1,
        duration_ms: 7_200_000,
        bitrate_bps: 45_000_000,
        media_revision: 1,
        status: 'ready',
        probe_source: 'ffprobe',
        streams: [
          {
            asset_id: 101,
            stream_index: 0,
            kind: 'video',
            codec: 'hevc',
            width: 3840,
            height: 2160,
          },
        ],
      },
    ],
  };

  assert.equal(formatVersionOptionLabel(version), '4K HDR REMUX (3840×2160 · HEVC · 45.0 Mbps)');
  assert.equal(formatVersionOptionLabel({ ...version, id: 7, label: '  ', assets: [] }), '版本 #7');
});

test('resolveNextEpisode advances within a season and across season boundaries', () => {
  const eps = [
    makeEpisode(12, 2, 1),
    makeEpisode(10, 1, 1),
    makeEpisode(11, 1, 2),
  ];

  const nextInSeason = resolveNextEpisode(eps[1]!, eps);
  assert.equal(nextInSeason?.id, 11);

  const nextAcrossSeason = resolveNextEpisode(eps[2]!, eps);
  assert.equal(nextAcrossSeason?.id, 12);

  const afterFinal = resolveNextEpisode(eps[0]!, eps);
  assert.equal(afterFinal, null);

  assert.equal(resolvePreviousEpisode(eps[0]!, eps)?.id, 11);
  assert.equal(resolvePreviousEpisode(eps[2]!, eps)?.id, 10);
  assert.equal(resolvePreviousEpisode(eps[1]!, eps), null);
});

test('shouldShowUpNext triggers on ended, credits marker, or near end of long episodes', () => {
  assert.equal(shouldShowUpNext({ positionMs: 5_000, durationMs: 20_000, ended: false }), false);
  assert.equal(shouldShowUpNext({ positionMs: 20_000, durationMs: 20_000, ended: true }), true);
  assert.equal(
    shouldShowUpNext({ positionMs: 1_200_000, durationMs: 1_210_000, ended: false }),
    true,
  );
  assert.equal(
    shouldShowUpNext({
      positionMs: 1_100_000,
      durationMs: 1_200_000,
      ended: false,
      creditsStartMs: 1_090_000,
    }),
    true,
  );
});

test('PLAYBACK_SPEED_OPTIONS covers standard playback rates', () => {
  assert.deepEqual([...PLAYBACK_SPEED_OPTIONS], [0.75, 1, 1.25, 1.5, 2]);
  assert.equal(formatPlaybackSpeedLabel(1.25), '1.25×');
});

test('shouldTickUpNextCountdown pauses when video is paused mid-credits and resumes on play or end', () => {
  assert.equal(
    shouldTickUpNextCountdown({ visible: true, autoPlayNext: true, paused: false, ended: false }),
    true,
  );
  assert.equal(
    shouldTickUpNextCountdown({ visible: true, autoPlayNext: true, paused: true, ended: false }),
    false,
  );
  assert.equal(
    shouldTickUpNextCountdown({ visible: true, autoPlayNext: true, paused: true, ended: true }),
    true,
  );
  assert.equal(
    shouldTickUpNextCountdown({ visible: true, autoPlayNext: false, paused: false, ended: false }),
    false,
  );
  assert.equal(
    shouldTickUpNextCountdown({ visible: false, autoPlayNext: true, paused: false, ended: false }),
    false,
  );
});

test('stepPlaybackSpeed steps cleanly across PLAYBACK_SPEED_OPTIONS with clamping', () => {
  assert.equal(stepPlaybackSpeed(1, 1), 1.25);
  assert.equal(stepPlaybackSpeed(1, -1), 0.75);
  assert.equal(stepPlaybackSpeed(0.75, -1), 0.75);
  assert.equal(stepPlaybackSpeed(2, 1), 2);
});
