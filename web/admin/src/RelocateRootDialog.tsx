import { useEffect, useRef, useState } from 'react';
import {
  Alert, Box, Button, Checkbox, CircularProgress, Dialog, DialogActions,
  DialogContent, DialogTitle, FormControlLabel, IconButton, Paper, Stack,
  TextField, Typography,
} from './ui';
import { CompareArrowsRounded, FolderOpenOutlined } from './icons';
import { ApiError, isAbortError } from './api';
import { ErrorNotice } from './components';
import { DirectoryPickerDialog } from './DirectoryPickerDialog';
import { rootBindingsApi } from './rootBindingsApi';
import type { RegisteredRoot, RootRelocationPreview, RootRelocationResponse } from './rootBindingsApi';
import { normalizeRelocationPathInput, validateRelocationPathDraft } from './rootRelocation';
import { confirmAction, useTranslation } from './i18n';
import { useUserDraftNavigation } from './userDraftNavigation';
import type { UserNavigationGuardChange } from './userDraftNavigation';

const mono = {
  fontFamily: 'ui-monospace, Consolas, monospace',
  overflowWrap: 'anywhere',
  whiteSpace: 'pre-wrap',
  minWidth: 0,
} as const;

export function RelocateRootDialog({
  libraryId,
  libraryName,
  root,
  onClose,
  onRelocated,
  onNavigationGuardChange,
}: {
  libraryId: string;
  libraryName: string;
  root: Pick<RegisteredRoot, 'Id' | 'Path'>;
  onClose: () => void;
  onRelocated: (response: RootRelocationResponse) => void;
  onNavigationGuardChange?: UserNavigationGuardChange;
}) {
  const { t, locale } = useTranslation();
  const [newPath, setNewPath] = useState(root.Path);
  const [pickerOpen, setPickerOpen] = useState(false);
  const [preview, setPreview] = useState<RootRelocationPreview>();
  const [previewing, setPreviewing] = useState(false);
  const [submitting, setSubmitting] = useState(false);
  const [confirmed, setConfirmed] = useState(false);
  const [scanAfter, setScanAfter] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const [reviewRequired, setReviewRequired] = useState(false);
  const mounted = useRef(true);
  const activeRequest = useRef<AbortController | undefined>(undefined);

  const normalizedDraft = normalizeRelocationPathInput(newPath);
  const draftError = validateRelocationPathDraft(newPath, root.Path);
  const dirty = normalizedDraft !== normalizeRelocationPathInput(root.Path) || Boolean(preview);
  const noopGuard: UserNavigationGuardChange = () => {};
  useUserDraftNavigation(dirty, submitting, onNavigationGuardChange ?? noopGuard, 'Discard unsaved path relocation changes and leave this page?');

  useEffect(() => {
    mounted.current = true;
    return () => {
      mounted.current = false;
      activeRequest.current?.abort();
    };
  }, []);

  function updateDraftPath(value: string) {
    setNewPath(value);
    setPreview(undefined);
    setConfirmed(false);
    setError(null);
    setReviewRequired(false);
  }

  function close() {
    if (submitting) return;
    if (dirty && !confirmAction('Discard unsaved path relocation changes?')) return;
    onClose();
  }

  async function runPreview() {
    if (previewing || submitting || draftError) return;
    activeRequest.current?.abort();
    const controller = new AbortController();
    activeRequest.current = controller;
    setPreviewing(true);
    setPreview(undefined);
    setConfirmed(false);
    setError(null);
    setReviewRequired(false);
    try {
      const result = await rootBindingsApi.previewRelocation(libraryId, root.Id, normalizedDraft, { signal: controller.signal });
      if (mounted.current) {
        setPreview(result);
        setNewPath(result.NewPath);
      }
    } catch (cause) {
      if (mounted.current && !isAbortError(cause)) setError(cause);
    } finally {
      if (activeRequest.current === controller) activeRequest.current = undefined;
      if (mounted.current) setPreviewing(false);
    }
  }

  async function applyRelocation() {
    if (!preview || submitting || previewing || !confirmed || preview.Busy || preview.OverlappingLibraries.length > 0 || reviewRequired) {
      return;
    }
    const controller = new AbortController();
    activeRequest.current = controller;
    setSubmitting(true);
    setError(null);
    try {
      const response = await rootBindingsApi.relocateRoot(libraryId, root.Id, {
        Revision: preview.Revision,
        NewPath: preview.NewPath,
        Scan: scanAfter,
      }, { signal: controller.signal });
      if (mounted.current) onRelocated(response);
    } catch (cause) {
      if (mounted.current && !isAbortError(cause)) {
        setError(cause);
        if (!(cause instanceof ApiError) || cause.status === 409 || cause.status === 0 || cause.status >= 500 || cause.code === 'invalid_response') {
          setReviewRequired(true);
          setConfirmed(false);
        }
      }
    } finally {
      if (activeRequest.current === controller) activeRequest.current = undefined;
      if (mounted.current) setSubmitting(false);
    }
  }

  const blocked = Boolean(preview && (preview.Busy || preview.OverlappingLibraries.length > 0));
  const canApply = Boolean(preview && confirmed && !blocked && !previewing && !submitting && !reviewRequired);

  return (
    <>
      <Dialog
        open
        fullWidth
        maxWidth="md"
        onClose={submitting ? undefined : close}
        aria-labelledby="relocate-root-title"
        aria-describedby="relocate-root-description"
      >
        <DialogTitle id="relocate-root-title">Relocate directory path</DialogTitle>
        <DialogContent aria-busy={previewing || submitting} sx={{ minWidth: 0 }}>
          <Typography translate="no" sx={{ fontWeight: 650, overflowWrap: 'anywhere', mb: 0.75 }}>{libraryName}</Typography>
          <Typography id="relocate-root-description" variant="body2" color="text.secondary" sx={{ mb: 2.5 }}>
            Update a registered media directory to its new mount path in place without moving files or losing item IDs, watch history, collections, manual metadata, or detached metadata artifacts.
          </Typography>
          <Stack spacing={2.25}>
            {error != null && <ErrorNotice error={error} />}
            {reviewRequired && (
              <Alert severity="warning">
                The registered root or library state changed, or the server response could not be confirmed. Preview the target path again before retrying.
              </Alert>
            )}
            <Paper variant="outlined" sx={{ p: 2, bgcolor: 'background.default' }}>
              <Box component="dl" sx={{ m: 0, display: 'grid', gridTemplateColumns: { xs: 'minmax(0, 1fr)', sm: 'max-content minmax(0, 1fr)' }, columnGap: 2, rowGap: 0.75 }}>
                <Typography component="dt" variant="body2" color="text.secondary">Current path</Typography>
                <Typography component="dd" variant="body2" translate="no" sx={{ ...mono, m: 0 }}>{root.Path}</Typography>
                <Typography component="dt" variant="body2" color="text.secondary">Root ID</Typography>
                <Typography component="dd" variant="body2" translate="no" sx={{ ...mono, m: 0 }}>{root.Id}</Typography>
              </Box>
            </Paper>

            <Stack spacing={1.25}>
              <Stack direction={{ xs: 'column', sm: 'row' }} spacing={1} sx={{ alignItems: { sm: 'flex-start' } }}>
                <TextField
                  autoFocus
                  fullWidth
                  required
                  label="New directory path"
                  value={newPath}
                  disabled={previewing || submitting}
                  onChange={(event) => updateDraftPath(event.target.value)}
                  error={Boolean(newPath.trim() && draftError)}
                  helperText={newPath.trim() && draftError ? draftError : 'Enter or browse the new absolute Linux path inside configured media roots.'}
                  slotProps={{ htmlInput: { spellCheck: false, autoCapitalize: 'none' } }}
                  sx={{ '& input': { fontFamily: 'var(--mono)', fontSize: 13 } }}
                />
                <Stack direction="row" spacing={0.5} sx={{ pt: { sm: 0.5 }, justifyContent: 'flex-end' }}>
                  <IconButton
                    aria-label={t('Browse directories')}
                    disabled={previewing || submitting}
                    onClick={() => setPickerOpen(true)}
                  >
                    <FolderOpenOutlined />
                  </IconButton>
                  <Button
                    variant="outlined"
                    onClick={() => void runPreview()}
                    disabled={previewing || submitting || Boolean(draftError)}
                    startIcon={previewing ? <CircularProgress size={16} color="inherit" /> : undefined}
                  >
                    {previewing ? 'Checking path...' : 'Preview relocation'}
                  </Button>
                </Stack>
              </Stack>
            </Stack>

            {preview && (
              <Stack spacing={2}>
                {preview.Busy && (
                  <Alert severity="warning">
                    A scan or media write operation is currently active for this library. Wait for it to finish, then preview again before relocating.
                  </Alert>
                )}
                {preview.OverlappingLibraries.length > 0 && (
                  <Alert severity="warning">
                    {t('The target path overlaps with another library: {libraries}. Choose a non-overlapping directory.', {
                      libraries: preview.OverlappingLibraries.join(', '),
                    })}
                  </Alert>
                )}
                <Paper variant="outlined" sx={{ p: 2 }}>
                  <Typography component="h3" variant="h4" sx={{ mb: 1.5 }}>Relocation preview</Typography>
                  <Box component="dl" sx={{ m: 0, display: 'grid', gridTemplateColumns: { xs: 'minmax(0, 1fr)', sm: 'max-content minmax(0, 1fr)' }, columnGap: 2, rowGap: 0.75 }}>
                    <Typography component="dt" variant="body2" color="text.secondary">From path</Typography>
                    <Typography component="dd" variant="body2" translate="no" sx={{ ...mono, m: 0 }}>{preview.CurrentPath}</Typography>
                    <Typography component="dt" variant="body2" color="text.secondary">To path</Typography>
                    <Typography component="dd" variant="body2" translate="no" sx={{ ...mono, m: 0 }}>{preview.NewPath}</Typography>
                    <Typography component="dt" variant="body2" color="text.secondary">Storage anchor path</Typography>
                    <Typography component="dd" variant="body2" translate="no" sx={{ ...mono, m: 0 }}>{preview.NewAllowedPath}</Typography>
                    <Typography component="dt" variant="body2" color="text.secondary">Preserved catalog records</Typography>
                    <Typography component="dd" variant="body2" sx={{ m: 0 }}>
                      {t('{items} items · {images} images · {subtitles} subtitles', {
                        items: preview.ItemCount.toLocaleString(locale),
                        images: preview.ImageCount.toLocaleString(locale),
                        subtitles: preview.SubtitleCount.toLocaleString(locale),
                      })}
                      {preview.DetachedSubtitleCount > 0 && ` · ${t('{count} managed subtitles', { count: preview.DetachedSubtitleCount.toLocaleString(locale) })}`}
                    </Typography>
                  </Box>
                </Paper>

                <Alert severity="info">
                  {preview.DetachedMetadataEnabled
                    ? 'All item IDs, watch history, favorites, collections, manual metadata edits, and detached metadata directory artifacts (artwork mirrors, background clips, audio waveforms, subtitle timelines, and managed subtitles) are preserved in place. Files on disk are not moved.'
                    : 'All item IDs, watch history, favorites, collections, and manual metadata edits are preserved in place. Files on disk are not moved.'}
                </Alert>

                {!blocked && (
                  <Paper variant="outlined" sx={{ p: 2, bgcolor: 'background.default' }}>
                    <Stack spacing={1.25}>
                      <FormControlLabel
                        control={<Checkbox checked={scanAfter} disabled={submitting || previewing} onChange={(event) => setScanAfter(event.target.checked)} />}
                        label="Scan library after relocating"
                      />
                      <FormControlLabel
                        control={<Checkbox checked={confirmed} disabled={submitting || previewing || reviewRequired} onChange={(event) => setConfirmed(event.target.checked)} />}
                        label="I confirm the media files are already accessible at the new path and want to remap catalog paths in place."
                        sx={{ alignItems: 'flex-start', m: 0, '& .MuiCheckbox-root': { pt: 0, pl: 0 }, '& .MuiFormControlLabel-label': { fontSize: 14 } }}
                      />
                    </Stack>
                  </Paper>
                )}
              </Stack>
            )}
          </Stack>
        </DialogContent>
        <DialogActions sx={{ px: 3, pb: 2.5, flexWrap: 'wrap', gap: 1 }}>
          <Button color="secondary" onClick={close} disabled={submitting}>Cancel</Button>
          <Button
            variant="contained"
            onClick={() => void applyRelocation()}
            disabled={!canApply}
            startIcon={submitting ? <CircularProgress size={16} color="inherit" /> : <CompareArrowsRounded />}
          >
            {submitting ? 'Relocating path...' : 'Relocate path'}
          </Button>
        </DialogActions>
      </Dialog>
      {pickerOpen && (
        <DirectoryPickerDialog
          onClose={() => setPickerOpen(false)}
          onChoose={(chosen) => {
            updateDraftPath(chosen);
            setPickerOpen(false);
          }}
        />
      )}
    </>
  );
}
