// Framework-agnostic background signed media ticket refresher for long-running playback sessions.

import type { SignedMediaTicket } from '../../types.ts';

const MEDIA_TICKET_QUERY_PARAM = 'goby_ticket';
export const DEFAULT_TICKET_REFRESH_LEAD_MS = 120_000;
export const MIN_TICKET_REFRESH_DELAY_MS = 30_000;
export const DEFAULT_TICKET_RETRY_DELAY_MS = 30_000;
const MAX_TIMEOUT_DELAY_MS = 2_147_483_647;

export type TicketTimerHandle = ReturnType<typeof setTimeout>;

export interface TicketRefresherOptions {
  readonly initialTicket: SignedMediaTicket;
  readonly pathPrefix?: string;
  readonly baseOrigin?: string;
  readonly issueTicket: (signal: AbortSignal) => Promise<SignedMediaTicket>;
  readonly onRefresh?: (ticket: SignedMediaTicket) => void;
  readonly onError?: (error: unknown) => void;
  readonly leadMs?: number;
  readonly minDelayMs?: number;
  readonly retryDelayMs?: number;
  readonly now?: () => number;
  readonly setTimeoutFn?: (callback: () => void, delayMs: number) => TicketTimerHandle;
  readonly clearTimeoutFn?: (handle: TicketTimerHandle) => void;
}

function matchesPathPrefix(pathname: string, pathPrefix: string): boolean {
  if (!pathPrefix || !pathPrefix.startsWith('/')) return false;
  if (!pathname.startsWith(pathPrefix)) return false;
  if (pathPrefix.endsWith('/')) return true;
  return pathname === pathPrefix || pathname.startsWith(`${pathPrefix}/`);
}

function defaultBaseOrigin(): string | undefined {
  const loc = (globalThis as { location?: { origin?: unknown } }).location;
  return typeof loc?.origin === 'string' && loc.origin !== 'null'
    ? loc.origin
    : undefined;
}

/**
 * Maintains the active ephemeral signed media ticket for a playback session,
 * proactively renewing it before expiry and rewriting scoped playlist/segment
 * URLs with the latest `goby_ticket` query parameter.
 */
export class TicketRefresher {
  private ticket: SignedMediaTicket;
  private readonly pathPrefix: string;
  private readonly baseOrigin?: string;
  private readonly issueTicket: (signal: AbortSignal) => Promise<SignedMediaTicket>;
  private readonly onRefresh?: (ticket: SignedMediaTicket) => void;
  private readonly onError?: (error: unknown) => void;
  private readonly leadMs: number;
  private readonly minDelayMs: number;
  private readonly retryDelayMs: number;
  private readonly now: () => number;
  private readonly setTimeoutFn: (callback: () => void, delayMs: number) => TicketTimerHandle;
  private readonly clearTimeoutFn: (handle: TicketTimerHandle) => void;

  private timer: TicketTimerHandle | undefined;
  private activeController: AbortController | undefined;
  private inFlight: Promise<SignedMediaTicket | null> | null = null;
  private disposed = false;

  constructor(options: TicketRefresherOptions) {
    this.ticket = options.initialTicket;
    this.pathPrefix = options.pathPrefix ?? options.initialTicket.PathPrefix;
    this.baseOrigin = options.baseOrigin;
    this.issueTicket = options.issueTicket;
    this.onRefresh = options.onRefresh;
    this.onError = options.onError;
    this.leadMs = Math.max(0, options.leadMs ?? DEFAULT_TICKET_REFRESH_LEAD_MS);
    this.minDelayMs = Math.max(1, options.minDelayMs ?? MIN_TICKET_REFRESH_DELAY_MS);
    this.retryDelayMs = Math.max(this.minDelayMs, options.retryDelayMs ?? DEFAULT_TICKET_RETRY_DELAY_MS);
    this.now = options.now ?? (() => Date.now());
    this.setTimeoutFn = options.setTimeoutFn ?? ((cb, ms) => globalThis.setTimeout(cb, ms));
    this.clearTimeoutFn = options.clearTimeoutFn ?? ((handle) => globalThis.clearTimeout(handle));
    this.scheduleNext();
  }

  currentTicket(): SignedMediaTicket {
    return this.ticket;
  }

  isDisposed(): boolean {
    return this.disposed;
  }

  computeRefreshDelayMs(ticket: SignedMediaTicket = this.ticket): number {
    const targetMs = ticket.ExpiresUnix * 1000 - this.leadMs;
    const remainingMs = targetMs - this.now();
    return Math.min(MAX_TIMEOUT_DELAY_MS, Math.max(this.minDelayMs, Math.round(remainingMs)));
  }

