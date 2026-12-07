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
	touchPending       map[string]identity.ClientSessionTouch
	touchFlusherActive bool
	touchWake          chan struct{}
	sweeperStarted     bool
	sweeperWake        chan struct{}
	sweeperDone        chan struct{}
}

type originalLeaseWatch struct {
	revalidate     func() bool
	nextCheckAt    time.Time
	recheckPending bool
	running        bool
	detached       bool
	done           chan struct{}
}

type preRegisteredOriginalLease struct {
	lease               *originalSourceLease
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
	watch            *originalLeaseWatch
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
		ctx:          ctx,
		cancel:       cancel,
		owners:       make(map[originalStreamOwner]int),
		instanceID:   instanceID,
		resourceErr:  resourceErr,
		touchPending: make(map[string]identity.ClientSessionTouch),
		touchWake:    make(chan struct{}, 1),
	}
}

const (
	sessionTouchMaxPending = 1024
	sessionTouchBatchLimit = 64
	sessionTouchBatchDelay = 250 * time.Millisecond
)

// enqueueSessionTouch coalesces due Emby presence timestamps asynchronously off
// the Direct Play and TimeUpdate critical paths into bulk UNNEST batches.
// Concurrency is bounded to one background flusher joined on shutdown via requests.
func (runtime *originalStreamRuntime) enqueueSessionTouch(users *identity.Store, principal identity.Principal, peer string) {
	if runtime == nil || users == nil || principal.IsApplicationKey() || principal.SessionID == "" {
		return
	}
	runtime.mu.Lock()
	if runtime.closing {
		runtime.mu.Unlock()
		return
	}
	if runtime.touchPending == nil {
		runtime.touchPending = make(map[string]identity.ClientSessionTouch)
	}
	if _, exists := runtime.touchPending[principal.SessionID]; !exists && len(runtime.touchPending) >= sessionTouchMaxPending {
		runtime.mu.Unlock()
		return
	}
	runtime.touchPending[principal.SessionID] = identity.ClientSessionTouch{
		Principal: principal,
		PeerIP:    peer,
	}
	flushNow := len(runtime.touchPending) >= sessionTouchBatchLimit
	if flushNow && runtime.touchWake != nil {
		select {
		case runtime.touchWake <- struct{}{}:
		default:
		}
	}
	if runtime.touchFlusherActive {
		runtime.mu.Unlock()
		return
	}
	runtime.touchFlusherActive = true
	if runtime.touchWake == nil {
		runtime.touchWake = make(chan struct{}, 1)
	}
	wake := runtime.touchWake
	runtime.requests.Add(1)
	runtime.mu.Unlock()

	go runtime.runSessionTouchFlusher(users, wake)
}

func (runtime *originalStreamRuntime) runSessionTouchFlusher(users *identity.Store, wake <-chan struct{}) {
	defer runtime.requests.Done()
	for {
		runtime.mu.Lock()
		if runtime.closing || len(runtime.touchPending) == 0 {
			runtime.touchFlusherActive = false
			runtime.mu.Unlock()
			return
		}
		needWait := len(runtime.touchPending) < sessionTouchBatchLimit
		runtime.mu.Unlock()

		if needWait {
			timer := time.NewTimer(sessionTouchBatchDelay)
			select {
			case <-runtime.ctx.Done():
				timer.Stop()
				runtime.mu.Lock()
				clear(runtime.touchPending)
				runtime.touchFlusherActive = false
				runtime.mu.Unlock()
				return
			case <-wake:
				timer.Stop()
			case <-timer.C:
			}
		}

		runtime.mu.Lock()
		if runtime.closing || len(runtime.touchPending) == 0 {
			clear(runtime.touchPending)
			runtime.touchFlusherActive = false
			runtime.mu.Unlock()
			return
		}
		limit := min(len(runtime.touchPending), sessionTouchBatchLimit)
		batch := make([]identity.ClientSessionTouch, 0, limit)
		for sid, item := range runtime.touchPending {
			batch = append(batch, item)
			delete(runtime.touchPending, sid)
			if len(batch) >= sessionTouchBatchLimit {
				break
			}
		}
		runtime.mu.Unlock()

		touchCtx, cancel := context.WithTimeout(runtime.ctx, 3*time.Second)
		_ = users.TouchClientSessionsBatch(touchCtx, batch)
		cancel()
	}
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
		lease:      lease,
		lifetime:   lifetime,
		recheck:    lease.recheck,
		leave:      leave,
		bindSource: bindSource,
		authEpoch:  authEpoch,
	}, nil
}

