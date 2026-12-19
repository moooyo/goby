import { useEffect, useMemo, useState } from 'react';
import type { FormEvent } from 'react';
import type {
  AdminClient,
  ItemSummary,
  MediaVersion,
  MetadataDocument,
  SplitVersionResult,
} from '../../api/adminClient';
import { AdminIcon } from '../../components/AdminIcons';
import { describeMediaVersion, formatItemKind, parsePositiveIdList } from './metadataHelpers';

export interface MetadataIdentityGraphPanelProps {
  client: AdminClient;
  loadedDoc: MetadataDocument | null;
  loadedVersions: MediaVersion[];
  itemIdInput: string;
  embedded?: boolean;
  merging: boolean;
  mergeResetNonce: number;
  splitting: boolean;
  splitResult: SplitVersionResult | null;
  splitResetNonce: number;
  onRequestMerge: (targetId: number, sourceIds: number[]) => void;
  onRequestSplit: (sourceItemId: number, versionId: number, title?: string) => void;
  onLoadItemById: (itemId: number) => void;
  onError: (message: string | null, toast?: boolean) => void;
}

export function MetadataIdentityGraphPanel({
  client,
  loadedDoc,
  loadedVersions,
  itemIdInput,
  embedded = false,
  merging,
  mergeResetNonce,
  splitting,
  splitResult,
  splitResetNonce,
  onRequestMerge,
  onRequestSplit,
  onLoadItemById,
  onError,
}: MetadataIdentityGraphPanelProps) {
  const [mergeTargetId, setMergeTargetId] = useState(loadedDoc ? String(loadedDoc.item_id) : '');
  const [mergeSourceIdsInput, setMergeSourceIdsInput] = useState('');
  const [mergeSourceTitles, setMergeSourceTitles] = useState<Record<number, string>>({});
  const [mergeSearchQuery, setMergeSearchQuery] = useState('');
  const [mergeSearchResults, setMergeSearchResults] = useState<ItemSummary[]>([]);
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
      const msg = err instanceof Error ? err.message : '搜索待合并条目失败。';
      onError(msg, true);
    } finally {
      setMergeSearching(false);
    }
  }

  function handleAddMergeSourceItem(item: ItemSummary) {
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

    const rawTarget =
      mergeTargetId.trim() || (loadedDoc ? String(loadedDoc.item_id) : itemIdInput.trim());
    const targetId = /^\d+$/.test(rawTarget) ? Number.parseInt(rawTarget, 10) : NaN;
    if (!Number.isSafeInteger(targetId) || targetId <= 0) {
      onError('请输入有效的正整数目标条目编号。');
      return;
    }

    const sourceIds = parsePositiveIdList(mergeSourceIdsInput);
    if (!sourceIds || sourceIds.length === 0) {
      onError('请选择或输入至少一个正整数来源条目编号。');
      return;
    }
    if (sourceIds.includes(targetId)) {
      onError(`目标条目 #${targetId} 不能同时出现在来源条目列表中。`);
      return;
    }

    onRequestMerge(targetId, sourceIds);
  }

  function handleRequestSplitVersion(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    onError(null);

    if (!loadedDoc) {
      onError('请先加载媒体条目后再拆分版本。');
      return;
    }
    const rawVersion = effectiveSplitVersionRaw.trim();
    const versionId = /^\d+$/.test(rawVersion) ? Number.parseInt(rawVersion, 10) : NaN;
    if (!Number.isSafeInteger(versionId) || versionId <= 0) {
      onError('请选择已关联版本或输入有效的正整数版本编号。');
      return;
    }

    onRequestSplit(loadedDoc.item_id, versionId, splitTitleInput.trim() || undefined);
  }

  return (
    <div className={embedded ? 'form-stack' : 'panel'}>
      <div className="panel-header">
        <div>
          <h2 className="panel-title">条目合并与版本拆分</h2>
          <p className="panel-subtitle">
            在事务内无损合并重复条目，或将多版本条目中的单个版本拆分为独立条目，用户的观看进度会自动合并或保留。
          </p>
        </div>
      </div>

      <div className="split-grid">
        <div className="subpanel">
          <div>
            <h3 className="subpanel-title">合并重复条目</h3>
            <p className="panel-subtitle">
              将来源条目的媒体版本、观看进度、合集归属和外部编号迁移到同一媒体库及同类型的目标条目中。
            </p>
          </div>

          <form className="inline-form" onSubmit={handleMergeSearch}>
            <div className="field field-grow">
              <label htmlFor="merge-search-query">查找待合并来源条目</label>
              <input
                id="merge-search-query"
                className="input"
                type="text"
                placeholder="搜索重复条目片名以加入列表…"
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
              <AdminIcon name="search" size={14} />
              {mergeSearching ? '查找中…' : '查找'}
            </button>
          </form>

          {mergeHasSearched && (
            mergeSearchResults.length === 0 ? (
              <div className="muted-mono">
                未找到与「{mergeSearchQuery.trim()}」匹配的媒体条目。
              </div>
            ) : (
              <div className="search-results-list" role="list">
                {mergeSearchResults.map((item) => {
                  const alreadyAdded = parsedMergeSourceIds.includes(item.id);
                  const isTarget = String(item.id) === mergeTargetId.trim();
                  return (
                    <div key={item.id} className="search-result-item merge-result-row" role="listitem">
                      <span className="search-result-title">
                        {item.title}{' '}
                        <span className="muted-mono">
                          {item.release_year ? `(${item.release_year}) ` : ''}#{item.id}
                        </span>
                      </span>
                      <span className="search-result-meta">
                        <span className="badge badge-acc">{formatItemKind(item.kind)}</span>
                        <button
                          type="button"
                          className="btn btn-ghost btn-sm"
                          disabled={alreadyAdded || isTarget}
                          onClick={() => handleAddMergeSourceItem(item)}
                        >
                          {isTarget ? '目标条目' : alreadyAdded ? '已添加' : '添加来源'}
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
              <label htmlFor="merge-target-id">目标条目编号（保留）</label>
              <input
                id="merge-target-id"
                className="input mono"
                type="number"
                min={1}
                step={1}
                placeholder={loadedDoc ? String(loadedDoc.item_id) : '例如 10'}
                value={mergeTargetId}
                onChange={(e) => setMergeTargetId(e.target.value)}
                disabled={merging}
                required
              />
            </div>

            {parsedMergeSourceIds.length > 0 && (
              <div className="chip-list" aria-label="已选待合并来源条目">
                {parsedMergeSourceIds.map((id) => (
                  <span key={id} className="item-chip">
                    <span>
                      {mergeSourceTitles[id] ? `${mergeSourceTitles[id]} ` : '条目 '}
                      <code>#{id}</code>
                    </span>
                    <button
                      type="button"
                      className="item-chip-remove"
                      aria-label={`移除条目 #${id}`}
                      onClick={() => handleRemoveMergeSourceId(id)}
                    >
                      &times;
                    </button>
                  </span>
                ))}
              </div>
            )}

            <div className="field">
              <label htmlFor="merge-source-ids">待合并来源条目编号（逗号分隔）</label>
              <input
                id="merge-source-ids"
                type="text"
                className="input mono"
                placeholder="例如 11, 12"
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
                预览并确认合并
              </button>
            </div>
          </form>
        </div>

        <div className="subpanel">
          <div>
            <h3 className="subpanel-title">拆分媒体版本</h3>
            <p className="panel-subtitle">
              {loadedDoc ? (
                <>
                  从条目 <code>#{loadedDoc.item_id}</code> 中拆出单个媒体版本并创建独立条目，同时无损复制用户观看进度。
                </>
              ) : (
                '请先在上方加载媒体条目，再查看并拆分其关联的媒体版本。'
              )}
            </p>
          </div>

          {!loadedDoc ? (
            <div className="empty-state">
              加载媒体条目后即可在此拆分多版本文件。
            </div>
          ) : (
            <>
              <form className="form-stack" onSubmit={handleRequestSplitVersion}>
                {loadedVersions.length > 0 && (
                  <div className="field">
                    <label htmlFor="split-version-select">选择已关联版本</label>
                    <select
                      id="split-version-select"
                      className="select"
                      value={splitVersionSelect}
                      onChange={(e) => setSplitVersionSelect(e.target.value)}
                      disabled={splitting}
                    >
                      {loadedVersions.map((ver) => {
                        const info = describeMediaVersion(ver);
                        return (
                          <option key={ver.id} value={String(ver.id)}>
                            #{ver.id} · {ver.label || '默认版本'}（{info.summary}）— {info.filePath}
                          </option>
                        );
                      })}
                      <option value="__manual__">手动输入版本编号…</option>
                    </select>
                  </div>
                )}

                {(loadedVersions.length === 0 || splitVersionSelect === '__manual__') && (
                  <div className="field">
                    <label htmlFor="split-version-id">待拆分版本编号</label>
                    <input
                      id="split-version-id"
                      className="input mono"
                      type="number"
                      min={1}
                      step={1}
                      placeholder="例如 305"
                      value={splitVersionManual}
                      onChange={(e) => setSplitVersionManual(e.target.value)}
                      disabled={splitting}
                      required
                    />
                  </div>
                )}

                <div className="field">
                  <label htmlFor="split-title">新条目片名（可选）</label>
                  <input
                    id="split-title"
                    className="input"
                    type="text"
                    placeholder="留空则沿用原条目片名"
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
                    {splitting ? '正在拆分…' : '拆分版本'}
                  </button>
                </div>
              </form>

              {splitResult && (
                <div className="alert alert-ok" role="status">
                  <div>
                    已从条目 <code>#{splitResult.source_item_id}</code> 拆出版本{' '}
                    <code>#{splitResult.moved_version_id}</code>，创建新条目{' '}
                    <code>#{splitResult.new_item_id}</code>（已复制{' '}
                    <strong>{splitResult.copied_playstates}</strong> 条观看进度）。
                  </div>
                  <div className="action-row" style={{ marginTop: 8 }}>
                    <button
                      type="button"
                      className="btn btn-ghost btn-sm"
                      onClick={() => onLoadItemById(splitResult.new_item_id)}
                    >
                      加载新条目 #{splitResult.new_item_id}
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
