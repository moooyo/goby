package database

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/moooyo/goby/internal/cachebus"
)

const (
	// NotifyChannel is the PostgreSQL LISTEN/NOTIFY channel carrying
	// cross-replica cache invalidation events.
	NotifyChannel = "goby_cache_invalidation"

	// MaxNotifyPayloadBytes strictly bounds JSON NOTIFY payloads below
	// PostgreSQL's 8,000-byte NOTIFY payload limit.
	MaxNotifyPayloadBytes = 7500

	// NotifyProtocolVersion is the wire schema version for InvalidationMessage.
	NotifyProtocolVersion = 1

	defaultNotifyPublishTimeout = 3 * time.Second
	defaultNotifyDialTimeout    = 5 * time.Second
	defaultNotifyCloseTimeout   = 3 * time.Second
	defaultNotifyInitialBackoff = 200 * time.Millisecond
	defaultNotifyMaxBackoff     = 5 * time.Second
)

var (
	ErrNotifyUnavailable     = errors.New("database notify bus unavailable")
	ErrInvalidNotifyChannel  = errors.New("invalid notify channel name")
	ErrInvalidNotifyMessage  = errors.New("invalid cache invalidation message")
	ErrNotifyPayloadTooLarge = errors.New("cache invalidation payload exceeds maximum size")
	ErrNotifyHandlerRequired = errors.New("notify subscriber handler is required")
)

// InvalidationKind classifies a distributed cache invalidation event broadcast
// over PostgreSQL LISTEN/NOTIFY.
type InvalidationKind string

const (
	InvalidationKindCatalogEpoch InvalidationKind = "catalog_epoch"
	InvalidationKindUserData     InvalidationKind = "user_data"
	InvalidationKindSettings     InvalidationKind = "settings"
	InvalidationKindPolicyChange InvalidationKind = "policy_change"
	InvalidationKindItemDeleted  InvalidationKind = "item_deleted"
	InvalidationKindFullResync   InvalidationKind = "full_resync"
)

// Valid reports whether k is a recognized invalidation event kind.
func (k InvalidationKind) Valid() bool {
	switch k {
	case InvalidationKindCatalogEpoch,
		InvalidationKindUserData,
		InvalidationKindSettings,
		InvalidationKindPolicyChange,
		InvalidationKindItemDeleted,
		InvalidationKindFullResync:
		return true
	default:
		return false
	}
}

// InvalidationMessage is the bounded JSON wire payload published on
// NotifyChannel to keep stateless data-plane replicas coherent with the control
// plane.
type InvalidationMessage struct {
	Version       int              `json:"version"`
	Origin        string           `json:"origin,omitempty"`
	Kind          InvalidationKind `json:"kind"`
	Epoch         uint64           `json:"epoch,omitempty"`
	UserID        string           `json:"user_id,omitempty"`
	ItemIDs       []string         `json:"item_ids,omitempty"`
	EmittedUnixMs int64            `json:"emitted_unix_ms,omitempty"`
}

// MarshalBounded validates and marshals m to a compact JSON string strictly
// bounded by MaxNotifyPayloadBytes. If a large ItemIDs slice causes the
// serialized payload to exceed MaxNotifyPayloadBytes, MarshalBounded collapses
// the event into an InvalidationKindFullResync message preserving Origin,
// Epoch, UserID, and EmittedUnixMs so PostgreSQL NOTIFY never fails due to
// batch size.
func (m InvalidationMessage) MarshalBounded() (string, error) {
	msg := m
	if msg.Version == 0 {
		msg.Version = NotifyProtocolVersion
	}
	if err := validateInvalidationMessage(msg); err != nil {
		return "", err
	}
	raw, err := json.Marshal(msg)
	if err != nil {
		return "", fmt.Errorf("marshal invalidation message: %w", err)
	}
	if len(raw) <= MaxNotifyPayloadBytes {
		return string(raw), nil
	}
	if len(msg.ItemIDs) > 0 {
		collapsed := InvalidationMessage{
			Version:       msg.Version,
			Origin:        msg.Origin,
			Kind:          InvalidationKindFullResync,
			Epoch:         msg.Epoch,
			UserID:        msg.UserID,
			EmittedUnixMs: msg.EmittedUnixMs,
		}
		raw, err = json.Marshal(collapsed)
		if err != nil {
			return "", fmt.Errorf("marshal collapsed full_resync message: %w", err)
		}
		if len(raw) <= MaxNotifyPayloadBytes {
			return string(raw), nil
		}
	}
	return "", ErrNotifyPayloadTooLarge
}

