// Shared Server-Sent Events (text/event-stream) lifecycle manager for GET /api/v1/events.
// Provides exponential-backoff reconnect with jitter, tab-visibility wake-up,
// clean shutdown, and permanent reconnect halt upon session revocation.

import type { RealtimeEvent } from './generated/v1Types.ts';

export interface SharedEventSourceLike {
  readonly readyState: number;
  onopen: ((ev: unknown) => void) | null;
  onmessage: ((ev: { data: unknown }) => void) | null;
  onerror: ((ev: unknown) => void) | null;
  close(): void;
}

export type SharedEventSourceConstructor = new (url: string) => SharedEventSourceLike;

export type SharedRealtimeStatus = 'disconnected' | 'connecting' | 'connected';

export interface RealtimeEventEnvelope {
  type: string;
  reason?: string;
}

export type RealtimeEventListener<TEvent extends RealtimeEventEnvelope> = (event: TEvent) => void;

export type AuthProbeFetchLike = (
  input: string,
  init?: RequestInit,
) => Promise<{ readonly status: number }>;

export interface SharedRealtimeClientOptions<TEvent extends RealtimeEventEnvelope> {
  getUrl: () => string | null;
  onEvent?: (event: TEvent) => void;
  onReconnect?: () => void;
  onSessionRevoked?: (reason: string) => void;
  onStatusChange?: (status: SharedRealtimeStatus) => void;
  EventSourceImpl?: SharedEventSourceConstructor;
  authProbeUrl?: string | (() => string | null) | null;
  authProbeAfterErrors?: number;
  fetchImpl?: AuthProbeFetchLike;
  baseReconnectMs?: number;
  maxReconnectMs?: number;
  random?: () => number;
}

const DEFAULT_AUTH_PROBE_PATH = '/api/v1/auth/me';
const DEFAULT_AUTH_PROBE_AFTER_ERRORS = 2;

export class SharedRealtimeClient<TEvent extends RealtimeEventEnvelope> {
  private readonly getUrl: () => string | null;
  private readonly onEvent?: (event: TEvent) => void;
  private readonly onReconnect?: () => void;
  private readonly listeners = new Set<RealtimeEventListener<TEvent>>();
  private readonly onSessionRevoked?: (reason: string) => void;
  private readonly onStatusChange?: (status: SharedRealtimeStatus) => void;
  private readonly esCtor: SharedEventSourceConstructor | null;
  private readonly authProbeUrlOption: string | (() => string | null) | null | undefined;
  private readonly authProbeAfterErrors: number;
  private readonly fetchImpl: AuthProbeFetchLike | null;
  private readonly baseReconnectMs: number;
  private readonly maxReconnectMs: number;
  private readonly random: () => number;

  private es: SharedEventSourceLike | null = null;
  private reconnectTimer: ReturnType<typeof setTimeout> | null = null;
  private reconnectAttempts = 0;
  private consecutiveErrors = 0;
  private authProbeInFlight = false;
  private authProbeController: AbortController | null = null;
  private pendingProbeAction: (() => void) | null = null;
  private hasConnectedOnce = false;
  private pendingReconnect = false;
  private started = false;
  private disposed = false;
  private revoked = false;
  private status: SharedRealtimeStatus = 'disconnected';
  private visibilityListener: (() => void) | null = null;

  constructor(opts: SharedRealtimeClientOptions<TEvent>) {
    this.getUrl = opts.getUrl;
    this.onEvent = opts.onEvent;
    this.onReconnect = opts.onReconnect;
    this.onSessionRevoked = opts.onSessionRevoked;
    this.onStatusChange = opts.onStatusChange;
    this.esCtor =
      opts.EventSourceImpl ??
      (typeof globalThis.EventSource === 'function'
        ? (globalThis.EventSource as unknown as SharedEventSourceConstructor)
        : null);
    this.authProbeUrlOption = opts.authProbeUrl;
    this.authProbeAfterErrors = Math.max(
      1,
      Math.floor(opts.authProbeAfterErrors ?? DEFAULT_AUTH_PROBE_AFTER_ERRORS),
    );
    this.fetchImpl =
      opts.fetchImpl ??
      (typeof globalThis.fetch === 'function'
        ? (input, init) => globalThis.fetch(input, init)
        : null);
    this.baseReconnectMs = Math.max(100, opts.baseReconnectMs ?? 1000);
    this.maxReconnectMs = Math.max(this.baseReconnectMs, opts.maxReconnectMs ?? 30_000);
    this.random = opts.random ?? Math.random;
  }

