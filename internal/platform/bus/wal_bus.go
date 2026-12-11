package bus

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"math"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	walNotifyChannel         = "goby_bus_signal"
	defaultWALStatusInterval = 10 * time.Second
	walOriginNodeID          = "pg_wal"
	pgEpochUnixMicros        = int64(946684800_000_000) // 2000-01-01T00:00:00Z in Unix microseconds
	pgCodeDuplicateObject    = "42710"
	pgCodeUndefinedObject    = "42704"
	pgCodeObjectNotInState   = "55000"
	pgCodeUndefinedFile      = "58P01"
	maxPGSlotNameLen         = 63
)

// LSN represents a 64-bit PostgreSQL Log Sequence Number.
type LSN uint64

// ParseLSN parses a PostgreSQL textual LSN ("X/Y") into an LSN.
func ParseLSN(s string) (LSN, error) {
	s = strings.TrimSpace(s)
	hiStr, loStr, ok := strings.Cut(s, "/")
	if !ok || hiStr == "" || loStr == "" {
		return 0, fmt.Errorf("bus/wal: invalid LSN %q", s)
	}
	hi, err := strconv.ParseUint(hiStr, 16, 32)
	if err != nil {
		return 0, fmt.Errorf("bus/wal: invalid LSN high half %q: %w", s, err)
	}
	lo, err := strconv.ParseUint(loStr, 16, 32)
	if err != nil {
		return 0, fmt.Errorf("bus/wal: invalid LSN low half %q: %w", s, err)
	}
	return LSN((hi << 32) | lo), nil
}

// String formats lsn in canonical PostgreSQL "X/Y" uppercase hex form.
func (lsn LSN) String() string {
	return fmt.Sprintf("%X/%X", uint32(lsn>>32), uint32(lsn))
}

func pgMicrosToTime(us int64) time.Time {
	return time.UnixMicro(pgEpochUnixMicros + us).UTC()
}

func timeToPGMicros(t time.Time) int64 {
	return t.UTC().UnixMicro() - pgEpochUnixMicros
}

// ============================================================================
// PostgreSQL Streaming Replication CopyData Framing ('w', 'k', 'r')
// ============================================================================

// XLogData represents a PostgreSQL streaming replication 'w' CopyData message.
type XLogData struct {
	WALStart     LSN
	ServerWALEnd LSN
	ServerTime   time.Time
	WALData      []byte
}

// ParseXLogData decodes a raw CopyData payload starting with 'w'.
func ParseXLogData(data []byte) (XLogData, error) {
	if len(data) < 25 {
		return XLogData{}, fmt.Errorf("bus/wal: XLogData too short (%d bytes)", len(data))
	}
	if data[0] != 'w' {
		return XLogData{}, fmt.Errorf("bus/wal: expected XLogData tag 'w', got %q", data[0])
	}
	walStart := LSN(binary.BigEndian.Uint64(data[1:9]))
	serverEnd := LSN(binary.BigEndian.Uint64(data[9:17]))
	serverMicros := int64(binary.BigEndian.Uint64(data[17:25]))
	walPayload := make([]byte, len(data)-25)
	copy(walPayload, data[25:])
	return XLogData{
		WALStart:     walStart,
		ServerWALEnd: serverEnd,
		ServerTime:   pgMicrosToTime(serverMicros),
		WALData:      walPayload,
	}, nil
}

// EncodeXLogData encodes an XLogData message into PostgreSQL CopyData wire format.
func EncodeXLogData(msg XLogData) []byte {
	buf := make([]byte, 25+len(msg.WALData))
	buf[0] = 'w'
	binary.BigEndian.PutUint64(buf[1:9], uint64(msg.WALStart))
	binary.BigEndian.PutUint64(buf[9:17], uint64(msg.ServerWALEnd))
	binary.BigEndian.PutUint64(buf[17:25], uint64(timeToPGMicros(msg.ServerTime)))
	copy(buf[25:], msg.WALData)
	return buf
}

// PrimaryKeepaliveMessage represents a PostgreSQL streaming replication 'k' message.
type PrimaryKeepaliveMessage struct {
	ServerWALEnd   LSN
	ServerTime     time.Time
	ReplyRequested bool
}

// ParsePrimaryKeepalive decodes a raw CopyData payload starting with 'k'.
func ParsePrimaryKeepalive(data []byte) (PrimaryKeepaliveMessage, error) {
	if len(data) < 18 {
		return PrimaryKeepaliveMessage{}, fmt.Errorf("bus/wal: PrimaryKeepalive too short (%d bytes)", len(data))
	}
	if data[0] != 'k' {
		return PrimaryKeepaliveMessage{}, fmt.Errorf("bus/wal: expected keepalive tag 'k', got %q", data[0])
	}
	return PrimaryKeepaliveMessage{
		ServerWALEnd:   LSN(binary.BigEndian.Uint64(data[1:9])),
		ServerTime:     pgMicrosToTime(int64(binary.BigEndian.Uint64(data[9:17]))),
		ReplyRequested: data[17] != 0,
	}, nil
}

// EncodePrimaryKeepalive encodes a PrimaryKeepaliveMessage into CopyData wire format.
func EncodePrimaryKeepalive(msg PrimaryKeepaliveMessage) []byte {
	buf := make([]byte, 18)
	buf[0] = 'k'
	binary.BigEndian.PutUint64(buf[1:9], uint64(msg.ServerWALEnd))
	binary.BigEndian.PutUint64(buf[9:17], uint64(timeToPGMicros(msg.ServerTime)))
	if msg.ReplyRequested {
		buf[17] = 1
	}
	return buf
}

// StandbyStatusUpdate represents a client->server PostgreSQL 'r' status feedback frame.
type StandbyStatusUpdate struct {
	WALWritePosition LSN
	WALFlushPosition LSN
	WALApplyPosition LSN
	ClientTime       time.Time
	ReplyRequested   bool
}

// EncodeStandbyStatusUpdate encodes a 34-byte PostgreSQL StandbyStatusUpdate ('r') frame.
func EncodeStandbyStatusUpdate(u StandbyStatusUpdate) []byte {
	ts := u.ClientTime
	if ts.IsZero() {
		ts = time.Now().UTC()
	}
	buf := make([]byte, 34)
	buf[0] = 'r'
	binary.BigEndian.PutUint64(buf[1:9], uint64(u.WALWritePosition))
	binary.BigEndian.PutUint64(buf[9:17], uint64(u.WALFlushPosition))
	binary.BigEndian.PutUint64(buf[17:25], uint64(u.WALApplyPosition))
	binary.BigEndian.PutUint64(buf[25:33], uint64(timeToPGMicros(ts)))
	if u.ReplyRequested {
		buf[33] = 1
	}
	return buf
}

// ParseStandbyStatusUpdate decodes a 34-byte PostgreSQL StandbyStatusUpdate ('r') frame.
func ParseStandbyStatusUpdate(data []byte) (StandbyStatusUpdate, error) {
	if len(data) != 34 {
		return StandbyStatusUpdate{}, fmt.Errorf("bus/wal: StandbyStatusUpdate length = %d, want 34", len(data))
	}
	if data[0] != 'r' {
		return StandbyStatusUpdate{}, fmt.Errorf("bus/wal: expected status update tag 'r', got %q", data[0])
	}
	return StandbyStatusUpdate{
		WALWritePosition: LSN(binary.BigEndian.Uint64(data[1:9])),
		WALFlushPosition: LSN(binary.BigEndian.Uint64(data[9:17])),
		WALApplyPosition: LSN(binary.BigEndian.Uint64(data[17:25])),
		ClientTime:       pgMicrosToTime(int64(binary.BigEndian.Uint64(data[25:33]))),
		ReplyRequested:   data[33] != 0,
	}, nil
}

