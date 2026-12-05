import assert from 'node:assert/strict';
import test from 'node:test';
import {
  normalizeRelocationPathInput,
  parseRootRelocationPreview,
  parseRootRelocationResponse,
  validateRelocationPathDraft,
} from './rootRelocation.ts';

test('validateRelocationPathDraft rejects empty, relative, traversal, and unchanged paths', () => {
  assert.ok(validateRelocationPathDraft('', '/mnt/nas1/movies'));
  assert.ok(validateRelocationPathDraft('mnt/nas2/movies', '/mnt/nas1/movies'));
  assert.ok(validateRelocationPathDraft('/mnt/nas2/../movies', '/mnt/nas1/movies'));
  assert.ok(validateRelocationPathDraft('/mnt/nas1/movies/', '/mnt/nas1/movies'));
  assert.equal(validateRelocationPathDraft('/mnt/nas2/movies', '/mnt/nas1/movies'), null);
  assert.equal(normalizeRelocationPathInput('/mnt/nas2/movies///'), '/mnt/nas2/movies');
  assert.equal(normalizeRelocationPathInput('/'), '/');
});

test('parseRootRelocationPreview accepts complete preview payload and rejects malformed ones', () => {
  const valid = {
    Preview: {
      RootId: 'root-1',
      LibraryId: 'lib-1',
      Revision: '9007199254740993',
      LibraryRevision: '12',
      CurrentPath: '/mnt/nas1/movies',
      NewPath: '/mnt/nas2/movies',
      NewAllowedPath: '/mnt/nas2',
      NewRelativePath: 'movies',
      ItemCount: 42,
      ImageCount: 84,
      SubtitleCount: 10,
      DetachedSubtitleCount: 3,
      DetachedMetadataEnabled: true,
      OverlappingLibraries: ['Shared'],
      Busy: false,
    },
  };
  const parsed = parseRootRelocationPreview(valid, 'lib-1', 'root-1');
  assert.ok(parsed);
  assert.equal(parsed.ItemCount, 42);
  assert.equal(parsed.DetachedMetadataEnabled, true);
  assert.deepEqual(parsed.OverlappingLibraries, ['Shared']);

  // Mismatched root/library IDs
  assert.equal(parseRootRelocationPreview(valid, 'lib-2', 'root-1'), null);
  assert.equal(parseRootRelocationPreview(valid, 'lib-1', 'root-2'), null);

  // Inconsistent NewPath vs NewAllowedPath/NewRelativePath
  assert.equal(parseRootRelocationPreview({
    Preview: { ...valid.Preview, NewPath: '/mnt/other/movies' },
  }, 'lib-1', 'root-1'), null);

  // Negative count
  assert.equal(parseRootRelocationPreview({
    Preview: { ...valid.Preview, ItemCount: -1 },
  }, 'lib-1', 'root-1'), null);

  // Unknown field
  assert.equal(parseRootRelocationPreview({
    Preview: { ...valid.Preview, Extra: true },
  }, 'lib-1', 'root-1'), null);
});

test('parseRootRelocationResponse validates successor revision and optional scan error', () => {
  const valid = {
    Relocation: {
      Root: {
        Id: 'root-1',
        LibraryId: 'lib-1',
        Path: '/mnt/nas2/movies',
        AllowedPath: '/mnt/nas2',
        RelativePath: 'movies',
        Revision: '9007199254740994',
      },
      LibraryRevision: '13',
      PreviousPath: '/mnt/nas1/movies',
      RemappedItems: 42,
      PreservedItems: 42,
      DetachedMetadataEnabled: true,
    },
    ScanError: { Code: 'scan_busy', Message: 'Busy' },
  };
  const parsed = parseRootRelocationResponse(valid, 'lib-1', 'root-1', '9007199254740993');
  assert.ok(parsed);
  assert.equal(parsed.Relocation.Root.Path, '/mnt/nas2/movies');
  assert.equal(parsed.ScanError?.Code, 'scan_busy');
  assert.equal(parsed.HasJob, false);

  // Wrong successor revision must be rejected
  assert.equal(parseRootRelocationResponse(valid, 'lib-1', 'root-1', '9007199254740994'), null);

  // Root ID mismatch must be rejected
  assert.equal(parseRootRelocationResponse(valid, 'lib-1', 'root-other', '9007199254740993'), null);
});