  addListener(listener: RealtimeEventListener<TEvent>): () => void {
    this.listeners.add(listener);
    return () => {
      this.listeners.delete(listener);
    };
  }

  private emitEvent(event: TEvent): void {
    this.onEvent?.(event);
    for (const listener of this.listeners) {
      listener(event);
    }
  }

  start(): void {
    if (this.disposed || this.started || !this.esCtor) {
      return;
    }
    this.started = true;
    this.revoked = false;
    this.attachVisibilityListener();
    this.connect();
  }

  stop(): void {
    this.disposed = true;
    this.started = false;
    this.hasConnectedOnce = false;
    this.pendingReconnect = false;
    this.consecutiveErrors = 0;
    this.abortAuthProbe();
    this.clearReconnectTimer();
    this.detachVisibilityListener();
    this.teardownSource();
    this.setStatus('disconnected');
  }

  private markConnected(): void {
    this.reconnectAttempts = 0;
    this.consecutiveErrors = 0;
    this.abortAuthProbe();
    const isReconnect = this.pendingReconnect;
    this.hasConnectedOnce = true;
    this.pendingReconnect = false;
    this.setStatus('connected');
    if (isReconnect) {
      this.onReconnect?.();
    }
  }

  getStatus(): SharedRealtimeStatus {
    return this.status;
  }

  private setStatus(next: SharedRealtimeStatus): void {
    if (this.status === next) return;
    this.status = next;
    this.onStatusChange?.(next);
  }

  private attachVisibilityListener(): void {
    if (typeof document === 'undefined' || typeof document.addEventListener !== 'function') {
      return;
    }
    this.visibilityListener = () => {
      if (this.disposed || this.revoked) return;
      if (document.visibilityState === 'visible' && !this.es) {
        this.clearReconnectTimer();
        if (this.consecutiveErrors > 0) {
          void this.probeAuthThen(() => {
            this.reconnectAttempts = 0;
            this.connect();
          });
          return;
        }
        this.reconnectAttempts = 0;
        this.connect();
      }
    };
    document.addEventListener('visibilitychange', this.visibilityListener);
  }

  private detachVisibilityListener(): void {
    if (
      this.visibilityListener &&
      typeof document !== 'undefined' &&
      typeof document.removeEventListener === 'function'
    ) {
      document.removeEventListener('visibilitychange', this.visibilityListener);
    }
    this.visibilityListener = null;
  }

  private clearReconnectTimer(): void {
    if (this.reconnectTimer !== null) {
      clearTimeout(this.reconnectTimer);
      this.reconnectTimer = null;
    }
  }

  private teardownSource(): void {
    const src = this.es;
    this.es = null;
    if (!src) return;
    src.onopen = null;
    src.onmessage = null;
    src.onerror = null;
    try {
      src.close();
    } catch {
      // Ignore close errors on already-closed streams.
    }
  }

  private connect(): void {
    if (this.disposed || this.revoked || !this.esCtor) {
      return;
    }
    const url = this.getUrl();
    if (!url) {
      this.setStatus('disconnected');
      return;
    }

    this.teardownSource();
    this.setStatus('connecting');

    let src: SharedEventSourceLike;
    try {
      src = new this.esCtor(url);
    } catch {
      this.setStatus('disconnected');
      this.scheduleReconnect();
      return;
    }

    this.es = src;

    src.onopen = () => {
      if (this.es !== src || this.disposed) return;
      this.markConnected();
    };

    src.onmessage = (msg) => {
      if (this.es !== src || this.disposed) return;
      if (typeof msg.data !== 'string' || msg.data.length === 0) return;
      let parsed: unknown;
      try {
        parsed = JSON.parse(msg.data);
      } catch {
        return;
      }
      if (!parsed || typeof parsed !== 'object' || typeof (parsed as { type?: unknown }).type !== 'string') {
        return;
      }
      const event = parsed as TEvent;
      if (event.type === 'connected') {
        this.markConnected();
      }
      if (event.type === 'session_revoked') {
        this.revoked = true;
        this.abortAuthProbe();
        this.clearReconnectTimer();
        this.teardownSource();
        this.setStatus('disconnected');
        this.emitEvent(event);
        this.onSessionRevoked?.(event.reason ?? 'session_revoked');
        return;
      }
      this.emitEvent(event);
    };

    src.onerror = () => {
      if (this.es !== src) return;
      if (this.hasConnectedOnce) {
        this.pendingReconnect = true;
      }
      this.consecutiveErrors += 1;
      this.teardownSource();
      this.setStatus('disconnected');
      if (this.disposed || this.revoked) {
        return;
      }
      if (this.consecutiveErrors >= this.authProbeAfterErrors) {
        void this.probeAuthThen(() => {
          this.scheduleReconnect();
        });
        return;
      }
      this.scheduleReconnect();
    };
  }

