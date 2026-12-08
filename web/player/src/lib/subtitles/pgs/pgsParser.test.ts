import assert from 'node:assert/strict';
import test from 'node:test';
import {
  clipPgsObject,
  findDisplaySetAt,
  parsePgsSup,
  PgsStreamParser,
} from './pgsParser.ts';
import {
  applyPgsPaletteEntries,
  createEmptyPgsPalette,
  decodePgsRleToIndices,
  decodePgsRleToRgba,
  ycbcrToRgba,
} from './pgsRle.ts';
import {
  PGS_HEADER_SIZE,
  PGS_MAGIC_0,
  PGS_MAGIC_1,
  PGS_MAX_PIXELS,
  PGS_ODS_FIRST_IN_SEQUENCE,
  PGS_ODS_LAST_IN_SEQUENCE,
  PGS_PTS_WRAP_MODULUS,
  PGS_SEGMENT_END,
  PGS_SEGMENT_ODS,
  PGS_SEGMENT_PCS,
  PGS_SEGMENT_PDS,
  PGS_SEGMENT_WDS,
  PGS_STATE_EPOCH_START,
  PGS_STATE_NORMAL,
  PGS_TICKS_PER_SECOND,
} from './pgsTypes.ts';

function concatBytes(...arrays: Uint8Array[]): Uint8Array {
  const total = arrays.reduce((sum, arr) => sum + arr.length, 0);
  const out = new Uint8Array(total);
  let offset = 0;
  for (const arr of arrays) {
    out.set(arr, offset);
    offset += arr.length;
  }
  return out;
}

function makeSegment(
  pts: number,
  dts: number,
  type: number,
  payload: Uint8Array,
): Uint8Array {
  const out = new Uint8Array(PGS_HEADER_SIZE + payload.length);
  const view = new DataView(out.buffer);
  out[0] = PGS_MAGIC_0;
  out[1] = PGS_MAGIC_1;
  view.setUint32(2, pts >>> 0, false);
  view.setUint32(6, dts >>> 0, false);
  out[10] = type;
  view.setUint16(11, payload.length, false);
  out.set(payload, PGS_HEADER_SIZE);
  return out;
}

interface SyntheticPcsObject {
  objectId: number;
  windowId: number;
  x: number;
  y: number;
  forced?: boolean;
  crop?: { x: number; y: number; width: number; height: number };
}

function makePcsPayload(opts: {
  width: number;
  height: number;
  compositionNumber: number;
  state: number;
  paletteUpdate?: boolean;
  paletteId: number;
  objects: SyntheticPcsObject[];
}): Uint8Array {
  const extraSize = opts.objects.reduce(
    (sum, obj) => sum + (obj.crop ? 16 : 8),
    0,
  );
  const out = new Uint8Array(11 + extraSize);
  const view = new DataView(out.buffer);
  view.setUint16(0, opts.width, false);
  view.setUint16(2, opts.height, false);
  out[4] = 0x10; // frame rate byte
  view.setUint16(5, opts.compositionNumber, false);
  out[7] = opts.state;
  out[8] = opts.paletteUpdate ? 0x80 : 0x00;
  out[9] = opts.paletteId;
  out[10] = opts.objects.length;

  let offset = 11;
  for (const obj of opts.objects) {
    view.setUint16(offset, obj.objectId, false);
    out[offset + 2] = obj.windowId;
    const flags = (obj.crop ? 0x80 : 0) | (obj.forced ? 0x40 : 0);
    out[offset + 3] = flags;
    view.setUint16(offset + 4, obj.x, false);
    view.setUint16(offset + 6, obj.y, false);
    offset += 8;
    if (obj.crop) {
      view.setUint16(offset, obj.crop.x, false);
      view.setUint16(offset + 2, obj.crop.y, false);
      view.setUint16(offset + 4, obj.crop.width, false);
      view.setUint16(offset + 6, obj.crop.height, false);
      offset += 8;
    }
  }
  return out;
}

