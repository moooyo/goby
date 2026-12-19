import assert from 'node:assert/strict';
import test from 'node:test';
import type { ItemSummary } from './api.ts';
import { computeEpisodeProgressPct, groupEpisodesBySeason } from './episodes.ts';

function mkEp(id: number, season: number, epNum: number, watched = false, pos = 0, dur = 1000): ItemSummary {
  return {
    id,
    library_id: 1,
    kind: 'episode',
    title: `Ep ${epNum}`,
    sort_title: `Ep ${epNum}`,
    group_num: season,
    item_num: epNum,
    duration_ms: dur,
    user_state: {
      watched,
      position_ms: pos,
      favorite: false,
      play_count: watched ? 1 : 0,
      last_played_unix: 0,
      unplayed_count: watched ? 0 : 1,
      played_percent: 0,
    },
  };
}

test('groupEpisodesBySeason sorts by season and episode number and places specials last', () => {
  const groups = groupEpisodesBySeason([
    mkEp(5, 0, 1),
    mkEp(4, 2, 2),
    mkEp(2, 1, 2),
    mkEp(3, 2, 1),
    mkEp(1, 1, 1),
  ]);
  assert.equal(groups.length, 3);
  assert.equal(groups[0]!.seasonNumber, 1);
  assert.deepEqual(
    groups[0]!.episodes.map((e) => e.id),
    [1, 2],
  );
  assert.equal(groups[1]!.seasonNumber, 2);
  assert.deepEqual(
    groups[1]!.episodes.map((e) => e.id),
    [3, 4],
  );
  assert.equal(groups[2]!.seasonNumber, 0);
  assert.deepEqual(
    groups[2]!.episodes.map((e) => e.id),
    [5],
  );
});

test('computeEpisodeProgressPct returns 100 for watched and clamped percentage for in-progress', () => {
  assert.equal(computeEpisodeProgressPct(mkEp(1, 1, 1, true, 0, 1000)), 100);
  assert.equal(computeEpisodeProgressPct(mkEp(2, 1, 2, false, 500, 1000)), 50);
  assert.equal(computeEpisodeProgressPct(mkEp(3, 1, 3, false, 0, 1000)), 0);
  assert.equal(computeEpisodeProgressPct(mkEp(4, 1, 4, false, 1500, 1000)), 100);
});