// ============================================================================
// Pure-Go pgoutput v1 Binary Protocol Decoder
// ============================================================================

// PGOutputMessage is implemented by all decoded pgoutput v1 logical replication messages.
type PGOutputMessage interface {
	pgoutputMsgType() byte
}

// BeginMessage ('B') marks the start of a logical replication transaction.
type BeginMessage struct {
	FinalLSN   LSN
	CommitTime time.Time
	Xid        uint32
}

func (*BeginMessage) pgoutputMsgType() byte { return 'B' }

// CommitMessage ('C') marks the commit of the current logical replication transaction.
type CommitMessage struct {
	Flags             uint8
	CommitLSN         LSN
	TransactionEndLSN LSN
	CommitTime        time.Time
}

func (*CommitMessage) pgoutputMsgType() byte { return 'C' }

// RelationColumn describes one column in a pgoutput RelationMessage ('R').
type RelationColumn struct {
	Flags        uint8
	Name         string
	DataType     uint32
	TypeModifier int32
}

// RelationMessage ('R') describes a table schema referenced by subsequent DML messages.
type RelationMessage struct {
	RelationID      uint32
	Namespace       string
	RelationName    string
	ReplicaIdentity uint8
	Columns         []RelationColumn
}

func (*RelationMessage) pgoutputMsgType() byte { return 'R' }

// TupleColumnKind identifies the wire encoding of a single column value in TupleData.
type TupleColumnKind byte

const (
	TupleColumnNull      TupleColumnKind = 'n'
	TupleColumnUnchanged TupleColumnKind = 'u'
	TupleColumnText      TupleColumnKind = 't'
	TupleColumnBinary    TupleColumnKind = 'b'
)

// TupleColumn holds one decoded column value from a pgoutput TupleData block.
type TupleColumn struct {
	Kind TupleColumnKind
	Data []byte
}

// TupleData holds the column values of a replicated row.
type TupleData struct {
	Columns []TupleColumn
}

// InsertMessage ('I') represents an INSERT row change.
type InsertMessage struct {
	RelationID uint32
	Tuple      *TupleData
}

func (*InsertMessage) pgoutputMsgType() byte { return 'I' }

// UpdateMessage ('U') represents an UPDATE row change.
type UpdateMessage struct {
	RelationID   uint32
	OldTupleType byte // 0, 'K' (key), or 'O' (old full tuple)
	OldTuple     *TupleData
	NewTuple     *TupleData
}

func (*UpdateMessage) pgoutputMsgType() byte { return 'U' }

// DeleteMessage ('D') represents a DELETE row change.
type DeleteMessage struct {
	RelationID   uint32
	OldTupleType byte // 'K' (key) or 'O' (old full tuple)
	OldTuple     *TupleData
}

func (*DeleteMessage) pgoutputMsgType() byte { return 'D' }

// TruncateMessage ('T') represents a TRUNCATE statement across one or more relations.
type TruncateMessage struct {
	Option      uint8
	RelationIDs []uint32
}

func (*TruncateMessage) pgoutputMsgType() byte { return 'T' }

// OriginMessage ('O') identifies a replication origin.
type OriginMessage struct {
	CommitLSN LSN
	Name      string
}

func (*OriginMessage) pgoutputMsgType() byte { return 'O' }

// TypeMessage ('Y') describes a custom PostgreSQL data type.
type TypeMessage struct {
	ID        uint32
	Namespace string
	Name      string
}

func (*TypeMessage) pgoutputMsgType() byte { return 'Y' }

// LogicalDecodingMessage ('M') represents a pg_logical_emit_message payload.
type LogicalDecodingMessage struct {
	Flags   uint8
	LSN     LSN
	Prefix  string
	Content []byte
}

func (*LogicalDecodingMessage) pgoutputMsgType() byte { return 'M' }

type pgDecoder struct {
	buf []byte
	off int
}

func (d *pgDecoder) remaining() int { return len(d.buf) - d.off }

func (d *pgDecoder) readByte() (byte, error) {
	if d.remaining() < 1 {
		return 0, errors.New("bus/wal: unexpected EOF reading byte")
	}
	b := d.buf[d.off]
	d.off++
	return b, nil
}

func (d *pgDecoder) readUint16() (uint16, error) {
	if d.remaining() < 2 {
		return 0, errors.New("bus/wal: unexpected EOF reading uint16")
	}
	v := binary.BigEndian.Uint16(d.buf[d.off : d.off+2])
	d.off += 2
	return v, nil
}

func (d *pgDecoder) readUint32() (uint32, error) {
	if d.remaining() < 4 {
		return 0, errors.New("bus/wal: unexpected EOF reading uint32")
	}
	v := binary.BigEndian.Uint32(d.buf[d.off : d.off+4])
	d.off += 4
	return v, nil
}

func (d *pgDecoder) readInt32() (int32, error) {
	u, err := d.readUint32()
	return int32(u), err
}

func (d *pgDecoder) readUint64() (uint64, error) {
	if d.remaining() < 8 {
		return 0, errors.New("bus/wal: unexpected EOF reading uint64")
	}
	v := binary.BigEndian.Uint64(d.buf[d.off : d.off+8])
	d.off += 8
	return v, nil
}

func (d *pgDecoder) readInt64() (int64, error) {
	u, err := d.readUint64()
	return int64(u), err
}

func (d *pgDecoder) readCString() (string, error) {
	start := d.off
	for d.off < len(d.buf) {
		if d.buf[d.off] == 0 {
			s := string(d.buf[start:d.off])
			d.off++
			return s, nil
		}
		d.off++
	}
	return "", errors.New("bus/wal: unterminated cstring")
}

func (d *pgDecoder) readBytes(n int) ([]byte, error) {
	if n < 0 || d.remaining() < n {
		return nil, fmt.Errorf("bus/wal: unexpected EOF reading %d bytes (have %d)", n, d.remaining())
	}
	out := make([]byte, n)
	copy(out, d.buf[d.off:d.off+n])
	d.off += n
	return out, nil
}

func (d *pgDecoder) readTupleData() (*TupleData, error) {
	colCount, err := d.readUint16()
	if err != nil {
		return nil, err
	}
	cols := make([]TupleColumn, colCount)
	for i := range cols {
		kind, err := d.readByte()
		if err != nil {
			return nil, err
		}
		switch TupleColumnKind(kind) {
		case TupleColumnNull, TupleColumnUnchanged:
			cols[i] = TupleColumn{Kind: TupleColumnKind(kind)}
		case TupleColumnText, TupleColumnBinary:
			n, err := d.readInt32()
			if err != nil {
				return nil, err
			}
			if n < 0 {
				return nil, fmt.Errorf("bus/wal: negative tuple column length %d", n)
			}
			raw, err := d.readBytes(int(n))
			if err != nil {
				return nil, err
			}
			cols[i] = TupleColumn{Kind: TupleColumnKind(kind), Data: raw}
		default:
			return nil, fmt.Errorf("bus/wal: unknown tuple column kind %q", kind)
		}
	}
	return &TupleData{Columns: cols}, nil
}

