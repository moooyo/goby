package bus

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

const (
	natsStatePrefix           = "goby.state."
	natsStateWildcard         = "goby.state.>"
	natsSignalPrefix          = "goby.signal."
	natsSignalWildcard        = "goby.signal.>"
	defaultNATSConnectTimeout = 5 * time.Second
	defaultNATSRequestTimeout = 5 * time.Second
	defaultNATSPingInterval   = 20 * time.Second
	defaultNATSReconnectWait  = 100 * time.Millisecond
	defaultNATSStreamMaxAge   = time.Hour
	natsDispatchQueueSize     = 4096
)

// NATSConfig configures a NATS 2.x Core + JetStream StateStream backed by the
// official github.com/nats-io/nats.go client.
type NATSConfig struct {
	NodeID         string
	URL            string // single or comma-separated nats:// or tls:// URLs
	Token          string
	User           string
	Password       string
	CredsFile      string
	Stream         string
	Replicas       int // JetStream stream replica count (0 defaults to 1)
	TLSConfig      *tls.Config
	ConnectTimeout time.Duration
	RequestTimeout time.Duration
	PingInterval   time.Duration
	ReconnectWait  time.Duration
}

// NATSBus implements StateStream over NATS 2.x using the official nats.go and
// jetstream SDKs:
//   - Durable state topics (TopicRevocation, TopicPlaystate, TopicKeyRotation)
//     publish with JetStream publish-acks to goby.state.<topic> on the configured
//     stream (default GOBY_STATE) and consume via a JetStream OrderedConsumer
//     supporting CurrentWatermark + StartFrom(W0) and gap/reset TopicEpochReset.
//   - Ephemeral signaling topics (TopicCatalogWakeup, TopicJobsWakeup,
//     TopicLiveSession, TopicWorkerState, TopicSeekPreempt) use pure NATS Core
//     goby.signal.<topic> with zero JetStream persistence overhead.
type NATSBus struct {
	cfg     NATSConfig
	nc      *nats.Conn
	js      jetstream.JetStream
	stream  jetstream.Stream
	coreSub *nats.Subscription

	local *MemoryBus

	jsMu          sync.Mutex
	consumingJS   bool
	lastStreamSeq uint64
	consumeCtx    jetstream.ConsumeContext

	recoverCh  chan struct{}
	dispatchCh chan Event
	nowFn      func() time.Time

	overflowMu      sync.Mutex
	overflowPending bool
	overflowFromSeq int64
	overflowToSeq   int64

	// Optional unit-test hooks for offline routing & contract parity tests.
	publishDurableFn func(ctx context.Context, subject string, payload []byte) (uint64, error)
	publishCoreFn    func(subject string, payload []byte) error

	closed atomic.Bool
	cancel context.CancelFunc
	wg     sync.WaitGroup
	once   sync.Once
}

// NewNATSBusDeferred connects to NATS, ensures the JetStream stream exists,
// subscribes to NATS Core ephemeral signals, and returns a StateStream ready
// for CurrentWatermark -> snapshot warmup -> StartFrom(ctx, W0).
func NewNATSBusDeferred(ctx context.Context, cfg NATSConfig) (*NATSBus, error) {
	normCfg, err := validateNATSConfig(cfg)
	if err != nil {
		return nil, err
	}

	runCtx, cancel := context.WithCancel(context.Background())
	b := &NATSBus{
		cfg:        normCfg,
		local:      NewMemoryBus(normCfg.NodeID),
		recoverCh:  make(chan struct{}, 1),
		dispatchCh: make(chan Event, natsDispatchQueueSize),
		cancel:     cancel,
	}

	opts := b.buildConnectOptions()
	nc, err := nats.Connect(normCfg.URL, opts...)
	if err != nil {
		cancel()
		_ = b.local.Close()
		return nil, fmt.Errorf("bus/nats: connect: %w", err)
	}
	b.nc = nc

	js, err := jetstream.New(nc)
	if err != nil {
		nc.Close()
		cancel()
		_ = b.local.Close()
		return nil, fmt.Errorf("bus/nats: init jetstream: %w", err)
	}
	b.js = js

	if err := b.ensureStream(ctx); err != nil {
		nc.Close()
		cancel()
		_ = b.local.Close()
		return nil, err
	}

	coreSub, err := nc.Subscribe(natsSignalWildcard, b.handleCoreSignal)
	if err != nil {
		nc.Close()
		cancel()
		_ = b.local.Close()
		return nil, fmt.Errorf("bus/nats: subscribe signals: %w", err)
	}
	b.coreSub = coreSub

	b.wg.Add(2)
	go b.dispatchLoop(runCtx)
	go b.jsRecoverLoop(runCtx)

	return b, nil
}

