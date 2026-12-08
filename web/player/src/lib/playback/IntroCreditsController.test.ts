import assert from 'node:assert/strict';
import test from 'node:test';
import {
  DEFAULT_CREDITS_COUNTDOWN_SECONDS,
  IntroCreditsController,
  type IntroCreditsConfig,
  type PlaybackSample,
} from './IntroCreditsController.ts';

function baseConfig(overrides: Partial<IntroCreditsConfig> = {}): Partial<IntroCreditsConfig> {
  return {
    itemId: 'ep-1',
    sourceId: 'src-1',
    duration: 1200,
    intro: { from: 30, to: 120 },
    credits: [{ from: 1140, to: 1200 }],
    hasNextEpisode: true,
    autoSkip: true,
    autoNext: true,
    ...overrides,
  };
}

function playingAt(position: number, overrides: Partial<PlaybackSample> = {}): PlaybackSample {
  return {
    position,
    playing: true,
    paused: false,
    seeking: false,
    buffering: false,
    ...overrides,
  };
}

test('intro window detection, progress, auto-skip once, and backward-seek re-arm', () => {
  const ctrl = new IntroCreditsController(baseConfig({ autoSkip: true }));

  // Before intro
  let res = ctrl.update(playingAt(20), 0.25);
  assert.equal(res.state.inIntro, false);
  assert.equal(res.state.introProgress, 0);
  assert.equal(res.skipTo, null);

  // Enter intro while playing -> auto-skip triggers once to intro.to (120)
  res = ctrl.update(playingAt(45), 0.25);
  assert.equal(res.state.inIntro, true);
  assert.equal(res.state.introProgress, (45 - 30) / (120 - 30));
  assert.equal(res.skipTo, 120);
  assert.equal(res.state.introSkipped, true);

  // Still inside intro (before seek lands) -> does NOT trigger a second time
  res = ctrl.update(playingAt(46), 0.25);
  assert.equal(res.skipTo, null);
  assert.equal(res.state.introSkipped, true);

  // Forward seek does not reset introSkipped
  ctrl.onSeek(130, 46);
  assert.equal(ctrl.getState().introSkipped, true);

  // Backward seek resets introSkipped so entering intro again can auto-skip
  ctrl.onSeek(25, 130);
  assert.equal(ctrl.getState().introSkipped, false);

  res = ctrl.update(playingAt(35), 0.25);
  assert.equal(res.skipTo, 120);
  assert.equal(res.state.introSkipped, true);
});

test('auto-skip does not fire while paused, seeking, buffering, or when autoSkip is disabled', () => {
  const ctrl = new IntroCreditsController(baseConfig({ autoSkip: true }));

  assert.equal(ctrl.update(playingAt(40, { paused: true }), 1).skipTo, null);
  assert.equal(ctrl.update(playingAt(40, { playing: false }), 1).skipTo, null);
  assert.equal(ctrl.update(playingAt(40, { seeking: true }), 1).skipTo, null);
  assert.equal(ctrl.update(playingAt(40, { buffering: true }), 1).skipTo, null);
  assert.equal(ctrl.update(playingAt(40, { error: true }), 1).skipTo, null);
  assert.equal(ctrl.getState().introSkipped, false);

  // Disabled autoSkip still shows inIntro and supports manual skipIntro()
  ctrl.updateConfig({ autoSkip: false });
  const res = ctrl.update(playingAt(60), 1);
  assert.equal(res.state.inIntro, true);
  assert.equal(res.skipTo, null);
  assert.equal(ctrl.skipIntro(), 120);
  assert.equal(ctrl.getState().introSkipped, true);
});

test('credits countdown ticks only during active playing time and pauses when paused, seeking, or buffering', () => {
  const ctrl = new IntroCreditsController(baseConfig({ autoSkip: false, autoNext: true }));

  // Enter credits at 1140 and play for 3 seconds
  let res = ctrl.update(playingAt(1140), 3);
  assert.equal(res.state.inCredits, true);
  assert.equal(res.state.showNext, true);
  assert.equal(res.state.creditsRemaining, DEFAULT_CREDITS_COUNTDOWN_SECONDS - 3);
  assert.equal(res.triggerAutoNext, false);

  // Paused for 20s -> countdown must stay at 7s
  res = ctrl.update(playingAt(1143, { paused: true, playing: false }), 20);
  assert.equal(res.state.creditsRemaining, 7);
  assert.equal(res.triggerAutoNext, false);

  // Seeking for 15s -> countdown must stay at 7s
  res = ctrl.update(playingAt(1145, { seeking: true }), 15);
  assert.equal(res.state.creditsRemaining, 7);
  assert.equal(res.triggerAutoNext, false);

  // Buffering for 15s -> countdown must stay at 7s
  res = ctrl.update(playingAt(1145, { buffering: true }), 15);
  assert.equal(res.state.creditsRemaining, 7);
  assert.equal(res.triggerAutoNext, false);

  // Resume active playback for 4s -> 3s left
  res = ctrl.update(playingAt(1149), 4);
  assert.equal(res.state.creditsRemaining, 3);
  assert.equal(res.triggerAutoNext, false);

  // Final 3s of active playback -> triggers auto-next exactly once
  res = ctrl.update(playingAt(1152), 3);
  assert.equal(res.state.creditsRemaining, 0);
  assert.equal(res.state.nextProgress, 1);
  assert.equal(res.triggerAutoNext, true);
  assert.equal(res.state.nextTriggered, true);

  // Subsequent ticks must not double-trigger auto-next
  res = ctrl.update(playingAt(1153), 1);
  assert.equal(res.triggerAutoNext, false);
});

