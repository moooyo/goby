import { useEffect, useRef, useState } from 'react';
import type { ChangeEvent, FormEvent } from 'react';
import {
  Alert,
  Box,
  Button,
  Checkbox,
  Chip,
  Dialog,
  DialogActions,
  DialogContent,
  DialogTitle,
  Divider,
  FormControlLabel,
  LinearProgress,
  MenuItem,
  Paper,
  Stack,
  Table,
  TableBody,
  TableCell,
  TableContainer,
  TableHead,
  TableRow,
  TextField,
  Typography,
} from './ui';
import {
  CheckCircleRounded,
  DownloadRounded,
  InfoOutlined,
  RestoreRounded,
  ScienceOutlined,
  ShieldOutlined,
  UploadFileRounded,
} from './icons';
import { ApiError, isAbortError } from './api';
import { ErrorNotice, PageHeading } from './components';
import { PasswordField } from './formFields';
import { useTranslation } from './i18n';
import { useUserDraftNavigation } from './userDraftNavigation';
import type { UserNavigationGuardChange } from './userDraftNavigation';
import {
  exportLogicalBackup,
  formatBundleSize,
  importLogicalBackup,
  inspectLogicalBackup,
  LOGICAL_BACKUP_CANONICAL_STREAMS,
  LOGICAL_BACKUP_FORMAT_VERSION,
  validateLogicalExportRequest,
} from './logicalBackupsApi';
import type {
  LogicalBackupCategoryReport,
  LogicalBackupConflictStrategy,
  LogicalBackupImportReport,
  LogicalBackupManifest,
  LogicalBackupStreamSummary,
} from './logicalBackupsApi';
import { DetachedMetadataPanel } from './DetachedMetadataPanel';
import './backup-notifications.css';

interface ExportReceipt {
  filename: string;
  size: number;
  formatVersion: string;
  encrypted: boolean;
  includesSecrets: boolean;
  includesCredentials: boolean;
}

const logicalBackupErrorMessages: Record<string, string> = {
  secrets_require_encryption: 'Exporting sensitive settings or user password hashes requires an age encryption passphrase.',
  decryption_required: 'This backup bundle is encrypted with age. Enter the decryption passphrase to inspect or import it.',
  decryption_failed: 'Could not decrypt this backup bundle. Verify the passphrase and try again.',
  unsupported_format: 'This backup bundle format version is not supported by this server.',
  invalid_bundle: 'The backup bundle is invalid, incomplete, or failed SHA-256 integrity verification.',
  payload_too_large: 'The backup bundle exceeds the server upload limit (64 MiB).',
  unsupported_media_type: 'The server rejected the request media type.',
  invalid_input: 'Check the backup options, passphrase, and bundle file before trying again.',
  request_timeout: 'The backup operation timed out before completing.',
  dataplane_read_only: 'This server node is running as a read-only data plane replica. Run export and import operations on the control plane node.',
  logical_backup_unavailable: 'Logical backup storage is currently unavailable on this server.',
  logical_backup_failed: 'The logical backup operation failed on the server. Check server logs for details.',
  network_error: 'Unable to reach the server. Check your connection and try again.',
  invalid_response: 'The server returned an invalid response. Please try again.',
};

const streamLabels: Record<string, string> = {
  'users.ndjson': 'Users',
  'watch_state.ndjson': 'Watch history',
  'metadata_overrides.ndjson': 'Metadata overrides',
  'collections.ndjson': 'Collections',
  'settings.ndjson': 'Settings',
};

const strategyLabels: Record<LogicalBackupConflictStrategy, string> = {
  merge_latest: 'Merge latest (Recommended)',
  skip: 'Skip existing',
  overwrite: 'Overwrite existing',
};

const strategyDescriptions: Record<LogicalBackupConflictStrategy, string> = {
  merge_latest: 'Keeps existing records and merges watch progress using the latest playback state.',
  skip: 'Preserves all existing records and only imports records that do not already exist.',
  overwrite: 'Replaces matching existing records with values from the backup bundle.',
};

