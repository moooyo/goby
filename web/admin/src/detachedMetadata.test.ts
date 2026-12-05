import assert from 'node:assert/strict';
import test from 'node:test';
import {
  parseDetachedMetadataRestoreReport,
  parseDetachedMetadataStatus,
  parseDetachedMetadataSyncReport,
} from './detachedMetadata.ts';

test('parseDetachedMetadataStatus accepts valid status and rejects malformed payloads', () => {
  const valid = {
    Status: {
      Enabled: true,
      TotalFiles: 11,
      TotalBytes: 20480,
      Artwork: { Files: 1, Bytes: 4096 },
      BackgroundClips: { Files: 3, Bytes: 8192 },
      AudioWaveforms: { Files: 3, Bytes: 4096 },
      SubtitleTimelines: { Files: 3, Bytes: 3072 },
      Subtitles: { Files: 1, Bytes: 1024 },
    },
  };
  const parsed = parseDetachedMetadataStatus(valid);
  assert.ok(parsed);
  assert.equal(parsed.Enabled, true);
  assert.equal(parsed.TotalFiles, 11);
  assert.equal(parsed.Subtitles.Bytes, 1024);

  // Reject negative count
  assert.equal(parseDetachedMetadataStatus({
    Status: { ...valid.Status, TotalFiles: -1 },
  }), null);

  // Reject unknown field
  assert.equal(parseDetachedMetadataStatus({
    Status: { ...valid.Status, Path: '/var/lib/goby/metadata' },
  }), null);
});

test('parseDetachedMetadataSyncReport validates direction, dryRun, buckets, and issues', () => {
  const emptyBucket = { Scanned: 1, ToCopy: 1, Copied: 0, Skipped: 0, Missing: 0, Failed: 0, Bytes: 512 };
  const valid = {
    Report: {
      Direction: 'import',
      DryRun: true,
      Artwork: emptyBucket,
      BackgroundClips: emptyBucket,
      AudioWaveforms: emptyBucket,
      SubtitleTimelines: emptyBucket,
      Subtitles: { ...emptyBucket, Failed: 1 },
      Issues: [{ Bucket: 'subtitles', ItemId: 'item-1', Reason: 'target_not_writable' }],
      IssuesTruncated: false,
    },
  };
  const parsed = parseDetachedMetadataSyncReport(valid, 'import', true);
  assert.ok(parsed);
  assert.equal(parsed.Issues.length, 1);
  assert.equal(parsed.Issues[0]?.Reason, 'target_not_writable');

  // Mismatched direction or dryRun must be rejected
  assert.equal(parseDetachedMetadataSyncReport(valid, 'export', true), null);
  assert.equal(parseDetachedMetadataSyncReport(valid, 'import', false), null);

  // Malformed issue rejected
  assert.equal(parseDetachedMetadataSyncReport({
    Report: { ...valid.Report, Issues: [{ Bucket: '', Reason: 'x' }] },
  }, 'import', true), null);
});

test('parseDetachedMetadataRestoreReport validates conflict policy and timestamps', () => {
  const valid = {
    Report: {
      ConflictPolicy: 'skip',
      ArchiveCreatedAt: '2026-12-05T10:00:00Z',
      TotalFiles: 11,
      RestoredFiles: 10,
      SkippedFiles: 0,
      OverwrittenFiles: 0,
      ConflictFiles: 1,
      RestoredBytes: 12345,
      ReconciledSubtitles: 1,
      Artwork: { Files: 1, Bytes: 2000 },
      BackgroundClips: { Files: 3, Bytes: 5000 },
      AudioWaveforms: { Files: 3, Bytes: 2500 },
      SubtitleTimelines: { Files: 3, Bytes: 2000 },
      Subtitles: { Files: 1, Bytes: 845 },
    },
  };
  const parsed = parseDetachedMetadataRestoreReport(valid, 'skip');
  assert.ok(parsed);
  assert.equal(parsed.ReconciledSubtitles, 1);
  assert.equal(parsed.ConflictFiles, 1);

  assert.equal(parseDetachedMetadataRestoreReport(valid, 'overwrite'), null);
  assert.equal(parseDetachedMetadataRestoreReport({
    Report: { ...valid.Report, ArchiveCreatedAt: 'not-a-date' },
  }, 'skip'), null);
});
