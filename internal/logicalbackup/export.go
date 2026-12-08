package logicalbackup

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"time"
	"unicode/utf8"

	"filippo.io/age"
)

// ExportOptions configures a logical backup Export.
type ExportOptions struct {
	ServerID           string
	ServerVersion      string
	IncludeSecrets     bool
	IncludeCredentials bool
	AgePassphrase      string
	AgeRecipients      []age.Recipient
	MaxBundleBytes     int64
	Now                func() time.Time
}

// Export streams a portable goby.logical.v1 tar+gzip bundle (optionally
// encrypted with filippo.io/age) from src to w.
//
// Each canonical NDJSON stream is emitted once in single-pass order
// (users, watch_state, metadata_overrides, collections, settings) while
// computing its exact SHA-256 digest, byte length, and record count, followed
// by manifest.json as the final tar entry. On Inspect and Import, every
// observed stream digest, byte length, and record count is verified against
// manifest.json before any data is accepted or committed.
//
// Callers must treat bytes written to w as untrusted staging output and
// discard them if Export returns a non-nil error.
func Export(ctx context.Context, w io.Writer, src DataSource, opts ExportOptions) (Manifest, error) {
	if ctx == nil || w == nil || src == nil {
		return Manifest{}, ErrInvalidInput
	}
	if err := ctx.Err(); err != nil {
		return Manifest{}, err
	}

	maxBundle := opts.MaxBundleBytes
	if maxBundle < 0 {
		return Manifest{}, fmt.Errorf("%w: negative max bundle bytes", ErrInvalidInput)
	}
	if maxBundle == 0 {
		maxBundle = MaxBundleBytes
	}

	hasPassphrase := opts.AgePassphrase != ""
	hasRecipients := len(opts.AgeRecipients) > 0
	encrypted := hasPassphrase || hasRecipients

	if (opts.IncludeSecrets || opts.IncludeCredentials) && !encrypted {
		return Manifest{}, ErrSecretsRequireEncryption
	}
	if hasPassphrase && hasRecipients {
		return Manifest{}, fmt.Errorf("%w: age passphrase cannot be combined with age recipients", ErrInvalidInput)
	}
	if hasPassphrase {
		if len(opts.AgePassphrase) > MaxPassphraseBytes || !utf8.ValidString(opts.AgePassphrase) {
			return Manifest{}, fmt.Errorf("%w: invalid age passphrase", ErrInvalidInput)
		}
	}
	for _, r := range opts.AgeRecipients {
		if r == nil {
			return Manifest{}, fmt.Errorf("%w: nil age recipient", ErrInvalidInput)
		}
	}

	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	exportedAt := nowFn().UTC().Truncate(time.Second)
	if exportedAt.IsZero() {
		return Manifest{}, fmt.Errorf("%w: zero export timestamp", ErrInvalidInput)
	}

	cw := &contextWriter{ctx: ctx, dst: w}
	var (
		outerDst  io.Writer = cw
		ageWriter io.WriteCloser
	)
	if encrypted {
		var recipients []age.Recipient
		if hasPassphrase {
			scryptRecip, err := age.NewScryptRecipient(opts.AgePassphrase)
			if err != nil {
				return Manifest{}, fmt.Errorf("%w: configure scrypt recipient: %v", ErrInvalidInput, err)
			}
			scryptRecip.SetWorkFactor(DefaultScryptWorkFactor)
			recipients = []age.Recipient{scryptRecip}
		} else {
			recipients = make([]age.Recipient, len(opts.AgeRecipients))
			copy(recipients, opts.AgeRecipients)
		}
		if err := ctx.Err(); err != nil {
			return Manifest{}, err
		}
		var err error
		ageWriter, err = age.Encrypt(cw, recipients...)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return Manifest{}, ctxErr
			}
			return Manifest{}, fmt.Errorf("logicalbackup: initialize age encryption: %w", err)
		}
		outerDst = &contextWriter{ctx: ctx, dst: ageWriter}
	}

	gzWriter := gzip.NewWriter(outerDst)
	gzWriter.ModTime = exportedAt
	tarWriter := tar.NewWriter(gzWriter)

	manifest := Manifest{
		FormatVersion:       FormatVersion,
		ServerID:            opts.ServerID,
		ServerVersion:       opts.ServerVersion,
		ExportedAt:          exportedAt,
		Encrypted:           encrypted,
		IncludesSecrets:     opts.IncludeSecrets,
		IncludesCredentials: opts.IncludeCredentials,
		Streams:             make(map[string]StreamSummary, len(canonicalStreams)),
	}

	remaining := maxBundle

	writeStream := func(name string, streamFn func(emit func(any) error) error) error {
		summary, err := writeNDJSONStream(ctx, tarWriter, name, exportedAt, &remaining, streamFn)
		if err != nil {
			return err
		}
		manifest.Streams[name] = summary
		return nil
	}

	if err := writeStream(UsersStream, func(emit func(any) error) error {
		return src.StreamUsers(ctx, func(rec UserRecord) error {
			if err := validateUserRecord(rec); err != nil {
				return fmt.Errorf("%w: %v", ErrInvalidInput, err)
			}
			if !opts.IncludeCredentials {
				rec.PasswordHash = ""
			}
			if !rec.CreatedAt.IsZero() {
				rec.CreatedAt = rec.CreatedAt.UTC()
			}
			return emit(rec)
		})
	}); err != nil {
		return Manifest{}, err
	}

	if err := writeStream(WatchStateStream, func(emit func(any) error) error {
		return src.StreamWatchStates(ctx, func(rec WatchStateRecord) error {
			if err := validateWatchStateRecord(rec); err != nil {
				return fmt.Errorf("%w: %v", ErrInvalidInput, err)
			}
			if !rec.LastPlayedAt.IsZero() {
				rec.LastPlayedAt = rec.LastPlayedAt.UTC()
			}
			return emit(rec)
		})
	}); err != nil {
		return Manifest{}, err
	}

	if err := writeStream(MetadataOverridesStream, func(emit func(any) error) error {
		return src.StreamMetadataOverrides(ctx, func(rec MetadataOverrideRecord) error {
			if err := validateMetadataOverrideRecord(rec); err != nil {
				return fmt.Errorf("%w: %v", ErrInvalidInput, err)
			}
			return emit(rec)
		})
	}); err != nil {
		return Manifest{}, err
	}

	if err := writeStream(CollectionsStream, func(emit func(any) error) error {
		return src.StreamCollections(ctx, func(rec CollectionRecord) error {
			if err := validateCollectionRecord(rec); err != nil {
				return fmt.Errorf("%w: %v", ErrInvalidInput, err)
			}
			return emit(rec)
		})
	}); err != nil {
		return Manifest{}, err
	}

	if err := writeStream(SettingsStream, func(emit func(any) error) error {
		return src.StreamSettings(ctx, func(rec SettingRecord) error {
			if err := validateSettingRecord(rec); err != nil {
				return fmt.Errorf("%w: %v", ErrInvalidInput, err)
			}
			if rec.Secret && !opts.IncludeSecrets {
				return nil
			}
			return emit(rec)
		})
	}); err != nil {
		return Manifest{}, err
	}

	manifestBytes, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return Manifest{}, fmt.Errorf("logicalbackup: marshal manifest: %w", err)
	}
	manifestBytes = append(manifestBytes, '\n')
	if int64(len(manifestBytes)) > MaxManifestBytes {
		return Manifest{}, fmt.Errorf("%w: manifest exceeds %d bytes", ErrLimitExceeded, MaxManifestBytes)
	}
	if int64(len(manifestBytes)) > remaining {
		return Manifest{}, fmt.Errorf("%w: bundle exceeds %d bytes", ErrLimitExceeded, maxBundle)
	}
	remaining -= int64(len(manifestBytes))

	if err := writeTarMember(ctx, tarWriter, ManifestFilename, manifestBytes, exportedAt); err != nil {
		return Manifest{}, err
	}

	if err := tarWriter.Close(); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return Manifest{}, ctxErr
		}
		return Manifest{}, fmt.Errorf("logicalbackup: close tar archive: %w", err)
	}
	if err := gzWriter.Close(); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return Manifest{}, ctxErr
		}
		return Manifest{}, fmt.Errorf("logicalbackup: close gzip stream: %w", err)
	}
	if ageWriter != nil {
		if err := ageWriter.Close(); err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return Manifest{}, ctxErr
			}
			return Manifest{}, fmt.Errorf("logicalbackup: finalize age encryption: %w", err)
		}
	}
	if err := ctx.Err(); err != nil {
		return Manifest{}, err
	}
	return manifest, nil
}

