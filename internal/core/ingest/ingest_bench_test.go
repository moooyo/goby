package ingest

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/kernel/probe"
	"github.com/moooyo/goby/internal/platform/pg"
	"github.com/moooyo/goby/internal/platform/storage"
)

// benchReaderAtCloser wraps a shared byte slice without copying so benchmarks
// isolate ingest CPU and allocation overhead from storage I/O.
type benchReaderAtCloser struct {
	*bytes.Reader
}

func (benchReaderAtCloser) Close() error { return nil }

// benchStorageBackend is a lock-free, pre-indexed FilteredStreamWalker backend
// that isolates ingest scanner CPU/memory cost from storage backend overhead.
type benchStorageBackend struct {
	entries []storage.FileEntry
	byPath  map[string]storage.FileEntry
	payload []byte
}

func newBenchStorageBackend(entries []storage.FileEntry, payloadSize int) *benchStorageBackend {
	payload := make([]byte, payloadSize)
	for i := range payload {
		payload[i] = byte((i*31 + 17) & 0xff)
	}
	sorted := make([]storage.FileEntry, len(entries))
	copy(sorted, entries)
	slices.SortFunc(sorted, func(a, b storage.FileEntry) int {
		return strings.Compare(a.RelPath, b.RelPath)
	})
	byPath := make(map[string]storage.FileEntry, len(sorted))
	for _, e := range sorted {
		byPath[e.RelPath] = e
	}
	return &benchStorageBackend{
		entries: sorted,
		byPath:  byPath,
		payload: payload,
	}
}

func (b *benchStorageBackend) Walk(_ context.Context, _ string, _ string, _ int) (storage.WalkPage, error) {
	return storage.WalkPage{Entries: b.entries, Done: true}, nil
}

func (b *benchStorageBackend) WalkStream(ctx context.Context, _ string, fn func(storage.FileEntry) error) error {
	for _, e := range b.entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := fn(e); err != nil {
			return err
		}
	}
	return nil
}

func (b *benchStorageBackend) WalkStreamFiltered(ctx context.Context, _ string, opts storage.WalkOptions, fn func(storage.FileEntry) error) error {
	for _, e := range b.entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if opts.NameFilter != nil && !e.IsDir && !opts.NameFilter(path.Base(e.RelPath)) {
			continue
		}
		if err := fn(e); err != nil {
			return err
		}
	}
	return nil
}

func (b *benchStorageBackend) Stat(_ context.Context, relPath string) (storage.FileEntry, error) {
	if e, ok := b.byPath[relPath]; ok {
		return e, nil
	}
	return storage.FileEntry{}, storage.ErrNotFound
}

func (b *benchStorageBackend) OpenRange(_ context.Context, _ string, offset, length int64) (io.ReadCloser, error) {
	if offset >= int64(len(b.payload)) {
		return io.NopCloser(bytes.NewReader(nil)), nil
	}
	end := int64(len(b.payload))
	if length > 0 && offset+length < end {
		end = offset + length
	}
	return io.NopCloser(bytes.NewReader(b.payload[offset:end])), nil
}

func (b *benchStorageBackend) OpenReaderAt(_ context.Context, _ string) (storage.ReaderAtCloser, int64, error) {
	return benchReaderAtCloser{Reader: bytes.NewReader(b.payload)}, int64(len(b.payload)), nil
}

func (b *benchStorageBackend) Close() error { return nil }

// benchNoopRepo implements Repository with minimal overhead to isolate Scanner CPU/memory costs.
type benchNoopRepo struct {
	sortedExisting []ExistingAsset
	byPath         map[string]ExistingAsset
	cursor         string
	nextID         atomic.Int64
}

func (r *benchNoopRepo) HasAnyAssets(_ context.Context, _ int64) (bool, error) {
	return len(r.sortedExisting) > 0 || len(r.byPath) > 0, nil
}

func (r *benchNoopRepo) UpsertBatch(_ context.Context, _ int64, batch IngestBatch) ([]UpsertedRecord, error) {
	recs := make([]UpsertedRecord, len(batch.Assets))
	for i, a := range batch.Assets {
		id := r.nextID.Add(1)
		recs[i] = UpsertedRecord{
			ItemID:        id,
			SeriesID:      (id / 50) + 1,
			SeasonID:      (id / 10) + 1,
			VersionID:     id,
			AssetID:       id,
			RelPath:       a.RelPath,
			MediaRevision: max(a.MediaRevision, int32(1)),
			CanonicalKey:  a.Parsed.CanonicalKey,
			EpisodeNumber: a.Parsed.EpisodeNumber,
		}
	}
	return recs, nil
}

