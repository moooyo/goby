import { useEffect, useRef, useState } from 'react';
import type { FormEvent } from 'react';
import {
  Alert,
  Box,
  Button,
  Chip,
  CircularProgress,
  Dialog,
  DialogActions,
  DialogContent,
  DialogTitle,
  Divider,
  IconButton,
  MenuItem,
  Paper,
  Skeleton,
  Stack,
  Table,
  TableBody,
  TableCell,
  TableContainer,
  TableHead,
  TableRow,
  TextField,
  Tooltip,
  Typography,
} from './ui';
import {
  DownloadRounded,
  RefreshRounded,
  RestoreRounded,
  StorageOutlined,
  SyncRounded,
  UploadFileRounded,
} from './icons';
import { ApiError, isAbortError } from './api';
import { detachedMetadataApi } from './detachedMetadataApi';
import type {
  DetachedMetadataRestoreConflictPolicy,
  DetachedMetadataRestoreReport,
  DetachedMetadataStatus,
  DetachedMetadataSyncBucketSummary,
  DetachedMetadataSyncDirection,
  DetachedMetadataSyncReport,
} from './detachedMetadataApi';
import { ErrorNotice } from './components';
import { adminLocale, useTranslation } from './i18n';

const bucketOrder = [
  { key: 'Artwork', slug: 'artwork', label: 'Artwork mirrors' },
  { key: 'BackgroundClips', slug: 'background-clips', label: 'Background clips' },
  { key: 'AudioWaveforms', slug: 'audio-waveforms', label: 'Audio waveforms' },
  { key: 'SubtitleTimelines', slug: 'subtitle-timelines', label: 'Subtitle timelines' },
  { key: 'Subtitles', slug: 'subtitles', label: 'Managed subtitles' },
] as const;

const issueReasonLabels: Record<string, string> = {
  checksum_mismatch: 'File checksum did not match catalog record',
  destination_conflict: 'Destination already exists with different content (preserved)',
  target_not_writable: 'Target directory is read-only or not writable',
  storage_conflict: 'Storage conflict or non-directory blocker at target',
  source_changed: 'Source file changed during copy',
  source_missing: 'Source file was not found',
  source_unavailable: 'Media directory is currently unavailable',
  invalid_metadata: 'Catalog metadata is incomplete',
  invalid_subtitle: 'Subtitle content could not be validated',
  io_failed: 'File read or write failed',
};

const detachedMetadataMessages: Record<string, string> = {
  detached_metadata_disabled: 'Detached metadata storage is not enabled on this server.',
  invalid_archive: 'This detached metadata archive could not be verified. Ensure it is a complete, untampered Goby metadata archive (.tar.gz).',
  operation_busy: 'Another detached metadata synchronization or restore is currently in progress. Wait for it to finish before trying again.',
  payload_too_large: 'The uploaded metadata archive exceeds the server upload size limit.',
};

function formatBytes(value: number): string {
  const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB'];
  let amount = Math.max(0, value);
  let unit = 0;
  while (unit < units.length - 1 && amount >= 1024) {
    amount /= 1024;
    unit += 1;
  }
  const locale = adminLocale();
  if (unit === 0) return `${Math.round(amount).toLocaleString(locale)} B`;
  const formatted = amount >= 100 ? Math.round(amount).toLocaleString(locale) : amount.toLocaleString(locale, { maximumFractionDigits: 1 });
  return `${formatted} ${units[unit]}`;
}

function formatCount(value: number): string {
  return value.toLocaleString(adminLocale());
}

function safeDetachedError(error: unknown): unknown {
  if (error instanceof ApiError && detachedMetadataMessages[error.code]) {
    return new ApiError(detachedMetadataMessages[error.code], {
      status: error.status,
      code: error.code,
      requestId: error.requestId,
    });
  }
  return error;
}

