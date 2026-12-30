import { useEffect, useRef, useState } from 'react';
import type { FormEvent } from 'react';
import type { AdminClient, LibrarySummary, OrderingScheme } from '../../api/adminClient';
import { AdminIcon } from '../../components/AdminIcons';
import { SheetDrawer } from '../../components/SheetDrawer';
import { formatLibraryKind, ORDERING_SCHEMES } from './librariesHelpers';

export interface LibraryEditPanelProps {
  client: AdminClient;
  library: LibrarySummary | null;
  focusNonce: number;
  forceScan: boolean;
  scanBusy: boolean;
  scanPrefix: string;
  onScanPrefixChange: (value: string) => void;
  onScanSubpath: (library: LibrarySummary, force: boolean, prefix: string) => void;
  onUpdated: (updated: LibrarySummary) => void;
  onNotify?: (message: string) => void;
  onError: (message: string) => void;
  onClose: () => void;
}

export function LibraryEditPanel({
  client,
  library,
  focusNonce,
  forceScan,
  scanBusy,
  scanPrefix,
  onScanPrefixChange,
  onScanSubpath,
  onUpdated,
  onNotify,
  onError,
  onClose,
}: LibraryEditPanelProps) {
  const [editName, setEditName] = useState(library?.name ?? '');
  const [editOrdering, setEditOrdering] = useState<'' | OrderingScheme>(
    library?.default_ordering_scheme ?? '',
  );
  const [editAutoPoster, setEditAutoPoster] = useState(library?.auto_poster_enabled ?? false);
  const [editAutoPreview, setEditAutoPreview] = useState(library?.auto_preview_enabled ?? false);
  const [backfillForce, setBackfillForce] = useState(false);
  const [backfillBusy, setBackfillBusy] = useState<'posters' | 'previews' | null>(null);
  const [backfillStatus, setBackfillStatus] = useState<string | null>(null);
  const [subpathForce, setSubpathForce] = useState(forceScan);
  const [savingEdit, setSavingEdit] = useState(false);
  const [formError, setFormError] = useState<string | null>(null);
  const nameInputRef = useRef<HTMLInputElement | null>(null);

  useEffect(() => {
    if (!library) {
      return;
    }
    setEditName(library.name);
    setEditOrdering(library.default_ordering_scheme ?? '');
    setEditAutoPoster(Boolean(library.auto_poster_enabled));
    setEditAutoPreview(Boolean(library.auto_preview_enabled));
    setBackfillForce(false);
    setBackfillStatus(null);
    setSubpathForce(forceScan);
    setFormError(null);
    const timer = window.setTimeout(() => {
      nameInputRef.current?.focus({ preventScroll: true });
    }, 0);
    return () => window.clearTimeout(timer);
  }, [
    library?.id,
    library?.name,
    library?.default_ordering_scheme,
    library?.auto_poster_enabled,
    library?.auto_preview_enabled,
    focusNonce,
    forceScan,
  ]);

  async function handleSaveLibraryEdit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (!library) {
      return;
    }
    const trimmedName = editName.trim();
    if (!trimmedName) {
      setFormError('请填写媒体库名称。');
      return;
    }
    setSavingEdit(true);
    setFormError(null);
    try {
      const updated = await client.updateLibrary(library.id, {
        name: trimmedName,
        default_ordering_scheme: editOrdering || undefined,
        ...(library.kind !== 'music'
          ? {
              auto_poster_enabled: editAutoPoster,
              auto_preview_enabled: editAutoPreview,
            }
          : {}),
      });
      onUpdated(updated);
    } catch (err: unknown) {
      const msg = err instanceof Error ? err.message : '保存媒体库设置失败，请稍后重试。';
      setFormError(msg);
      onError(msg);
    } finally {
      setSavingEdit(false);
    }
  }

  async function handleBackfillMedia(kind: 'posters' | 'previews') {
    if (!library || backfillBusy) {
      return;
    }
    setBackfillBusy(kind);
    setBackfillStatus(null);
    try {
      const res = await client.backfillLibraryMedia(library.id, {
        posters: kind === 'posters',
        previews: kind === 'previews',
        force: backfillForce,
      });
      const count = kind === 'posters' ? res.posters_reset : res.previews_reset;
      const label = kind === 'posters' ? '自动抽帧封面' : '悬停预览短片';
      const msg =
        count > 0
          ? `已为 ${count.toLocaleString('zh-CN')} 个视频安排后台${label}生成（播放时自动让路）。`
          : `当前没有需要补齐的${label}条目。`;
      setBackfillStatus(msg);
      onNotify?.(msg);
    } catch (err: unknown) {
      const msg = err instanceof Error ? err.message : '触发后台生成失败，请稍后重试。';
      setBackfillStatus(null);
      onError(msg);
    } finally {
      setBackfillBusy(null);
    }
  }

  function handleSubpathSubmit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (!library || !scanPrefix.trim() || scanBusy) {
      return;
    }
    onScanSubpath(library, subpathForce, scanPrefix);
  }

  const trimmedName = editName.trim();
  const hasChanges = Boolean(
    library &&
      (trimmedName !== library.name ||
        editOrdering !== (library.default_ordering_scheme ?? '') ||
        (library.kind !== 'music' &&
          (editAutoPoster !== Boolean(library.auto_poster_enabled) ||
            editAutoPreview !== Boolean(library.auto_preview_enabled)))),
  );

  return (
    <SheetDrawer
      open={library !== null}
      onClose={savingEdit ? () => undefined : onClose}
      width={500}
      eyebrow="媒体库设置"
      title={library ? library.name : '编辑媒体库'}
      subtitle={
        library ? (
          <span className="lib-sheet-subtitle">
            <span>编号 #{library.id}</span>
            <span>·</span>
            <span>{formatLibraryKind(library.kind)}</span>
            <span>·</span>
            <code className="mono" translate="no">
              {library.storage_uri}
            </code>
          </span>
        ) : undefined
      }
      footer={
        <>
          <span className="sheet-footer-note">
            {hasChanges ? '有未保存的更改' : '当前设置已是最新'}
          </span>
          <button
            type="button"
            className="btn btn-ghost"
            onClick={onClose}
            disabled={savingEdit}
          >
            取消
          </button>
          <button
            type="submit"
            form="edit-library-form"
            className="btn btn-primary"
            disabled={savingEdit || !trimmedName}
          >
            {savingEdit ? '正在保存…' : '保存更改'}
          </button>
        </>
      }
    >
      {library && (
        <div className="lib-sheet-sections">
          <form
            id="edit-library-form"
            className="form-stack lib-sheet-form"
            onSubmit={handleSaveLibraryEdit}
          >
            {formError && (
              <div className="alert alert-err" role="alert">
                {formError}
              </div>
            )}

            <div className="field">
              <label htmlFor="edit-library-name">媒体库名称</label>
              <input
                ref={nameInputRef}
                id="edit-library-name"
                type="text"
                value={editName}
                onChange={(e) => setEditName(e.target.value)}
                disabled={savingEdit}
                required
              />
            </div>

            <div className="field">
              <label htmlFor="edit-library-ordering">默认排序规则（可选）</label>
              <select
                id="edit-library-ordering"
                value={editOrdering}
                onChange={(e) => setEditOrdering(e.target.value as '' | OrderingScheme)}
                disabled={savingEdit}
              >
                {ORDERING_SCHEMES.map((opt) => (
                  <option key={opt.value || 'default'} value={opt.value}>
                    {opt.label}
                  </option>
                ))}
              </select>
              <span className="field-help">
                用于剧集分集排列方式；留作默认时保持服务器原有排序策略。
              </span>
            </div>

            {library.kind !== 'music' && (
              <div className="lib-sheet-card form-stack">
                <label className="checkbox-row lib-check-block" htmlFor="edit-library-auto-poster">
                  <input
                    id="edit-library-auto-poster"
                    type="checkbox"
                    checked={editAutoPoster}
                    onChange={(e) => setEditAutoPoster(e.target.checked)}
                    disabled={savingEdit}
                  />
                  <span className="lib-check-copy">
                    <strong>无封面时自动从视频抽帧</strong>
                    <small>从视频 15%/25%/40% 自动挑选清晰非黑帧填充封面与背景，绝不覆盖本地图或刮削结果。</small>
                  </span>
                </label>
                <label className="checkbox-row lib-check-block" htmlFor="edit-library-auto-preview">
                  <input
                    id="edit-library-auto-preview"
                    type="checkbox"
                    checked={editAutoPreview}
                    onChange={(e) => setEditAutoPreview(e.target.checked)}
                    disabled={savingEdit}
                  />
                  <span className="lib-check-copy">
                    <strong>后台自动生成悬停预览短片</strong>
                    <small>空闲时后台多段拼剪静音 H.264 短片存本地缓存，供卡片浮窗与首页/详情页预览（播放优先让路）。</small>
                  </span>
                </label>
              </div>
            )}
          </form>

          {library.kind !== 'music' && (
            <section className="lib-sheet-card form-stack" aria-labelledby="auto-media-backfill-title">
              <h3 id="auto-media-backfill-title" className="lib-sheet-section-title">
                封面与悬停预览补跑
              </h3>
              <p className="field-help">
                开启上方开关并保存后，新旧视频都会在后台空闲期自动补齐；此处可立即重试失败项或强制重新生成。
              </p>
              <label className="checkbox-row" htmlFor={`lib-backfill-force-${library.id}`}>
                <input
                  id={`lib-backfill-force-${library.id}`}
                  type="checkbox"
                  checked={backfillForce}
                  onChange={(e) => setBackfillForce(e.target.checked)}
                  disabled={backfillBusy !== null}
                />
                <span>强制重新生成（仅更新自动生成项，保留手工素材与本地封面）</span>
              </label>
              <div className="action-row">
                <button
                  type="button"
                  className="btn btn-ghost btn-sm"
                  disabled={!library.auto_poster_enabled || backfillBusy !== null}
                  title={!library.auto_poster_enabled ? '请先勾选并保存「无封面时自动从视频抽帧」' : undefined}
                  onClick={() => void handleBackfillMedia('posters')}
                >
                  <AdminIcon name="refresh" size={14} />
                  <span>{backfillBusy === 'posters' ? '正在提交…' : '补齐缺失封面'}</span>
                </button>
                <button
                  type="button"
                  className="btn btn-ghost btn-sm"
                  disabled={!library.auto_preview_enabled || backfillBusy !== null}
                  title={!library.auto_preview_enabled ? '请先勾选并保存「后台自动生成悬停预览短片」' : undefined}
                  onClick={() => void handleBackfillMedia('previews')}
                >
                  <AdminIcon name="refresh" size={14} />
                  <span>{backfillBusy === 'previews' ? '正在提交…' : '生成悬停预览短片'}</span>
                </button>
              </div>
              {backfillStatus && (
                <div className="alert alert-ok" role="status">
                  {backfillStatus}
                </div>
              )}
            </section>
          )}

          <section className="lib-sheet-card" aria-label="媒体库概览信息">
            <h3 className="lib-sheet-section-title">目录与收录概览</h3>
            <dl className="lib-meta-dl">
              <div className="lib-meta-row">
                <dt>内容类型</dt>
                <dd>{formatLibraryKind(library.kind)}</dd>
              </div>
              <div className="lib-meta-row">
                <dt>已收录条目</dt>
                <dd className="mono">{library.item_count.toLocaleString('zh-CN')}</dd>
              </div>
              <div className="lib-meta-row">
                <dt>只读目录</dt>
                <dd className="mono lib-meta-path" translate="no">
                  {library.storage_uri}
                </dd>
              </div>
            </dl>
          </section>

          <section className="lib-sheet-card" aria-labelledby="subpath-scan-title">
            <h3 id="subpath-scan-title" className="lib-sheet-section-title">
              子路径扫描
            </h3>
            <p className="field-help">
              仅扫描 <code className="mono" translate="no">{library.storage_uri}</code> 下的指定相对子目录，无需扫描整个媒体库。
            </p>
            <form className="form-stack" onSubmit={handleSubpathSubmit}>
              <div className="field">
                <label htmlFor={`lib-prefix-${library.id}`}>相对子路径前缀</label>
                <input
                  id={`lib-prefix-${library.id}`}
                  type="text"
                  className="prefix-input"
                  spellCheck={false}
                  placeholder="例如：Action/2025"
                  value={scanPrefix}
                  onChange={(e) => onScanPrefixChange(e.target.value)}
                  disabled={scanBusy}
                />
              </div>
              <label className="checkbox-row" htmlFor={`lib-subpath-force-${library.id}`}>
                <input
                  id={`lib-subpath-force-${library.id}`}
                  type="checkbox"
                  checked={subpathForce}
                  onChange={(e) => setSubpathForce(e.target.checked)}
                  disabled={scanBusy}
                />
                <span>强制全量刷新该子路径</span>
              </label>
              <div className="action-row">
                <button
                  type="submit"
                  className="btn btn-primary btn-sm"
                  disabled={scanBusy || !scanPrefix.trim()}
                >
                  <AdminIcon name="scan" size={14} />
                  <span>{scanBusy ? '正在入队…' : '扫描子路径'}</span>
                </button>
                {scanPrefix && (
                  <button
                    type="button"
                    className="btn btn-ghost btn-sm"
                    disabled={scanBusy}
                    onClick={() => onScanPrefixChange('')}
                  >
                    清空
                  </button>
                )}
              </div>
            </form>
          </section>
        </div>
      )}
    </SheetDrawer>
  );
}
