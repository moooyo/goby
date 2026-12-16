package search

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

const (
	// MaxFrameBytes bounds a single IPC frame exchanged with goby-search.
	MaxFrameBytes = 32 << 20
	// SchemaVersion is the binary wire schema version negotiated during hello.
	SchemaVersion = 6
)

const (
	opHello         uint8 = 1
	opPing          uint8 = 2
	opStats         uint8 = 3
	opReset         uint8 = 4
	opUpsertBatch   uint8 = 5
	opDeleteItems   uint8 = 6
	opDeleteLibrary uint8 = 7
	opCommit        uint8 = 8
	opSearch        uint8 = 9
	opShutdown      uint8 = 10
	opInsertBatch   uint8 = 11
	opSetWatermark  uint8 = 12

	respFlagError   uint8 = 1 << 0
	respFlagStats   uint8 = 1 << 1
	respFlagItemIDs uint8 = 1 << 2
)

func opName(op uint8) string {
	switch op {
	case opHello:
		return "hello"
	case opPing:
		return "ping"
	case opStats:
		return "stats"
	case opReset:
		return "reset"
	case opUpsertBatch:
		return "upsert_batch"
	case opInsertBatch:
		return "insert_batch"
	case opSetWatermark:
		return "set_watermark"
	case opDeleteItems:
		return "delete_items"
	case opDeleteLibrary:
		return "delete_library"
	case opCommit:
		return "commit"
	case opSearch:
		return "search"
	case opShutdown:
		return "shutdown"
	default:
		return fmt.Sprintf("op(%d)", op)
	}
}

// Document is the lean full-text search + RBAC document indexed into Tantivy.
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

// Stats reports live Tantivy index counts and persisted watermark metadata.
type Stats struct {
	SchemaVersion   uint32
	DocCount        uint64
	SegmentCount    int
	LastIndexedAtMS int64
	Ready           bool
}

type wireRequest struct {
	Op              uint8
	Seq             uint64
	Docs            []Document
	ItemIDs         []int64
	LibraryID       int64
	LastIndexedAtMS int64
	Ready           bool
	Commit          bool
	Query           *SearchQuery
	RawQuery        []byte // pre-encoded binary SearchQuery body (avoids double encoding)
}

