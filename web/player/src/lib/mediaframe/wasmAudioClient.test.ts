import assert from 'node:assert/strict';
import test from 'node:test';
import {
  acquireSharedWasmAudioDecoder,
  releaseSharedWasmAudioDecoder,
} from './wasmAudioClient.ts';

test('acquireSharedWasmAudioDecoder reuses pooled client only when both moduleUrl and binaryUrl match', () => {
  const first = acquireSharedWasmAudioDecoder('/assets/goby_audio.mjs', '/assets/goby_audio-v1.wasm');
  assert.equal(first.moduleUrl, '/assets/goby_audio.mjs');
  assert.equal(first.binaryUrl, '/assets/goby_audio-v1.wasm');
  releaseSharedWasmAudioDecoder(first);

  // Same moduleUrl, different binaryUrl -> MUST NOT reuse pooled client.
  const diffBin = acquireSharedWasmAudioDecoder('/assets/goby_audio.mjs', '/assets/goby_audio-v2.wasm');
  assert.notEqual(diffBin, first);
  assert.equal(diffBin.binaryUrl, '/assets/goby_audio-v2.wasm');
  diffBin.destroy();

  // Different moduleUrl, same binaryUrl -> MUST NOT reuse pooled client.
  const diffMod = acquireSharedWasmAudioDecoder('/assets/goby_audio-v2.mjs', '/assets/goby_audio-v1.wasm');
  assert.notEqual(diffMod, first);
  diffMod.destroy();

  // Matching both moduleUrl and binaryUrl -> reuses the pooled client.
  const reused = acquireSharedWasmAudioDecoder('/assets/goby_audio.mjs', '/assets/goby_audio-v1.wasm');
  assert.equal(reused, first);
  reused.destroy();

  // Destroyed client released back to pool is never reused.
  releaseSharedWasmAudioDecoder(reused);
  const fresh = acquireSharedWasmAudioDecoder('/assets/goby_audio.mjs', '/assets/goby_audio-v1.wasm');
  assert.notEqual(fresh, reused);
  fresh.destroy();
});
