import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import type { ChangeEvent, FormEvent } from 'react';
import {
  AdminApiError,
  formatBitrate,
  formatBytes,
  formatDurationMs,
  LOCKABLE_METADATA_FIELDS,
} from '../api/adminClient';
import type {
  AdminClient,
  ArtworkSlot,
  CanonicalKind,
  CanonicalMetadata,
  CatalogItemDetail,
  CatalogMediaVersion,
  CatalogSearchItem,
  MergeItemsResponse,
  MetadataCandidate,
  MetadataDocument,
  MetadataFormat,
  SplitVersionResponse,
} from '../api/adminClient';
import { ConfirmDialog } from '../components/ConfirmDialog';
import { ItemArtworkManager } from '../components/ItemArtworkManager';
import { useToast } from '../components/ToastStack';
import { parseExternalIdsStrict } from '../lib/adminHelpers';

export interface MetadataPageProps {
  client: AdminClient;
  initialItemId?: number;
  onItemLoaded?: (itemId: number) => void;
  onUnauthorized: () => void;
}

const ITEM_KINDS: ReadonlyArray<CanonicalKind> = [
  'movie',
  'series',
  'season',
  'episode',
  'album',
  'track',
  'other',
];

const CODEC_FORMATS: ReadonlyArray<{ id: MetadataFormat; label: string; ext: string }> = [
  { id: 'goby', label: 'Goby Canonical JSON (goby.meta.v1)', ext: '.goby.json' },
  { id: 'emby_nfo', label: 'NFO XML Codec (emby_nfo)', ext: '.nfo' },
  { id: 'plex', label: 'Plex Metadata Codec (plex)', ext: '.plex.json' },
];

type PendingMetadataConfirm =
  | { kind: 'unlock_all'; itemId: number; lockedCount: number }
  | {
      kind: 'apply_match';
      itemId: number;
      candidate: MetadataCandidate;
      unlockAll: boolean;
      lockedCount: number;
    }
  | { kind: 'merge'; targetId: number; sourceIds: number[] }
  | { kind: 'split'; sourceItemId: number; versionId: number; title?: string }
  | { kind: 'delete_artwork'; itemId: number; slot: ArtworkSlot };

function listToCsv(values?: string[]): string {
  return (values ?? []).join(', ');
}

function csvToList(raw: string): string[] {
  return raw
    .split(',')
    .map((s) => s.trim())
    .filter((s) => s.length > 0);
}

function formatExternalIds(ids?: Record<string, string>): string {
  if (!ids) {
    return '';
  }
  return Object.entries(ids)
    .sort(([a], [b]) => a.localeCompare(b))
    .map(([k, v]) => `${k}=${v}`)
    .join('\n');
}

function parsePositiveIdList(raw: string): number[] | null {
  const parts = raw
    .split(/[\s,]+/)
    .map((s) => s.trim())
    .filter((s) => s.length > 0);
  if (parts.length === 0) {
    return null;
  }
  const seen = new Set<number>();
  const ids: number[] = [];
  for (const part of parts) {
    if (!/^\d+$/.test(part)) {
      return null;
    }
    const id = Number.parseInt(part, 10);
    if (!Number.isSafeInteger(id) || id <= 0) {
      return null;
    }
    if (!seen.has(id)) {
      seen.add(id);
      ids.push(id);
    }
  }
  return ids;
}

function formatConfidencePercent(confidence?: number): { label: string; badgeClass: string } | null {
  if (confidence === undefined || !Number.isFinite(confidence) || confidence <= 0) {
    return null;
  }
  const pct = confidence <= 1 ? Math.round(confidence * 100) : Math.round(confidence);
  const clamped = Math.max(0, Math.min(100, pct));
  const badgeClass =
    clamped >= 80 ? 'badge-ok' : clamped >= 50 ? 'badge-warn' : 'badge-neutral';
  return { label: `${clamped}% match`, badgeClass };
}

function describeMediaVersion(version: CatalogMediaVersion): {
  summary: string;
  filePath: string;
  sizeLabel: string;
} {
  const firstAsset = version.assets?.[0];
  if (!firstAsset) {
    return { summary: 'No probed media asset', filePath: '—', sizeLabel: '—' };
  }
  const video = firstAsset.streams?.find((s) => s.kind === 'video');
  const audio = firstAsset.streams?.find((s) => s.kind === 'audio');
  const parts: string[] = [];
  if (video?.width && video?.height) {
    parts.push(`${video.width}×${video.height}`);
  }
  if (video?.codec) {
    parts.push(video.codec.toUpperCase());
  }
  if (video?.bit_depth && video.bit_depth >= 10) {
    parts.push(`${video.bit_depth}-bit`);
  }
  if (video?.dv_profile) {
    parts.push(`DV P${video.dv_profile}`);
  } else if (
    video?.color_transfer &&
    /smpte2084|arib-std-b67|pq|hlg/i.test(video.color_transfer)
  ) {
    parts.push('HDR');
  }
  if (audio?.codec) {
    const ch = audio.channels ? ` ${audio.channels}ch` : '';
    parts.push(`${audio.codec.toUpperCase()}${ch}`);
  }
  if (firstAsset.container) {
    parts.push(firstAsset.container.toUpperCase());
  }
  if (firstAsset.bitrate_bps > 0) {
    parts.push(formatBitrate(firstAsset.bitrate_bps));
  }
  const assetCountSuffix =
    version.assets && version.assets.length > 1 ? ` (+${version.assets.length - 1} part)` : '';
  return {
    summary: (parts.join(' · ') || 'Media asset') + assetCountSuffix,
    filePath: firstAsset.rel_path || '—',
    sizeLabel: firstAsset.file_size > 0 ? formatBytes(firstAsset.file_size) : '—',
  };
}

