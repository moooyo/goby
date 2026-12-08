import assert from 'node:assert/strict';
import test from 'node:test';
import type { MediaStream, PlaybackSession } from '../../types.ts';
import {
  isClientPGSDisabled,
  resetClientSubtitleCircuitBreakers,
} from './subtitleCapabilities.ts';
import {
  planSubtitleSwitch,
  resolveSubtitleDeliveryMode,
  SubtitleController,
  type SubtitleResolutionContext,
} from './SubtitleController.ts';

function makeSession(overrides: {
  method?: PlaybackSession['method'];
  streams?: MediaStream[];
  defaultSubtitle?: number;
  subtitleUrl?: string;
  externalPgsSubtitles?: Record<number, string>;
} = {}): PlaybackSession {
  const streams: MediaStream[] = overrides.streams ?? [
    { Index: 0, Type: 'Video', Codec: 'h264', Width: 1920, Height: 1080 },
    { Index: 1, Type: 'Audio', Codec: 'aac', Language: 'jpn' },
    {
      Index: 3,
      Type: 'Subtitle',
      Codec: 'webvtt',
      Language: 'chi',
      IsTextSubtitleStream: true,
      DeliveryMethod: 'External',
      DeliveryUrl: '/emby/Videos/item-1/src-1/Subtitles/3/0/Stream.vtt',
    },
    {
      Index: 4,
      Type: 'Subtitle',
      Codec: 'webvtt',
      Language: 'eng',
      IsTextSubtitleStream: true,
      DeliveryMethod: 'External',
      DeliveryUrl: '/emby/Videos/item-1/src-1/Subtitles/4/0/Stream.vtt',
    },
    {
      Index: 5,
      Type: 'Subtitle',
      Codec: 'hdmv_pgs_subtitle',
      Language: 'chi',
      IsTextSubtitleStream: false,
      DeliveryMethod: 'External',
      DeliveryUrl: '/emby/Videos/item-1/src-1/Subtitles/5/0/Stream.sup',
    },
    {
      Index: 6,
      Type: 'Subtitle',
      Codec: 'hdmv_pgs_subtitle',
      Language: 'jpn',
      IsTextSubtitleStream: false,
      DeliveryMethod: 'External',
      DeliveryUrl: '/emby/Videos/item-1/src-1/Subtitles/6/0/Stream.sup',
    },
    {
      Index: 7,
      Type: 'Subtitle',
      Codec: 'dvd_subtitle',
      Language: 'eng',
      IsTextSubtitleStream: false,
      DeliveryMethod: 'Encode',
    },
  ];

  return {
    info: { PlaySessionId: 'play-1', MediaSources: [] },
    source: {
      Id: 'src-1',
      ItemId: 'item-1',
      MediaStreams: streams,
      DefaultSubtitleStreamIndex: overrides.defaultSubtitle ?? -1,
    },
    url: 'https://goby.local/emby/Videos/item-1/stream',
    method: overrides.method ?? 'DirectPlay',
    startTimeTicks: 0,
    timelineOffsetSeconds: 0,
    subtitleUrl: overrides.subtitleUrl,
    externalPgsSubtitles: overrides.externalPgsSubtitles ?? {
      5: 'https://goby.local/emby/Videos/item-1/src-1/Subtitles/5/0/Stream.sup?api_key=tok',
      6: 'https://goby.local/emby/Videos/item-1/src-1/Subtitles/6/0/Stream.sup?api_key=tok',
    },
  };
}

test('resolveSubtitleDeliveryMode classifies none, vtt, pgs, and burn tracks accurately', () => {
  resetClientSubtitleCircuitBreakers();
  const session = makeSession();

  assert.deepEqual(resolveSubtitleDeliveryMode(session, -1), {
    mode: 'none',
    streamIndex: -1,
  });
  assert.deepEqual(resolveSubtitleDeliveryMode(session, undefined), {
    mode: 'none',
    streamIndex: -1,
  });

  const vtt = resolveSubtitleDeliveryMode(session, 3);
  assert.equal(vtt.mode, 'vtt');
  assert.equal(vtt.streamIndex, 3);
  assert.equal(vtt.url, '/emby/Videos/item-1/src-1/Subtitles/3/0/Stream.vtt');

  const pgs = resolveSubtitleDeliveryMode(session, 5);
  assert.equal(pgs.mode, 'pgs');
  assert.equal(pgs.streamIndex, 5);
  assert.equal(
    pgs.url,
    'https://goby.local/emby/Videos/item-1/src-1/Subtitles/5/0/Stream.sup?api_key=tok',
  );

  const burn = resolveSubtitleDeliveryMode(session, 7);
  assert.equal(burn.mode, 'burn');
  assert.equal(burn.streamIndex, 7);
});

