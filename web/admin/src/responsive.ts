import { useSyncExternalStore } from 'react';

export const breakpoints = { xs: 0, sm: 640, md: 1000, lg: 1240, xl: 1536 } as const;
export type Breakpoint = keyof typeof breakpoints;
export type Responsive<T> = T | Partial<Record<Breakpoint, T>> | readonly (T | null)[];
const breakpointOrder: readonly Breakpoint[] = ['xs', 'sm', 'md', 'lg', 'xl'];

const palette: Record<string, string> = {
  primary: 'var(--acc)',
  'primary.main': 'var(--acc)',
  'primary.light': 'var(--acc-soft)',
  'primary.dark': 'var(--acc-ink)',
  'primary.contrastText': 'var(--on-acc)',
  secondary: 'var(--ink2)',
  'secondary.main': 'var(--ink2)',
  'text.primary': 'var(--ink)',
  'text.secondary': 'var(--ink2)',
  'text.disabled': 'var(--ink3)',
  success: 'var(--ok)',
  'success.main': 'var(--ok)',
  warning: 'var(--warn)',
  'warning.main': 'var(--warn)',
  error: 'var(--err)',
  'error.main': 'var(--err)',
  info: 'var(--acc-ink)',
  'info.main': 'var(--acc-ink)',
  divider: 'var(--line)',
};

/** Resolve a semantic token color while leaving ordinary CSS colors intact. */
export function themeColor(value: unknown): string | undefined {
  return typeof value === 'string' ? palette[value] ?? value : undefined;
}

/** Numeric spacing uses the eight-pixel rhythm; CSS strings stay exact. */
export function spacing(value: unknown): string | number | undefined {
  if (typeof value === 'number') return value * 8;
  return typeof value === 'string' ? value : undefined;
}

function viewportWidth(): number {
  return typeof window === 'undefined' ? 1440 : window.innerWidth;
}

const widthListeners = new Set<() => void>();
let resizeListening = false;
function onResize(): void { widthListeners.forEach((listener) => listener()); }
function subscribeWidth(listener: () => void): () => void {
  widthListeners.add(listener);
  if (!resizeListening && typeof window !== 'undefined') {
    window.addEventListener('resize', onResize, { passive: true });
    resizeListening = true;
  }
  return () => {
    widthListeners.delete(listener);
    if (resizeListening && widthListeners.size === 0 && typeof window !== 'undefined') {
      window.removeEventListener('resize', onResize);
      resizeListening = false;
    }
  };
}

const noop = () => {};
const noopSubscribe = () => noop;
const staticWidth = () => 1440;

export function breakpointWidth(width: number): number {
  if (width >= breakpoints.xl) return breakpoints.xl;
  if (width >= breakpoints.lg) return breakpoints.lg;
  if (width >= breakpoints.md) return breakpoints.md;
  if (width >= breakpoints.sm) return breakpoints.sm;
  return breakpoints.xs;
}

function currentBreakpointWidth(): number {
  return breakpointWidth(viewportWidth());
}

/** Subscribe to viewport resize only when responsive breakpoints are active. */
export function useResponsiveBreakpoint(enabled: boolean): number {
  return useSyncExternalStore(
    enabled ? subscribeWidth : noopSubscribe,
    enabled ? currentBreakpointWidth : staticWidth,
    staticWidth,
  );
}

export function isResponsiveValue(value: unknown): boolean {
  if (Array.isArray(value)) return true;
  if (value && typeof value === 'object') {
    for (const key in value) {
      if (key in breakpoints) return true;
    }
  }
  return false;
}

/** Responsive declarations only inherit from breakpoints that are present. */
export function resolveResponsive<T = unknown>(value: Responsive<T>, width = viewportWidth()): T | undefined {
  if (Array.isArray(value)) {
    let resolved: T | undefined;
    for (let index = 0; index < breakpointOrder.length; index++) {
      const key = breakpointOrder[index];
      if (width >= breakpoints[key] && value[index] !== null && value[index] !== undefined) resolved = value[index] as T;
    }
    return resolved;
  }
  if (value && typeof value === 'object') {
    const responsive = value as Record<string, T>;
    let hasBreakpoint = false;
    let resolved: T | undefined;
    for (const key of breakpointOrder) {
      if (key in responsive) {
        hasBreakpoint = true;
        if (width >= breakpoints[key] && responsive[key] !== null && responsive[key] !== undefined) resolved = responsive[key];
      }
    }
    return hasBreakpoint ? resolved : undefined;
  }
  return value as T | undefined;
}
