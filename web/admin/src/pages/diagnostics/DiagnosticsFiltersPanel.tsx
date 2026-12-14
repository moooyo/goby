import type {
  LibrarySummary,
  MediaDiagnosticsCategory,
  MediaDiagnosticsSummary,
} from '../../api/adminClient';
import { CATEGORY_TABS, KIND_OPTIONS } from './diagnosticsHelpers';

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
  return (
    <div className="panel">
      <div className="diag-filters-bar">
        <div className="field diag-filter-field">
          <label htmlFor="diag-library-filter">Library</label>
          <select
            id="diag-library-filter"
            value={libraryFilter}
            onChange={(e) => onLibraryChange(e.target.value)}
          >
            <option value="">All Libraries</option>
            {libraries.map((lib) => (
              <option key={lib.id} value={String(lib.id)}>
                {lib.name} ({lib.kind})
              </option>
            ))}
          </select>
        </div>

        <div className="field diag-filter-field">
          <label htmlFor="diag-kind-filter">Media Kind</label>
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
          <label htmlFor="diag-search-input">Search Title or Path</label>
          <input
            id="diag-search-input"
            type="search"
            className="search-input diag-search-box"
            placeholder="Filter by title or rel_path..."
            value={searchInput}
            onChange={(e) => onSearchInputChange(e.target.value)}
          />
        </div>
      </div>

      <div className="diag-tab-grid" role="tablist" aria-label="Media diagnostic categories">
        {CATEGORY_TABS.map((tab) => {
          const count = summary[tab.summaryKey];
          const isActive = category === tab.id;
          const toneClass = count > 0 ? `is-${tab.toneWhenNonZero}` : 'is-ok';
          return (
            <button
              key={tab.id}
              type="button"
              role="tab"
              aria-selected={isActive}
              className={`diag-tab-card ${toneClass}${isActive ? ' is-active' : ''}`}
              onClick={() => onSelectCategory(tab.id)}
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
