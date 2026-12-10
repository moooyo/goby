package bus

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// pgoutput test wire encoders matching PostgreSQL 17 logicalrep protocol v1.

func encodeBegin(finalLSN LSN, commitTime time.Time, xid uint32) []byte {
	var buf bytes.Buffer
	buf.WriteByte('B')
	_ = binary.Write(&buf, binary.BigEndian, uint64(finalLSN))
	_ = binary.Write(&buf, binary.BigEndian, uint64(timeToPGMicros(commitTime)))
	_ = binary.Write(&buf, binary.BigEndian, xid)
	return buf.Bytes()
}

func encodeCommit(flags uint8, commitLSN, txEndLSN LSN, commitTime time.Time) []byte {
	var buf bytes.Buffer
	buf.WriteByte('C')
	buf.WriteByte(flags)
	_ = binary.Write(&buf, binary.BigEndian, uint64(commitLSN))
	_ = binary.Write(&buf, binary.BigEndian, uint64(txEndLSN))
	_ = binary.Write(&buf, binary.BigEndian, uint64(timeToPGMicros(commitTime)))
	return buf.Bytes()
}

func encodeRelation(relID uint32, ns, name string, replicaIdent uint8, cols []RelationColumn) []byte {
	var buf bytes.Buffer
	buf.WriteByte('R')
	_ = binary.Write(&buf, binary.BigEndian, relID)
	buf.WriteString(ns)
	buf.WriteByte(0)
	buf.WriteString(name)
	buf.WriteByte(0)
	buf.WriteByte(replicaIdent)
	_ = binary.Write(&buf, binary.BigEndian, uint16(len(cols)))
	for _, c := range cols {
		buf.WriteByte(c.Flags)
		buf.WriteString(c.Name)
		buf.WriteByte(0)
		_ = binary.Write(&buf, binary.BigEndian, c.DataType)
		_ = binary.Write(&buf, binary.BigEndian, c.TypeModifier)
	}
	return buf.Bytes()
}

func writeTuple(buf *bytes.Buffer, cols []TupleColumn) {
	_ = binary.Write(buf, binary.BigEndian, uint16(len(cols)))
	for _, c := range cols {
		buf.WriteByte(byte(c.Kind))
		if c.Kind == TupleColumnText || c.Kind == TupleColumnBinary {
			_ = binary.Write(buf, binary.BigEndian, int32(len(c.Data)))
			buf.Write(c.Data)
		}
	}
}

func textCol(s string) TupleColumn {
	return TupleColumn{Kind: TupleColumnText, Data: []byte(s)}
}

func nullCol() TupleColumn {
	return TupleColumn{Kind: TupleColumnNull}
}

func unchangedCol() TupleColumn {
	return TupleColumn{Kind: TupleColumnUnchanged}
}

func encodeInsert(relID uint32, cols []TupleColumn) []byte {
	var buf bytes.Buffer
	buf.WriteByte('I')
	_ = binary.Write(&buf, binary.BigEndian, relID)
	buf.WriteByte('N')
	writeTuple(&buf, cols)
	return buf.Bytes()
}

func encodeUpdate(relID uint32, oldTag byte, oldCols, newCols []TupleColumn) []byte {
	var buf bytes.Buffer
	buf.WriteByte('U')
	_ = binary.Write(&buf, binary.BigEndian, relID)
	if oldTag == 'K' || oldTag == 'O' {
		buf.WriteByte(oldTag)
		writeTuple(&buf, oldCols)
	}
	buf.WriteByte('N')
	writeTuple(&buf, newCols)
	return buf.Bytes()
}

func encodeDelete(relID uint32, oldTag byte, oldCols []TupleColumn) []byte {
	var buf bytes.Buffer
	buf.WriteByte('D')
	_ = binary.Write(&buf, binary.BigEndian, relID)
	buf.WriteByte(oldTag)
	writeTuple(&buf, oldCols)
	return buf.Bytes()
}

