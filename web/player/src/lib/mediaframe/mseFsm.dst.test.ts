import test from 'node:test';
import assert from 'node:assert/strict';
import {
  assertMseFsmInvariants,
  createInitialMseFsmState,
  isTerminalPhase,
  MSE_DEFAULT_RAPID_SEEK_DEBOUNCE_MS,
  MSE_RAPID_SEEK_BURST_WINDOW_MS,
  transitionMseFsm,
  type MseFsmEffect,
  type MseFsmEvent,
  type MseFsmState,
  type TrackKind,
} from './mseFsm.ts';

function step(
  state: MseFsmState,
  event: MseFsmEvent,
): { readonly state: MseFsmState; readonly effects: MseFsmEffect[] } {
  const result = transitionMseFsm(state, event);
  assertMseFsmInvariants(result.state);
  assert.ok(
    result.state.epoch >= state.epoch,
    `epoch regressed from ${state.epoch} to ${result.state.epoch} on ${event.type}`,
  );
  return result;
}

function bootDualTrack(startSec = 0): MseFsmState {
  let state = createInitialMseFsmState({
    hasVideo: true,
    hasAudio: true,
    startSec,
    initialVideoVariantIdx: 0,
    initialAudioTrackIdx: 1,
  });
  assertMseFsmInvariants(state);
  state = step(state, { type: 'START' }).state;
  state = step(state, { type: 'SOURCE_OPEN' }).state;
  return state;
}

test('lifecycle boot emits ATTACH_MEDIA_SOURCE, initial track pumps, and NOTIFY_READY strictly once', () => {
  const init = createInitialMseFsmState({
    hasVideo: true,
    hasAudio: true,
    startSec: 12.5,
    initialVideoVariantIdx: 0,
    initialAudioTrackIdx: 2,
  });
  assertMseFsmInvariants(init);
  assert.equal(init.phase, 'idle');

  const s1 = step(init, { type: 'START' });
  assert.equal(s1.state.phase, 'opening');
  assert.deepEqual(s1.effects, [{ type: 'ATTACH_MEDIA_SOURCE' }]);

  // Duplicate START is a pure no-op.
  const dupStart = step(s1.state, { type: 'START' });
  assert.equal(dupStart.state, s1.state);
  assert.deepEqual(dupStart.effects, []);

  const s2 = step(s1.state, { type: 'SOURCE_OPEN' });
  assert.equal(s2.state.phase, 'ready');
  assert.equal(s2.state.epoch, 1);
  assert.equal(s2.state.readyNotified, true);
  assert.equal(s2.state.tracks.video.phase, 'pumping');
  assert.equal(s2.state.tracks.audio.phase, 'pumping');
  assert.deepEqual(
    s2.effects.map((e) => e.type),
    [
      'START_TRACK_PUMP',
      'START_TRACK_PUMP',
      'NOTIFY_VIDEO_VARIANT_CHANGED',
      'NOTIFY_READY',
    ],
  );

  // Duplicate SOURCE_OPEN is a pure no-op and never re-emits NOTIFY_READY.
  const dupOpen = step(s2.state, { type: 'SOURCE_OPEN' });
  assert.equal(dupOpen.state, s2.state);
  assert.deepEqual(dupOpen.effects, []);

  // Config with zero enabled tracks falls back cleanly on START.
  const empty = createInitialMseFsmState({ hasVideo: false, hasAudio: false });
  const emptyRes = step(empty, { type: 'START' });
  assert.equal(emptyRes.state.phase, 'fallback');
  assert.equal(emptyRes.state.fallbackReason, 'no_enabled_tracks');
  assert.deepEqual(
    emptyRes.effects.map((e) => e.type),
    ['TEARDOWN_RESOURCES', 'NOTIFY_FALLBACK'],
  );
});

test('isolated unbuffered seek and buffered seek commit immediately (0ms); rapid unbuffered burst coalesces into one timer commit', () => {
  let state = bootDualTrack(0);

  // 1. Buffered seek commits immediately with zero buffer reset and zero debounce timer.
  const bufSeek = step(state, {
    type: 'SEEK_REQUESTED',
    targetSec: 3.5,
    nowMs: 1000,
    buffered: true,
  });
  assert.equal(bufSeek.state.phase, 'ready');
  assert.equal(bufSeek.state.seek.pendingSec, null);
  assert.deepEqual(bufSeek.effects, [
    { type: 'VERIFY_BUFFERED_SUPPLY', targetSec: 3.5 },
  ]);
  state = bufSeek.state;

  // 2. Isolated unbuffered seek commits synchronously (0ms).
  const isoSeek = step(state, {
    type: 'SEEK_REQUESTED',
    targetSec: 100,
    nowMs: 1000,
    buffered: false,
    debounceMs: MSE_DEFAULT_RAPID_SEEK_DEBOUNCE_MS,
  });
  assert.equal(isoSeek.state.phase, 'seeking');
  assert.equal(isoSeek.state.seek.pendingSec, null);
  assert.equal(isoSeek.state.epoch, 2);
  assert.deepEqual(
    isoSeek.effects.map((e) => e.type),
    ['ABORT_ACTIVE_PUMPS', 'RESET_BUFFERS_AND_SEEK', 'START_TRACK_PUMP', 'START_TRACK_PUMP'],
  );
  state = isoSeek.state;

  // 3. Rapid burst inside 320ms window (matching DOUBLE_TAP_WINDOW_MS=270ms) aborts immediately and coalesces onto 180s.
  assert.equal(MSE_RAPID_SEEK_BURST_WINDOW_MS, 320);
  assert.equal(MSE_DEFAULT_RAPID_SEEK_DEBOUNCE_MS, 120);
  const rapid1 = step(state, {
    type: 'SEEK_REQUESTED',
    targetSec: 130,
    nowMs: 1000 + 270,
    buffered: false,
    debounceMs: MSE_DEFAULT_RAPID_SEEK_DEBOUNCE_MS,
  });
  assert.equal(rapid1.state.phase, 'seeking');
  assert.equal(rapid1.state.seek.pendingSec, 130);
  assert.deepEqual(
    rapid1.effects.map((e) => e.type),
    ['ABORT_ACTIVE_PUMPS', 'SCHEDULE_SEEK_TIMER'],
  );
  const timerEff = rapid1.effects.find((e) => e.type === 'SCHEDULE_SEEK_TIMER');
  assert.equal(timerEff?.delayMs, 120);
  const firstIntentId = rapid1.state.seek.intentId;

  const rapid2 = step(rapid1.state, {
    type: 'SEEK_REQUESTED',
    targetSec: 180,
    nowMs: 1320,
    buffered: false,
    debounceMs: MSE_DEFAULT_RAPID_SEEK_DEBOUNCE_MS,
  });
  assert.equal(rapid2.state.seek.pendingSec, 180);
  assert.ok(rapid2.state.seek.intentId > firstIntentId);
  assert.equal(rapid2.state.tracks, rapid1.state.tracks);
  assert.equal(rapid2.state.epoch, rapid1.state.epoch);
  assert.deepEqual(rapid2.effects.map((e) => e.type), ['CLEAR_SEEK_TIMER', 'SCHEDULE_SEEK_TIMER']);

  // A stale timer is ignored even though both intents share the same pump epochs.
  const staleTimer = step(rapid2.state, {
    type: 'SEEK_TIMER_FIRED',
    intentId: firstIntentId,
    nowMs: 1140,
  });
  assert.equal(staleTimer.state, rapid2.state);
  assert.deepEqual(staleTimer.effects, []);

  // Live timer fires and commits ONCE onto 180s.
  const committed = step(rapid2.state, {
    type: 'SEEK_TIMER_FIRED',
    intentId: rapid2.state.seek.intentId,
    nowMs: 1170,
  });
  assert.equal(committed.state.phase, 'seeking');
  assert.equal(committed.state.seek.pendingSec, null);
  const pumpEffects = committed.effects.filter((e) => e.type === 'START_TRACK_PUMP');
  assert.equal(pumpEffects.length, 2);
  for (const eff of pumpEffects) {
    assert.equal(eff.startSec, 180);
    assert.equal(eff.epoch, committed.state.epoch);
  }
});

