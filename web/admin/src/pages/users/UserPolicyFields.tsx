import type { LibrarySummary } from '../../api/adminClient';
import type { LibraryAccessMode } from '../../lib/adminHelpers';
import { formatBitrate } from '../../lib/format';
import {
  BITRATE_PRESETS_MBPS,
  mbpsInputToBps,
  PARENTAL_RATING_PRESETS,
} from '../../lib/presets';
import { ratingPresetValue, toggleLibraryId } from './usersHelpers';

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
        Max Bitrate (Mbps)
        <span className="muted-mono" style={{ marginLeft: 6 }}>
          {previewBps !== null ? `· ${formatBitrate(previewBps)}` : '· invalid'}
        </span>
      </label>
      <input
        id={inputId}
        type="number"
        min={0}
        step="0.5"
        placeholder="Unlimited"
        value={valueMbps}
        onChange={(e) => onChange(e.target.value)}
      />
      <div className="preset-row" role="group" aria-label="Bitrate presets">
        {BITRATE_PRESETS_MBPS.map((preset) => {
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
      <label htmlFor={inputId}>Max Parental Rating</label>
      <div className="parental-input-row">
        <select
          id={selectId}
          aria-label="Parental rating preset"
          disabled={disabled}
          value={selectedPreset}
          onChange={(e) => {
            const v = e.target.value;
            if (v !== '__custom__') {
              onChange(v);
            }
          }}
        >
          {PARENTAL_RATING_PRESETS.map((p) => (
            <option key={p.label} value={p.value}>
              {p.label}
            </option>
          ))}
          <option value="__custom__">Custom score...</option>
        </select>
        <input
          id={inputId}
          type="number"
          min={0}
          max={100}
          step={1}
          placeholder="Any"
          disabled={disabled}
          value={value}
          onChange={(e) => onChange(e.target.value)}
        />
      </div>
      <span className="muted-mono">
        Scale: 0=G · 7=TV-Y7 · 10=PG · 13=PG-13 · 14=TV-14 · 17=R · 18=NC-17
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
  onModeChange: (nextMode: LibraryAccessMode) => void;
  onIdsChange: (nextIds: number[]) => void;
}

export function LibraryAccessPicker({
  prefixId,
  libraries,
  librariesError,
  mode,
  selectedIds,
  onModeChange,
  onIdsChange,
}: LibraryAccessPickerProps) {
  const allIds = libraries.map((lib) => lib.id).sort((a, b) => a - b);
  const unknownIds = selectedIds.filter((id) => !libraries.some((lib) => lib.id === id));

  return (
    <div className="field field-wide">
      <div className="picker-header">
        <span className="field-group-label">
          Allowed Libraries (
          {mode === 'all' ? 'All libraries (unrestricted)' : `${selectedIds.length} selected`})
        </span>
        {mode === 'restricted' && libraries.length > 0 && (
          <div className="action-row">
            <button
              type="button"
              className="btn btn-ghost btn-sm"
              onClick={() => onIdsChange(allIds)}
            >
              Select All
            </button>
            <button
              type="button"
              className="btn btn-ghost btn-sm"
              onClick={() => {
                onModeChange('all');
                onIdsChange([]);
              }}
            >
              Allow All Libraries
            </button>
          </div>
        )}
      </div>

      <div className="checkbox-group" role="radiogroup" aria-label="Allowed libraries access mode">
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
          <span>All libraries (unrestricted)</span>
        </label>
        <label className="checkbox-row" htmlFor={`${prefixId}-lib-mode-restricted`}>
          <input
            id={`${prefixId}-lib-mode-restricted`}
            type="radio"
            name={`${prefixId}-lib-access-mode`}
            checked={mode === 'restricted'}
            onChange={() => onModeChange('restricted')}
          />
          <span>Restrict to selected libraries</span>
        </label>
      </div>

      {mode === 'all' ? (
        <div className="muted-mono">
          This user has unrestricted access to all current and future libraries.
        </div>
      ) : librariesError ? (
        <div className="alert alert-warn" role="alert">
          Unable to load libraries ({librariesError}). Refresh the page to configure library grants.
        </div>
      ) : libraries.length === 0 ? (
        <div className="muted-mono">
          No libraries configured yet. Create a library in the Libraries tab or choose &ldquo;All
          libraries (unrestricted)&rdquo;.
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
                  <span className="library-picker-name">{lib.name}</span>
                  <span className="badge badge-acc">{lib.kind}</span>
                  <span className="muted-mono">#{lib.id}</span>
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
                  <span className="library-picker-name">Library #{id}</span>
                  <span className="badge badge-neutral">unlisted</span>
                </label>
              );
            })}
          </div>
          {selectedIds.length === 0 && (
            <div className="field-error" role="alert">
              Select at least one library, or switch to &ldquo;All libraries (unrestricted)&rdquo;.
            </div>
          )}
        </>
      )}
    </div>
  );
}
