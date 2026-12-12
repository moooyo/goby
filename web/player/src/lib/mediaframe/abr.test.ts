import test from 'node:test';
import assert from 'node:assert/strict';
import type { NativeStreamVideoVariantDTO } from '../../../../shared/nativeSdk.ts';
import { ThroughputAbrController } from './abr.ts';

const LADDER: NativeStreamVideoVariantDTO[] = [
  { id: '1080p-8m', label: '1080p-8m', width: 1920, height: 1080, bitrate_bps: 8_000_000, codec: 'avc1.640028', stream_url_template: '/v0' },
  { id: '720p-3m', label: '720p-3m', width: 1280, height: 720, bitrate_bps: 3_000_000, codec: 'avc1.640028', stream_url_template: '/v1' },
  { id: '480p-1500k', label: '480p-1500k', width: 854, height: 480, bitrate_bps: 1_500_000, codec: 'avc1.640028', stream_url_template: '/v2' },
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
