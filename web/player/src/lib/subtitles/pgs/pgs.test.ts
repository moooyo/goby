import assert from 'node:assert/strict';
import test from 'node:test';
import { isPgsCodec } from '../vtt.ts';
import {
  decodePgsObjectRgba,
  findPgsCueAtTime,
  parsePgsSup,
  PGS_CLOCK_HZ,
  PGS_SEG_END,
  PGS_SEG_ODS,
  PGS_SEG_PCS,
  PGS_SEG_PDS,
  PGS_SEG_WDS,
} from './parser.ts';
import {
  computeVideoContentRect,
  findParsedPgsCueAtTime,
  PgsCanvasRenderer,
  PgsTrackSource,
} from './renderer.ts';
import { decodePgsRle, MAX_PGS_DIM, MAX_PGS_PIXELS, ycbcrToRgba } from './rle.ts';
import {
  createBitmapWorkerMessageHandler,
  decodePgsCueFromTrack,
  type BitmapWorkerDecodeRequest,
  type BitmapWorkerDecodeResponse,
} from '../bitmap/worker.ts';
import {
  acquireSharedBitmapDecodeWorker,
  BitmapDecodeWorkerClient,
  disposeSharedBitmapDecodeWorker,
  getSharedBitmapDecodeWorkerRefCount,
  releaseSharedBitmapDecodeWorker,
} from '../bitmap/workerClient.ts';
import { BitmapSubtitleOverlayRenderer } from '../bitmap/renderer.ts';
import { VobSubTrackSource } from '../vobsub/renderer.ts';

function buildSegment(segType: number, pts: number, payload: Uint8Array, dts = 0): Uint8Array {
  const out = new Uint8Array(13 + payload.length);
  const view = new DataView(out.buffer);
  out[0] = 0x50; // 'P'
  out[1] = 0x47; // 'G'
  view.setUint32(2, pts >>> 0, false);
  view.setUint32(6, dts >>> 0, false);
  out[10] = segType;
  view.setUint16(11, payload.length, false);
  out.set(payload, 13);
  return out;
}

function concatBytes(...parts: Uint8Array[]): Uint8Array {
  const total = parts.reduce((acc, p) => acc + p.length, 0);
  const out = new Uint8Array(total);
  let offset = 0;
  for (const part of parts) {
    out.set(part, offset);
    offset += part.length;
  }
  return out;
}

function buildPcsPayload(opts: {
  videoWidth: number;
  videoHeight: number;
  compositionNumber?: number;
  compositionState: number;
  paletteUpdateFlag?: number;
  paletteId: number;
  objects: ReadonlyArray<{
    objectId: number;
    windowId: number;
    x: number;
    y: number;
    crop?: { x: number; y: number; width: number; height: number };
  }>;
}): Uint8Array {
  let size = 11;
  for (const obj of opts.objects) {
    size += obj.crop ? 16 : 8;
  }
  const buf = new Uint8Array(size);
  const view = new DataView(buf.buffer);
  view.setUint16(0, opts.videoWidth, false);
  view.setUint16(2, opts.videoHeight, false);
  buf[4] = 0x10; // frame rate
  view.setUint16(5, opts.compositionNumber ?? 0, false);
  buf[7] = opts.compositionState;
  buf[8] = opts.paletteUpdateFlag ?? 0x00;
  buf[9] = opts.paletteId;
  buf[10] = opts.objects.length;

  let cursor = 11;
  for (const obj of opts.objects) {
    view.setUint16(cursor, obj.objectId, false);
    buf[cursor + 2] = obj.windowId;
    buf[cursor + 3] = obj.crop ? 0x40 : 0x00;
    view.setUint16(cursor + 4, obj.x, false);
    view.setUint16(cursor + 6, obj.y, false);
    cursor += 8;
    if (obj.crop) {
      view.setUint16(cursor, obj.crop.x, false);
      view.setUint16(cursor + 2, obj.crop.y, false);
      view.setUint16(cursor + 4, obj.crop.width, false);
      view.setUint16(cursor + 6, obj.crop.height, false);
      cursor += 8;
    }
  }
  return buf;
}

function buildWdsPayload(
  windows: ReadonlyArray<{ id: number; x: number; y: number; width: number; height: number }>,
): Uint8Array {
  const buf = new Uint8Array(1 + windows.length * 9);
  const view = new DataView(buf.buffer);
  buf[0] = windows.length;
  let cursor = 1;
  for (const win of windows) {
    buf[cursor] = win.id;
    view.setUint16(cursor + 1, win.x, false);
    view.setUint16(cursor + 3, win.y, false);
    view.setUint16(cursor + 5, win.width, false);
    view.setUint16(cursor + 7, win.height, false);
    cursor += 9;
  }
  return buf;
}

function buildPdsPayload(
  paletteId: number,
  version: number,
  entries: ReadonlyArray<readonly [number, number, number, number, number]>,
): Uint8Array {
  const buf = new Uint8Array(2 + entries.length * 5);
  buf[0] = paletteId;
  buf[1] = version;
  let cursor = 2;
  for (const [entryId, y, cr, cb, alpha] of entries) {
    buf[cursor] = entryId;
    buf[cursor + 1] = y;
    buf[cursor + 2] = cr;
    buf[cursor + 3] = cb;
    buf[cursor + 4] = alpha;
    cursor += 5;
  }
  return buf;
}

function buildOdsFirstPayload(opts: {
  objectId: number;
  version?: number;
  seqFlag: number;
  totalRleLen: number;
  width: number;
  height: number;
  rleChunk: Uint8Array;
}): Uint8Array {
  const buf = new Uint8Array(11 + opts.rleChunk.length);
  const view = new DataView(buf.buffer);
  view.setUint16(0, opts.objectId, false);
  buf[2] = opts.version ?? 0;
  buf[3] = opts.seqFlag;
  const dataLen = opts.totalRleLen + 4;
  buf[4] = (dataLen >>> 16) & 0xff;
  buf[5] = (dataLen >>> 8) & 0xff;
  buf[6] = dataLen & 0xff;
  view.setUint16(7, opts.width, false);
  view.setUint16(9, opts.height, false);
  buf.set(opts.rleChunk, 11);
  return buf;
}

function buildOdsContinuationPayload(opts: {
  objectId: number;
  version?: number;
  seqFlag: number;
  rleChunk: Uint8Array;
}): Uint8Array {
  const buf = new Uint8Array(4 + opts.rleChunk.length);
  const view = new DataView(buf.buffer);
  view.setUint16(0, opts.objectId, false);
  buf[2] = opts.version ?? 0;
  buf[3] = opts.seqFlag;
  buf.set(opts.rleChunk, 4);
  return buf;
}

function pixelAt(rgba: Uint8ClampedArray, width: number, x: number, y: number): number[] {
  const off = (y * width + x) * 4;
  return [rgba[off]!, rgba[off + 1]!, rgba[off + 2]!, rgba[off + 3]!];
}

test('isPgsCodec recognizes PGS codec aliases case-insensitively', () => {
  assert.equal(isPgsCodec('pgs'), true);
  assert.equal(isPgsCodec('PGSSUB'), true);
  assert.equal(isPgsCodec('hdmv_pgs_subtitle'), true);
  assert.equal(isPgsCodec(' sup '), true);
  assert.equal(isPgsCodec('ass'), false);
  assert.equal(isPgsCodec('webvtt'), false);
  assert.equal(isPgsCodec(undefined), false);
});

test('ycbcrToRgba converts BT.709 pure white, black, red, and transparent alpha=0 accurately', () => {
  assert.deepEqual(ycbcrToRgba(235, 128, 128, 255), [255, 255, 255, 255]);
  assert.deepEqual(ycbcrToRgba(16, 128, 128, 255), [0, 0, 0, 255]);

  const [r, g, b, a] = ycbcrToRgba(63, 240, 102, 255);
  assert.equal(r, 255);
  assert.ok(g <= 1, `expected green <= 1 for BT.709 red, got ${g}`);
  assert.equal(b, 0);
  assert.equal(a, 255);

  const [, , , transparentA] = ycbcrToRgba(235, 128, 128, 0);
  assert.equal(transparentA, 0);
});