func encodeTruncate(opt uint8, relIDs ...uint32) []byte {
	var buf bytes.Buffer
	buf.WriteByte('T')
	_ = binary.Write(&buf, binary.BigEndian, uint32(len(relIDs)))
	buf.WriteByte(opt)
	for _, id := range relIDs {
		_ = binary.Write(&buf, binary.BigEndian, id)
	}
	return buf.Bytes()
}

func TestLSNParseAndFormat(t *testing.T) {
	cases := []struct {
		in   string
		want LSN
		str  string
	}{
		{"0/0", 0, "0/0"},
		{"0/16B3748", 0x00000000016B3748, "0/16B3748"},
		{"1a/deadbeef", 0x0000001ADEADBEEF, "1A/DEADBEEF"},
	}
	for _, tc := range cases {
		got, err := ParseLSN(tc.in)
		if err != nil {
			t.Fatalf("ParseLSN(%q): %v", tc.in, err)
		}
		if got != tc.want || got.String() != tc.str {
			t.Fatalf("ParseLSN(%q) = %#x (%s), want %#x (%s)", tc.in, got, got.String(), tc.want, tc.str)
		}
	}

	for _, bad := range []string{"", "1234", "/1", "1/", "ZZ/1", "1/100000000"} {
		if _, err := ParseLSN(bad); err == nil {
			t.Fatalf("expected ParseLSN(%q) error", bad)
		}
	}
}

func TestWALWireFramingRoundTrips(t *testing.T) {
	ts := time.Date(2026, 12, 11, 15, 30, 45, 123456000, time.UTC)

	// StandbyStatusUpdate ('r') must be exact 34 bytes.
	wantStatus := StandbyStatusUpdate{
		WALWritePosition: 0x0000000100002000,
		WALFlushPosition: 0x0000000100001800,
		WALApplyPosition: 0x0000000100001800,
		ClientTime:       ts,
		ReplyRequested:   true,
	}
	encodedStatus := EncodeStandbyStatusUpdate(wantStatus)
	if len(encodedStatus) != 34 {
		t.Fatalf("StandbyStatusUpdate len = %d, want 34", len(encodedStatus))
	}
	gotStatus, err := ParseStandbyStatusUpdate(encodedStatus)
	if err != nil {
		t.Fatalf("ParseStandbyStatusUpdate: %v", err)
	}
	if gotStatus.WALWritePosition != wantStatus.WALWritePosition ||
		gotStatus.WALFlushPosition != wantStatus.WALFlushPosition ||
		gotStatus.WALApplyPosition != wantStatus.WALApplyPosition ||
		!gotStatus.ClientTime.Equal(ts) ||
		gotStatus.ReplyRequested != wantStatus.ReplyRequested {
		t.Fatalf("StandbyStatusUpdate roundtrip mismatch: got=%+v want=%+v", gotStatus, wantStatus)
	}

	// PrimaryKeepaliveMessage ('k')
	wantKA := PrimaryKeepaliveMessage{
		ServerWALEnd:   0x0000000200004000,
		ServerTime:     ts,
		ReplyRequested: true,
	}
	gotKA, err := ParsePrimaryKeepalive(EncodePrimaryKeepalive(wantKA))
	if err != nil {
		t.Fatalf("ParsePrimaryKeepalive: %v", err)
	}
	if gotKA.ServerWALEnd != wantKA.ServerWALEnd || !gotKA.ServerTime.Equal(ts) || !gotKA.ReplyRequested {
		t.Fatalf("PrimaryKeepalive roundtrip mismatch: got=%+v want=%+v", gotKA, wantKA)
	}

	// XLogData ('w')
	wantXLog := XLogData{
		WALStart:     0x1000,
		ServerWALEnd: 0x2000,
		ServerTime:   ts,
		WALData:      []byte("pgoutput-bytes"),
	}
	gotXLog, err := ParseXLogData(EncodeXLogData(wantXLog))
	if err != nil {
		t.Fatalf("ParseXLogData: %v", err)
	}
	if gotXLog.WALStart != wantXLog.WALStart ||
		gotXLog.ServerWALEnd != wantXLog.ServerWALEnd ||
		!gotXLog.ServerTime.Equal(ts) ||
		string(gotXLog.WALData) != string(wantXLog.WALData) {
		t.Fatalf("XLogData roundtrip mismatch: got=%+v want=%+v", gotXLog, wantXLog)
	}
}