func (r *benchNoopRepo) UpsertBatchWithQueue(
	ctx context.Context,
	libraryID int64,
	batch IngestBatch,
	queue jobs.Queue,
	buildJobs func(records []UpsertedRecord) []jobs.EnqueueRequest,
) ([]UpsertedRecord, int, error) {
	recs, err := r.UpsertBatch(ctx, libraryID, batch)
	if err != nil {
		return nil, 0, err
	}
	var inserted int
	if buildJobs != nil && queue != nil {
		reqs := buildJobs(recs)
		if be, ok := queue.(jobs.BatchEnqueuer); ok {
			inserted, err = be.EnqueueBatch(ctx, reqs)
		}
	}
	return recs, inserted, err
}

func (r *benchNoopRepo) MarkMissing(_ context.Context, _ int64, relPaths []string) (int, error) {
	return len(relPaths), nil
}

func (r *benchNoopRepo) LoadRelocationCandidates(_ context.Context, _ int64, _ []FingerprintSizeKey) ([]ExistingAsset, error) {
	return nil, nil
}

func (r *benchNoopRepo) RelocateAssets(_ context.Context, _ int64, moves []RelocateRequest) ([]UpsertedRecord, error) {
	recs := make([]UpsertedRecord, len(moves))
	for i, m := range moves {
		recs[i] = UpsertedRecord{ItemID: m.AssetID, AssetID: m.AssetID, RelPath: m.NewRelPath, MediaRevision: 1}
	}
	return recs, nil
}

func (r *benchNoopRepo) UpdateSidecarDigests(_ context.Context, _ int64, _ []SidecarDigestUpdate) error {
	return nil
}

func (r *benchNoopRepo) UpdateSidecarDigestsWithQueue(
	ctx context.Context,
	_ int64,
	_ []SidecarDigestUpdate,
	queue jobs.Queue,
	reqs []jobs.EnqueueRequest,
) (int, error) {
	if len(reqs) == 0 || queue == nil {
		return 0, nil
	}
	if be, ok := queue.(jobs.BatchEnqueuer); ok {
		return be.EnqueueBatch(ctx, reqs)
	}
	return 0, nil
}

func (r *benchNoopRepo) LoadActiveAssetsPage(ctx context.Context, libraryID int64, afterRelPath string, limit int) (ActiveAssetPage, error) {
	page, err := r.LoadExistingAssetsPage(ctx, libraryID, "", afterRelPath, limit)
	if err != nil {
		return ActiveAssetPage{}, err
	}
	out := make([]ActiveAssetRef, 0, len(page.Assets))
	for _, a := range page.Assets {
		if isAssetActive(a.Status) {
			out = append(out, ActiveAssetRef{AssetID: a.AssetID, RelPath: a.RelPath})
		}
	}
	return ActiveAssetPage{Assets: out, NextCursor: page.NextCursor, Done: page.Done}, nil
}

func newBenchPagedRepo(captured map[string]ExistingAsset) *benchNoopRepo {
	sorted := make([]ExistingAsset, 0, len(captured))
	for _, a := range captured {
		sorted = append(sorted, a)
	}
	slices.SortFunc(sorted, func(a, b ExistingAsset) int {
		return strings.Compare(a.RelPath, b.RelPath)
	})
	return &benchNoopRepo{sortedExisting: sorted, byPath: captured}
}

func (r *benchNoopRepo) LoadExistingAssetsByPaths(_ context.Context, _ int64, relPaths []string) (map[string]ExistingAsset, error) {
	if len(r.byPath) == 0 || len(relPaths) == 0 {
		return nil, nil
	}
	out := make(map[string]ExistingAsset, len(relPaths))
	for _, rp := range relPaths {
		if a, ok := r.byPath[rp]; ok {
			out[rp] = a
		}
	}
	return out, nil
}

