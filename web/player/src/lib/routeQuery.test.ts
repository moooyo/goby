import assert from 'node:assert/strict';
import test from 'node:test';
import {
  DEFAULT_LIBRARY_QUERY,
  parseGenreQuery,
  parseItemSeasonQuery,
  parseLibraryQuery,
  parseSearchQuery,
  parseVideoBrowseQuery,
  ScrollPositionCache,
  serializeGenreQuery,
  serializeItemSeasonQuery,
  serializeLibraryQuery,
  serializeSearchQuery,
  serializeVideoBrowseQuery,
} from './routeQuery.ts';

test('parseLibraryQuery and serializeLibraryQuery round-trip filters, sort, and page cleanly', () => {
  assert.deepEqual(parseLibraryQuery(undefined), DEFAULT_LIBRARY_QUERY);
  assert.equal(DEFAULT_LIBRARY_QUERY.sortBy, 'added_at');
  assert.equal(DEFAULT_LIBRARY_QUERY.desc, true);
  assert.equal(serializeLibraryQuery(DEFAULT_LIBRARY_QUERY), '');

  const state = {
    kind: 'movie' as const,
    sortBy: 'premiere_date' as const,
    desc: true,
    status: 'unwatched' as const,
    favoriteOnly: true,
    minHeight: '2160' as const,
    videoRange: 'dv' as const,
    codec: 'hevc' as const,
    decade: '2010s' as const,
    genre: 'Sci-Fi',
    tag: 'hdr',
    page: 3,
  };

  const encoded = serializeLibraryQuery(state);
  assert.equal(
    encoded,
    'kind=movie&sort=premiere_date&status=unwatched&fav=1&res=2160&range=dv&codec=hevc&decade=2010s&genre=Sci-Fi&tag=hdr&page=3',
  );
  assert.deepEqual(parseLibraryQuery(encoded), state);
  assert.deepEqual(parseLibraryQuery(`?${encoded}`), state);

  // Title sort defaults to ascending and round-trips cleanly without an explicit desc param.
  const titleState = { ...DEFAULT_LIBRARY_QUERY, sortBy: 'sort_title' as const, desc: false };
  assert.equal(serializeLibraryQuery(titleState), 'sort=sort_title');
  assert.deepEqual(parseLibraryQuery('sort=sort_title'), titleState);

  // Non-default sort directions serialize explicitly.
  const addedAsc = { ...DEFAULT_LIBRARY_QUERY, sortBy: 'added_at' as const, desc: false };
  assert.equal(serializeLibraryQuery(addedAsc), 'desc=0');
  assert.deepEqual(parseLibraryQuery('desc=0'), addedAsc);
});

test('parseLibraryQuery falls back safely on invalid parameter values', () => {
  const parsed = parseLibraryQuery('kind=unknown&sort=bogus&status=maybe&res=999&range=sdr&codec=divx&decade=1800s&page=-4');
  assert.deepEqual(parsed, DEFAULT_LIBRARY_QUERY);
});

test('parseVideoBrowseQuery and serializeVideoBrowseQuery round-trip videoRange and minHeight', () => {
  const encoded = serializeVideoBrowseQuery({ year: 2025, videoRange: 'hlg', page: 2 });
  assert.equal(encoded, 'browse=1&year=2025&range=hlg&page=2');
  const parsed = parseVideoBrowseQuery(encoded);
  assert.equal(parsed?.year, 2025);
  assert.equal(parsed?.videoRange, 'hlg');
  assert.equal(parsed?.minHeight, undefined);
  assert.equal(parsed?.page, 2);

  const parsedInvalid = parseVideoBrowseQuery('browse=1&range=unknown&min_height=2160');
  assert.equal(parsedInvalid?.videoRange, undefined);
  assert.equal(parsedInvalid?.minHeight, 2160);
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

test('genre links retain exact names and a bounded positive page', () => {
  const encoded = serializeGenreQuery('科幻 & 奇幻', 2);
  assert.deepEqual(parseGenreQuery(encoded), { genre: '科幻 & 奇幻', page: 2 });
  assert.deepEqual(parseGenreQuery('?genre=Science+Fiction&page=-1'), { genre: 'Science Fiction', page: 1 });
  assert.deepEqual(parseGenreQuery('genre=Drama&page=999999'), { genre: 'Drama', page: 25001 });
  assert.equal(parseGenreQuery('q=Drama&genre=+'), null);
});

test('parseItemSeasonQuery and serializeItemSeasonQuery round-trip positive season IDs and reject invalid values', () => {
  assert.equal(parseItemSeasonQuery(undefined), undefined);
  assert.equal(parseItemSeasonQuery(''), undefined);
  assert.equal(parseItemSeasonQuery('season=202'), 202);
  assert.equal(parseItemSeasonQuery('?season=202'), 202);
  assert.equal(parseItemSeasonQuery('foo=bar&season=42'), 42);
  assert.equal(parseItemSeasonQuery('season=0'), undefined);
  assert.equal(parseItemSeasonQuery('season=-5'), undefined);
  assert.equal(parseItemSeasonQuery('season=12abc'), undefined);
  assert.equal(parseItemSeasonQuery('season=abc'), undefined);

  assert.equal(serializeItemSeasonQuery(202), 'season=202');
  assert.equal(serializeItemSeasonQuery(null), '');
  assert.equal(serializeItemSeasonQuery(undefined), '');
  assert.equal(serializeItemSeasonQuery(0), '');
  assert.equal(serializeItemSeasonQuery(-3), '');
});

test('ScrollPositionCache stores per-hash scrollY with bounded LRU eviction', () => {
  const cache = new ScrollPositionCache(3);
  cache.save('#/home', 120.4);
  cache.save('#/library/1', 480);
  cache.save('#/item/200?season=202', 915.7);
  assert.equal(cache.size, 3);
  assert.equal(cache.get('#/home'), 120);
  assert.equal(cache.get('#/item/200?season=202'), 916);

  // Updating #/home refreshes its recency so #/library/1 is evicted next.
  cache.save('#/home', 300);
  cache.save('#/search?q=dune', 50);
  assert.equal(cache.size, 3);
  assert.equal(cache.get('#/library/1'), undefined);
  assert.equal(cache.get('#/home'), 300);
  assert.equal(cache.get('#/search?q=dune'), 50);

  // Invalid inputs are ignored safely.
  cache.save('', 100);
  cache.save('#/bad', -10);
  cache.save('#/nan', Number.NaN);
  assert.equal(cache.get('#/bad'), undefined);
  assert.equal(cache.get('#/nan'), undefined);
});
