import { useEffect, useId, useRef } from 'react';
import type { CSSProperties, ReactNode } from 'react';
import { useModalFocusTrap } from '@goby/shared/modalFocusTrap';
import { AdminIcon } from './AdminIcons';

export interface SheetDrawerTab {
  readonly id: string;
  readonly label: string;
  readonly badge?: ReactNode;
}

export interface SheetDrawerProps {
  readonly open: boolean;
  readonly onClose: () => void;
  readonly title: string;
  readonly eyebrow?: string;
  readonly subtitle?: ReactNode;
  readonly width?: number | string;
  readonly tabs?: readonly SheetDrawerTab[];
  readonly activeTab?: string;
  readonly onTabChange?: (tabId: string) => void;
  readonly footer?: ReactNode;
  readonly children: ReactNode;
  readonly ariaLabel?: string;
}

export function SheetDrawer({
  open,
  onClose,
  title,
  eyebrow,
  subtitle,
  width,
  tabs,
  activeTab,
  onTabChange,
  footer,
  children,
  ariaLabel,
}: SheetDrawerProps) {
  const sheetRef = useRef<HTMLDivElement | null>(null);
  const titleId = useId();

  useModalFocusTrap({
    active: open,
    containerRef: sheetRef,
    onEscape: onClose,
  });

  useEffect(() => {
    if (!open || typeof document === 'undefined') {
      return undefined;
    }
    const prevOverflow = document.body.style.overflow;
    document.body.style.overflow = 'hidden';
    return () => {
      document.body.style.overflow = prevOverflow;
    };
  }, [open]);

  if (!open) {
    return null;
  }

  const sheetStyle =
    width !== undefined
      ? ({
          '--sheet-w': typeof width === 'number' ? `${width}px` : width,
        } as CSSProperties)
      : undefined;

  return (
    <>
      <div className="sheet-backdrop" role="presentation" onClick={onClose} />
      <div
        ref={sheetRef}
        className="sheet"
        style={sheetStyle}
        role="dialog"
        aria-modal="true"
        aria-label={ariaLabel}
        aria-labelledby={ariaLabel ? undefined : titleId}
        tabIndex={-1}
      >
        <div className="sheet-head">
          <div className="sheet-head-copy">
            {eyebrow && <div className="sheet-eyebrow">{eyebrow}</div>}
            <h2 id={titleId} className="sheet-title">
              {title}
            </h2>
            {subtitle && <div className="sheet-subtitle">{subtitle}</div>}
          </div>
          <button
            type="button"
            className="sheet-close"
            aria-label="关闭抽屉"
            onClick={onClose}
          >
            <AdminIcon name="close" size={18} />
          </button>
        </div>

        {tabs && tabs.length > 0 && (
          <div className="sheet-tabs" role="tablist">
            {tabs.map((tab) => {
              const selected = tab.id === activeTab;
              return (
                <button
                  key={tab.id}
                  type="button"
                  role="tab"
                  className="sheet-tab"
                  aria-selected={selected}
                  onClick={() => onTabChange?.(tab.id)}
                >
                  <span>{tab.label}</span>
                  {tab.badge}
                </button>
              );
            })}
          </div>
        )}

        <div className="sheet-body">{children}</div>

        {footer && <div className="sheet-footer">{footer}</div>}
      </div>
    </>
  );
}
