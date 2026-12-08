package backuppg

import (
	"slices"
	"sync"

	"github.com/moooyo/goby/internal/backupformat"
)

type verifiedCatalog struct {
	catalog    Catalog
	migrations []backupformat.MigrationFact
}

type catalogCacheKey struct {
	version int64
	pgMajor int
}

type catalogBaselineCache struct {
	mu      sync.Mutex
	entries map[catalogCacheKey]verifiedCatalog
}

var embeddedCatalogs catalogBaselineCache

func (cache *catalogBaselineCache) load(version int64, schema string) (Catalog, []backupformat.MigrationFact, error) {
	return cache.loadForMajor(version, defaultPGMajor, schema)
}

func (cache *catalogBaselineCache) loadForMajor(version int64, pgMajor int, schema string) (Catalog, []backupformat.MigrationFact, error) {
	if version < 1 || version > 9999 || !identifierPattern.MatchString(schema) {
		return Catalog{}, nil, ErrConfiguration
	}
	if !SupportedPGMajor(pgMajor) {
		return Catalog{}, nil, ErrUnsupported
	}
	key := catalogCacheKey{version: version, pgMajor: pgMajor}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	baseline, ok := cache.entries[key]
	if !ok {
		catalog, migrations, err := readCatalogBaselineForMajor(version, pgMajor)
		if err != nil {
			return Catalog{}, nil, err
		}
		// Only successful embedded versions enter the cache. The large Objects
		// document was authenticated by the loader and is not retained here.
		baseline = verifiedCatalog{catalog: catalog, migrations: migrations}
		if cache.entries == nil {
			cache.entries = make(map[catalogCacheKey]verifiedCatalog)
		}
		cache.entries[key] = baseline
	}
	catalog := cloneCatalog(baseline.catalog)
	catalog.Schema = schema
	return catalog, slices.Clone(baseline.migrations), nil
}

func cloneCatalog(catalog Catalog) Catalog {
	catalog.Tables = slices.Clone(catalog.Tables)
	for index := range catalog.Tables {
		table := &catalog.Tables[index]
		table.Columns = slices.Clone(table.Columns)
		table.PrimaryKey = slices.Clone(table.PrimaryKey)
		table.SortKey = slices.Clone(table.SortKey)
	}
	catalog.Sequences = slices.Clone(catalog.Sequences)
	for index := range catalog.Sequences {
		catalog.Sequences[index].Consumers = slices.Clone(catalog.Sequences[index].Consumers)
	}
	catalog.Constraints = slices.Clone(catalog.Constraints)
	return catalog
}
