import assert from 'node:assert/strict';
import { test } from 'node:test';
import { DEFAULT_DANMAKU_APPEARANCE, loadDanmakuAppearance, saveDanmakuAppearance } from './appearance.ts';

test('remembers only appearance settings and ignores invalid stored options', () => {
  let value: string | null = null;
  const storage = { getItem: () => value, setItem: (_key: string, next: string) => { value = next; } };
  assert.deepEqual(loadDanmakuAppearance(storage), DEFAULT_DANMAKU_APPEARANCE);
  const prefs = { area: 30, speed: 1.5, opacity: 60, enabled: true } as const;
  saveDanmakuAppearance(prefs, storage);
  assert.deepEqual(JSON.parse(value!), { area: 30, speed: 1.5, opacity: 60 });
  assert.deepEqual(loadDanmakuAppearance(storage), { area: 30, speed: 1.5, opacity: 60 });
  value = '{"area":95,"speed":0.75,"opacity":"80"}';
  assert.deepEqual(loadDanmakuAppearance(storage), { area: 55, speed: 0.75, opacity: 100 });
  value = '{invalid';
  assert.deepEqual(loadDanmakuAppearance(storage), DEFAULT_DANMAKU_APPEARANCE);
});