export function MetadataPage({
  client,
  initialItemId,
  onItemLoaded,
  onUnauthorized,
}: MetadataPageProps) {
  const { pushToast } = useToast();
  const [itemIdInput, setItemIdInput] = useState(initialItemId ? String(initialItemId) : '');
  const [loadedDoc, setLoadedDoc] = useState<MetadataDocument | null>(null);
  const [loadedItemDetail, setLoadedItemDetail] = useState<CatalogItemDetail | null>(null);
  const [artworkBusySlot, setArtworkBusySlot] = useState<ArtworkSlot | null>(null);
  const [loading, setLoading] = useState(false);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [notice, setNotice] = useState<string | null>(null);

  // Inline catalog search bar
  const [searchQuery, setSearchQuery] = useState('');
  const [searchResults, setSearchResults] = useState<CatalogSearchItem[]>([]);
  const [searching, setSearching] = useState(false);
  const [hasSearched, setHasSearched] = useState(false);

  // Editable form state synced from loadedDoc
  const [kind, setKind] = useState<CanonicalKind>('movie');
  const [title, setTitle] = useState('');
  const [sortTitle, setSortTitle] = useState('');
  const [originalTitle, setOriginalTitle] = useState('');
  const [tagline, setTagline] = useState('');
  const [overview, setOverview] = useState('');
  const [releaseYear, setReleaseYear] = useState('');
  const [premiereDate, setPremiereDate] = useState('');
  const [parentalRating, setParentalRating] = useState('');
  const [communityRating, setCommunityRating] = useState('');
  const [genresCsv, setGenresCsv] = useState('');
  const [tagsCsv, setTagsCsv] = useState('');
  const [studiosCsv, setStudiosCsv] = useState('');
  const [externalIdsText, setExternalIdsText] = useState('');
  const [lockedFields, setLockedFields] = useState<string[]>([]);
  const [unlocking, setUnlocking] = useState(false);

  // Provider search & re-identification controls
  const [providers, setProviders] = useState<string[]>([]);
  const [reidProvider, setReidProvider] = useState('');
  const [reidQuery, setReidQuery] = useState('');
  const [reidYear, setReidYear] = useState('');
  const [reidKind, setReidKind] = useState<CanonicalKind | ''>('');
  const [reidLanguage, setReidLanguage] = useState('');
  const [reidUnlockAll, setReidUnlockAll] = useState(false);
  const [reidCandidates, setReidCandidates] = useState<MetadataCandidate[]>([]);
  const [brokenCandidatePosters, setBrokenCandidatePosters] = useState<Record<string, boolean>>({});
  const [reidSearching, setReidSearching] = useState(false);
  const [reidHasSearched, setReidHasSearched] = useState(false);
  const [reidApplyingKey, setReidApplyingKey] = useState<string | null>(null);

  // Import/export controls
  const [importFormat, setImportFormat] = useState<MetadataFormat>('goby');
  const [importPayload, setImportPayload] = useState('');
  const [importing, setImporting] = useState(false);
  const [exportFormat, setExportFormat] = useState<MetadataFormat>('goby');
  const [exportOutput, setExportOutput] = useState('');
  const [exportContentType, setExportContentType] = useState('');
  const [exporting, setExporting] = useState(false);

  // Identity graph merge & split controls
  const [mergeTargetId, setMergeTargetId] = useState('');
  const [mergeSourceIdsInput, setMergeSourceIdsInput] = useState('');
  const [mergeSourceTitles, setMergeSourceTitles] = useState<Record<number, string>>({});
  const [mergeSearchQuery, setMergeSearchQuery] = useState('');
  const [mergeSearchResults, setMergeSearchResults] = useState<CatalogSearchItem[]>([]);
  const [mergeSearching, setMergeSearching] = useState(false);
  const [mergeHasSearched, setMergeHasSearched] = useState(false);
  const [merging, setMerging] = useState(false);
  const [mergeResult, setMergeResult] = useState<MergeItemsResponse | null>(null);

  const [splitVersionSelect, setSplitVersionSelect] = useState('');
  const [splitVersionManual, setSplitVersionManual] = useState('');
  const [splitTitleInput, setSplitTitleInput] = useState('');
  const [splitting, setSplitting] = useState(false);
  const [splitResult, setSplitResult] = useState<SplitVersionResponse | null>(null);

  // Confirmation dialog state
  const [pendingConfirm, setPendingConfirm] = useState<PendingMetadataConfirm | null>(null);
  const lastDeepLinkedIdRef = useRef<number | undefined>(undefined);
  const requestSeqRef = useRef(0);

  useEffect(() => {
    let active = true;
    void client
      .listMetadataProviders()
      .then((res) => {
        if (active) {
          setProviders(res.providers ?? []);
        }
      })
      .catch((err: unknown) => {
        if (!active) {
          return;
        }
        if (err instanceof AdminApiError && err.status === 401) {
          onUnauthorized();
        }
      });
    return () => {
      active = false;
    };
  }, [client, onUnauthorized]);

  const hydrateEditor = useCallback((doc: MetadataDocument) => {
    setLoadedDoc(doc);
    setMergeTargetId(String(doc.item_id));
    const meta = doc.metadata;
    setKind((meta.kind as CanonicalKind) || 'movie');
    setTitle(meta.title ?? '');
    setSortTitle(meta.sort_title ?? '');
    setOriginalTitle(meta.original_title ?? '');
    setTagline(meta.tagline ?? '');
    setOverview(meta.overview ?? '');
    setReleaseYear(meta.release_year ? String(meta.release_year) : '');
    setPremiereDate(meta.premiere_date ?? '');
    setParentalRating(meta.parental_rating ?? '');
    setCommunityRating(
      meta.community_rating !== undefined && meta.community_rating !== 0
        ? String(meta.community_rating)
        : '',
    );
    setGenresCsv(listToCsv(meta.genres));
    setTagsCsv(listToCsv(meta.tags));
    setStudiosCsv(listToCsv(meta.studios));
    setExternalIdsText(formatExternalIds(meta.external_ids));
    setLockedFields(doc.locked_fields ?? []);
    setReidQuery(meta.title ?? '');
    setReidYear(meta.release_year ? String(meta.release_year) : '');
    setReidKind((meta.kind as CanonicalKind) || '');
  }, []);

  const loadItemById = useCallback(
    async (itemId: number, opts: { preserveMergeResult?: boolean } = {}) => {
      const reqId = ++requestSeqRef.current;
      setLoading(true);
      setError(null);
      setNotice(null);
      setArtworkBusySlot(null);
      // Reset per-item transient state immediately so Movie A's state can never leak into Movie B.
      setReidCandidates([]);
      setReidHasSearched(false);
      setReidQuery('');
      setReidYear('');
      setReidKind('');
      setBrokenCandidatePosters({});
      setReidApplyingKey(null);
      setImportPayload('');
      setExportOutput('');
      setExportContentType('');
      if (!opts.preserveMergeResult) {
        setMergeResult(null);
      }
      setSplitResult(null);
      setSplitVersionManual('');
      setSplitTitleInput('');

      try {
        const [metaSettled, detailSettled] = await Promise.allSettled([
          client.getItemMetadata(itemId),
          client.getCatalogItem(itemId),
        ]);

        if (reqId !== requestSeqRef.current) {
          return;
        }

        if (
          (metaSettled.status === 'rejected' &&
            metaSettled.reason instanceof AdminApiError &&
            metaSettled.reason.status === 401) ||
          (detailSettled.status === 'rejected' &&
            detailSettled.reason instanceof AdminApiError &&
            detailSettled.reason.status === 401)
        ) {
          onUnauthorized();
          return;
        }

        if (metaSettled.status === 'rejected') {
          throw metaSettled.reason;
        }

        const doc = metaSettled.value;
        hydrateEditor(doc);
        if (detailSettled.status === 'fulfilled') {
          const detail = detailSettled.value;
          setLoadedItemDetail(detail);
          const versions = detail.versions ?? [];
          if (versions.length > 0) {
            setSplitVersionSelect(String(versions[0].id));
          } else {
            setSplitVersionSelect('__manual__');
          }
        } else {
          setLoadedItemDetail(null);
          setSplitVersionSelect('__manual__');
        }
        onItemLoaded?.(doc.item_id);
        setNotice(`Loaded canonical metadata for item #${doc.item_id}.`);
      } catch (err: unknown) {
        if (reqId !== requestSeqRef.current) {
          return;
        }
        if (err instanceof AdminApiError && err.status === 401) {
          onUnauthorized();
          return;
        }
        const msg = err instanceof Error ? err.message : 'Failed to load item metadata.';
        setError(msg);
        pushToast('err', msg);
      } finally {
        if (reqId === requestSeqRef.current) {
          setLoading(false);
        }
      }
    },
    [client, hydrateEditor, onItemLoaded, onUnauthorized, pushToast],
  );

  // Auto-load item when navigated via deep-link #/metadata/<itemId>
  useEffect(() => {
    if (
      initialItemId !== undefined &&
      Number.isSafeInteger(initialItemId) &&
      initialItemId > 0 &&
      lastDeepLinkedIdRef.current !== initialItemId
    ) {
      lastDeepLinkedIdRef.current = initialItemId;
      setItemIdInput(String(initialItemId));
      void loadItemById(initialItemId);
    }
  }, [initialItemId, loadItemById]);

  function parseItemId(): number | null {
    const id = Number.parseInt(itemIdInput.trim(), 10);
    if (!Number.isSafeInteger(id) || id <= 0) {
      setError('Enter a valid positive integer item ID.');
      return null;
    }
    return id;
  }

  async function handleLoadItem(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    const itemId = parseItemId();
    if (itemId === null) {
      return;
    }
    lastDeepLinkedIdRef.current = itemId;
    await loadItemById(itemId);
  }

  async function handleSearchCatalog(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    const trimmed = searchQuery.trim();
    if (!trimmed) {
      setSearchResults([]);
      setHasSearched(false);
      return;
    }
    setSearching(true);
    setError(null);
    try {
      const res = await client.searchCatalog(trimmed, { limit: 20 });
      setSearchResults(res.items ?? []);
      setHasSearched(true);
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      const msg = err instanceof Error ? err.message : 'Failed to search catalog items.';
      setError(msg);
      pushToast('err', msg);
    } finally {
      setSearching(false);
    }
  }

  function handleSelectSearchItem(item: CatalogSearchItem) {
    setItemIdInput(String(item.id));
    lastDeepLinkedIdRef.current = item.id;
    void loadItemById(item.id);
  }

  function toggleLock(field: string) {
    setLockedFields((prev) =>
      prev.includes(field) ? prev.filter((f) => f !== field) : [...prev, field],
    );
  }

  async function executeUnlockFields(itemId: number, fields: string[], unlockAll: boolean) {
    setUnlocking(true);
    setError(null);
    setNotice(null);
    try {
      const updated = await client.unlockItemMetadataFields(itemId, {
        fields: unlockAll ? undefined : fields,
        unlock_all: unlockAll,
      });
      hydrateEditor(updated);
      setPendingConfirm(null);
      const msg = unlockAll
        ? `Unlocked all metadata fields for item #${updated.item_id}.`
        : `Unlocked ${fields.length} field(s) for item #${updated.item_id} (${updated.locked_fields.length} still locked).`;
      setNotice(msg);
      pushToast('ok', msg);
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      const msg = err instanceof Error ? err.message : 'Failed to unlock metadata fields.';
      setError(msg);
      pushToast('err', msg);
      setPendingConfirm(null);
    } finally {
      setUnlocking(false);
    }
  }

  const externalIdsValidation = useMemo(
    () => parseExternalIdsStrict(externalIdsText),
    [externalIdsText],
  );

  function handleUnlockFields(fields: string[], unlockAll: boolean) {
    if (!loadedDoc) {
      setError('Load a catalog item first before unlocking metadata fields.');
      return;
    }
    const itemId = loadedDoc.item_id;
    if (unlockAll) {
      setPendingConfirm({
        kind: 'unlock_all',
        itemId,
        lockedCount: loadedDoc.locked_fields.length,
      });
      return;
    }
    void executeUnlockFields(itemId, fields, false);
  }

  async function handleSearchProviders(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    const trimmed = reidQuery.trim();
    if (!trimmed) {
      setError('Enter a title or query to search metadata providers.');
      return;
    }
    let parsedYear: number | undefined;
    if (reidYear.trim()) {
      const y = Number.parseInt(reidYear.trim(), 10);
      if (!Number.isFinite(y) || y <= 0) {
        setError('Provider search year must be a positive integer.');
        return;
      }
      parsedYear = y;
    }
    setReidSearching(true);
    setError(null);
    setNotice(null);
    setBrokenCandidatePosters({});
    try {
      const res = await client.searchMetadataCandidates(trimmed, {
        kind: reidKind || undefined,
        year: parsedYear,
        provider: reidProvider || undefined,
        language: reidLanguage.trim() || undefined,
      });
      setReidCandidates(res.candidates ?? []);
      setReidHasSearched(true);
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      const msg = err instanceof Error ? err.message : 'Failed to search metadata providers.';
      setError(msg);
      pushToast('err', msg);
    } finally {
      setReidSearching(false);
    }
  }

  function handleRequestApplyCandidate(cand: MetadataCandidate) {
    if (!loadedDoc) {
      setError('Load a catalog item first before applying a provider match.');
      return;
    }
    const lockedCount = loadedDoc.locked_fields.length;
    if (reidUnlockAll || lockedCount > 0) {
      setPendingConfirm({
        kind: 'apply_match',
        itemId: loadedDoc.item_id,
        candidate: cand,
        unlockAll: reidUnlockAll,
        lockedCount,
      });
      return;
    }
    void executeApplyCandidate(loadedDoc.item_id, cand, false);
  }

  async function executeApplyCandidate(
    itemId: number,
    cand: MetadataCandidate,
    unlockAll: boolean,
  ) {
    const seqAtStart = requestSeqRef.current;
    const key = `${cand.provider}:${cand.external_id}`;
    setReidApplyingKey(key);
    setError(null);
    setNotice(null);
    try {
      const updated = await client.scrapeItemMetadata(itemId, {
        provider: cand.provider,
        external_id: cand.external_id,
        unlock_all: unlockAll,
      });
      if (seqAtStart !== requestSeqRef.current) {
        return;
      }
      hydrateEditor(updated);
      setPendingConfirm(null);
      // Refresh catalog detail so updated artwork/poster previews appear immediately.
      void client
        .getCatalogItem(updated.item_id)
        .then((det) => {
          if (seqAtStart !== requestSeqRef.current) {
            return;
          }
          setLoadedItemDetail(det);
        })
        .catch(() => {});
      const msg = `Applied match "${cand.title}" (${cand.provider}:${cand.external_id}) to item #${updated.item_id} (${updated.locked_fields.length} locked fields).`;
      setNotice(msg);
      pushToast('ok', msg);
    } catch (err: unknown) {
      if (seqAtStart !== requestSeqRef.current) {
        return;
      }
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      const msg = err instanceof Error ? err.message : 'Failed to apply metadata match.';
      setError(msg);
      pushToast('err', msg);
      setPendingConfirm(null);
    } finally {
      if (seqAtStart === requestSeqRef.current) {
        setReidApplyingKey(null);
      }
    }
  }

  async function handleSaveMetadata(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (!loadedDoc) {
      setError('Load a catalog item first before saving metadata.');
      return;
    }
    const itemId = loadedDoc.item_id;

    const parsedYear = releaseYear.trim() ? Number.parseInt(releaseYear.trim(), 10) : undefined;
    if (parsedYear !== undefined && (!Number.isFinite(parsedYear) || parsedYear < 0)) {
      setError('Release year must be a valid non-negative integer.');
      return;
    }
    const parsedRating = communityRating.trim()
      ? Number.parseFloat(communityRating.trim())
      : undefined;
    if (parsedRating !== undefined && !Number.isFinite(parsedRating)) {
      setError('Community rating must be a valid number.');
      return;
    }
    if (externalIdsValidation.errors.length > 0) {
      setError(`Invalid External IDs: ${externalIdsValidation.errors[0]}`);
      return;
    }

    const base = loadedDoc.metadata;
    const nextMeta: CanonicalMetadata = {
      ...base,
      format: 'goby.meta.v1',
      version: 1,
      kind,
      title: title.trim() || undefined,
      sort_title: sortTitle.trim() || undefined,
      original_title: originalTitle.trim() || undefined,
      tagline: tagline.trim() || undefined,
      overview: overview.trim() || undefined,
      release_year: parsedYear,
      premiere_date: premiereDate.trim() || undefined,
      parental_rating: parentalRating.trim() || undefined,
      community_rating: parsedRating,
      genres: csvToList(genresCsv),
      tags: csvToList(tagsCsv),
      studios: csvToList(studiosCsv),
      external_ids: externalIdsValidation.value,
    };

    setSaving(true);
    setError(null);
    setNotice(null);
    try {
      const updated = await client.updateItemMetadata(itemId, {
        metadata: nextMeta,
        lock_fields: lockedFields,
      });
      hydrateEditor(updated);
      const msg = `Saved goby.meta.v1 metadata for item #${updated.item_id} (${updated.locked_fields.length} locked fields).`;
      setNotice(msg);
      pushToast('ok', msg);
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      const msg = err instanceof Error ? err.message : 'Failed to save item metadata.';
      setError(msg);
      pushToast('err', msg);
    } finally {
      setSaving(false);
    }
  }

  async function handleImport(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (!loadedDoc) {
      setError('Load a catalog item first before importing metadata.');
      return;
    }
    const itemId = loadedDoc.item_id;
    if (!importPayload.trim()) {
      setError('Paste or upload a metadata payload to import.');
      return;
    }
    setImporting(true);
    setError(null);
    setNotice(null);
    try {
      const updated = await client.importItemMetadata(itemId, importFormat, importPayload);
      hydrateEditor(updated);
      const msg = `Imported ${importFormat} metadata into item #${updated.item_id} (preserving ${updated.locked_fields.length} locked fields).`;
      setNotice(msg);
      pushToast('ok', msg);
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      const msg = err instanceof Error ? err.message : 'Failed to import metadata.';
      setError(msg);
      pushToast('err', msg);
    } finally {
      setImporting(false);
    }
  }

  async function handleImportFile(event: ChangeEvent<HTMLInputElement>) {
    const file = event.target.files?.[0];
    if (!file) {
      return;
    }
    const text = await file.text();
    setImportPayload(text);
  }

  async function handleExport() {
    if (!loadedDoc) {
      setError('Load a catalog item first before exporting metadata.');
      return;
    }
    const itemId = loadedDoc.item_id;
    setExporting(true);
    setError(null);
    setNotice(null);
    try {
      const result = await client.exportItemMetadata(itemId, exportFormat);
      setExportOutput(result.body);
      setExportContentType(result.contentType);
      const msg = `Exported item #${itemId} as ${exportFormat}.`;
      setNotice(msg);
      pushToast('ok', msg);
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      const msg = err instanceof Error ? err.message : 'Failed to export metadata.';
      setError(msg);
      pushToast('err', msg);
    } finally {
      setExporting(false);
    }
  }

  function handleDownloadExport() {
    if (!exportOutput) {
      return;
    }
    const itemId = loadedDoc?.item_id ?? itemIdInput.trim();
    const spec = CODEC_FORMATS.find((f) => f.id === exportFormat);
    const filename = `item-${itemId}${spec?.ext ?? '.txt'}`;
    const blob = new Blob([exportOutput], { type: exportContentType || 'text/plain;charset=utf-8' });
    const url = URL.createObjectURL(blob);
    const link = document.createElement('a');
    link.href = url;
    link.download = filename;
    document.body.appendChild(link);
    link.click();
    link.remove();
    URL.revokeObjectURL(url);
  }

  // Merge catalog search + chip helpers
  const parsedMergeSourceIds = useMemo(
    () => parsePositiveIdList(mergeSourceIdsInput) ?? [],
    [mergeSourceIdsInput],
  );

  async function handleMergeSearch(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    const trimmed = mergeSearchQuery.trim();
    if (!trimmed) {
      setMergeSearchResults([]);
      setMergeHasSearched(false);
      return;
    }
    setMergeSearching(true);
    setError(null);
    try {
      const res = await client.searchCatalog(trimmed, { limit: 12 });
      setMergeSearchResults(res.items ?? []);
      setMergeHasSearched(true);
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      const msg = err instanceof Error ? err.message : 'Failed to search items to merge.';
      setError(msg);
      pushToast('err', msg);
    } finally {
      setMergeSearching(false);
    }
  }

  function handleAddMergeSourceItem(item: CatalogSearchItem) {
    setMergeSourceTitles((prev) => ({ ...prev, [item.id]: item.title }));
    const current = parsePositiveIdList(mergeSourceIdsInput) ?? [];
    if (!current.includes(item.id)) {
      setMergeSourceIdsInput([...current, item.id].join(', '));
    }
  }

  function handleRemoveMergeSourceId(idToRemove: number) {
    const current = parsePositiveIdList(mergeSourceIdsInput) ?? [];
    const next = current.filter((id) => id !== idToRemove);
    setMergeSourceIdsInput(next.join(', '));
  }

  function handleRequestMerge(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    setError(null);
    setNotice(null);

    const rawTarget =
      mergeTargetId.trim() || (loadedDoc ? String(loadedDoc.item_id) : itemIdInput.trim());
    const targetId = /^\d+$/.test(rawTarget) ? Number.parseInt(rawTarget, 10) : NaN;
    if (!Number.isSafeInteger(targetId) || targetId <= 0) {
      setError('Enter a valid positive integer target item ID for merge.');
      return;
    }

    const sourceIds = parsePositiveIdList(mergeSourceIdsInput);
    if (!sourceIds || sourceIds.length === 0) {
      setError('Select or enter one or more positive integer source item IDs to merge.');
      return;
    }
    if (sourceIds.includes(targetId)) {
      setError(`Target item #${targetId} cannot also appear in source item IDs.`);
      return;
    }

    setPendingConfirm({ kind: 'merge', targetId, sourceIds });
  }

  async function executeMerge(targetId: number, sourceIds: number[]) {
    setMerging(true);
    setError(null);
    setNotice(null);
    try {
      const res = await client.mergeItems({
        target_item_id: targetId,
        source_item_ids: sourceIds,
      });
      setMergeResult(res);
      setPendingConfirm(null);
      setMergeSourceIdsInput('');
      const msg = `Merged ${res.merged_source_ids.length} source item(s) into #${res.target_item_id}: moved ${res.moved_versions} version(s), merged ${res.merged_playstates} playstate(s).`;
      setNotice(msg);
      pushToast('ok', msg);
      if (loadedDoc?.item_id === res.target_item_id) {
        void loadItemById(res.target_item_id, { preserveMergeResult: true });
      }
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      const msg = err instanceof Error ? err.message : 'Failed to merge catalog items.';
      setError(msg);
      pushToast('err', msg);
      setPendingConfirm(null);
    } finally {
      setMerging(false);
    }
  }

  const loadedVersions = loadedItemDetail?.versions ?? [];
  const effectiveSplitVersionRaw =
    loadedVersions.length > 0 && splitVersionSelect !== '__manual__'
      ? splitVersionSelect
      : splitVersionManual;

  function handleRequestSplitVersion(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    setError(null);
    setNotice(null);

    if (!loadedDoc) {
      setError('Load a catalog item first before splitting a media version.');
      return;
    }
    const sourceItemId = loadedDoc.item_id;
    const rawVersion = effectiveSplitVersionRaw.trim();
    const versionId = /^\d+$/.test(rawVersion) ? Number.parseInt(rawVersion, 10) : NaN;
    if (!Number.isSafeInteger(versionId) || versionId <= 0) {
      setError('Select a media version or enter a valid positive integer version ID to split.');
      return;
    }

    setPendingConfirm({
      kind: 'split',
      sourceItemId,
      versionId,
      title: splitTitleInput.trim() || undefined,
    });
  }

  async function executeSplitVersion(sourceItemId: number, versionId: number, newTitle?: string) {
    const seqAtStart = requestSeqRef.current;
    setSplitting(true);
    setError(null);
    setNotice(null);
    try {
      const res = await client.splitVersion(sourceItemId, {
        version_id: versionId,
        title: newTitle,
      });
      setSplitResult(res);
      setPendingConfirm(null);
      setSplitVersionManual('');
      setSplitTitleInput('');
      const msg = `Split version #${res.moved_version_id} off item #${res.source_item_id} into new item #${res.new_item_id} (${res.copied_playstates} playstate(s) copied).`;
      setNotice(msg);
      pushToast('ok', msg);
      if (loadedDoc?.item_id === sourceItemId) {
        void client
          .getCatalogItem(sourceItemId)
          .then((det) => {
            if (seqAtStart !== requestSeqRef.current) {
              return;
            }
            setLoadedItemDetail(det);
            const remaining = det.versions ?? [];
            setSplitVersionSelect(remaining.length > 0 ? String(remaining[0].id) : '__manual__');
          })
          .catch(() => {});
      }
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      const msg = err instanceof Error ? err.message : 'Failed to split media version.';
      setError(msg);
      pushToast('err', msg);
      setPendingConfirm(null);
    } finally {
      setSplitting(false);
    }
  }

  async function executeUploadArtwork(itemId: number, slot: ArtworkSlot, file: File) {
    const seqAtStart = requestSeqRef.current;
    setArtworkBusySlot(slot);
    setError(null);
    setNotice(null);
    try {
      const updated = await client.uploadItemArtwork(itemId, slot, file);
      if (seqAtStart !== requestSeqRef.current) {
        return;
      }
      hydrateEditor(updated);
      try {
        const det = await client.getCatalogItem(updated.item_id);
        if (seqAtStart === requestSeqRef.current) {
          setLoadedItemDetail(det);
        }
      } catch {
        // Keep metadata state even if catalog detail refresh fails transiently.
      }
      const msg = `Uploaded custom ${slot} artwork for item #${updated.item_id} (artwork field locked).`;
      setNotice(msg);
      pushToast('ok', msg);
    } catch (err: unknown) {
      if (seqAtStart !== requestSeqRef.current) {
        return;
      }
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      const msg = err instanceof Error ? err.message : `Failed to upload ${slot} artwork.`;
      setError(msg);
      pushToast('err', msg);
    } finally {
      if (seqAtStart === requestSeqRef.current) {
        setArtworkBusySlot(null);
      }
    }
  }

  async function executeDeleteArtwork(itemId: number, slot: ArtworkSlot) {
    const seqAtStart = requestSeqRef.current;
    setArtworkBusySlot(slot);
    setError(null);
    setNotice(null);
    try {
      const updated = await client.deleteItemArtwork(itemId, slot);
      if (seqAtStart !== requestSeqRef.current) {
        return;
      }
      hydrateEditor(updated);
      setPendingConfirm(null);
      try {
        const det = await client.getCatalogItem(updated.item_id);
        if (seqAtStart === requestSeqRef.current) {
          setLoadedItemDetail(det);
        }
      } catch {
        // Ignore transient detail refresh errors.
      }
      const msg = `Removed ${slot} artwork from item #${updated.item_id}.`;
      setNotice(msg);
      pushToast('ok', msg);
    } catch (err: unknown) {
      if (seqAtStart !== requestSeqRef.current) {
        return;
      }
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      const msg = err instanceof Error ? err.message : `Failed to remove ${slot} artwork.`;
      setError(msg);
      pushToast('err', msg);
      setPendingConfirm(null);
    } finally {
      if (seqAtStart === requestSeqRef.current) {
        setArtworkBusySlot(null);
      }
    }
  }

  const posterUrl = loadedItemDetail?.poster_url || loadedItemDetail?.artwork_urls?.poster;
  const backdropUrl = loadedItemDetail?.backdrop_url || loadedItemDetail?.artwork_urls?.backdrop;
  const artworkLocked = Boolean(
    loadedDoc?.locked_fields.some((f) => f.trim().toLowerCase() === 'artwork'),
  );
  const confirmBusy =
    unlocking || merging || splitting || reidApplyingKey !== null || artworkBusySlot !== null;
  const itemIdInputDiffers =
    loadedDoc !== null && itemIdInput.trim() !== String(loadedDoc.item_id);

  return (
    <section className="page">
      <header className="page-header">
        <div>
          <h1 className="page-title">Canonical Metadata (goby.meta.v1)</h1>
          <p className="page-subtitle">
            Inspect, edit, field-lock, re-identify, and import/export item metadata using the <code>goby</code>, <code>emby_nfo</code>, and <code>plex</code> codecs.
          </p>
        </div>
      </header>

      {error && <div className="alert alert-err" role="alert">{error}</div>}
      {notice && <div className="alert alert-ok" role="status">{notice}</div>}

      <div className="panel">
        <div className="panel-header">
          <div>
            <h2 className="panel-title">Locate Catalog Item</h2>
            <p className="panel-subtitle">
              Search by title via <code>GET /api/v1/search</code> or load directly by numeric Catalog Item ID (supports deep-link <code>#/metadata/&lt;id&gt;</code>).
            </p>
          </div>
        </div>

        <form className="inline-form" onSubmit={handleSearchCatalog}>
          <div className="field field-grow">
            <label htmlFor="meta-search-query">Search Catalog Item</label>
            <input
              id="meta-search-query"
              type="text"
              placeholder="Search by movie, series, or episode title..."
              value={searchQuery}
              onChange={(e) => setSearchQuery(e.target.value)}
            />
          </div>
          <button type="submit" className="btn btn-primary" disabled={searching || !searchQuery.trim()}>
            {searching ? 'Searching...' : 'Search'}
          </button>
          {(searchQuery || hasSearched) && (
            <button
              type="button"
              className="btn btn-ghost"
              onClick={() => {
                setSearchQuery('');
                setSearchResults([]);
                setHasSearched(false);
              }}
            >
              Clear
            </button>
          )}
        </form>

        {hasSearched && (
          searchResults.length === 0 ? (
            <div className="muted-mono">No catalog items matched &ldquo;{searchQuery.trim()}&rdquo;.</div>
          ) : (
            <div className="search-results-list" role="list">
              {searchResults.map((item) => (
                <button
                  key={item.id}
                  type="button"
                  className={`search-result-item${loadedDoc?.item_id === item.id ? ' is-selected' : ''}`}
                  onClick={() => handleSelectSearchItem(item)}
                >
                  <span className="search-result-title">{item.title}</span>
                  <span className="search-result-meta">
                    <span className="badge badge-acc">{item.kind}</span>
                    {item.release_year ? <span className="muted-mono">{item.release_year}</span> : null}
                    <span className="muted-mono">#{item.id}</span>
                  </span>
                </button>
              ))}
            </div>
          )
        )}

        <form className="inline-form" onSubmit={handleLoadItem}>
          <div className="field">
            <label htmlFor="meta-item-id">Catalog Item ID</label>
            <input
              id="meta-item-id"
              type="number"
              min={1}
              step={1}
              placeholder="Enter item ID"
              value={itemIdInput}
              onChange={(e) => setItemIdInput(e.target.value)}
              required
            />
          </div>
          <button
            type="submit"
            className="btn btn-primary"
            disabled={loading || !itemIdInput.trim()}
          >
            {loading ? 'Loading...' : 'Load Metadata'}
          </button>
          {loadedDoc && (
            <span className="muted-mono">
              Loaded item #{loadedDoc.item_id} · schema {loadedDoc.metadata.format || 'goby.meta.v1'} v{loadedDoc.metadata.version || 1}
            </span>
          )}
        </form>

        {itemIdInputDiffers && loadedDoc && (
          <div className="alert alert-warn" role="status">
            Catalog Item ID input (<code>{itemIdInput.trim() || 'blank'}</code>) differs from
            currently loaded item <code>#{loadedDoc.item_id}</code>. Click{' '}
            <strong>Load Metadata</strong> to switch items; all edits below still target loaded
            item <code>#{loadedDoc.item_id}</code>.
          </div>
        )}
      </div>

      {!loadedDoc && (
        <div className="panel" role="status">
          <div className="empty-state">
            No catalog item loaded yet. Search by title or enter a Catalog Item ID above and click{' '}
            <strong>Load Metadata</strong> to edit canonical fields, re-identify against providers,
            import/export codecs, or split attached versions.
          </div>
        </div>
      )}

      {loadedDoc && (
        <div className="panel">
          <div className="panel-header">
            <div>
              <h2 className="panel-title">
                Item Artwork &amp; Attached Media Versions ({loadedVersions.length})
              </h2>
              <p className="panel-subtitle">
                Live catalog snapshot from <code>GET /api/v1/items/{loadedDoc.item_id}</code>
              </p>
            </div>
          </div>

          <div className="item-preview-card">
            <ItemArtworkManager
              itemId={loadedDoc.item_id}
              itemTitle={loadedDoc.metadata.title || loadedItemDetail?.title || `Item #${loadedDoc.item_id}`}
              posterUrl={posterUrl}
              backdropUrl={backdropUrl}
              artworkMap={loadedDoc.metadata.artwork}
              artworkLocked={artworkLocked}
              busySlot={artworkBusySlot}
              onUpload={(slot, file) => void executeUploadArtwork(loadedDoc.item_id, slot, file)}
              onRequestDelete={(slot) =>
                setPendingConfirm({
                  kind: 'delete_artwork',
                  itemId: loadedDoc.item_id,
                  slot,
                })
              }
              onValidationError={(msg) => {
                setError(msg);
                pushToast('err', msg);
              }}
            />

            <div className="item-preview-meta">
              <div className="item-preview-heading">
                <strong>{loadedDoc.metadata.title || loadedItemDetail?.title || `Item #${loadedDoc.item_id}`}</strong>
                <span className="badge badge-acc">{loadedDoc.metadata.kind || loadedItemDetail?.kind || 'other'}</span>
                {(loadedDoc.metadata.release_year || loadedItemDetail?.release_year) && (
                  <span className="muted-mono">
                    {loadedDoc.metadata.release_year || loadedItemDetail?.release_year}
                  </span>
                )}
                {loadedItemDetail?.library_id ? (
                  <span className="badge badge-neutral">Library #{loadedItemDetail.library_id}</span>
                ) : null}
                {loadedItemDetail?.duration_ms ? (
                  <span className="muted-mono">{formatDurationMs(loadedItemDetail.duration_ms)}</span>
                ) : null}
              </div>

              {loadedVersions.length === 0 ? (
                <div className="muted-mono">
                  {loadedItemDetail
                    ? 'No media versions attached to this item (container/series or unlinked entry).'
                    : 'Catalog item detail unavailable for this ID.'}
                </div>
              ) : (
                <div className="table-wrap">
                  <table className="data-table">
                    <thead>
                      <tr>
                        <th>Version ID</th>
                        <th>Label</th>
                        <th>Streams &amp; Container</th>
                        <th>File Path</th>
                        <th>Size</th>
                      </tr>
                    </thead>
                    <tbody>
                      {loadedVersions.map((ver) => {
                        const info = describeMediaVersion(ver);
                        return (
                          <tr key={ver.id}>
                            <td className="mono">#{ver.id}</td>
                            <td>
                              <strong>{ver.label || 'Default'}</strong>
                              {ver.is_default && <span className="badge badge-ok">default</span>}
                            </td>
                            <td className="mono">{info.summary}</td>
                            <td className="mono">{info.filePath}</td>
                            <td className="mono">{info.sizeLabel}</td>
                          </tr>
                        );
                      })}
                    </tbody>
                  </table>
                </div>
              )}
            </div>
          </div>
        </div>
      )}

      {loadedDoc && (
        <>
          <div className="panel">
            <div className="panel-header">
              <div>
                <h2 className="panel-title">Canonical Fields &amp; Lock Controls</h2>
                <p className="panel-subtitle">
                  Editing item <code>#{loadedDoc.item_id}</code>. Locked fields are preserved verbatim whenever sidecars or external codecs are imported.
                </p>
              </div>
            </div>

        <form className="form-grid" onSubmit={handleSaveMetadata}>
          <div className="field">
            <label htmlFor="meta-kind">Kind</label>
            <select
              id="meta-kind"
              value={kind}
              onChange={(e) => setKind(e.target.value as CanonicalKind)}
            >
              {ITEM_KINDS.map((k) => (
                <option key={k} value={k}>
                  {k}
                </option>
              ))}
            </select>
          </div>

          <div className="field">
            <label htmlFor="meta-title">Title</label>
            <input
              id="meta-title"
              type="text"
              value={title}
              onChange={(e) => setTitle(e.target.value)}
            />
          </div>

          <div className="field">
            <label htmlFor="meta-sort-title">Sort Title</label>
            <input
              id="meta-sort-title"
              type="text"
              value={sortTitle}
              onChange={(e) => setSortTitle(e.target.value)}
            />
          </div>

          <div className="field">
            <label htmlFor="meta-original-title">Original Title</label>
            <input
              id="meta-original-title"
              type="text"
              value={originalTitle}
              onChange={(e) => setOriginalTitle(e.target.value)}
            />
          </div>

          <div className="field">
            <label htmlFor="meta-release-year">Release Year</label>
            <input
              id="meta-release-year"
              type="number"
              min={0}
              step={1}
              value={releaseYear}
              onChange={(e) => setReleaseYear(e.target.value)}
            />
          </div>

          <div className="field">
            <label htmlFor="meta-premiere-date">Premiere Date (YYYY-MM-DD)</label>
            <input
              id="meta-premiere-date"
              type="text"
              placeholder="2024-05-10"
              value={premiereDate}
              onChange={(e) => setPremiereDate(e.target.value)}
            />
          </div>

          <div className="field">
            <label htmlFor="meta-parental">Parental Rating</label>
            <input
              id="meta-parental"
              type="text"
              placeholder="PG-13"
              value={parentalRating}
              onChange={(e) => setParentalRating(e.target.value)}
            />
          </div>

          <div className="field">
            <label htmlFor="meta-community-rating">Community Rating</label>
            <input
              id="meta-community-rating"
              type="number"
              step="0.1"
              min={0}
              max={10}
              value={communityRating}
              onChange={(e) => setCommunityRating(e.target.value)}
            />
          </div>

          <div className="field field-wide">
            <label htmlFor="meta-tagline">Tagline</label>
            <input
              id="meta-tagline"
              type="text"
              value={tagline}
              onChange={(e) => setTagline(e.target.value)}
            />
          </div>

          <div className="field field-wide">
            <label htmlFor="meta-overview">Overview</label>
            <textarea
              id="meta-overview"
              rows={4}
              value={overview}
              onChange={(e) => setOverview(e.target.value)}
            />
          </div>

          <div className="field">
            <label htmlFor="meta-genres">Genres (comma-separated)</label>
            <input
              id="meta-genres"
              type="text"
              value={genresCsv}
              onChange={(e) => setGenresCsv(e.target.value)}
            />
          </div>

          <div className="field">
            <label htmlFor="meta-tags">Tags (comma-separated)</label>
            <input
              id="meta-tags"
              type="text"
              value={tagsCsv}
              onChange={(e) => setTagsCsv(e.target.value)}
            />
          </div>

          <div className="field">
            <label htmlFor="meta-studios">Studios (comma-separated)</label>
            <input
              id="meta-studios"
              type="text"
              value={studiosCsv}
              onChange={(e) => setStudiosCsv(e.target.value)}
            />
          </div>

          <div className="field">
            <label htmlFor="meta-external-ids">External IDs (one key=value per line)</label>
            <textarea
              id="meta-external-ids"
              rows={3}
              placeholder={'tmdb=12345\nimdb=tt0133093'}
              value={externalIdsText}
              aria-invalid={externalIdsValidation.errors.length > 0 ? 'true' : undefined}
              onChange={(e) => setExternalIdsText(e.target.value)}
            />
            {externalIdsValidation.errors.length > 0 && (
              <div className="field-error" role="alert">
                {externalIdsValidation.errors[0]}
                {externalIdsValidation.errors.length > 1
                  ? ` (+${externalIdsValidation.errors.length - 1} more)`
                  : ''}
              </div>
            )}
          </div>

          <div className="field field-wide">
            <div className="picker-header">
              <span className="field-group-label">Locked Fields ({lockedFields.length})</span>
              {loadedDoc && loadedDoc.locked_fields.length > 0 && (() => {
                const deselected = loadedDoc.locked_fields.filter(
                  (f) => !lockedFields.includes(f),
                );
                return (
                  <div className="action-row">
                    {deselected.length > 0 && (
                      <button
                        type="button"
                        className="btn btn-ghost btn-sm"
                        disabled={unlocking}
                        onClick={() => handleUnlockFields(deselected, false)}
                      >
                        {unlocking ? 'Unlocking...' : `Unlock Selected (${deselected.length})`}
                      </button>
                    )}
                    <button
                      type="button"
                      className="btn btn-danger btn-sm"
                      disabled={unlocking}
                      onClick={() => handleUnlockFields([], true)}
                    >
                      {unlocking ? 'Unlocking...' : 'Unlock All Fields'}
                    </button>
                  </div>
                );
              })()}
            </div>
            <div className="lock-grid">
              {LOCKABLE_METADATA_FIELDS.map((fieldName) => {
                const isLocked = lockedFields.includes(fieldName);
                return (
                  <button
                    key={fieldName}
                    type="button"
                    className={`lock-chip${isLocked ? ' is-locked' : ''}`}
                    aria-pressed={isLocked}
                    onClick={() => toggleLock(fieldName)}
                  >
                    <span>{isLocked ? 'Locked' : 'Open'}</span>
                    <code>{fieldName}</code>
                  </button>
                );
              })}
            </div>
          </div>

          <div className="form-actions field-wide">
            <button
              type="submit"
              className="btn btn-primary"
              disabled={saving || externalIdsValidation.errors.length > 0}
            >
              {saving ? 'Saving...' : 'Save Canonical Metadata'}
            </button>
          </div>
        </form>
      </div>

      <div className="panel">
        <div className="panel-header">
          <div>
            <h2 className="panel-title">Search &amp; Re-Identify</h2>
            <p className="panel-subtitle">
              Query registered built-in or HTTP metadata providers via{' '}
              <code>GET /admin/v1/metadata/search</code> and apply a match to item{' '}
              <code>#{loadedDoc?.item_id ?? (itemIdInput.trim() || '?')}</code> via{' '}
              <code>POST /admin/v1/items/&#123;itemId&#125;/metadata/scrape</code>.
            </p>
          </div>
        </div>

        <form className="inline-form" onSubmit={handleSearchProviders}>
          <div className="field field-grow">
            <label htmlFor="reid-query">Provider Search Query</label>
            <input
              id="reid-query"
              type="text"
              placeholder="Title to search across metadata providers..."
              value={reidQuery}
              onChange={(e) => setReidQuery(e.target.value)}
            />
          </div>

          <div className="field">
            <label htmlFor="reid-provider">Provider</label>
            <select
              id="reid-provider"
              value={reidProvider}
              onChange={(e) => setReidProvider(e.target.value)}
            >
              <option value="">All providers ({providers.length})</option>
              {providers.map((name) => (
                <option key={name} value={name}>
                  {name}
                </option>
              ))}
            </select>
          </div>

          <div className="field">
            <label htmlFor="reid-kind">Kind</label>
            <select
              id="reid-kind"
              value={reidKind}
              onChange={(e) => setReidKind(e.target.value as CanonicalKind | '')}
            >
              <option value="">Any kind</option>
              {ITEM_KINDS.map((k) => (
                <option key={k} value={k}>
                  {k}
                </option>
              ))}
            </select>
          </div>

          <div className="field">
            <label htmlFor="reid-year">Year</label>
            <input
              id="reid-year"
              type="number"
              min={1888}
              step={1}
              placeholder="2024"
              value={reidYear}
              onChange={(e) => setReidYear(e.target.value)}
            />
          </div>

          <div className="field">
            <label htmlFor="reid-language">Language</label>
            <input
              id="reid-language"
              type="text"
              placeholder="en-US, zh-CN"
              value={reidLanguage}
              onChange={(e) => setReidLanguage(e.target.value)}
            />
          </div>

          <button
            type="submit"
            className="btn btn-primary"
            disabled={reidSearching || !reidQuery.trim()}
          >
            {reidSearching ? 'Searching...' : 'Search'}
          </button>
        </form>

        <div className="checkbox-group">
          <label className="checkbox-row">
            <input
              type="checkbox"
              checked={reidUnlockAll}
              onChange={(e) => setReidUnlockAll(e.target.checked)}
            />
            <span>Unlock all locked fields before applying match</span>
          </label>
        </div>

        {reidHasSearched && (
          reidCandidates.length === 0 ? (
            <div className="muted-mono">
              No provider candidates matched &ldquo;{reidQuery.trim()}&rdquo;.
            </div>
          ) : (
            <div className="search-results-list candidate-results-list" role="list">
              {reidCandidates.map((cand) => {
                const candKey = `${cand.provider}:${cand.external_id}`;
                const applying = reidApplyingKey === candKey;
                const confidence = formatConfidencePercent(cand.confidence);
                const showPoster = Boolean(cand.poster_url && !brokenCandidatePosters[candKey]);
                return (
                  <div key={candKey} className="search-result-item candidate-row" role="listitem">
                    {showPoster ? (
                      <img
                        src={cand.poster_url}
                        alt=""
                        className="candidate-poster"
                        loading="lazy"
                        onError={() =>
                          setBrokenCandidatePosters((prev) => ({ ...prev, [candKey]: true }))
                        }
                      />
                    ) : (
                      <div className="poster-placeholder candidate-poster" aria-hidden="true">
                        —
                      </div>
                    )}
                    <div className="candidate-body">
                      <div className="search-result-title">
                        {cand.title}
                        {cand.original_title && cand.original_title !== cand.title ? (
                          <span className="muted-mono"> ({cand.original_title})</span>
                        ) : null}
                      </div>
                      {cand.overview && (
                        <div className="muted-mono candidate-overview">
                          {cand.overview.length > 180
                            ? `${cand.overview.slice(0, 180)}...`
                            : cand.overview}
                        </div>
                      )}
                    </div>
                    <div className="search-result-meta candidate-actions">
                      <span className="badge badge-acc">{cand.provider}</span>
                      {cand.kind ? <span className="badge badge-neutral">{cand.kind}</span> : null}
                      {cand.year ? <span className="muted-mono">{cand.year}</span> : null}
                      {confidence && (
                        <span className={`badge ${confidence.badgeClass}`}>{confidence.label}</span>
                      )}
                      <span className="muted-mono">{cand.external_id}</span>
                      <button
                        type="button"
                        className="btn btn-primary btn-sm"
                        disabled={reidApplyingKey !== null}
                        onClick={() => handleRequestApplyCandidate(cand)}
                      >
                        {applying ? 'Applying...' : 'Apply Match'}
                      </button>
                    </div>
                  </div>
                );
              })}
            </div>
          )
        )}
      </div>

      <div className="split-grid">
        <div className="panel">
          <div className="panel-header">
            <div>
              <h2 className="panel-title">Import via Codec</h2>
              <p className="panel-subtitle">
                <code>POST /admin/v1/items/&#123;id&#125;/metadata/import?format=...</code>
              </p>
            </div>
          </div>

          <form className="form-stack" onSubmit={handleImport}>
            <div className="field">
              <label htmlFor="import-format">Source Format</label>
              <select
                id="import-format"
                value={importFormat}
                onChange={(e) => setImportFormat(e.target.value as MetadataFormat)}
              >
                {CODEC_FORMATS.map((fmt) => (
                  <option key={fmt.id} value={fmt.id}>
                    {fmt.label}
                  </option>
                ))}
              </select>
            </div>

            <div className="field">
              <label htmlFor="import-file">Load from file (optional)</label>
              <input
                id="import-file"
                type="file"
                accept=".json,.nfo,.xml,.txt"
                onChange={(e) => void handleImportFile(e)}
              />
            </div>

            <div className="field">
              <label htmlFor="import-payload">Payload</label>
              <textarea
                id="import-payload"
                rows={8}
                className="mono"
                placeholder="Paste goby.meta.v1 JSON, NFO XML, or Plex JSON..."
                value={importPayload}
                onChange={(e) => setImportPayload(e.target.value)}
              />
            </div>

            <button type="submit" className="btn btn-primary" disabled={importing}>
              {importing ? 'Importing...' : `Import (${importFormat})`}
            </button>
          </form>
        </div>

        <div className="panel">
          <div className="panel-header">
            <div>
              <h2 className="panel-title">Export via Codec</h2>
              <p className="panel-subtitle">
                <code>GET /admin/v1/items/&#123;id&#125;/metadata/export?format=...</code>
              </p>
            </div>
          </div>

          <div className="form-stack">
            <div className="field">
              <label htmlFor="export-format">Target Format</label>
              <select
                id="export-format"
                value={exportFormat}
                onChange={(e) => setExportFormat(e.target.value as MetadataFormat)}
              >
                {CODEC_FORMATS.map((fmt) => (
                  <option key={fmt.id} value={fmt.id}>
                    {fmt.label}
                  </option>
                ))}
              </select>
            </div>

            <div className="action-row">
              <button
                type="button"
                className="btn btn-primary"
                onClick={() => void handleExport()}
                disabled={exporting}
              >
                {exporting ? 'Exporting...' : `Export (${exportFormat})`}
              </button>
              <button
                type="button"
                className="btn btn-ghost"
                disabled={!exportOutput}
                onClick={handleDownloadExport}
              >
                Download File
              </button>
            </div>

            {exportContentType && (
              <div className="muted-mono">Content-Type: {exportContentType}</div>
            )}

            <pre className="code-viewer code-viewer-sm">
              {exportOutput || 'Select a format and click Export to preview encoded output.'}
            </pre>
          </div>
        </div>
      </div>
        </>
      )}

      <div className="panel">
        <div className="panel-header">
          <div>
            <h2 className="panel-title">Identity Graph — Merge &amp; Split</h2>
            <p className="panel-subtitle">
              Transactionally merge duplicate items via <code>POST /admin/v1/items/merge</code> or split a multi-version asset via <code>POST /admin/v1/items/&#123;itemId&#125;/split</code> without losing user playstates.
            </p>
          </div>
        </div>

        <div className="split-grid">
          <div className="subpanel">
            <div>
              <h3 className="subpanel-title">Merge Duplicate Items</h3>
              <p className="panel-subtitle">
                Moves versions, playstates, collections, and external IDs from source items into one target item of the same library and kind.
              </p>
            </div>

            <form className="inline-form" onSubmit={handleMergeSearch}>
              <div className="field field-grow">
                <label htmlFor="merge-search-query">Find Source Items to Add</label>
                <input
                  id="merge-search-query"
                  type="text"
                  placeholder="Search duplicate title to add as chip..."
                  value={mergeSearchQuery}
                  onChange={(e) => setMergeSearchQuery(e.target.value)}
                  disabled={merging}
                />
              </div>
              <button
                type="submit"
                className="btn btn-ghost btn-sm"
                disabled={mergeSearching || !mergeSearchQuery.trim()}
              >
                {mergeSearching ? 'Searching...' : 'Find'}
              </button>
            </form>

            {mergeHasSearched && (
              mergeSearchResults.length === 0 ? (
                <div className="muted-mono">No catalog items matched &ldquo;{mergeSearchQuery.trim()}&rdquo;.</div>
              ) : (
                <div className="search-results-list" role="list">
                  {mergeSearchResults.map((item) => {
                    const alreadyAdded = parsedMergeSourceIds.includes(item.id);
                    const isTarget = String(item.id) === mergeTargetId.trim();
                    return (
                      <div key={item.id} className="search-result-item" role="listitem">
                        <span className="search-result-title">
                          {item.title}{' '}
                          <span className="muted-mono">
                            {item.release_year ? `(${item.release_year}) ` : ''}#{item.id}
                          </span>
                        </span>
                        <span className="search-result-meta">
                          <span className="badge badge-acc">{item.kind}</span>
                          <button
                            type="button"
                            className="btn btn-ghost btn-sm"
                            disabled={alreadyAdded || isTarget}
                            onClick={() => handleAddMergeSourceItem(item)}
                          >
                            {isTarget ? 'Target' : alreadyAdded ? 'Added' : '+ Add Source'}
                          </button>
                        </span>
                      </div>
                    );
                  })}
                </div>
              )
            )}

            <form className="form-stack" onSubmit={handleRequestMerge}>
              <div className="field">
                <label htmlFor="merge-target-id">Target Item ID (kept)</label>
                <input
                  id="merge-target-id"
                  type="number"
                  min={1}
                  step={1}
                  placeholder={loadedDoc ? String(loadedDoc.item_id) : 'e.g. 10'}
                  value={mergeTargetId}
                  onChange={(e) => setMergeTargetId(e.target.value)}
                  disabled={merging}
                  required
                />
              </div>

              {parsedMergeSourceIds.length > 0 && (
                <div className="chip-list" aria-label="Selected source items to merge">
                  {parsedMergeSourceIds.map((id) => (
                    <span key={id} className="item-chip">
                      <span>
                        {mergeSourceTitles[id] ? `${mergeSourceTitles[id]} ` : 'Item '}
                        <code>#{id}</code>
                      </span>
                      <button
                        type="button"
                        className="item-chip-remove"
                        aria-label={`Remove item #${id}`}
                        onClick={() => handleRemoveMergeSourceId(id)}
                      >
                        &times;
                      </button>
                    </span>
                  ))}
                </div>
              )}

              <div className="field">
                <label htmlFor="merge-source-ids">Source Item IDs to Merge (comma-separated)</label>
                <input
                  id="merge-source-ids"
                  type="text"
                  className="mono"
                  placeholder="e.g. 11, 12"
                  value={mergeSourceIdsInput}
                  onChange={(e) => setMergeSourceIdsInput(e.target.value)}
                  disabled={merging}
                  required
                />
              </div>

              <div className="action-row">
                <button
                  type="submit"
                  className="btn btn-primary"
                  disabled={merging || !mergeSourceIdsInput.trim()}
                >
                  Review Merge
                </button>
              </div>
            </form>

            {mergeResult && (
              <div className="alert alert-ok" role="status">
                Merged <code>{mergeResult.merged_source_ids.map((id) => `#${id}`).join(', ')}</code>{' '}
                into <code>#{mergeResult.target_item_id}</code> (library #{mergeResult.library_id}) ·{' '}
                <strong>{mergeResult.moved_versions}</strong> version(s) moved ·{' '}
                <strong>{mergeResult.merged_playstates}</strong> playstate(s) merged.
              </div>
            )}
          </div>

          <div className="subpanel">
            <div>
              <h3 className="subpanel-title">Split Version Off Selected Item</h3>
              <p className="panel-subtitle">
                {loadedDoc ? (
                  <>
                    Detaches one <code>version_id</code> from item{' '}
                    <code>#{loadedDoc.item_id}</code> into a new catalog item and copies playstates.
                  </>
                ) : (
                  'Load a catalog item above to inspect and split an attached media version.'
                )}
              </p>
            </div>

            {!loadedDoc ? (
              <div className="empty-state">
                Load a catalog item above to enable version splitting.
              </div>
            ) : (
              <>
                <form className="form-stack" onSubmit={handleRequestSplitVersion}>
                  {loadedVersions.length > 0 && (
                    <div className="field">
                      <label htmlFor="split-version-select">Select Attached Version</label>
                      <select
                        id="split-version-select"
                        value={splitVersionSelect}
                        onChange={(e) => setSplitVersionSelect(e.target.value)}
                        disabled={splitting}
                      >
                        {loadedVersions.map((ver) => {
                          const info = describeMediaVersion(ver);
                          return (
                            <option key={ver.id} value={String(ver.id)}>
                              #{ver.id} · {ver.label || 'Default'} ({info.summary}) — {info.filePath}
                            </option>
                          );
                        })}
                        <option value="__manual__">Enter custom version ID manually...</option>
                      </select>
                    </div>
                  )}

                  {(loadedVersions.length === 0 || splitVersionSelect === '__manual__') && (
                    <div className="field">
                      <label htmlFor="split-version-id">Version ID to Split</label>
                      <input
                        id="split-version-id"
                        type="number"
                        min={1}
                        step={1}
                        placeholder="e.g. 305"
                        value={splitVersionManual}
                        onChange={(e) => setSplitVersionManual(e.target.value)}
                        disabled={splitting}
                        required
                      />
                    </div>
                  )}

                  <div className="field">
                    <label htmlFor="split-title">New Item Title (optional)</label>
                    <input
                      id="split-title"
                      type="text"
                      placeholder="Leave blank to inherit source title"
                      value={splitTitleInput}
                      onChange={(e) => setSplitTitleInput(e.target.value)}
                      disabled={splitting}
                    />
                  </div>

                  <div className="action-row">
                    <button
                      type="submit"
                      className="btn btn-primary"
                      disabled={splitting || !effectiveSplitVersionRaw.trim()}
                    >
                      {splitting ? 'Splitting...' : 'Split Version'}
                    </button>
                  </div>
                </form>

                {splitResult && (
                  <div className="alert alert-ok" role="status">
                    <div>
                      Created new item <code>#{splitResult.new_item_id}</code> from item{' '}
                      <code>#{splitResult.source_item_id}</code> (moved version{' '}
                      <code>#{splitResult.moved_version_id}</code> · copied{' '}
                      <strong>{splitResult.copied_playstates}</strong> playstate(s)).
                    </div>
                    <div className="action-row" style={{ marginTop: 8 }}>
                      <button
                        type="button"
                        className="btn btn-ghost btn-sm"
                        onClick={() => {
                          setItemIdInput(String(splitResult.new_item_id));
                          lastDeepLinkedIdRef.current = splitResult.new_item_id;
                          void loadItemById(splitResult.new_item_id);
                        }}
                      >
                        Load Item #{splitResult.new_item_id}
                      </button>
                    </div>
                  </div>
                )}
              </>
            )}
          </div>
        </div>
      </div>

      <ConfirmDialog
        open={pendingConfirm !== null}
        title={
          pendingConfirm?.kind === 'unlock_all'
            ? `Unlock All Metadata Fields for Item #${pendingConfirm.itemId}?`
            : pendingConfirm?.kind === 'apply_match'
              ? `Apply Provider Match to Item #${pendingConfirm.itemId}?`
              : pendingConfirm?.kind === 'merge'
                ? `Confirm Lossless Merge into Item #${pendingConfirm.targetId}?`
                : pendingConfirm?.kind === 'split'
                  ? `Split Version #${pendingConfirm.versionId} Off Item #${pendingConfirm.sourceItemId}?`
                  : pendingConfirm?.kind === 'delete_artwork'
                    ? `Remove ${pendingConfirm.slot} Artwork from Item #${pendingConfirm.itemId}?`
                    : ''
        }
        description={
          pendingConfirm?.kind === 'unlock_all' ? (
            <>
              Unlocking all <strong>{pendingConfirm.lockedCount}</strong> locked field(s) allows
              future sidecar imports and provider scrapes to overwrite your manual edits on item{' '}
              <code>#{pendingConfirm.itemId}</code>.
            </>
          ) : pendingConfirm?.kind === 'apply_match' ? (
            <>
              Applying match <strong>{pendingConfirm.candidate.title}</strong> (
              <code>
                {pendingConfirm.candidate.provider}:{pendingConfirm.candidate.external_id}
              </code>
              ) to item <code>#{pendingConfirm.itemId}</code>.{' '}
              {pendingConfirm.unlockAll ? (
                <>
                  <strong>Unlock all locked fields</strong> is checked — all{' '}
                  {pendingConfirm.lockedCount > 0 ? (
                    <strong>{pendingConfirm.lockedCount}</strong>
                  ) : (
                    'existing'
                  )}{' '}
                  locked field(s) will be unlocked and overwritten by provider metadata.
                </>
              ) : (
                <>
                  This item currently has <strong>{pendingConfirm.lockedCount}</strong> locked
                  field(s) that will be preserved while unlocked fields are overwritten by provider
                  metadata.
                </>
              )}
            </>
          ) : pendingConfirm?.kind === 'merge' ? (
            <>
              Source item(s){' '}
              <code>{pendingConfirm.sourceIds.map((id) => `#${id}`).join(', ')}</code> will be
              merged into target item <code>#{pendingConfirm.targetId}</code>. All versions,
              playstates, collections, and external IDs transfer transactionally, and source items
              will be removed.
            </>
          ) : pendingConfirm?.kind === 'split' ? (
            <>
              Version <code>#{pendingConfirm.versionId}</code> will be detached from item{' '}
              <code>#{pendingConfirm.sourceItemId}</code> into a new standalone catalog item
              {pendingConfirm.title ? (
                <>
                  {' '}
                  titled <strong>{pendingConfirm.title}</strong>
                </>
              ) : null}
              . User playstates will be copied losslessly.
            </>
          ) : pendingConfirm?.kind === 'delete_artwork' ? (
            <>
              The <code>{pendingConfirm.slot}</code> artwork binding will be cleared from item{' '}
              <code>#{pendingConfirm.itemId}</code>. The <code>artwork</code> field remains locked
              so background scrapes do not overwrite your choice until you unlock it.
            </>
          ) : null
        }
        confirmLabel={
          pendingConfirm?.kind === 'unlock_all'
            ? 'Unlock All Fields'
            : pendingConfirm?.kind === 'apply_match'
              ? pendingConfirm.unlockAll
                ? 'Unlock & Apply Match'
                : 'Apply Match'
              : pendingConfirm?.kind === 'merge'
                ? 'Confirm Merge'
                : pendingConfirm?.kind === 'delete_artwork'
                  ? 'Remove Artwork'
                  : 'Confirm Split'
        }
        variant={
          pendingConfirm?.kind === 'apply_match' && !pendingConfirm.unlockAll
            ? 'primary'
            : 'danger'
        }
        busy={confirmBusy}
        onConfirm={() => {
          if (!pendingConfirm) {
            return;
          }
          if (pendingConfirm.kind === 'unlock_all') {
            void executeUnlockFields(pendingConfirm.itemId, [], true);
          } else if (pendingConfirm.kind === 'apply_match') {
            void executeApplyCandidate(
              pendingConfirm.itemId,
              pendingConfirm.candidate,
              pendingConfirm.unlockAll,
            );
          } else if (pendingConfirm.kind === 'merge') {
            void executeMerge(pendingConfirm.targetId, pendingConfirm.sourceIds);
          } else if (pendingConfirm.kind === 'split') {
            void executeSplitVersion(
              pendingConfirm.sourceItemId,
              pendingConfirm.versionId,
              pendingConfirm.title,
            );
          } else if (pendingConfirm.kind === 'delete_artwork') {
            void executeDeleteArtwork(pendingConfirm.itemId, pendingConfirm.slot);
          }
        }}
        onCancel={() => setPendingConfirm(null)}
      />
    </section>
  );
}