test('buffered seek during pending rapid burst cancels timer and stale timer after destroy/fallback is ignored', () => {
  let state = bootDualTrack(0);

  // Isolated commit at t=1000, then rapid burst at t=1020.
  state = step(state, {
    type: 'SEEK_REQUESTED',
    targetSec: 200,
    nowMs: 1000,
    buffered: false,
  }).state;
  const debounced = step(state, {
    type: 'SEEK_REQUESTED',
    targetSec: 260,
    nowMs: 1020,
    buffered: false,
  });
  const pendingIntentId = debounced.state.seek.intentId;
  assert.equal(debounced.state.seek.pendingSec, 260);

  // Buffered seek cancels the pending intent without changing pump epochs.
  const bufCancel = step(debounced.state, {
    type: 'SEEK_REQUESTED',
    targetSec: 1.5,
    nowMs: 1040,
    buffered: true,
  });
  assert.equal(bufCancel.state.seek.pendingSec, null);
  assert.equal(bufCancel.state.phase, 'ready');
  assert.ok(bufCancel.state.seek.intentId > pendingIntentId);
  assert.equal(bufCancel.state.epoch, debounced.state.epoch);
  assert.deepEqual(bufCancel.effects, [
    { type: 'CLEAR_SEEK_TIMER' },
    { type: 'VERIFY_BUFFERED_SUPPLY', targetSec: 1.5 },
  ]);

  // Late timer callback from cancelled burst is ignored.
  const lateAfterCancel = step(bufCancel.state, {
    type: 'SEEK_TIMER_FIRED',
    intentId: pendingIntentId,
  });
  assert.deepEqual(lateAfterCancel.effects, []);

  // Debounced target becoming buffered before timer expires emits VERIFY_BUFFERED_SUPPLY (no reset).
  state = step(bufCancel.state, {
    type: 'SEEK_REQUESTED',
    targetSec: 300,
    nowMs: 2000,
    buffered: false,
  }).state;
  const debounced2 = step(state, {
    type: 'SEEK_REQUESTED',
    targetSec: 340,
    nowMs: 2030,
    buffered: false,
  });
  const timerBuf = step(debounced2.state, {
    type: 'SEEK_TIMER_FIRED',
    intentId: debounced2.state.seek.intentId,
    buffered: true,
    nowMs: 2090,
  });
  assert.equal(timerBuf.state.phase, 'ready');
  assert.deepEqual(timerBuf.effects, [
    { type: 'VERIFY_BUFFERED_SUPPLY', targetSec: 340 },
  ]);

  // Stale timer after DESTROY and FALLBACK_TRIGGERED produces zero effects.
  const debounced3 = step(
    step(timerBuf.state, {
      type: 'SEEK_REQUESTED',
      targetSec: 400,
      nowMs: 3000,
      buffered: false,
    }).state,
    {
      type: 'SEEK_REQUESTED',
      targetSec: 440,
      nowMs: 3020,
      buffered: false,
    },
  );
  const terminalIntentId = debounced3.state.seek.intentId;
  const destroyed = step(debounced3.state, { type: 'DESTROY' });
  assert.ok(destroyed.effects.some((e) => e.type === 'CLEAR_SEEK_TIMER'));
  assert.deepEqual(
    step(destroyed.state, { type: 'SEEK_TIMER_FIRED', intentId: terminalIntentId }).effects,
    [],
  );

  const fallback = step(debounced3.state, {
    type: 'FALLBACK_TRIGGERED',
    reason: 'http_422',
  });
  assert.ok(fallback.effects.some((e) => e.type === 'CLEAR_SEEK_TIMER'));
  assert.deepEqual(
    step(fallback.state, { type: 'SEEK_TIMER_FIRED', intentId: terminalIntentId }).effects,
    [],
  );
});

