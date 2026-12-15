import { useEffect, useRef } from 'react';
import type { Dispatch, FormEvent, SetStateAction } from 'react';
import type { AdminUser, LibrarySummary, UserRole } from '../../api/adminClient';
import { BitrateField, LibraryAccessPicker, ParentalRatingField } from './UserPolicyFields';
import type { PolicyDraft } from './usersHelpers';

export interface UserEditPolicyPanelProps {
  user: AdminUser;
  draft: PolicyDraft;
  setDraft: Dispatch<SetStateAction<PolicyDraft | null>>;
  libraries: LibrarySummary[];
  librariesError: string | null;
  formError: string | null;
  saving: boolean;
  focusNonce: number;
  onSubmit: (event: FormEvent<HTMLFormElement>) => void;
  onClose: () => void;
}

export function UserEditPolicyPanel({
  user,
  draft,
  setDraft,
  libraries,
  librariesError,
  formError,
  saving,
  focusNonce,
  onSubmit,
  onClose,
}: UserEditPolicyPanelProps) {
  const panelRef = useRef<HTMLDivElement | null>(null);
  const roleSelectRef = useRef<HTMLSelectElement | null>(null);

  useEffect(() => {
    if (focusNonce === 0) {
      return;
    }
    panelRef.current?.scrollIntoView({ behavior: 'smooth', block: 'nearest' });
    roleSelectRef.current?.focus({ preventScroll: true });
  }, [user.id, focusNonce]);

  return (
    <div ref={panelRef} className="panel panel-highlight">
      <div className="panel-header">
        <div>
          <h2 className="panel-title">
            Edit RBAC Policy: {user.username} (#{user.id})
          </h2>
          <p className="panel-subtitle">
            Calls <code>PATCH /admin/v1/users/{user.id}/policy</code> and increments{' '}
            <code>policy_version</code>.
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

      <form className="form-grid" onSubmit={onSubmit}>
        <div className="field">
          <label htmlFor="edit-role">Role</label>
          <select
            ref={roleSelectRef}
            id="edit-role"
            value={draft.role}
            onChange={(e) => setDraft({ ...draft, role: e.target.value as UserRole })}
          >
            <option value="user">user</option>
            <option value="admin">admin</option>
          </select>
        </div>

        <BitrateField
          inputId="edit-max-bitrate"
          valueMbps={draft.maxBitrateMbps}
          onChange={(next) => setDraft({ ...draft, maxBitrateMbps: next })}
        />

        <div className="field">
          <label htmlFor="edit-max-sessions">Max Active Sessions (0 = unlimited)</label>
          <input
            id="edit-max-sessions"
            type="number"
            min={0}
            step={1}
            value={draft.maxActiveSessions}
            onChange={(e) => setDraft({ ...draft, maxActiveSessions: e.target.value })}
          />
        </div>

        <ParentalRatingField
          inputId="edit-parental"
          selectId="edit-parental-preset"
          value={draft.maxParentalRating}
          onChange={(next) => setDraft({ ...draft, maxParentalRating: next })}
        />

        <div className="field field-wide">
          <label htmlFor="edit-blocked-tags">Blocked Tags (comma-separated)</label>
          <input
            id="edit-blocked-tags"
            type="text"
            placeholder="gore, spoiler, adult"
            value={draft.blockedTags}
            onChange={(e) => setDraft({ ...draft, blockedTags: e.target.value })}
          />
        </div>

        <LibraryAccessPicker
          prefixId="edit"
          libraries={libraries}
          librariesError={librariesError}
          mode={draft.libraryAccessMode}
          selectedIds={draft.allowedLibraryIds}
          onModeChange={(nextMode) =>
            setDraft((prev) => (prev ? { ...prev, libraryAccessMode: nextMode } : prev))
          }
          onIdsChange={(nextIds) =>
            setDraft((prev) => (prev ? { ...prev, allowedLibraryIds: nextIds } : prev))
          }
        />

        <div className="checkbox-group field-wide">
          <label className="checkbox-row" htmlFor="edit-allow-transcode">
            <input
              id="edit-allow-transcode"
              type="checkbox"
              checked={draft.allowTranscode}
              onChange={(e) => setDraft({ ...draft, allowTranscode: e.target.checked })}
            />
            <span>Allow transcode</span>
          </label>

          <label className="checkbox-row" htmlFor="edit-allow-download">
            <input
              id="edit-allow-download"
              type="checkbox"
              checked={draft.allowDownload}
              onChange={(e) => setDraft({ ...draft, allowDownload: e.target.checked })}
            />
            <span>Allow direct download</span>
          </label>
        </div>

        <div className="form-actions field-wide">
          <button
            type="submit"
            className="btn btn-primary"
            disabled={
              saving ||
              (draft.libraryAccessMode === 'restricted' && draft.allowedLibraryIds.length === 0)
            }
          >
            {saving ? 'Saving Policy...' : 'Save Policy'}
          </button>
        </div>
      </form>
    </div>
  );
}
