import { memo, useCallback, useEffect, useRef, useState, type RefObject } from 'react';
import {
  api,
  safeResolveMediaUrl,
  type ItemSummary,
  type PlaybackSessionResponse,
} from '../lib/api.ts';
import { buildClientCapability } from '../lib/capabilities.ts';
import { formatTimestampMs, msToSeconds, secondsToMs } from '../lib/format.ts';
import {
  advanceQueue,
  currentQueueTrack,
  cycleRepeatMode,
  previousQueue,
  removeFromQueue,
  type AudioQueueState,
} from '../lib/audioQueue.ts';
import { Icon } from './Icons';
import { ScrubCommitTracker, watchRangePointerRelease } from '../lib/playbackTuning.ts';
import { loadLocalPlaybackPrefs, saveLocalPlaybackPrefs } from '../lib/preferences.ts';
import '../styles/music-bar.css';

interface MusicProgressScrubberProps {
  audioRef: RefObject<HTMLAudioElement | null>;
  totalMs: number;
  resetKey: string;
  onSeekMs: (nextMs: number) => void;
  registerPositionUpdater: (fn: ((ms: number) => void) | null) => void;
}

const MusicProgressScrubber = memo(function MusicProgressScrubber({
  audioRef,
  totalMs,
  resetKey,
  onSeekMs,
  registerPositionUpdater,
}: MusicProgressScrubberProps) {
  const scrubTrackerRef = useRef<ScrubCommitTracker | null>(null);
  if (!scrubTrackerRef.current) {
    scrubTrackerRef.current = new ScrubCommitTracker();
  }
  const scrubTracker = scrubTrackerRef.current;
  const releaseWatchCleanupRef = useRef<(() => void) | null>(null);
  const [positionMs, setPositionMs] = useState(0);
  const [scrubbingMs, setScrubbingMs] = useState<number | null>(null);

  const stopReleaseWatch = useCallback(() => {
    const stop = releaseWatchCleanupRef.current;
    releaseWatchCleanupRef.current = null;
    stop?.();
  }, []);

  useEffect(() => {
    stopReleaseWatch();
    scrubTracker.reset();
    setScrubbingMs(null);
    setPositionMs(0);
  }, [resetKey, scrubTracker, stopReleaseWatch]);

  useEffect(() => () => stopReleaseWatch(), [stopReleaseWatch]);

  useEffect(() => {
    registerPositionUpdater((ms) => {
      if (!scrubTracker.isDragging()) {
        setPositionMs(ms);
      }
    });
    return () => registerPositionUpdater(null);
  }, [registerPositionUpdater, scrubTracker]);

  const commitSeek = useCallback(
    (targetMs: number) => {
      setPositionMs(targetMs);
      onSeekMs(targetMs);
      if (audioRef.current) {
        audioRef.current.currentTime = msToSeconds(targetMs);
      }
    },
    [audioRef, onSeekMs],
  );

  const commitActiveScrub = useCallback(() => {
    stopReleaseWatch();
    const targetMs = scrubTracker.commitPointerDrag();
    setScrubbingMs(null);
    if (targetMs !== null) {
      commitSeek(targetMs);
    }
  }, [stopReleaseWatch, scrubTracker, commitSeek]);

  const displayedMs = scrubbingMs ?? positionMs;

  return (
    <div className="music-bar__scrubber">
      <span>{formatTimestampMs(displayedMs)}</span>
      <input
        type="range"
        aria-label="播放进度"
        min={0}
        max={totalMs}
        step={500}
        value={Math.min(displayedMs, totalMs)}
        onPointerDown={(e) => {
          if (e.button !== 0) return;
          scrubTracker.beginPointerDrag(displayedMs);
          setScrubbingMs(displayedMs);
          stopReleaseWatch();
          releaseWatchCleanupRef.current = watchRangePointerRelease({
            input: e.currentTarget,
            pointerId: e.pointerId,
            pointerType: e.pointerType,
            onRelease: commitActiveScrub,
          });
        }}
        onPointerUp={(e) => {
          if (e.button !== 0) return;
          commitActiveScrub();
          e.currentTarget.blur();
        }}
        onPointerCancel={commitActiveScrub}
        onBlur={commitActiveScrub}
        onChange={(e) => {
          const nextMs = Number(e.target.value);
          const immediateTarget = scrubTracker.handleChange(nextMs);
          if (immediateTarget !== null) {
            commitSeek(immediateTarget);
          } else {
            setScrubbingMs(nextMs);
          }
        }}
      />
      <span>{formatTimestampMs(totalMs)}</span>
    </div>
  );
});