type wireResponse struct {
	Seq             uint64
	OK              bool
	Error           string
	SchemaVersion   uint32
	DocCount        uint64
	SegmentCount    int
	LastIndexedAtMS int64
	Ready           bool
	ItemIDs         []int64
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

// encodeSearchQuery serializes q into its canonical binary wire representation.
// The resulting bytes serve both as the singleflight coalescing key (encoding
// every query & RBAC filter field verbatim) and directly as the opSearch body.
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

func encodeRequest(req wireRequest) ([]byte, error) {
	// Reserve 4 bytes at the front for the BigEndian frame length prefix so
	// writeFrame issues a single Write syscall per request.
	buf := make([]byte, 4, 64)
	buf = append(buf, req.Op)
	buf = binary.LittleEndian.AppendUint64(buf, req.Seq)

	switch req.Op {
	case opHello, opPing, opStats, opReset, opCommit, opShutdown:
	case opUpsertBatch, opInsertBatch:
		buf = appendBool(buf, req.Commit)
		buf = binary.LittleEndian.AppendUint32(buf, uint32(len(req.Docs)))
		for i := range req.Docs {
			d := &req.Docs[i]
			buf = binary.LittleEndian.AppendUint64(buf, uint64(d.ItemID))
			buf = binary.LittleEndian.AppendUint64(buf, uint64(d.LibraryID))
			buf = binary.LittleEndian.AppendUint16(buf, uint16(d.ParentalRating))
			buf = appendStr(buf, d.Kind)
			buf = appendStr(buf, d.Title)
			buf = appendStr(buf, d.OriginalTitle)
			buf = appendStrSlice(buf, d.Genres)
			buf = appendStrSlice(buf, d.Tags)
			buf = appendStrSlice(buf, d.EntityNames)
		}
	case opSetWatermark:
		buf = binary.LittleEndian.AppendUint64(buf, uint64(req.LastIndexedAtMS))
		buf = appendBool(buf, req.Ready)
		buf = appendBool(buf, req.Commit)
	case opDeleteItems:
		buf = appendBool(buf, req.Commit)
		buf = appendInt64Slice(buf, req.ItemIDs)
	case opDeleteLibrary:
		buf = appendBool(buf, req.Commit)
		buf = binary.LittleEndian.AppendUint64(buf, uint64(req.LibraryID))
	case opSearch:
		if len(req.RawQuery) > 0 {
			buf = append(buf, req.RawQuery...)
		} else if req.Query != nil {
			buf = encodeSearchQuery(buf, *req.Query)
		} else {
			return nil, errors.New("search: missing query for search op")
		}
	default:
		return nil, fmt.Errorf("search: unknown wire op %d", req.Op)
	}

	payloadLen := len(buf) - 4
	if payloadLen == 0 || payloadLen > MaxFrameBytes {
		return nil, fmt.Errorf("search: request frame length %d out of bounds", payloadLen)
	}
	binary.BigEndian.PutUint32(buf[:4], uint32(payloadLen))
	return buf, nil
}

func encodeResponse(resp wireResponse) ([]byte, error) {
	buf := make([]byte, 4, 64)
	var flags uint8
	if resp.Error != "" {
		flags |= respFlagError
	}
	if resp.SchemaVersion != 0 || resp.DocCount != 0 || resp.SegmentCount != 0 || resp.LastIndexedAtMS != 0 || resp.Ready {
		flags |= respFlagStats
	}
	if resp.ItemIDs != nil {
		flags |= respFlagItemIDs
	}
	buf = binary.LittleEndian.AppendUint64(buf, resp.Seq)
	buf = appendBool(buf, resp.OK)
	buf = append(buf, flags)
	if flags&respFlagError != 0 {
		buf = appendStr(buf, resp.Error)
	}
	if flags&respFlagStats != 0 {
		buf = binary.LittleEndian.AppendUint32(buf, resp.SchemaVersion)
		buf = binary.LittleEndian.AppendUint64(buf, resp.DocCount)
		buf = binary.LittleEndian.AppendUint32(buf, uint32(resp.SegmentCount))
		buf = binary.LittleEndian.AppendUint64(buf, uint64(resp.LastIndexedAtMS))
		buf = appendBool(buf, resp.Ready)
	}
	if flags&respFlagItemIDs != 0 {
		buf = appendInt64Slice(buf, resp.ItemIDs)
	}
	payloadLen := len(buf) - 4
	if payloadLen == 0 || payloadLen > MaxFrameBytes {
		return nil, fmt.Errorf("search: response frame length %d out of bounds", payloadLen)
	}
	binary.BigEndian.PutUint32(buf[:4], uint32(payloadLen))
	return buf, nil
}

func decodeResponse(buf []byte) (wireResponse, error) {
	if len(buf) < 10 {
		return wireResponse{}, errors.New("search: truncated response frame")
	}
	resp := wireResponse{
		Seq: binary.LittleEndian.Uint64(buf[0:8]),
	}
	switch buf[8] {
	case 0:
		resp.OK = false
	case 1:
		resp.OK = true
	default:
		return wireResponse{}, fmt.Errorf("search: invalid response ok byte %d", buf[8])
	}
	flags := buf[9]
	pos := 10

	if flags&respFlagError != 0 {
		if len(buf)-pos < 4 {
			return wireResponse{}, errors.New("search: truncated response error length")
		}
		n := int(binary.LittleEndian.Uint32(buf[pos : pos+4]))
		pos += 4
		if len(buf)-pos < n {
			return wireResponse{}, errors.New("search: truncated response error string")
		}
		resp.Error = string(buf[pos : pos+n])
		pos += n
	}
	if flags&respFlagStats != 0 {
		if len(buf)-pos < 25 {
			return wireResponse{}, errors.New("search: truncated response stats")
		}
		resp.SchemaVersion = binary.LittleEndian.Uint32(buf[pos : pos+4])
		resp.DocCount = binary.LittleEndian.Uint64(buf[pos+4 : pos+12])
		resp.SegmentCount = int(binary.LittleEndian.Uint32(buf[pos+12 : pos+16]))
		resp.LastIndexedAtMS = int64(binary.LittleEndian.Uint64(buf[pos+16 : pos+24]))
		switch buf[pos+24] {
		case 0:
			resp.Ready = false
		case 1:
			resp.Ready = true
		default:
			return wireResponse{}, fmt.Errorf("search: invalid response ready byte %d", buf[pos+24])
		}
		pos += 25
	}
	if flags&respFlagItemIDs != 0 {
		if len(buf)-pos < 4 {
			return wireResponse{}, errors.New("search: truncated response item_ids length")
		}
		cnt := int(binary.LittleEndian.Uint32(buf[pos : pos+4]))
		pos += 4
		if cnt < 0 || (len(buf)-pos)/8 < cnt {
			return wireResponse{}, fmt.Errorf("search: invalid item_ids count %d", cnt)
		}
		if cnt > 0 {
			ids := make([]int64, cnt)
			for i := 0; i < cnt; i++ {
				ids[i] = int64(binary.LittleEndian.Uint64(buf[pos : pos+8]))
				pos += 8
			}
			resp.ItemIDs = ids
		}
	}
	if pos != len(buf) {
		return wireResponse{}, fmt.Errorf("search: %d trailing bytes in response frame", len(buf)-pos)
	}
	return resp, nil
}

func writeFrame(w io.Writer, req wireRequest) error {
	framed, err := encodeRequest(req)
	if err != nil {
		return err
	}
	return writeFull(w, framed)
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
	return decodeResponse(buf)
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
