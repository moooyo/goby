// Consumer Player Native API v1 client wrapper around @goby/shared/nativeSdk.
// 100% protocol-neutral: uses ONLY /api/v1/* and /media/v1/* with millisecond timestamps.
// Auth sessions rely on the same-origin HttpOnly goby_session cookie across reloads;
// optional Bearer tokens stay in volatile process/React memory only and are never
// written to browser storage.

import {
  GobyNativeClient,
  type MeResponse,
  type PasskeySummary,
  type User,
} from '@goby/shared/nativeSdk';
import {
  assertPasskeySupported,
  createPasskeyCredential,
  getPasskeyCredential,
} from '@goby/shared/passkey';

export * from '@goby/shared/nativeSdk';

const DEVICE_STORAGE_KEY = 'goby.player.device.v1';
const CLIENT_NAME = 'goby-web-player';

export interface PlayerAuthSession {
  token: string;
  sessionId: number;
  user: User;
}

interface StorageLike {
  getItem(key: string): string | null;
  setItem(key: string, value: string): void;
  removeItem(key: string): void;
}

function getLocalStorage(): StorageLike | null {
  try {
    const ls = (globalThis as { localStorage?: StorageLike }).localStorage;
    if (ls && typeof ls.getItem === 'function' && typeof ls.setItem === 'function') {
      return ls;
    }
  } catch {
    return null;
  }
  return null;
}

function safeStorageGet(storage: StorageLike | null, key: string): string | null {
  if (!storage) return null;
  try {
    return storage.getItem(key);
  } catch {
    return null;
  }
}

function safeStorageSet(storage: StorageLike | null, key: string, value: string): void {
  if (!storage) return;
  try {
    storage.setItem(key, value);
  } catch {
    // Ignore restricted storage environments (e.g. Safari Private Browsing, QuotaExceededError).
  }
}

function emitSessionChanged(): void {
  const win = (globalThis as { window?: { dispatchEvent?: (ev: Event) => boolean } }).window;
  if (win && typeof win.dispatchEvent === 'function' && typeof Event === 'function') {
    win.dispatchEvent(new Event('goby:session'));
  }
}

function getOrCreateDeviceId(storage: StorageLike | null): string {
  const existing = safeStorageGet(storage, DEVICE_STORAGE_KEY);
  if (existing && existing.trim().length > 0) {
    return existing;
  }
  const randomPart =
    typeof crypto !== 'undefined' && typeof crypto.randomUUID === 'function'
      ? crypto.randomUUID()
      : `web-${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 10)}`;
  safeStorageSet(storage, DEVICE_STORAGE_KEY, randomPart);
  return randomPart;
}

export class PlayerApiClient extends GobyNativeClient {
  private readonly storage: StorageLike | null;
  private session: PlayerAuthSession | null = null;
  private changingPasswordSessionId: number | null = null;

  constructor(baseUrl = '', storage: StorageLike | null = getLocalStorage()) {
    super(baseUrl);
    this.http.setCredentials('same-origin');
    this.storage = storage;
    this.setUnauthorizedHandler(() => {
      if (
        this.changingPasswordSessionId !== null &&
        this.session?.sessionId === this.changingPasswordSessionId
      ) {
        return;
      }
      this.clearSession();
    });
  }

  getSession(): PlayerAuthSession | null {
    return this.session;
  }

  getAuthEpoch(): number {
    return this.http.getAuthEpoch();
  }

  isChangingPasswordForSession(sessionId: number): boolean {
    return this.changingPasswordSessionId === sessionId;
  }

  setSession(next: PlayerAuthSession | null): void {
    const prev = this.session;
    this.session = next;
    this.setToken(next?.token || null);
    if (next === null) {
      this.changingPasswordSessionId = null;
      this.http.setCookieAuth(false);
    } else {
      const sameSession =
        prev !== null &&
        prev.sessionId === next.sessionId &&
        prev.user.id === next.user.id &&
        prev.token === next.token;
      if (!sameSession || !this.http.hasCookieAuth()) {
        this.http.setCookieAuth(true);
      }
    }
    emitSessionChanged();
  }

  clearSession(): void {
    this.changingPasswordSessionId = null;
    if (this.session === null && this.getToken() === null && !this.http.hasCookieAuth()) {
      return;
    }
    this.setSession(null);
  }