func (runtime *originalStreamRuntime) ensureSweeperLocked() {
	if runtime.sweeperStarted || runtime.closing {
		return
	}
	runtime.sweeperStarted = true
	runtime.sweeperWake = make(chan struct{}, 1)
	runtime.sweeperDone = make(chan struct{})
	go runtime.runWatchSweeper()
}

func (runtime *originalStreamRuntime) wakeSweeperLocked() {
	if runtime.sweeperWake != nil {
		select {
		case runtime.sweeperWake <- struct{}{}:
		default:
		}
	}
}

func (runtime *originalStreamRuntime) attachWatch(lease *originalSourceLease, watch *originalLeaseWatch) {
	if runtime == nil || lease == nil || watch == nil {
		return
	}
	runtime.mu.Lock()
	lease.watch = watch
	runtime.ensureSweeperLocked()
	// If a recheck arrived before attachWatch ran, process it immediately.
	select {
	case <-lease.recheck:
		watch.recheckPending = true
		runtime.wakeSweeperLocked()
	default:
	}
	runtime.mu.Unlock()
}

func (runtime *originalStreamRuntime) detachWatch(lease *originalSourceLease, watch *originalLeaseWatch) {
	if runtime == nil || lease == nil || watch == nil {
		return
	}
	runtime.mu.Lock()
	if lease.watch == watch {
		lease.watch = nil
	}
	watch.detached = true
	if !watch.running {
		runtime.mu.Unlock()
		return
	}
	if watch.done == nil {
		watch.done = make(chan struct{})
	}
	done := watch.done
	runtime.mu.Unlock()
	<-done
}

func (runtime *originalStreamRuntime) runWatchSweeper() {
	defer close(runtime.sweeperDone)
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-runtime.ctx.Done():
			return
		case <-runtime.sweeperWake:
		case <-ticker.C:
		}
		now := time.Now()
		var due []*originalLeaseWatch
		runtime.mu.Lock()
		for lease := range runtime.sources {
			w := lease.watch
			if w == nil || w.detached || w.running {
				continue
			}
			if w.recheckPending || !now.Before(w.nextCheckAt) {
				w.recheckPending = false
				w.running = true
				due = append(due, w)
			}
		}
		runtime.mu.Unlock()
		for _, w := range due {
			go func(watch *originalLeaseWatch) {
				keep := watch.revalidate()
				runtime.mu.Lock()
				watch.running = false
				if keep && !watch.detached {
					watch.nextCheckAt = time.Now().Add(originalGuardFallbackInterval)
				}
				if watch.done != nil {
					close(watch.done)
					watch.done = nil
				}
				wake := keep && !watch.detached && watch.recheckPending
				if wake {
					runtime.wakeSweeperLocked()
				}
				runtime.mu.Unlock()
			}(w)
		}
	}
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
	woke := false
	for lease := range runtime.sources {
		if !lease.owner.application && lease.owner.id == userID {
			if lease.watch != nil && !lease.watch.detached {
				lease.watch.recheckPending = true
				woke = true
			} else {
				select {
				case lease.recheck <- struct{}{}:
				default:
				}
			}
		}
	}
	if woke {
		runtime.wakeSweeperLocked()
	}
}

