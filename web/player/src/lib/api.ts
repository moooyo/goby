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
import { createPasskeyCredential, getPasskeyCredential } from '@goby/shared/passkey';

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

  constructor(baseUrl = '', storage: StorageLike | null = getLocalStorage()) {
    super(baseUrl);
    this.http.setCredentials('same-origin');
    this.storage = storage;
    this.setUnauthorizedHandler(() => {
      this.clearSession();
    });
  }

  getSession(): PlayerAuthSession | null {
    return this.session;
  }

  setSession(next: PlayerAuthSession | null): void {
    this.session = next;
    this.setToken(next?.token || null);
    this.http.setCookieAuth(next !== null);
    emitSessionChanged();
  }

  clearSession(): void {
    if (this.session === null && this.getToken() === null && !this.http.hasCookieAuth()) {
      return;
    }
    this.setSession(null);
  }

  async restoreCookieSession(signal?: AbortSignal): Promise<PlayerAuthSession | null> {
    try {
      const me = await this.v1('getCurrentUser', {
        options: { signal, suppressUnauthorized: true },
      });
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
    const deviceId = getOrCreateDeviceId(this.storage);
    const challenge = await this.beginPasskeyLogin(signal);
    const credential = await getPasskeyCredential(challenge.options, signal);
    const res = await this.finishPasskeyAuthenticate(
      challenge.challenge_id,
      credential,
      CLIENT_NAME,
      deviceId,
      signal,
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
    const challenge = await this.beginPasskeyRegistration(signal);
    const credential = await createPasskeyCredential(challenge.options, signal);
    return this.finishPasskeyRegistration(challenge.challenge_id, name, credential, signal);
  }

  override async logout(signal?: AbortSignal): Promise<void> {
    try {
      if (this.http.hasAuth()) {
        await this.v1('logoutNative', { options: { signal } });
      }
    } finally {
      this.setSession(null);
    }
  }

  override async getMe(signal?: AbortSignal): Promise<MeResponse> {
    const me = await super.getMe(signal);
    if (this.session) {
      this.session = {
        ...this.session,
        sessionId: me.session_id,
        user: me.user,
      };
    } else {
      this.setSession({
        token: '',
        sessionId: me.session_id,
        user: me.user,
      });
    }
    return me;
  }

  async changePassword(
    currentPassword: string,
    newPassword: string,
    signal?: AbortSignal,
  ): Promise<PlayerAuthSession> {
    const res = await this.changeOwnPassword(currentPassword, newPassword, signal);
    const next: PlayerAuthSession = {
      token: res.access_token,
      sessionId: res.session_id,
      user: res.user,
    };
    this.setSession(next);
    return next;
  }

  async updatePreferences(
    uiPrefs: Record<string, unknown>,
    signal?: AbortSignal,
  ): Promise<MeResponse> {
    const res = await this.updateOwnPreferences(uiPrefs, signal);
    if (this.session) {
      const updated: PlayerAuthSession = {
        ...this.session,
        sessionId: res.session_id,
        user: res.user,
      };
      this.setSession(updated);
    }
    return res;
  }
}

export const api = new PlayerApiClient();
