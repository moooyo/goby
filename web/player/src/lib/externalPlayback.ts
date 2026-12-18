export type ExternalPlayerId = 'manual' | 'vlc' | 'iina' | 'infuse' | 'potplayer' | 'mpv' | 'mx' | 'dandanplay';
type Platform = 'windows' | 'mac' | 'linux' | 'ios' | 'android';

const playerNames: Record<ExternalPlayerId, string> = {
  manual: '手动复制链接', vlc: 'VLC', iina: 'IINA', infuse: 'Infuse', potplayer: 'PotPlayer', mpv: 'mpv', mx: 'MX Player', dandanplay: '弹弹play',
};

const platformPlayers: Record<Platform, readonly ExternalPlayerId[]> = {
  windows: ['potplayer', 'mpv', 'dandanplay'], mac: ['iina', 'infuse', 'mpv'], linux: ['mpv'],
  ios: ['vlc', 'infuse'], android: ['vlc', 'mx', 'dandanplay'],
};

export function externalPlaybackPlatform(userAgent = globalThis.navigator?.userAgent ?? '', touchPoints = globalThis.navigator?.maxTouchPoints ?? 0): Platform {
  if (/iPhone|iPad|iPod/.test(userAgent) || (/Macintosh/.test(userAgent) && touchPoints > 1)) return 'ios';
  if (/Android/.test(userAgent)) return 'android';
  if (/Windows/.test(userAgent)) return 'windows';
  if (/Macintosh|Mac OS X/.test(userAgent)) return 'mac';
  return 'linux';
}

export function availableExternalPlayers(platform = externalPlaybackPlatform()) {
  return (['manual', ...platformPlayers[platform]] as const).map((id) => ({ id, label: playerNames[id] }));
}

const preferenceKey = 'goby.player.external-application.v1';

export function readExternalPlayer(platform = externalPlaybackPlatform()): ExternalPlayerId {
  try {
    const stored = globalThis.localStorage?.getItem(preferenceKey);
    return availableExternalPlayers(platform).find(({ id }) => id === stored)?.id ?? 'manual';
  } catch {
    return 'manual';
  }
}

export function setExternalPlayer(id: ExternalPlayerId) {
  try {
    globalThis.localStorage?.setItem(preferenceKey, id);
  } catch {
    // Settings remain usable in browsers that disable persistent storage.
  }
}

function androidIntent(url: URL, packageName: string) {
  // Escaping # prevents media fragments from being confused with Intent fields.
  return `intent://${url.href.slice(url.protocol.length + 2).replaceAll('#', '%23')}#Intent;scheme=${url.protocol.slice(0, -1)};package=${packageName};type=video/*;end`;
}

export function externalPlaybackURL(player: ExternalPlayerId, source: string, origin: string, platform = externalPlaybackPlatform()): string | null {
  if (!platformPlayers[platform].includes(player)) return null;
  let url: URL;
  try {
    url = new URL(source, origin);
  } catch {
    return null;
  }
  if (url.origin !== origin || !['https:', 'http:'].includes(url.protocol) || url.username || url.password || url.hash
    || !/^\/media\/v1\/assets\/[1-9]\d*\/direct$/.test(url.pathname) || !url.searchParams.get('ticket')) return null;
  const encoded = encodeURIComponent(url.href);
  switch (player) {
    case 'iina': return `iina://weblink?url=${encoded}`;
    case 'infuse': return `infuse://x-callback-url/play?url=${encoded}`;
    case 'vlc': return platform === 'android' ? androidIntent(url, 'org.videolan.vlc') : `vlc-x-callback://x-callback-url/stream?url=${encoded}`;
    case 'mx': return androidIntent(url, 'com.mxtech.videoplayer.ad');
    case 'potplayer': return `potplayer:${url.href}`;
    case 'mpv': return `mpv://${platform === 'mac' ? encodeURIComponent(encoded) : encoded}`;
    case 'dandanplay': return platform === 'android' ? androidIntent(url, 'com.xyoye.dandanplay') : `ddplay:${encoded}`;
    default: return null;
  }
}
