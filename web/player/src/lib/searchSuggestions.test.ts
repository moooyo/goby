import assert from 'node:assert/strict';
import test from 'node:test';
import { loadRecentSearches, rememberSearch, saveRecentSearches, suggestSearchTitles } from './searchSuggestions.ts';

function memoryStorage() {
  const values = new Map<string, string>();
  return {
    values,
    getItem: (key: string) => values.get(key) ?? null,
    setItem: (key: string, value: string) => values.set(key, value),
    removeItem: (key: string) => { values.delete(key); },
  };
}

test('remembers trimmed, unique terms most recently used first and only retains eight', () => {
  const terms = ['Old', '旅程', ...Array.from({ length: 10 }, (_, i) => `Title ${i}`)];
  assert.deepEqual(rememberSearch(terms, ' old '), ['old', '旅程', 'Title 0', 'Title 1', 'Title 2', 'Title 3', 'Title 4', 'Title 5']);
  assert.deepEqual(rememberSearch(['航行'], '  '), ['航行']);
});

test('isolates recent searches per account and clears only the selected account', () => {
  const storage = memoryStorage();
  saveRecentSearches(1, ['Star'], storage);
  saveRecentSearches(2, ['Orbit'], storage);
  assert.deepEqual(loadRecentSearches(1, storage), ['Star']);
  saveRecentSearches(1, [], storage);
  assert.deepEqual(loadRecentSearches(1, storage), []);
  assert.deepEqual(loadRecentSearches(2, storage), ['Orbit']);
});

test('ignores malformed and repeated stored values; title suggestions omit the current and recent terms', () => {
  const storage = memoryStorage();
  saveRecentSearches(1, ['Find'], storage);
  const key = [...storage.values.keys()][0]!;
  storage.values.set(key, JSON.stringify(['  Night  ', 42, '', 'night']));
  assert.deepEqual(loadRecentSearches(1, storage), ['Night']);
  storage.values.set(key, 'invalid');
  assert.deepEqual(loadRecentSearches(1, storage), []);
  assert.deepEqual(suggestSearchTitles(['星', 'NIGHT', ' Dawn ', 'dawn', 'Horizon'], ' 星 ', ['Night']), ['Dawn', 'Horizon']);
});
