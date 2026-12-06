package library

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/moooyo/goby/internal/primaryio"
)

const originalMediaReadChunk = 32 * 1024

// These process-wide budgets survive Store replacement. A retained consumer
// remains registered while its descriptor is idle between bounded read phases.
var originalMediaReadGovernor, originalMediaReadOwners = newOriginalMediaReadRuntime()

var originalMediaReadDomains = originalMediaReadDomainRegistry{claims: make(map[*originalMediaReadDomainClaim]struct{})}

type originalMediaReadDomainRegistry struct {
	mu     sync.Mutex
	claims map[*originalMediaReadDomainClaim]struct{}
}

type originalMediaReadDomainClaim struct {
	registry *originalMediaReadDomainRegistry
	domain   string
	once     sync.Once
	backing  *originalMediaReadDomainClaim
	refs     int // Only a registry entry owns refs; registry.mu protects it.
}

// acquire rejects inconsistent live configurations rather than splitting one
// overlapping storage domain across exact governor tokens. The registry only
// observes trusted canonical mappings and never probes the filesystem.
func (r *originalMediaReadDomainRegistry) acquire(domain string) (*originalMediaReadDomainClaim, error) {
	if r == nil || domain == "" || !filepath.IsAbs(domain) || filepath.Clean(domain) != domain {
		return nil, ErrUnavailable
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.claims) >= originalMediaRetainedOwnersLimit {
		return nil, ErrBusy
	}
	for claim := range r.claims {
		if claim.domain != domain && (pathWithin(claim.domain, domain) || pathWithin(domain, claim.domain)) {
			return nil, fmt.Errorf("%w: configured original media read domains overlap", ErrUnavailable)
		}
	}
	claim := &originalMediaReadDomainClaim{registry: r, domain: domain, refs: 1}
	if r.claims == nil {
		r.claims = make(map[*originalMediaReadDomainClaim]struct{})
	}
	r.claims[claim] = struct{}{}
	return claim, nil
}

