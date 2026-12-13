import assert from 'node:assert/strict';
import test from 'node:test';
import {
  buildMediaSessionMetadata,
  syncMediaSessionPosition,
  type MediaSessionPositionStateLike,
} from './mediaSession.ts';

test('buildMediaSessionMetadata formats movie and episode metadata cleanly', () => {
  const movie = buildMediaSessionMetadata(
    { id: 10, kind: 'movie', title: 'Dune', release_year: 2021 },
    10,
    'https://goby.local/media/v1/images/abc?ticket=1',
  );
  assert.equal(movie.title, 'Dune');
  assert.equal(movie.artist, 'Goby · 2021');
  assert.equal(movie.album, '');
  assert.deepEqual(movie.artwork, [{ src: 'https://goby.local/media/v1/images/abc?ticket=1' }]);

  const ep = buildMediaSessionMetadata(
    { id: 22, kind: 'episode', title: 'Pilot', release_year: 2024, group_num: 2, item_num: 5 },
    22,
    '',
  );
  assert.equal(ep.title, 'S02E05 · Pilot');
  assert.equal(ep.album, 'Season 2');
  assert.deepEqual(ep.artwork, []);

  const fallback = buildMediaSessionMetadata(null, 99, '');
  assert.equal(fallback.title, 'Item #99');
  assert.equal(fallback.artist, 'Goby');
});

test('syncMediaSessionPosition clamps position to duration and ignores invalid durations', () => {
  let captured: MediaSessionPositionStateLike | undefined;
  const ms = {
    metadata: null,
    setPositionState(state?: MediaSessionPositionStateLike) {
      captured = state;
    },
  };

  assert.equal(syncMediaSessionPosition(ms, 0, 5000, 1), false);
  assert.equal(captured, undefined);

  assert.equal(syncMediaSessionPosition(ms, 120_000, 150_000, 1.5), true);
  assert.deepEqual(captured, { duration: 120, playbackRate: 1.5, position: 120 });

  assert.equal(syncMediaSessionPosition(ms, 120_000, -500, 0), true);
  assert.deepEqual(captured, { duration: 120, playbackRate: 1, position: 0 });

  const throwing = {
    metadata: null,
    setPositionState() {
      throw new RangeError('unsupported');
    },
  };
  assert.equal(syncMediaSessionPosition(throwing, 60_000, 10_000, 1), false);
});
