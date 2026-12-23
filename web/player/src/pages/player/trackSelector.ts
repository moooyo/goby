import type { PlaybackSessionResponse } from '../../lib/api.ts';
import {
  resolveInitialSubtitlePreference,
  resolveRequestedSubIdx,
} from '../../lib/playbackHelpers.ts';
import { matchPreferredTrackIndex, type UserPlaybackPrefs } from '../../lib/preferences.ts';
import {
  resolveSubtitleSwitchAction,
  type QualityCap,
  type QualityOption,
} from '../../lib/quality.ts';
import {
  matchRememberedAudioTrack,
  matchRememberedSubtitleTrack,
} from '../../lib/trackMemory.ts';
import { formatAudioOptionParts } from './playerLabels.ts';
import type {
  AudioTrackSwitchResult,
  MutableStatePatch,
  NativePlayerHandle,
  PlayerControllerDeps,
  PlayerMediaTarget,
  PlayerState,
  QualitySwitchResult,
  SubtitleTrackSwitchResult,
} from './playerState.ts';

export interface InitialTrackResolution {
  readonly resolvedAudioIdx: number | undefined;
  readonly nextSubIdx: number;
  readonly negotiatedAudioIdx: number | undefined;
  readonly needsRenegotiation: boolean;
}

/**
 * Manages audio, subtitle, and quality track selection, per-item/series track
 * memory persistence, and zero-RTT hot-switch vs. renegotiation decisions.
 */
export class TrackSelector {
  private readonly deps: PlayerControllerDeps;

  private prefTracksApplied = false;
  private seriesMemoryApplied = false;
  private subPreferenceTouched = false;
  private userAudioTouched = false;
  private userSubTouched = false;
  private pendingInitialAudioTrackIdx: number | undefined = undefined;

  constructor(deps: PlayerControllerDeps) {
    this.deps = deps;
  }

  resetForMediaLoad(initial?: PlayerMediaTarget['initialPlayback']): void {
    this.prefTracksApplied = false;
    this.seriesMemoryApplied = false;
    this.userAudioTouched = initial?.audioIndex !== undefined;
    this.userSubTouched = initial?.subtitleIndex !== undefined;
    this.subPreferenceTouched = this.userSubTouched;
    this.pendingInitialAudioTrackIdx = undefined;
  }

  consumePendingInitialAudioTrackIdx(
    epoch: number,
    currentSessionEpoch: number,
  ): number | undefined {
    if (epoch !== currentSessionEpoch) {
      return undefined;
    }
    const idx = this.pendingInitialAudioTrackIdx;
    this.pendingInitialAudioTrackIdx = undefined;
    return idx;
  }

  resolveNegotiationTrackHints(params: {
    target: PlayerMediaTarget;
    state: PlayerState;
    prefs: UserPlaybackPrefs;
  }): {
    preferredSubIdx: number | undefined;
    requireSubtitle: boolean;
    preferredAudioLang: string | undefined;
    preferredSubLang: string | undefined;
    preferredSubDisabled: boolean | undefined;
  } {
    const { target, state, prefs } = params;
    const preferredSubIdx = resolveRequestedSubIdx({
      selectedSubIdx: state.selectedSubIdx,
      subPreferenceTouched: this.subPreferenceTouched,
      preferredSubLang: prefs.preferred_sub_lang,
    });
    const requireSubtitle =
      this.userSubTouched && preferredSubIdx !== undefined && preferredSubIdx >= 0;

    const knownSeriesId = state.item?.series_id ?? target.seriesId;
    const remembered = this.deps.loadTrackMemory(target.itemId, knownSeriesId);

    const preferredAudioLang =
      state.negotiatedAudioIdx === undefined
        ? remembered?.audio?.language?.trim() || prefs.preferred_audio_lang.trim() || undefined
        : undefined;

    let preferredSubLang: string | undefined;
    let preferredSubDisabled: boolean | undefined;
    if (preferredSubIdx === undefined) {
      if (
        remembered?.subtitle?.off === true ||
        prefs.preferred_sub_lang.trim().toLowerCase() === 'off'
      ) {
        preferredSubDisabled = true;
      } else {
        preferredSubLang =
          remembered?.subtitle?.language?.trim() || prefs.preferred_sub_lang.trim() || undefined;
      }
    }

    return {
      preferredSubIdx,
      requireSubtitle,
      preferredAudioLang,
      preferredSubLang,
      preferredSubDisabled,
    };
  }