// acquireShared borrows only an exact configured domain. It grants no catalog
// or source authority and checks every conflicting configuration before using
// an existing entry. An alias does not consume another retained-body entry.
func (r *originalMediaReadDomainRegistry) acquireShared(domain string) (*originalMediaReadDomainClaim, error) {
	if r == nil || domain == "" || !filepath.IsAbs(domain) || filepath.Clean(domain) != domain {
		return nil, ErrUnavailable
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var backing *originalMediaReadDomainClaim
	for claim := range r.claims {
		if claim.domain != domain && (pathWithin(claim.domain, domain) || pathWithin(domain, claim.domain)) {
			return nil, fmt.Errorf("%w: configured original media read domains overlap", ErrUnavailable)
		}
		if claim.domain == domain {
			backing = claim
		}
	}
	if backing != nil {
		backing.refs++
		return &originalMediaReadDomainClaim{registry: r, domain: domain, backing: backing}, nil
	}
	if len(r.claims) >= originalMediaRetainedOwnersLimit {
		return nil, ErrBusy
	}
	claim := &originalMediaReadDomainClaim{registry: r, domain: domain, refs: 1}
	if r.claims == nil {
		r.claims = make(map[*originalMediaReadDomainClaim]struct{})
	}
	r.claims[claim] = struct{}{}
	return claim, nil
}

func (c *originalMediaReadDomainClaim) release() {
	if c == nil {
		return
	}
	c.once.Do(func() {
		c.registry.mu.Lock()
		backing := c
		if c.backing != nil {
			backing = c.backing
		}
		backing.refs--
		if backing.refs == 0 {
			delete(c.registry.claims, backing)
		}
		c.registry.mu.Unlock()
	})
}

// The SectionReader owns the logical position and verified indexed length.
// Read is the only source operation that accesses the underlying file body;
// Seek performs no root I/O, and no raw-file methods are promoted.
type originalMediaReadSource struct {
	reader *io.SectionReader
	file   *os.File
}

func (s *originalMediaReadSource) Read(p []byte) (int, error) { return s.reader.Read(p) }
func (s *originalMediaReadSource) Seek(offset int64, whence int) (int64, error) {
	return s.reader.Seek(offset, whence)
}
func (s *originalMediaReadSource) Close() error {
	err := s.file.Close()
	// The existing authorization guard may already have closed its borrowed
	// descriptor to interrupt a syscall. Its joined close is valid retirement.
	if errors.Is(err, os.ErrClosed) {
		return nil
	}
	return err
}

const (
	originalMediaRetainedOwnersLimit       = 256
	originalMediaReadOwnersLimit           = 64
	originalMediaReadBackgroundOwnersLimit = 8
	originalMediaReadRootOwnersLimit       = 56
	originalMediaReadRootBackgroundLimit   = 8
	originalMediaReadDomainOwnersLimit     = 56
	originalMediaReadDomainBackgroundLimit = 8

	// OriginalMediaReadRootOwnersLimit exports the per-root primary I/O lane
	// capacity so integration tests can saturate the lane without duplicating it.
	OriginalMediaReadRootOwnersLimit = originalMediaReadRootOwnersLimit
	// OriginalMediaRetainedOwnersLimit exports the process-wide retained
	// original reader capacity shared across HTTP Direct Play and downloads.
	OriginalMediaRetainedOwnersLimit = originalMediaRetainedOwnersLimit
)

func newOriginalMediaReadRuntime() (*primaryio.Governor, *primaryio.OwnerRuntime) {
	governor, err := primaryio.NewGovernor(primaryio.Limits{
		Owners: originalMediaReadOwnersLimit, BackgroundOwners: originalMediaReadBackgroundOwnersLimit,
		RootOwners: originalMediaReadRootOwnersLimit, RootBackgroundOwners: originalMediaReadRootBackgroundLimit,
		DomainOwners: originalMediaReadDomainOwnersLimit, DomainBackgroundOwners: originalMediaReadDomainBackgroundLimit,
		Queued: 512, RootQueued: 256, DomainQueued: 256,
	})
	if err != nil {
		panic("invalid original media read governor defaults")
	}
	owners, err := primaryio.NewOwnerRuntime(governor, originalMediaRetainedOwnersLimit)
	if err != nil {
		panic("invalid original media retained owner defaults")
	}
	return governor, owners
}

// primaryReadRoute uses only configured Store anchors and catalog routing data.
// An exact-token governor needs every configured governing ancestor, unlike the
// source-open governor's dynamic path-overlap accounting. No filesystem probe or
// client-supplied pathname classifies the operation.
func (s *Store) primaryReadRoute(hint mediaSourceRootHint) (primaryio.Route, error) {
	root, domain, err := s.mediaSourceRootLane(hint)
	if err != nil {
		return primaryio.Route{}, err
	}
	route := primaryio.Route{Roots: []primaryio.RootKey{{Catalog: root.catalog, RootID: root.id}}}
	seen := make(map[string]bool)
	addDomain := func(path string) {
		path = filepath.Clean(path)
		if !seen[path] {
			seen[path] = true
			route.Domains = append(route.Domains, path)
		}
	}
	addDomain(domain)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.closing.Load() {
		return primaryio.Route{}, ErrUnavailable
	}
	for _, approved := range s.roots {
		if pathWithin(approved.path, hint.root.allowedPath) {
			addDomain(approved.path)
		}
	}
	// Route dimensions are bounded by the governor. Reject an unsupported
	// configuration rather than silently omitting a governing ancestor.
	if len(route.Domains) > 16 {
		return primaryio.Route{}, ErrUnavailable
	}
	return route, nil
}

// OpenOriginalMediaFor reopens the planning snapshot under fresh playback
// authority and hands its complete descriptor lifetime to a bounded reader.
// ctx is the actual delivery lifetime, not the planning timeout. The returned
// file is borrowed only for cancellation by the existing HTTP guard; callers
// must read through content and finish descriptor ownership with content.Close.
func (s *Store) OpenOriginalMediaFor(ctx context.Context, subject Subject, itemID, sourceID, expectedETag string) (*os.File, MediaFile, *primaryio.ReadSeeker, error) {
	return s.openOriginalMediaFor(ctx, subject, itemID, sourceID, expectedETag, s.openPublicMediaSourceWarm)
}

// OpenDirectOriginalMediaFor opens an original media file directly for delivery
// without a separate planning open. It reads the slim primary-media authority
// snapshot, opens and verifies the descriptor once under the preparation
// timeout, and binds the descriptor lifetime to a bounded ReadSeeker.
func (s *Store) OpenDirectOriginalMediaFor(prepare, ctx context.Context, subject Subject, itemID, sourceID string) (*os.File, MediaFile, *primaryio.ReadSeeker, error) {
	readSnapshot := func(ctx context.Context, subject Subject, itemID, sourceID string) (indexedMediaSource, error) {
		return s.readMediaRevalidationFor(ctx, subject, itemID, sourceID, false)
	}
	return s.openPreparedOriginalReadFor(prepare, ctx, subject, itemID, sourceID, "", false, readSnapshot, s.openPublicMediaSourceWarm)
}

// The private opener seam lets integration fixtures retain a real syscall owner
// past caller cancellation. Production always uses the public-source opener.
func (s *Store) openOriginalMediaFor(ctx context.Context, subject Subject, itemID, sourceID, expectedETag string, opener func(context.Context, indexedMediaSource) (*os.File, error)) (file *os.File, source MediaFile, content *primaryio.ReadSeeker, resultErr error) {
	// Planning retains its full public projection. Fresh delivery needs only
	// complete primary media facts and the same authority/identity/publication
	// proof; avoid unrelated catalog, parent, intro and subtitle projections.
	readSnapshot := func(ctx context.Context, subject Subject, itemID, sourceID string) (indexedMediaSource, error) {
		return s.readMediaRevalidationFor(ctx, subject, itemID, sourceID, false)
	}
	return s.openOriginalReadFor(ctx, subject, itemID, sourceID, expectedETag, readSnapshot, opener)
}

// openOriginalReadFor keeps delivery ownership independent from the authority
// purpose. Every snapshot and cancellation recheck uses the same purpose reader;
// sharing actual-read budgets must never grant playback or download authority.
func (s *Store) openOriginalReadFor(ctx context.Context, subject Subject, itemID, sourceID, expectedETag string, readSnapshot func(context.Context, Subject, string, string) (indexedMediaSource, error), opener func(context.Context, indexedMediaSource) (*os.File, error)) (file *os.File, source MediaFile, content *primaryio.ReadSeeker, resultErr error) {
	return s.openPreparedOriginalReadFor(ctx, ctx, subject, itemID, sourceID, expectedETag, true, readSnapshot, opener)
}

// Preparation has its own deadline; a handed-off reader retains only the actual
// response lifetime. A cancelled source worker still owns its admission and
// Store registration until its syscall and descriptor cleanup have retired.
func (s *Store) openPreparedOriginalReadFor(prepare, ctx context.Context, subject Subject, itemID, sourceID, expectedETag string, requireETag bool, readSnapshot func(context.Context, Subject, string, string) (indexedMediaSource, error), opener func(context.Context, indexedMediaSource) (*os.File, error)) (file *os.File, source MediaFile, content *primaryio.ReadSeeker, resultErr error) {
	if prepare == nil || ctx == nil || strings.TrimSpace(itemID) == "" || strings.ContainsRune(itemID, '\x00') ||
		strings.ContainsRune(sourceID, '\x00') || (requireETag && expectedETag == "") || strings.ContainsRune(expectedETag, '\x00') || readSnapshot == nil || opener == nil {
		return nil, MediaFile{}, nil, ErrInvalidInput
	}
	if s == nil || s.pool == nil {
		return nil, MediaFile{}, nil, ErrUnavailable
	}
	work, finish, err := s.beginMediaSourceLifetime(ctx)
	if err != nil {
		return nil, MediaFile{}, nil, err
	}
	opening, cancelOpening := context.WithCancel(prepare)
	stopOpening := context.AfterFunc(work, cancelOpening)
	defer func() {
		stopOpening()
		cancelOpening()
	}()
	if work.Err() != nil {
		cancelOpening()
	}
	owner, err := originalMediaReadOwners.Register(work)
	if err != nil {
		finish()
		if errors.Is(err, primaryio.ErrBusy) {
			return nil, MediaFile{}, nil, fmt.Errorf("%w: retain original media reader: %w", ErrBusy, err)
		}
		if errors.Is(err, primaryio.ErrClosed) {
			return nil, MediaFile{}, nil, fmt.Errorf("%w: retain original media reader: %w", ErrUnavailable, err)
		}
		return nil, MediaFile{}, nil, err
	}
	adopted := false
	var ownedFile *os.File
	var domainClaim *originalMediaReadDomainClaim
	defer func() {
		if adopted {
			return
		}
		// This is only the idle consumer registration. The source-open worker
		// retains its separate 4/3 admission and Store lifetime until its syscall
		// and any undelivered descriptor cleanup finish, even after this return.
		if ownedFile != nil {
			if closeErr := ownedFile.Close(); closeErr != nil && !errors.Is(closeErr, os.ErrClosed) {
				// Unknown descriptor retirement must retain both external pins and
				// the consumer record instead of advertising successful cleanup.
				resultErr = errors.Join(resultErr, fmt.Errorf("%w: close original media construction input: %w", ErrUnavailable, closeErr))
				return
			}
		}
		if err := owner.Complete(); err != nil {
			// An unretired owner must keep its Store registration. Successful
			// constructor transfer is the only path allowed to change this owner.
			resultErr = errors.Join(resultErr, fmt.Errorf("%w: retire original media reader: %w", ErrUnavailable, err))
			return
		}
		domainClaim.release()
		finish()
	}()
	var route primaryio.Route
	for attempt := 0; attempt < 2; attempt++ {
		usedCachedHint := false
		staleHint := false
		file, source, err = s.runPreparedMediaSourceWorker(opening, false, func(ctx context.Context) (mediaSourceRootHint, error) {
			var (
				hint    mediaSourceRootHint
				hintErr error
			)
			if attempt == 0 {
				hint, usedCachedHint, hintErr = s.readMediaSourceRootHintCached(ctx, itemID)
			} else {
				hint, hintErr = s.readMediaSourceRootHint(ctx, itemID)
				if hintErr == nil && taskSourceGrant(ctx) == nil {
					s.rootHints.put(itemID, hint)
				}
			}
			if hintErr != nil {
				return mediaSourceRootHint{}, hintErr
			}
			route, hintErr = s.primaryReadRoute(hint)
			if hintErr != nil {
				return mediaSourceRootHint{}, hintErr
			}
			domainClaim, hintErr = originalMediaReadDomains.acquire(route.Domains[0])
			if hintErr != nil {
				return mediaSourceRootHint{}, hintErr
			}
			return hint, nil
		}, func(ctx context.Context) (*os.File, MediaFile, error) {
			snapshot, err := readSnapshot(ctx, subject, itemID, sourceID)
			if err != nil {
				if usedCachedHint && errors.Is(err, ErrNotFound) {
					s.rootHints.delete(itemID)
				}
				return nil, MediaFile{}, err
			}
			if hint, governed := ctx.Value(mediaSourceRootContextKey{}).(mediaSourceRootHint); governed {
				if snapshot.root != hint.root {
					if usedCachedHint {
						s.rootHints.delete(itemID)
						staleHint = true
					}
					return nil, MediaFile{}, fmt.Errorf("%w: %w: source root changed while queued", ErrUnavailable, ErrSourceChanged)
				}
				if snapshot.rootBindingRevision != hint.bindingRevision {
					if usedCachedHint {
						s.rootHints.delete(itemID)
						staleHint = true
					}
					return nil, MediaFile{}, fmt.Errorf("%w: %w: source binding changed while queued", ErrUnavailable, ErrSourceChanged)
				}
				ctx = mediaSourceRootVerifiedContext(ctx)
			}
			if requireETag && snapshot.mediaFile.ETag != expectedETag {
				return nil, MediaFile{}, fmt.Errorf("%w: %w: original media snapshot changed before delivery", ErrUnavailable, ErrSourceChanged)
			}
			opened, err := opener(ctx, snapshot)
			if err != nil {
				// The actual source worker closes a nonnil error result while still
				// holding source-open I/O admission and Store lifetime.
				return opened, MediaFile{}, err
			}
			return opened, snapshot.mediaFile, nil
		}, func(ctx context.Context) error {
			_, err := readSnapshot(ctx, subject, itemID, sourceID)
			return err
		})
		if staleHint && attempt == 0 {
			domainClaim.release()
			domainClaim = nil
			continue
		}
		break
	}
	ownedFile = file
	if err != nil {
		return nil, MediaFile{}, nil, err
	}
	if err := opening.Err(); err != nil {
		return nil, MediaFile{}, nil, err
	}
	logicalSource := &originalMediaReadSource{reader: io.NewSectionReader(file, 0, source.Size), file: file}
	retired := func() {
		domainClaim.release()
		finish()
	}
	content, err = primaryio.NewReadSeeker(owner, route, primaryio.Foreground, logicalSource, primaryio.MaxReadChunkBytes, retired)
	if err != nil {
		return nil, MediaFile{}, nil, err
	}
	adopted = true
	return file, source, content, nil
}
