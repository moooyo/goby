import assert from 'node:assert/strict';
import test from 'node:test';
import vm from 'node:vm';

import {
  base64UrlToUint8Array,
  isPasskeyAlreadyRegisteredError,
  isPasskeyCancelledError,
  isPasskeyUnsupportedError,
  isWebAuthnDomainHostname,
  prepareCreationOptions,
  prepareRequestOptions,
  serializeAssertionCredential,
  serializeCreationCredential,
  uint8ArrayToBase64Url,
} from './passkey.ts';

test('base64url round-trips binary payloads without padding', () => {
  const bytes = new Uint8Array([0, 1, 2, 250, 251, 252, 253, 254, 255]);
  const encoded = uint8ArrayToBase64Url(bytes);
  assert.equal(encoded.includes('+'), false);
  assert.equal(encoded.includes('/'), false);
  assert.equal(encoded.includes('='), false);
  assert.deepEqual(base64UrlToUint8Array(encoded), bytes);
  assert.deepEqual(base64UrlToUint8Array(' AQID= '), new Uint8Array([1, 2, 3]));
});

test('prepareCreationOptions decodes challenge, user.id, and excludeCredentials', () => {
  const challengeBytes = new Uint8Array([10, 20, 30, 40]);
  const userBytes = new Uint8Array([0, 0, 0, 0, 0, 0, 0, 1]);
  const excludeBytes = new Uint8Array([99, 100, 101]);

  const opts = prepareCreationOptions({
    publicKey: {
      rp: { name: 'Goby', id: 'emby.example.com' },
      challenge: uint8ArrayToBase64Url(challengeBytes),
      user: {
        id: uint8ArrayToBase64Url(userBytes),
        name: 'admin',
        displayName: 'admin',
      },
      pubKeyCredParams: [{ type: 'public-key', alg: -7 }],
      excludeCredentials: [
        {
          type: 'public-key',
          id: uint8ArrayToBase64Url(excludeBytes),
          transports: ['internal'],
        },
      ],
    },
  });

  assert.deepEqual(new Uint8Array(opts.challenge as Uint8Array), challengeBytes);
  assert.deepEqual(new Uint8Array(opts.user.id as Uint8Array), userBytes);
  assert.equal(opts.excludeCredentials?.length, 1);
  assert.deepEqual(new Uint8Array(opts.excludeCredentials![0]!.id as Uint8Array), excludeBytes);
});

test('prepareRequestOptions decodes challenge and allowCredentials', () => {
  const challengeBytes = new Uint8Array([5, 6, 7, 8]);
  const allowBytes = new Uint8Array([1, 2, 3]);
  const opts = prepareRequestOptions({
    publicKey: {
      challenge: uint8ArrayToBase64Url(challengeBytes),
      rpId: 'emby.example.com',
      allowCredentials: [{ type: 'public-key', id: uint8ArrayToBase64Url(allowBytes) }],
    },
  });

  assert.deepEqual(new Uint8Array(opts.challenge as Uint8Array), challengeBytes);
  assert.deepEqual(new Uint8Array(opts.allowCredentials![0]!.id as Uint8Array), allowBytes);

  const nullAllow = prepareRequestOptions({
    publicKey: {
      challenge: uint8ArrayToBase64Url(challengeBytes),
      rpId: 'emby.example.com',
      allowCredentials: null,
    },
  });
  assert.equal('allowCredentials' in nullAllow, false);

  const nullExclude = prepareCreationOptions({
    publicKey: {
      rp: { name: 'Goby', id: 'emby.example.com' },
      challenge: uint8ArrayToBase64Url(challengeBytes),
      user: {
        id: uint8ArrayToBase64Url(new Uint8Array([1, 2, 3, 4])),
        name: 'admin',
        displayName: 'admin',
      },
      pubKeyCredParams: [{ type: 'public-key', alg: -7 }],
      excludeCredentials: null,
    },
  });
  assert.equal('excludeCredentials' in nullExclude, false);
});

