import type { MediaDiagnosticEntry } from '../../api/adminClient';
import { ConfirmDialog } from '../../components/ConfirmDialog';
import { rescanActionKey } from './diagnosticsHelpers';
import type { PendingBatchReprobe, PendingMergeConfirm } from './diagnosticsHelpers';

export interface DiagnosticsConfirmDialogsProps {
  pendingBatchReprobe: PendingBatchReprobe | null;
  batchReprobing: boolean;
  onConfirmBatchReprobe: () => void;
  onCancelBatchReprobe: () => void;
  pendingRootRescan: MediaDiagnosticEntry | null;
  busyActionKeys: ReadonlySet<string>;
  onConfirmRootRescan: (entry: MediaDiagnosticEntry) => void;
  onCancelRootRescan: () => void;
  pendingMerge: PendingMergeConfirm | null;
  merging: boolean;
  onConfirmMerge: () => void;
  onCancelMerge: () => void;
}

export function DiagnosticsConfirmDialogs({
  pendingBatchReprobe,
  batchReprobing,
  onConfirmBatchReprobe,
  onCancelBatchReprobe,
  pendingRootRescan,
  busyActionKeys,
  onConfirmRootRescan,
  onCancelRootRescan,
  pendingMerge,
  merging,
  onConfirmMerge,
  onCancelMerge,
}: DiagnosticsConfirmDialogsProps) {
  return (
    <>
      <ConfirmDialog
        open={pendingBatchReprobe !== null}
        title={
          pendingBatchReprobe?.scope === 'failed'
            ? `Re-probe All Failed Assets in "${pendingBatchReprobe?.libraryName ?? ''}"`
            : `Re-probe All Pending Assets in "${pendingBatchReprobe?.libraryName ?? ''}"`
        }
        description={
          pendingBatchReprobe ? (
            <p style={{ margin: 0 }}>
              Reset matching <strong>{pendingBatchReprobe.scope}</strong> active assets in library{' '}
              <strong>{pendingBatchReprobe.libraryName}</strong> (#{pendingBatchReprobe.libraryId})
              and enqueue background Rust probe and index build jobs?
            </p>
          ) : null
        }
        confirmLabel={
          pendingBatchReprobe?.scope === 'failed'
            ? 'Confirm Re-probe Failed'
            : 'Confirm Re-probe Pending'
        }
        variant="primary"
        busy={batchReprobing}
        onConfirm={onConfirmBatchReprobe}
        onCancel={onCancelBatchReprobe}
      />

      <ConfirmDialog
        open={pendingRootRescan !== null}
        title={
          pendingRootRescan
            ? `Force Full Rescan of Library "${pendingRootRescan.library_name}"?`
            : 'Force Full Library Rescan?'
        }
        description={
          pendingRootRescan ? (
            <p style={{ margin: 0 }}>
              <code>{pendingRootRescan.rel_path || '(library root)'}</code> sits at the root of{' '}
              <strong>{pendingRootRescan.library_name}</strong> (no parent subfolder prefix).
              Confirming will enqueue a <strong>forced full-library scan</strong> across the entire
              library.
            </p>
          ) : null
        }
        confirmLabel="Rescan Full Library"
        variant="danger"
        busy={pendingRootRescan !== null && busyActionKeys.has(rescanActionKey(pendingRootRescan))}
        onConfirm={() => {
          if (pendingRootRescan) {
            onConfirmRootRescan(pendingRootRescan);
          }
        }}
        onCancel={onCancelRootRescan}
      />

      <ConfirmDialog
        open={pendingMerge !== null}
        title={
          pendingMerge
            ? `Merge Duplicate Group into #${pendingMerge.targetItem.item_id}`
            : 'Merge Duplicate Items'
        }
        description={
          pendingMerge ? (
            <>
              <p style={{ margin: '0 0 8px' }}>
                Keep <strong>{pendingMerge.targetItem.title}</strong> (
                <code>#{pendingMerge.targetItem.item_id}</code>) and losslessly merge{' '}
                <strong>{pendingMerge.sourceItems.length}</strong> duplicate item(s):{' '}
                {pendingMerge.sourceItems.map((s) => `#${s.item_id} (${s.title})`).join(', ')}.
              </p>
              <p style={{ margin: 0 }}>
                All media versions, playstates, collections, and external IDs from the merged items
                will be moved into the target item.
              </p>
            </>
          ) : null
        }
        confirmLabel="Confirm Merge"
        variant="danger"
        busy={merging}
        onConfirm={onConfirmMerge}
        onCancel={onCancelMerge}
      />
    </>
  );
}
