import { useEffect, useRef, useState } from 'react';
import { Alert, Box, Button, Checkbox, CircularProgress, Dialog, DialogActions, DialogContent, DialogTitle, Divider, FormControlLabel, IconButton, Paper, Skeleton, Stack, Switch, TextField, Typography } from './ui';
import { AddRounded, CompareArrowsRounded, DeleteOutlineRounded, FolderOpenOutlined, SaveOutlined } from './icons';
import { ApiError, isAbortError } from './api';
import type { LibraryResponse } from './api';
import { ErrorNotice } from './components';
import { fieldError } from './formFields';
import { DirectoryPickerDialog } from './DirectoryPickerDialog';
import { RelocateRootDialog } from './RelocateRootDialog';
import { libraryManagementApi } from './libraryManagementApi';
import type { EditableLibrary, LibraryOptions } from './libraryManagementApi';
import { useUserDraftNavigation } from './userDraftNavigation';
import type { UserNavigationGuardChange } from './userDraftNavigation';
import { mediaFeatures } from './MediaPagePrimitives';
import { OnlineImagesPolicyField } from './OnlineImagesPolicyField';
import { confirmAction, useTranslation } from './i18n';
import './media-pages.css';

interface PathDraft { key: string; rootId?: string; original: string; path: string; preserve: boolean; count: number }
export function LibraryEditorDialog({ libraryId, onClose, onSaved, onChanged, onNavigationGuardChange }: { libraryId: string; onClose: () => void; onSaved: (result: LibraryResponse) => void; onChanged?: () => void; onNavigationGuardChange: UserNavigationGuardChange }) {
  const { t, formatCount } = useTranslation();
  const [library, setLibrary] = useState<EditableLibrary>();
  const [name, setName] = useState('');
  const [paths, setPaths] = useState<PathDraft[]>([]);
  const [options, setOptions] = useState<LibraryOptions>();
  const [scan, setScan] = useState(false);
  const [acknowledged, setAcknowledged] = useState(false);
  const [loading, setLoading] = useState(true);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const [review, setReview] = useState(false);
  const [revision, setRevision] = useState(0);
  const [picker, setPicker] = useState<string>();
  const [relocatingRoot, setRelocatingRoot] = useState<{ Id: string; Path: string }>();
  const [relocatedNotice, setRelocatedNotice] = useState<string>();
  const inFlight = useRef(false);
  const changedPaths = Boolean(library && JSON.stringify(paths.map((row) => row.path.trim())) !== JSON.stringify(library.Paths));
  const dirty = Boolean(library && (name !== library.Name || changedPaths || JSON.stringify(options) !== JSON.stringify(library.LibraryOptions) || scan));
  const removed = library?.RegisteredPaths.filter((root) => !paths.some((row) => row.path.trim() === root.Path || (row.original === root.Path && row.preserve))) ?? [];
  const invalidPaths = paths.length === 0 || paths.length > 32 || paths.some((row) => !row.path.trim().startsWith('/')) || new Set(paths.map((row) => row.path.trim())).size !== paths.length;
  useUserDraftNavigation(dirty, busy, onNavigationGuardChange, 'Discard unsaved library changes and leave this page?');
  useEffect(() => {
    const controller = new AbortController();
    setLoading(true); setError(null); setLibrary(undefined); setOptions(undefined);
    void libraryManagementApi.get(libraryId, { signal: controller.signal }).then((result) => {
      if (controller.signal.aborted) return;
      setLibrary(result); setName(result.Name); setOptions(result.LibraryOptions);
      setPaths(result.Paths.map((path) => {
        const registered = result.RegisteredPaths.find((root) => root.Path === path);
        return { key: registered?.Id ?? path, rootId: registered?.Id, original: path, path, preserve: true, count: registered?.ItemCount ?? 0 };
      }));
      setScan(false); setAcknowledged(false); setReview(false);
    }).catch((cause: unknown) => { if (!isAbortError(cause)) setError(cause); }).finally(() => { if (!controller.signal.aborted) setLoading(false); });
    return () => controller.abort();
  }, [libraryId, revision]);
  function close() { if (!inFlight.current && (!dirty || confirmAction('Discard unsaved library changes?'))) onClose(); }
  function reload() { if (!inFlight.current && (!dirty || confirmAction('Discard your draft and reload the latest library?'))) setRevision((value) => value + 1); }
  function updatePath(key: string, update: Partial<PathDraft>) { setPaths((rows) => rows.map((row) => row.key === key ? { ...row, ...update } : row)); setAcknowledged(false); }
  async function save() {
    if (inFlight.current || !library || !options || !dirty || review || invalidPaths || !name.trim() || (removed.length > 0 && !acknowledged)) return;
    inFlight.current = true; setBusy(true); setError(null);
    try {
      onSaved(await libraryManagementApi.update(libraryId, { Revision: library.Revision, Name: name.trim(), Paths: paths.map((row) => row.path.trim()), PathReplacements: paths.filter((row) => row.original && row.preserve && row.original !== row.path.trim()).map((row) => ({ From: row.original, To: row.path.trim() })), LibraryOptions: options, Scan: scan, AcknowledgePathRemoval: removed.length > 0 && acknowledged }));
    } catch (cause) {
      if (!isAbortError(cause)) setError(cause);
      if (!(cause instanceof ApiError) || cause.status === 409 || cause.status === 0 || cause.status >= 500 || cause.code === 'invalid_response') setReview(true);
    } finally { inFlight.current = false; setBusy(false); }
  }
  const disabled = loading || busy || review;
  return <>
    <Dialog open fullWidth maxWidth="md" onClose={close} aria-labelledby="library-editor-title" slotProps={{ paper: { className: 'media-library-editor', style: { maxWidth: 540 } } }}>
      <DialogTitle id="library-editor-title">Edit library</DialogTitle>
      <DialogContent aria-busy={loading || busy}><Stack spacing={2.25} style={{ paddingTop: 8 }}>
        <Typography variant="body1" color="text.secondary">Update this library's name, media directories, and import preferences.</Typography>
        {error != null && <ErrorNotice error={error} />}
        {relocatedNotice && <Alert severity="success" role="status">{relocatedNotice}</Alert>}
        {review && <Alert severity="warning" action={<Button color="inherit" onClick={reload}>Reload</Button>}>The library may have changed or the save response could not be confirmed. Reload and review the saved library before trying again.</Alert>}
        {loading && <Skeleton variant="rounded" height={220} aria-label="Loading library settings" />}
        {library && options && <>
          <TextField autoFocus fullWidth required label="Library name" value={name} disabled={disabled} onChange={(event) => setName(event.target.value)} error={Boolean(fieldError(error, 'Name'))} helperText={fieldError(error, 'Name')} />
          <Box component="section" aria-label="Library directories"><Stack spacing={2}>
            <Typography component="h3" variant="h4">Media directories</Typography>
            <Typography variant="body2" color="text.secondary">A moved directory can keep its item IDs, watch history, collections, manual metadata, and detached metadata artifacts. Use Relocate path for guided preview and confirmation, or verify the new server mount before saving.</Typography>
            {paths.map((row, index) => <Paper key={row.key} className="media-library-path-card" style={{ padding: 12, borderRadius: '10px' }}><Stack spacing={1.5}>
              <Stack direction={{ xs: 'column', sm: 'row' }} spacing={1}><TextField fullWidth label={`Directory ${index + 1}`} value={row.path} disabled={disabled} onChange={(event) => updatePath(row.key, { path: event.target.value })} error={Boolean(row.path && !row.path.trim().startsWith('/'))} helperText={row.original ? formatCount(row.count, 'catalog item', 'catalog items') : 'New directory'} slotProps={{ htmlInput: { spellCheck: false, autoCapitalize: 'none' } }} /><Stack direction="row" style={{ alignItems: 'flex-start', justifyContent: 'flex-end' }}>{row.rootId && !dirty && <IconButton aria-label={t('Relocate path')} title={t('Relocate path')} disabled={disabled} onClick={() => setRelocatingRoot({ Id: row.rootId!, Path: row.original })}><CompareArrowsRounded /></IconButton>}<IconButton aria-label={`Browse directory ${index + 1}`} disabled={disabled} onClick={() => setPicker(row.key)}><FolderOpenOutlined /></IconButton><IconButton aria-label={`Remove directory ${index + 1}`} disabled={disabled} onClick={() => { setPaths((rows) => rows.filter((entry) => entry.key !== row.key)); setAcknowledged(false); }}><DeleteOutlineRounded /></IconButton></Stack></Stack>
              {row.original && row.original !== row.path.trim() && <><Typography variant="caption" style={{ overflowWrap: 'anywhere' }}>Original: {row.original}</Typography><FormControlLabel control={<Checkbox checked={row.preserve} disabled={disabled} onChange={(event) => updatePath(row.key, { preserve: event.target.checked })} />} label="Move this path and preserve media records" /></>}
            </Stack></Paper>)}
            <Button style={{ alignSelf: 'flex-start' }} startIcon={<AddRounded />} disabled={disabled || paths.length >= 32} onClick={() => { setPaths((rows) => [...rows, { key: crypto.randomUUID(), original: '', path: '', preserve: false, count: 0 }]); setAcknowledged(false); }}>Add directory</Button>
            {invalidPaths && <Alert severity="info">Use 1–32 unique absolute Linux directory paths.</Alert>}
            {fieldError(error, 'Paths') && <Typography variant="body2" color="error.main">{fieldError(error, 'Paths')}</Typography>}
            {removed.length > 0 && <Alert severity="warning"><Typography variant="body2">Removing these paths removes {formatCount(removed.reduce((sum, root) => sum + root.ItemCount, 0), 'catalog item', 'catalog items')} and their associated state. Media files on disk are kept.</Typography><FormControlLabel control={<Checkbox checked={acknowledged} disabled={disabled} onChange={(event) => setAcknowledged(event.target.checked)} />} label="I understand that these catalog records will be removed" /></Alert>}
          </Stack></Box>
          <Divider />
          <Box component="section" aria-label="Library options"><Typography component="h3" variant="h4" style={{ marginBottom: 16 }}>Library options</Typography><Stack spacing={2}>
            {library.CollectionType !== 'music' && <section className="media-create-feature-section" aria-labelledby="edit-library-features-title"><h3 id="edit-library-features-title">{t('Features and analysis')}</h3>{mediaFeatures.filter((feature) => !feature.episodes || library.CollectionType === 'tvshows').map((feature) => <div className="media-create-feature-row" key={feature.key}><div><strong>{t(feature.label)}</strong><span>{t(feature.description)}</span></div><Switch aria-label={t(feature.label)} checked={options[feature.key] ?? false} disabled={disabled} onChange={(event) => setOptions({ ...options, [feature.key]: event.target.checked })} /></div>)}<p>{t('Turning generation off keeps existing results. Replacing results requires an explicit regeneration request.')}</p><p>{t('Background clips, waveforms, and subtitle timelines are stored in the configured metadata directory when enabled, or beside source files otherwise.')}</p></section>}
            <FormControlLabel control={<Checkbox checked={options.EnableLocalMetadata} disabled={disabled} onChange={(event) => setOptions({ ...options, EnableLocalMetadata: event.target.checked })} />} label="Import local metadata files" />
            <FormControlLabel control={<Checkbox checked={options.EnableLocalImages} disabled={disabled} onChange={(event) => setOptions({ ...options, EnableLocalImages: event.target.checked })} />} label="Import images from media directories" />
            <FormControlLabel control={<Checkbox checked={options.EnableEmbeddedArtwork ?? true} disabled={disabled || !options.EnableLocalImages} onChange={(event) => setOptions({ ...options, EnableEmbeddedArtwork: event.target.checked })} />} label="Extract embedded audio artwork" />
            <OnlineImagesPolicyField collectionType={library.CollectionType} options={options} disabled={disabled} onChange={setOptions} />
            <Typography variant="body2" color="text.secondary">Embedded audio covers require both image import and extraction to be enabled. These options control future scans. Turning one off keeps previously imported information and manual changes. Scan after re-enabling it to refresh local sources.</Typography>
          </Stack></Box>
          <Paper style={{ paddingLeft: 12, paddingRight: 12, paddingTop: 8, paddingBottom: 8, borderRadius: '10px' }}><FormControlLabel control={<Checkbox checked={scan} disabled={disabled} onChange={(event) => setScan(event.target.checked)} />} label={<Box><Typography variant="body2" style={{ fontWeight: 600 }}>Scan after saving</Typography><Typography variant="caption" color="text.secondary">Find new media using the updated library settings.</Typography></Box>} /></Paper>
        </>}
      </Stack></DialogContent>
      <DialogActions style={{ paddingLeft: 24, paddingRight: 24, paddingTop: 14, paddingBottom: 14, flexWrap: 'wrap', gap: 8 }}><Typography variant="caption" color="text.secondary" style={{ marginRight: 'auto' }}>{dirty ? 'Unsaved library changes' : 'Changes apply after saving'}</Typography><Button onClick={close} disabled={busy} color="secondary">Cancel</Button><Button onClick={reload} disabled={busy || loading}>Reload</Button><Button variant="contained" onClick={() => void save()} disabled={disabled || !library || !dirty || !name.trim() || invalidPaths || (removed.length > 0 && !acknowledged)} startIcon={busy ? <CircularProgress size={16} color="inherit" /> : <SaveOutlined />}>{busy ? 'Saving library...' : 'Save library'}</Button></DialogActions>
    </Dialog>
    {picker && <DirectoryPickerDialog onClose={() => setPicker(undefined)} onChoose={(path) => { updatePath(picker, { path }); setPicker(undefined); }} />}
    {relocatingRoot && library && (
      <RelocateRootDialog
        libraryId={libraryId}
        libraryName={library.Name}
        root={relocatingRoot}
        onClose={() => setRelocatingRoot(undefined)}
        onRelocated={(response) => {
          setRelocatingRoot(undefined);
          setRelocatedNotice(response.ScanError
            ? t('Directory relocated to {path}, but the scan could not start.', { path: response.Relocation.Root.Path })
            : t('Directory relocated to {path}. Catalog identities and metadata were preserved.', { path: response.Relocation.Root.Path }));
          setRevision((value) => value + 1);
          onChanged?.();
        }}
        onNavigationGuardChange={onNavigationGuardChange}
      />
    )}
  </>;
}
