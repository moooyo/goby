import assert from 'node:assert/strict';
import test from 'node:test';
import {
  buildAdminCommands,
  buildCatalogSearchCommands,
  filterAdminCommands,
} from './commandPalette.ts';

test('buildAdminCommands exposes all 6 sections, diagnostics shortcuts, quick scan, theme toggle, and logout', () => {
  const libs = [
    { id: 1, name: '电影库', kind: 'movie' as const },
    { id: 2, name: '番剧库', kind: 'tv' as const },
  ];
  const darkCmds = buildAdminCommands('dark', libs);
  const sections = darkCmds
    .filter((c) => c.action.kind === 'section')
    .map((c) => (c.action.kind === 'section' ? c.action.section : ''));
  assert.deepEqual(sections, [
    'overview',
    'libraries',
    'metadata',
    'diagnostics',
    'users',
    'playback',
  ]);

  const themeCmd = darkCmds.find((c) => c.action.kind === 'toggle_theme');
  assert.equal(themeCmd?.label, '切换到浅色主题');

  const logoutCmd = darkCmds.find((c) => c.action.kind === 'logout');
  assert.equal(logoutCmd?.label, '退出登录');

  const scanCmds = darkCmds.filter((c) => c.action.kind === 'scan_library');
  assert.equal(scanCmds.length, 2);
  assert.equal(scanCmds[0]?.label, '扫描媒体库：电影库');
  assert.ok(darkCmds.some((c) => c.action.kind === 'open_failed_jobs'));

  const lightCmds = buildAdminCommands('light');
  assert.equal(
    lightCmds.find((c) => c.action.kind === 'toggle_theme')?.label,
    '切换到深色主题',
  );
});

test('filterAdminCommands supports Design 3 Chinese and pinyin aliases', () => {
  const cmds = buildAdminCommands('dark', [{ id: 7, name: 'Sci-Fi', kind: 'movie' }]);
  assert.equal(filterAdminCommands(cmds, '').length, cmds.length);

  assert.equal(filterAdminCommands(cmds, 'gailan')[0]?.id, 'nav:overview');
  assert.equal(filterAdminCommands(cmds, 'meitiku')[0]?.id, 'nav:libraries');
  assert.equal(filterAdminCommands(cmds, 'yonghu')[0]?.id, 'nav:users');
  assert.equal(filterAdminCommands(cmds, '账户')[0]?.id, 'nav:users');
  assert.equal(filterAdminCommands(cmds, '设备')[0]?.id, 'nav:users');
  assert.equal(filterAdminCommands(cmds, '会话')[0]?.id, 'nav:users');
  assert.equal(filterAdminCommands(cmds, '登录')[0]?.id, 'nav:users');
  assert.equal(filterAdminCommands(cmds, 'zhenduan')[0]?.id, 'nav:diagnostics');
  assert.equal(filterAdminCommands(cmds, 'saomiao')[0]?.id, 'nav:libraries');
  assert.equal(filterAdminCommands(cmds, '硬件加速')[0]?.id, 'nav:playback');
  assert.equal(filterAdminCommands(cmds, '转码')[0]?.id, 'nav:playback');
  assert.equal(filterAdminCommands(cmds, '元数据')[0]?.id, 'nav:metadata');
  assert.equal(filterAdminCommands(cmds, '在线提供方')[0]?.id, 'nav:metadata');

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
  assert.equal(cmds[0]?.group, '媒体目录');
  assert.match(cmds[0]?.hint ?? '', /1999/);
  assert.match(cmds[1]?.hint ?? '', /#99/);
});