test('seek racing with in-flight ABR video variant switch & audio track switch queues cleanly and never double-pumps', () => {
  // 1. Switches queued during opening apply cleanly on SOURCE_OPEN without double-pumping.
  let opening = createInitialMseFsmState({
    hasVideo: true,
    hasAudio: true,
    startSec: 5,
    initialVideoVariantIdx: 0,
    initialAudioTrackIdx: 0,
  });
  opening = step(opening, { type: 'START' }).state;
  opening = step(opening, { type: 'SWITCH_VIDEO_VARIANT', variantIdx: 2 }).state;
  opening = step(opening, { type: 'SWITCH_AUDIO_TRACK', audioTrackIdx: 3 }).state;
  assert.equal(opening.pendingVideoVariantIdx, 2);
  assert.equal(opening.pendingAudioTrackIdx, 3);
  const opened = step(opening, { type: 'SOURCE_OPEN' });
  assert.equal(opened.state.activeVideoVariantIdx, 2);
  assert.equal(opened.state.activeAudioTrackIdx, 3);
  assert.equal(opened.state.pendingVideoVariantIdx, null);
  assert.equal(opened.state.pendingAudioTrackIdx, null);
  assert.equal(
    opened.effects.filter((e) => e.type === 'START_TRACK_PUMP').length,
    2,
    'exactly one initial pump per track',
  );

  // 2. Video switch in ready leaves audio track epoch untouched; concurrent audio switch queues until video settles.
  let state = opened.state;
  state = step(state, {
    type: 'TRACK_INIT_APPENDED',
    track: 'video',
    epoch: state.tracks.video.epoch,
  }).state;
  state = step(state, {
    type: 'TRACK_INIT_APPENDED',
    track: 'audio',
    epoch: state.tracks.audio.epoch,
  }).state;
  const audioEpochBeforeVideoSwitch = state.tracks.audio.epoch;

  const vidSwitch = step(state, {
    type: 'SWITCH_VIDEO_VARIANT',
    variantIdx: 1,
    currentTimeSec: 10,
  });
  assert.equal(vidSwitch.state.phase, 'switching');
  assert.equal(vidSwitch.state.activeVideoVariantIdx, 1);
  assert.equal(vidSwitch.state.tracks.audio.epoch, audioEpochBeforeVideoSwitch);
  assert.equal(
    vidSwitch.effects.filter((e) => e.type === 'START_TRACK_PUMP').length,
    1,
  );

  // Queue another video switch + an audio switch while video switch is in-flight.
  const q1 = step(vidSwitch.state, {
    type: 'SWITCH_VIDEO_VARIANT',
    variantIdx: 0,
    currentTimeSec: 10.5,
  });
  assert.deepEqual(q1.effects, []);
  assert.equal(q1.state.pendingVideoVariantIdx, 0);

  const q2 = step(q1.state, {
    type: 'SWITCH_AUDIO_TRACK',
    audioTrackIdx: 1,
    currentTimeSec: 10.5,
  });
  assert.deepEqual(q2.effects, []);
  assert.equal(q2.state.pendingAudioTrackIdx, 1);

  // When video switch appends init, FSM drains pending video switch first (no double pump!).
  const drainedVid = step(q2.state, {
    type: 'TRACK_INIT_APPENDED',
    track: 'video',
    epoch: q2.state.tracks.video.epoch,
  });
  assert.equal(drainedVid.state.phase, 'switching');
  assert.equal(drainedVid.state.activeVideoVariantIdx, 0);
  assert.equal(drainedVid.state.pendingVideoVariantIdx, null);
  assert.equal(drainedVid.state.pendingAudioTrackIdx, 1);
  assert.equal(
    drainedVid.effects.filter((e) => e.type === 'START_TRACK_PUMP').length,
    1,
  );

  // When that video switch appends init, FSM drains pending audio switch next.
  const drainedAudio = step(drainedVid.state, {
    type: 'TRACK_INIT_APPENDED',
    track: 'video',
    epoch: drainedVid.state.tracks.video.epoch,
  });
  assert.equal(drainedAudio.state.phase, 'switching');
  assert.equal(drainedAudio.state.activeAudioTrackIdx, 1);
  assert.equal(drainedAudio.state.pendingAudioTrackIdx, null);
  assert.equal(
    drainedAudio.effects.filter((e) => e.type === 'START_TRACK_PUMP').length,
    1,
  );

  // Audio switch settles -> back to ready!
  const settled = step(drainedAudio.state, {
    type: 'TRACK_INIT_APPENDED',
    track: 'audio',
    epoch: drainedAudio.state.tracks.audio.epoch,
  });
  assert.equal(settled.state.phase, 'ready');
  assert.deepEqual(settled.effects, []);

  // 3. Rapid seek debouncing with queued video+audio switches merges BOTH into a single seek commit!
  const sIso = step(settled.state, {
    type: 'SEEK_REQUESTED',
    targetSec: 50,
    nowMs: 5000,
    buffered: false,
  }).state;
  let sBurst = step(sIso, {
    type: 'SEEK_REQUESTED',
    targetSec: 90,
    nowMs: 5025,
    buffered: false,
  }).state;
  sBurst = step(sBurst, { type: 'SWITCH_VIDEO_VARIANT', variantIdx: 2 }).state;
  sBurst = step(sBurst, { type: 'SWITCH_AUDIO_TRACK', audioTrackIdx: 4 }).state;
  const merged = step(sBurst, {
    type: 'SEEK_TIMER_FIRED',
    intentId: sBurst.seek.intentId,
    nowMs: 5090,
  });
  assert.equal(merged.state.activeVideoVariantIdx, 2);
  assert.equal(merged.state.activeAudioTrackIdx, 4);
  assert.equal(merged.state.pendingVideoVariantIdx, null);
  assert.equal(merged.state.pendingAudioTrackIdx, null);
  assert.equal(
    merged.effects.filter((e) => e.type === 'START_TRACK_PUMP').length,
    2,
    'merged seek+switches starts exactly one video pump and one audio pump',
  );
  assert.ok(merged.effects.some((e) => e.type === 'NOTIFY_VIDEO_VARIANT_CHANGED'));
  assert.ok(merged.effects.some((e) => e.type === 'NOTIFY_AUDIO_TRACK_CHANGED'));

  // 4. Re-selecting the active index cancels a queued pending switch cleanly.
  let sCancel = step(merged.state, {
    type: 'SWITCH_VIDEO_VARIANT',
    variantIdx: 0,
  }).state;
  assert.equal(sCancel.pendingVideoVariantIdx, 0);
  const cancelled = step(sCancel, {
    type: 'SWITCH_VIDEO_VARIANT',
    variantIdx: 2,
  });
  assert.equal(cancelled.state.pendingVideoVariantIdx, null);
  assert.deepEqual(cancelled.effects, []);

  // 5. Unbuffered seek mid-switch supersedes the switch and drops late switch callbacks.
  let readyAgain = step(cancelled.state, {
    type: 'TRACK_INIT_APPENDED',
    track: 'video',
    epoch: cancelled.state.tracks.video.epoch,
  }).state;
  readyAgain = step(readyAgain, {
    type: 'TRACK_INIT_APPENDED',
    track: 'audio',
    epoch: readyAgain.tracks.audio.epoch,
  }).state;
  const switching = step(readyAgain, {
    type: 'SWITCH_VIDEO_VARIANT',
    variantIdx: 1,
    currentTimeSec: 95,
  }).state;
  const oldSwitchEpoch = switching.tracks.video.epoch;
  const superseded = step(switching, {
    type: 'SEEK_REQUESTED',
    targetSec: 210,
    nowMs: 6000,
    buffered: false,
  });
  assert.equal(superseded.state.phase, 'seeking');
  assert.ok(superseded.state.tracks.video.epoch > oldSwitchEpoch);
  assert.deepEqual(
    step(superseded.state, {
      type: 'TRACK_INIT_APPENDED',
      track: 'video',
      epoch: oldSwitchEpoch,
    }).effects,
    [],
  );
});

