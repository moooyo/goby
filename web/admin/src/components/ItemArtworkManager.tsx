import { useRef, useState } from 'react';
import type { ChangeEvent, DragEvent } from 'react';
import type { ArtworkSlot } from '../api/adminClient';
import {
  artworkBrokenSlotKey,
  clearBrokenArtworkSlot,
} from '../pages/metadata/metadataHelpers';
import { AdminIcon } from './AdminIcons';

export const MAX_ARTWORK_UPLOAD_BYTES = 32 * 1024 * 1024;

export interface ItemArtworkManagerProps {
  itemId: number;
  itemTitle: string;
  posterUrl?: string;
  backdropUrl?: string;
  artworkMap?: Record<string, string>;
  artworkLocked: boolean;
  busySlot: ArtworkSlot | null;
  onUpload: (slot: ArtworkSlot, file: File) => void;
  onRequestDelete: (slot: ArtworkSlot) => void;
  onValidationError: (message: string) => void;
}

const ACCEPTED_MIME_TYPES = new Set(['image/jpeg', 'image/png', 'image/webp']);
const ACCEPTED_EXT_RE = /\.(jpe?g|png|webp)$/i;

export function validateArtworkFile(file: File): string | null {
  if (file.size <= 0) {
    return '所选图片文件为空。';
  }
  if (file.size > MAX_ARTWORK_UPLOAD_BYTES) {
    return '图片文件超过 32 MiB 上传大小上限。';
  }
  const hasValidMime = Boolean(file.type && ACCEPTED_MIME_TYPES.has(file.type.toLowerCase()));
  const hasValidExt = ACCEPTED_EXT_RE.test(file.name);
  if (!hasValidMime && !hasValidExt) {
    return '仅支持 JPG、PNG 或 WebP 格式的图片。';
  }
  return null;
}

interface SlotSpec {
  slot: ArtworkSlot;
  label: string;
  hint: string;
  aspectClass: 'artwork-slot__preview--poster' | 'artwork-slot__preview--backdrop';
}

const PRIMARY_SLOTS: ReadonlyArray<SlotSpec> = [
  {
    slot: 'poster',
    label: '海报',
    hint: '2:3 竖版封面 · JPG / PNG / WebP',
    aspectClass: 'artwork-slot__preview--poster',
  },
  {
    slot: 'backdrop',
    label: '背景图',
    hint: '16:9 宽屏背景 · JPG / PNG / WebP',
    aspectClass: 'artwork-slot__preview--backdrop',
  },
];

