import type { RecoveryReadinessResponse } from '../../api/adminClient';

export type DeploymentScenario = 'single_node_compose' | 'ha_compose' | 'binary_env';
export type RecoveryWorkflowMode = 'backup' | 'restore';
export type BackupScopeMode = 'full' | 'metadata_only';
export type RestoreTargetState = 'empty' | 'overwrite';
export type BlobStorageTopology = 'local_cas' | 's3_cas';

export interface RecoveryScenarioMeta {
  readonly id: DeploymentScenario;
  readonly label: string;
  readonly summary: string;
  readonly composeRef: string;
  readonly secretsNote: string;
  readonly replicaNote: string;
}

export const DEPLOYMENT_SCENARIOS: readonly RecoveryScenarioMeta[] = [
  {
    id: 'single_node_compose',
    label: 'Single-Node Compose',
    summary: '2-container default stack (postgres + goby) with embedded UIs and local volumes.',
    composeRef: 'deploy/oci/compose.single-node.yaml',
    secretsNote:
      'Back up /var/lib/goby/blobs/.goby-secrets.json separately in encrypted off-host storage so signed media tickets remain valid after restore.',
    replicaNote:
      'Stop only the goby container during offline restore while keeping postgres running and healthy.',
  },
  {
    id: 'ha_compose',
    label: 'Multi-Node HA Compose',
    summary: 'Homogeneous goby replicas + remote goby-worker fleet configured via deploy/oci/.env.',
    composeRef: 'deploy/oci/compose.homogeneous-ha.yaml',
    secretsNote:
      'Back up deploy/oci/.env (GOBY_TICKET_KEYS / GOBY_WORKER_SHARED_KEYS) separately in encrypted storage; goby backup prefers GOBY_DATABASE_DIRECT_URL when set.',
    replicaNote:
      'The commands cover only the base Compose file. Apply your actual override files and stop every replica, including goby-2 if using the proxy override, on every host. Keep traffic drained until each search index matches the new dataset generation.',
  },
  {
    id: 'binary_env',
    label: 'Standalone Binary / Custom Host',
    summary: 'Direct goby binary using shell environment variables (zero credentials passed on CLI flags).',
    composeRef: 'goby backup / goby restore',
    secretsNote:
      'Preserve your encrypted ticket/worker key rings (GOBY_TICKET_KEYS / GOBY_WORKER_SHARED_KEYS or GOBY_SECRETS_FILE) outside the logical archive.',
    replicaNote:
      'Export GOBY_DATABASE_DIRECT_URL (or GOBY_DATABASE_URL), GOBY_BLOB_DIR (or GOBY_S3_*), and GOBY_SEARCH_INDEX_DIR in your host shell instead of embedding credentials in CLI arguments.',
  },
] as const;

export interface RecoveryPlanOptions {
  readonly scenario: DeploymentScenario;
  readonly mode: RecoveryWorkflowMode;
  readonly backupScope: BackupScopeMode;
  readonly restoreTarget: RestoreTargetState;
  readonly storageTopology: BlobStorageTopology;
  readonly archiveTag: string;
}

export interface ArchiveTagValidation {
  readonly valid: boolean;
  readonly sanitizedTag: string;
  readonly error: string | null;
}

const ARCHIVE_TAG_RE = /^[a-z0-9][a-z0-9-]{0,31}$/;

/**
 * Validates an optional human-readable archive tag. Rejects any path separators,
 * dots, spaces, credentials, or shell metacharacters. Invalid tags are never
 * interpolated into generated CLI commands.
 */
export function validateArchiveTag(raw: string): ArchiveTagValidation {
  const trimmed = raw.trim();
  if (!trimmed) {
    return { valid: true, sanitizedTag: '', error: null };
  }
  if (!ARCHIVE_TAG_RE.test(trimmed)) {
    return {
      valid: false,
      sanitizedTag: '',
      error:
        'Use 1-32 lowercase letters, digits, or hyphens starting with a letter or digit (no paths, dots, spaces, or shell characters).',
    };
  }
  return { valid: true, sanitizedTag: trimmed, error: null };
}

export function getScenarioMeta(scenario: DeploymentScenario): RecoveryScenarioMeta {
  return DEPLOYMENT_SCENARIOS.find((s) => s.id === scenario) ?? DEPLOYMENT_SCENARIOS[0];
}

export interface GeneratedCommand {
  readonly id: string;
  readonly title: string;
  readonly description: string;
  readonly command: string;
}

