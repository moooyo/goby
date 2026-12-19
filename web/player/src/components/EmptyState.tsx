import type { ReactNode } from 'react';
import { Icon, type IconName } from './Icons';

export interface EmptyStateChip {
  key?: string;
  label: string;
  onRemove: () => void;
}

export interface EmptyStateAction {
  key?: string;
  label: string;
  variant?: 'primary' | 'secondary';
  icon?: IconName;
  href?: string;
  target?: string;
  rel?: string;
  title?: string;
  onClick?: () => void;
}

export interface EmptyStateProps {
  icon: IconName;
  title: string;
  description?: string;
  chips?: readonly EmptyStateChip[];
  actions?: readonly EmptyStateAction[];
  variant?: 'catalog' | 'search' | 'full';
  className?: string;
  children?: ReactNode;
}

export function EmptyState({
  icon,
  title,
  description,
  chips,
  actions,
  variant = 'catalog',
  className,
  children,
}: EmptyStateProps) {
  const classes = ['es', `es-${variant}`, className].filter(Boolean).join(' ');

  return (
    <div className={classes} role="status">
      {variant === 'full' && <div className="es-glow" aria-hidden="true" />}
      <span className="es-icon" aria-hidden="true">
        <Icon name={icon} size={30} strokeWidth={1.8} />
      </span>
      <h2>{title}</h2>
      {description && <p>{description}</p>}
      {chips && chips.length > 0 && (
        <div className="es-chips">
          {chips.map((chip, index) => (
            <button
              key={chip.key ?? `${chip.label}-${index}`}
              type="button"
              className="es-chip"
              onClick={chip.onRemove}
            >
              <span>{chip.label}</span>
              <Icon name="close" size={14} />
            </button>
          ))}
        </div>
      )}
      {actions && actions.length > 0 && (
        <div className="es-actions">
          {actions.map((action, index) => {
            const cls = action.variant === 'secondary' ? 'es-secondary' : 'es-primary';
            const content = (
              <>
                <span>{action.label}</span>
                {action.icon && <Icon name={action.icon} size={16} />}
              </>
            );
            if (action.href) {
              return (
                <a
                  key={action.key ?? `${action.label}-${index}`}
                  className={cls}
                  href={action.href}
                  target={action.target}
                  rel={action.rel ?? (action.target === '_blank' ? 'noopener noreferrer' : undefined)}
                  title={action.title}
                  onClick={action.onClick}
                >
                  {content}
                </a>
              );
            }
            return (
              <button
                key={action.key ?? `${action.label}-${index}`}
                type="button"
                className={cls}
                title={action.title}
                onClick={action.onClick}
              >
                {content}
              </button>
            );
          })}
        </div>
      )}
      {children}
    </div>
  );
}
