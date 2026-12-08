import assert from 'node:assert/strict';
import test from 'node:test';
import type { MediaStream, PlaybackOptions } from '../../types.ts';
import type {
  ProgressEventName,
  ReportProgressOptions,
} from './ProgressReporter.ts';
import {
  canSwitchAudioInPlace,
  mapAudioStreamsToHlsTracks,
  MultiAudioController,
  normalizeAudioLanguage,
  normalizeNativeAudioTracks,
  parseChannelCount,
  parseExplicitStreamIndex,
  switchAudioInPlace,
  switchNativeAudioInPlace,
  type AudioTrackChangeMetadata,
  type HlsAudioAdapter,
  type HlsAudioTrackLike,
  type NativeAudioTrackLike,
} from './multiaudio.ts';

function makeAudioStream(
  index: number,
  overrides: Partial<MediaStream> = {},
): MediaStream {
  return {
    Index: index,
    Type: 'Audio',
    Codec: 'aac',
    ...overrides,
  };
}

test('parseExplicitStreamIndex extracts stream index tags without confusing channel layouts', () => {
  assert.equal(parseExplicitStreamIndex({ name: 'English #2' }), 2);
  assert.equal(parseExplicitStreamIndex({ name: '#1 Japanese' }), 1);
  assert.equal(parseExplicitStreamIndex({ name: 'Japanese (stream-3)' }), 3);
  assert.equal(parseExplicitStreamIndex({ name: 'audio_4' }), 4);
  assert.equal(parseExplicitStreamIndex({ name: 'Track index:5' }), 5);
  assert.equal(
    parseExplicitStreamIndex({
      name: 'English',
      url: '/emby/Videos/1/hls/audio.m3u8?AudioStreamIndex=7&PlaySessionId=abc',
    }),
    7,
  );
  assert.equal(
    parseExplicitStreamIndex({
      name: 'Japanese',
      url: '/emby/Videos/1/hls/audio/6/index.m3u8',
    }),
    6,
  );

  // Channel layouts must never be misread as stream indices.
  assert.equal(parseExplicitStreamIndex({ name: 'Dolby Audio 5.1' }), null);
  assert.equal(parseExplicitStreamIndex({ name: 'Audio 2.0' }), null);
  assert.equal(parseExplicitStreamIndex({ name: 'English AAC 2.0' }), null);
  assert.equal(parseExplicitStreamIndex({ name: 'English (7.1)' }), null);
});

test('normalizeAudioLanguage and parseChannelCount handle ISO codes and HLS channel specs', () => {
  assert.equal(normalizeAudioLanguage('eng'), 'en');
  assert.equal(normalizeAudioLanguage('en-US'), 'en');
  assert.equal(normalizeAudioLanguage('jpn'), 'ja');
  assert.equal(normalizeAudioLanguage('chi'), 'zh');
  assert.equal(normalizeAudioLanguage('zho'), 'zh');
  assert.equal(normalizeAudioLanguage('zh_CN'), 'zh');
  assert.equal(normalizeAudioLanguage('fre'), 'fr');
  assert.equal(normalizeAudioLanguage('ger'), 'de');
  assert.equal(normalizeAudioLanguage('und'), '');
  assert.equal(normalizeAudioLanguage(undefined), '');

  assert.equal(parseChannelCount('6'), 6);
  assert.equal(parseChannelCount('6/JOC'), 6);
  assert.equal(parseChannelCount('5.1'), 6);
  assert.equal(parseChannelCount('7.1'), 8);
  assert.equal(parseChannelCount('2.0'), 2);
  assert.equal(parseChannelCount('stereo'), 2);
  assert.equal(parseChannelCount('mono'), 1);
  assert.equal(parseChannelCount(2), 2);
  assert.equal(parseChannelCount(0), null);
});

