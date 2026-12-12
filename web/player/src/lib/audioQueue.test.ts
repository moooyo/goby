import assert from 'node:assert/strict';
import test from 'node:test';
import type { ItemSummary } from './api.ts';
import {
  advanceQueue,
  appendToQueue,
  currentQueueTrack,
  cycleRepeatMode,
  EMPTY_AUDIO_QUEUE,
  enqueuePlayNext,
  parseMarkerTimeInputMs,
  previousQueue,
  removeFromQueue,
  setQueueAndPlay,
} from './audioQueue.ts';

function makeTrack(id: number, title: string): ItemSummary {
  return {
    id,
    library_id: 1,
    kind: 'track',
    title,
    sort_title: title,
    added_at_unix: 1000,
    duration_ms: 180_000,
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

test('audioQueue supports play list, play next, append, remove, repeat, and shuffle', () => {
  const t1 = makeTrack(1, 'Track 1');
  const t2 = makeTrack(2, 'Track 2');
  const t3 = makeTrack(3, 'Track 3');
  const t4 = makeTrack(4, 'Track 4');

  let q = setQueueAndPlay(EMPTY_AUDIO_QUEUE, [t1, t2], 0);
  assert.equal(currentQueueTrack(q)?.id, 1);

  q = enqueuePlayNext(q, t3);
  assert.deepEqual(
    q.items.map((x) => x.id),
    [1, 3, 2],
  );

  q = appendToQueue(q, [t4]);
  assert.deepEqual(
    q.items.map((x) => x.id),
    [1, 3, 2, 4],
  );

  // Advance sequentially.
  q = advanceQueue(q);
  assert.equal(currentQueueTrack(q)?.id, 3);
  q = previousQueue(q);
  assert.equal(currentQueueTrack(q)?.id, 1);

  // Repeat-all wraps around end and start.
  q = { ...q, repeat: cycleRepeatMode(q.repeat) };
  assert.equal(q.repeat, 'all');
  q = previousQueue(q);
  assert.equal(currentQueueTrack(q)?.id, 4);
  q = advanceQueue(q);
  assert.equal(currentQueueTrack(q)?.id, 1);

  // Repeat-one stays on current track on natural end, advances on manual skip.
  q = { ...q, repeat: cycleRepeatMode(q.repeat) };
  assert.equal(q.repeat, 'one');
  assert.equal(currentQueueTrack(advanceQueue(q, { manual: false }))?.id, 1);
  assert.equal(currentQueueTrack(advanceQueue(q, { manual: true }))?.id, 3);

  // Shuffle picks a different track deterministically.
  const shuffled = advanceQueue({ ...q, repeat: 'off', shuffle: true }, { random: () => 0.5 });
  assert.notEqual(shuffled.currentIndex, q.currentIndex);

  // Remove adjusts currentIndex cleanly.
  q = removeFromQueue({ ...q, currentIndex: 2 }, 0);
  assert.equal(q.currentIndex, 1);
  assert.equal(currentQueueTrack(q)?.id, 2);
});

test('parseMarkerTimeInputMs parses seconds, MM:SS, and HH:MM:SS formats accurately', () => {
  assert.equal(parseMarkerTimeInputMs('32'), 32_000);
  assert.equal(parseMarkerTimeInputMs('32.5'), 32_500);
  assert.equal(parseMarkerTimeInputMs('01:34'), 94_000);
  assert.equal(parseMarkerTimeInputMs('01:02:03.250'), 3_723_250);
  assert.equal(parseMarkerTimeInputMs('bad'), null);
  assert.equal(parseMarkerTimeInputMs('01:75'), null);
});