// DecodePGOutput parses a single pgoutput v1 binary message payload.
func DecodePGOutput(data []byte) (PGOutputMessage, error) {
	if len(data) == 0 {
		return nil, errors.New("bus/wal: empty pgoutput payload")
	}
	d := pgDecoder{buf: data}
	tag, err := d.readByte()
	if err != nil {
		return nil, err
	}

	switch tag {
	case 'B':
		finalLSN, err := d.readUint64()
		if err != nil {
			return nil, err
		}
		commitMicros, err := d.readInt64()
		if err != nil {
			return nil, err
		}
		xid, err := d.readUint32()
		if err != nil {
			return nil, err
		}
		return &BeginMessage{
			FinalLSN:   LSN(finalLSN),
			CommitTime: pgMicrosToTime(commitMicros),
			Xid:        xid,
		}, nil

	case 'C':
		flags, err := d.readByte()
		if err != nil {
			return nil, err
		}
		commitLSN, err := d.readUint64()
		if err != nil {
			return nil, err
		}
		txEndLSN, err := d.readUint64()
		if err != nil {
			return nil, err
		}
		commitMicros, err := d.readInt64()
		if err != nil {
			return nil, err
		}
		return &CommitMessage{
			Flags:             flags,
			CommitLSN:         LSN(commitLSN),
			TransactionEndLSN: LSN(txEndLSN),
			CommitTime:        pgMicrosToTime(commitMicros),
		}, nil

	case 'R':
		relID, err := d.readUint32()
		if err != nil {
			return nil, err
		}
		ns, err := d.readCString()
		if err != nil {
			return nil, err
		}
		name, err := d.readCString()
		if err != nil {
			return nil, err
		}
		replicaIdent, err := d.readByte()
		if err != nil {
			return nil, err
		}
		colCount, err := d.readUint16()
		if err != nil {
			return nil, err
		}
		cols := make([]RelationColumn, colCount)
		for i := range cols {
			flags, err := d.readByte()
			if err != nil {
				return nil, err
			}
			colName, err := d.readCString()
			if err != nil {
				return nil, err
			}
			dataType, err := d.readUint32()
			if err != nil {
				return nil, err
			}
			typeMod, err := d.readInt32()
			if err != nil {
				return nil, err
			}
			cols[i] = RelationColumn{
				Flags:        flags,
				Name:         colName,
				DataType:     dataType,
				TypeModifier: typeMod,
			}
		}
		return &RelationMessage{
			RelationID:      relID,
			Namespace:       ns,
			RelationName:    name,
			ReplicaIdentity: replicaIdent,
			Columns:         cols,
		}, nil

	case 'I':
		relID, err := d.readUint32()
		if err != nil {
			return nil, err
		}
		tupleTag, err := d.readByte()
		if err != nil {
			return nil, err
		}
		if tupleTag != 'N' {
			return nil, fmt.Errorf("bus/wal: expected Insert tuple tag 'N', got %q", tupleTag)
		}
		tuple, err := d.readTupleData()
		if err != nil {
			return nil, err
		}
		return &InsertMessage{
			RelationID: relID,
			Tuple:      tuple,
		}, nil

	case 'U':
		relID, err := d.readUint32()
		if err != nil {
			return nil, err
		}
		nextTag, err := d.readByte()
		if err != nil {
			return nil, err
		}
		msg := &UpdateMessage{RelationID: relID}
		if nextTag == 'K' || nextTag == 'O' {
			oldTuple, err := d.readTupleData()
			if err != nil {
				return nil, err
			}
			msg.OldTupleType = nextTag
			msg.OldTuple = oldTuple
			nextTag, err = d.readByte()
			if err != nil {
				return nil, err
			}
		}
		if nextTag != 'N' {
			return nil, fmt.Errorf("bus/wal: expected Update new tuple tag 'N', got %q", nextTag)
		}
		newTuple, err := d.readTupleData()
		if err != nil {
			return nil, err
		}
		msg.NewTuple = newTuple
		return msg, nil

	case 'D':
		relID, err := d.readUint32()
		if err != nil {
			return nil, err
		}
		oldTag, err := d.readByte()
		if err != nil {
			return nil, err
		}
		if oldTag != 'K' && oldTag != 'O' {
			return nil, fmt.Errorf("bus/wal: expected Delete tuple tag 'K' or 'O', got %q", oldTag)
		}
		oldTuple, err := d.readTupleData()
		if err != nil {
			return nil, err
		}
		return &DeleteMessage{
			RelationID:   relID,
			OldTupleType: oldTag,
			OldTuple:     oldTuple,
		}, nil

	case 'T':
		relCount, err := d.readUint32()
		if err != nil {
			return nil, err
		}
		opt, err := d.readByte()
		if err != nil {
			return nil, err
		}
		if uint64(relCount)*4 > uint64(d.remaining()) {
			return nil, fmt.Errorf("bus/wal: Truncate relation count %d exceeds payload", relCount)
		}
		ids := make([]uint32, relCount)
		for i := range ids {
			id, err := d.readUint32()
			if err != nil {
				return nil, err
			}
			ids[i] = id
		}
		return &TruncateMessage{
			Option:      opt,
			RelationIDs: ids,
		}, nil

	case 'O':
		commitLSN, err := d.readUint64()
		if err != nil {
			return nil, err
		}
		name, err := d.readCString()
		if err != nil {
			return nil, err
		}
		return &OriginMessage{CommitLSN: LSN(commitLSN), Name: name}, nil

	case 'Y':
		id, err := d.readUint32()
		if err != nil {
			return nil, err
		}
		ns, err := d.readCString()
		if err != nil {
			return nil, err
		}
		name, err := d.readCString()
		if err != nil {
			return nil, err
		}
		return &TypeMessage{ID: id, Namespace: ns, Name: name}, nil

	case 'M':
		flags, err := d.readByte()
		if err != nil {
			return nil, err
		}
		lsn, err := d.readUint64()
		if err != nil {
			return nil, err
		}
		prefix, err := d.readCString()
		if err != nil {
			return nil, err
		}
		contentLen, err := d.readInt32()
		if err != nil {
			return nil, err
		}
		content, err := d.readBytes(int(contentLen))
		if err != nil {
			return nil, err
		}
		return &LogicalDecodingMessage{
			Flags:   flags,
			LSN:     LSN(lsn),
			Prefix:  prefix,
			Content: content,
		}, nil

	default:
		return nil, fmt.Errorf("bus/wal: unsupported pgoutput message type %q (0x%02x)", tag, tag)
	}
}

// ============================================================================
// WAL Row-Change -> Goby bus.Event Translator
// ============================================================================

type walRevocationPayload struct {
	Scope     string            `json:"scope"`
	TargetID  int64             `json:"target_id"`
	MinEpoch  int32             `json:"min_epoch,omitempty"`
	ExpiresAt time.Time         `json:"expires_at,omitempty"`
	Clear     bool              `json:"clear,omitempty"`
	AuthState *walUserAuthState `json:"auth_state,omitempty"`
}

type walUserAuthState struct {
	UserID        int64 `json:"user_id"`
	AuthGen       int64 `json:"auth_gen"`
	Disabled      bool  `json:"disabled"`
	PolicyVersion int32 `json:"policy_version"`
}

type walCatalogDeltaPayload struct {
	LibraryID int64 `json:"library_id,omitempty"`
	ItemID    int64 `json:"item_id,omitempty"`
	AssetID   int64 `json:"asset_id,omitempty"`
	Deleted   bool  `json:"deleted,omitempty"`
}

// walPlaystatePayload matches internal/core/playstate.ItemState JSON field names.
type walPlaystatePayload struct {
	UserID         int64 `json:"UserID"`
	ItemID         int64 `json:"ItemID"`
	Watched        bool  `json:"Watched"`
	PositionMS     int64 `json:"PositionMS"`
	PlayCount      int32 `json:"PlayCount"`
	Favorite       bool  `json:"Favorite"`
	LastPlayedUnix int64 `json:"LastPlayedUnix"`
}

// WALTranslator maintains relation schemas and transaction boundaries to
// translate decoded pgoutput messages into Goby bus.Event values.
type WALTranslator struct {
	mu           sync.Mutex
	relations    map[uint32]*RelationMessage
	inTx         bool
	txCommitTime time.Time
	txEvents     []Event
}

// NewWALTranslator allocates a new stateful pgoutput-to-Event translator.
func NewWALTranslator() *WALTranslator {
	return &WALTranslator{
		relations: make(map[uint32]*RelationMessage),
	}
}

