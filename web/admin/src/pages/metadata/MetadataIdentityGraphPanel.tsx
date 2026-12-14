import { useEffect, useMemo, useState } from 'react';
import type { FormEvent } from 'react';
import { AdminApiError } from '../../api/adminClient';
import type {
  AdminClient,
  CatalogMediaVersion,
  CatalogSearchItem,
  MergeItemsResponse,
  MetadataDocument,
  SplitVersionResponse,
} from '../../api/adminClient';
import { describeMediaVersion, parsePositiveIdList } from './metadataHelpers';

export interface MetadataIdentityGraphPanelProps {
  client: AdminClient;
  loadedDoc: MetadataDocument | null;
  loadedVersions: CatalogMediaVersion[];
  itemIdInput: string;
  merging: boolean;
  mergeResult: MergeItemsResponse | null;
  mergeResetNonce: number;
  splitting: boolean;
  splitResult: SplitVersionResponse | null;
  splitResetNonce: number;
  onRequestMerge: (targetId: number, sourceIds: number[]) => void;
  onRequestSplit: (sourceItemId: number, versionId: number, title?: string) => void;
  onLoadItemById: (itemId: number) => void;
  onError: (message: string | null, toast?: boolean) => void;
  onClearNotice: () => void;
  onUnauthorized: () => void;
}

export function MetadataIdentityGraphPanel({
  client,
  loadedDoc,
  loadedVersions,
  itemIdInput,
  merging,
  mergeResult,
  mergeResetNonce,
  splitting,
  splitResult,
  splitResetNonce,
  onRequestMerge,
  onRequestSplit,
  onLoadItemById,
  onError,
  onClearNotice,
  onUnauthorized,
}: MetadataIdentityGraphPanelProps) {
  const [mergeTargetId, setMergeTargetId] = useState(loadedDoc ? String(loadedDoc.item_id) : '');
  const [mergeSourceIdsInput, setMergeSourceIdsInput] = useState('');
  const [mergeSourceTitles, setMergeSourceTitles] = useState<Record<number, string>>({});
  const [mergeSearchQuery, setMergeSearchQuery] = useState('');
  const [mergeSearchResults, setMergeSearchResults] = useState<CatalogSearchItem[]>([]);
  const [mergeSearching, setMergeSearching] = useState(false);
  const [mergeHasSearched, setMergeHasSearched] = useState(false);

  const [splitVersionSelect, setSplitVersionSelect] = useState(
    loadedVersions.length > 0 ? String(loadedVersions[0].id) : '__manual__',
  );
  const [splitVersionManual, setSplitVersionManual] = useState('');
  const [splitTitleInput, setSplitTitleInput] = useState('');

  useEffect(() => {
    if (loadedDoc) {
      setMergeTargetId(String(loadedDoc.item_id));
    }
  }, [loadedDoc?.item_id]);

  useEffect(() => {
    if (loadedVersions.length > 0) {
      setSplitVersionSelect(String(loadedVersions[0].id));
    } else {
      setSplitVersionSelect('__manual__');
    }
  }, [loadedDoc?.item_id, loadedVersions]);

  useEffect(() => {
    if (mergeResetNonce > 0) {
      setMergeSourceIdsInput('');
    }
  }, [mergeResetNonce]);

  useEffect(() => {
    if (splitResetNonce > 0) {
      setSplitVersionManual('');
      setSplitTitleInput('');
    }
  }, [splitResetNonce]);

  const parsedMergeSourceIds = useMemo(
    () => parsePositiveIdList(mergeSourceIdsInput) ?? [],
    [mergeSourceIdsInput],
  );

  const effectiveSplitVersionRaw =
    loadedVersions.length > 0 && splitVersionSelect !== '__manual__'
      ? splitVersionSelect
      : splitVersionManual;

  async function handleMergeSearch(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    const trimmed = mergeSearchQuery.trim();
    if (!trimmed) {
      setMergeSearchResults([]);
      setMergeHasSearched(false);
      return;
    }
    setMergeSearching(true);
    onError(null);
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
      onError(msg, true);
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
    setMergeSourceIdsInput(current.filter((id) => id !== idToRemove).join(', '));
  }

  function handleRequestMerge(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    onError(null);
    onClearNotice();

    const rawTarget =
      mergeTargetId.trim() || (loadedDoc ? String(loadedDoc.item_id) : itemIdInput.trim());
    const targetId = /^\d+$/.test(rawTarget) ? Number.parseInt(rawTarget, 10) : NaN;
    if (!Number.isSafeInteger(targetId) || targetId <= 0) {
      onError('Enter a valid positive integer target item ID for merge.');
      return;
    }

    const sourceIds = parsePositiveIdList(mergeSourceIdsInput);
    if (!sourceIds || sourceIds.length === 0) {
      onError('Select or enter one or more positive integer source item IDs to merge.');
      return;
    }
    if (sourceIds.includes(targetId)) {
      onError(`Target item #${targetId} cannot also appear in source item IDs.`);
      return;
    }

    onRequestMerge(targetId, sourceIds);
  }

  function handleRequestSplitVersion(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    onError(null);
    onClearNotice();

    if (!loadedDoc) {
      onError('Load a catalog item first before splitting a media version.');
      return;
    }
    const rawVersion = effectiveSplitVersionRaw.trim();
    const versionId = /^\d+$/.test(rawVersion) ? Number.parseInt(rawVersion, 10) : NaN;
    if (!Number.isSafeInteger(versionId) || versionId <= 0) {
      onError('Select a media version or enter a valid positive integer version ID to split.');
      return;
    }

    onRequestSplit(loadedDoc.item_id, versionId, splitTitleInput.trim() || undefined);
  }

  return (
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
              <div className="muted-mono">
                No catalog items matched &ldquo;{mergeSearchQuery.trim()}&rdquo;.
              </div>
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
                      onClick={() => onLoadItemById(splitResult.new_item_id)}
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
  );
}
