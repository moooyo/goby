import assert from 'node:assert/strict';
import test from 'node:test';
import type { NativePlaybackSessionResponse } from '../../types.ts';
import { resolveSubtitleDeliveryMode } from '../subtitles/SubtitleController.ts';
import { resetClientSubtitleCircuitBreakers } from '../subtitles/subtitleCapabilities.ts';
import {
  NATIVE_TICKS_PER_SECOND,
  buildNativePlaybackSessionRequest,
  buildNativePlaybackStartupState,
  extractNativeMarkers,
  mapNativePlaybackMethod,
} from './nativeSession.ts';

function makeNativeResponse(
  overrides: Partial<NativePlaybackSessionResponse> = {},
): NativePlaybackSessionResponse {
  return {
    PlaySessionId: 'native-ps-1',
    ItemId: 'ep-42',
    MediaSourceId: 'src-42',
    Container: 'mkv',
    RunTimeTicks: 2_700 * NATIVE_TICKS_PER_SECOND,
    ResumePositionTicks: 120 * NATIVE_TICKS_PER_SECOND,
    PlaybackMode: 'native_fmp4_hls',
    StreamUrl: 'https://goby.example/emby/Videos/ep-42/master.m3u8?GobyHlsId=abc&GobyMultiAudio=true&goby_ticket=tok.sig',
    Ticket: {
      Ticket: 'tok.sig',
      PathPrefix: '/emby/Videos/ep-42/',
      ExpiresUnix: 1_800_000_900,
      TtlSeconds: 900,
    },
    AudioTracks: [
      {
        Index: 1,
        Language: 'eng',
        DisplayTitle: 'English (AAC 5.1)',
        Codec: 'aac',
        Channels: 6,
        IsDefault: true,
        IsSelected: false,
      },
      {
        Index: 2,
        Language: 'jpn',
        DisplayTitle: 'Japanese (FLAC 2.0)',
        Codec: 'flac',
        Channels: 2,
        IsDefault: false,
        IsSelected: true,
      },
    ],
    SubtitleTracks: [
      {
        Index: 3,
        Language: 'chi',
        DisplayTitle: 'Chinese (ASS)',
        Codec: 'ass',
        IsDefault: true,
        IsForced: false,
        IsExternal: false,
        DeliveryMethod: 'External',
        ExternalUrl: 'https://goby.example/emby/Videos/ep-42/src-42/Subtitles/3/0/Stream.ass?goby_ticket=tok.sig',
      },
      {
        Index: 4,
        Language: 'eng',
        DisplayTitle: 'English (PGS)',
        Codec: 'hdmv_pgs_subtitle',
        IsDefault: false,
        IsForced: false,
        IsExternal: false,
        DeliveryMethod: 'External',
        ExternalUrl: 'https://goby.example/emby/Videos/ep-42/src-42/Subtitles/4/0/Stream.sup?goby_ticket=tok.sig',
      },
      {
        Index: 5,
        Language: 'eng',
        DisplayTitle: 'English (SRT)',
        Codec: 'subrip',
        IsDefault: false,
        IsForced: false,
        IsExternal: true,
        DeliveryMethod: 'External',
        ExternalUrl: 'https://goby.example/emby/Videos/ep-42/src-42/Subtitles/5/0/Stream.vtt?goby_ticket=tok.sig',
      },
    ],
    Markers: [
      { Type: 'intro', StartTicks: 90 * NATIVE_TICKS_PER_SECOND, EndTicks: 180 * NATIVE_TICKS_PER_SECOND },
      { Type: 'credits', StartTicks: 2_550 * NATIVE_TICKS_PER_SECOND, EndTicks: 2_700 * NATIVE_TICKS_PER_SECOND },
    ],
    ...overrides,
  };
}

test('buildNativePlaybackSessionRequest maps quality, tracks, and client capabilities', () => {
  resetClientSubtitleCircuitBreakers();
  const req1080 = buildNativePlaybackSessionRequest('movie-1', {
    options: {
      quality: '1080p',
      mediaSourceId: 'src-1',
      audioStreamIndex: 2,
      subtitleStreamIndex: -1,
    },
    supportsNativeFMP4: true,
    subtitles: { ass: true, pgs: true },
    ticketTtlSeconds: 600,
  });

  assert.deepEqual(req1080, {
    ItemId: 'movie-1',
    MediaSourceId: 'src-1',
    AudioStreamIndex: 2,
    SubtitleStreamIndex: -1,
    MaxStreamingBitrate: 20_000_000,
    SupportsNativeFMP4: true,
    SupportsClientASS: true,
    SupportsClientPGS: true,
    TicketTtlSeconds: 600,
  });

  const reqOriginal = buildNativePlaybackSessionRequest('movie-2', {
    options: { quality: 'original' },
    supportsNativeFMP4: false,
    subtitles: { ass: false, pgs: false },
  });
  assert.deepEqual(reqOriginal, {
    ItemId: 'movie-2',
    SupportsNativeFMP4: false,
  });
});

