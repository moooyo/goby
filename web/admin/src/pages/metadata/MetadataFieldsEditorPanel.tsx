import { useEffect, useMemo, useState } from 'react';
import type { FormEvent } from 'react';
import { AdminApiError, LOCKABLE_METADATA_FIELDS } from '../../api/adminClient';
import type {
  AdminClient,
  CanonicalKind,
  CanonicalMetadata,
  MetadataDocument,
} from '../../api/adminClient';
import { parseExternalIdsStrict } from '../../lib/adminHelpers';
import { csvToList, formatExternalIds, ITEM_KINDS, listToCsv } from './metadataHelpers';

export interface MetadataFieldsEditorPanelProps {
  client: AdminClient;
  loadedDoc: MetadataDocument;
  unlocking: boolean;
  onMetadataUpdated: (doc: MetadataDocument, message: string) => void;
  onUnlockFields: (fields: string[], unlockAll: boolean) => void;
  onError: (message: string | null, toast?: boolean) => void;
  onClearNotice: () => void;
  onUnauthorized: () => void;
}

export function MetadataFieldsEditorPanel({
  client,
  loadedDoc,
  unlocking,
  onMetadataUpdated,
  onUnlockFields,
  onError,
  onClearNotice,
  onUnauthorized,
}: MetadataFieldsEditorPanelProps) {
  const [kind, setKind] = useState<CanonicalKind>('movie');
  const [title, setTitle] = useState('');
  const [sortTitle, setSortTitle] = useState('');
  const [originalTitle, setOriginalTitle] = useState('');
  const [tagline, setTagline] = useState('');
  const [overview, setOverview] = useState('');
  const [releaseYear, setReleaseYear] = useState('');
  const [premiereDate, setPremiereDate] = useState('');
  const [parentalRating, setParentalRating] = useState('');
  const [communityRating, setCommunityRating] = useState('');
  const [genresCsv, setGenresCsv] = useState('');
  const [tagsCsv, setTagsCsv] = useState('');
  const [studiosCsv, setStudiosCsv] = useState('');
  const [externalIdsText, setExternalIdsText] = useState('');
  const [lockedFields, setLockedFields] = useState<string[]>([]);
  const [saving, setSaving] = useState(false);

  useEffect(() => {
    const meta = loadedDoc.metadata;
    setKind((meta.kind as CanonicalKind) || 'movie');
    setTitle(meta.title ?? '');
    setSortTitle(meta.sort_title ?? '');
    setOriginalTitle(meta.original_title ?? '');
    setTagline(meta.tagline ?? '');
    setOverview(meta.overview ?? '');
    setReleaseYear(meta.release_year ? String(meta.release_year) : '');
    setPremiereDate(meta.premiere_date ?? '');
    setParentalRating(meta.parental_rating ?? '');
    setCommunityRating(
      meta.community_rating !== undefined && meta.community_rating !== 0
        ? String(meta.community_rating)
        : '',
    );
    setGenresCsv(listToCsv(meta.genres));
    setTagsCsv(listToCsv(meta.tags));
    setStudiosCsv(listToCsv(meta.studios));
    setExternalIdsText(formatExternalIds(meta.external_ids));
    setLockedFields(loadedDoc.locked_fields ?? []);
  }, [loadedDoc]);

  const externalIdsValidation = useMemo(
    () => parseExternalIdsStrict(externalIdsText),
    [externalIdsText],
  );

  function toggleLock(field: string) {
    setLockedFields((prev) =>
      prev.includes(field) ? prev.filter((f) => f !== field) : [...prev, field],
    );
  }

  async function handleSaveMetadata(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    const itemId = loadedDoc.item_id;

    const parsedYear = releaseYear.trim() ? Number.parseInt(releaseYear.trim(), 10) : undefined;
    if (parsedYear !== undefined && (!Number.isFinite(parsedYear) || parsedYear < 0)) {
      onError('Release year must be a valid non-negative integer.');
      return;
    }
    const parsedRating = communityRating.trim()
      ? Number.parseFloat(communityRating.trim())
      : undefined;
    if (parsedRating !== undefined && !Number.isFinite(parsedRating)) {
      onError('Community rating must be a valid number.');
      return;
    }
    if (externalIdsValidation.errors.length > 0) {
      onError(`Invalid External IDs: ${externalIdsValidation.errors[0]}`);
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
    onClearNotice();
    try {
      const updated = await client.updateItemMetadata(itemId, {
        metadata: nextMeta,
        lock_fields: lockedFields,
      });
      onMetadataUpdated(
        updated,
        `Saved goby.meta.v1 metadata for item #${updated.item_id} (${updated.locked_fields.length} locked fields).`,
      );
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      const msg = err instanceof Error ? err.message : 'Failed to save item metadata.';
      onError(msg, true);
    } finally {
      setSaving(false);
    }
  }

  return (
    <div className="panel">
      <div className="panel-header">
        <div>
          <h2 className="panel-title">Canonical Fields &amp; Lock Controls</h2>
          <p className="panel-subtitle">
            Editing item <code>#{loadedDoc.item_id}</code>. Locked fields are preserved verbatim whenever sidecars or external codecs are imported.
          </p>
        </div>
      </div>

      <form className="form-grid" onSubmit={handleSaveMetadata}>
        <div className="field">
          <label htmlFor="meta-kind">Kind</label>
          <select
            id="meta-kind"
            value={kind}
            onChange={(e) => setKind(e.target.value as CanonicalKind)}
          >
            {ITEM_KINDS.map((k) => (
              <option key={k} value={k}>
                {k}
              </option>
            ))}
          </select>
        </div>

        <div className="field">
          <label htmlFor="meta-title">Title</label>
          <input
            id="meta-title"
            type="text"
            value={title}
            onChange={(e) => setTitle(e.target.value)}
          />
        </div>

        <div className="field">
          <label htmlFor="meta-sort-title">Sort Title</label>
          <input
            id="meta-sort-title"
            type="text"
            value={sortTitle}
            onChange={(e) => setSortTitle(e.target.value)}
          />
        </div>

        <div className="field">
          <label htmlFor="meta-original-title">Original Title</label>
          <input
            id="meta-original-title"
            type="text"
            value={originalTitle}
            onChange={(e) => setOriginalTitle(e.target.value)}
          />
        </div>

        <div className="field">
          <label htmlFor="meta-release-year">Release Year</label>
          <input
            id="meta-release-year"
            type="number"
            min={0}
            step={1}
            value={releaseYear}
            onChange={(e) => setReleaseYear(e.target.value)}
          />
        </div>

        <div className="field">
          <label htmlFor="meta-premiere-date">Premiere Date (YYYY-MM-DD)</label>
          <input
            id="meta-premiere-date"
            type="text"
            placeholder="2024-05-10"
            value={premiereDate}
            onChange={(e) => setPremiereDate(e.target.value)}
          />
        </div>

        <div className="field">
          <label htmlFor="meta-parental">Parental Rating</label>
          <input
            id="meta-parental"
            type="text"
            placeholder="PG-13"
            value={parentalRating}
            onChange={(e) => setParentalRating(e.target.value)}
          />
        </div>

        <div className="field">
          <label htmlFor="meta-community-rating">Community Rating</label>
          <input
            id="meta-community-rating"
            type="number"
            step="0.1"
            min={0}
            max={10}
            value={communityRating}
            onChange={(e) => setCommunityRating(e.target.value)}
          />
        </div>

        <div className="field field-wide">
          <label htmlFor="meta-tagline">Tagline</label>
          <input
            id="meta-tagline"
            type="text"
            value={tagline}
            onChange={(e) => setTagline(e.target.value)}
          />
        </div>

        <div className="field field-wide">
          <label htmlFor="meta-overview">Overview</label>
          <textarea
            id="meta-overview"
            rows={4}
            value={overview}
            onChange={(e) => setOverview(e.target.value)}
          />
        </div>

        <div className="field">
          <label htmlFor="meta-genres">Genres (comma-separated)</label>
          <input
            id="meta-genres"
            type="text"
            value={genresCsv}
            onChange={(e) => setGenresCsv(e.target.value)}
          />
        </div>

        <div className="field">
          <label htmlFor="meta-tags">Tags (comma-separated)</label>
          <input
            id="meta-tags"
            type="text"
            value={tagsCsv}
            onChange={(e) => setTagsCsv(e.target.value)}
          />
        </div>

        <div className="field">
          <label htmlFor="meta-studios">Studios (comma-separated)</label>
          <input
            id="meta-studios"
            type="text"
            value={studiosCsv}
            onChange={(e) => setStudiosCsv(e.target.value)}
          />
        </div>

        <div className="field">
          <label htmlFor="meta-external-ids">External IDs (one key=value per line)</label>
          <textarea
            id="meta-external-ids"
            rows={3}
            placeholder={'tmdb=12345\nimdb=tt0133093'}
            value={externalIdsText}
            aria-invalid={externalIdsValidation.errors.length > 0 ? 'true' : undefined}
            onChange={(e) => setExternalIdsText(e.target.value)}
          />
          {externalIdsValidation.errors.length > 0 && (
            <div className="field-error" role="alert">
              {externalIdsValidation.errors[0]}
              {externalIdsValidation.errors.length > 1
                ? ` (+${externalIdsValidation.errors.length - 1} more)`
                : ''}
            </div>
          )}
        </div>

        <div className="field field-wide">
          <div className="picker-header">
            <span className="field-group-label">Locked Fields ({lockedFields.length})</span>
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
                      {unlocking ? 'Unlocking...' : `Unlock Selected (${deselected.length})`}
                    </button>
                  )}
                  <button
                    type="button"
                    className="btn btn-danger btn-sm"
                    disabled={unlocking}
                    onClick={() => onUnlockFields([], true)}
                  >
                    {unlocking ? 'Unlocking...' : 'Unlock All Fields'}
                  </button>
                </div>
              );
            })()}
          </div>
          <div className="lock-grid">
            {LOCKABLE_METADATA_FIELDS.map((fieldName) => {
              const isLocked = lockedFields.includes(fieldName);
              return (
                <button
                  key={fieldName}
                  type="button"
                  className={`lock-chip${isLocked ? ' is-locked' : ''}`}
                  aria-pressed={isLocked}
                  onClick={() => toggleLock(fieldName)}
                >
                  <span>{isLocked ? 'Locked' : 'Open'}</span>
                  <code>{fieldName}</code>
                </button>
              );
            })}
          </div>
        </div>

        <div className="form-actions field-wide">
          <button
            type="submit"
            className="btn btn-primary"
            disabled={saving || externalIdsValidation.errors.length > 0}
          >
            {saving ? 'Saving...' : 'Save Canonical Metadata'}
          </button>
        </div>
      </form>
    </div>
  );
}
