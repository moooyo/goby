package library

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/moooyo/goby/internal/library/catalogmodel"
	"github.com/moooyo/goby/internal/library/ingestparse"
	"github.com/moooyo/goby/internal/library/nfoparse"
	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/metadata"
)

const maxLocalNFOBytes = nfoparse.MaxNFOBytes

type localMetadata struct {
	value      *metadata.Metadata
	hash, path string
	raw        []byte
	pair       *episodePairBinding
}

// localNFOObservation contains only owned bytes and immutable source facts.
// Reading finishes and closes its descriptor before parsing can mutate scan
// warnings or any publication transaction begins.
type localNFOObservation struct {
	disabled bool
	invalid  bool
	path     string
	data     []byte
}

// observeLocalNFO must run inside an admitted metadata phase. The first present
// candidate wins even when invalid, so a less specific file cannot replace it.
func (state *scanState) observeLocalNFO(ctx context.Context, candidates []string, kind string) (localNFOObservation, error) {
	if ctx == nil || state == nil {
		return localNFOObservation{}, ErrUnavailable
	}
	if err := ctx.Err(); err != nil {
		return localNFOObservation{}, err
	}
	if kind == "" {
		return localNFOObservation{}, nil
	}
	if !EffectiveLibraryOptions(state.library).EnableLocalMetadata {
		return localNFOObservation{disabled: true}, nil
	}
	if state.opened == nil {
		return localNFOObservation{}, ErrUnavailable
	}
	for _, candidate := range candidates {
		data, found, invalid, err := readLocalNFO(ctx, state.opened, candidate)
		err = errors.Join(err, ctx.Err())
		if err != nil {
			if fatal := localNFOFatalReadError(ctx, err); fatal != nil {
				return localNFOObservation{}, fatal
			}
			return localNFOObservation{invalid: true}, nil
		}
		if invalid {
			return localNFOObservation{invalid: true}, nil
		}
		if found {
			return localNFOObservation{path: filepath.ToSlash(candidate), data: data}, nil
		}
	}
	return localNFOObservation{}, nil
}

// Ordinary unreadable or replaced NFOs retain their prior metadata. Lifecycle
// failures are checked first so a joined read error cannot conceal uncertain
// descriptor retirement or cancellation of the admitted operation.
func localNFOFatalReadError(ctx context.Context, err error) error {
	if ctx == nil {
		return errors.Join(err, ErrUnavailable)
	}
	err = errors.Join(err, ctx.Err())
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, errSidecarRetirementUnknown) || errors.Is(err, media.ErrProcessRetirementUnknown) {
		return err
	}
	return nil
}

func (state *scanState) applyLocalNFO(observation localNFOObservation, kind string, previous localMetadata) localMetadata {
	local, _ := state.applyScannedNFO(observation, kind, previous, nil)
	return local
}

// A rejected or disabled read can retain a previously accepted source, but a
// merged source may not follow an item ID to different media or ancestry.
func (state *scanState) applyScannedNFO(observation localNFOObservation, kind string, previous localMetadata,
	binding *episodePairBinding) (localMetadata, bool) {
	if kind == "" {
		return localMetadata{}, false
	}
	if previous.value != nil && previous.value.Kind != kind || previous.pair != nil && !previous.pair.same(binding) {
		previous = localMetadata{}
	}
	if observation.disabled {
		return previous, false
	}
	local, err := parseObservedNFO(observation, kind, binding)
	if err != nil {
		state.warnings++
		return previous, true
	}
	local.raw = previous.raw
	return local, false
}

