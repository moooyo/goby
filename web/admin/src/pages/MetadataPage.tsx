import { useEffect, useState } from 'react';
import type { ChangeEvent, FormEvent } from 'react';
import {
  AdminApiError,
  LOCKABLE_METADATA_FIELDS,
} from '../api/adminClient';
import type {
  AdminClient,
  CanonicalKind,
  CanonicalMetadata,
  CatalogSearchItem,
  MergeItemsResponse,
  MetadataCandidate,
  MetadataDocument,
  MetadataFormat,
  SplitVersionResponse,
} from '../api/adminClient';

export interface MetadataPageProps {
  client: AdminClient;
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

function parseExternalIds(raw: string): Record<string, string> | undefined {
  const out: Record<string, string> = {};
  for (const line of raw.split(/\r?\n/)) {
    const trimmed = line.trim();
    if (!trimmed) {
      continue;
    }
    const eq = trimmed.indexOf('=');
    if (eq <= 0) {
      continue;
    }
    const key = trimmed.slice(0, eq).trim();
    const value = trimmed.slice(eq + 1).trim();
    if (key && value) {
      out[key] = value;
    }
  }
  return Object.keys(out).length > 0 ? out : undefined;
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

export function MetadataPage({ client, onUnauthorized }: MetadataPageProps) {
  const [itemIdInput, setItemIdInput] = useState('1');
  const [loadedDoc, setLoadedDoc] = useState<MetadataDocument | null>(null);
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
  const [reidUnlockAll, setReidUnlockAll] = useState(false);
  const [reidCandidates, setReidCandidates] = useState<MetadataCandidate[]>([]);
  const [reidSearching, setReidSearching] = useState(false);
  const [reidHasSearched, setReidHasSearched] = useState(false);
  const [reidApplyingKey, setReidApplyingKey] = useState<string | null>(null);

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
  const [pendingMerge, setPendingMerge] = useState<{ targetId: number; sourceIds: number[] } | null>(
    null,
  );
  const [merging, setMerging] = useState(false);
  const [mergeResult, setMergeResult] = useState<MergeItemsResponse | null>(null);

  const [splitVersionIdInput, setSplitVersionIdInput] = useState('');
  const [splitTitleInput, setSplitTitleInput] = useState('');
  const [splitting, setSplitting] = useState(false);
  const [splitResult, setSplitResult] = useState<SplitVersionResponse | null>(null);

  function hydrateEditor(doc: MetadataDocument) {
    setLoadedDoc(doc);
    setMergeTargetId(String(doc.item_id));
    setPendingMerge(null);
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
    if (meta.title) {
      setReidQuery(meta.title);
    }
    setReidYear(meta.release_year ? String(meta.release_year) : '');
    setReidKind((meta.kind as CanonicalKind) || '');
  }

  function parseItemId(): number | null {
    const id = Number.parseInt(itemIdInput.trim(), 10);
    if (!Number.isSafeInteger(id) || id <= 0) {
      setError('Enter a valid positive integer item ID.');
      return null;
    }
    return id;
  }

  async function loadItemById(itemId: number) {
    setLoading(true);
    setError(null);
    setNotice(null);
    try {
      const doc = await client.getItemMetadata(itemId);
      hydrateEditor(doc);
      setNotice(`Loaded canonical metadata for item #${doc.item_id}.`);
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      setError(err instanceof Error ? err.message : 'Failed to load item metadata.');
    } finally {
      setLoading(false);
    }
  }

  async function handleLoadItem(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    const itemId = parseItemId();
    if (itemId === null) {
      return;
    }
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
      setError(err instanceof Error ? err.message : 'Failed to search catalog items.');
    } finally {
      setSearching(false);
    }
  }

  function handleSelectSearchItem(item: CatalogSearchItem) {
    setItemIdInput(String(item.id));
    void loadItemById(item.id);
  }

  function toggleLock(field: string) {
    setLockedFields((prev) =>
      prev.includes(field) ? prev.filter((f) => f !== field) : [...prev, field],
    );
  }

  async function handleUnlockFields(fields: string[], unlockAll: boolean) {
    const itemId = loadedDoc?.item_id ?? parseItemId();
    if (itemId === null) {
      return;
    }
    setUnlocking(true);
    setError(null);
    setNotice(null);
    try {
      const updated = await client.unlockItemMetadataFields(itemId, {
        fields: unlockAll ? undefined : fields,
        unlock_all: unlockAll,
      });
      hydrateEditor(updated);
      setNotice(
        unlockAll
          ? `Unlocked all metadata fields for item #${updated.item_id}.`
          : `Unlocked ${fields.length} field(s) for item #${updated.item_id} (${updated.locked_fields.length} still locked).`,
      );
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      setError(err instanceof Error ? err.message : 'Failed to unlock metadata fields.');
    } finally {
      setUnlocking(false);
    }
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
    try {
      const res = await client.searchMetadataCandidates(trimmed, {
        kind: reidKind || undefined,
        year: parsedYear,
        provider: reidProvider || undefined,
      });
      setReidCandidates(res.candidates ?? []);
      setReidHasSearched(true);
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      setError(err instanceof Error ? err.message : 'Failed to search metadata providers.');
    } finally {
      setReidSearching(false);
    }
  }

  async function handleApplyCandidate(cand: MetadataCandidate) {
    const itemId = loadedDoc?.item_id ?? parseItemId();
    if (itemId === null) {
      return;
    }
    const key = `${cand.provider}:${cand.external_id}`;
    setReidApplyingKey(key);
    setError(null);
    setNotice(null);
    try {
      const updated = await client.scrapeItemMetadata(itemId, {
        provider: cand.provider,
        external_id: cand.external_id,
        unlock_all: reidUnlockAll,
      });
      hydrateEditor(updated);
      setNotice(
        `Applied match "${cand.title}" (${cand.provider}:${cand.external_id}) to item #${updated.item_id} (${updated.locked_fields.length} locked fields).`,
      );
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      setError(err instanceof Error ? err.message : 'Failed to apply metadata match.');
    } finally {
      setReidApplyingKey(null);
    }
  }

  async function handleSaveMetadata(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    const itemId = loadedDoc?.item_id ?? parseItemId();
    if (itemId === null) {
      return;
    }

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

    const base = loadedDoc?.metadata;
    const nextMeta: CanonicalMetadata = {
      ...(base ?? {}),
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
      external_ids: parseExternalIds(externalIdsText),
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
      setNotice(
        `Saved goby.meta.v1 metadata for item #${updated.item_id} (${updated.locked_fields.length} locked fields).`,
      );
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      setError(err instanceof Error ? err.message : 'Failed to save item metadata.');
    } finally {
      setSaving(false);
    }
  }

  async function handleImport(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    const itemId = loadedDoc?.item_id ?? parseItemId();
    if (itemId === null) {
      return;
    }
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
      setNotice(
        `Imported ${importFormat} metadata into item #${updated.item_id} (preserving ${updated.locked_fields.length} locked fields).`,
      );
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      setError(err instanceof Error ? err.message : 'Failed to import metadata.');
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
    const itemId = loadedDoc?.item_id ?? parseItemId();
    if (itemId === null) {
      return;
    }
    setExporting(true);
    setError(null);
    setNotice(null);
    try {
      const result = await client.exportItemMetadata(itemId, exportFormat);
      setExportOutput(result.body);
      setExportContentType(result.contentType);
      setNotice(`Exported item #${itemId} as ${exportFormat}.`);
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      setError(err instanceof Error ? err.message : 'Failed to export metadata.');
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
      setError('Enter one or more comma-separated positive integer source item IDs to merge.');
      return;
    }
    if (sourceIds.includes(targetId)) {
      setError(`Target item #${targetId} cannot also appear in source item IDs.`);
      return;
    }

    setPendingMerge({ targetId, sourceIds });
  }

  async function handleConfirmMerge() {
    if (!pendingMerge) {
      return;
    }
    setMerging(true);
    setError(null);
    setNotice(null);
    try {
      const res = await client.mergeItems({
        target_item_id: pendingMerge.targetId,
        source_item_ids: pendingMerge.sourceIds,
      });
      setMergeResult(res);
      setPendingMerge(null);
      setMergeSourceIdsInput('');
      setNotice(
        `Merged ${res.merged_source_ids.length} source item(s) into #${res.target_item_id}: moved ${res.moved_versions} version(s), merged ${res.merged_playstates} playstate(s).`,
      );
      if (loadedDoc?.item_id === res.target_item_id) {
        try {
          const refreshed = await client.getItemMetadata(res.target_item_id);
          hydrateEditor(refreshed);
        } catch {
          // Keep merge confirmation visible even if metadata refresh fails.
        }
      }
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      setError(err instanceof Error ? err.message : 'Failed to merge catalog items.');
    } finally {
      setMerging(false);
    }
  }

  async function handleSplitVersion(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    setError(null);
    setNotice(null);

    const sourceItemId = loadedDoc?.item_id ?? parseItemId();
    if (sourceItemId === null) {
      return;
    }
    const rawVersion = splitVersionIdInput.trim();
    const versionId = /^\d+$/.test(rawVersion) ? Number.parseInt(rawVersion, 10) : NaN;
    if (!Number.isSafeInteger(versionId) || versionId <= 0) {
      setError('Enter a valid positive integer version ID to split.');
      return;
    }

    setSplitting(true);
    try {
      const res = await client.splitVersion(sourceItemId, {
        version_id: versionId,
        title: splitTitleInput.trim() || undefined,
      });
      setSplitResult(res);
      setSplitVersionIdInput('');
      setSplitTitleInput('');
      setNotice(
        `Split version #${res.moved_version_id} off item #${res.source_item_id} into new item #${res.new_item_id} (${res.copied_playstates} playstate(s) copied).`,
      );
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      setError(err instanceof Error ? err.message : 'Failed to split media version.');
    } finally {
      setSplitting(false);
    }
  }

  return (
    <section className="page">
      <header className="page-header">
        <div>
          <h1 className="page-title">Canonical Metadata (goby.meta.v1)</h1>
          <p className="page-subtitle">
            Inspect, edit, field-lock, and import/export item metadata using the <code>goby</code>, <code>emby_nfo</code>, and <code>plex</code> codecs.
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
              Search by title via <code>GET /api/v1/search</code> or load directly by numeric Catalog Item ID.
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
              value={itemIdInput}
              onChange={(e) => setItemIdInput(e.target.value)}
              required
            />
          </div>
          <button type="submit" className="btn btn-primary" disabled={loading}>
            {loading ? 'Loading...' : 'Load Metadata'}
          </button>
          {loadedDoc && (
            <span className="muted-mono">
              Loaded item #{loadedDoc.item_id} · schema {loadedDoc.metadata.format || 'goby.meta.v1'} v{loadedDoc.metadata.version || 1}
            </span>
          )}
        </form>
      </div>

      <div className="panel">
        <div className="panel-header">
          <div>
            <h2 className="panel-title">Canonical Fields & Lock Controls</h2>
            <p className="panel-subtitle">
              Locked fields are preserved verbatim whenever sidecars or external codecs are imported.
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
              onChange={(e) => setExternalIdsText(e.target.value)}
            />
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
                        onClick={() => void handleUnlockFields(deselected, false)}
                      >
                        {unlocking ? 'Unlocking...' : `Unlock Selected (${deselected.length})`}
                      </button>
                    )}
                    <button
                      type="button"
                      className="btn btn-ghost btn-sm"
                      disabled={unlocking}
                      onClick={() => void handleUnlockFields([], true)}
                    >
                      {unlocking ? 'Unlocking...' : 'Unlock Locked Fields'}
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
            <button type="submit" className="btn btn-primary" disabled={saving}>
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