function SyncReportTable({ report }: { report: DetachedMetadataSyncReport }) {
  const { t } = useTranslation();
  const rows = bucketOrder
    .filter((b) => report.Direction === 'import' || b.key !== 'Artwork')
    .map((b) => ({
      ...b,
      summary: report[b.key] as DetachedMetadataSyncBucketSummary,
    }));

  return (
    <Stack spacing={1.5}>
      <TableContainer>
        <Table size="small" aria-label={t('Synchronization summary')}>
          <TableHead>
            <TableRow>
              <TableCell>{t('Bucket')}</TableCell>
              <TableCell align="right">{t('Scanned')}</TableCell>
              <TableCell align="right">{t(report.DryRun ? 'To copy' : 'Copied')}</TableCell>
              <TableCell align="right">{t('Skipped')}</TableCell>
              <TableCell align="right">{t('Missing')}</TableCell>
              <TableCell align="right">{t('Failed')}</TableCell>
              <TableCell align="right">{t('Size')}</TableCell>
            </TableRow>
          </TableHead>
          <TableBody>
            {rows.map(({ key, label, summary }) => (
              <TableRow key={key}>
                <TableCell>{t(label)}</TableCell>
                <TableCell align="right" className="mono">{formatCount(summary.Scanned)}</TableCell>
                <TableCell align="right" className="mono">{formatCount(report.DryRun ? summary.ToCopy : summary.Copied)}</TableCell>
                <TableCell align="right" className="mono">{formatCount(summary.Skipped)}</TableCell>
                <TableCell align="right" className="mono">{formatCount(summary.Missing)}</TableCell>
                <TableCell align="right" className="mono">{formatCount(summary.Failed)}</TableCell>
                <TableCell align="right" className="mono">{formatBytes(summary.Bytes)}</TableCell>
              </TableRow>
            ))}
          </TableBody>
        </Table>
      </TableContainer>
      {report.Issues.length > 0 && (
        <Alert severity="warning">
          <Typography variant="body2" style={{ fontWeight: 600 }}>
            {t('{count} items could not be copied and were left untouched.', { count: report.Issues.length })}
          </Typography>
          <Box component="ul" style={{ margin: 0, marginTop: 6, paddingLeft: 20 }}>
            {report.Issues.slice(0, 10).map((issue, idx) => (
              <li key={`${issue.Bucket}-${issue.ItemId ?? idx}-${idx}`}>
                <Typography variant="caption">
                  <span className="mono">{issue.Bucket}</span>
                  {issue.ItemId ? <> · <span className="mono">{issue.ItemId}</span></> : null}:{' '}
                  {t(issueReasonLabels[issue.Reason] ?? issue.Reason)}
                </Typography>
              </li>
            ))}
          </Box>
          {(report.IssuesTruncated || report.Issues.length > 10) && (
            <Typography variant="caption" color="text.secondary" style={{ display: 'block', marginTop: 6 }}>
              {t('Additional issues were omitted from the preview list.')}
            </Typography>
          )}
        </Alert>
      )}
    </Stack>
  );
}