// NewNATSBus connects, provisions the JetStream stream, captures W0, and starts consuming.
func NewNATSBus(ctx context.Context, cfg NATSConfig) (*NATSBus, error) {
	b, err := NewNATSBusDeferred(ctx, cfg)
	if err != nil {
		return nil, err
	}
	w0, err := b.CurrentWatermark(ctx)
	if err != nil {
		_ = b.Close()
		return nil, err
	}
	if err := b.StartFrom(ctx, w0); err != nil {
		_ = b.Close()
		return nil, err
	}
	return b, nil
}

func (b *NATSBus) buildConnectOptions() []nats.Option {
	opts := []nats.Option{
		nats.Name("goby-" + b.cfg.NodeID),
		nats.Timeout(b.cfg.ConnectTimeout),
		nats.PingInterval(b.cfg.PingInterval),
		nats.ReconnectWait(b.cfg.ReconnectWait),
		nats.MaxReconnects(-1),
		nats.ReconnectHandler(func(_ *nats.Conn) {
			b.triggerReconnectRecovery()
		}),
	}
	if b.cfg.Token != "" {
		opts = append(opts, nats.Token(b.cfg.Token))
	}
	if b.cfg.User != "" {
		opts = append(opts, nats.UserInfo(b.cfg.User, b.cfg.Password))
	}
	if b.cfg.CredsFile != "" {
		opts = append(opts, nats.UserCredentials(b.cfg.CredsFile))
	}
	if b.cfg.TLSConfig != nil {
		opts = append(opts, nats.Secure(b.cfg.TLSConfig.Clone()))
	}
	return opts
}

func (b *NATSBus) nowTime() time.Time {
	if b.nowFn != nil {
		return b.nowFn().UTC()
	}
	return time.Now().UTC()
}

func (b *NATSBus) withRequestTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, hasDeadline := ctx.Deadline(); hasDeadline {
		return ctx, func() {}
	}
	timeout := b.cfg.RequestTimeout
	if timeout <= 0 {
		timeout = defaultNATSRequestTimeout
	}
	return context.WithTimeout(ctx, timeout)
}

func (b *NATSBus) ensureStream(ctx context.Context) error {
	reqCtx, cancel := b.withRequestTimeout(ctx)
	defer cancel()

	stream, err := b.js.Stream(reqCtx, b.cfg.Stream)
	if err == nil {
		b.stream = stream
		return nil
	}
	if !errors.Is(err, jetstream.ErrStreamNotFound) {
		return fmt.Errorf("bus/nats: lookup stream %s: %w", b.cfg.Stream, err)
	}

	replicas := b.cfg.Replicas
	if replicas < 1 {
		replicas = 1
	}
	stream, err = b.js.CreateOrUpdateStream(reqCtx, jetstream.StreamConfig{
		Name:      b.cfg.Stream,
		Subjects:  []string{natsStateWildcard},
		Retention: jetstream.LimitsPolicy,
		Storage:   jetstream.FileStorage,
		Replicas:  replicas,
		MaxAge:    defaultNATSStreamMaxAge,
		Discard:   jetstream.DiscardOld,
	})
	if err != nil {
		// Handle concurrent creation race by another homogeneous replica.
		if existing, lookupErr := b.js.Stream(reqCtx, b.cfg.Stream); lookupErr == nil {
			b.stream = existing
			return nil
		}
		return fmt.Errorf("bus/nats: create stream %s: %w", b.cfg.Stream, err)
	}
	b.stream = stream
	return nil
}

// CurrentWatermark queries JetStream stream metadata and returns the current
// highest stream sequence number (zero Watermark if the stream is empty).
func (b *NATSBus) CurrentWatermark(ctx context.Context) (Watermark, error) {
	if b.closed.Load() {
		return Watermark{}, ErrClosed
	}
	if b.stream == nil {
		return Watermark{}, errors.New("bus/nats: stream not initialized")
	}
	reqCtx, cancel := b.withRequestTimeout(ctx)
	defer cancel()

	info, err := b.stream.Info(reqCtx)
	if err != nil {
		return Watermark{}, fmt.Errorf("bus/nats: stream info %s: %w", b.cfg.Stream, err)
	}
	return Watermark{Seq: int64(info.State.LastSeq)}, nil
}

