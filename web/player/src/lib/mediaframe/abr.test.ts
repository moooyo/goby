import test from 'node:test';
import assert from 'node:assert/strict';
import type { NativeStreamVideoVariantDTO } from '../../../../shared/nativeSdk.ts';
import {
  clearPersistedAbrBandwidth,
  loadPersistedAbrBandwidthBps,
  savePersistedAbrBandwidthBps,
  ThroughputAbrController,
} from './abr.ts';

const LADDER: NativeStreamVideoVariantDTO[] = [
  { id: '1080p-8m', label: '1080p-8m', width: 1920, height: 1080, bitrate_bps: 8_000_000, codec: 'avc1.640028', init_url: '/v0/init.mp4', segment_url_template: '/v0/seg/{index}.m4s' },
  { id: '720p-3m', label: '720p-3m', width: 1280, height: 720, bitrate_bps: 3_000_000, codec: 'avc1.640028', init_url: '/v1/init.mp4', segment_url_template: '/v1/seg/{index}.m4s' },
  { id: '480p-1500k', label: '480p-1500k', width: 854, height: 480, bitrate_bps: 1_500_000, codec: 'avc1.640028', init_url: '/v2/init.mp4', segment_url_template: '/v2/seg/{index}.m4s' },
];

test('ABR steps down under sustained low throughput and avoids flapping on upgrade', () => {
  const abr = new ThroughputAbrController();
  // Two samples at ~2.4 Mbps -> below 0.85 * 8 Mbps
  abr.recordSample(300_000, 1000);
  abr.recordSample(300_000, 1000);

  // First check records streak=1; second consecutive check triggers downgrade to 480p (fits 2.4 Mbps * 0.95 = 2.28 Mbps)
  assert.equal(abr.chooseVariant(LADDER, 0, 8, 1000), 0);
  const downgraded = abr.chooseVariant(LADDER, 0, 8, 2000);
  assert.equal(downgraded, 2);
  abr.markSwitched(2000);

  // High throughput arrives (12 Mbps), but inside 8s cooldown -> holds steady
  for (let i = 0; i < 6; i += 1) {
    abr.recordSample(1_500_000, 1000);
  }
  assert.equal(abr.chooseVariant(LADDER, 2, 14, 5000), 2);

  // After cooldown with >= 10s buffer -> steps up one rung at a time (480p -> 720p)
  assert.equal(abr.chooseVariant(LADDER, 2, 14, 11_000), 1);
});

test('ABR triggers immediate emergency step-down when buffer is critically low', () => {
  const abr = new ThroughputAbrController();
  abr.recordSample(500_000, 1000); // 4 Mbps < 8 Mbps
  abr.recordSample(500_000, 1000);

  // Buffer is 2.0s (< 3.5s threshold) -> steps down immediately on first check
  assert.equal(abr.chooseVariant(LADDER, 0, 2.0, 1000), 1);
});

test('ABR ignores cold encoder-paced samples and sub-25ms kernel-buffer spikes, but downgrades on slow cached transfers', () => {
  const abr = new ThroughputAbrController();

  // Sub-25ms kernel-buffer burst (e.g. 500 KiB in 1ms = 4 Gbps phantom spike) must be ignored.
  abr.recordSample(500_000, 1, { cached: true });
  abr.recordSample(500_000, 10, { cached: true });
  assert.equal(abr.getEstimatedBandwidthBps(), 0);

  // Cold uncached encoder-paced chunks (~1.6 Mbps apparent over 2s) must NOT seed a downgrade.
  abr.recordSample(400_000, 2000, { cached: false });
  abr.recordSample(400_000, 2000, { cached: false });
  assert.equal(abr.getEstimatedBandwidthBps(), 0);
  assert.equal(abr.chooseVariant(LADDER, 0, 2.0, 2000), 0);

  // Seed healthy cached bandwidth (20 Mbps), then feed slow cold encoder-paced chunks -> must NOT drag EWMA down.
  abr.recordSample(2_500_000, 1000, { cached: true });
  abr.recordSample(2_500_000, 1000, { cached: true });
  assert.equal(abr.getEstimatedBandwidthBps(), 20_000_000);
  abr.recordSample(250_000, 2000, { cached: false }); // 1 Mbps cold encoder pacing
  abr.recordSample(250_000, 2000, { cached: false });
  assert.equal(abr.getEstimatedBandwidthBps(), 20_000_000);
  assert.equal(abr.chooseVariant(LADDER, 0, 8.0, 4000), 0);

  // Genuinely slow cached transfers (>= 25ms) DO pull EWMA down and trigger downgrade.
  for (let i = 0; i < 8; i += 1) {
    abr.recordSample(250_000, 1000, { cached: true }); // 2 Mbps cached
  }
  assert.ok(abr.getEstimatedBandwidthBps() < 3_000_000);
  assert.equal(abr.chooseVariant(LADDER, 0, 8.0, 5000), 0); // streak 1
  assert.equal(abr.chooseVariant(LADDER, 0, 8.0, 6000), 2); // streak 2 -> 480p
});

