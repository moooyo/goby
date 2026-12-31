// Zero-dependency browser WebAuthn Passkey helpers shared by web/player and web/admin.

export function base64UrlToUint8Array(input: string): Uint8Array {
  const normalized = input.trim().replace(/-/g, '+').replace(/_/g, '/').replace(/=+$/, '');
  const padLen = (4 - (normalized.length % 4)) % 4;
  const padded = normalized + '='.repeat(padLen);
  const binary = atob(padded);
  const out = new Uint8Array(binary.length);
  for (let i = 0; i < binary.length; i += 1) {
    out[i] = binary.charCodeAt(i);
  }
  return out;
}

export function uint8ArrayToBase64Url(input: ArrayBuffer | ArrayBufferView): string {
  const bytes = ArrayBuffer.isView(input)
    ? new Uint8Array(input.buffer, input.byteOffset, input.byteLength)
    : new Uint8Array(input);
  let binary = '';
  for (let i = 0; i < bytes.length; i += 1) {
    binary += String.fromCharCode(bytes[i]!);
  }
  return btoa(binary).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/g, '');
}

const DOMAIN_LABEL_RE = /^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$/;
const NUMERIC_LABEL_RE = /^(?:\d+|0x[0-9a-f]+)$/i;

export function isWebAuthnDomainHostname(hostname: string): boolean {
  const host = hostname.trim().toLowerCase();
  if (!host || host.length > 253) {
    return false;
  }
  if (host === 'localhost') {
    return true;
  }
  if (host.startsWith('[') || host.includes(':') || host.startsWith('.') || host.endsWith('.')) {
    return false;
  }
  const labels = host.split('.');
  if (labels.length < 2) {
    return false;
  }
  for (const label of labels) {
    if (!DOMAIN_LABEL_RE.test(label)) {
      return false;
    }
  }
  // Reject dotted-decimal, octal, and hex numeric IPv4 literals (e.g. 127.0.0.1, 127.1, 127.0x1).
  if (NUMERIC_LABEL_RE.test(labels[labels.length - 1]!)) {
    return false;
  }
  return true;
}

export function isPasskeySupported(): boolean {
  if (
    typeof window === 'undefined' ||
    typeof window.PublicKeyCredential === 'undefined' ||
    typeof navigator === 'undefined' ||
    !navigator.credentials ||
    typeof navigator.credentials.create !== 'function' ||
    typeof navigator.credentials.get !== 'function'
  ) {
    return false;
  }
  if (window.isSecureContext !== true) {
    return false;
  }
  const protocol = window.location?.protocol ?? '';
  const hostname = (window.location?.hostname ?? '').trim().toLowerCase();
  if (!isWebAuthnDomainHostname(hostname)) {
    return false;
  }
  if (protocol === 'https:') {
    return true;
  }
  if (protocol === 'http:') {
    return hostname === 'localhost' || hostname.endsWith('.localhost');
  }
  return false;
}

export function assertPasskeySupported(): void {
  if (!isPasskeySupported()) {
    throw Object.assign(new Error('WebAuthn passkeys are not supported in this browser context.'), {
      name: 'PasskeyUnsupportedError',
    });
  }
}

export function isPasskeyCancelledError(err: unknown): boolean {
  if (!err || typeof err !== 'object') {
    return false;
  }
  const name = 'name' in err ? String((err as { name?: unknown }).name ?? '') : '';
  return name === 'AbortError' || name === 'NotAllowedError';
}

export function isPasskeyAlreadyRegisteredError(err: unknown): boolean {
  if (!err || typeof err !== 'object') {
    return false;
  }
  const name = 'name' in err ? String((err as { name?: unknown }).name ?? '') : '';
  return name === 'InvalidStateError';
}

export function isPasskeyUnsupportedError(err: unknown): boolean {
  if (!err || typeof err !== 'object') {
    return false;
  }
  const name = 'name' in err ? String((err as { name?: unknown }).name ?? '') : '';
  return name === 'PasskeyUnsupportedError';
}

function unwrapPublicKeyOptions(raw: Record<string, unknown>): Record<string, unknown> {
  const inner = raw.publicKey;
  if (inner && typeof inner === 'object' && !Array.isArray(inner)) {
    return inner as Record<string, unknown>;
  }
  return raw;
}

function decodeCredentialDescriptors(
  rawList: unknown,
): PublicKeyCredentialDescriptor[] | undefined {
  if (!Array.isArray(rawList)) {
    return undefined;
  }
  const out: PublicKeyCredentialDescriptor[] = [];
  for (const item of rawList) {
    if (!item || typeof item !== 'object') continue;
    const rec = item as Record<string, unknown>;
    if (typeof rec.id !== 'string' || typeof rec.type !== 'string') continue;
    const desc: PublicKeyCredentialDescriptor = {
      type: rec.type as PublicKeyCredentialType,
      id: base64UrlToUint8Array(rec.id) as BufferSource,
    };
    if (Array.isArray(rec.transports)) {
      desc.transports = rec.transports.filter(
        (t): t is AuthenticatorTransport => typeof t === 'string',
      );
    }
    out.push(desc);
  }
  return out;
}