// StartFrom locks the initial JetStream consumption sequence strictly after
// watermark.Seq (starting at OptStartSeq = watermark.Seq + 1) and starts an
// ordered JetStream consumer.
func (b *NATSBus) StartFrom(ctx context.Context, watermark Watermark) error {
	if b.closed.Load() {
		return ErrClosed
	}
	b.jsMu.Lock()
	if b.consumingJS {
		b.jsMu.Unlock()
		return nil
	}
	if watermark.Seq > 0 {
		b.lastStreamSeq = uint64(watermark.Seq)
	}
	b.consumingJS = true
	b.jsMu.Unlock()

	return b.setupJSConsumer(ctx)
}

// Publish publishes durable state topics to JetStream (goby.state.<topic>) with
// synchronous JetStream publish-ack, and publishes ephemeral signaling topics
// directly over NATS Core (goby.signal.<topic>) with zero JetStream persistence.
func (b *NATSBus) Publish(ctx context.Context, topic Topic, payload any) error {
	if b.closed.Load() {
		return ErrClosed
	}
	encoded, err := encodeNATSEvent(b.cfg.NodeID, b.nowTime(), topic, payload)
	if err != nil {
		return err
	}
	subject := natsSubjectForTopic(topic)

	if !IsDurableTopic(topic) {
		if b.publishCoreFn != nil {
			return b.publishCoreFn(subject, encoded)
		}
		if b.nc == nil {
			return errors.New("bus/nats: connection not initialized")
		}
		if err := b.nc.Publish(subject, encoded); err != nil {
			return fmt.Errorf("bus/nats: core publish %s: %w", topic, err)
		}
		return nil
	}

	if b.publishDurableFn != nil {
		seq, err := b.publishDurableFn(ctx, subject, encoded)
		if err != nil {
			return err
		}
		if seq == 0 {
			return errors.New("bus/nats: jetstream puback returned seq 0")
		}
		return nil
	}
	if b.js == nil {
		return errors.New("bus/nats: jetstream not initialized")
	}

	pubCtx, cancel := b.withRequestTimeout(ctx)
	defer cancel()

	ack, err := b.js.Publish(pubCtx, subject, encoded)
	if err != nil {
		return fmt.Errorf("bus/nats: jetstream publish %s: %w", topic, err)
	}
	if ack == nil || ack.Sequence == 0 {
		return errors.New("bus/nats: jetstream puback returned seq 0")
	}
	return nil
}

// Subscribe registers a local handler for topic.
func (b *NATSBus) Subscribe(topic Topic, handler Handler) func() {
	return b.local.Subscribe(topic, handler)
}

// Close gracefully terminates JetStream consumption, unsubscribes NATS Core
// signals, closes the NATS connection, and stops background loops.
func (b *NATSBus) Close() error {
	b.once.Do(func() {
		b.closed.Store(true)
		if b.cancel != nil {
			b.cancel()
		}

		b.jsMu.Lock()
		cc := b.consumeCtx
		b.consumeCtx = nil
		b.jsMu.Unlock()
		if cc != nil {
			cc.Stop()
		}

		if b.coreSub != nil {
			_ = b.coreSub.Unsubscribe()
		}
		if b.nc != nil {
			b.nc.Close()
		}

		b.wg.Wait()
		if b.local != nil {
			_ = b.local.Close()
		}
	})
	return nil
}