export interface ManualChecklistItem {
  readonly id: string;
  readonly label: string;
  readonly detail: string;
}

export interface WizardStep {
  readonly id: string;
  readonly stepNumber: number;
  readonly title: string;
  readonly summary: string;
  readonly cautions: readonly string[];
  readonly commands: readonly GeneratedCommand[];
  readonly manualChecks: readonly ManualChecklistItem[];
}

export type ReadinessFindingSeverity = 'ok' | 'warn' | 'err';

export interface LiveReadinessFinding {
  readonly id: string;
  readonly severity: ReadinessFindingSeverity;
  readonly title: string;
  readonly detail: string;
  readonly actionSection?: 'playback' | 'workers' | 'libraries' | 'diagnostics';
  readonly actionLabel?: string;
}

function composePrefix(scenario: DeploymentScenario): string {
  if (scenario === 'ha_compose') {
    return 'docker compose --env-file deploy/oci/.env -f deploy/oci/compose.homogeneous-ha.yaml';
  }
  return 'docker compose -f deploy/oci/compose.single-node.yaml';
}

function buildBackupArchiveFileName(tag: string): string {
  if (tag) {
    return `goby-backup-${tag}.tar.gz`;
  }
  return 'goby-backup-$(date -u +%Y%m%dT%H%M%SZ).tar.gz';
}

function buildRestoreArchiveFileName(tag: string): string {
  if (tag) {
    return `goby-backup-${tag}.tar.gz`;
  }
  return 'goby-backup-YYYYMMDDTHHMMSSZ.tar.gz';
}

function buildPreRestoreBackupFileName(tag: string): string {
  if (tag) {
    return `goby-pre-restore-${tag}.tar.gz`;
  }
  return 'goby-pre-restore-$(date -u +%Y%m%dT%H%M%SZ).tar.gz';
}

export function buildBackupCommand(
  scenario: DeploymentScenario,
  backupScope: BackupScopeMode,
  sanitizedTag: string,
  preRestore = false,
): string {
  const fileName = preRestore
    ? buildPreRestoreBackupFileName(sanitizedTag)
    : buildBackupArchiveFileName(sanitizedTag);
  const scopeFlag = backupScope === 'metadata_only' ? ' --include-blobs=false' : '';

  if (scenario === 'binary_env') {
    return [
      'mkdir -p ./backups',
      `goby backup --out ./backups/${fileName}${scopeFlag}`,
    ].join('\n');
  }

  return [
    'mkdir -p ./backups',
    '# The container runs as UID 10001. Grant it write access to this backup directory first.',
    `${composePrefix(scenario)} run --rm \\`,
    '  -v "$(pwd)/backups:/backups" \\',
    `  goby backup --out /backups/${fileName}${scopeFlag}`,
  ].join('\n');
}

export function buildInspectArchiveCommand(scenario: DeploymentScenario, sanitizedTag: string): string {
  const fileName = buildRestoreArchiveFileName(sanitizedTag);
  if (scenario === 'binary_env') return `goby verify-backup --in ./backups/${fileName}`;
  return `${composePrefix(scenario)} run --rm --no-deps -v "$(pwd)/backups:/backups:ro" goby verify-backup --in /backups/${fileName}`;
}

export function buildStopServingCommand(scenario: DeploymentScenario): string {
  if (scenario === 'single_node_compose') {
    return `${composePrefix(scenario)} stop goby`;
  }
  if (scenario === 'ha_compose') {
    return `${composePrefix(scenario)} stop goby goby-worker`;
  }
  return [
    '# Stop every goby and goby-worker process across all hosts.',
    '# Keep PostgreSQL 17 reachable and confirm zero active application writers.',
  ].join('\n');
}

export function buildRestoreCommand(
  scenario: DeploymentScenario,
  restoreTarget: RestoreTargetState,
  sanitizedTag: string,
  usePreRestoreName = false,
): string {
  const fileName = usePreRestoreName
    ? sanitizedTag
      ? `goby-pre-restore-${sanitizedTag}.tar.gz`
      : 'goby-pre-restore-YYYYMMDDTHHMMSSZ.tar.gz'
    : buildRestoreArchiveFileName(sanitizedTag);
  const forceFlag = restoreTarget === 'overwrite' ? ' --force' : '';

  if (scenario === 'binary_env') {
    return `goby restore --in ./backups/${fileName}${forceFlag}`;
  }

  return [
    `${composePrefix(scenario)} run --rm \\`,
    '  -v "$(pwd)/backups:/backups:ro" \\',
    `  goby restore --in /backups/${fileName}${forceFlag}`,
  ].join('\n');
}

