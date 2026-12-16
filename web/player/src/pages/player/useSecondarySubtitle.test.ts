import assert from 'node:assert/strict';
import test from 'node:test';
import { resolveSecondarySubtitleSource } from './useSecondarySubtitle.ts';

test('resolveSecondarySubtitleSource stabilizes identity key across ticket rotations on renegotiation', () => {
  const resolveMediaUrl = (raw: string) => `https://goby.local${raw}`;

  const before = resolveSecondarySubtitleSource(
    {
      subtitle_tracks: [
        {
          index: 1,
          codec: 'vtt',
          url: '/media/v1/blobs/sub1.vtt?store=derived&ticket=old-ticket',
          is_default: false,
          is_forced: false,
          is_external: false,
        },
        {
          index: 2,
          codec: 'srt',
          url: '/media/v1/blobs/sub2.srt?store=derived&ticket=old-ticket',
          is_default: false,
          is_forced: false,
          is_external: false,
        },
      ],
    },
    2,
    resolveMediaUrl,
  );

  const afterRenegotiate = resolveSecondarySubtitleSource(
    {
      subtitle_tracks: [
        {
          index: 1,
          codec: 'vtt',
          url: '/media/v1/blobs/sub1.vtt?store=derived&ticket=new-ticket',
          is_default: false,
          is_forced: false,
          is_external: false,
        },
        {
          index: 2,
          codec: 'srt',
          url: '/media/v1/blobs/sub2.srt?store=derived&ticket=new-ticket',
          is_default: false,
          is_forced: false,
          is_external: false,
        },
      ],
    },
    2,
    resolveMediaUrl,
  );

  const switchedTrack = resolveSecondarySubtitleSource(
    {
      subtitle_tracks: [
        {
          index: 1,
          codec: 'vtt',
          url: '/media/v1/blobs/sub1.vtt?store=derived&ticket=new-ticket',
          is_default: false,
          is_forced: false,
          is_external: false,
        },
        {
          index: 2,
          codec: 'srt',
          url: '/media/v1/blobs/sub2.srt?store=derived&ticket=new-ticket',
          is_default: false,
          is_forced: false,
          is_external: false,
        },
      ],
    },
    1,
    resolveMediaUrl,
  );

  assert.ok(before && afterRenegotiate && switchedTrack);
  assert.notEqual(before.url, afterRenegotiate.url);
  assert.equal(before.identityKey, afterRenegotiate.identityKey);
  assert.notEqual(before.identityKey, switchedTrack.identityKey);

  assert.equal(resolveSecondarySubtitleSource(null, 2, resolveMediaUrl), null);
  assert.equal(
    resolveSecondarySubtitleSource({ subtitle_tracks: [] }, -1, resolveMediaUrl),
    null,
  );
});