func TestPGOutputBinaryDecoderAllMessageTypes(t *testing.T) {
	ts := time.Date(2026, 12, 11, 16, 0, 0, 500000000, time.UTC)

	// Begin ('B')
	m, err := DecodePGOutput(encodeBegin(0x100, ts, 999))
	if err != nil {
		t.Fatalf("decode Begin: %v", err)
	}
	bm, ok := m.(*BeginMessage)
	if !ok || bm.FinalLSN != 0x100 || bm.Xid != 999 || !bm.CommitTime.Equal(ts) {
		t.Fatalf("unexpected BeginMessage: %#v", m)
	}

	// Relation ('R')
	relBytes := encodeRelation(16384, "public", "users", 'f', []RelationColumn{
		{Flags: 1, Name: "id", DataType: 20, TypeModifier: -1},
		{Flags: 0, Name: "disabled", DataType: 16, TypeModifier: -1},
		{Flags: 0, Name: "policy_version", DataType: 23, TypeModifier: -1},
		{Flags: 0, Name: "auth_gen", DataType: 20, TypeModifier: -1},
	})
	m, err = DecodePGOutput(relBytes)
	if err != nil {
		t.Fatalf("decode Relation: %v", err)
	}
	rm, ok := m.(*RelationMessage)
	if !ok || rm.RelationID != 16384 || rm.Namespace != "public" || rm.RelationName != "users" || rm.ReplicaIdentity != 'f' || len(rm.Columns) != 4 {
		t.Fatalf("unexpected RelationMessage: %#v", m)
	}

	// Insert ('I') with text, null, and unchanged TOAST columns
	insBytes := encodeInsert(16384, []TupleColumn{textCol("42"), nullCol(), unchangedCol(), textCol("5")})
	m, err = DecodePGOutput(insBytes)
	if err != nil {
		t.Fatalf("decode Insert: %v", err)
	}
	im, ok := m.(*InsertMessage)
	if !ok || im.RelationID != 16384 || len(im.Tuple.Columns) != 4 ||
		string(im.Tuple.Columns[0].Data) != "42" ||
		im.Tuple.Columns[1].Kind != TupleColumnNull ||
		im.Tuple.Columns[2].Kind != TupleColumnUnchanged ||
		string(im.Tuple.Columns[3].Data) != "5" {
		t.Fatalf("unexpected InsertMessage: %#v", m)
	}

	// Update ('U') with OldTuple ('O') + NewTuple ('N')
	updBytes := encodeUpdate(16384, 'O',
		[]TupleColumn{textCol("42"), textCol("f"), textCol("1"), textCol("2")},
		[]TupleColumn{textCol("42"), textCol("t"), textCol("2"), textCol("3")},
	)
	m, err = DecodePGOutput(updBytes)
	if err != nil {
		t.Fatalf("decode Update: %v", err)
	}
	um, ok := m.(*UpdateMessage)
	if !ok || um.OldTupleType != 'O' || um.OldTuple == nil || um.NewTuple == nil ||
		string(um.OldTuple.Columns[3].Data) != "2" || string(um.NewTuple.Columns[3].Data) != "3" {
		t.Fatalf("unexpected UpdateMessage: %#v", m)
	}

	// Delete ('D') with Key tuple ('K')
	delBytes := encodeDelete(16384, 'K', []TupleColumn{textCol("42")})
	m, err = DecodePGOutput(delBytes)
	if err != nil {
		t.Fatalf("decode Delete: %v", err)
	}
	dm, ok := m.(*DeleteMessage)
	if !ok || dm.OldTupleType != 'K' || string(dm.OldTuple.Columns[0].Data) != "42" {
		t.Fatalf("unexpected DeleteMessage: %#v", m)
	}

	// Truncate ('T')
	m, err = DecodePGOutput(encodeTruncate(1, 16384, 16385))
	if err != nil {
		t.Fatalf("decode Truncate: %v", err)
	}
	tm, ok := m.(*TruncateMessage)
	if !ok || tm.Option != 1 || len(tm.RelationIDs) != 2 || tm.RelationIDs[1] != 16385 {
		t.Fatalf("unexpected TruncateMessage: %#v", m)
	}

	// Commit ('C')
	m, err = DecodePGOutput(encodeCommit(0, 0x200, 0x240, ts))
	if err != nil {
		t.Fatalf("decode Commit: %v", err)
	}
	cm, ok := m.(*CommitMessage)
	if !ok || cm.CommitLSN != 0x200 || cm.TransactionEndLSN != 0x240 || !cm.CommitTime.Equal(ts) {
		t.Fatalf("unexpected CommitMessage: %#v", m)
	}

	// Corrupted / truncated frames return errors without panicking.
	for _, bad := range [][]byte{{}, {'X'}, {'B', 0, 1}, {'I', 0, 0, 0, 1, 'Z'}, {'D', 0, 0, 0, 1, 'X'}} {
		if _, err := DecodePGOutput(bad); err == nil {
			t.Fatalf("expected error decoding malformed payload %x", bad)
		}
	}
}