test('immediate seek cancels a queued timer without suppressing a later debounced seek', () => {
  const first = step(bootDualTrack(), {
    type: 'SEEK_REQUESTED', targetSec: 100, nowMs: 1000, buffered: false,
  }).state;
  const pending = step(first, {
    type: 'SEEK_REQUESTED', targetSec: 140, nowMs: 1020, buffered: false,
  }).state;
  assert.equal(pending.seek.pendingSec, 140);

  const immediate = step(pending, {
    type: 'SEEK_REQUESTED', targetSec: 180, nowMs: 1040, buffered: false, debounceMs: 0,
  });
  assert.equal(immediate.effects[0]?.type, 'CLEAR_SEEK_TIMER');
  assert.equal(immediate.state.seek.pendingSec, null);
  const immediateReset = immediate.effects.find((effect) => effect.type === 'RESET_BUFFERS_AND_SEEK');
  assert.equal(immediateReset?.targetSec, 180);

  const later = step(immediate.state, {
    type: 'SEEK_REQUESTED', targetSec: 200, nowMs: 1060, buffered: false,
  }).state;
  const stale = step(later, { type: 'SEEK_TIMER_FIRED', intentId: pending.seek.intentId });
  assert.equal(stale.state, later);
  const committed = step(later, { type: 'SEEK_TIMER_FIRED', intentId: later.seek.intentId });
  const laterReset = committed.effects.find((effect) => effect.type === 'RESET_BUFFERS_AND_SEEK');
  assert.equal(laterReset?.targetSec, 200);
});

test('forward eviction abort and single-track resume preserve sibling epoch and respect active seek debounce', () => {
  let state = bootDualTrack(0);
  const initialAudioEpoch = state.tracks.audio.epoch;

  // Video eviction aborts only video; audio stays pumping at its original epoch.
  const evicted = step(state, { type: 'TRACK_ABORT_FOR_EVICTION', track: 'video' });
  assert.equal(evicted.state.tracks.video.phase, 'idle');
  assert.equal(evicted.state.tracks.audio.phase, 'pumping');
  assert.equal(evicted.state.tracks.audio.epoch, initialAudioEpoch);
  assert.deepEqual(evicted.effects, [
    { type: 'ABORT_ACTIVE_PUMPS', epoch: evicted.state.epoch, tracks: ['video'] },
  ]);

  // Rewind resumes only video without touching audio.
  const rewound = step(evicted.state, {
    type: 'TRACK_RESUME',
    track: 'video',
    startSec: 14,
    mode: 'rewind',
  });
  assert.equal(rewound.state.tracks.video.phase, 'pumping');
  assert.equal(rewound.state.tracks.audio.epoch, initialAudioEpoch);
  assert.deepEqual(
    rewound.effects.map((e) => e.type),
    ['ABORT_ACTIVE_PUMPS', 'START_TRACK_PUMP'],
  );

  // TRACK_RESUME is ignored while a rapid seek debounce timer is active.
  let s = step(rewound.state, {
    type: 'SEEK_REQUESTED',
    targetSec: 100,
    nowMs: 1000,
    buffered: false,
  }).state;
  s = step(s, {
    type: 'SEEK_REQUESTED',
    targetSec: 140,
    nowMs: 1020,
    buffered: false,
  }).state;
  assert.equal(s.seek.pendingSec, 140);
  const ignoredResume = step(s, {
    type: 'TRACK_RESUME',
    track: 'video',
    startSec: 12,
    mode: 'resume',
  });
  assert.equal(ignoredResume.state, s);
  assert.deepEqual(ignoredResume.effects, []);
});

test('quota eviction fences only its track while the latest seek and queued switches survive', () => {
  const initial = step(bootDualTrack(), {
    type: 'SEEK_REQUESTED',
    targetSec: 180,
    nowMs: 1000,
    buffered: false,
  }).state;
  const intermediate = step(initial, {
    type: 'SEEK_REQUESTED',
    targetSec: 140,
    nowMs: 1020,
    buffered: false,
  });
  const latest = step(intermediate.state, {
    type: 'SEEK_REQUESTED',
    targetSec: 100,
    nowMs: 1040,
    buffered: false,
  });
  const timer = latest.effects.find((effect) => effect.type === 'SCHEDULE_SEEK_TIMER');
  assert.ok(timer);

  // A queued append can hit quota even after the seek aborted both pumps.
  const evicted = step(latest.state, { type: 'TRACK_ABORT_FOR_EVICTION', track: 'video' });
  assert.ok(evicted.state.tracks.video.epoch > latest.state.tracks.video.epoch);
  assert.equal(evicted.state.tracks.audio, latest.state.tracks.audio);
  assert.equal(evicted.state.seek, latest.state.seek);
  const oldProgress = step(evicted.state, {
    type: 'TRACK_PROGRESS',
    track: 'video',
    epoch: latest.state.tracks.video.epoch,
    supplyCursorSec: 160,
  });
  assert.equal(oldProgress.state, evicted.state);
  const rewind = step(evicted.state, {
    type: 'TRACK_RESUME',
    track: 'video',
    startSec: 106,
    mode: 'rewind',
  });
  assert.deepEqual(rewind.effects, []);
  const videoSwitch = step(rewind.state, { type: 'SWITCH_VIDEO_VARIANT', variantIdx: 2 });
  const audioSwitch = step(videoSwitch.state, { type: 'SWITCH_AUDIO_TRACK', audioTrackIdx: 3 });
  assert.deepEqual([...videoSwitch.effects, ...audioSwitch.effects], []);
  const stale = step(audioSwitch.state, {
    type: 'SEEK_TIMER_FIRED',
    intentId: intermediate.state.seek.intentId,
    nowMs: 1080,
  });
  assert.equal(stale.state, audioSwitch.state);
  assert.deepEqual(stale.effects, []);

  const committed = step(stale.state, {
    type: 'SEEK_TIMER_FIRED',
    intentId: timer.intentId,
    nowMs: 1100,
  });
  assert.equal(committed.state.seek.pendingSec, null);
  const reset = committed.effects.find((effect) => effect.type === 'RESET_BUFFERS_AND_SEEK');
  assert.equal(reset?.targetSec, 100);
  assert.equal(reset?.intentId, timer.intentId);
  const pumps = committed.effects.filter((effect) => effect.type === 'START_TRACK_PUMP');
  assert.deepEqual(
    pumps.map(({ track, startSec, variantIdx, audioTrackIdx }) => [track, startSec, variantIdx ?? audioTrackIdx]),
    [['video', 100, 2], ['audio', 100, 3]],
  );
});