test('mapNativePlaybackMethod maps native playback modes to player delivery methods', () => {
  assert.equal(mapNativePlaybackMethod('direct_play'), 'DirectPlay');
  assert.equal(mapNativePlaybackMethod('native_fmp4_hls'), 'DirectStream');
  assert.equal(mapNativePlaybackMethod('transcode_hls'), 'Transcode');
});

test('buildNativePlaybackStartupState maps native_fmp4_hls response into complete startup state', () => {
  resetClientSubtitleCircuitBreakers();
  const response = makeNativeResponse();
  const state = buildNativePlaybackStartupState(response);

  assert.equal(state.playbackMode, 'native_fmp4_hls');
  assert.equal(state.streamUrl, response.StreamUrl);
  assert.equal(state.session.method, 'DirectStream');
  assert.equal(state.session.url, response.StreamUrl);
  assert.equal(state.session.info.PlaySessionId, 'native-ps-1');
  assert.equal(state.session.source.Id, 'src-42');
  assert.equal(state.session.source.Container, 'mkv');
  assert.equal(state.session.source.TranscodingSubProtocol, 'hls');
  assert.equal(state.session.source.TranscodingContainer, 'fmp4');

  // Signed ticket metadata for background TicketRefresher renewal
  assert.deepEqual(state.ticket, {
    Ticket: 'tok.sig',
    ItemId: 'ep-42',
    PathPrefix: '/emby/Videos/ep-42/',
    ExpiresUnix: 1_800_000_900,
    TtlSeconds: 900,
  });
  assert.equal(state.ticketPathPrefix, '/emby/Videos/ep-42/');
  assert.equal(state.ticketExpiresAtMs, 1_800_000_900_000);
  assert.deepEqual(state.session.mediaTicket, state.ticket);
  assert.equal(state.session.mediaTicketPathPrefix, '/emby/Videos/ep-42/');

  // Track selections: IsSelected audio track (2) wins over IsDefault (1); default subtitle is ASS (3)
  assert.equal(state.selectedAudioStreamIndex, 2);
  assert.equal(state.session.source.DefaultAudioStreamIndex, 2);
  assert.equal(state.selectedSubtitleStreamIndex, 3);
  assert.equal(state.session.source.DefaultSubtitleStreamIndex, 3);

  // External ASS, PGS, and VTT URL maps
  assert.equal(state.externalAssSubtitles[3], response.SubtitleTracks[0].ExternalUrl);
  assert.equal(state.externalPgsSubtitles[4], response.SubtitleTracks[1].ExternalUrl);
  assert.equal(state.externalVttSubtitles[5], response.SubtitleTracks[2].ExternalUrl);
  assert.deepEqual(state.session.externalAssSubtitles, state.externalAssSubtitles);
  assert.deepEqual(state.session.externalPgsSubtitles, state.externalPgsSubtitles);
  assert.equal(state.session.subtitleUrl, undefined);

  // SubtitleController resolves ASS, PGS, and VTT cleanly on the mapped PlaybackSession
  assert.deepEqual(resolveSubtitleDeliveryMode(state.session, 3), {
    mode: 'ass',
    streamIndex: 3,
    url: response.SubtitleTracks[0].ExternalUrl,
    isHlsManifestBound: false,
  });
  assert.deepEqual(resolveSubtitleDeliveryMode(state.session, 4), {
    mode: 'pgs',
    streamIndex: 4,
    url: response.SubtitleTracks[1].ExternalUrl,
    isHlsManifestBound: false,
  });
  assert.deepEqual(resolveSubtitleDeliveryMode(state.session, 5), {
    mode: 'vtt',
    streamIndex: 5,
    url: response.SubtitleTracks[2].ExternalUrl,
    isHlsManifestBound: false,
  });

  // Intro & credits markers mapped into both TimeIntervals and MediaSource metadata
  assert.deepEqual(state.intro, { from: 90, to: 180 });
  assert.deepEqual(state.credits, [{ from: 2550, to: 2700 }]);
  assert.deepEqual(state.session.source.Chapters, [
    { StartPositionTicks: 90 * NATIVE_TICKS_PER_SECOND, Name: 'Intro', MarkerType: 'IntroStart' },
    { StartPositionTicks: 180 * NATIVE_TICKS_PER_SECOND, Name: 'Intro End', MarkerType: 'IntroEnd' },
  ]);
  assert.deepEqual(state.session.source.GobyCreditsIntervals, [
    {
      StartPositionTicks: 2_550 * NATIVE_TICKS_PER_SECOND,
      EndPositionTicks: 2_700 * NATIVE_TICKS_PER_SECOND,
      Source: 'native',
    },
  ]);

  // Resume position and duration
  assert.equal(state.resumePositionTicks, 120 * NATIVE_TICKS_PER_SECOND);
  assert.equal(state.resumePositionSeconds, 120);
  assert.equal(state.startTimeTicks, 120 * NATIVE_TICKS_PER_SECOND);
  assert.equal(state.startTimeSeconds, 120);
  assert.equal(state.durationSeconds, 2700);
});

