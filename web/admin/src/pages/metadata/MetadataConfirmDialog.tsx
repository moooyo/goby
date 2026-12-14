import { ConfirmDialog } from '../../components/ConfirmDialog';
import type { PendingMetadataConfirm } from './metadataHelpers';

export interface MetadataConfirmDialogProps {
  pendingConfirm: PendingMetadataConfirm | null;
  busy: boolean;
  onConfirm: (confirm: PendingMetadataConfirm) => void;
  onCancel: () => void;
}

export function MetadataConfirmDialog({
  pendingConfirm,
  busy,
  onConfirm,
  onCancel,
}: MetadataConfirmDialogProps) {
  return (
    <ConfirmDialog
      open={pendingConfirm !== null}
      title={
        pendingConfirm?.kind === 'unlock_all'
          ? `Unlock All Metadata Fields for Item #${pendingConfirm.itemId}?`
          : pendingConfirm?.kind === 'apply_match'
            ? `Apply Provider Match to Item #${pendingConfirm.itemId}?`
            : pendingConfirm?.kind === 'merge'
              ? `Confirm Lossless Merge into Item #${pendingConfirm.targetId}?`
              : pendingConfirm?.kind === 'split'
                ? `Split Version #${pendingConfirm.versionId} Off Item #${pendingConfirm.sourceItemId}?`
                : pendingConfirm?.kind === 'delete_artwork'
                  ? `Remove ${pendingConfirm.slot} Artwork from Item #${pendingConfirm.itemId}?`
                  : ''
      }
      description={
        pendingConfirm?.kind === 'unlock_all' ? (
          <>
            Unlocking all <strong>{pendingConfirm.lockedCount}</strong> locked field(s) allows
            future sidecar imports and provider scrapes to overwrite your manual edits on item{' '}
            <code>#{pendingConfirm.itemId}</code>.
          </>
        ) : pendingConfirm?.kind === 'apply_match' ? (
          <>
            Applying match <strong>{pendingConfirm.candidate.title}</strong> (
            <code>
              {pendingConfirm.candidate.provider}:{pendingConfirm.candidate.external_id}
            </code>
            ) to item <code>#{pendingConfirm.itemId}</code>.{' '}
            {pendingConfirm.unlockAll ? (
              <>
                <strong>Unlock all locked fields</strong> is checked — all{' '}
                {pendingConfirm.lockedCount > 0 ? (
                  <strong>{pendingConfirm.lockedCount}</strong>
                ) : (
                  'existing'
                )}{' '}
                locked field(s) will be unlocked and overwritten by provider metadata.
              </>
            ) : (
              <>
                This item currently has <strong>{pendingConfirm.lockedCount}</strong> locked
                field(s) that will be preserved while unlocked fields are overwritten by provider
                metadata.
              </>
            )}
          </>
        ) : pendingConfirm?.kind === 'merge' ? (
          <>
            Source item(s){' '}
            <code>{pendingConfirm.sourceIds.map((id) => `#${id}`).join(', ')}</code> will be merged
            into target item <code>#{pendingConfirm.targetId}</code>. All versions, playstates,
            collections, and external IDs transfer transactionally, and source items will be
            removed.
          </>
        ) : pendingConfirm?.kind === 'split' ? (
          <>
            Version <code>#{pendingConfirm.versionId}</code> will be detached from item{' '}
            <code>#{pendingConfirm.sourceItemId}</code> into a new standalone catalog item
            {pendingConfirm.title ? (
              <>
                {' '}
                titled <strong>{pendingConfirm.title}</strong>
              </>
            ) : null}
            . User playstates will be copied losslessly.
          </>
        ) : pendingConfirm?.kind === 'delete_artwork' ? (
          <>
            The <code>{pendingConfirm.slot}</code> artwork binding will be cleared from item{' '}
            <code>#{pendingConfirm.itemId}</code>. The <code>artwork</code> field remains locked so
            background scrapes do not overwrite your choice until you unlock it.
          </>
        ) : null
      }
      confirmLabel={
        pendingConfirm?.kind === 'unlock_all'
          ? 'Unlock All Fields'
          : pendingConfirm?.kind === 'apply_match'
            ? pendingConfirm.unlockAll
              ? 'Unlock & Apply Match'
              : 'Apply Match'
            : pendingConfirm?.kind === 'merge'
              ? 'Confirm Merge'
              : pendingConfirm?.kind === 'delete_artwork'
                ? 'Remove Artwork'
                : 'Confirm Split'
      }
      variant={
        pendingConfirm?.kind === 'apply_match' && !pendingConfirm.unlockAll ? 'primary' : 'danger'
      }
      busy={busy}
      onConfirm={() => {
        if (pendingConfirm) {
          onConfirm(pendingConfirm);
        }
      }}
      onCancel={onCancel}
    />
  );
}
