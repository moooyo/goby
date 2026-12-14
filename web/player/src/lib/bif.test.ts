import assert from 'node:assert/strict';
import test from 'node:test';
import {
  BIF_HEADER_SIZE,
  BIF_INDEX_ENTRY_SIZE,
  BIF_MAGIC,
  BIF_SENTINEL_TIMESTAMP,
  BifThumbnailCache,
  extractChapterMarkers,
  findActiveChapter,
  findBifFrameAtMs,
  parseBif,
} from './bif.ts';

function buildSyntheticBif(intervalMs: number, frames: readonly Uint8Array[]): Uint8Array {
  const indexBytes = (frames.length + 1) * BIF_INDEX_ENTRY_SIZE;
  const dataStart = BIF_HEADER_SIZE + indexBytes;
  let totalBytes = dataStart;
  for (const frame of frames) {
    totalBytes += frame.byteLength;
  }

  const out = new Uint8Array(totalBytes);
  const view = new DataView(out.buffer);
  out.set(BIF_MAGIC, 0);
  view.setUint32(8, 0, true); // version 0
  view.setUint32(12, frames.length, true);
  view.setUint32(16, intervalMs, true);

  let offset = dataStart;
  for (let i = 0; i < frames.length; i += 1) {
    const pos = BIF_HEADER_SIZE + i * BIF_INDEX_ENTRY_SIZE;
    view.setUint32(pos, i, true);
    view.setUint32(pos + 4, offset, true);
    out.set(frames[i]!, offset);
    offset += frames[i]!.byteLength;
  }

  const sentinelPos = BIF_HEADER_SIZE + frames.length * BIF_INDEX_ENTRY_SIZE;
  view.setUint32(sentinelPos, BIF_SENTINEL_TIMESTAMP, true);
  view.setUint32(sentinelPos + 4, offset, true);
  return out;
}

test('parseBif decodes valid BIF v0 archive and findBifFrameAtMs selects nearest earlier frame', () => {
  const jpeg0 = new Uint8Array([0xff, 0xd8, 0x00, 0x01, 0xff, 0xd9]);
  const jpeg1 = new Uint8Array([0xff, 0xd8, 0x02, 0x03, 0x04, 0xff, 0xd9]);
  const jpeg2 = new Uint8Array([0xff, 0xd8, 0x05, 0xff, 0xd9]);
  const raw = buildSyntheticBif(10_000, [jpeg0, jpeg1, jpeg2]);

  const archive = parseBif(raw);
  assert.equal(archive.version, 0);
  assert.equal(archive.intervalMs, 10_000);
  assert.equal(archive.frames.length, 3);
  assert.deepEqual(Array.from(archive.frames[0]!.data), Array.from(jpeg0));
  assert.deepEqual(Array.from(archive.frames[1]!.data), Array.from(jpeg1));
  assert.deepEqual(Array.from(archive.frames[2]!.data), Array.from(jpeg2));

  assert.equal(findBifFrameAtMs(archive, 0)?.index, 0);
  assert.equal(findBifFrameAtMs(archive, 9_999)?.index, 0);
  assert.equal(findBifFrameAtMs(archive, 10_000)?.index, 1);
  assert.equal(findBifFrameAtMs(archive, 19_500)?.index, 1);
  assert.equal(findBifFrameAtMs(archive, 25_000)?.index, 2);
  assert.equal(findBifFrameAtMs(archive, -500)?.index, 0);
});

test('parseBif defaults intervalMs to 1000 when header multiplier is zero', () => {
  const raw = buildSyntheticBif(0, [new Uint8Array([0xff, 0xd8, 0xff, 0xd9])]);
  const archive = parseBif(raw);
  assert.equal(archive.intervalMs, 1000);
  assert.equal(archive.frames[0]!.timestampMs, 0);
});

