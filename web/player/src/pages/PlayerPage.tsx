import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import type { CSSProperties, PointerEvent as ReactPointerEvent, ReactNode } from 'react';
import Hls from 'hls.js';
import { useApp } from '../context';
import { MediaImage } from '../components';
import { useRemotePlayback } from '../components/RemoteControl';
import type { RemotePlaybackCommand } from '../lib/remoteControl';
import { api, ApiError, type HLSExternalTextTransport } from '../lib/api';
import { videoResolution } from '../lib/mediaFormat';
import { nativeHLSStartupRecovery, supportsNativeHLSStartupRecovery } from '../lib/nativeHLSStartup';
import { seekThumbnailAt, seekThumbnails, seekThumbnailUrl, type SeekThumbnail } from '../lib/seekPreviews';
import { subtitleStyles } from '../lib/subtitleStyles';
import { bindNativeHLSSubtitles, loadDirectSubtitleTrack, loadHLSExternalText, subtitleCueText, subtitleFragmentLoader } from '../lib/subtitlePlayback';
import { isPlayableSubtitle, loadItemPreferences, resolveItemPreferences, setItemPreferences } from '../lib/preferences';
import { IntroCreditsController, type IntroCreditsState } from '../lib/playback/IntroCreditsController';
import { canSwitchAudioInPlace, normalizeNativeAudioTracks, switchAudioInPlace, switchNativeAudioInPlace, type NativeAudioTrackListLike } from '../lib/playback/multiaudio';
import { ProgressReporter } from '../lib/playback/ProgressReporter';
import { TicketRefresher } from '../lib/playback/ticketRefresher';
import { createAssRendererAdapter, type AssRendererAdapter } from '../lib/subtitles/ass/AssRendererAdapter';
import { loadAssFonts } from '../lib/subtitles/ass/fontLoader';
import { PgsCanvasRenderer } from '../lib/subtitles/pgs/PgsCanvasRenderer';
import { SubtitleController } from '../lib/subtitles/SubtitleController';
import type { AuthSession, MediaItem, PlaybackOptions, PlaybackSession, Quality } from '../types';
import { canSeekTo, clamp, clock, CREDITS_COUNTDOWN_SECONDS, resolveCreditsIntervals, episodeLabel, introInterval, streamLabel, TICKS_PER_SECOND } from './playerUtils';
import './player.css';

const NATIVE_HLS_OPEN_TIMEOUT_MS = 30_000;
const NATIVE_HLS_POSITION_POLL_MS = 250;
const NATIVE_HLS_SEEK_RETRY_MS = 750;
const MEDIA_PLAYBACK_ERROR = '当前影片无法播放，请尝试其他画质。';
const REATTACHED_PLAYBACK_ERROR = '重新连接后仍无法开始播放，请手动重试或尝试其他画质。';

function isHLSPlayback(session: PlaybackSession): boolean {
  return /\.m3u8(?:\?|$)/i.test(session.url) || session.method === 'Transcode' && session.source.TranscodingSubProtocol === 'hls';
}

function hlsTransport(video: HTMLVideoElement | null) {
  if (Hls.isSupported()) return 'mse';
  return video?.canPlayType('application/vnd.apple.mpegurl') ? 'native' : null;
}

function isFiniteHLS(session: PlaybackSession) {
  const source = session.source;
  const duration = source.RunTimeTicks ?? 0;
  return isHLSPlayback(session) && Number.isFinite(duration) && duration > 0
    && !source.RequiresOpening && !source.RequiresClosing && !source.IsInfiniteStream;
}

function validExternalTextIndex(index: unknown): index is number {
  return typeof index === 'number' && Number.isInteger(index) && index >= 0 && index <= 4095;
}

