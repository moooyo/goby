import { Fragment } from 'react';
import type { LibrarySummary, MetadataFormat } from '../../api/adminClient';
import { EXPORT_CODECS } from './librariesHelpers';

export interface LibrariesTablePanelProps {
  libraries: LibrarySummary[];
  initialLoading: boolean;
  forceScan: boolean;
  onForceScanChange: (next: boolean) => void;
  exportCodec: MetadataFormat;
  onExportCodecChange: (next: MetadataFormat) => void;
  busyActionKeys: ReadonlySet<string>;
  deletingId: number | null;
  editingLibraryId: number | null;
  expandedPrefixLibId: number | null;
  onToggleExpandedPrefix: (libraryId: number) => void;
  scanPrefixes: Record<number, string>;
  onScanPrefixChange: (libraryId: number, value: string) => void;
  onScanLibrary: (library: LibrarySummary, force: boolean, explicitPrefix: string) => void;
  onExportLibraryMetadata: (library: LibrarySummary) => void;
  onStartEditLibrary: (library: LibrarySummary) => void;
  onRequestDeleteLibrary: (library: LibrarySummary) => void;
}

export function LibrariesTablePanel({
  libraries,
  initialLoading,
  forceScan,
  onForceScanChange,
  exportCodec,
  onExportCodecChange,
  busyActionKeys,
  deletingId,
  editingLibraryId,
  expandedPrefixLibId,
  onToggleExpandedPrefix,
  scanPrefixes,
  onScanPrefixChange,
  onScanLibrary,
  onExportLibraryMetadata,
  onStartEditLibrary,
  onRequestDeleteLibrary,
}: LibrariesTablePanelProps) {
  return (
    <div className="panel">
      <div className="panel-header">
        <div>
          <h2 className="panel-title">Configured Libraries ({libraries.length})</h2>
          <p className="panel-subtitle">
            Any homogeneous node in the cluster can claim queued scans via PostgreSQL{' '}
            <code>SKIP LOCKED</code>.
          </p>
        </div>
        <div className="page-actions">
          <label className="checkbox-row" htmlFor="libraries-force-scan">
            <input
              id="libraries-force-scan"
              type="checkbox"
              checked={forceScan}
              onChange={(e) => onForceScanChange(e.target.checked)}
            />
            <span>Force CQRS refresh on scan</span>
          </label>
          <label className="inline-select-label" htmlFor="libraries-export-codec">
            <span>Export codec</span>
            <select
              id="libraries-export-codec"
              className="compact-select"
              value={exportCodec}
              onChange={(e) => onExportCodecChange(e.target.value as MetadataFormat)}
            >
              {EXPORT_CODECS.map((opt) => (
                <option key={opt.value} value={opt.value}>
                  {opt.label}
                </option>
              ))}
            </select>
          </label>
        </div>
      </div>

      {initialLoading && libraries.length === 0 ? (
        <div className="empty-state">Loading libraries...</div>
      ) : libraries.length === 0 ? (
        <div className="empty-state">
          No libraries configured yet. Add your first read-only media path below.
        </div>
      ) : (
        <div className="table-wrap">
          <table className="data-table">
            <thead>
              <tr>
                <th>ID</th>
                <th>Name</th>
                <th>Kind</th>
                <th>Path</th>
                <th>Items</th>
                <th>Actions</th>
              </tr>
            </thead>
            <tbody>
              {libraries.map((lib) => {
                const busy = busyActionKeys.has(`scan:${lib.id}`);
                const exporting = busyActionKeys.has(`export:${lib.id}`);
                const prefixOpen = expandedPrefixLibId === lib.id;
                const prefixVal = scanPrefixes[lib.id] ?? '';

                return (
                  <Fragment key={lib.id}>
                    <tr
                      className={
                        editingLibraryId === lib.id || prefixOpen ? 'is-selected' : undefined
                      }
                    >
                      <td className="mono">{lib.id}</td>
                      <td>
                        <strong>{lib.name}</strong>
                        {lib.default_ordering_scheme && (
                          <span className="badge badge-neutral">
                            {lib.default_ordering_scheme}
                          </span>
                        )}
                        {prefixVal.trim() && (
                          <span
                            className="badge badge-warn"
                            title={`Subpath draft: ${prefixVal.trim()} (used only by Scan Subpath)`}
                          >
                            subpath draft
                          </span>
                        )}
                      </td>
                      <td>
                        <span className="badge badge-acc">{lib.kind}</span>
                      </td>
                      <td className="mono">{lib.storage_uri}</td>
                      <td className="mono">{lib.item_count}</td>
                      <td>
                        <div className="action-row">
                          <button
                            type="button"
                            className="btn btn-primary btn-sm"
                            title="Trigger a full library scan"
                            disabled={busy}
                            onClick={() => onScanLibrary(lib, forceScan, '')}
                          >
                            {busy ? 'Scanning...' : 'Scan'}
                          </button>
                          <button
                            type="button"
                            className="btn btn-ghost btn-sm"
                            aria-expanded={prefixOpen}
                            onClick={() => onToggleExpandedPrefix(lib.id)}
                          >
                            {prefixOpen ? 'Hide Subpath' : 'Subpath'}
                          </button>
                          <button
                            type="button"
                            className="btn btn-ghost btn-sm"
                            disabled={exporting}
                            onClick={() => onExportLibraryMetadata(lib)}
                          >
                            {exporting ? 'Exporting...' : 'Export Metadata'}
                          </button>
                          <button
                            type="button"
                            className="btn btn-ghost btn-sm"
                            onClick={() => onStartEditLibrary(lib)}
                          >
                            Edit
                          </button>
                          <button
                            type="button"
                            className="btn btn-danger btn-sm"
                            disabled={deletingId === lib.id}
                            onClick={() => onRequestDeleteLibrary(lib)}
                          >
                            Delete
                          </button>
                        </div>
                      </td>
                    </tr>

                    {prefixOpen && (
                      <tr className="subpanel-row">
                        <td colSpan={6}>
                          <div className="subpanel">
                            <div className="inline-form">
                              <div className="field field-grow">
                                <label htmlFor={`lib-prefix-${lib.id}`}>
                                  Targeted Subpath Prefix for {lib.name} (relative to{' '}
                                  <code>{lib.storage_uri}</code>)
                                </label>
                                <input
                                  id={`lib-prefix-${lib.id}`}
                                  type="text"
                                  className="prefix-input"
                                  aria-label={`Scan subpath prefix for ${lib.name}`}
                                  placeholder="e.g. Action/2025"
                                  value={prefixVal}
                                  onChange={(e) => onScanPrefixChange(lib.id, e.target.value)}
                                  disabled={busy}
                                />
                              </div>
                              <button
                                type="button"
                                className="btn btn-primary btn-sm"
                                disabled={busy || !prefixVal.trim()}
                                onClick={() => onScanLibrary(lib, forceScan, prefixVal)}
                              >
                                {busy ? 'Scanning...' : 'Scan Subpath'}
                              </button>
                              {prefixVal && (
                                <button
                                  type="button"
                                  className="btn btn-ghost btn-sm"
                                  disabled={busy}
                                  onClick={() => onScanPrefixChange(lib.id, '')}
                                >
                                  Clear
                                </button>
                              )}
                            </div>
                          </div>
                        </td>
                      </tr>
                    )}
                  </Fragment>
                );
              })}
            </tbody>
          </table>
        </div>
      )}
    </div>
  );
}
