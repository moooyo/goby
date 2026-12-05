import assert from 'node:assert/strict';
import test from 'node:test';
import { validRuntimeSettings } from './runtimeSettings.ts';
import type { RuntimeSettings } from './runtimeSettings.ts';
import { parseRuntimeDraft, runtimeDraft } from './runtimeSettingsDraft.ts';
import { serverChinese } from './feature-i18n-server.ts';

function sampleRuntimeSettings(): RuntimeSettings {
  const defaults = {
    Network: { BindHost: '127.0.0.1', HttpPort: 8096 },
    Hardware: { Decode: 'software', Encode: 'software', DeviceId: '' },
    Threads: 2,
    H264: { Preset: 'veryfast' as const, RateControl: 'bitrate' as const, CRF: 23, ThreadCount: null, X264Options: '' },
    HEVC: { Preset: 'fast' as const, RateControl: 'bitrate' as const, CRF: 28, ThreadCount: null, X264Options: '' },
    SoftwareToneMapping: true,
    VulkanToneMapping: false,
    Transcoding: {
      EnableHevcEncoding: true,
      EnableHardwareEncoding: true,
      DownMixAudioBoost: 1,
      EnableSubtitleExtraction: true,
      EnableOnTheFlyAttachmentExtraction: true,
    },
    TranscodingTempPath: '/var/cache/goby/transcode',
    MetadataDir: '',
    HostStatusEnabled: false,
    HostStatusMediaStorage: false,
    SoftwareToneMapOptions: { ToneMapSizeLimit: 'None' as const, SoftwareToneMapAlgorithm: 'Hable' as const },
    CodecConfigurations: [
      { CodecId: 'V-E-libx264' as const, IsEnabled: true, Priority: 0 },
      { CodecId: 'V-E-libx265' as const, IsEnabled: true, Priority: 0 },
    ],
    EnableThrottling: false,
    GeneratedHLSWindows: false,
    EnableVideoPlaybackTranscoding: true,
    EnableAudioPlaybackTranscoding: true,
    EnablePlaybackRemuxing: true,
    ExtractionThreadCount: 1,
    CodecProfileLimits: { H264: 'high' as const, HEVC: 'main10' as const },
    SubtitleOptions: { AllowAssToText: true },
  };
  const { Network: _network, TranscodingTempPath: _path, MetadataDir: _meta, ...effective } = defaults;
  return {
    Defaults: defaults,
    Overrides: {
      Network: null,
      Hardware: null,
      Threads: null,
      H264: null,
      HEVC: null,
      SoftwareToneMapping: null,
      VulkanToneMapping: null,
      Transcoding: null,
      TranscodingTempPath: null,
      MetadataDir: null,
      HostStatusEnabled: null,
      HostStatusMediaStorage: null,
      SoftwareToneMapOptions: null,
      CodecConfigurations: null,
      EnableThrottling: null,
      GeneratedHLSWindows: null,
      EnableVideoPlaybackTranscoding: null,
      EnableAudioPlaybackTranscoding: null,
      EnablePlaybackRemuxing: null,
      ExtractionThreadCount: null,
      CodecProfileLimits: null,
      SubtitleOptions: null,
    },
    Effective: effective,
    Sources: {
      Network: { BindHost: 'deployment', HttpPort: 'deployment' },
      Hardware: 'deployment',
      Threads: 'deployment',
      H264: 'deployment',
      HEVC: 'deployment',
      SoftwareToneMapping: 'deployment',
      VulkanToneMapping: 'deployment',
      Transcoding: 'deployment',
      TranscodingTempPath: 'deployment',
      MetadataDir: 'deployment',
      HostStatusEnabled: 'deployment',
      HostStatusMediaStorage: 'deployment',
      SoftwareToneMapOptions: 'deployment',
      CodecConfigurations: 'deployment',
      EnableThrottling: 'deployment',
      GeneratedHLSWindows: 'deployment',
      EnableVideoPlaybackTranscoding: 'deployment',
      EnableAudioPlaybackTranscoding: 'deployment',
      EnablePlaybackRemuxing: 'deployment',
      ExtractionThreadCount: 'deployment',
      CodecProfileLimits: 'deployment',
      SubtitleOptions: 'deployment',
    },
    Network: {
      Desired: { ...defaults.Network },
      Active: { Configured: { ...defaults.Network }, BoundHost: '127.0.0.1', HttpPort: 8096, Revision: '1' },
      RestartRequired: false,
      ReconnectURL: '',
    },
    Hardware: { Available: true, Code: '', Devices: [] },
    TranscodingTempPath: { Desired: defaults.TranscodingTempPath, Active: defaults.TranscodingTempPath, RestartRequired: false },
    MetadataDir: { Desired: '', Active: '', RestartRequired: false },
    Effects: {
      Network: 'restart',
      Hardware: 'next_admission',
      Threads: 'next_admission',
      H264: 'next_admission',
      HEVC: 'next_admission',
      SoftwareToneMapping: 'next_admission',
      VulkanToneMapping: 'next_admission',
      Transcoding: 'next_admission',
      TranscodingTempPath: 'restart',
      MetadataDir: 'restart',
      HostStatusEnabled: 'immediate',
      HostStatusMediaStorage: 'immediate',
      SoftwareToneMapOptions: 'next_admission',
      CodecConfigurations: 'next_admission',
      EnableThrottling: 'next_hls_playback',
      GeneratedHLSWindows: 'next_hls_playback',
      EnableVideoPlaybackTranscoding: 'next_admission',
      EnableAudioPlaybackTranscoding: 'next_admission',
      EnablePlaybackRemuxing: 'next_admission',
      ExtractionThreadCount: 'next_image_extraction',
      CodecProfileLimits: 'next_admission',
      SubtitleOptions: 'next_admission',
    },
    Applicability: {
      H264: 'software_h264_output',
      HEVC: 'software_hevc_output',
      SoftwareToneMapping: 'software_filter',
      VulkanToneMapping: 'vulkan_filter',
      Transcoding: 'encoding_and_extraction',
      TranscodingTempPath: 'cache_root_after_restart',
      MetadataDir: 'metadata_root_after_restart',
      HostStatusEnabled: 'host_status_telemetry',
      HostStatusMediaStorage: 'host_status_media_storage',
      SoftwareToneMapOptions: 'software_tone_mapping',
      CodecConfigurations: 'software_video_encoding',
      EnableThrottling: 'file_hls_video_encoding',
      GeneratedHLSWindows: 'file_hls_video_encoding',
      EnableVideoPlaybackTranscoding: 'video_playback_transcoding',
      EnableAudioPlaybackTranscoding: 'audio_playback_transcoding',
      EnablePlaybackRemuxing: 'playback_remuxing',
      ExtractionThreadCount: 'image_extraction',
      CodecProfileLimits: 'new_video_encoding',
      SubtitleOptions: 'ass_text_negotiation',
    },
  };
}

