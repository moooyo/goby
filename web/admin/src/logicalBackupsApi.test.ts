import assert from 'node:assert/strict';
import test from 'node:test';
import { adminApi, ApiError, clearSession } from './api.ts';
import {
  exportLogicalBackup,
  formatBundleSize,
  importLogicalBackup,
  inspectLogicalBackup,
  LOGICAL_BACKUP_FORMAT_VERSION,
  LOGICAL_BACKUP_PASSPHRASE_HEADER,
  LOGICAL_BACKUP_VERSION_HEADER,
  parseContentDispositionFilename,
  validateLogicalExportRequest,
} from './logicalBackupsApi.ts';
import type { LogicalBackupImportReport, LogicalBackupManifest } from './logicalBackupsApi.ts';

const SAMPLE_SHA256 = '0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef';

function sampleManifest(overrides: Partial<LogicalBackupManifest> = {}): LogicalBackupManifest {
  return {
    format_version: LOGICAL_BACKUP_FORMAT_VERSION,
    server_id: 'srv-main-01',
    server_version: '0.12.0',
    exported_at: '2026-12-09T10:30:00Z',
    encrypted: false,
    includes_secrets: false,
    includes_credentials: false,
    streams: {
      'users.ndjson': { record_count: 3, sha256: SAMPLE_SHA256, bytes: 420 },
      'watch_state.ndjson': { record_count: 15, sha256: SAMPLE_SHA256, bytes: 2048 },
      'metadata_overrides.ndjson': { record_count: 2, sha256: SAMPLE_SHA256, bytes: 512 },
      'collections.ndjson': { record_count: 1, sha256: SAMPLE_SHA256, bytes: 256 },
      'settings.ndjson': { record_count: 7, sha256: SAMPLE_SHA256, bytes: 640 },
    },
    ...overrides,
  };
}

function sampleImportReport(overrides: Partial<LogicalBackupImportReport> = {}): LogicalBackupImportReport {
  return {
    manifest: sampleManifest(),
    dry_run: true,
    strategy: 'merge_latest',
    users: { imported: 0, updated: 0, skipped: 0, dry_run: 3 },
    watch_states: { imported: 0, updated: 0, skipped: 0, dry_run: 15 },
    metadata_overrides: { imported: 0, updated: 0, skipped: 0, dry_run: 2 },
    collections: { imported: 0, updated: 0, skipped: 0, dry_run: 1 },
    settings: { imported: 0, updated: 0, skipped: 0, dry_run: 7 },
    ...overrides,
  };
}

async function withMockSession(
  csrfToken: string,
  handler: (input: string | URL | Request, init?: RequestInit) => Promise<Response> | Response,
  run: () => Promise<void>,
): Promise<void> {
  const originalFetch = globalThis.fetch;
  globalThis.fetch = (async (input: string | URL | Request, init?: RequestInit) => {
    const url = typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
    if (url === '/admin/v1/session' && (!init?.method || init.method === 'GET')) {
      return new Response(JSON.stringify({
        User: {
          Id: 'user-1',
          Name: 'admin',
          IsAdministrator: true,
          IsDisabled: false,
          HasPassword: true,
          CreatedAt: '2026-01-01T00:00:00Z',
        },
        CSRFToken: csrfToken,
      }), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      });
    }
    return handler(input, init);
  }) as typeof fetch;

  try {
    clearSession();
    await adminApi.getSession();
    await run();
  } finally {
    clearSession();
    globalThis.fetch = originalFetch;
  }
}

