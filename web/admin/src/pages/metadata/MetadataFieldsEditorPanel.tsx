import { useEffect, useMemo, useRef, useState } from 'react';
import type { FormEvent } from 'react';
import { LOCKABLE_METADATA_FIELDS } from '../../lib/presets';
import type {
  AdminClient,
  CanonicalKind,
  CanonicalMetadata,
  MetadataDocument,
} from '../../api/adminClient';
import { AdminIcon } from '../../components/AdminIcons';
import { parseExternalIdsStrict } from '../../lib/adminHelpers';
import {
  csvToList,
  formatExternalIds,
  formatExternalIdsError,
  formatItemKind,
  formatMetadataFieldLabel,
  ITEM_KINDS,
  listToCsv,
} from './metadataHelpers';

export interface MetadataFieldsEditorPanelProps {
  client: AdminClient;
  loadedDoc: MetadataDocument;
  unlocking: boolean;
  onMetadataUpdated: (doc: MetadataDocument, message: string) => void;
  onUnlockFields: (fields: string[], unlockAll: boolean) => void;
  onError: (message: string | null, toast?: boolean) => void;
}

interface MetadataFormSnapshot {
  kind: CanonicalKind;
  title: string;
  sortTitle: string;
  originalTitle: string;
  tagline: string;
  overview: string;
  releaseYear: string;
  premiereDate: string;
  parentalRating: string;
  communityRating: string;
  genresCsv: string;
  tagsCsv: string;
  studiosCsv: string;
  externalIdsText: string;
  lockedFields: string[];
}

function buildSnapshotFromDoc(doc: MetadataDocument): MetadataFormSnapshot {
  const meta = doc.metadata ?? ({} as Partial<CanonicalMetadata>);
  return {
    kind: (meta.kind as CanonicalKind) || 'movie',
    title: meta.title ?? '',
    sortTitle: meta.sort_title ?? '',
    originalTitle: meta.original_title ?? '',
    tagline: meta.tagline ?? '',
    overview: meta.overview ?? '',
    releaseYear: meta.release_year ? String(meta.release_year) : '',
    premiereDate: meta.premiere_date ?? '',
    parentalRating: meta.parental_rating ?? '',
    communityRating:
      meta.community_rating !== undefined && meta.community_rating !== 0
        ? String(meta.community_rating)
        : '',
    genresCsv: listToCsv(meta.genres),
    tagsCsv: listToCsv(meta.tags),
    studiosCsv: listToCsv(meta.studios),
    externalIdsText: formatExternalIds(meta.external_ids),
    lockedFields: [...(doc.locked_fields ?? [])],
  };
}

function sameStringSet(a: readonly string[], b: readonly string[]): boolean {
  if (a.length !== b.length) {
    return false;
  }
  const setB = new Set(b);
  return a.every((item) => setB.has(item));
}

function sameTextFields(a: MetadataFormSnapshot, b: MetadataFormSnapshot): boolean {
  return (
    a.kind === b.kind &&
    a.title === b.title &&
    a.sortTitle === b.sortTitle &&
    a.originalTitle === b.originalTitle &&
    a.tagline === b.tagline &&
    a.overview === b.overview &&
    a.releaseYear === b.releaseYear &&
    a.premiereDate === b.premiereDate &&
    a.parentalRating === b.parentalRating &&
    a.communityRating === b.communityRating &&
    a.genresCsv === b.genresCsv &&
    a.tagsCsv === b.tagsCsv &&
    a.studiosCsv === b.studiosCsv &&
    a.externalIdsText === b.externalIdsText
  );
}

function snapshotsEqual(a: MetadataFormSnapshot, b: MetadataFormSnapshot): boolean {
  return sameTextFields(a, b) && sameStringSet(a.lockedFields, b.lockedFields);
}