function DetachedMetadataSyncDialog({
  direction,
  onClose,
  onCompleted,
}: {
  direction: DetachedMetadataSyncDirection;
  onClose: () => void;
  onCompleted: () => void;
}) {
  const { t } = useTranslation();
  const [preview, setPreview] = useState<DetachedMetadataSyncReport>();
  const [applied, setApplied] = useState<DetachedMetadataSyncReport>();
  const [loading, setLoading] = useState(true);
  const [applying, setApplying] = useState(false);
  const [error, setError] = useState<unknown>();
  const controller = useRef<AbortController | undefined>(undefined);

  const loadPreview = () => {
    controller.current?.abort();
    const pending = new AbortController();
    controller.current = pending;
    setLoading(true);
    setError(undefined);
    setApplied(undefined);
    void detachedMetadataApi.previewSync(direction, { signal: pending.signal })
      .then((report) => {
        if (!pending.signal.aborted) setPreview(report);
      })
      .catch((cause) => {
        if (!pending.signal.aborted && !isAbortError(cause)) setError(safeDetachedError(cause));
      })
      .finally(() => {
        if (controller.current === pending) controller.current = undefined;
        if (!pending.signal.aborted) setLoading(false);
      });
  };

  useEffect(() => {
    loadPreview();
    return () => controller.current?.abort();
  }, [direction]);

  async function apply() {
    if (applying || loading) return;
    controller.current?.abort();
    const pending = new AbortController();
    controller.current = pending;
    setApplying(true);
    setError(undefined);
    try {
      const report = await detachedMetadataApi.applySync(direction, { signal: pending.signal });
      if (pending.signal.aborted) return;
      setApplied(report);
      onCompleted();
    } catch (cause) {
      if (!pending.signal.aborted && !isAbortError(cause)) setError(safeDetachedError(cause));
    } finally {
      if (controller.current === pending) controller.current = undefined;
      if (!pending.signal.aborted) setApplying(false);
    }
  }

  const isImport = direction === 'import';
  const totalToCopy = preview
    ? preview.Artwork.ToCopy + preview.BackgroundClips.ToCopy + preview.AudioWaveforms.ToCopy
      + preview.SubtitleTimelines.ToCopy + preview.Subtitles.ToCopy
    : 0;
  const totalCopied = applied
    ? applied.Artwork.Copied + applied.BackgroundClips.Copied + applied.AudioWaveforms.Copied
      + applied.SubtitleTimelines.Copied + applied.Subtitles.Copied
    : 0;

  return (
    <Dialog open onClose={() => { if (!applying) onClose(); }} fullWidth maxWidth="md" aria-labelledby="detached-sync-dialog-title">
      <DialogTitle id="detached-sync-dialog-title" style={{ paddingTop: 24 }}>
        {t(isImport ? 'Import from media directories' : 'Export to media directories')}
      </DialogTitle>
      <DialogContent>
        <Stack spacing={2} style={{ paddingTop: 8 }}>
          <Typography variant="body2" color="text.secondary">
            {t(isImport
              ? 'Losslessly copy existing local artwork, derived media sidecars, and provider-downloaded subtitles from mounted media directories into the detached metadata directory. Matching files are skipped and media-directory originals are never deleted.'
              : 'Losslessly copy detached background clips, audio waveforms, subtitle timelines, and managed subtitles back beside media files. Existing matching files are skipped and read-only or conflicting destinations are reported without overwriting.'
            )}
          </Typography>
          {loading && (
            <Box role="status" aria-label={t('Analyzing files to synchronize')}>
              <Skeleton height={160} />
            </Box>
          )}
          {error != null && <ErrorNotice error={error} retry={applying ? undefined : loadPreview} />}
          {!loading && applied && (
            <>
              <Alert severity="success">
                {t(isImport
                  ? 'Import completed: copied {count} items into the detached metadata directory.'
                  : 'Export completed: copied {count} items to media directories.', { count: totalCopied })}
              </Alert>
              <SyncReportTable report={applied} />
            </>
          )}
          {!loading && !applied && preview && (
            <>
              <Alert severity="info">
                {totalToCopy > 0
                  ? t('Preview complete: {count} items are ready to copy.', { count: totalToCopy })
                  : t('Preview complete: all verified items are already up to date.')}
              </Alert>
              <SyncReportTable report={preview} />
            </>
          )}
          {applying && (
            <Alert severity="info" role="status">
              {t('Copying verified files. Keep this dialog open until synchronization finishes.')}
            </Alert>
          )}
        </Stack>
      </DialogContent>
      <DialogActions style={{ paddingLeft: 24, paddingRight: 24, paddingBottom: 24 }}>
        <Button onClick={onClose} disabled={applying} color="secondary">Close</Button>
        {!applied && (
          <Button onClick={loadPreview} disabled={loading || applying} startIcon={<RefreshRounded />}>
            Refresh preview
          </Button>
        )}
        {!applied && preview && (
          <Button
            variant="contained"
            onClick={() => void apply()}
            disabled={loading || applying}
            startIcon={applying ? <CircularProgress size={16} color="inherit" /> : <SyncRounded />}
          >
            {t(isImport ? 'Confirm & import' : 'Confirm & export')}
          </Button>
        )}
      </DialogActions>
    </Dialog>
  );
}

