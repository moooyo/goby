import assert from 'node:assert/strict';
import test from 'node:test';
import {
  digitKeyToSeekMs,
  resolveModalShortcutAction,
  shouldIgnorePlayerShortcut,
  type ShortcutTargetLike,
} from './playerShortcuts.ts';

function fakeTarget(tagName: string, extra: Partial<ShortcutTargetLike> = {}): ShortcutTargetLike {
  return {
    tagName,
    closest(selector: string) {
      const lower = tagName.toLowerCase();
      return selector.split(',').some((s) => s.trim() === lower) ? this : null;
    },
    ...extra,
  };
}

test('shouldIgnorePlayerShortcut suppresses form inputs, allows non-activation keys on buttons, and always allows Escape', () => {
  const input = fakeTarget('INPUT');
  const select = fakeTarget('SELECT');
  const button = fakeTarget('BUTTON');
  const editable = fakeTarget('DIV', { isContentEditable: true });
  const body = fakeTarget('BODY');

  // Editable controls block normal shortcuts, except Escape.
  assert.equal(shouldIgnorePlayerShortcut({ key: ' ', target: input }), true);
  assert.equal(shouldIgnorePlayerShortcut({ key: 'ArrowRight', target: select }), true);
  assert.equal(shouldIgnorePlayerShortcut({ key: 'f', target: editable }), true);
  assert.equal(shouldIgnorePlayerShortcut({ key: 'Escape', target: input }), false);

  // Focused buttons allow non-activation shortcuts (fixing the button focus trap),
  // while leaving Space/Enter for keyboard button activation.
  assert.equal(shouldIgnorePlayerShortcut({ key: ']', target: button }), false);
  assert.equal(shouldIgnorePlayerShortcut({ key: 'ArrowLeft', target: button }), false);
  assert.equal(shouldIgnorePlayerShortcut({ key: 'ArrowUp', target: button }), false);
  assert.equal(shouldIgnorePlayerShortcut({ key: 'f', target: button }), false);
  assert.equal(shouldIgnorePlayerShortcut({ key: '?', target: button }), false);
  assert.equal(shouldIgnorePlayerShortcut({ key: 'Escape', target: button }), false);
  assert.equal(shouldIgnorePlayerShortcut({ key: ' ', target: button }), true);
  assert.equal(shouldIgnorePlayerShortcut({ key: 'Enter', target: button }), true);

  // Normal body target allows Space and modified keys are ignored.
  assert.equal(shouldIgnorePlayerShortcut({ key: ' ', target: body }), false);
  assert.equal(shouldIgnorePlayerShortcut({ key: 'f', ctrlKey: true, target: body }), true);
  assert.equal(shouldIgnorePlayerShortcut({ key: 'r', metaKey: true, target: body }), true);
  assert.equal(shouldIgnorePlayerShortcut({ key: 'ArrowLeft', altKey: true, target: body }), true);
});

test('digitKeyToSeekMs maps 0-9 to 0%-90% of duration and rejects non-digits or invalid durations', () => {
  assert.equal(digitKeyToSeekMs('0', 100_000), 0);
  assert.equal(digitKeyToSeekMs('5', 100_000), 50_000);
  assert.equal(digitKeyToSeekMs('9', 100_000), 90_000);
  assert.equal(digitKeyToSeekMs('a', 100_000), null);
  assert.equal(digitKeyToSeekMs('10', 100_000), null);
  assert.equal(digitKeyToSeekMs('3', 0), null);
  assert.equal(digitKeyToSeekMs('3', Number.NaN), null);
});

test('resolveModalShortcutAction blocks all playback shortcuts while shortcuts or mobile sheet modal is open', () => {
  // No modal open -> passthrough.
  assert.equal(
    resolveModalShortcutAction({ key: ' ', showShortcuts: false, showMobileSheet: false }),
    'passthrough',
  );
  assert.equal(
    resolveModalShortcutAction({ key: 'f', showShortcuts: false, showMobileSheet: false }),
    'passthrough',
  );

  // Shortcuts modal open: Escape closes, ? toggles, all playback keys blocked.
  assert.equal(
    resolveModalShortcutAction({ key: 'Escape', showShortcuts: true, showMobileSheet: false }),
    'close_modal',
  );
  assert.equal(
    resolveModalShortcutAction({ key: '?', showShortcuts: true, showMobileSheet: false }),
    'toggle_shortcuts',
  );
  for (const key of [' ', 'k', 'j', 'l', 'n', 'N', 'f', 'F', 'm', 'c', 's', '0', 'ArrowLeft', 'ArrowRight']) {
    assert.equal(
      resolveModalShortcutAction({ key, showShortcuts: true, showMobileSheet: false }),
      'block',
      `Expected key "${key}" to be blocked while shortcuts modal is open`,
    );
  }

  // Mobile sheet open: Escape closes, playback keys and ? are blocked.
  assert.equal(
    resolveModalShortcutAction({ key: 'Escape', showShortcuts: false, showMobileSheet: true }),
    'close_modal',
  );
  for (const key of [' ', 'j', 'l', 'n', 'f', '?', 'ArrowUp']) {
    assert.equal(
      resolveModalShortcutAction({ key, showShortcuts: false, showMobileSheet: true }),
      'block',
      `Expected key "${key}" to be blocked while mobile sheet is open`,
    );
  }

  // Episode drawer open: Escape and E close, all playback shortcuts are blocked.
  assert.equal(
    resolveModalShortcutAction({
      key: 'Escape',
      showShortcuts: false,
      showMobileSheet: false,
      showEpisodes: true,
    }),
    'close_modal',
  );
  assert.equal(
    resolveModalShortcutAction({
      key: 'e',
      showShortcuts: false,
      showMobileSheet: false,
      showEpisodes: true,
    }),
    'close_modal',
  );
  for (const key of [' ', 'j', 'l', 'n', 'f', '0', 'ArrowLeft']) {
    assert.equal(
      resolveModalShortcutAction({
        key,
        showShortcuts: false,
        showMobileSheet: false,
        showEpisodes: true,
      }),
      'block',
      `Expected key "${key}" to be blocked while episode drawer is open`,
    );
  }

  // Any glass player panel (subtitles, danmaku, audio, speed, quality, more): Escape closes, playback keys blocked.
  assert.equal(
    resolveModalShortcutAction({
      key: 'Escape',
      showShortcuts: false,
      showMobileSheet: false,
      hasOpenPanel: true,
    }),
    'close_modal',
  );
  assert.equal(
    resolveModalShortcutAction({
      key: 'd',
      showShortcuts: false,
      showMobileSheet: false,
      hasOpenPanel: true,
      isDanmakuPanel: true,
    }),
    'close_modal',
  );
  for (const key of [' ', 'k', 'j', 'l', 'n', 'f', 'm', 'c', 's', '0', 'ArrowLeft']) {
    assert.equal(
      resolveModalShortcutAction({
        key,
        showShortcuts: false,
        showMobileSheet: false,
        hasOpenPanel: true,
      }),
      'block',
      `Expected key "${key}" to be blocked while a player panel is open`,
    );
  }
});