test('late TRACK_EOS, TRACK_ERROR, TRACK_PROGRESS, and TRACK_INIT_APPENDED from superseded epochs are strictly ignored', () => {
  let state = bootDualTrack(0);
  const oldEpoch = state.epoch;
  assert.equal(oldEpoch, 1);

  // Unbuffered seek advances epoch to 2.
  state = step(state, {
    type: 'SEEK_REQUESTED',
    targetSec: 42,
    nowMs: 1000,
    buffered: false,
  }).state;
  assert.equal(state.epoch, 2);

  const staleEvents: MseFsmEvent[] = [
    { type: 'TRACK_INIT_APPENDED', track: 'video', epoch: oldEpoch },
    { type: 'TRACK_INIT_APPENDED', track: 'audio', epoch: oldEpoch },
    { type: 'TRACK_PROGRESS', track: 'video', epoch: oldEpoch, supplyCursorSec: 99 },
    { type: 'TRACK_EOS', track: 'video', epoch: oldEpoch },
    { type: 'TRACK_EOS', track: 'audio', epoch: oldEpoch },
    { type: 'TRACK_QUEUE_IDLE', track: 'video', epoch: oldEpoch, queueIdle: true },
    {
      type: 'TRACK_ERROR',
      track: 'video',
      epoch: oldEpoch,
      recoverable: false,
      fallbackReason: 'stale_404',
    },
    {
      type: 'TRACK_ERROR',
      track: 'audio',
      epoch: 999,
      recoverable: false,
      fallbackReason: 'future_epoch_error',
    },
  ];

  for (const ev of staleEvents) {
    const res = step(state, ev);
    assert.equal(res.state, state, `stale event ${ev.type} must not mutate state`);
    assert.deepEqual(res.effects, [], `stale event ${ev.type} must emit zero effects`);
  }
});

test('FINALIZE_END_OF_STREAM fires only when all enabled tracks reach eos+idle and backward seek reopens cleanly', () => {
  let state = bootDualTrack(0);

  // Video EOS alone does not finalize EOS.
  const vEos = step(state, {
    type: 'TRACK_EOS',
    track: 'video',
    epoch: state.tracks.video.epoch,
    queueIdle: true,
  });
  assert.equal(vEos.state.phase, 'ready');
  assert.equal(vEos.state.endOfStreamSignaled, false);
  assert.deepEqual(vEos.effects, []);

  // Audio EOS while SourceBuffer queue is still updating waits for TRACK_QUEUE_IDLE.
  const aEosBusy = step(vEos.state, {
    type: 'TRACK_EOS',
    track: 'audio',
    epoch: vEos.state.tracks.audio.epoch,
    queueIdle: false,
  });
  assert.equal(aEosBusy.state.phase, 'ready');
  assert.equal(aEosBusy.state.endOfStreamSignaled, false);
  assert.deepEqual(aEosBusy.effects, []);

  // Once audio queue drains to idle, FINALIZE_END_OF_STREAM fires once.
  const aIdle = step(aEosBusy.state, {
    type: 'TRACK_QUEUE_IDLE',
    track: 'audio',
    epoch: aEosBusy.state.tracks.audio.epoch,
    queueIdle: true,
  });
  assert.equal(aIdle.state.phase, 'ended');
  assert.equal(aIdle.state.endOfStreamSignaled, true);
  assert.deepEqual(aIdle.effects, [{ type: 'FINALIZE_END_OF_STREAM' }]);

  // Backward unbuffered seek reopens MediaSource cleanly with endOfStreamSignaled = false.
  const reopen = step(aIdle.state, {
    type: 'SEEK_REQUESTED',
    targetSec: 12,
    nowMs: 10_000,
    buffered: false,
  });
  assert.equal(reopen.state.phase, 'seeking');
  assert.equal(reopen.state.endOfStreamSignaled, false);
  assert.equal(reopen.state.tracks.video.phase, 'pumping');
  assert.equal(reopen.state.tracks.audio.phase, 'pumping');

  // Re-finishing both tracks emits FINALIZE_END_OF_STREAM again.
  let s = step(reopen.state, {
    type: 'TRACK_EOS',
    track: 'video',
    epoch: reopen.state.tracks.video.epoch,
  }).state;
  const endedAgain = step(s, {
    type: 'TRACK_EOS',
    track: 'audio',
    epoch: s.tracks.audio.epoch,
  });
  assert.equal(endedAgain.state.phase, 'ended');
  assert.equal(endedAgain.state.endOfStreamSignaled, true);
  assert.deepEqual(endedAgain.effects, [{ type: 'FINALIZE_END_OF_STREAM' }]);
});