func (r *benchNoopRepo) LoadExistingAssetsPage(_ context.Context, _ int64, prefix, afterRelPath string, limit int) (ExistingAssetPage, error) {
	if limit <= 0 {
		limit = defaultScanDBPageSize
	}
	startIdx := 0
	if afterRelPath != "" {
		idx, found := slices.BinarySearchFunc(r.sortedExisting, afterRelPath, func(a ExistingAsset, target string) int {
			return strings.Compare(a.RelPath, target)
		})
		if found {
			idx++
		}
		startIdx = idx
	}
	out := make([]ExistingAsset, 0, min(limit, len(r.sortedExisting)-startIdx))
	for i := startIdx; i < len(r.sortedExisting); i++ {
		a := r.sortedExisting[i]
		if prefix != "" && !matchesRelPathPrefix(a.RelPath, prefix) {
			continue
		}
		out = append(out, a)
		if len(out) == limit {
			done := i+1 >= len(r.sortedExisting)
			var next string
			if !done {
				next = a.RelPath
			}
			return ExistingAssetPage{Assets: out, NextCursor: next, Done: done}, nil
		}
	}
	return ExistingAssetPage{Assets: out, Done: true}, nil
}

func (r *benchNoopRepo) LoadScanCursor(_ context.Context, _ int64) (string, error) {
	return r.cursor, nil
}

func (r *benchNoopRepo) SaveScanCursor(_ context.Context, _ int64, cursor string) error {
	r.cursor = cursor
	return nil
}

// benchNoopQueue implements jobs.Queue and jobs.BatchEnqueuer with zero persistence overhead.
type benchNoopQueue struct {
	jobs.Queue
	enqueued atomic.Int64
}

func (q *benchNoopQueue) Enqueue(_ context.Context, _ jobs.EnqueueRequest) (int64, bool, error) {
	id := q.enqueued.Add(1)
	return id, true, nil
}

func (q *benchNoopQueue) EnqueueBatch(_ context.Context, reqs []jobs.EnqueueRequest) (int, error) {
	q.enqueued.Add(int64(len(reqs)))
	return len(reqs), nil
}

func buildLargeTVEntries(numSeries, seasonsPerSeries, epsPerSeason int, payloadSize int64, mtimeNS int64) []storage.FileEntry {
	total := numSeries * (3 + seasonsPerSeries*(2+epsPerSeason*4))
	entries := make([]storage.FileEntry, 0, total)
	for s := 1; s <= numSeries; s++ {
		seriesDir := fmt.Sprintf("Show Title %03d (20%02d) [tmdb-%d]", s, 10+(s%15), 10000+s)
		entries = append(entries,
			storage.FileEntry{RelPath: seriesDir + "/tvshow.nfo", Size: 2048, MtimeNS: mtimeNS},
			storage.FileEntry{RelPath: seriesDir + "/poster.jpg", Size: 81920, MtimeNS: mtimeNS},
			storage.FileEntry{RelPath: seriesDir + "/backdrop.jpg", Size: 163840, MtimeNS: mtimeNS},
		)
		for sn := 1; sn <= seasonsPerSeries; sn++ {
			seasonDir := fmt.Sprintf("%s/Season %02d", seriesDir, sn)
			entries = append(entries,
				storage.FileEntry{RelPath: seasonDir + "/season.nfo", Size: 1024, MtimeNS: mtimeNS},
				storage.FileEntry{RelPath: seasonDir + "/poster.jpg", Size: 40960, MtimeNS: mtimeNS},
			)
			for ep := 1; ep <= epsPerSeason; ep++ {
				stem := fmt.Sprintf("%s/Show.Title.%03d.S%02dE%02d.Episode.Name.1080p.WEB-DL.x265", seasonDir, s, sn, ep)
				entries = append(entries,
					storage.FileEntry{RelPath: stem + ".mkv", Size: payloadSize, MtimeNS: mtimeNS},
					storage.FileEntry{RelPath: stem + ".en.srt", Size: 32768, MtimeNS: mtimeNS},
					storage.FileEntry{RelPath: stem + ".zh.ass", Size: 65536, MtimeNS: mtimeNS},
					storage.FileEntry{RelPath: stem + ".nfo", Size: 1536, MtimeNS: mtimeNS},
				)
			}
		}
	}
	return entries
}

