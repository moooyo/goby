package library

import (
	"encoding/json"
	"slices"
	"time"

	"github.com/moooyo/goby/internal/identity"
)

const hlsVerifyHotCacheLimit = 4096

type hlsVerifyHotKey struct {
	userID        string
	authSessionID string
	deviceID      string
	localPeer     bool
	playID        string
	itemID        string
	sourceID      string
}

type hlsVerifyHotEntry struct {
	authEpoch          int64
	catalogEpoch       int64
	principal          identity.Principal
	policy             identity.ManagedPolicy
	hasAccessSchedules bool
	play               PlaySession
	snapshot           indexedMediaSource
}

type hlsVerifyHotCache struct {
	cache boundedCache[hlsVerifyHotKey, *hlsVerifyHotEntry]
}

func (c *hlsVerifyHotCache) get(key hlsVerifyHotKey) (*hlsVerifyHotEntry, bool) {
	return c.cache.get(key)
}

func (c *hlsVerifyHotCache) put(key hlsVerifyHotKey, entry *hlsVerifyHotEntry) {
	c.cache.put(hlsVerifyHotCacheLimit, key, entry)
}

func (c *hlsVerifyHotCache) delete(key hlsVerifyHotKey) {
	c.cache.delete(key)
}

func (c *hlsVerifyHotCache) clear() {
	c.cache.clear()
}

type playbackAuthEpochCapture struct {
	enabled       bool
	preAuth       int64
	preCat        int64
	preClean      bool
	postAuth      int64
	postCat       int64
	cleanSnapshot bool
}

func (c playbackAuthEpochCapture) stable() bool {
	return c.enabled && c.preClean && c.cleanSnapshot &&
		c.preAuth > 0 && c.preAuth == c.postAuth &&
		c.preCat > 0 && c.preCat == c.postCat
}

func clonePlaybackPrincipal(src identity.Principal, peerIP string) identity.Principal {
	out := src
	out.PeerIP = peerIP
	if len(src.User.Policy) != 0 {
		out.User.Policy = json.RawMessage(slices.Clone([]byte(src.User.Policy)))
	}
	if len(src.User.Configuration) != 0 {
		out.User.Configuration = json.RawMessage(slices.Clone([]byte(src.User.Configuration)))
	}
	return out
}

func clonePtr[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func clonePlaySession(src PlaySession) PlaySession {
	out := src
	out.StartedAt = clonePtr(src.StartedAt)
	out.StoppedAt = clonePtr(src.StoppedAt)
	out.PlayerState = PlayerState{
		CanSeek:             clonePtr(src.PlayerState.CanSeek),
		IsMuted:             clonePtr(src.PlayerState.IsMuted),
		VolumeLevel:         clonePtr(src.PlayerState.VolumeLevel),
		AudioStreamIndex:    clonePtr(src.PlayerState.AudioStreamIndex),
		SubtitleStreamIndex: clonePtr(src.PlayerState.SubtitleStreamIndex),
		PlayMethod:          clonePtr(src.PlayerState.PlayMethod),
		RepeatMode:          clonePtr(src.PlayerState.RepeatMode),
		PlaybackRate:        clonePtr(src.PlayerState.PlaybackRate),
		Shuffle:             clonePtr(src.PlayerState.Shuffle),
		SubtitleOffset:      clonePtr(src.PlayerState.SubtitleOffset),
	}
	return out
}

func (e *hlsVerifyHotEntry) validLocallyAt(now time.Time) bool {
	if e == nil || e.principal.ExpiresAt.IsZero() {
		return false
	}
	if !now.Add(time.Second).Before(e.principal.ExpiresAt) || !now.Add(time.Second).Before(e.play.ExpiresAt) {
		return false
	}
	if e.hasAccessSchedules {
		if !e.policy.AllowsAccessAt(now) || !e.policy.AllowsAccessAt(now.Add(time.Second)) || !e.policy.AllowsAccessAt(now.Add(-time.Second)) {
			return false
		}
	}
	return true
}