function makeWdsPayload(
  windows: { id: number; x: number; y: number; width: number; height: number }[],
): Uint8Array {
  const out = new Uint8Array(1 + windows.length * 9);
  const view = new DataView(out.buffer);
  out[0] = windows.length;
  let offset = 1;
  for (const w of windows) {
    out[offset] = w.id;
    view.setUint16(offset + 1, w.x, false);
    view.setUint16(offset + 3, w.y, false);
    view.setUint16(offset + 5, w.width, false);
    view.setUint16(offset + 7, w.height, false);
    offset += 9;
  }
  return out;
}

function makePdsPayload(
  paletteId: number,
  version: number,
  entries: [number, number, number, number, number][],
): Uint8Array {
  const out = new Uint8Array(2 + entries.length * 5);
  out[0] = paletteId;
  out[1] = version;
  let offset = 2;
  for (const [id, y, cr, cb, alpha] of entries) {
    out[offset] = id;
    out[offset + 1] = y;
    out[offset + 2] = cr;
    out[offset + 3] = cb;
    out[offset + 4] = alpha;
    offset += 5;
  }
  return out;
}

function makeOdsFirstPayload(
  objectId: number,
  version: number,
  isLast: boolean,
  totalRleLength: number,
  width: number,
  height: number,
  fragment: Uint8Array,
): Uint8Array {
  const out = new Uint8Array(11 + fragment.length);
  const view = new DataView(out.buffer);
  view.setUint16(0, objectId, false);
  out[2] = version;
  out[3] = PGS_ODS_FIRST_IN_SEQUENCE | (isLast ? PGS_ODS_LAST_IN_SEQUENCE : 0);
  const dataLength = totalRleLength + 4;
  out[4] = (dataLength >>> 16) & 0xff;
  out[5] = (dataLength >>> 8) & 0xff;
  out[6] = dataLength & 0xff;
  view.setUint16(7, width, false);
  view.setUint16(9, height, false);
  out.set(fragment, 11);
  return out;
}

function makeOdsContPayload(
  objectId: number,
  version: number,
  isLast: boolean,
  fragment: Uint8Array,
): Uint8Array {
  const out = new Uint8Array(4 + fragment.length);
  const view = new DataView(out.buffer);
  view.setUint16(0, objectId, false);
  out[2] = version;
  out[3] = isLast ? PGS_ODS_LAST_IN_SEQUENCE : 0;
  out.set(fragment, 4);
  return out;
}

test('RLE decoder handles all 4 escape codes, literal pixels, and EOL padding', () => {
  // Width = 300, height = 4:
  // Row 0: literal color 7, short zero run (00 05 -> 5x color 0), short color run (00 84 09 -> 4x color 9),
  //        long zero run (00 41 22 -> 290x color 0), EOL (00 00) -> 1 + 5 + 4 + 290 = 300
  // Row 1: long color run (00 C1 2C 03 -> 300x color 3), EOL (00 00)
  // Row 2: short color run (00 82 05 -> 2x color 5), early EOL (00 00) -> remaining 298 pixels stay 0
  // Row 3: 300x color 2 via long run (00 C1 2C 02) with no trailing EOL
  const rle = new Uint8Array([
    // Row 0
    0x07,
    0x00, 0x05,
    0x00, 0x84, 0x09,
    0x00, 0x41, 0x22,
    0x00, 0x00,
    // Row 1
    0x00, 0xc1, 0x2c, 0x03,
    0x00, 0x00,
    // Row 2
    0x00, 0x82, 0x05,
    0x00, 0x00,
    // Row 3
    0x00, 0xc1, 0x2c, 0x02,
  ]);

  const indices = decodePgsRleToIndices(rle, 300, 4);
  assert.equal(indices.length, 1200);

  // Row 0 checks
  assert.equal(indices[0], 7);
  for (let x = 1; x < 6; x += 1) assert.equal(indices[x], 0);
  for (let x = 6; x < 10; x += 1) assert.equal(indices[x], 9);
  for (let x = 10; x < 300; x += 1) assert.equal(indices[x], 0);

  // Row 1 checks
  for (let x = 0; x < 300; x += 1) assert.equal(indices[300 + x], 3);

  // Row 2 checks (early EOL leaves rest transparent 0)
  assert.equal(indices[600], 5);
  assert.equal(indices[601], 5);
  for (let x = 2; x < 300; x += 1) assert.equal(indices[600 + x], 0);

  // Row 3 checks
  for (let x = 0; x < 300; x += 1) assert.equal(indices[900 + x], 2);
});

