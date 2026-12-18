import { useEffect, useRef, type RefObject } from 'react';

export type DeckDirection = -1 | 1;

// Keep scrollable content, rails, and interactive inputs in control of their gestures.
const NATIVE_TARGETS = '.home-rail-cards,.home-page-rail,.detail-page-rail,.detail-episode-rail,.detail-cast-rail,.detail-recommendations-rail,.detail-media-timeline,input,textarea,select,dialog,[role="menu"],[contenteditable]';
const GESTURE_PAUSE_MS = 180;
const WHEEL_TRAVEL = 42;
const SWIPE_TRAVEL = 54;
const TURN_COOLDOWN_MS = 320;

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

export function useStageDeckGestures(deckRef: RefObject<HTMLDivElement | null>, step: (direction: DeckDirection) => boolean, canStep: (direction: DeckDirection) => boolean) {
  const state = useRef({ step, canStep });
  state.current = { step, canStep };

  useEffect(() => {
    const node = deckRef.current;
    if (!node) return;
    const deck = node;
    let lastWheel = 0;
    let wheelTravel = 0;
    let turnedInWheelGesture = false;
    let turnedAt = -TURN_COOLDOWN_MS;
    let swipe: { target: Element; x: number; y: number; up: boolean; down: boolean } | null = null;

    function turn(direction: DeckDirection, now: number) {
      if (now - turnedAt >= TURN_COOLDOWN_MS && state.current.step(direction)) {
        turnedAt = now;
        return true;
      }
      return false;
    }

    function onWheel(event: WheelEvent) {
      const target = event.target;
      if (!(target instanceof Element) || target.closest(NATIVE_TARGETS) || event.defaultPrevented || !event.cancelable
        || event.ctrlKey || event.metaKey || event.shiftKey || Math.abs(event.deltaY) <= Math.abs(event.deltaX)) return;
      const direction = event.deltaY > 0 ? 1 : -1;
      const now = performance.now();
      if (now - lastWheel > GESTURE_PAUSE_MS || Math.sign(wheelTravel) !== direction) {
        wheelTravel = 0;
        turnedInWheelGesture = false;
      }
      lastWheel = now;
      if (stageDeckCanScroll(target, deck, direction) || !state.current.canStep(direction)) {
        wheelTravel = 0;
        return;
      }
      const unit = event.deltaMode === 1 ? 16 : event.deltaMode === 2 ? deck.clientHeight : 1;
      wheelTravel += event.deltaY * unit;
      if (!turnedInWheelGesture && Math.abs(wheelTravel) >= WHEEL_TRAVEL && turn(direction, now)) {
        event.preventDefault();
        turnedInWheelGesture = true;
      }
    }

    function onTouchStart(event: TouchEvent) {
      swipe = null;
      const target = event.target;
      const contact = event.touches[0];
      if (event.touches.length !== 1 || !(target instanceof Element) || target.closest(`${NATIVE_TARGETS},a,button`)) return;
      swipe = { target, x: contact.clientX, y: contact.clientY, up: stageDeckCanScroll(target, deck, -1), down: stageDeckCanScroll(target, deck, 1) };
    }

    function onTouchEnd(event: TouchEvent) {
      const start = swipe;
      swipe = null;
      const contact = event.changedTouches[0];
      if (!start || !contact || event.touches.length || !deck.contains(start.target)) return;
      const x = contact.clientX - start.x, y = contact.clientY - start.y;
      if (Math.abs(y) < SWIPE_TRAVEL || Math.abs(y) < Math.abs(x) * 1.35 || (y < 0 ? start.down : start.up)) return;
      turn(y < 0 ? 1 : -1, performance.now());
    }

    const onCancel = () => { swipe = null; };
    deck.addEventListener('wheel', onWheel, { passive: false });
    deck.addEventListener('touchstart', onTouchStart, { passive: true });
    deck.addEventListener('touchend', onTouchEnd, { passive: true });
    deck.addEventListener('touchcancel', onCancel, { passive: true });
    return () => {
      deck.removeEventListener('wheel', onWheel);
      deck.removeEventListener('touchstart', onTouchStart);
      deck.removeEventListener('touchend', onTouchEnd);
      deck.removeEventListener('touchcancel', onCancel);
    };
  }, [deckRef]);
}
