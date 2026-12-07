package backuppg

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"
)

type phase4RuntimeTx struct {
	pgx.Tx
	raw     []byte
	err     error
	queries int
}

func (tx *phase4RuntimeTx) QueryRow(context.Context, string, ...any) pgx.Row {
	tx.queries++
	return phase4RuntimeRow{tx.raw, tx.err}
}

type phase4RuntimeRow struct {
	raw []byte
	err error
}

func (row phase4RuntimeRow) Scan(dest ...any) error {
	if row.err != nil {
		return row.err
	}
	*dest[0].(*[]byte) = row.raw
	return nil
}

func TestValidateSelectedPhase4StatePreservesVersionAndStrictRuntimeBoundary(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := validateSelectedPhase4State(ctx, nil, 1); !errors.Is(err, context.Canceled) {
		t.Fatalf("lost cancellation: %v", err)
	}
	if err := validateSelectedPhase4State(context.Background(), nil, 1); !errors.Is(err, ErrDatabase) {
		t.Fatalf("expected ErrDatabase: %v", err)
	}
	for _, fixture := range []struct {
		name, network  string
		queryErr, want error
	}{
		{name: "sql_valid_invalid_ip", network: `{"BindHost":"999.0.0.1","HttpPort":10096}`, want: ErrSchema},
		{name: "unknown_nested_field", network: `{"BindHost":null,"HttpPort":10096,"Active":true}`, want: ErrSchema},
		{name: "read_failure", queryErr: errors.New("unavailable"), want: ErrDatabase},
		{name: "driver_deadline", queryErr: fmt.Errorf("driver: %w", context.DeadlineExceeded), want: context.DeadlineExceeded},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			raw := []byte(`{"Network":` + fixture.network + `,"Hardware":null,"Threads":null,"H264":null,"HEVC":null,"SoftwareToneMapping":null,"VulkanToneMapping":null,"Transcoding":null,"TranscodingTempPath":null,"SoftwareToneMapOptions":null,"CodecConfigurations":null,"EnableThrottling":null,"ExtractionThreadCount":null,"CodecProfileLimits":null,"SubtitleOptions":null,"GeneratedHLSWindows":null,"EnableVideoPlaybackTranscoding":null,"EnableAudioPlaybackTranscoding":null,"EnablePlaybackRemuxing":null,"MetadataDir":null,"HostStatusEnabled":null,"HostStatusMediaStorage":null}`)
			tx := &phase4RuntimeTx{raw: raw, err: fixture.queryErr}
			if err := validateSelectedPhase4State(context.Background(), tx, 1); !errors.Is(err, fixture.want) {
				t.Fatalf("runtime archive admission=%v want%v", err, fixture.want)
			}
			if tx.queries != 1 {
				t.Fatal("failed runtime check queried notification state")
			}
		})
	}
}