test('decodePgsRle decodes all 5 Blu-ray PGS RLE forms and EOL accurately', () => {
  const palette = new Uint8ClampedArray(256 * 4);
  // Color 0: semi-transparent blue so we verify color 0 runs actually write palette[0]
  palette.set([10, 20, 30, 40], 0 * 4);
  // Color 1: opaque white
  palette.set([255, 255, 255, 255], 1 * 4);
  // Color 2: opaque red
  palette.set([255, 0, 0, 255], 2 * 4);
  // Color 3: opaque green
  palette.set([0, 255, 0, 255], 3 * 4);

  // Image 140 x 3:
  // Row 0:
  //   - 1 single pixel of color 1 (`0x01`)
  //   - 3 pixels of color 0 (`0x00 0x03`) -> short color-0 run (0b00xxxxxx)
  //   - 70 pixels of color 0 (`0x00 0x40 0x46`) -> long color-0 run (0b01xxxxxx nextByte)
  //   - 4 pixels of color 2 (`0x00 0x84 0x02`) -> short color-C run (0b10xxxxxx color)
  //   - 62 pixels of color 3 (`0x00 0xC0 0x3E 0x03`) -> long color-C run (0b11xxxxxx nextByte color)
  //   - EOL (`0x00 0x00`)
  // Row 1:
  //   - 130 pixels of color 2 (`0x00 0xC0 0x82 0x02`) -> long color-C run (> 63)
  //   - EOL (`0x00 0x00`)
  // Row 2:
  //   - single pixel of color 3 (`0x03`)
  const rle = new Uint8Array([
    0x01,
    0x00, 0x03,
    0x00, 0x40, 0x46,
    0x00, 0x84, 0x02,
    0x00, 0xc0, 0x3e, 0x03,
    0x00, 0x00,
    0x00, 0xc0, 0x82, 0x02,
    0x00, 0x00,
    0x03,
  ]);

  const width = 140;
  const height = 3;
  const rgba = decodePgsRle(rle, width, height, palette);

  assert.equal(rgba.length, width * height * 4);
  // Row 0 checks
  assert.deepEqual(pixelAt(rgba, width, 0, 0), [255, 255, 255, 255]);
  assert.deepEqual(pixelAt(rgba, width, 1, 0), [10, 20, 30, 40]);
  assert.deepEqual(pixelAt(rgba, width, 3, 0), [10, 20, 30, 40]);
  assert.deepEqual(pixelAt(rgba, width, 4, 0), [10, 20, 30, 40]);
  assert.deepEqual(pixelAt(rgba, width, 73, 0), [10, 20, 30, 40]);
  assert.deepEqual(pixelAt(rgba, width, 74, 0), [255, 0, 0, 255]);
  assert.deepEqual(pixelAt(rgba, width, 77, 0), [255, 0, 0, 255]);
  assert.deepEqual(pixelAt(rgba, width, 78, 0), [0, 255, 0, 255]);
  assert.deepEqual(pixelAt(rgba, width, 139, 0), [0, 255, 0, 255]);

  // Row 1 checks
  assert.deepEqual(pixelAt(rgba, width, 0, 1), [255, 0, 0, 255]);
  assert.deepEqual(pixelAt(rgba, width, 129, 1), [255, 0, 0, 255]);
  assert.deepEqual(pixelAt(rgba, width, 130, 1), [0, 0, 0, 0]); // unwritten remainder

  // Row 2 checks
  assert.deepEqual(pixelAt(rgba, width, 0, 2), [0, 255, 0, 255]);
  assert.deepEqual(pixelAt(rgba, width, 1, 2), [0, 0, 0, 0]);
});

test('decodePgsRle is bounds-safe on truncated, overflowing, and zero-sized inputs', () => {
  const palette = new Uint8ClampedArray(256 * 4);
  palette.set([255, 255, 255, 255], 1 * 4);

  // Zero dimensions
  assert.equal(decodePgsRle(new Uint8Array([0x01]), 0, 10, palette).length, 0);
  assert.equal(decodePgsRle(new Uint8Array([0x01]), 10, -1, palette).length, 0);

  // Truncated after 0x00, 0x40, 0x80, 0xC0
  for (const truncated of [
    new Uint8Array([0x00]),
    new Uint8Array([0x00, 0x41]),
    new Uint8Array([0x00, 0x85]),
    new Uint8Array([0x00, 0xc1]),
    new Uint8Array([0x00, 0xc1, 0x05]),
  ]) {
    const out = decodePgsRle(truncated, 4, 2, palette);
    assert.equal(out.length, 4 * 2 * 4);
  }

  // Run exceeding row width and extra rows exceeding height
  const overflow = new Uint8Array([
    0x00, 0x90, 0x01, // 16 pixels into 4px-wide row
    0x00, 0x00,       // row 1
    0x01, 0x01, 0x01, 0x01, 0x01, 0x01, // 6 pixels into 4px-wide row
    0x00, 0x00,       // row 2 (out of bounds for height=2)
    0x01,
  ]);
  const out = decodePgsRle(overflow, 4, 2, palette);
  assert.equal(out.length, 32);
  assert.deepEqual(pixelAt(out, 4, 3, 0), [255, 255, 255, 255]);
  assert.deepEqual(pixelAt(out, 4, 3, 1), [255, 255, 255, 255]);
});

test('parsePgsSup parses Epoch Start, WDS, PDS, single & multi-fragment ODS, cropped PCS, END, and clear cues', () => {
  // Cue 1 at t = 2.0s (PTS = 180000): Epoch Start, single-fragment ODS, cropped PCS
  const pts1 = 2 * PGS_CLOCK_HZ;
  const rleObj1 = new Uint8Array([
    0x01, 0x01, 0x00, 0x00, // row 0: white, white
    0x02, 0x02, 0x00, 0x00, // row 1: red, red
  ]);

  const cue1 = concatBytes(
    buildSegment(
      PGS_SEG_PCS,
      pts1,
      buildPcsPayload({
        videoWidth: 1920,
        videoHeight: 1080,
        compositionNumber: 1,
        compositionState: 0x80, // Epoch Start
        paletteId: 0,
        objects: [
          {
            objectId: 10,
            windowId: 0,
            x: 400,
            y: 900,
            crop: { x: 1, y: 0, width: 1, height: 2 },
          },
        ],
      }),
    ),
    buildSegment(
      PGS_SEG_WDS,
      pts1,
      buildWdsPayload([{ id: 0, x: 350, y: 880, width: 1200, height: 150 }]),
    ),
    buildSegment(
      PGS_SEG_PDS,
      pts1,
      buildPdsPayload(0, 0, [
        [0, 16, 128, 128, 0],     // transparent
        [1, 235, 128, 128, 255],  // white
        [2, 63, 240, 102, 255],   // red
      ]),
    ),
    buildSegment(
      PGS_SEG_ODS,
      pts1,
      buildOdsFirstPayload({
        objectId: 10,
        seqFlag: 0xc0, // single fragment
        totalRleLen: rleObj1.length,
        width: 2,
        height: 2,
        rleChunk: rleObj1,
      }),
    ),
    buildSegment(PGS_SEG_END, pts1, new Uint8Array(0)),
  );

  // Cue 2 at t = 5.0s: Clear screen (empty composition objects)
  const pts2 = 5 * PGS_CLOCK_HZ;
  const cue2 = concatBytes(
    buildSegment(
      PGS_SEG_PCS,
      pts2,
      buildPcsPayload({
        videoWidth: 1920,
        videoHeight: 1080,
        compositionNumber: 2,
        compositionState: 0x00, // Normal
        paletteId: 0,
        objects: [],
      }),
    ),
    buildSegment(PGS_SEG_END, pts2, new Uint8Array(0)),
  );

  // Cue 3 at t = 8.5s: New Epoch Start + 3-fragment multi-ODS object (0x80 -> 0x00 -> 0x40)
  const pts3 = Math.round(8.5 * PGS_CLOCK_HZ);
  const fullRleObj3 = new Uint8Array([
    0x00, 0x84, 0x01, // 4 pixels of color 1 (white)
    0x00, 0x00,       // EOL
    0x00, 0x84, 0x01, // 4 pixels of color 1
    0x00, 0x00,       // EOL
  ]);
  const frag1 = fullRleObj3.subarray(0, 3);
  const frag2 = fullRleObj3.subarray(3, 6);
  const frag3 = fullRleObj3.subarray(6);

  const cue3 = concatBytes(
    buildSegment(
      PGS_SEG_PCS,
      pts3,
      buildPcsPayload({
        videoWidth: 1920,
        videoHeight: 1080,
        compositionNumber: 3,
        compositionState: 0x80, // Epoch Start resets object 10 from epoch 1
        paletteId: 1,
        objects: [
          { objectId: 10, windowId: 0, x: 0, y: 0 }, // must NOT exist anymore after Epoch Start!
          { objectId: 20, windowId: 1, x: 500, y: 920 },
        ],
      }),
    ),
    buildSegment(
      PGS_SEG_PDS,
      pts3,
      buildPdsPayload(1, 0, [[1, 235, 128, 128, 200]]),
    ),
    buildSegment(
      PGS_SEG_ODS,
      pts3,
      buildOdsFirstPayload({
        objectId: 20,
        seqFlag: 0x80, // first fragment
        totalRleLen: fullRleObj3.length,
        width: 4,
        height: 2,
        rleChunk: frag1,
      }),
    ),
    buildSegment(
      PGS_SEG_ODS,
      pts3,
      buildOdsContinuationPayload({
        objectId: 20,
        seqFlag: 0x00, // middle fragment
        rleChunk: frag2,
      }),
    ),
    buildSegment(
      PGS_SEG_ODS,
      pts3,
      buildOdsContinuationPayload({
        objectId: 20,
        seqFlag: 0x40, // last fragment
        rleChunk: frag3,
      }),
    ),
    buildSegment(PGS_SEG_END, pts3, new Uint8Array(0)),
  );

  // Append a truncated trailing segment header to verify graceful handling
  const truncatedTail = new Uint8Array([0x50, 0x47, 0x00, 0x01]);
  const supBytes = concatBytes(cue1, cue2, cue3, truncatedTail);

  const track = parsePgsSup(supBytes);
  assert.equal(track.cues.length, 3);

  // Verify Cue 1
  const c1 = track.cues[0]!;
  assert.equal(c1.startSec, 2.0);
  assert.equal(c1.videoWidth, 1920);
  assert.equal(c1.videoHeight, 1080);
  assert.equal(c1.objects.length, 1);
  const obj1 = c1.objects[0]!;
  assert.equal(obj1.objectId, 10);
  assert.equal(obj1.x, 400);
  assert.equal(obj1.y, 900);
  assert.equal(obj1.width, 2);
  assert.equal(obj1.height, 2);
  assert.deepEqual(obj1.crop, { x: 1, y: 0, width: 1, height: 2 });
  assert.deepEqual(obj1.window, { id: 0, x: 350, y: 880, width: 1200, height: 150 });
  const rgba1 = decodePgsObjectRgba(obj1);
  assert.deepEqual(pixelAt(rgba1, 2, 0, 0), [255, 255, 255, 255]);
  assert.deepEqual(pixelAt(rgba1, 2, 1, 1)[0], 255); // red R=255
  assert.deepEqual(pixelAt(rgba1, 2, 1, 1)[2], 0);   // red B=0

  // Verify Cue 2 (clear cue)
  const c2 = track.cues[1]!;
  assert.equal(c2.startSec, 5.0);
  assert.equal(c2.objects.length, 0);

  // Verify Cue 3 (Epoch Start cleared object 10; multi-fragment object 20 reassembled)
  const c3 = track.cues[2]!;
  assert.equal(c3.startSec, 8.5);
  assert.equal(c3.objects.length, 1);
  const obj3 = c3.objects[0]!;
  assert.equal(obj3.objectId, 20);
  assert.equal(obj3.width, 4);
  assert.equal(obj3.height, 2);
  const rgba3 = decodePgsObjectRgba(obj3);
  assert.deepEqual(pixelAt(rgba3, 4, 0, 0), [255, 255, 255, 200]);
  assert.deepEqual(pixelAt(rgba3, 4, 3, 1), [255, 255, 255, 200]);

  // Verify findPgsCueAtTime binary search across boundaries, clear cues, and backward seeks
  assert.equal(findPgsCueAtTime(track, 0), null);
  assert.equal(findPgsCueAtTime(track, 1.999), null);
  assert.equal(findPgsCueAtTime(track, 2.0), c1);
  assert.equal(findPgsCueAtTime(track, 3.5), c1);
  assert.equal(findPgsCueAtTime(track, 5.0), c2);
  assert.equal(findPgsCueAtTime(track, 7.9), c2);
  assert.equal(findPgsCueAtTime(track, 8.5), c3);
  assert.equal(findPgsCueAtTime(track, 999), c3);
  // Backward seek
  assert.equal(findPgsCueAtTime(track, 2.5), c1);
  assert.equal(findPgsCueAtTime(track, 0.5), null);
});

