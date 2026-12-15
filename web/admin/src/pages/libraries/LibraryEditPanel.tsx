import { useEffect, useRef, useState } from 'react';
import type { FormEvent } from 'react';
import { AdminApiError } from '../../api/adminClient';
import type { AdminClient, LibrarySummary, OrderingScheme } from '../../api/adminClient';
import { ORDERING_SCHEMES } from './librariesHelpers';

export interface LibraryEditPanelProps {
  client: AdminClient;
  library: LibrarySummary;
  focusNonce: number;
  onUpdated: (updated: LibrarySummary) => void;
  onError: (message: string) => void;
  onClose: () => void;
  onUnauthorized: () => void;
}

export function LibraryEditPanel({
  client,
  library,
  focusNonce,
  onUpdated,
  onError,
  onClose,
  onUnauthorized,
}: LibraryEditPanelProps) {
  const [editName, setEditName] = useState(library.name);
  const [editOrdering, setEditOrdering] = useState<'' | OrderingScheme>(
    library.default_ordering_scheme ?? '',
  );
  const [savingEdit, setSavingEdit] = useState(false);
  const [formError, setFormError] = useState<string | null>(null);
  const panelRef = useRef<HTMLDivElement | null>(null);
  const nameInputRef = useRef<HTMLInputElement | null>(null);

  useEffect(() => {
    setEditName(library.name);
    setEditOrdering(library.default_ordering_scheme ?? '');
    setFormError(null);
  }, [library.id, library.name, library.default_ordering_scheme, focusNonce]);

  // Smoothly scroll below-table Edit Library panel into view and focus its first control.
  useEffect(() => {
    if (focusNonce === 0) {
      return;
    }
    panelRef.current?.scrollIntoView({ behavior: 'smooth', block: 'nearest' });
    nameInputRef.current?.focus({ preventScroll: true });
  }, [library.id, focusNonce]);

  async function handleSaveLibraryEdit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    const trimmedName = editName.trim();
    if (!trimmedName) {
      setFormError('Library name is required.');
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
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      const msg = err instanceof Error ? err.message : 'Failed to update library.';
      onError(msg);
    } finally {
      setSavingEdit(false);
    }
  }

  return (
    <div ref={panelRef} className="panel panel-highlight">
      <div className="panel-header">
        <div>
          <h2 className="panel-title">
            Edit Library: {library.name} (#{library.id})
          </h2>
          <p className="panel-subtitle">
            Calls <code>PATCH /admin/v1/libraries/{library.id}</code>.
          </p>
        </div>
        <button type="button" className="btn btn-ghost btn-sm" onClick={onClose}>
          Close
        </button>
      </div>

      {formError && (
        <div className="alert alert-err" role="alert">
          {formError}
        </div>
      )}

      <form className="form-grid" onSubmit={handleSaveLibraryEdit}>
        <div className="field">
          <label htmlFor="edit-library-name">Library Name</label>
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
          <label htmlFor="edit-library-ordering">Default Ordering Scheme (optional)</label>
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
        </div>

        <div className="form-actions field-wide">
          <button type="submit" className="btn btn-primary" disabled={savingEdit}>
            {savingEdit ? 'Saving...' : 'Save Library'}
          </button>
        </div>
      </form>
    </div>
  );
}