  async restoreCookieSession(signal?: AbortSignal): Promise<PlayerAuthSession | null> {
    const startEpoch = this.http.getAuthEpoch();
    try {
      const me = await this.v1('getCurrentUser', {
        options: { signal, suppressUnauthorized: true },
      });
      if (signal?.aborted || this.http.getAuthEpoch() !== startEpoch) {
        return null;
      }
      const next: PlayerAuthSession = {
        token: '',
        sessionId: me.session_id,
        user: me.user,
      };
      this.setSession(next);
      return next;
    } catch {
      return null;
    }
  }

  async login(username: string, password: string, signal?: AbortSignal): Promise<PlayerAuthSession> {
    const deviceId = getOrCreateDeviceId(this.storage);
    const res = await this.authenticate(username.trim(), password, CLIENT_NAME, deviceId, signal);
    const next: PlayerAuthSession = {
      token: res.access_token,
      sessionId: res.session_id,
      user: res.user,
    };
    this.setSession(next);
    return next;
  }

  async loginWithPasskey(signal?: AbortSignal): Promise<PlayerAuthSession> {
    assertPasskeySupported();
    const startEpoch = this.http.getAuthEpoch();
    const deviceId = getOrCreateDeviceId(this.storage);
    const challenge = await this.beginPasskeyLogin(signal);
    if (signal?.aborted || this.http.getAuthEpoch() !== startEpoch) {
      const err = new Error('The operation was aborted.');
      err.name = 'AbortError';
      throw err;
    }
    const credential = await getPasskeyCredential(challenge.options, signal);
    const res = await this.finishPasskeyAuthenticate(
      challenge.challenge_id,
      credential,
      CLIENT_NAME,
      deviceId,
      signal,
      startEpoch,
    );
    const next: PlayerAuthSession = {
      token: res.access_token,
      sessionId: res.session_id,
      user: res.user,
    };
    this.setSession(next);
    return next;
  }

  async registerPasskey(name: string, signal?: AbortSignal): Promise<PasskeySummary> {
    assertPasskeySupported();
    const startEpoch = this.http.getAuthEpoch();
    const challenge = await this.beginPasskeyRegistration(signal);
    if (signal?.aborted || this.http.getAuthEpoch() !== startEpoch) {
      const err = new Error('The operation was aborted.');
      err.name = 'AbortError';
      throw err;
    }
    const credential = await createPasskeyCredential(challenge.options, signal);
    if (signal?.aborted || this.http.getAuthEpoch() !== startEpoch) {
      const err = new Error('The operation was aborted.');
      err.name = 'AbortError';
      throw err;
    }
    return this.finishPasskeyRegistration(challenge.challenge_id, name, credential, signal);
  }

  override async logout(signal?: AbortSignal): Promise<void> {
    const hadAuth = this.http.hasAuth();
    const token = this.getToken();
    this.setSession(null);
    if (!hadAuth) {
      return;
    }
    await this.dispatchTrackedLogout(token, signal);
  }

  override async getMe(
    signal?: AbortSignal,
    opts?: { suppressUnauthorized?: boolean },
  ): Promise<MeResponse> {
    const me = await super.getMe(signal, opts);
    if (this.session) {
      this.session = {
        ...this.session,
        sessionId: me.session_id,
        user: me.user,
      };
    }
    return me;
  }

  async changePassword(
    currentPassword: string,
    newPassword: string,
    signal?: AbortSignal,
  ): Promise<PlayerAuthSession> {
    const rotatingSessionId = this.session?.sessionId ?? null;
    this.changingPasswordSessionId = rotatingSessionId;
    try {
      const res = await this.changeOwnPassword(currentPassword, newPassword, signal);
      this.changingPasswordSessionId = null;
      const next: PlayerAuthSession = {
        token: res.access_token,
        sessionId: res.session_id,
        user: res.user,
      };
      this.setSession(next);
      return next;
    } finally {
      if (this.changingPasswordSessionId === rotatingSessionId) {
        this.changingPasswordSessionId = null;
      }
    }
  }

  async updatePreferences(
    uiPrefs: Record<string, unknown>,
    signal?: AbortSignal,
  ): Promise<MeResponse> {
    const res = await this.updateOwnPreferences(uiPrefs, signal);
    if (this.session) {
      this.setSession({
        ...this.session,
        sessionId: res.session_id,
        user: res.user,
      });
    }
    return res;
  }
}

export const api = new PlayerApiClient();
