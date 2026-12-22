// Minimal self-hosted inline SVG icon set for the consumer player.

export type IconName =
  | 'play'
  | 'playOutline'
  | 'pause'
  | 'restart'
  | 'replay'
  | 'home'
  | 'library'
  | 'movie'
  | 'film'
  | 'series'
  | 'tv'
  | 'monitor'
  | 'search'
  | 'back'
  | 'heart'
  | 'heartFilled'
  | 'check'
  | 'checkCircle'
  | 'volume'
  | 'mute'
  | 'fullscreen'
  | 'exitFullscreen'
  | 'pip'
  | 'subtitles'
  | 'subtitlesFilled'
  | 'danmaku'
  | 'danmakuFilled'
  | 'seekBack10'
  | 'seekFwd10'
  | 'rotateLandscape'
  | 'audio'
  | 'quality'
  | 'logout'
  | 'chevronRight'
  | 'chevronDown'
  | 'chevronUp'
  | 'skipForward'
  | 'skipForwardDouble'
  | 'collections'
  | 'plus'
  | 'trash'
  | 'arrowUp'
  | 'arrowDown'
  | 'settings'
  | 'download'
  | 'keyboard'
  | 'info'
  | 'close'
  | 'externalLink'
  | 'clock'
  | 'sliders'
  | 'sortLines'
  | 'switchUser'
  | 'star'
  | 'moreHorizontal'
  | 'edit'
  | 'grip'
  | 'upload';

interface IconProps {
  name: IconName;
  size?: number;
  strokeWidth?: number;
}