// Feed consumes one decoded pgoutput message. When inside a Begin..Commit
// transaction, row changes are buffered and returned atomically on Commit with
// CommitLSN and CommitTime populated. Outside an active transaction, translated
// row changes are returned immediately.
func (t *WALTranslator) Feed(msg PGOutputMessage, fallbackTS time.Time) []Event {
	t.mu.Lock()
	defer t.mu.Unlock()

	if fallbackTS.IsZero() {
		fallbackTS = time.Now().UTC()
	}

	switch m := msg.(type) {
	case *RelationMessage:
		t.relations[m.RelationID] = m
		return nil

	case *BeginMessage:
		t.inTx = true
		t.txCommitTime = m.CommitTime
		t.txEvents = t.txEvents[:0]
		return nil

	case *CommitMessage:
		if !t.inTx {
			return nil
		}
		ts := m.CommitTime
		if ts.IsZero() {
			ts = t.txCommitTime
		}
		if ts.IsZero() {
			ts = fallbackTS
		}
		seq := int64(m.TransactionEndLSN)
		if seq == 0 {
			seq = int64(m.CommitLSN)
		}
		out := make([]Event, len(t.txEvents))
		for i, ev := range t.txEvents {
			ev.Timestamp = ts.UTC()
			if seq > 0 {
				ev.Seq = seq
			}
			out[i] = ev
		}
		t.inTx = false
		t.txEvents = t.txEvents[:0]
		return out

	default:
		evs := t.translateMessageLocked(msg, fallbackTS)
		if len(evs) == 0 {
			return nil
		}
		if t.inTx {
			t.txEvents = append(t.txEvents, evs...)
			return nil
		}
		return evs
	}
}

// ResetTransaction discards any buffered events from an interrupted transaction
// while preserving learned relation metadata if keepRelations is true.
func (t *WALTranslator) ResetTransaction(keepRelations bool) {
	t.mu.Lock()
	t.inTx = false
	t.txEvents = t.txEvents[:0]
	if !keepRelations {
		clear(t.relations)
	}
	t.mu.Unlock()
}

func (t *WALTranslator) translateMessageLocked(msg PGOutputMessage, ts time.Time) []Event {
	switch m := msg.(type) {
	case *InsertMessage:
		rel := t.relations[m.RelationID]
		if rel == nil || m.Tuple == nil {
			return nil
		}
		return translateInsert(rel, m.Tuple, ts)

	case *UpdateMessage:
		rel := t.relations[m.RelationID]
		if rel == nil || m.NewTuple == nil {
			return nil
		}
		return translateUpdate(rel, m.OldTuple, m.NewTuple, ts)

	case *DeleteMessage:
		rel := t.relations[m.RelationID]
		if rel == nil || m.OldTuple == nil {
			return nil
		}
		return translateDelete(rel, m.OldTuple, ts)

	case *TruncateMessage:
		for _, relID := range m.RelationIDs {
			rel := t.relations[relID]
			if rel != nil && isTrackedStateTable(rel.RelationName) {
				raw, _ := json.Marshal(EpochResetPayload{
					Reason: "wal_table_truncated:" + rel.RelationName,
				})
				return []Event{{
					Topic:     TopicEpochReset,
					NodeID:    walOriginNodeID,
					Timestamp: ts.UTC(),
					Payload:   raw,
				}}
			}
		}
		return nil
	default:
		return nil
	}
}

func isTrackedStateTable(table string) bool {
	switch table {
	case "users", "revocations", "libraries", "catalog_items", "media_assets", "catalog_metadata", "user_item_state":
		return true
	default:
		return false
	}
}

func tupleToMap(rel *RelationMessage, tuple *TupleData) map[string]TupleColumn {
	if rel == nil || tuple == nil {
		return nil
	}
	n := min(len(rel.Columns), len(tuple.Columns))
	out := make(map[string]TupleColumn, n)
	for i := 0; i < n; i++ {
		out[rel.Columns[i].Name] = tuple.Columns[i]
	}
	return out
}

func colText(cols map[string]TupleColumn, name string) (string, bool) {
	c, ok := cols[name]
	if !ok || c.Kind != TupleColumnText {
		return "", false
	}
	return string(c.Data), true
}

func colInt64(cols map[string]TupleColumn, name string) (int64, bool) {
	s, ok := colText(cols, name)
	if !ok {
		return 0, false
	}
	v, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

func colInt32(cols map[string]TupleColumn, name string) (int32, bool) {
	v, ok := colInt64(cols, name)
	if !ok {
		return 0, false
	}
	return int32(v), true
}

func colBool(cols map[string]TupleColumn, name string) (bool, bool) {
	s, ok := colText(cols, name)
	if !ok {
		return false, false
	}
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "t", "true", "1", "y", "yes":
		return true, true
	case "f", "false", "0", "n", "no":
		return false, true
	default:
		return false, false
	}
}

func parsePGTimestamp(raw string) (time.Time, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, false
	}
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05.999999999-07:00",
		"2006-01-02 15:04:05.999999999-07",
		"2006-01-02 15:04:05-07:00",
		"2006-01-02 15:04:05-07",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

func makeWALEvent(topic Topic, payload any, ts time.Time) []Event {
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil
	}
	return []Event{{
		Topic:     topic,
		NodeID:    walOriginNodeID,
		Timestamp: ts.UTC(),
		Payload:   raw,
	}}
}

func translateInsert(rel *RelationMessage, tuple *TupleData, ts time.Time) []Event {
	cols := tupleToMap(rel, tuple)
	switch rel.RelationName {
	case "revocations":
		scope, okScope := colText(cols, "scope")
		targetID, okTarget := colInt64(cols, "target_id")
		if !okScope || !okTarget || targetID <= 0 {
			return nil
		}
		minEpoch, _ := colInt32(cols, "min_epoch")
		expRaw, _ := colText(cols, "expires_at")
		expTime, _ := parsePGTimestamp(expRaw)
		return makeWALEvent(TopicRevocation, walRevocationPayload{
			Scope:     scope,
			TargetID:  targetID,
			MinEpoch:  minEpoch,
			ExpiresAt: expTime,
		}, ts)

	case "libraries":
		libID, ok := colInt64(cols, "id")
		if !ok || libID <= 0 {
			return nil
		}
		return makeWALEvent(TopicCatalogDelta, walCatalogDeltaPayload{LibraryID: libID}, ts)

	case "catalog_items":
		itemID, _ := colInt64(cols, "id")
		libID, _ := colInt64(cols, "library_id")
		if itemID <= 0 && libID <= 0 {
			return nil
		}
		return makeWALEvent(TopicCatalogDelta, walCatalogDeltaPayload{
			LibraryID: libID,
			ItemID:    itemID,
		}, ts)

	case "media_assets":
		assetID, _ := colInt64(cols, "id")
		libID, _ := colInt64(cols, "library_id")
		if assetID <= 0 && libID <= 0 {
			return nil
		}
		return makeWALEvent(TopicCatalogDelta, walCatalogDeltaPayload{
			LibraryID: libID,
			AssetID:   assetID,
		}, ts)

	case "catalog_metadata":
		itemID, ok := colInt64(cols, "item_id")
		if !ok || itemID <= 0 {
			return nil
		}
		return makeWALEvent(TopicCatalogDelta, walCatalogDeltaPayload{
			ItemID: itemID,
		}, ts)

	case "user_item_state":
		return translatePlaystateRow(cols, ts)

	default:
		return nil
	}
}

