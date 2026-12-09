// Package library manages authorized media catalogs and persistent scan jobs.
package library

import (
	"context"
	"errors"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/moooyo/goby/internal/artwork"
	"github.com/moooyo/goby/internal/cachebus"
	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/metadata"
)

var (
	ErrNotFound          = errors.New("library resource not found")
	ErrInvalidInput      = errors.New("invalid library input")
	ErrForbidden         = errors.New("library access forbidden")
	ErrBusy              = errors.New("library scan is already active or queue is full")
	ErrUnavailable       = errors.New("library service or root is unavailable")
	ErrUnsupportedFilter = errors.New("catalog membership filter is not implemented")
)

type Prober interface {
	ProbeFile(context.Context, *os.File) (media.Info, error)
}

type Library struct {
	ID, Name, CollectionType string
	Revision                 string
	Options                  *LibraryOptions
	Paths                    []string
	CreatedAt                time.Time
	LastScanAt               *time.Time
}

type Job struct {
	ID, LibraryID, Status, Error string
	TaskChildID                  string `json:"-"`
	CancelRequested              bool   `json:"-"`
	Scanned, Added, Updated      int
	ForceProbe                   bool
	TargetPaths                  []string
	CreatedAt                    time.Time
	StartedAt, FinishedAt        *time.Time
}

// ScanOptions controls whether a scan can reuse persisted media probe facts
// and whether it is restricted to specific canonical paths inside library roots.
type ScanOptions struct {
	ForceProbe bool
	Paths      []string
}

// Path is server data: only authorized item projections may expose it.
type Item struct {
	ID, LibraryID, ParentID, Name, SortName, Type, Path, Overview string
	ThemeKind                                                     string
	ExtraKind, ExtraOwnerName                                     string
	ExtraNameControlled, ExtraSortNameControlled                  bool
	IsFolder                                                      bool
	IndexNumber, ParentIndexNumber                                int
	ChildCount                                                    *int
	LocalTrailerCount                                             *int
	Album                                                         *AlbumRef
	Series, Season                                                *TVParentRef
	CreatedAt                                                     time.Time
	Media                                                         *media.Info
	Intro                                                         *IntroInterval
	Credits                                                       *CreditsPoint
	DetectedCredits                                               []CreditsInterval `json:"-"`
	AnalysisSourceRevision                                        string            `json:"-"`
	AnalysisProjectionChecked                                     bool              `json:"-"`
	HasDetectedIntro                                              bool              `json:"-"`
	HasDetectedCredits                                            bool              `json:"-"`
	Metadata                                                      *metadata.Metadata
	Entities                                                      ItemEntities
	UserData                                                      *UserData
	Subtitles                                                     []Subtitle
	BitmapSubtitles                                               []BitmapSubtitle `json:"-"`
	bitmapSubtitleFacts                                           []storedBitmapSubtitle
	CanPlay                                                       bool
	PlaylistItemID                                                string
	Collection                                                    *CollectionInfo
	CollectionType                                                string
	ExpectedEpisode                                               *ExpectedEpisodeInfo
}

// AlbumRef is the nearest physical MusicAlbum in the item's authorized library.
// Its display name follows the album's effective catalog metadata.
type AlbumRef struct {
	ID, Name     string
	AlbumArtists []EntityRef
}

// TVParentRef identifies a validated television parent in the item's library.
// Name is the parent's current effective catalog display name.
type TVParentRef struct {
	ID, Name string
}

type Query struct {
	Projection                                                QueryProjection
	UserID, ParentID, SearchTerm, SortBy, SortOrder           string
	ApplicationCredentialID                                   string
	Recursive                                                 bool
	StartIndex, Limit                                         int
	IncludeItemTypes, Ids, MediaTypes                         []string
	ParentIndexNumber                                         *int
	GenreIds, TagIds, StudioIds                               []int64
	ArtistIds, AlbumArtistIds                                 []int64
	AlbumIds, ExcludeItemIds, ListItemIds                     []string
	PersonIds, Genres, Tags, Studios, PersonTypes             []string
	Person                                                    string
	IsPlayed, IsFavorite                                      *bool
	IsFavoriteOrLikes                                         *bool
	Likes                                                     *bool
	IsFolder, IsSpecialSeason, IsSpecialEpisode               *bool
	IsStandaloneSpecial                                       *bool
	IsMissing, IsVirtualUnaired, IsPlaceHolder, IsUnaired     *bool
	DisplayMissingEpisodes                                    bool
	expectedEpisodePopulation                                 bool
	Resumable                                                 bool
	ExcludeItemTypes                                          []string
	Years                                                     []int
	MinPremiereDate, MaxPremiereDate                          *time.Time
	MinDateCreated, MaxDateCreated                            *time.Time
	MinCommunityRating                                        *float64
	NameStartsWith, NameStartsWithOrGreater, NameLessThan     string
	ArtistStartsWithOrGreater, AlbumArtistStartsWithOrGreater string
	HasOverview, HasSubtitles, IsHD                           *bool
	Is4K                                                      *bool
	ExtendedVideoTypes                                        []string
	GobyAggregateVideoFilters                                 *bool
}

type ItemResult struct {
	Items            []Item
	TotalRecordCount int
}

type approvedRoot struct {
	path string
	root *os.Root
}

