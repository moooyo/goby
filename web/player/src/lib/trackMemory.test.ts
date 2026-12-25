import assert from 'node:assert/strict';
import test from 'node:test';
import {
  clearLegacyTrackMemory,
  loadRememberedTrackChoice,
  matchRememberedAudioTrack,
  matchRememberedSubtitleTrack,
  rememberTrackChoice,
} from './trackMemory.ts';
import { setActivePreferenceUserId } from './preferences.ts';

function createMemStorage() {
  const map = new Map<string, string>();
  return {
    getItem(k: string) {
      return map.get(k) ?? null;
    },
    setItem(k: string, v: string) {
      map.set(k, v);
    },
  };
}

test('rememberTrackChoice persists across episodes via seriesId and merges item overrides', () => {
  const storage = createMemStorage();

  // User watches Episode 101 of Series 50 and selects Japanese audio + Simplified Chinese ASS.
  rememberTrackChoice(
    {
      itemId: 101,
      seriesId: 50,
      audio: { language: 'jpn', title: 'Japanese 5.1', codec: 'aac', channels: 6 },
      subtitle: { off: false, language: 'zho', title: 'Simplified Chinese', is_forced: false, codec: 'ass' },
      now: 1000,
    },
    storage,
  );

  // Episode 102 of the same Series 50 inherits series memory automatically.
  const ep2Choice = loadRememberedTrackChoice(102, 50, storage);
  assert.ok(ep2Choice);
  assert.equal(ep2Choice.audio?.language, 'jpn');
  assert.equal(ep2Choice.subtitle?.off, false);
  assert.equal(ep2Choice.subtitle?.language, 'zho');

  // Unrelated movie does not inherit series 50 memory.
  assert.equal(loadRememberedTrackChoice(999, undefined, storage), null);
});

test('matchRememberedAudioTrack and matchRememberedSubtitleTrack pick best matching tracks', () => {
  const audioTracks = [
    { index: 0, language: 'eng', title: 'English Dub', codec: 'aac', channels: 2 },
    { index: 1, language: 'ja', title: 'Japanese Original', codec: 'flac', channels: 6 },
    { index: 2, language: 'ja', title: 'Commentary', codec: 'aac', channels: 2 },
  ];
  assert.equal(
    matchRememberedAudioTrack(audioTracks, { language: 'jpn', title: 'Japanese Original', codec: 'flac', channels: 6 }),
    1,
  );
  assert.equal(
    matchRememberedAudioTrack(audioTracks, { language: 'jpn', title: 'Commentary' }),
    2,
  );
  assert.equal(
    matchRememberedAudioTrack(audioTracks, { language: 'fra' }),
    undefined,
  );

  const subTracks = [
    { index: 3, language: 'zh-Hans', title: 'Signs & Songs', is_forced: true, codec: 'ass' },
    { index: 4, language: 'zh-Hans', title: 'Simplified Chinese', is_forced: false, codec: 'ass' },
    { index: 5, language: 'eng', title: 'English', is_forced: false, codec: 'subrip' },
  ];
  assert.equal(
    matchRememberedSubtitleTrack(subTracks, { off: false, language: 'zho', is_forced: false, codec: 'ass' }),
    4,
  );
  assert.equal(matchRememberedSubtitleTrack(subTracks, { off: true }), -1);
  assert.equal(matchRememberedSubtitleTrack(subTracks, { off: false, language: 'kor' }), undefined);
});

test('rememberTrackChoice evicts oldest entries past LRU cap', () => {
  const storage = createMemStorage();
  for (let i = 1; i <= 215; i++) {
    rememberTrackChoice(
      {
        itemId: i,
        audio: { language: 'jpn' },
        now: i * 10,
      },
      storage,
    );
  }
  // Oldest item 1 should have been evicted, newest item 215 retained.
  assert.equal(loadRememberedTrackChoice(1, undefined, storage), null);
  assert.equal(loadRememberedTrackChoice(215, undefined, storage)?.audio?.language, 'jpn');
});

test('trackMemory isolates per-user entries and removes legacy unscoped key cleanly', () => {
  const map = new Map<string, string>();
  const storage = {
    getItem: (k: string) => map.get(k) ?? null,
    setItem: (k: string, v: string) => {
      map.set(k, v);
    },
    removeItem: (k: string) => {
      map.delete(k);
    },
  };
  map.set('goby.player.track.memory.v1', JSON.stringify({ 'item:7': { audio: { language: 'eng' }, updatedAt: 1 } }));

  try {
    setActivePreferenceUserId(1);
    rememberTrackChoice({ itemId: 7, audio: { language: 'jpn' }, now: 10 }, storage);
    assert.equal(loadRememberedTrackChoice(7, undefined, storage)?.audio?.language, 'jpn');

    setActivePreferenceUserId(2);
    assert.equal(loadRememberedTrackChoice(7, undefined, storage), null);

    clearLegacyTrackMemory(storage);
    assert.equal(map.has('goby.player.track.memory.v1'), false);
    assert.equal(map.has('goby.player.track.memory.v1:1'), true);
  } finally {
    setActivePreferenceUserId(null);
  }
});