func buildFlatDirEntries(numFiles int, payloadSize int64, mtimeNS int64) []storage.FileEntry {
	entries := make([]storage.FileEntry, 0, numFiles*4+2)
	dir := "Anime Long Runner (2004)/Season 01"
	entries = append(entries,
		storage.FileEntry{RelPath: "Anime Long Runner (2004)/tvshow.nfo", Size: 2048, MtimeNS: mtimeNS},
		storage.FileEntry{RelPath: dir + "/season.nfo", Size: 1024, MtimeNS: mtimeNS},
	)
	for i := 1; i <= numFiles; i++ {
		stem := fmt.Sprintf("%s/[SubGroup] Anime Long Runner - S01E%03d - Arc Title [1080p HEVC]", dir, i)
		entries = append(entries,
			storage.FileEntry{RelPath: stem + ".mkv", Size: payloadSize, MtimeNS: mtimeNS},
			storage.FileEntry{RelPath: stem + ".en.srt", Size: 28000, MtimeNS: mtimeNS},
			storage.FileEntry{RelPath: stem + ".zh.ass", Size: 54000, MtimeNS: mtimeNS},
			storage.FileEntry{RelPath: stem + ".nfo", Size: 1200, MtimeNS: mtimeNS},
		)
	}
	return entries
}

func buildMovieMultiVersionEntries(numMovies int, payloadSize int64, mtimeNS int64) []storage.FileEntry {
	entries := make([]storage.FileEntry, 0, numMovies*6)
	for i := 1; i <= numMovies; i++ {
		year := 1980 + (i % 46)
		dir := fmt.Sprintf("Movie Feature %04d (%d) [tmdb-%d]", i, year, 50000+i)
		entries = append(entries,
			storage.FileEntry{RelPath: dir + "/movie.nfo", Size: 2048, MtimeNS: mtimeNS},
			storage.FileEntry{RelPath: dir + "/poster.jpg", Size: 90000, MtimeNS: mtimeNS},
			storage.FileEntry{RelPath: dir + "/fanart.jpg", Size: 180000, MtimeNS: mtimeNS},
		)
		if i%5 == 0 {
			// Multi-part movie.
			entries = append(entries,
				storage.FileEntry{RelPath: fmt.Sprintf("%s/Movie Feature %04d (%d) - CD1.mkv", dir, i, year), Size: payloadSize, MtimeNS: mtimeNS},
				storage.FileEntry{RelPath: fmt.Sprintf("%s/Movie Feature %04d (%d) - CD2.mkv", dir, i, year), Size: payloadSize, MtimeNS: mtimeNS},
				storage.FileEntry{RelPath: fmt.Sprintf("%s/Movie Feature %04d (%d) - CD1.en.srt", dir, i, year), Size: 24000, MtimeNS: mtimeNS},
			)
		} else {
			// Multi-version movie (4K + 1080p).
			entries = append(entries,
				storage.FileEntry{RelPath: fmt.Sprintf("%s/Movie Feature %04d (%d) - 2160p REMUX.mkv", dir, i, year), Size: payloadSize, MtimeNS: mtimeNS},
				storage.FileEntry{RelPath: fmt.Sprintf("%s/Movie Feature %04d (%d) - 1080p.mkv", dir, i, year), Size: payloadSize, MtimeNS: mtimeNS},
				storage.FileEntry{RelPath: fmt.Sprintf("%s/Movie Feature %04d (%d) - 2160p REMUX.en.srt", dir, i, year), Size: 24000, MtimeNS: mtimeNS},
			)
		}
	}
	return entries
}

// buildWarmExistingFromColdScan captures persisted ExistingAsset rows (including
// deterministic sidecar digests) by running one cold scan against a lightweight
// capturing repository.
type benchCapturingRepo struct {
	benchNoopRepo
	captured map[string]ExistingAsset
}

func (r *benchCapturingRepo) UpsertBatch(_ context.Context, _ int64, batch IngestBatch) ([]UpsertedRecord, error) {
	if r.captured == nil {
		r.captured = make(map[string]ExistingAsset, len(batch.Assets))
	}
	recs := make([]UpsertedRecord, len(batch.Assets))
	for i, a := range batch.Assets {
		id := r.nextID.Add(1)
		r.captured[a.RelPath] = ExistingAsset{
			ItemID:        id,
			AssetID:       id,
			RelPath:       a.RelPath,
			FileSize:      a.FileSize,
			MtimeNS:       a.MtimeNS,
			ETag:          a.ETag,
			MediaRevision: 1,
			Fingerprint:   a.Fingerprint,
			Status:        "active",
			SidecarDigest: a.SidecarDigest,
		}
		recs[i] = UpsertedRecord{
			ItemID:        id,
			AssetID:       id,
			RelPath:       a.RelPath,
			MediaRevision: 1,
			CanonicalKey:  a.Parsed.CanonicalKey,
			EpisodeNumber: a.Parsed.EpisodeNumber,
		}
	}
	return recs, nil
}

