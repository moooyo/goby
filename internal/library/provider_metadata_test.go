package library

import (
	"encoding/json"
	"testing"

	"github.com/moooyo/goby/internal/providers"
)

func TestOnlineMetadataPreservesAdministratorControls(t *testing.T) {
	base := []byte(`{"Name":"Scanner title","SortName":"scanner title","Overview":"Local summary","ProviderIDs":{"Imdb":"tt123"}}`)
	online, err := normalizeOnlineMetadata(providers.Metadata{Selection: providers.Selection{Provider: "tmdb", ID: "42", Type: "Movie"}, Fields: map[string]json.RawMessage{"Name": json.RawMessage(`"Provider title"`), "Overview": json.RawMessage(`"Provider summary"`), "ProviderIds": json.RawMessage(`{"Tmdb":"42"}`)}})
	if err != nil {
		t.Fatal(err)
	}
	automatic, err := mergeOnlineSource(base, online)
	if err != nil {
		t.Fatal(err)
	}
	effective, _, err := composeMetadataValues(automatic, map[string]json.RawMessage{"Name": json.RawMessage(`"Administrator title"`)}, map[string]json.RawMessage{"Overview": json.RawMessage(`"Locked summary"`)})
	if err != nil {
		t.Fatal(err)
	}
	if effective.Name != "Administrator title" || effective.Overview != "Locked summary" || effective.ProviderIDs["Tmdb"] != "42" {
		t.Fatalf("controls did not survive provider merge: %#v", effective)
	}
}

func TestOnlineMetadataRejectsUnknownFieldsAndStructuralParent(t *testing.T) {
	result := providers.Metadata{Selection: providers.Selection{Provider: "tmdb", ID: "42:1:2", Type: "Episode"}, Fields: map[string]json.RawMessage{"Name": json.RawMessage(`"Episode"`), "ParentIndexNumber": json.RawMessage(`99`)}}
	data, err := normalizeOnlineMetadata(result)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	if _, exists := fields["ParentIndexNumber"]; exists {
		t.Fatal("provider changed structural season membership")
	}
	result.Fields["Path"] = json.RawMessage(`"/arbitrary/path"`)
	if _, err := normalizeOnlineMetadata(result); err == nil {
		t.Fatal("accepted unsupported provider field")
	}
}

func TestOnlineMetadataMergesProviderIDsKeyByKeyAndRespectsNFOChanges(t *testing.T) {
	base := []byte(`{"Name":"Local","ProviderIDs":{"Imdb":"tt123","Tmdb":"100"}}`)
	online := []byte(`{"Name":"Online","ProviderIDs":{"Tmdb":"100"}}`)

	merged, err := mergeOnlineSource(base, online)
	if err != nil {
		t.Fatal(err)
	}
	var mergedValues map[string]json.RawMessage
	if err := json.Unmarshal(merged, &mergedValues); err != nil {
		t.Fatal(err)
	}
	ids := decodeProviderIDMap(mergedValues["ProviderIDs"])
	if ids["Imdb"] != "tt123" || ids["Tmdb"] != "100" {
		t.Fatalf("mergeOnlineSource dropped independent base provider ID: %+v", ids)
	}

	// Local NFO changes Tmdb 100 -> 200: stale online Tmdb must be pruned so 200 wins.
	updatedBase := []byte(`{"Name":"Local","ProviderIDs":{"Imdb":"tt123","Tmdb":"200"}}`)
	pruned, didPrune, err := pruneSupersededOnlineProviderIDs(updatedBase, base, online)
	if err != nil || !didPrune {
		t.Fatalf("expected stale online Tmdb to be pruned: didPrune=%t err=%v", didPrune, err)
	}
	remerged, err := mergeOnlineSource(updatedBase, pruned)
	if err != nil {
		t.Fatal(err)
	}
	var remergedValues map[string]json.RawMessage
	if err := json.Unmarshal(remerged, &remergedValues); err != nil {
		t.Fatal(err)
	}
	remergedIDs := decodeProviderIDMap(remergedValues["ProviderIDs"])
	if remergedIDs["Tmdb"] != "200" || remergedIDs["Imdb"] != "tt123" {
		t.Fatalf("newly imported NFO Tmdb ID was overwritten: %+v", remergedIDs)
	}

	// Manual Identify (online Tmdb=300 while local NFO stayed Tmdb=100) must be preserved.
	manualOnline := []byte(`{"Name":"Manual","ProviderIDs":{"Tmdb":"300"}}`)
	kept, didPruneManual, err := pruneSupersededOnlineProviderIDs(base, base, manualOnline)
	if err != nil || didPruneManual {
		t.Fatalf("unchanged local NFO must not prune manual Identify: didPrune=%t err=%v", didPruneManual, err)
	}
	manualMerged, err := mergeOnlineSource(base, kept)
	if err != nil {
		t.Fatal(err)
	}
	var manualValues map[string]json.RawMessage
	if err := json.Unmarshal(manualMerged, &manualValues); err != nil {
		t.Fatal(err)
	}
	if decodeProviderIDMap(manualValues["ProviderIDs"])["Tmdb"] != "300" {
		t.Fatalf("manual Identify Tmdb was lost: %+v", decodeProviderIDMap(manualValues["ProviderIDs"]))
	}
}
