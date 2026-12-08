import { useCallback, useEffect, useState } from 'react';
import { Box, Button, IconButton, LinearProgress, MenuItem, Paper, Skeleton, Stack, TablePagination, TextField, Tooltip, Typography } from './ui';
import { RefreshRounded } from './icons';
import { VideoSettingsRounded } from './icons';
import { ErrorNotice } from './components';
import { MediaOperationDialog } from './MediaOperationDialog';
import { MediaOperationProgress, MediaOperationStatusChip, mediaOperationKindLabel, mediaOperationStateLabel } from './MediaOperationStatus';
import { mediaOperationIsActive, mediaOperationKinds, mediaOperationsApi, mediaOperationStates } from './mediaOperationsApi';
import type { MediaOperation, MediaOperationKind, MediaOperationPage, MediaOperationState } from './mediaOperationsApi';
import { TaskTimestamp } from './TaskRunDialog';
import { colors } from './theme';
import { useTaskResource } from './useTaskResource';
import type { UserNavigationGuardChange } from './userDraftNavigation';

interface OperationQuery { kind: MediaOperationKind | ''; state: MediaOperationState | ''; page: number; limit: number }
const pageSizes = [25, 50, 100];
const pollActiveOperations = (result: MediaOperationPage) => result.Items.some(mediaOperationIsActive);

function Identifier({ value }: { value: string }) {
  const abbreviated = value.length > 20 ? `${value.slice(0, 8)}\u2026${value.slice(-6)}` : value;
  return <Tooltip title={value} describeChild><Typography component="span" variant="caption" className="mono" tabIndex={0} style={{ overflowWrap: 'anywhere' }}>{abbreviated}</Typography></Tooltip>;
}

function OperationRow({ operation, onOpen }: { operation: MediaOperation; onOpen: () => void }) {
  return <Box component="li" data-operation-id={operation.Id} className="goby-media-op-row">
    <Box style={{ width: 48, height: 48, display: 'grid', placeItems: 'center', borderRadius: '14px', backgroundColor: colors.iconContainer, color: 'var(--acc)', alignSelf: 'start' }}><VideoSettingsRounded aria-hidden="true" /></Box>
    <Box style={{ minWidth: 0 }}>
      <Typography component="h3" variant="h4">{mediaOperationKindLabel(operation.Kind)}</Typography>
      <Stack spacing={0.5} style={{ marginTop: 6, color: 'var(--ink2)' }}>
        <Typography variant="caption">Item <Identifier value={operation.ItemId} /></Typography>
        <Typography variant="caption">Subtitle stream {operation.StreamIndex}</Typography>
        <Typography variant="caption">Operation <Identifier value={operation.Id} /></Typography>
      </Stack>
    </Box>
    <Stack spacing={1.25} className="goby-media-op-span" style={{ minWidth: 0, overflowWrap: 'anywhere' }}>
      <MediaOperationStatusChip operation={operation} />
      <MediaOperationProgress operation={operation} />
    </Stack>
    <Box component="dl" className="goby-media-op-dates">
      <Box><Typography component="dt" variant="caption" color="text.secondary">Created</Typography><Typography component="dd" variant="caption" style={{ margin: 0, whiteSpace: 'nowrap' }}><TaskTimestamp value={operation.CreatedAt} /></Typography></Box>
      <Box><Typography component="dt" variant="caption" color="text.secondary">Updated</Typography><Typography component="dd" variant="caption" style={{ margin: 0, whiteSpace: 'nowrap' }}><TaskTimestamp value={operation.UpdatedAt} /></Typography></Box>
    </Box>
    <Button size="small" onClick={onOpen} aria-label={`View media operation ${operation.Id}`} className="goby-media-op-span" style={{ justifySelf: 'end' }}>View operation</Button>
    {operation.CancelRequestedAt && mediaOperationIsActive(operation) && <Typography variant="body2" color="text.secondary" style={{ gridColumn: '1 / -1' }}>Cancellation requested. Waiting for the operation to stop.</Typography>}
    {operation.ErrorMessage && <Typography variant="body2" color={operation.State === 'failed' ? 'error.main' : 'text.secondary'} style={{ gridColumn: '1 / -1', whiteSpace: 'pre-wrap', overflowWrap: 'anywhere' }}>{operation.ErrorMessage}</Typography>}
  </Box>;
}

