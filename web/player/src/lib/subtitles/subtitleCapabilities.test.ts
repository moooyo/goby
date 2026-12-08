import assert from 'node:assert/strict';
import test from 'node:test';
import {
  canRenderClientASS,
  canRenderClientPGS,
  detectSubtitleCapabilities,
  disableClientASS,
  disableClientPGS,
  isClientASSDisabled,
  isClientPGSDisabled,
  resetClientSubtitleCircuitBreakers,
  type SubtitleCapabilityEnv,
} from './subtitleCapabilities.ts';

const fullEnv: SubtitleCapabilityEnv = {
  hasWebAssembly: true,
  hasWorker: true,
  hasCanvas: true,
  hasCreateImageBitmap: true,
  deviceMemory: 4,
};

test('detects full ASS and PGS capabilities when all APIs and memory are available', () => {
  resetClientSubtitleCircuitBreakers();
  assert.deepEqual(detectSubtitleCapabilities(fullEnv), { ass: true, pgs: true });
  assert.equal(canRenderClientASS(fullEnv), true);
  assert.equal(canRenderClientPGS(fullEnv), true);
});

test('missing individual browser APIs disables only the dependent renderer', () => {
  resetClientSubtitleCircuitBreakers();

  // No WebAssembly -> ASS false, PGS still true
  assert.deepEqual(
    detectSubtitleCapabilities({ ...fullEnv, hasWebAssembly: false }),
    { ass: false, pgs: true },
  );

  // No createImageBitmap -> PGS false, ASS still true
  assert.deepEqual(
    detectSubtitleCapabilities({ ...fullEnv, hasCreateImageBitmap: false }),
    { ass: true, pgs: false },
  );

  // No Worker -> both false
  assert.deepEqual(
    detectSubtitleCapabilities({ ...fullEnv, hasWorker: false }),
    { ass: false, pgs: false },
  );

  // No Canvas -> both false
  assert.deepEqual(
    detectSubtitleCapabilities({ ...fullEnv, hasCanvas: false }),
    { ass: false, pgs: false },
  );
});

test('deviceMemory boundary enforces >= 2 GiB when exposed and allows undefined (Safari/Firefox)', () => {
  resetClientSubtitleCircuitBreakers();

  assert.deepEqual(
    detectSubtitleCapabilities({ ...fullEnv, deviceMemory: undefined }),
    { ass: true, pgs: true },
  );
  assert.deepEqual(
    detectSubtitleCapabilities({ ...fullEnv, deviceMemory: 2 }),
    { ass: true, pgs: true },
  );
  assert.deepEqual(
    detectSubtitleCapabilities({ ...fullEnv, deviceMemory: 1.9 }),
    { ass: false, pgs: false },
  );
  assert.deepEqual(
    detectSubtitleCapabilities({ ...fullEnv, deviceMemory: 1 }),
    { ass: false, pgs: false },
  );
  assert.deepEqual(
    detectSubtitleCapabilities({ ...fullEnv, deviceMemory: 0 }),
    { ass: false, pgs: false },
  );
  assert.deepEqual(
    detectSubtitleCapabilities({ ...fullEnv, deviceMemory: Number.NaN }),
    { ass: false, pgs: false },
  );
});

test('session-scoped circuit breakers independently trip ASS and PGS', () => {
  resetClientSubtitleCircuitBreakers();
  assert.equal(isClientASSDisabled(), false);
  assert.equal(isClientPGSDisabled(), false);

  disableClientASS();
  assert.equal(isClientASSDisabled(), true);
  assert.equal(isClientPGSDisabled(), false);
  assert.deepEqual(detectSubtitleCapabilities(fullEnv), { ass: false, pgs: true });

  disableClientPGS();
  assert.equal(isClientASSDisabled(), true);
  assert.equal(isClientPGSDisabled(), true);
  assert.deepEqual(detectSubtitleCapabilities(fullEnv), { ass: false, pgs: false });

  resetClientSubtitleCircuitBreakers();
  assert.deepEqual(detectSubtitleCapabilities(fullEnv), { ass: true, pgs: true });
});

test('default Node runtime probe returns safe boolean values without throwing', () => {
  resetClientSubtitleCircuitBreakers();
  const caps = detectSubtitleCapabilities();
  assert.equal(typeof caps.ass, 'boolean');
  assert.equal(typeof caps.pgs, 'boolean');
  // Pure Node has no DOM Canvas or Web Worker globals.
  assert.equal(caps.ass, false);
  assert.equal(caps.pgs, false);
});
