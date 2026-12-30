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
  const [autoPosterEnabled, setAutoPosterEnabled] = useState(false);
  const [autoPreviewEnabled, setAutoPreviewEnabled] = useState(false);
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
        auto_poster_enabled: newKind !== 'music' && autoPosterEnabled,
        auto_preview_enabled: newKind !== 'music' && autoPreviewEnabled,
      });
      const shouldScan = scanAfterCreate;
      setNewName('');
      setNewStorageUri('');
      setNewKind('movie');
      setAutoPosterEnabled(false);
      setAutoPreviewEnabled(false);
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

        {newKind !== 'music' && (
          <div className="lib-sheet-card form-stack">
            <label className="checkbox-row lib-check-block" htmlFor="create-library-auto-poster">
              <input
                id="create-library-auto-poster"
                type="checkbox"
                checked={autoPosterEnabled}
                onChange={(e) => setAutoPosterEnabled(e.target.checked)}
                disabled={creating}
              />
              <span className="lib-check-copy">
                <strong>无封面时自动从视频抽帧</strong>
                <small>在无本地 sidecar 与在线封面时，自动从视频 15%/25%/40% 挑选清晰非黑帧填充封面与背景。</small>
              </span>
            </label>
            <label className="checkbox-row lib-check-block" htmlFor="create-library-auto-preview">
              <input
                id="create-library-auto-preview"
                type="checkbox"
                checked={autoPreviewEnabled}
                onChange={(e) => setAutoPreviewEnabled(e.target.checked)}
                disabled={creating}
              />
              <span className="lib-check-copy">
                <strong>后台自动生成悬停预览短片</strong>
                <small>空闲时多段拼剪轻量静音 H.264 短片存本地缓存，供卡片浮窗与首页/详情页动态预览（播放优先让路）。</small>
              </span>
            </label>
          </div>
        )}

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
