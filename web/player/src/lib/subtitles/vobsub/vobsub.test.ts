import assert from 'node:assert/strict';
import test from 'node:test';
import {
  decodeVobSubCueRgba,
  findVobSubCueAtTime,
  findVobSubCueIndexAtTime,
  GVOB_HEADER_BYTES,
  GVOB_VERSION,
  parseGvob,
  parseVobSubSpu,
  SPU_CMD_CHG_COLCON,
  SPU_CMD_END,
  SPU_CMD_FSTA_DSP,
  SPU_CMD_SET_COLOR,
  SPU_CMD_SET_CONTR,
  SPU_CMD_SET_DAREA,
  SPU_CMD_SET_DSPXA,
  SPU_CMD_STA_DSP,
  SPU_CMD_STP_DSP,
  VOBSUB_DEFAULT_HEIGHT,
  VOBSUB_DEFAULT_WIDTH,
  VOBSUB_FALLBACK_DURATION_MS,
} from './parser.ts';
import { VobSubCanvasRenderer, VobSubTrackSource } from './renderer.ts';
import {
  createBitmapWorkerMessageHandler,
  decodeVobSubCueFromTrack,
  type BitmapWorkerDecodeRequest,
  type BitmapWorkerDecodeResponse,
} from '../bitmap/worker.ts';
import {
  BitmapDecodeWorkerClient,
  disposeSharedBitmapDecodeWorker,
} from '../bitmap/workerClient.ts';
import { decodeVobSubField, decodeVobSubRle, MAX_VOBSUB_DIM } from './rle.ts';

function encodeNibbles(nibbles: readonly number[]): Uint8Array {
  const byteLen = Math.ceil(nibbles.length / 2);
  const out = new Uint8Array(byteLen);
  for (let i = 0; i < nibbles.length; i += 2) {
    const hi = nibbles[i]! & 0x0f;
    const lo = i + 1 < nibbles.length ? nibbles[i + 1]! & 0x0f : 0;
    out[i >>> 1] = (hi << 4) | lo;
  }
  return out;
}

function encodeDarea(x1: number, x2: number, y1: number, y2: number): number[] {
  return [
    SPU_CMD_SET_DAREA,
    (x1 >>> 4) & 0xff,
    ((x1 & 0x0f) << 4) | ((x2 >>> 8) & 0x0f),
    x2 & 0xff,
    (y1 >>> 4) & 0xff,
    ((y1 & 0x0f) << 4) | ((y2 >>> 8) & 0x0f),
    y2 & 0xff,
  ];
}

function encodeSetColor(e2: number, e1: number, p: number, b: number): number[] {
  return [
    SPU_CMD_SET_COLOR,
    ((e2 & 0x0f) << 4) | (e1 & 0x0f),
    ((p & 0x0f) << 4) | (b & 0x0f),
  ];
}

function encodeSetContr(e2: number, e1: number, p: number, b: number): number[] {
  return [
    SPU_CMD_SET_CONTR,
    ((e2 & 0x0f) << 4) | (e1 & 0x0f),
    ((p & 0x0f) << 4) | (b & 0x0f),
  ];
}

function encodeSetDspxa(evenOffset: number, oddOffset: number): number[] {
  return [
    SPU_CMD_SET_DSPXA,
    (evenOffset >>> 8) & 0xff,
    evenOffset & 0xff,
    (oddOffset >>> 8) & 0xff,
    oddOffset & 0xff,
  ];
}

interface DcsqSpec {
  readonly stm: number;
  readonly commands: readonly number[];
  readonly nextIndex?: number; // index into dcsqs array; defaults to self (terminate)
}

function buildSpuPacket(opts: {
  evenRle: Uint8Array;
  oddRle: Uint8Array;
  dcsqs: readonly DcsqSpec[];
  autoDspxa?: boolean;
}): Uint8Array {
  const evenOffset = 4;
  const oddOffset = evenOffset + opts.evenRle.length;
  const ctrlOffset = oddOffset + opts.oddRle.length;

  // Materialize command bytes for each DCSQ, injecting SET_DSPXA into DCSQ0 if requested.
  const materializedCmds: number[][] = opts.dcsqs.map((d, idx) => {
    const cmds = [...d.commands];
    if (opts.autoDspxa && idx === 0) {
      cmds.unshift(...encodeSetDspxa(evenOffset, oddOffset));
    }
    return cmds;
  });

  // Compute starting offset of each DCSQ block.
  const dcsqOffsets: number[] = [];
  let cursor = ctrlOffset;
  for (const cmds of materializedCmds) {
    dcsqOffsets.push(cursor);
    cursor += 4 + cmds.length;
  }

  const totalSize = cursor;
  const out = new Uint8Array(totalSize);
  const view = new DataView(out.buffer);
  view.setUint16(0, totalSize, false);
  view.setUint16(2, ctrlOffset, false);
  out.set(opts.evenRle, evenOffset);
  out.set(opts.oddRle, oddOffset);

  for (let i = 0; i < opts.dcsqs.length; i += 1) {
    const spec = opts.dcsqs[i]!;
    const cmds = materializedCmds[i]!;
    const off = dcsqOffsets[i]!;
    const nextIdx = spec.nextIndex ?? i;
    const nextOff = dcsqOffsets[nextIdx] ?? off;

    view.setUint16(off, spec.stm, false);
    view.setUint16(off + 2, nextOff, false);
    out.set(cmds, off + 4);
  }

  return out;
}

function buildGvob(opts: {
  version?: number;
  canvasWidth?: number;
  canvasHeight?: number;
  paletteRgb?: Uint8Array;
  cueCountOverride?: number;
  cues: ReadonlyArray<{ ptsMs: number | bigint; durationMs: number; spuData: Uint8Array }>;
}): Uint8Array {
  let totalLen = GVOB_HEADER_BYTES;
  for (const cue of opts.cues) {
    totalLen += 16 + cue.spuData.length;
  }

  const out = new Uint8Array(totalLen);
  const view = new DataView(out.buffer);

  out[0] = 0x47; // 'G'
  out[1] = 0x56; // 'V'
  out[2] = 0x4f; // 'O'
  out[3] = 0x42; // 'B'
  out[4] = opts.version ?? GVOB_VERSION;
  view.setUint16(5, opts.canvasWidth ?? 720, false);
  view.setUint16(7, opts.canvasHeight ?? 480, false);
  if (opts.paletteRgb) {
    out.set(opts.paletteRgb.subarray(0, 48), 9);
  }
  view.setUint32(57, opts.cueCountOverride ?? opts.cues.length, false);

  let offset = GVOB_HEADER_BYTES;
  for (const cue of opts.cues) {
    view.setBigInt64(offset, BigInt(cue.ptsMs), false);
    view.setUint32(offset + 8, cue.durationMs >>> 0, false);
    view.setUint32(offset + 12, cue.spuData.length >>> 0, false);
    out.set(cue.spuData, offset + 16);
    offset += 16 + cue.spuData.length;
  }

  return out;
}

