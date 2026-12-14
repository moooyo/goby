import assert from 'node:assert/strict';
import test from 'node:test';
import { isPlayerFullscreenActive, togglePlayerFullscreen } from './fullscreen.ts';

test('togglePlayerFullscreen uses standard stage requestFullscreen/exitFullscreen when available', () => {
  let entered = 0;
  let exited = 0;
  const stage = {
    requestFullscreen: () => {
      entered += 1;
      return Promise.resolve();
    },
  };
  const doc = {
    fullscreenElement: null as Element | null,
    exitFullscreen: () => {
      exited += 1;
      return Promise.resolve();
    },
  };

  assert.equal(isPlayerFullscreenActive(doc, null), false);
  assert.equal(togglePlayerFullscreen(doc, stage, null), 'entered_stage');
  assert.equal(entered, 1);

  doc.fullscreenElement = {} as Element;
  assert.equal(isPlayerFullscreenActive(doc, null), true);
  assert.equal(togglePlayerFullscreen(doc, stage, null), 'exited');
  assert.equal(exited, 1);
});

test('togglePlayerFullscreen falls back to iOS Safari webkitEnterFullscreen/webkitExitFullscreen', () => {
  let iosEntered = 0;
  let iosExited = 0;
  const video = {
    webkitDisplayingFullscreen: false,
    webkitEnterFullscreen: () => {
      iosEntered += 1;
    },
    webkitExitFullscreen: () => {
      iosExited += 1;
    },
  };
  const doc = { fullscreenElement: null };
  const stage = {}; // iPhone Safari lacks stage.requestFullscreen

  assert.equal(togglePlayerFullscreen(doc, stage, video), 'entered_ios_video');
  assert.equal(iosEntered, 1);

  video.webkitDisplayingFullscreen = true;
  assert.equal(isPlayerFullscreenActive(doc, video), true);
  assert.equal(togglePlayerFullscreen(doc, stage, video), 'exited');
  assert.equal(iosExited, 1);
});
