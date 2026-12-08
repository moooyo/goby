import assert from 'node:assert/strict';
import test from 'node:test';
import { browserDeviceProfile } from './api.ts';
import {
  disableClientPGS,
  resetClientSubtitleCircuitBreakers,
} from './subtitles/subtitleCapabilities.ts';

interface DeviceProfileShape {
  DeclaredFeatures?: string[];
  SubtitleProfiles: Array<{
    Format: string;
    Method: string;
    Container?: string;
    Protocol?: string;
  }>;
}

test('browserDeviceProfile declares GobyClientPGSV1 and prepends External PGS before Encode when pgs is true', () => {
  resetClientSubtitleCircuitBreakers();
  const profile = browserDeviceProfile({}, {}, { ass: true, pgs: true }) as DeviceProfileShape;

  assert.ok(Array.isArray(profile.DeclaredFeatures));
  assert.ok(profile.DeclaredFeatures.includes('GobyClientPGSV1'));
  // ASS WASM renderer is not bundled yet; GobyClientASSV1 must not be declared.
  assert.equal(profile.DeclaredFeatures.includes('GobyClientASSV1'), false);

  const externalPgsIndex = profile.SubtitleProfiles.findIndex(
    (entry) => entry.Format === 'hdmv_pgs_subtitle' && entry.Method === 'External',
  );
  const encodeBitmapIndex = profile.SubtitleProfiles.findIndex(
    (entry) =>
      entry.Format === 'hdmv_pgs_subtitle,dvd_subtitle' &&
      entry.Method === 'Encode' &&
      entry.Container === 'ts' &&
      entry.Protocol === 'hls',
  );

  assert.ok(externalPgsIndex >= 0, 'External PGS profile must be present');
  assert.ok(encodeBitmapIndex >= 0, 'Encode bitmap fallback profile must remain present');
  assert.ok(
    externalPgsIndex < encodeBitmapIndex,
    'External PGS profile must appear before Encode fallback',
  );
});

test('browserDeviceProfile omits GobyClientPGSV1 and External PGS when pgs is false', () => {
  resetClientSubtitleCircuitBreakers();
  const profile = browserDeviceProfile({}, {}, { ass: false, pgs: false }) as DeviceProfileShape;

  assert.equal(profile.DeclaredFeatures, undefined);
  assert.equal(
    profile.SubtitleProfiles.some(
      (entry) => entry.Format.split(',').includes('hdmv_pgs_subtitle') && entry.Method === 'External',
    ),
    false,
  );
  assert.equal(
    profile.SubtitleProfiles.some(
      (entry) => entry.Format === 'hdmv_pgs_subtitle,dvd_subtitle' && entry.Method === 'Encode',
    ),
    true,
  );
});

test('browserDeviceProfile preserves HLS declared features alongside GobyClientPGSV1', () => {
  resetClientSubtitleCircuitBreakers();
  const mseProfile = browserDeviceProfile(
    {},
    { externalText: 'mse' },
    { ass: false, pgs: true },
  ) as DeviceProfileShape;
  assert.deepEqual(mseProfile.DeclaredFeatures, [
    'GobyMSEHLSExternalTextV1',
    'GobyClientPGSV1',
  ]);

  const nativeProfile = browserDeviceProfile(
    {},
    { externalText: 'native', startupRecovery: true },
    { ass: false, pgs: true },
  ) as DeviceProfileShape;
  assert.deepEqual(nativeProfile.DeclaredFeatures, [
    'GobyNativeHLSExternalTextV1',
    'GobyNativeHLSStartupRecoveryV1',
    'GobyClientPGSV1',
  ]);

  const nativeNoPgs = browserDeviceProfile(
    {},
    { externalText: 'native', startupRecovery: true },
    { ass: false, pgs: false },
  ) as DeviceProfileShape;
  assert.deepEqual(nativeNoPgs.DeclaredFeatures, [
    'GobyNativeHLSExternalTextV1',
    'GobyNativeHLSStartupRecoveryV1',
  ]);
});

test('browserDeviceProfile defaults safely in Node and respects PGS circuit breaker', () => {
  resetClientSubtitleCircuitBreakers();
  const defaultNodeProfile = browserDeviceProfile() as DeviceProfileShape;
  assert.equal(defaultNodeProfile.DeclaredFeatures, undefined);
  assert.equal(
    defaultNodeProfile.SubtitleProfiles.some((entry) => entry.Format === 'hdmv_pgs_subtitle'),
    false,
  );

  disableClientPGS();
  const trippedProfile = browserDeviceProfile() as DeviceProfileShape;
  assert.equal(trippedProfile.DeclaredFeatures, undefined);
  resetClientSubtitleCircuitBreakers();
});
