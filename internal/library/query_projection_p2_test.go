package library

import (
	"strings"
	"testing"

	"github.com/moooyo/goby/internal/identity"
)

func TestItemColumnsSpecializationAndResourceDirectSQL(t *testing.T) {
	seriesCols := itemColumnsForItem("Series", true)
	if strings.Contains(seriesCols, "album_ancestors") || strings.Contains(seriesCols, "tv_parent") || strings.Contains(seriesCols, "MusicAlbum") {
		t.Fatalf("Series columns retained unused album or TV parent subqueries: %d bytes", len(seriesCols))
	}
	episodeCols := itemColumnsForItem("Episode", false)
	if strings.Contains(episodeCols, "album_ancestors") || strings.Contains(episodeCols, "MusicAlbum") || !strings.Contains(episodeCols, "tv_parent") {
		t.Fatalf("Episode columns did not keep only TV parent subqueries")
	}
	audioCols := itemColumnsForItem("Audio", false)
	if !strings.Contains(audioCols, "album_ancestors") || strings.Contains(audioCols, "tv_parent") || strings.Contains(audioCols, "MusicAlbum' AND i.is_folder") {
		t.Fatalf("Audio columns did not keep only album ancestry")
	}
	albumCols := itemColumnsForItem("MusicAlbum", true)
	if !strings.Contains(albumCols, "MusicAlbum") || strings.Contains(albumCols, "album_ancestors") || strings.Contains(albumCols, "tv_parent") {
		t.Fatalf("MusicAlbum columns did not keep only album child count")
	}
	if got := itemColumnsForTypes([]string{"Series", "Movie"}); strings.Contains(got, "album_ancestors") || strings.Contains(got, "tv_parent") {
		t.Fatalf("Series+Movie list columns retained unused subqueries")
	}
	if got := itemColumnsForTypes([]string{"UnknownCustomType"}); got != itemColumns {
		t.Fatalf("unknown type list did not preserve full itemColumns")
	}

	maxRating := 5
	access := libraryAccess{
		userID:  "restricted-user-id",
		folders: []string{"lib-1"},
		policy: identity.ManagedPolicy{
			MaxParentalRating: &maxRating,
			BlockedTags:       []string{"secret-tag"},
			BlockUnratedItems: []string{"Movie", "Series"},
		},
	}
	params := &policySQLParameters{arguments: []any{"item-1"}}
	plain := access.directSQLForResources("i", false, false, params)
	if strings.Contains(plain, "item_extra_resources policy_extra") || strings.Contains(plain, "item_theme_resources policy_theme") {
		t.Fatalf("directSQLForResources(false, false) retained auxiliary owner checks")
	}
	if strings.Contains(plain, "restricted-user-id") || strings.Contains(plain, "secret-tag") {
		t.Fatalf("parameterized directSQLForResources embedded policy literals")
	}
	full := access.directSQLForResources("i", true, true, &policySQLParameters{arguments: []any{"item-1"}})
	if !strings.Contains(full, "item_extra_resources policy_extra") || !strings.Contains(full, "item_theme_resources policy_theme") {
		t.Fatalf("directSQLForResources(true, true) omitted auxiliary owner checks")
	}
	if len(plain) >= len(full)-5000 {
		t.Fatalf("expected plain directSQL (%dB) to be much smaller than full (%dB)", len(plain), len(full))
	}
}
