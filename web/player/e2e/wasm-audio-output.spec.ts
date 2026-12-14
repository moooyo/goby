import { expect, test } from '@playwright/test';
import { readFileSync, readdirSync } from 'node:fs';
import { join } from 'node:path';

// The local fixture pairs are raw TrueHD/DTS and ffprobe -show_packets JSON.
// This uses the shipped Worker, not a codec shim, and checks both decoded
// channels before and after a GBRA boundary and a decoder reset.
const fixture = process.env.GOBY_AUDIO_FIXTURES;
const dist = process.env.GOBY_PLAYER_DIST;
for (const [name, tag] of [['truehd', 4], ['dts', 3]] as const) {
  test(`shipped ${name} decoder preserves stereo frequency, continuity and reset`, async ({ page }) => {
    test.skip(!fixture || !dist, 'requires the synthetic stereo fixture pair and production player dist');
    const worker = readdirSync(join(dist!, 'assets')).find((f) => /^wasmAudioWorker-.*\.js$/.test(f));
    expect(worker).toBeTruthy();
    const raw = readFileSync(join(fixture!, `${name}.bin`));
    const { packets } = JSON.parse(readFileSync(join(fixture!, `${name}.json`), 'utf8')) as {
      packets: Array<{ size: string; pos: string; duration_time: string }>;
    };
    let base = 0;
    const blocks = [packets.slice(0, packets.length >> 1), packets.slice(packets.length >> 1)].map((group) => {
      const header = Buffer.alloc(32);
      header.write('GBRA');
      header[4] = 1;
      header[5] = tag;
      header.writeUInt16BE(2, 6);
      header.writeUInt32BE(48000, 8);
      header.writeUInt32BE(48000, 12);
      header.writeBigUInt64BE(BigInt(base), 16);
      header.writeUInt32BE(group.length, 24);
      const pieces = [header];
      for (const packet of group) {
        const prefix = Buffer.alloc(8);
        const count = Math.round(Number(packet.duration_time) * 48000);
        const start = Number(packet.pos);
        const size = Number(packet.size);
        prefix.writeUInt32BE(count);
        prefix.writeUInt32BE(size, 4);
        pieces.push(prefix, raw.subarray(start, start + size));
        base += count;
      }
      return Buffer.concat(pieces).toString('base64');
    });
    expect(base).toBe(192000);
    await page.goto(process.env.GOBY_PLAYER_URL!);
    const result = await page.evaluate(async ({ worker, blocks }) => {
      const codec = new Worker(`/assets/${worker}`, { type: 'module' });
      const context = new OfflineAudioContext(2, 192000, 48000);
      async function run(epoch: number) {
        const chunks: ArrayBuffer[] = [];
        for (const [index, encoded] of blocks.entries()) {
          const gbra = Uint8Array.from(atob(encoded), (c) => c.charCodeAt(0)).buffer;
          const part = await new Promise<{ initSegment?: ArrayBuffer; mediaSegment: ArrayBuffer }>((resolve, reject) => {
            codec.onerror = (e) => reject(new Error(e.message));
            codec.onmessage = ({ data }) => data.ok ? resolve(data) : reject(new Error(data.error));
            codec.postMessage({ kind: 'transcode', id: epoch * 2 + index, epoch, sequenceNumber: index + 1,
              gbra, targetChannels: 2, reset: !index, flushEof: !!index, needInit: !index }, [gbra]);
          });
          if (!part.mediaSegment?.byteLength) throw new Error(`Missing audio frames in block ${index}`);
          if (part.initSegment) chunks.push(part.initSegment);
          chunks.push(part.mediaSegment);
        }
        const decoded = await context.decodeAudioData(await new Blob(chunks).arrayBuffer());
        const tones = [0, 1].map((channel) => {
          const samples = decoded.getChannelData(channel);
          return [0.5, 1.9, 3.25].map((seconds) => {
            let crossings = 0;
            const start = Math.round(seconds * decoded.sampleRate);
            for (let i = start; i < start + 12000; i++) {
              if (samples[i]! <= 0 && samples[i + 1]! > 0) crossings++;
            }
            return crossings * 4;
          });
        });
        return { length: decoded.length, channels: decoded.numberOfChannels, tones };
      }
      try { return [await run(1), await run(2)]; } finally { codec.terminate(); }
    }, { worker, blocks });
    console.log(name, JSON.stringify(result));
    for (const decoded of result) {
      expect(decoded.channels).toBe(2);
      expect(decoded.length).toBe(base);
      for (const [i, channel] of decoded.tones.entries()) {
        for (const tone of channel) expect(Math.abs(tone - 440 * (i + 1))).toBeLessThanOrEqual(4);
      }
    }
  });
}
