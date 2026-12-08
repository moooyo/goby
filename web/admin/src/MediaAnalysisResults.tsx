import { adminLocale, useTranslation } from './i18n';
import { useEffect, useState } from 'react';
import { Alert, Box, Button, Chip, Dialog, DialogActions, DialogContent, DialogTitle, IconButton, MenuItem, Paper, Skeleton, Stack, Table, TableBody, TableCell, TableContainer, TableHead, TablePagination, TableRow, TextField, Tooltip, Typography } from './ui';
import { RefreshRounded } from './icons';
import { isAbortError } from './api';
import type { Library } from './api';
import { ErrorNotice } from './components';
import { analysisBytes, analysisIntroStatus, analysisTime } from './mediaAnalysis';
import type { AnalysisItem, AnalysisItems } from './mediaAnalysis';
import { mediaAnalysisApi } from './mediaAnalysisApi';
import { mediaPanelStyle, MediaSearchField, mediaSelectStyle } from './MediaPagePrimitives';
import { CreditsEditorDialog } from './CreditsEditorDialog';
import type { CreditsEditorActivity } from './credits';

const previewStatusNames = new Map([
  ['ready', 'Ready'], ['qualified', 'Qualified'], ['published', 'Published'],
  ['review', 'Review'], ['stale', 'Stale'], ['suppressed', 'Suppressed'],
  ['failed', 'Failed'], ['error', 'Error'], ['building', 'Building'],
  ['running', 'Running'], ['pending', 'Pending'], ['queued', 'Queued'],
  ['cancelled', 'Cancelled'], ['interrupted', 'Interrupted'], ['unavailable', 'Unavailable'],
]);
function previewStatusLabel(status: string, t: (key: string) => string) {
  const key = previewStatusNames.get(status);
  return key ? t(key) : status;
}
function statusTone(status: string): 'success' | 'warning' | 'error' | 'info' | 'default' {
  if (['ready', 'qualified', 'published'].includes(status)) return 'success';
  if (['review', 'stale', 'suppressed'].includes(status)) return 'warning';
  if (['failed', 'error'].includes(status)) return 'error';
  if (['building', 'running', 'pending', 'queued'].includes(status)) return 'info';
  return 'default';
}

function IntroStatus({ item }: { item: AnalysisItem }) {
  const detection = item.Detection;
  const tone = detection.Effective ? 'success' : ['failed', 'error', 'unavailable'].includes(detection.Status) ? 'error' : ['queued', 'running'].includes(detection.Status) ? 'info' : 'default';
  return <Stack spacing={0.5} style={{ alignItems: 'flex-start' }}>
    <Chip size="small" color={tone} label={analysisIntroStatus(item)} />
    {detection.Effective && <Typography variant="caption" color="text.secondary"><IntervalText interval={detection.Effective} /></Typography>}
  </Stack>;
}

function PreviewStatus({ previews }: { previews: AnalysisItem['Previews'] }) {
  const { t, locale } = useTranslation();
  if (previews.length === 0) return <Chip size="small" label="Not generated" />;
  const counts = new Map<string, number>();
  for (const preview of previews) counts.set(preview.Status, (counts.get(preview.Status) ?? 0) + 1);
  return <Stack direction="row" style={{ flexWrap: 'wrap', gap: 4 }}>{Array.from(counts, ([status, count]) => <Chip key={status} size="small" color={statusTone(status)} translate="no" label={status === 'ready' && count === previews.length ? t('Generated') : `${previewStatusLabel(status, t)}${previews.length > 1 ? ` · ${count.toLocaleString(locale)}` : ''}`} />)}</Stack>;
}

function IntervalText({ interval }: { interval: { StartTicks: number; EndTicks: number } }) {
  return <>{analysisTime(interval.StartTicks)}–{analysisTime(interval.EndTicks)}</>;
}
function RecordedTime({ value }: { value: string }) { return value.startsWith('0001-') ? <>Not recorded</> : <time dateTime={value}>{new Date(value).toLocaleString(adminLocale())}</time>; }

