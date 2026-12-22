import assert from 'node:assert/strict';
import { test } from 'node:test';
import { loadAmbientLightEnabled, saveAmbientLightEnabled } from './ambientLight.ts';

test('ambient light defaults to true and persists locally', () => {
  const map = new Map<string, string>();
  const storage = {
    getItem: (key: string) => map.get(key) ?? null,
    setItem: (key: string, next: string) => { map.set(key, next); },
  };
  assert.equal(loadAmbientLightEnabled(storage), true);
  saveAmbientLightEnabled(false, storage);
  assert.equal(loadAmbientLightEnabled(storage), false);
  saveAmbientLightEnabled(true, storage);
  assert.equal(loadAmbientLightEnabled(storage), true);
});
