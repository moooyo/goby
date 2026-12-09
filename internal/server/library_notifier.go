package server

import (
	"encoding/json"
	"strings"
	"sync"

	"github.com/moooyo/goby/internal/events"
	"github.com/moooyo/goby/internal/library"
)

const (
	libraryNotificationCapacity   = 64
	libraryNotificationQueueBytes = 256 * 1024
	libraryNotificationBatchBytes = 64 * 1024
	libraryNotificationChanges    = 512
	// Kind, four string headers, and four boolean flags fit in 80 bytes on
	// 64-bit builds; copied string contents are charged separately below.
	libraryNotificationChangeBytes = 80
)

type libraryNotificationStore interface {
	SetCatalogChangeListener(func(library.CatalogNotification))
}

type queuedLibraryNotification struct {
	notification library.CatalogNotification
	bytes        int
	generation   uint64
}

// One worker preserves post-commit callback order. Queue budgets include the
// active entry. Generation changes invalidate work already being encoded when
// resynchronization discards the queue, so it cannot reach a new subscription.
type libraryNotifier struct {
	store      libraryNotificationStore
	hub        *events.Hub
	mu         sync.Mutex
	onChange   []func()
	closed     bool
	generation uint64
	queue      []*queuedLibraryNotification
	active     *queuedLibraryNotification
	count      int
	bytes      int
	ready      chan struct{}
	done       chan struct{}
}

func newLibraryNotifier(store libraryNotificationStore, hub *events.Hub) *libraryNotifier {
	n := &libraryNotifier{store: store, hub: hub, ready: make(chan struct{}, 1), done: make(chan struct{}),
		queue: make([]*queuedLibraryNotification, 0, libraryNotificationCapacity)}
	go n.run()
	if store != nil {
		store.SetCatalogChangeListener(n.Enqueue)
	}
	return n
}

func (n *libraryNotifier) SetOnChange(fn func()) {
	if n == nil {
		return
	}
	n.mu.Lock()
	if fn == nil {
		n.onChange = nil
	} else {
		n.onChange = []func(){fn}
	}
	n.mu.Unlock()
}

func (n *libraryNotifier) AddOnChange(fn func()) {
	if n == nil || fn == nil {
		return
	}
	n.mu.Lock()
	next := make([]func(), len(n.onChange)+1)
	copy(next, n.onChange)
	next[len(n.onChange)] = fn
	n.onChange = next
	n.mu.Unlock()
}

func invokeLibraryOnChange(callbacks []func()) {
	for _, fn := range callbacks {
		if fn != nil {
			fn()
		}
	}
}

// Enqueue does no database or network work and never waits for queue capacity.
// Callers may release or reuse their input immediately after this bounded copy.
// The callback's outcome cannot change the transaction that already committed.
func (n *libraryNotifier) Enqueue(notification library.CatalogNotification) {
	if n == nil || n.hub == nil {
		return
	}
	n.mu.Lock()
	onChange := n.onChange
	if n.closed {
		n.mu.Unlock()
		return
	}
	size, valid := catalogNotificationSize(notification)
	if notification.Resync || !valid {
		n.resyncLocked()
		n.mu.Unlock()
		invokeLibraryOnChange(onChange)
		return
	}
	if len(notification.Changes) == 0 {
		n.mu.Unlock()
		return
	}
	if n.count >= libraryNotificationCapacity || size > libraryNotificationQueueBytes-n.bytes {
		n.resyncLocked()
		n.mu.Unlock()
		invokeLibraryOnChange(onChange)
		return
	}
	defer func() {
		invokeLibraryOnChange(onChange)
	}()
	defer n.mu.Unlock()
	changes := make([]library.CatalogChange, len(notification.Changes))
	for index, change := range notification.Changes {
		changes[index] = change
		changes[index].ItemID = strings.Clone(change.ItemID)
		changes[index].LibraryID = strings.Clone(change.LibraryID)
		changes[index].ParentID = strings.Clone(change.ParentID)
		changes[index].PreviousParentID = strings.Clone(change.PreviousParentID)
	}
	n.queue = append(n.queue, &queuedLibraryNotification{notification: library.CatalogNotification{Changes: changes},
		bytes: size, generation: n.generation})
	n.count++
	n.bytes += size
	n.signal()
}

