package search

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

const (
	// MaxFrameBytes bounds a single IPC frame exchanged with goby-search.
	MaxFrameBytes = 32 << 20
	// SchemaVersion is the wire schema version negotiated during hello.
	SchemaVersion = 2
)

// Document is the normalized static catalog document indexed into Tantivy,
// including all static ItemSummary projection fields so search and grid reads
// require zero PostgreSQL static-table JOINs.
type Document struct {
	ItemID          int64    `json:"item_id"`
	LibraryID       int64    `json:"library_id"`
	Kind            string   `json:"kind"`
	Title           string   `json:"title"`
	SortTitle       string   `json:"sort_title,omitempty"`
	OriginalTitle   string   `json:"original_title,omitempty"`
	ReleaseYear     int16    `json:"release_year,omitempty"`
	PremiereDate    string   `json:"premiere_date,omitempty"`
	PremiereDay     int64    `json:"premiere_day,omitempty"`
	AddedAtMS       int64    `json:"added_at_ms,omitempty"`
	CommunityRating float32  `json:"community_rating,omitempty"`
	ParentalRating  int16    `json:"parental_rating,omitempty"`
	PosterBlobKey   string   `json:"poster_blob_key,omitempty"`
	BackdropBlobKey string   `json:"backdrop_blob_key,omitempty"`
	DurationMS      int64    `json:"duration_ms,omitempty"`
	SeriesID        int64    `json:"series_id,omitempty"`
	ParentID        int64    `json:"parent_id,omitempty"`
	GroupNum        int32    `json:"group_num,omitempty"`
	ItemNum         int32    `json:"item_num,omitempty"`
	Genres          []string `json:"genres,omitempty"`
	Tags            []string `json:"tags,omitempty"`
	EntityIDs       []int64  `json:"entity_ids,omitempty"`
	EntityNames     []string `json:"entity_names,omitempty"`
	VideoCodecs     []string `json:"video_codecs,omitempty"`
	MaxHeight       int32    `json:"max_height,omitempty"`
}

// Summary is the static ItemSummary projection returned directly from Tantivy's
// stored doc block without touching PostgreSQL catalog tables.
type Summary struct {
	ID              int64    `json:"id"`
	LibraryID       int64    `json:"library_id"`
	Kind            string   `json:"kind"`
	Title           string   `json:"title"`
	SortTitle       string   `json:"sort_title"`
	OriginalTitle   string   `json:"original_title,omitempty"`
	ReleaseYear     int16    `json:"release_year,omitempty"`
	PremiereDate    string   `json:"premiere_date,omitempty"`
	ParentalRating  int16    `json:"parental_rating,omitempty"`
	CommunityRating float32  `json:"community_rating,omitempty"`
	AddedAtUnix     int64    `json:"added_at_unix"`
	PosterBlobKey   string   `json:"poster_blob_key,omitempty"`
	BackdropBlobKey string   `json:"backdrop_blob_key,omitempty"`
	DurationMS      int64    `json:"duration_ms,omitempty"`
	SeriesID        int64    `json:"series_id,omitempty"`
	ParentID        int64    `json:"parent_id,omitempty"`
	GroupNum        int32    `json:"group_num,omitempty"`
	ItemNum         int32    `json:"item_num,omitempty"`
	Tags            []string `json:"tags,omitempty"`
}

// AccessFilter encodes static RBAC clauses evaluated natively inside Tantivy.
type AccessFilter struct {
	AllLibraries      bool     `json:"all_libraries,omitempty"`
	AllowedLibraryIDs []int64  `json:"allowed_library_ids,omitempty"`
	MaxParentalRating *int16   `json:"max_parental_rating,omitempty"`
	BlockedTags       []string `json:"blocked_tags,omitempty"`
}