test('validateLogicalExportRequest enforces encryption for secrets and credentials', () => {
  assert.equal(validateLogicalExportRequest({}), null);
  assert.equal(validateLogicalExportRequest({ includeSecrets: false, includeCredentials: false, passphrase: '' }), null);
  assert.equal(validateLogicalExportRequest({ passphrase: 'optional-age-passphrase' }), null);
  assert.equal(validateLogicalExportRequest({ includeSecrets: true, passphrase: 'my-secret-passphrase' }), null);
  assert.equal(validateLogicalExportRequest({ includeCredentials: true, passphrase: 'my-secret-passphrase' }), null);
  assert.equal(
    validateLogicalExportRequest({ includeSecrets: true, includeCredentials: true, passphrase: 'my-secret-passphrase' }),
    null,
  );

  assert.equal(validateLogicalExportRequest({ includeSecrets: true }), 'secrets_require_encryption');
  assert.equal(validateLogicalExportRequest({ includeSecrets: true, passphrase: '' }), 'secrets_require_encryption');
  assert.equal(validateLogicalExportRequest({ includeSecrets: true, passphrase: '   ' }), 'secrets_require_encryption');
  assert.equal(validateLogicalExportRequest({ includeCredentials: true }), 'secrets_require_encryption');
  assert.equal(validateLogicalExportRequest({ includeCredentials: true, passphrase: '' }), 'secrets_require_encryption');

  assert.equal(validateLogicalExportRequest({ passphrase: 'a'.repeat(1025) }), 'passphrase_too_long');
  assert.equal(validateLogicalExportRequest({ passphrase: 'bad\uD800pass' }), 'invalid_passphrase');
});

test('parseContentDispositionFilename handles quoted, unquoted, RFC 5987, and fallback values', () => {
  assert.equal(
    parseContentDispositionFilename('attachment; filename="goby-logical-backup-20261209-120000.tar.gz"'),
    'goby-logical-backup-20261209-120000.tar.gz',
  );
  assert.equal(
    parseContentDispositionFilename('attachment; filename="goby-logical-backup-20261209-120000.tar.gz.age"'),
    'goby-logical-backup-20261209-120000.tar.gz.age',
  );
  assert.equal(
    parseContentDispositionFilename('attachment; filename=portable-backup.tar.gz'),
    'portable-backup.tar.gz',
  );
  assert.equal(
    parseContentDispositionFilename("attachment; filename*=UTF-8''goby%20logical%20backup.tar.gz"),
    'goby logical backup.tar.gz',
  );
  assert.equal(parseContentDispositionFilename(null), 'goby-logical-backup.tar.gz');
  assert.equal(parseContentDispositionFilename('attachment; filename="../escape.tar.gz"', 'fallback.tar.gz'), 'fallback.tar.gz');
  assert.equal(parseContentDispositionFilename('inline', 'fallback.tar.gz'), 'fallback.tar.gz');
});

test('formatBundleSize formats byte counts cleanly', () => {
  assert.equal(formatBundleSize(0), '0 B');
  assert.equal(formatBundleSize(-5), '0 B');
  assert.equal(formatBundleSize(Number.NaN), '0 B');
  assert.equal(formatBundleSize(512), '512 B');
  assert.equal(formatBundleSize(1024), '1 KiB');
  assert.equal(formatBundleSize(1536), '1.5 KiB');
  assert.equal(formatBundleSize(1024 * 1024), '1 MiB');
});

test('exportLogicalBackup sends CSRF + JSON options and parses headers and blob', async () => {
  let capturedUrl = '';
  let capturedInit: RequestInit | undefined;

  await withMockSession('csrf-export-token', (input, init) => {
    capturedUrl = String(input);
    capturedInit = init;
    return new Response(new Uint8Array([0x1f, 0x8b, 0x08, 0x00]), {
      status: 200,
      headers: {
        'Content-Type': 'application/octet-stream',
        'Content-Disposition': 'attachment; filename="goby-logical-backup-20261209-103000.tar.gz.age"',
        [LOGICAL_BACKUP_VERSION_HEADER]: LOGICAL_BACKUP_FORMAT_VERSION,
      },
    });
  }, async () => {
    const result = await exportLogicalBackup({
      includeSecrets: true,
      includeCredentials: true,
      passphrase: 'age-passphrase-value',
    });

    assert.equal(capturedUrl, '/admin/v1/logical-backups/export');
    assert.equal(capturedInit?.method, 'POST');
    const headers = new Headers(capturedInit?.headers);
    assert.equal(headers.get('X-CSRF-Token'), 'csrf-export-token');
    assert.equal(headers.get('Content-Type'), 'application/json');
    assert.deepEqual(JSON.parse(String(capturedInit?.body)), {
      includeSecrets: true,
      includeCredentials: true,
      passphrase: 'age-passphrase-value',
    });

    assert.equal(result.filename, 'goby-logical-backup-20261209-103000.tar.gz.age');
    assert.equal(result.formatVersion, LOGICAL_BACKUP_FORMAT_VERSION);
    assert.equal(result.blob.size, 4);
  });
});

