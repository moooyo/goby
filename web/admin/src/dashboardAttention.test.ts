import assert from 'node:assert/strict';
import test from 'node:test';
import type { JobsResponse, LibrariesResponse, LibraryStorageDirectoriesResponse, OverviewResponse, ServerSettings, TaskDefinitionsResponse } from './api.ts';
import type { BackupPolicy } from './backupPolicyApi.ts';
import { dashboardAttention } from './dashboardAttention.ts';
import type { SystemStatus } from './systemStatusApi.ts';
import type { Observation } from './useDashboardStatus.ts';

const t = (key: string, values?: Record<string, string | number>) =>
  values ? Object.entries(values).reduce((text, [name, value]) => text.replaceAll(`{${name}}`, String(value)), key) : key;

function ok<T>(data: T): Observation<T> {
  return { data, loading: false, readAt: 1_000 };
}

function healthyResources(directories: Observation<LibraryStorageDirectoriesResponse>) {
  return {
    overview: ok<OverviewResponse>({
      Server: { Id: 'a'.repeat(32), Name: 'Goby', Version: '0.1.0' },
      Database: { Status: 'ok', Engine: 'PostgreSQL' },
      Counts: { Users: 1, Libraries: 1, Items: 10, ActiveSessions: 0 },
      Runtime: { GoVersion: 'go1.27.1' },
      Features: { LibraryManagement: true, Playback: true, Transcoding: true, ApplicationKeys: true },
    }),
    system: ok<SystemStatus>({
      Timestamp: '2026-12-05T00:00:00Z',
      UptimeSeconds: 600,
      Host: { OS: 'linux', Architecture: 'amd64', CPUCount: 4 },
      CPU: { UsagePercent: null, Load1: null, Load5: null, Load15: null },
      Memory: { TotalBytes: null, UsedBytes: null, CachedBytes: null, SwapUsedBytes: null },
      Storage: { TotalBytes: null, UsedBytes: null, Complete: false, Volumes: [] },
      Transcoding: { Available: true, Active: 0, Limit: 2, HardwareActive: 0, SoftwareActive: 0 },
    }),
    directories,
    backup: ok<BackupPolicy>({
      Revision: '1', Enabled: true,
      Schedule: { Kind: 'daily', DayOfWeek: null, TimeOfDay: '03:00', Timezone: 'UTC' },
      KeepCount: 7, IncludeImages: true, HasPassphrase: true, NextRunAt: null,
      Available: true, UnavailableReason: '', TaskId: '9'.repeat(32), LastRunAt: null, LastRunState: '', LastBackupId: '',
    }),
    tasks: ok<TaskDefinitionsResponse>({ Items: [], TotalRecordCount: 0 }),
    jobs: ok<JobsResponse>({ Items: [], TotalRecordCount: 0 }),
    libraries: ok<LibrariesResponse>({
      Items: [{ Id: 'b'.repeat(32), Name: 'Movies', CollectionType: 'movies', Paths: ['/nas/movies'], CreatedAt: '2026-12-05T00:00:00Z', LastScanAt: null }],
      TotalRecordCount: 1,
    }),
    settings: ok<ServerSettings>({
      Revision: '1',
      Defaults: { ServerName: 'Goby', MaxBitrate: 10_000_000, MaxWidth: 1920, MaxHeight: 1080, MaxAudioChannels: 2 },
      Effective: { ServerName: 'Goby', MaxBitrate: 10_000_000, MaxWidth: 1920, MaxHeight: 1080, MaxAudioChannels: 2 },
      Overrides: { ServerName: null, MaxBitrate: null, MaxWidth: null, MaxHeight: null, MaxAudioChannels: null },
      Sources: { ServerName: 'deployment', MaxBitrate: 'deployment', MaxWidth: 'deployment', MaxHeight: 'deployment', MaxAudioChannels: 'deployment' },
      UpdatedAt: '2026-12-05T00:00:00Z',
      ServerNameMode: 'deployment',
      Encoding: { TranscodingMaxWidth: 0 },
      Deployment: { HostName: 'goby', TranscodingEnabled: true, HardwareDecoder: 'software', HardwareEncoder: 'software', Threads: 2, MaxJobs: 4, MaxUserJobs: 2, MaxSessionJobs: 1 },
      Runtime: { Network: { Desired: { BindHost: '127.0.0.1', HttpPort: 8096 }, Active: { Configured: { BindHost: '127.0.0.1', HttpPort: 8096 }, BoundHost: '127.0.0.1', HttpPort: 8096, Revision: '1' }, RestartRequired: false, ReconnectURL: '' } } as ServerSettings['Runtime'],
    }),
  };
}

test('unchecked on-demand directory observation stays calm without unknown-storage warnings', () => {
  const result = dashboardAttention(healthyResources({ loading: false }), t, 'en');
  assert.deepEqual(result.entries, []);
  assert.deepEqual(result.checks, []);
  assert.equal(result.unknownDirectories, false);
  assert.equal(result.loading, false);
});

test('checked directory observation surfaces unreadable and low-space issues', () => {
  const result = dashboardAttention(healthyResources(ok<LibraryStorageDirectoriesResponse>({
    Items: [
      { Path: '/nas/movies', Available: true, Readable: true, Writable: false, TotalBytes: '1000', UsedBytes: '920', AvailableBytes: '80' },
      { Path: '/nas/shows', Available: false, Readable: false, Writable: null, TotalBytes: null, UsedBytes: null, AvailableBytes: null },
    ],
    TotalRecordCount: 2,
  })), t, 'en');
  assert.deepEqual(result.entries.map((entry) => entry.id), ['capacity:/nas/movies', 'directory:/nas/shows']);
  assert.equal(result.critical, 2);
  assert.deepEqual(result.checks, []);
});

test('failed on-demand directory observation reports a directory-status check failure', () => {
  const result = dashboardAttention(healthyResources({ loading: false, error: new Error('offline') }), t, 'en');
  assert.deepEqual(result.checks.map((item) => ({ id: item.id, state: item.state })), [
    { id: 'directory-status', state: 'failed' },
  ]);
});

test('pending MetadataDir change surfaces a restart-required attention entry', () => {
  const resources = healthyResources({ loading: false });
  resources.settings.data!.Runtime = {
    ...resources.settings.data!.Runtime!,
    MetadataDir: { Desired: '/var/lib/goby/metadata', Active: '', RestartRequired: true },
  } as ServerSettings['Runtime'];
  const result = dashboardAttention(resources, t, 'en');
  assert.equal(result.entries.length, 1);
  assert.equal(result.entries[0]?.id, 'metadata-dir');
  assert.equal(result.entries[0]?.severity, 'warning');
  assert.match(result.entries[0]?.detail ?? '', /\/var\/lib\/goby\/metadata/);
});