function makeTestPalette(): Uint8Array {
  const pal = new Uint8Array(48);
  // Entry 0: dark gray (10, 20, 30)
  pal.set([10, 20, 30], 0 * 3);
  // Entry 1: red
  pal.set([255, 0, 0], 1 * 3);
  // Entry 2: green
  pal.set([0, 255, 0], 2 * 3);
  // Entry 3: blue
  pal.set([0, 0, 255], 3 * 3);
  // Entry 7: yellow
  pal.set([255, 255, 0], 7 * 3);
  // Entry 15: white
  pal.set([255, 255, 255], 15 * 3);
  return pal;
}

function pixelAt(rgba: Uint8ClampedArray, width: number, x: number, y: number): number[] {
  const off = (y * width + x) * 4;
  return [rgba[off]!, rgba[off + 1]!, rgba[off + 2]!, rgba[off + 3]!];
}

test('decodeVobSubRle decodes all 4 nibble RLE code lengths, EOL fill, byte alignment, and interlaced fields', () => {
  // Width = 100, Height = 4 (even rows: 0, 2; odd rows: 1, 3)
  // Row 0 (even):
  //   - 1-nibble: run=2, color=1 -> (2<<2)|1 = 0x9 (1 nibble)
  //   - 2-nibble: run=10, color=2 -> (10<<2)|2 = 0x2A -> nibbles 0x2, 0xA (2 nibbles)
  //   - 3-nibble: run=20, color=3 -> (20<<2)|3 = 0x053 -> nibbles 0x0, 0x5, 0x3 (3 nibbles)
  //   - 4-nibble: run=65, color=1 -> (65<<2)|1 = 0x0105 -> nibbles 0x0, 0x1, 0x0, 0x5 (4 nibbles)
  //   - 1-nibble: run=3, color=0 -> (3<<2)|0 = 0xC (1 nibble)
  //   Total pixels = 2 + 10 + 20 + 65 + 3 = 100.
  //   Total nibbles = 1 + 2 + 3 + 4 + 1 = 11 (ODD!) -> decoder MUST skip 1 padding nibble (0xF)!
  // Row 2 (even):
  //   - 1-nibble: run=1, color=3 -> 0x7
  //   - 4-nibble EOL fill: run=0, color=2 -> 0x0002 -> nibbles 0x0, 0x0, 0x0, 0x2 (fills remaining 99px with color 2)
  const evenRle = encodeNibbles([
    0x9,
    0x2, 0xa,
    0x0, 0x5, 0x3,
    0x0, 0x1, 0x0, 0x5,
    0xc,
    0xf, // odd-nibble byte-alignment padding (must be discarded!)
    0x7,
    0x0, 0x0, 0x0, 0x2,
  ]);

  // Row 1 (odd): 4-nibble EOL fill with color 3 -> 0x0003 (4 nibbles, already byte aligned)
  // Row 3 (odd): 2-nibble run=5 color=1 (0x15) + 4-nibble EOL fill color=0 (0x0000)
  const oddRle = encodeNibbles([
    0x0, 0x0, 0x0, 0x3,
    0x1, 0x5,
    0x0, 0x0, 0x0, 0x0,
  ]);

  const spuData = new Uint8Array(4 + evenRle.length + oddRle.length);
  spuData.set(evenRle, 4);
  spuData.set(oddRle, 4 + evenRle.length);

  const palette = makeTestPalette();
  // Pixel values 0..3 -> palette indices [0, 1, 7, 15], alphas [0, 255, 170, 85]
  const rgba = decodeVobSubRle({
    spuData,
    evenOffset: 4,
    oddOffset: 4 + evenRle.length,
    width: 100,
    height: 4,
    colorIdx: [0, 1, 7, 15],
    alpha: [0, 255, 170, 85],
    paletteRgb: palette,
  });

  assert.equal(rgba.length, 100 * 4 * 4);

  // Row 0 checks
  assert.deepEqual(pixelAt(rgba, 100, 0, 0), [255, 0, 0, 255]); // color 1 (pal 1 = red)
  assert.deepEqual(pixelAt(rgba, 100, 1, 0), [255, 0, 0, 255]);
  assert.deepEqual(pixelAt(rgba, 100, 2, 0), [255, 255, 0, 170]); // color 2 (pal 7 = yellow)
  assert.deepEqual(pixelAt(rgba, 100, 11, 0), [255, 255, 0, 170]);
  assert.deepEqual(pixelAt(rgba, 100, 12, 0), [255, 255, 255, 85]); // color 3 (pal 15 = white)
  assert.deepEqual(pixelAt(rgba, 100, 31, 0), [255, 255, 255, 85]);
  assert.deepEqual(pixelAt(rgba, 100, 32, 0), [255, 0, 0, 255]); // 65px of color 1
  assert.deepEqual(pixelAt(rgba, 100, 96, 0), [255, 0, 0, 255]);
  assert.deepEqual(pixelAt(rgba, 100, 97, 0), [10, 20, 30, 0]); // color 0 (pal 0, alpha 0)
  assert.deepEqual(pixelAt(rgba, 100, 99, 0), [10, 20, 30, 0]);

  // Row 1 (odd) checks
  assert.deepEqual(pixelAt(rgba, 100, 0, 1), [255, 255, 255, 85]);
  assert.deepEqual(pixelAt(rgba, 100, 99, 1), [255, 255, 255, 85]);

  // Row 2 (even, immediately after odd-nibble byte alignment!)
  assert.deepEqual(pixelAt(rgba, 100, 0, 2), [255, 255, 255, 85]); // 1px of color 3
  assert.deepEqual(pixelAt(rgba, 100, 1, 2), [255, 255, 0, 170]); // EOL fill of color 2
  assert.deepEqual(pixelAt(rgba, 100, 99, 2), [255, 255, 0, 170]);

  // Row 3 (odd)
  assert.deepEqual(pixelAt(rgba, 100, 0, 3), [255, 0, 0, 255]);
  assert.deepEqual(pixelAt(rgba, 100, 4, 3), [255, 0, 0, 255]);
  assert.deepEqual(pixelAt(rgba, 100, 5, 3), [10, 20, 30, 0]);
  assert.deepEqual(pixelAt(rgba, 100, 99, 3), [10, 20, 30, 0]);
});