function DetachedMetadataRestoreDialog({
  onClose,
  onCompleted,
}: {
  onClose: () => void;
  onCompleted: () => void;
}) {
  const { t } = useTranslation();
  const [file, setFile] = useState<File>();
  const [policy, setPolicy] = useState<DetachedMetadataRestoreConflictPolicy>('skip');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>();
  const [report, setReport] = useState<DetachedMetadataRestoreReport>();
  const controller = useRef<AbortController | undefined>(undefined);
  const fileInput = useRef<HTMLInputElement>(null);

  useEffect(() => () => {
    controller.current?.abort();
    if (fileInput.current) fileInput.current.value = '';
  }, []);

  async function submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (!file || busy) return;
    const pending = new AbortController();
    controller.current = pending;
    setBusy(true);
    setError(undefined);
    try {
      const result = await detachedMetadataApi.importArchive(file, policy, { signal: pending.signal });
      if (pending.signal.aborted) return;
      setReport(result);
      setFile(undefined);
      onCompleted();
    } catch (cause) {
      if (!pending.signal.aborted && !isAbortError(cause)) setError(safeDetachedError(cause));
    } finally {
      if (controller.current === pending) controller.current = undefined;
      if (!pending.signal.aborted) setBusy(false);
    }
  }

  const fileIssue = file && file.size === 0 ? t('Choose a complete, nonempty detached metadata archive (.tar.gz).') : undefined;

  return (
    <Dialog open onClose={() => { if (!busy) onClose(); }} fullWidth maxWidth="sm" aria-labelledby="detached-restore-dialog-title">
      <Box component="form" onSubmit={(event) => void submit(event)} aria-busy={busy}>
        <DialogTitle id="detached-restore-dialog-title" style={{ paddingTop: 24 }}>
          {t('Restore metadata archive')}
        </DialogTitle>
        <DialogContent>
          <Stack spacing={2} style={{ paddingTop: 8 }}>
            <Typography variant="body2" color="text.secondary">
              {t('Upload a Goby detached metadata archive (.tar.gz). Every file path and SHA-256 digest is verified in a staging area before any file is placed into the detached metadata directory. No mounted media roots are accessed.')}
            </Typography>
            {error != null && <ErrorNotice error={error} />}
            {report ? (
              <Stack spacing={1.5}>
                <Alert severity="success">
                  {t('Metadata archive verified and restored.')}
                </Alert>
                <Box component="dl" style={{ margin: 0, display: 'grid', gridTemplateColumns: 'minmax(0, 1fr) auto', rowGap: 6, columnGap: 16 }}>
                  {[
                    [t('Archive files'), formatCount(report.TotalFiles)],
                    [t('Restored files'), formatCount(report.RestoredFiles)],
                    [t('Skipped matching files'), formatCount(report.SkippedFiles)],
                    [t('Overwritten files'), formatCount(report.OverwrittenFiles)],
                    [t('Preserved conflicts'), formatCount(report.ConflictFiles)],
                    [t('Restored volume'), formatBytes(report.RestoredBytes)],
                    [t('Reconciled detached subtitles'), formatCount(report.ReconciledSubtitles)],
                  ].map(([label, value]) => (
                    <Box key={label} style={{ display: 'contents' }}>
                      <Typography component="dt" variant="body2" color="text.secondary">{label}</Typography>
                      <Typography component="dd" variant="body2" className="mono" style={{ margin: 0 }}>{value}</Typography>
                    </Box>
                  ))}
                </Box>
              </Stack>
            ) : (
              <>
                <TextField
                  label="Metadata archive (.tar.gz)"
                  type="file"
                  inputRef={fileInput}
                  fullWidth
                  required
                  disabled={busy}
                  onChange={(event) => setFile((event.target as HTMLInputElement).files?.[0])}
                  error={Boolean(fileIssue)}
                  helperText={fileIssue || t('Select a .tar.gz archive exported from Goby detached metadata storage.')}
                  slotProps={{ inputLabel: { shrink: true }, htmlInput: { accept: '.tar.gz,.tgz,application/gzip,application/octet-stream' } }}
                />
                {file && (
                  <Typography variant="body2" style={{ overflowWrap: 'anywhere' }}>
                    {file.name} · {formatBytes(file.size)}
                  </Typography>
                )}
                <TextField
                  select
                  fullWidth
                  label="Conflict policy"
                  value={policy}
                  disabled={busy}
                  onChange={(event) => setPolicy(event.target.value as DetachedMetadataRestoreConflictPolicy)}
                  helperText={t(policy === 'skip'
                    ? 'Keep existing local files whose content differs from the archive.'
                    : 'Atomically replace existing local files whose content differs from the archive.'
                  )}
                >
                  <MenuItem value="skip">Skip conflicting files (Recommended)</MenuItem>
                  <MenuItem value="overwrite">Overwrite conflicting files</MenuItem>
                </TextField>
                {busy && (
                  <Alert severity="info" role="status">
                    {t('Uploading and verifying archive checksums. Keep this dialog open until restore completes.')}
                  </Alert>
                )}
              </>
            )}
          </Stack>
        </DialogContent>
        <DialogActions style={{ paddingLeft: 24, paddingRight: 24, paddingBottom: 24 }}>
          <Button onClick={onClose} disabled={busy} color="secondary">Close</Button>
          {!report && (
            <Button
              type="submit"
              variant="contained"
              disabled={busy || !file || Boolean(fileIssue)}
              startIcon={busy ? <CircularProgress size={16} color="inherit" /> : <RestoreRounded />}
            >
              {t('Verify & restore')}
            </Button>
          )}
        </DialogActions>
      </Box>
    </Dialog>
  );
}