test('ABR aggregates fast-LAN sub-25ms cached bursts so downgraded streams can recover upward', () => {
  const abr = new ThroughputAbrController();
  // Downgrade first on slow transfers (~2 Mbps).
  for (let i = 0; i < 4; i += 1) {
    abr.recordSample(250_000, 1000, { cached: true });
  }
  assert.equal(abr.chooseVariant(LADDER, 0, 8.0, 1000), 0);
  assert.equal(abr.chooseVariant(LADDER, 0, 8.0, 2000), 2);
  abr.markSwitched(2000);

  // Subsequent fast-LAN hits finish in 10ms each (each < 25ms minSampleMs).
  // Aggregating across consecutive hits must pull EWMA back up and step up after cooldown.
  for (let i = 0; i < 12; i += 1) {
    abr.recordSample(1_500_000, 10, { cached: true });
  }
  assert.ok(abr.getEstimatedBandwidthBps() > 15_000_000);
  assert.equal(abr.chooseVariant(LADDER, 2, 14.0, 12_000), 1);
});

test('ABR persisted EWMA decays over time and seeds new instances cleanly', () => {
  clearPersistedAbrBandwidth();
  const t0 = 1_700_000_000_000;
  savePersistedAbrBandwidthBps(40_000_000, t0);
  assert.equal(loadPersistedAbrBandwidthBps(t0), 40_000_000);
  const after15m = loadPersistedAbrBandwidthBps(t0 + 15 * 60_000);
  assert.ok(after15m > 30_000_000 && after15m < 36_000_000);
  assert.equal(loadPersistedAbrBandwidthBps(t0 + 61 * 60_000), 0);

  const abr = new ThroughputAbrController();
  abr.seedBandwidthBps(25_000_000);
  assert.equal(abr.getEstimatedBandwidthBps(), 25_000_000);
  // Seeded samples=1 still requires at least 1 live sample before switching.
  assert.equal(abr.chooseVariant(LADDER, 2, 14.0, 20_000), 2);
  abr.recordSample(3_000_000, 1000, { cached: true });
  assert.equal(abr.chooseVariant(LADDER, 2, 14.0, 20_000), 1);
  clearPersistedAbrBandwidth();
});

test('ABR steps down once with cooldown on cold-only slower-than-realtime starvation without corrupting EWMA', () => {
  const abr = new ThroughputAbrController();

  // Control: fast cold segments (1500ms for 4000ms segment) never trigger step-down even at low buffer.
  abr.recordSample(600_000, 1500, { cached: false, totalMs: 1500, segmentDurationMs: 4000 } as Parameters<ThroughputAbrController['recordSample']>[2]);
  assert.equal(abr.chooseVariant(LADDER, 0, 1.5, 2000), 0);
  abr.recordSample(600_000, 1500, { cached: false, totalMs: 1500, segmentDurationMs: 4000 } as Parameters<ThroughputAbrController['recordSample']>[2]);
  assert.equal(abr.chooseVariant(LADDER, 0, 1.5, 4000), 0);

  // Witness: two consecutive slower-than-realtime cold segments (5500ms for 4000ms) with low buffer (< 3.5s)
  // trigger a single-rung step-down without polluting EWMA bandwidth.
  abr.recordSample(600_000, 5500, { cached: false, totalMs: 5500, segmentDurationMs: 4000 } as Parameters<ThroughputAbrController['recordSample']>[2]);
  assert.equal(abr.chooseVariant(LADDER, 0, 2.0, 10_000), 0); // streak 1
  abr.recordSample(600_000, 5500, { cached: false, totalMs: 5500, segmentDurationMs: 4000 } as Parameters<ThroughputAbrController['recordSample']>[2]);
  assert.equal(abr.chooseVariant(LADDER, 0, 1.2, 16_000), 1); // streak 2 -> step down 1 rung (1080p -> 720p)
  assert.equal(abr.getEstimatedBandwidthBps(), 0, 'cold starvation must not corrupt network EWMA');
  abr.markSwitched(16_000);

  // Cooldown prevents repeated cold encoder restarts right after switching.
  abr.recordSample(400_000, 5500, { cached: false, totalMs: 5500, segmentDurationMs: 4000 } as Parameters<ThroughputAbrController['recordSample']>[2]);
  abr.recordSample(400_000, 5500, { cached: false, totalMs: 5500, segmentDurationMs: 4000 } as Parameters<ThroughputAbrController['recordSample']>[2]);
  assert.equal(abr.chooseVariant(LADDER, 1, 1.0, 22_000), 1);

  // After cooldown (>= 15s), sustained starvation can step down one more rung.
  assert.equal(abr.chooseVariant(LADDER, 1, 1.0, 32_000), 2);
});