export function MediaOperationsPanel({ onNavigationGuardChange, onStatusChange }: { onNavigationGuardChange: UserNavigationGuardChange; onStatusChange?: (status: { message: string; active: boolean }) => void }) {
  const [query, setQuery] = useState<OperationQuery>({ kind: '', state: '', page: 0, limit: 25 });
  const [selected, setSelected] = useState<string>();
  const load = useCallback((signal: AbortSignal) => mediaOperationsApi.list({
    StartIndex: query.page * query.limit, Limit: query.limit,
    ...(query.kind ? { Kind: query.kind } : {}), ...(query.state ? { State: query.state } : {}),
  }, { signal }), [query]);
  const resource = useTaskResource({ key: `${query.kind}:${query.state}:${query.page}:${query.limit}`, load, poll: pollActiveOperations });
  const hasFilters = Boolean(query.kind || query.state);
  const hasActive = resource.data?.Items.some(mediaOperationIsActive) ?? false;
  const showToolbar = !resource.data || resource.data.TotalRecordCount > 0 || hasFilters;
  const statusMessage = resource.error != null ? 'Automatic updates stopped after a request error.' : !resource.data ? 'Loading media processing tasks...' : resource.paused ? 'Updates pause while this tab is hidden.' : hasActive ? 'Active operations update every 5 seconds.' : 'No active media processing tasks.';
  const statusActive = hasActive && !resource.paused && resource.error == null;

  useEffect(() => {
    onStatusChange?.({ message: statusMessage, active: statusActive });
  }, [onStatusChange, statusMessage, statusActive]);

  useEffect(() => {
    if (!resource.data) return;
    const lastPage = Math.max(0, Math.ceil(resource.data.TotalRecordCount / query.limit) - 1);
    if (query.page > lastPage) setQuery((current) => current === query ? { ...current, page: lastPage } : current);
  }, [resource.data, query]);

  function filterKind(kind: string) {
    if (kind === '' || mediaOperationKinds.includes(kind as MediaOperationKind)) setQuery((current) => ({ ...current, kind: kind as OperationQuery['kind'], page: 0 }));
  }
  function filterState(state: string) {
    if (state === '' || mediaOperationStates.includes(state as MediaOperationState)) setQuery((current) => ({ ...current, state: state as OperationQuery['state'], page: 0 }));
  }

  return <Stack spacing={2.5} aria-busy={resource.loading}>
    {showToolbar && <Stack direction={{ xs: 'column', md: 'row' }} className="goby-align-md-center-auto" style={{ gap: 12, flexWrap: 'wrap' }}>
      <Stack direction={{ xs: 'column', sm: 'row' }} className="goby-align-sm-center-auto" style={{ gap: 12, flex: 1, flexWrap: 'wrap' }}>
        <TextField select size="small" label="Operation kind" value={query.kind} onChange={(event) => filterKind(event.target.value)} slotProps={{ select: { displayEmpty: true }, inputLabel: { shrink: true } }} className="goby-minw-sm-190">
          <MenuItem value="">All kinds</MenuItem>{mediaOperationKinds.map((kind) => <MenuItem key={kind} value={kind}>{mediaOperationKindLabel(kind)}</MenuItem>)}
        </TextField>
        <TextField select size="small" label="Operation state" value={query.state} onChange={(event) => filterState(event.target.value)} slotProps={{ select: { displayEmpty: true }, inputLabel: { shrink: true } }} className="goby-minw-sm-180">
          <MenuItem value="">All states</MenuItem>{mediaOperationStates.map((state) => <MenuItem key={state} value={state}>{mediaOperationStateLabel(state)}</MenuItem>)}
        </TextField>
        <Button size="small" onClick={() => setQuery((current) => ({ ...current, kind: '', state: '', page: 0 }))} disabled={!hasFilters} style={{ alignSelf: 'flex-start' }}>Clear filters</Button>
      </Stack>
      <Button size="small" startIcon={<RefreshRounded />} onClick={resource.reload} disabled={resource.loading} className="goby-self-md-center">Refresh operations</Button>
    </Stack>}
    {resource.error != null && <ErrorNotice error={resource.error} retry={resource.reload} />}
    {!resource.data && resource.loading && <Stack role="status" aria-label="Loading media operations" spacing={2}><Skeleton variant="rounded" height={190} /><Skeleton variant="rounded" height={190} /></Stack>}
    {resource.data && <>
      {resource.loading && <LinearProgress aria-label="Refreshing media operations" />}
      {resource.data.Items.length === 0 ? <Paper component="section" variant="outlined" style={{ position: 'relative', display: 'flex', flexDirection: 'column', alignItems: 'center', gap: 12, paddingTop: 64, paddingBottom: 64, paddingLeft: 24, paddingRight: 24, borderStyle: 'dashed', borderColor: colors.outlineVariant, borderRadius: '20px', textAlign: 'center' }}>
        {!showToolbar && <Tooltip title="Refresh operations"><span style={{ position: 'absolute', top: 12, right: 12 }}><IconButton aria-label="Refresh operations" onClick={resource.reload} disabled={resource.loading}><RefreshRounded fontSize="small" /></IconButton></span></Tooltip>}
        <Box style={{ width: 56, height: 56, borderRadius: '50%', backgroundColor: colors.surface, color: 'var(--ink2)', display: 'grid', placeItems: 'center' }}><VideoSettingsRounded aria-hidden="true" style={{ fontSize: 28 }} /></Box>
        <Typography component="h3" variant="h3">{hasFilters ? 'No matching operations' : 'No media processing tasks'}</Typography>
        <Typography color="text.secondary" style={{ maxWidth: 420, textWrap: 'pretty' }}>{hasFilters ? 'Choose another kind or state, or clear the filters.' : 'Open a movie or episode in a library to start subtitle processing. Task progress and results will appear here.'}</Typography>
      </Paper> : <Paper component="ul" variant="outlined" aria-label="Media processing operations" style={{ padding: 0, margin: 0, listStyle: 'none', overflow: 'hidden' }}>
        {resource.data.Items.map((operation) => <OperationRow key={operation.Id} operation={operation} onOpen={() => setSelected(operation.Id)} />)}
      </Paper>}
      {resource.data.TotalRecordCount > 0 && <TablePagination component="div" count={resource.data.TotalRecordCount} page={Math.min(query.page, Math.max(0, Math.ceil(resource.data.TotalRecordCount / query.limit) - 1))} rowsPerPage={query.limit} rowsPerPageOptions={pageSizes} labelRowsPerPage="Operations per page" disabled={resource.loading}
        onPageChange={(_event, page) => setQuery((current) => ({ ...current, page }))}
        onRowsPerPageChange={(event) => { const limit = Number(event.target.value); if (pageSizes.includes(limit)) setQuery((current) => ({ ...current, limit, page: 0 })); }} />}
    </>}
    {selected && <MediaOperationDialog key={selected} operationId={selected} onClose={() => { setSelected(undefined); resource.reload(); }} onChanged={resource.reload} onNavigationGuardChange={onNavigationGuardChange} />}
  </Stack>;
}