test('serializeCreationCredential and serializeAssertionCredential emit base64url JSON', () => {
  const rawId = new Uint8Array([1, 2, 3, 4]).buffer;
  const clientDataJSON = new Uint8Array([123, 125]).buffer;
  const attestationObject = new Uint8Array([9, 8, 7]).buffer;

  const created = serializeCreationCredential({
    id: uint8ArrayToBase64Url(rawId),
    rawId,
    type: 'public-key',
    authenticatorAttachment: 'platform',
    response: {
      clientDataJSON,
      attestationObject,
      getTransports: () => ['internal', 'hybrid'],
    },
    getClientExtensionResults: () => ({}),
  } as unknown as PublicKeyCredential);

  assert.equal(created.id, uint8ArrayToBase64Url(rawId));
  assert.equal(created.authenticatorAttachment, 'platform');
  assert.deepEqual((created.response as Record<string, unknown>).transports, ['internal', 'hybrid']);

  const authData = new Uint8Array([11, 12]).buffer;
  const sig = new Uint8Array([21, 22]).buffer;
  const userHandle = new Uint8Array([0, 0, 0, 0, 0, 0, 0, 7]).buffer;

  const asserted = serializeAssertionCredential({
    id: uint8ArrayToBase64Url(rawId),
    rawId,
    type: 'public-key',
    response: {
      clientDataJSON,
      authenticatorData: authData,
      signature: sig,
      userHandle,
    },
    getClientExtensionResults: () => ({}),
  } as unknown as PublicKeyCredential);

  const resp = asserted.response as Record<string, unknown>;
  assert.equal(resp.authenticatorData, uint8ArrayToBase64Url(authData));
  assert.equal(resp.signature, uint8ArrayToBase64Url(sig));
  assert.equal(resp.userHandle, uint8ArrayToBase64Url(userHandle));
});

test('isPasskeyCancelledError, isPasskeyAlreadyRegisteredError, and isPasskeyUnsupportedError classify DOM errors', () => {
  const abort = Object.assign(new Error('aborted'), { name: 'AbortError' });
  const denied = Object.assign(new Error('cancelled'), { name: 'NotAllowedError' });
  const dup = Object.assign(new Error('already registered'), { name: 'InvalidStateError' });
  const unsupported = Object.assign(new Error('unsupported'), { name: 'PasskeyUnsupportedError' });
  const other = new Error('network failed');

  assert.equal(isPasskeyCancelledError(abort), true);
  assert.equal(isPasskeyCancelledError(denied), true);
  assert.equal(isPasskeyCancelledError(other), false);
  assert.equal(isPasskeyAlreadyRegisteredError(dup), true);
  assert.equal(isPasskeyAlreadyRegisteredError(other), false);
  assert.equal(isPasskeyUnsupportedError(unsupported), true);
  assert.equal(isPasskeyUnsupportedError(other), false);
});

test('isWebAuthnDomainHostname accepts domains and localhost while rejecting IP literals and invalid labels', () => {
  assert.equal(isWebAuthnDomainHostname('emby.zshrc.dev'), true);
  assert.equal(isWebAuthnDomainHostname('localhost'), true);
  assert.equal(isWebAuthnDomainHostname('127.0.0.1'), false);
  assert.equal(isWebAuthnDomainHostname('127.1'), false);
  assert.equal(isWebAuthnDomainHostname('127.0x1'), false);
  assert.equal(isWebAuthnDomainHostname('0x7f.0.0.1'), false);
  assert.equal(isWebAuthnDomainHostname('192.168.1.50'), false);
  assert.equal(isWebAuthnDomainHostname('[::1]'), false);
  assert.equal(isWebAuthnDomainHostname('::1'), false);
  assert.equal(isWebAuthnDomainHostname('goby'), false);
  assert.equal(isWebAuthnDomainHostname('nas'), false);
  assert.equal(isWebAuthnDomainHostname('emby.zshrc.dev.'), false);
  assert.equal(isWebAuthnDomainHostname('.emby.zshrc.dev'), false);
  assert.equal(isWebAuthnDomainHostname(''), false);
});

test('uint8ArrayToBase64Url handles cross-realm ArrayBuffer values', () => {
  const crossRealmBuf = vm.runInNewContext('new Uint8Array([1, 2, 3, 255]).buffer') as ArrayBuffer;
  assert.equal(uint8ArrayToBase64Url(crossRealmBuf), 'AQID_w');
});
