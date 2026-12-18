import { useCallback, useEffect, useRef, useState } from 'react';
import { ConfirmDialog, type ConfirmDialogSpec } from '@goby/shared/ConfirmDialog';
import { useQuery, useQueryCache } from '@goby/shared/queryCache';
import type {
  AdminClient,
  ArtworkSlot,
  ItemDetail,
  MetadataCandidate,
  MetadataDocument,
  SplitVersionResult,
} from '../api/adminClient';
import { useToast } from '../components/ToastStack';
import { EditionPanel } from './metadata/EditionPanel';
import { MetadataCodecPanel } from './metadata/MetadataCodecPanel';
import { MetadataFieldsEditorPanel } from './metadata/MetadataFieldsEditorPanel';
import { MetadataIdentityGraphPanel } from './metadata/MetadataIdentityGraphPanel';
import { MetadataLocatorPanel } from './metadata/MetadataLocatorPanel';
import { MetadataOverviewPanel } from './metadata/MetadataOverviewPanel';
import { MetadataReidentifyPanel } from './metadata/MetadataReidentifyPanel';
import { TimelinePreviewPanel } from './metadata/TimelinePreviewPanel';
import { METADATA_WORKSPACE_TABS, type MetadataWorkspaceTab } from './metadata/metadataHelpers';

interface MetadataBundle {
  readonly doc: MetadataDocument;
  readonly detail: ItemDetail | null;
}

export interface MetadataPageProps {
  client: AdminClient;
  initialItemId?: number;
  onItemLoaded?: (itemId: number) => void;
}

