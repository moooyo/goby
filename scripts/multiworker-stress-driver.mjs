#!/usr/bin/env node
import { execFileSync } from 'node:child_process';

const BASE = (process.env.GOBY_STRESS_URL || 'http://127.0.0.1:18096').replace(/\/+$/, '');
const USER_COUNT = Math.max(6, Number(process.env.GOBY_STRESS_USERS || '24'));
const WORKER_CONTAINERS = (process.env.GOBY_STRESS_WORKER_CONTAINERS || '')
  .split(',')
  .map((s) => s.trim())
  .filter(Boolean);

function percentile(values, p) {
  if (!values.length) return 0;
  const sorted = [...values].sort((a, b) => a - b);
  return sorted[Math.min(sorted.length - 1, Math.floor((sorted.length - 1) * p))];
}

function summarize(label, ttfcs, totals, codes) {
  const meanTTFC = ttfcs.length ? ttfcs.reduce((a, b) => a + b, 0) / ttfcs.length : 0;
  const meanTotal = totals.length ? totals.reduce((a, b) => a + b, 0) / totals.length : 0;
  const err5xx = Object.entries(codes)
    .filter(([k]) => Number(k) >= 500)
    .reduce((a, [, v]) => a + v, 0);
  const other = Object.entries(codes)
    .filter(([k]) => ![200, 409, 429].includes(Number(k)) && Number(k) < 500)
    .reduce((a, [, v]) => a + v, 0);

  console.log(
    `${label}: ok=${codes[200] || 0} 409=${codes[409] || 0} 429=${codes[429] || 0} 5xx=${err5xx} other=${other} | ` +
      `TTFC p50=${percentile(ttfcs, 0.5).toFixed(1)}ms p95=${percentile(ttfcs, 0.95).toFixed(1)}ms ` +
      `max=${percentile(ttfcs, 1).toFixed(1)}ms mean=${meanTTFC.toFixed(1)}ms | ` +
      `FullSeg p50=${percentile(totals, 0.5).toFixed(1)}ms mean=${meanTotal.toFixed(1)}ms`,
  );

  return (codes[409] || 0) + (codes[429] || 0) + err5xx + other;
}

async function loginUser(index) {
  const res = await fetch(`${BASE}/api/v1/auth/login`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({
      username: `user${index}`,
      password: `pass-user-${index}-secret`,
      client_name: `stress-client-${index}`,
      device_id: `dev-${index}`,
    }),
  });
  if (!res.ok) {
    throw new Error(`login user${index} failed: HTTP ${res.status}`);
  }
  const body = await res.json();
  return body.access_token;
}

async function openPlayback(token, itemId, maxHeight, maxBitrate) {
  const res = await fetch(`${BASE}/api/v1/playback/sessions`, {
    method: 'POST',
    headers: {
      Authorization: `Bearer ${token}`,
      'Content-Type': 'application/json',
    },
    body: JSON.stringify({
      item_id: itemId,
      client: {
        containers: ['cmaf'],
        video_codecs: ['h264'],
        audio_codecs: ['aac'],
        max_width: maxHeight === 1080 ? 1920 : 1280,
        max_height: maxHeight,
        max_bitrate_bps: maxBitrate,
        prefer_cmaf_hls: true,
      },
    }),
  });
  if (!res.ok) {
    throw new Error(`openPlayback item=${itemId} failed: HTTP ${res.status}`);
  }
  const sess = await res.json();
  const masterUrl = new URL(sess.stream_url, BASE).toString();
  const masterTxt = await (await fetch(masterUrl)).text();
  const videoRel = masterTxt
    .split(/\r?\n/)
    .find((line) => line.trim() && !line.startsWith('#'))
    ?.trim();
  if (!videoRel) {
    throw new Error(`missing video playlist in master.m3u8 for item=${itemId}`);
  }
  const audioMatch = masterTxt.match(/TYPE=AUDIO[^\n]*URI="([^"]+)"/);
  const videoM3u8 = new URL(videoRel, masterUrl).toString();
  const audioM3u8 = audioMatch ? new URL(audioMatch[1], masterUrl).toString() : null;
  const vQuery = new URL(videoM3u8).search;
  const aQuery = audioM3u8 ? new URL(audioM3u8).search : '';
  return {
    sessionId: sess.session_id,
    vInit: new URL(`init.mp4${vQuery}`, videoM3u8).toString(),
    vSeg: (idx) => new URL(`seg/${idx}.m4s${vQuery}`, videoM3u8).toString(),
    aSeg: audioM3u8 ? (idx) => new URL(`seg/${idx}.m4s${aQuery}`, audioM3u8).toString() : null,
  };
}