  selectAudioTrack(params: {
    nextIdx: number;
    state: PlayerState;
    activeNative: NativePlayerHandle | null;
  }): {
    result: AudioTrackSwitchResult;
    patch: MutableStatePatch;
    needsRenegotiate: boolean;
  } {
    const { nextIdx, state, activeNative } = params;
    this.userAudioTouched = true;
    const track = state.session?.audio_tracks.find((t) => t.index === nextIdx);
    const label = track ? formatAudioOptionParts(track).title : `音轨 ${nextIdx}`;

    if (track && state.target) {
      this.deps.saveTrackMemory({
        itemId: state.target.itemId,
        seriesId: state.item?.series_id,
        audio: {
          language: track.language,
          title: track.title,
          codec: track.codec,
          channels: track.channels,
        },
      });
    }

    if (activeNative && activeNative.selectAudioTrack(nextIdx)) {
      return {
        result: { mode: 'hot_switch', label },
        patch: { selectedAudioIdx: nextIdx },
        needsRenegotiate: false,
      };
    }

    return {
      result: { mode: 'renegotiate', label },
      patch: {
        selectedAudioIdx: nextIdx,
        negotiatedAudioIdx: nextIdx,
      },
      needsRenegotiate: true,
    };
  }

  selectSubtitleTrack(params: {
    nextIdx: number;
    state: PlayerState;
  }): {
    result: SubtitleTrackSwitchResult;
    patch: MutableStatePatch;
    needsRenegotiate: boolean;
  } {
    const { nextIdx, state } = params;
    this.subPreferenceTouched = true;
    this.userSubTouched = true;

    const patch: MutableStatePatch = { selectedSubIdx: nextIdx };
    if (nextIdx >= 0 && nextIdx === state.secondarySubIdx) {
      patch.secondarySubIdx = -1;
    }

    if (state.target) {
      if (nextIdx < 0) {
        this.deps.saveTrackMemory({
          itemId: state.target.itemId,
          seriesId: state.item?.series_id,
          subtitle: { off: true },
        });
      } else {
        const chosen = state.session?.subtitle_tracks.find((t) => t.index === nextIdx);
        if (chosen) {
          this.deps.saveTrackMemory({
            itemId: state.target.itemId,
            seriesId: state.item?.series_id,
            subtitle: {
              off: false,
              language: chosen.language,
              title: chosen.title,
              is_forced: chosen.is_forced,
              codec: chosen.codec,
            },
          });
        }
      }
    }

    const subCaps = this.deps.detectSubtitleCaps();
    const decision = resolveSubtitleSwitchAction({
      nextIdx,
      session: state.session,
      clientAssEnabled: subCaps.ass,
      clientPgsEnabled: subCaps.pgs,
      clientVobSubEnabled: subCaps.vobsub,
    });

    if (decision.mode === 'renegotiate' && state.target) {
      return {
        result: { mode: 'renegotiate', reason: decision.reason },
        patch,
        needsRenegotiate: true,
      };
    }

    return {
      result: { mode: 'client', reason: decision.reason },
      patch,
      needsRenegotiate: false,
    };
  }

  selectQualityCap(cap: QualityCap | null): { patch: MutableStatePatch } {
    const nextId = cap ? cap.id : 'auto';
    if (nextId === 'auto' || nextId.startsWith('rung:')) {
      this.deps.saveLocalPrefs({ qualityCap: nextId });
    }
    return {
      patch: {
        qualityCap: cap,
        selectedQualityId: nextId,
      },
    };
  }