test('decodeVobSubRle and decodeVobSubField enforce bounds safety on invalid dimensions and truncated streams', () => {
  const palette = makeTestPalette();
  const baseArgs = {
    spuData: new Uint8Array([0x00, 0x00, 0x00, 0x00, 0x55]),
    evenOffset: 4,
    oddOffset: 4,
    colorIdx: [0, 1, 2, 3] as const,
    alpha: [0, 255, 255, 255] as const,
    paletteRgb: palette,
  };

  // Zero, negative, NaN, and > MAX_VOBSUB_DIM dimensions return empty buffer safely
  assert.equal(decodeVobSubRle({ ...baseArgs, width: 0, height: 10 }).length, 0);
  assert.equal(decodeVobSubRle({ ...baseArgs, width: 10, height: -2 }).length, 0);
  assert.equal(decodeVobSubRle({ ...baseArgs, width: Number.NaN, height: 10 }).length, 0);
  assert.equal(decodeVobSubRle({ ...baseArgs, width: MAX_VOBSUB_DIM + 1, height: 2 }).length, 0);
  assert.equal(decodeVobSubRle({ ...baseArgs, width: 2, height: MAX_VOBSUB_DIM + 1 }).length, 0);

  // Truncated 2-, 3-, and 4-nibble sequences must not throw
  for (const truncated of [
    new Uint8Array([]),
    new Uint8Array([0x00]), // 2-nibble 0x00 truncated before 3rd nibble
    new Uint8Array([0x01]), // 2-nibble 0x01 truncated before 3rd nibble
    new Uint8Array([0x00, 0x00]), // 4-nibble EOL ok on row 0, then EOF
  ]) {
    const indices = new Uint8Array(8 * 4);
    decodeVobSubField(truncated, 0, truncated.length, 8, 4, 0, indices);
    assert.equal(indices.length, 32);
  }

  // Run exceeding row width and extra rows beyond height must clamp cleanly
  const overflow = encodeNibbles([
    0x3, 0xd, // run=15, color=1 into width=4 row 0
    0x3, 0xe, // run=15, color=2 into width=4 row 2
    0x3, 0xf, // run=15, color=3 into out-of-bounds row 4
  ]);
  const indices = new Uint8Array(4 * 3);
  decodeVobSubField(overflow, 0, overflow.length, 4, 3, 0, indices);
  assert.deepEqual(Array.from(indices.subarray(0, 4)), [1, 1, 1, 1]);
  assert.deepEqual(Array.from(indices.subarray(4, 8)), [0, 0, 0, 0]);
  assert.deepEqual(Array.from(indices.subarray(8, 12)), [2, 2, 2, 2]);

  // Height === 1 decodes even row only and ignores out-of-bounds oddOffset
  const singleRow = decodeVobSubRle({
    spuData: new Uint8Array([0, 0, 0, 0, 0xd0]), // run=3 color=1 (0xD)
    evenOffset: 4,
    oddOffset: 9999,
    width: 3,
    height: 1,
    colorIdx: [0, 1, 2, 3],
    alpha: [0, 255, 255, 255],
    paletteRgb: palette,
  });
  assert.equal(singleRow.length, 12);
  assert.deepEqual(pixelAt(singleRow, 3, 2, 0), [255, 0, 0, 255]);
});

test('parseVobSubSpu parses all DCSQ commands, DVD nibble order, CHG_COLCON skipping, and timing rules', () => {
  const evenRle = encodeNibbles([0x0, 0x0, 0x0, 0x1]); // EOL color 1
  const oddRle = encodeNibbles([0x0, 0x0, 0x0, 0x2]); // EOL color 2

  // CHG_COLCON payload: length = 6 (2-byte len prefix + 4 dummy bytes)
  const chgColcon = [SPU_CMD_CHG_COLCON, 0x00, 0x06, 0xaa, 0xbb, 0xcc, 0xdd];

  const spu = buildSpuPacket({
    evenRle,
    oddRle,
    autoDspxa: true,
    dcsqs: [
      {
        stm: 10, // Math.round(10 * 1024 / 90) = 114 ms
        nextIndex: 1,
        commands: [
          SPU_CMD_FSTA_DSP,
          ...encodeSetColor(15, 7, 1, 0), // e2=15 (pix 3), e1=7 (pix 2), p=1 (pix 1), b=0 (pix 0)
          ...encodeSetContr(15, 10, 5, 0), // e2=255, e1=170, p=85, b=0
          ...chgColcon,
          ...encodeDarea(120, 519, 360, 419), // width=400, height=60
          SPU_CMD_END,
        ],
      },
      {
        stm: 200, // Math.round(200 * 1024 / 90) = 2276 ms
        nextIndex: 1, // self-loop terminates DCSQT
        commands: [
          SPU_CMD_STP_DSP,
          // Trailing fade-out/blank SET_CONTR must NOT wipe out visible contrast from DCSQ0
          ...encodeSetContr(0, 0, 0, 0),
          SPU_CMD_END,
        ],
      },
    ],
  });

  // Case 1: durationMs === 0 -> uses STP_DSP delay
  const cueAuto = parseVobSubSpu(spu, 10_000, 0);
  assert.ok(cueAuto);
  assert.equal(cueAuto.forced, true);
  assert.equal(cueAuto.startMs, 10_000 + Math.round((10 * 1024) / 90));
  assert.equal(cueAuto.endMs, 10_000 + Math.round((200 * 1024) / 90));
  assert.equal(cueAuto.x, 120);
  assert.equal(cueAuto.y, 360);
  assert.equal(cueAuto.width, 400);
  assert.equal(cueAuto.height, 60);
  assert.deepEqual(cueAuto.colorIdx, [0, 1, 7, 15]);
  assert.deepEqual(cueAuto.alpha, [0, 85, 170, 255]);

  // Case 2: explicit durationMs > 0 overrides STP_DSP
  const cueExplicit = parseVobSubSpu(spu, 10_000, 4500);
  assert.ok(cueExplicit);
  assert.equal(cueExplicit.endMs, 14_500);

  // Case 3: durationMs === 0 without STP_DSP falls back to 3000ms
  const spuNoStop = buildSpuPacket({
    evenRle,
    oddRle,
    autoDspxa: true,
    dcsqs: [
      {
        stm: 0,
        commands: [
          SPU_CMD_STA_DSP,
          ...encodeDarea(10, 19, 20, 21),
          SPU_CMD_END,
        ],
      },
    ],
  });
  const cueFallback = parseVobSubSpu(spuNoStop, 5000, 0);
  assert.ok(cueFallback);
  assert.equal(cueFallback.forced, false);
  assert.equal(cueFallback.startMs, 5000);
  assert.equal(cueFallback.endMs, 5000 + VOBSUB_FALLBACK_DURATION_MS);
});