test('error routing distinguishes fallback vs fatal error and terminal fallback/destroyed states are strictly absorbing', () => {
  // 1. Pre-playback fatal track error -> fallback with TEARDOWN_RESOURCES before NOTIFY_FALLBACK.
  const prePlay = bootDualTrack(0);
  const fbRes = step(prePlay, {
    type: 'TRACK_ERROR',
    track: 'video',
    epoch: prePlay.tracks.video.epoch,
    recoverable: false,
    fallbackReason: 'init_failed',
    detail: { httpStatus: 500 },
  });
  assert.equal(fbRes.state.phase, 'fallback');
  assert.equal(fbRes.state.fallbackReason, 'init_failed');
  assert.ok(
    fbRes.effects.findIndex((e) => e.type === 'TEARDOWN_RESOURCES') <
      fbRes.effects.findIndex((e) => e.type === 'NOTIFY_FALLBACK'),
  );

  // 2. Post-playback HTTP 422 still triggers fallback, whereas post-playback 404 surfaces fatal error -> destroyed.
  let playing = step(bootDualTrack(0), { type: 'PLAYING' }).state;
  const recov = step(playing, {
    type: 'TRACK_ERROR',
    track: 'video',
    epoch: playing.tracks.video.epoch,
    recoverable: true,
    fallbackReason: 'transient_retry',
  });
  assert.equal(recov.state, playing);
  assert.deepEqual(recov.effects, []);

  const fb422 = step(playing, {
    type: 'TRACK_ERROR',
    track: 'audio',
    epoch: playing.tracks.audio.epoch,
    recoverable: false,
    fallbackReason: 'force_transcode',
    detail: { httpStatus: 422 },
  });
  assert.equal(fb422.state.phase, 'fallback');

  const fatal404 = step(playing, {
    type: 'TRACK_ERROR',
    track: 'video',
    epoch: playing.tracks.video.epoch,
    recoverable: false,
    fallbackReason: 'CMAF segment HTTP 404',
    detail: { httpStatus: 404 },
  });
  assert.equal(fatal404.state.phase, 'destroyed');
  assert.ok(
    fatal404.effects.findIndex((e) => e.type === 'TEARDOWN_RESOURCES') <
      fatal404.effects.findIndex((e) => e.type === 'NOTIFY_ERROR'),
  );

  // 3. Strictly absorbing check across EVERY event type for both 'fallback' and 'destroyed'.
  const allEvents: MseFsmEvent[] = [
    { type: 'START' },
    { type: 'SOURCE_OPEN' },
    { type: 'PLAYING' },
    { type: 'SEEK_REQUESTED', targetSec: 10, nowMs: 5000, buffered: false },
    { type: 'SEEK_REQUESTED', targetSec: 2, nowMs: 5050, buffered: true },
    { type: 'SEEK_TIMER_FIRED', intentId: fbRes.state.seek.intentId, nowMs: 5110 },
    { type: 'SWITCH_VIDEO_VARIANT', variantIdx: 1, currentTimeSec: 10 },
    { type: 'SWITCH_AUDIO_TRACK', audioTrackIdx: 2, currentTimeSec: 10 },
    { type: 'TRACK_INIT_APPENDED', track: 'video', epoch: fbRes.state.epoch },
    { type: 'TRACK_PROGRESS', track: 'audio', epoch: fbRes.state.epoch, supplyCursorSec: 14 },
    { type: 'TRACK_EOS', track: 'video', epoch: fbRes.state.epoch },
    { type: 'TRACK_QUEUE_IDLE', track: 'audio', epoch: fbRes.state.epoch, queueIdle: true },
    { type: 'TRACK_ABORT_FOR_EVICTION', track: 'video' },
    { type: 'TRACK_RESUME', track: 'video', startSec: 8, mode: 'rewind' },
    {
      type: 'TRACK_ERROR',
      track: 'video',
      epoch: fbRes.state.epoch,
      recoverable: false,
      fallbackReason: 'again',
    },
    { type: 'FALLBACK_TRIGGERED', reason: 'second_fallback' },
    { type: 'FATAL_ERROR', message: 'second_error' },
    { type: 'DESTROY' },
  ];

  for (const terminalState of [fbRes.state, fatal404.state]) {
    for (const ev of allEvents) {
      const res = step(terminalState, ev);
      assert.equal(
        res.state,
        terminalState,
        `terminal '${terminalState.phase}' must absorb ${ev.type}`,
      );
      assert.deepEqual(
        res.effects,
        [],
        `terminal '${terminalState.phase}' must emit zero effects on ${ev.type}`,
      );
    }
  }
});

// Deterministic Mulberry32 PRNG for reproducible simulation testing.
function createPrng(seed: number): () => number {
  let a = seed >>> 0;
  return () => {
    a = (a + 0x6d2b79f5) >>> 0;
    let t = Math.imul(a ^ (a >>> 15), 1 | a);
    t = (t + Math.imul(t ^ (t >>> 7), 61 | t)) ^ t;
    return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
  };
}

function randInt(rng: () => number, minInclusive: number, maxInclusive: number): number {
  return minInclusive + Math.floor(rng() * (maxInclusive - minInclusive + 1));
}

function pick<T>(rng: () => number, items: readonly T[]): T {
  return items[Math.floor(rng() * items.length)]!;
}