func translateUpdate(rel *RelationMessage, oldTuple, newTuple *TupleData, ts time.Time) []Event {
	newCols := tupleToMap(rel, newTuple)
	oldCols := tupleToMap(rel, oldTuple)

	switch rel.RelationName {
	case "users":
		userID, ok := colInt64(newCols, "id")
		if !ok || userID <= 0 {
			return nil
		}
		authGen, okGen := colInt64(newCols, "auth_gen")
		if !okGen || authGen <= 0 {
			authGen = 1
		}
		disabled, _ := colBool(newCols, "disabled")
		policyVer, _ := colInt32(newCols, "policy_version")

		// When REPLICA IDENTITY FULL provides old column values, suppress
		// revocation broadcasts for unrelated profile updates (e.g. ui_prefs).
		if oldCols != nil {
			oldGen, hasOldGen := colInt64(oldCols, "auth_gen")
			oldDisabled, hasOldDis := colBool(oldCols, "disabled")
			oldPolicy, hasOldPol := colInt32(oldCols, "policy_version")
			if hasOldGen && hasOldDis && hasOldPol &&
				oldGen == authGen && oldDisabled == disabled && oldPolicy == policyVer {
				return nil
			}
		}

		return makeWALEvent(TopicRevocation, walRevocationPayload{
			Scope:    "user",
			TargetID: userID,
			AuthState: &walUserAuthState{
				UserID:        userID,
				AuthGen:       authGen,
				Disabled:      disabled,
				PolicyVersion: policyVer,
			},
		}, ts)

	case "libraries":
		libID, ok := colInt64(newCols, "id")
		if !ok || libID <= 0 {
			return nil
		}
		return makeWALEvent(TopicCatalogDelta, walCatalogDeltaPayload{LibraryID: libID}, ts)

	case "catalog_items":
		itemID, _ := colInt64(newCols, "id")
		libID, _ := colInt64(newCols, "library_id")
		if itemID <= 0 && libID <= 0 {
			return nil
		}
		return makeWALEvent(TopicCatalogDelta, walCatalogDeltaPayload{
			LibraryID: libID,
			ItemID:    itemID,
		}, ts)

	case "media_assets":
		assetID, _ := colInt64(newCols, "id")
		libID, _ := colInt64(newCols, "library_id")
		if assetID <= 0 && libID <= 0 {
			return nil
		}
		return makeWALEvent(TopicCatalogDelta, walCatalogDeltaPayload{
			LibraryID: libID,
			AssetID:   assetID,
		}, ts)

	case "catalog_metadata":
		itemID, ok := colInt64(newCols, "item_id")
		if !ok || itemID <= 0 {
			return nil
		}
		return makeWALEvent(TopicCatalogDelta, walCatalogDeltaPayload{
			ItemID: itemID,
		}, ts)

	case "user_item_state":
		return translatePlaystateRow(newCols, ts)

	default:
		return nil
	}
}

func translateDelete(rel *RelationMessage, oldTuple *TupleData, ts time.Time) []Event {
	oldCols := tupleToMap(rel, oldTuple)
	switch rel.RelationName {
	case "users":
		userID, ok := colInt64(oldCols, "id")
		if !ok || userID <= 0 {
			return nil
		}
		authGen := int64(math.MaxInt64)
		if oldGen, ok := colInt64(oldCols, "auth_gen"); ok && oldGen > 0 && oldGen < math.MaxInt64 {
			authGen = oldGen + 1
		}
		policyVer, _ := colInt32(oldCols, "policy_version")
		return makeWALEvent(TopicRevocation, walRevocationPayload{
			Scope:    "user",
			TargetID: userID,
			AuthState: &walUserAuthState{
				UserID:        userID,
				AuthGen:       authGen,
				Disabled:      true,
				PolicyVersion: policyVer,
			},
		}, ts)

	case "revocations":
		scope, okScope := colText(oldCols, "scope")
		targetID, okTarget := colInt64(oldCols, "target_id")
		if !okScope || !okTarget || targetID <= 0 {
			return nil
		}
		return makeWALEvent(TopicRevocation, walRevocationPayload{
			Scope:    scope,
			TargetID: targetID,
			Clear:    true,
		}, ts)

	case "libraries":
		libID, ok := colInt64(oldCols, "id")
		if !ok || libID <= 0 {
			return nil
		}
		return makeWALEvent(TopicCatalogDelta, walCatalogDeltaPayload{
			LibraryID: libID,
			Deleted:   true,
		}, ts)

	case "catalog_items":
		itemID, _ := colInt64(oldCols, "id")
		libID, _ := colInt64(oldCols, "library_id")
		if itemID <= 0 && libID <= 0 {
			return nil
		}
		return makeWALEvent(TopicCatalogDelta, walCatalogDeltaPayload{
			LibraryID: libID,
			ItemID:    itemID,
		}, ts)

	case "media_assets":
		assetID, _ := colInt64(oldCols, "id")
		libID, _ := colInt64(oldCols, "library_id")
		if assetID <= 0 && libID <= 0 {
			return nil
		}
		return makeWALEvent(TopicCatalogDelta, walCatalogDeltaPayload{
			LibraryID: libID,
			AssetID:   assetID,
		}, ts)

	case "catalog_metadata":
		itemID, ok := colInt64(oldCols, "item_id")
		if !ok || itemID <= 0 {
			return nil
		}
		return makeWALEvent(TopicCatalogDelta, walCatalogDeltaPayload{
			ItemID: itemID,
		}, ts)

	default:
		return nil
	}
}

func translatePlaystateRow(cols map[string]TupleColumn, ts time.Time) []Event {
	userID, okU := colInt64(cols, "user_id")
	itemID, okI := colInt64(cols, "item_id")
	if !okU || !okI || userID <= 0 || itemID <= 0 {
		return nil
	}
	watched, _ := colBool(cols, "watched")
	posMS, _ := colInt64(cols, "position_ms")
	playCount, _ := colInt32(cols, "play_count")
	favorite, _ := colBool(cols, "favorite")

	var lastPlayedMS int64
	if raw, ok := colText(cols, "last_played_at"); ok {
		if t, parsed := parsePGTimestamp(raw); parsed {
			lastPlayedMS = t.UnixMilli()
		}
	}
	if lastPlayedMS == 0 {
		if raw, ok := colText(cols, "updated_at"); ok {
			if t, parsed := parsePGTimestamp(raw); parsed {
				lastPlayedMS = t.UnixMilli()
			}
		}
	}
	if lastPlayedMS == 0 {
		lastPlayedMS = ts.UTC().UnixMilli()
	}

	return makeWALEvent(TopicPlaystate, walPlaystatePayload{
		UserID:         userID,
		ItemID:         itemID,
		Watched:        watched,
		PositionMS:     posMS,
		PlayCount:      playCount,
		Favorite:       favorite,
		LastPlayedUnix: lastPlayedMS,
	}, ts)
}

// ============================================================================
// WALBus — PostgreSQL 17 Logical Replication StateStream Backend
// ============================================================================

// WALConfig configures a WALBus instance.
type WALConfig struct {
	NodeID                 string
	DirectDatabaseURL      string
	Pool                   *pgxpool.Pool
	Publication            string
	SlotPrefix             string
	SlotName               string
	TemporarySlot          *bool
	StatusInterval         time.Duration
	DurablePublishFallback *bool
}

// WALBus implements StateStream over PostgreSQL 17 logical replication (pgoutput v1):
//   - Durable state changes on users, revocations, libraries, catalog_items,
//     media_assets, catalog_metadata, and user_item_state stream straight out of
//     the PG WAL via pgconn replication protocol with zero cluster_events writes.
//   - Ephemeral signaling topics (jobs wakeup, live sessions, worker state, seek
//     preempt) use lightweight zero-table pg_notify on the regular direct pool.
//   - Slot invalidation, removed WAL segments, or lost LSN continuity trigger
//     TopicEpochReset automatically so subscribers reload authoritative snapshots.
//
// NOTE: WALBus is currently frozen in factory.go (ErrWALBackendFrozen) due to
// known logical replication data-correctness bugs (endLSN derivation, pre-commit
// LSN ACK, and missing REPLICA IDENTITY FULL) and requires AllowExperimentalWAL.
type WALBus struct {
	cfg                    WALConfig
	slotName               string
	publication            string
	temporarySlot          bool
	durablePublishFallback bool
	statusInterval         time.Duration

	local      *MemoryBus
	translator *WALTranslator

	mu             sync.Mutex
	systemID       string
	timeline       int64
	lastLSN        LSN
	startWatermark LSN
	serverWALEnd   LSN
	hasStreamed    bool

	// Optional test hooks for deterministic offline verification.
	execNotifyFn func(ctx context.Context, channel, payload string) error
	nowFn        func() time.Time

	startMu sync.Mutex
	started bool
	closed  atomic.Bool
	cancel  context.CancelFunc
	wg      sync.WaitGroup
	once    sync.Once
}