test('YCbCr to RGBA uses BT.601 for height <= 576 and BT.709 for height > 576 with entry 0 transparent', () => {
  // Pure white in limited range (Y=235, Cr=128, Cb=128) is identical in BT.601 and BT.709.
  assert.deepEqual(ycbcrToRgba(235, 128, 128, 255, 576), [255, 255, 255, 255]);
  assert.deepEqual(ycbcrToRgba(235, 128, 128, 255, 1080), [255, 255, 255, 255]);
  // Pure black in limited range (Y=16, Cr=128, Cb=128)
  assert.deepEqual(ycbcrToRgba(16, 128, 128, 255, 1080), [0, 0, 0, 255]);
  // Alpha = 0 produces [0, 0, 0, 0]
  assert.deepEqual(ycbcrToRgba(200, 200, 200, 0, 1080), [0, 0, 0, 0]);

  // Saturated chroma distinguishes BT.601 vs BT.709 cleanly:
  // Y=126, Cr=200, Cb=90 -> y=110, cr=72, cb=-38
  const sd = ycbcrToRgba(126, 200, 90, 255, 576);
  const hd = ycbcrToRgba(126, 200, 90, 255, 1080);
  // BT.601: R=(1192*110+1634*72+512)>>10 = 243, G=(1192*110-401*-38-832*72+512)>>10 = 84, B=(1192*110+2066*-38+512)>>10 = 51
  assert.deepEqual(sd, [243, 84, 51, 255]);
  // BT.709: R=(1192*110+1836*72+512)>>10 = 255 (257 clamped), G=(1192*110-218*-38-546*72+512)>>10 = 98, B=(1192*110+2163*-38+512)>>10 = 48
  assert.deepEqual(hd, [255, 98, 48, 255]);
  assert.notDeepEqual(sd, hd);

  // Palette entry 0 defaults to transparent when omitted in PDS.
  const pal = createEmptyPgsPalette();
  applyPgsPaletteEntries(pal, makePdsPayload(0, 0, [[1, 126, 200, 90, 200]]), 1080, 2);
  const rgba = decodePgsRleToRgba(new Uint8Array([0x00, 0x01, 0x01, 0x00, 0x00]), 2, 1, pal);
  assert.deepEqual(Array.from(rgba), [0, 0, 0, 0, 255, 98, 48, 200]);
});