test('validRuntimeSettings validates MetadataDir and HostStatus contracts', () => {
  const valid = sampleRuntimeSettings();
  assert.equal(validRuntimeSettings(valid), true);

  const withOverrides = sampleRuntimeSettings();
  withOverrides.Overrides.MetadataDir = '/var/lib/goby/metadata';
  withOverrides.Overrides.HostStatusEnabled = true;
  withOverrides.Overrides.HostStatusMediaStorage = false;
  withOverrides.Sources.MetadataDir = 'database';
  withOverrides.Sources.HostStatusEnabled = 'database';
  withOverrides.Sources.HostStatusMediaStorage = 'database';
  withOverrides.Effective.HostStatusEnabled = true;
  withOverrides.MetadataDir = { Desired: '/var/lib/goby/metadata', Active: '', RestartRequired: true };
  assert.equal(validRuntimeSettings(withOverrides), true);

  // Reject wrong effect or missing MetadataDir projection
  const wrongEffect = sampleRuntimeSettings();
  (wrongEffect.Effects as Record<string, string>).HostStatusEnabled = 'restart';
  assert.equal(validRuntimeSettings(wrongEffect), false);

  const missingMetadataDir = sampleRuntimeSettings() as unknown as Record<string, unknown>;
  delete missingMetadataDir.MetadataDir;
  assert.equal(validRuntimeSettings(missingMetadataDir), false);
});