function PreviewOutputs({ previews }: { previews: AnalysisItem['Previews'] }) {
  const { t } = useTranslation();
  if (previews.length === 0) return <Typography color="text.secondary" variant="body2" style={{ marginTop: 8 }}>No preview outputs recorded.</Typography>;
  return <>
    <Stack component="ul" aria-label="Preview outputs" spacing={1.5} className="goby-hide-md" style={{ listStyle: 'none', padding: 0, marginTop: 12, marginBottom: 0 }}>
      {previews.map((preview, index) => <Paper component="li" key={`${preview.Width}-${index}`} style={{ padding: 16, borderRadius: '12px' }}>
        <Stack direction="row" style={{ justifyContent: 'space-between', alignItems: 'center', gap: 8 }}><Typography variant="body2" style={{ fontWeight: 600 }}>{preview.Width} × {preview.Height}</Typography><Chip size="small" color={statusTone(preview.Status)} translate="no" label={previewStatusLabel(preview.Status, t)} /></Stack>
        <Box component="dl" style={{ display: 'grid', gridTemplateColumns: 'auto 1fr', gap: '4px 16px', marginTop: 12, marginBottom: 12 }}><Typography component="dt" variant="caption">Frames</Typography><Typography component="dd" variant="caption">{preview.FrameCount}</Typography><Typography component="dt" variant="caption">Size</Typography><Typography component="dd" variant="caption">{analysisBytes(preview.Size)}</Typography></Box>
        {preview.FailureCode && <Typography variant="caption" component="p" color="error.main" style={{ marginBottom: 8, overflowWrap: 'anywhere' }}>{preview.FailureCode.replaceAll('_', ' ')}</Typography>}
        <Typography variant="caption" color="text.secondary" component="p">Updated <RecordedTime value={preview.UpdatedAt} /></Typography>
      </Paper>)}
    </Stack>
    <TableContainer className="goby-show-md"><Table size="small" aria-label="Preview outputs"><TableHead><TableRow><TableCell>Dimensions</TableCell><TableCell>Frames</TableCell><TableCell>Size</TableCell><TableCell>Status</TableCell></TableRow></TableHead><TableBody>{previews.map((preview, index) => <TableRow key={`${preview.Width}-${index}`}><TableCell>{preview.Width} × {preview.Height}</TableCell><TableCell>{preview.FrameCount}</TableCell><TableCell>{analysisBytes(preview.Size)}</TableCell><TableCell><span translate="no">{previewStatusLabel(preview.Status, t)}</span>{preview.FailureCode && <Typography variant="caption" component="div">{preview.FailureCode.replaceAll('_', ' ')}</Typography>}<Typography variant="caption" component="div"><RecordedTime value={preview.UpdatedAt} /></Typography></TableCell></TableRow>)}</TableBody></Table></TableContainer>
  </>;
}

function DetectionSummary({ item }: { item: AnalysisItem }) {
  const detection = item.Detection;
  const failed = ['failed', 'error', 'unavailable'].includes(detection.Status);
  return <Stack spacing={1.5}>
    <Chip label={analysisIntroStatus(item)} size="small" variant="outlined" style={{ alignSelf: 'flex-start' }} />
    {detection.Effective ? <Box><Typography component="h3" variant="h4">Playback intro</Typography><Typography variant="body2" style={{ marginTop: 8 }}><IntervalText interval={detection.Effective} /></Typography><Typography variant="body2" color="text.secondary">This interval is available to compatible players.</Typography></Box>
      : item.Type !== 'Episode' ? <Typography variant="body2" color="text.secondary">Automatic intro detection is available for TV episodes.</Typography>
        : <Typography variant="body2" color="text.secondary">No intro is applied. Playback stays unchanged.</Typography>}
    {detection.Status === 'stale' && <Alert severity="info">The previous analysis is no longer current.</Alert>}
    {failed && <Alert severity="warning">{detection.Reasons.length ? detection.Reasons.map((reason) => reason.replaceAll('_', ' ')).join('; ') : 'Analysis could not complete.'} Open Tasks for progress and error details.</Alert>}
    <Typography variant="caption" color="text.secondary">Analysis updated: <RecordedTime value={detection.UpdatedAt} /></Typography>
  </Stack>;
}

function AnalysisItemDialog({ id, onClose }: { id: string; onClose: () => void }) {
  const [item, setItem] = useState<AnalysisItem>();
  const [loading, setLoading] = useState(true);
  const [loadError, setLoadError] = useState<unknown>();
  const [revision, setRevision] = useState(0);
  useEffect(() => {
    const controller = new AbortController(); setLoading(true); setLoadError(undefined);
    void mediaAnalysisApi.item(id, { signal: controller.signal }).then((value) => { if (!controller.signal.aborted) setItem(value); })
      .catch((cause: unknown) => { if (!controller.signal.aborted && !isAbortError(cause)) setLoadError(cause); }).finally(() => { if (!controller.signal.aborted) setLoading(false); });
    return () => controller.abort();
  }, [id, revision]);
  return <Dialog open fullWidth maxWidth="md" onClose={onClose} aria-labelledby="analysis-item-title">
    <DialogTitle id="analysis-item-title">{item?.Name ? <strong translate="no" style={{ display: 'block', fontFamily: 'var(--serif)', fontSize: 22, fontWeight: 900, lineHeight: 1.25, overflowWrap: 'anywhere' }}>{item.Name}</strong> : 'Media analysis result'}</DialogTitle>
    <DialogContent><Stack spacing={2.5}>
      {loading && <Box role="status" aria-label="Loading analysis result"><Skeleton height={50} /><Skeleton height={140} /></Box>}
      {loadError != null && <ErrorNotice error={loadError} retry={() => setRevision((value) => value + 1)} />}
      {item && !loading && <>
        <DetectionSummary item={item} />
        <Box><Typography variant="h4" component="h3">Preview outputs</Typography><PreviewOutputs previews={item.Previews} /></Box>
      </>}
    </Stack></DialogContent>
    <DialogActions><Button disabled={loading} onClick={() => setRevision((value) => value + 1)}>Refresh result</Button><Button onClick={onClose}>Close</Button></DialogActions>
  </Dialog>;
}