test('multi-fragment ODS accumulation works across arbitrary streaming chunk splits', () => {
  // 4x2 bitmap: row 0 = [1, 1, 2, 2], row 1 = [2, 0, 0, 1]
  const fullRle = new Uint8Array([
    0x00, 0x82, 0x01, 0x00, 0x82, 0x02, 0x00, 0x00,
    0x02, 0x00, 0x02, 0x01, 0x00, 0x00,
  ]);
  const frag1 = fullRle.subarray(0, 5);
  const frag2 = fullRle.subarray(5, 10);
  const frag3 = fullRle.subarray(10);

  const pts = 2 * PGS_TICKS_PER_SECOND;
  const sup = concatBytes(
    makeSegment(pts, pts, PGS_SEGMENT_PCS, makePcsPayload({
      width: 1920,
      height: 1080,
      compositionNumber: 1,
      state: PGS_STATE_EPOCH_START,
      paletteId: 0,
      objects: [{ objectId: 42, windowId: 0, x: 100, y: 900 }],
    })),
    makeSegment(pts, pts, PGS_SEGMENT_WDS, makeWdsPayload([
      { id: 0, x: 100, y: 900, width: 4, height: 2 },
    ])),
    makeSegment(pts, pts, PGS_SEGMENT_PDS, makePdsPayload(0, 0, [
      [1, 235, 128, 128, 255],
      [2, 16, 128, 128, 128],
    ])),
    makeSegment(pts, pts, PGS_SEGMENT_ODS, makeOdsFirstPayload(42, 3, false, fullRle.length, 4, 2, frag1)),
    makeSegment(pts, pts, PGS_SEGMENT_ODS, makeOdsContPayload(42, 3, false, frag2)),
    makeSegment(pts, pts, PGS_SEGMENT_ODS, makeOdsContPayload(42, 3, true, frag3)),
    makeSegment(pts, pts, PGS_SEGMENT_END, new Uint8Array(0)),
  );

  // Feed 7 bytes at a time to split headers and payloads at odd boundaries.
  const parser = new PgsStreamParser();
  const streamed = [];
  for (let offset = 0; offset < sup.length; offset += 7) {
    streamed.push(...parser.push(sup.subarray(offset, offset + 7)));
  }
  const index = parser.finish();

  assert.equal(streamed.length, 1);
  assert.equal(index.displaySets.length, 1);
  const ds = index.displaySets[0];
  assert.equal(ds.startTimeSec, 2);
  assert.equal(ds.endTimeSec, Infinity);
  const obj = ds.objects.get(42);
  assert.ok(obj);
  assert.deepEqual(obj.rle, fullRle);

  const rgba = decodePgsRleToRgba(obj.rle, obj.width, obj.height, ds.palette);
  // Pixel (0,0)=white, (2,0)=semi-black, (1,1)=transparent, (3,1)=white
  assert.deepEqual(Array.from(rgba.subarray(0, 4)), [255, 255, 255, 255]);
  assert.deepEqual(Array.from(rgba.subarray(8, 12)), [0, 0, 0, 128]);
  assert.deepEqual(Array.from(rgba.subarray(20, 24)), [0, 0, 0, 0]);
  assert.deepEqual(Array.from(rgba.subarray(28, 32)), [255, 255, 255, 255]);
});

