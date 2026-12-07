package backuppg

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

func TestValidateBackgroundPreviewStatePreservesVersionAndContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := validateBackgroundPreviewState(ctx, nil, 1); !errors.Is(err, context.Canceled) {
		t.Fatalf("lost cancellation: %v", err)
	}
	if err := validateBackgroundPreviewState(context.Background(), nil, 1); !errors.Is(err, ErrDatabase) {
		t.Fatalf("expected ErrDatabase: %v", err)
	}
	for _, test := range []struct {
		name   string
		err    error
		cancel bool
		want   error
	}{
		{name: "invalid_relations", want: ErrSchema},
		{name: "read_failure", err: errors.New("read failed"), want: ErrDatabase},
		{name: "driver_deadline", err: fmt.Errorf("driver: %w", context.DeadlineExceeded), want: context.DeadlineExceeded},
		{name: "cancelled_invalid_read", cancel: true, want: context.Canceled},
		{name: "cancelled_failed_read", cancel: true, err: errors.New("read interrupted"), want: context.Canceled},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			row := themeStateTestRow{err: test.err}
			if test.cancel {
				row.onScan = cancel
			}
			tx := &themeStateTestTx{row: row}
			if err := validateBackgroundPreviewState(ctx, tx, 57); !errors.Is(err, test.want) {
				t.Fatalf("background recovery result = %v, want %v", err, test.want)
			}
			if tx.queries != 1 {
				t.Fatal("invalid relationships should stop further inspection")
			}
		})
	}
}