type libraryRoot struct {
	id, libraryID, path, allowedPath, relativePath string
}

type storeOptions struct {
	scanEvidence              *ScanEvidenceOptions
	playbackControlPool       *pgxpool.Pool
	basicVideoScanProbe       Prober
	basicAudioScanProbe       Prober
	deferLocalMetadata        bool
	enrichOnlineMetadata      bool
	deferVideoSeek            bool
	deferAudioTiming          bool
	seekIndexYield            bool
	dolbyVisionVerifier       dolbyVisionVerifier
	nfoRecoveryPaths          []string
	metadataDir               string
	localWatcher              *LocalDirectoryWatcherOptions
	backgroundPreviewCacheTTL time.Duration
	statelessReplica          bool

	libraryStorageDirectoryHook libraryStorageDirectoryObservationHook
}

// WithStatelessReplica configures the store for a horizontally scaled stateless
// dataplane replica. It skips exclusive catalog writer advisory locking, scan
// evidence ownership, interrupted scan recovery, and background scan workers.
func WithStatelessReplica() Option {
	return func(o *storeOptions) error {
		o.statelessReplica = true
		return nil
	}
}

// Option attaches optional deployment resources without changing existing callers.
type Option func(*storeOptions) error

type scanTask struct {
	job            Job
	ctx            context.Context
	cancel         context.CancelFunc
	authorityMu    sync.Mutex
	authority      atomic.Pointer[scanOperationAuthority]
	progress       scanProgressCheckpoint
	catalogDeleted bool
}

// Store runs exactly two scan workers. Administrators must be authorized by the
// caller before using management methods; item methods enforce user policies.
type Store struct {
	pool                   *pgxpool.Pool
	playbackControlPool    *pgxpool.Pool
	statelessReplica       bool
	catalogScopeKey        int64
	ownership              *scanOwnership
	scanEvidence           *scanEvidenceManager
	prober                 Prober
	basicVideoScanProbe    Prober
	basicAudioScanProbe    Prober
	deferLocalMetadata     bool
	enrichOnlineMetadata   bool
	deferVideoSeek         bool
	deferAudioTiming       bool
	seekIndexYield         *seekIndexYieldPolicy
	dolbyVisionVerifier    dolbyVisionVerifier
	nfoRecoveryRoots       map[string]struct{}
	metadataStore          *metadataStore
	localWatcher           *localDirectoryWatcher
	imageInspection        artwork.InspectionCache
	onlineIngestNegative   onlineIngestNegativeCache
	backgroundPreviewCache *backgroundPreviewMetadataCache
	genreCollageCache      genreCollageManifestCache
	imageTokenCache        imageTokenInspectCache
	nowPlayingCache        nowPlayingCache
	roots                  []approvedRoot
	configuredRoots        []configuredStorageRoot
	ctx                    context.Context
	cancel                 context.CancelFunc
	mu                     sync.Mutex
	closed                 bool
	closing                atomic.Bool
	closeOnce              sync.Once
	shutdownErr            error
	active                 map[string]*scanTask
	queue                  chan *scanTask
	scanUpdates            chan struct{}
	workers                sync.WaitGroup
	fileDeletions          sync.WaitGroup
	done                   chan struct{}

	// Zero preserves the physical connection's default mode. These owner/pool read
	// choices are fixed at construction and never cache source or presence data.
	scanOwnedReadMode  pgx.QueryExecMode
	scanPooledReadMode pgx.QueryExecMode

	// Source admission has its own lock so shutdown never waits for Store.mu.
	mediaSourceOwners mediaSourceOwnerRuntime

	seriesNFOAuditRunning      atomic.Bool
	localNFORereadRunning      atomic.Bool
	localBackdropRereadRunning atomic.Bool
	detachedMetadataOpRunning  atomic.Bool
	backdropExecution          localBackdropExecution

	rootBindingAnchors   map[string]rootBindingAnchor
	rootAnchorReferences map[*os.Root]*rootAnchorReference
	rootOpens            sync.WaitGroup
	rootClosures         sync.WaitGroup
	rootHints            mediaSourceRootHintCache
	directSnapshots      directMediaSnapshotCache
	directPlayHot        directPlayHotCache
	hlsVerifyHot         hlsVerifyHotCache
	latestShapeCache     latestLibraryShapeCache
	itemCapCache         itemCapabilityCache
	folderLeafCache      folderLeafCache
	browseCache          browseCatalogCache
	timeUpdateHot        timeUpdateHotCache
	timeUpdateCoalesced  timeUpdateBatcher
	timeUpdateFlushed    timeUpdateBatcher
	runtimeEpochs        runtimeEpochVerifier
	versions             *cachebus.VersionBus
	musicCatalog         musicCatalogCache
	mediaInfoCache       mediaInfoDecodeCache
	collagePixels        collagePixelCache

	catalogListener      atomic.Pointer[catalogChangeListener]
	catalogChangesClosed atomic.Bool
	automaticDiscovery   automaticDiscoveryHints

	libraryStorageDirectoryHook libraryStorageDirectoryObservationHook
}

// VersionBus returns the store's fine-grained striped in-process version bus.
func (s *Store) VersionBus() *cachebus.VersionBus {
	if s == nil {
		return nil
	}
	return s.versions
}

type rowScanner interface{ Scan(...any) error }