export function buildRestartAndHealthCommand(scenario: DeploymentScenario): string {
  if (scenario === 'single_node_compose') {
    return [
      `${composePrefix(scenario)} up -d goby`,
      'curl -fsS http://127.0.0.1:8096/healthz',
    ].join('\n');
  }
  if (scenario === 'ha_compose') {
    return [
      `${composePrefix(scenario)} up -d --force-recreate goby goby-worker`,
      '# Verify /healthz on each replica and wait for clean goby-search visibility before routing traffic.',
    ].join('\n');
  }
  return [
    '# Start every goby and goby-worker process with matching binaries and preserved secrets, then verify:',
    'curl -fsS http://127.0.0.1:8096/healthz',
  ].join('\n');
}

export function buildWizardSteps(options: RecoveryPlanOptions): readonly WizardStep[] {
  const tagCheck = validateArchiveTag(options.archiveTag);
  const safeTag = tagCheck.valid ? tagCheck.sanitizedTag : '';
  const scenarioMeta = getScenarioMeta(options.scenario);

  if (options.mode === 'backup') {
    const scopeNotes: string[] = [
      'Media source files under /media remain read-only and are never duplicated in backup archives.',
      scenarioMeta.secretsNote,
    ];
    if (options.backupScope === 'metadata_only') {
      scopeNotes.push(
        'Metadata-only mode (--include-blobs=false) omits CAS blobs from the .tar.gz archive. Restore requires those required blobs (artwork, metadata) to already exist in the target BlobStore.',
      );
    } else {
      scopeNotes.push(
        'Full mode (--include-blobs=true, default) exports a REPEATABLE READ PostgreSQL 17 snapshot plus referenced CAS blobs and SHA-256 checksums (goby.backup.v1). Missing required blobs fail the export cleanly.',
      );
    }
    if (options.storageTopology === 's3_cas') {
      scopeNotes.push(
        'S3/MinIO CAS is resolved from GOBY_S3_ENDPOINT and GOBY_S3_BUCKET in the container or host shell environment — never embed S3 keys in CLI arguments.',
      );
    }

    return [
      {
        id: 'backup-preflight',
        stepNumber: 1,
        title: 'Review Live Telemetry & Secrets Scope',
        summary:
          'Confirm node health and background activity in the read-only Live Server Telemetry panel before capturing a consistent snapshot.',
        cautions: scopeNotes,
        commands: [],
        manualChecks: [
          {
            id: 'backup-check-telemetry',
            label: 'Reviewed live server telemetry and active background jobs',
            detail: 'Local note only — confirms you checked whether active scans should finish first.',
          },
          {
            id: 'backup-check-secrets',
            label: 'Planned separate encrypted backup of ticket and worker signing keys',
            detail:
              'Keep .goby-secrets.json or GOBY_TICKET_KEYS / GOBY_WORKER_SHARED_KEYS outside the logical archive.',
          },
        ],
      },
      {
        id: 'backup-execute',
        stepNumber: 2,
        title: 'Run goby backup from Host Terminal',
        summary: `Execute the offline CLI snapshot command for ${scenarioMeta.label}. Credentials stay in your deployment environment.`,
        cautions: [
          'This web console never executes shell commands or writes host files. Run the command directly on your deployment host.',
          'Wait for the JSON log line with "msg":"backup completed" and exit code 0.',
        ],
        commands: [
          {
            id: 'cmd-backup-run',
            title: 'Create coordinated PostgreSQL 17 + CAS snapshot',
            description:
              options.backupScope === 'metadata_only'
                ? 'Exports persistent PostgreSQL tables only (--include-blobs=false).'
                : 'Exports persistent PostgreSQL tables and referenced CAS blobs (goby.backup.v1).',
            command: buildBackupCommand(options.scenario, options.backupScope, safeTag, false),
          },
        ],
        manualChecks: [
          {
            id: 'backup-check-exit-zero',
            label: 'Observed "backup completed" JSON output with exit code 0',
            detail:
              'Record reported format, mode, degraded flag, missing_rebuildable count, rows, and blobs.',
          },
        ],
      },
      {
        id: 'backup-verify',
        stepNumber: 3,
        title: 'Verify Archive Manifest & Degraded Obligations',
        summary:
          'Verify the archive, manifest and referenced objects without opening the target database.',
        cautions: [
          'If "degraded": true and "missing_rebuildable" > 0, record the named rebuild obligations (rebuild_media_index, rebuild_trickplay, extract_embedded_subtitle, extract_media_attachments).',
          'Do not treat a backup as verified for cutover until you have rehearsed goby restore against a disposable, isolated PostgreSQL 17 target.',
        ],
        commands: [
          {
            id: 'cmd-backup-inspect',
            title: 'Verify backup without restoring',
            description:
              'Non-destructive read-only inspection of the generated archive on the host.',
            command: buildInspectArchiveCommand(options.scenario, safeTag),
          },
        ],
        manualChecks: [
          {
            id: 'backup-check-manifest',
            label: 'Verified archive integrity and reviewed any missing rebuildable objects',
            detail: 'Local note only — confirms manifest integrity before archiving off-host.',
          },
          {
            id: 'backup-check-offhost',
            label: 'Copied archive and encrypted secrets to independent off-host storage',
            detail: 'Never store the sole backup only on the same host volume as PostgreSQL.',
          },
        ],
      },
    ];
  }

  // Offline Restore workflow
  const preRestoreCautions: string[] = [
    'Never force a restore into a serving cluster. Online restore is intentionally disabled in Goby.',
    'Match binary and database schema generation. Editing the pre-GA baseline does not upgrade an existing populated installation, and old logical archives are not guaranteed to import into incompatible schemas.',
    'Preserve the current PostgreSQL data directory and CAS BlobStore separately (or take a matching safety backup) before modifying target storage.',
    'Rehearse data transitions in an isolated disposable target database first.',
  ];

  const restoreExecCautions: string[] = [
    'Phase 1 of goby restore performs read-only verification of manifest.json, canonical paths, all SHA-256 checksums, and blob reference closure before mutating PostgreSQL.',
    options.restoreTarget === 'overwrite'
      ? '--force overwrites an already-initialized database inside one atomic PostgreSQL transaction and rotates dataset_generation.'
      : 'Without --force, goby restore refuses to overwrite if any persistent table already contains rows (ErrDatabaseNotEmpty).',
    'The CLI can reset only its local search cursor. Each replica must detect the restored dataset generation and rebuild its own index.',
  ];
  if (options.backupScope === 'metadata_only') {
    restoreExecCautions.push(
      'Restoring a metadata_only archive verifies that every required referenced blob already exists in the target BlobStore; missing required blobs abort with ErrMissingRequiredBlobs.',
    );
  }
  if (options.storageTopology === 's3_cas') {
    restoreExecCautions.push(
      'With S3/MinIO CAS configured via GOBY_S3_ENDPOINT and GOBY_S3_BUCKET in your environment, goby restore writes blobs to the configured bucket without passing secrets on CLI flags.',
    );
  }

  return [
    {
      id: 'restore-safety',
      stepNumber: 1,
      title: 'Pre-Restore Safety Backup & Schema Compatibility',
      summary:
        'Verify binary/schema alignment and capture an independent pre-restore backup so you can roll back cleanly if verification fails.',
      cautions: preRestoreCautions,
      commands: [
        {
          id: 'cmd-restore-verify',
          title: 'Verify the source archive',
          description: 'This checks the archive, not the destination database or external CAS.',
          command: buildInspectArchiveCommand(options.scenario, safeTag),
        },
        {
          id: 'cmd-restore-safety-backup',
          title: 'Capture pre-restore safety snapshot with matching current binaries',
          description:
            'Preserves the current database and CAS state before running offline restore.',
          command: buildBackupCommand(options.scenario, 'full', safeTag, true),
        },
      ],
      manualChecks: [
        {
          id: 'restore-check-rehearsed',
          label: 'Verified binary/schema compatibility and rehearsed in an isolated target',
          detail: 'Local note only — required before replacing populated storage.',
        },
        {
          id: 'restore-check-preserved',
          label: 'Preserved current PostgreSQL data, CAS blobs, and secrets separately for rollback',
          detail: 'Required to roll back safely if post-restore verification fails.',
        },
      ],
    },
    {
      id: 'restore-stop',
      stepNumber: 2,
      title: 'Drain Workers & Stop All Serving Nodes',
      summary:
        'Quiesce active streams, drain remote compute workers, and stop every goby and goby-worker process while keeping PostgreSQL 17 healthy.',
      cautions: [
        scenarioMeta.replicaNote,
        'Once you stop goby, this Admin web UI will lose connectivity until Step 4 restarts goby. Copy Steps 3 and 4 before stopping the server.',
      ],
      commands: [
        {
          id: 'cmd-restore-stop',
          title: 'Stop serving application and worker nodes',
          description: 'Prevents concurrent writes or worker callbacks during offline restore.',
          command: buildStopServingCommand(options.scenario),
        },
      ],
      manualChecks: [
        {
          id: 'restore-check-stopped',
          label: 'Confirmed all goby and goby-worker replicas are stopped while PostgreSQL is healthy',
          detail: 'Local note only — verify zero serving nodes remain connected.',
        },
      ],
    },
    {
      id: 'restore-execute',
      stepNumber: 3,
      title: 'Run goby restore Offline',
      summary:
        'Restore the database and enqueue missing derived objects in one transaction. CAS writes are separate and can remain after a failed restore.',
      cautions: restoreExecCautions,
      commands: [
        {
          id: 'cmd-restore-run',
          title: 'Execute offline restore from read-only archive mount',
          description:
            options.restoreTarget === 'overwrite'
              ? 'Includes --force to overwrite an initialized target database.'
              : 'Omits --force so restore aborts safely if the target database is non-empty.',
          command: buildRestoreCommand(options.scenario, options.restoreTarget, safeTag, false),
        },
      ],
      manualChecks: [
        {
          id: 'restore-check-completed',
          label: 'Observed "restore completed" JSON output with dataset_generation and exit code 0',
          detail:
            'Check degraded, missing_rebuildable and rebuild_jobs_scheduled. Wait for required rebuilds to finish and check failed jobs before routing traffic.',
        },
      ],
    },
    {
      id: 'restore-verify',
      stepNumber: 4,
      title: 'Restart Nodes & Verify Post-Restore Health',
      summary:
        'Start all replicas with the restored generation, confirm /healthz returns 200 OK, and wait for clean goby-search visibility before routing traffic.',
      cautions: [
        'After restarting goby, click "Refresh Live Telemetry" in the Live Server Telemetry panel to verify real health_status, search.ready, libraries_count, and users_count.',
        'If signing keys (.goby-secrets.json / GOBY_TICKET_KEYS / GOBY_WORKER_SHARED_KEYS) were not restored, discard incompatible playback grants and have clients re-authenticate.',
      ],
      commands: [
        {
          id: 'cmd-restore-restart',
          title: 'Restart serving nodes and probe /healthz',
          description:
            'Brings replicas back online so goby-search reconciles automatically from search_outbox.',
          command: buildRestartAndHealthCommand(options.scenario),
        },
      ],
      manualChecks: [
        {
          id: 'restore-check-health',
          label: 'Confirmed /healthz 200 OK and goby-search ready (not rebuilding or degraded)',
          detail: 'Compare against Live Server Telemetry after refreshing.',
        },
        {
          id: 'restore-check-data',
          label: 'Verified required objects, curation, library grants, history, collections, and Media Health',
          detail: 'Check Media Health (#/diagnostics) for any missing files or rebuildable artifacts.',
        },
      ],
    },
  ];
}

