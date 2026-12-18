import assert from 'node:assert/strict';
import test from 'node:test';
import { availableExternalPlayers, externalPlaybackPlatform, externalPlaybackURL } from './externalPlayback.ts';

const origin = 'https://player.test';
const source = `${origin}/media/v1/assets/7/direct?ticket=signed-token`;

test('offers only known handlers on the current platform, always with manual fallback', () => {
  assert.equal(externalPlaybackPlatform('Macintosh', 5), 'ios');
  assert.equal(externalPlaybackPlatform('Macintosh', 0), 'mac');
  assert.equal(externalPlaybackPlatform('Linux Android', 5), 'android');
  assert.deepEqual(availableExternalPlayers('mac').map(({ id }) => id), ['manual', 'iina', 'infuse', 'mpv']);
  assert.equal(externalPlaybackURL('iina', source, origin, 'windows'), null);
  assert.equal(externalPlaybackURL('manual', source, origin, 'mac'), null);
});

test('constructs fixed handlers only for a same-origin signed inline asset', () => {
  assert.equal(externalPlaybackURL('iina', source, origin, 'mac'), `iina://weblink?url=${encodeURIComponent(source)}`);
  assert.match(externalPlaybackURL('vlc', source, origin, 'android')!, /package=org\.videolan\.vlc/);
  for (const invalid of [source.replace('player.test', 'wrong.test'), source.replace('/direct', '/download'), source.replace('?ticket=signed-token', ''), `${source}#fragment`, 'file:///tmp/video', 'javascript:alert(0)']) {
    assert.equal(externalPlaybackURL('iina', invalid, origin, 'mac'), null);
  }
});