func TestWALTranslatorCoreTablesAndTransactions(t *testing.T) {
	ctx := context.Background()
	ts := time.Date(2026, 12, 11, 18, 0, 0, 0, time.UTC)

	wb, err := NewWALBusDeferred(WALConfig{
		NodeID: "node-wal-1",
	})
	if err != nil {
		t.Fatalf("NewWALBusDeferred: %v", err)
	}
	defer func() { _ = wb.Close() }()

	var (
		mu      sync.Mutex
		revEvs  []Event
		catEvs  []Event
		psEvs   []Event
		rstEvs  []Event
	)
	wb.Subscribe(TopicRevocation, func(_ context.Context, ev Event) {
		mu.Lock()
		revEvs = append(revEvs, ev)
		mu.Unlock()
	})
	wb.Subscribe(TopicCatalogDelta, func(_ context.Context, ev Event) {
		mu.Lock()
		catEvs = append(catEvs, ev)
		mu.Unlock()
	})
	wb.Subscribe(TopicPlaystate, func(_ context.Context, ev Event) {
		mu.Lock()
		psEvs = append(psEvs, ev)
		mu.Unlock()
	})
	wb.Subscribe(TopicEpochReset, func(_ context.Context, ev Event) {
		mu.Lock()
		rstEvs = append(rstEvs, ev)
		mu.Unlock()
	})

	feed := func(lsn LSN, walData []byte) {
		t.Helper()
		if err := wb.ProcessXLogData(ctx, XLogData{
			WALStart:     lsn,
			ServerWALEnd: lsn + LSN(len(walData)),
			ServerTime:   ts,
			WALData:      walData,
		}); err != nil {
			t.Fatalf("ProcessXLogData(%#x): %v", lsn, err)
		}
	}

	// Register relation schemas for core state tables.
	feed(0x100, encodeRelation(1, "public", "users", 'f', []RelationColumn{
		{Flags: 1, Name: "id"},
		{Name: "disabled"},
		{Name: "policy_version"},
		{Name: "auth_gen"},
		{Name: "ui_prefs"},
	}))
	feed(0x120, encodeRelation(2, "public", "revocations", 'f', []RelationColumn{
		{Flags: 1, Name: "id"},
		{Name: "scope"},
		{Name: "target_id"},
		{Name: "min_epoch"},
		{Name: "expires_at"},
	}))
	feed(0x140, encodeRelation(3, "public", "catalog_items", 'd', []RelationColumn{
		{Flags: 1, Name: "id"},
		{Name: "library_id"},
		{Name: "title"},
	}))
	feed(0x160, encodeRelation(4, "public", "media_assets", 'd', []RelationColumn{
		{Flags: 1, Name: "id"},
		{Name: "library_id"},
	}))
	feed(0x180, encodeRelation(5, "public", "catalog_metadata", 'd', []RelationColumn{
		{Flags: 1, Name: "item_id"},
		{Name: "overview"},
	}))
	feed(0x1A0, encodeRelation(6, "public", "user_item_state", 'd', []RelationColumn{
		{Flags: 1, Name: "user_id"},
		{Flags: 1, Name: "item_id"},
		{Name: "watched"},
		{Name: "position_ms"},
		{Name: "play_count"},
		{Name: "favorite"},
		{Name: "last_played_at"},
	}))

	// Tx 1: users auth_gen bump + unrelated users ui_prefs update (should be suppressed!) + revocations insert
	feed(0x200, encodeBegin(0x280, ts, 101))
	feed(0x210, encodeUpdate(1, 'O',
		[]TupleColumn{textCol("7"), textCol("f"), textCol("1"), textCol("1"), textCol("{}")},
		[]TupleColumn{textCol("7"), textCol("t"), textCol("2"), textCol("2"), textCol("{}")},
	))
	// Unrelated profile edit (auth_gen/disabled/policy_version identical -> no revocation event)
	feed(0x220, encodeUpdate(1, 'O',
		[]TupleColumn{textCol("8"), textCol("f"), textCol("1"), textCol("1"), textCol(`{"theme":"dark"}`)},
		[]TupleColumn{textCol("8"), textCol("f"), textCol("1"), textCol("1"), textCol(`{"theme":"light"}`)},
	))
	feed(0x230, encodeInsert(2, []TupleColumn{
		textCol("55"), textCol("session"), textCol("9001"), textCol("0"), textCol("2026-12-11 20:00:00+00"),
	}))

	// Before Commit, zero events must be dispatched!
	mu.Lock()
	if len(revEvs) != 0 {
		t.Fatalf("events dispatched before Commit: %d", len(revEvs))
	}
	mu.Unlock()

	feed(0x280, encodeCommit(0, 0x280, 0x290, ts))

	mu.Lock()
	if len(revEvs) != 2 {
		t.Fatalf("revocation events after Tx1 commit = %d, want 2: %+v", len(revEvs), revEvs)
	}
	var rev1 walRevocationPayload
	if err := json.Unmarshal(revEvs[0].Payload, &rev1); err != nil {
		t.Fatalf("unmarshal rev1: %v", err)
	}
	if rev1.Scope != "user" || rev1.TargetID != 7 || rev1.AuthState == nil ||
		rev1.AuthState.UserID != 7 || rev1.AuthState.AuthGen != 2 || !rev1.AuthState.Disabled || rev1.AuthState.PolicyVersion != 2 {
		t.Fatalf("unexpected users revocation payload: %+v", rev1)
	}
	if revEvs[0].Seq != 0x290 {
		t.Fatalf("rev1.Seq = %#x, want 0x290", revEvs[0].Seq)
	}

	var rev2 walRevocationPayload
	if err := json.Unmarshal(revEvs[1].Payload, &rev2); err != nil {
		t.Fatalf("unmarshal rev2: %v", err)
	}
	if rev2.Scope != "session" || rev2.TargetID != 9001 || rev2.ExpiresAt.IsZero() {
		t.Fatalf("unexpected revocations insert payload: %+v", rev2)
	}
	mu.Unlock()

	// Tx 2: catalog_items + media_assets + catalog_metadata -> TopicCatalogDelta, user_item_state -> TopicPlaystate
	feed(0x300, encodeBegin(0x380, ts.Add(time.Second), 102))
	feed(0x310, encodeInsert(3, []TupleColumn{textCol("500"), textCol("3"), textCol("Dune")}))
	feed(0x320, encodeUpdate(4, 0, nil, []TupleColumn{textCol("700"), textCol("3")}))
	feed(0x330, encodeUpdate(5, 0, nil, []TupleColumn{textCol("500"), textCol("Updated overview")}))
	feed(0x340, encodeInsert(6, []TupleColumn{
		textCol("7"), textCol("500"), textCol("t"), textCol("0"), textCol("1"), textCol("t"), textCol("2026-12-11 18:00:01+00"),
	}))
	feed(0x380, encodeCommit(0, 0x380, 0x3A0, ts.Add(time.Second)))

	mu.Lock()
	if len(catEvs) != 3 {
		t.Fatalf("catalog delta events = %d, want 3", len(catEvs))
	}
	var c0, c1, c2 walCatalogDeltaPayload
	_ = json.Unmarshal(catEvs[0].Payload, &c0)
	_ = json.Unmarshal(catEvs[1].Payload, &c1)
	_ = json.Unmarshal(catEvs[2].Payload, &c2)
	if c0.LibraryID != 3 || c0.ItemID != 500 {
		t.Fatalf("catalog_items delta mismatch: %+v", c0)
	}
	if c1.LibraryID != 3 || c1.AssetID != 700 {
		t.Fatalf("media_assets delta mismatch: %+v", c1)
	}
	if c2.ItemID != 500 {
		t.Fatalf("catalog_metadata delta mismatch: %+v", c2)
	}

	if len(psEvs) != 1 {
		t.Fatalf("playstate events = %d, want 1", len(psEvs))
	}
	var ps walPlaystatePayload
	if err := json.Unmarshal(psEvs[0].Payload, &ps); err != nil {
		t.Fatalf("unmarshal playstate: %v", err)
	}
	if ps.UserID != 7 || ps.ItemID != 500 || !ps.Watched || ps.PositionMS != 0 || ps.PlayCount != 1 || !ps.Favorite || ps.LastPlayedUnix != ts.Add(time.Second).UnixMilli() {
		t.Fatalf("user_item_state payload mismatch: %+v", ps)
	}
	mu.Unlock()

	// Tx 3: TRUNCATE on catalog_items emits TopicEpochReset
	feed(0x400, encodeBegin(0x420, ts.Add(2*time.Second), 103))
	feed(0x410, encodeTruncate(0, 3))
	feed(0x420, encodeCommit(0, 0x420, 0x430, ts.Add(2*time.Second)))

	mu.Lock()
	if len(rstEvs) != 1 {
		t.Fatalf("expected 1 TopicEpochReset on Truncate, got %d", len(rstEvs))
	}
	mu.Unlock()
}