test('parseVobSubSpu guards against DCSQT cycles, >16 iterations, and malformed commands', () => {
  const rle = encodeNibbles([0x0, 0x0, 0x0, 0x1]);

  // 2-cycle DCSQT (block 0 -> block 1 -> block 0) must terminate cleanly
  const cyclicSpu = buildSpuPacket({
    evenRle: rle,
    oddRle: rle,
    autoDspxa: true,
    dcsqs: [
      {
        stm: 0,
        nextIndex: 1,
        commands: [SPU_CMD_STA_DSP, ...encodeDarea(0, 3, 0, 1), SPU_CMD_END],
      },
      {
        stm: 100,
        nextIndex: 0, // cycle back to 0!
        commands: [SPU_CMD_STP_DSP, SPU_CMD_END],
      },
    ],
  });
  const cyclicCue = parseVobSubSpu(cyclicSpu, 1000, 0);
  assert.ok(cyclicCue);
  assert.equal(cyclicCue.endMs, 1000 + Math.round((100 * 1024) / 90));

  // Chain of 20 DCSQs must stop after 16 iterations
  const longChain: DcsqSpec[] = [];
  for (let i = 0; i < 20; i += 1) {
    longChain.push({
      stm: i * 10,
      nextIndex: i < 19 ? i + 1 : i,
      commands:
        i === 0
          ? [SPU_CMD_STA_DSP, ...encodeDarea(0, 3, 0, 1), SPU_CMD_END]
          : i === 18
            ? [SPU_CMD_STP_DSP, SPU_CMD_END] // beyond 16 iterations -> not reached
            : [SPU_CMD_END],
    });
  }
  const longCue = parseVobSubSpu(
    buildSpuPacket({ evenRle: rle, oddRle: rle, autoDspxa: true, dcsqs: longChain }),
    2000,
    0,
  );
  assert.ok(longCue);
  assert.equal(longCue.endMs, 2000 + VOBSUB_FALLBACK_DURATION_MS);

  // Inverted SET_DAREA (x2 < x1) -> returns null
  const badArea = buildSpuPacket({
    evenRle: rle,
    oddRle: rle,
    autoDspxa: true,
    dcsqs: [{ stm: 0, commands: [...encodeDarea(50, 10, 0, 1), SPU_CMD_END] }],
  });
  assert.equal(parseVobSubSpu(badArea, 0, 1000), null);

  // Corrupt CHG_COLCON length (< 2) breaks command scan safely without infinite loop
  const badColcon = buildSpuPacket({
    evenRle: rle,
    oddRle: rle,
    autoDspxa: true,
    dcsqs: [
      {
        stm: 0,
        commands: [SPU_CMD_CHG_COLCON, 0x00, 0x00, ...encodeDarea(0, 3, 0, 1), SPU_CMD_END],
      },
    ],
  });
  assert.equal(parseVobSubSpu(badColcon, 0, 1000), null);

  // Too short / bad ctrlOffset -> returns null
  assert.equal(parseVobSubSpu(new Uint8Array([0, 2]), 0, 1000), null);
  assert.equal(parseVobSubSpu(new Uint8Array([0, 8, 0, 99, 0, 0, 0, 0]), 0, 1000), null);
});

test('parseGvob parses GVOB v1 header, default dimensions, sorted cues, RGBA decode, and binary search', () => {
  const palette = makeTestPalette();

  const makeCueSpu = (color: number, x: number, y: number): Uint8Array => {
    const row = encodeNibbles([0x0, 0x0, 0x0, color & 3]);
    return buildSpuPacket({
      evenRle: row,
      oddRle: row,
      autoDspxa: true,
      dcsqs: [
        {
          stm: 0,
          commands: [
            SPU_CMD_STA_DSP,
            ...encodeSetColor(15, 7, 1, 0),
            ...encodeSetContr(15, 15, 15, 0),
            ...encodeDarea(x, x + 3, y, y + 1),
            SPU_CMD_END,
          ],
        },
      ],
    });
  };

  // Deliberately supply cues out of timestamp order (cue at 6s before cue at 2s)
  // plus a large int64 ptsMs (> 2^32 ms) to verify BigInt64 decoding.
  const largePtsMs = 5_000_000_000;
  const gvob = buildGvob({
    canvasWidth: 0, // should fallback to 720
    canvasHeight: 0, // should fallback to 480
    paletteRgb: palette,
    cues: [
      { ptsMs: 6000, durationMs: 2500, spuData: makeCueSpu(2, 100, 400) },
      { ptsMs: 2000, durationMs: 2000, spuData: makeCueSpu(1, 50, 380) },
      { ptsMs: largePtsMs, durationMs: 1000, spuData: makeCueSpu(3, 200, 420) },
    ],
  });

  const track = parseGvob(gvob);
  assert.equal(track.canvasWidth, VOBSUB_DEFAULT_WIDTH);
  assert.equal(track.canvasHeight, VOBSUB_DEFAULT_HEIGHT);
  assert.equal(track.cues.length, 3);

  // Sorted order
  assert.equal(track.cues[0]!.startMs, 2000);
  assert.equal(track.cues[0]!.endMs, 4000);
  assert.equal(track.cues[1]!.startMs, 6000);
  assert.equal(track.cues[1]!.endMs, 8500);
  assert.equal(track.cues[2]!.startMs, largePtsMs);
  assert.equal(track.cues[2]!.endMs, largePtsMs + 1000);

  // Decode RGBA of cue 0 (color 1 -> palette 1 = red, alpha 255)
  const rgba0 = decodeVobSubCueRgba(track.cues[0]!, track.paletteRgb);
  assert.equal(rgba0.length, 4 * 2 * 4);
  assert.deepEqual(pixelAt(rgba0, 4, 0, 0), [255, 0, 0, 255]);
  assert.deepEqual(pixelAt(rgba0, 4, 3, 1), [255, 0, 0, 255]);

  // Decode RGBA of cue 1 (color 2 -> palette 7 = yellow, alpha 255)
  const rgba1 = decodeVobSubCueRgba(track.cues[1]!, track.paletteRgb);
  assert.deepEqual(pixelAt(rgba1, 4, 2, 1), [255, 255, 0, 255]);

  // Binary search boundaries (inclusive startSec, exclusive endSec)
  assert.equal(findVobSubCueAtTime(track, 0), null);
  assert.equal(findVobSubCueAtTime(track, 1.999), null);
  assert.equal(findVobSubCueAtTime(track, 2.0), track.cues[0]);
  assert.equal(findVobSubCueAtTime(track, 3.999), track.cues[0]);
  assert.equal(findVobSubCueAtTime(track, 4.0), null);
  assert.equal(findVobSubCueAtTime(track, 5.5), null);
  assert.equal(findVobSubCueAtTime(track, 6.0), track.cues[1]);
  assert.equal(findVobSubCueAtTime(track, 8.499), track.cues[1]);
  assert.equal(findVobSubCueAtTime(track, 8.5), null);
  // Backward seek
  assert.equal(findVobSubCueIndexAtTime(track, 2.5), 0);
  assert.equal(findVobSubCueIndexAtTime(track, Number.NaN), -1);

  // Overlapping cues: long cue [10s..20s] remains active after nested cue [11s..13s] ends
  const overlapTrack = {
    ...track,
    cues: [
      { ...track.cues[0]!, startMs: 10_000, endMs: 20_000, startSec: 10, endSec: 20 },
      { ...track.cues[1]!, startMs: 11_000, endMs: 13_000, startSec: 11, endSec: 13 },
    ],
  };
  assert.equal(findVobSubCueIndexAtTime(overlapTrack, 12), 1);
  assert.equal(findVobSubCueIndexAtTime(overlapTrack, 15), 0);
});