test('canSwitchAudioInPlace matches exact stream index tags in name or URL', () => {
  const streams = [
    makeAudioStream(1, { Language: 'jpn', Title: 'Japanese 5.1', Channels: 6 }),
    makeAudioStream(2, { Language: 'eng', Title: 'English 5.1', Channels: 6 }),
    makeAudioStream(4, { Language: 'eng', Title: 'Commentary', Channels: 2 }),
  ];
  const hlsTracks: HlsAudioTrackLike[] = [
    { id: 0, name: 'Japanese #1', lang: 'ja', channels: '6', default: true },
    { id: 1, name: 'English #2', lang: 'en', channels: '6' },
    {
      id: 2,
      name: 'Commentary',
      lang: 'en',
      channels: '2',
      url: '/hls/audio.m3u8?AudioStreamIndex=4',
    },
  ];

  assert.equal(canSwitchAudioInPlace(hlsTracks, streams[0], streams), 0);
  assert.equal(canSwitchAudioInPlace(hlsTracks, streams[1], streams), 1);
  assert.equal(canSwitchAudioInPlace(hlsTracks, streams[2], streams), 2);

  // Target stream index absent from an explicitly tagged manifest forces renegotiate (-1).
  const missing = makeAudioStream(9, { Language: 'eng', Title: 'English 2.0' });
  assert.equal(canSwitchAudioInPlace(hlsTracks, missing, streams), -1);
});

test('canSwitchAudioInPlace matches by language, title, channels, and track order', () => {
  const jpnMain = makeAudioStream(1, {
    Language: 'jpn',
    Title: 'Japanese Main',
    Channels: 6,
  });
  const engMain = makeAudioStream(2, {
    Language: 'eng',
    Title: 'English Surround',
    Channels: 6,
  });
  const engCommentary = makeAudioStream(3, {
    Language: 'eng',
    Title: 'Director Commentary',
    Channels: 2,
  });
  const fraMissing = makeAudioStream(4, {
    Language: 'fre',
    Title: 'French',
    Channels: 2,
  });
  const allStreams = [jpnMain, engMain, engCommentary, fraMissing];

  const hlsTracks: HlsAudioTrackLike[] = [
    { id: 0, name: 'Japanese', lang: 'ja', channels: '6', default: true },
    { id: 1, name: 'English Surround', lang: 'en-US', channels: '6/JOC' },
    { id: 2, name: 'Director Commentary', lang: 'en-US', channels: '2' },
  ];

  assert.equal(canSwitchAudioInPlace(hlsTracks, jpnMain, allStreams), 0);
  assert.equal(canSwitchAudioInPlace(hlsTracks, engMain, allStreams), 1);
  assert.equal(canSwitchAudioInPlace(hlsTracks, engCommentary, allStreams), 2);
  assert.equal(canSwitchAudioInPlace(hlsTracks, fraMissing, allStreams), -1);
});

test('canSwitchAudioInPlace disambiguates duplicate-language tracks by order and guards channel conflicts', () => {
  const eng1 = makeAudioStream(1, { Language: 'eng', Channels: 2 });
  const eng2 = makeAudioStream(2, { Language: 'eng', Channels: 2 });
  const eng3 = makeAudioStream(3, { Language: 'eng', Channels: 2 });
  const allThree = [eng1, eng2, eng3];

  const twoEngTracks: HlsAudioTrackLike[] = [
    { id: 0, name: 'English', lang: 'en', channels: '2' },
    { id: 1, name: 'English', lang: 'en', channels: '2' },
  ];
  assert.equal(canSwitchAudioInPlace(twoEngTracks, eng1, allThree), 0);
  assert.equal(canSwitchAudioInPlace(twoEngTracks, eng2, allThree), 1);
  // Third English track is not present in the 2-track manifest -> renegotiate.
  assert.equal(canSwitchAudioInPlace(twoEngTracks, eng3, allThree), -1);

  // Channel conflict guard: manifest only contains 5.1 English + 5.1 Japanese,
  // so requesting 2.0 English commentary must fall back to -1.
  const engSurround = makeAudioStream(1, { Language: 'eng', Channels: 6 });
  const engStereo = makeAudioStream(2, { Language: 'eng', Channels: 2 });
  const jpnSurround = makeAudioStream(3, { Language: 'jpn', Channels: 6 });
  const partialManifest: HlsAudioTrackLike[] = [
    { id: 0, name: 'English', lang: 'en', channels: '6' },
    { id: 1, name: 'Japanese', lang: 'ja', channels: '6' },
  ];
  assert.equal(
    canSwitchAudioInPlace(partialManifest, engSurround, [
      engSurround,
      engStereo,
      jpnSurround,
    ]),
    0,
  );
  assert.equal(
    canSwitchAudioInPlace(partialManifest, engStereo, [
      engSurround,
      engStereo,
      jpnSurround,
    ]),
    -1,
  );
});