test('leaving a credits interval or switching between multiple credits intervals resets countdown', () => {
  const ctrl = new IntroCreditsController(
    baseConfig({
      credits: [
        { from: 1000, to: 1040 },
        { from: 1120, to: 1200 },
      ],
    }),
  );

  // Spend 4s in first credits interval -> 6s left
  let res = ctrl.update(playingAt(1005), 4);
  assert.equal(res.state.creditsRemaining, 6);

  // Move to post-credits scene (between intervals) -> resets to 10s
  res = ctrl.update(playingAt(1050), 1);
  assert.equal(res.state.inCredits, false);
  assert.equal(res.state.showNext, false);
  assert.equal(res.state.creditsRemaining, DEFAULT_CREDITS_COUNTDOWN_SECONDS);

  // Enter second credits interval -> fresh 10s minus 2s = 8s
  res = ctrl.update(playingAt(1125), 2);
  assert.equal(res.state.inCredits, true);
  assert.equal(res.state.creditsRemaining, 8);

  // Jump directly back into first interval -> different key resets to 10s
  ctrl.onSeek(1010, 1125);
  assert.equal(ctrl.getState().creditsRemaining, DEFAULT_CREDITS_COUNTDOWN_SECONDS);
});

test('cancelNext hides prompt and suppresses auto-next during credits and on ended', () => {
  const ctrl = new IntroCreditsController(baseConfig({ autoNext: true }));

  ctrl.update(playingAt(1145), 5);
  assert.equal(ctrl.getState().showNext, true);

  ctrl.cancelNext();
  assert.equal(ctrl.getState().nextCancelled, true);
  assert.equal(ctrl.getState().showNext, false);

  // Playing 20s more in credits does not advance countdown or trigger auto-next
  let res = ctrl.update(playingAt(1165), 20);
  assert.equal(res.state.creditsRemaining, 5);
  assert.equal(res.triggerAutoNext, false);

  // Reaching ended also does not trigger auto-next once cancelled
  res = ctrl.update(playingAt(1200, { playing: false, paused: true, ended: true }), 1);
  assert.equal(res.triggerAutoNext, false);
});

test('fallback end-of-video window (credits === null) vs explicit empty credits ([]) and ended trigger', () => {
  // 1. credits === null uses last 15s fallback window and triggers only on ended
  const fallback = new IntroCreditsController(baseConfig({ credits: null, autoNext: true }));
  let res = fallback.update(playingAt(1180), 1);
  assert.equal(res.state.showNext, false);

  res = fallback.update(playingAt(1190, { playbackRate: 2 }), 5);
  assert.equal(res.state.showNext, true);
  assert.equal(res.state.nextCountdown, 5); // 10s remaining / 2x rate
  assert.equal(res.triggerAutoNext, false);

  res = fallback.update(playingAt(1200, { playing: false, paused: true, ended: true }), 0);
  assert.equal(res.triggerAutoNext, true);

  // 2. credits === [] means explicitly no credits: prompt stays hidden, ended still auto-advances
  const explicitEmpty = new IntroCreditsController(baseConfig({ credits: [], autoNext: true }));
  res = explicitEmpty.update(playingAt(1195), 5);
  assert.equal(res.state.showNext, false);
  assert.equal(res.triggerAutoNext, false);

  res = explicitEmpty.update(playingAt(1200, { playing: false, paused: true, ended: true }), 0);
  assert.equal(res.triggerAutoNext, true);
});

test('autoNext disabled shows prompt without ticking countdown, and changing itemId resets state', () => {
  const ctrl = new IntroCreditsController(baseConfig({ autoNext: false }));

  let res = ctrl.update(playingAt(1150), 15);
  assert.equal(res.state.showNext, true);
  assert.equal(res.state.creditsRemaining, DEFAULT_CREDITS_COUNTDOWN_SECONDS);
  assert.equal(res.triggerAutoNext, false);

  ctrl.cancelNext();
  ctrl.skipIntro();
  assert.equal(ctrl.getState().nextCancelled, true);
  assert.equal(ctrl.getState().introSkipped, true);

  // Switching to next episode resets all per-item flags
  const nextState = ctrl.updateConfig({ itemId: 'ep-2', sourceId: 'src-2', autoNext: true });
  assert.equal(nextState.nextCancelled, false);
  assert.equal(nextState.nextTriggered, false);
  assert.equal(nextState.introSkipped, false);
  assert.equal(nextState.creditsRemaining, DEFAULT_CREDITS_COUNTDOWN_SECONDS);
});