test('parseGvob rejects invalid magic/version and handles empty or truncated buffers safely', () => {
  const empty = parseGvob(new Uint8Array(0));
  assert.equal(empty.canvasWidth, VOBSUB_DEFAULT_WIDTH);
  assert.equal(empty.canvasHeight, VOBSUB_DEFAULT_HEIGHT);
  assert.equal(empty.cues.length, 0);

  assert.throws(
    () => parseGvob(new TextEncoder().encode('<html>404</html>')),
    /Invalid GVOB header magic/,
  );

  const badVersion = buildGvob({ version: 2, cues: [] });
  assert.throws(() => parseGvob(badVersion), /Unsupported GVOB version: 2/);

  // Huge claimed cueCount with truncated tail must exit gracefully without OOM
  const truncated = buildGvob({
    canvasWidth: 720,
    canvasHeight: 576,
    cueCountOverride: 0xffffffff,
    cues: [],
  });
  const track = parseGvob(truncated);
  assert.equal(track.canvasWidth, 720);
  assert.equal(track.canvasHeight, 576);
  assert.equal(track.cues.length, 0);
});

test('VobSubCanvasRenderer renders via requestVideoFrameCallback, honors timeOffsetMs, and disposes cleanly', async () => {
  const palette = makeTestPalette();
  const row = encodeNibbles([0x0, 0x0, 0x0, 0x1]);
  const spu = buildSpuPacket({
    evenRle: row,
    oddRle: row,
    autoDspxa: true,
    dcsqs: [
      {
        stm: 0,
        commands: [
          SPU_CMD_STA_DSP,
          ...encodeSetColor(15, 7, 1, 0),
          ...encodeSetContr(15, 15, 15, 0),
          ...encodeDarea(100, 103, 200, 201), // 4x2 at (100, 200)
          SPU_CMD_END,
        ],
      },
    ],
  });
  const gvobBytes = buildGvob({
    canvasWidth: 720,
    canvasHeight: 480,
    paletteRgb: palette,
    cues: [{ ptsMs: 2000, durationMs: 2000, spuData: spu }],
  });

  // Minimal DOM/Canvas mocks for Node unit test environment
  const drawCalls: Array<{ dx: number; dy: number; dw: number; dh: number }> = [];
  let clearCount = 0;
  let rvfcCallback: ((now: number, meta: { mediaTime?: number }) => void) | null = null;
  let canceledRvfcHandle: number | null = null;
  const listeners = new Map<string, Set<() => void>>();

  const mockCtx = {
    imageSmoothingEnabled: false,
    imageSmoothingQuality: 'low',
    clearRect: () => {
      clearCount += 1;
    },
    putImageData: () => {},
    drawImage: (
      _src: unknown,
      _sx: number,
      _sy: number,
      _sw: number,
      _sh: number,
      dx: number,
      dy: number,
      dw: number,
      dh: number,
    ) => {
      drawCalls.push({ dx, dy, dw, dh });
    },
  };

  const mockCanvas = {
    width: 0,
    height: 0,
    style: { pointerEvents: '' },
    getContext: () => mockCtx,
    getBoundingClientRect: () => ({ left: 0, top: 0, width: 720, height: 480 }),
  };

  let videoRectReads = 0;
  const mockVideo = {
    currentTime: 2.5,
    paused: false,
    ended: false,
    videoWidth: 720,
    videoHeight: 480,
    clientWidth: 720,
    clientHeight: 480,
    getBoundingClientRect: () => {
      videoRectReads += 1;
      return { left: 0, top: 0, width: 720, height: 480 };
    },
    addEventListener: (ev: string, fn: () => void) => {
      if (!listeners.has(ev)) listeners.set(ev, new Set());
      listeners.get(ev)!.add(fn);
    },
    removeEventListener: (ev: string, fn: () => void) => {
      listeners.get(ev)?.delete(fn);
    },
    requestVideoFrameCallback: (cb: (now: number, meta: { mediaTime?: number }) => void) => {
      rvfcCallback = cb;
      return 42;
    },
    cancelVideoFrameCallback: (handle: number) => {
      canceledRvfcHandle = handle;
      rvfcCallback = null;
    },
  };

  const prevFetch = globalThis.fetch;
  const prevDocument = (globalThis as Record<string, unknown>).document;
  const prevImageData = (globalThis as Record<string, unknown>).ImageData;

  (globalThis as Record<string, unknown>).document = {
    createElement: () => ({
      width: 0,
      height: 0,
      getContext: () => mockCtx,
    }),
  };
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
  globalThis.fetch = (async () =>
    ({
      ok: true,
      status: 200,
      arrayBuffer: async () => gvobBytes.buffer.slice(gvobBytes.byteOffset, gvobBytes.byteOffset + gvobBytes.byteLength),
    }) as unknown as Response) as typeof fetch;

  try {
    const renderer = new VobSubCanvasRenderer({
      video: mockVideo as unknown as HTMLVideoElement,
      canvas: mockCanvas as unknown as HTMLCanvasElement,
      url: 'http://localhost/sub.gvob',
    });

    assert.equal(mockCanvas.style.pointerEvents, 'none');

    await renderer.load();
    assert.equal(drawCalls.length, 1);
    assert.deepEqual(drawCalls[0], { dx: 100, dy: 200, dw: 4, dh: 2 });
    assert.ok(rvfcCallback, 'expected requestVideoFrameCallback to be registered while playing');

    // Frame callback advancing within same cue must NOT trigger forced DOM layout reads
    const cb = rvfcCallback as (now: number, meta: { mediaTime?: number }) => void;
    const rectReadsAfterLoad = videoRectReads;
    cb(16, { mediaTime: 2.6 });
    cb(32, { mediaTime: 2.7 });
    assert.equal(videoRectReads, rectReadsAfterLoad);

    // Frame callback advancing past cue end (4.0s) clears canvas without re-reading layout
    const clearsBefore = clearCount;
    cb(48, { mediaTime: 4.5 });
    assert.equal(drawCalls.length, 1);
    assert.equal(clearCount, clearsBefore + 1);
    assert.equal(videoRectReads, rectReadsAfterLoad);

    // Shifting timeOffsetMs by +1000ms delays cue to [3.0s, 5.0s); video.currentTime=2.5 -> inactive, 3.5 -> active
    mockVideo.currentTime = 3.5;
    renderer.setTimeOffsetMs(1000);
    assert.equal(drawCalls.length, 2);

    // Dispose cancels rVFC, detaches listeners, clears canvas, and shrinks backing store to 0x0
    const clearsBeforeDispose = clearCount;
    renderer.dispose();
    assert.equal(canceledRvfcHandle, 42);
    assert.equal(clearCount, clearsBeforeDispose + 1);
    assert.equal(mockCanvas.width, 0);
    assert.equal(mockCanvas.height, 0);
    for (const set of listeners.values()) {
      assert.equal(set.size, 0);
    }
  } finally {
    globalThis.fetch = prevFetch;
    if (prevDocument === undefined) {
      delete (globalThis as Record<string, unknown>).document;
    } else {
      (globalThis as Record<string, unknown>).document = prevDocument;
    }
    if (prevImageData === undefined) {
      delete (globalThis as Record<string, unknown>).ImageData;
    } else {
      (globalThis as Record<string, unknown>).ImageData = prevImageData;
    }
  }
});