test('parsePgsSup preserves immutable palette snapshots across palette-only fade updates', () => {
  const pts1 = 1 * PGS_CLOCK_HZ;
  const pts2 = 2 * PGS_CLOCK_HZ;
  const rle = new Uint8Array([0x01, 0x00, 0x00]);

  const sup = concatBytes(
    // Initial cue: opaque white
    buildSegment(
      PGS_SEG_PCS,
      pts1,
      buildPcsPayload({
        videoWidth: 1920,
        videoHeight: 1080,
        compositionState: 0x80,
        paletteId: 0,
        objects: [{ objectId: 1, windowId: 0, x: 100, y: 100 }],
      }),
    ),
    buildSegment(PGS_SEG_PDS, pts1, buildPdsPayload(0, 0, [[1, 235, 128, 128, 255]])),
    buildSegment(
      PGS_SEG_ODS,
      pts1,
      buildOdsFirstPayload({
        objectId: 1,
        seqFlag: 0xc0,
        totalRleLen: rle.length,
        width: 1,
        height: 1,
        rleChunk: rle,
      }),
    ),
    buildSegment(PGS_SEG_END, pts1, new Uint8Array(0)),

    // Palette-only fade update (paletteUpdateFlag = 0x80, objects = [])
    buildSegment(
      PGS_SEG_PCS,
      pts2,
      buildPcsPayload({
        videoWidth: 1920,
        videoHeight: 1080,
        compositionState: 0x00,
        paletteUpdateFlag: 0x80,
        paletteId: 0,
        objects: [],
      }),
    ),
    buildSegment(PGS_SEG_PDS, pts2, buildPdsPayload(0, 1, [[1, 235, 128, 128, 64]])),
    buildSegment(PGS_SEG_END, pts2, new Uint8Array(0)),
  );

  const track = parsePgsSup(sup);
  assert.equal(track.cues.length, 2);
  assert.equal(track.cues[0]!.objects.length, 1);
  assert.equal(track.cues[1]!.objects.length, 1);
  // Cue 0 must retain original alpha=255 while Cue 1 gets updated alpha=64
  assert.deepEqual(Array.from(decodePgsObjectRgba(track.cues[0]!.objects[0]!)), [255, 255, 255, 255]);
  assert.deepEqual(Array.from(decodePgsObjectRgba(track.cues[1]!.objects[0]!)), [255, 255, 255, 64]);
});

test('parsePgsSup rejects invalid magic and handles empty buffer', () => {
  assert.deepEqual(parsePgsSup(new Uint8Array(0)), { cues: [] });
  assert.throws(
    () => parsePgsSup(new TextEncoder().encode('<html>404</html>')),
    /Invalid PGS \.sup header magic/,
  );
});

test('computeVideoContentRect handles letterboxing, pillarboxing, and canvas offset', () => {
  // 16:9 video in a 1000x1000 square box -> letterboxed (1000x562.5 centered vertically)
  const letterbox = computeVideoContentRect({
    videoBoxWidth: 1000,
    videoBoxHeight: 1000,
    intrinsicWidth: 1920,
    intrinsicHeight: 1080,
  });
  assert.equal(letterbox.x, 0);
  assert.equal(letterbox.width, 1000);
  assert.ok(Math.abs(letterbox.height - 562.5) < 0.01);
  assert.ok(Math.abs(letterbox.y - 218.75) < 0.01);

  // 4:3 video in a 1920x1080 box with offset -> pillarboxed (1440x1080 centered horizontally)
  const pillarbox = computeVideoContentRect({
    videoBoxWidth: 1920,
    videoBoxHeight: 1080,
    intrinsicWidth: 1440,
    intrinsicHeight: 1080,
    offsetX: 10,
    offsetY: 20,
  });
  assert.equal(pillarbox.width, 1440);
  assert.equal(pillarbox.height, 1080);
  assert.equal(pillarbox.x, 250);
  assert.equal(pillarbox.y, 20);

  // object-fit: cover on 16:9 video in 1000x1000 square box scales height to 1000 and crops sides
  const covered = computeVideoContentRect({
    videoBoxWidth: 1000,
    videoBoxHeight: 1000,
    intrinsicWidth: 1920,
    intrinsicHeight: 1080,
    videoFit: 'cover',
  });
  assert.equal(covered.height, 1000);
  assert.ok(covered.width > 1777 && covered.width < 1778);
  assert.ok(covered.x < -388 && covered.x > -389);
  assert.equal(covered.y, 0);

  // object-fit: fill stretches to exact box bounds
  const filled = computeVideoContentRect({
    videoBoxWidth: 1000,
    videoBoxHeight: 1000,
    intrinsicWidth: 1920,
    intrinsicHeight: 1080,
    offsetX: 5,
    offsetY: 10,
    videoFit: 'fill',
  });
  assert.deepEqual(filled, { x: 5, y: 10, width: 1000, height: 1000 });
});

