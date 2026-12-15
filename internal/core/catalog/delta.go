package catalog

import "context"

// CatalogDelta describes a committed catalog or asset mutation for in-process
// cache projection, local Tantivy indexing, and SSE notifications.
type CatalogDelta struct {
	LibraryID       int64
	Deleted         bool
	Reindexed       bool
	ItemIDs         []int64
	DeletedItemIDs  []int64
	AssetIDs        []int64
	AssetOnly       bool
	AffectedUserIDs []int64
	InvalidateUsers bool
	Reason          string
	Upserted        int
	MarkedMissing   int
}

// CatalogNotifier receives committed catalog mutations directly in-process.
type CatalogNotifier interface {
	NotifyCatalogChanged(ctx context.Context, delta CatalogDelta)
}

// CatalogNotifierFunc adapts a function to CatalogNotifier.
type CatalogNotifierFunc func(ctx context.Context, delta CatalogDelta)

// NotifyCatalogChanged invokes f(ctx, delta) when f is non-nil.
func (f CatalogNotifierFunc) NotifyCatalogChanged(ctx context.Context, delta CatalogDelta) {
	if f != nil {
		f(ctx, delta)
	}
}