test('32-bit 90 kHz PTS wraparound unwraps monotonically and closes display sets', () => {
  const rle = new Uint8Array([0x01, 0x00, 0x00]);
  const ptsBeforeWrap = 0xffff_f000; // ~47721.813s
  const ptsAfterWrap = 0x0001_5000; // wrapped +86016 + 4096 = +90112 ticks (~1.00124s later)
  const ptsClear = 0x0002_b000;

  const sup = concatBytes(
    // Display set 1 just before 32-bit wrap
    makeSegment(ptsBeforeWrap, 0, PGS_SEGMENT_PCS, makePcsPayload({
      width: 1920, height: 1080, compositionNumber: 1, state: PGS_STATE_EPOCH_START, paletteId: 0,
      objects: [{ objectId: 1, windowId: 0, x: 10, y: 10 }],
    })),
    makeSegment(ptsBeforeWrap, 0, PGS_SEGMENT_WDS, makeWdsPayload([{ id: 0, x: 0, y: 0, width: 100, height: 100 }])),
    makeSegment(ptsBeforeWrap, 0, PGS_SEGMENT_PDS, makePdsPayload(0, 0, [[1, 235, 128, 128, 255]])),
    makeSegment(ptsBeforeWrap, 0, PGS_SEGMENT_ODS, makeOdsFirstPayload(1, 0, true, rle.length, 1, 1, rle)),
    makeSegment(ptsBeforeWrap, 0, PGS_SEGMENT_END, new Uint8Array(0)),

    // Display set 2 after wrap (reuses epoch object/palette via NORMAL state)
    makeSegment(ptsAfterWrap, 0, PGS_SEGMENT_PCS, makePcsPayload({
      width: 1920, height: 1080, compositionNumber: 2, state: PGS_STATE_NORMAL, paletteId: 0,
      objects: [{ objectId: 1, windowId: 0, x: 20, y: 20 }],
    })),
    makeSegment(ptsAfterWrap, 0, PGS_SEGMENT_END, new Uint8Array(0)),

    // Empty PCS clear screen after wrap
    makeSegment(ptsClear, 0, PGS_SEGMENT_PCS, makePcsPayload({
      width: 1920, height: 1080, compositionNumber: 3, state: PGS_STATE_NORMAL, paletteId: 0,
      objects: [],
    })),
    makeSegment(ptsClear, 0, PGS_SEGMENT_END, new Uint8Array(0)),
  );

  const index = parsePgsSup(sup);
  assert.equal(index.displaySets.length, 2);

  const expected1 = ptsBeforeWrap / PGS_TICKS_PER_SECOND;
  const expected2 = (PGS_PTS_WRAP_MODULUS + ptsAfterWrap) / PGS_TICKS_PER_SECOND;
  const expected3 = (PGS_PTS_WRAP_MODULUS + ptsClear) / PGS_TICKS_PER_SECOND;

  assert.equal(index.displaySets[0].ptsTicks, ptsBeforeWrap);
  assert.equal(index.displaySets[0].startTimeSec, expected1);
  assert.equal(index.displaySets[0].endTimeSec, expected2);

  assert.equal(index.displaySets[1].ptsTicks, PGS_PTS_WRAP_MODULUS + ptsAfterWrap);
  assert.equal(index.displaySets[1].startTimeSec, expected2);
  assert.equal(index.displaySets[1].endTimeSec, expected3);

  assert.equal(findDisplaySetAt(index.displaySets, expected1), index.displaySets[0]);
  assert.equal(findDisplaySetAt(index.displaySets, expected2), index.displaySets[1]);
  assert.equal(findDisplaySetAt(index.displaySets, expected3), null);
});