test('PgsCanvasRenderer streams chunked windows on demand and prefetches next window', async () => {
  const pts0 = 2 * PGS_CLOCK_HZ;
  const supWin0 = concatBytes(
    buildSegment(
      PGS_SEG_PCS,
      pts0,
      buildPcsPayload({
        videoWidth: 1920,
        videoHeight: 1080,
        compositionState: 0x80,
        paletteUpdateFlag: 0,
        paletteId: 0,
        objects: [{ objectId: 1, windowId: 0, x: 10, y: 20 }],
      }),
    ),
    buildSegment(PGS_SEG_PDS, pts0, buildPdsPayload(0, 0, [[1, 235, 128, 128, 255]])),
    buildSegment(
      PGS_SEG_ODS,
      pts0,
      buildOdsFirstPayload({
        objectId: 1,
        version: 0,
        seqFlag: 0xc0,
        totalRleLen: 3,
        width: 1,
        height: 1,
        rleChunk: new Uint8Array([1, 0, 0]),
      }),
    ),
    buildSegment(PGS_SEG_END, pts0, new Uint8Array(0)),
  );

  // Also verify lazy worker client loads descriptors and decodes cues on demand in Node.
  const win0Buf = new Uint8Array(supWin0).buffer;
  const parsedWin0 = parsePgsSup(win0Buf.slice(0));
  const directCue = await decodePgsCueFromTrack(parsedWin0, 0);
  assert.equal(directCue.objects.length, 1);
  assert.deepEqual(Array.from(directCue.objects[0]!.rgba!), [255, 255, 255, 255]);

  const inlineClient = new BitmapDecodeWorkerClient();
  try {
    const loaded = await inlineClient.loadPgs(win0Buf.slice(0));
    assert.equal(loaded.cues.length, 1);
    assert.equal(findParsedPgsCueAtTime(loaded, 2.5).index, 0);
    const decoded = await inlineClient.decodePgsCue(loaded.trackId, 0);
    assert.deepEqual(Array.from(decoded.objects[0]!.rgba!), [255, 255, 255, 255]);
    inlineClient.releasePgs(loaded.trackId);
    assert.equal(inlineClient.decodePgsCueSync(loaded.trackId, 0), null);
  } finally {
    inlineClient.dispose();
  }

  const requestedUrls: string[] = [];
  const origFetch = globalThis.fetch;
  globalThis.fetch = (async (input: RequestInfo | URL) => {
    const u = String(input);
    requestedUrls.push(u);
    if (u.endsWith('manifest.json')) {
      return new Response(
        JSON.stringify({
          version: 1,
          window_ms: 60_000,
          duration_ms: 180_000,
          total_bytes: supWin0.byteLength * 2,
          windows: [
            { index: 0, start_ms: 0, end_ms: 60_000, byte_offset: 0, byte_length: supWin0.byteLength, cue_count: 1 },
            { index: 1, start_ms: 60_000, end_ms: 120_000, byte_offset: 0, byte_length: supWin0.byteLength, cue_count: 1 },
            { index: 3, start_ms: 180_000, end_ms: 240_000, byte_offset: 0, byte_length: supWin0.byteLength, cue_count: 1 },
          ],
          window_url_template: '/media/v1/assets/1/sub/2/pgs/{window}.sup?ticket=t',
        }),
        { status: 200, headers: { 'Content-Type': 'application/json' } },
      );
    }
    return new Response(win0Buf.slice(0), { status: 200 });
  }) as typeof fetch;

  try {
    const listeners = new Map<string, Set<() => void>>();
    let videoRectReads = 0;
    let canvasRectReads = 0;
    const video = {
      currentTime: 2.5,
      paused: true,
      ended: false,
      clientWidth: 1920,
      clientHeight: 1080,
      videoWidth: 1920,
      videoHeight: 1080,
      getBoundingClientRect: () => {
        videoRectReads += 1;
        return { left: 0, top: 0, width: 1920, height: 1080 };
      },
      addEventListener: (ev: string, fn: () => void) => {
        if (!listeners.has(ev)) listeners.set(ev, new Set());
        listeners.get(ev)!.add(fn);
      },
      removeEventListener: (ev: string, fn: () => void) => {
        listeners.get(ev)?.delete(fn);
      },
    } as unknown as HTMLVideoElement;

    const fakeCtx = {
      imageSmoothingEnabled: true,
      imageSmoothingQuality: 'high',
      clearRect: () => {},
      drawImage: () => {},
      save: () => {},
      restore: () => {},
      beginPath: () => {},
      rect: () => {},
      clip: () => {},
    } as unknown as CanvasRenderingContext2D;

    const canvas = {
      width: 0,
      height: 0,
      style: { pointerEvents: '' },
      getContext: () => fakeCtx,
      getBoundingClientRect: () => {
        canvasRectReads += 1;
        return { left: 0, top: 0, width: 1920, height: 1080 };
      },
    } as unknown as HTMLCanvasElement;

    const renderer = new PgsCanvasRenderer({
      video,
      canvas,
      url: '/media/v1/blobs/full.sup?ticket=t',
      manifestUrl: '/media/v1/assets/1/sub/2/pgs/manifest.json',
      resolveWindowUrl: (raw) => `https://goby.local${raw}`,
    });

    await renderer.load();
    // Initial startup must fetch ONLY manifest + window 0 (deferring window 1 past 50% of window 0 to avoid TTFF contention).
    assert.ok(requestedUrls.includes('/media/v1/assets/1/sub/2/pgs/manifest.json'));
    assert.ok(requestedUrls.some((u) => u.includes('/pgs/0.sup')));
    assert.ok(!requestedUrls.some((u) => u.includes('/pgs/1.sup')));
    assert.ok(!requestedUrls.some((u) => u.includes('/pgs/3.sup')));
    assert.ok(!requestedUrls.some((u) => u.includes('full.sup')));

    // Steady-state timeupdate frames on the same cue must NOT trigger forced layout reflows.
    const videoReadsAfterLoad = videoRectReads;
    const canvasReadsAfterLoad = canvasRectReads;
    for (const fn of listeners.get('timeupdate') ?? []) {
      fn();
      fn();
      fn();
    }
    assert.equal(videoRectReads, videoReadsAfterLoad);
    assert.equal(canvasRectReads, canvasReadsAfterLoad);

    // Advancing past 50% of window 0 (t=32s) prefetches window 1 seamlessly.
    (video as unknown as { currentTime: number }).currentTime = 32;
    for (const fn of listeners.get('timeupdate') ?? []) {
      fn();
    }
    await new Promise((r) => setTimeout(r, 15));
    assert.ok(requestedUrls.some((u) => u.includes('/pgs/1.sup')));

    // Explicit resize event refreshes layout once.
    for (const fn of listeners.get('resize') ?? []) {
      fn();
    }
    assert.equal(videoRectReads, videoReadsAfterLoad + 1);
    assert.equal(canvasRectReads, canvasReadsAfterLoad + 1);

    renderer.dispose();
    // Dispose must release GPU framebuffer memory by resetting canvas backing store to 0x0.
    assert.equal(canvas.width, 0);
    assert.equal(canvas.height, 0);
  } finally {
    globalThis.fetch = origFetch;
  }
});

test('PgsTrackSource loads descriptors lazily without upfront ImageBitmap decode and closes LRU-evicted bitmaps', async () => {
  // Build a 6-display-set PGS .sup with 5 non-empty cues (at 1s, 5s, 9s, 13s, 17s)
  // interleaved with a clear cue (at 3s) so we verify clear cues trigger zero decode RPCs.
  const segments: Uint8Array[] = [];
  const makeNonEmptyCue = (startSec: number, objId: number): Uint8Array => {
    const pts = startSec * PGS_CLOCK_HZ;
    return concatBytes(
      buildSegment(
        PGS_SEG_PCS,
        pts,
        buildPcsPayload({
          videoWidth: 1920,
          videoHeight: 1080,
          compositionState: 0x80,
          paletteId: 0,
          objects: [{ objectId: objId, windowId: 0, x: 100, y: 900 }],
        }),
      ),
      buildSegment(PGS_SEG_PDS, pts, buildPdsPayload(0, 0, [[1, 235, 128, 128, 255]])),
      buildSegment(
        PGS_SEG_ODS,
        pts,
        buildOdsFirstPayload({
          objectId: objId,
          seqFlag: 0xc0,
          totalRleLen: 3,
          width: 1,
          height: 1,
          rleChunk: new Uint8Array([1, 0, 0]),
        }),
      ),
      buildSegment(PGS_SEG_END, pts, new Uint8Array(0)),
    );
  };
  const makeClearCue = (startSec: number): Uint8Array => {
    const pts = startSec * PGS_CLOCK_HZ;
    return concatBytes(
      buildSegment(
        PGS_SEG_PCS,
        pts,
        buildPcsPayload({
          videoWidth: 1920,
          videoHeight: 1080,
          compositionState: 0x00,
          paletteId: 0,
          objects: [],
        }),
      ),
      buildSegment(PGS_SEG_END, pts, new Uint8Array(0)),
    );
  };

  segments.push(
    makeNonEmptyCue(1, 1),  // cue 0 at 1s
    makeClearCue(3),        // cue 1 at 3s (empty clear cue)
    makeNonEmptyCue(5, 2),  // cue 2 at 5s
    makeNonEmptyCue(9, 3),  // cue 3 at 9s
    makeNonEmptyCue(13, 4), // cue 4 at 13s
    makeNonEmptyCue(17, 5), // cue 5 at 17s
  );
  const supBytes = concatBytes(...segments);

  interface FakeBitmap {
    readonly id: number;
    readonly width: number;
    readonly height: number;
    closed: boolean;
    close: () => void;
  }
  const createdBitmaps: FakeBitmap[] = [];
  const postedRequests: BitmapWorkerDecodeRequest[] = [];
  const transferredPerResponse: Transferable[][] = [];
  let workerTerminated = false;

  class MockBitmapWorker {
    onmessage: ((ev: MessageEvent<BitmapWorkerDecodeResponse>) => void) | null = null;
    onerror: ((ev: Event) => void) | null = null;
    private readonly handleWorkerMessage: (ev: MessageEvent<BitmapWorkerDecodeRequest>) => void;

    constructor() {
      this.handleWorkerMessage = createBitmapWorkerMessageHandler((msg, transfer) => {
        transferredPerResponse.push(transfer);
        queueMicrotask(() => {
          if (!workerTerminated) {
            this.onmessage?.({ data: msg } as MessageEvent<BitmapWorkerDecodeResponse>);
          }
        });
      });
    }

    postMessage(req: BitmapWorkerDecodeRequest): void {
      postedRequests.push(req);
      this.handleWorkerMessage({ data: req } as MessageEvent<BitmapWorkerDecodeRequest>);
    }

    terminate(): void {
      workerTerminated = true;
    }
  }

  const prevWindow = (globalThis as Record<string, unknown>).window;
  const prevWorker = (globalThis as Record<string, unknown>).Worker;
  const prevImageData = (globalThis as Record<string, unknown>).ImageData;
  const prevCreateImageBitmap = (globalThis as Record<string, unknown>).createImageBitmap;
  const prevFetch = globalThis.fetch;

  (globalThis as Record<string, unknown>).window = {};
  (globalThis as Record<string, unknown>).Worker = MockBitmapWorker;
  (globalThis as Record<string, unknown>).ImageData = class MockImageData {
    readonly data: Uint8ClampedArray;
    readonly width: number;
    readonly height: number;
    constructor(data: Uint8ClampedArray, width: number, height: number) {
      this.data = data;
      this.width = width;
      this.height = height;
    }
  };
  (globalThis as Record<string, unknown>).createImageBitmap = async (src: {
    width: number;
    height: number;
  }) => {
    const bmp: FakeBitmap = {
      id: createdBitmaps.length,
      width: src.width,
      height: src.height,
      closed: false,
      close() {
        bmp.closed = true;
      },
    };
    createdBitmaps.push(bmp);
    return bmp as unknown as ImageBitmap;
  };
  globalThis.fetch = (async () =>
    ({
      ok: true,
      status: 200,
      arrayBuffer: async () =>
        supBytes.buffer.slice(supBytes.byteOffset, supBytes.byteOffset + supBytes.byteLength),
    }) as unknown as Response) as typeof fetch;

  const flushWorker = async (): Promise<void> => {
    await new Promise((r) => setTimeout(r, 0));
    await new Promise((r) => setTimeout(r, 0));
  };

  try {
    const ac = new AbortController();
    let repaintCount = 0;
    const evictedKeys: Array<object | string> = [];

    const source = new PgsTrackSource({
      url: 'http://localhost/movie.sup',
      maxCachedCues: 2,
    });
    await source.load({
      signal: ac.signal,
      getInitialTimeSec: () => 0,
      requestRepaint: () => {
        repaintCount += 1;
      },
      evictTexture: (key) => {
        evictedKeys.push(key);
      },
    });

    // 1. load() MUST NOT eagerly decode any PGS cue or call createImageBitmap!
    assert.equal(source.isReady(), true);
    assert.equal(createdBitmaps.length, 0, 'pgs-load must not eagerly decode ImageBitmaps');
    assert.equal(source.cachedCueCount, 0);
    assert.equal(postedRequests.length, 1);
    assert.equal(postedRequests[0]!.type, 'pgs-load');

    // 2. Empty clear cue (cue 1 at 3.5s) resolves immediately with zero worker RPCs!
    const clearRes = source.resolveCue(3.5, 1920, 1080);
    assert.equal(clearRes.key, 'full:1');
    assert.equal(clearRes.items.length, 0);
    assert.equal(postedRequests.length, 1);

    // 3. Request cue 0 (1.5s) -> pending, decoded lazily off-thread (plus lookahead cue 2), duplicate deduped.
    const pending0 = source.resolveCue(1.5, 1920, 1080);
    assert.equal(pending0.key, 'full:pending:0');
    assert.equal(pending0.pending, true);
    assert.equal(pending0.items.length, 0);
    source.resolveCue(1.8, 1920, 1080); // deduped while inflight
    await flushWorker();

    // Cue 0 decoded foreground (1 repaint) AND cue 2 prefetched in background (no extra repaint!).
    assert.equal(createdBitmaps.length, 2);
    assert.equal(repaintCount, 1);
    assert.equal(source.cachedCueCount, 2);

    const hit0 = source.resolveCue(1.5, 1920, 1080);
    assert.equal(hit0.key, 'full:0');
    assert.equal(hit0.items.length, 1);
    const tex0 = hit0.items[0]!.decodeSource?.();
    assert.equal(tex0?.kind, 'imageBitmap');
    assert.equal(tex0?.kind === 'imageBitmap' && tex0.bitmap, createdBitmaps[0]);

    // 4. Sequential advance to cue 2 (5.5s) hits prefetched cache immediately with ZERO blank-frame flicker!
    // Cue 2 also prefetches cue 3 in background, evicting LRU cue 0 (since maxCachedCues = 2).
    const hit2 = source.resolveCue(5.5, 1920, 1080);
    assert.equal(hit2.key, 'full:2');
    assert.equal(hit2.items.length, 1);
    await flushWorker();

    assert.equal(createdBitmaps.length, 3);
    assert.equal(source.cachedCueCount, 2);
    assert.equal(createdBitmaps[0]!.closed, true, 'LRU cue 0 bitmap must be closed on eviction');
    assert.equal(createdBitmaps[1]!.closed, false, 'cue 2 must remain cached');
    assert.equal(createdBitmaps[2]!.closed, false, 'prefetched cue 3 must remain cached');
    assert.equal(evictedKeys.length, 1);

    // 5. dispose() closes remaining bitmaps, sends pgs-release, and returns worker to shared pool (NOT terminated).
    source.dispose();
    assert.equal(source.cachedCueCount, 0);
    for (const bmp of createdBitmaps) {
      assert.equal(bmp.closed, true, `bitmap ${bmp.id} must be closed on dispose()`);
    }
    assert.ok(
      postedRequests.some((r) => r.type === 'pgs-release'),
      'dispose() must send pgs-release to free worker track descriptors',
    );
    assert.equal(workerTerminated, false, 'shared pooled bitmap worker stays warm across track switches');
    assert.equal(getSharedBitmapDecodeWorkerRefCount(), 0);

    // Explicit pool teardown terminates the idle shared worker cleanly.
    disposeSharedBitmapDecodeWorker();
    assert.equal(workerTerminated, true);
  } finally {
    disposeSharedBitmapDecodeWorker();
    globalThis.fetch = prevFetch;
    if (prevWindow === undefined) {
      delete (globalThis as Record<string, unknown>).window;
    } else {
      (globalThis as Record<string, unknown>).window = prevWindow;
    }
    if (prevWorker === undefined) {
      delete (globalThis as Record<string, unknown>).Worker;
    } else {
      (globalThis as Record<string, unknown>).Worker = prevWorker;
    }
    if (prevImageData === undefined) {
      delete (globalThis as Record<string, unknown>).ImageData;
    } else {
      (globalThis as Record<string, unknown>).ImageData = prevImageData;
    }
    if (prevCreateImageBitmap === undefined) {
      delete (globalThis as Record<string, unknown>).createImageBitmap;
    } else {
      (globalThis as Record<string, unknown>).createImageBitmap = prevCreateImageBitmap;
    }
  }
});