func TestWALBusSlotInvalidationAndContinuityEpochReset(t *testing.T) {
	ctx := context.Background()
	wb, err := NewWALBusDeferred(WALConfig{
		NodeID: "node-wal-reset",
	})
	if err != nil {
		t.Fatalf("NewWALBusDeferred: %v", err)
	}
	defer func() { _ = wb.Close() }()

	var resets []EpochResetPayload
	wb.Subscribe(TopicEpochReset, func(_ context.Context, ev Event) {
		var p EpochResetPayload
		if err := json.Unmarshal(ev.Payload, &p); err == nil {
			resets = append(resets, p)
		}
	})

	// 1. PG 55000 slot invalidation triggers TopicEpochReset.
	wb.mu.Lock()
	wb.lastLSN = 0x1000
	wb.serverWALEnd = 0x5000
	wb.mu.Unlock()

	if !wb.HandleReplicationError(ctx, &pgconn.PgError{Code: pgCodeObjectNotInState, Message: "can no longer get changes from replication slot"}) {
		t.Fatal("expected HandleReplicationError to emit TopicEpochReset on 55000")
	}
	// 2. PG 58P01 WAL segment removed triggers TopicEpochReset.
	if !wb.HandleReplicationError(ctx, &pgconn.PgError{Code: pgCodeUndefinedFile, Message: "requested WAL segment has already been removed"}) {
		t.Fatal("expected HandleReplicationError to emit TopicEpochReset on 58P01")
	}
	// 3. Transient network error does NOT emit TopicEpochReset.
	if wb.HandleReplicationError(ctx, errors.New("connection reset by peer")) {
		t.Fatal("transient network error should not emit TopicEpochReset directly")
	}

	if len(resets) != 2 || resets[0].Reason != "wal_slot_invalidated" || resets[1].Reason != "wal_segment_removed" {
		t.Fatalf("unexpected resets: %+v", resets)
	}
	if resets[0].FromSeq != 0x1000 || resets[0].ToSeq != 0x5000 {
		t.Fatalf("unexpected reset LSN bounds: %+v", resets[0])
	}

	// 4. Temporary slot recreation after disconnect detects LSN continuity gap -> TopicEpochReset.
	wb.mu.Lock()
	wb.hasStreamed = true
	wb.systemID = "sys-1"
	wb.timeline = 1
	wb.lastLSN = 0x2000
	wb.mu.Unlock()

	startLSN, reason, fromSeq, toSeq := wb.reconcileStartLSN("sys-1", 1, 0x3500, 0x3400, true)
	if startLSN != 0x3400 || reason != "wal_slot_recreated" || fromSeq != 0x2000 || toSeq != 0x3400 {
		t.Fatalf("reconcileStartLSN(recreated) = (%#x, %q, %#x, %#x)", startLSN, reason, fromSeq, toSeq)
	}

	// 5. Timeline change after failover triggers wal_timeline_changed.
	startLSN, reason, fromSeq, toSeq = wb.reconcileStartLSN("sys-1", 2, 0x4000, 0x3900, false)
	if startLSN != 0x3900 || reason != "wal_timeline_changed" || fromSeq != 0x3400 || toSeq != 0x3900 {
		t.Fatalf("reconcileStartLSN(timeline) = (%#x, %q, %#x, %#x)", startLSN, reason, fromSeq, toSeq)
	}
}