func BenchmarkScanLibraryColdLargeTV(b *testing.B) {
	const payloadSize = 256 * 1024
	t0 := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC).UnixNano()
	entries := buildLargeTVEntries(20, 4, 50, payloadSize, t0) // 4,000 episodes + 12,000+ sidecars
	backend := newBenchStorageBackend(entries, payloadSize)
	ctx := context.Background()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		repo := &benchNoopRepo{}
		q := &benchNoopQueue{}
		scanner := NewScanner(repo, q, nil, ScannerConfig{Workers: 8, BatchSize: 512, PartitionSize: 1024, DBPageSize: 1024})
		st, err := scanner.ScanLibrary(ctx, LibraryTarget{
			LibraryID: 1,
			Kind:      LibraryKindTV,
			Backend:   backend,
		})
		if err != nil {
			b.Fatalf("ScanLibrary partitioned cold: %v", err)
		}
		if st.Upserted != 4000 || !st.CompleteEnumeration {
			b.Fatalf("unexpected partitioned cold stats: %+v", st)
		}
	}
}

func BenchmarkScanLibraryWarmLargeTV(b *testing.B) {
	const payloadSize = 256 * 1024
	t0 := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC).UnixNano()
	entries := buildLargeTVEntries(20, 4, 50, payloadSize, t0) // 4,000 episodes + 12,000+ sidecars
	backend := newBenchStorageBackend(entries, payloadSize)
	ctx := context.Background()

	capRepo := &benchCapturingRepo{}
	seedScanner := NewScanner(capRepo, &benchNoopQueue{}, nil, ScannerConfig{Workers: 8, BatchSize: 512})
	if _, err := seedScanner.ScanLibrary(ctx, LibraryTarget{LibraryID: 1, Kind: LibraryKindTV, Backend: backend}); err != nil {
		b.Fatalf("seed scan: %v", err)
	}
	paged := newBenchPagedRepo(capRepo.captured)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		q := &benchNoopQueue{}
		scanner := NewScanner(paged, q, nil, ScannerConfig{Workers: 8, BatchSize: 512, PartitionSize: 1024, DBPageSize: 1024})
		st, err := scanner.ScanLibrary(ctx, LibraryTarget{
			LibraryID: 1,
			Kind:      LibraryKindTV,
			Backend:   backend,
		})
		if err != nil {
			b.Fatalf("ScanLibrary partitioned warm: %v", err)
		}
		if st.UnchangedSkipped != 4000 || st.JobsEnqueued != 0 || !st.CompleteEnumeration {
			b.Fatalf("unexpected partitioned warm stats: %+v", st)
		}
	}
}

func BenchmarkScanLibraryWarmFlatDirWithSidecars(b *testing.B) {
	const payloadSize = 256 * 1024
	t0 := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC).UnixNano()
	entries := buildFlatDirEntries(500, payloadSize, t0) // 500 episodes + 1,500 sidecars in 1 directory
	backend := newBenchStorageBackend(entries, payloadSize)
	ctx := context.Background()

	capRepo := &benchCapturingRepo{}
	seedScanner := NewScanner(capRepo, &benchNoopQueue{}, nil, ScannerConfig{Workers: 8, BatchSize: 512})
	if _, err := seedScanner.ScanLibrary(ctx, LibraryTarget{LibraryID: 1, Kind: LibraryKindTV, Backend: backend}); err != nil {
		b.Fatalf("seed scan: %v", err)
	}

	repo := newBenchPagedRepo(capRepo.captured)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		q := &benchNoopQueue{}
		scanner := NewScanner(repo, q, nil, ScannerConfig{Workers: 8, BatchSize: 512})
		st, err := scanner.ScanLibrary(ctx, LibraryTarget{
			LibraryID: 1,
			Kind:      LibraryKindTV,
			Backend:   backend,
		})
		if err != nil {
			b.Fatalf("ScanLibrary warm flat: %v", err)
		}
		if st.UnchangedSkipped != 500 || st.JobsEnqueued != 0 {
			b.Fatalf("unexpected warm flat stats: %+v", st)
		}
	}
}