test('BitmapSubtitleOverlayRenderer avoids blank-frame flicker on adjacent pending cue misses while clearing on inactive timestamps', async () => {
  let clearCount = 0;
  let drawCount = 0;
  let rvfcCb: ((now: number, meta: { mediaTime?: number }) => void) | null = null;

  const mockCtx = {
    imageSmoothingEnabled: true,
    imageSmoothingQuality: 'high',
    clearRect: () => {
      clearCount += 1;
    },
    putImageData: () => {},
    drawImage: () => {
      drawCount += 1;
    },
  };

  const mockCanvas = {
    width: 0,
    height: 0,
    style: { pointerEvents: '' },
    getContext: () => mockCtx,
    getBoundingClientRect: () => ({ left: 0, top: 0, width: 1920, height: 1080 }),
  } as unknown as HTMLCanvasElement;

  const mockVideo = {
    currentTime: 1.0,
    paused: false,
    ended: false,
    videoWidth: 1920,
    videoHeight: 1080,
    clientWidth: 1920,
    clientHeight: 1080,
    getBoundingClientRect: () => ({ left: 0, top: 0, width: 1920, height: 1080 }),
    addEventListener: () => {},
    removeEventListener: () => {},
    requestVideoFrameCallback: (cb: (now: number, meta: { mediaTime?: number }) => void) => {
      rvfcCb = cb;
      return 1;
    },
    cancelVideoFrameCallback: () => {
      rvfcCb = null;
    },
  } as unknown as HTMLVideoElement;

  let cue1Decoded = false;
  const fakeBitmap0 = { width: 10, height: 10 } as unknown as ImageBitmap;
  const fakeBitmap1 = { width: 10, height: 10 } as unknown as ImageBitmap;
  const makeItem = (bmp: ImageBitmap) => ({
    cacheKey: bmp,
    sourceWidth: 10,
    sourceHeight: 10,
    x: 100,
    y: 900,
    subtitleSpaceWidth: 1920,
    subtitleSpaceHeight: 1080,
    decodeSource: () => ({ kind: 'imageBitmap' as const, bitmap: bmp, width: 10, height: 10 }),
  });

  let sourceCtx: { requestRepaint: (force: boolean) => void } | null = null;
  const overlay = new BitmapSubtitleOverlayRenderer({
    video: mockVideo,
    canvas: mockCanvas,
    source: {
      async load(ctx) {
        sourceCtx = ctx;
      },
      isReady: () => true,
      getDefaultIntrinsicDimensions: () => ({ width: 1920, height: 1080 }),
      resolveCue(sec) {
        if (sec >= 1 && sec < 2) {
          return { key: 'cue:0', items: [makeItem(fakeBitmap0)] };
        }
        if (sec >= 2 && sec < 3) {
          if (!cue1Decoded) {
            return { key: 'cue:pending:1', items: [], pending: true };
          }
          return { key: 'cue:1', items: [makeItem(fakeBitmap1)] };
        }
        return { key: 'cue:clear', items: [] };
      },
      dispose() {},
    },
  });

  await overlay.load();
  assert.equal(drawCount, 1);
  const clearsAfterCue0 = clearCount;

  // Adjacent transition at t=2.05s while cue 1 is still decoding off-thread:
  // MUST hold cue 0 without flashing a blank clear frame!
  assert.ok(rvfcCb);
  (rvfcCb as (now: number, meta: { mediaTime?: number }) => void)(16, { mediaTime: 2.05 });
  assert.equal(clearCount, clearsAfterCue0, 'adjacent pending cue must not flash a blank clear frame');
  assert.equal(drawCount, 1);

  // Worker finishes cue 1 -> requestRepaint paints cue 1 seamlessly.
  cue1Decoded = true;
  (mockVideo as unknown as { currentTime: number }).currentTime = 2.05;
  sourceCtx!.requestRepaint(true);
  assert.equal(drawCount, 2);

  // Advancing to t=3.5s where NO cue is active MUST clear cleanly!
  const clearsBeforeEmpty = clearCount;
  (rvfcCb as (now: number, meta: { mediaTime?: number }) => void)(32, { mediaTime: 3.5 });
  assert.equal(clearCount, clearsBeforeEmpty + 1, 'inactive timestamp must clear canvas cleanly');

  overlay.dispose();
});