func writeNDJSONStream(
	ctx context.Context,
	tw *tar.Writer,
	name string,
	modTime time.Time,
	remainingBundleBytes *int64,
	streamFn func(emit func(any) error) error,
) (StreamSummary, error) {
	if err := ctx.Err(); err != nil {
		return StreamSummary{}, err
	}

	var (
		buf     bytes.Buffer
		hasher  = sha256.New()
		records int64
	)

	err := streamFn(func(rec any) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if records >= MaxRecordsPerStream {
			return fmt.Errorf("%w: stream %s exceeds %d records", ErrLimitExceeded, name, MaxRecordsPerStream)
		}
		encoded, err := json.Marshal(rec)
		if err != nil {
			return fmt.Errorf("logicalbackup: marshal record for %s: %w", name, err)
		}
		if int64(len(encoded)) > MaxRecordBytes {
			return fmt.Errorf("%w: record in %s exceeds %d bytes", ErrLimitExceeded, name, MaxRecordBytes)
		}
		lineLen := int64(len(encoded)) + 1
		if lineLen > *remainingBundleBytes {
			return fmt.Errorf("%w: bundle byte limit exceeded while writing %s", ErrLimitExceeded, name)
		}
		*remainingBundleBytes -= lineLen

		buf.Write(encoded)
		buf.WriteByte('\n')
		hasher.Write(encoded)
		hasher.Write([]byte{'\n'})
		records++
		return nil
	})
	if err != nil {
		return StreamSummary{}, err
	}

	raw := buf.Bytes()
	if err := writeTarMember(ctx, tw, name, raw, modTime); err != nil {
		return StreamSummary{}, err
	}

	return StreamSummary{
		RecordCount: records,
		SHA256:      hex.EncodeToString(hasher.Sum(nil)),
		Bytes:       int64(len(raw)),
	}, nil
}

func writeTarMember(ctx context.Context, tw *tar.Writer, name string, data []byte, modTime time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	hdr := &tar.Header{
		Typeflag: tar.TypeReg,
		Name:     name,
		Mode:     0600,
		Size:     int64(len(data)),
		ModTime:  modTime,
		Format:   tar.FormatUSTAR,
	}
	if err := tw.WriteHeader(hdr); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return fmt.Errorf("logicalbackup: write tar header %s: %w", name, err)
	}
	if len(data) > 0 {
		if _, err := tw.Write(data); err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			return fmt.Errorf("logicalbackup: write tar body %s: %w", name, err)
		}
	}
	return nil
}

type contextWriter struct {
	ctx context.Context
	dst io.Writer
}

func (w *contextWriter) Write(p []byte) (int, error) {
	if err := w.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := w.dst.Write(p)
	if ctxErr := w.ctx.Err(); ctxErr != nil {
		return n, ctxErr
	}
	return n, err
}