func parseObservedNFO(observation localNFOObservation, kind string, binding *episodePairBinding) (localMetadata, error) {
	if observation.invalid || kind == "" {
		return localMetadata{}, errMetadataIngestInvalidNFO
	}
	if observation.path == "" {
		return localMetadata{}, nil
	}
	var doc nfoparse.Document
	var merged bool
	var err error
	r := bytes.NewReader(observation.data)
	if binding != nil {
		doc, merged, err = nfoparse.ParseEpisode(r, nfoparse.EpisodePair{
			Season: binding.Numbers.Season,
			First:  binding.Numbers.First,
			Last:   binding.Numbers.Last,
		})
	} else {
		doc, err = nfoparse.Parse(r)
	}
	if err != nil || doc.Kind != kind {
		return localMetadata{}, errMetadataIngestInvalidNFO
	}
	local := localMetadata{
		value: nfoDocumentToMetadata(&doc),
		hash:  nfoparse.DigestHex(observation.data),
		path:  observation.path,
	}
	if merged {
		local.pair = binding
	}
	return local, nil
}

func readLocalNFO(ctx context.Context, root *os.Root, path string) ([]byte, bool, bool, error) {
	if ctx == nil || root == nil {
		return nil, false, false, ErrUnavailable
	}
	if err := ctx.Err(); err != nil {
		return nil, false, false, err
	}
	if path == "" || filepath.IsAbs(path) || hasTraversal(path) {
		return nil, false, true, nil
	}
	before, err := root.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, false, nil
	}
	if err != nil {
		return nil, false, false, fmt.Errorf("read local metadata pathname: %w", err)
	}
	if !before.Mode().IsRegular() || before.Size() > maxLocalNFOBytes {
		return nil, false, true, nil
	}
	file, err := openScanFile(root, path)
	if err != nil {
		return nil, false, false, fmt.Errorf("open local metadata safely: %w", err)
	}
	data, invalid, err := readOpenedLocalNFO(ctx, file, before, func() (os.FileInfo, error) { return root.Lstat(path) })
	return data, true, invalid, err
}

type localNFOFile interface {
	io.Reader
	Stat() (os.FileInfo, error)
	Close() error
}