test('canSwitchAudioInPlace returns -1 on single-track HLS, empty tracks, Direct Play, or non-audio streams', () => {
  const eng = makeAudioStream(1, { Language: 'eng', Title: 'English' });
  const jpn = makeAudioStream(2, { Language: 'jpn', Title: 'Japanese' });

  // Single-audio Emby HLS manifest -> must renegotiate.
  const singleTrack: HlsAudioTrackLike[] = [
    { id: 0, name: 'English #1', lang: 'en', default: true },
  ];
  assert.equal(canSwitchAudioInPlace(singleTrack, eng, [eng, jpn]), -1);
  assert.equal(canSwitchAudioInPlace(singleTrack, jpn, [eng, jpn]), -1);

  // Direct Play / no HLS tracks -> must renegotiate.
  assert.equal(canSwitchAudioInPlace([], eng), -1);
  assert.equal(canSwitchAudioInPlace(null, eng), -1);
  assert.equal(canSwitchAudioInPlace(undefined, eng), -1);

  // Non-audio streams -> -1.
  const multiTracks: HlsAudioTrackLike[] = [
    { id: 0, name: 'English', lang: 'en' },
    { id: 1, name: 'Japanese', lang: 'ja' },
  ];
  const videoStream: MediaStream = { Index: 0, Type: 'Video', Codec: 'h264' };
  const subStream: MediaStream = {
    Index: 3,
    Type: 'Subtitle',
    Language: 'eng',
  };
  assert.equal(canSwitchAudioInPlace(multiTracks, videoStream), -1);
  assert.equal(canSwitchAudioInPlace(multiTracks, subStream), -1);
  assert.equal(canSwitchAudioInPlace(multiTracks, null), -1);
});

test('switchAudioInPlace switches hls.audioTrack without restart and emits AudioTrackChange metadata', () => {
  let trackChanges = 0;
  const tracks: HlsAudioTrackLike[] = [
    { id: 0, name: 'Japanese #1', lang: 'ja', channels: '6', default: true },
    { id: 1, name: 'English #2', lang: 'en', channels: '6' },
  ];
  let currentTrack = 0;
  const hlsAdapter: HlsAudioAdapter = {
    get audioTrack() {
      return currentTrack;
    },
    set audioTrack(value: number) {
      trackChanges += 1;
      currentTrack = value;
    },
    audioTracks: tracks,
  };

  const progressEvents: AudioTrackChangeMetadata[] = [];
  const reportedEvents: Array<{
    eventName?: ProgressEventName;
    options?: ReportProgressOptions;
  }> = [];
  let updatedSelection: PlaybackOptions | undefined;

  const targetStream = makeAudioStream(2, {
    Language: 'eng',
    DisplayTitle: 'English (5.1)',
    Channels: 6,
  });

  const result = switchAudioInPlace(hlsAdapter, 1, {
    stream: targetStream,
    currentSelection: { quality: 'original', subtitleStreamIndex: 3 },
    positionSec: 124.5,
    onProgress: (meta) => progressEvents.push(meta),
    reporter: {
      updateSelection: (selection) => {
        updatedSelection = selection;
      },
      reportProgress: (eventName, options) => {
        reportedEvents.push({ eventName, options });
      },
    },
  });

  assert.equal(result.switched, true);
  assert.equal(result.changed, true);
  assert.equal(hlsAdapter.audioTrack, 1);
  assert.equal(trackChanges, 1);
  assert.deepEqual(result.metadata, {
    eventName: 'AudioTrackChange',
    targetTrackIndex: 1,
    previousTrackIndex: 0,
    audioStreamIndex: 2,
    language: 'eng',
    title: 'English (5.1)',
  });
  assert.deepEqual(progressEvents, [result.metadata]);
  assert.deepEqual(updatedSelection, {
    quality: 'original',
    subtitleStreamIndex: 3,
    audioStreamIndex: 2,
  });
  assert.deepEqual(reportedEvents, [
    { eventName: 'AudioTrackChange', options: { positionSec: 124.5 } },
  ]);

  // Out-of-bounds or negative index does not mutate or emit.
  const invalidEvents: AudioTrackChangeMetadata[] = [];
  const invalid = switchAudioInPlace(hlsAdapter, 5, {
    onProgress: (meta) => invalidEvents.push(meta),
  });
  assert.equal(invalid.switched, false);
  assert.equal(invalid.changed, false);
  assert.equal(hlsAdapter.audioTrack, 1);
  assert.equal(invalidEvents.length, 0);
});

