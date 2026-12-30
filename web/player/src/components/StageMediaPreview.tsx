import { useEffect, useLayoutEffect, useRef, useState, useSyncExternalStore, type ReactNode } from 'react';
import { useQuery } from '@goby/shared/queryCache';
import { api, safeResolveMediaUrl } from '../lib/api.ts';
import { useBackgroundMotion } from '../lib/backgroundMotion.ts';
import { stagePreviewPriority } from '../lib/stagePreferences.ts';
import { Icon } from './Icons';
import './stage-media-preview.css';

const motionQuery = '(min-width: 720px) and (pointer: fine) and (prefers-reduced-motion: no-preference)';
const detach = (media: HTMLMediaElement) => {
  media.pause();
  media.muted = true;
  media.removeAttribute('src');
  media.load();
};

function subscribeToMotion(update: () => void) {
  const query = matchMedia(motionQuery);
  query.addEventListener('change', update);
  document.addEventListener('visibilitychange', update);
  return () => {
    query.removeEventListener('change', update);
    document.removeEventListener('visibilitychange', update);
  };
}

function motionAvailable() {
  return !document.hidden && matchMedia(motionQuery).matches;
}

export function StageMediaPreview({
  itemId,
  enabled = true,
  delayMs = 620,
  soundButtonClassName = 'stage-preview-sound',
  className,
  children,
}: {
  itemId?: number;
  enabled?: boolean;
  delayMs?: number;
  soundButtonClassName?: string;
  className: string;
  children?: ReactNode;
}) {
  const motion = useBackgroundMotion();
  const available = useSyncExternalStore(subscribeToMotion, motionAvailable, () => false);
  const sessionId = api.getSession()?.sessionId;
  const owner = enabled && motion && available && sessionId && itemId ? `${sessionId}:${itemId}` : undefined;
  const order = stagePreviewPriority.useValue();
  const [readyOwner, setReadyOwner] = useState<string>();
  useEffect(() => {
    if (!owner || delayMs <= 0) return;
    const timer = window.setTimeout(() => setReadyOwner(owner), delayMs);
    return () => window.clearTimeout(timer);
  }, [owner, delayMs]);
  const queryReady = Boolean(owner) && (delayMs <= 0 || readyOwner === owner);
  const response = useQuery(queryReady ? ['stage-preview', owner] : null,
    (signal) => api.v1('getItemStagePreviews', { path: { itemId: itemId! }, options: { signal } }), { staleTimeMs: 30_000 });
  const video = useRef<HTMLVideoElement>(null);
  const audio = useRef<HTMLAudioElement>(null);
  const [picture, setPicture] = useState(false);
  const [sound, setSound] = useState<{ kind: 'video' | 'audio'; url: string }>();
  const [audible, setAudible] = useState(false);
  const advance = useRef<() => void>(() => undefined);

  useLayoutEffect(() => {
    const pictureMedia = video.current;
    const songMedia = audio.current;
    setPicture(false);
    setAudible(false);
    setSound(undefined);
    const sources = response.data?.sources;
    if (!owner || !sources?.length || !pictureMedia || !songMedia) return;
    const candidates = order.split(',').flatMap((kind) => sources.filter((source) => source.kind === kind));
    let candidateIndex = 0;
    let loadTimer = 0;
    let stopped = false;
    let attempt = 0;
    const clearLoad = () => window.clearTimeout(loadTimer);
    const onPlaying = () => {
      clearLoad();
      setPicture(true);
    };
    const next = () => {
      if (stopped) return;
      clearLoad();
      const currentAttempt = ++attempt;
      detach(pictureMedia);
      detach(songMedia);
      setPicture(false);
      setAudible(false);
      setSound(undefined);
      while (candidateIndex < candidates.length) {
        const candidate = candidates[candidateIndex++]!;
        const resolved = safeResolveMediaUrl(api, candidate.url);
        if (!resolved) continue;
        if (candidate.mime.startsWith('audio/')) {
          if (!songMedia.canPlayType(candidate.mime)) continue;
          setSound({ kind: 'audio', url: resolved });
          return;
        }
        if (!candidate.mime.startsWith('video/') || !pictureMedia.canPlayType(candidate.mime)) continue;
        if (candidate.sound) setSound({ kind: 'video', url: resolved });
        pictureMedia.src = resolved;
        loadTimer = window.setTimeout(next, 8000);
        void pictureMedia.play().catch(() => { if (!stopped && currentAttempt === attempt) next(); });
        return;
      }
    };
    advance.current = next;
    pictureMedia.addEventListener('playing', onPlaying);
    pictureMedia.addEventListener('error', next);
    songMedia.addEventListener('error', next);
    next();
    return () => {
      stopped = true;
      clearLoad();
      pictureMedia.removeEventListener('playing', onPlaying);
      pictureMedia.removeEventListener('error', next);
      songMedia.removeEventListener('error', next);
      detach(pictureMedia);
      detach(songMedia);
    };
  }, [owner, response.data, order]);

  function toggleSound() {
    if (!sound) return;
    const media = sound.kind === 'audio' ? audio.current : video.current;
    if (!media) return;
    if (audible) {
      media.muted = true;
      if (sound.kind === 'audio') media.pause();
      setAudible(false);
      return;
    }
    if (sound.kind === 'audio' && !media.hasAttribute('src')) media.src = sound.url;
    media.muted = false;
    setAudible(true);
    void media.play().catch((error: unknown) => {
      if (media.getAttribute('src') !== sound.url) return;
      media.muted = true;
      setAudible(false);
      if (!(error instanceof DOMException && ['AbortError', 'NotAllowedError'].includes(error.name))) advance.current();
    });
  }
  const label = sound?.kind === 'audio'
    ? audible ? '停止播放主题音乐' : '播放主题音乐'
    : audible ? '关闭预览声音' : '开启预览声音';

  return <>
    <div className={className} aria-hidden="true">
      {children}
      {owner && <video ref={video} className={`stage-preview-video${picture ? ' is-visible' : ''}`} muted
        playsInline preload="none" loop disablePictureInPicture disableRemotePlayback tabIndex={-1} />}
      {owner && <audio ref={audio} muted preload="none" tabIndex={-1} onEnded={() => setAudible(false)} />}
    </div>
    {owner && sound && (sound.kind === 'audio' || picture) && <button type="button" className={soundButtonClassName} aria-label={label}
      title={label} aria-pressed={audible} onClick={(event) => { event.stopPropagation(); toggleSound(); }}><Icon name={audible ? 'volume' : 'mute'} size={18} /></button>}
  </>;
}