function offerHLSExternalText(transport: ReturnType<typeof hlsTransport>): HLSExternalTextTransport | undefined {
  if (transport === 'native') return 'native';
  // Qualify the MSE change on desktop Chromium without opting Safari into it.
  const agent = navigator.userAgent;
  if (transport === 'mse' && /\b(?:Chrome|HeadlessChrome|Chromium)\//.test(agent) && !/Android|iPhone|iPad|iPod/.test(agent)) return 'mse';
}

function negotiatedHLSExternalText(session: PlaybackSession, transport: HLSExternalTextTransport | undefined) {
  if (!transport || !isFiniteHLS(session)) return;
  const source = session.source;
  if (transport === 'native') return source.GobyNativeHLSExternalText;
  if (session.method === 'Transcode' && source.TranscodingSubProtocol === 'hls' && source.TranscodingContainer === 'ts') {
    return source.GobyMSEHLSExternalText;
  }
}

function externalTextTracks(session: PlaybackSession, itemId: string, transport: HLSExternalTextTransport | undefined): Map<number, string> | undefined {
  const view = negotiatedHLSExternalText(session, transport);
  if (view === undefined) return;
  const tracks = new Map<number, string>();
  if (!Array.isArray(view?.Tracks) || view.Tracks.length > 8) return tracks;
  const seen = new Set<number>();
  for (const track of view.Tracks) {
    if (!validExternalTextIndex(track?.StreamIndex)) continue;
    const index = track.StreamIndex;
    if (seen.has(index)) { tracks.delete(index); continue; }
    seen.add(index);
    const url = api.hlsExternalTextUrl(session, itemId, index, track.DeliveryUrl);
    if (url) tracks.set(index, url);
  }
  return tracks;
}

type Panel = 'episodes' | 'subtitles' | 'audio' | 'quality' | 'rate' | 'settings' | null;
type ActivePgsTrack = {
  session: PlaybackSession;
  streamIndex: number;
  url: string;
  generation: number;
};
type ActiveAssTrack = {
  session: PlaybackSession;
  streamIndex: number;
  url: string;
  generation: number;
};
type ActivePlayback = {
  session: PlaybackSession;
  owner: AuthSession;
  item: MediaItem;
  selection: PlaybackOptions;
  reporter: ProgressReporter;
  externalTextTransport?: HLSExternalTextTransport;
  ownsExternalText?: boolean;
  nativeFiniteHLS?: boolean;
  startupRecovery?: ReturnType<typeof nativeHLSStartupRecovery>;
  ticketRefresher?: TicketRefresher;
  subtitleController?: SubtitleController;
  setSubtitleTrack?: (index: number) => boolean;
  disposeOpening?: () => void;
  disposeSubtitles?: () => void;
};

function Glyph({ name, size = 24 }: { name: string; size?: number }) {
  const paths: Record<string, ReactNode> = {
    back: <path d="m14.5 6-6 6 6 6" />,
    play: <path d="M8 5.6v12.8a1 1 0 0 0 1.52.85l10.2-6.4a1 1 0 0 0 0-1.7L9.52 4.75A1 1 0 0 0 8 5.6Z" fill="currentColor" stroke="none" />,
    pause: <><rect x="6" y="5" width="4" height="14" rx="1.2" fill="currentColor" stroke="none" /><rect x="14" y="5" width="4" height="14" rx="1.2" fill="currentColor" stroke="none" /></>,
    rewind: <><path d="M4.5 12a7.5 7.5 0 1 0 2.2-5.3M4.5 4.5v3.6h3.6" /><text x="12.3" y="15.4" fill="currentColor" stroke="none" textAnchor="middle" fontSize="7.5" fontWeight="700">10</text></>,
    forward: <><path d="M19.5 12a7.5 7.5 0 1 1-2.2-5.3M19.5 4.5v3.6h-3.6" /><text x="11.7" y="15.4" fill="currentColor" stroke="none" textAnchor="middle" fontSize="7.5" fontWeight="700">10</text></>,
    next: <><path d="M6 5.8v12.4l9.5-6.2Z" fill="currentColor" stroke="none" /><path d="M18 5.5v13" /></>,
    volume: <><path d="M4 9.5v5h3.4l4.6 4V5.5l-4.6 4Z" fill="currentColor" /><path d="M15.6 9.2a4 4 0 0 1 0 5.6M18.4 6.5a7.8 7.8 0 0 1 0 11" /></>,
    mute: <><path d="M4 9.5v5h3.4l4.6 4V5.5l-4.6 4Z" fill="currentColor" /><path d="m16 9.5 5 5m0-5-5 5" /></>,
    episodes: <path d="M4 6.5h16M4 12h16M4 17.5h10" />,
    subtitles: <><rect x="3" y="5" width="18" height="14" rx="3" /><path d="M10.4 10.3a2.2 2.2 0 1 0 0 3.4M16.6 10.3a2.2 2.2 0 1 0 0 3.4" /></>,
    audio: <path d="M4 10v4M8 7v10M12 4.5v15M16 8v8M20 10.5v3" />,
    fullscreen: <path d="M4 9V4h5M20 9V4h-5M4 15v5h5M20 15v5h-5" />,
    restore: <path d="M9 4v5H4M15 4v5h5M9 20v-5H4M15 20v-5h5" />,
    close: <path d="m6 6 12 12M18 6 6 18" />,
    check: <path d="m5 12.5 4.2 4.2L19 7" />,
    skip: <path d="M5 6v12l7-6ZM12 6v12l7-6Z" fill="currentColor" stroke="none" />,
    more: <><circle cx="5" cy="12" r="1" /><circle cx="12" cy="12" r="1" /><circle cx="19" cy="12" r="1" /></>,
    restart: <path d="M4.5 12a7.5 7.5 0 1 0 2.2-5.3M4.5 4.5v3.6h3.6" />,
  };
  return <svg width={size} height={size} viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="1.9" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true">{paths[name] ?? paths.more}</svg>;
}

export function PlayerPage({ id, restart = false, remoteOptions, remoteRequestId }: { id: string; restart?: boolean; remoteOptions?: PlaybackOptions; remoteRequestId?: number }) {
  const app = useApp();
  const appRef = useRef(app);
  appRef.current = app;
  const rootRef = useRef<HTMLDivElement>(null);
  const videoRef = useRef<HTMLVideoElement>(null);
  const subtitleCanvasRef = useRef<HTMLCanvasElement>(null);
  const assHostRef = useRef<HTMLDivElement>(null);
  const assAdapterRef = useRef<{ session: PlaybackSession; adapter: AssRendererAdapter; fontAbort: AbortController } | null>(null);
  const assGenerationRef = useRef(0);
  const pgsGenerationRef = useRef(0);
  const hlsRef = useRef<Hls | null>(null);
  const hlsOpening = useRef<(() => void) | null>(null);
  const activeRef = useRef<ActivePlayback | null>(null);
  const generationRef = useRef(0);
  const negotiationRef = useRef<AbortController | null>(null);
  const requestedPosition = useRef(0);
  const hideTimer = useRef<ReturnType<typeof setTimeout> | undefined>(undefined);
  const flashTimer = useRef<ReturnType<typeof setTimeout> | undefined>(undefined);
  const controlHeld = useRef(false);
  const panelRef = useRef<HTMLDivElement>(null);
  const panelTriggerRef = useRef<HTMLElement | null>(null);
  const episodeRow = useRef<HTMLDivElement>(null);
  const dragRef = useRef(false);
  const pauseIntent = useRef(false);
  const preserveNativeSelection = useRef(false);
  const introCreditsRef = useRef<IntroCreditsController>(new IntroCreditsController({ countdownSeconds: CREDITS_COUNTDOWN_SECONDS }));
  const itemOwner = useRef<MediaItem | null>(null);
  const [item, setItem] = useState<MediaItem | null>(null);
  const [playback, setPlayback] = useState<PlaybackSession | null>(null);
  const [selection, setSelection] = useState<PlaybackOptions>({});
  const [seasons, setSeasons] = useState<MediaItem[]>([]);
  const [episodes, setEpisodes] = useState<MediaItem[]>([]);
  const [seasonId, setSeasonId] = useState<string>();
  const [episodesLoading, setEpisodesLoading] = useState(false);
  const [episodesError, setEpisodesError] = useState(false);
  const [episodeEdges, setEpisodeEdges] = useState({ start: true, end: false });
  const [nextEpisode, setNextEpisode] = useState<MediaItem | null>(null);
  const [position, setPosition] = useState(0);
  const [duration, setDuration] = useState(0);
  const [buffered, setBuffered] = useState<{ from: number; to: number }[]>([]);
  const [playing, setPlaying] = useState(false);
  const [loading, setLoading] = useState(true);
  const [nativePositioning, setNativePositioning] = useState<{ session: PlaybackSession; paused: boolean } | null>(null);
  const [error, setError] = useState('');
  const [autoplayBlocked, setAutoplayBlocked] = useState(false);
  const [visible, setVisible] = useState(true);
  const [panel, setPanel] = useState<Panel>(null);
  const [volume, setVolume] = useState(0.8);
  const [muted, setMuted] = useState(false);
  const [rate, setRate] = useState(1);
  const [full, setFull] = useState(false);
  const [hover, setHover] = useState<number | null>(null);
  const [drag, setDrag] = useState<number | null>(null);
  const [resumeAt, setResumeAt] = useState<number | null>(null);
  const [flash, setFlash] = useState<'forward' | 'rewind' | null>(null);
  const [introCredits, setIntroCredits] = useState<IntroCreditsState>(() => introCreditsRef.current.getState());
  const [ended, setEnded] = useState(false);
  const [cues, setCues] = useState<string[]>([]);
  const [externalTextStatus, setExternalTextStatus] = useState<'preparing' | 'unavailable' | null>(null);
  const [assTrack, setAssTrack] = useState<ActiveAssTrack | null>(null);
  const [pgsTrack, setPgsTrack] = useState<ActivePgsTrack | null>(null);
  const [previewIndex, setPreviewIndex] = useState<{ playback: PlaybackSession; frames: SeekThumbnail[] } | null>(null);
  const [failedPreview, setFailedPreview] = useState('');
  const statusRef = useRef({ playing, panel, volume, muted, rate });
  statusRef.current = { playing, panel, volume, muted, rate };

  const previewRequested = hover !== null;
  useEffect(() => {
    if (!playback?.source.Id || !previewRequested || previewIndex?.playback === playback) return;
    const controller = new AbortController();
    const owner = playback;
    void seekThumbnails(id, owner.source.Id, controller.signal).then(frames => {
      if (!controller.signal.aborted) setPreviewIndex({ playback: owner, frames });
    }).catch(() => {
      // Unavailable derivatives remain a time-only preview for this session.
      if (!controller.signal.aborted) setPreviewIndex({ playback: owner, frames: [] });
    });
    return () => controller.abort();
  }, [id, playback, previewRequested, previewIndex?.playback, app.session.AccessToken, app.session.User.Id, app.session.serverUrl]);

  const reveal = useCallback(() => {
    setVisible(true);
    clearTimeout(hideTimer.current);
    hideTimer.current = setTimeout(() => {
      const status = statusRef.current;
      const keyboardFocus = rootRef.current?.contains(document.activeElement) && document.activeElement?.matches(':focus-visible');
      if (status.playing && !status.panel && !controlHeld.current && !keyboardFocus && !dragRef.current) setVisible(false);
    }, 2800);
  }, []);

  const createProgressReporter = useCallback((
    session: PlaybackSession,
    owner: AuthSession,
    target: MediaItem,
    resolved: PlaybackOptions,
    initialPositionSec: number,
    generation: number,
  ) => new ProgressReporter(
    {
      itemId: target.Id,
      session,
      owner,
      selection: resolved,
      generation,
      initialPositionSec,
    },
    {
      api,
      autoHeartbeat: true,
      readMediaSnapshot: () => {
        const video = videoRef.current;
        return {
          isPaused: video?.paused ?? true,
          isMuted: video?.muted ?? false,
          volume: video?.volume ?? 0.8,
          playbackRate: video?.playbackRate ?? 1,
          canSeek: true,
        };
      },
      onReportError: () => {
        appRef.current.notify('观看进度暂未同步，网络恢复后将再次保存。');
      },
    },
  ), []);

  const stop = useCallback((active: ActivePlayback | null, immediate = false) => {
    if (!active) return Promise.resolve();
    return active.reporter.stopNow(undefined, {
      immediate,
      beforeStop: () => {
        active.startupRecovery?.dispose();
        active.ticketRefresher?.dispose();
        active.disposeOpening?.();
        active.disposeSubtitles?.();
      },
    });
  }, []);

  const setOpeningIntent = useCallback((paused: boolean) => {
    pauseIntent.current = paused;
    setNativePositioning(owner => owner && owner.paused !== paused ? { ...owner, paused } : owner);
  }, []);

  const markReadyPaused = useCallback((active: ActivePlayback, video: HTMLVideoElement) => {
    if (!pauseIntent.current || !video.paused || active.reporter.isStopped || active.reporter.isStarted) return;
    const pos = Math.max(0, video.currentTime);
    setPosition(pos);
    setLoading(false); setPlaying(false); setVisible(true);
    void active.reporter.reportStarted(pos);
  }, []);

  const begin = useCallback(async (target: MediaItem, at: number, options: PlaybackOptions, keepPaused = false) => {
    const generation = ++generationRef.current;
    const owner = appRef.current.session;
    negotiationRef.current?.abort();
    const controller = new AbortController();
    negotiationRef.current = controller;
    const current = () => !controller.signal.aborted && generation === generationRef.current && api.matchesSession(owner);
    const previous = activeRef.current;
    if (previous) preserveNativeSelection.current = previous.nativeFiniteHLS === true;
    activeRef.current = null;
    hlsOpening.current = null;
    videoRef.current?.pause();
    setPlayback(null);
    setLoading(true);
    setError('');
    setAutoplayBlocked(false);
    pauseIntent.current = keepPaused;
    setPlaying(false);
    setEnded(false);
    setNativePositioning(null);
    setCues([]);
    setExternalTextStatus(null);
    setPgsTrack(null);
    setBuffered([]);
    setPosition(at);
    requestedPosition.current = at;
    setHover(null);
    setDrag(null);
    setFailedPreview('');
    const authChanged = () => { if (!api.matchesSession(owner)) controller.abort(); };
    window.addEventListener('goby:session', authChanged);
    try {
      await stop(previous);
      if (!current()) return;
      const transport = options.external ? null : hlsTransport(videoRef.current);
      const externalTextTransport = options.external ? undefined : offerHLSExternalText(transport);
      const session = await api.negotiatePlayback(target.Id, { ...options, startTimeTicks: Math.round(at * TICKS_PER_SECOND) }, {
        externalText: externalTextTransport,
        startupRecovery: externalTextTransport === 'native' && supportsNativeHLSStartupRecovery(),
        mse: transport === 'mse',
      }, controller.signal);
      // An unmounted negotiation has no attached media. Its prepared play ID
      // can be reused by the next start, so don't send an obsolete Stop for it.
      if (!current()) return;
      const confirmed = negotiatedHLSExternalText(session, externalTextTransport)?.SelectedStreamIndex;
      const resolved = {
        ...options,
        audioStreamIndex: options.audioStreamIndex ?? session.source.DefaultAudioStreamIndex,
        subtitleStreamIndex: confirmed === -1 || validExternalTextIndex(confirmed) ? confirmed
          : options.subtitleStreamIndex ?? session.source.DefaultSubtitleStreamIndex ?? -1,
      };
      const reporter = createProgressReporter(session, owner, target, resolved, at, generation);
      activeRef.current = { session, owner, item: target, selection: resolved, reporter, externalTextTransport };
      setSelection(resolved);
      setDuration((session.source.RunTimeTicks ?? target.RunTimeTicks ?? 0) / TICKS_PER_SECOND);
      setPlayback(session);
      reveal();
    } catch (failure) {
      if (!current()) return;
      const code = failure instanceof ApiError ? failure.code : '';
      setError(code === 'NoCompatibleStream'
        ? '服务器无法为当前浏览器和所选画质、音轨或字幕提供兼容的视频流。请尝试其他播放选项。'
        : code === 'playback_timeout'
          ? '服务器准备播放超时。请重试，或切换音轨、字幕或画质。'
          : '无法开始播放，请检查服务器连接，或尝试其他画质。');
      setLoading(false);
      setVisible(true);
    } finally {
      window.removeEventListener('goby:session', authChanged);
      if (negotiationRef.current === controller) negotiationRef.current = null;
    }
  }, [createProgressReporter, reveal, stop]);

  useEffect(() => {
    let disposed = false;
    itemOwner.current = null;
    preserveNativeSelection.current = false;
    setItem(null);
    setNextEpisode(null);
    setPgsTrack(null);
    setIntroCredits(introCreditsRef.current.reset({ itemId: id, countdownSeconds: CREDITS_COUNTDOWN_SECONDS }));
    setPanel(null);
    setSeasons([]);
    setEpisodes([]);
    setSeasonId(undefined);
    setResumeAt(null);
    setLoading(true);
    setError('');
    api.item(id).then(async (target) => {
      if (disposed) return;
      itemOwner.current = target;
      setItem(target);
      appRef.current.setBackdrop(target, 'stage', target.SeriesId ? null : target);
      await loadItemPreferences(target.SeriesId || target.Id).catch(() => undefined);
      if (disposed) return;
      const preferences = resolveItemPreferences(target);
      const options: PlaybackOptions = { quality: preferences.quality ?? appRef.current.prefs.quality, audioStreamIndex: preferences.audioStreamIndex, subtitleStreamIndex: preferences.subtitleStreamIndex, ...remoteOptions };
      setSelection(options);
      const at = remoteOptions?.startTimeTicks !== undefined ? remoteOptions.startTimeTicks / TICKS_PER_SECOND : restart ? 0 : (target.UserData?.PlaybackPositionTicks ?? 0) / TICKS_PER_SECOND;
      if (at > 0) setResumeAt(at);
      void begin(target, at, options);
      if (target.SeriesId) {
        try {
          const [seasonResult, episodeResult] = await Promise.all([api.seasons(target.SeriesId), api.episodes(target.SeriesId)]);
          if (disposed) return;
          const nonEmptySeasons = seasonResult.Items.filter((season) => episodeResult.Items.some((entry) => entry.SeasonId === season.Id || entry.ParentId === season.Id));
          const validSeasons = nonEmptySeasons.length ? nonEmptySeasons : episodeResult.Items.length ? seasonResult.Items : [];
          setSeasons(validSeasons);
          setSeasonId(validSeasons.some((season) => season.Id === target.SeasonId) ? target.SeasonId : validSeasons[0]?.Id);
          const ordered = [...episodeResult.Items].filter((entry) => !entry.IsMissing).sort((a, b) => (a.ParentIndexNumber ?? 0) - (b.ParentIndexNumber ?? 0) || (a.IndexNumber ?? 0) - (b.IndexNumber ?? 0));
          const current = ordered.findIndex((entry) => entry.Id === target.Id);
          setNextEpisode(current >= 0 ? ordered[current + 1] ?? null : null);
        } catch { if (!disposed) setEpisodesError(true); }
      }
    }).catch(() => {
      if (!disposed) { setError('无法载入影片，请检查服务器连接后重试。'); setLoading(false); }
    });
    return () => {
      disposed = true;
      generationRef.current += 1;
      negotiationRef.current?.abort();
      const active = activeRef.current;
      activeRef.current = null;
      void stop(active);
      clearTimeout(hideTimer.current);
      clearTimeout(flashTimer.current);
    };
  }, [id, restart, remoteOptions, begin, stop, app.session.AccessToken, app.session.User.Id, app.session.serverUrl, app.session.SessionInfo?.Id]);

  useEffect(() => {
    if (!item?.SeriesId || itemOwner.current !== item) return;
    if (item.SeriesPrimaryImageTag) {
      const series: MediaItem = { Id: item.SeriesId, Name: item.SeriesName || item.Name, Type: 'Series', ImageTags: { Primary: item.SeriesPrimaryImageTag } };
      appRef.current.setBackdrop(item, 'stage', series);
      return;
    }
    const controller = new AbortController();
    void api.item(item.SeriesId, controller.signal).then(series => {
      if (!controller.signal.aborted && series.Id === item.SeriesId && series.Type === 'Series' && series.ImageTags?.Primary) appRef.current.setBackdrop(item, 'stage', series);
    }).catch(() => { /* Missing series artwork keeps the neutral playback accent. */ });
    return () => controller.abort();
  }, [item, app.session.AccessToken, app.session.User.Id, app.session.serverUrl]);

  useEffect(() => {
    if (!item?.SeriesId || panel !== 'episodes') return;
    let disposed = false;
    setEpisodesLoading(true);
    setEpisodesError(false);
    api.episodes(item.SeriesId, seasonId).then((result) => {
      if (disposed) return;
      setEpisodes(result.Items);
      setEpisodesLoading(false);
    }).catch(() => {
      if (!disposed) { setEpisodesError(true); setEpisodesLoading(false); }
    });
    return () => { disposed = true; };
  }, [item?.SeriesId, seasonId, panel]);

  useEffect(() => {
    if (panel !== 'episodes' || episodesLoading) return;
    const row = episodeRow.current;
    if (!row) return;
    const current = row?.querySelector<HTMLElement>('[data-current="true"]');
    const updateEdges = () => setEpisodeEdges({ start: row.scrollLeft <= 1, end: row.scrollLeft + row.clientWidth >= row.scrollWidth - 1 });
    if (current) row.scrollTo({ left: Math.max(0, current.offsetLeft - (row.clientWidth - current.offsetWidth) / 2), behavior: window.matchMedia('(prefers-reduced-motion: reduce)').matches ? 'auto' : 'smooth' });
    updateEdges();
    row.addEventListener('scroll', updateEdges, { passive: true });
    const observer = new ResizeObserver(updateEdges);
    observer.observe(row);
    return () => { row.removeEventListener('scroll', updateEdges); observer.disconnect(); };
  }, [panel, episodes, episodesLoading]);

  useEffect(() => {
    const video = videoRef.current;
    if (!video || !playback) return;
    const active = activeRef.current;
    if (active?.session !== playback || active.reporter.isStopped) return;
    const subtitles = new AbortController();
    let externalText: AbortController | undefined;
    let directText: AbortController | undefined;
    let refreshExternalText: (() => void) | undefined;
    let hls: Hls | undefined;
    let disposeNativeSubtitles: (() => void) | undefined;
    const clearClientTextSubtitles = () => {
      externalText?.abort();
      externalText = undefined;
      directText?.abort();
      directText = undefined;
      refreshExternalText = undefined;
      if (activeRef.current === active) {
        setCues([]);
        setExternalTextStatus(null);
      }
    };
    const disposeSubtitles = () => {
      if (subtitles.signal.aborted) return;
      subtitles.abort();
      clearClientTextSubtitles();
      active.setSubtitleTrack = undefined;
      if (activeRef.current === active) {
        setAssTrack(null);
        setPgsTrack(null);
      }
      disposeNativeSubtitles?.();
      if (hls) hls.subtitleTrack = -1;
    };
    active.disposeSubtitles = disposeSubtitles;
    let disposed = false;
    let detachStartEvents: (() => void) | undefined;
    let mediaRecovery = 0;
    video.volume = statusRef.current.volume;
    video.muted = statusRef.current.muted;
    video.playbackRate = statusRef.current.rate;
    const current = () => !disposed && activeRef.current === active && !active.reporter.isStopped && api.matchesSession(active.owner);
    const isHls = isHLSPlayback(playback);
    const transport = isHls ? hlsTransport(video) : null;
    const useMSE = transport === 'mse';
    const useNativeHLS = transport === 'native';
    active.nativeFiniteHLS = useNativeHLS && isFiniteHLS(playback);
    const textTransport = active.externalTextTransport === transport ? active.externalTextTransport : undefined;
    const externalTracks = externalTextTracks(playback, active.item.Id, textTransport);
    active.ownsExternalText = externalTracks !== undefined;
    const initialMediaTicket = playback.mediaTicket;
    const ticketPathPrefix = playback.mediaTicketPathPrefix;
    const ticketRefresher = initialMediaTicket && ticketPathPrefix
      ? new TicketRefresher({
          initialTicket: initialMediaTicket,
          pathPrefix: ticketPathPrefix,
          baseOrigin: window.location.origin,
          issueTicket: signal => {
            if (!current()) return Promise.reject(new DOMException('Playback session ended.', 'AbortError'));
            return api.issueMediaTicket(active.item.Id, ticketPathPrefix, 900, signal);
          },
        })
      : undefined;
    active.ticketRefresher = ticketRefresher;
    const rewriteTicketUrl = ticketRefresher ? (rawUrl: string) => ticketRefresher.rewriteUrl(rawUrl) : undefined;
    const subtitleController = new SubtitleController(playback, {
      hlsExternalTextTracks: externalTracks,
      ownsHlsExternalText: active.ownsExternalText,
      resolveMediaUrl: path => {
        const resolved = api.mediaUrl(path);
        return rewriteTicketUrl ? rewriteTicketUrl(resolved) : resolved;
      },
    });
    active.subtitleController = subtitleController;
    const hasSessionBoundSubtitles = Boolean(externalTracks || playback.externalAssSubtitles || playback.externalPgsSubtitles);
    const hasSessionBoundResources = hasSessionBoundSubtitles || Boolean(ticketRefresher);
    const claimStartup = useNativeHLS && externalTracks && supportsNativeHLSStartupRecovery() ? api.nativeHLSStartupClaim(playback, active.item.Id, active.owner) : undefined;
    const failNativeStartup = (message: string) => {
      if (!current()) return;
      void stop(active);
      video.pause();
      video.removeAttribute('src');
      video.load();
      setNativePositioning(owner => owner?.session === playback ? null : owner);
      setError(message);
      setLoading(false); setPlaying(false); setVisible(true);
    };
    const recovery = claimStartup && nativeHLSStartupRecovery(video, playback.url, {
      current: () => current() && videoRef.current === video && video.isConnected,
      claim: claimStartup,
      onPending: () => {
        setNativePositioning({ session: playback, paused: pauseIntent.current });
        setLoading(true); setPlaying(false); setVisible(true); setAutoplayBlocked(false);
      },
      // A second native MediaError cannot distinguish a timeout from Stop,
      // authorization failure or another media error. Never claim twice.
      onFailure: reattached => failNativeStartup(reattached ? REATTACHED_PLAYBACK_ERROR : MEDIA_PLAYBACK_ERROR),
    });
    active.startupRecovery = recovery;
    const finishRecovery = () => {
      const wasPending = recovery?.pending;
      if (recovery && !recovery.complete()) return false;
      if (wasPending && !hlsOpening.current) setNativePositioning(owner => owner?.session === playback ? null : owner);
      return true;
    };
    const authChanged = () => {
      if (api.matchesSession(active.owner)) return;
      recovery?.dispose();
      ticketRefresher?.dispose();
      disposeSubtitles();
    };
    if (hasSessionBoundResources) window.addEventListener('goby:session', authChanged);
    const play = () => {
      if (!current() || hlsOpening.current || recovery?.pending || pauseIntent.current) return;
      void video.play().catch((failure: unknown) => {
        if (!current() || recovery?.pending && video.error || failure instanceof DOMException && failure.name === 'AbortError') return;
        setLoading(false); setPlaying(false); setVisible(true); setAutoplayBlocked(failure instanceof DOMException && failure.name === 'NotAllowedError');
      });
    };
    const settledNativeTarget = () => {
      const target = requestedPosition.current;
      return !video.seeking && Math.abs(video.currentTime - target) <= (target > 0 ? Math.min(0.1, target / 2) : 0.1);
    };
    let metadataSeen = false;
    const settleRecovery = () => {
      if (!recovery?.pending || !metadataSeen || !current() || video.currentSrc !== playback.url || video.error || hlsOpening.current ||
          video.readyState < HTMLMediaElement.HAVE_CURRENT_DATA || !settledNativeTarget()) return;
      if (!finishRecovery()) return;
      if (pauseIntent.current) {
        if (!video.paused) video.pause();
        markReadyPaused(active, video);
      } else {
        play();
      }
    };
    const metadata = () => {
      if (!current() || recovery && (video.currentSrc !== playback.url || video.error || video.readyState < HTMLMediaElement.HAVE_METADATA)) return;
      if (recovery) {
        metadataSeen = true;
        video.removeEventListener('loadedmetadata', metadata);
        // If a parallel initial request succeeds, keep it rather than
        // reselecting a resource which is already opening.
        if ((recovery.claiming || !recovery.pending) && !finishRecovery()) return;
      }
      if ((!isHls || !playback.source.RunTimeTicks) && Number.isFinite(video.duration) && video.duration > 0) setDuration(video.duration);
      if (hls || hlsOpening.current) return;
      const target = requestedPosition.current;
      if (recovery?.pending) {
        if (!video.seeking && !settledNativeTarget()) video.currentTime = target;
        settleRecovery();
      } else {
        if (Math.abs(video.currentTime - target) > 0.5) video.currentTime = target;
        play();
      }
    };
    video.addEventListener('loadedmetadata', metadata, { once: !recovery });
    if (recovery) {
      video.addEventListener('loadeddata', settleRecovery);
      video.addEventListener('canplay', settleRecovery);
      video.addEventListener('seeked', settleRecovery);
    }
    if (useMSE) {
      const client = new Hls({ autoStartLoad: false, backBufferLength: 45, renderTextTracksNatively: true,
        ...(rewriteTicketUrl ? {
          xhrSetup: (xhr: XMLHttpRequest, url: string) => {
            const rewritten = rewriteTicketUrl(url);
            if (rewritten !== url) {
              xhr.open('GET', rewritten, true);
            }
          },
        } : {}),
        // No HLS text controller may fetch renditions or claim the independent track.
        ...(externalTracks ? { subtitleTrackController: undefined, subtitleStreamController: undefined, timelineController: undefined }
          : { fLoader: subtitleFragmentLoader(disposeSubtitles, rewriteTicketUrl) }),
      });
      hls = client;
      hlsRef.current = client;
      const readyAtRequestedPosition = () => {
        if (!current() || !hlsOpening.current || video.seeking || video.readyState === 0) return;
        const target = requestedPosition.current;
        if (Math.abs(video.currentTime - target) > 0.05) {
          if (canSeekTo(video.buffered, target)) { video.currentTime = target; return; }
          if (target > 0) return;
        }
        if (video.readyState < 2) return;
        hlsOpening.current = null;
        refreshExternalText?.();
        if (pauseIntent.current) markReadyPaused(active, video);
        else play();
      };
      const openAtRequestedPosition = () => {
        if (!current()) return;
        const details = client.latestLevelDetails;
        const target = requestedPosition.current;
        // An EVENT playlist may initially expose only the first fragment.
        // Keep polling it without starting at the end of that prefix.
        if (details?.live && details.type === 'EVENT' && target >= details.fragmentEnd) {
          client.pauseBuffering();
          return;
        }
        if (!details) { client.pauseBuffering(); return; }
        // A completed or sliding playlist is bounded on both sides. Only a
        // growing EVENT playlist can reveal a later missing position.
        requestedPosition.current = target < details.fragmentEnd ? Math.max(target, details.fragmentStart)
          : Math.max(details.fragmentStart, details.fragmentEnd - 0.05);
        if (client.startPosition === requestedPosition.current) client.resumeBuffering();
        else client.startLoad(requestedPosition.current);
        readyAtRequestedPosition();
      };
      hlsOpening.current = openAtRequestedPosition;
      let initialAudioSynced = false;
      const syncInitialAudioTrack = () => {
        if (initialAudioSynced || !current() || client.audioTracks.length < 2) return;
        const selectedIndex = active.selection.audioStreamIndex;
        if (selectedIndex === undefined) {
          initialAudioSynced = true;
          return;
        }
        const sourceAudioStreams = active.session.source.MediaStreams?.filter(stream => stream.Type === 'Audio') ?? [];
        const targetStream = sourceAudioStreams.find(stream => stream.Index === selectedIndex);
        if (!targetStream) {
          initialAudioSynced = true;
          return;
        }
        const trackIndex = canSwitchAudioInPlace(client.audioTracks, targetStream, sourceAudioStreams);
        initialAudioSynced = true;
        if (trackIndex >= 0 && client.audioTrack !== trackIndex) {
          client.audioTrack = trackIndex;
        }
      };
      client.on(Hls.Events.AUDIO_TRACKS_UPDATED, syncInitialAudioTrack);
      client.on(Hls.Events.MANIFEST_PARSED, () => {
        syncInitialAudioTrack();
        client.startLoad(requestedPosition.current);
        if (hlsOpening.current) openAtRequestedPosition();
      });
      client.on(Hls.Events.LEVEL_UPDATED, () => { if (current()) hlsOpening.current?.(); });
      client.on(Hls.Events.FRAG_BUFFERED, readyAtRequestedPosition);
      video.addEventListener('loadeddata', readyAtRequestedPosition);
      video.addEventListener('seeked', readyAtRequestedPosition);
      detachStartEvents = () => {
        video.removeEventListener('loadeddata', readyAtRequestedPosition);
        video.removeEventListener('seeked', readyAtRequestedPosition);
      };
      client.subtitleDisplay = false;
      client.on(Hls.Events.SUBTITLE_TRACKS_UPDATED, () => {
        const selectedIndex = active.selection.subtitleStreamIndex ?? -1;
        const resolvedMode = selectedIndex >= 0 ? subtitleController.resolve(selectedIndex).mode : 'none';
        if (externalTracks || subtitles.signal.aborted || selectedIndex < 0 || resolvedMode === 'pgs' || resolvedMode === 'ass') {
          client.subtitleTrack = -1;
          return;
        }
        const selected = active.session.source.MediaStreams?.find((stream) => stream.Type === 'Subtitle' && stream.Index === selectedIndex);
        const preferred = client.subtitleTracks.findIndex((track) => track.default);
        const matching = client.subtitleTracks.findIndex((track) => track.lang === selected?.Language || track.name === selected?.DisplayTitle);
        client.subtitleTrack = preferred >= 0 ? preferred : matching >= 0 ? matching : 0;
        client.subtitleDisplay = false;
      });
      client.on(Hls.Events.ERROR, (_event, data) => {
        if (!data.fatal || disposed || activeRef.current !== active) return;
        if (data.type === Hls.ErrorTypes.MEDIA_ERROR && mediaRecovery < 1) {
          mediaRecovery += 1;
          client.recoverMediaError();
        } else {
          hlsOpening.current = null;
          if (hasSessionBoundSubtitles) disposeSubtitles();
          client.stopLoad();
          video.pause();
          setError(data.type === Hls.ErrorTypes.NETWORK_ERROR ? '播放连接已中断，请重试。' : '当前影片无法解码，请尝试其他画质。');
          setLoading(false);
          setPlaying(false);
          setVisible(true);
        }
      });
      client.attachMedia(video);
      client.loadSource(playback.url);
    } else if (!isHls || useNativeHLS) {
      if (useNativeHLS) {
        if (active.nativeFiniteHLS && requestedPosition.current > 0) {
          // EXT-X-START is only a hint. A growing playlist can initially expose
          // the opening seconds while the requested source time is still missing.
          const deadline = performance.now() + NATIVE_HLS_OPEN_TIMEOUT_MS;
          const events = ['loadedmetadata', 'durationchange', 'progress', 'loadeddata', 'canplay'] as const;
          let attempt: { target: number; retryAt: number; settled: boolean; initialNativeSeek: boolean } | undefined;
          const seeked = () => {
            // Do not complete here: this same event must not report Progress
            // after marking a paused session Started.
            if (attempt && !video.seeking && video.currentSrc === playback.url) attempt.settled = true;
          };
          const check = () => {
            if (!current() || hlsOpening.current !== check) return;
            const now = performance.now();
            if (now >= deadline) {
              failNativeStartup('暂时无法跳转到所选播放位置。请重试。');
              return;
            }
            if (recovery?.claiming || video.currentSrc !== playback.url || video.readyState < HTMLMediaElement.HAVE_METADATA || video.seeking || video.error) return;
            const target = requestedPosition.current;
            const targetSeekable = canSeekTo(video.seekable, target);
            if (settledNativeTarget()) {
              // WebKit can clear or shorten seekable even after the
              // reselected stream has decoded and buffered the target.
              // Buffer coverage proves readiness only at the settled clock;
              // it does not authorize another seek outside seekable.
              const bufferedResume = !targetSeekable && recovery?.pending && canSeekTo(video.buffered, target);
              if (!targetSeekable && !bufferedResume) return;
              // currentTime can echo a write before the seek has actually landed.
              // An initial seek issued during WebKit's native start hint can
              // reach loadeddata without seeked on the replacement resource.
              if (video.readyState < HTMLMediaElement.HAVE_CURRENT_DATA || attempt && !attempt.settled && !attempt.initialNativeSeek) return;
              disposeOpening();
              if (!finishRecovery()) return;
              if (pauseIntent.current) markReadyPaused(active, video);
              else play();
            } else if (targetSeekable && (attempt?.target !== target || now >= attempt.retryAt)) {
              attempt = { target, retryAt: now + NATIVE_HLS_SEEK_RETRY_MS, settled: false,
                initialNativeSeek: recovery?.pending === true && video.readyState === HTMLMediaElement.HAVE_METADATA };
              video.currentTime = target;
            }
          };
          const poll = setInterval(check, NATIVE_HLS_POSITION_POLL_MS);
          const disposeOpening = () => {
            clearInterval(poll);
            for (const event of events) video.removeEventListener(event, check);
            video.removeEventListener('seeked', seeked);
            if (hlsOpening.current === check) hlsOpening.current = null;
            active.disposeOpening = undefined;
            setNativePositioning(owner => owner?.session === playback ? null : owner);
          };
          active.disposeOpening = disposeOpening;
          hlsOpening.current = check;
          setNativePositioning({ session: playback, paused: pauseIntent.current });
          for (const event of events) video.addEventListener(event, check);
          video.addEventListener('seeked', seeked);
        }
        if (!externalTracks) {
          disposeNativeSubtitles = bindNativeHLSSubtitles(video, active.selection.subtitleStreamIndex ?? -1, values => {
            if (activeRef.current === active) setCues(values);
          });
        }
      }
      video.src = playback.url;
      video.load();
    } else {
      setError('当前浏览器不支持此播放格式，请更换浏览器或使用外部播放器。');
      setLoading(false);
    }
    if (!subtitles.signal.aborted) {
      const attachSubtitleTrack = (index: number) => {
        clearClientTextSubtitles();
        const resolved = subtitleController.resolve(index);
        if (activeRef.current === active) {
          if (resolved.mode !== 'ass') setAssTrack(null);
          if (resolved.mode !== 'pgs') setPgsTrack(null);
        }
        if (resolved.mode === 'none' || resolved.mode === 'burn') return;
        if (resolved.mode === 'ass' && resolved.url) {
          if (activeRef.current === active) {
            setAssTrack({
              session: playback,
              streamIndex: index,
              url: rewriteTicketUrl ? rewriteTicketUrl(resolved.url) : resolved.url,
              generation: ++assGenerationRef.current,
            });
          }
          return;
        }
        if (resolved.mode === 'pgs' && resolved.url) {
          if (activeRef.current === active) {
            setPgsTrack({
              session: playback,
              streamIndex: index,
              url: rewriteTicketUrl ? rewriteTicketUrl(resolved.url) : resolved.url,
              generation: ++pgsGenerationRef.current,
            });
          }
          return;
        }
        if (resolved.mode === 'vtt') {
          if (externalTracks) {
            const url = externalTracks.get(index);
            if (!url) {
              if (activeRef.current === active) setExternalTextStatus('unavailable');
              return;
            }
            const controller = new AbortController();
            externalText = controller;
            const ownsText = () => current() && externalText === controller && !controller.signal.aborted;
            if (activeRef.current === active) setExternalTextStatus('preparing');
            refreshExternalText = loadHLSExternalText(video, url, controller.signal, values => {
              if (ownsText()) setCues(values);
            }, state => { if (ownsText()) setExternalTextStatus(state === 'ready' ? null : state); },
            useMSE ? () => hlsOpening.current !== null : undefined);
            return;
          }
          if (!isHls && resolved.url) {
            const controller = new AbortController();
            directText = controller;
            loadDirectSubtitleTrack(video, rewriteTicketUrl ? rewriteTicketUrl(resolved.url) : resolved.url, controller.signal);
          }
        }
      };
      active.setSubtitleTrack = index => {
        if (!current() || subtitles.signal.aborted) return false;
        const decision = subtitleController.planSwitch(active.selection.subtitleStreamIndex ?? -1, index);
        if (!decision.canSwitchInPlace) return false;
        if (decision.reason === 'same-track') return true;
        attachSubtitleTrack(index);
        return true;
      };
      attachSubtitleTrack(active.selection.subtitleStreamIndex ?? -1);
    }
    return () => {
      disposed = true;
      recovery?.dispose();
      if (active.startupRecovery === recovery) active.startupRecovery = undefined;
      ticketRefresher?.dispose();
      if (active.ticketRefresher === ticketRefresher) active.ticketRefresher = undefined;
      active.disposeOpening?.();
      disposeSubtitles();
      if (active.disposeSubtitles === disposeSubtitles) active.disposeSubtitles = undefined;
      video.removeEventListener('loadedmetadata', metadata);
      if (recovery) {
        video.removeEventListener('loadeddata', settleRecovery);
        video.removeEventListener('canplay', settleRecovery);
        video.removeEventListener('seeked', settleRecovery);
      }
      if (hasSessionBoundResources) window.removeEventListener('goby:session', authChanged);
      detachStartEvents?.();
      if (hlsRef.current === hls) {
        hlsOpening.current = null;
        hlsRef.current = null;
      }
      hls?.destroy();
      video.pause();
      video.removeAttribute('src');
      video.load();
    };
  }, [playback, markReadyPaused, stop]);

  useEffect(() => {
    const destroyAssAdapter = () => {
      const currentAdapter = assAdapterRef.current;
      if (!currentAdapter) return;
      assAdapterRef.current = null;
      currentAdapter.fontAbort.abort();
      currentAdapter.adapter.destroy();
    };

    if (!assTrack) {
      destroyAssAdapter();
      return;
    }
    const video = videoRef.current;
    const container = assHostRef.current;
    const active = activeRef.current;
    if (!video || !container || !active || active.session !== assTrack.session || active.reporter.isStopped) {
      destroyAssAdapter();
      return;
    }

    const existing = assAdapterRef.current;
    if (existing && existing.session === assTrack.session && existing.adapter.available && existing.adapter.status !== 'error' && existing.adapter.status !== 'disposed') {
      void existing.adapter.setTrackUrl(assTrack.url);
      return;
    }

    destroyAssAdapter();
    const adapter = createAssRendererAdapter();
    if (!adapter.available) {
      active.subtitleController?.tripAssCircuitBreaker(() => {
        setAssTrack(null);
        setExternalTextStatus(null);
        const preserve = active.nativeFiniteHLS;
        const at = active.reporter.isStarted && (!preserve || !video.seeking) ? active.reporter.position : requestedPosition.current;
        void begin(active.item, at, active.selection, Boolean(preserve) && pauseIntent.current);
      });
      return;
    }

    const fontAbort = new AbortController();
    const entry = { session: assTrack.session, adapter, fontAbort };
    assAdapterRef.current = entry;

    void adapter.mount({
      video,
      container,
      subtitleUrl: assTrack.url,
      onStatus: status => {
        if (assAdapterRef.current !== entry || activeRef.current !== active || active.reporter.isStopped) return;
        if (status === 'loading') setExternalTextStatus('preparing');
        else if (status === 'ready') setExternalTextStatus(null);
      },
      onError: () => {
        if (assAdapterRef.current !== entry || activeRef.current !== active || active.reporter.isStopped) return;
        destroyAssAdapter();
        active.subtitleController?.tripAssCircuitBreaker(() => {
          setAssTrack(null);
          setExternalTextStatus(null);
          const preserve = active.nativeFiniteHLS;
          const at = active.reporter.isStarted && (!preserve || !video.seeking) ? active.reporter.position : requestedPosition.current;
          void begin(active.item, at, active.selection, Boolean(preserve) && pauseIntent.current);
        });
      },
    });

    const attachments = assTrack.session.fontAttachments;
    if (attachments && attachments.length > 0) {
      const refresher = active.ticketRefresher;
      const scopedAttachments = refresher
        ? attachments.map(attachment => ({ ...attachment, url: refresher.rewriteUrl(attachment.url) }))
        : attachments;
      void loadAssFonts(assTrack.session.source.Id, scopedAttachments, {
        signal: fontAbort.signal,
        onFont: (bytes, attachment) => {
          if (assAdapterRef.current !== entry || fontAbort.signal.aborted) return;
          void adapter.addFont(bytes, attachment);
        },
      });
    }
  }, [assTrack, begin]);

  useEffect(() => () => {
    const currentAdapter = assAdapterRef.current;
    if (!currentAdapter) return;
    assAdapterRef.current = null;
    currentAdapter.fontAbort.abort();
    currentAdapter.adapter.destroy();
  }, []);

  useEffect(() => {
    if (!pgsTrack) return;
    const video = videoRef.current;
    const canvas = subtitleCanvasRef.current;
    const active = activeRef.current;
    if (!video || !canvas || !active || active.session !== pgsTrack.session || active.reporter.isStopped) return;
    let effectDisposed = false;
    const renderer = new PgsCanvasRenderer(video, canvas, pgsTrack.url, {
      onStatus: status => {
        if (effectDisposed || activeRef.current !== active || active.reporter.isStopped) return;
        if (status === 'preparing') setExternalTextStatus('preparing');
        else if (status === 'ready') setExternalTextStatus(null);
      },
      onError: () => {
        if (effectDisposed || activeRef.current !== active || active.reporter.isStopped) return;
        active.subtitleController?.tripPgsCircuitBreaker(() => {
          setPgsTrack(null);
          setExternalTextStatus(null);
          const preserve = active.nativeFiniteHLS;
          const at = active.reporter.isStarted && (!preserve || !video.seeking) ? active.reporter.position : requestedPosition.current;
          void begin(active.item, at, active.selection, Boolean(preserve) && pauseIntent.current);
        });
      },
    });
    return () => {
      effectDisposed = true;
      renderer.destroy();
    };
  }, [pgsTrack, begin]);

  useEffect(() => {
    const video = videoRef.current;
    const active = activeRef.current;
    if (!video || !playback || active?.session !== playback || active.reporter.isStopped) return;
    // Native and independently loaded HLS text already have an owner above.
    if (isHLSPlayback(playback) && (!hlsRef.current || active.ownsExternalText)) return;
    const bindings = new Set<TextTrack>();
    const update = () => {
      if (activeRef.current === active) setCues(active.reporter.isStopped ? [] : subtitleCueText(bindings));
    };
    const bind = () => {
      if (activeRef.current !== active) return;
      const tracks = Array.from(video.textTracks).filter(track => track.kind === 'subtitles' || track.kind === 'captions');
      for (const track of bindings) {
        if (tracks.includes(track)) continue;
        track.removeEventListener('cuechange', update);
        bindings.delete(track);
      }
      for (const track of tracks) {
        if (!hlsRef.current) track.mode = !active.reporter.isStopped && (active.selection.subtitleStreamIndex ?? -1) >= 0 ? 'hidden' : 'disabled';
        if (!bindings.has(track)) { track.addEventListener('cuechange', update); bindings.add(track); }
      }
      update();
    };
    video.textTracks.addEventListener('addtrack', bind);
    video.textTracks.addEventListener('removetrack', bind);
    video.textTracks.addEventListener('change', update);
    video.addEventListener('loadeddata', bind);
    bind();
    return () => {
      video.textTracks.removeEventListener('addtrack', bind);
      video.textTracks.removeEventListener('removetrack', bind);
      video.textTracks.removeEventListener('change', update);
      video.removeEventListener('loadeddata', bind);
      for (const track of bindings) track.removeEventListener('cuechange', update);
    };
  }, [playback]);

  useEffect(() => {
    const pageHide = () => {
      negotiationRef.current?.abort();
      void stop(activeRef.current, true);
    };
    const visibility = () => {
      if (document.visibilityState === 'hidden') {
        void activeRef.current?.reporter.reportProgress(undefined, { immediate: true });
      }
    };
    const fullChange = () => setFull(Boolean(document.fullscreenElement));
    window.addEventListener('pagehide', pageHide);
    document.addEventListener('visibilitychange', visibility);
    document.addEventListener('fullscreenchange', fullChange);
    return () => {
      window.removeEventListener('pagehide', pageHide);
      document.removeEventListener('visibilitychange', visibility);
      document.removeEventListener('fullscreenchange', fullChange);
    };
  }, [stop]);

  useEffect(() => {
    if (resumeAt == null) return;
    const timer = setTimeout(() => setResumeAt(null), 8000);
    return () => clearTimeout(timer);
  }, [resumeAt]);

  const exit = useCallback(() => {
    negotiationRef.current?.abort();
    activeRef.current?.startupRecovery?.dispose();
    activeRef.current?.ticketRefresher?.dispose();
    if (document.fullscreenElement) void document.exitFullscreen().catch(() => undefined);
    appRef.current.changed();
    appRef.current.navigate({ page: 'detail', id: item?.SeriesId || item?.Id || id });
  }, [id, item]);

  const toggle = useCallback(() => {
    const video = videoRef.current;
    const active = activeRef.current;
    if (!video || !active || error) return;
    if (active.reporter.isStopped) { void begin(active.item, 0, active.selection); return; }
    if (active.startupRecovery?.pending || active.disposeOpening) setOpeningIntent(!pauseIntent.current);
    else if (hlsOpening.current) setOpeningIntent(false);
    else if (video.paused) {
      pauseIntent.current = false;
      void video.play().catch(() => {
        if (activeRef.current !== active || active.reporter.isStopped || active.startupRecovery?.pending || !api.matchesSession(active.owner)) return;
        setVisible(true); appRef.current.notify('浏览器未能开始播放，请重试。');
      });
    }
    else { pauseIntent.current = true; video.pause(); }
    reveal();
  }, [begin, reveal, error, setOpeningIntent]);

  const seek = useCallback((requested: number) => {
    const video = videoRef.current;
    const active = activeRef.current;
    if (!video || !active || !duration || active.reporter.isStopped) return;
    const target = clamp(requested, 0, Math.max(0, duration - 0.05));
    if (active.startupRecovery?.pending) {
      setResumeAt(null);
      void begin(active.item, target, active.selection, pauseIntent.current);
      return;
    }
    requestedPosition.current = target;
    // An unready native element can still seek on its current opening, but
    // its original receipt no longer describes the user's requested start.
    if (Math.round(target * TICKS_PER_SECOND) !== active.session.startTimeTicks) active.startupRecovery?.dispose();
    setPosition(target);
    setEnded(false);
    setResumeAt(null);
    setIntroCredits(introCreditsRef.current.onSeek(target, position));
    const hls = hlsRef.current;
    const details = hls?.latestLevelDetails;
    if (hlsOpening.current) {
      hlsOpening.current();
    } else if (details?.live && details.type === 'EVENT' && target >= details.fragmentEnd) {
      // Asking the media element to seek beyond a growing playlist silently
      // lands at its current end. Renegotiate with the intended source time and
      // wait for that time rather than reporting the clamped position.
      void begin(active.item, target, active.selection, video.paused);
    } else if (video.readyState === 0) {
      if (hls) hls.startLoad(target);
      // For native media, loadedmetadata applies the latest intent.
    } else if (active.session.method === 'DirectPlay' || hls || canSeekTo(video.seekable, target)) {
      video.currentTime = target;
    } else {
      void begin(active.item, target, active.selection, video.paused);
    }
    reveal();
  }, [begin, duration, position, reveal]);

  const remotePlayback = useCallback(async (command: RemotePlaybackCommand) => {
    const video = videoRef.current;
    const active = activeRef.current;
    if (!video || !active || active.reporter.isStopped || error) return;
    const current = () => api.matchesSession(active.owner) && activeRef.current === active;
    if (!current()) return;
    if (command.command === 'Stop') {
      pauseIntent.current = true;
      video.pause();
      if (active.reporter.isStarted && !hlsOpening.current && Number.isFinite(video.currentTime)) active.reporter.updatePosition(Math.max(0, video.currentTime));
      setPlaying(false); setLoading(false); setVisible(true);
      await stop(active);
      if (current()) { appRef.current.notify('管理员已停止此设备的播放。'); exit(); }
      return;
    }
    if (command.command === 'Seek') {
      try { if (command.positionTicks !== undefined) seek(command.positionTicks / TICKS_PER_SECOND); }
      catch { if (current()) appRef.current.notify('当前影片暂时无法跳转，请稍后重试。'); }
      return;
    }
    const opening = hlsOpening.current || active.startupRecovery?.pending;
    const pause = command.command === 'Pause' || command.command === 'PlayPause' && (opening ? !pauseIntent.current : !video.paused);
    if (opening) { setOpeningIntent(pause); reveal(); return; }
    pauseIntent.current = pause;
    if (pause) {
      const alreadyPaused = video.paused;
      video.pause();
      setPlaying(false); setVisible(true);
      if (alreadyPaused && active.reporter.isStarted) { await active.reporter.reportProgress('Pause', { positionSec: Math.max(0, video.currentTime) }); }
    } else {
      setAutoplayBlocked(false);
      const alreadyPlaying = !video.paused;
      // Do not block a following Stop while the browser waits for media or a
      // user gesture. Native playing/pause events report the observed result.
      void video.play().then(() => {
        if (current() && !active.reporter.isStopped && alreadyPlaying && active.reporter.isStarted) { void active.reporter.reportProgress('Unpause', { positionSec: Math.max(0, video.currentTime) }); }
      }).catch(() => {
        if (current() && !active.reporter.isStopped) { setLoading(false); setPlaying(false); setVisible(true); setAutoplayBlocked(true); appRef.current.notify('浏览器已阻止远程开始播放，请在此设备点按播放。'); }
      });
    }
    reveal();
  }, [error, exit, reveal, seek, setOpeningIntent, stop]);
  useRemotePlayback(remotePlayback, Boolean(playback) && !error, remoteRequestId);

  const jump = useCallback((delta: number) => {
    seek((hlsOpening.current || activeRef.current?.startupRecovery?.pending ? requestedPosition.current : activeRef.current?.reporter.position ?? position) + delta);
    setFlash(delta > 0 ? 'forward' : 'rewind');
    clearTimeout(flashTimer.current);
    flashTimer.current = setTimeout(() => setFlash(null), 650);
  }, [position, seek]);

  const setPlayerVolume = useCallback((value: number) => {
    const next = clamp(value, 0, 1);
    const video = videoRef.current;
    if (video) { video.volume = next; video.muted = next === 0; }
    setVolume(next);
    setMuted(next === 0);
    reveal();
  }, [reveal]);

  const toggleMute = useCallback(() => {
    const video = videoRef.current;
    if (!video) return;
    if (video.muted && video.volume === 0) { video.volume = 0.6; setVolume(0.6); }
    video.muted = !video.muted;
    setMuted(video.muted);
    reveal();
  }, [reveal]);

  const toggleFull = useCallback(() => {
    if (document.fullscreenElement) void document.exitFullscreen().catch(() => appRef.current.notify('无法退出全屏，请使用浏览器控制。'));
    else if (rootRef.current?.requestFullscreen) void rootRef.current.requestFullscreen().catch(() => appRef.current.notify('当前浏览器未允许全屏。'));
    else appRef.current.notify('当前浏览器不支持全屏。');
    reveal();
  }, [reveal]);

  const openPanel = useCallback((value: Panel) => {
    panelTriggerRef.current = document.activeElement instanceof HTMLElement ? document.activeElement : null;
    setPanel((current) => current === value ? null : value);
    reveal();
  }, [reveal]);

  const closePanel = useCallback(() => {
    setPanel(null);
    panelTriggerRef.current?.focus();
    reveal();
  }, [reveal]);

  useEffect(() => {
    if (!panel) return;
    const target = panelRef.current?.querySelector<HTMLElement>('[aria-selected="true"], [aria-pressed="true"]') ?? panelRef.current?.querySelector<HTMLElement>('button:not([disabled]):not([tabindex="-1"]), input:not([disabled])');
    target?.focus();
  }, [panel, episodesLoading]);

  const hasSubtitles = (playback?.source.MediaStreams ?? item?.MediaStreams ?? item?.MediaSources?.[0]?.MediaStreams ?? []).some(isPlayableSubtitle);
  const hasSubtitlesRef = useRef(hasSubtitles);
  hasSubtitlesRef.current = hasSubtitles;

  useEffect(() => {
    const onKey = (event: KeyboardEvent) => {
      if (document.querySelector('dialog[open]')) return;
      const target = event.target as HTMLElement;
      if (!panel && event.key === 'Tab' && !visible) {
        event.preventDefault();
        reveal();
        requestAnimationFrame(() => {
          const controls = Array.from(rootRef.current?.querySelectorAll<HTMLElement>('.player-interface button, .player-interface [tabindex="0"]') ?? []).filter(control => control.getBoundingClientRect().width > 0);
          (event.shiftKey ? controls.at(-1) : controls[0])?.focus();
        });
        return;
      }
      if (panel && event.key === 'Tab') {
        const controls = Array.from(panelRef.current?.querySelectorAll<HTMLElement>('button:not([disabled]):not([tabindex="-1"]), input:not([disabled])') ?? []).filter(control => control.getBoundingClientRect().width > 0 && getComputedStyle(control).visibility !== 'hidden');
        const first = controls[0];
        const last = controls.at(-1);
        if (!controls.includes(document.activeElement as HTMLElement)) { event.preventDefault(); (event.shiftKey ? last : first)?.focus(); }
        else if (event.shiftKey && document.activeElement === first) { event.preventDefault(); last?.focus(); }
        else if (!event.shiftKey && document.activeElement === last) { event.preventDefault(); first?.focus(); }
        return;
      }
      if (event.key === 'Escape') {
        event.preventDefault();
        if (panel) closePanel();
        else if (!document.fullscreenElement) exit();
        return;
      }
      if (target.matches('input, textarea, select') || target.isContentEditable) return;
      if (panel) return;
      const key = event.key.toLowerCase();
      if ((key === ' ' || key === 'k') && !target.closest('button')) { event.preventDefault(); toggle(); }
      else if (key === 'arrowleft') { event.preventDefault(); jump(-10); }
      else if (key === 'arrowright') { event.preventDefault(); jump(10); }
      else if (key === 'arrowup') { event.preventDefault(); setPlayerVolume((videoRef.current?.volume ?? volume) + 0.05); }
      else if (key === 'arrowdown') { event.preventDefault(); setPlayerVolume((videoRef.current?.volume ?? volume) - 0.05); }
      else if (key === 'm') { event.preventDefault(); toggleMute(); }
      else if (key === 'f') { event.preventDefault(); toggleFull(); }
      else if (key === 'c') { event.preventDefault(); if (hasSubtitlesRef.current) openPanel('subtitles'); }
    };
    window.addEventListener('keydown', onKey);
    return () => window.removeEventListener('keydown', onKey);
  }, [closePanel, exit, jump, openPanel, panel, reveal, setPlayerVolume, toggle, toggleFull, toggleMute, visible, volume]);

  const changeSelection = (patch: PlaybackOptions) => {
    const active = activeRef.current;
    const target = active?.item ?? item;
    if (!target) return;
    const next = { ...(active?.selection ?? selection), ...patch };
    setSelection(next);
    closePanel();
    void setItemPreferences(target.SeriesId || target.Id, { quality: next.quality, audioStreamIndex: next.audioStreamIndex, subtitleStreamIndex: next.subtitleStreamIndex }).catch(() => appRef.current.notify('播放偏好已保存在本机，服务器同步失败。'));
    if (!error && active && !active.reporter.isStopped && patch.subtitleStreamIndex !== undefined && Object.keys(patch).length === 1
      && active.setSubtitleTrack?.(patch.subtitleStreamIndex)) {
      active.selection = next;
      active.reporter.updateSelection(next);
      const video = videoRef.current;
      if (active.reporter.isStarted && !hlsOpening.current && !active.startupRecovery?.pending && video && !video.seeking && Number.isFinite(video.currentTime)) {
        const pos = clamp(video.currentTime, 0, duration || Number.MAX_SAFE_INTEGER);
        void active.reporter.reportProgress('SubtitleTrackChange', { positionSec: pos });
      }
      return;
    }
    if (!error && active && !active.reporter.isStopped && patch.audioStreamIndex !== undefined && Object.keys(patch).length === 1) {
      const sourceAudioStreams = active.session.source.MediaStreams?.filter((stream) => stream.Type === 'Audio') ?? [];
      const targetAudioStream = sourceAudioStreams.find((stream) => stream.Index === patch.audioStreamIndex);
      if (targetAudioStream) {
        const hls = hlsRef.current;
        const video = videoRef.current;
        const nativeAudioTracks = (video as (HTMLVideoElement & { audioTracks?: NativeAudioTrackListLike }) | null)?.audioTracks;
        const switchedResult = hls
          ? (() => {
            const trackIndex = canSwitchAudioInPlace(hls.audioTracks, targetAudioStream, sourceAudioStreams);
            return trackIndex >= 0 ? switchAudioInPlace(hls, trackIndex, { stream: targetAudioStream }) : null;
          })()
          : isHLSPlayback(active.session) && nativeAudioTracks
            ? (() => {
              const trackIndex = canSwitchAudioInPlace(normalizeNativeAudioTracks(nativeAudioTracks), targetAudioStream, sourceAudioStreams);
              return trackIndex >= 0 ? switchNativeAudioInPlace(nativeAudioTracks, trackIndex, { stream: targetAudioStream }) : null;
            })()
            : null;
        if (switchedResult?.switched) {
          active.selection = next;
          active.reporter.updateSelection(next);
          if (active.reporter.isStarted && !hlsOpening.current && !active.startupRecovery?.pending && video && !video.seeking && Number.isFinite(video.currentTime)) {
            const pos = clamp(video.currentTime, 0, duration || Number.MAX_SAFE_INTEGER);
            void active.reporter.reportProgress(switchedResult.metadata.eventName, { positionSec: pos });
          }
          return;
        }
      }
    }
    const preserve = active ? active.nativeFiniteHLS : preserveNativeSelection.current;
    const at = active?.reporter.isStarted && (!preserve || !videoRef.current?.seeking) ? active.reporter.position : requestedPosition.current;
    void begin(target, at, next, Boolean(preserve) && pauseIntent.current);
  };

  const switchEpisode = useCallback((episode: MediaItem, restart = false) => {
    const active = activeRef.current;
    const video = videoRef.current;
    if (active?.startupRecovery?.pending) {
      // App.play may wait for preferences or launch an external player without
      // navigating. The old resource must not become ready in that interval.
      void stop(active);
      video?.pause();
      video?.removeAttribute('src');
      video?.load();
      setNativePositioning(null);
      setLoading(false);
      setIntroCredits(introCreditsRef.current.cancelNext());
      setEnded(true);
    } else if (active?.reporter.isStarted && !active.reporter.isStopped && video && Number.isFinite(video.currentTime)) {
      active.reporter.updatePosition(Math.max(0, video.currentTime));
    }
    appRef.current.changed();
    void appRef.current.play(episode, restart);
  }, [stop]);

  const playNext = useCallback(() => {
    if (!nextEpisode || !introCreditsRef.current.markNextTriggered()) return;
    setIntroCredits(introCreditsRef.current.getState());
    switchEpisode(nextEpisode, true);
  }, [nextEpisode, switchEpisode]);

  const skipIntro = useCallback(() => {
    const target = introCreditsRef.current.skipIntro();
    if (target === null) return;
    setIntroCredits(introCreditsRef.current.getState());
    seek(target);
  }, [seek]);

  const cancelNext = useCallback(() => {
    setIntroCredits(introCreditsRef.current.cancelNext());
  }, []);

  const credits = useMemo(() => resolveCreditsIntervals(playback?.source, item, duration), [playback, item, duration]);
  const intro = useMemo(() => introInterval(playback?.source.Chapters ?? item?.Chapters, duration), [playback, item, duration]);

  useEffect(() => {
    const state = introCreditsRef.current.updateConfig({
      itemId: id,
      sourceId: playback?.source.Id ?? '',
      duration,
      intro,
      credits,
      hasNextEpisode: Boolean(nextEpisode),
      autoSkip: app.prefs.autoSkip,
      autoNext: app.prefs.autoNext,
      countdownSeconds: CREDITS_COUNTDOWN_SECONDS,
    });
    setIntroCredits(state);
  }, [id, playback?.source.Id, duration, intro, credits, nextEpisode, app.prefs.autoSkip, app.prefs.autoNext]);

  useEffect(() => {
    const video = videoRef.current;
    const result = introCreditsRef.current.update({
      position,
      playing,
      paused: video ? video.paused : !playing,
      seeking: video ? video.seeking : false,
      buffering: loading || (video ? video.readyState < 2 : false),
      error: Boolean(error),
      ended,
      playbackRate: rate,
    }, 0);
    setIntroCredits(result.state);
    if (result.skipTo !== null) {
      seek(result.skipTo);
      appRef.current.notify('已自动跳过片头');
    }
    if (result.triggerAutoNext && nextEpisode) {
      switchEpisode(nextEpisode, true);
    }
  }, [id, playback?.source.Id, duration, intro, credits, nextEpisode, app.prefs.autoSkip, app.prefs.autoNext, position, playing, loading, error, ended, rate, seek, switchEpisode]);

  useEffect(() => {
    if (!introCredits.creditsIntervalKey || !nextEpisode || introCredits.nextCancelled || !app.prefs.autoNext || !playing || loading || error || ended) return;
    const activeCredits = introCreditsRef.current.getState().activeCredits;
    if (!activeCredits) return;
    let previous = performance.now();
    const timer = setInterval(() => {
      const now = performance.now();
      const elapsed = (now - previous) / 1000;
      previous = now;
      const video = videoRef.current;
      // Count only time spent playing the current source, never paused or seeking time.
      if (!video || video.paused || video.seeking || video.readyState < 3) return;
      const currentTime = video.currentTime;
      const result = introCreditsRef.current.update({
        position: currentTime,
        playing: true,
        paused: false,
        seeking: false,
        buffering: false,
        error: false,
        ended: false,
        playbackRate: video.playbackRate || rate,
      }, elapsed);
      setIntroCredits(result.state);
      // Native time can cross a credits boundary before the next timeupdate event.
      if (currentTime < activeCredits.from || currentTime >= activeCredits.to) {
        setPosition(currentTime);
        return;
      }
      if (result.triggerAutoNext && nextEpisode) {
        switchEpisode(nextEpisode, true);
      }
    }, 100);
    return () => clearInterval(timer);
  }, [introCredits.creditsIntervalKey, introCredits.nextCancelled, nextEpisode, app.prefs.autoNext, playing, loading, error, ended, rate, switchEpisode]);

  const updateTime = () => {
    const video = videoRef.current;
    const active = activeRef.current;
    if (!video || !active || active.session !== playback || active.reporter.isStopped || hlsOpening.current || active.startupRecovery?.pending) return;
    const pos = clamp(video.currentTime, 0, duration || Number.MAX_SAFE_INTEGER);
    active.reporter.updatePosition(pos);
    if (!dragRef.current) setPosition(pos);
  };

  const updateBuffer = () => {
    const video = videoRef.current;
    if (!video) return;
    const ranges = [];
    for (let index = 0; index < video.buffered.length; index += 1) ranges.push({ from: video.buffered.start(index), to: video.buffered.end(index) });
    setBuffered(ranges);
  };

  const onPlaying = () => {
    const active = activeRef.current;
    const video = videoRef.current;
    if (!active || active.session !== playback || active.reporter.isStopped || !video || video.paused || !api.matchesSession(active.owner)) return;
    if (hlsOpening.current || active.startupRecovery?.pending) {
      if (active.disposeOpening || active.startupRecovery?.pending) video.pause();
      return;
    }
    active.startupRecovery?.dispose();
    pauseIntent.current = false;
    setLoading(false);
    setPlaying(true);
    setAutoplayBlocked(false);
    updateTime();
    if (!active.reporter.isStarted) void active.reporter.reportStarted();
    else void active.reporter.reportProgress('Unpause');
    reveal();
  };

  const onPause = () => {
    setPlaying(false);
    setVisible(true);
    const active = activeRef.current;
    if (active?.reporter.isStarted && active.session === playback && !active.reporter.isStopped && !hlsOpening.current) {
      if (videoRef.current?.paused) pauseIntent.current = true;
      updateTime();
      void active.reporter.reportProgress('Pause');
    }
  };

  const onLoadedData = () => {
    const active = activeRef.current;
    const video = videoRef.current;
    if (active && active.session === playback && video && !hlsOpening.current && !active.startupRecovery?.pending && api.matchesSession(active.owner)) markReadyPaused(active, video);
  };

  const onSeeked = () => {
    const active = activeRef.current;
    if (!active || active.session !== playback || active.reporter.isStopped || hlsOpening.current || active.startupRecovery?.pending) return;
    updateTime();
    if (active.reporter.isStarted) void active.reporter.reportProgress('Seek');
  };

  const onEnded = () => {
    const active = activeRef.current;
    if (!active || active.session !== playback || active.reporter.isStopped || hlsOpening.current || active.startupRecovery?.pending) return;
    active.reporter.updatePosition(duration || videoRef.current?.currentTime || active.reporter.position);
    void stop(active);
    setPosition(duration);
    setCues([]);
    setPlaying(false);
    setLoading(false);
    setEnded(true);
    setVisible(true);
    appRef.current.changed();
  };

  const onMediaError = () => {
    const active = activeRef.current;
    if (!active || active.session !== playback || active.reporter.isStopped || hlsRef.current || !videoRef.current?.error || !api.matchesSession(active.owner)) return;
    if (!active.reporter.isStarted && active.startupRecovery?.handleError()) return;
    active.startupRecovery?.dispose();
    if (active.disposeOpening) void stop(active);
    else active.disposeSubtitles?.();
    setError(MEDIA_PLAYBACK_ERROR);
    setLoading(false); setPlaying(false); setVisible(true);
  };

  const hoverFraction = (event: ReactPointerEvent<HTMLElement>) => {
    const bounds = event.currentTarget.getBoundingClientRect();
    return clamp((event.clientX - bounds.left) / bounds.width, 0, 1);
  };

  const sourceStreams = playback?.source.MediaStreams ?? item?.MediaStreams ?? item?.MediaSources?.[0]?.MediaStreams ?? [];
  const audioStreams = sourceStreams.filter((stream) => stream.Type === 'Audio');
  const subtitleStreams = sourceStreams.filter(isPlayableSubtitle);
  const videoStream = sourceStreams.find((stream) => stream.Type === 'Video');
  const height = videoStream?.Height ?? 0;
  const resolution = videoResolution(videoStream);
  const qualities: { value: Quality; label: string; detail: string }[] = [
    { value: 'original', label: resolution ? `原画 · ${resolution}` : '原画', detail: '保留片源画质' },
    ...(height > 1080 || !height ? [{ value: '1080p' as const, label: '1080p · 20 Mbps', detail: '服务器转码' }] : []),
    ...(height > 720 || !height ? [{ value: '720p' as const, label: '720p · 8 Mbps', detail: '服务器转码' }] : []),
    ...(height > 480 || !height ? [{ value: '480p' as const, label: '480p · 3 Mbps', detail: '服务器转码' }] : []),
  ];
  const displayPosition = drag == null ? position : drag * duration;
  const percentage = duration > 0 ? clamp(displayPosition / duration, 0, 1) * 100 : 0;
  const showNext = Boolean(introCredits.showNext && nextEpisode);
  const title = item?.SeriesName || item?.Name || '正在载入';
  const subtitle = item?.Type === 'Episode' ? [episodeLabel(item), item.Name].filter(Boolean).join(' · ') : [item?.ProductionYear, item?.Genres?.join(' / ')].filter(Boolean).join(' · ');
  const panelTitle = { episodes: '选集', subtitles: '字幕', audio: '音轨', quality: '画质', rate: '播放速度', settings: '播放设置' };
  const activeSubtitle = subtitleStreams.find((stream) => stream.Index === selection.subtitleStreamIndex);
  const activeAudio = audioStreams.find((stream) => stream.Index === selection.audioStreamIndex);
  const trackDetails = (stream: (typeof sourceStreams)[number], tracks: typeof sourceStreams) => {
    const detail = stream.Type === 'Subtitle' && stream.IsTextSubtitleStream === false ? '图形字幕 · 样式跟随片源' : undefined;
    if (!tracks.some(other => other.Index !== stream.Index && streamLabel(other) === streamLabel(stream))) return detail;
    return [detail, stream.Codec?.toUpperCase(), stream.ChannelLayout || (stream.Channels ? `${stream.Channels} 声道` : ''), `#${stream.Index}`].filter(Boolean).join(' · ');
  };
  const subtitleName = (selection.subtitleStreamIndex ?? -1) < 0 ? '关闭' : activeSubtitle ? streamLabel(activeSubtitle).split(' · ')[0] : '字幕';
  const subtitleShort = ({ '关闭': '关', '简体中文': '简中', '繁体中文': '繁中', '繁體中文': '繁中', '英语': '英', '英文': '英', '中英双语': '双语' } as Record<string, string>)[subtitleName] ?? subtitleName;
  const audioShort = activeAudio ? streamLabel(activeAudio).split(' · ')[0] : '音轨';
  const previewFrame = previewIndex && previewIndex.playback === playback && hover !== null ? seekThumbnailAt(previewIndex.frames, hover * duration * TICKS_PER_SECOND) : undefined;
  const previewUrl = previewFrame && playback ? seekThumbnailUrl(id, playback.source.Id, previewFrame) : '';
  const showPreviewFrame = Boolean(previewUrl && previewUrl !== failedPreview);

  const panelOption = (label: string, selected: boolean, action: () => void, detail?: string, key: string | number = label) => <button key={key} className="player-option" role="option" aria-selected={selected} onClick={action}><span>{label}{detail && <small>{detail}</small>}</span>{selected && <Glyph name="check" size={18} />}</button>;
  const iconButton = (name: string, label: string, action: () => void, className = '') => <button type="button" className={`player-icon ${className}`} title={label} aria-label={label} onClick={action}><Glyph name={name} /></button>;
  const scrollEpisodes = (direction: number) => {
    const row = episodeRow.current;
    row?.scrollBy({ left: direction * row.clientWidth * 0.8, behavior: window.matchMedia('(prefers-reduced-motion: reduce)').matches ? 'auto' : 'smooth' });
  };

  const positioningNative = nativePositioning?.session === playback ? nativePositioning : null;
  const playControlActive = positioningNative ? !positioningNative.paused : playing;
  return <div ref={rootRef} className={`player-page ${visible || panel || error ? 'is-visible' : 'is-hidden'}${positioningNative ? ' is-positioning-native' : ''}`} onPointerMove={reveal} onFocusCapture={reveal} style={subtitleStyles(app.prefs)}>
    <video ref={videoRef} className="player-video" crossOrigin="anonymous" playsInline preload="auto" onClick={() => { if (panel) closePanel(); else if (window.matchMedia('(hover: hover)').matches) toggle(); else setVisible((value) => !value); }} onDoubleClick={toggleFull} onTimeUpdate={updateTime} onProgress={updateBuffer} onLoadedData={onLoadedData} onPlaying={onPlaying} onPause={onPause} onWaiting={() => { if (activeRef.current && !error) setLoading(true); }} onSeeked={onSeeked} onEnded={onEnded} onError={onMediaError} aria-label={item?.Name ?? '影片'} />
    <canvas key={pgsTrack ? `pgs-${pgsTrack.generation}` : 'pgs-idle'} ref={subtitleCanvasRef} className="player-subtitle-canvas" aria-hidden="true" />
    <div ref={assHostRef} className="player-ass-host" aria-hidden="true" />
    {!positioningNative && cues.length > 0 && <div className={`player-subtitles subtitle-${app.prefs.subtitleStyle}`} aria-live="off">{cues.map((cue, index) => <span key={`${index}-${cue}`}>{cue}</span>)}</div>}
    {loading && !error && <div className="player-loading" role="status" aria-label="正在缓冲"><span /><span className="sr-only">正在缓冲</span></div>}
    {!playing && !loading && !error && !ended && <button className="player-big-play" aria-label="播放" onClick={toggle}><Glyph name="play" size={40} /></button>}
    {autoplayBlocked && !playing && !error && <p className="player-autoplay-notice" role="status">点按播放继续</p>}
    {externalTextStatus && !error && !ended && <p className="player-caption-status" role="status">{externalTextStatus === 'preparing' ? '正在准备字幕…' : '字幕暂不可用'}</p>}
    {flash && <div className={`player-flash ${flash}`}>{flash === 'forward' ? '快进 10 秒 ›' : '‹ 后退 10 秒'}</div>}
    {error && <div className="player-error" role="alert"><h1>暂时无法播放</h1><p>{error}</p><div><button onClick={() => { if (item) void begin(item, activeRef.current?.reporter.isStarted ? activeRef.current.reporter.position : requestedPosition.current, selection, pauseIntent.current); else window.location.reload(); }}>重试</button><button onClick={() => openPanel('quality')}>选择画质</button><button onClick={exit}>返回详情</button></div></div>}
    {ended && !showNext && !error && <div className="player-ended"><h2>播放结束</h2><button onClick={() => { if (item) void begin(item, 0, selection); }}>重新播放</button><button onClick={exit}>返回详情</button></div>}
    <div className="player-interface" aria-hidden={!visible && !panel && !error} inert={!visible && !panel && !error}>
      <div className="player-top-scrim" /><div className="player-bottom-scrim" />
      <header className="player-header">{iconButton('back', '返回（Esc）', exit, 'player-back')}<div><h1>{title}</h1><p>{subtitle}</p></div>{iconButton('more', '更多播放设置', () => openPanel('settings'), 'player-mobile-settings')}</header>
      <div className="player-controls" onPointerEnter={() => { controlHeld.current = true; }} onPointerLeave={() => { controlHeld.current = false; reveal(); }}>
        <div className={`player-progress ${drag != null ? 'is-dragging' : ''}`} role="slider" tabIndex={0} aria-label="播放进度" aria-valuemin={0} aria-valuemax={Math.round(duration)} aria-valuenow={Math.round(displayPosition)} aria-valuetext={`${clock(displayPosition)}，共 ${clock(duration)}`} onKeyDown={(event) => { if (['ArrowLeft', 'ArrowRight', 'Home', 'End'].includes(event.key)) { event.preventDefault(); event.stopPropagation(); seek(event.key === 'Home' ? 0 : event.key === 'End' ? duration : (hlsOpening.current ? requestedPosition.current : position) + (event.key === 'ArrowRight' ? 10 : -10)); } }} onPointerDown={(event) => { if (!duration) return; dragRef.current = true; event.currentTarget.setPointerCapture(event.pointerId); const fraction = hoverFraction(event); setDrag(fraction); setHover(fraction);  }} onPointerMove={(event) => { const fraction = hoverFraction(event); setHover(fraction); if (dragRef.current) setDrag(fraction);  }} onPointerUp={(event) => { if (!dragRef.current) return; dragRef.current = false; seek(hoverFraction(event) * duration); setDrag(null); event.currentTarget.releasePointerCapture(event.pointerId); }} onPointerCancel={() => { dragRef.current = false; setDrag(null); setHover(null); }} onPointerLeave={() => { if (!dragRef.current) setHover(null); }}>
          <div className="player-progress-track">{buffered.map((range, index) => <span key={index} className="player-buffered" style={{ left: `${duration ? range.from / duration * 100 : 0}%`, width: `${duration ? (range.to - range.from) / duration * 100 : 0}%` }} />)}{intro && <span className="player-intro-marker" style={{ left: `${intro.from / duration * 100}%`, width: `${(intro.to - intro.from) / duration * 100}%` }} />}<span className="player-progress-played" style={{ width: `${percentage}%` }} /><span className="player-progress-thumb" style={{ left: `${percentage}%` }} /></div>
          {hover != null && duration > 0 && <div className="player-seek-preview" style={{ left: `clamp(${showPreviewFrame ? 94 : 32}px, ${hover * 100}%, calc(100% - ${showPreviewFrame ? 94 : 32}px))` }}>{showPreviewFrame && <div className="player-seek-frame"><img key={previewUrl} src={previewUrl} alt={`${clock(previewFrame!.PositionTicks / TICKS_PER_SECOND)} 处的预览画面`} onError={() => setFailedPreview(previewUrl)} /></div>}<span>{clock(hover * duration)}</span></div>}
        </div>
        <div className="player-control-row">
          <button className="player-icon player-toggle" title="播放 / 暂停（空格）" aria-label={playControlActive ? '暂停' : '播放'} onClick={toggle}><Glyph name={playControlActive ? 'pause' : 'play'} size={28} /></button>
          {iconButton('rewind', '后退 10 秒（←）', () => jump(-10), 'player-desktop')}{iconButton('forward', '快进 10 秒（→）', () => jump(10), 'player-desktop')}
          {nextEpisode && iconButton('next', '下一集', playNext, 'player-next-control')}
          <div className="player-volume player-desktop">{iconButton(muted || volume === 0 ? 'mute' : 'volume', '静音 / 取消静音（M）', toggleMute)}<input type="range" aria-label="音量" min="0" max="1" step="0.01" value={muted ? 0 : volume} onChange={(event) => setPlayerVolume(Number(event.target.value))} style={{ '--range-fill': `${(muted ? 0 : volume) * 100}%` } as CSSProperties} /></div>
          <div className="player-time">{clock(displayPosition)}<span> / {clock(duration)}</span></div><div className="player-control-spacer" />
          {item?.SeriesId && <button className="player-pill" title="选集" aria-label="选集" aria-expanded={panel === 'episodes'} onClick={() => openPanel('episodes')}><Glyph name="episodes" size={22} /><span className="player-control-label">选集</span></button>}
          {subtitleStreams.length > 0
            ? <button className={`player-pill ${(selection.subtitleStreamIndex ?? -1) >= 0 ? 'is-selected' : ''}`} title={`字幕（C） · ${subtitleName}`} aria-label="字幕" aria-expanded={panel === 'subtitles'} onClick={() => openPanel('subtitles')}><Glyph name="subtitles" size={22} /><span className="player-control-label">{subtitleShort}</span></button>
            : <button className="player-pill is-unavailable" disabled title="此片源没有字幕" aria-label="字幕：此片源没有字幕"><Glyph name="subtitles" size={22} /><span className="player-control-label">无字幕</span></button>}
          {audioStreams.length > 0 && <button className="player-pill player-desktop" title={`音轨 · ${activeAudio ? streamLabel(activeAudio) : audioShort}`} aria-label="音轨" aria-expanded={panel === 'audio'} onClick={() => openPanel('audio')}><Glyph name="audio" size={22} /><span className="player-control-label">{audioShort}</span></button>}
          <button className="player-pill player-rate player-desktop" title="播放速度" aria-label="播放速度" aria-expanded={panel === 'rate'} onClick={() => openPanel('rate')}>{rate}×</button>
          <button className="player-quality" title="画质" aria-label="画质" aria-expanded={panel === 'quality'} onClick={() => openPanel('quality')}>{selection.quality === 'original' || !selection.quality ? resolution === '4K' || resolution === '8K' ? resolution : '原画' : selection.quality}</button>
          {iconButton(full ? 'restore' : 'fullscreen', full ? '退出全屏（F）' : '全屏（F）', toggleFull)}
        </div>
      </div>
    </div>
    {resumeAt != null && !error && <div className="player-resume player-float"><button onClick={() => { seek(0); setResumeAt(null); }}><Glyph name="restart" size={15} />从头播放</button></div>}
    {introCredits.inIntro && introCredits.intro && !error && <button className="player-skip player-float" onClick={skipIntro}><span className="player-skip-fill" style={{ width: `${introCredits.introProgress * 100}%` }} />跳过片头<Glyph name="skip" size={18} /></button>}
    {showNext && nextEpisode && !error && <div className="player-next player-float"><div className="player-next-image"><MediaImage item={nextEpisode} kind="Thumb" />{app.prefs.autoNext && <span className="player-next-progress" aria-hidden="true" style={{ width: `${introCredits.nextProgress * 100}%` }} />}</div><div className="player-next-body"><small>{app.prefs.autoNext ? `下一集 · ${Math.ceil(introCredits.nextCountdown)} 秒后自动播放` : '下一集'}</small><h2>{episodeLabel(nextEpisode)} · {nextEpisode.Name}</h2><div><button onClick={playNext}>立即播放</button><button onClick={cancelNext}>取消</button></div></div></div>}
    {panel && panel !== 'episodes' && <><button className="player-panel-dismiss" tabIndex={-1} aria-label="关闭播放菜单" onClick={closePanel} /><div ref={panelRef} className="player-panel" role="dialog" aria-modal="true" aria-label={panelTitle[panel]}><div className="player-panel-heading"><span>{panelTitle[panel]}</span>{iconButton('close', '关闭', closePanel)}</div><div className="player-panel-options" role={panel === 'settings' ? undefined : 'listbox'} aria-label={panelTitle[panel]}>
      {panel === 'subtitles' && <>{panelOption('关闭', (selection.subtitleStreamIndex ?? -1) < 0, () => changeSelection({ subtitleStreamIndex: -1 }))}{subtitleStreams.map((stream) => panelOption(streamLabel(stream), stream.Index === selection.subtitleStreamIndex, () => changeSelection({ subtitleStreamIndex: stream.Index }), trackDetails(stream, subtitleStreams), stream.Index))}</>}
      {panel === 'audio' && <>{audioStreams.map((stream) => panelOption(streamLabel(stream), stream.Index === selection.audioStreamIndex, () => changeSelection({ audioStreamIndex: stream.Index }), trackDetails(stream, audioStreams), stream.Index))}</>}
      {panel === 'quality' && qualities.map((quality) => panelOption(quality.label, quality.value === (selection.quality ?? 'original'), () => changeSelection({ quality: quality.value }), quality.detail))}
      {panel === 'rate' && [0.5, 0.75, 1, 1.25, 1.5, 1.75, 2].map((value) => panelOption(value === 1 ? '正常' : `${value}×`, value === rate, () => { setRate(value); if (videoRef.current) videoRef.current.playbackRate = value; closePanel(); }))}
      {panel === 'settings' && <>{nextEpisode && <button className="player-option" onClick={playNext}><span>下一集</span><Glyph name="next" size={20} /></button>}{audioStreams.length > 0 && <button className="player-option" onClick={() => setPanel('audio')}><span>音轨</span><Glyph name="audio" size={20} /></button>}<button className="player-option" onClick={() => setPanel('rate')}><span>播放速度</span><span>{rate}×</span></button><div className="player-panel-volume">{iconButton(muted ? 'mute' : 'volume', '静音 / 取消静音', toggleMute)}<input type="range" aria-label="音量" min="0" max="1" step="0.01" value={muted ? 0 : volume} onChange={(event) => setPlayerVolume(Number(event.target.value))} /></div></>}
    </div></div></>}
    {panel === 'episodes' && <div ref={panelRef} className="player-episodes" role="dialog" aria-modal="true" aria-label="选集"><button className="player-episodes-scrim" tabIndex={-1} aria-label="关闭选集" onClick={closePanel} /><div className="player-episodes-content"><div className="player-episodes-heading"><div><h2>选集</h2>{seasons.length > 1 && <div className="player-seasons">{seasons.map((season) => <button key={season.Id} className={seasonId === season.Id ? 'is-active' : ''} aria-pressed={seasonId === season.Id} onClick={() => setSeasonId(season.Id)}>{season.IndexNumber != null ? `第 ${season.IndexNumber} 季` : season.Name}</button>)}</div>}<span>{episodesLoading ? '正在载入' : `${episodes.length} 集`}</span></div>{iconButton('close', '关闭选集（Esc）', closePanel)}</div>{episodesError ? <p className="player-episodes-empty" role="status">暂时无法载入剧集，请关闭后重试。</p> : episodesLoading ? <p className="player-episodes-empty" role="status">正在载入剧集…</p> : episodes.length === 0 ? <p className="player-episodes-empty">这一季还没有可播放的剧集。</p> : <div className="player-episodes-strip"><div ref={episodeRow} className="player-episodes-row">{episodes.map((episode) => <button key={episode.Id} data-current={episode.Id === id} className={`player-episode ${episode.Id === id ? 'is-current' : ''}`} aria-label={`${episodeLabel(episode)} ${episode.Name}${episode.Id === id ? playing ? '，正在播放' : '，当前剧集' : ''}`} disabled={episode.IsMissing || episode.CanPlay === false} onClick={() => { if (episode.Id === id) closePanel(); else switchEpisode(episode); }}><div className="player-episode-image"><MediaImage item={episode} kind="Thumb" /><div className="player-episode-gradient" /><span className="player-episode-number">{String(episode.IndexNumber ?? '').padStart(2, '0')}</span>{episode.Id === id && <span className="player-episode-current"><Glyph name="audio" size={13} />{playing ? '正在播放' : '当前剧集'}</span>}{episode.UserData?.Played && <span className="player-episode-watched"><Glyph name="check" size={14} /></span>}{(episode.UserData?.PlaybackPositionTicks ?? 0) > 0 && <span className="player-episode-progress" style={{ width: `${clamp((episode.UserData?.PlaybackPositionTicks ?? 0) / (episode.RunTimeTicks || 1) * 100, 0, 100)}%` }} />}</div><div className="player-episode-title"><strong>{episode.Name}</strong><span>{episode.RunTimeTicks ? `${Math.round(episode.RunTimeTicks / TICKS_PER_SECOND / 60)} 分钟` : episode.IsMissing ? '尚未入库' : ''}</span></div><p>{episode.Overview}</p></button>)}</div><button className="player-episodes-arrow is-previous" aria-label="向前浏览剧集" disabled={episodeEdges.start} onClick={() => scrollEpisodes(-1)}><Glyph name="back" size={20} /></button><button className="player-episodes-arrow is-next" aria-label="向后浏览剧集" disabled={episodeEdges.end} onClick={() => scrollEpisodes(1)}><Glyph name="back" size={20} /></button></div>}</div></div>}
  </div>;
}