func BenchmarkScanLibraryColdFlatDirWithSidecars(b *testing.B) {
	const payloadSize = 256 * 1024
	t0 := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC).UnixNano()
	entries := buildFlatDirEntries(500, payloadSize, t0) // 500 episodes + 1,500 sidecars in 1 directory
	backend := newBenchStorageBackend(entries, payloadSize)
	ctx := context.Background()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		repo := &benchNoopRepo{}
		q := &benchNoopQueue{}
		scanner := NewScanner(repo, q, nil, ScannerConfig{Workers: 8, BatchSize: 512})
		st, err := scanner.ScanLibrary(ctx, LibraryTarget{
			LibraryID: 1,
			Kind:      LibraryKindTV,
			Backend:   backend,
		})
		if err != nil {
			b.Fatalf("ScanLibrary cold flat: %v", err)
		}
		if st.Upserted != 500 {
			b.Fatalf("Upserted = %d, want 500", st.Upserted)
		}
	}
}

func BenchmarkScanLibraryColdMoviesMultiVersion(b *testing.B) {
	const payloadSize = 256 * 1024
	t0 := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC).UnixNano()
	entries := buildMovieMultiVersionEntries(1000, payloadSize, t0) // 2,000 video files + 4,000 sidecars
	backend := newBenchStorageBackend(entries, payloadSize)
	ctx := context.Background()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		repo := &benchNoopRepo{}
		q := &benchNoopQueue{}
		scanner := NewScanner(repo, q, nil, ScannerConfig{Workers: 8, BatchSize: 512})
		st, err := scanner.ScanLibrary(ctx, LibraryTarget{
			LibraryID: 1,
			Kind:      LibraryKindMovie,
			Backend:   backend,
		})
		if err != nil {
			b.Fatalf("ScanLibrary movies: %v", err)
		}
		if st.Upserted != 2000 {
			b.Fatalf("Upserted = %d, want 2000", st.Upserted)
		}
	}
}

func BenchmarkParsePath(b *testing.B) {
	cases := []struct {
		kind string
		path string
	}{
		{LibraryKindMovie, "Dune Part Two (2024) [tmdb-693134]/Dune.Part.Two.2024.2160p.WEB-DL.HDR10.HEVC.mkv"},
		{LibraryKindMovie, "The Lord of the Rings (2001)/The Lord of the Rings (2001) - Extended Edition - CD1.mkv"},
		{LibraryKindTV, "Breaking Bad (2008)/Season 01/Breaking.Bad.S01E01.Pilot.1080p.BluRay.x264.mkv"},
		{LibraryKindTV, "Anime Show (2023) [anidb-12345]/Season 01/[SubGroup] Anime Show - 012 [1080p HEVC].mkv"},
		{LibraryKindMixed, "Andor (2022)/Season 01/Andor - S01E02-E03 - Double Episode [4K HDR].mkv"},
		{LibraryKindMixed, "Blade Runner 2049 (2017)/Blade Runner 2049 (2017) - 4K REMUX.mkv"},
		{LibraryKindMusic, "Daft Punk/Discovery (2001)/01-02 Aerodynamic.flac"},
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		c := cases[i%len(cases)]
		_ = ParsePath(c.kind, c.path)
	}
}

func BenchmarkComputeFingerprint(b *testing.B) {
	data := make([]byte, 512*1024)
	for i := range data {
		data[i] = byte(i * 13)
	}
	ra := bytes.NewReader(data)
	size := int64(len(data))

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := ComputeFingerprint(ra, size); err != nil {
			b.Fatalf("ComputeFingerprint: %v", err)
		}
	}
}

