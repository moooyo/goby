import { EditionPanel } from './metadata/EditionPanel';
import { useCallback, useEffect, useRef, useState } from 'react';
import { AdminApiError } from '../api/adminClient';
import type {
  AdminClient,
  ArtworkSlot,
  CatalogItemDetail,
  MetadataCandidate,
  MetadataDocument,
  SplitVersionResponse,
} from '../api/adminClient';
import { useToast } from '../components/ToastStack';
import { MetadataCodecPanel } from './metadata/MetadataCodecPanel';
import { MetadataConfirmDialog } from './metadata/MetadataConfirmDialog';
import { MetadataFieldsEditorPanel } from './metadata/MetadataFieldsEditorPanel';
import { MetadataIdentityGraphPanel } from './metadata/MetadataIdentityGraphPanel';
import { MetadataLocatorPanel } from './metadata/MetadataLocatorPanel';
import { MetadataOverviewPanel } from './metadata/MetadataOverviewPanel';
import { MetadataReidentifyPanel } from './metadata/MetadataReidentifyPanel';
import {
  METADATA_WORKSPACE_TABS,
  type MetadataWorkspaceTab,
  type PendingMetadataConfirm,
} from './metadata/metadataHelpers';

export interface MetadataPageProps {
  client: AdminClient;
  initialItemId?: number;
  onItemLoaded?: (itemId: number) => void;
  onUnauthorized: () => void;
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
  const [activeTab, setActiveTab] = useState<MetadataWorkspaceTab>('details');
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const [providers, setProviders] = useState<string[]>([]);
  const [unlocking, setUnlocking] = useState(false);
  const [reidApplyingKey, setReidApplyingKey] = useState<string | null>(null);
  const [artworkBusySlot, setArtworkBusySlot] = useState<ArtworkSlot | null>(null);

  const [merging, setMerging] = useState(false);
  const [mergeResetNonce, setMergeResetNonce] = useState(0);

  const [splitting, setSplitting] = useState(false);
  const [splitResult, setSplitResult] = useState<SplitVersionResponse | null>(null);
  const [splitResetNonce, setSplitResetNonce] = useState(0);

  const [pendingConfirm, setPendingConfirm] = useState<PendingMetadataConfirm | null>(null);
  const lastDeepLinkedIdRef = useRef<number | undefined>(undefined);
  const requestSeqRef = useRef(0);

  const reportError = useCallback(
    (msg: string | null, toast = false) => {
      setError(msg);
      if (msg && toast) {
        pushToast('err', msg);
      }
    },
    [pushToast],
  );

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

