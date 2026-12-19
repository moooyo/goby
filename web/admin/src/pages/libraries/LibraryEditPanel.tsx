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
  onError,
  onClose,
}: LibraryEditPanelProps) {
  const [editName, setEditName] = useState(library?.name ?? '');
  const [editOrdering, setEditOrdering] = useState<'' | OrderingScheme>(
    library?.default_ordering_scheme ?? '',
  );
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
    setSubpathForce(forceScan);
    setFormError(null);
    const timer = window.setTimeout(() => {
      nameInputRef.current?.focus({ preventScroll: true });
    }, 0);
    return () => window.clearTimeout(timer);
  }, [library?.id, library?.name, library?.default_ordering_scheme, focusNonce, forceScan]);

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
        editOrdering !== (library.default_ordering_scheme ?? '')),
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
          </form>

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
