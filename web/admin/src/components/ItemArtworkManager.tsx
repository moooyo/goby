import { useRef, useState } from 'react';
import type { ChangeEvent, DragEvent } from 'react';
import type { ArtworkSlot } from '../api/adminClient';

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
    return 'Selected artwork file is empty.';
  }
  if (file.size > MAX_ARTWORK_UPLOAD_BYTES) {
    return 'Artwork file exceeds the 32 MiB upload limit.';
  }
  const hasValidMime = Boolean(file.type && ACCEPTED_MIME_TYPES.has(file.type.toLowerCase()));
  const hasValidExt = ACCEPTED_EXT_RE.test(file.name);
  if (!hasValidMime && !hasValidExt) {
    return 'Only JPEG, PNG, and WebP artwork images are supported.';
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
    label: 'Poster',
    hint: '2:3 vertical cover · JPG / PNG / WebP',
    aspectClass: 'artwork-slot__preview--poster',
  },
  {
    slot: 'backdrop',
    label: 'Backdrop',
    hint: '16:9 widescreen hero · JPG / PNG / WebP',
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
    setBrokenSlots((prev) => ({ ...prev, [`${itemId}:${slot}`]: false }));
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
        <span className="artwork-manager__label">Custom Artwork</span>
        {artworkLocked && (
          <span className="badge badge-acc" title="Locked against background scraper overwrites">
            artwork locked
          </span>
        )}
      </div>

      <div className="artwork-slots-grid">
        {PRIMARY_SLOTS.map((spec) => {
          const previewUrl = spec.slot === 'poster' ? posterUrl : backdropUrl;
          const blobKey = artworkMap?.[spec.slot];
          const hasArtwork = Boolean(blobKey || previewUrl);
          const brokenKey = `${itemId}:${spec.slot}:${previewUrl ?? ''}`;
          const isBroken = Boolean(brokenSlots[brokenKey]);
          const isBusy = busySlot === spec.slot;
          const isDragOver = dragOverSlot === spec.slot;

          return (
            <div
              key={spec.slot}
              className={`artwork-slot ${isDragOver ? 'artwork-slot--drag' : ''}`}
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
                  <div className="poster-placeholder artwork-slot__empty">
                    <span>No {spec.label}</span>
                    <span className="artwork-slot__drop-hint">Drop image here</span>
                  </div>
                )}
              </div>

              <div className="artwork-slot__meta">
                <div className="artwork-slot__title-row">
                  <strong>{spec.label}</strong>
                  {blobKey ? (
                    <span className="mono artwork-slot__key" title={blobKey}>
                      {blobKey.slice(0, 10)}…
                    </span>
                  ) : null}
                </div>
                <span className="artwork-slot__hint">{spec.hint}</span>

                <input
                  ref={(el) => {
                    inputRefs.current[spec.slot] = el;
                  }}
                  type="file"
                  accept="image/jpeg,image/png,image/webp,.jpg,.jpeg,.png,.webp"
                  style={{ display: 'none' }}
                  aria-label={`Upload ${spec.label.toLowerCase()} image`}
                  onChange={(e) => handleInputChange(spec.slot, e)}
                />

                <div className="artwork-slot__actions">
                  <button
                    type="button"
                    className="btn btn-sm"
                    disabled={busySlot !== null}
                    onClick={() => inputRefs.current[spec.slot]?.click()}
                  >
                    {isBusy ? 'Uploading…' : hasArtwork ? 'Replace' : 'Upload'}
                  </button>
                  {hasArtwork && (
                    <button
                      type="button"
                      className="btn btn-sm btn-danger"
                      disabled={busySlot !== null}
                      onClick={() => onRequestDelete(spec.slot)}
                    >
                      Remove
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