// UnmarshalInvalidationMessage parses and validates a JSON NOTIFY payload.
func UnmarshalInvalidationMessage(payload string) (InvalidationMessage, error) {
	if payload == "" {
		return InvalidationMessage{}, ErrInvalidNotifyMessage
	}
	if len(payload) > MaxNotifyPayloadBytes {
		return InvalidationMessage{}, ErrNotifyPayloadTooLarge
	}
	if strings.IndexByte(payload, 0) >= 0 {
		return InvalidationMessage{}, ErrInvalidNotifyMessage
	}
	var msg InvalidationMessage
	dec := json.NewDecoder(strings.NewReader(payload))
	if err := dec.Decode(&msg); err != nil {
		return InvalidationMessage{}, fmt.Errorf("%w: %v", ErrInvalidNotifyMessage, err)
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return InvalidationMessage{}, ErrInvalidNotifyMessage
	}
	if err := validateInvalidationMessage(msg); err != nil {
		return InvalidationMessage{}, err
	}
	return msg, nil
}

func validateInvalidationMessage(msg InvalidationMessage) error {
	if msg.Version != NotifyProtocolVersion {
		return fmt.Errorf("%w: unsupported version %d", ErrInvalidNotifyMessage, msg.Version)
	}
	if !msg.Kind.Valid() {
		return fmt.Errorf("%w: unknown kind %q", ErrInvalidNotifyMessage, msg.Kind)
	}
	if strings.IndexByte(msg.Origin, 0) >= 0 || strings.IndexByte(msg.UserID, 0) >= 0 {
		return fmt.Errorf("%w: NUL byte in field", ErrInvalidNotifyMessage)
	}
	for _, id := range msg.ItemIDs {
		if strings.IndexByte(id, 0) >= 0 {
			return fmt.Errorf("%w: NUL byte in item_ids", ErrInvalidNotifyMessage)
		}
	}
	return nil
}

func isValidNotifyChannel(channel string) bool {
	if len(channel) == 0 || len(channel) > 63 {
		return false
	}
	for i := 0; i < len(channel); i++ {
		c := channel[i]
		isLower := c >= 'a' && c <= 'z'
		isDigit := c >= '0' && c <= '9'
		if i == 0 {
			if !isLower && c != '_' {
				return false
			}
			continue
		}
		if !isLower && !isDigit && c != '_' {
			return false
		}
	}
	return true
}

type notifyExecer interface {
	Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error)
}

// NotifyPublisher emits bounded cache invalidation messages onto PostgreSQL's
// LISTEN/NOTIFY bus via SELECT pg_notify($1, $2).
type NotifyPublisher struct {
	exec    notifyExecer
	channel string
	origin  string
	timeout time.Duration
	now     func() time.Time
}

// NewNotifyPublisher returns a publisher targeting NotifyChannel on pool.
// origin identifies the emitting replica instance so subscribers on the same
// process can ignore their own echoes.
func NewNotifyPublisher(pool *pgxpool.Pool, origin string) *NotifyPublisher {
	var exec notifyExecer
	if pool != nil {
		exec = pool
	}
	return newNotifyPublisherWithExecer(exec, NotifyChannel, origin, defaultNotifyPublishTimeout)
}

func newNotifyPublisherWithExecer(exec notifyExecer, channel, origin string, timeout time.Duration) *NotifyPublisher {
	if channel == "" {
		channel = NotifyChannel
	}
	if timeout <= 0 {
		timeout = defaultNotifyPublishTimeout
	}
	return &NotifyPublisher{
		exec:    exec,
		channel: channel,
		origin:  origin,
		timeout: timeout,
		now:     time.Now,
	}
}