func (b *NATSBus) setupJSConsumer(ctx context.Context) error {
	if b.stream == nil {
		return errors.New("bus/nats: stream not initialized")
	}
	reqCtx, cancel := b.withRequestTimeout(ctx)
	defer cancel()

	info, err := b.stream.Info(reqCtx)
	if err != nil {
		return fmt.Errorf("bus/nats: stream info for consumer: %w", err)
	}

	b.jsMu.Lock()
	prevSeq := b.lastStreamSeq
	startSeq, resetReason, resetFrom, resetTo := computeJSStartSeq(prevSeq, info.State.FirstSeq, info.State.LastSeq)
	if resetReason != "" {
		b.lastStreamSeq = startSeq - 1
	}
	oldConsume := b.consumeCtx
	b.consumeCtx = nil
	b.jsMu.Unlock()

	if oldConsume != nil {
		oldConsume.Stop()
	}
	if resetReason != "" {
		b.enqueueEpochReset(resetReason, resetFrom, resetTo)
	}

	cons, err := b.stream.OrderedConsumer(reqCtx, jetstream.OrderedConsumerConfig{
		FilterSubjects:    []string{natsStateWildcard},
		DeliverPolicy:     jetstream.DeliverByStartSequencePolicy,
		OptStartSeq:       startSeq,
		InactiveThreshold: time.Minute,
	})
	if err != nil {
		return fmt.Errorf("bus/nats: create ordered consumer on %s: %w", b.cfg.Stream, err)
	}

	cc, err := cons.Consume(
		b.handleJSMsg,
		jetstream.ConsumeErrHandler(func(_ jetstream.ConsumeContext, err error) {
			if err != nil && !b.closed.Load() {
				b.triggerReconnectRecovery()
			}
		}),
	)
	if err != nil {
		return fmt.Errorf("bus/nats: start ordered consumer on %s: %w", b.cfg.Stream, err)
	}

	b.jsMu.Lock()
	if b.closed.Load() {
		b.jsMu.Unlock()
		cc.Stop()
		return ErrClosed
	}
	b.consumeCtx = cc
	b.jsMu.Unlock()
	return nil
}

func (b *NATSBus) handleCoreSignal(msg *nats.Msg) {
	if msg == nil {
		return
	}
	b.deliverCorePayload(msg.Subject, msg.Data)
}

func (b *NATSBus) deliverCorePayload(subject string, data []byte) {
	ev, err := decodeNATSEvent(subject, data, 0)
	if err != nil {
		return
	}
	b.enqueueEvent(ev)
}

func (b *NATSBus) handleJSMsg(msg jetstream.Msg) {
	if msg == nil {
		return
	}
	var streamSeq uint64
	if meta, err := msg.Metadata(); err == nil && meta != nil {
		streamSeq = meta.Sequence.Stream
	}
	b.deliverDurablePayload(msg.Subject(), msg.Data(), streamSeq)
}

func (b *NATSBus) deliverDurablePayload(subject string, data []byte, streamSeq uint64) {
	var (
		emitReset bool
		resetFrom int64
		resetTo   int64
	)

	if streamSeq > 0 {
		b.jsMu.Lock()
		if b.lastStreamSeq > 0 && streamSeq <= b.lastStreamSeq {
			b.jsMu.Unlock()
			return
		}
		if b.lastStreamSeq > 0 && streamSeq > b.lastStreamSeq+1 {
			emitReset = true
			resetFrom = int64(b.lastStreamSeq)
			resetTo = int64(streamSeq)
		}
		b.lastStreamSeq = streamSeq
		b.jsMu.Unlock()
	}

	if emitReset {
		b.enqueueEpochReset("jetstream_sequence_gap", resetFrom, resetTo)
	}

	ev, err := decodeNATSEvent(subject, data, int64(streamSeq))
	if err != nil {
		return
	}
	b.enqueueDurableEvent(ev)
}

func (b *NATSBus) triggerReconnectRecovery() {
	if b.closed.Load() {
		return
	}
	select {
	case b.recoverCh <- struct{}{}:
	default:
	}
}

func (b *NATSBus) jsRecoverLoop(ctx context.Context) {
	defer b.wg.Done()
	const (
		minBackoff = 250 * time.Millisecond
		maxBackoff = 10 * time.Second
	)
	for {
		select {
		case <-ctx.Done():
			return
		case <-b.recoverCh:
		}
		backoff := minBackoff
		for {
			if b.closed.Load() || ctx.Err() != nil {
				return
			}
			if b.tryRecoverJS(ctx) {
				break
			}
			timer := time.NewTimer(backoff)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			backoff *= 2
			if backoff > maxBackoff {
				backoff = maxBackoff
			}
		}
	}
}

