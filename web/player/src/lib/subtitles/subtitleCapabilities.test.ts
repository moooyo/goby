import assert from 'node:assert/strict';
import test from 'node:test';
import {
  canRenderClientASS,
  canRenderClientPGS,
  canRenderClientVobSub,
  detectSubtitleCapabilities,
  disableClientASS,
  disableClientPGS,
  disableClientVobSub,
  isClientASSDisabled,
  isClientPGSDisabled,
  isClientVobSubDisabled,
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

test('detects full ASS, PGS, and VobSub capabilities when all APIs and memory are available', () => {
  resetClientSubtitleCircuitBreakers();
  assert.deepEqual(detectSubtitleCapabilities(fullEnv), { ass: true, pgs: true, vobsub: true });
  assert.equal(canRenderClientASS(fullEnv), true);
  assert.equal(canRenderClientPGS(fullEnv), true);
  assert.equal(canRenderClientVobSub(fullEnv), true);
});

test('missing individual browser APIs disables only the dependent renderer', () => {
  resetClientSubtitleCircuitBreakers();

  // No WebAssembly -> ASS false, PGS & VobSub still true
  assert.deepEqual(
    detectSubtitleCapabilities({ ...fullEnv, hasWebAssembly: false }),
    { ass: false, pgs: true, vobsub: true },
  );

  // No createImageBitmap -> PGS false, ASS & VobSub still true
  assert.deepEqual(
    detectSubtitleCapabilities({ ...fullEnv, hasCreateImageBitmap: false }),
    { ass: true, pgs: false, vobsub: true },
  );

  // No Worker -> ASS & PGS false, VobSub (pure TS canvas) still true
  assert.deepEqual(
    detectSubtitleCapabilities({ ...fullEnv, hasWorker: false }),
    { ass: false, pgs: false, vobsub: true },
  );

  // No Canvas -> all false
  assert.deepEqual(
    detectSubtitleCapabilities({ ...fullEnv, hasCanvas: false }),
    { ass: false, pgs: false, vobsub: false },
  );
});

test('deviceMemory boundary enforces >= 2 GiB when exposed and allows undefined (Safari/Firefox)', () => {
  resetClientSubtitleCircuitBreakers();

  assert.deepEqual(
    detectSubtitleCapabilities({ ...fullEnv, hasTransferControlToOffscreen: false }),
    { ass: false, pgs: true, vobsub: true },
  );
  assert.deepEqual(
    detectSubtitleCapabilities({ ...fullEnv, deviceMemory: undefined }),
    { ass: true, pgs: true, vobsub: true },
  );
  assert.deepEqual(
    detectSubtitleCapabilities({ ...fullEnv, deviceMemory: 2 }),
    { ass: true, pgs: true, vobsub: true },
  );
  assert.deepEqual(
    detectSubtitleCapabilities({ ...fullEnv, deviceMemory: 1.9 }),
    { ass: false, pgs: false, vobsub: false },
  );
  assert.deepEqual(
    detectSubtitleCapabilities({ ...fullEnv, deviceMemory: 1 }),
    { ass: false, pgs: false, vobsub: false },
  );
  assert.deepEqual(
    detectSubtitleCapabilities({ ...fullEnv, deviceMemory: 0 }),
    { ass: false, pgs: false, vobsub: false },
  );
  assert.deepEqual(
    detectSubtitleCapabilities({ ...fullEnv, deviceMemory: Number.NaN }),
    { ass: false, pgs: false, vobsub: false },
  );
});

test('session-scoped circuit breakers independently trip ASS, PGS, and VobSub', () => {
  resetClientSubtitleCircuitBreakers();
  assert.equal(isClientASSDisabled(), false);
  assert.equal(isClientPGSDisabled(), false);
  assert.equal(isClientVobSubDisabled(), false);

  disableClientASS();
  assert.equal(isClientASSDisabled(), true);
  assert.equal(isClientPGSDisabled(), false);
  assert.equal(isClientVobSubDisabled(), false);
  assert.deepEqual(detectSubtitleCapabilities(fullEnv), { ass: false, pgs: true, vobsub: true });

  disableClientPGS();
  assert.equal(isClientASSDisabled(), true);
  assert.equal(isClientPGSDisabled(), true);
  assert.equal(isClientVobSubDisabled(), false);
  assert.deepEqual(detectSubtitleCapabilities(fullEnv), { ass: false, pgs: false, vobsub: true });

  disableClientVobSub();
  assert.equal(isClientVobSubDisabled(), true);
  assert.deepEqual(detectSubtitleCapabilities(fullEnv), { ass: false, pgs: false, vobsub: false });

  resetClientSubtitleCircuitBreakers();
  assert.deepEqual(detectSubtitleCapabilities(fullEnv), { ass: true, pgs: true, vobsub: true });
});

test('default Node runtime probe returns safe boolean values without throwing', () => {
  resetClientSubtitleCircuitBreakers();
  const caps = detectSubtitleCapabilities();
  assert.equal(typeof caps.ass, 'boolean');
  assert.equal(typeof caps.pgs, 'boolean');
  assert.equal(typeof caps.vobsub, 'boolean');
  // Pure Node has no DOM Canvas or Web Worker globals.
  assert.equal(caps.ass, false);
  assert.equal(caps.pgs, false);
  assert.equal(caps.vobsub, false);
});
