package library

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/jackc/pgx/v5"
	"github.com/moooyo/goby/internal/primaryio"
)

type imageContentWorkResult struct {
	reader io.ReadCloser
	image  Image
	err    error
}

func runImageContentWorker(ctx context.Context, work func() (io.ReadCloser, Image, error)) (io.ReadCloser, Image, error) {
	if err := ctx.Err(); err != nil {
		return nil, Image{}, err
	}
	select {
	case publicImageWorkers <- struct{}{}:
	case <-ctx.Done():
		return nil, Image{}, ctx.Err()
	}
	result := make(chan imageContentWorkResult)
	go func() {
		defer func() { <-publicImageWorkers }()
		if ctx.Err() != nil {
			return
		}
		reader, image, err := work()
		if err != nil && reader != nil {
			_ = reader.Close()
			reader = nil
		}
		select {
		case result <- imageContentWorkResult{reader: reader, image: image, err: err}:
		case <-ctx.Done():
			if reader != nil {
				_ = reader.Close()
			}
		}
	}()
	select {
	case outcome := <-result:
		if err := ctx.Err(); err != nil {
			if outcome.reader != nil {
				_ = outcome.reader.Close()
			}
			return nil, Image{}, err
		}
		return outcome.reader, outcome.image, outcome.err
	case <-ctx.Done():
		return nil, Image{}, ctx.Err()
	}
}

func (s *Store) readStoredImageSnapshotFor(ctx context.Context, subject Subject, itemID, imageType string, index int) (storedImage, error) {
	tx, access, err := s.beginSubjectRead(ctx, subject)
	if err != nil {
		return storedImage{}, err
	}
	defer rollback(tx)
	stored, err := scanStoredImage(tx.QueryRow(ctx, "SELECT "+storedImageColumns+storedImageSource+`
		WHERE i.id=$1 AND im.image_type=$2 AND im.image_index=$3 AND `+access.directSQL("i"), itemID, imageType, index))
	if errors.Is(err, pgx.ErrNoRows) {
		return storedImage{}, ErrNotFound
	}
	if err != nil {
		return storedImage{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return storedImage{}, fmt.Errorf("complete authorized image source read: %w", err)
	}
	return stored, nil
}

func (s *Store) openSidecarImageContentFor(ctx context.Context, subject Subject, itemID, imageType string, index int) (io.ReadCloser, Image, error) {
	return s.openSidecarImageContent(ctx, func(work context.Context) (storedImage, error) {
		return s.readStoredImageSnapshotFor(work, subject, itemID, imageType, index)
	})
}

func (s *Store) openSidecarImageContent(ctx context.Context, readSnapshot func(context.Context) (storedImage, error)) (io.ReadCloser, Image, error) {
	return runImageContentWorker(ctx, func() (_ io.ReadCloser, image Image, resultErr error) {
		stored, err := readSnapshot(ctx)
		if err != nil {
			return nil, Image{}, err
		}
		if s.metadataStore != nil {
			if data, ok, readErr := s.metadataStore.ReadArtwork(stored.Tag, stored.Size); readErr == nil && ok {
				return io.NopCloser(bytes.NewReader(data)), stored.Image, nil
			}
		}
		operation, hint, err := s.prepareSidecarRootIO(ctx, stored.root)
		if err != nil {
			return nil, Image{}, err
		}
		defer func() {
			resultErr = errors.Join(resultErr, operation.Close())
		}()
		var data []byte
		err = operation.Run(ctx, stored.root.id, primaryio.Foreground, func(work context.Context) error {
			if err := s.checkSidecarRootHint(work, hint); err != nil {
				return err
			}
			data, err = s.readStoredImageBytes(work, stored)
			return err
		})
		if err != nil {
			return nil, Image{}, err
		}
		if s.metadataStore != nil {
			_ = s.metadataStore.PutArtwork(stored.Tag, data)
		}
		return io.NopCloser(bytes.NewReader(data)), stored.Image, nil
	})
}