func BenchmarkBuildIngestBatchGraphAndColumns(b *testing.B) {
	assets := make([]ScannedAsset, 512)
	for i := 0; i < len(assets); i++ {
		s := (i / 64) + 1
		sn := ((i % 64) / 16) + 1
		ep := (i % 16) + 1
		rel := fmt.Sprintf("Show %02d (2020)/Season %02d/Show.%02d.S%02dE%02d.1080p.mkv", s, sn, s, sn, ep)
		sub1 := fmt.Sprintf("Show %02d (2020)/Season %02d/Show.%02d.S%02dE%02d.1080p.en.srt", s, sn, s, sn, ep)
		sub2 := fmt.Sprintf("Show %02d (2020)/Season %02d/Show.%02d.S%02dE%02d.1080p.zh.ass", s, sn, s, sn, ep)
		assets[i] = ScannedAsset{
			RelPath:          rel,
			FileSize:         1_500_000_000,
			MtimeNS:          1700000000 + int64(i),
			Fingerprint:      fmt.Sprintf("pf1:%032x", i+1),
			Parsed:           ParsePath(LibraryKindTV, rel),
			SidecarSubtitles: []string{sub1, sub2},
			Facts: probe.AssetFacts{
				Container:   "mkv",
				DurationMS:  2_700_000,
				BitrateBPS:  8_000_000,
				ProbeSource: probe.SourceRust,
				Streams: []probe.StreamFacts{
					{Index: 0, Kind: probe.KindVideo, Codec: "hevc", Width: 1920, Height: 1080, BitDepth: 10, FrameRate: 23.976},
					{Index: 1, Kind: probe.KindAudio, Codec: "eac3", Channels: 6, SampleRate: 48000, Language: "eng", IsDefault: true},
					{Index: 2, Kind: probe.KindSubtitle, Codec: "subrip", Language: "eng"},
				},
				Chapters: []probe.ChapterFacts{
					{StartMS: 0, EndMS: 900_000, Title: "Part 1"},
					{StartMS: 900_000, EndMS: 1_800_000, Title: "Part 2"},
					{StartMS: 1_800_000, EndMS: 2_700_000, Title: "Part 3"},
				},
			},
			MediaRevision: 1,
		}
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		graph := buildIngestBatchGraph(assets)
		itemIDs := make(map[string]int64, len(graph.items))
		for idx, it := range graph.items {
			itemIDs[it.CanonicalKey] = int64(idx + 1)
		}
		_ = resolveBulkCatalogOrderings(graph.orderingSpecs, itemIDs)
		verIDs := make(map[versionCacheKey]int64, len(graph.entries))
		assetIDs := make(map[string]int64, len(graph.physicalAssets))
		revByPath := make(map[string]int32, len(graph.physicalAssets))
		for idx, e := range graph.entries {
			verIDs[versionCacheKey{itemID: itemIDs[e.ItemKey], label: e.VersionLabel}] = int64(idx + 1)
		}
		for idx, pa := range graph.physicalAssets {
			assetIDs[pa.Asset.RelPath] = int64(idx + 1)
			revByPath[pa.Asset.RelPath] = 1
		}
		_ = buildBulkPlayableSegments(graph.entries, itemIDs, verIDs, assetIDs)
		_, _, _ = buildBulkMediaStreamColumns(assets, assetIDs, revByPath)
		_ = buildBulkChapterColumns(assets, assetIDs)
	}
}

