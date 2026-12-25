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
import '../styles/metadata.css';
import { EditionPanel } from './metadata/EditionPanel';
import { MetadataCodecPanel } from './metadata/MetadataCodecPanel';
import { MetadataFieldsEditorPanel } from './metadata/MetadataFieldsEditorPanel';
import { MetadataIdentityGraphPanel } from './metadata/MetadataIdentityGraphPanel';
import { MetadataLocatorPanel } from './metadata/MetadataLocatorPanel';
import { MetadataOverviewPanel } from './metadata/MetadataOverviewPanel';
import { MetadataReidentifyPanel } from './metadata/MetadataReidentifyPanel';
import { TimelinePreviewPanel } from './metadata/TimelinePreviewPanel';
import {
  formatArtworkSlot,
  METADATA_WORKSPACE_TABS,
  type MetadataWorkspaceTab,
} from './metadata/metadataHelpers';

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
  const mountedRef = useRef(true);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
    };
  }, []);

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
        reportError(err.message || '加载条目元数据失败。', true);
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
      setUnlocking(false);
      setSplitting(false);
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
      if (!mountedRef.current) {
        return;
      }
      if (activeItemIdRef.current === itemId) {
        setPendingConfirm(null);
      }
      const msg = unlockAll
        ? `已解锁条目 #${updated.item_id} 的全部元数据字段。`
        : `已解锁条目 #${updated.item_id} 的 ${fields.length} 项字段（当前剩余 ${updated.locked_fields.length} 项锁定）。`;
      pushToast('ok', msg);
    } catch (err: unknown) {
      if (!mountedRef.current) {
        return;
      }
      const msg = err instanceof Error ? err.message : '解锁元数据字段失败。';
      if (activeItemIdRef.current === itemId) {
        reportError(msg, true);
        setPendingConfirm(null);
      }
    } finally {
      if (mountedRef.current && activeItemIdRef.current === itemId) {
        setUnlocking(false);
      }
    }
  }

  function handleUnlockFields(fields: string[], unlockAll: boolean) {
    if (!loadedDoc) {
      reportError('请先加载媒体条目后再执行解锁操作。');
      return;
    }
    if (unlockAll) {
      const targetId = loadedDoc.item_id;
      const lockedCount = loadedDoc.locked_fields.length;
      setPendingConfirm({
        title: `确认解锁条目 #${targetId} 的全部字段？`,
        description: (
          <>
            解锁全部 <strong>{lockedCount}</strong> 项已锁定字段后，后续本地 NFO 导入或在线刮削可能会覆盖您在条目{' '}
            <code>#{targetId}</code> 上的手动修改。
          </>
        ),
        confirmLabel: '确认全部解锁',
        cancelLabel: '取消',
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
      const msg = `已将「${cand.title}」（${cand.provider} · ${cand.external_id}）应用到条目 #${updated.item_id}（保留 ${updated.locked_fields.length} 项锁定字段）。`;
      pushToast('ok', msg);
    } catch (err: unknown) {
      const msg = err instanceof Error ? err.message : '应用在线匹配结果失败。';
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
      reportError('请先加载媒体条目后再应用在线匹配。');
      return;
    }
    const targetId = loadedDoc.item_id;
    const lockedCount = loadedDoc.locked_fields.length;
    if (unlockAll || lockedCount > 0) {
      setPendingConfirm({
        title: `确认将在线匹配结果应用到条目 #${targetId}？`,
        description: (
          <>
            即将把「<strong>{cand.title}</strong>」（
            <code>
              {cand.provider} · {cand.external_id}
            </code>
            ）的在线元数据应用到条目 <code>#{targetId}</code>。
            {unlockAll ? (
              <>
                已勾选「全部解锁」——当前{' '}
                {lockedCount > 0 ? <strong>{lockedCount}</strong> : '所有'} 项已锁定字段将被解锁并由在线结果覆盖。
              </>
            ) : (
              <>
                该条目当前有 <strong>{lockedCount}</strong> 项已锁定字段，应用时会予以保留，仅更新未锁定字段。
              </>
            )}
          </>
        ),
        confirmLabel: unlockAll ? '全部解锁并应用' : '确认应用',
        cancelLabel: '取消',
        variant: unlockAll ? 'danger' : 'primary',
        onConfirm: () => void executeApplyCandidate(targetId, cand, unlockAll),
      });
      return;
    }
    void executeApplyCandidate(targetId, cand, false);
  }

  async function executeMerge(targetId: number, sourceIds: number[]) {
    const startItemId = activeItemIdRef.current;
    setMerging(true);
    setActionError(null);
    try {
      const res = await client.mergeItems({
        target_item_id: targetId,
        source_item_ids: sourceIds,
      });
      queryCache.invalidateMany([['metadata', 'item', res.target_item_id], 'diagnostics']);
      if (!mountedRef.current) {
        return;
      }
      const sameContext =
        activeItemIdRef.current === startItemId || activeItemIdRef.current === targetId;
      if (sameContext) {
        setPendingConfirm(null);
        setMergeResetNonce((n) => n + 1);
      }
      const msg = `已将 ${res.merged_source_ids.length} 个来源条目合并到 #${res.target_item_id}：迁移 ${res.moved_versions} 个版本、合并 ${res.merged_playstates} 条观看进度。`;
      pushToast('ok', msg);
    } catch (err: unknown) {
      if (!mountedRef.current) {
        return;
      }
      const msg = err instanceof Error ? err.message : '合并媒体条目失败。';
      if (activeItemIdRef.current === startItemId || activeItemIdRef.current === targetId) {
        reportError(msg, true);
        setPendingConfirm(null);
      }
    } finally {
      if (mountedRef.current) {
        setMerging(false);
      }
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
      void client
        .getCatalogItem(sourceItemId)
        .then((det) => {
          updateCachedBundle(sourceItemId, (prev) =>
            prev ? { ...prev, detail: det } : prev,
          );
        })
        .catch(() => {});
      if (!mountedRef.current) {
        return;
      }
      if (activeItemIdRef.current === sourceItemId) {
        setSplitResult(res);
        setPendingConfirm(null);
        setSplitResetNonce((n) => n + 1);
      }
      const msg = `已将版本 #${res.moved_version_id} 从条目 #${res.source_item_id} 拆分为新条目 #${res.new_item_id}（已复制 ${res.copied_playstates} 条观看进度）。`;
      pushToast('ok', msg);
    } catch (err: unknown) {
      if (!mountedRef.current) {
        return;
      }
      const msg = err instanceof Error ? err.message : '拆分媒体版本失败。';
      if (activeItemIdRef.current === sourceItemId) {
        reportError(msg, true);
        setPendingConfirm(null);
      }
    } finally {
      if (mountedRef.current && activeItemIdRef.current === sourceItemId) {
        setSplitting(false);
      }
    }
  }

  async function executeUploadArtwork(itemId: number, slot: ArtworkSlot, file: File) {
    const slotLabel = formatArtworkSlot(slot);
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
        `已上传条目 #${updated.item_id} 的自定义${slotLabel}（图片字段已自动锁定）。`,
      );
    } catch (err: unknown) {
      const msg = err instanceof Error ? err.message : `上传${slotLabel}失败。`;
      reportError(msg, true);
    } finally {
      if (activeItemIdRef.current === itemId) {
        setArtworkBusySlot(null);
      }
    }
  }

  async function executeDeleteArtwork(itemId: number, slot: ArtworkSlot) {
    const slotLabel = formatArtworkSlot(slot);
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
      pushToast('ok', `已移除条目 #${updated.item_id} 的${slotLabel}。`);
    } catch (err: unknown) {
      const msg = err instanceof Error ? err.message : `移除${slotLabel}失败。`;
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
      title: `确认将所选条目无损合并到条目 #${targetId}？`,
      description: (
        <>
          来源条目 <code>{sourceIds.map((id) => `#${id}`).join('、')}</code> 将合并到目标条目{' '}
          <code>#{targetId}</code>。所有媒体版本、观看进度、合集归属和外部编号都会在事务内迁移，随后移除来源条目。
        </>
      ),
      confirmLabel: '确认合并',
      cancelLabel: '取消',
      variant: 'danger',
      onConfirm: () => void executeMerge(targetId, sourceIds),
    });
  }

  function requestSplitConfirm(sourceItemId: number, versionId: number, title?: string) {
    setPendingConfirm({
      title: `确认将版本 #${versionId} 从条目 #${sourceItemId} 拆出？`,
      description: (
        <>
          版本 <code>#{versionId}</code> 将从条目 <code>#{sourceItemId}</code> 拆分为独立的新条目
          {title ? (
            <>
              ，片名为 <strong>「{title}」</strong>
            </>
          ) : null}
          ，用户观看进度将无损复制。
        </>
      ),
      confirmLabel: '确认拆分',
      cancelLabel: '取消',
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
          <h1 className="page-title">元数据与版本</h1>
          <p className="page-subtitle">
            查看和编辑条目元数据、设置字段锁定、重新匹配在线信息、管理海报背景图以及处理多版本合并与拆分。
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
              请在上方按片名搜索或输入条目编号，即可编辑元数据、管理图片、重新识别在线信息、处理版本分组或导入 NFO。
            </div>
          </div>

          <details className="panel collapsible-panel">
            <summary className="collapsible-summary">
              <strong>按数字编号合并条目</strong>
              <span className="muted">无需先加载条目，直接按编号无损合并</span>
            </summary>
            <div className="collapsible-body">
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
            </div>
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
              const slotLabel = formatArtworkSlot(slot);
              setPendingConfirm({
                title: `确认移除条目 #${targetId} 的${slotLabel}？`,
                description: (
                  <>
                    将清除条目 <code>#{targetId}</code> 的{slotLabel}绑定。图片字段仍保持锁定，在您手动解锁之前，后台刮削不会覆盖此设置。
                  </>
                ),
                confirmLabel: '确认移除',
                cancelLabel: '取消',
                variant: 'danger',
                onConfirm: () => void executeDeleteArtwork(targetId, slot),
              });
            }}
            onArtworkValidationError={(msg) => reportError(msg, true)}
          />

          <div className="admin-subtabs" role="tablist" aria-label="元数据工作区">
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
                          ? `已将版本 #${id} 的分组更新为「${saved.edition_key}」。`
                          : `已将版本 #${id} 恢复为自动版本匹配。`,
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
        cancelLabel={pendingConfirm?.cancelLabel ?? '取消'}
        variant={pendingConfirm?.variant ?? 'danger'}
        busy={confirmBusy}
        onConfirm={() => pendingConfirm?.onConfirm()}
        onCancel={() => setPendingConfirm(null)}
      />
    </section>
  );
}