async function fetchProgressiveSegment(url) {
  const t0 = performance.now();
  try {
    const res = await fetch(url);
    const status = res.status;
    if (status !== 200 || !res.body) {
      await res.text().catch(() => '');
      const elapsed = performance.now() - t0;
      return { status, ttfc: elapsed, total: elapsed, bytes: 0 };
    }
    const reader = res.body.getReader();
    let ttfc = 0;
    let bytes = 0;
    while (true) {
      const { done, value } = await reader.read();
      if (done) break;
      bytes += value.byteLength;
      if (ttfc === 0 && bytes >= 8192) {
        ttfc = performance.now() - t0;
      }
    }
    const total = performance.now() - t0;
    return { status, ttfc: ttfc || total, total, bytes };
  } catch {
    const elapsed = performance.now() - t0;
    return { status: 599, ttfc: elapsed, total: elapsed, bytes: 0 };
  }
}

function analyzeWorkerLogs(containers) {
  if (!containers.length) return;
  const perWorker = {};
  const sessionWorkers = {};

  for (const cname of containers) {
    let raw = '';
    try {
      raw = execFileSync('docker', ['logs', cname], { encoding: 'utf8', stdio: ['ignore', 'pipe', 'pipe'] });
    } catch (err) {
      raw = `${err.stdout || ''}\n${err.stderr || ''}`;
    }
    let total = 0;
    let video = 0;
    let audio = 0;
    for (const line of raw.split('\n')) {
      if (!line.includes('"job_id"')) continue;
      try {
        const obj = JSON.parse(line);
        if (!obj.job_id) continue;
        total += 1;
        if (obj.mode === 'window_cmaf') video += 1;
        if (obj.mode === 'audio_cmaf') audio += 1;
        const m = /^s(\d+)-/.exec(obj.job_id);
        if (m && obj.mode === 'window_cmaf') {
          const sid = m[1];
          sessionWorkers[sid] = sessionWorkers[sid] || [];
          sessionWorkers[sid].push(cname);
        }
      } catch {
        // Ignore non-JSON log lines.
      }
    }
    perWorker[cname] = { total, video, audio };
  }

  let multiSeekSessions = 0;
  let consecutivePairs = 0;
  let affinityHits = 0;
  for (const workers of Object.values(sessionWorkers)) {
    if (workers.length >= 2) {
      multiSeekSessions += 1;
      for (let i = 1; i < workers.length; i++) {
        consecutivePairs += 1;
        if (workers[i] === workers[i - 1]) {
          affinityHits += 1;
        }
      }
    }
  }
  const affinityPct = consecutivePairs ? ((affinityHits * 100) / consecutivePairs).toFixed(1) : 'N/A';
  console.log(`Per-worker jobs: ${JSON.stringify(perWorker)}`);
  console.log(
    `Video session affinity: ${affinityHits}/${consecutivePairs} (${affinityPct}%) across ${multiSeekSessions} multi-seek sessions`,
  );
}