test('VobSubCanvasRenderer falls back to requestAnimationFrame and scales letterboxed coordinates', async () => {
  const palette = makeTestPalette();
  const row = encodeNibbles([0x0, 0x0, 0x0, 0x1]);
  const spu = buildSpuPacket({
    evenRle: row,
    oddRle: row,
    autoDspxa: true,
    dcsqs: [
      {
        stm: 0,
        commands: [
          SPU_CMD_STA_DSP,
          ...encodeSetColor(15, 7, 1, 0),
          ...encodeSetContr(15, 15, 15, 0),
          ...encodeDarea(180, 359, 240, 287), // 180x48 at (180, 240) in 720x480 canvas
          SPU_CMD_END,
        ],
      },
    ],
  });
  const gvobBytes = buildGvob({
    canvasWidth: 720,
    canvasHeight: 480,
    paletteRgb: palette,
    cues: [{ ptsMs: 1000, durationMs: 2000, spuData: spu }],
  });

  const drawCalls: Array<{ dx: number; dy: number; dw: number; dh: number }> = [];
  let rafCallback: (() => void) | null = null;
  let canceledRafHandle: number | null = null;

  const mockCtx = {
    imageSmoothingEnabled: false,
    imageSmoothingQuality: 'low',
    clearRect: () => {},
    putImageData: () => {},
    drawImage: (
      _src: unknown,
      _sx: number,
      _sy: number,
      _sw: number,
      _sh: number,
      dx: number,
      dy: number,
      dw: number,
      dh: number,
    ) => {
      drawCalls.push({ dx, dy, dw, dh });
    },
  };

  // 4:3 (720x480 -> 3:2) video inside a 1200x600 wide box -> pillarboxed 900x600 at x=150, y=0
  const mockCanvas = {
    width: 0,
    height: 0,
    style: { pointerEvents: '' },
    getContext: () => mockCtx,
    getBoundingClientRect: () => ({ left: 0, top: 0, width: 1200, height: 600 }),
  };

  const mockVideo = {
    currentTime: 1.5,
    paused: false,
    ended: false,
    videoWidth: 720,
    videoHeight: 480,
    clientWidth: 1200,
    clientHeight: 600,
    getBoundingClientRect: () => ({ left: 0, top: 0, width: 1200, height: 600 }),
    addEventListener: () => {},
    removeEventListener: () => {},
  };

  const prevFetch = globalThis.fetch;
  const prevDocument = (globalThis as Record<string, unknown>).document;
  const prevImageData = (globalThis as Record<string, unknown>).ImageData;
  const prevRaf = (globalThis as Record<string, unknown>).requestAnimationFrame;
  const prevCancelRaf = (globalThis as Record<string, unknown>).cancelAnimationFrame;

  (globalThis as Record<string, unknown>).document = {
    createElement: () => ({ width: 0, height: 0, getContext: () => mockCtx }),
  };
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
  (globalThis as Record<string, unknown>).requestAnimationFrame = (cb: () => void) => {
    rafCallback = cb;
    return 77;
  };
  (globalThis as Record<string, unknown>).cancelAnimationFrame = (handle: number) => {
    canceledRafHandle = handle;
    rafCallback = null;
  };
  globalThis.fetch = (async () =>
    ({
      ok: true,
      status: 200,
      arrayBuffer: async () =>
        gvobBytes.buffer.slice(gvobBytes.byteOffset, gvobBytes.byteOffset + gvobBytes.byteLength),
    }) as unknown as Response) as typeof fetch;

  try {
    const renderer = new VobSubCanvasRenderer({
      video: mockVideo as unknown as HTMLVideoElement,
      canvas: mockCanvas as unknown as HTMLCanvasElement,
      url: 'http://localhost/sub.gvob',
    });

    await renderer.load();
    assert.ok(rafCallback, 'expected requestAnimationFrame fallback when rVFC is unavailable');
    assert.equal(drawCalls.length, 1);
    // Content rect: x=150, y=0, width=900, height=600 -> scaleX=1.25, scaleY=1.25
    // Cue (180, 240, 180x48) -> dx = 150 + 180*1.25 = 375, dy = 240*1.25 = 300, dw = 225, dh = 60
    assert.deepEqual(drawCalls[0], { dx: 375, dy: 300, dw: 225, dh: 60 });

    renderer.dispose();
    assert.equal(canceledRafHandle, 77);
  } finally {
    globalThis.fetch = prevFetch;
    if (prevDocument === undefined) {
      delete (globalThis as Record<string, unknown>).document;
    } else {
      (globalThis as Record<string, unknown>).document = prevDocument;
    }
    if (prevImageData === undefined) {
      delete (globalThis as Record<string, unknown>).ImageData;
    } else {
      (globalThis as Record<string, unknown>).ImageData = prevImageData;
    }
    if (prevRaf === undefined) {
      delete (globalThis as Record<string, unknown>).requestAnimationFrame;
    } else {
      (globalThis as Record<string, unknown>).requestAnimationFrame = prevRaf;
    }
    if (prevCancelRaf === undefined) {
      delete (globalThis as Record<string, unknown>).cancelAnimationFrame;
    } else {
      (globalThis as Record<string, unknown>).cancelAnimationFrame = prevCancelRaf;
    }
  }
});

