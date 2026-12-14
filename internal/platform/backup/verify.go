package backup

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"

	"github.com/moooyo/goby/internal/platform/blob"
)

type archiveEntryKind int

const (
	archiveEntryManifest archiveEntryKind = iota + 1
	archiveEntryTable
	archiveEntryBlob
)

type parsedArchiveEntry struct {
	Kind      archiveEntryKind
	TableName string
	BlobKey   string
}

func validateArchiveEntry(hdr *tar.Header) (parsedArchiveEntry, error) {
	if hdr == nil {
		return parsedArchiveEntry{}, errors.New("restore: nil tar header")
	}
	name := hdr.Name
	if name == "" {
		return parsedArchiveEntry{}, errors.New("restore: empty archive entry name")
	}
	if strings.ContainsRune(name, 0) || strings.ContainsRune(name, '\\') {
		return parsedArchiveEntry{}, fmt.Errorf("restore: invalid characters in archive entry %q", name)
	}
	if strings.HasPrefix(name, "/") {
		return parsedArchiveEntry{}, fmt.Errorf("restore: absolute path rejected in archive entry %q", name)
	}
	for seg := range strings.SplitSeq(name, "/") {
		if seg == ".." || seg == "." || seg == "" {
			return parsedArchiveEntry{}, fmt.Errorf("restore: path traversal or non-canonical path rejected in archive entry %q", name)
		}
	}
	if path.Clean(name) != name {
		return parsedArchiveEntry{}, fmt.Errorf("restore: non-canonical path rejected in archive entry %q", name)
	}
	if hdr.Typeflag != tar.TypeReg && hdr.Typeflag != tar.TypeRegA {
		return parsedArchiveEntry{}, fmt.Errorf("restore: unsupported non-regular archive entry %q (type %q)", name, hdr.Typeflag)
	}
	if hdr.Size < 0 {
		return parsedArchiveEntry{}, fmt.Errorf("restore: negative size for archive entry %q", name)
	}

	if name == "manifest.json" {
		return parsedArchiveEntry{Kind: archiveEntryManifest}, nil
	}
	if strings.HasPrefix(name, "tables/") && strings.HasSuffix(name, ".jsonl") {
		table := strings.TrimSuffix(strings.TrimPrefix(name, "tables/"), ".jsonl")
		if strings.ContainsRune(table, '/') || !isAllowedBackupTable(table) {
			return parsedArchiveEntry{}, fmt.Errorf("restore: unknown table entry %q", name)
		}
		return parsedArchiveEntry{Kind: archiveEntryTable, TableName: table}, nil
	}
	if strings.HasPrefix(name, "blobs/") {
		key := strings.TrimPrefix(name, "blobs/")
		if strings.ContainsRune(key, '/') || !blob.IsValidKey(key) {
			return parsedArchiveEntry{}, fmt.Errorf("restore: invalid blob entry %q", name)
		}
		return parsedArchiveEntry{Kind: archiveEntryBlob, BlobKey: key}, nil
	}
	return parsedArchiveEntry{}, fmt.Errorf("restore: unknown archive entry %q", name)
}

type verifiedTableFile struct {
	Rows   int64
	SHA256 string
	Size   int64
}

type verifiedBlobFile struct {
	Size   int64
	SHA256 string
}

type verifiedBackupArchive struct {
	Inherited           []BackupBlobManifest
	Manifest            BackupManifest
	EffectiveMode       string
	TableStreamOrder    []string
	InCanonicalOrder    bool
	TotalRows           int64
	TotalBlobBytes      int64
	HasSecurityKeys     bool
	RequiredBlobRefs    []blobRefSummary
	RebuildableBlobRefs []blobRefSummary
}

// VerifyResult summarizes a read-only archive integrity and reference-closure
// verification pass.
type VerifyResult struct {
	Manifest             BackupManifest
	Mode                 string
	TotalRows            int64
	TotalBlobBytes       int64
	RequiredBlobCount    int
	RebuildableBlobCount int
	Degraded             bool
	MissingRebuildable   []BackupMissingBlob
}

// VerifyArchive performs full read-only checksum, manifest, path, and blob
// reference-closure verification of a backup archive without mutating any state.
func VerifyArchive(archivePath string) (VerifyResult, error) {
	return VerifyArchiveWithBase(archivePath, "")
}

// VerifyArchiveWithBase verifies both archives and the combined object closure.
func VerifyArchiveWithBase(archivePath, basePath string) (VerifyResult, error) {
	v, err := verifyWithBase(archivePath, basePath)
	if err != nil {
		return VerifyResult{}, err
	}
	return VerifyResult{
		Manifest:             v.Manifest,
		Mode:                 v.EffectiveMode,
		TotalRows:            v.TotalRows,
		TotalBlobBytes:       v.TotalBlobBytes,
		RequiredBlobCount:    len(v.RequiredBlobRefs),
		RebuildableBlobCount: len(v.RebuildableBlobRefs),
		Degraded:             v.Manifest.Degraded || len(v.Manifest.MissingRebuildable) > 0,
		MissingRebuildable:   append([]BackupMissingBlob(nil), v.Manifest.MissingRebuildable...),
	}, nil
}