test('parseBif rejects invalid magic, unsupported version, missing sentinel, and truncated buffers', () => {
  assert.throws(() => parseBif(new Uint8Array(10)), /truncated header/);

  const badMagic = buildSyntheticBif(10_000, []);
  badMagic[0] = 0x00;
  assert.throws(() => parseBif(badMagic), /invalid magic/);

  const badVersion = buildSyntheticBif(10_000, []);
  new DataView(badVersion.buffer).setUint32(8, 2, true);
  assert.throws(() => parseBif(badVersion), /unsupported format version/);

  const badSentinel = buildSyntheticBif(10_000, [new Uint8Array([1, 2])]);
  const sentinelPos = BIF_HEADER_SIZE + BIF_INDEX_ENTRY_SIZE;
  new DataView(badSentinel.buffer).setUint32(sentinelPos, 0x12345678, true);
  assert.throws(() => parseBif(badSentinel), /sentinel/);
});

test('BifThumbnailCache lazily creates, reuses, and revokes blob object URLs', () => {
  const raw = buildSyntheticBif(5_000, [
    new Uint8Array([0xff, 0xd8, 0x11, 0xff, 0xd9]),
    new Uint8Array([0xff, 0xd8, 0x22, 0xff, 0xd9]),
  ]);
  const archive = parseBif(raw);
  const cache = new BifThumbnailCache(archive);

  const created: string[] = [];
  const revoked: string[] = [];
  const origCreate = URL.createObjectURL;
  const origRevoke = URL.revokeObjectURL;
  URL.createObjectURL = () => {
    const id = `blob:bif-test-${created.length}`;
    created.push(id);
    return id;
  };
  URL.revokeObjectURL = (url: string) => {
    revoked.push(url);
  };

  try {
    const url0a = cache.getUrlAtMs(1_200);
    const url0b = cache.getUrlAtMs(4_900);
    const url1 = cache.getUrlAtMs(6_000);
    assert.equal(url0a, 'blob:bif-test-0');
    assert.equal(url0b, 'blob:bif-test-0');
    assert.equal(url1, 'blob:bif-test-1');
    assert.equal(created.length, 2);

    cache.dispose();
    assert.deepEqual(revoked, ['blob:bif-test-0', 'blob:bif-test-1']);
  } finally {
    URL.createObjectURL = origCreate;
    URL.revokeObjectURL = origRevoke;
  }
});

test('BifThumbnailCache enforces bounded LRU eviction and revokes evicted blob URLs', () => {
  const archive = parseBif(
    buildSyntheticBif(1000, [
      new Uint8Array([0xff, 0xd8, 1]),
      new Uint8Array([0xff, 0xd8, 2]),
      new Uint8Array([0xff, 0xd8, 3]),
    ]),
  );

  const origCreate = URL.createObjectURL;
  const origRevoke = URL.revokeObjectURL;
  let seq = 0;
  const revoked: string[] = [];
  URL.createObjectURL = () => `blob:bif-lru-${seq++}`;
  URL.revokeObjectURL = (url: string) => {
    revoked.push(url);
  };

  try {
    const cache = new BifThumbnailCache(archive, 2);
    const u0 = cache.getUrlAtMs(0);
    const u1 = cache.getUrlAtMs(1000);
    // Touch u0 so u1 becomes least-recently-used.
    assert.equal(cache.getUrlAtMs(0), u0);
    const u2 = cache.getUrlAtMs(2000);

    assert.equal(cache.cachedUrlCount, 2);
    assert.deepEqual(revoked, [u1]);
    assert.notEqual(u2, u0);

    cache.dispose();
    assert.equal(cache.cachedUrlCount, 0);
    assert.deepEqual(revoked, [u1, u0, u2]);
  } finally {
    URL.createObjectURL = origCreate;
    URL.revokeObjectURL = origRevoke;
  }
});

test('extractChapterMarkers filters and sorts chapters and findActiveChapter resolves current chapter', () => {
  const chapters = extractChapterMarkers([
    { kind: 'intro', start_ms: 0, end_ms: 90_000, title: 'Opening' },
    { kind: 'chapter', start_ms: 300_000, end_ms: 600_000, title: 'Act II' },
    { kind: 'chapter', start_ms: 0, end_ms: 300_000, title: 'Act I' },
    { kind: 'credits', start_ms: 600_000, end_ms: 700_000 },
  ]);
  assert.deepEqual(
    chapters.map((c) => c.title),
    ['Act I', 'Act II'],
  );
  assert.equal(findActiveChapter(chapters, 120_000)?.title, 'Act I');
  assert.equal(findActiveChapter(chapters, 300_000)?.title, 'Act II');
  assert.equal(findActiveChapter([], 1000), null);
});