test('switchNativeAudioInPlace and MultiAudioController support native <video>.audioTracks and HLS.js', () => {
  const streams: MediaStream[] = [
    { Index: 0, Type: 'Video', Codec: 'h264' },
    makeAudioStream(1, { Language: 'jpn', Title: 'Japanese', Channels: 6 }),
    makeAudioStream(2, { Language: 'eng', Title: 'English', Channels: 6 }),
    makeAudioStream(3, { Language: 'spa', Title: 'Spanish', Channels: 2 }),
  ];

  // Native <video>.audioTracks fixture.
  const nativeTracks: NativeAudioTrackLike[] = [
    { id: 'audio-1', label: 'Japanese', language: 'ja', enabled: true },
    { id: 'audio-2', label: 'English', language: 'en', enabled: false },
  ];
  const normalized = normalizeNativeAudioTracks(nativeTracks);
  assert.equal(normalized.length, 2);
  assert.equal(normalized[0].lang, 'ja');
  assert.equal(normalized[1].lang, 'en');

  const events: AudioTrackChangeMetadata[] = [];
  const controller = new MultiAudioController({
    streams,
    nativeTracks,
    onProgress: (meta) => events.push(meta),
  });

  assert.equal(controller.getActiveTrackIndex(), 0);
  assert.equal(controller.canSwitchInPlace(2), true);
  assert.equal(controller.canSwitchInPlace(3), false);
  assert.deepEqual(
    Array.from(controller.mapStreams().entries()),
    [
      [1, 0],
      [2, 1],
    ],
  );

  // Switch to English in-place via native <video>.audioTracks.
  const nativeResult = controller.switchToStream(2);
  assert.ok(nativeResult);
  assert.equal(nativeResult.switched, true);
  assert.equal(nativeResult.changed, true);
  assert.equal(nativeTracks[0].enabled, false);
  assert.equal(nativeTracks[1].enabled, true);
  assert.equal(controller.getActiveTrackIndex(), 1);
  assert.equal(events.length, 1);
  assert.equal(events[0].eventName, 'AudioTrackChange');
  assert.equal(events[0].audioStreamIndex, 2);

  // Requesting Spanish (absent from manifest) returns null -> caller renegotiates.
  assert.equal(controller.switchToStream(3), null);
  assert.equal(events.length, 1);

  // Direct switchNativeAudioInPlace rejects single-track lists.
  const singleNative: NativeAudioTrackLike[] = [
    { id: 'audio-1', label: 'Japanese', language: 'ja', enabled: true },
  ];
  assert.equal(switchNativeAudioInPlace(singleNative, 0).switched, false);

  // Switching controller to HLS.js adapter delegates to switchAudioInPlace.
  const hlsAdapter: HlsAudioAdapter = {
    audioTrack: 1,
    audioTracks: [
      { id: 0, name: 'Japanese #1', lang: 'ja' },
      { id: 1, name: 'English #2', lang: 'en' },
    ],
  };
  controller.attachNative(null);
  controller.attachHls(hlsAdapter);
  const hlsResult = controller.switchToStream(1);
  assert.ok(hlsResult);
  assert.equal(hlsAdapter.audioTrack, 0);
  assert.equal(hlsResult.metadata.previousTrackIndex, 1);
  assert.equal(hlsResult.metadata.targetTrackIndex, 0);
  assert.equal(events.length, 2);
});

test('mapAudioStreamsToHlsTracks maps unlabeled multi-audio tracks by order when lengths match', () => {
  const streams = [
    makeAudioStream(1),
    makeAudioStream(2),
  ];
  const unlabeledTracks: HlsAudioTrackLike[] = [
    { id: 0, name: '' },
    { id: 1, name: '' },
  ];
  const mapping = mapAudioStreamsToHlsTracks(streams, unlabeledTracks);
  assert.deepEqual(Array.from(mapping.entries()), [
    [1, 0],
    [2, 1],
  ]);
});