  private abortAuthProbe(): void {
    this.pendingProbeAction = null;
    if (this.authProbeController) {
      this.authProbeController.abort();
      this.authProbeController = null;
    }
    this.authProbeInFlight = false;
  }

  private resolveAuthProbeRequest(): { readonly url: string; readonly headers?: Record<string, string> } | null {
    if (this.authProbeUrlOption === null) {
      return null;
    }
    const rawEventUrl = this.getUrl();
    let bearerToken: string | null = null;
    let derivedUrl = DEFAULT_AUTH_PROBE_PATH;
    if (rawEventUrl) {
      try {
        const parsed = new URL(rawEventUrl, 'http://goby.invalid');
        const token = parsed.searchParams.get('access_token');
        if (token) {
          bearerToken = token;
        }
        if (/^https?:\/\//i.test(rawEventUrl)) {
          derivedUrl = new URL(DEFAULT_AUTH_PROBE_PATH, rawEventUrl).toString();
        }
      } catch {
        // Fall back to relative default probe path.
      }
    }

    const customUrl =
      typeof this.authProbeUrlOption === 'function'
        ? this.authProbeUrlOption()
        : this.authProbeUrlOption;
    if (customUrl === null) {
      return null;
    }
    const url = typeof customUrl === 'string' && customUrl.length > 0 ? customUrl : derivedUrl;
    return bearerToken ? { url, headers: { Authorization: `Bearer ${bearerToken}` } } : { url };
  }

  private async probeAuthThen(onAlive: () => void): Promise<void> {
    if (this.disposed || this.revoked) {
      return;
    }
    if (this.authProbeInFlight) {
      this.pendingProbeAction = onAlive;
      return;
    }
    const probe = this.resolveAuthProbeRequest();
    if (!probe || !this.fetchImpl) {
      onAlive();
      return;
    }

    this.authProbeInFlight = true;
    this.pendingProbeAction = onAlive;
    const controller = new AbortController();
    this.authProbeController = controller;
    try {
      const resp = await this.fetchImpl(probe.url, {
        method: 'GET',
        credentials: 'same-origin',
        headers: probe.headers,
        signal: controller.signal,
      });
      if (this.disposed || this.revoked || controller.signal.aborted) {
        return;
      }
      if (resp.status === 401) {
        this.revoked = true;
        this.pendingProbeAction = null;
        this.clearReconnectTimer();
        this.teardownSource();
        this.setStatus('disconnected');
        this.onSessionRevoked?.('unauthorized');
        return;
      }
    } catch {
      // Transient offline / network error: continue with normal backoff reconnect.
      if (this.disposed || this.revoked || controller.signal.aborted) {
        return;
      }
    } finally {
      if (this.authProbeController === controller) {
        this.authProbeController = null;
      }
      this.authProbeInFlight = false;
    }

    const next = this.pendingProbeAction;
    this.pendingProbeAction = null;
    if (!this.disposed && !this.revoked) {
      next?.();
    }
  }

  private scheduleReconnect(): void {
    if (this.disposed || this.revoked || this.reconnectTimer !== null) {
      return;
    }
    const exp = Math.min(this.maxReconnectMs, this.baseReconnectMs * 2 ** this.reconnectAttempts);
    this.reconnectAttempts = Math.min(this.reconnectAttempts + 1, 10);
    const jitter = Math.round(exp * 0.25 * this.random());
    const delayMs = Math.min(this.maxReconnectMs, exp + jitter);
    this.reconnectTimer = setTimeout(() => {
      this.reconnectTimer = null;
      this.connect();
    }, delayMs);
  }
}

export type EventSourceLike = SharedEventSourceLike;
export type EventSourceConstructor = SharedEventSourceConstructor;
export type RealtimeStatus = SharedRealtimeStatus;
export type RealtimeEventClientOptions = SharedRealtimeClientOptions<RealtimeEvent>;

/**
 * Typed SSE client for Goby's `/api/v1/events` stream shared by web/player and web/admin.
 */
export class RealtimeEventClient extends SharedRealtimeClient<RealtimeEvent> {}