test('exportLogicalBackup rejects secrets without passphrase and propagates 400/503 API errors', async () => {
  let fetchCalled = false;
  await withMockSession('csrf-token', () => {
    fetchCalled = true;
    return new Response(JSON.stringify({
      Error: { Code: 'dataplane_read_only', Message: 'Node is read-only data plane.' },
      RequestId: 'req-dp-1',
    }), { status: 503, headers: { 'Content-Type': 'application/json' } });
  }, async () => {
    await assert.rejects(
      () => exportLogicalBackup({ includeSecrets: true, passphrase: '' }),
      (err: unknown) => err instanceof ApiError && err.status === 400 && err.code === 'secrets_require_encryption',
    );
    assert.equal(fetchCalled, false);

    await assert.rejects(
      () => exportLogicalBackup({ includeSecrets: false, includeCredentials: false }),
      (err: unknown) => err instanceof ApiError
        && err.status === 503
        && err.code === 'dataplane_read_only'
        && err.requestId === 'req-dp-1',
    );
    assert.equal(fetchCalled, true);
  });
});

test('inspectLogicalBackup omits passphrase header when empty and sends it when non-empty', async () => {
  const seenHeaders: Headers[] = [];
  const seenUrls: string[] = [];

  await withMockSession('csrf-inspect-token', (input, init) => {
    seenUrls.push(String(input));
    seenHeaders.push(new Headers(init?.headers));
    return new Response(JSON.stringify(sampleManifest({ encrypted: seenHeaders.length === 2 })), {
      status: 200,
      headers: {
        'Content-Type': 'application/json',
        [LOGICAL_BACKUP_VERSION_HEADER]: LOGICAL_BACKUP_FORMAT_VERSION,
      },
    });
  }, async () => {
    const plainBlob = new Blob([new Uint8Array([1, 2, 3, 4])]);
    const plainManifest = await inspectLogicalBackup(plainBlob, '');
    assert.equal(plainManifest.format_version, LOGICAL_BACKUP_FORMAT_VERSION);
    assert.equal(plainManifest.encrypted, false);
    assert.equal(plainManifest.streams['users.ndjson']?.record_count, 3);

    const encryptedBuf = new Uint8Array([5, 6, 7, 8]).buffer;
    const encryptedManifest = await inspectLogicalBackup(encryptedBuf, 'secret-age-key');
    assert.equal(encryptedManifest.encrypted, true);

    assert.deepEqual(seenUrls, ['/admin/v1/logical-backups/inspect', '/admin/v1/logical-backups/inspect']);
    assert.equal(seenHeaders[0]?.get('X-CSRF-Token'), 'csrf-inspect-token');
    assert.equal(seenHeaders[0]?.get('Content-Type'), 'application/octet-stream');
    assert.equal(seenHeaders[0]?.has(LOGICAL_BACKUP_PASSPHRASE_HEADER), false);

    assert.equal(seenHeaders[1]?.get('X-CSRF-Token'), 'csrf-inspect-token');
    assert.equal(seenHeaders[1]?.get(LOGICAL_BACKUP_PASSPHRASE_HEADER), 'secret-age-key');
  });
});

