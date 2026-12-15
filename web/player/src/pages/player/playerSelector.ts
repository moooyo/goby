import type { PlayerState } from './playerStore.ts';

/**
 * Shallow equality check for plain object slices returned by `usePlayerSelector`.
 */
export function shallowEqual<T extends Record<string, unknown>>(a: T, b: T): boolean {
  if (Object.is(a, b)) return true;
  const keysA = Object.keys(a);
  const keysB = Object.keys(b);
  if (keysA.length !== keysB.length) return false;
  for (let i = 0; i < keysA.length; i += 1) {
    const key = keysA[i]!;
    if (!Object.prototype.hasOwnProperty.call(b, key) || !Object.is(a[key], b[key])) {
      return false;
    }
  }
  return true;
}

export interface SelectorCache<T> {
  hasValue: boolean;
  state: PlayerState | null;
  value: T;
  selector: ((state: PlayerState) => T) | null;
}

export function computeMemoizedSelection<T>(
  cache: SelectorCache<T>,
  state: PlayerState,
  selector: (state: PlayerState) => T,
  isEqual: (a: T, b: T) => boolean,
): T {
  if (cache.hasValue && cache.state === state && cache.selector === selector) {
    return cache.value;
  }
  const next = selector(state);
  if (cache.hasValue && isEqual(cache.value, next)) {
    cache.state = state;
    cache.selector = selector;
    return cache.value;
  }
  cache.hasValue = true;
  cache.state = state;
  cache.selector = selector;
  cache.value = next;
  return next;
}
