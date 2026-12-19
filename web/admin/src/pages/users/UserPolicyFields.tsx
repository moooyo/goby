import type { LibrarySummary, UserRole } from '../../api/adminClient';
import type { LibraryAccessMode } from '../../lib/adminHelpers';
import { mbpsInputToBps } from '../../lib/presets';
import {
  formatBitrateZh,
  formatLibraryKindLabel,
  ratingPresetValue,
  toggleLibraryId,
  USER_BITRATE_PRESETS_ZH,
  USER_PARENTAL_RATING_PRESETS_ZH,
} from './usersHelpers';

export interface RoleChoiceCardsProps {
  value: UserRole;
  onChange: (role: UserRole) => void;
  hintText: string;
  hintTone?: 'muted' | 'warn';
  disabled?: boolean;
  ariaLabel?: string;
}

/**
 * Design 3 two-card role selector with fixed descriptions on both cards.
 * Dynamic state-dependent guidance is rendered exclusively in the hint line below.
 */
export function RoleChoiceCards({
  value,
  onChange,
  hintText,
  hintTone = 'muted',
  disabled = false,
  ariaLabel = '角色',
}: RoleChoiceCardsProps) {
  return (
    <div className="users-role-group" role="radiogroup" aria-label={ariaLabel}>
      <div className="users-role-grid">
        <button
          type="button"
          role="radio"
          aria-checked={value === 'user'}
          className={`users-role-card${value === 'user' ? ' is-selected' : ''}`}
          disabled={disabled}
          onClick={() => onChange('user')}
        >
          <span className="users-role-card-title">普通用户</span>
          <span className="users-role-card-desc">使用媒体服务，按设置的权限访问。</span>
        </button>

        <button
          type="button"
          role="radio"
          aria-checked={value === 'admin'}
          className={`users-role-card${value === 'admin' ? ' is-selected' : ''}`}
          disabled={disabled}
          onClick={() => onChange('admin')}
        >
          <span className="users-role-card-title">管理员</span>
          <span className="users-role-card-desc">管理服务器和所有用户，访问全部媒体库。</span>
        </button>
      </div>
      <p className={`users-role-hint${hintTone === 'warn' ? ' is-warn' : ''}`}>{hintText}</p>
    </div>
  );
}

export interface BitrateFieldProps {
  inputId: string;
  valueMbps: string;
  onChange: (next: string) => void;
}

export function BitrateField({ inputId, valueMbps, onChange }: BitrateFieldProps) {
  const previewBps = mbpsInputToBps(valueMbps);
  return (
    <div className="field">
      <label htmlFor={inputId}>
        最大码率（Mbps）
        <span className="muted-mono" style={{ marginLeft: 6 }}>
          {previewBps !== null ? `· ${formatBitrateZh(previewBps)}` : '· 格式无效'}
        </span>
      </label>
      <input
        id={inputId}
        type="number"
        min={0}
        step="0.5"
        placeholder="留空或 0 表示不限制"
        value={valueMbps}
        onChange={(e) => onChange(e.target.value)}
      />
      <div className="preset-row" role="group" aria-label="常用码率预设">
        {USER_BITRATE_PRESETS_ZH.map((preset) => {
          const active =
            (preset.mbps === '' && (valueMbps.trim() === '' || valueMbps.trim() === '0')) ||
            valueMbps.trim() === preset.mbps;
          return (
            <button
              key={preset.label}
              type="button"
              className={`preset-btn${active ? ' is-active' : ''}`}
              onClick={() => onChange(preset.mbps)}
            >
              {preset.label}
            </button>
          );
        })}
      </div>
    </div>
  );
}

export interface ParentalRatingFieldProps {
  inputId: string;
  selectId: string;
  value: string;
  disabled?: boolean;
  onChange: (next: string) => void;
}

export function ParentalRatingField({
  inputId,
  selectId,
  value,
  disabled = false,
  onChange,
}: ParentalRatingFieldProps) {
  const selectedPreset = ratingPresetValue(value);
  return (
    <div className="field">
      <label htmlFor={inputId}>最高分级限制</label>
      <div className="parental-input-row">
        <select
          id={selectId}
          aria-label="分级预设"
          disabled={disabled}
          value={selectedPreset}
          onChange={(e) => {
            const v = e.target.value;
            if (v !== '__custom__') {
              onChange(v);
            }
          }}
        >
          {USER_PARENTAL_RATING_PRESETS_ZH.map((p) => (
            <option key={p.label} value={p.value}>
              {p.label}
            </option>
          ))}
          <option value="__custom__">自定义分值…</option>
        </select>
        <input
          id={inputId}
          type="number"
          min={0}
          max={100}
          step={1}
          placeholder="不限制"
          disabled={disabled}
          value={value}
          onChange={(e) => onChange(e.target.value)}
        />
      </div>
      <span className="field-help">
        参考分值：0=G 全年龄 · 7=TV-Y7 · 10=PG · 13=PG-13 · 14=TV-14 · 17=R · 18=NC-17
      </span>
    </div>
  );
}