test('DST seeded simulation: 60 seeds x 300 randomized interleaved events (18,000 steps) satisfy all state & effect invariants', () => {
  const SEEDS = 60;
  const STEPS_PER_SEED = 300;
  const startedAt = performance.now();

  let totalSteps = 0;
  let totalSeekCommits = 0;
  let totalSwitches = 0;
  let totalEosFinalized = 0;
  let totalFallbacks = 0;
  let totalDestroys = 0;

  for (let seed = 1; seed <= SEEDS; seed += 1) {
    const rng = createPrng(seed * 0x9e3779b1);

    // Rotate across dual-track (70%), video-only (15%), and audio-only (15%) topologies.
    const topo = seed % 20;
    const hasVideo = topo !== 17 && topo !== 18 && topo !== 19;
    const hasAudio = topo !== 14 && topo !== 15 && topo !== 16;

    let state = createInitialMseFsmState({
      hasVideo,
      hasAudio,
      startSec: randInt(rng, 0, 30),
      initialVideoVariantIdx: 0,
      initialAudioTrackIdx: hasAudio ? 0 : -1,
    });
    assertMseFsmInvariants(state);

    let clockMs = 1000;
    let attachCount = 0;
    let readyCount = 0;
    let teardownCount = 0;
    let fallbackNotifyCount = 0;
    let errorNotifyCount = 0;
    let scheduledIntentId: number | null = null;
    const staleIntentIds: number[] = [];

    for (let stepIdx = 0; stepIdx < STEPS_PER_SEED; stepIdx += 1) {
      clockMs += randInt(rng, 5, 240);
      const trackKind: TrackKind = rng() < 0.5 ? 'video' : 'audio';

      // Pick either live track epoch, stale epoch, or future epoch to exercise epoch gating.
      const liveTrackEpoch = state.tracks[trackKind].epoch;
      const epochRoll = rng();
      const chosenEpoch =
        epochRoll < 0.65
          ? liveTrackEpoch
          : epochRoll < 0.9
            ? Math.max(0, liveTrackEpoch - randInt(rng, 1, 3))
            : state.epoch + randInt(rng, 1, 3);

      let event: MseFsmEvent;

      // Bias early steps toward opening so most of the 300 steps exercise active races;
      // also exercise late terminal absorption once a terminal phase is reached.
      if (state.phase === 'idle' && stepIdx < 4 && rng() < 0.85) {
        event = { type: 'START' };
      } else if (state.phase === 'opening' && stepIdx < 8 && rng() < 0.75) {
        event = { type: 'SOURCE_OPEN' };
      } else {
        const roll = rng();
        if (roll < 0.04) {
          event = { type: 'START' };
        } else if (roll < 0.08) {
          event = { type: 'SOURCE_OPEN' };
        } else if (roll < 0.13) {
          event = { type: 'PLAYING' };
        } else if (roll < 0.30) {
          event = {
            type: 'SEEK_REQUESTED',
            targetSec: randInt(rng, 0, 600) + rng(),
            nowMs: clockMs,
            buffered: rng() < 0.3,
            debounceMs: pick(rng, [0, 30, 60]),
          };
        } else if (roll < 0.41) {
          const activeIntentId: number | null = scheduledIntentId;
          const useLiveTimer = activeIntentId !== null && rng() < 0.75;
          const intentId: number = useLiveTimer
            ? activeIntentId
            : staleIntentIds.length > 0
              ? pick(rng, staleIntentIds)
              : state.seek.intentId + 1;
          event = {
            type: 'SEEK_TIMER_FIRED',
            intentId,
            buffered: rng() < 0.2,
            nowMs: clockMs,
          };
        } else if (roll < 0.51) {
          event = {
            type: 'SWITCH_VIDEO_VARIANT',
            variantIdx: randInt(rng, 0, 3),
            currentTimeSec: randInt(rng, 0, 600),
            isAutoUpgrade: rng() < 0.5,
          };
        } else if (roll < 0.60) {
          event = {
            type: 'SWITCH_AUDIO_TRACK',
            audioTrackIdx: randInt(rng, 0, 3),
            currentTimeSec: randInt(rng, 0, 600),
          };
        } else if (roll < 0.71) {
          event = {
            type: 'TRACK_INIT_APPENDED',
            track: trackKind,
            epoch: chosenEpoch,
          };
        } else if (roll < 0.80) {
          event = {
            type: 'TRACK_PROGRESS',
            track: trackKind,
            epoch: chosenEpoch,
            supplyCursorSec: randInt(rng, 0, 600),
            queueIdle: rng() < 0.5,
          };
        } else if (roll < 0.87) {
          event = {
            type: 'TRACK_EOS',
            track: trackKind,
            epoch: chosenEpoch,
            queueIdle: rng() < 0.7,
          };
        } else if (roll < 0.91) {
          event = {
            type: 'TRACK_QUEUE_IDLE',
            track: trackKind,
            epoch: chosenEpoch,
            queueIdle: rng() < 0.8,
          };
        } else if (roll < 0.94) {
          event = {
            type: 'TRACK_ABORT_FOR_EVICTION',
            track: trackKind,
          };
        } else if (roll < 0.97) {
          event = {
            type: 'TRACK_RESUME',
            track: trackKind,
            startSec: randInt(rng, 0, 600),
            mode: rng() < 0.5 ? 'resume' : 'rewind',
          };
        } else if (roll < 0.992) {
          event = {
            type: 'TRACK_ERROR',
            track: trackKind,
            epoch: chosenEpoch,
            recoverable: rng() < 0.45,
            fallbackReason: `err_${seed}_${stepIdx}`,
            detail: rng() < 0.3 ? { httpStatus: 422 } : { httpStatus: 500 },
            canFallback: rng() < 0.8,
          };
        } else if (roll < 0.996) {
          event = {
            type: 'FALLBACK_TRIGGERED',
            reason: `manual_fallback_${seed}_${stepIdx}`,
          };
        } else {
          event = { type: 'DESTROY' };
        }
      }

      const prevState = state;
      const { state: nextState, effects } = transitionMseFsm(prevState, event);
      totalSteps += 1;

      // 1. State invariants always hold.
      assertMseFsmInvariants(nextState);

      // 2. Only a user seek changes the intent ID; track epochs advance separately.
      const acceptedSeek = event.type === 'SEEK_REQUESTED' &&
        prevState.phase !== 'idle' && prevState.phase !== 'opening' && !isTerminalPhase(prevState.phase);
      assert.equal(nextState.seek.intentId, prevState.seek.intentId + Number(acceptedSeek));
      assert.ok(nextState.epoch >= prevState.epoch);
      assert.ok(nextState.tracks.video.epoch >= prevState.tracks.video.epoch);
      assert.ok(nextState.tracks.audio.epoch >= prevState.tracks.audio.epoch);

      // 3. Terminal phases are strictly absorbing.
      if (isTerminalPhase(prevState.phase)) {
        assert.equal(nextState, prevState);
        assert.equal(effects.length, 0);
        state = nextState;
        continue;
      }

      // 4. Effect-level safety assertions.
      const startedInThisStep = new Set<TrackKind>();
      let sawTeardown = false;

      for (const eff of effects) {
        switch (eff.type) {
          case 'ATTACH_MEDIA_SOURCE':
            attachCount += 1;
            assert.equal(attachCount, 1, 'ATTACH_MEDIA_SOURCE emitted more than once');
            break;

          case 'NOTIFY_READY':
            readyCount += 1;
            assert.equal(readyCount, 1, 'NOTIFY_READY emitted more than once');
            break;

          case 'CLEAR_SEEK_TIMER':
            if (scheduledIntentId !== null) {
              staleIntentIds.push(scheduledIntentId);
              scheduledIntentId = null;
            }
            break;

          case 'SCHEDULE_SEEK_TIMER':
            assert.notEqual(nextState.seek.pendingSec, null);
            assert.equal(eff.intentId, nextState.seek.intentId);
            scheduledIntentId = eff.intentId;
            break;

          case 'RESET_BUFFERS_AND_SEEK':
            totalSeekCommits += 1;
            scheduledIntentId = null;
            assert.equal(eff.intentId, nextState.seek.intentId);
            break;

          case 'START_TRACK_PUMP':
            assert.notEqual(
              nextState.tracks[eff.track].phase,
              'disabled',
              `START_TRACK_PUMP emitted for disabled ${eff.track} track`,
            );
            assert.equal(
              startedInThisStep.has(eff.track),
              false,
              `double-pump detected on ${eff.track} track in single transition (${event.type})`,
            );
            startedInThisStep.add(eff.track);
            assert.equal(
              eff.epoch,
              nextState.tracks[eff.track].epoch,
              `START_TRACK_PUMP epoch mismatch on ${eff.track}`,
            );
            if (eff.mode === 'switch') {
              totalSwitches += 1;
            }
            break;

          case 'FINALIZE_END_OF_STREAM':
            totalEosFinalized += 1;
            assert.equal(prevState.endOfStreamSignaled, false);
            assert.equal(nextState.endOfStreamSignaled, true);
            assert.equal(nextState.phase, 'ended');
            break;

          case 'TEARDOWN_RESOURCES':
            teardownCount += 1;
            sawTeardown = true;
            assert.equal(teardownCount, 1, 'TEARDOWN_RESOURCES emitted more than once');
            break;

          case 'NOTIFY_FALLBACK':
            fallbackNotifyCount += 1;
            totalFallbacks += 1;
            assert.equal(sawTeardown, true, 'NOTIFY_FALLBACK must follow TEARDOWN_RESOURCES');
            assert.equal(fallbackNotifyCount, 1);
            assert.equal(errorNotifyCount, 0);
            break;

          case 'NOTIFY_ERROR':
            errorNotifyCount += 1;
            assert.equal(sawTeardown, true, 'NOTIFY_ERROR must follow TEARDOWN_RESOURCES');
            assert.equal(errorNotifyCount, 1);
            assert.equal(fallbackNotifyCount, 0);
            break;

          default:
            break;
        }
      }

      if (nextState.phase === 'destroyed' && prevState.phase !== 'destroyed') {
        totalDestroys += 1;
      }
      if (nextState.seek.pendingSec === null) {
        scheduledIntentId = null;
      }

      state = nextState;
    }
  }

  const elapsedMs = performance.now() - startedAt;
  assert.equal(totalSteps, SEEDS * STEPS_PER_SEED);
  assert.ok(totalSeekCommits > 100, `expected broad seek coverage, got ${totalSeekCommits}`);
  assert.ok(totalSwitches > 100, `expected broad switch coverage, got ${totalSwitches}`);
  assert.ok(totalEosFinalized > 10, `expected EOS coverage, got ${totalEosFinalized}`);
  assert.ok(
    totalFallbacks + totalDestroys > 20,
    `expected terminal coverage, got fallback=${totalFallbacks} destroy=${totalDestroys}`,
  );
  assert.ok(
    elapsedMs < 500,
    `DST 18,000-step suite must run in < 500ms, took ${elapsedMs.toFixed(1)}ms`,
  );
});