test('shared bitmap decode worker pool refcounts and reuses one Worker across PGS and VobSub sources', () => {
  let spawnedWorkers = 0;
  let terminatedWorkers = 0;

  class CountingMockWorker {
    onmessage: ((ev: MessageEvent<BitmapWorkerDecodeResponse>) => void) | null = null;
    onerror: ((ev: Event) => void) | null = null;
    constructor() {
      spawnedWorkers += 1;
    }
    postMessage(): void {}
    terminate(): void {
      terminatedWorkers += 1;
    }
  }

  const prevWindow = (globalThis as Record<string, unknown>).window;
  const prevWorker = (globalThis as Record<string, unknown>).Worker;
  (globalThis as Record<string, unknown>).window = {};
  (globalThis as Record<string, unknown>).Worker = CountingMockWorker;

  try {
    disposeSharedBitmapDecodeWorker();
    assert.equal(getSharedBitmapDecodeWorkerRefCount(), 0);

    // Direct pool acquire/release refcounting.
    const w1 = acquireSharedBitmapDecodeWorker();
    const w2 = acquireSharedBitmapDecodeWorker();
    assert.equal(w1, w2, 'concurrent acquires must share one pooled Worker client');
    assert.equal(spawnedWorkers, 1);
    assert.equal(getSharedBitmapDecodeWorkerRefCount(), 2);

    // PGS + VobSub sources share the exact same pooled Worker without spawning more OS threads.
    const pgsSource = new PgsTrackSource({ url: 'http://localhost/a.sup' });
    const vobSource = new VobSubTrackSource('http://localhost/b.gvob');
    assert.equal(spawnedWorkers, 1);
    assert.equal(getSharedBitmapDecodeWorkerRefCount(), 4);

    pgsSource.dispose();
    vobSource.dispose();
    releaseSharedBitmapDecodeWorker(w1);
    releaseSharedBitmapDecodeWorker(w2);
    assert.equal(getSharedBitmapDecodeWorkerRefCount(), 0);
    assert.equal(terminatedWorkers, 0, 'idle pooled worker stays warm across track/episode switches');

    // Subsequent track switch reuses the warm pooled worker with zero respawns.
    const pgsNext = new PgsTrackSource({ url: 'http://localhost/ep2.sup' });
    assert.equal(spawnedWorkers, 1);
    assert.equal(getSharedBitmapDecodeWorkerRefCount(), 1);
    pgsNext.dispose();

    disposeSharedBitmapDecodeWorker();
    assert.equal(terminatedWorkers, 1);
  } finally {
    disposeSharedBitmapDecodeWorker();
    if (prevWindow === undefined) {
      delete (globalThis as Record<string, unknown>).window;
    } else {
      (globalThis as Record<string, unknown>).window = prevWindow;
    }
    if (prevWorker === undefined) {
      delete (globalThis as Record<string, unknown>).Worker;
    } else {
      (globalThis as Record<string, unknown>).Worker = prevWorker;
    }
  }
});

test('PgsTrackSource refreshes windowed PGS tickets on updateSource without tearing down loaded windows', async () => {
  const pts0 = 2 * PGS_CLOCK_HZ;
  const supWin0 = concatBytes(
    buildSegment(
      PGS_SEG_PCS,
      pts0,
      buildPcsPayload({
        videoWidth: 1920,
        videoHeight: 1080,
        compositionState: 0x80,
        paletteId: 0,
        objects: [{ objectId: 1, windowId: 0, x: 100, y: 900 }],
      }),
    ),
    buildSegment(PGS_SEG_PDS, pts0, buildPdsPayload(0, 0, [[1, 235, 128, 128, 255]])),
    buildSegment(
      PGS_SEG_ODS,
      pts0,
      buildOdsFirstPayload({
        objectId: 1,
        seqFlag: 0xc0,
        totalRleLen: 3,
        width: 1,
        height: 1,
        rleChunk: new Uint8Array([1, 0, 0]),
      }),
    ),
    buildSegment(PGS_SEG_END, pts0, new Uint8Array(0)),
  );
  const supBuf = new Uint8Array(supWin0).buffer as ArrayBuffer;

  const fetchedUrls: string[] = [];
  let acceptOldTicket = true;
  const origFetch = globalThis.fetch;
  globalThis.fetch = (async (input: RequestInfo | URL) => {
    const url = String(input);
    fetchedUrls.push(url);
    if (url.includes('manifest.json')) {
      return new Response(
        JSON.stringify({
          version: 1,
          window_ms: 60_000,
          duration_ms: 240_000,
          total_bytes: supWin0.byteLength * 4,
          windows: [
            { index: 0, start_ms: 0, end_ms: 60_000, byte_offset: 0, byte_length: supWin0.byteLength, cue_count: 1 },
            { index: 1, start_ms: 60_000, end_ms: 120_000, byte_offset: 0, byte_length: supWin0.byteLength, cue_count: 1 },
            { index: 3, start_ms: 180_000, end_ms: 240_000, byte_offset: 0, byte_length: supWin0.byteLength, cue_count: 1 },
          ],
          window_url_template: '/media/v1/assets/1/sub/2/pgs/{window}.sup?ticket=old-ticket',
        }),
        { status: 200, headers: { 'Content-Type': 'application/json' } },
      );
    }
    if (url.includes('ticket=old-ticket') && !acceptOldTicket) {
      return new Response('expired', { status: 401 });
    }
    return new Response(supBuf.slice(0), { status: 200 });
  }) as typeof fetch;

  const client = new BitmapDecodeWorkerClient();
  let repaints = 0;
  const source = new PgsTrackSource({
    url: '/media/v1/blobs/full.sup?ticket=old-ticket',
    manifestUrl: '/media/v1/assets/1/sub/2/pgs/manifest.json?ticket=old-ticket',
    resolveWindowUrl: (raw) => `https://goby.local${raw}`,
    workerClient: client,
  });

  try {
    const ac = new AbortController();
    await source.load({
      signal: ac.signal,
      getInitialTimeSec: () => 2,
      requestRepaint: () => {
        repaints += 1;
      },
      evictTexture: () => {},
    });

    assert.ok(fetchedUrls.some((u) => u === 'https://goby.local/media/v1/assets/1/sub/2/pgs/0.sup?ticket=old-ticket'));

    // Rotate ticket on renegotiation: old ticket now returns 401.
    acceptOldTicket = false;
    source.updateSource({
      url: '/media/v1/blobs/full.sup?ticket=fresh-ticket',
      manifestUrl: '/media/v1/assets/1/sub/2/pgs/manifest.json?ticket=fresh-ticket',
    });
    assert.ok(repaints >= 1, 'updateSource with refreshed ticket requests repaint');

    // Seek to window 3 -> must fetch using fresh-ticket without re-fetching manifest.json.
    source.resolveCue(185, 1920, 1080);
    await new Promise((r) => setTimeout(r, 15));

    assert.equal(
      fetchedUrls.filter((u) => u.includes('manifest.json')).length,
      1,
      'must not re-fetch manifest on ticket rotation',
    );
    assert.ok(
      fetchedUrls.includes('https://goby.local/media/v1/assets/1/sub/2/pgs/3.sup?ticket=fresh-ticket'),
      `expected window 3 fetch with fresh-ticket, got: ${JSON.stringify(fetchedUrls)}`,
    );
    assert.equal(
      source.resolveCue(185, 1920, 1080).key,
      'w3:0',
      'window 3 cue should resolve cleanly after ticket refresh',
    );
  } finally {
    source.dispose();
    client.dispose();
    globalThis.fetch = origFetch;
  }
});