  selectQualityOption(params: {
    opt: QualityOption;
    state: PlayerState;
    activeNative: NativePlayerHandle | null;
  }): {
    result: QualitySwitchResult;
    patch: MutableStatePatch;
    needsRenegotiate: boolean;
  } {
    const { opt, state, activeNative } = params;

    if (opt.id === 'auto') {
      this.deps.saveLocalPrefs({ qualityCap: 'auto' });
      if (state.qualityCap !== null) {
        return {
          result: { mode: 'renegotiate', label: '自动' },
          patch: {
            selectedQualityId: 'auto',
            qualityCap: null,
          },
          needsRenegotiate: true,
        };
      }
      activeNative?.selectVideoVariant('auto');
      return {
        result: { mode: 'instant', label: '自动' },
        patch: { selectedQualityId: 'auto' },
        needsRenegotiate: false,
      };
    }

    if (opt.id.startsWith('rung:')) {
      this.deps.saveLocalPrefs({ qualityCap: opt.id });
    }

    if (opt.hlsLevelIndex !== undefined && activeNative) {
      if (activeNative.selectVideoVariant(opt.hlsLevelIndex)) {
        return {
          result: { mode: 'instant', label: opt.label },
          patch: {
            activeHlsLevelIdx: opt.hlsLevelIndex,
            selectedQualityId: opt.id,
          },
          needsRenegotiate: false,
        };
      }
    }

    return {
      result: { mode: 'renegotiate', label: opt.label },
      patch: {
        selectedQualityId: opt.id,
        qualityCap: {
          id: opt.id,
          width: opt.width ?? 0,
          height: opt.height ?? 0,
          bitrateBps: opt.bitrateBps ?? 0,
        },
      },
      needsRenegotiate: true,
    };
  }

  resolveInitialTracksForSession(params: {
    resp: PlaybackSessionResponse;
    target: PlayerMediaTarget;
    state: PlayerState;
    prefs: UserPlaybackPrefs;
  }): InitialTrackResolution {
    const { resp, target, state, prefs } = params;
    let preferredHotAudioIdx: number | undefined;
    let prefAudioNeedsRenegotiation = false;
    let subNeedsRenegotiation = false;
    let resolvedAudioIdx =
      state.selectedAudioIdx === undefined && resp.selected_audio_idx >= 0
        ? resp.selected_audio_idx
        : state.selectedAudioIdx;
    let nextSubIdx = state.selectedSubIdx;

    if (!this.prefTracksApplied) {
      this.prefTracksApplied = true;
      const knownSeriesId = state.item?.series_id ?? target.seriesId;
      if (knownSeriesId) {
        this.seriesMemoryApplied = true;
      }
      const remembered = this.deps.loadTrackMemory(target.itemId, knownSeriesId);
      const prefAudio = this.userAudioTouched ? undefined :
        matchRememberedAudioTrack(resp.audio_tracks, remembered?.audio) ??
        matchPreferredTrackIndex(resp.audio_tracks, prefs.preferred_audio_lang);
      if (prefAudio !== undefined && prefAudio !== resp.selected_audio_idx) {
        resolvedAudioIdx = prefAudio;
        const mseEngine = this.deps.detectMseEngine(resp.native_stream);
        const hotAudio = mseEngine
          ? resp.native_stream?.audio_tracks?.find(
              (a) =>
                a.index === prefAudio &&
                mseEngine.ctor.isTypeSupported(`audio/mp4; codecs="${a.codec}"`),
            )
          : undefined;
        if (hotAudio) {
          preferredHotAudioIdx = prefAudio;
        } else {
          prefAudioNeedsRenegotiation = true;
        }
      }

      if (!this.subPreferenceTouched) {
        const subCaps = this.deps.detectSubtitleCaps();
        const rememberedSub = matchRememberedSubtitleTrack(
          resp.subtitle_tracks,
          remembered?.subtitle,
        );
        if (rememberedSub !== undefined) {
          this.subPreferenceTouched = true;
          nextSubIdx = rememberedSub;
          const switchDecision = resolveSubtitleSwitchAction({
            nextIdx: rememberedSub,
            session: resp,
            clientAssEnabled: subCaps.ass,
            clientPgsEnabled: subCaps.pgs,
            clientVobSubEnabled: subCaps.vobsub,
          });
          if (switchDecision.mode === 'renegotiate') {
            subNeedsRenegotiation = true;
          }
        } else {
          const subDecision = resolveInitialSubtitlePreference({
            session: resp,
            preferredSubLang: prefs.preferred_sub_lang,
            currentSelectedSubIdx: nextSubIdx,
            clientAssEnabled: subCaps.ass,
            clientPgsEnabled: subCaps.pgs,
            clientVobSubEnabled: subCaps.vobsub,
          });
          if (subDecision.markTouched) {
            this.subPreferenceTouched = true;
          }
          nextSubIdx = subDecision.nextSubIdx;
          if (subDecision.shouldRenegotiate) {
            subNeedsRenegotiation = true;
          }
        }
      }
    } else if (!this.subPreferenceTouched && resp.selected_sub_idx >= 0 && nextSubIdx < 0) {
      nextSubIdx = resp.selected_sub_idx;
    }

    const needsRenegotiation = prefAudioNeedsRenegotiation || subNeedsRenegotiation;
    if (!needsRenegotiation) {
      this.pendingInitialAudioTrackIdx = preferredHotAudioIdx;
    }

    return {
      resolvedAudioIdx,
      nextSubIdx,
      negotiatedAudioIdx: prefAudioNeedsRenegotiation
        ? resolvedAudioIdx
        : state.negotiatedAudioIdx,
      needsRenegotiation,
    };
  }