func (b *NATSBus) tryRecoverJS(ctx context.Context) bool {
	if err := b.ensureStream(ctx); err != nil {
		return false
	}
	b.jsMu.Lock()
	active := b.consumingJS
	prevSeq := b.lastStreamSeq
	b.jsMu.Unlock()
	if !active {
		return true
	}
	reqCtx, cancel := b.withRequestTimeout(ctx)
	info, err := b.stream.Info(reqCtx)
	cancel()
	if err != nil {
		return false
	}
	// Only reset the ordered consumer if retention purge or stream reset
	// created an unrecoverable gap; otherwise nats.go's OrderedConsumer
	// resumes automatically across reconnects.
	_, resetReason, _, _ := computeJSStartSeq(prevSeq, info.State.FirstSeq, info.State.LastSeq)
	if resetReason != "" {
		if err := b.setupJSConsumer(ctx); err != nil {
			return false
		}
	}
	return true
}

func (b *NATSBus) enqueueDurableEvent(ev Event) {
	if b.closed.Load() {
		return
	}
	if b.dispatchCh == nil {
		if b.local != nil {
			_ = b.local.Dispatch(context.Background(), ev)
		}
		return
	}
	select {
	case b.dispatchCh <- ev:
	default:
		// Never silently lose durable state (e.g. TopicRevocation / TopicPlaystate):
		// latch an overflow watermark so dispatchLoop emits TopicEpochReset as soon
		// as queue headroom returns and subscribers reconcile from PostgreSQL.
		b.recordDispatchOverflow(ev.Seq)
	}
}

func (b *NATSBus) recordDispatchOverflow(seq int64) {
	b.overflowMu.Lock()
	if !b.overflowPending {
		b.overflowPending = true
		b.overflowFromSeq = seq
		b.overflowToSeq = seq
	} else {
		if seq > 0 && (b.overflowFromSeq == 0 || seq < b.overflowFromSeq) {
			b.overflowFromSeq = seq
		}
		if seq > b.overflowToSeq {
			b.overflowToSeq = seq
		}
	}
	b.overflowMu.Unlock()
}

func (b *NATSBus) takeDispatchOverflow() (fromSeq, toSeq int64, ok bool) {
	b.overflowMu.Lock()
	defer b.overflowMu.Unlock()
	if !b.overflowPending {
		return 0, 0, false
	}
	fromSeq, toSeq = b.overflowFromSeq, b.overflowToSeq
	b.overflowPending = false
	b.overflowFromSeq = 0
	b.overflowToSeq = 0
	return fromSeq, toSeq, true
}

func (b *NATSBus) enqueueEvent(ev Event) {
	if b.closed.Load() {
		return
	}
	if b.dispatchCh == nil {
		if b.local != nil {
			_ = b.local.Dispatch(context.Background(), ev)
		}
		return
	}
	select {
	case b.dispatchCh <- ev:
	default:
		// Ephemeral signaling topic dropped under extreme backpressure.
	}
}

func (b *NATSBus) enqueueEpochReset(reason string, fromSeq, toSeq int64) {
	raw, err := json.Marshal(EpochResetPayload{
		Reason:  reason,
		FromSeq: fromSeq,
		ToSeq:   toSeq,
	})
	if err != nil {
		return
	}
	b.enqueueDurableEvent(Event{
		Topic:     TopicEpochReset,
		NodeID:    b.cfg.NodeID,
		Timestamp: b.nowTime(),
		Payload:   raw,
	})
}

func (b *NATSBus) dispatchLoop(ctx context.Context) {
	defer b.wg.Done()
	for {
		if fromSeq, toSeq, ok := b.takeDispatchOverflow(); ok {
			if raw, err := json.Marshal(EpochResetPayload{
				Reason:  "nats_dispatch_overflow",
				FromSeq: fromSeq,
				ToSeq:   toSeq,
			}); err == nil {
				_ = b.local.Dispatch(ctx, Event{
					Topic:     TopicEpochReset,
					NodeID:    b.cfg.NodeID,
					Timestamp: b.nowTime(),
					Payload:   raw,
				})
			}
		}
		select {
		case <-ctx.Done():
			return
		case ev := <-b.dispatchCh:
			_ = b.local.Dispatch(ctx, ev)
		}
	}
}