export function DetachedMetadataPanel() {
  const { t } = useTranslation();
  const [status, setStatus] = useState<DetachedMetadataStatus>();
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<unknown>();
  const [actionError, setActionError] = useState<unknown>();
  const [notice, setNotice] = useState('');
  const [exporting, setExporting] = useState(false);
  const [refresh, setRefresh] = useState(0);
  const [syncDirection, setSyncDirection] = useState<DetachedMetadataSyncDirection>();
  const [restoreOpen, setRestoreOpen] = useState(false);
  const actionController = useRef<AbortController | undefined>(undefined);

  useEffect(() => () => actionController.current?.abort(), []);

  useEffect(() => {
    const controller = new AbortController();
    setLoading(true);
    setError(undefined);
    void detachedMetadataApi.getStatus({ signal: controller.signal })
      .then((result) => {
        if (!controller.signal.aborted) setStatus(result);
      })
      .catch((cause) => {
        if (!controller.signal.aborted && !isAbortError(cause)) setError(safeDetachedError(cause));
      })
      .finally(() => {
        if (!controller.signal.aborted) setLoading(false);
      });
    return () => controller.abort();
  }, [refresh]);

  async function downloadArchive() {
    if (exporting) return;
    const pending = new AbortController();
    actionController.current = pending;
    setExporting(true);
    setActionError(undefined);
    setNotice('');
    try {
      const url = await detachedMetadataApi.prepareExportDownload({ signal: pending.signal });
      if (pending.signal.aborted) return;
      const anchor = document.createElement('a');
      anchor.href = url;
      anchor.rel = 'noopener';
      document.body.append(anchor);
      anchor.click();
      anchor.remove();
      setNotice('Detached metadata archive download started. Check your browser downloads for completion.');
    } catch (cause) {
      if (!pending.signal.aborted && !isAbortError(cause)) setActionError(safeDetachedError(cause));
    } finally {
      if (actionController.current === pending) actionController.current = undefined;
      if (!pending.signal.aborted) setExporting(false);
    }
  }

  return (
    <Paper component="section" aria-labelledby="detached-metadata-heading" variant="outlined" className="goby-pad-sm">
      <Stack spacing={2}>
        <Stack direction="row" style={{ gap: 8, alignItems: 'center', justifyContent: 'space-between', flexWrap: 'wrap' }}>
          <Stack direction="row" style={{ gap: 8, alignItems: 'center', flexWrap: 'wrap' }}>
            <StorageOutlined color="primary" style={{ fontSize: 20 }} />
            <Typography id="detached-metadata-heading" variant="h3" component="h2">
              Detached metadata storage
            </Typography>
            {status && (
              <Chip
                size="small"
                color={status.Enabled ? 'success' : 'default'}
                label={status.Enabled ? 'Enabled' : 'Disabled'}
              />
            )}
          </Stack>
          <Tooltip title="Refresh">
            <span>
              <IconButton
                aria-label={t('Refresh detached metadata status')}
                onClick={() => setRefresh((v) => v + 1)}
                disabled={loading || exporting}
              >
                <RefreshRounded />
              </IconButton>
            </span>
          </Tooltip>
        </Stack>

        <Typography variant="body2" color="text.secondary">
          {t('Keep mirrored artwork, derived media sidecars, and downloaded subtitles in a dedicated local directory instead of beside mounted media files. Database backups remain lightweight and do not embed these files.')}
        </Typography>

        {error != null && <ErrorNotice error={error} retry={() => setRefresh((v) => v + 1)} />}
        {actionError != null && <ErrorNotice error={actionError} />}
        {notice && <Alert severity="info" role="status" onClose={() => setNotice('')}>{t(notice)}</Alert>}

        {loading && !status && (
          <Box role="status" aria-label={t('Loading detached metadata status')}>
            <Skeleton height={120} />
          </Box>
        )}

        {status && !status.Enabled && (
          <Alert severity="info">
            {t('Detached metadata storage is currently disabled. Enable it in Settings → Metadata and restart the server to separate local metadata, sync with media directories, and export or restore metadata archives.')}
          </Alert>
        )}

        {status && status.Enabled && (
          <>
            <Stack direction="row" style={{ gap: 24, flexWrap: 'wrap' }}>
              <Box>
                <Typography variant="caption" color="text.secondary">{t('Total files')}</Typography>
                <Typography variant="body1" className="mono" style={{ fontWeight: 600 }}>
                  {formatCount(status.TotalFiles)}
                </Typography>
              </Box>
              <Box>
                <Typography variant="caption" color="text.secondary">{t('Total size')}</Typography>
                <Typography variant="body1" className="mono" style={{ fontWeight: 600 }}>
                  {formatBytes(status.TotalBytes)}
                </Typography>
              </Box>
            </Stack>

            <TableContainer>
              <Table size="small" aria-label={t('Detached metadata storage buckets')}>
                <TableHead>
                  <TableRow>
                    <TableCell>{t('Bucket')}</TableCell>
                    <TableCell align="right">{t('Files')}</TableCell>
                    <TableCell align="right">{t('Size')}</TableCell>
                  </TableRow>
                </TableHead>
                <TableBody>
                  {bucketOrder.map(({ key, label }) => {
                    const stats = status[key];
                    return (
                      <TableRow key={key}>
                        <TableCell>{t(label)}</TableCell>
                        <TableCell align="right" className="mono">{formatCount(stats.Files)}</TableCell>
                        <TableCell align="right" className="mono">{formatBytes(stats.Bytes)}</TableCell>
                      </TableRow>
                    );
                  })}
                </TableBody>
              </Table>
            </TableContainer>

            <Divider />

            <Stack direction="row" style={{ gap: 8, flexWrap: 'wrap', alignItems: 'center' }}>
              <Button
                variant="outlined"
                startIcon={<SyncRounded />}
                disabled={exporting}
                onClick={() => setSyncDirection('import')}
              >
                Import from media directories
              </Button>
              <Button
                variant="outlined"
                startIcon={<SyncRounded />}
                disabled={exporting}
                onClick={() => setSyncDirection('export')}
              >
                Export to media directories
              </Button>
              <Button
                variant="contained"
                startIcon={exporting ? <CircularProgress size={16} color="inherit" /> : <DownloadRounded />}
                disabled={exporting}
                onClick={() => void downloadArchive()}
              >
                Export metadata archive
              </Button>
              <Button
                variant="outlined"
                startIcon={<UploadFileRounded />}
                disabled={exporting}
                onClick={() => setRestoreOpen(true)}
              >
                Restore metadata archive
              </Button>
            </Stack>
          </>
        )}
      </Stack>

      {syncDirection && (
        <DetachedMetadataSyncDialog
          direction={syncDirection}
          onClose={() => setSyncDirection(undefined)}
          onCompleted={() => setRefresh((v) => v + 1)}
        />
      )}

      {restoreOpen && (
        <DetachedMetadataRestoreDialog
          onClose={() => setRestoreOpen(false)}
          onCompleted={() => setRefresh((v) => v + 1)}
        />
      )}
    </Paper>
  );
}