test('PgsTrackSource tombstones 404 windows, applies exponential backoff on 500 windows, and suppresses corrupt cue decode retries', async () => {
  const pts0 = 2 * PGS_CLOCK_HZ;
  const supBytes = concatBytes(
    buildSegment(
      PGS_SEG_PCS,
      pts0,
      buildPcsPayload({
        videoWidth: 1920,
        videoHeight: 1080,
        compositionState: 0x80,
        paletteId: 0,
        objects: [{ objectId: 1, windowId: 0, x: 100, y: 900 }],
      }),
    ),
    buildSegment(PGS_SEG_PDS, pts0, buildPdsPayload(0, 0, [[1, 235, 128, 128, 255]])),
    buildSegment(
      PGS_SEG_ODS,
      pts0,
      buildOdsFirstPayload({
        objectId: 1,
        seqFlag: 0xc0,
        totalRleLen: 3,
        width: 1,
        height: 1,
        rleChunk: new Uint8Array([1, 0, 0]),
      }),
    ),
    buildSegment(PGS_SEG_END, pts0, new Uint8Array(0)),
  );

  // Part 1: Failed PGS windows (404 permanent tombstone + 500 exponential backoff + ticket reset).
  const origFetch = globalThis.fetch;
  let nowMs = 10_000;
  let win0Fetches = 0;
  let win1Fetches = 0;
  let win1Status = 500;

  globalThis.fetch = (async (input: string | URL | Request) => {
    const url = String(input);
    if (url.includes('manifest.json')) {
      return new Response(
        JSON.stringify({
          version: 1,
          window_ms: 60_000,
          duration_ms: 180_000,
          total_bytes: supBytes.byteLength * 2,
          windows: [
            { index: 0, start_ms: 0, end_ms: 60_000, byte_offset: 0, byte_length: supBytes.byteLength, cue_count: 1 },
            { index: 1, start_ms: 60_000, end_ms: 120_000, byte_offset: 0, byte_length: supBytes.byteLength, cue_count: 1 },
          ],
          window_url_template: '/media/v1/assets/1/sub/2/pgs/{window}.sup?ticket=t1',
        }),
        { status: 200, headers: { 'Content-Type': 'application/json' } },
      );
    }
    if (url.includes('/pgs/0.sup')) {
      win0Fetches += 1;
      if (url.includes('ticket=t2')) {
        return new Response(supBytes.slice(), { status: 200 });
      }
      return new Response('not found', { status: 404 });
    }
    if (url.includes('/pgs/1.sup')) {
      win1Fetches += 1;
      if (win1Status === 200) {
        return new Response(supBytes.slice(), { status: 200 });
      }
      return new Response('server error', { status: win1Status });
    }
    return new Response('not found', { status: 404 });
  }) as typeof fetch;

  const client = new BitmapDecodeWorkerClient();
  const source = new PgsTrackSource({
    url: '/media/v1/blobs/full.sup?ticket=t1',
    manifestUrl: '/media/v1/assets/1/sub/2/pgs/manifest.json?ticket=t1',
    resolveWindowUrl: (raw) => `https://goby.local${raw}`,
    workerClient: client,
    now: () => nowMs,
  });

  try {
    const ac = new AbortController();
    await source.load({
      signal: ac.signal,
      getInitialTimeSec: () => 2,
      requestRepaint: () => {},
      evictTexture: () => {},
    });
    await new Promise((r) => setTimeout(r, 15));

    assert.equal(win0Fetches, 1);
    assert.equal(win1Fetches, 0, 'startup must defer window 1 until playback reaches 50% of window 0');

    // Progress past 50% of window 0 (t=31s) to trigger window 1 prefetch (which returns 500).
    source.resolveCue(31, 1920, 1080);
    await new Promise((r) => setTimeout(r, 15));
    assert.equal(win1Fetches, 1);

    // Simulating 60Hz video frames during the backoff window must trigger ZERO retries!
    for (let f = 0; f < 30; f += 1) {
      nowMs += 16;
      source.resolveCue(31 + f * 0.016, 1920, 1080);
    }
    await new Promise((r) => setTimeout(r, 15));
    assert.equal(win0Fetches, 1, '404 window must be permanently tombstoned');
    assert.equal(win1Fetches, 1, '500 window must wait for exponential backoff (1000ms)');

    // Advance past 1s first backoff -> win1 retries once (still 500 -> backoff now 2000ms), win0 stays tombstoned!
    nowMs += 1000;
    source.resolveCue(32, 1920, 1080);
    await new Promise((r) => setTimeout(r, 15));
    assert.equal(win0Fetches, 1, '404 window must never retry even after backoff');
    assert.equal(win1Fetches, 2, '500 window should retry once after 1000ms backoff');

    // Advancing 1500ms (< 2000ms second backoff) must NOT retry win1.
    nowMs += 1500;
    source.resolveCue(32.5, 1920, 1080);
    await new Promise((r) => setTimeout(r, 15));
    assert.equal(win1Fetches, 2, '500 window must respect doubled 2000ms backoff');

    // Advancing another 600ms (>= 2000ms) with server now returning 200 loads win1 cleanly!
    win1Status = 200;
    nowMs += 600;
    source.resolveCue(33, 1920, 1080);
    await new Promise((r) => setTimeout(r, 15));
    assert.equal(win1Fetches, 3);

    // Ticket refresh clears failed window tombstones so win0 can now load with ticket=t2.
    source.updateWindowTemplate('/media/v1/assets/1/sub/2/pgs/{window}.sup?ticket=t2');
    source.resolveCue(2.8, 1920, 1080);
    await new Promise((r) => setTimeout(r, 15));
    assert.equal(win0Fetches, 2);
    assert.equal(source.resolveCue(2.8, 1920, 1080).key, 'w0:0');
  } finally {
    source.dispose();
    client.dispose();
    globalThis.fetch = origFetch;
  }

  // Part 2: Corrupt PGS bitmap cue rejection in Worker must NOT loop at 60Hz.
  const prevWindow = (globalThis as Record<string, unknown>).window;
  const prevWorker = (globalThis as Record<string, unknown>).Worker;
  let decodeCalls = 0;

  class FailingCueWorker {
    onmessage: ((ev: MessageEvent<BitmapWorkerDecodeResponse>) => void) | null = null;
    onerror: ((ev: ErrorEvent) => void) | null = null;
    private readonly handler = createBitmapWorkerMessageHandler((resp) => {
      queueMicrotask(() => this.onmessage?.({ data: resp } as MessageEvent<BitmapWorkerDecodeResponse>));
    });
    postMessage(req: BitmapWorkerDecodeRequest): void {
      if (req.type === 'pgs-decode-cue') {
        decodeCalls += 1;
        queueMicrotask(() =>
          this.onmessage?.({
            data: { id: req.id, type: 'pgs-decode-cue', error: 'corrupt RLE stream' },
          } as MessageEvent<BitmapWorkerDecodeResponse>),
        );
        return;
      }
      this.handler({ data: req } as MessageEvent<BitmapWorkerDecodeRequest>);
    }
    terminate(): void {}
  }

  (globalThis as Record<string, unknown>).window = {};
  (globalThis as Record<string, unknown>).Worker = FailingCueWorker;
  globalThis.fetch = (async () => new Response(supBytes.slice(), { status: 200 })) as typeof fetch;

  const failingClient = new BitmapDecodeWorkerClient();
  const failingSource = new PgsTrackSource({
    url: 'http://localhost/corrupt.sup',
    workerClient: failingClient,
  });

  try {
    await failingSource.load({
      signal: new AbortController().signal,
      getInitialTimeSec: () => 2,
      requestRepaint: () => {},
      evictTexture: () => {},
    });

    const first = failingSource.resolveCue(2.5, 1920, 1080);
    assert.equal(first.pending, true);
    await new Promise((r) => setTimeout(r, 10));
    assert.equal(decodeCalls, 1);

    // Repeated 60Hz frames on the corrupt cue must NOT re-post Worker decode requests.
    for (let i = 0; i < 20; i += 1) {
      const next = failingSource.resolveCue(2.5 + i * 0.016, 1920, 1080);
      assert.equal(next.pending, undefined);
      assert.equal(next.items.length, 0);
    }
    await new Promise((r) => setTimeout(r, 10));
    assert.equal(decodeCalls, 1, 'corrupt PGS cue must never trigger repeated Worker decode retries');
  } finally {
    failingSource.dispose();
    failingClient.dispose();
    globalThis.fetch = origFetch;
    if (prevWindow === undefined) {
      delete (globalThis as Record<string, unknown>).window;
    } else {
      (globalThis as Record<string, unknown>).window = prevWindow;
    }
    if (prevWorker === undefined) {
      delete (globalThis as Record<string, unknown>).Worker;
    } else {
      (globalThis as Record<string, unknown>).Worker = prevWorker;
    }
  }
});

test('PgsTrackSource guards ensureWindowsForTime with lastCheckedWinIdx for zero-alloc steady-state frames', async () => {
  const origFetch = globalThis.fetch;
  const pts0 = 1 * PGS_CLOCK_HZ;
  const win0Buf = concatBytes(
    buildSegment(
      PGS_SEG_PCS,
      pts0,
      buildPcsPayload({
        videoWidth: 1920,
        videoHeight: 1080,
        compositionState: 0x80,
        paletteId: 0,
        objects: [{ objectId: 1, windowId: 0, x: 100, y: 900 }],
      }),
    ),
    buildSegment(PGS_SEG_PDS, pts0, buildPdsPayload(0, 0, [[1, 235, 128, 128, 255]])),
    buildSegment(
      PGS_SEG_ODS,
      pts0,
      buildOdsFirstPayload({
        objectId: 1,
        seqFlag: 0xc0,
        totalRleLen: 3,
        width: 1,
        height: 1,
        rleChunk: new Uint8Array([1, 0, 0]),
      }),
    ),
    buildSegment(PGS_SEG_END, pts0, new Uint8Array(0)),
  );

  let nowCalls = 0;
  let fetchCount = 0;
  globalThis.fetch = (async (input: string | URL | Request) => {
    const url = String(input);
    fetchCount += 1;
    if (url.includes('manifest.json')) {
      return new Response(
        JSON.stringify({
          version: 1,
          window_ms: 60_000,
          duration_ms: 180_000,
          total_bytes: win0Buf.byteLength,
          windows: [
            { index: 0, start_ms: 0, end_ms: 60_000, byte_offset: 0, byte_length: win0Buf.byteLength, cue_count: 1 },
            { index: 1, start_ms: 60_000, end_ms: 120_000, byte_offset: 0, byte_length: win0Buf.byteLength, cue_count: 1 },
            { index: 2, start_ms: 120_000, end_ms: 180_000, byte_offset: 0, byte_length: win0Buf.byteLength, cue_count: 1 },
          ],
          window_url_template: '/media/v1/pgs/{window}.sup?ticket=t1',
        }),
        { status: 200, headers: { 'Content-Type': 'application/json' } },
      );
    }
    return new Response(win0Buf.slice(), { status: 200 });
  }) as typeof fetch;

  const client = new BitmapDecodeWorkerClient();
  const source = new PgsTrackSource({
    url: '/media/v1/pgs/full.sup',
    manifestUrl: '/media/v1/pgs/manifest.json',
    workerClient: client,
    now: () => {
      nowCalls += 1;
      return 1000;
    },
  });

  try {
    const ac = new AbortController();
    await source.load({
      signal: ac.signal,
      getInitialTimeSec: () => 2,
      requestRepaint: () => {},
      evictTexture: () => {},
    });
    await new Promise((r) => setTimeout(r, 15));

    const nowCallsAfterLoad = nowCalls;
    const fetchesAfterLoad = fetchCount;

    // 120 steady-state frames inside the first half of window 0 must bypass ensureWindowsForTime completely.
    for (let i = 0; i < 120; i += 1) {
      const res = source.resolveCue(2 + i * 0.016, 1920, 1080);
      assert.equal(res.key, 'w0:0');
    }
    assert.equal(nowCalls, nowCallsAfterLoad, 'steady-state frames must not re-run ensureWindowsForTime');
    assert.equal(fetchCount, fetchesAfterLoad);

    // Reaching 50% of window 0 prefetches window 1 once, then subsequent frames stay zero-alloc.
    source.resolveCue(31, 1920, 1080);
    await new Promise((r) => setTimeout(r, 15));
    assert.equal(fetchCount, fetchesAfterLoad + 1, 'passing 50% of window 0 prefetches window 1');
    const nowAfterMidpoint = nowCalls;
    source.resolveCue(35, 1920, 1080);
    assert.equal(nowCalls, nowAfterMidpoint);

    // Crossing into already-prefetched window 1 invokes ensureWindowsForTime immediately without refetching.
    source.resolveCue(62, 1920, 1080);
    await new Promise((r) => setTimeout(r, 15));
    assert.ok(nowCalls > nowAfterMidpoint, 'window transition must invoke ensureWindowsForTime');
    assert.equal(fetchCount, fetchesAfterLoad + 1, 'window 2 prefetch waits until 50% of window 1');

    // Explicit resetWindowCheck forces a check on the next frame even in the same window.
    const nowBeforeReset = nowCalls;
    source.resetWindowCheck();
    source.resolveCue(63, 1920, 1080);
    assert.ok(nowCalls > nowBeforeReset);
  } finally {
    source.dispose();
    client.dispose();
    globalThis.fetch = origFetch;
  }
});