function mapLogicalBackupError(error: unknown): Error {
  if (error instanceof ApiError) {
    const mapped = logicalBackupErrorMessages[error.code];
    return new ApiError(mapped || error.message || 'The request could not be completed. Please try again.', {
      status: error.status,
      code: error.code,
      requestId: error.requestId && /^[A-Za-z0-9_-]{1,128}$/.test(error.requestId) ? error.requestId : undefined,
    });
  }
  if (error instanceof Error) return error;
  return new Error('The request could not be completed. Please try again.');
}

function formatTimestamp(value: string, locale: string): string {
  const parsed = Date.parse(value);
  if (!Number.isFinite(parsed)) return value;
  return new Date(parsed).toLocaleString(locale, {
    year: 'numeric',
    month: 'short',
    day: 'numeric',
    hour: '2-digit',
    minute: '2-digit',
    second: '2-digit',
  });
}

function truncateDigest(sha256: string): string {
  if (sha256.length <= 24) return sha256;
  return `${sha256.slice(0, 12)}…${sha256.slice(-8)}`;
}

function orderedStreams(streams: Record<string, LogicalBackupStreamSummary>): [string, LogicalBackupStreamSummary][] {
  const result: [string, LogicalBackupStreamSummary][] = [];
  const seen = new Set<string>();
  for (const name of LOGICAL_BACKUP_CANONICAL_STREAMS) {
    const entry = streams[name];
    if (entry) {
      result.push([name, entry]);
      seen.add(name);
    }
  }
  const extra = Object.keys(streams).filter((name) => !seen.has(name)).sort();
  for (const name of extra) {
    const entry = streams[name];
    if (entry) result.push([name, entry]);
  }
  return result;
}

function triggerBlobDownload(blob: Blob, filename: string): void {
  const url = URL.createObjectURL(blob);
  const anchor = document.createElement('a');
  anchor.href = url;
  anchor.download = filename;
  anchor.rel = 'noopener';
  document.body.append(anchor);
  anchor.click();
  anchor.remove();
  window.setTimeout(() => URL.revokeObjectURL(url), 1000);
}

