package collections

import (
	"errors"
	"strings"
	"time"
)

var (
	// ErrNotFound indicates the requested collection does not exist.
	ErrNotFound = errors.New("collections: not found")
	// ErrForbidden indicates the actor lacks permission for the requested action.
	ErrForbidden = errors.New("collections: forbidden")
	// ErrInvalidInput indicates malformed or out-of-range parameters.
	ErrInvalidInput = errors.New("collections: invalid input")
	// ErrConflict indicates a uniqueness or state conflict.
	ErrConflict = errors.New("collections: conflict")
)

// Kind identifies whether a collection is a curated boxset or an ordered playlist.
type Kind string

const (
	KindBoxSet   Kind = "boxset"
	KindPlaylist Kind = "playlist"
)

// Valid reports whether k is a supported collection kind.
func (k Kind) Valid() bool {
	return k == KindBoxSet || k == KindPlaylist
}

// Visibility governs who can discover and read a collection.
type Visibility string

const (
	VisibilityPrivate Visibility = "private"
	VisibilityShared  Visibility = "shared"
	VisibilityPublic  Visibility = "public"
)

// Valid reports whether v is a supported visibility level.
func (v Visibility) Valid() bool {
	return v == VisibilityPrivate || v == VisibilityShared || v == VisibilityPublic
}

// Actor identifies the authenticated caller for ACL enforcement.
type Actor struct {
	UserID  int64
	IsAdmin bool
}

// Collection represents one row in the normalized collections table.
type Collection struct {
	ID            int64      `json:"id"`
	Kind          Kind       `json:"kind"`
	OwnerUserID   int64      `json:"owner_user_id"`
	Visibility    Visibility `json:"visibility"`
	Title         string     `json:"title"`
	SortTitle     string     `json:"sort_title"`
	Overview      string     `json:"overview,omitempty"`
	PosterBlobKey string     `json:"poster_blob_key,omitempty"`
	PosterURL     string     `json:"poster_url,omitempty"`
	ItemCount     int        `json:"item_count"`
	CanEdit       bool       `json:"can_edit"`
	CreatedAt     time.Time  `json:"created_at"`
	UpdatedAt     time.Time  `json:"updated_at"`
}

// Entry represents one ordered item reference in collection_entries.
type Entry struct {
	CollectionID int64     `json:"collection_id,omitempty"`
	ItemID       int64     `json:"item_id"`
	Position     int       `json:"position"`
	AddedAt      time.Time `json:"added_at"`
}

// Share represents a per-user ACL grant in collection_shares.
type Share struct {
	CollectionID int64 `json:"collection_id,omitempty"`
	UserID       int64 `json:"user_id"`
	CanEdit      bool  `json:"can_edit"`
}

// CollectionDetail bundles a Collection with its ordered Entries and Shares.
type CollectionDetail struct {
	Collection
	Entries []Entry `json:"entries"`
	Shares  []Share `json:"shares,omitempty"`
}

// CreateInput defines fields for creating a new collection or playlist.
type CreateInput struct {
	Kind          Kind       `json:"kind"`
	Visibility    Visibility `json:"visibility,omitempty"`
	Title         string     `json:"title"`
	SortTitle     string     `json:"sort_title,omitempty"`
	Overview      string     `json:"overview,omitempty"`
	PosterBlobKey string     `json:"poster_blob_key,omitempty"`
	ItemIDs       []int64    `json:"item_ids,omitempty"`
}

// UpdateInput defines partial mutable fields for updating a collection.
type UpdateInput struct {
	Title         *string     `json:"title,omitempty"`
	SortTitle     *string     `json:"sort_title,omitempty"`
	Overview      *string     `json:"overview,omitempty"`
	Visibility    *Visibility `json:"visibility,omitempty"`
	PosterBlobKey *string     `json:"poster_blob_key,omitempty"`
}

// ListFilter filters accessible collections returned by Service.List.
type ListFilter struct {
	Kind   Kind
	Limit  int
	Offset int
}

const (
	defaultListLimit = 50
	maxListLimit     = 500
)

func normalizeSortTitle(title, sortTitle string) string {
	s := strings.TrimSpace(sortTitle)
	if s != "" {
		return s
	}
	return strings.ToLower(strings.TrimSpace(title))
}

func dedupPositiveItemIDs(ids []int64) ([]int64, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	seen := make(map[int64]struct{}, len(ids))
	out := make([]int64, 0, len(ids))
	for _, id := range ids {
		if id <= 0 {
			return nil, ErrInvalidInput
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out, nil
}

func canManage(actor Actor, col Collection) bool {
	if actor.IsAdmin {
		return true
	}
	return actor.UserID > 0 && col.OwnerUserID > 0 && col.OwnerUserID == actor.UserID
}

func canEdit(actor Actor, col Collection, shares []Share) bool {
	if canManage(actor, col) {
		return true
	}
	if actor.UserID <= 0 {
		return false
	}
	for _, s := range shares {
		if s.UserID == actor.UserID && s.CanEdit {
			return true
		}
	}
	return false
}

func canRead(actor Actor, col Collection, shares []Share) bool {
	if canManage(actor, col) {
		return true
	}
	if col.Visibility == VisibilityPublic {
		return true
	}
	if actor.UserID <= 0 {
		return false
	}
	for _, s := range shares {
		if s.UserID == actor.UserID {
			return true
		}
	}
	return false
}

func filterSharesForActor(actor Actor, col Collection, shares []Share) []Share {
	if len(shares) == 0 {
		return nil
	}
	if canManage(actor, col) {
		cp := make([]Share, len(shares))
		copy(cp, shares)
		return cp
	}
	if actor.UserID <= 0 {
		return nil
	}
	for _, s := range shares {
		if s.UserID == actor.UserID {
			return []Share{s}
		}
	}
	return nil
}