interface MusicPlayerBarProps {
  queue: AudioQueueState;
  suspended?: boolean;
  onChangeQueue: (updater: (prev: AudioQueueState) => AudioQueueState) => void;
  onClearQueue: () => void;
  onOpenItem: (item: ItemSummary) => void;
  onStateChanged: () => void;
  onNotify: (message: string) => void;
}

export function MusicPlayerBar({
  queue,
  suspended = false,
  onChangeQueue,
  onClearQueue,
  onOpenItem,
  onStateChanged,
  onNotify,
}: MusicPlayerBarProps) {
  const audioRef = useRef<HTMLAudioElement>(null);
  const drawerRef = useRef<HTMLDivElement>(null);
  const queueButtonRef = useRef<HTMLButtonElement>(null);
  const activeSessionRef = useRef<PlaybackSessionResponse | null>(null);
  const startingSessionRef = useRef(false);
  const sequence = useRef(0);
  const presented = useRef(false);
  const [replay, setReplay] = useState(0);
  const onChange = useRef(onStateChanged);
  onChange.current = onStateChanged;
  const latestPosMsRef = useRef<number>(0);
  const updateScrubberPosRef = useRef<((ms: number) => void) | null>(null);
  const registerPositionUpdater = useCallback((fn: ((ms: number) => void) | null) => {
    updateScrubberPosRef.current = fn;
  }, []);
  const handleScrubSeek = useCallback((nextMs: number) => {
    latestPosMsRef.current = nextMs;
  }, []);

  const [session, setSession] = useState<PlaybackSessionResponse | null>(null);
  const [paused, setPaused] = useState(true);
  const [durationMs, setDurationMs] = useState(0);
  const [volume, setVolume] = useState(() => loadLocalPlaybackPrefs().volume);
  const [muted, setMuted] = useState(() => loadLocalPlaybackPrefs().muted);
  const [showDrawer, setShowDrawer] = useState(false);

  const track = currentQueueTrack(queue);

  const nextEvent = useCallback((active: PlaybackSessionResponse) => ({
    playback_id: active.playback_id, event_seq: ++sequence.current,
    intent_revision: active.intent_revision, plan_revision: active.plan_revision,
    asset_id: active.asset_id, item_id: active.item_id, tier: active.tier,
    presented: presented.current, position_ms: latestPosMsRef.current,
  }), []);

  const reportCurrentStop = useCallback((reason: 'normal' | 'completed' | 'error' = 'normal') => {
    const active = activeSessionRef.current;
    if (!active) return;
    activeSessionRef.current = null;
    void api
      .reportStop({
        ...nextEvent(active),
        terminal_op_id: `${active.playback_id}:${sequence.current}`,
        reason: presented.current ? reason : 'aborted',
        duration_ms: active.duration_ms,
      })
      .then(() => onChange.current())
      .catch(() => undefined);
  }, [nextEvent]);

  // Pause audio cleanly whenever full-screen video playback takes over.
  useEffect(() => {
    if (suspended && audioRef.current && !audioRef.current.paused) {
      audioRef.current.pause();
    }
  }, [suspended]);

  // Dismiss queue drawer on Escape or outside pointer interaction.
  useEffect(() => {
    if (!showDrawer || !track || suspended) return;
    const onKeyDown = (event: KeyboardEvent) => {
      if (event.key !== 'Escape') return;
      setShowDrawer(false);
      queueButtonRef.current?.focus();
    };
    const onPointerDown = (event: PointerEvent) => {
      const target = event.target as Node | null;
      if (!target) return;
      if (drawerRef.current?.contains(target) || queueButtonRef.current?.contains(target)) {
        return;
      }
      setShowDrawer(false);
    };
    document.addEventListener('keydown', onKeyDown);
    document.addEventListener('pointerdown', onPointerDown);
    return () => {
      document.removeEventListener('keydown', onKeyDown);
      document.removeEventListener('pointerdown', onPointerDown);
    };
  }, [showDrawer, track, suspended]);

  // Start playback session whenever active queue track changes.
  useEffect(() => {
    if (!track) {
      reportCurrentStop();
      setSession(null);
      updateScrubberPosRef.current?.(0);
      setDurationMs(0);
      setPaused(true);
      return;
    }

    const controller = new AbortController();
    reportCurrentStop();
    setSession(null);
    updateScrubberPosRef.current?.(0);
    setDurationMs(track.duration_ms ?? 0);
    latestPosMsRef.current = 0;

    const capability = buildClientCapability({
      supportsMseHls: false,
      supportsNativeHls: Boolean(audioRef.current?.canPlayType('application/vnd.apple.mpegurl')),
    });

    startingSessionRef.current = true;
    api
      .startPlaybackSession(
        {
          item_id: track.id,
          start_position_ms: 0,
          client: capability,
        },
        controller.signal,
      )
      .then((resp) => {
        if (controller.signal.aborted) return;
        startingSessionRef.current = false;
        sequence.current = 0;
        presented.current = false;
        activeSessionRef.current = resp;
        setSession(resp);
        setDurationMs(resp.duration_ms || track.duration_ms || 0);
      })
      .catch((err) => {
        if (!controller.signal.aborted) {
          startingSessionRef.current = false;
          onNotify(err instanceof Error ? err.message : '无法播放音频曲目。');
        }
      });

    return () => {
      startingSessionRef.current = false;
      controller.abort();
    };
  }, [track?.id, queue.currentIndex, replay]);

  // Bind session stream URL to <audio> element.
  useEffect(() => {
    const el = audioRef.current;
    if (!el || !session) return;
    let url: string;
    try {
      url = api.resolveMediaUrl(session.stream_url);
    } catch {
      onNotify('无效的音频流地址。');
      return;
    }
    el.src = url;
    el.volume = volume;
    el.muted = muted;
    if (!suspended) {
      void el.play().catch(() => {
        setPaused(true);
      });
    }
    return () => {
      el.pause();
      el.removeAttribute('src');
      el.load();
    };
  }, [session]);

  // Report periodic playback progress while playing.
  useEffect(() => {
    if (!session || paused) return;
    const timer = window.setInterval(() => {
      if (activeSessionRef.current !== session || !presented.current) return;
      void api
        .reportProgress({
          ...nextEvent(session),
          paused: false,
        })
        .catch(() => undefined);
    }, 10_000);
    return () => window.clearInterval(timer);
  }, [session, paused]);

  // Stop reporting cleanly on unmount.
  useEffect(() => () => reportCurrentStop(), [reportCurrentStop]);

  const posterUrl = safeResolveMediaUrl(api, track?.poster_url) ?? '';
  const totalMs = Math.max(durationMs, session?.duration_ms ?? 0, 1);
  const scrubberResetKey = `${track?.id ?? 0}:${queue.currentIndex}:${replay}`;

  const togglePlay = () => {
    const el = audioRef.current;
    if (!el) return;
    if (el.paused) {
      if (!activeSessionRef.current && !startingSessionRef.current && track) {
        // Re-establish a tracked server playback session when restarting after queue end.
        setReplay((n) => n + 1);
        return;
      }
      void el.play().catch(() => undefined);
    } else {
      el.pause();
    }
  };

  const handlePrev = () => {
    const el = audioRef.current;
    if (el && el.currentTime > 3) {
      el.currentTime = 0;
      latestPosMsRef.current = 0;
      updateScrubberPosRef.current?.(0);
      return;
    }
    onChangeQueue((q) => previousQueue(q));
  };

  const handleNext = (manual: boolean) => {
    const nextState = advanceQueue(queue, { manual });
    if (nextState.currentIndex === queue.currentIndex && !manual && queue.repeat === 'one' && audioRef.current) {
      setReplay((n) => n + 1);
      return;
    }
    onChangeQueue(() => nextState);
  };

  return (
    <>
      <audio
        ref={audioRef}
        className="sr-only"
        onPlay={() => setPaused(false)}
        onPlaying={() => {
          if (!session || activeSessionRef.current !== session || presented.current) return;
          presented.current = true;
          void api.reportProgress({ ...nextEvent(session), paused: false }).catch(() => undefined);
        }}
        onPause={() => setPaused(true)}
        onTimeUpdate={(e) => {
          const ms = secondsToMs(e.currentTarget.currentTime);
          latestPosMsRef.current = ms;
          updateScrubberPosRef.current?.(ms);
        }}
        onLoadedMetadata={(e) => {
          const d = secondsToMs(e.currentTarget.duration);
          if (d > 0) setDurationMs(d);
        }}
        onError={() => { if (session && activeSessionRef.current === session) reportCurrentStop('error'); }}
        onEnded={(event) => {
          if (!session || activeSessionRef.current !== session) return;
          latestPosMsRef.current = secondsToMs(event.currentTarget.currentTime);
          if (!session.duration_ms || latestPosMsRef.current + Math.min(500, session.duration_ms * 0.02) < session.duration_ms) {
            reportCurrentStop('error');
            onNotify('音频在预期结束前提前中断。');
            return;
          }
          reportCurrentStop('completed');
          handleNext(false);
        }}
      />

      {track && !suspended && (
        <aside className="music-bar" aria-label="音乐播放器">
          {showDrawer && (
        <div ref={drawerRef} className="music-queue-drawer" role="region" aria-label="播放队列">
          <div className="music-queue-drawer__header">
            <strong>播放队列（{queue.items.length}）</strong>
            <div className="music-queue-drawer__actions">
              <button type="button" className="btn btn--ghost" onClick={onClearQueue}>
                清空
              </button>
              <button
                type="button"
                className="btn btn--ghost btn--icon"
                aria-label="关闭队列"
                onClick={() => setShowDrawer(false)}
              >
                <Icon name="close" size={14} />
              </button>
            </div>
          </div>
          <ul className="music-queue-drawer__list">
            {queue.items.map((item, idx) => (
              <li
                key={`${item.id}-${idx}`}
                className={`music-queue-drawer__item ${idx === queue.currentIndex ? 'is-active' : ''}`}
              >
                <button
                  type="button"
                  className="music-queue-drawer__hit"
                  onClick={() => {
                    if (idx === queue.currentIndex && !activeSessionRef.current && !startingSessionRef.current) {
                      setReplay((n) => n + 1);
                      return;
                    }
                    onChangeQueue((q) => ({ ...q, currentIndex: idx }));
                  }}
                >
                  <span className="music-queue-drawer__idx">{idx + 1}</span>
                  <span className="music-queue-drawer__title">{item.title}</span>
                  {item.duration_ms ? (
                    <span className="music-queue-drawer__dur">
                      {formatTimestampMs(item.duration_ms)}
                    </span>
                  ) : null}
                </button>
                <button
                  type="button"
                  className="btn btn--ghost btn--icon"
                  aria-label={`从队列移除 ${item.title}`}
                  onClick={() => onChangeQueue((q) => removeFromQueue(q, idx))}
                >
                  <Icon name="trash" size={14} />
                </button>
              </li>
            ))}
          </ul>
        </div>
      )}

      <div className="music-bar__inner">
        <button
          type="button"
          className="music-bar__track"
          onClick={() => onOpenItem(track)}
          title={track.title}
        >
          {posterUrl ? (
            <img src={posterUrl} alt="" className="music-bar__art" />
          ) : (
            <span className="music-bar__art music-bar__art--placeholder">
              <Icon name="audio" size={18} />
            </span>
          )}
          <span className="music-bar__meta">
            <strong>{track.title}</strong>
            <small>
              第 {queue.currentIndex + 1} / {queue.items.length} 首
            </small>
          </span>
        </button>

        <div className="music-bar__center">
          <div className="music-bar__controls">
            <button
              type="button"
              className={`btn btn--ghost music-bar__pill ${queue.shuffle ? 'is-active' : ''}`}
              aria-pressed={queue.shuffle}
              onClick={() => onChangeQueue((q) => ({ ...q, shuffle: !q.shuffle }))}
            >
              随机播放
            </button>
            <button
              type="button"
              className="btn btn--ghost btn--icon"
              aria-label="上一首"
              onClick={handlePrev}
            >
              <Icon name="back" size={16} />
            </button>
            <button
              type="button"
              className="btn btn--primary btn--icon"
              aria-label={paused ? '播放' : '暂停'}
              onClick={togglePlay}
            >
              <Icon name={paused ? 'play' : 'pause'} size={16} />
            </button>
            <button
              type="button"
              className="btn btn--ghost btn--icon"
              aria-label="下一首"
              onClick={() => handleNext(true)}
            >
              <Icon name="skipForward" size={16} />
            </button>
            <button
              type="button"
              className={`btn btn--ghost music-bar__pill ${queue.repeat !== 'off' ? 'is-active' : ''}`}
              onClick={() => onChangeQueue((q) => ({ ...q, repeat: cycleRepeatMode(q.repeat) }))}
            >
              {queue.repeat === 'one' ? '单曲循环' : queue.repeat === 'all' ? '列表循环' : '不循环'}
            </button>
          </div>

          <MusicProgressScrubber
            audioRef={audioRef}
            totalMs={totalMs}
            resetKey={scrubberResetKey}
            onSeekMs={handleScrubSeek}
            registerPositionUpdater={registerPositionUpdater}
          />
        </div>

        <div className="music-bar__right">
          <button
            type="button"
            className="btn btn--ghost btn--icon"
            aria-label={muted ? '取消静音' : '静音'}
            onClick={() => {
              const next = !muted;
              setMuted(next);
              saveLocalPlaybackPrefs({ muted: next });
              if (audioRef.current) audioRef.current.muted = next;
            }}
          >
            <Icon name={muted || volume === 0 ? 'mute' : 'volume'} size={16} />
          </button>
          <input
            type="range"
            className="music-bar__volume"
            aria-label="音量"
            min={0}
            max={1}
            step={0.05}
            value={muted ? 0 : volume}
            onChange={(e) => {
              const next = Number(e.target.value);
              const nextMuted = next === 0;
              setVolume(next);
              setMuted(nextMuted);
              saveLocalPlaybackPrefs({ volume: next, muted: nextMuted });
              if (audioRef.current) {
                audioRef.current.volume = next;
                audioRef.current.muted = nextMuted;
              }
            }}
          />
          <button
            ref={queueButtonRef}
            type="button"
            className={`btn btn--ghost music-bar__pill ${showDrawer ? 'is-active' : ''}`}
            aria-expanded={showDrawer}
            aria-label={showDrawer ? '关闭队列' : `播放队列（${queue.items.length}）`}
            onClick={() => setShowDrawer((v) => !v)}
          >
            播放队列（{queue.items.length}）
          </button>
          <button
            type="button"
            className="btn btn--ghost btn--icon"
            aria-label="关闭音乐播放器"
            onClick={() => {
              reportCurrentStop();
              setShowDrawer(false);
              onClearQueue();
            }}
          >
            <Icon name="close" size={16} />
          </button>
        </div>
      </div>
    </aside>
      )}
    </>
  );
}