test('Epoch Start resets state, palette updates are copy-on-write, and WDS/crop clipping is exact', () => {
  const rle = new Uint8Array([
    0x00, 0x84, 0x01, 0x00, 0x00,
    0x00, 0x84, 0x01, 0x00, 0x00,
    0x00, 0x84, 0x01, 0x00, 0x00,
    0x00, 0x84, 0x01, 0x00, 0x00,
  ]); // 4x4

  const t1 = 1 * PGS_TICKS_PER_SECOND;
  const t2 = 3 * PGS_TICKS_PER_SECOND;
  const t3 = 5 * PGS_TICKS_PER_SECOND;
  const t4 = 7 * PGS_TICKS_PER_SECOND;

  const sup = concatBytes(
    // Epoch 1, DS 1: object at (8, 8) with 4x4, WDS window (10, 9, 10, 10) -> clips top-left to dest (10, 9), src (2, 1), size 2x3
    makeSegment(t1, 0, PGS_SEGMENT_PCS, makePcsPayload({
      width: 1280, height: 720, compositionNumber: 1, state: PGS_STATE_EPOCH_START, paletteId: 0,
      objects: [{ objectId: 1, windowId: 0, x: 8, y: 8 }],
    })),
    makeSegment(t1, 0, PGS_SEGMENT_WDS, makeWdsPayload([
      { id: 0, x: 10, y: 9, width: 10, height: 10 },
    ])),
    makeSegment(t1, 0, PGS_SEGMENT_PDS, makePdsPayload(0, 0, [[1, 235, 128, 128, 255]])),
    makeSegment(t1, 0, PGS_SEGMENT_ODS, makeOdsFirstPayload(1, 0, true, rle.length, 4, 4, rle)),
    makeSegment(t1, 0, PGS_SEGMENT_END, new Uint8Array(0)),

    // Epoch 1, DS 2 (NORMAL): palette fade update on palette 0 + crop rect + outside window clip
    makeSegment(t2, 0, PGS_SEGMENT_PCS, makePcsPayload({
      width: 1280, height: 720, compositionNumber: 2, state: PGS_STATE_NORMAL, paletteUpdate: true, paletteId: 0,
      objects: [
        { objectId: 1, windowId: 0, x: 10, y: 10, forced: true, crop: { x: 1, y: 1, width: 2, height: 2 } },
        { objectId: 1, windowId: 0, x: 50, y: 50 }, // completely outside WDS window (10..20, 9..19)
      ],
    })),
    makeSegment(t2, 0, PGS_SEGMENT_PDS, makePdsPayload(0, 1, [[1, 235, 128, 128, 100]])),
    makeSegment(t2, 0, PGS_SEGMENT_END, new Uint8Array(0)),

    // Clear screen at t3
    makeSegment(t3, 0, PGS_SEGMENT_PCS, makePcsPayload({
      width: 1280, height: 720, compositionNumber: 3, state: PGS_STATE_NORMAL, paletteId: 0,
      objects: [],
    })),
    makeSegment(t3, 0, PGS_SEGMENT_END, new Uint8Array(0)),

    // Epoch 2 at t4 (EPOCH_START clears epoch 1 state; referencing old object 1 without redefining must throw)
    makeSegment(t4, 0, PGS_SEGMENT_PCS, makePcsPayload({
      width: 1280, height: 720, compositionNumber: 4, state: PGS_STATE_EPOCH_START, paletteId: 0,
      objects: [{ objectId: 1, windowId: 0, x: 0, y: 0 }],
    })),
    makeSegment(t4, 0, PGS_SEGMENT_PDS, makePdsPayload(0, 0, [[1, 235, 128, 128, 255]])),
    makeSegment(t4, 0, PGS_SEGMENT_END, new Uint8Array(0)),
  );

  // First 3 display sets (up to clear screen) succeed when parsed alone:
  const parser = new PgsStreamParser();
  const validPrefix = sup.subarray(0, sup.length - (
    PGS_HEADER_SIZE + 19 + PGS_HEADER_SIZE + 7 + PGS_HEADER_SIZE
  ));
  parser.push(validPrefix);
  const index = parser.finish();
  assert.equal(index.displaySets.length, 2);

  // DS 1 palette alpha remained 255 (not mutated by DS 2's palette update to 100).
  assert.equal(index.displaySets[0].palette[4 + 3], 255);
  assert.equal(index.displaySets[1].palette[4 + 3], 100);
  // Shared compact RLE object reference between DS 1 and DS 2.
  assert.equal(index.displaySets[0].objects.get(1), index.displaySets[1].objects.get(1));

  // WDS clipping verification on DS 1 and DS 2:
  assert.deepEqual(index.displaySets[0].compositionObjects[0].clippedRect, {
    srcX: 2, srcY: 1, destX: 10, destY: 9, width: 2, height: 3,
  });
  assert.deepEqual(index.displaySets[1].compositionObjects[0].clippedRect, {
    srcX: 1, srcY: 1, destX: 10, destY: 10, width: 2, height: 2,
  });
  assert.equal(index.displaySets[1].compositionObjects[0].forced, true);
  assert.equal(index.displaySets[1].compositionObjects[1].clippedRect, null);

  // Clear screen at t3 closed DS 2.
  assert.equal(index.displaySets[0].endTimeSec, 3);
  assert.equal(index.displaySets[1].endTimeSec, 5);
  assert.equal(findDisplaySetAt(index.displaySets, 0.99), null);
  assert.equal(findDisplaySetAt(index.displaySets, 1.0), index.displaySets[0]);
  assert.equal(findDisplaySetAt(index.displaySets, 3.0), index.displaySets[1]);
  assert.equal(findDisplaySetAt(index.displaySets, 5.0), null);

  // Full buffer including Epoch 2 throws because Epoch Start cleared object 1.
  assert.throws(() => parsePgsSup(sup), /undefined object 1/i);
});

