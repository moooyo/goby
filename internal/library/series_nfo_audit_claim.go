package library

import (
	"github.com/moooyo/goby/internal/library/nfoparse"
	"github.com/moooyo/goby/internal/metadata"
	"golang.org/x/text/unicode/norm"
)

// SeriesNFOAuditWarning describes a disagreement, not a verdict on identity.
// The other item, when present, is a separately observed physical directory
// whose own name and year agree with the shared NFO declaration.
type SeriesNFOAuditWarning = nfoparse.SeriesAuditWarning

const (
	seriesNFOTitleYearDisagreement = nfoparse.AuditCodeTitleYearDisagreement
	seriesNFOSharedDeclaration     = nfoparse.AuditCodeSharedDeclaration
)

type seriesNFOAuditClaim struct {
	itemID, directoryID, fileID, directoryTitle string
	directoryYear, year                         int
	titles                                      [2]string
	ids, declaredIDs                            [3]string // IMDb, TMDB, TVDB.
	conflictingIDs                              bool
}

func seriesNFOAuditClaimFromParsed(c nfoparse.SeriesAuditClaim) seriesNFOAuditClaim {
	return seriesNFOAuditClaim{
		itemID:         c.ItemID,
		directoryID:    c.DirectoryID,
		fileID:         c.FileID,
		directoryTitle: c.DirectoryTitle,
		directoryYear:  c.DirectoryYear,
		year:           c.Year,
		titles:         c.Titles,
		ids:            c.IDs,
		declaredIDs:    c.DeclaredIDs,
		conflictingIDs: c.ConflictingIDs,
	}
}

func (claim seriesNFOAuditClaim) toParsed() nfoparse.SeriesAuditClaim {
	return nfoparse.SeriesAuditClaim{
		ItemID:         claim.itemID,
		DirectoryID:    claim.directoryID,
		FileID:         claim.fileID,
		DirectoryTitle: claim.directoryTitle,
		DirectoryYear:  claim.directoryYear,
		Year:           claim.year,
		Titles:         claim.titles,
		IDs:            claim.ids,
		DeclaredIDs:    claim.declaredIDs,
		ConflictingIDs: claim.conflictingIDs,
	}
}

func parseSeriesNFOAuditClaim(data []byte, itemID, directoryID, fileID, leaf string) (seriesNFOAuditClaim, bool) {
	claim, ok := nfoparse.ParseSeriesAuditClaim(data, itemID, directoryID, fileID, leaf, norm.NFC.String)
	if !ok {
		return seriesNFOAuditClaim{}, false
	}
	return seriesNFOAuditClaimFromParsed(claim), true
}

func newSeriesNFOAuditClaim(itemID, directoryID, fileID, leaf string, value *metadata.Metadata) seriesNFOAuditClaim {
	return seriesNFOAuditClaimFromParsed(
		nfoparse.NewSeriesAuditClaim(itemID, directoryID, fileID, leaf, metadataToNFODocument(value), norm.NFC.String),
	)
}

func seriesNFOAuditProviderID(provider, id string) (int, string) {
	return nfoparse.AuditProviderID(provider, id)
}

func seriesNFOAuditTitle(value string) string {
	return nfoparse.SanitizeAuditTitle(value, norm.NFC.String)
}

func seriesNFOAuditNumericID(value string) string {
	return nfoparse.AuditNumericID(value)
}

func (claim seriesNFOAuditClaim) comparable() bool {
	return claim.toParsed().Comparable()
}

func (claim seriesNFOAuditClaim) hasTitle(title string) bool {
	return claim.toParsed().HasTitle(title)
}

func (claim seriesNFOAuditClaim) corroborates(other seriesNFOAuditClaim) bool {
	return claim.toParsed().Corroborates(other.toParsed())
}

// Both sides were proved fresh before calling this function. No number of
// agreeing ID fields makes a declaration independent of its owning document.
func seriesNFOAuditWarnings(claims []seriesNFOAuditClaim) []SeriesNFOAuditWarning {
	parsed := make([]nfoparse.SeriesAuditClaim, len(claims))
	for i, c := range claims {
		parsed[i] = c.toParsed()
	}
	return nfoparse.SeriesAuditWarnings(parsed)
}
