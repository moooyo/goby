import { useEffect, useRef, useState } from 'react';
import type { FormEvent } from 'react';
import type { AdminClient, LibraryKind, LibrarySummary } from '../../api/adminClient';
import { AdminIcon } from '../../components/AdminIcons';
import { SheetDrawer } from '../../components/SheetDrawer';
import { LIBRARY_KINDS } from './librariesHelpers';

export interface LibraryCreatePanelProps {
  open: boolean;
  client: AdminClient;
  focusNonce?: number;
  onCreated: (library: LibrarySummary, scanAfterCreate: boolean) => Promise<void> | void;
  onError: (message: string) => void;
  onClose: () => void;
}

export function LibraryCreatePanel({
  open,
  client,
  focusNonce = 0,
  onCreated,
  onError,
  onClose,
}: LibraryCreatePanelProps) {
  const [newName, setNewName] = useState('');
  const [newKind, setNewKind] = useState<LibraryKind>('movie');
  const [newStorageUri, setNewStorageUri] = useState('');
  const [scanAfterCreate, setScanAfterCreate] = useState(true);
  const [creating, setCreating] = useState(false);
  const [formError, setFormError] = useState<string | null>(null);
  const nameInputRef = useRef<HTMLInputElement | null>(null);

  useEffect(() => {
    if (!open) {
      return;
    }
    setFormError(null);
    const timer = window.setTimeout(() => {
      nameInputRef.current?.focus({ preventScroll: true });
    }, 0);
    return () => window.clearTimeout(timer);
  }, [open, focusNonce]);

  async function handleCreateLibrary(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    const trimmedName = newName.trim();
    const trimmedUri = newStorageUri.trim();
    if (!trimmedName || !trimmedUri) {
      setFormError('请填写媒体库名称和只读媒体目录路径。');
      return;
    }

    setCreating(true);
    setFormError(null);
    try {
      const created = await client.createLibrary({
        name: trimmedName,
        kind: newKind,
        storage_uri: trimmedUri,
      });
      const shouldScan = scanAfterCreate;
      setNewName('');
      setNewStorageUri('');
      setNewKind('movie');
      setScanAfterCreate(true);
      await onCreated(created, shouldScan);
    } catch (err: unknown) {
      const msg = err instanceof Error ? err.message : '添加媒体库失败，请稍后重试。';
      setFormError(msg);
      onError(msg);
    } finally {
      setCreating(false);
    }
  }

  const canSubmit = Boolean(newName.trim() && newStorageUri.trim()) && !creating;

  return (
    <SheetDrawer
      open={open}
      onClose={creating ? () => undefined : onClose}
      width={480}
      eyebrow="媒体库"
      title="添加媒体库"
      subtitle="将只读媒体目录注册为媒体库，供已连接的客户端浏览与播放。"
      footer={
        <>
          <button
            type="button"
            className="btn btn-ghost"
            onClick={onClose}
            disabled={creating}
          >
            取消
          </button>
          <button
            type="submit"
            form="create-library-form"
            className="btn btn-primary"
            disabled={!canSubmit}
          >
            <AdminIcon name="plus" size={15} />
            <span>{creating ? '正在添加…' : '添加媒体库'}</span>
          </button>
        </>
      }
    >
      <form id="create-library-form" className="form-stack lib-sheet-form" onSubmit={handleCreateLibrary}>
        {formError && (
          <div className="alert alert-err" role="alert">
            {formError}
          </div>
        )}

        <div className="field">
          <label htmlFor="create-library-name">媒体库名称</label>
          <input
            ref={nameInputRef}
            id="create-library-name"
            type="text"
            placeholder="例如：纪录片"
            value={newName}
            onChange={(e) => setNewName(e.target.value)}
            disabled={creating}
            required
          />
        </div>

        <div className="field">
          <label htmlFor="create-library-kind">内容类型</label>
          <select
            id="create-library-kind"
            value={newKind}
            onChange={(e) => setNewKind(e.target.value as LibraryKind)}
            disabled={creating}
          >
            {LIBRARY_KINDS.map((opt) => (
              <option key={opt.value} value={opt.value}>
                {opt.label}
              </option>
            ))}
          </select>
          <span className="field-help">决定元数据匹配方式及客户端内的分类展示。</span>
        </div>

        <div className="field">
          <label htmlFor="create-library-path">只读媒体目录</label>
          <input
            id="create-library-path"
            type="text"
            className="mono"
            spellCheck={false}
            placeholder="/media/shows"
            value={newStorageUri}
            onChange={(e) => setNewStorageUri(e.target.value)}
            disabled={creating}
            required
          />
          <span className="field-help">
            请输入服务器可读取的绝对目录路径。Goby 仅以只读方式扫描，不会修改或删除源媒体文件。
          </span>
        </div>

        <div className="lib-sheet-card">
          <label className="checkbox-row lib-check-block" htmlFor="create-library-scan-now">
            <input
              id="create-library-scan-now"
              type="checkbox"
              checked={scanAfterCreate}
              onChange={(e) => setScanAfterCreate(e.target.checked)}
              disabled={creating}
            />
            <span className="lib-check-copy">
              <strong>创建后立即扫描</strong>
              <small>添加完成后自动入队首次扫描任务，发现并收录目录中的媒体文件。</small>
            </span>
          </label>
        </div>
      </form>
    </SheetDrawer>
  );
}