func catalogNotificationSize(notification library.CatalogNotification) (int, bool) {
	if len(notification.Changes) > libraryNotificationChanges {
		return 0, false
	}
	size := 32
	for _, change := range notification.Changes {
		if (change.Kind != library.CatalogAdded && change.Kind != library.CatalogUpdated && change.Kind != library.CatalogRemoved) ||
			!validLibraryChangedID(change.ItemID) || !validLibraryChangedID(change.LibraryID) ||
			(change.ParentID != "" && !validLibraryChangedID(change.ParentID)) || change.ParentID == change.ItemID ||
			(change.PreviousParentID != "" && (change.Kind != library.CatalogUpdated || change.IsCollectionFolder ||
				!validLibraryChangedID(change.PreviousParentID) || change.ParentID == "" ||
				change.PreviousParentID == change.ParentID || change.PreviousParentID == change.ItemID)) ||
			((change.ChildrenAdded || change.ChildrenRemoved) && (change.Kind != library.CatalogUpdated || !change.IsFolder)) ||
			(change.IsCollectionFolder && (!change.IsFolder || change.ItemID != change.LibraryID || change.ParentID != "")) {
			return 0, false
		}
		size += libraryNotificationChangeBytes + len(change.ItemID) + len(change.LibraryID) + len(change.ParentID) + len(change.PreviousParentID)
		if size > libraryNotificationBatchBytes {
			return 0, false
		}
	}
	return size, true
}

// Detach before closing the queue. A callback loaded before detachment may
// still finish; its final Enqueue sees closed. The signal channel stays open.
func (n *libraryNotifier) Close() {
	if n == nil {
		return
	}
	if n.store != nil {
		n.store.SetCatalogChangeListener(nil)
	}
	n.mu.Lock()
	n.closed = true
	n.generation++
	n.discardQueuedLocked()
	n.signal()
	n.mu.Unlock()
	<-n.done
}

func (n *libraryNotifier) signal() {
	select {
	case n.ready <- struct{}{}:
	default:
	}
}

func (n *libraryNotifier) discardQueuedLocked() {
	for _, entry := range n.queue {
		n.count--
		n.bytes -= entry.bytes
	}
	clear(n.queue)
	n.queue = n.queue[:0]
}

// Hub methods never call back into this notifier. Serializing publication and
// disconnect under n.mu prevents an invalidated old entry from reaching a
// subscriber that reconnects after overflow. Both operations are memory-only.
func (n *libraryNotifier) resyncLocked() {
	n.generation++
	n.discardQueuedLocked()
	n.hub.DisconnectAll()
}

func (n *libraryNotifier) run() {
	defer close(n.done)
	for {
		n.mu.Lock()
		if n.closed {
			n.mu.Unlock()
			return
		}
		if len(n.queue) == 0 {
			n.mu.Unlock()
			<-n.ready
			continue
		}
		entry := n.queue[0]
		copy(n.queue, n.queue[1:])
		n.queue[len(n.queue)-1] = nil
		n.queue = n.queue[:len(n.queue)-1]
		n.active = entry
		n.mu.Unlock()

		envelope, err := catalogNotificationEnvelope(entry.notification)
		n.mu.Lock()
		if !n.closed && entry.generation == n.generation {
			if err == nil && len(envelope.Data) != 0 {
				_, err = n.hub.PublishAll(envelope)
			}
			if err != nil {
				n.resyncLocked()
			}
		}
		n.active = nil
		n.count--
		n.bytes -= entry.bytes
		n.mu.Unlock()
	}
}

type catalogChangeKey struct {
	itemID    string
	libraryID string
}

// Each completed path can be reused by later descendants in this immutable
// batch. The returned visit count measures graph work independently of encoding.
func validateCatalogChangeParents(byKey map[catalogChangeKey]library.CatalogChange) (int, error) {
	const (
		visiting = 1
		complete = 2
	)
	states := make(map[catalogChangeKey]uint8, len(byKey))
	path := make([]catalogChangeKey, 0, len(byKey))
	for key, change := range byKey {
		path = path[:0]
	walk:
		for {
			switch states[key] {
			case visiting:
				return len(states), events.ErrResyncRequired
			case complete:
				break walk
			}
			states[key] = visiting
			path = append(path, key)
			if previous, exists := byKey[catalogChangeKey{change.PreviousParentID, change.LibraryID}]; change.PreviousParentID != "" && exists && !previous.IsFolder {
				return len(states), events.ErrResyncRequired
			}
			if change.ParentID == "" {
				break
			}
			parentKey := catalogChangeKey{change.ParentID, change.LibraryID}
			parent, exists := byKey[parentKey]
			if !exists {
				break
			}
			// A completed parent still needs to be a folder for this edge.
			if !parent.IsFolder {
				return len(states), events.ErrResyncRequired
			}
			key, change = parentKey, parent
		}
		for _, key := range path {
			states[key] = complete
		}
	}
	return len(states), nil
}

