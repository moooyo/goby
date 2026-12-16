import assert from 'node:assert/strict';
import test from 'node:test';
import type { ItemDetail } from '../../lib/api.ts';
import { extractCachedItemDetail } from './usePlaybackEngine.ts';

function makeEpisodeDetail(overrides: Partial<ItemDetail> = {}): ItemDetail {
  return {
    id: 404,
    library_id: 2,
    kind: 'episode',
    title: 'Episode 4',
    sort_title: 'episode 4',
    series_id: 77,
    user_state: {
      watched: false,
      position_ms: 0,
      play_count: 0,
      favorite: false,
      last_played_unix: 0,
      unplayed_count: 0,
      played_percent: 0,
    },
    ...overrides,
  };
}

test('extractCachedItemDetail unwraps DetailBundle from [item, itemId] QueryCache for 1-RTT series_id', () => {
  const episode = makeEpisodeDetail({ id: 404, series_id: 77 });
  const detailBundle = {
    item: episode,
    seasons: [],
    fallbackEpisodes: [],
    albumTracks: [],
  };

  const extracted = extractCachedItemDetail(detailBundle);
  assert.equal(extracted, episode);
  assert.equal(extracted?.series_id, 77);
});

test('extractCachedItemDetail accepts raw ItemDetail and ignores nullish or malformed values', () => {
  const episode = makeEpisodeDetail({ id: 505, series_id: 88 });
  assert.equal(extractCachedItemDetail(episode)?.series_id, 88);
  assert.equal(extractCachedItemDetail(null), null);
  assert.equal(extractCachedItemDetail(undefined), null);
  assert.equal(extractCachedItemDetail({} as unknown as ItemDetail), null);
});