test('Direct-PCM EOF decoupling: video TRACK_EOS immediately emits FINALIZE_END_OF_STREAM while Direct-PCM audio is still pumping', () => {
  let state = createInitialMseFsmState({
    hasVideo: true,
    hasAudio: true,
    audioMseBacked: true,
    startSec: 0,
    initialVideoVariantIdx: 0,
    initialAudioTrackIdx: 1,
  });
  state = step(state, { type: 'START' }).state;
  // SOURCE_OPEN confirms Direct-PCM audio (not MSE-backed).
  state = step(state, { type: 'SOURCE_OPEN', audioMseBacked: false }).state;
  assert.equal(state.tracks.video.mseBacked, true);
  assert.equal(state.tracks.audio.mseBacked, false);

  state = step(state, {
    type: 'TRACK_INIT_APPENDED',
    track: 'video',
    epoch: state.tracks.video.epoch,
  }).state;
  state = step(state, {
    type: 'TRACK_INIT_APPENDED',
    track: 'audio',
    epoch: state.tracks.audio.epoch,
  }).state;

  // Video reaches EOS while Direct-PCM audio is still pumping (e.g. blocked in waitForBudget).
  // MediaSource.endOfStream() MUST fire immediately so <video> does not deadlock in 'waiting'!
  const videoEos = step(state, {
    type: 'TRACK_EOS',
    track: 'video',
    epoch: state.tracks.video.epoch,
    queueIdle: true,
  });
  assert.equal(videoEos.state.endOfStreamSignaled, true);
  assert.equal(videoEos.state.phase, 'ready');
  assert.equal(videoEos.state.tracks.audio.phase, 'pumping');
  assert.deepEqual(videoEos.effects, [{ type: 'FINALIZE_END_OF_STREAM' }]);

  // When Direct-PCM audio later reaches EOS, FSM transitions cleanly to 'ended' without
  // re-emitting FINALIZE_END_OF_STREAM.
  const audioEos = step(videoEos.state, {
    type: 'TRACK_EOS',
    track: 'audio',
    epoch: videoEos.state.tracks.audio.epoch,
    queueIdle: true,
  });
  assert.equal(audioEos.state.phase, 'ended');
  assert.equal(audioEos.state.endOfStreamSignaled, true);
  assert.deepEqual(audioEos.effects, []);
});

test('OPT-1: Direct-PCM short rewind with buffered video restarts only audio and verifies video supply without flushing video', () => {
  let state = createInitialMseFsmState({
    hasVideo: true,
    hasAudio: true,
    audioMseBacked: false,
    startSec: 0,
    initialVideoVariantIdx: 0,
    initialAudioTrackIdx: 0,
  });
  state = step(state, { type: 'START' }).state;
  state = step(state, { type: 'SOURCE_OPEN', audioMseBacked: false }).state;
  state = step(state, {
    type: 'TRACK_INIT_APPENDED',
    track: 'video',
    epoch: state.tracks.video.epoch,
  }).state;
  state = step(state, {
    type: 'TRACK_INIT_APPENDED',
    track: 'audio',
    epoch: state.tracks.audio.epoch,
  }).state;

  const prevVideoEpoch = state.tracks.video.epoch;
  const prevAudioEpoch = state.tracks.audio.epoch;

  // Short rewind: video is already buffered at 12s, only Direct-PCM audio misses.
  const rewind = step(state, {
    type: 'SEEK_REQUESTED',
    targetSec: 12,
    nowMs: 1000,
    buffered: false,
    videoBuffered: true,
  });
  assert.equal(rewind.state.phase, 'seeking');
  assert.equal(rewind.state.tracks.video.epoch, prevVideoEpoch, 'video epoch must not advance');
  assert.ok(rewind.state.tracks.audio.epoch > prevAudioEpoch, 'audio epoch must advance');

  const abortEff = rewind.effects.find((e) => e.type === 'ABORT_ACTIVE_PUMPS');
  assert.deepEqual(abortEff?.tracks, ['audio']);
  assert.ok(rewind.effects.some((e) => e.type === 'VERIFY_BUFFERED_SUPPLY' && e.targetSec === 12));
  const started = rewind.effects.filter((e) => e.type === 'START_TRACK_PUMP');
  assert.equal(started.length, 1);
  assert.equal(started[0]!.track, 'audio');
  assert.equal(started[0]!.startSec, 12);

  // Audio init settles immediately back to ready (video initAppended remained true).
  const settled = step(rewind.state, {
    type: 'TRACK_INIT_APPENDED',
    track: 'audio',
    epoch: rewind.state.tracks.audio.epoch,
  });
  assert.equal(settled.state.phase, 'ready');

  // Even when video has already hit EOS (endOfStreamSignaled=true), an audio-only rewind
  // preserves endOfStreamSignaled=true because MediaSource stays ended for video.
  const videoEnded = step(settled.state, {
    type: 'TRACK_EOS',
    track: 'video',
    epoch: settled.state.tracks.video.epoch,
    queueIdle: true,
  }).state;
  assert.equal(videoEnded.endOfStreamSignaled, true);

  const rewindAfterVideoEos = step(videoEnded, {
    type: 'SEEK_REQUESTED',
    targetSec: 15,
    nowMs: 5000,
    buffered: false,
    videoBuffered: true,
  });
  assert.equal(rewindAfterVideoEos.state.endOfStreamSignaled, true);
  assert.equal(rewindAfterVideoEos.state.tracks.video.phase, 'eos');
  assert.equal(rewindAfterVideoEos.state.tracks.audio.phase, 'pumping');
});