test('runtimeDraft and parseRuntimeDraft validate MetadataDir and HostStatus toggles', () => {
  const initial = sampleRuntimeSettings();
  const baseDraft = runtimeDraft(initial);
  const unchanged = parseRuntimeDraft(baseDraft);
  assert.deepEqual(unchanged.errors, {});
  assert.deepEqual(unchanged.value, {});

  // Set custom MetadataDir and enable HostStatus toggles
  const edited = {
    ...baseDraft,
    MetadataDir: { override: true, value: '/var/lib/goby/metadata' },
    HostStatusEnabled: { override: true, value: true },
    HostStatusMediaStorage: { override: true, value: true },
  };
  const parsed = parseRuntimeDraft(edited);
  assert.deepEqual(parsed.errors, {});
  assert.deepEqual(parsed.value, {
    MetadataDir: '/var/lib/goby/metadata',
    HostStatusEnabled: true,
    HostStatusMediaStorage: true,
  });

  // Enabling detached metadata with empty path is rejected; toggling off disables it via null
  const emptyMeta = parseRuntimeDraft({
    ...baseDraft,
    MetadataDir: { override: true, value: '' },
  });
  assert.equal(emptyMeta.value, undefined);
  assert.ok(emptyMeta.errors['Runtime.MetadataDir']);

  // Resetting existing overrides emits explicit nulls
  const saved = sampleRuntimeSettings();
  saved.Overrides.MetadataDir = '/var/lib/goby/metadata';
  saved.Overrides.HostStatusEnabled = true;
  saved.Overrides.HostStatusMediaStorage = false;
  const resetDraft = runtimeDraft(saved);
  const resetParsed = parseRuntimeDraft({
    ...resetDraft,
    MetadataDir: { ...resetDraft.MetadataDir, override: false },
    HostStatusEnabled: { ...resetDraft.HostStatusEnabled, override: false },
    HostStatusMediaStorage: { ...resetDraft.HostStatusMediaStorage, override: false },
  });
  assert.deepEqual(resetParsed.errors, {});
  assert.deepEqual(resetParsed.value, {
    MetadataDir: null,
    HostStatusEnabled: null,
    HostStatusMediaStorage: null,
  });

  // Reject non-canonical MetadataDir values
  for (const invalidPath of ['/', 'relative/meta', '/var/lib/../meta', '/var/lib/meta/', '/var/lib\\meta', ' /var/lib/meta', '/var/lib//meta']) {
    const bad = parseRuntimeDraft({
      ...baseDraft,
      MetadataDir: { override: true, value: invalidPath },
    });
    assert.equal(bad.value, undefined, `expected rejection for ${invalidPath}`);
    assert.ok(bad.errors['Runtime.MetadataDir'], `expected Runtime.MetadataDir error for ${invalidPath}`);
  }
});

test('serverChinese provides translations for MetadataDir and HostStatus settings copy', () => {
  for (const key of [
    'Detached metadata storage',
    'Enable detached metadata storage',
    'Detached metadata directory',
    'The saved detached metadata directory requires a service restart to take effect.',
    'Active metadata directory',
    'Disabled (in-place beside media)',
    'Open Backups & restore',
    'Detached metadata directory changes require a restart',
    'Host telemetry & storage sampling',
    'Host status telemetry',
    'Enable host status telemetry',
    'Media volume capacity sampling',
    'Sample media volume capacity',
    'Host status telemetry is currently disabled, so media volume capacity sampling will not take effect until host status telemetry is enabled.',
  ]) {
    assert.ok(serverChinese[key], `missing Simplified Chinese translation for: ${key}`);
  }
});