test('findDisplaySetAt binary search handles gaps, boundaries, and invalid times', () => {
  const rle = new Uint8Array([0x01, 0x00, 0x00]);
  const segments: Uint8Array[] = [];
  // Create 50 cues: [2*i + 1, 2*i + 2) for i = 0..49
  for (let i = 0; i < 50; i += 1) {
    const startPts = (2 * i + 1) * PGS_TICKS_PER_SECOND;
    const endPts = (2 * i + 2) * PGS_TICKS_PER_SECOND;
    segments.push(
      makeSegment(startPts, 0, PGS_SEGMENT_PCS, makePcsPayload({
        width: 1920, height: 1080, compositionNumber: i * 2 + 1,
        state: i === 0 ? PGS_STATE_EPOCH_START : PGS_STATE_NORMAL, paletteId: 0,
        objects: [{ objectId: 1, windowId: 0, x: 0, y: 0 }],
      })),
    );
    if (i === 0) {
      segments.push(
        makeSegment(startPts, 0, PGS_SEGMENT_WDS, makeWdsPayload([{ id: 0, x: 0, y: 0, width: 10, height: 10 }])),
        makeSegment(startPts, 0, PGS_SEGMENT_PDS, makePdsPayload(0, 0, [[1, 235, 128, 128, 255]])),
        makeSegment(startPts, 0, PGS_SEGMENT_ODS, makeOdsFirstPayload(1, 0, true, rle.length, 1, 1, rle)),
      );
    }
    segments.push(
      makeSegment(startPts, 0, PGS_SEGMENT_END, new Uint8Array(0)),
      makeSegment(endPts, 0, PGS_SEGMENT_PCS, makePcsPayload({
        width: 1920, height: 1080, compositionNumber: i * 2 + 2, state: PGS_STATE_NORMAL, paletteId: 0,
        objects: [],
      })),
      makeSegment(endPts, 0, PGS_SEGMENT_END, new Uint8Array(0)),
    );
  }

  const { displaySets } = parsePgsSup(concatBytes(...segments));
  assert.equal(displaySets.length, 50);

  assert.equal(findDisplaySetAt([], 1), null);
  assert.equal(findDisplaySetAt(displaySets, -1), null);
  assert.equal(findDisplaySetAt(displaySets, Number.NaN), null);
  assert.equal(findDisplaySetAt(displaySets, Number.POSITIVE_INFINITY), null);
  assert.equal(findDisplaySetAt(displaySets, 0.5), null);

  for (let i = 0; i < 50; i += 1) {
    assert.equal(findDisplaySetAt(displaySets, 2 * i + 1), displaySets[i]);
    assert.equal(findDisplaySetAt(displaySets, 2 * i + 1.5), displaySets[i]);
    assert.equal(findDisplaySetAt(displaySets, 2 * i + 2), null);
  }
});

