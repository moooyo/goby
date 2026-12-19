import type { KeyboardEvent } from 'react';
import type {
  LibrarySummary,
  MediaDiagnosticsCategory,
  MediaDiagnosticsSummary,
} from '../../api/adminClient';
import {
  CATEGORY_TABS,
  diagnosticTabId,
  diagnosticTabPanelId,
  formatKindLabel,
  KIND_OPTIONS,
} from './diagnosticsHelpers';

export interface DiagnosticsFiltersPanelProps {
  libraries: LibrarySummary[];
  libraryFilter: string;
  kindFilter: string;
  searchInput: string;
  category: MediaDiagnosticsCategory;
  summary: MediaDiagnosticsSummary;
  onLibraryChange: (nextValue: string) => void;
  onKindChange: (nextValue: string) => void;
  onSearchInputChange: (nextValue: string) => void;
  onSelectCategory: (next: MediaDiagnosticsCategory) => void;
}

export function DiagnosticsFiltersPanel({
  libraries,
  libraryFilter,
  kindFilter,
  searchInput,
  category,
  summary,
  onLibraryChange,
  onKindChange,
  onSearchInputChange,
  onSelectCategory,
}: DiagnosticsFiltersPanelProps) {
  function handleTabKeyDown(event: KeyboardEvent<HTMLButtonElement>, currentIndex: number) {
    let nextIndex = -1;
    if (event.key === 'ArrowRight' || event.key === 'ArrowDown') {
      nextIndex = (currentIndex + 1) % CATEGORY_TABS.length;
    } else if (event.key === 'ArrowLeft' || event.key === 'ArrowUp') {
      nextIndex = (currentIndex - 1 + CATEGORY_TABS.length) % CATEGORY_TABS.length;
    } else if (event.key === 'Home') {
      nextIndex = 0;
    } else if (event.key === 'End') {
      nextIndex = CATEGORY_TABS.length - 1;
    }
    if (nextIndex >= 0) {
      event.preventDefault();
      const target = CATEGORY_TABS[nextIndex];
      onSelectCategory(target.id);
      const nextEl = document.getElementById(diagnosticTabId(target.id));
      nextEl?.focus();
    }
  }

  return (
    <div className="panel">
      <div className="diag-filters-bar">
        <div className="field diag-filter-field">
          <label htmlFor="diag-library-filter">媒体库</label>
          <select
            id="diag-library-filter"
            value={libraryFilter}
            onChange={(e) => onLibraryChange(e.target.value)}
          >
            <option value="">全部媒体库</option>
            {libraries.map((lib) => (
              <option key={lib.id} value={String(lib.id)}>
                {lib.name}（{formatKindLabel(lib.kind)}）
              </option>
            ))}
          </select>
        </div>

        <div className="field diag-filter-field">
          <label htmlFor="diag-kind-filter">媒体类型</label>
          <select
            id="diag-kind-filter"
            value={kindFilter}
            onChange={(e) => onKindChange(e.target.value)}
          >
            {KIND_OPTIONS.map((opt) => (
              <option key={opt.value || 'all'} value={opt.value}>
                {opt.label}
              </option>
            ))}
          </select>
        </div>

        <div className="field diag-filter-search">
          <label htmlFor="diag-search-input">搜索标题或路径</label>
          <input
            id="diag-search-input"
            type="search"
            className="search-input diag-search-box"
            placeholder="按标题或相对路径筛选…"
            value={searchInput}
            onChange={(e) => onSearchInputChange(e.target.value)}
          />
        </div>
      </div>

      <div className="diag-tab-grid" role="tablist" aria-label="媒体健康诊断分类">
        {CATEGORY_TABS.map((tab, idx) => {
          const count = summary[tab.summaryKey];
          const isActive = category === tab.id;
          const toneClass = count > 0 ? `is-${tab.toneWhenNonZero}` : 'is-ok';
          return (
            <button
              key={tab.id}
              id={diagnosticTabId(tab.id)}
              type="button"
              role="tab"
              aria-selected={isActive}
              aria-controls={diagnosticTabPanelId(tab.id)}
              tabIndex={isActive ? 0 : -1}
              className={`diag-tab-card ${toneClass}${isActive ? ' is-active' : ''}`}
              onClick={() => onSelectCategory(tab.id)}
              onKeyDown={(e) => handleTabKeyDown(e, idx)}
            >
              <span className="diag-tab-label">{tab.label}</span>
              <span className="diag-tab-count">{count}</span>
            </button>
          );
        })}
      </div>
    </div>
  );
}
