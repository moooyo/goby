import {
  createContext,
  useContext,
  useRef,
  useSyncExternalStore,
  type ReactNode,
} from 'react';
import {
  computeMemoizedSelection,
  shallowEqual,
  type SelectorCache,
} from './playerSelector.ts';
import type { PlayerController, PlayerState } from './playerStore.ts';

export { computeMemoizedSelection, shallowEqual, type SelectorCache };

export const PlayerControllerContext = createContext<PlayerController | null>(null);

export interface PlayerControllerProviderProps {
  readonly controller: PlayerController;
  readonly children: ReactNode;
}

export function PlayerControllerProvider({
  controller,
  children,
}: PlayerControllerProviderProps) {
  return (
    <PlayerControllerContext.Provider value={controller}>
      {children}
    </PlayerControllerContext.Provider>
  );
}

export function usePlayerController(): PlayerController {
  const controller = useContext(PlayerControllerContext);
  if (!controller) {
    throw new Error('usePlayerController must be used within a PlayerControllerProvider');
  }
  return controller;
}

/**
 * Fine-grained subscription to a slice of `PlayerState` backed by `useSyncExternalStore`.
 * Components re-render only when `isEqual(prevSlice, nextSlice)` returns false.
 */
export function usePlayerSelector<T>(
  selector: (state: PlayerState) => T,
  isEqual: (a: T, b: T) => boolean = Object.is,
): T {
  const controller = usePlayerController();
  const cacheRef = useRef<SelectorCache<T>>({
    hasValue: false,
    state: null,
    value: undefined as T,
    selector: null,
  });

  const getSelectedSnapshot = (): T =>
    computeMemoizedSelection(cacheRef.current, controller.getSnapshot(), selector, isEqual);

  return useSyncExternalStore(controller.subscribe, getSelectedSnapshot, getSelectedSnapshot);
}