          <button
            type="submit"
            className="btn btn-primary"
            disabled={reidSearching || !reidQuery.trim()}
          >
            {reidSearching ? 'Searching...' : 'Search'}
          </button>
        </form>

        <div className="checkbox-group" style={{ marginTop: 10 }}>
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
            <div className="muted-mono" style={{ marginTop: 12 }}>
              No provider candidates matched &ldquo;{reidQuery.trim()}&rdquo;.
            </div>
          ) : (
            <div className="search-results-list" role="list" style={{ marginTop: 12 }}>
              {reidCandidates.map((cand) => {
                const candKey = `${cand.provider}:${cand.external_id}`;
                const applying = reidApplyingKey === candKey;
                return (
                  <div key={candKey} className="search-result-item" role="listitem">
                    <div style={{ display: 'flex', flexDirection: 'column', gap: 4, minWidth: 0, flex: 1 }}>
                      <div className="search-result-title">
                        {cand.title}
                        {cand.original_title && cand.original_title !== cand.title ? (
                          <span className="muted-mono"> ({cand.original_title})</span>
                        ) : null}
                      </div>
                      {cand.overview && (
                        <div className="muted-mono" style={{ whiteSpace: 'normal' }}>
                          {cand.overview.length > 180
                            ? `${cand.overview.slice(0, 180)}...`
                            : cand.overview}
                        </div>
                      )}
                    </div>
                    <div className="search-result-meta">
                      <span className="badge badge-acc">{cand.provider}</span>
                      {cand.kind ? <span className="badge">{cand.kind}</span> : null}
                      {cand.year ? <span className="muted-mono">{cand.year}</span> : null}
                      <span className="muted-mono">{cand.external_id}</span>
                      <button
                        type="button"
                        className="btn btn-primary btn-sm"
                        disabled={reidApplyingKey !== null}
                        onClick={() => void handleApplyCandidate(cand)}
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
                  onChange={(e) => {
                    setMergeTargetId(e.target.value);
                    setPendingMerge(null);
                  }}
                  disabled={merging}
                  required
                />
              </div>

              <div className="field">
                <label htmlFor="merge-source-ids">Source Item IDs to Merge (comma-separated)</label>
                <input
                  id="merge-source-ids"
                  type="text"
                  className="mono"
                  placeholder="e.g. 11, 12"
                  value={mergeSourceIdsInput}
                  onChange={(e) => {
                    setMergeSourceIdsInput(e.target.value);
                    setPendingMerge(null);
                  }}
                  disabled={merging}
                  required
                />
              </div>

              {pendingMerge ? (
                <div className="alert alert-warn" role="status">
                  <div>
                    Confirm lossless merge of source item(s){' '}
                    <code>{pendingMerge.sourceIds.map((id) => `#${id}`).join(', ')}</code> into
                    target item <code>#{pendingMerge.targetId}</code>? Source items will be removed
                    after versions and playstates transfer.
                  </div>
                  <div className="action-row" style={{ marginTop: 10 }}>
                    <button
                      type="button"
                      className="btn btn-danger btn-sm"
                      disabled={merging}
                      onClick={() => void handleConfirmMerge()}
                    >
                      {merging ? 'Merging...' : 'Confirm Merge'}
                    </button>
                    <button
                      type="button"
                      className="btn btn-ghost btn-sm"
                      disabled={merging}
                      onClick={() => setPendingMerge(null)}
                    >
                      Cancel
                    </button>
                  </div>
                </div>
              ) : (
                <div className="action-row">
                  <button
                    type="submit"
                    className="btn btn-primary"
                    disabled={merging || !mergeSourceIdsInput.trim()}
                  >
                    Review Merge
                  </button>
                </div>
              )}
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
                Detaches one <code>version_id</code> from item{' '}
                <code>#{loadedDoc?.item_id ?? (itemIdInput.trim() || '?')}</code> into a new catalog item and copies playstates.
              </p>
            </div>

            <form className="form-stack" onSubmit={handleSplitVersion}>
              <div className="field">
                <label htmlFor="split-version-id">Version ID to Split</label>
                <input
                  id="split-version-id"
                  type="number"
                  min={1}
                  step={1}
                  placeholder="e.g. 305"
                  value={splitVersionIdInput}
                  onChange={(e) => setSplitVersionIdInput(e.target.value)}
                  disabled={splitting}
                  required
                />
              </div>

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
                  disabled={splitting || !splitVersionIdInput.trim()}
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
                      void loadItemById(splitResult.new_item_id);
                    }}
                  >
                    Load Item #{splitResult.new_item_id}
                  </button>
                </div>
              </div>
            )}
          </div>
        </div>
      </div>
    </section>
  );
}
