import assert from 'node:assert/strict';
import test from 'node:test';
import { fetchDanmakuComments, normalizeDanmakuComments, searchDanmaku, type DanmakuTarget } from './source.ts';

const BASE = 'https://ddplay-api.7o7o.cc/cors/https://api.dandanplay.net/api/v2';
const SIGNAL = new AbortController().signal;
const EPISODE = { key: '/private/series/episode.mkv', kind: 'episode', title: '葬送的芙莉莲', seasonNumber: 1, episodeNumber: 1, tmdbId: 209867 } as const satisfies DanmakuTarget;
const MOVIE = { key: 'local-id', kind: 'movie', title: 'A Film', tmdbId: 20 } as const satisfies DanmakuTarget;

function group(animeTitle: string, episodeTitle: string, episodeId: number, type?: string) {
  return { animeTitle, type, episodes: [{ episodeId, episodeTitle }] };
}

function reply(payload: unknown): Response {
  return Response.json(payload);
}

test('episode lookup sends only the title, episode number and TMDB parent ID', async (t) => {
  const request = t.mock.method(globalThis, 'fetch', async () => reply({
    success: true,
    animes: [group(EPISODE.title, '第1话 冒险结束', 176170001, 'tvseries')],
  }));
  const result = await searchDanmaku(EPISODE, SIGNAL);
  assert.equal(result.automatic?.episodeId, 176170001);
  assert.deepEqual(result.candidates, [result.automatic]);
  assert.equal(request.mock.callCount(), 1);
  const [url, options] = request.mock.calls[0].arguments as unknown as [string, RequestInit];
  const parsed = new URL(url);
  assert.equal(`${parsed.origin}${parsed.pathname}`, `${BASE}/search/episodes`);
  assert.deepEqual(Object.fromEntries(parsed.searchParams), { anime: EPISODE.title, episode: '1', tmdbId: '209867', tmdbIdType: '0' });
  assert.deepEqual(options, {
    signal: SIGNAL,
    credentials: 'omit',
    referrerPolicy: 'no-referrer',
    redirect: 'error',
    headers: { Accept: 'application/json' },
  });
});

test('film lookup omits the episode parameter and uses movie context instead of episode one', async (t) => {
  const request = t.mock.method(globalThis, 'fetch', async () => reply({ animes: [
    group('A Film', 'Episode 1', 1, 'tvseries'),
    group('A FILM', '正片', 2, 'movie'),
    group('A Film', '预告片', 3, 'movie'),
  ] }));
  const result = await searchDanmaku(MOVIE, SIGNAL);
  assert.equal(result.automatic?.episodeId, 2);
  const [url] = request.mock.calls[0].arguments as unknown as [string];
  assert.deepEqual(Object.fromEntries(new URL(url).searchParams), { anime: 'A Film', tmdbId: '20', tmdbIdType: '1' });
});

test('matching requires an exact normalized title, episode and compatible season', async (t) => {
  t.mock.method(globalThis, 'fetch', async () => reply({ animes: [
    group('FATE／ZERO Season 2', '第1話: title', 1, 'tvseries'),
    group('Fate Zero', 'S02E02 title', 2, 'tvseries'),
    group('Fate Zero', '第1话', 3, 'tvseries'),
    group('Fate Zero Season 2', 'S01E01 title', 4, 'tvseries'),
    group('Fate Zero Season 2 Reloaded', '第1话', 5, 'tvseries'),
    group('Fate Zero Season 2', '1.5', 6, 'tvseries'),
  ] }));
  const target = { ...EPISODE, title: 'Fate / Zero', seasonNumber: 2 };
  assert.equal((await searchDanmaku(target, SIGNAL)).automatic?.episodeId, 1);
  assert.equal((await searchDanmaku({ ...target, seasonNumber: 1 }, SIGNAL)).automatic?.episodeId, 3);
  assert.equal((await searchDanmaku({ ...target, seasonNumber: 3 }, SIGNAL)).automatic, null);
  assert.equal((await searchDanmaku({ ...target, seasonNumber: undefined }, SIGNAL)).automatic, null);
});