test('buildNativePlaybackStartupState respects explicit startTimeTicks and subtitle overrides on direct_play', () => {
  const response = makeNativeResponse({
    PlaybackMode: 'direct_play',
    StreamUrl: 'https://goby.example/emby/Videos/ep-42/original.mp4?Static=true&goby_ticket=tok.sig',
    Markers: undefined,
  });

  const restartedWithVtt = buildNativePlaybackStartupState(response, {
    requestedStartTimeTicks: 0,
    requestedSubtitleStreamIndex: 5,
  });
  assert.equal(restartedWithVtt.session.method, 'DirectPlay');
  assert.equal(restartedWithVtt.session.source.SupportsDirectPlay, true);
  assert.equal(restartedWithVtt.startTimeTicks, 0);
  assert.equal(restartedWithVtt.resumePositionTicks, 120 * NATIVE_TICKS_PER_SECOND);
  assert.equal(restartedWithVtt.selectedSubtitleStreamIndex, 5);
  assert.equal(restartedWithVtt.session.subtitleUrl, response.SubtitleTracks[2].ExternalUrl);
  assert.equal(restartedWithVtt.intro, null);
  assert.equal(restartedWithVtt.credits, null);
  assert.equal(restartedWithVtt.session.source.Chapters, undefined);
  assert.equal(restartedWithVtt.session.source.GobyCreditsIntervals, undefined);

  const subtitlesDisabled = buildNativePlaybackStartupState(response, {
    requestedSubtitleStreamIndex: -1,
  });
  assert.equal(subtitlesDisabled.selectedSubtitleStreamIndex, -1);
  assert.equal(subtitlesDisabled.session.source.DefaultSubtitleStreamIndex, undefined);
  assert.equal(subtitlesDisabled.session.subtitleUrl, undefined);
});

test('buildNativePlaybackStartupState handles transcode_hls burn-in subtitle delivery', () => {
  const response = makeNativeResponse({
    PlaybackMode: 'transcode_hls',
    SubtitleTracks: [
      {
        Index: 6,
        Language: 'eng',
        DisplayTitle: 'English (DVD)',
        Codec: 'dvd_subtitle',
        IsDefault: true,
        IsForced: false,
        IsExternal: false,
        DeliveryMethod: 'Encode',
      },
    ],
  });
  const state = buildNativePlaybackStartupState(response);
  assert.equal(state.session.method, 'Transcode');
  assert.equal(state.session.source.SupportsTranscoding, true);
  assert.equal(state.session.source.TranscodingUrl, response.StreamUrl);
  assert.equal(state.session.subtitleUrl, undefined);
  assert.deepEqual(resolveSubtitleDeliveryMode(state.session, 6), {
    mode: 'burn',
    streamIndex: 6,
  });
});

test('extractNativeMarkers clamps bounds, sorts, and merges overlapping credits intervals', () => {
  const durationTicks = 1_000 * NATIVE_TICKS_PER_SECOND;
  const extracted = extractNativeMarkers(
    [
      { Type: 'credits', StartTicks: 900 * NATIVE_TICKS_PER_SECOND, EndTicks: 1_200 * NATIVE_TICKS_PER_SECOND },
      { Type: 'credits', StartTicks: 850 * NATIVE_TICKS_PER_SECOND, EndTicks: 920 * NATIVE_TICKS_PER_SECOND },
      { Type: 'intro', StartTicks: 10 * NATIVE_TICKS_PER_SECOND, EndTicks: 50 * NATIVE_TICKS_PER_SECOND },
      { Type: 'intro', StartTicks: 60 * NATIVE_TICKS_PER_SECOND, EndTicks: 70 * NATIVE_TICKS_PER_SECOND },
    ],
    durationTicks,
  );

  assert.deepEqual(extracted.intro, { from: 10, to: 50 });
  assert.deepEqual(extracted.credits, [{ from: 850, to: 1000 }]);
  assert.deepEqual(extracted.creditsIntervals, [
    {
      StartPositionTicks: 850 * NATIVE_TICKS_PER_SECOND,
      EndPositionTicks: 1_000 * NATIVE_TICKS_PER_SECOND,
      Source: 'native',
    },
  ]);

  assert.deepEqual(extractNativeMarkers(undefined, durationTicks), {
    intro: null,
    credits: null,
  });
});
