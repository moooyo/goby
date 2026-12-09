package library

import (
	"encoding/json"
	"errors"
	"time"

	"github.com/moooyo/goby/internal/library/metadatamodel"
	"github.com/moooyo/goby/internal/metadata"
)

// MetadataValues is the complete administrator-facing value projection.
// Nullable scalars retain absence; collections always encode as arrays or maps.
type MetadataValues struct {
	Name                    string            `json:"Name"`
	SortName                string            `json:"SortName"`
	Overview                string            `json:"Overview"`
	OriginalTitle           string            `json:"OriginalTitle"`
	OfficialRating          string            `json:"OfficialRating"`
	ProductionYear          *int              `json:"ProductionYear"`
	PremiereDate            *time.Time        `json:"PremiereDate"`
	EndDate                 *time.Time        `json:"EndDate"`
	Status                  *string           `json:"Status"`
	CommunityRating         *float64          `json:"CommunityRating"`
	ProviderIDs             map[string]string `json:"ProviderIds"`
	Genres                  []string          `json:"Genres"`
	Tags                    []string          `json:"Tags"`
	Studios                 []string          `json:"Studios"`
	People                  []metadata.Person `json:"People"`
	IndexNumber             *int              `json:"IndexNumber"`
	ParentIndexNumber       *int              `json:"ParentIndexNumber"`
	AirsBeforeSeasonNumber  *int              `json:"AirsBeforeSeasonNumber"`
	AirsAfterSeasonNumber   *int              `json:"AirsAfterSeasonNumber"`
	AirsBeforeEpisodeNumber *int              `json:"AirsBeforeEpisodeNumber"`
	Album                   string            `json:"Album"`
	Artists                 []string          `json:"Artists"`
	AlbumArtists            []string          `json:"AlbumArtists"`
}

func (values MetadataValues) MarshalJSON() ([]byte, error) {
	type wireValues MetadataValues
	return json.Marshal(wireValues(completeMetadataCollections(values)))
}

type MetadataEdit = metadatamodel.Edit

type ItemMetadataDetail struct {
	ItemID         string                     `json:"ItemId"`
	LibraryID      string                     `json:"LibraryId"`
	ParentID       string                     `json:"ParentId"`
	ParentName     string                     `json:"ParentName"`
	Type           string                     `json:"Type"`
	Path           string                     `json:"Path"`
	Name           string                     `json:"Name"`
	IsFolder       bool                       `json:"IsFolder"`
	Revision       string                     `json:"Revision"`
	Automatic      MetadataValues             `json:"Automatic"`
	Effective      MetadataValues             `json:"Effective"`
	Overrides      map[string]json.RawMessage `json:"Overrides"`
	LockedValues   map[string]json.RawMessage `json:"LockedValues"`
	LockedFields   []string                   `json:"LockedFields"`
	EditableFields []string                   `json:"EditableFields"`
	InactiveFields []string                   `json:"InactiveFields"`
	LastEditedBy   string                     `json:"LastEditedBy"`
	LastEditedAt   *time.Time                 `json:"LastEditedAt"`
}

var ErrRevisionConflict = metadatamodel.ErrRevisionConflict

type MetadataValidationError struct {
	Fields map[string]string
}

func (err *MetadataValidationError) Error() string {
	return "invalid metadata edit"
}

func (err *MetadataValidationError) Unwrap() error {
	return ErrInvalidInput
}

func wrapMetadataValidationError(err error) error {
	if err == nil {
		return nil
	}
	var ve *metadatamodel.ValidationError
	if errors.As(err, &ve) {
		return &MetadataValidationError{Fields: ve.Fields}
	}
	return err
}

func toMetadataModelValues(values MetadataValues) metadatamodel.Values {
	var people []metadatamodel.Person
	if values.People != nil {
		people = make([]metadatamodel.Person, len(values.People))
		for i, p := range values.People {
			people[i] = metadatamodel.Person{Name: p.Name, Role: p.Role, Type: p.Type, SortOrder: p.SortOrder}
		}
	}
	return metadatamodel.Values{
		Name:                    values.Name,
		SortName:                values.SortName,
		Overview:                values.Overview,
		OriginalTitle:           values.OriginalTitle,
		OfficialRating:          values.OfficialRating,
		ProductionYear:          values.ProductionYear,
		PremiereDate:            values.PremiereDate,
		EndDate:                 values.EndDate,
		Status:                  values.Status,
		CommunityRating:         values.CommunityRating,
		ProviderIDs:             values.ProviderIDs,
		Genres:                  values.Genres,
		Tags:                    values.Tags,
		Studios:                 values.Studios,
		People:                  people,
		IndexNumber:             values.IndexNumber,
		ParentIndexNumber:       values.ParentIndexNumber,
		AirsBeforeSeasonNumber:  values.AirsBeforeSeasonNumber,
		AirsAfterSeasonNumber:   values.AirsAfterSeasonNumber,
		AirsBeforeEpisodeNumber: values.AirsBeforeEpisodeNumber,
		Album:                   values.Album,
		Artists:                 values.Artists,
		AlbumArtists:            values.AlbumArtists,
	}
}