export interface LibraryAccessPickerProps {
  prefixId: string;
  libraries: LibrarySummary[];
  librariesError: string | null;
  mode: LibraryAccessMode;
  selectedIds: number[];
  isAdmin?: boolean;
  onModeChange: (nextMode: LibraryAccessMode) => void;
  onIdsChange: (nextIds: number[]) => void;
}

export function LibraryAccessPicker({
  prefixId,
  libraries,
  librariesError,
  mode,
  selectedIds,
  isAdmin = false,
  onModeChange,
  onIdsChange,
}: LibraryAccessPickerProps) {
  const allIds = libraries.map((lib) => lib.id).sort((a, b) => a - b);
  const unknownIds = selectedIds.filter((id) => !libraries.some((lib) => lib.id === id));

  return (
    <div className="field field-wide">
      <div className="picker-header">
        <span className="field-group-label">
          可访问媒体库（{mode === 'all' ? '全部媒体库' : `已选 ${selectedIds.length} 个`}）
        </span>
        {mode === 'restricted' && libraries.length > 0 && (
          <div className="action-row">
            <button
              type="button"
              className="btn btn-ghost btn-sm"
              onClick={() => onIdsChange(allIds)}
            >
              全选
            </button>
            <button
              type="button"
              className="btn btn-ghost btn-sm"
              onClick={() => {
                onModeChange('all');
                onIdsChange([]);
              }}
            >
              设为全部
            </button>
          </div>
        )}
      </div>

      {isAdmin && (
        <p className="field-help" style={{ margin: 0 }}>
          管理员始终可以访问全部媒体库。下方的媒体库选择会保留，若改回普通用户后自动生效。
        </p>
      )}

      <div className="checkbox-group" role="radiogroup" aria-label="媒体库访问范围">
        <label className="checkbox-row" htmlFor={`${prefixId}-lib-mode-all`}>
          <input
            id={`${prefixId}-lib-mode-all`}
            type="radio"
            name={`${prefixId}-lib-access-mode`}
            checked={mode === 'all'}
            onChange={() => {
              onModeChange('all');
              onIdsChange([]);
            }}
          />
          <span>全部媒体库（不限制）</span>
        </label>
        <label className="checkbox-row" htmlFor={`${prefixId}-lib-mode-restricted`}>
          <input
            id={`${prefixId}-lib-mode-restricted`}
            type="radio"
            name={`${prefixId}-lib-access-mode`}
            checked={mode === 'restricted'}
            onChange={() => onModeChange('restricted')}
          />
          <span>仅限指定媒体库</span>
        </label>
      </div>

      {mode === 'all' ? (
        <div className="field-help">该用户可访问当前及未来新增的所有媒体库。</div>
      ) : librariesError ? (
        <div className="alert alert-warn" role="alert">
          无法加载媒体库列表（{librariesError}），请刷新页面后再调整媒体库范围。
        </div>
      ) : libraries.length === 0 ? (
        <div className="field-help">
          尚未创建任何媒体库，请先在媒体库页面添加，或选择「全部媒体库（不限制）」。
        </div>
      ) : (
        <>
          <div className="library-picker-grid">
            {libraries.map((lib) => {
              const checked = selectedIds.includes(lib.id);
              const inputId = `${prefixId}-lib-${lib.id}`;
              return (
                <label
                  key={lib.id}
                  htmlFor={inputId}
                  className={`library-picker-item${checked ? ' is-checked' : ''}`}
                >
                  <input
                    id={inputId}
                    type="checkbox"
                    checked={checked}
                    onChange={() => onIdsChange(toggleLibraryId(selectedIds, lib.id))}
                  />
                  <span className="library-picker-name" translate="no">
                    {lib.name}
                  </span>
                  <span className="badge badge-acc">{formatLibraryKindLabel(lib.kind)}</span>
                </label>
              );
            })}
            {unknownIds.map((id) => {
              const inputId = `${prefixId}-lib-${id}`;
              return (
                <label key={id} htmlFor={inputId} className="library-picker-item is-checked">
                  <input
                    id={inputId}
                    type="checkbox"
                    checked
                    onChange={() => onIdsChange(toggleLibraryId(selectedIds, id))}
                  />
                  <span className="library-picker-name">媒体库 #{id}</span>
                  <span className="badge badge-neutral">未列出</span>
                </label>
              );
            })}
          </div>
          {selectedIds.length === 0 && (
            <div className="field-error" role="alert">
              请至少选择一个媒体库，或切换为「全部媒体库（不限制）」。
            </div>
          )}
        </>
      )}
    </div>
  );
}
