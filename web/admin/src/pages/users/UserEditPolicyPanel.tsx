import type { Dispatch, FormEvent, SetStateAction } from 'react';
import type { LibrarySummary, User } from '../../api/adminClient';
import {
  BitrateField,
  LibraryAccessPicker,
  ParentalRatingField,
  RoleChoiceCards,
} from './UserPolicyFields';
import { getRoleContextHint } from './usersHelpers';
import type { PolicyDraft } from './usersHelpers';

export interface UserEditPolicyPanelProps {
  formId: string;
  user: User;
  isCurrentUser: boolean;
  draft: PolicyDraft;
  setDraft: Dispatch<SetStateAction<PolicyDraft | null>>;
  libraries: LibrarySummary[];
  librariesError: string | null;
  formError: string | null;
  saving: boolean;
  onSubmit: (event: FormEvent<HTMLFormElement>) => void;
}

export function UserEditPolicyPanel({
  formId,
  user,
  isCurrentUser,
  draft,
  setDraft,
  libraries,
  librariesError,
  formError,
  saving,
  onSubmit,
}: UserEditPolicyPanelProps) {
  const roleHint = getRoleContextHint(user, draft.role, isCurrentUser);

  return (
    <form id={formId} className="users-tab-stack" onSubmit={onSubmit}>
      {formError && (
        <div className="alert alert-err" role="alert">
          {formError}
        </div>
      )}

      <section className="users-drawer-section">
        <h3 className="users-section-label">角色</h3>
        <RoleChoiceCards
          value={draft.role}
          onChange={(role) => setDraft((prev) => (prev ? { ...prev, role } : prev))}
          hintText={roleHint.text}
          hintTone={roleHint.tone}
          disabled={saving}
        />
      </section>

      <section className="users-drawer-section">
        <h3 className="users-section-label">媒体库访问</h3>
        <LibraryAccessPicker
          prefixId="edit"
          libraries={libraries}
          librariesError={librariesError}
          mode={draft.libraryAccessMode}
          selectedIds={draft.allowedLibraryIds}
          isAdmin={draft.role === 'admin'}
          onModeChange={(nextMode) =>
            setDraft((prev) => (prev ? { ...prev, libraryAccessMode: nextMode } : prev))
          }
          onIdsChange={(nextIds) =>
            setDraft((prev) => (prev ? { ...prev, allowedLibraryIds: nextIds } : prev))
          }
        />
      </section>

      <section className="users-drawer-section">
        <h3 className="users-section-label">播放与下载</h3>
        <div className="users-toggle-card">
          <div className="users-toggle-row">
            <div>
              <strong>允许音视频转码</strong>
              <small>关闭后仅允许直接播放或封装直出，不触发服务端转码。</small>
            </div>
            <label className="users-switch">
              <input
                id="edit-allow-transcode"
                type="checkbox"
                aria-label="允许音视频转码"
                checked={draft.allowTranscode}
                onChange={(e) =>
                  setDraft((prev) => (prev ? { ...prev, allowTranscode: e.target.checked } : prev))
                }
              />
              <span />
            </label>
          </div>

          <div className="users-toggle-row">
            <div>
              <strong>允许直接下载媒体</strong>
              <small>允许该用户从客户端下载原始媒体文件。</small>
            </div>
            <label className="users-switch">
              <input
                id="edit-allow-download"
                type="checkbox"
                aria-label="允许直接下载媒体"
                checked={draft.allowDownload}
                onChange={(e) =>
                  setDraft((prev) => (prev ? { ...prev, allowDownload: e.target.checked } : prev))
                }
              />
              <span />
            </label>
          </div>
        </div>
      </section>

      <section className="users-drawer-section">
        <h3 className="users-section-label">内容与并发限制</h3>
        <div className="form-stack">
          <ParentalRatingField
            inputId="edit-parental"
            selectId="edit-parental-preset"
            value={draft.maxParentalRating}
            onChange={(next) =>
              setDraft((prev) => (prev ? { ...prev, maxParentalRating: next } : prev))
            }
          />

          <div className="field">
            <label htmlFor="edit-blocked-tags">屏蔽标签</label>
            <input
              id="edit-blocked-tags"
              type="text"
              placeholder="多个标签用逗号分隔，例如：恐怖, 剧透, 成人"
              value={draft.blockedTags}
              onChange={(e) =>
                setDraft((prev) => (prev ? { ...prev, blockedTags: e.target.value } : prev))
              }
            />
            <span className="field-help">带有这些标签的媒体条目将对该用户隐藏。</span>
          </div>

          <BitrateField
            inputId="edit-max-bitrate"
            valueMbps={draft.maxBitrateMbps}
            onChange={(next) =>
              setDraft((prev) => (prev ? { ...prev, maxBitrateMbps: next } : prev))
            }
          />

          <div className="field">
            <label htmlFor="edit-max-sessions">同时在线会话上限</label>
            <input
              id="edit-max-sessions"
              type="number"
              min={0}
              step={1}
              value={draft.maxActiveSessions}
              onChange={(e) =>
                setDraft((prev) => (prev ? { ...prev, maxActiveSessions: e.target.value } : prev))
              }
            />
            <span className="field-help">0 表示不限制同时登录与播放的设备数量。</span>
          </div>
        </div>
      </section>
    </form>
  );
}