func fromMetadataModelValues(values metadatamodel.Values) MetadataValues {
	var people []metadata.Person
	if values.People != nil {
		people = make([]metadata.Person, len(values.People))
		for i, p := range values.People {
			people[i] = metadata.Person{Name: p.Name, Role: p.Role, Type: p.Type, SortOrder: p.SortOrder}
		}
	}
	return MetadataValues{
		Name:                    values.Name,
		SortName:                values.SortName,
		Overview:                values.Overview,
		OriginalTitle:           values.OriginalTitle,
		OfficialRating:          values.OfficialRating,
		ProductionYear:          values.ProductionYear,
		PremiereDate:            values.PremiereDate,
		EndDate:                 values.EndDate,
		Status:                  values.Status,
		CommunityRating:         values.CommunityRating,
		ProviderIDs:             values.ProviderIDs,
		Genres:                  values.Genres,
		Tags:                    values.Tags,
		Studios:                 values.Studios,
		People:                  people,
		IndexNumber:             values.IndexNumber,
		ParentIndexNumber:       values.ParentIndexNumber,
		AirsBeforeSeasonNumber:  values.AirsBeforeSeasonNumber,
		AirsAfterSeasonNumber:   values.AirsAfterSeasonNumber,
		AirsBeforeEpisodeNumber: values.AirsBeforeEpisodeNumber,
		Album:                   values.Album,
		Artists:                 values.Artists,
		AlbumArtists:            values.AlbumArtists,
	}
}

const (
	metadataEditMaxBytes    = metadatamodel.EditMaxBytes
	metadataValueMaxBytes   = metadatamodel.ValueMaxBytes
	metadataValueMaxName    = metadatamodel.ValueMaxName
	metadataValueMaxEntries = metadatamodel.ValueMaxEntries
)

var metadataValueFieldNames = metadatamodel.FieldNames()

func normalizeMetadataEdit(edit MetadataEdit, editable []string) (MetadataEdit, error) {
	result, err := metadatamodel.NormalizeEdit(edit, editable)
	return result, wrapMetadataValidationError(err)
}

// decodeMetadataValues accepts the stored internal spelling ProviderIDs and the
// public ProviderIds spelling. The internal spelling wins if both are present.
func decodeMetadataValues(raw []byte) (MetadataValues, error) {
	values, err := metadatamodel.DecodeValues(raw)
	if err != nil {
		return MetadataValues{}, err
	}
	return fromMetadataModelValues(values), nil
}

// composeMetadataValues preserves source fields that this version does not
// understand. Manual values take precedence over retained lock snapshots.
func composeMetadataValues(automatic []byte, overrides, locked map[string]json.RawMessage) (MetadataValues, []byte, error) {
	values, encoded, err := metadatamodel.ComposeValues(automatic, overrides, locked)
	if err != nil {
		return MetadataValues{}, nil, wrapMetadataValidationError(err)
	}
	return fromMetadataModelValues(values), encoded, nil
}

// buildMetadataProjection only replaces fields controlled by an override or a
// lock. Optional source scalars, Kind, and unknown source fields stay intact.
func buildMetadataProjection(localSource []byte, overrides, locked map[string]json.RawMessage, effective MetadataValues) ([]byte, error) {
	encoded, err := metadatamodel.BuildProjection(localSource, overrides, locked, toMetadataModelValues(effective))
	return encoded, wrapMetadataValidationError(err)
}

func knownMetadataValueField(field string) bool {
	return metadatamodel.KnownField(field)
}

func metadataInternalField(field string) string {
	return metadatamodel.InternalFieldName(field)
}

func completeMetadataCollections(values MetadataValues) MetadataValues {
	return fromMetadataModelValues(metadatamodel.CompleteCollections(toMetadataModelValues(values)))
}

func metadataValueObject(values MetadataValues) (map[string]json.RawMessage, error) {
	return metadatamodel.ValueObject(toMetadataModelValues(values))
}

func metadataSourceObject(raw []byte) (map[string]json.RawMessage, error) {
	return metadatamodel.SourceObject(raw)
}

func metadataJSONObject(raw []byte) (map[string]json.RawMessage, error) {
	return metadatamodel.ParseJSONObject(raw)
}

func normalizeMetadataValue(field string, raw json.RawMessage) (json.RawMessage, error) {
	return metadatamodel.NormalizeValue(field, raw)
}

func normalizeMetadataLockValue(field string, raw json.RawMessage) (json.RawMessage, error) {
	return metadatamodel.NormalizeLockValue(field, raw)
}

func metadataStringValue(raw []byte, nonempty bool, maximum int, trim bool) (string, error) {
	return metadatamodel.StringValue(raw, nonempty, maximum, trim)
}

func metadataIntegerValue(raw []byte, minimum, maximum int64) (*int, error) {
	return metadatamodel.IntegerValue(raw, minimum, maximum)
}

func metadataProviderValues(raw []byte) (map[string]string, error) {
	return metadatamodel.ProviderValues(raw)
}

func metadataStringValues(raw []byte) ([]string, error) {
	return metadatamodel.StringValues(raw)
}

func metadataPeopleValues(raw []byte) ([]metadata.Person, error) {
	people, err := metadatamodel.PeopleValues(raw)
	if err != nil {
		return nil, err
	}
	out := make([]metadata.Person, len(people))
	for i, p := range people {
		out[i] = metadata.Person{Name: p.Name, Role: p.Role, Type: p.Type, SortOrder: p.SortOrder}
	}
	return out, nil
}

func metadataDateValue(raw []byte) (*time.Time, error) {
	return metadatamodel.DateValue(raw)
}
