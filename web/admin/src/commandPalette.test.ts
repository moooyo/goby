import assert from 'node:assert/strict';
import test from 'node:test';
import { buildAdminCommands, filterAdminCommands } from './commandPalette.ts';

test('buildAdminCommands exposes all 8 sections, diagnostics shortcuts, and theme toggle', () => {
  const darkCmds = buildAdminCommands('dark');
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
    'workers',
    'recovery',
  ]);
  const themeCmd = darkCmds.find((c) => c.action.kind === 'toggle_theme');
  assert.equal(themeCmd?.label, 'Switch to Light Theme');

  const lightCmds = buildAdminCommands('light');
  assert.equal(
    lightCmds.find((c) => c.action.kind === 'toggle_theme')?.label,
    'Switch to Dark Theme',
  );
});

test('filterAdminCommands matches multi-token queries across label, hint, and keywords', () => {
  const cmds = buildAdminCommands('dark');
  assert.equal(filterAdminCommands(cmds, '').length, cmds.length);

  const gpuHits = filterAdminCommands(cmds, 'gpu drain');
  assert.equal(gpuHits.length, 1);
  assert.equal(gpuHits[0]?.id, 'nav:workers');

  const probeHits = filterAdminCommands(cmds, 'failed probe');
  assert.equal(probeHits.length, 1);
  assert.equal(probeHits[0]?.id, 'diag:probe_failed');

  const recoveryHits = filterAdminCommands(cmds, 'offline restore');
  assert.equal(recoveryHits.length, 1);
  assert.equal(recoveryHits[0]?.id, 'nav:recovery');

  assert.equal(filterAdminCommands(cmds, 'nonexistent-xyz').length, 0);
});
