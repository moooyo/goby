package server

import (
	"context"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/library"
	"github.com/moooyo/goby/internal/transcode"
)

// Original responses have a separate lifetime from conversion jobs. The shared
// HTTP stream slots bound their count; this runtime fences shutdown and waits
// until their authorization watchers have stopped using the catalog.
type originalStreamRuntime struct {
	mu                 sync.Mutex
	ctx                context.Context
	cancel             context.CancelFunc
	closing            bool
	requests           sync.WaitGroup
	owners             map[originalStreamOwner]int
	sources            map[*originalSourceLease]struct{}
	instanceID         string
	resourceErr        error
	leaseSequence      uint64
	completionSequence uint64
	completed          [originalResourceCompletionLimit]originalResourceRecord
	completedHead      int
	completedCount     int
	authEpoch          atomic.Uint64
	touchInFlight      map[string]struct{}
	touchSlots         chan struct{}
}

type preRegisteredOriginalLease struct {
	lifetime            context.Context
	recheck             <-chan struct{}
	leave               func()
	bindSource          func(itemID, sourceID string)
	authEpoch           uint64
	playSessionID       string
	playSessionResolved bool
}

func (runtime *originalStreamRuntime) currentAuthEpoch() uint64 {
	if runtime == nil {
		return 0
	}
	return runtime.authEpoch.Load()
}

type originalSourceLease struct {
	owner            originalStreamOwner
	sessionID        string
	itemID, sourceID string
	cancel           context.CancelFunc
	recheck          chan struct{}
	done             chan struct{}
	resource         originalResourceRecord
}

const (
	maxOriginalOwnerStreams       = 16
	originalGuardFallbackInterval = 30 * time.Second
)

type originalStreamOwner struct {
	application bool
	id          string
}

func newOriginalStreamRuntime() *originalStreamRuntime {
	ctx, cancel := context.WithCancel(context.Background())
	instanceID, resourceErr := newOriginalResourceInstanceID()
	return &originalStreamRuntime{
		ctx:           ctx,
		cancel:        cancel,
		owners:        make(map[originalStreamOwner]int),
		instanceID:    instanceID,
		resourceErr:   resourceErr,
		touchInFlight: make(map[string]struct{}),
		touchSlots:    make(chan struct{}, 4),
	}
}

// enqueueSessionTouch records due Emby presence timestamps asynchronously off
// the Direct Play first-byte critical path. Concurrency is bounded and
// deduplicated per session ID, and shutdown joins any active touch via requests.
func (runtime *originalStreamRuntime) enqueueSessionTouch(users *identity.Store, principal identity.Principal, peer string) {
	if runtime == nil || users == nil || principal.IsApplicationKey() || principal.SessionID == "" {
		return
	}
	runtime.mu.Lock()
	if runtime.closing || runtime.touchSlots == nil {
		runtime.mu.Unlock()
		return
	}
	if _, active := runtime.touchInFlight[principal.SessionID]; active {
		runtime.mu.Unlock()
		return
	}
	select {
	case runtime.touchSlots <- struct{}{}:
	default:
		runtime.mu.Unlock()
		return
	}
	if runtime.touchInFlight == nil {
		runtime.touchInFlight = make(map[string]struct{})
	}
	runtime.touchInFlight[principal.SessionID] = struct{}{}
	runtime.requests.Add(1)
	runtime.mu.Unlock()

	go func() {
		defer func() {
			<-runtime.touchSlots
			runtime.mu.Lock()
			delete(runtime.touchInFlight, principal.SessionID)
			runtime.mu.Unlock()
			runtime.requests.Done()
		}()
		touchCtx, cancel := context.WithTimeout(runtime.ctx, 3*time.Second)
		defer cancel()
		_ = users.TouchClientSessionFromAddress(touchCtx, principal, peer)
	}()
}

func (runtime *originalStreamRuntime) hasActiveStreams() bool {
	if runtime == nil {
		return false
	}
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	return len(runtime.sources) > 0 || len(runtime.owners) > 0
}