// Publish validates, bounds, and broadcasts msg using pg_notify with a bounded
// execution timeout.
func (p *NotifyPublisher) Publish(ctx context.Context, msg InvalidationMessage) error {
	if p == nil || p.exec == nil {
		return ErrNotifyUnavailable
	}
	if !isValidNotifyChannel(p.channel) {
		return ErrInvalidNotifyChannel
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if msg.Version == 0 {
		msg.Version = NotifyProtocolVersion
	}
	if msg.Origin == "" {
		msg.Origin = p.origin
	}
	if msg.EmittedUnixMs == 0 {
		msg.EmittedUnixMs = p.now().UTC().UnixMilli()
	}
	payload, err := msg.MarshalBounded()
	if err != nil {
		return err
	}
	pubCtx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	_, err = p.exec.Exec(pubCtx, "SELECT pg_notify($1, $2)", p.channel, payload)
	return err
}

type notifyListenConn interface {
	Listen(ctx context.Context, channel string) error
	WaitForNotification(ctx context.Context) (string, error)
	Close(ctx context.Context) error
}

type notifyDialer func(ctx context.Context) (notifyListenConn, error)

type pgxNotifyListenConn struct {
	conn *pgx.Conn
}

func (c *pgxNotifyListenConn) Listen(ctx context.Context, channel string) error {
	if !isValidNotifyChannel(channel) {
		return ErrInvalidNotifyChannel
	}
	_, err := c.conn.Exec(ctx, "LISTEN "+pgx.Identifier{channel}.Sanitize())
	return err
}

func (c *pgxNotifyListenConn) WaitForNotification(ctx context.Context) (string, error) {
	notification, err := c.conn.WaitForNotification(ctx)
	if err != nil {
		return "", err
	}
	if notification == nil {
		return "", nil
	}
	return notification.Payload, nil
}

func (c *pgxNotifyListenConn) Close(ctx context.Context) error {
	if c == nil || c.conn == nil {
		return nil
	}
	return c.conn.Close(ctx)
}

func dialNotifyPoolConn(pool *pgxpool.Pool) notifyDialer {
	return func(ctx context.Context) (notifyListenConn, error) {
		if pool == nil {
			return nil, ErrNotifyUnavailable
		}
		acquired, err := pool.Acquire(ctx)
		if err != nil {
			return nil, err
		}
		// Hijack a dedicated physical session so a LISTEN subscription is never
		// returned to the ordinary query pool.
		return &pgxNotifyListenConn{conn: acquired.Hijack()}, nil
	}
}

// NotifySubscriberOption configures a NotifySubscriber.
type NotifySubscriberOption func(*NotifySubscriber)

// WithNotifyChannel overrides the PostgreSQL LISTEN channel name.
func WithNotifyChannel(channel string) NotifySubscriberOption {
	return func(s *NotifySubscriber) {
		if channel != "" {
			s.channel = channel
		}
	}
}

// WithNotifyBackoff configures the initial and maximum reconnect backoff.
func WithNotifyBackoff(initial, max time.Duration) NotifySubscriberOption {
	return func(s *NotifySubscriber) {
		if initial > 0 {
			s.initialBackoff = initial
		}
		if max > 0 {
			s.maxBackoff = max
		}
	}
}

// WithNotifyDialTimeout bounds each connection acquisition and LISTEN setup.
func WithNotifyDialTimeout(d time.Duration) NotifySubscriberOption {
	return func(s *NotifySubscriber) {
		if d > 0 {
			s.dialTimeout = d
		}
	}
}

// WithNotifyErrorHandler registers an optional callback invoked for dial
// failures, stream disconnects, and malformed notification payloads.
func WithNotifyErrorHandler(fn func(error)) NotifySubscriberOption {
	return func(s *NotifySubscriber) {
		s.onError = fn
	}
}

// NotifySubscriberStats reports cumulative counters for a NotifySubscriber.
type NotifySubscriberStats struct {
	Delivered          uint64
	SuppressedSelfEcho uint64
	MalformedPayloads  uint64
	Reconnects         uint64
	ResyncsTriggered   uint64
	DialErrors         uint64
}

// NotifySubscriber maintains a dedicated PostgreSQL LISTEN connection,
// suppresses self-origin echoes, reconnects with bounded exponential backoff,
// and emits a synthetic InvalidationKindFullResync upon every reconnect so
// stateless replicas invalidate any events missed while disconnected.
type NotifySubscriber struct {
	dial           notifyDialer
	channel        string
	origin         string
	handler        func(InvalidationMessage)
	onError        func(error)
	initialBackoff time.Duration
	maxBackoff     time.Duration
	dialTimeout    time.Duration
	now            func() time.Time

	mu      sync.Mutex
	started bool
	closed  bool
	cancel  context.CancelFunc
	done    chan struct{}

	delivered          atomic.Uint64
	suppressedSelfEcho atomic.Uint64
	malformedPayloads  atomic.Uint64
	reconnects         atomic.Uint64
	resyncsTriggered   atomic.Uint64
	dialErrors         atomic.Uint64
}

// NewNotifySubscriber creates a subscriber bound to a dedicated connection
// acquired from pool. Call Start or Run to begin listening, and Close to stop.
func NewNotifySubscriber(pool *pgxpool.Pool, origin string, handler func(InvalidationMessage), opts ...NotifySubscriberOption) (*NotifySubscriber, error) {
	if pool == nil {
		return nil, ErrNotifyUnavailable
	}
	return newNotifySubscriberWithDialer(dialNotifyPoolConn(pool), origin, handler, opts...)
}

func newNotifySubscriberWithDialer(dial notifyDialer, origin string, handler func(InvalidationMessage), opts ...NotifySubscriberOption) (*NotifySubscriber, error) {
	if dial == nil {
		return nil, ErrNotifyUnavailable
	}
	if handler == nil {
		return nil, ErrNotifyHandlerRequired
	}
	s := &NotifySubscriber{
		dial:           dial,
		channel:        NotifyChannel,
		origin:         origin,
		handler:        handler,
		initialBackoff: defaultNotifyInitialBackoff,
		maxBackoff:     defaultNotifyMaxBackoff,
		dialTimeout:    defaultNotifyDialTimeout,
		now:            time.Now,
		done:           make(chan struct{}),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	if s.maxBackoff < s.initialBackoff {
		s.maxBackoff = s.initialBackoff
	}
	if !isValidNotifyChannel(s.channel) {
		return nil, ErrInvalidNotifyChannel
	}
	return s, nil
}

// Start launches the LISTEN and reconnect loop in a background goroutine.
// Repeated calls or calls after Close are no-ops.
func (s *NotifySubscriber) Start(ctx context.Context) {
	if s == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	if s.started || s.closed {
		s.mu.Unlock()
		return
	}
	loopCtx, cancel := context.WithCancel(ctx)
	s.started = true
	s.cancel = cancel
	s.mu.Unlock()

	go func() {
		defer close(s.done)
		defer cancel()
		_ = s.loop(loopCtx)
	}()
}

// Run executes the LISTEN and reconnect loop synchronously until ctx is
// canceled or Close is called.
func (s *NotifySubscriber) Run(ctx context.Context) error {
	if s == nil {
		return ErrNotifyUnavailable
	}
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	if s.started {
		s.mu.Unlock()
		return ErrNotifyUnavailable
	}
	loopCtx, cancel := context.WithCancel(ctx)
	s.started = true
	s.cancel = cancel
	s.mu.Unlock()

	defer close(s.done)
	defer cancel()
	return s.loop(loopCtx)
}

// Done returns a channel that closes once the subscriber loop has stopped.
func (s *NotifySubscriber) Done() <-chan struct{} {
	if s == nil {
		ch := make(chan struct{})
		close(ch)
		return ch
	}
	return s.done
}

// Close cancels the active listener and blocks until the background loop exits.
// Calling Close multiple times or before Start is safe.
func (s *NotifySubscriber) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	s.closed = true
	if !s.started {
		s.started = true
		close(s.done)
		s.mu.Unlock()
		return nil
	}
	cancel := s.cancel
	s.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	<-s.done
	return nil
}

// Stats returns a point-in-time snapshot of subscriber counters.
func (s *NotifySubscriber) Stats() NotifySubscriberStats {
	if s == nil {
		return NotifySubscriberStats{}
	}
	return NotifySubscriberStats{
		Delivered:          s.delivered.Load(),
		SuppressedSelfEcho: s.suppressedSelfEcho.Load(),
		MalformedPayloads:  s.malformedPayloads.Load(),
		Reconnects:         s.reconnects.Load(),
		ResyncsTriggered:   s.resyncsTriggered.Load(),
		DialErrors:         s.dialErrors.Load(),
	}
}

func (s *NotifySubscriber) reportError(err error) {
	if err != nil && s.onError != nil {
		s.onError(err)
	}
}

func (s *NotifySubscriber) dialAndListen(ctx context.Context) (notifyListenConn, error) {
	dialCtx, cancel := context.WithTimeout(ctx, s.dialTimeout)
	defer cancel()
	conn, err := s.dial(dialCtx)
	if err != nil {
		return nil, err
	}
	if err := conn.Listen(dialCtx, s.channel); err != nil {
		closeCtx, cancelClose := context.WithTimeout(context.Background(), defaultNotifyCloseTimeout)
		_ = conn.Close(closeCtx)
		cancelClose()
		return nil, err
	}
	return conn, nil
}

func (s *NotifySubscriber) loop(ctx context.Context) error {
	backoff := s.initialBackoff
	hasConnected := false
	needsResync := false

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		conn, err := s.dialAndListen(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			s.dialErrors.Add(1)
			s.reportError(err)
			needsResync = true
			if !sleepWithContext(ctx, backoff) {
				return ctx.Err()
			}
			backoff = nextNotifyBackoff(backoff, s.maxBackoff)
			continue
		}

		backoff = s.initialBackoff
		if hasConnected {
			s.reconnects.Add(1)
		}
		hasConnected = true
		if needsResync {
			needsResync = false
			s.resyncsTriggered.Add(1)
			s.handler(InvalidationMessage{
				Version:       NotifyProtocolVersion,
				Kind:          InvalidationKindFullResync,
				EmittedUnixMs: s.now().UTC().UnixMilli(),
			})
		}

		err = s.consumeLoop(ctx, conn)
		closeCtx, cancelClose := context.WithTimeout(context.Background(), defaultNotifyCloseTimeout)
		_ = conn.Close(closeCtx)
		cancelClose()

		if ctx.Err() != nil {
			return ctx.Err()
		}
		s.reportError(err)
		needsResync = true
		if !sleepWithContext(ctx, backoff) {
			return ctx.Err()
		}
		backoff = nextNotifyBackoff(backoff, s.maxBackoff)
	}
}