func readOpenedLocalNFO(ctx context.Context, file localNFOFile, before os.FileInfo, currentInfo func() (os.FileInfo, error)) (_ []byte, invalid bool, resultErr error) {
	defer func() { resultErr = errors.Join(resultErr, closePrimarySidecarResource(ctx, file)) }()
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	opened, err := file.Stat()
	if err != nil {
		return nil, false, fmt.Errorf("stat opened local metadata: %w", err)
	}
	if !sameLocalNFOFile(before, opened) || opened.Size() > maxLocalNFOBytes {
		return nil, true, nil
	}
	// Reserve at most one byte past the stat-proved size. A growing file
	// remains invalid, but cannot use another candidate's read budget.
	data, err := io.ReadAll(io.LimitReader(subtitleContextReader{ctx: ctx, reader: file}, opened.Size()+1))
	if err != nil {
		return nil, false, fmt.Errorf("read bounded local metadata: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if len(data) > maxLocalNFOBytes {
		return nil, true, nil
	}
	after, err := file.Stat()
	if err != nil {
		return nil, false, fmt.Errorf("stat read local metadata: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if !sameLocalNFOFile(opened, after) || int64(len(data)) != after.Size() {
		return nil, true, nil
	}
	current, err := currentInfo()
	if err != nil {
		return nil, false, fmt.Errorf("recheck local metadata pathname: %w", err)
	}
	if !sameLocalNFOFile(after, current) {
		return nil, true, nil
	}
	return data, false, ctx.Err()
}

func sameLocalNFOFile(first, second os.FileInfo) bool {
	return first != nil && second != nil && first.Mode().IsRegular() && second.Mode().IsRegular() &&
		os.SameFile(first, second) && first.Size() == second.Size() && first.ModTime().Equal(second.ModTime()) &&
		media.FileChangeTime(first) == media.FileChangeTime(second)
}

func fileNFOCandidates(path, itemType string) ([]string, string) {
	return ingestparse.FileNFOCandidates(path, itemType)
}

func folderNFOCandidate(relative, itemType string) ([]string, string) {
	return ingestparse.FolderNFOCandidate(relative, itemType)
}

func describeFromLocal(name string, local localMetadata) (string, string, string) {
	return nfoparse.DescribeFromDocument(name, metadataToNFODocument(local.value), catalogmodel.SortFold)
}

// Numbering describes the hierarchy already established from filenames and
// folders. Conflicting NFO values are not applied or passed to item projections.
func (state *scanState) episodeNumbering(local localMetadata, index, parent int, parentDefined bool) (localMetadata, int, int) {
	local, index, parent, conflict := normalizeEpisodeNumbering(local, index, parent, parentDefined)
	if conflict {
		state.warnings++
		state.numberingConflicts++
	}
	return local, index, parent
}

func normalizeEpisodeNumbering(local localMetadata, index, parent int, parentDefined bool) (localMetadata, int, int, bool) {
	if local.value == nil {
		return local, index, parent, false
	}
	normalized, index, parent, conflict := nfoparse.NormalizeEpisodeNumbering(metadataToNFODocument(local.value), index, parent, parentDefined)
	local.value = nfoDocumentToMetadata(normalized)
	return local, index, parent, conflict
}

func (state *scanState) folderLocalMetadataWithSource(relative, metadataPath, itemType string, index int, source *scanFolderSource,
	request *scanMetadataImport, skipNFORecovery bool) (localMetadata, error) {
	if metadataPath == "" {
		return localMetadata{}, nil
	}
	previous, err := state.readPreviousFolderMetadata(state.task.ctx, relative)
	if err != nil {
		return localMetadata{}, err
	}
	candidates, kind := folderNFOCandidate(metadataPath, itemType)
	eligible := request != nil && kind != "" && scanIngestVideoLibrary(state.library) && validImageScanPath(metadataPath)
	writable := eligible && state.store.nfoRecoveryWritable(state.root) && EffectiveLibraryOptions(state.library).EnableLocalMetadata
	var observation localNFOObservation
	var proof nfoIngestProof
	if err := source.readMetadata(state.task.ctx, state, func(ctx context.Context) error {
		var err error
		switch {
		case eligible && request.nfoCheck == scanNFOPending:
			observation.invalid = true
		case writable:
			names, _ := folderNFOCandidate(".", itemType)
			if skipNFORecovery {
				observation, proof, err = observeMetadataIngestNFO(ctx, source.directory, metadataPath, names)
			} else {
				observation, proof, err = observeNFORecoveryCandidate(ctx, source.directory, metadataPath, names, metadataPath, itemType, true)
			}
		default:
			observation, err = state.observeLocalNFO(ctx, candidates, kind)
		}
		return err
	}); err != nil {
		return localMetadata{}, scanReadFailure(err)
	}
	local, rejected := state.applyScannedNFO(observation, kind, previous, nil)
	if eligible && (writable || rejected) {
		request.directoryIdentity = fileIdentity(source.expected)
		if request.directoryIdentity != "" {
			if rejected {
				request.nfoCheck = scanNFOPending
			} else {
				request.nfoCheck = scanNFOVerified
				source.nfoProof = proof
				state.captureScannedNFORecovery(request, source.row, metadataPath, itemType, true, observation, &source.nfoProof, local, 0)
			}
		}
	}
	return state.seasonNumbering(local, itemType, index), nil
}

func (state *scanState) seasonNumbering(local localMetadata, itemType string, index int) localMetadata {
	local, conflict := normalizeSeasonNumbering(local, itemType, index)
	if conflict {
		state.warnings++
		state.numberingConflicts++
	}
	return local
}

func normalizeSeasonNumbering(local localMetadata, itemType string, index int) (localMetadata, bool) {
	if itemType != "Season" || local.value == nil || local.value.IndexNumber == nil || *local.value.IndexNumber == index {
		return local, false
	}
	normalized, conflict := nfoparse.NormalizeSeasonNumbering(metadataToNFODocument(local.value), itemType, index)
	local.value = nfoDocumentToMetadata(normalized)
	return local, conflict
}

func encodeLocalMetadata(local localMetadata) ([]byte, error) {
	if local.value == nil {
		return nil, nil
	}
	var pairJSON json.RawMessage
	if local.pair != nil {
		encoded, err := json.Marshal(local.pair)
		if err != nil {
			return nil, err
		}
		pairJSON = encoded
	}
	return nfoparse.EncodeLocalLayer(metadataToNFODocument(local.value), local.raw, episodePairBindingField, pairJSON)
}

func decodeLocalMetadata(raw []byte, local *localMetadata) error {
	doc, pairRaw, cloned, err := nfoparse.DecodeLocalLayer(raw)
	if err != nil || doc == nil {
		return err
	}
	var pair *episodePairBinding
	if len(pairRaw) != 0 {
		var decoded episodePairBinding
		if err := json.Unmarshal(pairRaw, &decoded); err != nil {
			return err
		}
		pair = &decoded
	}
	local.value, local.pair, local.raw = nfoDocumentToMetadata(doc), pair, cloned
	return nil
}

func nfoDocumentToMetadata(doc *nfoparse.Document) *metadata.Metadata {
	if doc == nil {
		return nil
	}
	var people []metadata.Person
	if doc.People != nil {
		people = make([]metadata.Person, len(doc.People))
		for i, p := range doc.People {
			people[i] = metadata.Person{Name: p.Name, Role: p.Role, Type: p.Type, SortOrder: p.SortOrder}
		}
	}
	return &metadata.Metadata{
		Kind:                    doc.Kind,
		Name:                    doc.Name,
		SortName:                doc.SortName,
		OriginalTitle:           doc.OriginalTitle,
		Overview:                doc.Overview,
		OfficialRating:          doc.OfficialRating,
		DisplayOrder:            doc.DisplayOrder,
		ProductionYear:          doc.ProductionYear,
		PremiereDate:            doc.PremiereDate,
		EndDate:                 doc.EndDate,
		Status:                  doc.Status,
		IndexNumber:             doc.IndexNumber,
		ParentIndexNumber:       doc.ParentIndexNumber,
		AirsBeforeSeasonNumber:  doc.AirsBeforeSeasonNumber,
		AirsAfterSeasonNumber:   doc.AirsAfterSeasonNumber,
		AirsBeforeEpisodeNumber: doc.AirsBeforeEpisodeNumber,
		CommunityRating:         doc.CommunityRating,
		ProviderIDs:             doc.ProviderIDs,
		Genres:                  doc.Genres,
		Tags:                    doc.Tags,
		Studios:                 doc.Studios,
		People:                  people,
		Album:                   doc.Album,
		Artists:                 doc.Artists,
		AlbumArtists:            doc.AlbumArtists,
	}
}

func metadataToNFODocument(m *metadata.Metadata) *nfoparse.Document {
	if m == nil {
		return nil
	}
	var people []nfoparse.Person
	if m.People != nil {
		people = make([]nfoparse.Person, len(m.People))
		for i, p := range m.People {
			people[i] = nfoparse.Person{Name: p.Name, Role: p.Role, Type: p.Type, SortOrder: p.SortOrder}
		}
	}
	return &nfoparse.Document{
		Kind:                    m.Kind,
		Name:                    m.Name,
		SortName:                m.SortName,
		OriginalTitle:           m.OriginalTitle,
		Overview:                m.Overview,
		OfficialRating:          m.OfficialRating,
		DisplayOrder:            m.DisplayOrder,
		ProductionYear:          m.ProductionYear,
		PremiereDate:            m.PremiereDate,
		EndDate:                 m.EndDate,
		Status:                  m.Status,
		IndexNumber:             m.IndexNumber,
		ParentIndexNumber:       m.ParentIndexNumber,
		AirsBeforeSeasonNumber:  m.AirsBeforeSeasonNumber,
		AirsAfterSeasonNumber:   m.AirsAfterSeasonNumber,
		AirsBeforeEpisodeNumber: m.AirsBeforeEpisodeNumber,
		CommunityRating:         m.CommunityRating,
		ProviderIDs:             m.ProviderIDs,
		Genres:                  m.Genres,
		Tags:                    m.Tags,
		Studios:                 m.Studios,
		People:                  people,
		Album:                   m.Album,
		Artists:                 m.Artists,
		AlbumArtists:            m.AlbumArtists,
	}
}