test('duplicate exact matches from different episode IDs stay manual', async (t) => {
  t.mock.method(globalThis, 'fetch', async () => reply({ animes: [
    group(EPISODE.title, '第1话', 1), group(EPISODE.title, 'E01', 2), group(EPISODE.title, '第1話', 2),
  ] }));
  const result = await searchDanmaku(EPISODE, SIGNAL);
  assert.equal(result.automatic, null);
  assert.deepEqual(result.candidates.map((candidate) => candidate.episodeId), [1, 2]);
});

test('manual searches do not send stale TMDB context or auto-select', async (t) => {
  const request = t.mock.method(globalThis, 'fetch', async () => reply({ animes: [group('A Film', '正片', 2, 'movie')] }));
  assert.equal((await searchDanmaku(MOVIE, SIGNAL, { title: MOVIE.title, episodeNumber: 1 })).automatic, null);
  await searchDanmaku(EPISODE, SIGNAL, { title: 'Alternate Title', episodeNumber: 12 });
  await searchDanmaku(EPISODE, SIGNAL, { title: 'Alternate Title' });
  const queries = request.mock.calls.map((call) => {
    const [url] = call.arguments as unknown as [string];
    return Object.fromEntries(new URL(url).searchParams);
  });
  assert.deepEqual(queries, [
    { anime: 'A Film' },
    { anime: 'Alternate Title', episode: '12' },
    { anime: 'Alternate Title' },
  ]);
  for (const title of [EPISODE.key, 'C:\\private\\series\\episode.mkv', 'opaque.mkv', 'a'.repeat(40)]) {
    await assert.rejects(searchDanmaku(EPISODE, SIGNAL, { title }), /title is required/);
  }
  assert.equal(request.mock.callCount(), 3);
});

test('comment lookup uses related pools, requests conversion and preserves abort', async (t) => {
  const request = t.mock.method(globalThis, 'fetch', async () => reply({ count: 1, comments: [{ p: '1.5,1,16777215,author', m: '好耶' }] }));
  assert.deepEqual(await fetchDanmakuComments(176170001, SIGNAL), [{ time: 1.5, mode: 'scroll', color: '#ffffff', text: '好耶' }]);
  const [url, options] = request.mock.calls[0].arguments as unknown as [string, RequestInit];
  assert.equal(url, `${BASE}/comment/176170001?withRelated=true&chConvert=1`);
  assert.equal(options.signal, SIGNAL);
  assert.equal(options.credentials, 'omit');
});

test('comment normalization keeps bounded, sorted, plain text only', () => {
  const comments = normalizeDanmakuComments({ comments: [
    { p: '2.5,4,0,author', m: ' Bottom\nx ' },
    { p: '0,5,255,author', m: '<img src=x>' },
    { p: '1,1,65280,author', m: 'X'.repeat(199) + '😀' },
    { p: '-1,1,0', m: 'negative' },
    { p: '1,1,16777216', m: 'invalid RGB' },
    { p: '1,7,0', m: 'unsupported mode' },
    { p: '86401,1,0', m: 'outside timeline' },
    { p: '1,1', m: 'absent RGB' },
    { p: '1,1,0', m: '\n\t' },
    null,
  ] });
  assert.deepEqual(comments, [
    { time: 0, mode: 'top', color: '#0000ff', text: '<img src=x>' },
    { time: 1, mode: 'scroll', color: '#00ff00', text: 'X'.repeat(199) },
    { time: 2.5, mode: 'bottom', color: '#000000', text: 'Bottom x' },
  ]);
  assert.deepEqual(normalizeDanmakuComments({ comments: [] }), []);
  assert.throws(() => normalizeDanmakuComments({ success: false, comments: [] }), /Invalid danmaku/);
});

test('non-OK and malformed provider results are errors rather than empty matches', async (t) => {
  const request = t.mock.method(globalThis, 'fetch', async () => new Response(null, { status: 503 }));
  await assert.rejects(searchDanmaku(MOVIE, SIGNAL), /HTTP 503/);
  request.mock.mockImplementation(async () => reply({ success: false, animes: [] }));
  await assert.rejects(searchDanmaku(MOVIE, SIGNAL), /Invalid danmaku search response/);
});