// NewWALBusDeferred constructs a WALBus without launching background WAL or
// LISTEN goroutines so callers can capture CurrentWatermark, load initial
// snapshots, and call StartFrom(ctx, W0).
func NewWALBusDeferred(cfg WALConfig) (*WALBus, error) {
	if strings.TrimSpace(cfg.NodeID) == "" {
		return nil, errors.New("bus/wal: empty NodeID")
	}
	pub := strings.TrimSpace(cfg.Publication)
	if pub == "" {
		pub = DefaultWALPublication
	}
	if !isSafePGIdent(pub) {
		return nil, fmt.Errorf("bus/wal: invalid publication name %q", pub)
	}
	prefix := strings.TrimSpace(cfg.SlotPrefix)
	if prefix == "" {
		prefix = DefaultWALSlotPrefix
	}
	if !isSafePGIdent(prefix) {
		return nil, fmt.Errorf("bus/wal: invalid slot prefix %q", prefix)
	}
	slotName := strings.TrimSpace(cfg.SlotName)
	if slotName == "" {
		slotName = sanitizeSlotName(prefix, cfg.NodeID)
	}
	if !isSafePGSlotName(slotName) {
		return nil, fmt.Errorf("bus/wal: invalid replication slot name %q", slotName)
	}

	tempSlot := true
	if cfg.TemporarySlot != nil {
		tempSlot = *cfg.TemporarySlot
	}
	durableFallback := true
	if cfg.DurablePublishFallback != nil {
		durableFallback = *cfg.DurablePublishFallback
	}
	statusInterval := cfg.StatusInterval
	if statusInterval <= 0 {
		statusInterval = defaultWALStatusInterval
	}

	return &WALBus{
		cfg:                    cfg,
		slotName:               slotName,
		publication:            pub,
		temporarySlot:          tempSlot,
		durablePublishFallback: durableFallback,
		statusInterval:         statusInterval,
		local:                  NewMemoryBus(cfg.NodeID),
		translator:             NewWALTranslator(),
	}, nil
}

// SlotName returns the sanitized PostgreSQL logical replication slot name.
func (b *WALBus) SlotName() string { return b.slotName }

// Publication returns the configured PostgreSQL logical replication publication name.
func (b *WALBus) Publication() string { return b.publication }

// LastLSN returns the latest WAL LSN applied by this WALBus.
func (b *WALBus) LastLSN() LSN {
	b.mu.Lock()
	lsn := b.lastLSN
	b.mu.Unlock()
	return lsn
}

func (b *WALBus) nowTime() time.Time {
	if b.nowFn != nil {
		return b.nowFn().UTC()
	}
	return time.Now().UTC()
}

// CurrentWatermark queries PostgreSQL's current WAL LSN so startup snapshots
// can establish a baseline before StartFrom launches logical replication.
func (b *WALBus) CurrentWatermark(ctx context.Context) (int64, error) {
	if b.closed.Load() {
		return 0, ErrClosed
	}
	if b.cfg.Pool == nil {
		b.mu.Lock()
		lsn := b.lastLSN
		b.mu.Unlock()
		return int64(lsn), nil
	}
	var lsnStr string
	if err := b.cfg.Pool.QueryRow(ctx, "SELECT pg_current_wal_lsn()::text").Scan(&lsnStr); err != nil {
		return 0, fmt.Errorf("bus/wal: query pg_current_wal_lsn: %w", err)
	}
	lsn, err := ParseLSN(lsnStr)
	if err != nil {
		return 0, err
	}
	return int64(lsn), nil
}

// StartFrom records the startup WAL watermark and launches background logical
// replication and ephemeral pg_notify listener loops.
func (b *WALBus) StartFrom(_ context.Context, watermark int64) error {
	b.startMu.Lock()
	defer b.startMu.Unlock()
	if b.closed.Load() {
		return ErrClosed
	}
	if b.started {
		return nil
	}
	if watermark > 0 {
		b.mu.Lock()
		b.startWatermark = LSN(watermark)
		b.mu.Unlock()
	}

	runCtx, cancel := context.WithCancel(context.Background())
	b.cancel = cancel
	b.started = true

	if strings.TrimSpace(b.cfg.DirectDatabaseURL) != "" {
		b.wg.Add(1)
		go b.walLoop(runCtx)
	}
	if b.cfg.Pool != nil {
		b.wg.Add(1)
		go b.notifyLoop(runCtx)
	}
	return nil
}

// Publish sends ephemeral signaling topics over zero-table pg_notify on the
// regular direct pool. For durable topics not driven by a direct table write
// (e.g., synthetic admin cache invalidations), optional inline pg_notify
// fallback delivers the notification without writing to cluster_events.
func (b *WALBus) Publish(ctx context.Context, topic Topic, payload any) error {
	if b.closed.Load() {
		return ErrClosed
	}
	if IsDurableTopic(topic) && !b.durablePublishFallback {
		return nil
	}

	raw, err := marshalPayload(payload)
	if err != nil {
		return err
	}
	ev := Event{
		Topic:     topic,
		NodeID:    b.cfg.NodeID,
		Timestamp: b.nowTime(),
		Payload:   raw,
	}
	if err := validatePGEventSize(ev); err != nil {
		return err
	}
	encoded, err := json.Marshal(ev)
	if err != nil {
		return err
	}

	if b.execNotifyFn != nil {
		return b.execNotifyFn(ctx, walNotifyChannel, string(encoded))
	}
	if b.cfg.Pool == nil {
		return errors.New("bus/wal: nil PG pool for pg_notify publish")
	}
	_, err = b.cfg.Pool.Exec(ctx, "SELECT pg_notify($1, $2)", walNotifyChannel, string(encoded))
	return err
}

// Subscribe registers a local handler for topic.
func (b *WALBus) Subscribe(topic Topic, handler Handler) func() {
	return b.local.Subscribe(topic, handler)
}

// Close terminates the replication and LISTEN loops and closes local dispatch.
func (b *WALBus) Close() error {
	b.once.Do(func() {
		b.closed.Store(true)
		b.startMu.Lock()
		cancel := b.cancel
		b.startMu.Unlock()
		if cancel != nil {
			cancel()
		}
		b.wg.Wait()
		_ = b.local.Close()
	})
	return nil
}

// ProcessXLogData decodes a single XLogData frame, translates its pgoutput
// payload into Goby events, dispatches committed events locally, and updates
// the tracked WAL LSN. Exported for deterministic unit/protocol verification.
func (b *WALBus) ProcessXLogData(ctx context.Context, xlog XLogData) error {
	if b.closed.Load() {
		return ErrClosed
	}
	msg, err := DecodePGOutput(xlog.WALData)
	if err != nil {
		return err
	}
	events := b.translator.Feed(msg, xlog.ServerTime)
	for _, ev := range events {
		_ = b.local.Dispatch(ctx, ev)
	}

	endLSN := xlog.WALStart + LSN(len(xlog.WALData))
	b.mu.Lock()
	if endLSN > b.lastLSN {
		b.lastLSN = endLSN
	}
	if xlog.ServerWALEnd > b.serverWALEnd {
		b.serverWALEnd = xlog.ServerWALEnd
	}
	b.mu.Unlock()
	return nil
}