// checkOwnerCapacity performs a fast pre-open check so bursts over the
// per-owner original limit reject before doing catalog/filesystem open work.
// enterSourceWatched still enforces the exact limit atomically before headers.
func (runtime *originalStreamRuntime) checkOwnerCapacity(principal identity.Principal) error {
	if runtime == nil {
		return context.Canceled
	}
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	if runtime.closing {
		return context.Canceled
	}
	owner := originalStreamOwner{id: principal.User.ID}
	if principal.IsApplicationKey() {
		owner.application, owner.id = true, principal.SessionID
	}
	if owner.id == "" {
		return identity.ErrUnauthorized
	}
	if runtime.owners[owner] >= maxOriginalOwnerStreams {
		return library.ErrBusy
	}
	return nil
}

func (runtime *originalStreamRuntime) enter(principal identity.Principal) (context.Context, func(), error) {
	return runtime.enterSource(principal, "", "")
}

// Source registration precedes the final catalog check. A publication either
// cancels this lease or is observed by that check before any response headers.
func (runtime *originalStreamRuntime) enterSource(principal identity.Principal, itemID, sourceID string) (context.Context, func(), error) {
	lifetime, _, leave, err := runtime.enterSourceWatched(principal, itemID, sourceID)
	return lifetime, leave, err
}

func (runtime *originalStreamRuntime) enterSourceWatched(principal identity.Principal, itemID, sourceID string) (context.Context, <-chan struct{}, func(), error) {
	lease, err := runtime.enterSourcePreRegistered(principal, itemID, sourceID, 0)
	if err != nil {
		return nil, nil, nil, err
	}
	return lease.lifetime, lease.recheck, lease.leave, nil
}

func (runtime *originalStreamRuntime) enterSourcePreRegistered(principal identity.Principal, itemID, sourceID string, authEpoch uint64) (*preRegisteredOriginalLease, error) {
	if runtime == nil {
		return nil, context.Canceled
	}
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	if runtime.closing {
		return nil, context.Canceled
	}
	owner := originalStreamOwner{id: principal.User.ID}
	if principal.IsApplicationKey() {
		owner.application, owner.id = true, principal.SessionID
	}
	if owner.id == "" {
		return nil, identity.ErrUnauthorized
	}
	if runtime.owners[owner] >= maxOriginalOwnerStreams {
		return nil, library.ErrBusy
	}
	record, err := runtime.nextResourceLease(itemID, sourceID)
	if err != nil {
		return nil, err
	}
	runtime.owners[owner]++
	runtime.requests.Add(1)
	lifetime, cancel := context.WithCancel(runtime.ctx)
	lease := &originalSourceLease{
		owner:     owner,
		sessionID: principal.SessionID,
		itemID:    itemID,
		sourceID:  sourceID,
		cancel:    cancel,
		recheck:   make(chan struct{}, 1),
		done:      make(chan struct{}),
		resource:  record,
	}
	if runtime.sources == nil {
		runtime.sources = make(map[*originalSourceLease]struct{})
	}
	runtime.sources[lease] = struct{}{}
	bindSource := func(resolvedItemID, resolvedSourceID string) {
		runtime.mu.Lock()
		if resolvedItemID != "" {
			lease.itemID = resolvedItemID
		}
		if resolvedSourceID != "" {
			lease.sourceID = resolvedSourceID
		}
		if originalResourceIdentifier(lease.itemID) && originalResourceIdentifier(lease.sourceID) {
			lease.resource.identifiersValid = true
			lease.resource.itemID = strings.Clone(lease.itemID)
			lease.resource.mediaSourceID = strings.Clone(lease.sourceID)
		}
		runtime.mu.Unlock()
	}
	var once sync.Once
	leave := func() {
		once.Do(func() {
			runtime.mu.Lock()
			if runtime.owners[owner] <= 1 {
				delete(runtime.owners, owner)
			} else {
				runtime.owners[owner]--
			}
			delete(runtime.sources, lease)
			cancel()
			close(lease.done)
			// Existing guard cleanup joins its watcher before invoking leave.
			// This records that callback, not a claim that every source FD closed.
			runtime.completeResourceLease(lease.resource)
			runtime.mu.Unlock()
			runtime.requests.Done()
		})
	}
	return &preRegisteredOriginalLease{
		lifetime:   lifetime,
		recheck:    lease.recheck,
		leave:      leave,
		bindSource: bindSource,
		authEpoch:  authEpoch,
	}, nil
}