test('DirectPlay Off <-> VTT <-> External PGS transitions require zero renegotiation', () => {
  resetClientSubtitleCircuitBreakers();
  const session = makeSession();

  const pairs: Array<[number, number]> = [
    [-1, 3],
    [3, 4],
    [4, 5],
    [5, 6],
    [6, 3],
    [5, -1],
    [-1, 5],
    [3, -1],
  ];

  for (const [from, to] of pairs) {
    const decision = planSubtitleSwitch(session, from, to);
    assert.equal(
      decision.canSwitchInPlace,
      true,
      `expected ${from} -> ${to} to switch in-place`,
    );
    assert.equal(decision.requiresRenegotiation, false);
    assert.equal(decision.reason, 'in-place');
  }

  const same = planSubtitleSwitch(session, 5, 5);
  assert.equal(same.canSwitchInPlace, true);
  assert.equal(same.reason, 'same-track');
});

test('HLS with independent external text switches Off <-> VTT <-> External PGS in-place', () => {
  resetClientSubtitleCircuitBreakers();
  const session = makeSession({ method: 'Transcode' });
  const context: SubtitleResolutionContext = {
    ownsHlsExternalText: true,
    hlsExternalTextTracks: new Map([
      [3, 'https://goby.local/emby/Videos/item-1/src-1/Subtitles/3/0/Stream.vtt?GobyHlsId=abc'],
      [4, 'https://goby.local/emby/Videos/item-1/src-1/Subtitles/4/0/Stream.vtt?GobyHlsId=abc'],
    ]),
  };

  for (const [from, to] of [
    [-1, 3],
    [3, 5],
    [5, 4],
    [4, -1],
    [-1, 5],
    [5, 6],
  ] as const) {
    const decision = planSubtitleSwitch(session, from, to, context);
    assert.equal(decision.canSwitchInPlace, true, `expected HLS ${from} -> ${to} in-place`);
    assert.equal(decision.requiresRenegotiation, false);
  }
});

test('any transition involving Encode burn-in requires video renegotiation', () => {
  resetClientSubtitleCircuitBreakers();
  const session = makeSession();

  for (const [from, to] of [
    [-1, 7],
    [3, 7],
    [5, 7],
    [7, -1],
    [7, 3],
    [7, 5],
  ] as const) {
    const decision = planSubtitleSwitch(session, from, to);
    assert.equal(decision.canSwitchInPlace, false, `expected ${from} -> ${to} to renegotiate`);
    assert.equal(decision.requiresRenegotiation, true);
    assert.equal(decision.reason, 'burn-in');
  }
});

test('legacy HLS manifest-bound VTT still renegotiates while Off <-> External PGS stays in-place', () => {
  resetClientSubtitleCircuitBreakers();
  const session = makeSession({ method: 'Transcode' });

  const legacyVttSwitch = planSubtitleSwitch(session, 3, 4);
  assert.equal(legacyVttSwitch.canSwitchInPlace, false);
  assert.equal(legacyVttSwitch.requiresRenegotiation, true);
  assert.equal(legacyVttSwitch.reason, 'manifest-bound');

  const legacyVttToOff = planSubtitleSwitch(session, 3, -1);
  assert.equal(legacyVttToOff.canSwitchInPlace, false);
  assert.equal(legacyVttToOff.reason, 'manifest-bound');

  const pgsOnlySwitch = planSubtitleSwitch(session, -1, 5);
  assert.equal(pgsOnlySwitch.canSwitchInPlace, true);
  assert.equal(pgsOnlySwitch.requiresRenegotiation, false);

  const pgsToPgs = planSubtitleSwitch(session, 5, 6);
  assert.equal(pgsToPgs.canSwitchInPlace, true);
});