// HandleReplicationError inspects a replication protocol error and emits
// TopicEpochReset whenever slot invalidation, WAL segment removal, or LSN
// continuity loss is detected.
func (b *WALBus) HandleReplicationError(ctx context.Context, err error) bool {
	if err == nil {
		return false
	}
	reason, reset := classifyWALResetError(err)
	if !reset {
		return false
	}
	b.mu.Lock()
	fromSeq := int64(b.lastLSN)
	toSeq := int64(b.serverWALEnd)
	b.mu.Unlock()
	b.emitEpochReset(ctx, reason, fromSeq, toSeq)
	return true
}

func classifyWALResetError(err error) (string, bool) {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case pgCodeObjectNotInState:
			return "wal_slot_invalidated", true
		case pgCodeUndefinedFile:
			return "wal_segment_removed", true
		case pgCodeUndefinedObject:
			return "wal_slot_or_publication_missing", true
		}
	}
	lower := strings.ToLower(err.Error())
	switch {
	case strings.Contains(lower, "invalidated"):
		return "wal_slot_invalidated", true
	case strings.Contains(lower, "already been removed"), strings.Contains(lower, "wal segment"):
		return "wal_segment_removed", true
	case strings.Contains(lower, "replication slot") && strings.Contains(lower, "does not exist"):
		return "wal_slot_missing", true
	default:
		return "", false
	}
}

func (b *WALBus) emitEpochReset(ctx context.Context, reason string, fromSeq, toSeq int64) {
	raw, err := json.Marshal(EpochResetPayload{
		Reason:  reason,
		FromSeq: fromSeq,
		ToSeq:   toSeq,
	})
	if err != nil {
		return
	}
	_ = b.local.Dispatch(ctx, Event{
		Topic:     TopicEpochReset,
		NodeID:    b.cfg.NodeID,
		Timestamp: b.nowTime(),
		Payload:   raw,
	})
}

func (b *WALBus) handleSignalPayload(ctx context.Context, rawPayload string) {
	var ev Event
	if err := json.Unmarshal([]byte(rawPayload), &ev); err != nil {
		return
	}
	if ev.Topic == "" {
		return
	}
	_ = b.local.Dispatch(ctx, ev)
}

func (b *WALBus) notifyLoop(ctx context.Context) {
	defer b.wg.Done()
	backoff := 100 * time.Millisecond
	for {
		if ctx.Err() != nil {
			return
		}
		err := b.notifyOnce(ctx)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			if backoff < 3*time.Second {
				backoff *= 2
			}
		} else {
			backoff = 100 * time.Millisecond
		}
	}
}

func (b *WALBus) notifyOnce(ctx context.Context) error {
	conn, err := b.cfg.Pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()

	if _, err := conn.Exec(ctx, "LISTEN "+walNotifyChannel); err != nil {
		return err
	}
	pgConn := conn.Conn()
	for {
		notif, err := pgConn.WaitForNotification(ctx)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, pgx.ErrTxClosed) {
				return nil
			}
			return err
		}
		b.handleSignalPayload(ctx, notif.Payload)
	}
}

func (b *WALBus) walLoop(ctx context.Context) {
	defer b.wg.Done()
	backoff := 200 * time.Millisecond
	for {
		if ctx.Err() != nil {
			return
		}
		err := b.streamOnce(ctx)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			b.HandleReplicationError(ctx, err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			if backoff < 5*time.Second {
				backoff *= 2
			}
		} else {
			backoff = 200 * time.Millisecond
		}
	}
}

func (b *WALBus) streamOnce(ctx context.Context) error {
	connCfg, err := pgconn.ParseConfig(b.cfg.DirectDatabaseURL)
	if err != nil {
		return fmt.Errorf("bus/wal: parse direct database URL: %w", err)
	}
	if connCfg.RuntimeParams == nil {
		connCfg.RuntimeParams = make(map[string]string)
	}
	connCfg.RuntimeParams["replication"] = "database"

	pgConn, err := pgconn.ConnectConfig(ctx, connCfg)
	if err != nil {
		return fmt.Errorf("bus/wal: connect replication: %w", err)
	}
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_ = pgConn.Close(closeCtx)
		cancel()
	}()

	// 1. IDENTIFY_SYSTEM
	sysID, timeline, sysXLogPos, err := identifySystem(ctx, pgConn)
	if err != nil {
		return err
	}

	// 2. Ensure logical replication slot.
	consistentPoint, slotCreated, err := b.ensureReplicationSlot(ctx, pgConn)
	if err != nil {
		return err
	}

	// 3. Determine start LSN and detect any LSN / timeline continuity loss.
	startLSN, resetReason, resetFrom, resetTo := b.reconcileStartLSN(sysID, timeline, sysXLogPos, consistentPoint, slotCreated)
	if resetReason != "" {
		b.emitEpochReset(ctx, resetReason, resetFrom, resetTo)
	}
	b.translator.ResetTransaction(false)

	// 4. START_REPLICATION SLOT <slot> LOGICAL <lsn> (proto_version '1', publication_names '<pub>')
	startSQL := fmt.Sprintf(
		"START_REPLICATION SLOT %s LOGICAL %s (proto_version '1', publication_names '%s')",
		b.slotName, startLSN.String(), b.publication,
	)
	fe := pgConn.Frontend()
	fe.Send(&pgproto3.Query{String: startSQL})
	if err := fe.Flush(); err != nil {
		return fmt.Errorf("bus/wal: send START_REPLICATION: %w", err)
	}

	// Expect CopyBothResponse from PostgreSQL.
	for {
		msg, err := pgConn.ReceiveMessage(ctx)
		if err != nil {
			return fmt.Errorf("bus/wal: receive START_REPLICATION response: %w", err)
		}
		switch m := msg.(type) {
		case *pgproto3.CopyBothResponse:
			goto streaming
		case *pgproto3.ErrorResponse:
			return pgconn.ErrorResponseToPgError(m)
		case *pgproto3.NoticeResponse:
			continue
		default:
			return fmt.Errorf("bus/wal: unexpected START_REPLICATION response %T", msg)
		}
	}

streaming:
	b.mu.Lock()
	b.hasStreamed = true
	b.mu.Unlock()

	nextStatus := b.nowTime().Add(b.statusInterval)
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		now := b.nowTime()
		if !now.Before(nextStatus) {
			if err := b.sendStandbyStatus(pgConn, false); err != nil {
				return err
			}
			nextStatus = now.Add(b.statusInterval)
		}

		waitDur := time.Until(nextStatus)
		if waitDur < 50*time.Millisecond {
			waitDur = 50 * time.Millisecond
		}
		if waitDur > b.statusInterval {
			waitDur = b.statusInterval
		}
		recvCtx, recvCancel := context.WithTimeout(ctx, waitDur)
		msg, err := pgConn.ReceiveMessage(recvCtx)
		recvCancel()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if errors.Is(err, context.DeadlineExceeded) {
				continue
			}
			return err
		}

		switch m := msg.(type) {
		case *pgproto3.CopyData:
			if len(m.Data) == 0 {
				continue
			}
			switch m.Data[0] {
			case 'w':
				xlog, err := ParseXLogData(m.Data)
				if err != nil {
					return err
				}
				if err := b.ProcessXLogData(ctx, xlog); err != nil {
					return err
				}
			case 'k':
				ka, err := ParsePrimaryKeepalive(m.Data)
				if err != nil {
					return err
				}
				b.mu.Lock()
				if ka.ServerWALEnd > b.serverWALEnd {
					b.serverWALEnd = ka.ServerWALEnd
				}
				b.mu.Unlock()
				if ka.ReplyRequested {
					if err := b.sendStandbyStatus(pgConn, false); err != nil {
						return err
					}
					nextStatus = b.nowTime().Add(b.statusInterval)
				}
			}
		case *pgproto3.CopyDone:
			return nil
		case *pgproto3.ErrorResponse:
			return pgconn.ErrorResponseToPgError(m)
		case *pgproto3.CommandComplete, *pgproto3.ReadyForQuery, *pgproto3.NoticeResponse:
			continue
		}
	}
}

