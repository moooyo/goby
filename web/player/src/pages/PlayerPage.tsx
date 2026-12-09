import { useCallback, useEffect, useRef, useState } from 'react';
import Hls from 'hls.js';
import {
  api,
  type ItemDetail,
  type MarkerDTO,
  type PlaybackSessionResponse,
  type SubtitleTrackDTO,
} from '../lib/api.ts';
import { buildClientCapability } from '../lib/capabilities.ts';
import {
  formatSubtitleLabel,
  formatTierLabel,
  formatTimestampMs,
  msToSeconds,
  secondsToMs,
} from '../lib/format.ts';
import { loadJassubRuntime, type JassubInstanceLike } from '../lib/subtitles/ass/jassubRuntime.ts';
import { disableClientASS } from '../lib/subtitles/subtitleCapabilities.ts';
import { isAssCodec, isVttOrSrtCodec, srtToWebVtt } from '../lib/subtitles/vtt.ts';
import { Icon } from '../components/Icons';

const HEARTBEAT_INTERVAL_MS = 8_000;

interface PlayerPageProps {
  itemId: number;
  restart?: boolean;
  onExit: () => void;
  onStateChanged: () => void;
  onNotify: (message: string) => void;
}

function isHlsStream(session: PlaybackSessionResponse, resolvedUrl: string): boolean {
  return session.tier !== 'direct_play' || /\.m3u8(?:\?|$)/i.test(resolvedUrl);
}

