import { useEffect, useRef, type RefObject } from 'react';

export type DeckDirection = -1 | 1;

// Keep overlays, menus, dialogs, and form controls in control of their own gestures.
const NATIVE_TARGETS = 'input,textarea,select,dialog,[role="menu"],[role="dialog"],[role="listbox"],[contenteditable]';
const GESTURE_PAUSE_MS = 160;
const BURST_MIN_DELTA = 8;
const BURST_COOLDOWN_MS = 220;
const INNER_SCROLL_GRACE_MS = 260;
const WHEEL_TRAVEL = 75;
const FRESH_WHEEL_MIN = 4;
const SWIPE_TRAVEL = 50;
const SWIPE_AXIS_RATIO = 1.3;
const TURN_LOCK_MS = 820;

function scrollRoom(element: Element, direction: DeckDirection) {
  return direction > 0 ? element.scrollHeight - element.clientHeight - element.scrollTop : element.scrollTop;
}

export function stageDeckCanScroll(target: Element, deck: HTMLElement, direction: DeckDirection) {
  for (let ancestor: Element | null = target; ancestor; ancestor = ancestor.parentElement) {
    if (/^(auto|scroll)$/.test(getComputedStyle(ancestor).overflowY) && scrollRoom(ancestor, direction) > 2) return true;
    if (ancestor === deck) break;
  }
  const page = document.scrollingElement;
  if (!page) return false;
  if (direction > 0) return page.scrollHeight - window.innerHeight - window.scrollY > 2;
  return window.scrollY > 2;
}

export function useStageDeckGestures(
  deckRef: RefObject<HTMLDivElement | null>,
  step: (direction: DeckDirection) => boolean,
  canStep: (direction: DeckDirection) => boolean,
) {
  const state = useRef({ step, canStep });
  state.current = { step, canStep };

  useEffect(() => {
    const node = deckRef.current;
    if (!node) return;
    const deck = node;
    let lastWheel = -Infinity;
    let prevDelta = 0;
    let gestureAt = -Infinity;
    let innerScrollAt = -Infinity;
    let wheelSum = 0;
    let armed = false;
    let lockUntil = 0;
    let queuedTimer: number | undefined;
    let swipe: { target: Element; x: number; y: number; up: boolean; down: boolean } | null = null;

    function clearQueuedTurn() {
      if (queuedTimer !== undefined) {
        window.clearTimeout(queuedTimer);
        queuedTimer = undefined;
      }
    }

    function turn(direction: DeckDirection, now: number) {
      if (now >= lockUntil && state.current.canStep(direction) && state.current.step(direction)) {
        lockUntil = now + TURN_LOCK_MS;
        return true;
      }
      return false;
    }

    function onWheel(event: WheelEvent) {
      const target = event.target;
      if (
        !(target instanceof Element) ||
        target.closest(NATIVE_TARGETS) ||
        event.defaultPrevented ||
        !event.cancelable ||
        event.ctrlKey ||
        event.metaKey ||
        event.shiftKey ||
        Math.abs(event.deltaY) <= Math.abs(event.deltaX)
      ) {
        return;
      }
      const unit = event.deltaMode === 1 ? 16 : event.deltaMode === 2 ? deck.clientHeight : 1;
      const dy = event.deltaY * unit;
      const ady = Math.abs(dy);
      if (ady === 0) return;
      const direction: DeckDirection = dy > 0 ? 1 : -1;
      const now = performance.now();

      if (stageDeckCanScroll(target, deck, direction)) {
        wheelSum = 0;
        lastWheel = now;
        innerScrollAt = now;
        armed = false;
        prevDelta = ady;
        return;
      }

      if (!state.current.canStep(direction)) {
        wheelSum = 0;
        lastWheel = now;
        prevDelta = ady;
        return;
      }

      const gap = now - lastWheel;
      const burst = ady >= BURST_MIN_DELTA && ady > prevDelta * 1.6 + 6 && now - gestureAt > BURST_COOLDOWN_MS;
      const fresh = gap > GESTURE_PAUSE_MS || burst;
      lastWheel = now;
      prevDelta = ady;

      if (fresh) {
        wheelSum = 0;
        armed = true;
        gestureAt = now;
      }
      if (now - innerScrollAt < INNER_SCROLL_GRACE_MS) {
        wheelSum = 0;
        return;
      }
      if (now < lockUntil) {
        event.preventDefault();
        if (burst) {
          clearQueuedTurn();
          const queuedDirection = direction;
          queuedTimer = window.setTimeout(() => {
            queuedTimer = undefined;
            turn(queuedDirection, performance.now());
          }, Math.max(10, lockUntil - now + 10));
          armed = false;
        }
        wheelSum = 0;
        return;
      }
      if (!armed) {
        event.preventDefault();
        return;
      }
      if (Math.sign(wheelSum) !== direction) wheelSum = 0;
      wheelSum += dy;
      event.preventDefault();
      if ((fresh && ady >= FRESH_WHEEL_MIN) || Math.abs(wheelSum) >= WHEEL_TRAVEL) {
        if (turn(direction, now)) {
          wheelSum = 0;
          armed = false;
        }
      }
    }

    function onTouchStart(event: TouchEvent) {
      swipe = null;
      const target = event.target;
      const contact = event.touches[0];
      if (event.touches.length !== 1 || !(target instanceof Element) || target.closest(NATIVE_TARGETS)) return;
      swipe = {
        target,
        x: contact.clientX,
        y: contact.clientY,
        up: stageDeckCanScroll(target, deck, -1),
        down: stageDeckCanScroll(target, deck, 1),
      };
    }

    function onTouchEnd(event: TouchEvent) {
      const start = swipe;
      swipe = null;
      const contact = event.changedTouches[0];
      if (!start || !contact || event.touches.length || !deck.contains(start.target)) return;
      const dx = contact.clientX - start.x;
      const dy = contact.clientY - start.y;
      if (Math.abs(dy) <= SWIPE_TRAVEL || Math.abs(dy) <= Math.abs(dx) * SWIPE_AXIS_RATIO) return;
      const direction: DeckDirection = dy < 0 ? 1 : -1;
      if ((direction > 0 ? start.down : start.up) || !state.current.canStep(direction)) return;
      turn(direction, performance.now());
    }

    const onCancel = () => { swipe = null; };
    deck.addEventListener('wheel', onWheel, { passive: false });
    deck.addEventListener('touchstart', onTouchStart, { passive: true });
    deck.addEventListener('touchend', onTouchEnd, { passive: true });
    deck.addEventListener('touchcancel', onCancel, { passive: true });
    return () => {
      clearQueuedTurn();
      deck.removeEventListener('wheel', onWheel);
      deck.removeEventListener('touchstart', onTouchStart);
      deck.removeEventListener('touchend', onTouchEnd);
      deck.removeEventListener('touchcancel', onCancel);
    };
  }, [deckRef]);
}