func (runtime *originalStreamRuntime) retireSource(itemID, sourceID string) []<-chan struct{} {
	if runtime == nil {
		return nil
	}
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	var pending []<-chan struct{}
	for lease := range runtime.sources {
		if lease.itemID == itemID && (lease.sourceID == "" || lease.sourceID == sourceID) {
			lease.cancel()
			pending = append(pending, lease.done)
		}
	}
	return pending
}

func (runtime *originalStreamRuntime) retireSession(sessionID string) {
	if runtime == nil || sessionID == "" {
		return
	}
	runtime.authEpoch.Add(1)
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	for lease := range runtime.sources {
		if lease.sessionID == sessionID {
			lease.cancel()
		}
	}
}

func (runtime *originalStreamRuntime) recheckUser(userID string) {
	if runtime == nil || userID == "" {
		return
	}
	runtime.authEpoch.Add(1)
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	for lease := range runtime.sources {
		if !lease.owner.application && lease.owner.id == userID {
			select {
			case lease.recheck <- struct{}{}:
			default:
			}
		}
	}
}

func (runtime *originalStreamRuntime) recheckAll() {
	if runtime == nil {
		return
	}
	runtime.authEpoch.Add(1)
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	for lease := range runtime.sources {
		select {
		case lease.recheck <- struct{}{}:
		default:
		}
	}
}

func (runtime *originalStreamRuntime) stop() {
	if runtime == nil {
		return
	}
	runtime.authEpoch.Add(1)
	runtime.mu.Lock()
	runtime.closing = true
	runtime.cancel()
	runtime.mu.Unlock()
}

func (runtime *originalStreamRuntime) wait() {
	if runtime != nil {
		runtime.requests.Wait()
	}
}

func (s *Server) authorizeOriginal(ctx context.Context, principal identity.Principal, source library.MediaFile) error {
	_, err := s.authorizeOriginalPolicy(ctx, principal, source)
	return err
}

func (s *Server) authorizeOriginalPolicy(ctx context.Context, principal identity.Principal, source library.MediaFile) (identity.Principal, error) {
	fresh, err := s.identity.RevalidateSessionAuthority(ctx, principal)
	if err != nil {
		return fresh, err
	}
	if fresh.IsApplicationKey() != principal.IsApplicationKey() || fresh.User.ID != principal.User.ID ||
		fresh.ClientSessionID != principal.ClientSessionID ||
		fresh.SessionID != principal.SessionID || fresh.Client.DeviceID != principal.Client.DeviceID {
		return fresh, library.ErrNotFound
	}
	current, err := s.library.VerifyMediaSourceFor(ctx, librarySubject(fresh, fresh.User.ID), source.Item.ID, source.SourceID, false, source)
	if err != nil {
		return fresh, err
	}
	if current.ETag != source.ETag {
		return fresh, library.ErrSourceChanged
	}
	if !principalOriginalBitrateAllowed(fresh, current) {
		return fresh, library.ErrForbidden
	}
	return fresh, nil
}

// guardOriginalMedia rechecks access before headers and during long responses.
// Revocations, policy mutations, and library changes wake or cancel watchers
// immediately via events, backed by a long fallback ticker for out-of-band
// catalog/filesystem drift. Permanent revocation closes the source and
// interrupts a blocked HTTP write; transient database or storage observations
// do not erase an existing grant. Its known credential expiry remains a hard
// bound during those observations. Cleanup joins the watcher before the
// connection can serve another request.
func (s *Server) guardOriginalMedia(w http.ResponseWriter, r *http.Request, file *os.File, source library.MediaFile) (context.Context, func(), error) {
	return s.guardOriginalMediaWithLease(w, r, file, source, nil)
}