  /**
   * Stamps the latest active `goby_ticket` onto a same-origin URL whose path
   * falls under `pathPrefix`, stripping any legacy `api_key` or `X-Emby-Token`.
   * Out-of-scope or untrusted URLs are returned unchanged.
   */
  rewriteUrl(rawUrl: string): string {
    if (!rawUrl) return rawUrl;
    const token = this.ticket.Ticket.trim();
    if (!token) return rawUrl;

    const configuredOrigin = this.baseOrigin ?? defaultBaseOrigin();
    const isRelative = rawUrl.startsWith('/') && !rawUrl.startsWith('//');
    const normalizedInput = isRelative
      ? rawUrl.replace(/^\/(Videos|Audio|Items|Users)\//i, '/emby/$1/')
      : rawUrl;

    let parsed: URL;
    let stripSyntheticOrigin = false;
    try {
      if (configuredOrigin) {
        parsed = new URL(normalizedInput, configuredOrigin);
        if (
          (parsed.protocol !== 'http:' && parsed.protocol !== 'https:') ||
          parsed.origin !== configuredOrigin ||
          parsed.username ||
          parsed.password
        ) {
          return rawUrl;
        }
      } else if (isRelative) {
        parsed = new URL(normalizedInput, 'https://goby-ticket.invalid');
        stripSyntheticOrigin = true;
      } else {
        parsed = new URL(normalizedInput);
        if (
          (parsed.protocol !== 'http:' && parsed.protocol !== 'https:') ||
          parsed.username ||
          parsed.password
        ) {
          return rawUrl;
        }
      }
    } catch {
      return rawUrl;
    }

    parsed.pathname = parsed.pathname.replace(/^\/(Videos|Audio|Items|Users)\//i, '/emby/$1/');
    if (!matchesPathPrefix(parsed.pathname, this.pathPrefix)) {
      return rawUrl;
    }

    for (const key of [...parsed.searchParams.keys()]) {
      const lower = key.toLowerCase();
      if (lower === 'api_key' || lower === 'x-emby-token' || lower === MEDIA_TICKET_QUERY_PARAM) {
        parsed.searchParams.delete(key);
      }
    }
    parsed.searchParams.set(MEDIA_TICKET_QUERY_PARAM, token);
    if (stripSyntheticOrigin) {
      return `${parsed.pathname}${parsed.search}${parsed.hash}`;
    }
    return parsed.href;
  }

  refreshNow(): Promise<SignedMediaTicket | null> {
    if (this.disposed) return Promise.resolve(null);
    if (this.inFlight) return this.inFlight;
    this.clearTimer();

    const controller = new AbortController();
    this.activeController = controller;

    let task: Promise<SignedMediaTicket | null> | null = null;
    task = (async (): Promise<SignedMediaTicket | null> => {
      try {
        const next = await this.issueTicket(controller.signal);
        if (this.disposed || controller.signal.aborted) {
          return null;
        }
        if (
          !next ||
          typeof next.Ticket !== 'string' ||
          !next.Ticket.trim() ||
          typeof next.ExpiresUnix !== 'number' ||
          !Number.isFinite(next.ExpiresUnix) ||
          next.ExpiresUnix <= 0
        ) {
          throw new Error('invalid_refreshed_media_ticket');
        }
        this.ticket = next;
        try {
          this.onRefresh?.(next);
        } catch {
          /* Listener errors must not interrupt subsequent ticket scheduling. */
        }
        this.scheduleNext(this.computeRefreshDelayMs(next));
        return next;
      } catch (error) {
        if (this.disposed || controller.signal.aborted) {
          return null;
        }
        try {
          this.onError?.(error);
        } catch {
          /* Listener errors must not prevent retry scheduling. */
        }
        this.scheduleNext(this.retryDelayMs);
        return null;
      } finally {
        if (this.activeController === controller) {
          this.activeController = undefined;
        }
        if (this.inFlight === task) {
          this.inFlight = null;
        }
      }
    })();

    this.inFlight = task;
    return task;
  }

  dispose(): void {
    if (this.disposed) return;
    this.disposed = true;
    this.clearTimer();
    this.activeController?.abort();
    this.activeController = undefined;
  }

  private clearTimer(): void {
    if (this.timer !== undefined) {
      this.clearTimeoutFn(this.timer);
      this.timer = undefined;
    }
  }

  private scheduleNext(delayMs = this.computeRefreshDelayMs(this.ticket)): void {
    if (this.disposed) return;
    this.clearTimer();
    const bounded = Math.min(MAX_TIMEOUT_DELAY_MS, Math.max(this.minDelayMs, Math.round(delayMs)));
    this.timer = this.setTimeoutFn(() => {
      this.timer = undefined;
      void this.refreshNow();
    }, bounded);
  }
}