export function MetadataPage({ client, initialItemId, onItemLoaded }: MetadataPageProps) {
  const queryCache = useQueryCache();
  const { pushToast } = useToast();
  const [itemIdInput, setItemIdInput] = useState(initialItemId ? String(initialItemId) : '');
  const [activeItemId, setActiveItemId] = useState<number | null>(
    initialItemId && Number.isSafeInteger(initialItemId) && initialItemId > 0
      ? initialItemId
      : null,
  );
  const [activeTab, setActiveTab] = useState<MetadataWorkspaceTab>('details');
  const [actionError, setActionError] = useState<string | null>(null);

  const [unlocking, setUnlocking] = useState(false);
  const [reidApplyingKey, setReidApplyingKey] = useState<string | null>(null);
  const [artworkBusySlot, setArtworkBusySlot] = useState<ArtworkSlot | null>(null);

  const [merging, setMerging] = useState(false);
  const [mergeResetNonce, setMergeResetNonce] = useState(0);

  const [splitting, setSplitting] = useState(false);
  const [splitResult, setSplitResult] = useState<SplitVersionResult | null>(null);
  const [splitResetNonce, setSplitResetNonce] = useState(0);

  const [pendingConfirm, setPendingConfirm] = useState<ConfirmDialogSpec | null>(null);
  const lastDeepLinkedIdRef = useRef<number | undefined>(initialItemId);
  const activeItemIdRef = useRef<number | null>(activeItemId);
  activeItemIdRef.current = activeItemId;

  const reportError = useCallback(
    (msg: string | null, toast = false) => {
      setActionError(msg);
      if (msg && toast) {
        pushToast('err', msg);
      }
    },
    [pushToast],
  );

  const providersQuery = useQuery(
    ['metadata', 'providers'] as const,
    (signal) => client.listMetadataProviders(signal),
    { staleTimeMs: 60_000 },
  );
  const providers = providersQuery.data?.providers ?? [];

  const itemQueryKey = activeItemId ? (['metadata', 'item', activeItemId] as const) : null;
  const itemQuery = useQuery<MetadataBundle>(
    itemQueryKey,
    async (signal) => {
      const [metaSettled, detailSettled] = await Promise.allSettled([
        client.getItemMetadata(activeItemId!, signal),
        client.getCatalogItem(activeItemId!, signal),
      ]);
      if (metaSettled.status === 'rejected') {
        throw metaSettled.reason;
      }
      return {
        doc: metaSettled.value,
        detail: detailSettled.status === 'fulfilled' ? detailSettled.value : null,
      };
    },
    {
      staleTimeMs: 15_000,
      onSuccess: (bundle) => {
        onItemLoaded?.(bundle.doc.item_id);
      },
      onError: (err) => {
        reportError(err.message || 'Failed to load item metadata.', true);
      },
    },
  );

  const loadedDoc = itemQuery.data?.doc ?? null;
  const loadedItemDetail = itemQuery.data?.detail ?? null;
  const loading = itemQuery.isLoading || itemQuery.isRefreshing;
  const error = actionError ?? itemQuery.error?.message ?? null;

  const updateCachedBundle = useCallback(
    (itemId: number, updater: (prev: MetadataBundle | undefined) => MetadataBundle | undefined) => {
      queryCache.setQueryData<MetadataBundle | undefined>(['metadata', 'item', itemId], updater);
    },
    [queryCache],
  );

  const navigateAndLoadItem = useCallback(
    (itemId: number) => {
      setItemIdInput(String(itemId));
      lastDeepLinkedIdRef.current = itemId;
      setActionError(null);
      setArtworkBusySlot(null);
      setReidApplyingKey(null);
      setSplitResult(null);
      setSplitResetNonce((n) => n + 1);
      if (activeItemIdRef.current === itemId) {
        void itemQuery.refetch();
      } else {
        setActiveItemId(itemId);
      }
    },
    [itemQuery.refetch],
  );

  // Auto-load item when navigated via deep-link #/metadata/<itemId>.
  useEffect(() => {
    if (
      initialItemId !== undefined &&
      Number.isSafeInteger(initialItemId) &&
      initialItemId > 0 &&
      lastDeepLinkedIdRef.current !== initialItemId
    ) {
      lastDeepLinkedIdRef.current = initialItemId;
      setItemIdInput(String(initialItemId));
      setActionError(null);
      setArtworkBusySlot(null);
      setReidApplyingKey(null);
      setSplitResult(null);
      setSplitResetNonce((n) => n + 1);
      setActiveItemId(initialItemId);
    }
  }, [initialItemId]);

  const handleMetadataUpdated = useCallback(
    (doc: MetadataDocument, message: string) => {
      updateCachedBundle(doc.item_id, (prev) => ({
        doc,
        detail: prev?.detail ?? null,
      }));
      pushToast('ok', message);
    },
    [pushToast, updateCachedBundle],
  );

  async function executeUnlockFields(itemId: number, fields: string[], unlockAll: boolean) {
    setUnlocking(true);
    setActionError(null);
    try {
      const updated = await client.unlockItemMetadataFields(itemId, {
        fields: unlockAll ? undefined : fields,
        unlock_all: unlockAll,
      });
      updateCachedBundle(updated.item_id, (prev) => ({
        doc: updated,
        detail: prev?.detail ?? null,
      }));
      setPendingConfirm(null);
      const msg = unlockAll
        ? `Unlocked all metadata fields for item #${updated.item_id}.`
        : `Unlocked ${fields.length} field(s) for item #${updated.item_id} (${updated.locked_fields.length} still locked).`;
      pushToast('ok', msg);
    } catch (err: unknown) {
      const msg = err instanceof Error ? err.message : 'Failed to unlock metadata fields.';
      reportError(msg, true);
      setPendingConfirm(null);
    } finally {
      setUnlocking(false);
    }
  }

  function handleUnlockFields(fields: string[], unlockAll: boolean) {
    if (!loadedDoc) {
      reportError('Load a catalog item first before unlocking metadata fields.');
      return;
    }
    if (unlockAll) {
      const targetId = loadedDoc.item_id;
      const lockedCount = loadedDoc.locked_fields.length;
      setPendingConfirm({
        title: `Unlock All Metadata Fields for Item #${targetId}?`,
        description: (
          <>
            Unlocking all <strong>{lockedCount}</strong> locked field(s) allows future sidecar
            imports and provider scrapes to overwrite your manual edits on item{' '}
            <code>#{targetId}</code>.
          </>
        ),
        confirmLabel: 'Unlock All Fields',
        variant: 'danger',
        onConfirm: () => void executeUnlockFields(targetId, [], true),
      });
      return;
    }
    void executeUnlockFields(loadedDoc.item_id, fields, false);
  }

  async function executeApplyCandidate(
    itemId: number,
    cand: MetadataCandidate,
    unlockAll: boolean,
  ) {
    const key = `${cand.provider}:${cand.external_id}`;
    setReidApplyingKey(key);
    setActionError(null);
    try {
      const updated = await client.scrapeItemMetadata(itemId, {
        provider: cand.provider,
        external_id: cand.external_id,
        unlock_all: unlockAll,
      });
      updateCachedBundle(updated.item_id, (prev) => ({
        doc: updated,
        detail: prev?.detail ?? null,
      }));
      setPendingConfirm(null);
      void client
        .getCatalogItem(updated.item_id)
        .then((det) => {
          updateCachedBundle(updated.item_id, (prev) =>
            prev ? { ...prev, detail: det } : prev,
          );
        })
        .catch(() => {});
      const msg = `Applied match "${cand.title}" (${cand.provider}:${cand.external_id}) to item #${updated.item_id} (${updated.locked_fields.length} locked fields).`;
      pushToast('ok', msg);
    } catch (err: unknown) {
      const msg = err instanceof Error ? err.message : 'Failed to apply metadata match.';
      reportError(msg, true);
      setPendingConfirm(null);
    } finally {
      if (activeItemIdRef.current === itemId) {
        setReidApplyingKey(null);
      }
    }
  }

  function handleRequestApplyCandidate(cand: MetadataCandidate, unlockAll: boolean) {
    if (!loadedDoc) {
      reportError('Load a catalog item first before applying a provider match.');
      return;
    }
    const targetId = loadedDoc.item_id;
    const lockedCount = loadedDoc.locked_fields.length;
    if (unlockAll || lockedCount > 0) {
      setPendingConfirm({
        title: `Apply Provider Match to Item #${targetId}?`,
        description: (
          <>
            Applying match <strong>{cand.title}</strong> (
            <code>
              {cand.provider}:{cand.external_id}
            </code>
            ) to item <code>#{targetId}</code>.{' '}
            {unlockAll ? (
              <>
                <strong>Unlock all locked fields</strong> is checked — all{' '}
                {lockedCount > 0 ? <strong>{lockedCount}</strong> : 'existing'} locked field(s) will
                be unlocked and overwritten by provider metadata.
              </>
            ) : (
              <>
                This item currently has <strong>{lockedCount}</strong> locked field(s) that will be
                preserved while unlocked fields are overwritten by provider metadata.
              </>
            )}
          </>
        ),
        confirmLabel: unlockAll ? 'Unlock & Apply Match' : 'Apply Match',
        variant: unlockAll ? 'danger' : 'primary',
        onConfirm: () => void executeApplyCandidate(targetId, cand, unlockAll),
      });
      return;
    }
    void executeApplyCandidate(targetId, cand, false);
  }

  async function executeMerge(targetId: number, sourceIds: number[]) {
    setMerging(true);
    setActionError(null);
    try {
      const res = await client.mergeItems({
        target_item_id: targetId,
        source_item_ids: sourceIds,
      });
      setPendingConfirm(null);
      setMergeResetNonce((n) => n + 1);
      const msg = `Merged ${res.merged_source_ids.length} source item(s) into #${res.target_item_id}: moved ${res.moved_versions} version(s), merged ${res.merged_playstates} playstate(s).`;
      pushToast('ok', msg);
      queryCache.invalidateMany([['metadata', 'item', res.target_item_id], 'diagnostics']);
    } catch (err: unknown) {
      const msg = err instanceof Error ? err.message : 'Failed to merge catalog items.';
      reportError(msg, true);
      setPendingConfirm(null);
    } finally {
      setMerging(false);
    }
  }

  async function executeSplitVersion(sourceItemId: number, versionId: number, newTitle?: string) {
    setSplitting(true);
    setActionError(null);
    try {
      const res = await client.splitVersion(sourceItemId, {
        version_id: versionId,
        title: newTitle,
      });
      setSplitResult(res);
      setPendingConfirm(null);
      setSplitResetNonce((n) => n + 1);
      const msg = `Split version #${res.moved_version_id} off item #${res.source_item_id} into new item #${res.new_item_id} (${res.copied_playstates} playstate(s) copied).`;
      pushToast('ok', msg);
      void client
        .getCatalogItem(sourceItemId)
        .then((det) => {
          updateCachedBundle(sourceItemId, (prev) =>
            prev ? { ...prev, detail: det } : prev,
          );
        })
        .catch(() => {});
    } catch (err: unknown) {
      const msg = err instanceof Error ? err.message : 'Failed to split media version.';
      reportError(msg, true);
      setPendingConfirm(null);
    } finally {
      setSplitting(false);
    }
  }

  async function executeUploadArtwork(itemId: number, slot: ArtworkSlot, file: File) {
    setArtworkBusySlot(slot);
    setActionError(null);
    try {
      const updated = await client.uploadItemArtwork(itemId, slot, file);
      updateCachedBundle(updated.item_id, (prev) => ({
        doc: updated,
        detail: prev?.detail ?? null,
      }));
      try {
        const det = await client.getCatalogItem(updated.item_id);
        updateCachedBundle(updated.item_id, (prev) => (prev ? { ...prev, detail: det } : prev));
      } catch {
        // Keep metadata state even if catalog detail refresh fails transiently.
      }
      pushToast(
        'ok',
        `Uploaded custom ${slot} artwork for item #${updated.item_id} (artwork field locked).`,
      );
    } catch (err: unknown) {
      const msg = err instanceof Error ? err.message : `Failed to upload ${slot} artwork.`;
      reportError(msg, true);
    } finally {
      if (activeItemIdRef.current === itemId) {
        setArtworkBusySlot(null);
      }
    }
  }

  async function executeDeleteArtwork(itemId: number, slot: ArtworkSlot) {
    setArtworkBusySlot(slot);
    setActionError(null);
    try {
      const updated = await client.deleteItemArtwork(itemId, slot);
      updateCachedBundle(updated.item_id, (prev) => ({
        doc: updated,
        detail: prev?.detail ?? null,
      }));
      setPendingConfirm(null);
      try {
        const det = await client.getCatalogItem(updated.item_id);
        updateCachedBundle(updated.item_id, (prev) => (prev ? { ...prev, detail: det } : prev));
      } catch {
        // Ignore transient detail refresh errors.
      }
      pushToast('ok', `Removed ${slot} artwork from item #${updated.item_id}.`);
    } catch (err: unknown) {
      const msg = err instanceof Error ? err.message : `Failed to remove ${slot} artwork.`;
      reportError(msg, true);
      setPendingConfirm(null);
    } finally {
      if (activeItemIdRef.current === itemId) {
        setArtworkBusySlot(null);
      }
    }
  }

  function requestMergeConfirm(targetId: number, sourceIds: number[]) {
    setPendingConfirm({
      title: `Confirm Lossless Merge into Item #${targetId}?`,
      description: (
        <>
          Source item(s) <code>{sourceIds.map((id) => `#${id}`).join(', ')}</code> will be merged
          into target item <code>#{targetId}</code>. All versions, playstates, collections, and
          external IDs transfer transactionally, and source items will be removed.
        </>
      ),
      confirmLabel: 'Confirm Merge',
      variant: 'danger',
      onConfirm: () => void executeMerge(targetId, sourceIds),
    });
  }

  function requestSplitConfirm(sourceItemId: number, versionId: number, title?: string) {
    setPendingConfirm({
      title: `Split Version #${versionId} Off Item #${sourceItemId}?`,
      description: (
        <>
          Version <code>#{versionId}</code> will be detached from item <code>#{sourceItemId}</code>{' '}
          into a new standalone catalog item
          {title ? (
            <>
              {' '}
              titled <strong>{title}</strong>
            </>
          ) : null}
          . User playstates will be copied losslessly.
        </>
      ),
      confirmLabel: 'Confirm Split',
      variant: 'danger',
      onConfirm: () => void executeSplitVersion(sourceItemId, versionId, title),
    });
  }

  const loadedVersions = loadedItemDetail?.versions ?? [];
  const confirmBusy =
    unlocking || merging || splitting || reidApplyingKey !== null || artworkBusySlot !== null;

  return (
    <section className="page">
      <header className="page-header">
        <div>
          <h1 className="page-title">Canonical Metadata (goby.meta.v1)</h1>
          <p className="page-subtitle">
            Inspect, edit, field-lock, re-identify, and import item metadata using the{' '}
            <code>emby_nfo</code> codec.
          </p>
        </div>
      </header>

      {error && (
        <div className="alert alert-err" role="alert">
          {error}
        </div>
      )}

      <MetadataLocatorPanel
        client={client}
        itemIdInput={itemIdInput}
        onItemIdInputChange={setItemIdInput}
        loadedDoc={loadedDoc}
        loading={loading}
        onLoadItemById={navigateAndLoadItem}
        onError={reportError}
      />

      {!loadedDoc && (
        <>
          <div className="panel" role="status">
            <div className="empty-state">
              Search by title or enter a Catalog Item ID above to edit canonical fields, re-identify
              against providers, manage versions, or import codecs.
            </div>
          </div>

          <details className="panel collapsible-panel">
            <summary>Merge items by numeric ID</summary>
            <MetadataIdentityGraphPanel
              embedded
              client={client}
              loadedDoc={null}
              loadedVersions={loadedVersions}
              itemIdInput={itemIdInput}
              merging={merging}
              mergeResetNonce={mergeResetNonce}
              splitting={splitting}
              splitResult={splitResult}
              splitResetNonce={splitResetNonce}
              onRequestMerge={requestMergeConfirm}
              onRequestSplit={requestSplitConfirm}
              onLoadItemById={navigateAndLoadItem}
              onError={reportError}
            />
          </details>
        </>
      )}

      {loadedDoc && (
        <>
          <MetadataOverviewPanel
            loadedDoc={loadedDoc}
            loadedItemDetail={loadedItemDetail}
            loadedVersions={loadedVersions}
            artworkBusySlot={artworkBusySlot}
            onUploadArtwork={(slot, file) => void executeUploadArtwork(loadedDoc.item_id, slot, file)}
            onRequestDeleteArtwork={(slot) => {
              const targetId = loadedDoc.item_id;
              setPendingConfirm({
                title: `Remove ${slot} Artwork from Item #${targetId}?`,
                description: (
                  <>
                    The <code>{slot}</code> artwork binding will be cleared from item{' '}
                    <code>#{targetId}</code>. The <code>artwork</code> field remains locked so
                    background scrapes do not overwrite your choice until you unlock it.
                  </>
                ),
                confirmLabel: 'Remove Artwork',
                variant: 'danger',
                onConfirm: () => void executeDeleteArtwork(targetId, slot),
              });
            }}
            onArtworkValidationError={(msg) => reportError(msg, true)}
          />

          <div className="admin-subtabs" role="tablist" aria-label="Metadata workspace sections">
            {METADATA_WORKSPACE_TABS.map((tab) => {
              const isActive = activeTab === tab.id;
              return (
                <button
                  key={tab.id}
                  id={`meta-tab-${tab.id}`}
                  type="button"
                  role="tab"
                  aria-selected={isActive}
                  aria-controls={`meta-tabpanel-${tab.id}`}
                  className={`admin-subtab${isActive ? ' is-active' : ''}`}
                  onClick={() => setActiveTab(tab.id)}
                >
                  <span>{tab.label}</span>
                  {tab.id === 'versions' && (
                    <span className="badge badge-neutral">{loadedVersions.length}</span>
                  )}
                </button>
              );
            })}
          </div>

          <div
            role="tabpanel"
            id={`meta-tabpanel-${activeTab}`}
            aria-labelledby={`meta-tab-${activeTab}`}
            className="page"
          >
            {activeTab === 'details' && (
              <MetadataFieldsEditorPanel
                client={client}
                loadedDoc={loadedDoc}
                unlocking={unlocking}
                onMetadataUpdated={handleMetadataUpdated}
                onUnlockFields={handleUnlockFields}
                onError={reportError}
              />
            )}

            {activeTab === 'match' && (
              <MetadataReidentifyPanel
                key={`reid-${loadedDoc.item_id}`}
                client={client}
                loadedDoc={loadedDoc}
                providers={providers}
                applyingKey={reidApplyingKey}
                onRequestApplyCandidate={handleRequestApplyCandidate}
                onError={reportError}
              />
            )}

            {activeTab === 'versions' && (
              <>
                {loadedVersions.length > 0 && (
                  <EditionPanel
                    key={loadedDoc.item_id}
                    client={client}
                    itemId={loadedDoc.item_id}
                    versions={loadedVersions}
                    onSaved={(id, saved) => {
                      updateCachedBundle(loadedDoc.item_id, (prev) =>
                        prev?.detail?.id === loadedDoc.item_id
                          ? {
                              ...prev,
                              detail: {
                                ...prev.detail,
                                versions: prev.detail.versions?.map((v) =>
                                  v.id === id ? { ...v, ...saved } : v,
                                ),
                              },
                            }
                          : prev,
                      );
                      pushToast(
                        'ok',
                        saved.edition_key
                          ? `Updated version #${id} edition group to "${saved.edition_key}".`
                          : `Reset version #${id} to automatic edition matching.`,
                      );
                    }}
                  />
                )}

                <TimelinePreviewPanel key={loadedDoc.item_id} client={client} versions={loadedVersions} />

                <MetadataIdentityGraphPanel
                  client={client}
                  loadedDoc={loadedDoc}
                  loadedVersions={loadedVersions}
                  itemIdInput={itemIdInput}
                  merging={merging}
                  mergeResetNonce={mergeResetNonce}
                  splitting={splitting}
                  splitResult={splitResult}
                  splitResetNonce={splitResetNonce}
                  onRequestMerge={requestMergeConfirm}
                  onRequestSplit={requestSplitConfirm}
                  onLoadItemById={navigateAndLoadItem}
                  onError={reportError}
                />
              </>
            )}

            {activeTab === 'codec' && (
              <MetadataCodecPanel
                key={`codec-${loadedDoc.item_id}`}
                client={client}
                loadedDoc={loadedDoc}
                onMetadataUpdated={handleMetadataUpdated}
                onError={reportError}
              />
            )}
          </div>
        </>
      )}

      <ConfirmDialog
        open={pendingConfirm !== null}
        title={pendingConfirm?.title ?? ''}
        description={pendingConfirm?.description ?? null}
        confirmLabel={pendingConfirm?.confirmLabel}
        variant={pendingConfirm?.variant ?? 'danger'}
        busy={confirmBusy}
        onConfirm={() => pendingConfirm?.onConfirm()}
        onCancel={() => setPendingConfirm(null)}
      />
    </section>
  );
}