test('PGS parser and RLE decoder enforce MAX_PGS_DIM / MAX_PGS_PIXELS OOM guard against crafted 65535x65535 ODS headers', () => {
  assert.equal(MAX_PGS_DIM, 4096);
  assert.equal(MAX_PGS_PIXELS, 4096 * 2160);

  const palette = new Uint8ClampedArray(256 * 4);
  palette[4] = 255;
  palette[7] = 255;

  // Direct RLE decode with malicious dimensions returns empty buffer without allocating gigabytes.
  assert.equal(decodePgsRle(new Uint8Array([0x01]), 65535, 65535, palette).byteLength, 0);
  assert.equal(decodePgsRle(new Uint8Array([0x01]), 4097, 10, palette).byteLength, 0);
  assert.equal(decodePgsRle(new Uint8Array([0x01]), 4096, 2161, palette).byteLength, 0);

  // Crafted .sup stream with 65535x65535 ODS header + 4096x4096 pixel-overflow ODS header
  // alongside a valid 2x2 ODS object: parser drops the oversized objects safely and keeps valid ones.
  const sup = concatBytes(
    buildSegment(
      PGS_SEG_PCS,
      90_000,
      buildPcsPayload({
        videoWidth: 1920,
        videoHeight: 1080,
        compositionState: 0x80,
        paletteId: 0,
        objects: [
          { objectId: 1, windowId: 0, x: 0, y: 0 },
          { objectId: 2, windowId: 0, x: 0, y: 0 },
          { objectId: 3, windowId: 0, x: 10, y: 20 },
        ],
      }),
    ),
    buildSegment(PGS_SEG_PDS, 90_000, buildPdsPayload(0, 0, [[1, 235, 128, 128, 255]])),
    buildSegment(
      PGS_SEG_ODS,
      90_000,
      buildOdsFirstPayload({
        objectId: 1,
        seqFlag: 0xc0,
        totalRleLen: 3,
        width: 65535,
        height: 65535,
        rleChunk: new Uint8Array([0x01, 0x00, 0x00]),
      }),
    ),
    buildSegment(
      PGS_SEG_ODS,
      90_000,
      buildOdsFirstPayload({
        objectId: 2,
        seqFlag: 0xc0,
        totalRleLen: 3,
        width: 4096,
        height: 4096,
        rleChunk: new Uint8Array([0x01, 0x00, 0x00]),
      }),
    ),
    buildSegment(
      PGS_SEG_ODS,
      90_000,
      buildOdsFirstPayload({
        objectId: 3,
        seqFlag: 0xc0,
        totalRleLen: 8,
        width: 2,
        height: 2,
        rleChunk: new Uint8Array([0x01, 0x01, 0x00, 0x00, 0x01, 0x01, 0x00, 0x00]),
      }),
    ),
    buildSegment(PGS_SEG_END, 90_000, new Uint8Array(0)),
  );

  const track = parsePgsSup(sup);
  assert.equal(track.cues.length, 1);
  assert.equal(track.cues[0]!.objects.length, 1);
  assert.equal(track.cues[0]!.objects[0]!.objectId, 3);
  const rgba = decodePgsObjectRgba(track.cues[0]!.objects[0]!);
  assert.equal(rgba.byteLength, 2 * 2 * 4);
});

test('PgsCanvasRenderer uses planned initialTimeSec on resume before video.currentTime is applied and debounces rapid cross-window seeks', async () => {
  const pts = 605 * PGS_CLOCK_HZ;
  const supBytes = concatBytes(
    buildSegment(
      PGS_SEG_PCS,
      pts,
      buildPcsPayload({
        videoWidth: 1920,
        videoHeight: 1080,
        compositionState: 0x80,
        paletteId: 0,
        objects: [{ objectId: 1, windowId: 0, x: 100, y: 900 }],
      }),
    ),
    buildSegment(PGS_SEG_PDS, pts, buildPdsPayload(0, 0, [[1, 235, 128, 128, 255]])),
    buildSegment(
      PGS_SEG_ODS,
      pts,
      buildOdsFirstPayload({
        objectId: 1,
        seqFlag: 0xc0,
        totalRleLen: 3,
        width: 1,
        height: 1,
        rleChunk: new Uint8Array([1, 0, 0]),
      }),
    ),
    buildSegment(PGS_SEG_END, pts, new Uint8Array(0)),
  );

  const fetchedWindows: number[] = [];
  const origFetch = globalThis.fetch;
  globalThis.fetch = (async (input: string | URL | Request) => {
    const url = String(input);
    if (url.includes('manifest.json')) {
      return new Response(
        JSON.stringify({
          version: 1,
          window_ms: 60_000,
          duration_ms: 900_000,
          total_bytes: supBytes.byteLength * 15,
          windows: Array.from({ length: 15 }, (_, index) => ({
            index,
            start_ms: index * 60_000,
            end_ms: (index + 1) * 60_000,
            byte_offset: 0,
            byte_length: supBytes.byteLength,
            cue_count: 1,
          })),
          window_url_template: '/media/v1/pgs/{window}.sup?ticket=t',
        }),
        { status: 200, headers: { 'Content-Type': 'application/json' } },
      );
    }
    const m = /\/pgs\/(\d+)\.sup/.exec(url);
    if (m) fetchedWindows.push(Number(m[1]));
    return new Response(supBytes.slice(), { status: 200 });
  }) as typeof fetch;

  try {
    // 1) PgsCanvasRenderer resuming at 605s (Window 10) while video.currentTime is still 0:
    //    MUST fetch ONLY Window 10 — NEVER cold Windows 0 or 1!
    const video = {
      currentTime: 0,
      readyState: 0,
      seeking: false,
      paused: true,
      ended: false,
      clientWidth: 1920,
      clientHeight: 1080,
      videoWidth: 1920,
      videoHeight: 1080,
      getBoundingClientRect: () => ({ left: 0, top: 0, width: 1920, height: 1080 }),
      addEventListener: () => {},
      removeEventListener: () => {},
    } as unknown as HTMLVideoElement;
    const canvas = {
      width: 0,
      height: 0,
      style: { pointerEvents: '' },
      getContext: () => ({
        imageSmoothingEnabled: true,
        imageSmoothingQuality: 'high',
        clearRect: () => {},
        drawImage: () => {},
        save: () => {},
        restore: () => {},
        beginPath: () => {},
        rect: () => {},
        clip: () => {},
      }),
      getBoundingClientRect: () => ({ left: 0, top: 0, width: 1920, height: 1080 }),
    } as unknown as HTMLCanvasElement;

    const renderer = new PgsCanvasRenderer({
      video,
      canvas,
      url: '/media/v1/pgs/full.sup',
      manifestUrl: '/media/v1/pgs/manifest.json',
      initialTimeSec: 605,
    });
    await renderer.load();
    await new Promise((r) => setTimeout(r, 15));
    assert.deepEqual(fetchedWindows, [10], 'resume must load only Window 10, never Windows 0/1');
    renderer.dispose();

    // 2) Rapid seeks across unloaded window boundaries (win 0 -> win 3 -> win 5 -> win 7)
    //    coalesce via trailing debounce and fetch ONLY Window 7!
    fetchedWindows.length = 0;
    const client = new BitmapDecodeWorkerClient();
    const source = new PgsTrackSource({
      url: '/media/v1/pgs/full.sup',
      manifestUrl: '/media/v1/pgs/manifest.json',
      seekDebounceMs: 40,
      workerClient: client,
    });
    try {
      await source.load({
        signal: new AbortController().signal,
        getInitialTimeSec: () => 2,
        requestRepaint: () => {},
        evictTexture: () => {},
      });
      assert.deepEqual(fetchedWindows, [0]);

      source.resolveCue(185, 1920, 1080); // win 3
      await new Promise((r) => setTimeout(r, 10));
      source.resolveCue(305, 1920, 1080); // win 5
      await new Promise((r) => setTimeout(r, 10));
      source.resolveCue(425, 1920, 1080); // win 7
      // Before 40ms trailing debounce fires, zero intermediate windows should be fetched.
      assert.deepEqual(fetchedWindows, [0]);

      await new Promise((r) => setTimeout(r, 65));
      assert.deepEqual(fetchedWindows, [0, 7], 'rapid cross-window seeks must fetch only the final window 7');
    } finally {
      source.dispose();
      client.dispose();
    }
  } finally {
    globalThis.fetch = origFetch;
  }
});

