package adminapi

import (
	"context"
	"errors"
	"fmt"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/platform/storage"
)

type libraryAdminAdapter struct {
	store     catalog.LibraryAdminStore
	notifier  catalog.CatalogNotifier
	mediaRoot string
}

var _ LibraryAdmin = (*libraryAdminAdapter)(nil)

// NewLibraryAdmin wraps a catalog.LibraryAdminStore as a LibraryAdmin with
// mediaRoot storage confinement and direct catalog change notifications.
// Returns nil when store is nil.
func NewLibraryAdmin(store catalog.LibraryAdminStore, notifier catalog.CatalogNotifier, mediaRoot string) LibraryAdmin {
	if store == nil {
		return nil
	}
	return &libraryAdminAdapter{
		store:     store,
		notifier:  notifier,
		mediaRoot: mediaRoot,
	}
}

// SetCatalogNotifier wires or replaces the CatalogNotifier used on library mutations.
func (a *libraryAdminAdapter) SetCatalogNotifier(notifier catalog.CatalogNotifier) {
	if a != nil {
		a.notifier = notifier
	}
}

func (a *libraryAdminAdapter) ListLibraries(ctx context.Context) ([]LibrarySummary, error) {
	if a == nil || a.store == nil {
		return nil, errors.New("library admin: nil store")
	}
	records, err := a.store.ListLibraryAdminRecords(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]LibrarySummary, 0, len(records))
	for _, rec := range records {
		out = append(out, librarySummaryFromRecord(rec))
	}
	return out, nil
}

func (a *libraryAdminAdapter) CreateLibrary(ctx context.Context, input CreateLibraryInput) (LibrarySummary, error) {
	if a == nil || a.store == nil {
		return LibrarySummary{}, errors.New("library admin: nil store")
	}
	if _, err := storage.ValidateStorageURI(a.mediaRoot, input.StorageURI); err != nil {
		return LibrarySummary{}, fmt.Errorf("%w: %v", ErrInvalidStorageURI, err)
	}
	rec, err := a.store.CreateLibraryRecord(ctx, catalog.CreateLibraryRecordParams{
		Name:               input.Name,
		Kind:               string(input.Kind),
		StorageURI:         input.StorageURI,
		AutoPosterEnabled:  input.AutoPosterEnabled,
		AutoPreviewEnabled: input.AutoPreviewEnabled,
	})
	if err != nil {
		return LibrarySummary{}, mapLibraryAdminError(err)
	}
	lib := librarySummaryFromRecord(rec)
	if a.notifier != nil {
		a.notifier.NotifyCatalogChanged(ctx, catalog.CatalogDelta{LibraryID: lib.ID})
	}
	return lib, nil
}

func (a *libraryAdminAdapter) UpdateLibrary(ctx context.Context, libraryID int64, input UpdateLibraryInput) (LibrarySummary, error) {
	if a == nil || a.store == nil {
		return LibrarySummary{}, errors.New("library admin: nil store")
	}
	var schemePtr *string
	if input.DefaultOrderingScheme != nil {
		s := string(*input.DefaultOrderingScheme)
		schemePtr = &s
	}
	rec, err := a.store.UpdateLibraryRecord(ctx, libraryID, catalog.UpdateLibraryRecordParams{
		Name:                  input.Name,
		DefaultOrderingScheme: schemePtr,
		AutoPosterEnabled:     input.AutoPosterEnabled,
		AutoPreviewEnabled:    input.AutoPreviewEnabled,
	})
	if err != nil {
		return LibrarySummary{}, mapLibraryAdminError(err)
	}
	lib := librarySummaryFromRecord(rec)
	if a.notifier != nil {
		a.notifier.NotifyCatalogChanged(ctx, catalog.CatalogDelta{LibraryID: lib.ID})
	}
	return lib, nil
}

func (a *libraryAdminAdapter) DeleteLibrary(ctx context.Context, libraryID int64) error {
	if a == nil || a.store == nil {
		return errors.New("library admin: nil store")
	}
	if err := a.store.DeleteLibraryRecord(ctx, libraryID); err != nil {
		return mapLibraryAdminError(err)
	}
	if a.notifier != nil {
		a.notifier.NotifyCatalogChanged(ctx, catalog.CatalogDelta{LibraryID: libraryID, Deleted: true})
	}
	return nil
}

func librarySummaryFromRecord(rec catalog.LibraryAdminRecord) LibrarySummary {
	return LibrarySummary{
		ID:                    rec.ID,
		Name:                  rec.Name,
		Kind:                  catalog.LibraryKind(rec.Kind),
		StorageURI:            rec.StorageURI,
		DefaultOrderingScheme: catalog.OrderingScheme(rec.DefaultOrderingScheme),
		AutoPosterEnabled:     rec.AutoPosterEnabled,
		AutoPreviewEnabled:    rec.AutoPreviewEnabled,
		ItemCount:             rec.ItemCount,
	}
}

func mapLibraryAdminError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, catalog.ErrLibraryNotFound):
		return ErrLibraryNotFound
	case errors.Is(err, catalog.ErrLibraryNameConflict):
		return ErrLibraryConflict
	default:
		return err
	}
}