  const loadItemById = useCallback(
    async (itemId: number) => {
      const reqId = ++requestSeqRef.current;
      setLoading(true);
      setError(null);
      setArtworkBusySlot(null);
      setReidApplyingKey(null);
      setSplitResult(null);
      setSplitResetNonce((n) => n + 1);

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
        setLoadedDoc(doc);
        setLoadedItemDetail(detailSettled.status === 'fulfilled' ? detailSettled.value : null);
        onItemLoaded?.(doc.item_id);
      } catch (err: unknown) {
        if (reqId !== requestSeqRef.current) {
          return;
        }
        if (err instanceof AdminApiError && err.status === 401) {
          onUnauthorized();
          return;
        }
        const msg = err instanceof Error ? err.message : 'Failed to load item metadata.';
        reportError(msg, true);
      } finally {
        if (reqId === requestSeqRef.current) {
          setLoading(false);
        }
      }
    },
    [client, onItemLoaded, onUnauthorized, reportError],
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
      void loadItemById(initialItemId);
    }
  }, [initialItemId, loadItemById]);

  const navigateAndLoadItem = useCallback(
    (itemId: number) => {
      setItemIdInput(String(itemId));
      lastDeepLinkedIdRef.current = itemId;
      void loadItemById(itemId);
    },
    [loadItemById],
  );

  const handleMetadataUpdated = useCallback(
    (doc: MetadataDocument, message: string) => {
      setLoadedDoc(doc);
      pushToast('ok', message);
    },
    [pushToast],
  );

  async function executeUnlockFields(itemId: number, fields: string[], unlockAll: boolean) {
    setUnlocking(true);
    setError(null);
    try {
      const updated = await client.unlockItemMetadataFields(itemId, {
        fields: unlockAll ? undefined : fields,
        unlock_all: unlockAll,
      });
      setLoadedDoc(updated);
      setPendingConfirm(null);
      const msg = unlockAll
        ? `Unlocked all metadata fields for item #${updated.item_id}.`
        : `Unlocked ${fields.length} field(s) for item #${updated.item_id} (${updated.locked_fields.length} still locked).`;
      pushToast('ok', msg);
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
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
      setPendingConfirm({
        kind: 'unlock_all',
        itemId: loadedDoc.item_id,
        lockedCount: loadedDoc.locked_fields.length,
      });
      return;
    }
    void executeUnlockFields(loadedDoc.item_id, fields, false);
  }

  function handleRequestApplyCandidate(cand: MetadataCandidate, unlockAll: boolean) {
    if (!loadedDoc) {
      reportError('Load a catalog item first before applying a provider match.');
      return;
    }
    const lockedCount = loadedDoc.locked_fields.length;
    if (unlockAll || lockedCount > 0) {
      setPendingConfirm({
        kind: 'apply_match',
        itemId: loadedDoc.item_id,
        candidate: cand,
        unlockAll,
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
    try {
      const updated = await client.scrapeItemMetadata(itemId, {
        provider: cand.provider,
        external_id: cand.external_id,
        unlock_all: unlockAll,
      });
      if (seqAtStart !== requestSeqRef.current) {
        return;
      }
      setLoadedDoc(updated);
      setPendingConfirm(null);
      void client
        .getCatalogItem(updated.item_id)
        .then((det) => {
          if (seqAtStart === requestSeqRef.current) {
            setLoadedItemDetail(det);
          }
        })
        .catch(() => {});
      const msg = `Applied match "${cand.title}" (${cand.provider}:${cand.external_id}) to item #${updated.item_id} (${updated.locked_fields.length} locked fields).`;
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
      reportError(msg, true);
      setPendingConfirm(null);
    } finally {
      if (seqAtStart === requestSeqRef.current) {
        setReidApplyingKey(null);
      }
    }
  }

  async function executeMerge(targetId: number, sourceIds: number[]) {
    setMerging(true);
    setError(null);
    try {
      const res = await client.mergeItems({
        target_item_id: targetId,
        source_item_ids: sourceIds,
      });
      setPendingConfirm(null);
      setMergeResetNonce((n) => n + 1);
      const msg = `Merged ${res.merged_source_ids.length} source item(s) into #${res.target_item_id}: moved ${res.moved_versions} version(s), merged ${res.merged_playstates} playstate(s).`;
      pushToast('ok', msg);
      if (loadedDoc?.item_id === res.target_item_id) {
        void loadItemById(res.target_item_id);
      }
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      const msg = err instanceof Error ? err.message : 'Failed to merge catalog items.';
      reportError(msg, true);
      setPendingConfirm(null);
    } finally {
      setMerging(false);
    }
  }

  async function executeSplitVersion(sourceItemId: number, versionId: number, newTitle?: string) {
    const seqAtStart = requestSeqRef.current;
    setSplitting(true);
    setError(null);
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
      if (loadedDoc?.item_id === sourceItemId) {
        void client
          .getCatalogItem(sourceItemId)
          .then((det) => {
            if (seqAtStart === requestSeqRef.current) {
              setLoadedItemDetail(det);
            }
          })
          .catch(() => {});
      }
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      const msg = err instanceof Error ? err.message : 'Failed to split media version.';
      reportError(msg, true);
      setPendingConfirm(null);
    } finally {
      setSplitting(false);
    }
  }

  async function executeUploadArtwork(itemId: number, slot: ArtworkSlot, file: File) {
    const seqAtStart = requestSeqRef.current;
    setArtworkBusySlot(slot);
    setError(null);
    try {
      const updated = await client.uploadItemArtwork(itemId, slot, file);
      if (seqAtStart !== requestSeqRef.current) {
        return;
      }
      setLoadedDoc(updated);
      try {
        const det = await client.getCatalogItem(updated.item_id);
        if (seqAtStart === requestSeqRef.current) {
          setLoadedItemDetail(det);
        }
      } catch {
        // Keep metadata state even if catalog detail refresh fails transiently.
      }
      pushToast(
        'ok',
        `Uploaded custom ${slot} artwork for item #${updated.item_id} (artwork field locked).`,
      );
    } catch (err: unknown) {
      if (seqAtStart !== requestSeqRef.current) {
        return;
      }
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      const msg = err instanceof Error ? err.message : `Failed to upload ${slot} artwork.`;
      reportError(msg, true);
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
    try {
      const updated = await client.deleteItemArtwork(itemId, slot);
      if (seqAtStart !== requestSeqRef.current) {
        return;
      }
      setLoadedDoc(updated);
      setPendingConfirm(null);
      try {
        const det = await client.getCatalogItem(updated.item_id);
        if (seqAtStart === requestSeqRef.current) {
          setLoadedItemDetail(det);
        }
      } catch {
        // Ignore transient detail refresh errors.
      }
      pushToast('ok', `Removed ${slot} artwork from item #${updated.item_id}.`);
    } catch (err: unknown) {
      if (seqAtStart !== requestSeqRef.current) {
        return;
      }
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      const msg = err instanceof Error ? err.message : `Failed to remove ${slot} artwork.`;
      reportError(msg, true);
      setPendingConfirm(null);
    } finally {
      if (seqAtStart === requestSeqRef.current) {
        setArtworkBusySlot(null);
      }
    }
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
            Inspect, edit, field-lock, re-identify, and import/export item metadata using the{' '}
            <code>goby</code>, <code>emby_nfo</code>, and <code>plex</code> codecs.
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
        onUnauthorized={onUnauthorized}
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
              onRequestMerge={(targetId, sourceIds) =>
                setPendingConfirm({ kind: 'merge', targetId, sourceIds })
              }
              onRequestSplit={(sourceItemId, versionId, title) =>
                setPendingConfirm({ kind: 'split', sourceItemId, versionId, title })
              }
              onLoadItemById={navigateAndLoadItem}
              onError={reportError}
              onUnauthorized={onUnauthorized}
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
            onRequestDeleteArtwork={(slot) =>
              setPendingConfirm({ kind: 'delete_artwork', itemId: loadedDoc.item_id, slot })
            }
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
                onUnauthorized={onUnauthorized}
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
                onUnauthorized={onUnauthorized}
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
                    onUnauthorized={onUnauthorized}
                    onSaved={(id, saved) => {
                      setLoadedItemDetail((item) =>
                        item?.id === loadedDoc.item_id
                          ? {
                              ...item,
                              versions: item.versions?.map((v) =>
                                v.id === id ? { ...v, ...saved } : v,
                              ),
                            }
                          : item,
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
                  onRequestMerge={(targetId, sourceIds) =>
                    setPendingConfirm({ kind: 'merge', targetId, sourceIds })
                  }
                  onRequestSplit={(sourceItemId, versionId, title) =>
                    setPendingConfirm({ kind: 'split', sourceItemId, versionId, title })
                  }
                  onLoadItemById={navigateAndLoadItem}
                  onError={reportError}
                  onUnauthorized={onUnauthorized}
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
                onUnauthorized={onUnauthorized}
              />
            )}
          </div>
        </>
      )}

      <MetadataConfirmDialog
        pendingConfirm={pendingConfirm}
        busy={confirmBusy}
        onConfirm={(confirm) => {
          if (confirm.kind === 'unlock_all') {
            void executeUnlockFields(confirm.itemId, [], true);
          } else if (confirm.kind === 'apply_match') {
            void executeApplyCandidate(confirm.itemId, confirm.candidate, confirm.unlockAll);
          } else if (confirm.kind === 'merge') {
            void executeMerge(confirm.targetId, confirm.sourceIds);
          } else if (confirm.kind === 'split') {
            void executeSplitVersion(confirm.sourceItemId, confirm.versionId, confirm.title);
          } else if (confirm.kind === 'delete_artwork') {
            void executeDeleteArtwork(confirm.itemId, confirm.slot);
          }
        }}
        onCancel={() => setPendingConfirm(null)}
      />
    </section>
  );
}