func (s *Server) guardOriginalMediaWithLease(w http.ResponseWriter, r *http.Request, file *os.File, source library.MediaFile, pre *preRegisteredOriginalLease) (context.Context, func(), error) {
	principal := r.Context().Value(principalKey).(identity.Principal)
	var (
		lifetime context.Context
		recheck  <-chan struct{}
		leave    func()
		err      error
	)
	if pre != nil {
		lifetime, recheck, leave = pre.lifetime, pre.recheck, pre.leave
	} else {
		lifetime, recheck, leave, err = s.originals.enterSourceWatched(principal, source.Item.ID, source.SourceID)
		if err != nil {
			return nil, nil, err
		}
	}
	work, cancel := context.WithCancel(r.Context())
	stopLifetime := context.AfterFunc(lifetime, cancel)
	var expiresAt time.Time
	var expiryTimer *time.Timer
	// Setup and then the watcher own this state. Cleanup joins the watcher
	// before stopping the last timer or reading the effective deadline.
	tightenExpiry := func(current identity.Principal) {
		if current.IsApplicationKey() || current.ExpiresAt.IsZero() ||
			!expiresAt.IsZero() && !current.ExpiresAt.Before(expiresAt) {
			return
		}
		expiresAt = current.ExpiresAt
		if expiryTimer != nil {
			expiryTimer.Stop()
		}
		expiryTimer = time.AfterFunc(time.Until(expiresAt), cancel)
	}
	stopExpiry := func() {
		if expiryTimer != nil {
			expiryTimer.Stop()
		}
	}
	tightenExpiry(principal)
	check, stopCheck := context.WithTimeout(work, 10*time.Second)
	var fresh identity.Principal
	// When the Direct Play fast path registered this lease before opening and
	// verifying the source, and no in-process revocation or policy change fired
	// since requireEmby authenticated the request, avoid repeating the session
	// and media-source database queries.
	fastVerified := pre != nil &&
		!principal.IsApplicationKey() &&
		lifetime.Err() == nil &&
		len(recheck) == 0 &&
		s.originals.currentAuthEpoch() == pre.authEpoch &&
		(principal.ExpiresAt.IsZero() || time.Now().Before(principal.ExpiresAt))
	if fastVerified {
		fresh = principal
		if !principalOriginalBitrateAllowed(fresh, source) {
			err = library.ErrForbidden
		}
	} else {
		fresh, err = s.authorizeOriginalPolicy(check, principal, source)
	}
	tightenExpiry(fresh)
	var scope transcode.Scope
	if err == nil {
		if fastVerified && pre.playSessionResolved && r.Method != http.MethodHead {
			scope = transcode.Scope{
				ApplicationKey:      fresh.IsApplicationKey(),
				ApplicationClientID: fresh.ClientSessionID,
				UserID:              fresh.User.ID,
				AuthSessionID:       fresh.SessionID,
				DeviceID:            fresh.Client.DeviceID,
				PlaySessionID:       pre.playSessionID,
				ItemID:              source.Item.ID,
				SourceID:            source.SourceID,
			}
		} else {
			scope, err = s.originalMediaPolicyScope(check, r, fresh, source)
		}
	}
	stopCheck()
	if err != nil {
		stopExpiry()
		stopLifetime()
		cancel()
		leave()
		return nil, nil, err
	}
	policyDone := func() {}
	if r.Method != http.MethodHead {
		policyWork, done, err := s.acquireMediaPolicy(work, fresh, scope)
		if err != nil {
			stopExpiry()
			stopLifetime()
			cancel()
			leave()
			return nil, nil, err
		}
		work, policyDone = policyWork, done
	}
	work = context.WithValue(work, mediaPolicyScopeContextKey{}, scope)
	finished, watched := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(watched)
		ticker := time.NewTicker(originalGuardFallbackInterval)
		defer ticker.Stop()
		abort := func() {
			cancel()
			_ = file.Close()
		}
		revalidate := func() bool {
			check, stopCheck := context.WithTimeout(work, 750*time.Millisecond)
			fresh, err := s.authorizeOriginalPolicy(check, principal, source)
			tightenExpiry(fresh)
			if err == nil {
				err = s.checkMediaPolicy(fresh, scope)
			}
			stopCheck()
			if permanentHLSError(err) {
				s.releaseMediaPolicy(scope)
				abort()
				return false
			}
			return true
		}
		for {
			select {
			case <-finished:
				return
			case <-work.Done():
				abort()
				return
			case <-recheck:
				if !revalidate() {
					return
				}
				ticker.Reset(originalGuardFallbackInterval)
			case <-ticker.C:
				if !revalidate() {
					return
				}
			}
		}
	}()
	finish := func() {
		close(finished)
		stopLifetime()
		cancel()
		<-watched
		stopExpiry()
		if !expiresAt.IsZero() && !time.Now().Before(expiresAt) {
			// Expired credentials cannot resume an idle lease with another range.
			s.releaseMediaPolicy(scope)
		}
		policyDone()
		leave()
	}
	return work, finish, nil
}