export function buildRollbackCommands(
  scenario: DeploymentScenario,
  sanitizedTag: string,
): readonly GeneratedCommand[] {
  return [
    {
      id: 'cmd-rollback-stop',
      title: '1. Stop all serving nodes before rolling back',
      description: 'Halt writes and reconcile any intervening writes if traffic was briefly routed.',
      command: buildStopServingCommand(scenario),
    },
    {
      id: 'cmd-rollback-restore',
      title: '2. Restore the pre-restore safety snapshot with matching binaries',
      description:
        'Alternatively, reattach your preserved pre-restore PostgreSQL volume and CAS BlobStore snapshot.',
      command: buildRestoreCommand(scenario, 'overwrite', sanitizedTag, true),
    },
    {
      id: 'cmd-rollback-restart',
      title: '3. Start all replicas with the retained matching binaries and verify /healthz',
      description: 'Wait for clean goby-search visibility before re-enabling ingress traffic.',
      command: buildRestartAndHealthCommand(scenario),
    },
  ];
}

/**
 * Evaluates strictly real server telemetry returned by GET /admin/v1/recovery/readiness
 * into actionable preflight findings. Never fabricates offline CLI progress.
 */
export function evaluateLiveReadiness(
  readiness: RecoveryReadinessResponse | null,
  mode: RecoveryWorkflowMode,
): readonly LiveReadinessFinding[] {
  if (!readiness) {
    return [];
  }

  const findings: LiveReadinessFinding[] = [];

  if (readiness.health_status !== 'ok') {
    findings.push({
      id: 'health-unavailable',
      severity: 'err',
      title: `Node ${readiness.node_id} reports health status "${readiness.health_status}"`,
      detail:
        'PostgreSQL or core node readiness failed. Resolve database reachability before capturing a new snapshot or certifying post-restore recovery.',
    });
  } else if (mode === 'restore') {
    findings.push({
      id: 'node-currently-serving',
      severity: 'warn',
      title: `Node ${readiness.node_id} is currently online and serving traffic`,
      detail:
        'Stop every goby and goby-worker process from the host terminal (Step 2) before executing goby restore. Never force a restore into a serving cluster.',
    });
  } else {
    findings.push({
      id: 'health-ok',
      severity: 'ok',
      title: `Node ${readiness.node_id} is healthy`,
      detail: `Ready for read-only REPEATABLE READ snapshot export (${readiness.backup_format}).`,
    });
  }

  if (readiness.active_streams > 0) {
    findings.push({
      id: 'active-streams',
      severity: 'warn',
      title: `${readiness.active_streams} active playback stream${readiness.active_streams === 1 ? '' : 's'} detected`,
      detail:
        mode === 'restore'
          ? 'Active viewers will be disconnected when serving nodes stop. Notify viewers or terminate streams before maintenance.'
          : 'Snapshots remain transactionally consistent while streaming, though playstate written after snapshot start will not be included.',
      actionSection: 'playback',
      actionLabel: 'Open Active Playback',
    });
  }

  if (readiness.active_workers > 0) {
    findings.push({
      id: 'active-workers',
      severity: mode === 'restore' ? 'warn' : 'ok',
      title: `${readiness.active_workers} active remote compute worker${readiness.active_workers === 1 ? '' : 's'}`,
      detail:
        mode === 'restore'
          ? 'Drain and stop all goby-worker nodes before running goby restore so stale transcode callbacks cannot race.'
          : 'Remote workers do not hold persistent database state.',
      actionSection: mode === 'restore' ? 'workers' : undefined,
      actionLabel: mode === 'restore' ? 'Open Compute Workers' : undefined,
    });
  }

  const activeJobs = readiness.jobs_running + readiness.jobs_queued;
  if (activeJobs > 0) {
    findings.push({
      id: 'active-jobs',
      severity: 'warn',
      title: `${readiness.jobs_running} running and ${readiness.jobs_queued} queued background job${activeJobs === 1 ? '' : 's'}`,
      detail:
        mode === 'restore'
          ? 'Allow active ingest/metadata jobs to finish or stop writers before taking the pre-restore safety backup.'
          : 'Wait for active scan or metadata jobs to settle if you want a clean catalog point-in-time snapshot.',
      actionSection: 'libraries',
      actionLabel: 'Inspect Jobs',
    });
  }

  if (readiness.jobs_failed > 0) {
    findings.push({
      id: 'failed-jobs',
      severity: 'warn',
      title: `${readiness.jobs_failed} failed background job${readiness.jobs_failed === 1 ? '' : 's'} recorded`,
      detail: 'Review failed jobs or Media Health diagnostics before certifying backup or recovery completeness.',
      actionSection: 'diagnostics',
      actionLabel: 'Open Media Health',
    });
  }

  if (readiness.search.available) {
    if (readiness.search.degraded) {
      findings.push({
        id: 'search-degraded',
        severity: 'err',
        title: 'Local Tantivy search index is degraded',
        detail:
          'Wait for search index recovery before declaring a post-restore cluster ready to serve traffic.',
      });
    } else if (readiness.search.rebuilding || !readiness.search.ready) {
      findings.push({
        id: 'search-rebuilding',
        severity: 'warn',
        title: readiness.search.rebuilding
          ? 'Local Tantivy search index is rebuilding'
          : 'Local Tantivy search index is not yet ready',
        detail: `Current committed sequence: ${readiness.search.last_seq}. After offline restore, confirm the new dataset generation and a clean search rebuild on every replica.`,
      });
    }
  }

  if (readiness.revocation_stale) {
    findings.push({
      id: 'revocation-stale',
      severity: 'err',
      title: 'Identity revocation cache freshness fuse tripped',
      detail: 'Check PostgreSQL event-bus connectivity before routing traffic after restore.',
    });
  }

  return findings;
}