function ManifestSummaryCard({
  manifest,
  locale,
}: {
  manifest: LogicalBackupManifest;
  locale: string;
}) {
  const { t } = useTranslation();
  const streams = orderedStreams(manifest.streams);

  return (
    <Box className="logical-backup-subcard" data-testid="logical-backup-manifest">
      <Stack spacing={2}>
        <Stack direction="row" style={{ alignItems: 'center', justifyContent: 'space-between', gap: 8, flexWrap: 'wrap' }}>
          <Stack direction="row" style={{ alignItems: 'center', gap: 8 }}>
            <CheckCircleRounded color="success" fontSize="small" />
            <Typography variant="h4" component="h3">Verified manifest</Typography>
          </Stack>
          <Stack direction="row" style={{ gap: 6, flexWrap: 'wrap' }}>
            <Chip size="small" label={manifest.format_version} translate="no" />
            <Chip
              size="small"
              color={manifest.encrypted ? 'success' : 'default'}
              label={manifest.encrypted ? 'Encrypted (age)' : 'Unencrypted'}
            />
          </Stack>
        </Stack>

        <Box component="dl" className="logical-backup-meta-grid">
          <Box style={{ minWidth: 0 }}>
            <Typography component="dt" variant="caption" color="text.secondary">Source server</Typography>
            <Typography component="dd" variant="body2" className="mono" translate="no" style={{ margin: 0, overflowWrap: 'anywhere' }}>
              {manifest.server_id || t('Not recorded')}
            </Typography>
          </Box>
          <Box style={{ minWidth: 0 }}>
            <Typography component="dt" variant="caption" color="text.secondary">Server version</Typography>
            <Typography component="dd" variant="body2" className="mono" translate="no" style={{ margin: 0, overflowWrap: 'anywhere' }}>
              {manifest.server_version || t('Not recorded')}
            </Typography>
          </Box>
          <Box style={{ minWidth: 0 }}>
            <Typography component="dt" variant="caption" color="text.secondary">Exported at</Typography>
            <Typography component="dd" variant="body2" style={{ margin: 0 }}>
              {formatTimestamp(manifest.exported_at, locale)}
            </Typography>
          </Box>
          <Box style={{ minWidth: 0 }}>
            <Typography component="dt" variant="caption" color="text.secondary">Sensitive data</Typography>
            <Stack component="dd" direction="row" style={{ margin: 0, marginTop: 2, gap: 6, flexWrap: 'wrap' }}>
              <Chip
                size="small"
                color={manifest.includes_secrets ? 'warning' : 'default'}
                label={manifest.includes_secrets ? 'Includes secrets' : 'Secrets excluded'}
              />
              {manifest.includes_credentials && (
                <Chip size="small" color="warning" label="Includes password hashes" />
              )}
            </Stack>
          </Box>
        </Box>

        <Box>
          <Typography variant="caption" color="text.secondary" component="div" style={{ marginBottom: 6 }}>
            Verified streams
          </Typography>
          <TableContainer>
            <Table size="small" className="logical-backup-table" aria-label="Verified streams">
              <TableHead>
                <TableRow>
                  <TableCell>Stream</TableCell>
                  <TableCell align="right">Records</TableCell>
                  <TableCell align="right">Size</TableCell>
                  <TableCell>SHA-256</TableCell>
                </TableRow>
              </TableHead>
              <TableBody>
                {streams.map(([name, summary]) => (
                  <TableRow key={name}>
                    <TableCell>
                      <Typography variant="body2" component="div">
                        {streamLabels[name] ?? name}
                      </Typography>
                      <Typography variant="caption" color="text.secondary" className="mono" translate="no">
                        {name}
                      </Typography>
                    </TableCell>
                    <TableCell align="right">{summary.record_count.toLocaleString(locale)}</TableCell>
                    <TableCell align="right">{formatBundleSize(summary.bytes, locale)}</TableCell>
                    <TableCell>
                      <span className="mono" title={summary.sha256} translate="no">
                        {truncateDigest(summary.sha256)}
                      </span>
                    </TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          </TableContainer>
        </Box>
      </Stack>
    </Box>
  );
}

function ImportReportCard({
  report,
  locale,
}: {
  report: LogicalBackupImportReport;
  locale: string;
}) {
  const categories: { key: string; label: string; counts: LogicalBackupCategoryReport }[] = [
    { key: 'users', label: 'Users', counts: report.users },
    { key: 'watch_states', label: 'Watch history', counts: report.watch_states },
    { key: 'metadata_overrides', label: 'Metadata overrides', counts: report.metadata_overrides },
    { key: 'collections', label: 'Collections', counts: report.collections },
    { key: 'settings', label: 'Settings', counts: report.settings },
  ];

  return (
    <Box className="logical-backup-subcard" data-testid="logical-backup-report">
      <Stack spacing={2}>
        <Stack direction="row" style={{ alignItems: 'center', justifyContent: 'space-between', gap: 8, flexWrap: 'wrap' }}>
          <Typography variant="h4" component="h3">Import report</Typography>
          <Stack direction="row" style={{ gap: 6, flexWrap: 'wrap' }}>
            <Chip
              size="small"
              color={report.dry_run ? 'info' : 'success'}
              label={report.dry_run ? 'Dry-run' : 'Applied'}
            />
            <Chip size="small" label={strategyLabels[report.strategy]} />
          </Stack>
        </Stack>

        <Alert severity={report.dry_run ? 'info' : 'success'}>
          {report.dry_run
            ? 'Dry-run preview complete. No database changes were made.'
            : 'Logical backup import committed transactionally.'}
        </Alert>

        <TableContainer>
          <Table size="small" className="logical-backup-table" aria-label="Import report">
            <TableHead>
              <TableRow>
                <TableCell>Category</TableCell>
                {report.dry_run && <TableCell align="right">Verified (Dry-run)</TableCell>}
                <TableCell align="right">Imported</TableCell>
                <TableCell align="right">Updated</TableCell>
                <TableCell align="right">Skipped</TableCell>
              </TableRow>
            </TableHead>
            <TableBody>
              {categories.map((row) => (
                <TableRow key={row.key}>
                  <TableCell>{row.label}</TableCell>
                  {report.dry_run && (
                    <TableCell align="right">{row.counts.dry_run.toLocaleString(locale)}</TableCell>
                  )}
                  <TableCell align="right">{row.counts.imported.toLocaleString(locale)}</TableCell>
                  <TableCell align="right">{row.counts.updated.toLocaleString(locale)}</TableCell>
                  <TableCell align="right">{row.counts.skipped.toLocaleString(locale)}</TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        </TableContainer>
      </Stack>
    </Box>
  );
}

export function BackupsPage({
  currentUserId,
  onNavigationGuardChange,
}: {
  currentUserId: string;
  onNavigationGuardChange: UserNavigationGuardChange;
}) {
  const { t, locale } = useTranslation();

  // Export section state (passphrase kept strictly in memory, never persisted).
  const [includeSecrets, setIncludeSecrets] = useState(false);
  const [includeCredentials, setIncludeCredentials] = useState(false);
  const [exportPassphrase, setExportPassphrase] = useState('');
  const [exporting, setExporting] = useState(false);
  const [exportError, setExportError] = useState<unknown>();
  const [exportReceipt, setExportReceipt] = useState<ExportReceipt>();

  // Inspect & Import section state (passphrase kept strictly in memory).
  const [bundleFile, setBundleFile] = useState<File | null>(null);
  const [importPassphrase, setImportPassphrase] = useState('');
  const [strategy, setStrategy] = useState<LogicalBackupConflictStrategy>('merge_latest');
  const [importBusy, setImportBusy] = useState<'inspect' | 'dry-run' | 'apply' | null>(null);
  const [importError, setImportError] = useState<unknown>();
  const [manifest, setManifest] = useState<LogicalBackupManifest>();
  const [importReport, setImportReport] = useState<LogicalBackupImportReport>();
  const [confirmApplyOpen, setConfirmApplyOpen] = useState(false);
  const [confirmApplyChecked, setConfirmApplyChecked] = useState(false);

  const fileInputRef = useRef<HTMLInputElement>(null);
  const exportController = useRef<AbortController | undefined>(undefined);
  const importController = useRef<AbortController | undefined>(undefined);

  const anyBusy = exporting || importBusy !== null;
  useUserDraftNavigation(
    false,
    anyBusy,
    onNavigationGuardChange,
    'A logical backup operation is in progress. Leave this page?',
  );

  // Abort active requests on unmount and clear sensitive in-memory state on user change.
  useEffect(() => {
    setExportPassphrase('');
    setImportPassphrase('');
    setExportReceipt(undefined);
    setExportError(undefined);
    setManifest(undefined);
    setImportReport(undefined);
    setImportError(undefined);
    setBundleFile(null);
    setConfirmApplyOpen(false);
    setConfirmApplyChecked(false);
    return () => {
      exportController.current?.abort();
      importController.current?.abort();
    };
  }, [currentUserId]);

  const requiresEncryption = includeSecrets || includeCredentials;
  const exportValidationError = validateLogicalExportRequest({
    includeSecrets,
    includeCredentials,
    passphrase: exportPassphrase,
  });

  const exportPassphraseHelper = exportValidationError === 'secrets_require_encryption'
    ? 'Required when exporting sensitive settings or user password hashes.'
    : exportValidationError === 'passphrase_too_long'
      ? 'Passphrase must be at most 1,024 UTF-8 bytes.'
      : exportValidationError === 'invalid_passphrase'
        ? 'Passphrase contains an invalid Unicode character.'
        : 'Leave blank for an unencrypted .tar.gz bundle, or enter a passphrase to encrypt with age (.tar.gz.age). Passphrases are kept in memory only and never saved.';

  async function handleExportSubmit(event: FormEvent) {
    event.preventDefault();
    if (exporting || exportValidationError) return;
    exportController.current?.abort();
    const controller = new AbortController();
    exportController.current = controller;
    setExporting(true);
    setExportError(undefined);
    setExportReceipt(undefined);
    try {
      const result = await exportLogicalBackup(
        {
          includeSecrets,
          includeCredentials,
          passphrase: exportPassphrase,
        },
        controller.signal,
      );
      if (controller.signal.aborted) return;
      triggerBlobDownload(result.blob, result.filename);
      setExportReceipt({
        filename: result.filename,
        size: result.blob.size,
        formatVersion: result.formatVersion,
        encrypted: exportPassphrase.length > 0,
        includesSecrets: includeSecrets,
        includesCredentials: includeCredentials,
      });
    } catch (cause) {
      if (!controller.signal.aborted && !isAbortError(cause)) {
        setExportError(mapLogicalBackupError(cause));
      }
    } finally {
      if (exportController.current === controller) exportController.current = undefined;
      if (!controller.signal.aborted) setExporting(false);
    }
  }

  function handleFileChange(event: ChangeEvent<HTMLInputElement>) {
    const nextFile = event.target.files?.[0] ?? null;
    setBundleFile(nextFile);
    setManifest(undefined);
    setImportReport(undefined);
    setImportError(undefined);
    setConfirmApplyOpen(false);
    setConfirmApplyChecked(false);
  }

  function clearSelectedBundle() {
    if (importBusy) return;
    setBundleFile(null);
    setImportPassphrase('');
    setManifest(undefined);
    setImportReport(undefined);
    setImportError(undefined);
    setConfirmApplyOpen(false);
    setConfirmApplyChecked(false);
    if (fileInputRef.current) fileInputRef.current.value = '';
  }

  async function runInspect() {
    if (!bundleFile || importBusy) return;
    importController.current?.abort();
    const controller = new AbortController();
    importController.current = controller;
    setImportBusy('inspect');
    setImportError(undefined);
    try {
      const inspected = await inspectLogicalBackup(
        bundleFile,
        importPassphrase || undefined,
        controller.signal,
      );
      if (controller.signal.aborted) return;
      setManifest(inspected);
    } catch (cause) {
      if (!controller.signal.aborted && !isAbortError(cause)) {
        setImportError(mapLogicalBackupError(cause));
      }
    } finally {
      if (importController.current === controller) importController.current = undefined;
      if (!controller.signal.aborted) setImportBusy(null);
    }
  }

  async function runImport(dryRun: boolean) {
    if (!bundleFile || importBusy) return;
    importController.current?.abort();
    const controller = new AbortController();
    importController.current = controller;
    setImportBusy(dryRun ? 'dry-run' : 'apply');
    setImportError(undefined);
    try {
      const report = await importLogicalBackup(
        bundleFile,
        {
          dryRun,
          strategy,
          passphrase: importPassphrase || undefined,
        },
        controller.signal,
      );
      if (controller.signal.aborted) return;
      setManifest(report.manifest);
      setImportReport(report);
      if (!dryRun) {
        setConfirmApplyOpen(false);
        setConfirmApplyChecked(false);
      }
    } catch (cause) {
      if (!controller.signal.aborted && !isAbortError(cause)) {
        setImportError(mapLogicalBackupError(cause));
      }
    } finally {
      if (importController.current === controller) importController.current = undefined;
      if (!controller.signal.aborted) setImportBusy(null);
    }
  }

  return (
    <Box className="backup-page">
      <Stack spacing={2.5}>
        <PageHeading
          title="Portable logical backups"
          description="Export and import schema-independent Goby logical backup bundles (goby.logical.v1) across servers and upgrades."
        />

        <Box className="logical-backup-grid">
          {/* Section 1: Export Portable Backup */}
          <Paper component="section" aria-labelledby="logical-export-heading" variant="outlined" className="logical-backup-card">
            <Stack className="delivery-card-heading" direction="row" style={{ alignItems: 'center', justifyContent: 'space-between', gap: 8 }}>
              <Stack direction="row" style={{ alignItems: 'center', gap: 8 }}>
                <DownloadRounded color="primary" fontSize="small" />
                <Typography component="h2" id="logical-export-heading">Export portable backup</Typography>
              </Stack>
              <Chip size="small" label={LOGICAL_BACKUP_FORMAT_VERSION} translate="no" />
            </Stack>

            <Box component="form" onSubmit={(event: FormEvent) => void handleExportSubmit(event)} className="logical-backup-card-body">
              <Stack spacing={2}>
                <Typography variant="body2" color="text.secondary">
                  Exports users, watch history, manual metadata overrides and locks, collections, and server settings into a portable archive. Media catalog entries are rebuilt from library scans.
                </Typography>

                <Stack spacing={1.25}>
                  <Box>
                    <FormControlLabel
                      control={
                        <Checkbox
                          checked={includeSecrets}
                          onChange={(event) => setIncludeSecrets(event.target.checked)}
                          disabled={exporting}
                        />
                      }
                      label="Include sensitive settings"
                    />
                    <Typography variant="caption" color="text.secondary" component="div" style={{ marginLeft: 28 }}>
                      Includes secret settings such as API tokens and integration keys. Requires age encryption.
                    </Typography>
                  </Box>

                  <Box>
                    <FormControlLabel
                      control={
                        <Checkbox
                          checked={includeCredentials}
                          onChange={(event) => setIncludeCredentials(event.target.checked)}
                          disabled={exporting}
                        />
                      }
                      label="Include user password hashes"
                    />
                    <Typography variant="caption" color="text.secondary" component="div" style={{ marginLeft: 28 }}>
                      Includes password hashes so existing accounts can sign in after import. Requires age encryption.
                    </Typography>
                  </Box>
                </Stack>

                <Box>
                  <PasswordField
                    label={requiresEncryption ? 'age encryption passphrase' : 'age encryption passphrase (optional)'}
                    value={exportPassphrase}
                    onChange={(event) => setExportPassphrase(event.target.value)}
                    disabled={exporting}
                    required={requiresEncryption}
                    error={Boolean(exportValidationError)}
                    helperText={exportPassphraseHelper}
                    fullWidth
                    autoComplete="new-password"
                    slotProps={{
                      htmlInput: {
                        autoComplete: 'new-password',
                        spellCheck: false,
                        autoCapitalize: 'none',
                        maxLength: 1024,
                      },
                    }}
                  />
                  {exportPassphrase.length > 0 && (
                    <Box style={{ marginTop: 6 }}>
                      <Button
                        size="small"
                        color="secondary"
                        disabled={exporting}
                        onClick={() => setExportPassphrase('')}
                      >
                        Clear passphrase
                      </Button>
                    </Box>
                  )}
                </Box>

                {exporting && <LinearProgress aria-label="Exporting portable backup" />}
                {exportError != null && <ErrorNotice error={exportError} />}

                {exportReceipt && (
                  <Alert severity="success" data-testid="logical-export-receipt">
                    <Stack spacing={0.75}>
                      <Typography variant="body2">
                        {t('Portable backup downloaded: {filename} ({size}).', {
                          filename: exportReceipt.filename,
                          size: formatBundleSize(exportReceipt.size, locale),
                        })}
                      </Typography>
                      <Stack direction="row" style={{ gap: 6, flexWrap: 'wrap' }}>
                        <Chip size="small" label={exportReceipt.formatVersion} translate="no" />
                        <Chip
                          size="small"
                          color={exportReceipt.encrypted ? 'success' : 'default'}
                          label={exportReceipt.encrypted ? 'Encrypted (age)' : 'Unencrypted'}
                        />
                        {exportReceipt.includesSecrets && <Chip size="small" color="warning" label="Includes secrets" />}
                        {exportReceipt.includesCredentials && <Chip size="small" color="warning" label="Includes password hashes" />}
                      </Stack>
                    </Stack>
                  </Alert>
                )}

                <Stack direction="row" style={{ justifyContent: 'flex-end' }}>
                  <Button
                    type="submit"
                    variant="contained"
                    startIcon={<DownloadRounded />}
                    disabled={exporting || Boolean(exportValidationError)}
                  >
                    {exporting ? 'Exporting…' : 'Export & download'}
                  </Button>
                </Stack>
              </Stack>
            </Box>
          </Paper>

          {/* Section 2: Inspect & Import Backup Bundle */}
          <Paper component="section" aria-labelledby="logical-import-heading" variant="outlined" className="logical-backup-card">
            <Stack className="delivery-card-heading" direction="row" style={{ alignItems: 'center', justifyContent: 'space-between', gap: 8 }}>
              <Stack direction="row" style={{ alignItems: 'center', gap: 8 }}>
                <UploadFileRounded color="primary" fontSize="small" />
                <Typography component="h2" id="logical-import-heading">Inspect & import backup bundle</Typography>
              </Stack>
            </Stack>

            <Box className="logical-backup-card-body">
              <Stack spacing={2}>
                <Typography variant="body2" color="text.secondary">
                  Upload a goby.logical.v1 bundle (.tar.gz, .tgz, or .age) to verify stream SHA-256 digests, preview changes with a dry run, or commit transactionally.
                </Typography>

                <Box className="logical-backup-file-row">
                  <Button
                    component="label"
                    variant="outlined"
                    startIcon={<UploadFileRounded />}
                    disabled={importBusy !== null}
                  >
                    Choose bundle file
                    <input
                      ref={fileInputRef}
                      type="file"
                      accept=".tar.gz,.tgz,.age"
                      disabled={importBusy !== null}
                      onChange={handleFileChange}
                      style={{
                        position: 'absolute',
                        width: 1,
                        height: 1,
                        padding: 0,
                        margin: -1,
                        overflow: 'hidden',
                        clip: 'rect(0 0 0 0)',
                        whiteSpace: 'nowrap',
                        border: 0,
                      }}
                    />
                  </Button>
                  {bundleFile ? (
                    <>
                      <Typography variant="body2" className="mono" translate="no" style={{ overflowWrap: 'anywhere' }}>
                        {bundleFile.name}
                      </Typography>
                      <Typography variant="caption" color="text.secondary">
                        ({formatBundleSize(bundleFile.size, locale)})
                      </Typography>
                      <Button
                        size="small"
                        color="secondary"
                        disabled={importBusy !== null}
                        onClick={clearSelectedBundle}
                      >
                        Clear selection
                      </Button>
                    </>
                  ) : (
                    <Typography variant="body2" color="text.secondary">No file selected</Typography>
                  )}
                </Box>

                <Box>
                  <PasswordField
                    label="Decryption passphrase (optional)"
                    value={importPassphrase}
                    onChange={(event) => setImportPassphrase(event.target.value)}
                    disabled={importBusy !== null}
                    helperText="Required only for age-encrypted (.age) bundles. Sent in X-Goby-Backup-Passphrase and never stored."
                    fullWidth
                    autoComplete="off"
                    slotProps={{
                      htmlInput: {
                        autoComplete: 'off',
                        spellCheck: false,
                        autoCapitalize: 'none',
                        maxLength: 1024,
                      },
                    }}
                  />
                  {importPassphrase.length > 0 && (
                    <Box style={{ marginTop: 6 }}>
                      <Button
                        size="small"
                        color="secondary"
                        disabled={importBusy !== null}
                        onClick={() => setImportPassphrase('')}
                      >
                        Clear passphrase
                      </Button>
                    </Box>
                  )}
                </Box>

                <Stack direction="row" style={{ gap: 10, flexWrap: 'wrap', alignItems: 'center' }}>
                  <Button
                    variant="outlined"
                    startIcon={<ShieldOutlined />}
                    disabled={!bundleFile || importBusy !== null}
                    onClick={() => void runInspect()}
                  >
                    {importBusy === 'inspect' ? 'Inspecting…' : 'Inspect bundle'}
                  </Button>
                </Stack>

                <Divider />

                <TextField
                  select
                  label="Conflict strategy"
                  value={strategy}
                  onChange={(event) => setStrategy(event.target.value as LogicalBackupConflictStrategy)}
                  disabled={importBusy !== null}
                  helperText={strategyDescriptions[strategy]}
                  fullWidth
                >
                  <MenuItem value="merge_latest">Merge latest (Recommended)</MenuItem>
                  <MenuItem value="skip">Skip existing</MenuItem>
                  <MenuItem value="overwrite">Overwrite existing</MenuItem>
                </TextField>

                <Stack direction="row" style={{ gap: 10, flexWrap: 'wrap' }}>
                  <Button
                    variant="outlined"
                    startIcon={<ScienceOutlined />}
                    disabled={!bundleFile || importBusy !== null}
                    onClick={() => void runImport(true)}
                  >
                    {importBusy === 'dry-run' ? 'Previewing…' : 'Dry-run preview'}
                  </Button>
                  <Button
                    variant="contained"
                    color="warning"
                    startIcon={<RestoreRounded />}
                    disabled={!bundleFile || importBusy !== null}
                    onClick={() => {
                      setConfirmApplyChecked(false);
                      setConfirmApplyOpen(true);
                    }}
                  >
                    {importBusy === 'apply' ? 'Applying…' : 'Apply import'}
                  </Button>
                </Stack>

                {importBusy !== null && (
                  <LinearProgress
                    aria-label={
                      importBusy === 'inspect'
                        ? 'Inspecting logical backup bundle'
                        : importBusy === 'dry-run'
                          ? 'Running logical backup dry-run preview'
                          : 'Applying logical backup import'
                    }
                  />
                )}
                {importError != null && <ErrorNotice error={importError} />}

                {manifest && <ManifestSummaryCard manifest={manifest} locale={locale} />}
                {importReport && <ImportReportCard report={importReport} locale={locale} />}
              </Stack>
            </Box>
          </Paper>
        </Box>

        {/* Section 3: Infrastructure Disaster Recovery Note */}
        <Paper component="section" aria-labelledby="logical-dr-heading" variant="outlined" className="logical-backup-note-card goby-pad-sm">
          <Stack spacing={1.25}>
            <Stack direction="row" style={{ alignItems: 'center', gap: 8 }}>
              <InfoOutlined color="primary" style={{ fontSize: 20 }} />
              <Typography id="logical-dr-heading" variant="h3" component="h2">
                Infrastructure disaster recovery
              </Typography>
            </Stack>
            <Typography variant="body2" color="text.secondary">
              Portable logical backups capture application state (users, watch history, manual metadata overrides, collections, and settings) independently of PostgreSQL versions and schema layouts.
            </Typography>
            <Typography variant="body2" color="text.secondary">
              For full byte-identical cluster snapshots, high-availability failover, and point-in-time recovery (PITR), manage physical backups directly at the PostgreSQL 17 layer using pg_basebackup and WAL archiving.
            </Typography>
          </Stack>
        </Paper>

        <DetachedMetadataPanel />
      </Stack>

      <Dialog
        open={confirmApplyOpen}
        onClose={() => {
          if (importBusy !== 'apply') setConfirmApplyOpen(false);
        }}
        fullWidth
        maxWidth="sm"
        aria-labelledby="confirm-logical-import-title"
      >
        <DialogTitle id="confirm-logical-import-title" style={{ paddingTop: 24 }}>
          Confirm logical backup import
        </DialogTitle>
        <DialogContent>
          <Stack spacing={2} style={{ paddingTop: 8 }}>
            <Typography variant="body2">
              This will verify the bundle and apply its records to this server database in a single transaction using the selected conflict strategy.
            </Typography>

            {bundleFile && (
              <Box className="logical-backup-subcard">
                <Stack spacing={0.75}>
                  <Typography variant="caption" color="text.secondary">Backup file</Typography>
                  <Typography variant="body2" className="mono" translate="no" style={{ overflowWrap: 'anywhere' }}>
                    {bundleFile.name} ({formatBundleSize(bundleFile.size, locale)})
                  </Typography>
                  <Typography variant="caption" color="text.secondary" style={{ marginTop: 4 }}>Conflict strategy</Typography>
                  <Typography variant="body2">{strategyLabels[strategy]}</Typography>
                </Stack>
              </Box>
            )}

            {!importReport?.dry_run && (
              <Alert severity="info">
                We recommend running a dry-run preview first to verify stream counts before applying changes.
              </Alert>
            )}

            <FormControlLabel
              style={{ alignItems: 'flex-start' }}
              control={
                <Checkbox
                  checked={confirmApplyChecked}
                  onChange={(event) => setConfirmApplyChecked(event.target.checked)}
                  disabled={importBusy === 'apply'}
                />
              }
              label="I understand this will apply verified records to the server database in a single transaction."
            />

            {importBusy === 'apply' && <LinearProgress aria-label="Applying logical backup import" />}
            {importError != null && <ErrorNotice error={importError} />}
          </Stack>
        </DialogContent>
        <DialogActions style={{ paddingLeft: 24, paddingRight: 24, paddingBottom: 24 }}>
          <Button
            color="secondary"
            disabled={importBusy === 'apply'}
            onClick={() => setConfirmApplyOpen(false)}
          >
            Cancel
          </Button>
          <Button
            variant="contained"
            color="warning"
            startIcon={<RestoreRounded />}
            disabled={!confirmApplyChecked || importBusy === 'apply'}
            onClick={() => void runImport(false)}
          >
            {importBusy === 'apply' ? 'Applying…' : 'Apply import'}
          </Button>
        </DialogActions>
      </Dialog>
    </Box>
  );
}