test('SubtitleController.tripPgsCircuitBreaker disables client PGS, renegotiates once, and falls back to burn-in', () => {
  resetClientSubtitleCircuitBreakers();
  const session = makeSession();
  const controller = new SubtitleController(session);

  assert.equal(isClientPGSDisabled(), false);
  assert.equal(controller.resolve(5).mode, 'pgs');

  let renegotiateCalls = 0;
  const firstTrip = controller.tripPgsCircuitBreaker(() => {
    renegotiateCalls += 1;
  });
  const secondTrip = controller.tripPgsCircuitBreaker(() => {
    renegotiateCalls += 1;
  });

  assert.equal(firstTrip, true);
  assert.equal(secondTrip, false);
  assert.equal(renegotiateCalls, 1);
  assert.equal(isClientPGSDisabled(), true);

  // Subsequent resolution treats PGS as server burn-in so renegotiation kicks in.
  assert.equal(controller.resolve(5).mode, 'burn');
  const afterTrip = controller.planSwitch(-1, 5);
  assert.equal(afterTrip.canSwitchInPlace, false);
  assert.equal(afterTrip.requiresRenegotiation, true);
  assert.equal(afterTrip.reason, 'burn-in');

  resetClientSubtitleCircuitBreakers();
});

test('External ASS/SSA tracks resolve to mode ass, switch in-place with Off/VTT/PGS, and trip circuit breaker once', () => {
  resetClientSubtitleCircuitBreakers();
  const base = makeSession();
  const session: PlaybackSession = {
    ...base,
    source: {
      ...base.source,
      MediaStreams: [
        ...(base.source.MediaStreams ?? []),
        {
          Index: 8,
          Type: 'Subtitle',
          Codec: 'ass',
          Language: 'jpn',
          IsTextSubtitleStream: true,
          DeliveryMethod: 'External',
          DeliveryUrl: '/emby/Videos/item-1/src-1/Subtitles/8/0/Stream.ass',
        },
        {
          Index: 9,
          Type: 'Subtitle',
          Codec: 'ssa',
          Language: 'chi',
          IsTextSubtitleStream: true,
          DeliveryMethod: 'External',
          DeliveryUrl: '/emby/Videos/item-1/src-1/Subtitles/9/0/Stream.ssa',
        },
        {
          Index: 10,
          Type: 'Subtitle',
          Codec: 'ass',
          Language: 'eng',
          IsTextSubtitleStream: true,
          DeliveryMethod: 'External',
          DeliveryUrl: '/emby/Videos/item-1/src-1/Subtitles/10/0/Stream.vtt',
        },
      ],
    },
    externalAssSubtitles: {
      8: 'https://goby.local/emby/Videos/item-1/src-1/Subtitles/8/0/Stream.ass?goby_ticket=t1',
      9: 'https://goby.local/emby/Videos/item-1/src-1/Subtitles/9/0/Stream.ssa?goby_ticket=t1',
    },
  };

  const controller = new SubtitleController(session);
  assert.deepEqual(controller.resolve(8), {
    mode: 'ass',
    streamIndex: 8,
    url: 'https://goby.local/emby/Videos/item-1/src-1/Subtitles/8/0/Stream.ass?goby_ticket=t1',
    isHlsManifestBound: false,
  });
  assert.equal(controller.resolve(9).mode, 'ass');
  assert.equal(controller.resolve(10).mode, 'vtt');

  for (const [from, to] of [
    [-1, 8],
    [8, 9],
    [9, 3],
    [3, 8],
    [8, 5],
    [8, -1],
  ] as const) {
    const decision = controller.planSwitch(from, to);
    assert.equal(decision.canSwitchInPlace, true, `expected ${from} -> ${to} in-place`);
    assert.equal(decision.requiresRenegotiation, false);
  }

  let renegotiateCalls = 0;
  assert.equal(controller.tripAssCircuitBreaker(() => { renegotiateCalls += 1; }), true);
  assert.equal(controller.tripAssCircuitBreaker(() => { renegotiateCalls += 1; }), false);
  assert.equal(renegotiateCalls, 1);
  assert.notEqual(controller.resolve(8).mode, 'ass');
  resetClientSubtitleCircuitBreakers();
});
