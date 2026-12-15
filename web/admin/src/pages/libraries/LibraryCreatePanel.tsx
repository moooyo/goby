import { useEffect, useRef, useState } from 'react';
import type { FormEvent } from 'react';
import { AdminApiError } from '../../api/adminClient';
import type { AdminClient, LibraryKind, LibrarySummary } from '../../api/adminClient';
import { LIBRARY_KINDS } from './librariesHelpers';

export interface LibraryCreatePanelProps {
  client: AdminClient;
  focusNonce?: number;
  onCreated: (library: LibrarySummary) => Promise<void> | void;
  onError: (message: string) => void;
  onClose?: () => void;
  onUnauthorized: () => void;
}

export function LibraryCreatePanel({
  client,
  focusNonce = 0,
  onCreated,
  onError,
  onClose,
  onUnauthorized,
}: LibraryCreatePanelProps) {
  const [newName, setNewName] = useState('');
  const [newKind, setNewKind] = useState<LibraryKind>('movie');
  const [newStorageUri, setNewStorageUri] = useState('');
  const [creating, setCreating] = useState(false);
  const [formError, setFormError] = useState<string | null>(null);
  const nameInputRef = useRef<HTMLInputElement | null>(null);

  useEffect(() => {
    if (focusNonce > 0) {
      nameInputRef.current?.focus({ preventScroll: true });
    }
  }, [focusNonce]);

  async function handleCreateLibrary(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    const trimmedName = newName.trim();
    const trimmedUri = newStorageUri.trim();
    if (!trimmedName || !trimmedUri) {
      setFormError('Library name and read-only path are required.');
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
      setNewName('');
      setNewStorageUri('');
      await onCreated(created);
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      const msg = err instanceof Error ? err.message : 'Failed to create library.';
      onError(msg);
    } finally {
      setCreating(false);
    }
  }

  return (
    <div className="panel panel-highlight">
      <div className="panel-header">
        <div>
          <h2 className="panel-title">Add Library</h2>
          <p className="panel-subtitle">
            Register a read-only media root via <code>POST /admin/v1/libraries</code>.
          </p>
        </div>
        {onClose && (
          <button type="button" className="btn btn-ghost btn-sm" onClick={onClose}>
            Close
          </button>
        )}
      </div>

      {formError && (
        <div className="alert alert-err" role="alert">
          {formError}
        </div>
      )}

      <form className="form-grid" onSubmit={handleCreateLibrary}>
        <div className="field">
          <label htmlFor="create-library-name">Library name</label>
          <input
            ref={nameInputRef}
            id="create-library-name"
            type="text"
            placeholder="e.g. TV Shows"
            value={newName}
            onChange={(e) => setNewName(e.target.value)}
            disabled={creating}
            required
          />
        </div>

        <div className="field">
          <label htmlFor="create-library-kind">Kind</label>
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
        </div>

        <div className="field field-wide">
          <label htmlFor="create-library-path">Read-only path</label>
          <input
            id="create-library-path"
            type="text"
            placeholder="/media/shows"
            value={newStorageUri}
            onChange={(e) => setNewStorageUri(e.target.value)}
            disabled={creating}
            required
          />
        </div>

        <div className="form-actions field-wide">
          <button type="submit" className="btn btn-primary" disabled={creating}>
            {creating ? 'Adding...' : 'Add library'}
          </button>
          {onClose && (
            <button type="button" className="btn btn-ghost" onClick={onClose} disabled={creating}>
              Cancel
            </button>
          )}
        </div>
      </form>
    </div>
  );
}
