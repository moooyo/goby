// Package catalogindex provides a pure, lock-free-read in-memory CQRS read-model
// projection and CJK/ASCII search engine for Goby's catalog and per-user playback
// views (Latest, NextUp, Resume, UnplayedCounts, and Search), along with the
// PostgreSQL LISTEN/NOTIFY invalidation event envelope for multi-replica fan-out.
package catalogindex

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

const (
	// DefaultMaxTrackedUsers bounds the per-user state cache so memory stays
	// predictable even under deployments with tens of thousands of accounts.
	DefaultMaxTrackedUsers = 4096

	// InvalidationVersionV1 is the wire schema version for InvalidationEvent.
	InvalidationVersionV1 = 1

	// MaxNotifyPayloadBytes matches PostgreSQL's hard 8,000-byte NOTIFY payload limit.
	MaxNotifyPayloadBytes = 8000

	InvalidationKindCatalogDelta  = "catalog_delta"
	InvalidationKindUserDataDelta = "userdata_delta"
	InvalidationKindEpochBump     = "epoch_bump"
	InvalidationKindFullRebuild   = "full_rebuild"
)

var (
	// ErrInvalidInvalidationEvent indicates a malformed or incomplete InvalidationEvent.
	ErrInvalidInvalidationEvent = errors.New("catalogindex: invalid invalidation event")

	// ErrNotifyPayloadTooLarge indicates an encoded InvalidationEvent exceeds
	// PostgreSQL's 8,000-byte LISTEN/NOTIFY payload limit.
	ErrNotifyPayloadTooLarge = errors.New("catalogindex: notify payload exceeds 8000-byte limit")
)

// Options configures a new Engine instance.
type Options struct {
	// MaxTrackedUsers caps how many users' playback states are retained in memory
	// simultaneously via Clock eviction. Non-positive values use DefaultMaxTrackedUsers.
	MaxTrackedUsers int
}

// ItemRecord is a compact flat read-model projection of a catalog item.
type ItemRecord struct {
	ID            string
	LibraryID     string
	ParentID      string
	SeriesID      string
	SeasonID      string
	Type          string
	Name          string
	OriginalTitle string
	SortName      string
	SortFold      string
	CreatedAtUnix int64
	PremiereYear  int
	SeasonNumber  int
	EpisodeNumber int
	RunTimeTicks  int64
	Genres        []string
	IsFolder      bool
	Hidden        bool
	Playable      bool
}

func cloneItemRecord(src ItemRecord) ItemRecord {
	dst := src
	if len(src.Genres) > 0 {
		dst.Genres = slices.Clone(src.Genres)
	} else {
		dst.Genres = nil
	}
	return dst
}

// UserItemState captures one user's playback and favorite state for a single item.
type UserItemState struct {
	ItemID                string
	Played                bool
	Favorite              bool
	PlaybackPositionTicks int64
	PlayCount             int
	LastPlayedUnix        int64
}

func (s UserItemState) hasWatchHistory() bool {
	return s.Played || s.PlaybackPositionTicks > 0 || s.PlayCount > 0 || s.LastPlayedUnix > 0
}

func (s UserItemState) isEmpty() bool {
	return !s.Played && !s.Favorite && s.PlaybackPositionTicks <= 0 && s.PlayCount <= 0 && s.LastPlayedUnix <= 0
}

// CatalogDelta describes an incremental batch of catalog item mutations.
type CatalogDelta struct {
	Upserts []ItemRecord
	Deletes []string
	Epoch   uint64
}

// UserDataDelta describes an incremental batch of per-user item state changes.
type UserDataDelta struct {
	UserID  string
	Changes []UserItemState
	Epoch   uint64
}

// InvalidationEvent is the JSON wire envelope broadcast over PostgreSQL
// LISTEN/NOTIFY for multi-replica cache coherence.
type InvalidationEvent struct {
	Version       int      `json:"version"`
	Kind          string   `json:"kind"`
	Epoch         uint64   `json:"epoch"`
	CatalogIDs    []string `json:"catalog_ids,omitempty"`
	UserID        string   `json:"user_id,omitempty"`
	EmittedUnixMs int64    `json:"emitted_unix_ms"`
}

// Validate checks schema invariants and ensures the JSON encoding fits within
// PostgreSQL's 8,000-byte NOTIFY payload limit.
func (e InvalidationEvent) Validate() error {
	if err := e.validateFields(); err != nil {
		return err
	}
	raw, err := json.Marshal(e)
	if err != nil {
		return fmt.Errorf("%w: marshal: %v", ErrInvalidInvalidationEvent, err)
	}
	if len(raw) > MaxNotifyPayloadBytes {
		return fmt.Errorf("%w: %d bytes > %d", ErrNotifyPayloadTooLarge, len(raw), MaxNotifyPayloadBytes)
	}
	return nil
}

