import assert from 'node:assert/strict';
import test from 'node:test';
import {
  BYPASS_AUDIO_PRESET,
  NIGHT_AUDIO_PRESET,
  VideoAudioEnhancer,
  type AudioContextLike,
  type AudioNodeLike,
} from './audioEnhancer.ts';

function makeMockAudioContext() {
  let closed = false;
  let resumed = false;
  const connections: string[] = [];

  const mkNode = (name: string): AudioNodeLike => ({
    connect(dest: AudioNodeLike) {
      connections.push(`${name}->${(dest as { _name?: string })._name ?? 'dest'}`);
      return dest;
    },
    disconnect() {},
    ...({ _name: name } as object),
  });

  const voiceEq = {
    ...mkNode('eq'),
    type: 'lowpass' as BiquadFilterType,
    frequency: { value: 0 },
    Q: { value: 0 },
    gain: { value: 0 },
  };
  const comp = {
    ...mkNode('comp'),
    threshold: { value: 0 },
    knee: { value: 0 },
    ratio: { value: 0 },
    attack: { value: 0 },
    release: { value: 0 },
  };
  const gain = {
    ...mkNode('gain'),
    gain: { value: 0 },
  };

  const ctx: AudioContextLike = {
    state: 'suspended',
    destination: mkNode('dest'),
    async resume() {
      resumed = true;
      ctx.state = 'running';
    },
    async close() {
      closed = true;
    },
    createMediaElementSource: () => mkNode('src'),
    createBiquadFilter: () => voiceEq,
    createDynamicsCompressor: () => comp,
    createGain: () => gain,
  };

  return {
    ctx,
    voiceEq,
    comp,
    gain,
    connections,
    wasResumed: () => resumed,
    wasClosed: () => closed,
  };
}

test('VideoAudioEnhancer stays lazy when off, applies night preset when enabled, and bypasses cleanly when disabled', () => {
  let created = 0;
  const mock = makeMockAudioContext();
  const enhancer = new VideoAudioEnhancer(() => {
    created += 1;
    return mock.ctx;
  });

  // Off before ever enabling does NOT construct an AudioContext.
  assert.equal(enhancer.apply({} as HTMLMediaElement, 'off'), true);
  assert.equal(created, 0);

  // Enabling night mode wires src->eq->comp->gain->dest and resumes AudioContext.
  assert.equal(enhancer.apply({} as HTMLMediaElement, 'night'), true);
  assert.equal(created, 1);
  assert.deepEqual(mock.connections, ['src->eq', 'eq->comp', 'comp->gain', 'gain->dest']);
  assert.equal(mock.voiceEq.type, 'peaking');
  assert.equal(mock.voiceEq.gain.value, NIGHT_AUDIO_PRESET.voiceGainDb);
  assert.equal(mock.comp.ratio.value, NIGHT_AUDIO_PRESET.compRatio);
  assert.equal(mock.gain.gain.value, NIGHT_AUDIO_PRESET.makeupGain);
  assert.equal(mock.wasResumed(), true);

  // Turning back off switches cleanly to unity bypass without rebuilding graph.
  assert.equal(enhancer.apply({} as HTMLMediaElement, 'off'), true);
  assert.equal(created, 1);
  assert.equal(mock.voiceEq.gain.value, BYPASS_AUDIO_PRESET.voiceGainDb);
  assert.equal(mock.comp.ratio.value, BYPASS_AUDIO_PRESET.compRatio);
  assert.equal(mock.gain.gain.value, BYPASS_AUDIO_PRESET.makeupGain);

  enhancer.destroy();
  assert.equal(mock.wasClosed(), true);
});