func (b *WALBus) sendStandbyStatus(pgConn *pgconn.PgConn, replyRequested bool) error {
	b.mu.Lock()
	pos := b.lastLSN
	if pos == 0 {
		pos = b.serverWALEnd
	}
	b.mu.Unlock()

	frame := EncodeStandbyStatusUpdate(StandbyStatusUpdate{
		WALWritePosition: pos,
		WALFlushPosition: pos,
		WALApplyPosition: pos,
		ClientTime:       b.nowTime(),
		ReplyRequested:   replyRequested,
	})
	fe := pgConn.Frontend()
	fe.Send(&pgproto3.CopyData{Data: frame})
	return fe.Flush()
}

func identifySystem(ctx context.Context, pgConn *pgconn.PgConn) (systemID string, timeline int64, xlogPos LSN, err error) {
	results, err := pgConn.Exec(ctx, "IDENTIFY_SYSTEM").ReadAll()
	if err != nil {
		return "", 0, 0, fmt.Errorf("bus/wal: IDENTIFY_SYSTEM: %w", err)
	}
	if len(results) == 0 || len(results[0].Rows) == 0 || len(results[0].Rows[0]) < 3 {
		return "", 0, 0, errors.New("bus/wal: IDENTIFY_SYSTEM returned empty result")
	}
	row := results[0].Rows[0]
	systemID = string(row[0])
	timeline, _ = strconv.ParseInt(string(row[1]), 10, 64)
	xlogPos, err = ParseLSN(string(row[2]))
	if err != nil {
		return "", 0, 0, fmt.Errorf("bus/wal: IDENTIFY_SYSTEM xlogpos: %w", err)
	}
	return systemID, timeline, xlogPos, nil
}

func (b *WALBus) ensureReplicationSlot(ctx context.Context, pgConn *pgconn.PgConn) (consistentPoint LSN, created bool, err error) {
	var sql string
	if b.temporarySlot {
		sql = fmt.Sprintf("CREATE_REPLICATION_SLOT %s TEMPORARY LOGICAL pgoutput", b.slotName)
	} else {
		sql = fmt.Sprintf("CREATE_REPLICATION_SLOT %s LOGICAL pgoutput", b.slotName)
	}
	results, err := pgConn.Exec(ctx, sql).ReadAll()
	if err != nil {
		var pgErr *pgconn.PgError
		if !b.temporarySlot && errors.As(err, &pgErr) && pgErr.Code == pgCodeDuplicateObject {
			return 0, false, nil
		}
		return 0, false, fmt.Errorf("bus/wal: CREATE_REPLICATION_SLOT %s: %w", b.slotName, err)
	}
	if len(results) > 0 && len(results[0].Rows) > 0 && len(results[0].Rows[0]) >= 2 {
		cp, parseErr := ParseLSN(string(results[0].Rows[0][1]))
		if parseErr == nil {
			consistentPoint = cp
		}
	}
	return consistentPoint, true, nil
}

func (b *WALBus) reconcileStartLSN(sysID string, timeline int64, sysXLogPos, consistentPoint LSN, slotCreated bool) (startLSN LSN, resetReason string, resetFrom, resetTo int64) {
	b.mu.Lock()
	defer b.mu.Unlock()

	prevSys := b.systemID
	prevTL := b.timeline
	prevLSN := b.lastLSN
	hadStream := b.hasStreamed

	b.systemID = sysID
	b.timeline = timeline
	if sysXLogPos > b.serverWALEnd {
		b.serverWALEnd = sysXLogPos
	}

	if hadStream && (prevSys != "" && prevSys != sysID || prevTL != 0 && prevTL != timeline) {
		resetReason = "wal_timeline_changed"
		resetFrom = int64(prevLSN)
		resetTo = int64(consistentPoint)
		if consistentPoint == 0 {
			resetTo = int64(sysXLogPos)
		}
		startLSN = consistentPoint
		if startLSN == 0 {
			startLSN = sysXLogPos
		}
		b.lastLSN = startLSN
		return startLSN, resetReason, resetFrom, resetTo
	}

	if hadStream && slotCreated && prevLSN > 0 {
		// Temporary (or recreated) slot lost continuity between prevLSN and the
		// new slot's consistent_point; emit TopicEpochReset so subscribers resync.
		resetReason = "wal_slot_recreated"
		resetFrom = int64(prevLSN)
		resetTo = int64(consistentPoint)
		if consistentPoint == 0 {
			resetTo = int64(sysXLogPos)
		}
		startLSN = consistentPoint
		if startLSN == 0 {
			startLSN = sysXLogPos
		}
		b.lastLSN = startLSN
		return startLSN, resetReason, resetFrom, resetTo
	}

	if !hadStream && slotCreated && b.startWatermark > 0 && consistentPoint > b.startWatermark {
		// Slot was created after W0 was captured; events between W0 and consistentPoint
		// are not retained by the new slot, so emit TopicEpochReset for clean convergence.
		resetReason = "wal_slot_ahead_of_watermark"
		resetFrom = int64(b.startWatermark)
		resetTo = int64(consistentPoint)
		startLSN = consistentPoint
		b.lastLSN = startLSN
		return startLSN, resetReason, resetFrom, resetTo
	}

	switch {
	case prevLSN > 0:
		startLSN = prevLSN
	case !slotCreated && b.startWatermark > 0:
		startLSN = b.startWatermark
	case consistentPoint > 0:
		startLSN = consistentPoint
	default:
		startLSN = sysXLogPos
	}
	if b.lastLSN == 0 {
		b.lastLSN = startLSN
	}
	return startLSN, "", 0, 0
}

func isSafePGIdent(s string) bool {
	if s == "" || len(s) > maxPGSlotNameLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isLetter := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		isDigit := c >= '0' && c <= '9'
		if i == 0 && !isLetter && c != '_' {
			return false
		}
		if !isLetter && !isDigit && c != '_' {
			return false
		}
	}
	return true
}

func isSafePGSlotName(s string) bool {
	if s == "" || len(s) > maxPGSlotNameLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_') {
			return false
		}
	}
	return true
}

// sanitizeSlotName converts (prefix, nodeID) into a valid, collision-resistant
// PostgreSQL replication slot identifier ([a-z0-9_], max 63 chars).
func sanitizeSlotName(prefix, nodeID string) string {
	clean := func(s string) (string, bool) {
		var b strings.Builder
		modified := false
		for _, r := range strings.ToLower(strings.TrimSpace(s)) {
			switch {
			case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_':
				b.WriteRune(r)
			case r == '-' || r == '.' || r == ' ':
				b.WriteByte('_')
				modified = true
			default:
				modified = true
			}
		}
		return b.String(), modified
	}

	p, _ := clean(prefix)
	if p == "" {
		p = DefaultWALSlotPrefix
	}
	n, mod := clean(nodeID)
	if n == "" {
		n = "node"
		mod = true
	}

	base := p + "_" + n
	if len(base) <= maxPGSlotNameLen && !mod {
		return base
	}

	h := fnv.New32a()
	_, _ = h.Write([]byte(prefix))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(nodeID))
	suffix := fmt.Sprintf("_%08x", h.Sum32())

	maxBase := maxPGSlotNameLen - len(suffix)
	if len(base) > maxBase {
		base = base[:maxBase]
	}
	base = strings.TrimRight(base, "_")
	if base == "" {
		base = p
	}
	return base + suffix
}
