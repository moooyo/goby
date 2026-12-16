package search

import (
	"encoding/binary"
	"errors"
	"log/slog"
	"time"
)

const (
	// SchemaVersion identifies the search document/query contract version.
	SchemaVersion = 6

	defaultSearchLimit = 25
	maxSearchLimit     = 200
)

// ErrUnavailable is returned when the search engine has not been started or has been closed.
var ErrUnavailable = errors.New("search: engine unavailable")

// Config configures the in-process pure-Go memory-resident search engine.
// Legacy subprocess fields are retained for caller compatibility and ignored.
type Config struct {
	BinPath           string
	IndexDir          string
	WriterHeapMB      int
	WriterIdleTimeout time.Duration
	ReadThreads       int
	StartupTimeout    time.Duration
	RestartMinBackoff time.Duration
	RestartMaxBackoff time.Duration
	HealthyResetAfter time.Duration
	OnRestart         func()
	Logger            *slog.Logger
}

// Document is the lean full-text search + RBAC document indexed in memory.
type Document struct {
	ItemID         int64    `json:"item_id"`
	LibraryID      int64    `json:"library_id"`
	Kind           string   `json:"kind"`
	Title          string   `json:"title"`
	OriginalTitle  string   `json:"original_title,omitempty"`
	ParentalRating int16    `json:"parental_rating,omitempty"`
	Genres         []string `json:"genres,omitempty"`
	Tags           []string `json:"tags,omitempty"`
	EntityNames    []string `json:"entity_names,omitempty"`
}

// AccessFilter encodes static RBAC clauses evaluated natively inside the search engine.
type AccessFilter struct {
	AllLibraries      bool     `json:"all_libraries,omitempty"`
	AllowedLibraryIDs []int64  `json:"allowed_library_ids,omitempty"`
	MaxParentalRating *int16   `json:"max_parental_rating,omitempty"`
	BlockedTags       []string `json:"blocked_tags,omitempty"`
}

// SearchQuery requests full-text / CJK bigram / prefix search.
type SearchQuery struct {
	Q      string       `json:"q"`
	Access AccessFilter `json:"access"`
	Kinds  []string     `json:"kinds,omitempty"`
	Limit  int          `json:"limit,omitempty"`
}

// SearchRequest is an alias for SearchQuery.
type SearchRequest = SearchQuery

// SearchHit pairs a ranked item ID with its BM25 score.
type SearchHit struct {
	ItemID int64
	Score  float64
}

// SearchResult holds ranked search hits.
type SearchResult struct {
	Hits []SearchHit
}

// Stats reports live in-memory index counts and watermark metadata.
type Stats struct {
	SchemaVersion   uint32
	DocCount        uint64
	SegmentCount    int
	LastIndexedAtMS int64
	Ready           bool
}

func appendBool(dst []byte, v bool) []byte {
	if v {
		return append(dst, 1)
	}
	return append(dst, 0)
}

func appendStr(dst []byte, s string) []byte {
	dst = binary.LittleEndian.AppendUint32(dst, uint32(len(s)))
	return append(dst, s...)
}

func appendStrSlice(dst []byte, ss []string) []byte {
	dst = binary.LittleEndian.AppendUint32(dst, uint32(len(ss)))
	for _, s := range ss {
		dst = appendStr(dst, s)
	}
	return dst
}

func appendInt64Slice(dst []byte, vals []int64) []byte {
	dst = binary.LittleEndian.AppendUint32(dst, uint32(len(vals)))
	for _, v := range vals {
		dst = binary.LittleEndian.AppendUint64(dst, uint64(v))
	}
	return dst
}

// encodeSearchQuery serializes q into its canonical binary representation used
// as the singleflight coalescing key so every query & RBAC filter field stays exact.
func encodeSearchQuery(dst []byte, q SearchQuery) []byte {
	dst = appendStr(dst, q.Q)
	dst = appendBool(dst, q.Access.AllLibraries)
	if q.Access.MaxParentalRating != nil {
		dst = append(dst, 1)
		dst = binary.LittleEndian.AppendUint16(dst, uint16(*q.Access.MaxParentalRating))
	} else {
		dst = append(dst, 0)
	}
	dst = appendInt64Slice(dst, q.Access.AllowedLibraryIDs)
	dst = appendStrSlice(dst, q.Access.BlockedTags)
	dst = appendStrSlice(dst, q.Kinds)
	limit := q.Limit
	if limit < 0 {
		limit = 0
	}
	dst = binary.LittleEndian.AppendUint32(dst, uint32(limit))
	return dst
}
