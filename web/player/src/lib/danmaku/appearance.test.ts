import assert from 'node:assert/strict';
import { test } from 'node:test';
import {
  clearLegacyDanmakuPrefs,
  DEFAULT_DANMAKU_APPEARANCE,
  loadDanmakuAppearance,
  loadDanmakuAutoEnable,
  saveDanmakuAppearance,
  saveDanmakuAutoEnable,
} from './appearance.ts';
import { setActivePreferenceUserId } from '../preferences.ts';

test('remembers only appearance settings and ignores invalid stored options', () => {
  let value: string | null = null;
  const storage = { getItem: () => value, setItem: (_key: string, next: string) => { value = next; } };
  assert.deepEqual(loadDanmakuAppearance(storage), DEFAULT_DANMAKU_APPEARANCE);
  const prefs = {
    area: 30, speed: 1.5, opacity: 60, fontSize: 1.25, density: 'high',
    showScrolling: false, showTop: true, showBottom: false, blockedKeywords: 'spoiler\n广告',
  } as const;
  const input = { ...prefs, enabled: true };
  saveDanmakuAppearance(input, storage);
  assert.deepEqual(JSON.parse(value!), prefs);
  assert.deepEqual(loadDanmakuAppearance(storage), prefs);
  value = '{"area":95,"speed":0.75,"opacity":"80","fontSize":1.8,"density":"dense","showScrolling":0,"showTop":false,"showBottom":"true","blockedKeywords":[]}';
  assert.deepEqual(loadDanmakuAppearance(storage), { ...DEFAULT_DANMAKU_APPEARANCE, speed: 0.75, showTop: false });
  value = JSON.stringify({ blockedKeywords: '  spoiler  \r\n\r\n 广告 \r\n' });
  assert.equal(loadDanmakuAppearance(storage).blockedKeywords, 'spoiler\n广告');
  value = '{"area":30,"speed":1.5,"opacity":60}';
  assert.deepEqual(loadDanmakuAppearance(storage), { ...DEFAULT_DANMAKU_APPEARANCE, area: 30, speed: 1.5, opacity: 60 });
  value = '{invalid';
  assert.deepEqual(loadDanmakuAppearance(storage), DEFAULT_DANMAKU_APPEARANCE);
});

test('danmaku auto-enable defaults to false and is stored under its own key', () => {
  const map = new Map<string, string>();
  const storage = {
    getItem: (key: string) => map.get(key) ?? null,
    setItem: (key: string, next: string) => { map.set(key, next); },
  };
  assert.equal(loadDanmakuAutoEnable(storage), false);
  saveDanmakuAppearance(DEFAULT_DANMAKU_APPEARANCE, storage);
  assert.equal(loadDanmakuAutoEnable(storage), false);
  saveDanmakuAutoEnable(true, storage);
  assert.equal(loadDanmakuAutoEnable(storage), true);
  assert.equal(map.size, 2);
  saveDanmakuAutoEnable(false, storage);
  assert.equal(loadDanmakuAutoEnable(storage), false);
});

test('danmaku preferences and blockedKeywords are isolated per userId and legacy unscoped keys are cleared', () => {
  const map = new Map<string, string>();
  const storage = {
    getItem: (key: string) => map.get(key) ?? null,
    setItem: (key: string, next: string) => {
      map.set(key, next);
    },
    removeItem: (key: string) => {
      map.delete(key);
    },
  };
  map.set('goby.player.danmaku.appearance.v1', JSON.stringify({ blockedKeywords: 'legacy' }));
  map.set('goby.player.danmaku.autoEnable.v1', '1');

  try {
    setActivePreferenceUserId(101);
    saveDanmakuAppearance({ ...DEFAULT_DANMAKU_APPEARANCE, blockedKeywords: 'secret-a' }, storage);
    saveDanmakuAutoEnable(true, storage);
    assert.equal(loadDanmakuAppearance(storage).blockedKeywords, 'secret-a');
    assert.equal(loadDanmakuAutoEnable(storage), true);

    setActivePreferenceUserId(202);
    assert.equal(loadDanmakuAppearance(storage).blockedKeywords, '');
    assert.equal(loadDanmakuAutoEnable(storage), false);

    clearLegacyDanmakuPrefs(storage);
    assert.equal(map.has('goby.player.danmaku.appearance.v1'), false);
    assert.equal(map.has('goby.player.danmaku.autoEnable.v1'), false);
    assert.equal(map.has('goby.player.danmaku.appearance.v1:101'), true);
  } finally {
    setActivePreferenceUserId(null);
  }
});

