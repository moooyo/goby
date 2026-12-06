package backuppg

import "testing"

func TestSearchHintsNGramCatalogPreservesSchema93AndAddsPureSQLGINIndexes(t *testing.T) {
	previous, prefix, err := loadCatalog(93, "search_hints_ngram_catalog")
	if err != nil {
		t.Fatal("load the published schema93 catalog", err)
	}
	current, migrations, err := loadCatalog(94, "search_hints_ngram_catalog")
	if err != nil {
		t.Fatal("load the observed schema94 catalog", err)
	}
	if len(prefix) != 93 || len(migrations) != 94 ||
		prefix[92].Name != "0093_managed_metadata_and_host_status.sql" ||
		!equalJSON(prefix, migrations[:93]) || migrations[93].Name != "0094_search_hints_ngram_indexes.sql" ||
		previous.SHA256 == current.SHA256 || !equalJSON(previous.Tables, current.Tables) ||
		!equalJSON(previous.Sequences, current.Sequences) || !equalJSON(previous.Constraints, current.Constraints) {
		t.Fatal("schema94 changed the published schema93 witness, migration prefix, row shapes, or sequence/foreign-key ownership")
	}

	before := backendReviewCatalogObjects(t, 93)
	after := backendReviewCatalogObjects(t, 94)
	beforeKeys := make(map[string]bool, len(before))
	for _, object := range before {
		beforeKeys[object.Kind+":"+object.Name] = true
	}
	added := make(map[string]bool)
	for _, object := range after {
		key := object.Kind + ":" + object.Name
		if !beforeKeys[key] {
			added[key] = true
		}
	}
	wantAdded := map[string]bool{
		"function:goby_search_grams(input text)":           true,
		"relation:items_name_grams_gin_idx":                true,
		"index:items_name_grams_gin_idx":                   true,
		"column:items_name_grams_gin_idx.00001":            true,
		"relation:catalog_entities_name_grams_gin_idx":     true,
		"index:catalog_entities_name_grams_gin_idx":        true,
		"column:catalog_entities_name_grams_gin_idx.00001": true,
	}
	if len(added) != len(wantAdded) {
		t.Fatalf("schema94 added unexpected objects: got=%v want=%v", added, wantAdded)
	}
	for key := range wantAdded {
		if !added[key] {
			t.Fatalf("schema94 missing expected object %s (got=%v)", key, added)
		}
	}
}