test('unified bitmap worker parses GVOB descriptors lazily with inline fallback and supports setBrightness', async () => {
  const palette = makeTestPalette();
  const row = encodeNibbles([0x0, 0x0, 0x0, 0x1]);
  const spu = buildSpuPacket({
    evenRle: row,
    oddRle: row,
    autoDspxa: true,
    dcsqs: [
      {
        stm: 0,
        commands: [
          SPU_CMD_STA_DSP,
          ...encodeSetColor(15, 7, 1, 0),
          ...encodeSetContr(15, 15, 15, 0),
          ...encodeDarea(10, 17, 20, 23), // 8x4
          SPU_CMD_END,
        ],
      },
    ],
  });
  const gvobBytes = buildGvob({
    canvasWidth: 720,
    canvasHeight: 480,
    paletteRgb: palette,
    cues: [{ ptsMs: 500, durationMs: 1500, spuData: spu }],
  });
  const ab = gvobBytes.buffer.slice(
    gvobBytes.byteOffset,
    gvobBytes.byteOffset + gvobBytes.byteLength,
  ) as ArrayBuffer;

  const parsed = parseGvob(ab);
  const directCue = await decodeVobSubCueFromTrack(parsed, 0);
  assert.equal(directCue.width, 8);
  assert.equal(directCue.height, 4);
  assert.equal(directCue.rgba?.length, 8 * 4 * 4);

  const client = new BitmapDecodeWorkerClient();
  try {
    const viaClient = await client.loadVobSub(ab);
    assert.equal(viaClient.canvasWidth, 720);
    assert.equal(viaClient.canvasHeight, 480);
    assert.equal(viaClient.cues.length, 1);
    assert.equal(viaClient.cues[0]!.width, 8);
    assert.equal(viaClient.cues[0]!.height, 4);

    const decodedCue = await client.decodeVobSubCue(viaClient.trackId, 0);
    assert.deepEqual(decodedCue.rgba, directCue.rgba);

    const syncCue = client.decodeVobSubCueSync(viaClient.trackId, 0);
    assert.ok(syncCue);
    assert.deepEqual(syncCue.rgba, directCue.rgba);

    client.releaseVobSub(viaClient.trackId);
    assert.equal(client.decodeVobSubCueSync(viaClient.trackId, 0), null);
  } finally {
    client.dispose();
  }

  const mockCanvas = { style: { pointerEvents: '', filter: '' } };
  const renderer = new VobSubCanvasRenderer({
    video: {} as unknown as HTMLVideoElement,
    canvas: mockCanvas as unknown as HTMLCanvasElement,
    url: 'http://localhost/sub.gvob',
    brightness: 0.75,
  });
  assert.equal(mockCanvas.style.filter, 'brightness(0.75)');
  renderer.setBrightness(1);
  assert.equal(mockCanvas.style.filter, '');
  renderer.dispose();
});