func (e InvalidationEvent) validateFields() error {
	if e.Version != InvalidationVersionV1 {
		return fmt.Errorf("%w: unsupported version %d", ErrInvalidInvalidationEvent, e.Version)
	}
	if e.EmittedUnixMs < 0 {
		return fmt.Errorf("%w: negative emitted_unix_ms %d", ErrInvalidInvalidationEvent, e.EmittedUnixMs)
	}
	switch e.Kind {
	case InvalidationKindCatalogDelta:
		if len(e.CatalogIDs) == 0 {
			return fmt.Errorf("%w: catalog_delta requires at least one catalog_id", ErrInvalidInvalidationEvent)
		}
		if e.UserID != "" {
			return fmt.Errorf("%w: catalog_delta must not set user_id", ErrInvalidInvalidationEvent)
		}
		for _, id := range e.CatalogIDs {
			if strings.TrimSpace(id) == "" {
				return fmt.Errorf("%w: catalog_delta contains empty catalog_id", ErrInvalidInvalidationEvent)
			}
		}
	case InvalidationKindUserDataDelta:
		if strings.TrimSpace(e.UserID) == "" {
			return fmt.Errorf("%w: userdata_delta requires user_id", ErrInvalidInvalidationEvent)
		}
		if len(e.CatalogIDs) > 0 {
			return fmt.Errorf("%w: userdata_delta must not set catalog_ids", ErrInvalidInvalidationEvent)
		}
	case InvalidationKindEpochBump, InvalidationKindFullRebuild:
		if len(e.CatalogIDs) > 0 || e.UserID != "" {
			return fmt.Errorf("%w: %s must not set catalog_ids or user_id", ErrInvalidInvalidationEvent, e.Kind)
		}
	default:
		return fmt.Errorf("%w: unknown kind %q", ErrInvalidInvalidationEvent, e.Kind)
	}
	return nil
}

// MarshalNotifyPayload validates and serializes the event into a compact JSON
// payload guaranteed to fit within PostgreSQL's 8,000-byte NOTIFY limit.
func (e InvalidationEvent) MarshalNotifyPayload() ([]byte, error) {
	if err := e.validateFields(); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(e)
	if err != nil {
		return nil, fmt.Errorf("%w: marshal: %v", ErrInvalidInvalidationEvent, err)
	}
	if len(raw) > MaxNotifyPayloadBytes {
		return nil, fmt.Errorf("%w: %d bytes > %d", ErrNotifyPayloadTooLarge, len(raw), MaxNotifyPayloadBytes)
	}
	return raw, nil
}

// UnmarshalNotifyPayload decodes and validates a PostgreSQL NOTIFY payload.
func UnmarshalNotifyPayload(raw []byte) (InvalidationEvent, error) {
	if len(raw) == 0 {
		return InvalidationEvent{}, fmt.Errorf("%w: empty payload", ErrInvalidInvalidationEvent)
	}
	if len(raw) > MaxNotifyPayloadBytes {
		return InvalidationEvent{}, fmt.Errorf("%w: %d bytes > %d", ErrNotifyPayloadTooLarge, len(raw), MaxNotifyPayloadBytes)
	}
	var ev InvalidationEvent
	if err := json.Unmarshal(raw, &ev); err != nil {
		return InvalidationEvent{}, fmt.Errorf("%w: %v", ErrInvalidInvalidationEvent, err)
	}
	if err := ev.validateFields(); err != nil {
		return InvalidationEvent{}, err
	}
	return ev, nil
}

// FallbackEpochBump degrades an oversized delta event into a minimal epoch_bump
// envelope that always fits comfortably inside PostgreSQL's NOTIFY limit.
func (e InvalidationEvent) FallbackEpochBump() InvalidationEvent {
	version := e.Version
	if version == 0 {
		version = InvalidationVersionV1
	}
	return InvalidationEvent{
		Version:       version,
		Kind:          InvalidationKindEpochBump,
		Epoch:         e.Epoch,
		EmittedUnixMs: e.EmittedUnixMs,
	}
}

// SearchQuery defines filter, ranking, and pagination inputs for Engine.Search.
type SearchQuery struct {
	UserID            string
	Query             string
	AllowedLibraryIDs []string
	IncludeTypes      []string
	ParentID          string
	Genre             string
	PlayedFilter      *bool
	IncludeHidden     bool
	Offset            int
	Limit             int
}

// SearchResult contains one paginated page of ranked items and the total match count.
type SearchResult struct {
	Items      []ItemRecord
	TotalCount int
}

// LatestQuery configures Engine.Latest.
type LatestQuery struct {
	UserID            string
	AllowedLibraryIDs []string
	LibraryID         string
	IncludeTypes      []string
	ExcludePlayed     bool
	GroupBySeries     bool
	IncludeHidden     bool
	Limit             int
}

// NextUpQuery configures Engine.NextUp.
type NextUpQuery struct {
	UserID            string
	AllowedLibraryIDs []string
	SeriesID          string
	IncludeHidden     bool
	Limit             int
}

// ResumeQuery configures Engine.Resume.
type ResumeQuery struct {
	UserID            string
	AllowedLibraryIDs []string
	IncludeTypes      []string
	IncludeHidden     bool
	Limit             int
}

// ResumeEntry pairs an in-progress catalog item with its playback cursor.
type ResumeEntry struct {
	Item                  ItemRecord
	PlaybackPositionTicks int64
	PlayCount             int
	LastPlayedUnix        int64
	Favorite              bool
}

// EngineStats summarizes the current in-memory index footprint and epoch.
type EngineStats struct {
	DocCount     int
	TrigramCount int
	TrackedUsers int
	CatalogEpoch uint64
}