export function Icon({ name, size = 18, strokeWidth = 2 }: IconProps) {
  const common = {
    width: size,
    height: size,
    viewBox: '0 0 24 24',
    fill: 'none',
    stroke: 'currentColor',
    strokeWidth,
    strokeLinecap: 'round' as const,
    strokeLinejoin: 'round' as const,
    'aria-hidden': true as const,
  };

  switch (name) {
    case 'play':
      return (
        <svg {...common} fill="currentColor" stroke="none">
          <path d="M7 5.2v13.6a1 1 0 0 0 1.53.85l10.6-6.8a1 1 0 0 0 0-1.7L8.53 4.35A1 1 0 0 0 7 5.2z" />
        </svg>
      );
    case 'playOutline':
      return (
        <svg {...common}>
          <path d="m8 4 13 8-13 8Z" />
        </svg>
      );
    case 'pause':
      return (
        <svg {...common} fill="currentColor" stroke="none">
          <rect x="6" y="4.5" width="4.2" height="15" rx="1.2" />
          <rect x="13.8" y="4.5" width="4.2" height="15" rx="1.2" />
        </svg>
      );
    case 'restart':
      return (
        <svg {...common}>
          <path d="M3 12a9 9 0 1 0 3-6.7L3 8" />
          <path d="M3 3v5h5" />
        </svg>
      );
    case 'replay':
      return (
        <svg {...common}>
          <path d="M3 4v6h6" />
          <path d="M3 10a9 9 0 1 1 2 8" />
        </svg>
      );
    case 'home':
      return (
        <svg {...common}>
          <path d="M4 11l8-7 8 7v8.5a.5.5 0 0 1-.5.5H15v-6H9v6H4.5a.5.5 0 0 1-.5-.5z" />
        </svg>
      );
    case 'library':
      return (
        <svg {...common}>
          <rect x="3" y="4" width="7" height="7" rx="1.5" />
          <rect x="14" y="4" width="7" height="7" rx="1.5" />
          <rect x="3" y="14" width="7" height="7" rx="1.5" />
          <rect x="14" y="14" width="7" height="7" rx="1.5" />
        </svg>
      );
    case 'movie':
      return (
        <svg {...common}>
          <rect x="3" y="4" width="18" height="16" rx="2.5" />
          <path d="M7.5 4v16M16.5 4v16M3 9.5h4.5M3 14.5h4.5M16.5 9.5H21M16.5 14.5H21" />
        </svg>
      );
    case 'film':
      return (
        <svg {...common}>
          <rect x="3" y="3" width="18" height="18" rx="2" />
          <path d="M7 3v18M17 3v18M3 8h4M3 16h4M17 8h4M17 16h4" />
        </svg>
      );
    case 'series':
    case 'tv':
      return (
        <svg {...common}>
          <rect x="3" y="6" width="18" height="13" rx="2.5" />
          <path d="M8.5 2.5L12 6l3.5-3.5" />
        </svg>
      );
    case 'monitor':
      return (
        <svg {...common}>
          <rect x="3" y="4" width="18" height="12" rx="2" />
          <path d="M8 20h8M12 16v4" />
        </svg>
      );
    case 'search':
      return (
        <svg {...common}>
          <circle cx="11" cy="11" r="7" />
          <path d="M20 20l-3.8-3.8" />
        </svg>
      );
    case 'back':
      return (
        <svg {...common}>
          <path d="M15 18l-6-6 6-6" />
        </svg>
      );
    case 'heart':
      return (
        <svg {...common}>
          <path d="M12 20.4l-1.35-1.23C5.6 14.6 2.5 11.77 2.5 8.3A4.8 4.8 0 0 1 7.3 3.5c1.74 0 3.41.81 4.7 2.13A6.27 6.27 0 0 1 16.7 3.5a4.8 4.8 0 0 1 4.8 4.8c0 3.47-3.1 6.3-8.15 10.88L12 20.4z" />
        </svg>
      );
    case 'heartFilled':
      return (
        <svg {...common} fill="currentColor" stroke="none">
          <path d="M12 21.1l-1.45-1.32C5.4 15.11 2 12.02 2 8.25 2 5.18 4.42 2.75 7.5 2.75c1.74 0 3.41.81 4.5 2.09a6.03 6.03 0 0 1 4.5-2.09C19.58 2.75 22 5.18 22 8.25c0 3.77-3.4 6.86-8.55 11.54L12 21.1z" />
        </svg>
      );
    case 'check':
      return (
        <svg {...common}>
          <path d="M20 6L9 17l-5-5" />
        </svg>
      );
    case 'checkCircle':
      return (
        <svg {...common}>
          <circle cx="12" cy="12" r="9" />
          <path d="m8 12.2 2.8 2.8L16.2 9.4" />
        </svg>
      );
    case 'volume':
      return (
        <svg {...common}>
          <path d="M11 5L6 9H3v6h3l5 4V5z" />
          <path d="M15.5 8.5a5 5 0 0 1 0 7" />
          <path d="M18.5 5.5a9 9 0 0 1 0 13" />
        </svg>
      );
    case 'mute':
      return (
        <svg {...common}>
          <path d="M11 5L6 9H3v6h3l5 4V5z" />
          <path d="M22 9l-6 6" />
          <path d="M16 9l6 6" />
        </svg>
      );
    case 'fullscreen':
      return (
        <svg {...common}>
          <path d="M4 9V4h5" />
          <path d="M20 9V4h-5" />
          <path d="M4 15v5h5" />
          <path d="M20 15v5h-5" />
        </svg>
      );
    case 'exitFullscreen':
      return (
        <svg {...common}>
          <path d="M9 4v5H4M15 4v5h5M9 20v-5H4M15 20v-5h5" />
        </svg>
      );
    case 'pip':
      return (
        <svg {...common}>
          <rect x="2.5" y="4.5" width="19" height="15" rx="2" />
          <rect x="11.5" y="11" width="7.5" height="5.5" rx="1" fill="currentColor" stroke="none" />
        </svg>
      );
    case 'subtitles':
      return (
        <svg {...common}>
          <rect x="3" y="5" width="18" height="14" rx="3.2" />
          <path d="M10.4 10.3a2.2 2.2 0 1 0 0 3.4M16.6 10.3a2.2 2.2 0 1 0 0 3.4" />
        </svg>
      );
    case 'subtitlesFilled':
      return (
        <svg {...common}>
          <rect x="3" y="5" width="18" height="14" rx="3.2" fill="currentColor" />
          <path d="M10.4 10.3a2.2 2.2 0 1 0 0 3.4M16.6 10.3a2.2 2.2 0 1 0 0 3.4" stroke="#141416" strokeWidth={2} />
        </svg>
      );
    case 'danmaku':
      return (
        <svg {...common}>
          <rect x="3" y="5" width="18" height="14" rx="3.2" />
          <path d="M7 10h4.6M14.4 10H17M9.4 14H17" />
        </svg>
      );
    case 'danmakuFilled':
      return (
        <svg {...common}>
          <rect x="3" y="5" width="18" height="14" rx="3.2" fill="currentColor" />
          <path d="M7 10h4.6M14.4 10H17M9.4 14H17" stroke="#141416" strokeWidth={2} />
        </svg>
      );
    case 'seekBack10':
      return (
        <svg {...common}>
          <path d="M4.5 12a7.5 7.5 0 1 0 2.2-5.3M4.5 4.5v3.6h3.6" />
          <text
            x="12.3"
            y="15.4"
            fill="currentColor"
            stroke="none"
            textAnchor="middle"
            fontSize="7.5"
            fontWeight="700"
            fontFamily="system-ui"
          >
            10
          </text>
        </svg>
      );
    case 'seekFwd10':
      return (
        <svg {...common}>
          <path d="M19.5 12a7.5 7.5 0 1 1-2.2-5.3M19.5 4.5v3.6h-3.6" />
          <text
            x="11.7"
            y="15.4"
            fill="currentColor"
            stroke="none"
            textAnchor="middle"
            fontSize="7.5"
            fontWeight="700"
            fontFamily="system-ui"
          >
            10
          </text>
        </svg>
      );
    case 'rotateLandscape':
      return (
        <svg {...common}>
          <rect x="3.5" y="7" width="17" height="10" rx="2.2" />
          <path d="M17 3.5a6 6 0 0 1 3.5 3.5M7 20.5A6 6 0 0 1 3.5 17" />
        </svg>
      );
    case 'audio':
      return (
        <svg {...common}>
          <path d="M4 10v4M8 7v10M12 4.5v15M16 8v8M20 10.5v3" />
        </svg>
      );
    case 'quality':
      return (
        <svg {...common}>
          <line x1="4" y1="7" x2="20" y2="7" />
          <circle cx="9" cy="7" r="2" />
          <line x1="4" y1="12" x2="20" y2="12" />
          <circle cx="15" cy="12" r="2" />
          <line x1="4" y1="17" x2="20" y2="17" />
          <circle cx="11" cy="17" r="2" />
        </svg>
      );
    case 'logout':
      return (
        <svg {...common}>
          <path d="M9 21H5a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2h4" />
          <path d="M16 17l5-5-5-5" />
          <path d="M21 12H9" />
        </svg>
      );
    case 'chevronRight':
      return (
        <svg {...common}>
          <path d="M9 18l6-6-6-6" />
        </svg>
      );
    case 'chevronDown':
      return (
        <svg {...common}>
          <path d="m6 9 6 6 6-6" />
        </svg>
      );
    case 'chevronUp':
      return (
        <svg {...common}>
          <path d="m18 15-6-6-6 6" />
        </svg>
      );
    case 'skipForward':
      return (
        <svg {...common}>
          <path d="M5 4l10 8-10 8V4z" />
          <path d="M19 5v14" />
        </svg>
      );
    case 'skipForwardDouble':
      return (
        <svg {...common} fill="currentColor" stroke="none">
          <path d="M5 6v12l7-6ZM12 6v12l7-6Z" />
        </svg>
      );
    case 'collections':
      return (
        <svg {...common}>
          <path d="M4 6h16" />
          <path d="M4 12h16" />
          <path d="M4 18h10" />
        </svg>
      );
    case 'plus':
      return (
        <svg {...common}>
          <path d="M12 5v14" />
          <path d="M5 12h14" />
        </svg>
      );
    case 'trash':
      return (
        <svg {...common}>
          <path d="M3 6h18" />
          <path d="M8 6V4h8v2" />
          <path d="M6 6l1 14h10l1-14" />
        </svg>
      );
    case 'arrowUp':
      return (
        <svg {...common}>
          <path d="M12 19V5" />
          <path d="M5 12l7-7 7 7" />
        </svg>
      );
    case 'arrowDown':
      return (
        <svg {...common}>
          <path d="M12 5v14" />
          <path d="M19 12l-7 7-7-7" />
        </svg>
      );
    case 'settings':
      return (
        <svg {...common}>
          <circle cx="12" cy="12" r="3" />
          <path d="M19.4 15a1.65 1.65 0 0 0 .33 1.82l.06.06a2 2 0 1 1-2.83 2.83l-.06-.06a1.65 1.65 0 0 0-1.82-.33 1.65 1.65 0 0 0-1 1.51V21a2 2 0 1 1-4 0v-.09a1.65 1.65 0 0 0-1-1.51 1.65 1.65 0 0 0-1.82.33l-.06.06a2 2 0 1 1-2.83-2.83l.06-.06a1.65 1.65 0 0 0 .33-1.82 1.65 1.65 0 0 0-1.51-1H3a2 2 0 1 1 0-4h.09a1.65 1.65 0 0 0 1.51-1 1.65 1.65 0 0 0-.33-1.82l-.06-.06a2 2 0 1 1 2.83-2.83l.06.06a1.65 1.65 0 0 0 1.82.33h.08a1.65 1.65 0 0 0 1-1.51V3a2 2 0 1 1 4 0v.09a1.65 1.65 0 0 0 1 1.51 1.65 1.65 0 0 0 1.82-.33l.06-.06a2 2 0 1 1 2.83 2.83l-.06.06a1.65 1.65 0 0 0-.33 1.82v.08a1.65 1.65 0 0 0 1.51 1H21a2 2 0 1 1 0 4h-.09a1.65 1.65 0 0 0-1.51 1z" />
        </svg>
      );
    case 'download':
      return (
        <svg {...common}>
          <path d="M21 15v4a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2v-4" />
          <path d="M7 10l5 5 5-5" />
          <path d="M12 15V3" />
        </svg>
      );
    case 'keyboard':
      return (
        <svg {...common}>
          <rect x="2.5" y="5" width="19" height="14" rx="2.5" />
          <path d="M6.5 9.5h.01" />
          <path d="M10 9.5h.01" />
          <path d="M14 9.5h.01" />
          <path d="M17.5 9.5h.01" />
          <path d="M6.5 13h.01" />
          <path d="M17.5 13h.01" />
          <path d="M9.5 13h5" />
          <path d="M7.5 16h9" />
        </svg>
      );
    case 'info':
      return (
        <svg {...common}>
          <circle cx="12" cy="12" r="9.5" />
          <path d="M12 16v-4.5" />
          <path d="M12 8h.01" />
        </svg>
      );
    case 'close':
      return (
        <svg {...common}>
          <path d="M18 6L6 18" />
          <path d="M6 6l12 12" />
        </svg>
      );
    case 'externalLink':
      return (
        <svg {...common}>
          <path d="M14 3h7v7m0-7L10 14" />
          <path d="M10 3H3v18h18v-7" />
        </svg>
      );
    case 'clock':
      return (
        <svg {...common}>
          <circle cx="12" cy="12" r="9" />
          <path d="M12 7v5l3 2" />
        </svg>
      );
    case 'sliders':
      return (
        <svg {...common}>
          <path d="M4 7h9m4 0h3M4 17h3m4 0h9" />
          <circle cx="15" cy="7" r="2" />
          <circle cx="9" cy="17" r="2" />
        </svg>
      );
    case 'sortLines':
      return (
        <svg {...common}>
          <path d="M4 7h16M7 12h10M10 17h4" />
        </svg>
      );
    case 'switchUser':
      return (
        <svg {...common}>
          <circle cx="9" cy="8" r="3.5" />
          <path d="M2.5 20a6.5 6.5 0 0 1 13 0" />
          <path d="M16 4.6a3.5 3.5 0 0 1 0 6.8M18.5 14a6.5 6.5 0 0 1 3 6" />
        </svg>
      );
    case 'star':
      return (
        <svg {...common} fill="currentColor">
          <path d="m12 2 3 6.5 7 1-5 5 1.2 7L12 18l-6.2 3.5L7 14.5l-5-5 7-1Z" />
        </svg>
      );
    case 'moreHorizontal':
      return (
        <svg {...common}>
          <circle cx="5.5" cy="12" r="1.4" fill="currentColor" stroke="none" />
          <circle cx="12" cy="12" r="1.4" fill="currentColor" stroke="none" />
          <circle cx="18.5" cy="12" r="1.4" fill="currentColor" stroke="none" />
        </svg>
      );
    case 'edit':
      return (
        <svg {...common}>
          <path d="M4 20h4L19 9l-4-4L4 16Z" />
          <path d="m13.5 6.5 4 4" />
        </svg>
      );
    case 'grip':
      return (
        <svg {...common}>
          <circle cx="9" cy="6" r="1.2" fill="currentColor" stroke="none" />
          <circle cx="15" cy="6" r="1.2" fill="currentColor" stroke="none" />
          <circle cx="9" cy="12" r="1.2" fill="currentColor" stroke="none" />
          <circle cx="15" cy="12" r="1.2" fill="currentColor" stroke="none" />
          <circle cx="9" cy="18" r="1.2" fill="currentColor" stroke="none" />
          <circle cx="15" cy="18" r="1.2" fill="currentColor" stroke="none" />
        </svg>
      );
    case 'upload':
      return (
        <svg {...common}>
          <path d="M12 15V4" />
          <path d="m7 9 5-5 5 5" />
          <path d="M5 15v3a2 2 0 0 0 2 2h10a2 2 0 0 0 2-2v-3" />
        </svg>
      );
  }
}
