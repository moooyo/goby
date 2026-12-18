import assert from 'node:assert/strict';
import { test } from 'node:test';
import { DEFAULT_DANMAKU_APPEARANCE, loadDanmakuAppearance, saveDanmakuAppearance } from './appearance.ts';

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