func verifiedFullBase(path string) (*verifiedBackupArchive, error) {
	v, err := verifyBackupArchive(path)
	if err != nil {
		return nil, fmt.Errorf("backup: verify base: %w", err)
	}
	if v.EffectiveMode != BackupModeFull || v.Manifest.Degraded || len(v.Manifest.MissingRebuildable) != 0 || v.Manifest.DatasetGeneration == "" {
		return nil, errors.New("backup: base must be a complete full archive")
	}
	return v, nil
}

func verifyWithBase(path, basePath string) (*verifiedBackupArchive, error) {
	if basePath == "" {
		return verifyBackupArchive(path)
	}
	base, err := verifiedFullBase(basePath)
	if err != nil {
		return nil, err
	}
	return verifyParts(path, base)
}

// verifyBackupArchive streams payloads, retaining manifest and reference metadata, rejecting
// path traversal, unknown or duplicate entries, invalid JSON rows, format
// mismatches, table/blob SHA-256 or count discrepancies, and missing required
// blob reference coverage before any state is mutated.
func verifyBackupArchive(archivePath string) (*verifiedBackupArchive, error) {
	return verifyParts(archivePath, nil)
}

func verifyParts(archivePath string, base *verifiedBackupArchive) (*verifiedBackupArchive, error) {
	f, err := os.Open(archivePath)
	if err != nil {
		return nil, fmt.Errorf("restore: open archive: %w", err)
	}
	defer func() { _ = f.Close() }()

	gzr, err := gzip.NewReader(f)
	if err != nil {
		return nil, fmt.Errorf("restore: open gzip stream: %w", err)
	}
	defer func() { _ = gzr.Close() }()

	tr := tar.NewReader(gzr)

	var (
		manifest         *BackupManifest
		seenEntries      = make(map[string]struct{})
		actualTables     = make(map[string]verifiedTableFile)
		actualBlobs      = make(map[string]verifiedBlobFile)
		tableStreamOrder []string
		refAcc           = newBlobRefAccumulator()
	)

	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("restore: read tar header: %w", err)
		}

		parsed, err := validateArchiveEntry(hdr)
		if err != nil {
			return nil, err
		}
		if _, dup := seenEntries[hdr.Name]; dup {
			return nil, fmt.Errorf("restore: duplicate archive entry %q", hdr.Name)
		}
		seenEntries[hdr.Name] = struct{}{}

		switch parsed.Kind {
		case archiveEntryManifest:
			raw, err := io.ReadAll(io.LimitReader(tr, maxBackupManifestBytes+1))
			if err != nil {
				return nil, fmt.Errorf("restore: read manifest.json: %w", err)
			}
			if int64(len(raw)) > maxBackupManifestBytes {
				return nil, fmt.Errorf("restore: manifest.json exceeds %d bytes", maxBackupManifestBytes)
			}
			var m BackupManifest
			if err := json.Unmarshal(raw, &m); err != nil {
				return nil, fmt.Errorf("restore: parse manifest.json: %w", err)
			}
			manifest = &m

		case archiveEntryTable:
			vt, err := hashAndValidateTableJSONL(tr, parsed.TableName, refAcc)
			if err != nil {
				return nil, err
			}
			actualTables[parsed.TableName] = vt
			tableStreamOrder = append(tableStreamOrder, parsed.TableName)

		case archiveEntryBlob:
			hasher := sha256.New()
			n, err := io.Copy(hasher, tr)
			if err != nil {
				return nil, fmt.Errorf("restore: hash blob %s: %w", parsed.BlobKey, err)
			}
			sum := hex.EncodeToString(hasher.Sum(nil))
			if sum != parsed.BlobKey {
				return nil, fmt.Errorf("restore: blob %s SHA-256 mismatch: computed %s", parsed.BlobKey, sum)
			}
			actualBlobs[parsed.BlobKey] = verifiedBlobFile{
				Size:   n,
				SHA256: sum,
			}
		}
	}

	if manifest == nil {
		return nil, errors.New("restore: archive missing manifest.json")
	}
	if manifest.Format != BackupFormatV1 {
		return nil, fmt.Errorf("restore: unsupported backup format %q (want %q)", manifest.Format, BackupFormatV1)
	}

	effectiveMode := strings.TrimSpace(manifest.Mode)
	if effectiveMode != BackupModeDifferential && (base != nil || len(manifest.BaseKeys) > 0) {
		return nil, errors.New("restore: unexpected base for standalone archive")
	}
	switch effectiveMode {
	case BackupModeDifferential:
		if base == nil {
			return nil, errors.New("restore: differential archive requires --base")
		}
		if manifest.DatasetGeneration != base.Manifest.DatasetGeneration {
			return nil, errors.New("restore: base dataset generation mismatch")
		}
	case "", BackupModeFull:
		effectiveMode = BackupModeFull
	case BackupModeMetadataOnly:
		if len(manifest.Blobs) > 0 || len(actualBlobs) > 0 {
			return nil, errors.New("restore: metadata_only archive must not contain blob entries")
		}
	default:
		return nil, fmt.Errorf("restore: unsupported backup mode %q", manifest.Mode)
	}

	// Verify every manifest table entry matches the archive verbatim.
	manifestTables := make(map[string]struct{}, len(manifest.Tables))
	var (
		totalRows       int64
		hasSecurityKeys bool
	)
	for _, tm := range manifest.Tables {
		if !isAllowedBackupTable(tm.Name) {
			return nil, fmt.Errorf("restore: manifest references unknown table %q", tm.Name)
		}
		if _, dup := manifestTables[tm.Name]; dup {
			return nil, fmt.Errorf("restore: duplicate table %q in manifest", tm.Name)
		}
		manifestTables[tm.Name] = struct{}{}
		actual, ok := actualTables[tm.Name]
		if !ok {
			return nil, fmt.Errorf("restore: archive missing table file for %q", tm.Name)
		}
		if actual.SHA256 != tm.SHA256 {
			return nil, fmt.Errorf("restore: table %q SHA-256 mismatch: manifest=%s actual=%s", tm.Name, tm.SHA256, actual.SHA256)
		}
		if actual.Rows != tm.Rows {
			return nil, fmt.Errorf("restore: table %q row count mismatch: manifest=%d actual=%d", tm.Name, tm.Rows, actual.Rows)
		}
		totalRows += tm.Rows
		if tm.Name == "goby_security_key_rings" {
			hasSecurityKeys = true
		}
	}
	for name := range actualTables {
		if _, ok := manifestTables[name]; !ok {
			return nil, fmt.Errorf("restore: archive contains unmanifested table %q", name)
		}
	}

	// Verify every manifest blob entry matches the archive verbatim.
	manifestBlobs := make(map[string]struct{}, len(manifest.Blobs))
	var totalBlobBytes int64
	for _, bm := range manifest.Blobs {
		if !blob.IsValidKey(bm.Key) {
			return nil, fmt.Errorf("restore: manifest contains invalid blob key %q", bm.Key)
		}
		if _, dup := manifestBlobs[bm.Key]; dup {
			return nil, fmt.Errorf("restore: duplicate blob %q in manifest", bm.Key)
		}
		if bm.SHA256 != bm.Key {
			return nil, fmt.Errorf("restore: manifest blob %q has mismatched sha256 %q", bm.Key, bm.SHA256)
		}
		manifestBlobs[bm.Key] = struct{}{}
		actual, ok := actualBlobs[bm.Key]
		if !ok {
			return nil, fmt.Errorf("restore: archive missing blob %q", bm.Key)
		}
		if actual.SHA256 != bm.SHA256 {
			return nil, fmt.Errorf("restore: blob %q SHA-256 mismatch: manifest=%s actual=%s", bm.Key, bm.SHA256, actual.SHA256)
		}
		if actual.Size != bm.Size {
			return nil, fmt.Errorf("restore: blob %q size mismatch: manifest=%d actual=%d", bm.Key, bm.Size, actual.Size)
		}
		totalBlobBytes += bm.Size
	}
	for key := range actualBlobs {
		if _, ok := manifestBlobs[key]; !ok {
			return nil, fmt.Errorf("restore: archive contains unmanifested blob %q", key)
		}
	}

	var inherited []BackupBlobManifest
	if base != nil {
		available := make(map[string]BackupBlobManifest, len(base.Manifest.Blobs))
		for _, bm := range base.Manifest.Blobs {
			available[bm.Key] = bm
		}
		for _, key := range manifest.BaseKeys {
			bm, ok := available[key]
			if !ok {
				return nil, fmt.Errorf("restore: missing base blob %q", key)
			}
			if _, dup := manifestBlobs[key]; dup {
				return nil, fmt.Errorf("restore: duplicate base key %q", key)
			}
			if _, referenced := refAcc.byKey[key]; !referenced {
				return nil, fmt.Errorf("restore: unreferenced base key %q", key)
			}
			manifestBlobs[key] = struct{}{}
			inherited = append(inherited, bm)
			totalBlobBytes += bm.Size
		}
	}
	// Validate declared missing rebuildable blobs.
	declaredMissing := make(map[string]BackupMissingBlob, len(manifest.MissingRebuildable))
	for _, mb := range manifest.MissingRebuildable {
		if !blob.IsValidKey(mb.Key) {
			return nil, fmt.Errorf("restore: manifest missing_rebuildable contains invalid blob key %q", mb.Key)
		}
		if strings.TrimSpace(mb.Remediation) == "" {
			return nil, fmt.Errorf("restore: manifest missing_rebuildable blob %q missing named remediation", mb.Key)
		}
		if _, dup := declaredMissing[mb.Key]; dup {
			return nil, fmt.Errorf("restore: duplicate missing_rebuildable blob %q in manifest", mb.Key)
		}
		if _, inBlobs := manifestBlobs[mb.Key]; inBlobs {
			return nil, fmt.Errorf("restore: blob %q listed in both blobs and missing_rebuildable", mb.Key)
		}
		declaredMissing[mb.Key] = mb
	}

	// Verify blob reference closure against exported table rows.
	allRefs := refAcc.summaries()
	var (
		requiredRefs    []blobRefSummary
		rebuildableRefs []blobRefSummary
		missingReqDesc  []string
		undeclaredReb   []string
	)
	for _, ref := range allRefs {
		if ref.Required {
			requiredRefs = append(requiredRefs, ref)
			if _, downgraded := declaredMissing[ref.Key]; downgraded {
				missingReqDesc = append(missingReqDesc, fmt.Sprintf("%s (%s; cannot downgrade required blob to missing_rebuildable)", ref.Key, strings.Join(ref.Sources, ",")))
				continue
			}
			if effectiveMode != BackupModeMetadataOnly {
				if _, ok := manifestBlobs[ref.Key]; !ok {
					missingReqDesc = append(missingReqDesc, fmt.Sprintf("%s (%s)", ref.Key, strings.Join(ref.Sources, ",")))
				}
			}
		} else {
			rebuildableRefs = append(rebuildableRefs, ref)
			if effectiveMode != BackupModeMetadataOnly {
				if _, ok := manifestBlobs[ref.Key]; !ok {
					if _, declared := declaredMissing[ref.Key]; !declared {
						undeclaredReb = append(undeclaredReb, fmt.Sprintf("%s (%s)", ref.Key, strings.Join(ref.Sources, ",")))
					}
				}
			}
		}
	}
	if len(missingReqDesc) > 0 {
		return nil, fmt.Errorf("%w: %s", ErrMissingRequiredBlobs, strings.Join(missingReqDesc, "; "))
	}
	if len(undeclaredReb) > 0 {
		return nil, fmt.Errorf("restore: archive missing undeclared rebuildable blobs: %s", strings.Join(undeclaredReb, "; "))
	}

	inOrder := true
	prevIdx := -1
	for _, table := range tableStreamOrder {
		idx := backupTableOrderIdx[table]
		if idx <= prevIdx {
			inOrder = false
			break
		}
		prevIdx = idx
	}

	return &verifiedBackupArchive{
		Manifest:            *manifest,
		Inherited:           inherited,
		EffectiveMode:       effectiveMode,
		TableStreamOrder:    tableStreamOrder,
		InCanonicalOrder:    inOrder,
		TotalRows:           totalRows,
		TotalBlobBytes:      totalBlobBytes,
		HasSecurityKeys:     hasSecurityKeys,
		RequiredBlobRefs:    requiredRefs,
		RebuildableBlobRefs: rebuildableRefs,
	}, nil
}

func hashAndValidateTableJSONL(r io.Reader, table string, refs *blobRefAccumulator) (verifiedTableFile, error) {
	hasher := sha256.New()
	br := bufio.NewReaderSize(io.TeeReader(r, hasher), 64*1024)

	var (
		rows      int64
		totalSize int64
	)
	for {
		line, err := br.ReadBytes('\n')
		totalSize += int64(len(line))
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			if !json.Valid(trimmed) || trimmed[0] != '{' {
				return verifiedTableFile{}, fmt.Errorf("restore: table %q row %d is not a valid JSON object", table, rows+1)
			}
			if refs != nil {
				if rerr := refs.extractFromTableRow(table, trimmed); rerr != nil {
					return verifiedTableFile{}, fmt.Errorf("restore: extract blob refs from table %q row %d: %w", table, rows+1, rerr)
				}
			}
			rows++
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return verifiedTableFile{}, fmt.Errorf("restore: read table %q: %w", table, err)
		}
	}

	return verifiedTableFile{
		Rows:   rows,
		SHA256: hex.EncodeToString(hasher.Sum(nil)),
		Size:   totalSize,
	}, nil
}
