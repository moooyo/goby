package playstate

import (
	"testing"
	"time"
)

func TestReceiptRetentionBoundAndLateProgress(t *testing.T) {
	m := NewMemoryStore()
	now := time.Now().UTC()
	cutoff := now.Add(-TerminalReceiptRetention).UnixMilli()
	for i := int64(1); i <= receiptBatch+1; i++ {
		op := FormatPlaybackID(i)
		m.receipts[i] = TerminalReceipt{UserID: 1, PlaybackID: i, TerminalOpID: op, CommittedAtUnixMS: cutoff - 1}
		m.terminalOps[userOpKey{userID: 1, opID: op}] = i
	}
	m.receipts[0] = TerminalReceipt{CommittedAtUnixMS: cutoff}
	for _, want := range []int64{receiptBatch, 1, 0} {
		if n, err := m.PruneTerminalReceipts(t.Context(), now); n != want || err != nil {
			t.Fatalf("pruned %d, want %d: %v", n, want, err)
		}
	}
	if len(m.receipts) != 1 || len(m.terminalOps) != 0 {
		t.Fatal("receipt or operation lifetime mismatch")
	}
	if err := m.UpsertProgressBatch(t.Context(), []ProgressDelta{{PlaybackID: 1, UserID: 1, ItemID: 2, PositionMS: 1000, LastPlayedUnix: now.UnixMilli()}}); err != nil {
		t.Fatal(err)
	}
	if len(m.data) != 0 {
		t.Fatal("late progress resurrected an expired instance")
	}
}