  resolveSeriesTrackMemory(params: {
    state: PlayerState;
    activeNative: NativePlayerHandle | null;
  }): {
    patch: MutableStatePatch;
    needsRenegotiate: boolean;
  } {
    const { state, activeNative } = params;
    const target = state.target;
    const seriesId = state.item?.series_id;
    const session = state.session;
    if (
      !target ||
      !seriesId ||
      !session ||
      session.item_id !== target.itemId ||
      this.seriesMemoryApplied
    ) {
      return { patch: {}, needsRenegotiate: false };
    }
    this.seriesMemoryApplied = true;
    const remembered = this.deps.loadTrackMemory(target.itemId, seriesId);
    if (!remembered) {
      return { patch: {}, needsRenegotiate: false };
    }

    const patch: MutableStatePatch = {};
    let needsRenegotiate = false;

    if (!this.userAudioTouched && remembered.audio) {
      const memAudio = matchRememberedAudioTrack(session.audio_tracks, remembered.audio);
      const currentAudio = state.selectedAudioIdx ?? session.selected_audio_idx;
      if (memAudio !== undefined && memAudio !== currentAudio) {
        patch.selectedAudioIdx = memAudio;
        const hotSwitched = activeNative ? activeNative.selectAudioTrack(memAudio) : false;
        if (!hotSwitched) {
          patch.negotiatedAudioIdx = memAudio;
          needsRenegotiate = true;
        }
      }
    }

    if (!this.userSubTouched && remembered.subtitle) {
      const memSub = matchRememberedSubtitleTrack(session.subtitle_tracks, remembered.subtitle);
      if (memSub !== undefined && memSub !== state.selectedSubIdx) {
        this.subPreferenceTouched = true;
        patch.selectedSubIdx = memSub;
        const subCaps = this.deps.detectSubtitleCaps();
        const switchDecision = resolveSubtitleSwitchAction({
          nextIdx: memSub,
          session,
          clientAssEnabled: subCaps.ass,
          clientPgsEnabled: subCaps.pgs,
          clientVobSubEnabled: subCaps.vobsub,
        });
        if (switchDecision.mode === 'renegotiate') {
          needsRenegotiate = true;
        }
      }
    }

    return { patch, needsRenegotiate };
  }
}