export function ItemArtworkManager({
  itemId,
  itemTitle,
  posterUrl,
  backdropUrl,
  artworkMap,
  artworkLocked,
  busySlot,
  onUpload,
  onRequestDelete,
  onValidationError,
}: ItemArtworkManagerProps) {
  const [dragOverSlot, setDragOverSlot] = useState<ArtworkSlot | null>(null);
  const [brokenSlots, setBrokenSlots] = useState<Record<string, boolean>>({});
  const inputRefs = useRef<Partial<Record<ArtworkSlot, HTMLInputElement | null>>>({});

  function handlePickedFile(slot: ArtworkSlot, file: File | undefined) {
    if (!file) return;
    const err = validateArtworkFile(file);
    if (err) {
      onValidationError(err);
      return;
    }
    setBrokenSlots((prev) => clearBrokenArtworkSlot(prev, itemId, slot));
    onUpload(slot, file);
  }

  function handleInputChange(slot: ArtworkSlot, event: ChangeEvent<HTMLInputElement>) {
    const file = event.target.files?.[0];
    event.target.value = '';
    handlePickedFile(slot, file);
  }

  function handleDrop(slot: ArtworkSlot, event: DragEvent<HTMLDivElement>) {
    event.preventDefault();
    setDragOverSlot(null);
    const file = event.dataTransfer?.files?.[0];
    handlePickedFile(slot, file);
  }

  return (
    <div className="artwork-manager" data-testid="artwork-manager">
      <div className="artwork-manager__header">
        <span className="artwork-manager__label">条目图片</span>
        {artworkLocked && (
          <span className="badge badge-acc" title="已锁定（刮削时保持不变）">
            已锁定（刮削时保持不变）
          </span>
        )}
      </div>

      <div className="artwork-slots-grid">
        {PRIMARY_SLOTS.map((spec) => {
          const previewUrl = spec.slot === 'poster' ? posterUrl : backdropUrl;
          const blobKey = artworkMap?.[spec.slot];
          const hasArtwork = Boolean(blobKey || previewUrl);
          const brokenKey = artworkBrokenSlotKey(itemId, spec.slot, previewUrl);
          const isBroken = Boolean(brokenSlots[brokenKey]);
          const isBusy = busySlot === spec.slot;
          const isDragOver = dragOverSlot === spec.slot;

          return (
            <div
              key={spec.slot}
              className={`artwork-slot${isDragOver ? ' artwork-slot--drag' : ''}`}
              data-testid={`artwork-slot-${spec.slot}`}
              onDragOver={(e) => {
                e.preventDefault();
                e.dataTransfer.dropEffect = 'copy';
                if (dragOverSlot !== spec.slot) {
                  setDragOverSlot(spec.slot);
                }
              }}
              onDragLeave={() => {
                if (dragOverSlot === spec.slot) {
                  setDragOverSlot(null);
                }
              }}
              onDrop={(e) => handleDrop(spec.slot, e)}
            >
              <div className={`artwork-slot__preview ${spec.aspectClass}`}>
                {previewUrl && !isBroken ? (
                  <img
                    src={previewUrl}
                    alt={`${itemTitle} ${spec.label}`}
                    className={`artwork-slot__img ${
                      spec.slot === 'poster' ? 'item-poster-thumb' : 'item-backdrop-thumb'
                    }`}
                    onError={() =>
                      setBrokenSlots((prev) => ({ ...prev, [brokenKey]: true }))
                    }
                  />
                ) : (
                  <button
                    type="button"
                    className="poster-placeholder artwork-slot__empty"
                    disabled={busySlot !== null}
                    onClick={() => inputRefs.current[spec.slot]?.click()}
                  >
                    <AdminIcon name="plus" size={20} />
                    <span className="artwork-slot__empty-title">
                      {hasArtwork ? `${spec.label}预览暂不可用` : `尚未设置${spec.label}`}
                    </span>
                    <span className="artwork-slot__drop-hint">拖拽图片到此处或点击上传</span>
                  </button>
                )}
              </div>

              <div className="artwork-slot__meta">
                <div className="artwork-slot__title-row">
                  <strong>{spec.label}</strong>
                  <span className={`badge ${hasArtwork ? 'badge-ok' : 'badge-neutral'}`}>
                    {hasArtwork ? '当前已设置' : '未设置'}
                  </span>
                </div>
                <span className="artwork-slot__hint">{spec.hint}</span>

                <input
                  ref={(el) => {
                    inputRefs.current[spec.slot] = el;
                  }}
                  type="file"
                  accept="image/jpeg,image/png,image/webp,.jpg,.jpeg,.png,.webp"
                  style={{ display: 'none' }}
                  aria-label={`上传${spec.label}图片`}
                  onChange={(e) => handleInputChange(spec.slot, e)}
                />

                <div className="artwork-slot__actions">
                  <button
                    type="button"
                    className="btn btn-sm"
                    disabled={busySlot !== null}
                    onClick={() => inputRefs.current[spec.slot]?.click()}
                  >
                    {isBusy ? '上传中…' : hasArtwork ? '替换图片' : '上传图片'}
                  </button>
                  {hasArtwork && (
                    <button
                      type="button"
                      className="btn btn-sm btn-danger"
                      disabled={busySlot !== null}
                      onClick={() => onRequestDelete(spec.slot)}
                    >
                      <AdminIcon name="trash" size={14} />
                      移除
                    </button>
                  )}
                </div>
              </div>
            </div>
          );
        })}
      </div>
    </div>
  );
}
