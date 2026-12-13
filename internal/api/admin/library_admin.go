package adminapi

import (
	"context"
	"errors"
	"fmt"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/platform/bus"
	"github.com/moooyo/goby/internal/platform/storage"
)

type libraryAdminAdapter struct {
	store     catalog.LibraryAdminStore
	eventBus  bus.Bus
	mediaRoot string
}

var _ LibraryAdmin = (*libraryAdminAdapter)(nil)

type txCatalogDeltaStore interface {
	SetEventBus(b bus.Bus)
	PublishesCatalogDeltaInTx() bool
}

// NewLibraryAdmin wraps a catalog.LibraryAdminStore as a LibraryAdmin with
// mediaRoot storage confinement and catalog-delta event publishing.
// Returns nil when store is nil.
func NewLibraryAdmin(store catalog.LibraryAdminStore, eventBus bus.Bus, mediaRoot string) LibraryAdmin {
	if store == nil {
		return nil
	}
	if txStore, ok := store.(txCatalogDeltaStore); ok {
		txStore.SetEventBus(eventBus)
	}
	return &libraryAdminAdapter{
		store:     store,
		eventBus:  eventBus,
		mediaRoot: mediaRoot,
	}
}

func (a *libraryAdminAdapter) publishesInTx() bool {
	txStore, ok := a.store.(txCatalogDeltaStore)
	return ok && txStore.PublishesCatalogDeltaInTx()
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
	if _, err := storage.ResolveStorageDir(a.mediaRoot, input.StorageURI); err != nil {
		return LibrarySummary{}, fmt.Errorf("%w: %v", ErrInvalidStorageURI, err)
	}
	rec, err := a.store.CreateLibraryRecord(ctx, input.Name, input.Kind, input.StorageURI)
	if err != nil {
		return LibrarySummary{}, mapLibraryAdminError(err)
	}
	lib := librarySummaryFromRecord(rec)
	if a.eventBus != nil && !a.publishesInTx() {
		_ = a.eventBus.Publish(ctx, bus.TopicCatalogDelta, map[string]any{"library_id": lib.ID})
	}
	return lib, nil
}

func (a *libraryAdminAdapter) UpdateLibrary(ctx context.Context, libraryID int64, input UpdateLibraryInput) (LibrarySummary, error) {
	if a == nil || a.store == nil {
		return LibrarySummary{}, errors.New("library admin: nil store")
	}
	rec, err := a.store.UpdateLibraryRecord(ctx, libraryID, input.Name, input.DefaultOrderingScheme)
	if err != nil {
		return LibrarySummary{}, mapLibraryAdminError(err)
	}
	lib := librarySummaryFromRecord(rec)
	if a.eventBus != nil && !a.publishesInTx() {
		_ = a.eventBus.Publish(ctx, bus.TopicCatalogDelta, map[string]any{"library_id": lib.ID})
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
	if a.eventBus != nil && !a.publishesInTx() {
		_ = a.eventBus.Publish(ctx, bus.TopicCatalogDelta, map[string]any{
			"library_id": libraryID,
			"deleted":    true,
		})
	}
	return nil
}

func librarySummaryFromRecord(rec catalog.LibraryAdminRecord) LibrarySummary {
	return LibrarySummary{
		ID:                    rec.ID,
		Name:                  rec.Name,
		Kind:                  rec.Kind,
		StorageURI:            rec.StorageURI,
		DefaultOrderingScheme: rec.DefaultOrderingScheme,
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