test('VobSubTrackSource loads descriptors lazily without upfront ImageBitmap decode and closes LRU-evicted bitmaps', async () => {
  const palette = makeTestPalette();
  const makeSpu = (color: number, x: number): Uint8Array => {
    const row = encodeNibbles([0x0, 0x0, 0x0, color & 3]);
    return buildSpuPacket({
      evenRle: row,
      oddRle: row,
      autoDspxa: true,
      dcsqs: [
        {
          stm: 0,
          commands: [
            SPU_CMD_STA_DSP,
            ...encodeSetColor(15, 7, 1, 0),
            ...encodeSetContr(15, 15, 15, 0),
            ...encodeDarea(x, x + 7, 20, 23), // 8x4
            SPU_CMD_END,
          ],
        },
      ],
    });
  };

  // Build a 12-cue GVOB track (cues at [1s,2s), [3s,4s), ..., [23s,24s))
  const totalCues = 12;
  const gvobBytes = buildGvob({
    canvasWidth: 720,
    canvasHeight: 480,
    paletteRgb: palette,
    cues: Array.from({ length: totalCues }, (_, i) => ({
      ptsMs: (i * 2 + 1) * 1000,
      durationMs: 1000,
      spuData: makeSpu((i % 3) + 1, 10 + i * 2),
    })),
  });

  // Track every createImageBitmap invocation and close() call.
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

  // Wire a mock Worker straight to the real worker message handler.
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
        gvobBytes.buffer.slice(gvobBytes.byteOffset, gvobBytes.byteOffset + gvobBytes.byteLength),
    }) as unknown as Response) as typeof fetch;

  const flushWorker = async (): Promise<void> => {
    await new Promise((r) => setTimeout(r, 0));
    await new Promise((r) => setTimeout(r, 0));
  };

  try {
    const ac = new AbortController();
    let repaintCount = 0;
    const evictedKeys: Array<object | string> = [];

    const source = new VobSubTrackSource('http://localhost/movie.gvob', { maxCachedCues: 3 });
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

    // 1. load() MUST NOT eagerly decode any cue or call createImageBitmap!
    assert.equal(source.isReady(), true);
    assert.equal(createdBitmaps.length, 0, 'load() must not eagerly decode VobSub ImageBitmaps');
    assert.equal(source.cachedCueCount, 0);
    assert.equal(postedRequests.length, 1);
    assert.equal('type' in postedRequests[0]! && postedRequests[0]!.type, 'vobsub-load');

    // 2. Request cue 0 -> pending on first call, decoded lazily off-thread + prefetches cue 1!
    const pending0 = source.resolveCue(1.5, 720, 480);
    assert.equal(pending0.key, 'vobsub:pending:0');
    assert.equal(pending0.pending, true);
    assert.equal(pending0.items.length, 0);
    // Duplicate resolveCue while cue 0 is in flight must not send a second RPC.
    source.resolveCue(1.6, 720, 480);
    await flushWorker();

    // Cue 0 (foreground -> 1 repaint) + cue 1 (background prefetch -> 0 extra repaints).
    assert.equal(createdBitmaps.length, 2);
    assert.equal(repaintCount, 1);
    assert.equal(source.cachedCueCount, 2);
    // Verify the decoded ImageBitmaps were transferred out of the Worker.
    assert.equal(transferredPerResponse[transferredPerResponse.length - 1]?.[0], createdBitmaps[1]);

    const hit0 = source.resolveCue(1.5, 720, 480);
    assert.equal(hit0.key, 'vobsub:0');
    assert.equal(hit0.items.length, 1);
    const tex0 = hit0.items[0]!.decodeSource?.();
    assert.equal(tex0?.kind, 'imageBitmap');
    assert.equal(tex0?.kind === 'imageBitmap' && tex0.bitmap, createdBitmaps[0]);

    // 3. Sequential advance to cue 1 hits prefetched cache immediately (zero blank-frame flicker!)
    // and triggers background prefetch of cue 2 -> cache reaches maxCachedCues (3); nothing evicted yet.
    const hit1 = source.resolveCue(3.5, 720, 480);
    assert.equal(hit1.key, 'vobsub:1');
    assert.equal(hit1.items.length, 1);
    await flushWorker();
    assert.equal(createdBitmaps.length, 3);
    assert.equal(source.cachedCueCount, 3);
    assert.equal(createdBitmaps[0]!.closed, false);
    assert.equal(createdBitmaps[1]!.closed, false);
    assert.equal(createdBitmaps[2]!.closed, false);

    // 4. Touch cue 0 so cue 1 becomes the LRU victim, then advance to cue 2 (cache hit) ->
    // cue 2 prefetches cue 3 -> cue 1 MUST be evicted & closed!
    const refreshed0 = source.resolveCue(1.5, 720, 480);
    assert.equal(refreshed0.key, 'vobsub:0');
    const hit2 = source.resolveCue(5.5, 720, 480); // cue 2 (already prefetched!) -> prefetches cue 3
    assert.equal(hit2.key, 'vobsub:2');
    await flushWorker();

    assert.equal(createdBitmaps.length, 4);
    assert.equal(source.cachedCueCount, 3);
    assert.equal(createdBitmaps[0]!.closed, false, 'recently touched cue 0 must remain cached');
    assert.equal(createdBitmaps[1]!.closed, true, 'LRU cue 1 bitmap must be closed on eviction');
    assert.equal(createdBitmaps[2]!.closed, false, 'cue 2 must remain cached');
    assert.equal(createdBitmaps[3]!.closed, false, 'prefetched cue 3 must remain cached');
    assert.equal(evictedKeys.length, 1);

    // 5. Sequential advance to cue 3 (prefetches cue 4) and cue 4 (prefetches cue 5) ->
    // evicts cues 0 and 2, leaving only cues 3, 4, 5 resident.
    assert.equal(source.resolveCue(7.5, 720, 480).key, 'vobsub:3');
    await flushWorker();
    assert.equal(source.resolveCue(9.5, 720, 480).key, 'vobsub:4');
    await flushWorker();

    assert.equal(createdBitmaps.length, 6);
    assert.equal(source.cachedCueCount, 3);
    assert.equal(createdBitmaps[0]!.closed, true, 'cue 0 must be closed on LRU eviction');
    assert.equal(createdBitmaps[2]!.closed, true, 'cue 2 must be closed on LRU eviction');
    assert.equal(createdBitmaps[3]!.closed, false);
    assert.equal(createdBitmaps[4]!.closed, false);
    assert.equal(createdBitmaps[5]!.closed, false);

    // 6. dispose() closes all remaining cached bitmaps, sends vobsub-release, and keeps pooled worker warm.
    source.dispose();
    assert.equal(source.cachedCueCount, 0);
    for (const bmp of createdBitmaps) {
      assert.equal(bmp.closed, true, `bitmap ${bmp.id} must be closed after dispose()`);
    }
    assert.ok(
      postedRequests.some((r) => 'type' in r && r.type === 'vobsub-release'),
      'dispose() must send vobsub-release to free worker track descriptors',
    );
    assert.equal(workerTerminated, false, 'pooled bitmap worker stays warm across track switches');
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

test('VobSubTrackSource marks failed cue decodes so corrupt cues do not trigger 60Hz Worker retry loops', async () => {
  const palette = makeTestPalette();
  const row = encodeNibbles([0, 0, 0, 1]);
  const spu = buildSpuPacket({
    evenRle: row,
    oddRle: row,
    autoDspxa: true,
    dcsqs: [
      {
        stm: 0,
        commands: [
          SPU_CMD_STA_DSP,
          ...encodeSetColor(3, 2, 1, 0),
          ...encodeSetContr(15, 15, 15, 0),
          ...encodeDarea(10, 13, 20, 21),
          SPU_CMD_END,
        ],
      },
    ],
  });
  const gvobBytes = buildGvob({
    canvasWidth: 720,
    canvasHeight: 480,
    paletteRgb: palette,
    cues: [{ ptsMs: 1000, durationMs: 4000, spuData: spu }],
  });

  const prevFetch = globalThis.fetch;
  const prevWindow = (globalThis as Record<string, unknown>).window;
  const prevWorker = (globalThis as Record<string, unknown>).Worker;
  let decodeCalls = 0;

  class FailingVobSubWorker {
    onmessage: ((ev: MessageEvent<BitmapWorkerDecodeResponse>) => void) | null = null;
    onerror: ((ev: ErrorEvent) => void) | null = null;
    private readonly handler = createBitmapWorkerMessageHandler((resp) => {
      queueMicrotask(() =>
        this.onmessage?.({ data: resp } as MessageEvent<BitmapWorkerDecodeResponse>),
      );
    });
    postMessage(req: BitmapWorkerDecodeRequest): void {
      if (req.type === 'vobsub-decode-cue') {
        decodeCalls += 1;
        queueMicrotask(() =>
          this.onmessage?.({
            data: { id: req.id, type: 'vobsub-decode-cue', error: 'corrupt VobSub SPU' },
          } as MessageEvent<BitmapWorkerDecodeResponse>),
        );
        return;
      }
      this.handler({ data: req } as MessageEvent<BitmapWorkerDecodeRequest>);
    }
    terminate(): void {}
  }

  (globalThis as Record<string, unknown>).window = {};
  (globalThis as Record<string, unknown>).Worker = FailingVobSubWorker;
  globalThis.fetch = (async () =>
    ({
      ok: true,
      status: 200,
      arrayBuffer: async () =>
        gvobBytes.buffer.slice(gvobBytes.byteOffset, gvobBytes.byteOffset + gvobBytes.byteLength),
    }) as unknown as Response) as typeof fetch;

  const client = new BitmapDecodeWorkerClient();
  const source = new VobSubTrackSource('http://localhost/corrupt.gvob', { workerClient: client });
  try {
    await source.load({
      signal: new AbortController().signal,
      getInitialTimeSec: () => 1.5,
      requestRepaint: () => {},
      evictTexture: () => {},
    });

    const first = source.resolveCue(1.5, 720, 480);
    assert.equal(first.pending, true);
    await new Promise((r) => setTimeout(r, 10));
    assert.equal(decodeCalls, 1);

    for (let i = 0; i < 20; i += 1) {
      const next = source.resolveCue(1.5 + i * 0.016, 720, 480);
      assert.equal(next.pending, undefined);
      assert.equal(next.items.length, 0);
    }
    await new Promise((r) => setTimeout(r, 10));
    assert.equal(decodeCalls, 1, 'corrupt VobSub cue must never trigger repeated Worker retries');
  } finally {
    source.dispose();
    client.dispose();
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
  }
});

