import assert from 'node:assert/strict';
import test from 'node:test';
import {
  DEFAULT_LIBRARY_QUERY,
  parseLibraryQuery,
  parseSearchQuery,
  serializeLibraryQuery,
  serializeSearchQuery,
} from './routeQuery.ts';

test('parseLibraryQuery and serializeLibraryQuery round-trip filters, sort, and page cleanly', () => {
  assert.deepEqual(parseLibraryQuery(undefined), DEFAULT_LIBRARY_QUERY);
  assert.equal(serializeLibraryQuery(DEFAULT_LIBRARY_QUERY), '');

  const state = {
    kind: 'movie' as const,
    sortBy: 'premiere_date' as const,
    desc: true,
    status: 'unwatched' as const,
    favoriteOnly: true,
    minHeight: '2160' as const,
    codec: 'hevc' as const,
    decade: '2010s' as const,
    genre: 'Sci-Fi',
    tag: 'hdr',
    page: 3,
  };

  const encoded = serializeLibraryQuery(state);
  assert.equal(
    encoded,
    'kind=movie&sort=premiere_date&desc=1&status=unwatched&fav=1&res=2160&codec=hevc&decade=2010s&genre=Sci-Fi&tag=hdr&page=3',
  );
  assert.deepEqual(parseLibraryQuery(encoded), state);
  assert.deepEqual(parseLibraryQuery(`?${encoded}`), state);
});

test('parseLibraryQuery falls back safely on invalid parameter values', () => {
  const parsed = parseLibraryQuery('kind=unknown&sort=bogus&status=maybe&res=999&codec=divx&decade=1800s&page=-4');
  assert.deepEqual(parsed, DEFAULT_LIBRARY_QUERY);
});

test('parseSearchQuery and serializeSearchQuery handle query text and media kinds including album/track', () => {
  assert.deepEqual(parseSearchQuery(undefined), { q: '' });
  assert.equal(serializeSearchQuery({ q: '   ' }), '');

  const encoded = serializeSearchQuery({ q: '  Discovery  ', kind: 'album' });
  assert.equal(encoded, 'q=Discovery&kind=album');
  assert.deepEqual(parseSearchQuery(encoded), { q: 'Discovery', kind: 'album' });

  const trackEncoded = serializeSearchQuery({ q: 'Aerodynamic', kind: 'track' });
  assert.deepEqual(parseSearchQuery(trackEncoded), { q: 'Aerodynamic', kind: 'track' });

  assert.deepEqual(parseSearchQuery('q=Matrix&kind=invalid'), { q: 'Matrix', kind: undefined });
});