func (runtime *originalStreamRuntime) recheckAll() {
	if runtime == nil {
		return
	}
	runtime.authEpoch.Add(1)
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	woke := false
	for lease := range runtime.sources {
		if lease.watch != nil && !lease.watch.detached {
			lease.watch.recheckPending = true
			woke = true
		} else {
			select {
			case lease.recheck <- struct{}{}:
			default:
			}
		}
	}
	if woke {
		runtime.wakeSweeperLocked()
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
		runtime.mu.Lock()
		done := runtime.sweeperDone
		runtime.mu.Unlock()
		if done != nil {
			<-done
		}
	}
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

// guardOriginalMediaWithLease rechecks access before headers and during long
// responses. Revocations, policy mutations, and library changes wake or cancel
// watchers immediately via events, backed by a long fallback ticker for
// out-of-band catalog/filesystem drift. Permanent revocation closes the source
// and interrupts a blocked HTTP write; transient database or storage
// observations do not erase an existing grant. Its known credential expiry
// remains a hard bound during those observations. Cleanup joins the watcher
// before the connection can serve another request.
func (s *Server) guardOriginalMediaWithLease(w http.ResponseWriter, r *http.Request, file *os.File, source library.MediaFile, pre *preRegisteredOriginalLease) (context.Context, func(), error) {
	principal := r.Context().Value(principalKey).(identity.Principal)
	var (
		sourceLease *originalSourceLease
		lifetime    context.Context
		recheck     <-chan struct{}
		leave       func()
		err         error
	)
	if pre != nil {
		sourceLease, lifetime, recheck, leave = pre.lease, pre.lifetime, pre.recheck, pre.leave
	} else {
		var created *preRegisteredOriginalLease
		created, err = s.originals.enterSourcePreRegistered(principal, source.Item.ID, source.SourceID, 0)
		if err != nil {
			return nil, nil, err
		}
		sourceLease, lifetime, recheck, leave = created.lease, created.lifetime, created.recheck, created.leave
	}
	work, cancel := context.WithCancel(r.Context())
	stopLifetime := context.AfterFunc(lifetime, cancel)
	var expiryMu sync.Mutex
	var expiresAt time.Time
	var expiryTimer *time.Timer
	// Only arm a per-request timer when credential expiry is within 2 fallback
	// intervals; longer-lived sessions (e.g. 30-day tokens) are checked by the
	// shared sweeper without allocating a timer on every short Range GET.
	tightenExpiry := func(current identity.Principal) {
		if current.IsApplicationKey() || current.ExpiresAt.IsZero() {
			return
		}
		expiryMu.Lock()
		defer expiryMu.Unlock()
		if !expiresAt.IsZero() && !current.ExpiresAt.Before(expiresAt) {
			return
		}
		expiresAt = current.ExpiresAt
		remaining := time.Until(expiresAt)
		if remaining <= 2*originalGuardFallbackInterval {
			if expiryTimer != nil {
				expiryTimer.Stop()
			}
			expiryTimer = time.AfterFunc(remaining, cancel)
		}
	}
	stopExpiry := func() {
		expiryMu.Lock()
		if expiryTimer != nil {
			expiryTimer.Stop()
			expiryTimer = nil
		}
		expiryMu.Unlock()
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
	abort := func() {
		cancel()
		_ = file.Close()
	}
	stopWorkAbort := context.AfterFunc(work, abort)
	watch := &originalLeaseWatch{
		nextCheckAt: time.Now().Add(originalGuardFallbackInterval),
		revalidate: func() bool {
			if work.Err() != nil {
				abort()
				return false
			}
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
		},
	}
	s.originals.attachWatch(sourceLease, watch)
	finish := func() {
		s.originals.detachWatch(sourceLease, watch)
		stopWorkAbort()
		stopLifetime()
		cancel()
		stopExpiry()
		expiryMu.Lock()
		expired := !expiresAt.IsZero() && !time.Now().Before(expiresAt)
		expiryMu.Unlock()
		if expired {
			// Expired credentials cannot resume an idle lease with another range.
			s.releaseMediaPolicy(scope)
		}
		policyDone()
		leave()
	}
	return work, finish, nil
}