test('rejects malformed and oversized inputs cleanly', () => {
  // 1. Bad magic header
  assert.throws(() => parsePgsSup(new Uint8Array(13)), /Invalid PGS magic/i);

  // 2. Truncated trailing segment
  const partial = new Uint8Array([PGS_MAGIC_0, PGS_MAGIC_1, 0, 0, 0, 0]);
  assert.throws(() => parsePgsSup(partial), /Truncated PGS segment/i);

  // 3. Missing END segment
  const missingEnd = makeSegment(0, 0, PGS_SEGMENT_PCS, makePcsPayload({
    width: 1920, height: 1080, compositionNumber: 1, state: PGS_STATE_EPOCH_START, paletteId: 0, objects: [],
  }));
  assert.throws(() => parsePgsSup(missingEnd), /missing END segment/i);

  // 4. Oversized object pixels (> 3840 * 2160)
  assert.throws(() => decodePgsRleToIndices(new Uint8Array([0x00, 0x00]), 3841, 2160), /exceeds limit/i);
  assert.throws(() => decodePgsRleToIndices(new Uint8Array([0x00, 0x00]), 0, 100), /Invalid PGS object dimensions/i);
  assert.equal(PGS_MAX_PIXELS, 3840 * 2160);

  // 5. Malformed RLE: run overflow, height overflow, truncated escape, zero-length run
  assert.throws(() => decodePgsRleToIndices(new Uint8Array([0x00, 0x85, 0x01]), 4, 1), /exceeds row width/i);
  assert.throws(() => decodePgsRleToIndices(new Uint8Array([0x01, 0x00, 0x00, 0x01]), 1, 1), /exceeds declared object height/i);
  assert.throws(() => decodePgsRleToIndices(new Uint8Array([0x00]), 2, 1), /Truncated PGS RLE/i);
  assert.throws(() => decodePgsRleToIndices(new Uint8Array([0x00, 0x40]), 2, 1), /Truncated PGS RLE/i);
  assert.throws(() => decodePgsRleToIndices(new Uint8Array([0x00, 0x82]), 2, 1), /Truncated PGS RLE/i);
  assert.throws(() => decodePgsRleToIndices(new Uint8Array([0x00, 0x40, 0x00]), 2, 1), /exceeds row width/i);

  // 6. Backwards non-wrap PTS
  const backwards = concatBytes(
    makeSegment(10 * PGS_TICKS_PER_SECOND, 0, PGS_SEGMENT_PCS, makePcsPayload({
      width: 1920, height: 1080, compositionNumber: 1, state: PGS_STATE_EPOCH_START, paletteId: 0, objects: [],
    })),
    makeSegment(10 * PGS_TICKS_PER_SECOND, 0, PGS_SEGMENT_END, new Uint8Array(0)),
    makeSegment(5 * PGS_TICKS_PER_SECOND, 0, PGS_SEGMENT_PCS, makePcsPayload({
      width: 1920, height: 1080, compositionNumber: 2, state: PGS_STATE_NORMAL, paletteId: 0, objects: [],
    })),
    makeSegment(5 * PGS_TICKS_PER_SECOND, 0, PGS_SEGMENT_END, new Uint8Array(0)),
  );
  assert.throws(() => parsePgsSup(backwards), /moved backwards/i);

  // 7. Payload byte cap enforcement
  const bigRle = new Uint8Array(2048);
  const cappedSup = concatBytes(
    makeSegment(0, 0, PGS_SEGMENT_PCS, makePcsPayload({
      width: 1920, height: 1080, compositionNumber: 1, state: PGS_STATE_EPOCH_START, paletteId: 0,
      objects: [{ objectId: 1, windowId: 0, x: 0, y: 0 }],
    })),
    makeSegment(0, 0, PGS_SEGMENT_PDS, makePdsPayload(0, 0, [[1, 235, 128, 128, 255]])),
    makeSegment(0, 0, PGS_SEGMENT_ODS, makeOdsFirstPayload(1, 0, true, bigRle.length, 64, 32, bigRle)),
    makeSegment(0, 0, PGS_SEGMENT_END, new Uint8Array(0)),
  );
  assert.throws(() => parsePgsSup(cappedSup, { maxPayloadBytes: 1500 }), /exceeds maximum cap/i);

  // 8. Crop rectangle outside object dimensions
  assert.throws(
    () =>
      clipPgsObject(
        { objectId: 1, windowId: 0, x: 0, y: 0, forced: false, crop: { x: 2, y: 0, width: 4, height: 2 } },
        { id: 1, version: 0, width: 4, height: 4, rle: new Uint8Array(0) },
        undefined,
        1920,
        1080,
      ),
    /crop rect exceeds/i,
  );
});