// A notification is a committed batch, not a stream to reorder or coalesce.
// Same-kind duplicates and shared-library scopes are representable. Different
// kinds for one ID, conflicting facts in one library, and cycles require a
// fresh snapshot rather than inventing a net state and silently losing a change.
func catalogNotificationEnvelope(notification library.CatalogNotification) (events.Envelope, error) {
	if _, valid := catalogNotificationSize(notification); !valid || notification.Resync {
		return events.Envelope{}, events.ErrResyncRequired
	}
	if len(notification.Changes) == 0 {
		return events.Envelope{}, nil
	}
	byKey := make(map[catalogChangeKey]library.CatalogChange, len(notification.Changes))
	byItem := make(map[string]library.CatalogChange, len(notification.Changes))
	for _, change := range notification.Changes {
		key := catalogChangeKey{change.ItemID, change.LibraryID}
		if previous, exists := byKey[key]; exists && previous != change {
			return events.Envelope{}, events.ErrResyncRequired
		}
		if previous, exists := byItem[change.ItemID]; exists &&
			(previous.Kind != change.Kind || previous.IsFolder != change.IsFolder || previous.IsCollectionFolder != change.IsCollectionFolder) {
			return events.Envelope{}, events.ErrResyncRequired
		}
		byKey[key], byItem[change.ItemID] = change, change
	}
	if _, err := validateCatalogChangeParents(byKey); err != nil {
		return events.Envelope{}, err
	}
	data := libraryChangedData{FoldersAddedTo: []string{}, FoldersRemovedFrom: []string{}, ItemsAdded: []string{},
		ItemsRemoved: []string{}, ItemsUpdated: []string{}, CollectionFolders: []string{}}
	seenFields := make(map[*[]string]map[string]bool, 6)
	seenScopes := make(map[events.CatalogScope]bool)
	scopes := make([]events.CatalogScope, 0, len(notification.Changes))
	count := 0
	appendID := func(field *[]string, id, libraryID string) {
		if id == "" {
			return
		}
		if seenFields[field] == nil {
			seenFields[field] = make(map[string]bool)
		}
		if !seenFields[field][id] {
			seenFields[field][id] = true
			*field = append(*field, id)
			count++
		}
		scope := events.CatalogScope{ItemID: id, LibraryID: libraryID}
		if !seenScopes[scope] {
			seenScopes[scope] = true
			scopes = append(scopes, scope)
		}
	}
	for _, change := range notification.Changes {
		if change.Kind == library.CatalogRemoved {
			if parent, exists := byKey[catalogChangeKey{change.ParentID, change.LibraryID}]; exists && parent.Kind == library.CatalogRemoved {
				continue
			}
		}
		switch change.Kind {
		case library.CatalogAdded:
			appendID(&data.ItemsAdded, change.ItemID, change.LibraryID)
			appendID(&data.CollectionFolders, change.LibraryID, change.LibraryID)
			if !change.IsCollectionFolder {
				appendID(&data.FoldersAddedTo, change.ParentID, change.LibraryID)
			}
		case library.CatalogUpdated:
			appendID(&data.ItemsUpdated, change.ItemID, change.LibraryID)
			if change.PreviousParentID != "" {
				appendID(&data.FoldersRemovedFrom, change.PreviousParentID, change.LibraryID)
				appendID(&data.FoldersAddedTo, change.ParentID, change.LibraryID)
			}
			if change.ChildrenAdded {
				appendID(&data.FoldersAddedTo, change.ItemID, change.LibraryID)
			}
			if change.ChildrenRemoved {
				appendID(&data.FoldersRemovedFrom, change.ItemID, change.LibraryID)
			}
		case library.CatalogRemoved:
			appendID(&data.ItemsRemoved, change.ItemID, change.LibraryID)
			if !change.IsCollectionFolder {
				appendID(&data.FoldersRemovedFrom, change.ParentID, change.LibraryID)
			}
		}
	}
	if count == 0 || count > maxLibraryChangedIDs || len(scopes) > maxLibraryChangedIDs {
		return events.Envelope{}, events.ErrResyncRequired
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return events.Envelope{}, err
	}
	envelope := events.Envelope{MessageType: "LibraryChanged", Data: raw, CatalogScopes: scopes}
	// Reserve the generated 32-byte MessageId and conservatively charge private
	// scope bookkeeping as well as its strings before handing work to the Hub.
	sizing := envelope
	sizing.MessageID = strings.Repeat("0", 32)
	wire, err := json.Marshal(sizing)
	if err != nil {
		return events.Envelope{}, err
	}
	retained := len(wire)
	for _, scope := range scopes {
		retained += 64 + len(scope.ItemID) + len(scope.LibraryID)
	}
	if retained > events.DefaultMaxMessageBytes {
		return events.Envelope{}, events.ErrResyncRequired
	}
	return envelope, nil
}