func (s *NotifySubscriber) consumeLoop(ctx context.Context, conn notifyListenConn) error {
	for {
		payload, err := conn.WaitForNotification(ctx)
		if err != nil {
			return err
		}
		msg, err := UnmarshalInvalidationMessage(payload)
		if err != nil {
			s.malformedPayloads.Add(1)
			s.reportError(err)
			continue
		}
		if s.origin != "" && msg.Origin == s.origin {
			s.suppressedSelfEcho.Add(1)
			continue
		}
		s.delivered.Add(1)
		s.handler(msg)
	}
}

func nextNotifyBackoff(current, max time.Duration) time.Duration {
	if current <= 0 {
		return max
	}
	next := current * 2
	if next <= 0 || next > max {
		return max
	}
	return next
}

func sleepWithContext(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// DispatchToVersionBus applies a remote InvalidationMessage onto a local
// cachebus.VersionBus while preserving any concurrent in-flight write fences.
func DispatchToVersionBus(msg InvalidationMessage, bus *cachebus.VersionBus) {
	if bus == nil {
		return
	}
	switch msg.Kind {
	case InvalidationKindCatalogEpoch:
		bus.BeginGlobalCatalogWrite()
		bus.CommitGlobalCatalogWrite()
	case InvalidationKindItemDeleted:
		applied := false
		for _, id := range msg.ItemIDs {
			if id == "" {
				continue
			}
			bus.BeginItemWrite(id)
			bus.CommitItemWrite(id)
			applied = true
		}
		if !applied {
			bus.BeginGlobalCatalogWrite()
			bus.CommitGlobalCatalogWrite()
		}
	case InvalidationKindUserData:
		if msg.UserID != "" {
			bus.BeginUserWrite(msg.UserID)
			bus.CommitUserWrite(msg.UserID)
		} else {
			bus.BeginGlobalAuthWrite()
			bus.CommitGlobalAuthWrite()
		}
	case InvalidationKindPolicyChange:
		if msg.UserID != "" {
			bus.BeginUserWrite(msg.UserID)
			bus.CommitUserWrite(msg.UserID)
		}
		bus.BeginGlobalAuthWrite()
		bus.CommitGlobalAuthWrite()
	case InvalidationKindSettings:
		bus.BeginGlobalCatalogWrite()
		bus.CommitGlobalCatalogWrite()
		bus.BeginGlobalAuthWrite()
		bus.CommitGlobalAuthWrite()
	case InvalidationKindFullResync:
		bus.ResetAll()
	default:
		bus.ResetAll()
	}
}