// BenchmarkPG17IngestLargeScale benchmarks end-to-end PostgreSQL 17 ingest across
// cold TV + Movie multi-version/multi-part scans, warm rescans, and incremental
// re-upserts. Skips when GOBY_PG17_TEST_URL is unset.
func BenchmarkPG17IngestLargeScale(b *testing.B) {
	dbURL := strings.TrimSpace(os.Getenv("GOBY_PG17_TEST_URL"))
	if dbURL == "" {
		b.Skip("set GOBY_PG17_TEST_URL to run real PG17 large-scale ingest benchmarks")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	pools, err := pg.Open(ctx, pg.DefaultConfig(dbURL))
	if err != nil {
		b.Fatalf("pg.Open: %v", err)
	}
	defer pools.Close()

	direct := pools.Background
	if err := pg.Migrate(ctx, direct); err != nil {
		b.Fatalf("pg.Migrate: %v", err)
	}

	const payloadSize = 256 * 1024
	t0 := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC).UnixNano()
	tvEntries := buildLargeTVEntries(25, 4, 50, payloadSize, t0) // 5,000 episodes + 15,000+ sidecars
	tvBackend := newBenchStorageBackend(tvEntries, payloadSize)
	movieEntries := buildMovieMultiVersionEntries(1000, payloadSize, t0) // 2,000 movie files + 4,000 sidecars
	movieBackend := newBenchStorageBackend(movieEntries, payloadSize)

	resetDB := func(b *testing.B) (tvLibID, movieLibID int64) {
		b.Helper()
		if _, err := direct.Exec(ctx, `
			TRUNCATE TABLE
				jobs,
				media_markers,
				media_streams,
				playable_segments,
				media_assets,
				media_versions,
				catalog_orderings,
				catalog_item_external_ids,
				catalog_metadata,
				catalog_items,
				libraries
			RESTART IDENTITY CASCADE`); err != nil {
			b.Fatalf("truncate tables: %v", err)
		}
		if err := direct.QueryRow(ctx, `INSERT INTO libraries (name, kind, storage_uri) VALUES ('BenchTV', 'tv', '/bench/tv') RETURNING id`).Scan(&tvLibID); err != nil {
			b.Fatalf("insert tv lib: %v", err)
		}
		if err := direct.QueryRow(ctx, `INSERT INTO libraries (name, kind, storage_uri) VALUES ('BenchMovies', 'movie', '/bench/movies') RETURNING id`).Scan(&movieLibID); err != nil {
			b.Fatalf("insert movie lib: %v", err)
		}
		return tvLibID, movieLibID
	}

	repo := NewPGRepository(direct)
	pgQueue := jobs.NewPGQueue(direct)
	scanner := NewScanner(repo, pgQueue, nil, ScannerConfig{Workers: 8, BatchSize: 512})

	b.Run("ColdTV_5000eps", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			b.StopTimer()
			tvLibID, _ := resetDB(b)
			b.StartTimer()
			st, err := scanner.ScanLibrary(ctx, LibraryTarget{
				LibraryID: tvLibID,
				Kind:      LibraryKindTV,
				Backend:   tvBackend,
			})
			if err != nil {
				b.Fatalf("ScanLibrary ColdTV: %v", err)
			}
			if st.Upserted != 5000 {
				b.Fatalf("Upserted = %d, want 5000", st.Upserted)
			}
		}
	})

	b.Run("WarmTV_5000eps", func(b *testing.B) {
		tvLibID, _ := resetDB(b)
		if _, err := scanner.ScanLibrary(ctx, LibraryTarget{LibraryID: tvLibID, Kind: LibraryKindTV, Backend: tvBackend}); err != nil {
			b.Fatalf("seed ColdTV: %v", err)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			st, err := scanner.ScanLibrary(ctx, LibraryTarget{
				LibraryID: tvLibID,
				Kind:      LibraryKindTV,
				Backend:   tvBackend,
			})
			if err != nil {
				b.Fatalf("ScanLibrary WarmTV: %v", err)
			}
			if st.UnchangedSkipped != 5000 || st.JobsEnqueued != 0 {
				b.Fatalf("unexpected WarmTV stats: %+v", st)
			}
		}
	})

	b.Run("ColdMovies_2000files_MultiVersionMultiPart", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			b.StopTimer()
			_, movieLibID := resetDB(b)
			b.StartTimer()
			st, err := scanner.ScanLibrary(ctx, LibraryTarget{
				LibraryID: movieLibID,
				Kind:      LibraryKindMovie,
				Backend:   movieBackend,
			})
			if err != nil {
				b.Fatalf("ScanLibrary ColdMovies: %v", err)
			}
			if st.Upserted != 2000 {
				b.Fatalf("Upserted = %d, want 2000", st.Upserted)
			}
		}
	})

	b.Run("IncrementalReUpsertTV_1000eps", func(b *testing.B) {
		tvLibID, _ := resetDB(b)
		if _, err := scanner.ScanLibrary(ctx, LibraryTarget{LibraryID: tvLibID, Kind: LibraryKindTV, Backend: tvBackend}); err != nil {
			b.Fatalf("seed ColdTV: %v", err)
		}
		// Build a 1000-episode incremental delta by bumping mtime on the first 5 series.
		modEntries := make([]storage.FileEntry, len(tvEntries))
		copy(modEntries, tvEntries)
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			b.StopTimer()
			deltaTime := t0 + int64(i+1)*1_000_000_000
			changed := 0
			for idx := range modEntries {
				if strings.HasSuffix(modEntries[idx].RelPath, ".mkv") && changed < 1000 {
					modEntries[idx].MtimeNS = deltaTime
					changed++
				}
			}
			modBackend := newBenchStorageBackend(modEntries, payloadSize)
			b.StartTimer()
			st, err := scanner.ScanLibrary(ctx, LibraryTarget{
				LibraryID: tvLibID,
				Kind:      LibraryKindTV,
				Backend:   modBackend,
			})
			if err != nil {
				b.Fatalf("ScanLibrary IncrementalTV: %v", err)
			}
			if st.Upserted != 1000 || st.UnchangedSkipped != 4000 {
				b.Fatalf("unexpected IncrementalTV stats: %+v", st)
			}
		}
	})
}