test('inspectLogicalBackup propagates 400 decryption_required error', async () => {
  await withMockSession('csrf-inspect-err', () => new Response(JSON.stringify({
    Error: {
      Code: 'decryption_required',
      Message: 'This logical backup bundle is encrypted and requires X-Goby-Backup-Passphrase.',
    },
    RequestId: 'req-dec-1',
  }), {
    status: 400,
    headers: { 'Content-Type': 'application/json' },
  }), async () => {
    await assert.rejects(
      () => inspectLogicalBackup(new Blob([new Uint8Array([1, 2])])),
      (err: unknown) => err instanceof ApiError
        && err.status === 400
        && err.code === 'decryption_required'
        && err.requestId === 'req-dec-1',
    );
  });
});

test('importLogicalBackup builds query params, headers, parses report, and propagates errors', async () => {
  const requests: { url: string; method?: string; headers: Headers }[] = [];

  await withMockSession('csrf-import-token', (input, init) => {
    const url = String(input);
    const headers = new Headers(init?.headers);
    requests.push({ url, method: init?.method, headers });

    if (url.includes('strategy=overwrite')) {
      return new Response(JSON.stringify({
        Error: { Code: 'dataplane_read_only', Message: 'Data plane nodes cannot import logical backups.' },
        RequestId: 'req-ro-2',
      }), { status: 503, headers: { 'Content-Type': 'application/json' } });
    }

    const dryRun = url.includes('dryRun=true');
    const report = dryRun
      ? sampleImportReport({ dry_run: true, strategy: 'merge_latest' })
      : sampleImportReport({
          dry_run: false,
          strategy: 'skip',
          users: { imported: 2, updated: 0, skipped: 1, dry_run: 0 },
          watch_states: { imported: 10, updated: 5, skipped: 0, dry_run: 0 },
          metadata_overrides: { imported: 2, updated: 0, skipped: 0, dry_run: 0 },
          collections: { imported: 1, updated: 0, skipped: 0, dry_run: 0 },
          settings: { imported: 4, updated: 3, skipped: 0, dry_run: 0 },
        });
    return new Response(JSON.stringify(report), {
      status: 200,
      headers: { 'Content-Type': 'application/json' },
    });
  }, async () => {
    const bundle = new Blob([new Uint8Array([10, 20, 30])]);

    const dryRunReport = await importLogicalBackup(bundle, {
      dryRun: true,
      strategy: 'merge_latest',
    });
    assert.equal(dryRunReport.dry_run, true);
    assert.equal(dryRunReport.strategy, 'merge_latest');
    assert.equal(dryRunReport.watch_states.dry_run, 15);

    const appliedReport = await importLogicalBackup(bundle, {
      dryRun: false,
      strategy: 'skip',
      passphrase: 'decrypt-passphrase',
    });
    assert.equal(appliedReport.dry_run, false);
    assert.equal(appliedReport.strategy, 'skip');
    assert.equal(appliedReport.users.imported, 2);
    assert.equal(appliedReport.users.skipped, 1);

    await assert.rejects(
      () => importLogicalBackup(bundle, { dryRun: false, strategy: 'overwrite' }),
      (err: unknown) => err instanceof ApiError
        && err.status === 503
        && err.code === 'dataplane_read_only'
        && err.requestId === 'req-ro-2',
    );

    assert.equal(requests[0]?.url, '/admin/v1/logical-backups/import?dryRun=true&strategy=merge_latest');
    assert.equal(requests[0]?.method, 'POST');
    assert.equal(requests[0]?.headers.get('X-CSRF-Token'), 'csrf-import-token');
    assert.equal(requests[0]?.headers.has(LOGICAL_BACKUP_PASSPHRASE_HEADER), false);

    assert.equal(requests[1]?.url, '/admin/v1/logical-backups/import?dryRun=false&strategy=skip');
    assert.equal(requests[1]?.headers.get('X-CSRF-Token'), 'csrf-import-token');
    assert.equal(requests[1]?.headers.get(LOGICAL_BACKUP_PASSPHRASE_HEADER), 'decrypt-passphrase');

    assert.equal(requests[2]?.url, '/admin/v1/logical-backups/import?dryRun=false&strategy=overwrite');
  });
});