export function MetadataFieldsEditorPanel({
  client,
  loadedDoc,
  unlocking,
  onMetadataUpdated,
  onUnlockFields,
  onError,
}: MetadataFieldsEditorPanelProps) {
  const initialSnapshot = useMemo(() => buildSnapshotFromDoc(loadedDoc), [loadedDoc]);

  const [kind, setKind] = useState<CanonicalKind>(initialSnapshot.kind);
  const [title, setTitle] = useState(initialSnapshot.title);
  const [sortTitle, setSortTitle] = useState(initialSnapshot.sortTitle);
  const [originalTitle, setOriginalTitle] = useState(initialSnapshot.originalTitle);
  const [tagline, setTagline] = useState(initialSnapshot.tagline);
  const [overview, setOverview] = useState(initialSnapshot.overview);
  const [releaseYear, setReleaseYear] = useState(initialSnapshot.releaseYear);
  const [premiereDate, setPremiereDate] = useState(initialSnapshot.premiereDate);
  const [parentalRating, setParentalRating] = useState(initialSnapshot.parentalRating);
  const [communityRating, setCommunityRating] = useState(initialSnapshot.communityRating);
  const [genresCsv, setGenresCsv] = useState(initialSnapshot.genresCsv);
  const [tagsCsv, setTagsCsv] = useState(initialSnapshot.tagsCsv);
  const [studiosCsv, setStudiosCsv] = useState(initialSnapshot.studiosCsv);
  const [externalIdsText, setExternalIdsText] = useState(initialSnapshot.externalIdsText);
  const [lockedFields, setLockedFields] = useState<string[]>(initialSnapshot.lockedFields);
  const [saving, setSaving] = useState(false);

  const mountedRef = useRef(true);
  const itemIdRef = useRef(loadedDoc.item_id);
  itemIdRef.current = loadedDoc.item_id;

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
    };
  }, []);

  const syncedRef = useRef<{ itemId: number; snapshot: MetadataFormSnapshot }>({
    itemId: loadedDoc.item_id,
    snapshot: initialSnapshot,
  });
  const currentDraftRef = useRef<MetadataFormSnapshot>(initialSnapshot);
  currentDraftRef.current = {
    kind,
    title,
    sortTitle,
    originalTitle,
    tagline,
    overview,
    releaseYear,
    premiereDate,
    parentalRating,
    communityRating,
    genresCsv,
    tagsCsv,
    studiosCsv,
    externalIdsText,
    lockedFields,
  };

  function applySnapshot(snapshot: MetadataFormSnapshot) {
    setKind(snapshot.kind);
    setTitle(snapshot.title);
    setSortTitle(snapshot.sortTitle);
    setOriginalTitle(snapshot.originalTitle);
    setTagline(snapshot.tagline);
    setOverview(snapshot.overview);
    setReleaseYear(snapshot.releaseYear);
    setPremiereDate(snapshot.premiereDate);
    setParentalRating(snapshot.parentalRating);
    setCommunityRating(snapshot.communityRating);
    setGenresCsv(snapshot.genresCsv);
    setTagsCsv(snapshot.tagsCsv);
    setStudiosCsv(snapshot.studiosCsv);
    setExternalIdsText(snapshot.externalIdsText);
    setLockedFields([...snapshot.lockedFields]);
  }

  useEffect(() => {
    const prev = syncedRef.current;
    const itemChanged = prev.itemId !== loadedDoc.item_id;
    const wasClean = snapshotsEqual(currentDraftRef.current, prev.snapshot);
    syncedRef.current = { itemId: loadedDoc.item_id, snapshot: initialSnapshot };

    if (itemChanged || wasClean) {
      if (itemChanged) {
        setSaving(false);
      }
      applySnapshot(initialSnapshot);
      return;
    }

    // Same item with unsaved text edits (e.g. artwork upload/delete or field unlock):
    // preserve local draft fields, only reflecting server-side lock changes if locks were clean.
    if (
      sameStringSet(currentDraftRef.current.lockedFields, prev.snapshot.lockedFields) &&
      !sameStringSet(initialSnapshot.lockedFields, prev.snapshot.lockedFields)
    ) {
      setLockedFields([...initialSnapshot.lockedFields]);
    }
  }, [loadedDoc.item_id, initialSnapshot]);

  const externalIdsValidation = useMemo(
    () => parseExternalIdsStrict(externalIdsText),
    [externalIdsText],
  );

  const isDirty = useMemo(
    () =>
      kind !== initialSnapshot.kind ||
      title !== initialSnapshot.title ||
      sortTitle !== initialSnapshot.sortTitle ||
      originalTitle !== initialSnapshot.originalTitle ||
      tagline !== initialSnapshot.tagline ||
      overview !== initialSnapshot.overview ||
      releaseYear !== initialSnapshot.releaseYear ||
      premiereDate !== initialSnapshot.premiereDate ||
      parentalRating !== initialSnapshot.parentalRating ||
      communityRating !== initialSnapshot.communityRating ||
      genresCsv !== initialSnapshot.genresCsv ||
      tagsCsv !== initialSnapshot.tagsCsv ||
      studiosCsv !== initialSnapshot.studiosCsv ||
      externalIdsText !== initialSnapshot.externalIdsText ||
      !sameStringSet(lockedFields, initialSnapshot.lockedFields),
    [
      kind,
      title,
      sortTitle,
      originalTitle,
      tagline,
      overview,
      releaseYear,
      premiereDate,
      parentalRating,
      communityRating,
      genresCsv,
      tagsCsv,
      studiosCsv,
      externalIdsText,
      lockedFields,
      initialSnapshot,
    ],
  );

  function toggleLock(field: string) {
    setLockedFields((prev) =>
      prev.includes(field) ? prev.filter((f) => f !== field) : [...prev, field],
    );
  }

  function handleDiscard() {
    applySnapshot(initialSnapshot);
    onError(null);
  }

  function renderFieldHeader(htmlFor: string, label: string, lockKey?: string) {
    const isLocked = lockKey ? lockedFields.includes(lockKey) : false;
    return (
      <div className="field-label-row">
        <label htmlFor={htmlFor}>{label}</label>
        {lockKey && (
          <button
            type="button"
            className={`field-lock-pill${isLocked ? ' is-locked' : ''}`}
            aria-pressed={isLocked}
            title={isLocked ? '已锁定（刮削时保持不变）' : '点击锁定此字段'}
            onClick={() => toggleLock(lockKey)}
          >
            {isLocked ? '已锁定' : '自动'}
          </button>
        )}
      </div>
    );
  }

  async function handleSaveMetadata(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    const savedItemId = loadedDoc.item_id;

    const parsedYear = releaseYear.trim() ? Number.parseInt(releaseYear.trim(), 10) : undefined;
    if (parsedYear !== undefined && (!Number.isFinite(parsedYear) || parsedYear < 0)) {
      onError('年份必须为有效的非负整数。');
      return;
    }
    const parsedRating = communityRating.trim()
      ? Number.parseFloat(communityRating.trim())
      : undefined;
    if (parsedRating !== undefined && !Number.isFinite(parsedRating)) {
      onError('社区评分必须为有效数字。');
      return;
    }
    if (externalIdsValidation.errors.length > 0) {
      onError(`外部编号格式无效：${formatExternalIdsError(externalIdsValidation.errors[0])}`);
      return;
    }

    const base = loadedDoc.metadata;
    const nextMeta: CanonicalMetadata = {
      ...base,
      format: 'goby.meta.v1',
      version: 1,
      kind,
      title: title.trim() || undefined,
      sort_title: sortTitle.trim() || undefined,
      original_title: originalTitle.trim() || undefined,
      tagline: tagline.trim() || undefined,
      overview: overview.trim() || undefined,
      release_year: parsedYear,
      premiere_date: premiereDate.trim() || undefined,
      parental_rating: parentalRating.trim() || undefined,
      community_rating: parsedRating,
      genres: csvToList(genresCsv),
      tags: csvToList(tagsCsv),
      studios: csvToList(studiosCsv),
      external_ids: externalIdsValidation.value,
    };

    setSaving(true);
    onError(null);
    try {
      const updated = await client.updateItemMetadata(savedItemId, {
        metadata: nextMeta,
        lock_fields: lockedFields,
      });
      if (!mountedRef.current) {
        return;
      }
      if (itemIdRef.current === savedItemId) {
        const savedSnapshot = buildSnapshotFromDoc(updated);
        syncedRef.current = { itemId: updated.item_id, snapshot: savedSnapshot };
        applySnapshot(savedSnapshot);
      }
      onMetadataUpdated(
        updated,
        `已保存条目 #${updated.item_id} 的元数据（${updated.locked_fields.length} 项字段已锁定）。`,
      );
    } catch (err: unknown) {
      if (mountedRef.current && itemIdRef.current === savedItemId) {
        const msg = err instanceof Error ? err.message : '保存元数据失败。';
        onError(msg, true);
      }
    } finally {
      if (mountedRef.current && itemIdRef.current === savedItemId) {
        setSaving(false);
      }
    }
  }

  return (
    <div className="panel">
      <div className="panel-header">
        <div>
          <h2 className="panel-title">元数据字段与锁定设置</h2>
          <p className="panel-subtitle">
            正在编辑条目 <code>#{loadedDoc.item_id}</code>。已锁定的字段在后续刮削或导入 NFO 时将保持不变。
          </p>
        </div>
      </div>

      <form className="form-grid" onSubmit={handleSaveMetadata}>
        <div className="field">
          <label htmlFor="meta-kind">条目类型</label>
          <select
            id="meta-kind"
            className="select"
            value={kind}
            onChange={(e) => setKind(e.target.value as CanonicalKind)}
          >
            {ITEM_KINDS.map((k) => (
              <option key={k} value={k}>
                {formatItemKind(k)}
              </option>
            ))}
          </select>
        </div>

        <div className="field">
          {renderFieldHeader('meta-title', '片名', 'title')}
          <input
            id="meta-title"
            className="input"
            type="text"
            value={title}
            onChange={(e) => setTitle(e.target.value)}
          />
        </div>

        <div className="field">
          {renderFieldHeader('meta-sort-title', '排序名', 'sort_title')}
          <input
            id="meta-sort-title"
            className="input"
            type="text"
            value={sortTitle}
            onChange={(e) => setSortTitle(e.target.value)}
          />
        </div>

        <div className="field">
          {renderFieldHeader('meta-original-title', '原名', 'original_title')}
          <input
            id="meta-original-title"
            className="input"
            type="text"
            value={originalTitle}
            onChange={(e) => setOriginalTitle(e.target.value)}
          />
        </div>

        <div className="field">
          {renderFieldHeader('meta-release-year', '年份', 'release_year')}
          <input
            id="meta-release-year"
            className="input mono"
            type="number"
            min={0}
            step={1}
            value={releaseYear}
            onChange={(e) => setReleaseYear(e.target.value)}
          />
        </div>

        <div className="field">
          {renderFieldHeader('meta-premiere-date', '上映日期（YYYY-MM-DD）', 'premiere_date')}
          <input
            id="meta-premiere-date"
            className="input mono"
            type="text"
            placeholder="例如 2024-05-10"
            value={premiereDate}
            onChange={(e) => setPremiereDate(e.target.value)}
          />
        </div>

        <div className="field">
          {renderFieldHeader('meta-parental', '内容分级', 'parental_rating')}
          <input
            id="meta-parental"
            className="input"
            type="text"
            placeholder="例如 PG-13"
            value={parentalRating}
            onChange={(e) => setParentalRating(e.target.value)}
          />
        </div>

        <div className="field">
          {renderFieldHeader('meta-community-rating', '社区评分', 'community_rating')}
          <input
            id="meta-community-rating"
            className="input mono"
            type="number"
            step="0.1"
            min={0}
            max={10}
            value={communityRating}
            onChange={(e) => setCommunityRating(e.target.value)}
          />
        </div>

        <div className="field field-wide">
          {renderFieldHeader('meta-tagline', '宣传语', 'tagline')}
          <input
            id="meta-tagline"
            className="input"
            type="text"
            value={tagline}
            onChange={(e) => setTagline(e.target.value)}
          />
        </div>

        <div className="field field-wide">
          {renderFieldHeader('meta-overview', '简介', 'overview')}
          <textarea
            id="meta-overview"
            className="textarea"
            rows={4}
            value={overview}
            onChange={(e) => setOverview(e.target.value)}
          />
        </div>

        <div className="field">
          {renderFieldHeader('meta-genres', '类型（逗号分隔）', 'genres')}
          <input
            id="meta-genres"
            className="input"
            type="text"
            placeholder="例如 科幻, 冒险"
            value={genresCsv}
            onChange={(e) => setGenresCsv(e.target.value)}
          />
        </div>

        <div className="field">
          {renderFieldHeader('meta-tags', '标签（逗号分隔）', 'tags')}
          <input
            id="meta-tags"
            className="input"
            type="text"
            placeholder="例如 院线, 经典"
            value={tagsCsv}
            onChange={(e) => setTagsCsv(e.target.value)}
          />
        </div>

        <div className="field">
          {renderFieldHeader('meta-studios', '出品方（逗号分隔）', 'studios')}
          <input
            id="meta-studios"
            className="input"
            type="text"
            value={studiosCsv}
            onChange={(e) => setStudiosCsv(e.target.value)}
          />
        </div>

        <div className="field">
          {renderFieldHeader('meta-external-ids', '外部编号（每行一项：提供方=编号）', 'external_ids')}
          <textarea
            id="meta-external-ids"
            className="textarea mono"
            rows={3}
            placeholder={'tmdb=12345\nimdb=tt0133093'}
            value={externalIdsText}
            aria-invalid={externalIdsValidation.errors.length > 0 ? 'true' : undefined}
            onChange={(e) => setExternalIdsText(e.target.value)}
          />
          {externalIdsValidation.errors.length > 0 && (
            <div className="field-error" role="alert">
              {formatExternalIdsError(externalIdsValidation.errors[0])}
              {externalIdsValidation.errors.length > 1
                ? `（另有 ${externalIdsValidation.errors.length - 1} 处格式问题）`
                : ''}
            </div>
          )}
        </div>

        <div className="field field-wide">
          <div className="picker-header">
            <div>
              <span className="field-group-label">字段锁定（{lockedFields.length} 项）</span>
              <span className="field-help lock-section-hint">
                已锁定（刮削时保持不变）
              </span>
            </div>
            {loadedDoc.locked_fields.length > 0 && (() => {
              const deselected = loadedDoc.locked_fields.filter(
                (f) => !lockedFields.includes(f),
              );
              return (
                <div className="action-row">
                  {deselected.length > 0 && (
                    <button
                      type="button"
                      className="btn btn-ghost btn-sm"
                      disabled={unlocking}
                      onClick={() => onUnlockFields(deselected, false)}
                    >
                      {unlocking ? '正在解锁…' : `立即解锁已取消项 (${deselected.length})`}
                    </button>
                  )}
                  <button
                    type="button"
                    className="btn btn-danger btn-sm"
                    disabled={unlocking}
                    onClick={() => onUnlockFields([], true)}
                  >
                    {unlocking ? '正在解锁…' : '全部解锁'}
                  </button>
                </div>
              );
            })()}
          </div>
          <div className="lock-grid">
            {LOCKABLE_METADATA_FIELDS.map((fieldName) => {
              const isLocked = lockedFields.includes(fieldName);
              const label = formatMetadataFieldLabel(fieldName);
              return (
                <button
                  key={fieldName}
                  type="button"
                  className={`lock-chip${isLocked ? ' is-locked' : ''}`}
                  aria-pressed={isLocked}
                  title={isLocked ? `${label}：已锁定（刮削时保持不变）` : `${label}：未锁定（允许自动更新）`}
                  onClick={() => toggleLock(fieldName)}
                >
                  <span className="lock-chip__name">{label}</span>
                  <span className="lock-chip__state">{isLocked ? '已锁定' : '自动'}</span>
                </button>
              );
            })}
          </div>
        </div>

        <div className="metadata-save-bar field-wide">
          <div className={`metadata-dirty-status${isDirty ? ' is-dirty' : ''}`} role="status">
            {isDirty ? (
              <>
                <span className="status-dot is-warn" />
                <span>有未保存的更改</span>
              </>
            ) : (
              <>
                <AdminIcon name="check" size={15} />
                <span>所有更改已保存</span>
              </>
            )}
          </div>
          <div className="action-row">
            <button
              type="button"
              className="btn btn-ghost"
              disabled={saving || !isDirty}
              onClick={handleDiscard}
            >
              放弃更改
            </button>
            <button
              type="submit"
              className="btn btn-primary"
              disabled={saving || !isDirty || externalIdsValidation.errors.length > 0}
            >
              {saving ? '正在保存…' : '保存元数据'}
            </button>
          </div>
        </div>
      </form>
    </div>
  );
}