export function prepareCreationOptions(
  raw: Record<string, unknown>,
): PublicKeyCredentialCreationOptions {
  const src = unwrapPublicKeyOptions(raw);
  const userObj = (src.user ?? {}) as Record<string, unknown>;
  if (typeof src.challenge !== 'string' || typeof userObj.id !== 'string') {
    throw new Error('Invalid Passkey registration options from server.');
  }
  const publicKey: PublicKeyCredentialCreationOptions = {
    ...(src as unknown as PublicKeyCredentialCreationOptions),
    challenge: base64UrlToUint8Array(src.challenge) as BufferSource,
    user: {
      ...(userObj as unknown as PublicKeyCredentialUserEntity),
      id: base64UrlToUint8Array(userObj.id) as BufferSource,
    },
  };
  const exclude = decodeCredentialDescriptors(src.excludeCredentials);
  if (exclude) {
    publicKey.excludeCredentials = exclude;
  } else {
    delete publicKey.excludeCredentials;
  }
  return publicKey;
}

export function prepareRequestOptions(
  raw: Record<string, unknown>,
): PublicKeyCredentialRequestOptions {
  const src = unwrapPublicKeyOptions(raw);
  if (typeof src.challenge !== 'string') {
    throw new Error('Invalid Passkey login options from server.');
  }
  const publicKey: PublicKeyCredentialRequestOptions = {
    ...(src as unknown as PublicKeyCredentialRequestOptions),
    challenge: base64UrlToUint8Array(src.challenge) as BufferSource,
  };
  const allow = decodeCredentialDescriptors(src.allowCredentials);
  if (allow) {
    publicKey.allowCredentials = allow;
  } else {
    delete publicKey.allowCredentials;
  }
  return publicKey;
}

export function serializeCreationCredential(
  cred: PublicKeyCredential,
): Record<string, unknown> {
  const response = cred.response as AuthenticatorAttestationResponse;
  const transports =
    typeof response.getTransports === 'function' ? response.getTransports() : [];
  const payload: Record<string, unknown> = {
    id: cred.id,
    rawId: uint8ArrayToBase64Url(cred.rawId),
    type: cred.type,
    response: {
      clientDataJSON: uint8ArrayToBase64Url(response.clientDataJSON),
      attestationObject: uint8ArrayToBase64Url(response.attestationObject),
      ...(transports.length > 0 ? { transports } : {}),
    },
    clientExtensionResults:
      typeof cred.getClientExtensionResults === 'function'
        ? cred.getClientExtensionResults()
        : {},
  };
  if (cred.authenticatorAttachment) {
    payload.authenticatorAttachment = cred.authenticatorAttachment;
  }
  return payload;
}

export function serializeAssertionCredential(
  cred: PublicKeyCredential,
): Record<string, unknown> {
  const response = cred.response as AuthenticatorAssertionResponse;
  const responseObj: Record<string, unknown> = {
    clientDataJSON: uint8ArrayToBase64Url(response.clientDataJSON),
    authenticatorData: uint8ArrayToBase64Url(response.authenticatorData),
    signature: uint8ArrayToBase64Url(response.signature),
  };
  if (response.userHandle && response.userHandle.byteLength > 0) {
    responseObj.userHandle = uint8ArrayToBase64Url(response.userHandle);
  }
  const payload: Record<string, unknown> = {
    id: cred.id,
    rawId: uint8ArrayToBase64Url(cred.rawId),
    type: cred.type,
    response: responseObj,
    clientExtensionResults:
      typeof cred.getClientExtensionResults === 'function'
        ? cred.getClientExtensionResults()
        : {},
  };
  if (cred.authenticatorAttachment) {
    payload.authenticatorAttachment = cred.authenticatorAttachment;
  }
  return payload;
}

export async function createPasskeyCredential(
  options: Record<string, unknown>,
  signal?: AbortSignal,
): Promise<Record<string, unknown>> {
  assertPasskeySupported();
  const publicKey = prepareCreationOptions(options);
  const created = await navigator.credentials.create({ publicKey, signal });
  if (!created || created.type !== 'public-key') {
    throw new Error('Failed to create passkey credential.');
  }
  return serializeCreationCredential(created as PublicKeyCredential);
}

export async function getPasskeyCredential(
  options: Record<string, unknown>,
  signal?: AbortSignal,
): Promise<Record<string, unknown>> {
  assertPasskeySupported();
  const publicKey = prepareRequestOptions(options);
  const assertion = await navigator.credentials.get({ publicKey, signal });
  if (!assertion || assertion.type !== 'public-key') {
    throw new Error('Failed to obtain passkey assertion.');
  }
  return serializeAssertionCredential(assertion as PublicKeyCredential);
}
