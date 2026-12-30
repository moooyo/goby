export type AdminIconName =
  | 'overview'
  | 'libraries'
  | 'metadata'
  | 'playback'
  | 'users'
  | 'diagnostics'
  | 'search'
  | 'bell'
  | 'sun'
  | 'moon'
  | 'logout'
  | 'menu'
  | 'close'
  | 'chevronRight'
  | 'chevronDown'
  | 'plus'
  | 'scan'
  | 'check'
  | 'alert'
  | 'eye'
  | 'eyeOff'
  | 'externalLink'
  | 'refresh'
  | 'trash'
  | 'edit'
  | 'stop'
  | 'key';

export interface AdminIconProps {
  readonly name: AdminIconName;
  readonly size?: number;
  readonly className?: string;
}

export function AdminIcon({ name, size = 18, className }: AdminIconProps) {
  return (
    <svg
      width={size}
      height={size}
      viewBox="0 0 24 24"
      fill="none"
      stroke="currentColor"
      strokeWidth={1.7}
      strokeLinecap="round"
      strokeLinejoin="round"
      aria-hidden="true"
      className={className}
    >
      {renderIconPath(name)}
    </svg>
  );
}

function renderIconPath(name: AdminIconName) {
  switch (name) {
    case 'overview':
      return (
        <>
          <rect x="3.5" y="3.5" width="7" height="7" rx="1.5" />
          <rect x="13.5" y="3.5" width="7" height="7" rx="1.5" />
          <rect x="3.5" y="13.5" width="7" height="7" rx="1.5" />
          <rect x="13.5" y="13.5" width="7" height="7" rx="1.5" />
        </>
      );
    case 'libraries':
      return <path d="m16 6 4 14M12 6v14M8 8v12M4 4v16" />;
    case 'metadata':
      return (
        <>
          <rect x="2.5" y="4" width="19" height="16" rx="3" />
          <path d="M6.5 10h4m3.5 0h3.5M6.5 15h6m3 0h2" />
        </>
      );
    case 'playback':
      return <path d="M22 12h-4l-3 9L9 3l-3 9H2" />;
    case 'users':
      return (
        <>
          <circle cx="9" cy="8.5" r="3.5" />
          <path d="M2.8 19.5c.9-3 3.3-4.6 6.2-4.6s5.3 1.6 6.2 4.6M16 5.2a3.4 3.4 0 0 1 0 6.6M18.4 14.9c1.5.7 2.5 2.2 2.9 4.6" />
        </>
      );
    case 'diagnostics':
      return <path d="M3 10v4M7 6v12M11 3v18M15 8v8M19 5v14" />;
    case 'search':
      return (
        <>
          <circle cx="11" cy="11" r="7" />
          <path d="m20 20-3.6-3.6" />
        </>
      );
    case 'bell':
      return (
        <path d="M6 8a6 6 0 0 1 12 0c0 7 3 9 3 9H3s3-2 3-9M10.3 21a1.9 1.9 0 0 0 3.4 0" />
      );
    case 'sun':
      return (
        <>
          <circle cx="12" cy="12" r="4" />
          <path d="M12 2v2M12 20v2M4.9 4.9l1.4 1.4M17.7 17.7l1.4 1.4M2 12h2M20 12h2M4.9 19.1l1.4-1.4M17.7 6.3l1.4-1.4" />
        </>
      );
    case 'moon':
      return <path d="M12 3a6 6 0 0 0 9 9 9 9 0 1 1-9-9Z" />;
    case 'logout':
      return <path d="M10 4H4v16h6m-1-8h12m-5-5 5 5-5 5" />;
    case 'menu':
      return <path d="M4 7h16M4 12h16M4 17h16" />;
    case 'close':
      return <path d="m6 6 12 12M6 18 18 6" />;
    case 'chevronRight':
      return <path d="m9 5 7 7-7 7" />;
    case 'chevronDown':
      return <path d="m6 9 6 6 6-6" />;
    case 'plus':
      return <path d="M12 5v14M5 12h14" />;
    case 'scan':
      return (
        <>
          <path d="M4 7V5a1 1 0 0 1 1-1h2M17 4h2a1 1 0 0 1 1 1v2M20 17v2a1 1 0 0 1-1 1h-2M7 20H5a1 1 0 0 1-1-1v-2" />
          <path d="M4 12h16" />
        </>
      );
    case 'check':
      return (
        <>
          <circle cx="12" cy="12" r="9" />
          <path d="m8 12.2 2.7 2.8L16 9.5" />
        </>
      );
    case 'alert':
      return (
        <path d="M10.3 4.2 2.6 17.5a2 2 0 0 0 1.7 3h15.4a2 2 0 0 0 1.7-3L13.7 4.2a2 2 0 0 0-3.4 0ZM12 9.5v4M12 17h.01" />
      );
    case 'eye':
      return (
        <>
          <path d="M2 12s3.5-7 10-7 10 7 10 7-3.5 7-10 7S2 12 2 12Z" />
          <circle cx="12" cy="12" r="3" />
        </>
      );
    case 'eyeOff':
      return (
        <path d="m3 3 18 18M10.6 5.1A12 12 0 0 1 12 5c6.5 0 10 7 10 7a18 18 0 0 1-4 4.8M6.5 6.5A18 18 0 0 0 2 12s3.5 7 10 7a11 11 0 0 0 5.5-1.5M10 10a2.8 2.8 0 0 0 4 4" />
      );
    case 'externalLink':
      return (
        <>
          <path d="M15 3h6v6M10 14 21 3" />
          <path d="M18 13v6a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2V8a2 2 0 0 1 2-2h6" />
        </>
      );
    case 'refresh':
      return (
        <>
          <path d="M20 7v5h-5M4 17v-5h5" />
          <path d="M5 8a8 8 0 0 1 13-3l2 2M4 17l2 2a8 8 0 0 0 13-3" />
        </>
      );
    case 'trash':
      return (
        <>
          <path d="M3 6h18M8 6V4a1 1 0 0 1 1-1h6a1 1 0 0 1 1 1v2" />
          <path d="M19 6v14a2 2 0 0 1-2 2H7a2 2 0 0 1-2-2V6M10 11v6M14 11v6" />
        </>
      );
    case 'edit':
      return (
        <>
          <path d="M12 20h9" />
          <path d="M16.5 3.5a2.1 2.1 0 0 1 3 3L7 19l-4 1 1-4Z" />
        </>
      );
    case 'stop':
      return (
        <>
          <circle cx="12" cy="12" r="9" />
          <rect x="9" y="9" width="6" height="6" rx="1" />
        </>
      );
    case 'key':
      return (
        <>
          <circle cx="7.5" cy="15.5" r="4.5" />
          <path d="m21 2-9.6 9.6" />
          <path d="m15.5 7.5 3 3L22 7l-3-3" />
        </>
      );
  }
}
