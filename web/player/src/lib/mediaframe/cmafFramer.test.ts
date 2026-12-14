import assert from 'node:assert/strict';
import test from 'node:test';

import { CmafFrameError, CmafFragmentFramer } from './cmafFramer.ts';

function makeBox(fourcc: string, body: Uint8Array): Uint8Array {
  const out = new Uint8Array(8 + body.byteLength);
  const view = new DataView(out.buffer);
  view.setUint32(0, out.byteLength, false);
  for (let i = 0; i < 4; i++) {
    out[4 + i] = fourcc.charCodeAt(i);
  }
  out.set(body, 8);
  return out;
}

function makeLargeBox(fourcc: string, body: Uint8Array): Uint8Array {
  const out = new Uint8Array(16 + body.byteLength);
  const view = new DataView(out.buffer);
  view.setUint32(0, 1, false);
  for (let i = 0; i < 4; i++) {
    out[4 + i] = fourcc.charCodeAt(i);
  }
  view.setUint32(8, 0, false);
  view.setUint32(12, out.byteLength, false);
  out.set(body, 16);
  return out;
}

function concat(...arrays: Uint8Array[]): Uint8Array {
  const total = arrays.reduce((s, a) => s + a.byteLength, 0);
  const out = new Uint8Array(total);
  let off = 0;
  for (const a of arrays) {
    out.set(a, off);
    off += a.byteLength;
  }
  return out;
}

test('CmafFragmentFramer emits atomic moof+mdat fragments across arbitrary TCP splits', () => {
  const styp = makeBox('styp', new Uint8Array([1, 2, 3, 4]));
  const frag1 = concat(styp, makeBox('moof', new Uint8Array([10, 11])), makeBox('mdat', new Uint8Array([12, 13, 14])));
  const frag2 = concat(makeBox('moof', new Uint8Array([20])), makeLargeBox('mdat', new Uint8Array([21, 22, 23, 24])));
  const full = concat(frag1, frag2);

  const framer = new CmafFragmentFramer();
  const emitted: Uint8Array[] = [];
  for (let i = 0; i < full.byteLength; i += 3) {
    emitted.push(...framer.push(full.subarray(i, Math.min(i + 3, full.byteLength))));
  }
  emitted.push(...framer.finish());

  assert.equal(emitted.length, 2);
  assert.deepEqual(emitted[0], frag1);
  assert.deepEqual(emitted[1], frag2);
});

test('CmafFragmentFramer detects truncated boxes and orphan moof at EOF', () => {
  const framer1 = new CmafFragmentFramer();
  const moof = makeBox('moof', new Uint8Array([1, 2, 3, 4]));
  assert.equal(framer1.push(moof.subarray(0, 6)).length, 0);
  assert.throws(() => framer1.finish(), CmafFrameError);

  const framer2 = new CmafFragmentFramer();
  assert.equal(framer2.push(moof).length, 0);
  assert.throws(() => framer2.finish(), CmafFrameError);
});

test('CmafFragmentFramer classifies oversized >32 MiB box as non-retryable while allowing exact 32 MiB boundary and retryable truncation', () => {
  const MAX_BOX = 32 * 1024 * 1024;

  // Oversized 36,000,008-byte mdat header (E6) fails immediately on the first 8-byte header chunk.
  const oversizeHeader = new Uint8Array(8);
  new DataView(oversizeHeader.buffer).setUint32(0, 36_000_008, false);
  oversizeHeader.set([0x6d, 0x64, 0x61, 0x74], 4); // 'mdat'
  const framerOver = new CmafFragmentFramer();
  let caughtOver: unknown;
  try {
    framerOver.push(oversizeHeader);
  } catch (err) {
    caughtOver = err;
  }
  assert.ok(caughtOver instanceof CmafFrameError);
  assert.equal((caughtOver as CmafFrameError & { retryable?: boolean }).retryable, false);
  assert.equal((caughtOver as CmafFrameError & { code?: string }).code, 'oversized_box');

  // Exact 32 MiB + 1 byte fails immediately as non-retryable oversized_box.
  const plusOneHeader = new Uint8Array(8);
  new DataView(plusOneHeader.buffer).setUint32(0, MAX_BOX + 1, false);
  plusOneHeader.set([0x6d, 0x64, 0x61, 0x74], 4);
  const framerPlusOne = new CmafFragmentFramer();
  let caughtPlusOne: unknown;
  try {
    framerPlusOne.push(plusOneHeader);
  } catch (err) {
    caughtPlusOne = err;
  }
  assert.ok(caughtPlusOne instanceof CmafFrameError);
  assert.equal((caughtPlusOne as CmafFrameError & { retryable?: boolean }).retryable, false);
  assert.equal((caughtPlusOne as CmafFrameError & { code?: string }).code, 'oversized_box');

  // Positive control: exact 32 MiB box header is accepted (waits for body bytes without throwing).
  const exactHeader = new Uint8Array(8);
  new DataView(exactHeader.buffer).setUint32(0, MAX_BOX, false);
  exactHeader.set([0x6d, 0x64, 0x61, 0x74], 4);
  const framerExact = new CmafFragmentFramer();
  assert.deepEqual(framerExact.push(exactHeader), []);

  // Positive control: truncated box at EOF is classified as retryable.
  let caughtTrunc: unknown;
  try {
    framerExact.finish();
  } catch (err) {
    caughtTrunc = err;
  }
  assert.ok(caughtTrunc instanceof CmafFrameError);
  assert.equal((caughtTrunc as CmafFrameError & { retryable?: boolean }).retryable, true);
  assert.equal((caughtTrunc as CmafFrameError & { code?: string }).code, 'truncated');
});
