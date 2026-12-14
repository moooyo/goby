import { readFileSync } from 'node:fs';
import { dirname, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import { expect, test } from '@playwright/test';

const __filename = fileURLToPath(import.meta.url);
const __dirname = dirname(__filename);

const PLAYER_URL = (process.env.GOBY_PLAYER_URL || 'http://127.0.0.1:18181').replace(/\/+$/, '');
const REAL_MP4_PATH = process.env.GOBY_E2E_MP4_PATH || '';
const REAL_WOFF2_PATH = resolve(__dirname, '../node_modules/jassub/dist/default.woff2');

/** Builds a valid Blu-ray PGS .sup Epoch Start display set with one solid rectangle. */
function buildPgsRectSup(opts: {
  ptsSec: number;
  x: number;
  y: number;
  width: number;
  height: number;
  yVal: number;
  crVal: number;
  cbVal: number;
}): Buffer {
  const pts90k = Math.round(opts.ptsSec * 90_000) >>> 0;

  const mkSeg = (segType: number, payload: Buffer): Buffer => {
    const hdr = Buffer.alloc(13);
    hdr[0] = 0x50; // 'P'
    hdr[1] = 0x47; // 'G'
    hdr.writeUInt32BE(pts90k, 2);
    hdr.writeUInt32BE(0, 6);
    hdr[10] = segType;
    hdr.writeUInt16BE(payload.length, 11);
    return Buffer.concat([hdr, payload]);
  };

  // PCS (0x16): 1920x1080, Epoch Start (0x80), 1 composition object
  const pcs = Buffer.alloc(11 + 8);
  pcs.writeUInt16BE(1920, 0);
  pcs.writeUInt16BE(1080, 2);
  pcs[4] = 0x10;
  pcs.writeUInt16BE(1, 5);
  pcs[7] = 0x80; // Epoch Start
  pcs[8] = 0x00;
  pcs[9] = 0x00; // paletteId = 0
  pcs[10] = 1; // 1 object
  pcs.writeUInt16BE(1, 11); // objectId = 1
  pcs[13] = 0; // windowId = 0
  pcs[14] = 0; // cropped = false
  pcs.writeUInt16BE(opts.x, 15);
  pcs.writeUInt16BE(opts.y, 17);

  // WDS (0x17)
  const wds = Buffer.alloc(10);
  wds[0] = 1;
  wds[1] = 0;
  wds.writeUInt16BE(opts.x, 2);
  wds.writeUInt16BE(opts.y, 4);
  wds.writeUInt16BE(opts.width, 6);
  wds.writeUInt16BE(opts.height, 8);

  // PDS (0x14): palette 0, entry 1 = opaque color
  const pds = Buffer.from([0, 0, 1, opts.yVal, opts.crVal, opts.cbVal, 255]);

  // RLE: each row = run of `width` pixels of color 1 (0x00, 0x80|len_hi? use 0x00 0x80|hi lo color) + EOL (0x00, 0x00)
  const rowBytes: number[] = [];
  if (opts.width <= 63) {
    rowBytes.push(0x00, 0x80 | opts.width, 1, 0x00, 0x00);
  } else {
    rowBytes.push(0x00, 0xc0 | ((opts.width >> 8) & 0x3f), opts.width & 0xff, 1, 0x00, 0x00);
  }
  const rle = Buffer.alloc(rowBytes.length * opts.height);
  for (let r = 0; r < opts.height; r++) {
    Buffer.from(rowBytes).copy(rle, r * rowBytes.length);
  }

  // ODS (0x15): first+last fragment (0xC0)
  const ods = Buffer.alloc(11 + rle.length);
  ods.writeUInt16BE(1, 0); // objectId = 1
  ods[2] = 0; // version
  ods[3] = 0xc0; // first + last
  const dataLen = rle.length + 4;
  ods[4] = (dataLen >> 16) & 0xff;
  ods[5] = (dataLen >> 8) & 0xff;
  ods[6] = dataLen & 0xff;
  ods.writeUInt16BE(opts.width, 7);
  ods.writeUInt16BE(opts.height, 9);
  rle.copy(ods, 11);

  return Buffer.concat([
    mkSeg(0x16, pcs),
    mkSeg(0x17, wds),
    mkSeg(0x14, pds),
    mkSeg(0x15, ods),
    mkSeg(0x80, Buffer.alloc(0)),
  ]);
}

/** Builds a valid GVOB v1 container with one DVD SPU rectangle cue (color 1 = cyan). */
function buildGvobCyanRect(ptsMs: number, durationMs: number): Buffer {
  const x1 = 100;
  const x2 = 259; // width = 160
  const y1 = 360;
  const y2 = 407; // height = 48 (24 even + 24 odd rows)

  // Each interlaced field row: 0x0001 (fill to EOL with pixel value 1) -> 2 bytes/row.
  const evenField = Buffer.alloc(24 * 2);
  const oddField = Buffer.alloc(24 * 2);
  for (let i = 0; i < 24; i++) {
    evenField.writeUInt16BE(0x0001, i * 2);
    oddField.writeUInt16BE(0x0001, i * 2);
  }

  const evenOffset = 4;
  const oddOffset = evenOffset + evenField.length;
  const ctrlOffset = oddOffset + oddField.length;

  // DCSQ: stm=0, next=ctrlOffset, SET_COLOR, SET_CONTR, SET_DAREA, SET_DSPXA, STA_DSP, CMD_END
  const dcsq = Buffer.alloc(4 + 3 + 3 + 7 + 5 + 1 + 1);
  let p = 0;
  dcsq.writeUInt16BE(0, p);
  p += 2;
  dcsq.writeUInt16BE(ctrlOffset, p);
  p += 2;
  // SET_COLOR (0x03): e2=2, e1=2, pattern(pix 1)=1, bg(pix 0)=0
  dcsq[p++] = 0x03;
  dcsq[p++] = 0x22;
  dcsq[p++] = 0x10;
  // SET_CONTR (0x04): e2=15, e1=15, pattern(pix 1)=15, bg(pix 0)=0
  dcsq[p++] = 0x04;
  dcsq[p++] = 0xff;
  dcsq[p++] = 0xf0;
  // SET_DAREA (0x05): 12-bit packed x1, x2, y1, y2
  dcsq[p++] = 0x05;
  dcsq[p++] = (x1 >> 4) & 0xff;
  dcsq[p++] = ((x1 & 0x0f) << 4) | ((x2 >> 8) & 0x0f);
  dcsq[p++] = x2 & 0xff;
  dcsq[p++] = (y1 >> 4) & 0xff;
  dcsq[p++] = ((y1 & 0x0f) << 4) | ((y2 >> 8) & 0x0f);
  dcsq[p++] = y2 & 0xff;
  // SET_DSPXA (0x06)
  dcsq[p++] = 0x06;
  dcsq.writeUInt16BE(evenOffset, p);
  p += 2;
  dcsq.writeUInt16BE(oddOffset, p);
  p += 2;
  // STA_DSP (0x01) + CMD_END (0xFF)
  dcsq[p++] = 0x01;
  dcsq[p++] = 0xff;

  const spuLen = 4 + evenField.length + oddField.length + dcsq.length;
  const spu = Buffer.alloc(spuLen);
  spu.writeUInt16BE(spuLen, 0);
  spu.writeUInt16BE(ctrlOffset, 2);
  evenField.copy(spu, evenOffset);
  oddField.copy(spu, oddOffset);
  dcsq.copy(spu, ctrlOffset);

  // GVOB v1 header (61 bytes)
  const hdr = Buffer.alloc(61);
  hdr.write('GVOB', 0, 'ascii');
  hdr[4] = 1;
  hdr.writeUInt16BE(720, 5);
  hdr.writeUInt16BE(480, 7);
  // Palette entry 1 = bright cyan (#00FFFF)
  hdr[9 + 1 * 3 + 0] = 0x00;
  hdr[9 + 1 * 3 + 1] = 0xff;
  hdr[9 + 1 * 3 + 2] = 0xff;
  hdr.writeUInt32BE(1, 57); // cue_count = 1

  const pktHdr = Buffer.alloc(16);
  pktHdr.writeBigInt64BE(BigInt(ptsMs), 0);
  pktHdr.writeUInt32BE(durationMs, 8);
  pktHdr.writeUInt32BE(spu.length, 12);

  return Buffer.concat([hdr, pktHdr, spu]);
}

const SAMPLE_ASS = `[Script Info]
Title: Subset E2E
ScriptType: v4.00+
PlayResX: 1280
PlayResY: 720

[V4+ Styles]
Format: Name, Fontname, Fontsize, PrimaryColour, SecondaryColour, OutlineColour, BackColour, Bold, Italic, Underline, StrikeOut, ScaleX, ScaleY, Spacing, Angle, BorderStyle, Outline, Shadow, Alignment, MarginL, MarginR, MarginV, Encoding
Style: Default,Liberation Sans,64,&H00FFFFFF,&H000000FF,&H00000000,&H80000000,-1,0,0,0,100,100,0,0,1,3,0,2,20,20,30,1

[Events]
Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text
Dialogue: 0,0:00:00.00,0:02:00.00,Default,,0,0,0,,GOBY ASS SUBSET FONT E2E
`;

test.describe('Client-side Subtitles Browser E2E (ASS WOFF2 Subset + Chunked PGS Worker + VobSub GVOB)', () => {
  test('renders ASS subset WOFF2, chunked PGS Worker windows (with seek), and VobSub GVOB on Canvas with zero renegotiation', async ({
    page,
  }) => {
    test.skip(!REAL_MP4_PATH, 'GOBY_E2E_MP4_PATH must point to a real MP4 fixture');

    const mp4Bytes = readFileSync(REAL_MP4_PATH);
    const woff2Bytes = readFileSync(REAL_WOFF2_PATH);
    const pgsWin0 = buildPgsRectSup({
      ptsSec: 0.2,
      x: 300,
      y: 780,
      width: 240,
      height: 60,
      yVal: 235,
      crVal: 128,
      cbVal: 128,
    });
    const pgsWin1 = buildPgsRectSup({
      ptsSec: 61.0,
      x: 400,
      y: 760,
      width: 280,
      height: 70,
      yVal: 210,
      crVal: 146,
      cbVal: 16,
    });
    const gvobBytes = buildGvobCyanRect(200, 120_000);

    const pageErrors: string[] = [];
    page.on('pageerror', (err) => pageErrors.push(err.message));

    const fetched = {
      sessionPosts: 0,
      clientVobSubAdvertised: false,
      assSubsetFontHits: 0,
      rawFontHits: 0,
      pgsManifestHits: 0,
      pgsWin0Hits: 0,
      pgsWin1Hits: 0,
      pgsFullHits: 0,
      vobsubHits: 0,
    };

    const sessionPayload = {
      session_id: 901,
      item_id: 101,
      asset_id: 101,
      media_revision: 1,
      tier: 'direct_play',
      profile_hash: 'direct',
      stream_url: '/media/v1/assets/101/direct?ticket=t',
      ticket: 't',
      expires_at_unix_ms: Date.now() + 3_600_000,
      duration_ms: 90_000,
      position_ms: 0,
      grid_duration_ms: 4000,
      selected_audio_idx: 1,
      selected_sub_idx: 2,
      subtitle_delivery: 'external',
      audio_tracks: [{ index: 1, codec: 'aac', channels: 2, language: 'en', is_default: true }],
      subtitle_tracks: [
        {
          index: 2,
          codec: 'ass',
          language: 'en',
          title: 'English ASS (Subset WOFF2)',
          is_default: true,
          is_forced: false,
          is_external: false,
          url: '/media/v1/blobs/sub-ass?ticket=t',
          font_urls: ['/media/v1/assets/101/sub/2/fonts/font-subset-blob?ticket=t'],
        },
        {
          index: 3,
          codec: 'pgs',
          language: 'en',
          title: 'English PGS (Chunked Worker)',
          is_default: false,
          is_forced: false,
          is_external: false,
          url: '/media/v1/blobs/sub-pgs-full?ticket=t',
          manifest_url: '/media/v1/assets/101/sub/3/pgs/manifest.json?ticket=t',
        },
        {
          index: 4,
          codec: 'vobsub',
          language: 'en',
          title: 'English VobSub (GVOB Client)',
          is_default: false,
          is_forced: false,
          is_external: false,
          url: '/media/v1/blobs/sub-vobsub?ticket=t',
        },
      ],
      font_urls: ['/media/v1/blobs/raw-unsubsetted-font?ticket=t'],
      markers: [],
    };

    await page.routeWebSocket('**/api/v1/events*', () => {
      // Keep WS quietly open so RealtimeEventClient does not retry during test.
    });

    await page.context().route('**/*', async (route) => {
      const url = new URL(route.request().url());
      const p = url.pathname;

      if (p === '/api/v1/auth/me') {
        return route.fulfill({
          status: 200,
          contentType: 'application/json',
          body: JSON.stringify({
            session_id: 901,
            user: {
              id: 1,
              username: 'alice',
              role: 'admin',
              allow_download: true,
              ui_prefs: {},
            },
          }),
        });
      }
      if (p === '/api/v1/playback/capabilities') {
        return route.fulfill({
          status: 200,
          contentType: 'application/json',
          body: JSON.stringify({
            api_version: 'v1',
            media_base_path: '/media/v1',
            ticket_query_param: 'ticket',
            grid_duration_ms: 4000,
            ladder: [],
          }),
        });
      }
      if (p === '/api/v1/items/101') {
        return route.fulfill({
          status: 200,
          contentType: 'application/json',
          body: JSON.stringify({
            id: 101,
            library_id: 1,
            kind: 'movie',
            title: 'Subtitle Showcase',
            sort_title: 'Subtitle Showcase',
            duration_ms: 90_000,
            user_state: { watched: false, favorite: false, position_ms: 0, play_count: 0 },
            versions: [
              {
                id: 1,
                item_id: 101,
                label: '1080p',
                is_default: true,
                assets: [{ id: 101, container: 'mp4', duration_ms: 90_000, streams: [] }],
              },
            ],
          }),
        });
      }
      if (p === '/api/v1/playback/sessions' && route.request().method() === 'POST') {
        fetched.sessionPosts += 1;
        const body = route.request().postDataJSON() as { client?: { client_vobsub?: boolean } };
        fetched.clientVobSubAdvertised = Boolean(body?.client?.client_vobsub);
        return route.fulfill({
          status: 200,
          contentType: 'application/json',
          body: JSON.stringify(sessionPayload),
        });
      }
      if (p === '/api/v1/playback/progress' || p === '/api/v1/playback/stop' || p === '/api/v1/playback/stopped') {
        return route.fulfill({ status: 204, body: '' });
      }
      if (p === '/media/v1/assets/101/direct') {
        const range = route.request().headers()['range'];
        if (range) {
          const m = /bytes=(\d+)-(\d*)/.exec(range);
          if (m) {
            const start = Number(m[1]);
            const end = m[2] ? Math.min(mp4Bytes.length - 1, Number(m[2])) : mp4Bytes.length - 1;
            const slice = mp4Bytes.subarray(start, end + 1);
            return route.fulfill({
              status: 206,
              headers: {
                'Content-Type': 'video/mp4',
                'Accept-Ranges': 'bytes',
                'Content-Range': `bytes ${start}-${end}/${mp4Bytes.length}`,
                'Content-Length': String(slice.length),
              },
              body: slice,
            });
          }
        }
        return route.fulfill({
          status: 200,
          headers: { 'Content-Type': 'video/mp4', 'Accept-Ranges': 'bytes' },
          body: mp4Bytes,
        });
      }
      if (p === '/media/v1/blobs/sub-ass') {
        return route.fulfill({ status: 200, contentType: 'text/x-ssa', body: SAMPLE_ASS });
      }
      if (p === '/media/v1/assets/101/sub/2/fonts/font-subset-blob') {
        fetched.assSubsetFontHits += 1;
        return route.fulfill({
          status: 200,
          headers: { 'Content-Type': 'font/woff2', 'X-Goby-Font-Subset': 'miss' },
          body: woff2Bytes,
        });
      }
      if (p === '/media/v1/blobs/raw-unsubsetted-font') {
        fetched.rawFontHits += 1;
        return route.fulfill({ status: 200, contentType: 'font/ttf', body: woff2Bytes });
      }
      if (p === '/media/v1/assets/101/sub/3/pgs/manifest.json') {
        fetched.pgsManifestHits += 1;
        return route.fulfill({
          status: 200,
          contentType: 'application/json',
          body: JSON.stringify({
            version: 1,
            window_ms: 60_000,
            duration_ms: 90_000,
            total_bytes: pgsWin0.length + pgsWin1.length,
            windows: [
              { index: 0, start_ms: 0, end_ms: 60_000, byte_offset: 0, byte_length: pgsWin0.length, cue_count: 1 },
              { index: 1, start_ms: 60_000, end_ms: 120_000, byte_offset: pgsWin0.length, byte_length: pgsWin1.length, cue_count: 1 },
            ],
            window_url_template: '/media/v1/assets/101/sub/3/pgs/{window}.sup?ticket=t',
          }),
        });
      }
      if (p === '/media/v1/assets/101/sub/3/pgs/0.sup') {
        fetched.pgsWin0Hits += 1;
        return route.fulfill({ status: 200, contentType: 'application/octet-stream', body: pgsWin0 });
      }
      if (p === '/media/v1/assets/101/sub/3/pgs/1.sup') {
        fetched.pgsWin1Hits += 1;
        return route.fulfill({ status: 200, contentType: 'application/octet-stream', body: pgsWin1 });
      }
      if (p === '/media/v1/blobs/sub-pgs-full') {
        fetched.pgsFullHits += 1;
        return route.fulfill({ status: 200, contentType: 'application/octet-stream', body: pgsWin0 });
      }
      if (p === '/media/v1/blobs/sub-vobsub') {
        fetched.vobsubHits += 1;
        return route.fulfill({ status: 200, contentType: 'application/octet-stream', body: gvobBytes });
      }
      return route.continue();
    });

    const countOpaquePixels = async (layer: 'ass' | 'bitmap'): Promise<number> =>
      page.evaluate((targetLayer) => {
        const c = document.querySelector(
          `canvas.player-ass-canvas[data-subtitle-layer="${targetLayer}"]`,
        ) as HTMLCanvasElement | null;
        if (!c || c.width === 0 || c.height === 0) return 0;
        // Read the ASS or bitmap canvas independently of the video background.
        const scratch = document.createElement('canvas');
        scratch.width = c.width;
        scratch.height = c.height;
        const ctx = scratch.getContext('2d');
        if (!ctx) return 0;
        ctx.drawImage(c, 0, 0);
        const data = ctx.getImageData(0, 0, scratch.width, scratch.height).data;
        let count = 0;
        for (let i = 3; i < data.length; i += 4) {
          if (data[i]! > 64) count += 1;
        }
        return count;
      }, layer);

    // Pre-seed authenticated session and navigate straight to player hash route.
    await page.addInitScript(() => {
      // Chrome discards WebGL pixels after compositing. Keep only this test's
      // bitmap framebuffer readable for asynchronous alpha assertions.
      const getContext = HTMLCanvasElement.prototype.getContext;
      HTMLCanvasElement.prototype.getContext = function (this: HTMLCanvasElement, kind: string, options?: object) {
        if (this.dataset.subtitleLayer === 'bitmap' && kind.startsWith('webgl')) {
          options = { ...options, preserveDrawingBuffer: true };
        }
        return Reflect.apply(getContext, this, [kind, options]);
      } as typeof getContext;
      window.localStorage.setItem(
        'goby.player.native.session.v1',
        JSON.stringify({
          token: 'e2e-test-token',
          sessionId: 901,
          user: { id: 1, username: 'alice', role: 'admin', allow_download: true, ui_prefs: {} },
        }),
      );
    });
    await page.goto(`${PLAYER_URL}/#/play/101`);

    await page.waitForFunction(
      () => {
        const v = document.querySelector('video');
        return Boolean(v && v.readyState >= 2 && v.videoWidth > 0 && !v.error);
      },
      undefined,
      { timeout: 15_000 },
    );

    // Move to t=1.5s so ASS cue is active and verify JASSUB loaded per-track WOFF2 subset!
    await page.evaluate(() => {
      const v = document.querySelector('video');
      if (v) v.currentTime = 1.5;
    });

    await expect.poll(() => fetched.assSubsetFontHits, { timeout: 15_000 }).toBeGreaterThanOrEqual(1);
    expect(fetched.rawFontHits).toBe(0);
    expect(fetched.clientVobSubAdvertised).toBe(true);

    await expect.poll(() => countOpaquePixels('ass'), { timeout: 15_000 }).toBeGreaterThan(200);
    const assPixels = await countOpaquePixels('ass');

    // Switch to Chunked PGS track (index 3) -> ZERO renegotiation, fetches manifest + window 0, NOT full .sup!
    const subSelect = page.locator('select[aria-label="Subtitle track"]');
    await subSelect.selectOption('3');

    await expect.poll(() => fetched.pgsManifestHits, { timeout: 10_000 }).toBeGreaterThanOrEqual(1);
    await expect.poll(() => fetched.pgsWin0Hits, { timeout: 10_000 }).toBeGreaterThanOrEqual(1);
    expect(fetched.pgsFullHits).toBe(0);

    await expect.poll(() => countOpaquePixels('bitmap'), { timeout: 10_000 }).toBeGreaterThan(500);
    const pgsWin0Pixels = await countOpaquePixels('bitmap');

    // Seek into Window 1 (t=65s) and confirm Window 1 is fetched and rendered!
    await page.evaluate(() => {
      const v = document.querySelector('video');
      if (v) v.currentTime = 65.0;
    });
    await expect.poll(() => fetched.pgsWin1Hits, { timeout: 10_000 }).toBeGreaterThanOrEqual(1);
    await expect.poll(() => countOpaquePixels('bitmap'), { timeout: 10_000 }).toBeGreaterThan(500);
    const pgsWin1Pixels = await countOpaquePixels('bitmap');

    // Switch to DVD VobSub GVOB track (index 4) -> ZERO renegotiation, renders cyan bitmap pixels!
    await page.evaluate(() => {
      const v = document.querySelector('video');
      if (v) v.currentTime = 2.0;
    });
    await subSelect.selectOption('4');
    await expect.poll(() => fetched.vobsubHits, { timeout: 10_000 }).toBeGreaterThanOrEqual(1);
    await expect.poll(() => countOpaquePixels('bitmap'), { timeout: 10_000 }).toBeGreaterThan(500);
    const vobsubPixels = await countOpaquePixels('bitmap');

    // Switch back to ASS track (index 2) to verify JASSUB remounts cleanly on a fresh canvas
    // without throwing transferControlToOffscreen InvalidStateError or falling back to burn-in.
    await page.evaluate(() => {
      const v = document.querySelector('video');
      if (v) v.currentTime = 1.5;
    });
    await subSelect.selectOption('2');
    await expect.poll(() => countOpaquePixels('ass'), { timeout: 15_000 }).toBeGreaterThan(200);
    const assReenterPixels = await countOpaquePixels('ass');

    // Verify all switches happened with strictly 1 playback session (zero burn-in renegotiation).
    expect(fetched.sessionPosts).toBe(1);
    expect(pageErrors).toEqual([]);

    console.log(
      `SUBTITLES_ALL_MODES_E2E_METRICS ass_px=${assPixels} ass_reenter_px=${assReenterPixels} ass_subset_hits=${fetched.assSubsetFontHits} raw_font_hits=${fetched.rawFontHits} ` +
        `pgs_w0_px=${pgsWin0Pixels} pgs_w1_px=${pgsWin1Pixels} pgs_full_hits=${fetched.pgsFullHits} ` +
        `vobsub_px=${vobsubPixels} sessions=${fetched.sessionPosts} page_errors=${pageErrors.length}`,
    );
  });
});