// SearchQuery requests full-text / CJK bigram / prefix search over Tantivy.
type SearchQuery struct {
	Q      string       `json:"q"`
	Access AccessFilter `json:"access"`
	Kinds  []string     `json:"kinds,omitempty"`
	Limit  int          `json:"limit,omitempty"`
}

// GridQuery requests arbitrary multi-facet filtering, sorting, and pagination
// with optional sparse per-user include/exclude ID sets.
type GridQuery struct {
	Access         AccessFilter `json:"access"`
	LibraryIDs     []int64      `json:"library_ids,omitempty"`
	Kinds          []string     `json:"kinds,omitempty"`
	Genres         []string     `json:"genres,omitempty"`
	Tags           []string     `json:"tags,omitempty"`
	EntityID       int64        `json:"entity_id,omitempty"`
	YearMin        *int16       `json:"year_min,omitempty"`
	YearMax        *int16       `json:"year_max,omitempty"`
	Years          []int16      `json:"years,omitempty"`
	NameStartsWith string       `json:"name_starts_with,omitempty"`
	Codec          string       `json:"codec,omitempty"`
	MinHeight      int32        `json:"min_height,omitempty"`
	MaxHeight      int32        `json:"max_height,omitempty"`
	IncludeIDs     *[]int64     `json:"include_ids,omitempty"`
	ExcludeIDs     []int64      `json:"exclude_ids,omitempty"`
	SortBy         string       `json:"sort_by,omitempty"`
	Desc           bool         `json:"desc,omitempty"`
	Offset         int          `json:"offset,omitempty"`
	Limit          int          `json:"limit,omitempty"`
}

// Stats reports live Tantivy index counts from the resident goby-search process.
type Stats struct {
	SchemaVersion uint32
	DocCount      uint64
	SegmentCount  int
}

type wireRequest struct {
	Op        string     `json:"op"`
	Seq       uint64     `json:"seq"`
	Docs      []Document `json:"docs,omitempty"`
	ItemIDs   []int64    `json:"item_ids,omitempty"`
	LibraryID int64      `json:"library_id,omitempty"`
	Commit    bool       `json:"commit,omitempty"`
	Query     any        `json:"query,omitempty"`
}

type wireResponse struct {
	Seq           uint64    `json:"seq"`
	OK            bool      `json:"ok"`
	Error         string    `json:"error,omitempty"`
	SchemaVersion uint32    `json:"schema_version,omitempty"`
	DocCount      uint64    `json:"doc_count,omitempty"`
	SegmentCount  int       `json:"segment_count,omitempty"`
	ItemIDs       []int64   `json:"item_ids,omitempty"`
	Summaries     []Summary `json:"summaries,omitempty"`
	Total         int       `json:"total,omitempty"`
}

func writeFrame(w io.Writer, req wireRequest) error {
	payload, err := json.Marshal(req)
	if err != nil {
		return fmt.Errorf("search: marshal request: %w", err)
	}
	if len(payload) == 0 || len(payload) > MaxFrameBytes {
		return fmt.Errorf("search: request frame length %d out of bounds", len(payload))
	}
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(len(payload)))
	if err := writeFull(w, hdr[:]); err != nil {
		return err
	}
	return writeFull(w, payload)
}

func readFrame(r io.Reader) (wireResponse, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return wireResponse{}, err
	}
	n := binary.BigEndian.Uint32(hdr[:])
	if n == 0 || int(n) > MaxFrameBytes {
		return wireResponse{}, fmt.Errorf("search: invalid response frame length %d", n)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return wireResponse{}, err
	}
	var resp wireResponse
	if err := json.Unmarshal(buf, &resp); err != nil {
		return wireResponse{}, fmt.Errorf("search: decode response: %w", err)
	}
	return resp, nil
}

func writeFull(w io.Writer, data []byte) error {
	for len(data) > 0 {
		n, err := w.Write(data)
		if err != nil {
			return err
		}
		if n <= 0 {
			return errors.New("search: short write")
		}
		data = data[n:]
	}
	return nil
}