export function PlayerPage({
  itemId,
  restart = false,
  onExit,
  onStateChanged,
  onNotify,
}: PlayerPageProps) {
  const stageRef = useRef<HTMLDivElement>(null);
  const videoRef = useRef<HTMLVideoElement>(null);
  const assCanvasRef = useRef<HTMLCanvasElement>(null);

  const [item, setItem] = useState<ItemDetail | null>(null);
  const [session, setSession] = useState<PlaybackSessionResponse | null>(null);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState('');

  const [paused, setPaused] = useState(true);
  const [muted, setMuted] = useState(false);
  const [volume, setVolume] = useState(1);
  const [positionMs, setPositionMs] = useState(0);
  const [durationMs, setDurationMs] = useState(0);

  const [selectedAudioIdx, setSelectedAudioIdx] = useState<number | undefined>(undefined);
  const [selectedSubIdx, setSelectedSubIdx] = useState<number>(-1);
  const [vttBlobUrl, setVttBlobUrl] = useState<string>('');
  const [renegotiateNonce, setRenegotiateNonce] = useState(0);

  const latestPosMsRef = useRef(0);
  const latestDurMsRef = useRef(0);
  const resumeTargetMsRef = useRef<number | undefined>(restart ? 0 : undefined);
  const activeSessionRef = useRef<PlaybackSessionResponse | null>(null);
  const stoppedRef = useRef(false);

  // Load item metadata for title + watched/favorite header buttons.
  useEffect(() => {
    const controller = new AbortController();
    api
      .getItem(itemId, controller.signal)
      .then((detail) => setItem(detail))
      .catch(() => undefined);
    return () => controller.abort();
  }, [itemId]);

  // 1-RTT playback session bootstrap via POST /api/v1/playback/sessions.
  useEffect(() => {
    const controller = new AbortController();
    setLoading(true);
    setError('');
    stoppedRef.current = false;

    const capability = buildClientCapability({
      supportsMseHls: Hls.isSupported(),
      supportsNativeHls: Boolean(videoRef.current?.canPlayType('application/vnd.apple.mpegurl')),
    });

    api
      .startPlaybackSession(
        {
          item_id: itemId,
          preferred_audio_idx: selectedAudioIdx,
          preferred_sub_idx: selectedSubIdx >= 0 ? selectedSubIdx : undefined,
          start_position_ms: resumeTargetMsRef.current,
          client: capability,
        },
        controller.signal,
      )
      .then((resp) => {
        activeSessionRef.current = resp;
        setSession(resp);
        setPositionMs(resp.position_ms);
        setDurationMs(resp.duration_ms);
        latestPosMsRef.current = resp.position_ms;
        latestDurMsRef.current = resp.duration_ms;
        if (selectedAudioIdx === undefined && resp.selected_audio_idx >= 0) {
          setSelectedAudioIdx(resp.selected_audio_idx);
        }
        if (resp.selected_sub_idx >= 0 && selectedSubIdx < 0) {
          setSelectedSubIdx(resp.selected_sub_idx);
        }
      })
      .catch((err) => {
        if (!controller.signal.aborted) {
          setError(err instanceof Error ? err.message : 'Unable to start playback session.');
        }
      })
      .finally(() => {
        if (!controller.signal.aborted) {
          setLoading(false);
        }
      });

    return () => controller.abort();
    // Only re-negotiate when itemId, audio track, or explicit renegotiation changes.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [itemId, selectedAudioIdx, renegotiateNonce]);

  const sendStopOnce = useCallback(() => {
    if (stoppedRef.current) return;
    const active = activeSessionRef.current;
    if (!active) return;
    stoppedRef.current = true;
    const finalPos = latestPosMsRef.current;
    const finalDur = latestDurMsRef.current || active.duration_ms;
    void api
      .reportStop({
        item_id: active.item_id,
        position_ms: finalPos,
        duration_ms: finalDur,
      })
      .then(() => onStateChanged())
      .catch(() => undefined);
  }, [onStateChanged]);

  // Ensure stop is reported if the player unmounts.
  useEffect(() => {
    return () => {
      sendStopOnce();
    };
  }, [sendStopOnce]);

  // Attach Direct Play or hls.js CMAF media stream to <video>.
  useEffect(() => {
    const video = videoRef.current;
    if (!video || !session) return;

    let hls: Hls | null = null;
    let mediaRecoveryCount = 0;
    const startSec = msToSeconds(session.position_ms);

    let resolvedUrl: string;
    try {
      resolvedUrl = api.resolveMediaUrl(session.stream_url);
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Untrusted stream URL.');
      return;
    }

    const useHls = isHlsStream(session, resolvedUrl);

    const onLoadedMetadata = () => {
      if (startSec > 0 && Number.isFinite(video.duration) && startSec < video.duration - 1) {
        video.currentTime = startSec;
      }
      if (Number.isFinite(video.duration) && video.duration > 0) {
        const dur = secondsToMs(video.duration);
        setDurationMs(dur);
        latestDurMsRef.current = dur;
      }
    };

    if (useHls && Hls.isSupported()) {
      hls = new Hls({
        autoStartLoad: true,
        backBufferLength: 45,
        startPosition: startSec > 0 ? startSec : -1,
      });
      // hls.js v1.7 parses av1C into bare 4CC "av01" on muxed fMP4 tracks, which
      // Chromium MSE rejects unless qualified with the manifest's RFC 6381 codec.
      const hlsInstance = hls;
      const origTrigger = hlsInstance.trigger.bind(hlsInstance);
      hlsInstance.trigger = ((event: string, data: unknown) => {
        if (event === Hls.Events.BUFFER_CODECS && data && typeof data === 'object') {
          const tracks = data as Record<string, { codec?: string; levelCodec?: string } | undefined>;
          const av = tracks.audiovideo;
          if (av) {
            const lvl = hlsInstance.levels[hlsInstance.currentLevel >= 0 ? hlsInstance.currentLevel : 0];
            const qualified = lvl?.videoCodec && lvl.videoCodec.startsWith('av01.') ? lvl.videoCodec : 'av01.0.04M.08';
            if (av.codec && /(?:^|,)av01(?:,|$)/.test(av.codec)) {
              av.codec = av.codec.replace(/(^|,)av01(?=,|$)/, `$1${qualified}`);
            }
            if (av.levelCodec && /(?:^|,)av01(?:,|$)/.test(av.levelCodec)) {
              av.levelCodec = av.levelCodec.replace(/(^|,)av01(?=,|$)/, `$1${qualified}`);
            }
          }
        }
        return origTrigger(event as never, data as never);
      }) as typeof hlsInstance.trigger;
      hls.loadSource(resolvedUrl);
      hls.attachMedia(video);
      hls.on(Hls.Events.MANIFEST_PARSED, () => {
        void video.play().catch(() => undefined);
      });
      hls.on(Hls.Events.ERROR, (_event, data) => {
        if (!data.fatal) return;
        if (data.type === Hls.ErrorTypes.MEDIA_ERROR && mediaRecoveryCount < 1) {
          mediaRecoveryCount += 1;
          hls?.recoverMediaError();
          return;
        }
        setError(`Playback error (${data.details}).`);
      });
    } else if (useHls && video.canPlayType('application/vnd.apple.mpegurl')) {
      video.addEventListener('loadedmetadata', onLoadedMetadata, { once: true });
      video.src = resolvedUrl;
      void video.play().catch(() => undefined);
    } else {
      video.addEventListener('loadedmetadata', onLoadedMetadata, { once: true });
      video.src = resolvedUrl;
      void video.play().catch(() => undefined);
    }

    return () => {
      video.removeEventListener('loadedmetadata', onLoadedMetadata);
      if (hls) {
        hls.destroy();
      }
      video.pause();
      video.removeAttribute('src');
      video.load();
    };
  }, [session]);

  // External subtitles: ASS via bundled jassub WASM canvas OR VTT/SRT via <track>.
  useEffect(() => {
    const video = videoRef.current;
    const canvas = assCanvasRef.current;
    if (!video || !session) return;

    const track: SubtitleTrackDTO | undefined =
      selectedSubIdx >= 0
        ? session.subtitle_tracks.find((t) => t.index === selectedSubIdx)
        : undefined;

    if (!track || !track.url || session.subtitle_delivery === 'burn_in') {
      setVttBlobUrl('');
      return;
    }

    let resolvedSubUrl: string;
    try {
      resolvedSubUrl = api.resolveMediaUrl(track.url);
    } catch {
      setVttBlobUrl('');
      return;
    }

    const controller = new AbortController();
    let jassubInstance: JassubInstanceLike | null = null;
    let createdBlobUrl = '';

    if (isAssCodec(track.codec)) {
      setVttBlobUrl('');
      void (async () => {
        try {
          const resp = await fetch(resolvedSubUrl, { signal: controller.signal, credentials: 'omit' });
          if (!resp.ok) throw new Error(`HTTP ${resp.status}`);
          const scriptText = await resp.text();
          if (controller.signal.aborted) return;

          const bundle = await loadJassubRuntime();
          if (controller.signal.aborted) return;

          jassubInstance = bundle.createInstance({
            video,
            canvas: canvas ?? undefined,
            subContent: scriptText,
            workerUrl: bundle.assets.workerUrl,
            wasmUrl: bundle.assets.wasmUrl,
            modernWasmUrl: bundle.assets.modernWasmUrl,
            wasmWorkerUrl: bundle.assets.wasmWorkerUrl,
            modernWasmWorkerUrl: bundle.assets.modernWasmWorkerUrl,
            availableFonts: { 'liberation sans': bundle.assets.defaultFontUrl },
            defaultFont: 'liberation sans',
            queryFonts: false,
            libassMemoryLimit: 64,
            libassGlyphLimit: 2048,
          });
          await jassubInstance.ready;
        } catch (err) {
          if (controller.signal.aborted) return;
          disableClientASS();
          onNotify(
            err instanceof Error
              ? `Client ASS subtitle fallback: ${err.message}`
              : 'Client ASS subtitle failed; switching to server fallback.',
          );
          resumeTargetMsRef.current = latestPosMsRef.current;
          setRenegotiateNonce((n) => n + 1);
        }
      })();
    } else if (isVttOrSrtCodec(track.codec)) {
      void (async () => {
        try {
          const resp = await fetch(resolvedSubUrl, { signal: controller.signal, credentials: 'omit' });
          if (!resp.ok) throw new Error(`HTTP ${resp.status}`);
          const raw = await resp.text();
          if (controller.signal.aborted) return;
          const vtt = srtToWebVtt(raw);
          createdBlobUrl = URL.createObjectURL(new Blob([vtt], { type: 'text/vtt' }));
          setVttBlobUrl(createdBlobUrl);
        } catch {
          if (!controller.signal.aborted) {
            setVttBlobUrl('');
          }
        }
      })();
    } else {
      setVttBlobUrl('');
    }

    return () => {
      controller.abort();
      if (jassubInstance) {
        void jassubInstance.destroy().catch(() => undefined);
      }
      if (createdBlobUrl) {
        URL.revokeObjectURL(createdBlobUrl);
      }
    };
  }, [session, selectedSubIdx, onNotify]);

  // Write-through progress heartbeat via POST /api/v1/playback/progress.
  useEffect(() => {
    if (!session) return;

    const sendHeartbeat = (isPaused: boolean) => {
      void api
        .reportProgress({
          item_id: session.item_id,
          asset_id: session.asset_id,
          tier: session.tier,
          position_ms: latestPosMsRef.current,
          paused: isPaused,
        })
        .catch(() => undefined);
    };

    const timer = setInterval(() => {
      const video = videoRef.current;
      if (video && !video.paused) {
        sendHeartbeat(false);
      }
    }, HEARTBEAT_INTERVAL_MS);

    return () => clearInterval(timer);
  }, [session]);

  const handleExit = useCallback(() => {
    sendStopOnce();
    onExit();
  }, [sendStopOnce, onExit]);

  const togglePlayPause = useCallback(() => {
    const video = videoRef.current;
    if (!video) return;
    if (video.paused) {
      void video.play().catch(() => undefined);
    } else {
      video.pause();
    }
  }, []);

  const seekByMs = useCallback((deltaMs: number) => {
    const video = videoRef.current;
    if (!video) return;
    const maxSec = Number.isFinite(video.duration) && video.duration > 0 ? video.duration : msToSeconds(latestDurMsRef.current);
    const nextSec = Math.max(0, Math.min(maxSec || Number.MAX_SAFE_INTEGER, video.currentTime + deltaMs / 1000));
    video.currentTime = nextSec;
    const nextMs = secondsToMs(nextSec);
    setPositionMs(nextMs);
    latestPosMsRef.current = nextMs;
  }, []);

  const seekToMs = useCallback((targetMs: number) => {
    const video = videoRef.current;
    if (!video) return;
    const safeMs = Math.max(0, targetMs);
    video.currentTime = msToSeconds(safeMs);
    setPositionMs(safeMs);
    latestPosMsRef.current = safeMs;
  }, []);

  const toggleFullscreen = useCallback(() => {
    const el = stageRef.current;
    if (!el) return;
    if (document.fullscreenElement) {
      void document.exitFullscreen().catch(() => undefined);
    } else {
      void el.requestFullscreen?.().catch(() => undefined);
    }
  }, []);

  // Keyboard shortcuts while player is mounted.
  useEffect(() => {
    const onKeyDown = (event: KeyboardEvent) => {
      if ((event.target as HTMLElement | null)?.closest('select,input,button')) return;
      switch (event.key) {
        case ' ':
        case 'k':
        case 'K':
          event.preventDefault();
          togglePlayPause();
          break;
        case 'ArrowLeft':
          event.preventDefault();
          seekByMs(-10_000);
          break;
        case 'ArrowRight':
          event.preventDefault();
          seekByMs(10_000);
          break;
        case 'm':
        case 'M':
          if (videoRef.current) {
            videoRef.current.muted = !videoRef.current.muted;
            setMuted(videoRef.current.muted);
          }
          break;
        case 'f':
        case 'F':
          toggleFullscreen();
          break;
        case 'Escape':
          handleExit();
          break;
      }
    };
    window.addEventListener('keydown', onKeyDown);
    return () => window.removeEventListener('keydown', onKeyDown);
  }, [togglePlayPause, seekByMs, toggleFullscreen, handleExit]);

  async function handleToggleWatched() {
    if (!item) return;
    try {
      const updated = await api.setWatched(item.id, !item.user_state.watched);
      setItem((prev) =>
        prev ? { ...prev, user_state: { ...prev.user_state, watched: updated.watched } } : prev,
      );
      onStateChanged();
      onNotify(updated.watched ? 'Marked as watched.' : 'Marked as unwatched.');
    } catch {
      onNotify('Unable to update watched status.');
    }
  }

  async function handleToggleFavorite() {
    if (!item) return;
    try {
      const updated = await api.setFavorite(item.id, !item.user_state.favorite);
      setItem((prev) =>
        prev ? { ...prev, user_state: { ...prev.user_state, favorite: updated.favorite } } : prev,
      );
      onStateChanged();
      onNotify(updated.favorite ? 'Added to favorites.' : 'Removed from favorites.');
    } catch {
      onNotify('Unable to update favorite status.');
    }
  }

  function handleAudioChange(nextIdx: number) {
    resumeTargetMsRef.current = latestPosMsRef.current;
    setSelectedAudioIdx(nextIdx);
  }

  function handleSubtitleChange(nextIdx: number) {
    setSelectedSubIdx(nextIdx);
    const track = session?.subtitle_tracks.find((t) => t.index === nextIdx);
    // Renegotiate if switching to a track without an external blob URL or leaving burn-in mode.
    if ((nextIdx >= 0 && track && !track.url) || session?.subtitle_delivery === 'burn_in') {
      resumeTargetMsRef.current = latestPosMsRef.current;
      setRenegotiateNonce((n) => n + 1);
    }
  }

  const activeMarker: MarkerDTO | undefined = session?.markers.find(
    (m) =>
      (m.kind === 'intro' || m.kind === 'recap' || m.kind === 'credits') &&
      positionMs >= m.start_ms &&
      positionMs < m.end_ms - 1000,
  );

  const effectiveDurationMs = Math.max(durationMs, session?.duration_ms ?? 0, 1);

  return (
    <div className="player-shell" ref={stageRef}>
      <header className="player-topbar">
        <div className="player-topbar__left">
          <button type="button" className="btn btn--ghost" onClick={handleExit}>
            <Icon name="back" size={18} />
            <span>Back</span>
          </button>
          <div className="player-title">
            <strong>{item?.title ?? `Item #${itemId}`}</strong>
            {session && (
              <span className="tier-pill">{formatTierLabel(session.tier)}</span>
            )}
          </div>
        </div>

        <div className="player-topbar__right">
          {item && (
            <>
              <button
                type="button"
                className={`btn btn--ghost btn--icon ${item.user_state.watched ? 'is-active' : ''}`}
                title={item.user_state.watched ? 'Watched' : 'Mark watched'}
                aria-label="Toggle watched"
                onClick={handleToggleWatched}
              >
                <Icon name="check" size={18} />
              </button>
              <button
                type="button"
                className={`btn btn--ghost btn--icon ${item.user_state.favorite ? 'is-active' : ''}`}
                title={item.user_state.favorite ? 'Favorited' : 'Favorite'}
                aria-label="Toggle favorite"
                onClick={handleToggleFavorite}
              >
                <Icon name={item.user_state.favorite ? 'heartFilled' : 'heart'} size={18} />
              </button>
            </>
          )}
        </div>
      </header>

      <div className="player-viewport">
        <video
          ref={videoRef}
          className="player-video"
          playsInline
          onClick={togglePlayPause}
          onPlay={() => setPaused(false)}
          onPause={() => {
            setPaused(true);
            if (session) {
              void api
                .reportProgress({
                  item_id: session.item_id,
                  asset_id: session.asset_id,
                  tier: session.tier,
                  position_ms: latestPosMsRef.current,
                  paused: true,
                })
                .catch(() => undefined);
            }
          }}
          onTimeUpdate={(e) => {
            const ms = secondsToMs(e.currentTarget.currentTime);
            latestPosMsRef.current = ms;
            setPositionMs(ms);
          }}
          onDurationChange={(e) => {
            if (Number.isFinite(e.currentTarget.duration) && e.currentTarget.duration > 0) {
              const dur = secondsToMs(e.currentTarget.duration);
              latestDurMsRef.current = dur;
              setDurationMs(dur);
            }
          }}
          onSeeked={(e) => {
            const ms = secondsToMs(e.currentTarget.currentTime);
            latestPosMsRef.current = ms;
            setPositionMs(ms);
            if (session) {
              void api
                .reportProgress({
                  item_id: session.item_id,
                  asset_id: session.asset_id,
                  tier: session.tier,
                  position_ms: ms,
                  paused: e.currentTarget.paused,
                })
                .catch(() => undefined);
            }
          }}
          onEnded={() => {
            setPaused(true);
            latestPosMsRef.current = latestDurMsRef.current;
            sendStopOnce();
          }}
        >
          {vttBlobUrl && (
            <track key={vttBlobUrl} kind="subtitles" src={vttBlobUrl} default label="Subtitles" />
          )}
        </video>

        <canvas ref={assCanvasRef} className="player-ass-canvas" aria-hidden="true" />

        {loading && (
          <div className="player-overlay">
            <div className="spinner" aria-label="Loading stream" />
            <p>Preparing stream…</p>
          </div>
        )}

        {error && (
          <div className="player-overlay">
            <p className="alert alert--error" role="alert">
              {error}
            </p>
            <div className="player-overlay__actions">
              <button
                type="button"
                className="btn btn--primary"
                onClick={() => {
                  resumeTargetMsRef.current = latestPosMsRef.current;
                  setRenegotiateNonce((n) => n + 1);
                }}
              >
                Retry
              </button>
              <button type="button" className="btn btn--ghost" onClick={handleExit}>
                Back
              </button>
            </div>
          </div>
        )}

        {activeMarker && (
          <button
            type="button"
            className="skip-marker-btn"
            onClick={() => seekToMs(activeMarker.end_ms)}
          >
            <Icon name="skipForward" size={16} />
            <span>
              Skip {activeMarker.title || (activeMarker.kind === 'credits' ? 'Credits' : 'Intro')}
            </span>
          </button>
        )}
      </div>

      <footer className="player-controls">
        <div className="player-scrubber">
          <span className="player-time">{formatTimestampMs(positionMs)}</span>
          <input
            type="range"
            min={0}
            max={effectiveDurationMs}
            step={1000}
            value={Math.min(positionMs, effectiveDurationMs)}
            aria-label="Seek position"
            onChange={(e) => seekToMs(Number(e.target.value))}
          />
          <span className="player-time">{formatTimestampMs(durationMs || session?.duration_ms)}</span>
        </div>

        <div className="player-bar">
          <div className="player-bar__group">
            <button
              type="button"
              className="btn btn--primary btn--icon"
              aria-label={paused ? 'Play' : 'Pause'}
              onClick={togglePlayPause}
            >
              <Icon name={paused ? 'play' : 'pause'} size={18} />
            </button>

            <button
              type="button"
              className="btn btn--ghost"
              onClick={() => seekByMs(-10_000)}
            >
              -10s
            </button>
            <button
              type="button"
              className="btn btn--ghost"
              onClick={() => seekByMs(10_000)}
            >
              +10s
            </button>

            <button
              type="button"
              className="btn btn--ghost btn--icon"
              aria-label={muted ? 'Unmute' : 'Mute'}
              onClick={() => {
                if (!videoRef.current) return;
                videoRef.current.muted = !videoRef.current.muted;
                setMuted(videoRef.current.muted);
              }}
            >
              <Icon name={muted || volume === 0 ? 'mute' : 'volume'} size={18} />
            </button>

            <input
              type="range"
              className="volume-slider"
              min={0}
              max={1}
              step={0.05}
              value={muted ? 0 : volume}
              aria-label="Volume"
              onChange={(e) => {
                const next = Number(e.target.value);
                setVolume(next);
                if (videoRef.current) {
                  videoRef.current.volume = next;
                  videoRef.current.muted = next === 0;
                  setMuted(next === 0);
                }
              }}
            />
          </div>

          <div className="player-bar__group">
            {session && session.audio_tracks.length > 0 && (
              <label className="track-picker">
                <Icon name="audio" size={16} />
                <select
                  aria-label="Audio track"
                  value={selectedAudioIdx ?? session.selected_audio_idx}
                  onChange={(e) => handleAudioChange(Number(e.target.value))}
                >
                  {session.audio_tracks.map((track) => (
                    <option key={track.index} value={track.index}>
                      {[
                        track.title || track.language?.toUpperCase() || `Track ${track.index}`,
                        track.codec.toUpperCase(),
                        track.channels ? `${track.channels}ch` : '',
                      ]
                        .filter(Boolean)
                        .join(' · ')}
                    </option>
                  ))}
                </select>
              </label>
            )}

            {session && session.subtitle_tracks.length > 0 && (
              <label className="track-picker">
                <Icon name="subtitles" size={16} />
                <select
                  aria-label="Subtitle track"
                  value={selectedSubIdx}
                  onChange={(e) => handleSubtitleChange(Number(e.target.value))}
                >
                  <option value={-1}>Subtitles Off</option>
                  {session.subtitle_tracks.map((track) => (
                    <option key={track.index} value={track.index}>
                      {formatSubtitleLabel(track)}
                    </option>
                  ))}
                </select>
              </label>
            )}

            <button
              type="button"
              className="btn btn--ghost btn--icon"
              aria-label="Toggle fullscreen"
              onClick={toggleFullscreen}
            >
              <Icon name="fullscreen" size={18} />
            </button>
          </div>
        </div>
      </footer>
    </div>
  );
}
