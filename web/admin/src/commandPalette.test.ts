import assert from 'node:assert/strict';
import test from 'node:test';
import {
  buildAdminCommands,
  buildCatalogSearchCommands,
  filterAdminCommands,
} from './commandPalette.ts';

test('buildAdminCommands exposes all 6 sections, diagnostics shortcuts, quick scan, and theme toggle', () => {
  const libs = [
    { id: 1, name: 'Movies', kind: 'movie' as const },
    { id: 2, name: 'Anime', kind: 'tv' as const },
  ];
  const darkCmds = buildAdminCommands('dark', libs);
  const sections = darkCmds
    .filter((c) => c.action.kind === 'section')
    .map((c) => (c.action.kind === 'section' ? c.action.section : ''));
  assert.deepEqual(sections, [
    'overview',
    'users',
    'libraries',
    'metadata',
    'diagnostics',
    'playback',
  ]);
  const themeCmd = darkCmds.find((c) => c.action.kind === 'toggle_theme');
  assert.equal(themeCmd?.label, 'Switch to Light Theme');

  const scanCmds = darkCmds.filter((c) => c.action.kind === 'scan_library');
  assert.equal(scanCmds.length, 2);
  assert.equal(scanCmds[0]?.label, 'Scan Library: Movies');
  assert.ok(darkCmds.some((c) => c.action.kind === 'open_failed_jobs'));

  const lightCmds = buildAdminCommands('light');
  assert.equal(
    lightCmds.find((c) => c.action.kind === 'toggle_theme')?.label,
    'Switch to Dark Theme',
  );
});

test('filterAdminCommands matches multi-token queries across label, hint, and keywords', () => {
  const cmds = buildAdminCommands('dark', [{ id: 7, name: 'Sci-Fi', kind: 'movie' }]);
  assert.equal(filterAdminCommands(cmds, '').length, cmds.length);

  const probeHits = filterAdminCommands(cmds, 'failed probe');
  assert.equal(probeHits.length, 1);
  assert.equal(probeHits[0]?.id, 'diag:probe_failed');

  const scanHits = filterAdminCommands(cmds, 'scan sci-fi');
  assert.equal(scanHits.length, 1);
  assert.equal(scanHits[0]?.id, 'action:scan:7');

  assert.equal(filterAdminCommands(cmds, 'nonexistent-xyz').length, 0);
});

test('buildCatalogSearchCommands maps catalog items to metadata_item actions', () => {
  const cmds = buildCatalogSearchCommands([
    { id: 42, title: 'The Matrix', kind: 'movie', release_year: 1999 },
    { id: 99, title: 'Untitled', kind: 'episode' },
  ]);
  assert.equal(cmds.length, 2);
  assert.deepEqual(cmds[0]?.action, { kind: 'metadata_item', itemId: 42 });
  assert.equal(cmds[0]?.group, 'Catalog');
  assert.match(cmds[0]?.hint ?? '', /1999/);
  assert.match(cmds[1]?.hint ?? '', /#99/);
});