export function MediaAnalysisResults({ libraries, disabled, refresh, currentUserId, onTasks, onCreditsActivityChange }: {
  libraries?: Library[]; disabled: boolean; refresh: number; currentUserId: string; onTasks: () => void; onCreditsActivityChange: (value: CreditsEditorActivity) => void;
}) {
  const { t } = useTranslation();
  const [libraryId, setLibraryId] = useState(''); const [search, setSearch] = useState(''); const [query, setQuery] = useState(''); const [page, setPage] = useState(0);
  const [data, setData] = useState<AnalysisItems>(); const [error, setError] = useState<unknown>(); const [loading, setLoading] = useState(true); const [revision, setRevision] = useState(0);
  const [detail, setDetail] = useState<string>();
  const [creditsItem, setCreditsItem] = useState<AnalysisItem>();
  const hasVideoLibraries = Boolean(libraries?.length);
  const selectedLibraryId = libraries?.some(({ Id }) => Id === libraryId) ? libraryId : '';
  useEffect(() => {
    if (!hasVideoLibraries) { setData(undefined); setError(undefined); return; }
    if (libraryId !== selectedLibraryId) { setLibraryId(''); setPage(0); return; }
    const controller = new AbortController(); setLoading(true); setError(undefined); setData(undefined);
    void mediaAnalysisApi.items(selectedLibraryId, query, page * 25, { signal: controller.signal }).then((value) => {
      if (controller.signal.aborted) return;
      if (page > 0 && page * 25 >= value.TotalRecordCount) setPage(Math.max(0, Math.ceil(value.TotalRecordCount / 25) - 1)); else setData(value);
    }).catch((cause: unknown) => { if (!controller.signal.aborted && !isAbortError(cause)) setError(cause); }).finally(() => { if (!controller.signal.aborted) setLoading(false); });
    return () => controller.abort();
  }, [hasVideoLibraries, libraryId, selectedLibraryId, query, page, revision, refresh]);
  return <Paper component="section" aria-labelledby="analysis-results-title" variant="outlined" style={mediaPanelStyle}>
    <Stack direction={{ xs: 'column', md: 'row' }} className="goby-align-md-center" style={{ gap: 16, padding: 20 }}>
      <Typography component="h2" variant="h3" id="analysis-results-title" style={{ flex: 1 }}>Analysis results</Typography>
      {hasVideoLibraries && <Box component="form" onSubmit={(event) => { event.preventDefault(); setQuery(search.trim()); setPage(0); }} className="goby-w-full-md-auto">
        <Stack direction={{ xs: 'column', sm: 'row' }} className="goby-align-sm-center" style={{ gap: 12 }}>
          <TextField select label="Filter library" size="small" value={selectedLibraryId} disabled={disabled} onChange={(event) => { setLibraryId(event.target.value); setPage(0); }} slotProps={{ inputLabel: { shrink: true }, select: { displayEmpty: true } }} style={mediaSelectStyle}><MenuItem value="">All libraries</MenuItem>{libraries?.map((library) => <MenuItem key={library.Id} value={library.Id} translate="no">{library.Name}</MenuItem>)}</TextField>
          <Box className="goby-w-full-sm-260"><MediaSearchField label="Search media" value={search} onChange={setSearch} disabled={disabled} maxLength={256} /></Box>
          <Tooltip title="Refresh results"><span><IconButton aria-label="Refresh results" disabled={disabled || loading} onClick={() => setRevision((value) => value + 1)}><RefreshRounded style={{ fontSize: 20 }} /></IconButton></span></Tooltip>
        </Stack>
      </Box>}
    </Stack>
    {libraries?.length === 0 && <Box style={{ paddingLeft: 20, paddingRight: 20, paddingBottom: 20 }}><Typography color="text.secondary">No video libraries are available for analysis.</Typography></Box>}
    {hasVideoLibraries && error != null && <Box style={{ paddingLeft: 20, paddingRight: 20, paddingBottom: 20 }}><ErrorNotice error={error} retry={() => setRevision((value) => value + 1)} /></Box>}
    {hasVideoLibraries && loading && <Box role="status" aria-label="Loading media analysis items" style={{ paddingLeft: 20, paddingRight: 20, paddingBottom: 20 }}><Skeleton height={54} /><Skeleton height={54} /></Box>}
    {hasVideoLibraries && data?.Items.length === 0 && <Box style={{ marginLeft: 20, marginRight: 20, marginBottom: 20, padding: 32, textAlign: 'center', border: '1px dashed', borderColor: 'var(--line)', borderRadius: '12px' }}><Typography variant="body2" color="text.secondary">No matching media. Scan a supported library or change the filters.</Typography></Box>}
    {hasVideoLibraries && data && data.Items.length > 0 && <>
      <TableContainer className="goby-show-md" style={{ borderRadius: 0 }}>
        <Table aria-label="Media analysis items">
          <TableHead><TableRow><TableCell style={{ width: '36%' }}>{t('Item')}</TableCell><TableCell style={{ width: '26%' }}>{t('Intro analysis')}</TableCell><TableCell>{t('Seek previews')}</TableCell><TableCell>{t('Credits markers')}</TableCell></TableRow></TableHead>
          <TableBody>{data.Items.map((item) => <TableRow key={item.Id} hover>
            <TableCell component="th" scope="row"><Button disabled={disabled} onClick={() => setDetail(item.Id)} aria-label={t('View analysis for {name}', { name: item.Name })} style={{ color: 'var(--ink)', display: 'block', minHeight: 0, minWidth: 0, padding: 0, borderRadius: 2, textAlign: 'left', overflowWrap: 'anywhere', fontSize: 13, fontWeight: 600 }}>{item.Name || 'Untitled media'}</Button><Typography component="div" variant="caption" color="text.secondary" style={{ marginTop: 2 }}>{libraries?.find((library) => library.Id === item.LibraryId)?.Name ?? 'Unknown library'} · {item.Type}</Typography></TableCell>
            <TableCell><IntroStatus item={item} /></TableCell><TableCell><PreviewStatus previews={item.Previews} /></TableCell><TableCell>{['Movie', 'Episode'].includes(item.Type) && <Button disabled={disabled} onClick={() => setCreditsItem(item)} aria-label={t('View credits markers for {name}', { name: item.Name })}>Review and detect</Button>}</TableCell>
          </TableRow>)}</TableBody>
        </Table>
      </TableContainer>
      <Box className="goby-hide-md">
        {data.Items.map((item) => <Box key={item.Id} style={{ padding: 16, borderTop: '1px solid var(--line)' }}>
          <Stack direction="row" style={{ alignItems: 'flex-start', gap: 4 }}>
            <Box style={{ minWidth: 0, flex: 1 }}><Button disabled={disabled} onClick={() => setDetail(item.Id)} aria-label={t('View analysis for {name}', { name: item.Name })} style={{ minHeight: 0, padding: 0, color: 'var(--ink)', textAlign: 'left', overflowWrap: 'anywhere', fontWeight: 600 }}>{item.Name || 'Untitled media'}</Button><Typography variant="caption" component="div" color="text.secondary" style={{ marginTop: 2 }}>{libraries?.find((library) => library.Id === item.LibraryId)?.Name ?? 'Unknown library'} · {item.Type}</Typography></Box>
          </Stack>
          <Box style={{ display: 'grid', gridTemplateColumns: '1fr 1fr', gap: 16, marginTop: 12 }}>
            <Stack spacing={0.75}><Typography variant="caption" color="text.secondary">Intro analysis</Typography><IntroStatus item={item} /></Stack>
            <Stack spacing={0.75} style={{ alignItems: 'flex-start' }}><Typography variant="caption" color="text.secondary">Seek previews</Typography><PreviewStatus previews={item.Previews} /></Stack>
          </Box>
          {['Movie', 'Episode'].includes(item.Type) && <Button disabled={disabled} onClick={() => setCreditsItem(item)} aria-label={t('View credits markers for {name}', { name: item.Name })} style={{ marginTop: 8 }}>Credits markers and detection</Button>}
        </Box>)}
      </Box>
    </>}
    {hasVideoLibraries && data && <TablePagination component="div" count={data.TotalRecordCount} page={page} rowsPerPage={25} rowsPerPageOptions={[25]} disabled={disabled || loading} onPageChange={(_, value) => setPage(value)} style={{ borderTop: '1px solid var(--line)' }} />}
    {detail && <AnalysisItemDialog id={detail} onClose={() => setDetail(undefined)} />}
    {creditsItem && <CreditsEditorDialog key={creditsItem.Id} itemId={creditsItem.Id} itemName={creditsItem.Name} currentUserId={currentUserId} onTasks={onTasks} onActivityChange={onCreditsActivityChange} onClose={() => { setCreditsItem(undefined); onCreditsActivityChange({ dirty: false, busy: false, pending: false }); }} />}
  </Paper>;
}
