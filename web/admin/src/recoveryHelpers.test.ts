import assert from 'node:assert/strict';
import test from 'node:test';
import type { RecoveryReadinessResponse } from './api/adminClient.ts';
import {
  buildBackupCommand,
  buildRestoreCommand,
  buildRollbackCommands,
  buildWizardSteps,
  DEPLOYMENT_SCENARIOS,
  evaluateLiveReadiness,
  validateArchiveTag,
} from './pages/recovery/recoveryHelpers.ts';

function makeReadiness(
  overrides: Partial<RecoveryReadinessResponse> = {},
): RecoveryReadinessResponse {
  return {
    node_id: 'goby-node-1',
    checked_at: '2026-12-15T12:00:00Z',
    health_status: 'ok',
    online_restore_supported: false,
    backup_format: 'goby.backup.v1',
    blob_store_configured: true,
    active_streams: 0,
    active_workers: 0,
    jobs_queued: 0,
    jobs_running: 0,
    jobs_failed: 0,
    libraries_count: 2,
    users_count: 4,
    revocation_stale: false,
    search: {
      available: true,
      ready: true,
      rebuilding: false,
      degraded: false,
      last_seq: 512,
      visibility_lag_seconds: 0.1,
    },
    key_ring: {
      configured: true,
      ticket_active_epoch: 2,
      ticket_key_count: 2,
      worker_active_epoch: 1,
      worker_key_count: 1,
    },
    ...overrides,
  };
}

test('validateArchiveTag accepts safe lowercase tags and rejects paths or shell characters', () => {
  assert.deepEqual(validateArchiveTag(''), { valid: true, sanitizedTag: '', error: null });
  assert.deepEqual(validateArchiveTag('  pre-v6-2026  '), {
    valid: true,
    sanitizedTag: 'pre-v6-2026',
    error: null,
  });

  const rejected = [
    '../escape',
    '/etc/passwd',
    'dir/file',
    'name.tar.gz',
    'UPPERCASE',
    '-leading-dash',
    'has space',
    'a;rm -rf /',
    '$(whoami)',
    '`id`',
    'a|cat',
    'a&b',
    'a"b',
    "a'b",
    'a'.repeat(33),
  ];
  for (const raw of rejected) {
    const res = validateArchiveTag(raw);
    assert.equal(res.valid, false, `expected ${JSON.stringify(raw)} to be rejected`);
    assert.equal(res.sanitizedTag, '');
    assert.ok(res.error && res.error.length > 0);
  }
});

test('generated CLI commands match deployment scenarios and never embed credentials or unsafe tags', () => {
  for (const scenario of DEPLOYMENT_SCENARIOS) {
    const backupSteps = buildWizardSteps({
      scenario: scenario.id,
      mode: 'backup',
      backupScope: 'full',
      restoreTarget: 'empty',
      storageTopology: 'local_cas',
      archiveTag: '$(evil); /etc/shadow',
    });
    assert.equal(backupSteps.length, 3);
    const allBackupCmds = backupSteps.flatMap((s) => s.commands.map((c) => c.command)).join('\n');
    assert.equal(allBackupCmds.includes('evil'), false);
    assert.equal(allBackupCmds.includes('/etc/shadow'), false);
    assert.equal(allBackupCmds.includes('--database-url'), false);
    assert.equal(allBackupCmds.includes('postgres://'), false);
    assert.ok(allBackupCmds.includes('goby backup --out'));
    assert.ok(allBackupCmds.includes('goby verify-backup --in'));
    assert.equal(allBackupCmds.includes('--include-blobs=false'), false);

    const restoreSteps = buildWizardSteps({
      scenario: scenario.id,
      mode: 'restore',
      backupScope: 'metadata_only',
      restoreTarget: 'overwrite',
      storageTopology: 's3_cas',
      archiveTag: 'pre-cutover',
    });
    assert.equal(restoreSteps.length, 4);
    const allRestoreCmds = restoreSteps.flatMap((s) => s.commands.map((c) => c.command)).join('\n');
    assert.equal(allRestoreCmds.includes('--database-url'), false);
    assert.equal(allRestoreCmds.includes('postgres://'), false);
    assert.ok(allRestoreCmds.includes('goby restore --in'));
    assert.ok(allRestoreCmds.includes('--force'));
    assert.ok(allRestoreCmds.includes('goby-backup-pre-cutover.tar.gz'));

    const rollbackCmds = buildRollbackCommands(scenario.id, 'pre-cutover');
    assert.equal(rollbackCmds.length, 3);
    assert.ok(rollbackCmds[1]?.command.includes('goby-pre-restore-pre-cutover.tar.gz'));
    assert.ok(rollbackCmds[1]?.command.includes('--force'));
  }

  // Scenario-specific flags & files
  assert.ok(
    buildBackupCommand('single_node_compose', 'metadata_only', 'nightly').includes(
      'compose.single-node.yaml run --rm',
    ),
  );
  assert.ok(
    buildBackupCommand('single_node_compose', 'metadata_only', 'nightly').includes(
      '--include-blobs=false',
    ),
  );
  assert.ok(
    buildBackupCommand('ha_compose', 'full', 'nightly').includes(
      '--env-file deploy/oci/.env -f deploy/oci/compose.homogeneous-ha.yaml',
    ),
  );
  assert.equal(
    buildRestoreCommand('binary_env', 'empty', 'nightly'),
    'goby restore --in ./backups/goby-backup-nightly.tar.gz',
  );
  assert.equal(
    buildRestoreCommand('binary_env', 'overwrite', 'nightly'),
    'goby restore --in ./backups/goby-backup-nightly.tar.gz --force',
  );
});

test('evaluateLiveReadiness surfaces real server blockers and warnings by mode', () => {
  assert.deepEqual(evaluateLiveReadiness(null, 'backup'), []);

  const quietHealthy = makeReadiness();
  const backupFindings = evaluateLiveReadiness(quietHealthy, 'backup');
  assert.equal(backupFindings.length, 1);
  assert.equal(backupFindings[0]?.severity, 'ok');

  const restoreFindingsOnServingNode = evaluateLiveReadiness(quietHealthy, 'restore');
  assert.equal(restoreFindingsOnServingNode[0]?.id, 'node-currently-serving');
  assert.equal(restoreFindingsOnServingNode[0]?.severity, 'warn');

  const busyDegraded = makeReadiness({
    health_status: 'unavailable',
    active_streams: 3,
    active_workers: 2,
    jobs_queued: 4,
    jobs_running: 1,
    jobs_failed: 2,
    revocation_stale: true,
    search: {
      available: true,
      ready: false,
      rebuilding: true,
      degraded: true,
      last_seq: 99,
      visibility_lag_seconds: 12.5,
    },
  });

  const findings = evaluateLiveReadiness(busyDegraded, 'restore');
  const byId = new Map(findings.map((f) => [f.id, f]));
  assert.equal(byId.get('health-unavailable')?.severity, 'err');
  assert.equal(byId.get('active-streams')?.actionSection, 'playback');
  assert.equal(byId.get('active-workers')?.actionSection, 'workers');
  assert.equal(byId.get('active-jobs')?.actionSection, 'libraries');
  assert.equal(byId.get('failed-jobs')?.actionSection, 'diagnostics');
  assert.equal(byId.get('search-degraded')?.severity, 'err');
  assert.equal(byId.get('revocation-stale')?.severity, 'err');
});
