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
        {title || `条目 #${itemId}`}
      </a>
    );
  }
  return <span className="muted-mono">{title || '未关联条目的文件'}</span>;
}
