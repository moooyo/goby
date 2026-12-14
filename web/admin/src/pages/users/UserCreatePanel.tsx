import { useState } from 'react';
import type { FormEvent } from 'react';
import { AdminApiError, mbpsInputToBps } from '../../api/adminClient';
import type {
  AdminClient,
  AdminUser,
  CreateUserRequest,
  LibrarySummary,
  UserRole,
} from '../../api/adminClient';
import type { LibraryAccessMode } from '../../lib/adminHelpers';
import { BitrateField, LibraryAccessPicker, ParentalRatingField } from './UserPolicyFields';
import { parseCsvStrings } from './usersHelpers';

export interface UserCreatePanelProps {
  client: AdminClient;
  libraries: LibrarySummary[];
  librariesError: string | null;
  onUserCreated: (user: AdminUser) => void;
  onError: (message: string | null, toast?: boolean) => void;
  onClearNotice: () => void;
  onUnauthorized: () => void;
}

export function UserCreatePanel({
  client,
  libraries,
  librariesError,
  onUserCreated,
  onError,
  onClearNotice,
  onUnauthorized,
}: UserCreatePanelProps) {
  const [newUsername, setNewUsername] = useState('');
  const [newPassword, setNewPassword] = useState('');
  const [newRole, setNewRole] = useState<UserRole>('user');
  const [newMaxBitrateMbps, setNewMaxBitrateMbps] = useState('');
  const [newMaxActiveSessions, setNewMaxActiveSessions] = useState('0');
  const [newAllowTranscode, setNewAllowTranscode] = useState(true);
  const [newAllowDownload, setNewAllowDownload] = useState(false);
  const [newMaxParentalRating, setNewMaxParentalRating] = useState('');
  const [newBlockedTags, setNewBlockedTags] = useState('');
  const [newLibraryAccessMode, setNewLibraryAccessMode] = useState<LibraryAccessMode>('all');
  const [newAllowedLibraryIds, setNewAllowedLibraryIds] = useState<number[]>([]);
  const [creating, setCreating] = useState(false);

  async function handleCreateUser(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    onError(null);
    onClearNotice();

    const maxBitrate = mbpsInputToBps(newMaxBitrateMbps);
    const maxSessions = Number.parseInt(newMaxActiveSessions.trim() || '0', 10);
    if (maxBitrate === null) {
      onError('Max bitrate (Mbps) must be a valid non-negative number (or blank for unlimited).');
      return;
    }
    if (!Number.isFinite(maxSessions) || maxSessions < 0) {
      onError('Max active sessions must be a non-negative integer.');
      return;
    }
    if (newLibraryAccessMode === 'restricted' && newAllowedLibraryIds.length === 0) {
      onError(
        'Select at least one library when restricting library access, or choose "All libraries (unrestricted)".',
      );
      return;
    }

    const req: CreateUserRequest = {
      username: newUsername.trim(),
      password: newPassword,
      role: newRole,
      max_bitrate_bps: maxBitrate,
      max_active_sessions: maxSessions,
      allow_transcode: newAllowTranscode,
      allow_download: newAllowDownload,
      blocked_tags: parseCsvStrings(newBlockedTags),
      allowed_libraries: newLibraryAccessMode === 'all' ? [] : newAllowedLibraryIds,
    };

    if (newMaxParentalRating.trim() !== '') {
      const parsedRating = Number.parseInt(newMaxParentalRating.trim(), 10);
      if (!Number.isFinite(parsedRating) || parsedRating < 0) {
        onError('Max parental rating must be a non-negative integer.');
        return;
      }
      req.max_parental_rating = parsedRating;
    }

    setCreating(true);
    try {
      const created = await client.createUser(req);
      setNewUsername('');
      setNewPassword('');
      setNewMaxBitrateMbps('');
      setNewBlockedTags('');
      setNewMaxParentalRating('');
      setNewLibraryAccessMode('all');
      setNewAllowedLibraryIds([]);
      onUserCreated(created);
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      const msg = err instanceof Error ? err.message : 'Failed to create user.';
      onError(msg, true);
    } finally {
      setCreating(false);
    }
  }

  return (
    <div className="panel">
      <div className="panel-header">
        <div>
          <h2 className="panel-title">Create Managed User</h2>
          <p className="panel-subtitle">
            <code>POST /admin/v1/users</code>
          </p>
        </div>
      </div>

      <form className="form-grid" onSubmit={handleCreateUser}>
        <div className="field">
          <label htmlFor="create-username">Username</label>
          <input
            id="create-username"
            type="text"
            value={newUsername}
            onChange={(e) => setNewUsername(e.target.value)}
            required
          />
        </div>

        <div className="field">
          <label htmlFor="create-password">Password</label>
          <input
            id="create-password"
            type="password"
            autoComplete="new-password"
            value={newPassword}
            onChange={(e) => setNewPassword(e.target.value)}
            required
          />
        </div>

        <div className="field">
          <label htmlFor="create-role">Role</label>
          <select
            id="create-role"
            value={newRole}
            onChange={(e) => setNewRole(e.target.value as UserRole)}
          >
            <option value="user">user</option>
            <option value="admin">admin</option>
          </select>
        </div>

        <BitrateField
          inputId="create-bitrate"
          valueMbps={newMaxBitrateMbps}
          onChange={setNewMaxBitrateMbps}
        />

        <div className="field">
          <label htmlFor="create-sessions">Max Active Sessions (0 = unlimited)</label>
          <input
            id="create-sessions"
            type="number"
            min={0}
            step={1}
            value={newMaxActiveSessions}
            onChange={(e) => setNewMaxActiveSessions(e.target.value)}
          />
        </div>

        <ParentalRatingField
          inputId="create-parental"
          selectId="create-parental-preset"
          value={newMaxParentalRating}
          onChange={setNewMaxParentalRating}
        />

        <div className="field field-wide">
          <label htmlFor="create-tags">Blocked Tags (comma-separated)</label>
          <input
            id="create-tags"
            type="text"
            placeholder="gore, spoiler"
            value={newBlockedTags}
            onChange={(e) => setNewBlockedTags(e.target.value)}
          />
        </div>

        <LibraryAccessPicker
          prefixId="create"
          libraries={libraries}
          librariesError={librariesError}
          mode={newLibraryAccessMode}
          selectedIds={newAllowedLibraryIds}
          onModeChange={setNewLibraryAccessMode}
          onIdsChange={setNewAllowedLibraryIds}
        />

        <div className="checkbox-group field-wide">
          <label className="checkbox-row" htmlFor="create-transcode">
            <input
              id="create-transcode"
              type="checkbox"
              checked={newAllowTranscode}
              onChange={(e) => setNewAllowTranscode(e.target.checked)}
            />
            <span>Allow transcode</span>
          </label>

          <label className="checkbox-row" htmlFor="create-download">
            <input
              id="create-download"
              type="checkbox"
              checked={newAllowDownload}
              onChange={(e) => setNewAllowDownload(e.target.checked)}
            />
            <span>Allow download</span>
          </label>
        </div>

        <div className="form-actions field-wide">
          <button
            type="submit"
            className="btn btn-primary"
            disabled={
              creating ||
              (newLibraryAccessMode === 'restricted' && newAllowedLibraryIds.length === 0)
            }
          >
            {creating ? 'Creating...' : 'Create User'}
          </button>
        </div>
      </form>
    </div>
  );
}
