import type { MediaDuplicateGroup } from '../../api/adminClient';
import { formatAdminHash } from '../../router';
import { duplicateGroupKey, resolveDuplicateTargetId } from './diagnosticsHelpers';

export interface DiagnosticsDuplicatesListProps {
  duplicates: MediaDuplicateGroup[];
  selectedTargets: Record<string, number>;
  merging: boolean;
  onSelectTarget: (groupKey: string, itemId: number) => void;
  onOpenMetadata: (itemId: number) => void;
  onRequestMergeGroup: (group: MediaDuplicateGroup) => void;
}

export function DiagnosticsDuplicatesList({
  duplicates,
  selectedTargets,
  merging,
  onSelectTarget,
  onOpenMetadata,
  onRequestMergeGroup,
}: DiagnosticsDuplicatesListProps) {
  return (
    <div className="diag-dup-list">
      {duplicates.map((group) => {
        const groupKey = duplicateGroupKey(group);
        const targetId = resolveDuplicateTargetId(group, selectedTargets);
        const sourceIds = group.items
          .filter((item) => item.item_id !== targetId)
          .map((item) => item.item_id);
        return (
          <article key={groupKey} className="diag-dup-card">
            <div className="diag-dup-header">
              <div className="tag-row">
                <span
                  className={`badge ${
                    group.match_type === 'external_id' ? 'badge-acc' : 'badge-warn'
                  }`}
                >
                  {group.match_type === 'external_id' ? 'External ID' : 'Title + Year'}
                </span>
                <code className="diag-match-key">{group.match_key}</code>
              </div>
              <div className="tag-row">
                <span className="badge badge-neutral">{group.library_name}</span>
                <span className="badge badge-neutral">{group.kind}</span>
              </div>
            </div>

            <div className="diag-dup-items">
              {group.items.map((item) => {
                const isTarget = item.item_id === targetId;
                return (
                  <div
                    key={item.item_id}
                    className={`diag-dup-item${isTarget ? ' is-target' : ''}`}
                  >
                    <label className="diag-dup-radio">
                      <input
                        type="radio"
                        name={`dup-target-${groupKey}`}
                        checked={isTarget}
                        onChange={() => onSelectTarget(groupKey, item.item_id)}
                      />
                      <span className="diag-dup-radio-label">
                        {isTarget ? 'Keep (Target)' : 'Merge'}
                      </span>
                    </label>

                    <div className="diag-dup-item-body">
                      <div className="diag-dup-item-title">
                        <span className="muted-mono">#{item.item_id}</span>
                        <strong>{item.title}</strong>
                        {item.release_year ? (
                          <span className="muted-mono">({item.release_year})</span>
                        ) : null}
                        <span className="badge badge-neutral">
                          {item.version_count} ver · {item.asset_count} asset
                        </span>
                        <span
                          className={`badge ${item.has_poster ? 'badge-ok' : 'badge-warn'}`}
                        >
                          {item.has_poster ? 'Poster' : 'No poster'}
                        </span>
                      </div>
                      {item.rel_path && (
                        <div className="muted-mono diag-path-text">{item.rel_path}</div>
                      )}
                    </div>

                    <a
                      href={formatAdminHash('metadata', item.item_id)}
                      className="item-link diag-dup-inspect"
                      onClick={(e) => {
                        e.preventDefault();
                        onOpenMetadata(item.item_id);
                      }}
                    >
                      Metadata
                    </a>
                  </div>
                );
              })}
            </div>

            <div className="diag-dup-footer">
              <span className="muted-mono">
                Target: #{targetId} · Sources:{' '}
                {sourceIds.map((id) => `#${id}`).join(', ') || 'none'}
              </span>
              <button
                type="button"
                className="btn btn-danger btn-sm"
                disabled={sourceIds.length === 0 || merging}
                onClick={() => onRequestMergeGroup(group)}
              >
                Merge into Target
              </button>
            </div>
          </article>
        );
      })}
    </div>
  );
}