func TestWALBusEphemeralZeroOutboxAndSlotSanitization(t *testing.T) {
	ctx := context.Background()
	wb, err := NewWALBusDeferred(WALConfig{
		NodeID:      "Goby-Prod.Node-01.us-east-1.very-long-hostname-exceeding-63-chars",
		SlotPrefix:  "goby_wal",
		Publication: "goby_state_pub",
	})
	if err != nil {
		t.Fatalf("NewWALBusDeferred: %v", err)
	}
	defer func() { _ = wb.Close() }()

	if slot := wb.SlotName(); len(slot) > maxPGSlotNameLen || !isSafePGSlotName(slot) {
		t.Fatalf("invalid sanitized slot name %q (len=%d)", slot, len(slot))
	}

	var notifyCount atomic.Int32
	var gotTopics []Topic
	wb.execNotifyFn = func(ctx context.Context, channel, payload string) error {
		if channel != walNotifyChannel {
			t.Errorf("unexpected channel %q, want %q", channel, walNotifyChannel)
		}
		notifyCount.Add(1)
		wb.handleSignalPayload(ctx, payload)
		return nil
	}

	for _, topic := range []Topic{TopicJobsWakeup, TopicLiveSession, TopicWorkerState, TopicSeekPreempt} {
		wb.Subscribe(topic, func(_ context.Context, ev Event) {
			if ev.Seq != 0 {
				t.Errorf("ephemeral topic %s had non-zero Seq %d", ev.Topic, ev.Seq)
			}
			gotTopics = append(gotTopics, ev.Topic)
		})
		if err := wb.Publish(ctx, topic, map[string]string{"topic": string(topic)}); err != nil {
			t.Fatalf("Publish(%s): %v", topic, err)
		}
	}
	if notifyCount.Load() != 4 || len(gotTopics) != 4 {
		t.Fatalf("ephemeral notify count=%d received=%d, want 4/4", notifyCount.Load(), len(gotTopics))
	}

	_ = wb.Close()
	if err := wb.Publish(ctx, TopicJobsWakeup, nil); !errors.Is(err, ErrClosed) {
		t.Fatalf("Publish after Close = %v, want ErrClosed", err)
	}
}