func validateNATSConfig(cfg NATSConfig) (NATSConfig, error) {
	cfg.NodeID = strings.TrimSpace(cfg.NodeID)
	if cfg.NodeID == "" {
		return NATSConfig{}, errors.New("bus/nats: empty NodeID")
	}
	normalizedURL, err := normalizeNATSURLs(cfg.URL)
	if err != nil {
		return NATSConfig{}, err
	}
	cfg.URL = normalizedURL

	cfg.Stream = strings.TrimSpace(cfg.Stream)
	if cfg.Stream == "" {
		cfg.Stream = DefaultNATSStream
	}
	if !isSafeNATSStreamName(cfg.Stream) {
		return NATSConfig{}, fmt.Errorf("bus/nats: invalid JetStream stream name %q", cfg.Stream)
	}
	if cfg.ConnectTimeout <= 0 {
		cfg.ConnectTimeout = defaultNATSConnectTimeout
	}
	if cfg.RequestTimeout <= 0 {
		cfg.RequestTimeout = defaultNATSRequestTimeout
	}
	if cfg.PingInterval <= 0 {
		cfg.PingInterval = defaultNATSPingInterval
	}
	if cfg.ReconnectWait <= 0 {
		cfg.ReconnectWait = defaultNATSReconnectWait
	}
	return cfg, nil
}

func normalizeNATSURLs(rawURL string) (string, error) {
	if strings.TrimSpace(rawURL) == "" {
		return "", errors.New("bus/nats: empty URL")
	}
	var out []string
	for part := range strings.SplitSeq(rawURL, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if !strings.Contains(part, "://") {
			part = "nats://" + part
		}
		u, err := url.Parse(part)
		if err != nil {
			return "", fmt.Errorf("bus/nats: invalid URL %q: %w", part, err)
		}
		switch strings.ToLower(u.Scheme) {
		case "nats", "tls":
		default:
			return "", fmt.Errorf("bus/nats: unsupported URL scheme %q (use nats:// or tls://)", u.Scheme)
		}
		if u.Hostname() == "" {
			return "", fmt.Errorf("bus/nats: missing host in URL %q", part)
		}
		out = append(out, part)
	}
	if len(out) == 0 {
		return "", errors.New("bus/nats: no valid server URLs")
	}
	return strings.Join(out, ","), nil
}

func natsSubjectForTopic(topic Topic) string {
	if IsDurableTopic(topic) {
		return natsStatePrefix + string(topic)
	}
	return natsSignalPrefix + string(topic)
}

func natsTopicFromSubject(subject string) (Topic, bool) {
	if strings.HasPrefix(subject, natsStatePrefix) {
		t := strings.TrimPrefix(subject, natsStatePrefix)
		return Topic(t), t != ""
	}
	if strings.HasPrefix(subject, natsSignalPrefix) {
		t := strings.TrimPrefix(subject, natsSignalPrefix)
		return Topic(t), t != ""
	}
	return "", false
}

func encodeNATSEvent(nodeID string, now time.Time, topic Topic, payload any) ([]byte, error) {
	raw, err := marshalPayload(payload)
	if err != nil {
		return nil, err
	}
	return json.Marshal(Event{
		Topic:     topic,
		NodeID:    nodeID,
		Timestamp: now.UTC(),
		Payload:   raw,
	})
}

func decodeNATSEvent(subject string, data []byte, seq int64) (Event, error) {
	var ev Event
	if err := json.Unmarshal(data, &ev); err != nil {
		return Event{}, err
	}
	if ev.Topic == "" {
		if t, ok := natsTopicFromSubject(subject); ok {
			ev.Topic = t
		}
	}
	ev.Seq = seq
	return ev, nil
}

func computeJSStartSeq(prevSeq, firstSeq, lastSeq uint64) (startSeq uint64, resetReason string, resetFrom, resetTo int64) {
	switch {
	case prevSeq > 0 && lastSeq < prevSeq:
		startSeq = firstSeq
		if startSeq == 0 {
			startSeq = 1
		}
		return startSeq, "jetstream_stream_reset", int64(prevSeq), int64(lastSeq)
	case prevSeq > 0 && firstSeq > prevSeq+1:
		return firstSeq, "jetstream_purged", int64(prevSeq), int64(firstSeq)
	default:
		startSeq = prevSeq + 1
		if startSeq < firstSeq {
			startSeq = firstSeq
		}
		if startSeq == 0 {
			startSeq = 1
		}
		return startSeq, "", 0, 0
	}
}

func isSafeNATSStreamName(s string) bool {
	if s == "" || len(s) > 128 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c <= ' ' || c == '.' || c == '*' || c == '>' || c == '/' || c == '\\' {
			return false
		}
	}
	return true
}
