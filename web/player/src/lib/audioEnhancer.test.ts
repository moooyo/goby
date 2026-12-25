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

  const rampedParams: Array<{ name: string; target: number; tc: number }> = [];
  const directValueSets: Array<{ name: string; value: number }> = [];
  const mkParam = (name: string) => {
    let val = 0;
    return {
      get value() {
        return val;
      },
      set value(next: number) {
        val = next;
        directValueSets.push({ name, value: next });
      },
      setTargetAtTime(target: number, _startTime: number, tc: number) {
        rampedParams.push({ name, target, tc });
        val = target;
      },
    };
  };

  const voiceEq = {
    ...mkNode('eq'),
    type: 'lowpass' as BiquadFilterType,
    frequency: mkParam('freq'),
    Q: mkParam('Q'),
    gain: mkParam('eqGain'),
  };
  const comp = {
    ...mkNode('comp'),
    threshold: mkParam('threshold'),
    knee: mkParam('knee'),
    ratio: mkParam('ratio'),
    attack: mkParam('attack'),
    release: mkParam('release'),
  };
  const gain = {
    ...mkNode('gain'),
    gain: mkParam('makeup'),
  };

  let resumeCount = 0;
  const ctxListeners = new Map<string, Set<() => void>>();
  const ctx: AudioContextLike = {
    state: 'suspended',
    currentTime: 1.25,
    destination: mkNode('dest'),
    addEventListener(type, fn) {
      if (!ctxListeners.has(type)) ctxListeners.set(type, new Set());
      ctxListeners.get(type)!.add(fn);
    },
    removeEventListener(type, fn) {
      ctxListeners.get(type)?.delete(fn);
    },
    async resume() {
      resumed = true;
      resumeCount += 1;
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
    ctxListeners,
    voiceEq,
    comp,
    gain,
    connections,
    rampedParams,
    directValueSets,
    wasResumed: () => resumed,
    getResumeCount: () => resumeCount,
    wasClosed: () => closed,
  };
}

test('VideoAudioEnhancer stays lazy when off, applies night preset smoothly, true-bypasses when off, and recovers iOS interrupted state on play', () => {
  let created = 0;
  const mock = makeMockAudioContext();
  const enhancer = new VideoAudioEnhancer(() => {
    created += 1;
    return mock.ctx;
  });

  const videoListeners = new Map<string, Set<() => void>>();
  const fakeVideo = {
    addEventListener(ev: string, fn: () => void) {
      if (!videoListeners.has(ev)) videoListeners.set(ev, new Set());
      videoListeners.get(ev)!.add(fn);
    },
    removeEventListener(ev: string, fn: () => void) {
      videoListeners.get(ev)?.delete(fn);
    },
  } as unknown as HTMLMediaElement;

  // Off before ever enabling does NOT construct an AudioContext.
  assert.equal(enhancer.apply(fakeVideo, 'off'), true);
  assert.equal(created, 0);

  // Enabling night mode wires src->eq->comp->gain->dest, ramps params, and resumes AudioContext.
  assert.equal(enhancer.apply(fakeVideo, 'night'), true);
  assert.equal(created, 1);
  assert.deepEqual(mock.connections, ['src->eq', 'eq->comp', 'comp->gain', 'gain->dest']);
  assert.equal(mock.voiceEq.type, 'peaking');
  assert.equal(mock.voiceEq.gain.value, NIGHT_AUDIO_PRESET.voiceGainDb);
  assert.equal(mock.comp.ratio.value, NIGHT_AUDIO_PRESET.compRatio);
  assert.equal(mock.gain.gain.value, NIGHT_AUDIO_PRESET.makeupGain);
  assert.equal(mock.wasResumed(), true);
  assert.ok(mock.rampedParams.some((p) => p.name === 'makeup' && p.target === NIGHT_AUDIO_PRESET.makeupGain));
  assert.equal(mock.directValueSets.length, 0, 'setTargetAtTime must not be overridden by immediate param.value assignment');

  // Turning back off rewires true bypass src->dest to avoid DynamicsCompressor lookahead/DSP overhead.
  assert.equal(enhancer.apply(fakeVideo, 'off'), true);
  assert.equal(created, 1);
  assert.equal(mock.connections[mock.connections.length - 1], 'src->dest');
  assert.equal(mock.voiceEq.gain.value, BYPASS_AUDIO_PRESET.voiceGainDb);
  assert.equal(mock.comp.ratio.value, BYPASS_AUDIO_PRESET.compRatio);
  assert.equal(mock.gain.gain.value, BYPASS_AUDIO_PRESET.makeupGain);

  // Turning back on rewires src->eq without rebuilding AudioContext.
  assert.equal(enhancer.apply(fakeVideo, 'night'), true);
  assert.equal(mock.connections[mock.connections.length - 1], 'src->eq');

  // iOS Safari 'interrupted' state resumes automatically when <video> fires 'play'
  // or when AudioContext fires 'statechange' during active playback.
  (fakeVideo as unknown as { paused: boolean; ended: boolean }).paused = false;
  (fakeVideo as unknown as { paused: boolean; ended: boolean }).ended = false;
  mock.ctx.state = 'interrupted';
  const beforeResumes = mock.getResumeCount();
  for (const fn of videoListeners.get('play') ?? []) fn();
  assert.equal(mock.getResumeCount(), beforeResumes + 1);
  assert.equal(mock.ctx.state, 'running');

  mock.ctx.state = 'interrupted';
  for (const fn of mock.ctxListeners.get('statechange') ?? []) fn();
  assert.equal(mock.getResumeCount(), beforeResumes + 2);
  assert.equal(mock.ctx.state, 'running');

  enhancer.destroy();
  assert.equal(mock.wasClosed(), true);
  assert.equal(videoListeners.get('play')?.size ?? 0, 0);
  assert.equal(mock.ctxListeners.get('statechange')?.size ?? 0, 0);
});
