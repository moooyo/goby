import { formatAdminHash } from '../../router';

export interface DiagnosticItemLinkProps {
  itemId?: number;
  title?: string;
  onOpenMetadata: (itemId: number) => void;
}

export function DiagnosticItemLink({ itemId, title, onOpenMetadata }: DiagnosticItemLinkProps) {
  if (itemId && itemId > 0) {
    return (
      <a
        href={formatAdminHash('metadata', itemId)}
        className="item-link"
        onClick={(e) => {
          e.preventDefault();
          onOpenMetadata(itemId);
        }}
      >
        {title || `Item #${itemId}`}
      </a>
    );
  }
  return <span className="muted-mono">{title || 'Unlinked asset'}</span>;
}
