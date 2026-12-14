import { useState } from 'react';
import type { FormEvent } from 'react';
import { AdminApiError } from '../../api/adminClient';
import type { AdminClient, LibraryKind, LibrarySummary } from '../../api/adminClient';
import { LIBRARY_KINDS } from './librariesHelpers';

export interface LibraryCreatePanelProps {
  client: AdminClient;
  onCreated: (library: LibrarySummary) => Promise<void> | void;
  onError: (message: string | null, toast?: boolean) => void;
  onClearSuccess: () => void;
  onUnauthorized: () => void;
}

export function LibraryCreatePanel({
  client,
  onCreated,
  onError,
  onClearSuccess,
  onUnauthorized,
}: LibraryCreatePanelProps) {
  const [newName, setNewName] = useState('');
  const [newKind, setNewKind] = useState<LibraryKind>('movie');
  const [newStorageUri, setNewStorageUri] = useState('');
  const [creating, setCreating] = useState(false);

  async function handleCreateLibrary(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    const trimmedName = newName.trim();
    const trimmedUri = newStorageUri.trim();
    if (!trimmedName || !trimmedUri) {
      onError('Library name and read-only path are required.');
      return;
    }

    setCreating(true);
    onError(null);
    onClearSuccess();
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
      onError(msg, true);
    } finally {
      setCreating(false);
    }
  }

  return (
    <div className="panel">
      <div className="panel-header">
        <div>
          <h2 className="panel-title">Add Library</h2>
          <p className="panel-subtitle">
            Register a read-only media root via <code>POST /admin/v1/libraries</code>.
          </p>
        </div>
      </div>

      <form className="form-grid" onSubmit={handleCreateLibrary}>
        <div className="field">
          <label htmlFor="create-library-name">Library name</label>
          <input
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
        </div>
      </form>
    </div>
  );
}