async function main() {
  const tokens = await Promise.all(Array.from({ length: USER_COUNT }, (_, i) => loginUser(i + 1)));
  const itemsRes = await fetch(`${BASE}/api/v1/libraries/1/items?limit=100`, {
    headers: { Authorization: `Bearer ${tokens[0]}` },
  });
  if (!itemsRes.ok) {
    throw new Error(`list items failed: HTTP ${itemsRes.status}`);
  }
  const items = ((await itemsRes.json()).items || []).map((x) => x.id).sort((a, b) => a - b);
  if (items.length === 0) {
    throw new Error('no indexed items found in library 1');
  }

  let totalErrors = 0;
  const phase1Users = Math.min(6, tokens.length);

  // Phase 1: Concurrent cold starts across distinct movies (demuxed video + audio)
  {
    const codes = {};
    const ttfcs = [];
    const totals = [];
    const sessions = await Promise.all(
      Array.from({ length: phase1Users }, (_, i) =>
        openPlayback(tokens[i], items[i % items.length], 720, 3_000_000),
      ),
    );
    const tWall = performance.now();
    await Promise.all(
      sessions.map(async (s) => {
        const [, vRes, aRes] = await Promise.all([
          fetch(s.vInit).then((r) => r.arrayBuffer()),
          fetchProgressiveSegment(s.vSeg(0)),
          s.aSeg ? fetchProgressiveSegment(s.aSeg(0)) : Promise.resolve({ status: 200 }),
        ]);
        codes[vRes.status] = (codes[vRes.status] || 0) + 1;
        if (aRes.status !== 200) {
          codes[aRes.status] = (codes[aRes.status] || 0) + 1;
        }
        if (vRes.status === 200) {
          ttfcs.push(vRes.ttfc);
          totals.push(vRes.total);
        }
      }),
    );
    console.log(`[Phase 1 Wall=${(performance.now() - tWall).toFixed(0)}ms]`);
    totalErrors += summarize('PHASE1_COLD_START', ttfcs, totals, codes);

    // Phase 2: Continuous concurrent random seeks (including short forward seeks)
    const sCodes = {};
    const sTtfcs = [];
    const sTotals = [];
    const seekPlan = [11, 3, 13, 6, 9, 2];
    const tWall2 = performance.now();
    await Promise.all(
      sessions.map(async (s, uIdx) => {
        for (let k = 0; k < seekPlan.length; k++) {
          const seg = seekPlan[(k + uIdx) % seekPlan.length];
          const r = await fetchProgressiveSegment(s.vSeg(seg));
          sCodes[r.status] = (sCodes[r.status] || 0) + 1;
          if (r.status === 200) {
            sTtfcs.push(r.ttfc);
            sTotals.push(r.total);
          }
        }
      }),
    );
    console.log(`[Phase 2 Wall=${(performance.now() - tWall2).toFixed(0)}ms]`);
    totalErrors += summarize('PHASE2_CONTINUOUS_SEEKS', sTtfcs, sTotals, sCodes);
  }

  // Phase 3: 12 concurrent users @ 1080p across distinct movies
  {
    const phase3Users = Math.min(12, tokens.length);
    const codes = {};
    const ttfcs = [];
    const totals = [];
    const sessions = await Promise.all(
      Array.from({ length: phase3Users }, (_, i) =>
        openPlayback(tokens[i], items[i % items.length], 1080, 8_000_000),
      ),
    );
    const targets = [10, 4, 12];
    const tWall = performance.now();
    await Promise.all(
      sessions.map(async (s, uIdx) => {
        for (let k = 0; k < targets.length; k++) {
          const seg = targets[(k + uIdx) % targets.length];
          const r = await fetchProgressiveSegment(s.vSeg(seg));
          codes[r.status] = (codes[r.status] || 0) + 1;
          if (r.status === 200) {
            ttfcs.push(r.ttfc);
            totals.push(r.total);
          }
        }
      }),
    );
    console.log(`[Phase 3 Wall=${(performance.now() - tWall).toFixed(0)}ms]`);
    totalErrors += summarize('PHASE3_12U_1080P_SEEKS', ttfcs, totals, codes);
  }

  // Phase 4: 24 concurrent users hot-movie fanout (including short forward jump 5 -> 8)
  {
    const codes = {};
    const ttfcs = [];
    const totals = [];
    const sessions = await Promise.all(
      tokens.map((tok) => openPlayback(tok, items[0], 1080, 8_000_000)),
    );
    const tWall = performance.now();
    await Promise.all(
      sessions.map(async (s) => {
        for (const seg of [5, 8]) {
          const r = await fetchProgressiveSegment(s.vSeg(seg));
          codes[r.status] = (codes[r.status] || 0) + 1;
          if (r.status === 200) {
            ttfcs.push(r.ttfc);
            totals.push(r.total);
          }
        }
      }),
    );
    console.log(`[Phase 4 Wall=${(performance.now() - tWall).toFixed(0)}ms]`);
    totalErrors += summarize('PHASE4_HOT_FANOUT', ttfcs, totals, codes);
  }

  analyzeWorkerLogs(WORKER_CONTAINERS);

  if (totalErrors > 0) {
    console.error(`Stress suite failed with ${totalErrors} non-200 responses`);
    process.exit(1);
  }
}

main().catch((err) => {
  console.error(err);
  process.exit(1);
});
