package bus

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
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
	maxNATSReconnectWait      = 3 * time.Second
	defaultNATSStreamMaxAge   = time.Hour
	natsDispatchQueueSize     = 4096
)

var (
	errNATSDisconnected = errors.New("bus/nats: disconnected")
	errNATSNoResponders = errors.New("bus/nats: no responders")
)

// NATSConfig configures a stdlib-only NATS 2.x Core + JetStream StateStream.
type NATSConfig struct {
	NodeID         string
	URL            string // single or comma-separated nats:// or tls:// URLs
	Token          string
	Stream         string
	TLSConfig      *tls.Config
	ConnectTimeout time.Duration
	RequestTimeout time.Duration
	PingInterval   time.Duration
	ReconnectWait  time.Duration
}

type natsServerEndpoint struct {
	addr   string
	host   string
	useTLS bool
	token  string
	user   string
	pass   string
}

type natsServerInfo struct {
	ServerID    string   `json:"server_id"`
	Version     string   `json:"version"`
	MaxPayload  int64    `json:"max_payload"`
	Headers     bool     `json:"headers"`
	TLSRequired bool     `json:"tls_required"`
	ConnectURLs []string `json:"connect_urls,omitempty"`
}

type natsConnectPayload struct {
	Verbose      bool   `json:"verbose"`
	Pedantic     bool   `json:"pedantic"`
	TLSRequired  bool   `json:"tls_required"`
	AuthToken    string `json:"auth_token,omitempty"`
	User         string `json:"user,omitempty"`
	Pass         string `json:"pass,omitempty"`
	Name         string `json:"name,omitempty"`
	Lang         string `json:"lang"`
	Version      string `json:"version"`
	Protocol     int    `json:"protocol"`
	Headers      bool   `json:"headers"`
	NoResponders bool   `json:"no_responders"`
}

type natsMsg struct {
	Subject string
	SID     string
	Reply   string
	Status  int
	Headers map[string]string
	Payload []byte
}

type jsAPIError struct {
	Code        int    `json:"code"`
	ErrCode     int    `json:"err_code"`
	Description string `json:"description"`
}

func (e *jsAPIError) Error() string {
	return fmt.Sprintf("jetstream error %d (err_code=%d): %s", e.Code, e.ErrCode, e.Description)
}

type jsStreamState struct {
	Messages uint64 `json:"messages"`
	Bytes    uint64 `json:"bytes"`
	FirstSeq uint64 `json:"first_seq"`
	LastSeq  uint64 `json:"last_seq"`
}

type jsStreamInfoResponse struct {
	Error *jsAPIError   `json:"error,omitempty"`
	State jsStreamState `json:"state"`
}

type jsStreamConfig struct {
	Name      string   `json:"name"`
	Subjects  []string `json:"subjects"`
	Retention string   `json:"retention,omitempty"`
	Storage   string   `json:"storage,omitempty"`
	MaxAge    int64    `json:"max_age,omitempty"`
	Discard   string   `json:"discard,omitempty"`
}

type jsPubAck struct {
	Stream    string      `json:"stream"`
	Seq       uint64      `json:"seq"`
	Duplicate bool        `json:"duplicate,omitempty"`
	Error     *jsAPIError `json:"error,omitempty"`
}

type jsConsumerCreateRequest struct {
	StreamName string           `json:"stream_name"`
	Config     jsConsumerConfig `json:"config"`
}

type jsConsumerConfig struct {
	DeliverSubject    string `json:"deliver_subject"`
	AckPolicy         string `json:"ack_policy"`
	DeliverPolicy     string `json:"deliver_policy"`
	OptStartSeq       uint64 `json:"opt_start_seq,omitempty"`
	FilterSubject     string `json:"filter_subject,omitempty"`
	InactiveThreshold int64  `json:"inactive_threshold,omitempty"`
	MemStorage        bool   `json:"mem_storage,omitempty"`
	NumReplicas       int    `json:"num_replicas,omitempty"`
}

type jsConsumerCreateResponse struct {
	StreamName string      `json:"stream_name"`
	Name       string      `json:"name"`
	Error      *jsAPIError `json:"error,omitempty"`
}

// natsConn wraps one live NATS 2.x TCP/TLS wire connection.
type natsConn struct {
	raw     net.Conn
	br      *bufio.Reader
	bw      *bufio.Writer
	info    natsServerInfo
	writeMu sync.Mutex
	closed  atomic.Bool
}

func (c *natsConn) close() {
	if c == nil {
		return
	}
	if c.closed.CompareAndSwap(false, true) {
		_ = c.raw.Close()
	}
}

func (c *natsConn) writeRaw(fn func(w *bufio.Writer) error) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.closed.Load() {
		return errNATSDisconnected
	}
	if err := fn(c.bw); err != nil {
		return err
	}
	return c.bw.Flush()
}

func (c *natsConn) sendPUB(subject, reply string, payload []byte) error {
	return c.writeRaw(func(w *bufio.Writer) error {
		if reply != "" {
			if _, err := fmt.Fprintf(w, "PUB %s %s %d\r\n", subject, reply, len(payload)); err != nil {
				return err
			}
		} else {
			if _, err := fmt.Fprintf(w, "PUB %s %d\r\n", subject, len(payload)); err != nil {
				return err
			}
		}
		if len(payload) > 0 {
			if _, err := w.Write(payload); err != nil {
				return err
			}
		}
		_, err := w.WriteString("\r\n")
		return err
	})
}

func (c *natsConn) sendHPUB(subject, reply string, headers map[string]string, payload []byte) error {
	var hdr strings.Builder
	hdr.WriteString("NATS/1.0\r\n")
	for k, v := range headers {
		hdr.WriteString(k)
		hdr.WriteString(": ")
		hdr.WriteString(v)
		hdr.WriteString("\r\n")
	}
	hdr.WriteString("\r\n")
	hdrBytes := []byte(hdr.String())
	totalLen := len(hdrBytes) + len(payload)

	return c.writeRaw(func(w *bufio.Writer) error {
		if reply != "" {
			if _, err := fmt.Fprintf(w, "HPUB %s %s %d %d\r\n", subject, reply, len(hdrBytes), totalLen); err != nil {
				return err
			}
		} else {
			if _, err := fmt.Fprintf(w, "HPUB %s %d %d\r\n", subject, len(hdrBytes), totalLen); err != nil {
				return err
			}
		}
		if _, err := w.Write(hdrBytes); err != nil {
			return err
		}
		if len(payload) > 0 {
			if _, err := w.Write(payload); err != nil {
				return err
			}
		}
		_, err := w.WriteString("\r\n")
		return err
	})
}

func (c *natsConn) sendSUB(subject, queue, sid string) error {
	return c.writeRaw(func(w *bufio.Writer) error {
		if queue != "" {
			_, err := fmt.Fprintf(w, "SUB %s %s %s\r\n", subject, queue, sid)
			return err
		}
		_, err := fmt.Fprintf(w, "SUB %s %s\r\n", subject, sid)
		return err
	})
}

func (c *natsConn) sendUNSUB(sid string, maxMsgs int) error {
	return c.writeRaw(func(w *bufio.Writer) error {
		if maxMsgs > 0 {
			_, err := fmt.Fprintf(w, "UNSUB %s %d\r\n", sid, maxMsgs)
			return err
		}
		_, err := fmt.Fprintf(w, "UNSUB %s\r\n", sid)
		return err
	})
}

func (c *natsConn) sendPING() error {
	return c.writeRaw(func(w *bufio.Writer) error {
		_, err := w.WriteString("PING\r\n")
		return err
	})
}

func (c *natsConn) sendPONG() error {
	return c.writeRaw(func(w *bufio.Writer) error {
		_, err := w.WriteString("PONG\r\n")
		return err
	})
}

// NATSBus implements StateStream over NATS 2.x using zero third-party packages:
//   - Durable state topics (TopicRevocation, TopicCatalogDelta, TopicPlaystate)
//     publish with JetStream publish-acks to goby.state.<topic> on the configured
//     stream (default GOBY_STATE) and consume via an ordered ephemeral consumer
//     supporting CurrentWatermark + StartFrom(W0) and gap/reset TopicEpochReset.
//   - Ephemeral signaling topics (TopicJobsWakeup, TopicLiveSession,
//     TopicWorkerState, TopicSeekPreempt) use pure NATS Core goby.signal.<topic>
//     with zero JetStream persistence overhead.
type NATSBus struct {
	cfg       NATSConfig
	endpoints []natsServerEndpoint
	stream    string

	inboxPrefix string
	reqPrefix   string
	reqCounter  atomic.Uint64

	local *MemoryBus

	connMu sync.RWMutex
	conn   *natsConn

	pendingMu sync.Mutex
	pending   map[string]chan natsMsg

	jsMu                sync.Mutex
	consumingJS         bool
	deliverSubj         string
	consumerGen         uint64
	lastStreamSeq       uint64
	expectedConsumerSeq uint64
	jsGapCh             chan struct{}

	dispatchCh chan Event
	pongCh     chan struct{}

	nowFn func() time.Time

	closed atomic.Bool
	cancel context.CancelFunc
	wg     sync.WaitGroup
	once   sync.Once
}

// NewNATSBusDeferred connects to NATS, ensures the JetStream stream exists,
// subscribes to NATS Core ephemeral signals, and returns a StateStream ready
// for CurrentWatermark -> snapshot warmup -> StartFrom(ctx, W0).
func NewNATSBusDeferred(ctx context.Context, cfg NATSConfig) (*NATSBus, error) {
	if strings.TrimSpace(cfg.NodeID) == "" {
		return nil, errors.New("bus/nats: empty NodeID")
	}
	endpoints, err := parseNATSURLs(cfg.URL, cfg.Token)
	if err != nil {
		return nil, err
	}
	stream := strings.TrimSpace(cfg.Stream)
	if stream == "" {
		stream = DefaultNATSStream
	}
	if !isSafeNATSStreamName(stream) {
		return nil, fmt.Errorf("bus/nats: invalid JetStream stream name %q", stream)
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

	prefix := randomInboxPrefix()
	runCtx, cancel := context.WithCancel(context.Background())

	b := &NATSBus{
		cfg:         cfg,
		endpoints:   endpoints,
		stream:      stream,
		inboxPrefix: "_INBOX." + prefix,
		reqPrefix:   "_INBOX." + prefix + ".req.",
		local:       NewMemoryBus(cfg.NodeID),
		pending:     make(map[string]chan natsMsg),
		jsGapCh:     make(chan struct{}, 1),
		dispatchCh:  make(chan Event, natsDispatchQueueSize),
		pongCh:      make(chan struct{}, 1),
		cancel:      cancel,
	}

	nc, err := b.dialAny(ctx)
	if err != nil {
		cancel()
		_ = b.local.Close()
		return nil, err
	}
	if err := b.installBaseSubs(nc); err != nil {
		nc.close()
		cancel()
		_ = b.local.Close()
		return nil, err
	}

	b.connMu.Lock()
	b.conn = nc
	b.connMu.Unlock()

	b.wg.Add(3)
	go b.dispatchLoop(runCtx)
	go b.ioLoop(runCtx, nc)
	go b.jsRecoverLoop(runCtx)

	if err := b.ensureStream(ctx); err != nil {
		_ = b.Close()
		return nil, err
	}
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

func (b *NATSBus) nowTime() time.Time {
	if b.nowFn != nil {
		return b.nowFn().UTC()
	}
	return time.Now().UTC()
}

// CurrentWatermark queries JetStream stream metadata and returns the current
// highest stream sequence number (0 if the stream is empty).
func (b *NATSBus) CurrentWatermark(ctx context.Context) (int64, error) {
	if b.closed.Load() {
		return 0, ErrClosed
	}
	info, err := b.streamInfo(ctx)
	if err != nil {
		return 0, err
	}
	return int64(info.State.LastSeq), nil
}

// StartFrom locks the initial JetStream consumption sequence strictly after
// watermark (starting at opt_start_seq = watermark + 1) and creates the
// ordered ephemeral JetStream consumer.
func (b *NATSBus) StartFrom(ctx context.Context, watermark int64) error {
	if b.closed.Load() {
		return ErrClosed
	}
	b.jsMu.Lock()
	if b.consumingJS {
		b.jsMu.Unlock()
		return nil
	}
	if watermark > 0 {
		b.lastStreamSeq = uint64(watermark)
	}
	b.consumingJS = true
	b.jsMu.Unlock()

	return b.setupJSConsumer(ctx)
}

// Publish publishes durable state topics to JetStream (goby.state.<topic>) with
// synchronous JetStream publish-ack and arbitrary payload sizes, and publishes
// ephemeral signaling topics directly over NATS Core (goby.signal.<topic>) with
// zero JetStream persistence.
func (b *NATSBus) Publish(ctx context.Context, topic Topic, payload any) error {
	if b.closed.Load() {
		return ErrClosed
	}
	raw, err := marshalPayload(payload)
	if err != nil {
		return err
	}
	ev := Event{
		Topic:     topic,
		NodeID:    b.cfg.NodeID,
		Timestamp: b.nowTime(),
		Payload:   raw,
	}
	encoded, err := json.Marshal(ev)
	if err != nil {
		return err
	}

	if !IsDurableTopic(topic) {
		nc := b.currentConn()
		if nc == nil {
			return errNATSDisconnected
		}
		return nc.sendPUB(natsSignalPrefix+string(topic), "", encoded)
	}

	ackMsg, err := b.request(ctx, natsStatePrefix+string(topic), encoded)
	if err != nil {
		return fmt.Errorf("bus/nats: jetstream publish %s: %w", topic, err)
	}
	var ack jsPubAck
	if err := json.Unmarshal(ackMsg.Payload, &ack); err != nil {
		return fmt.Errorf("bus/nats: decode jetstream puback: %w", err)
	}
	if ack.Error != nil {
		return ack.Error
	}
	if ack.Seq == 0 {
		return errors.New("bus/nats: jetstream puback returned seq 0")
	}
	return nil
}

// Subscribe registers a local handler for topic.
func (b *NATSBus) Subscribe(topic Topic, handler Handler) func() {
	return b.local.Subscribe(topic, handler)
}

// Close gracefully terminates the NATS connection, stops background loops, and
// closes local subscriber dispatch.
func (b *NATSBus) Close() error {
	b.once.Do(func() {
		b.closed.Store(true)
		b.cancel()

		b.connMu.Lock()
		nc := b.conn
		b.conn = nil
		b.connMu.Unlock()
		if nc != nil {
			nc.close()
		}
		b.failAllPending()
		b.wg.Wait()
		_ = b.local.Close()
	})
	return nil
}

func (b *NATSBus) currentConn() *natsConn {
	b.connMu.RLock()
	nc := b.conn
	b.connMu.RUnlock()
	return nc
}

func (b *NATSBus) installBaseSubs(nc *natsConn) error {
	if err := nc.sendSUB(natsSignalWildcard, "", "1"); err != nil {
		return err
	}
	if err := nc.sendSUB(b.inboxPrefix+".>", "", "2"); err != nil {
		return err
	}
	return nil
}

func (b *NATSBus) request(ctx context.Context, subject string, payload []byte) (natsMsg, error) {
	if b.closed.Load() {
		return natsMsg{}, ErrClosed
	}
	nc := b.currentConn()
	if nc == nil {
		return natsMsg{}, errNATSDisconnected
	}

	reqCtx := ctx
	var cancel context.CancelFunc
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		reqCtx, cancel = context.WithTimeout(ctx, b.cfg.RequestTimeout)
		defer cancel()
	}

	reply := b.reqPrefix + strconv.FormatUint(b.reqCounter.Add(1), 10)
	ch := make(chan natsMsg, 1)

	b.pendingMu.Lock()
	if b.closed.Load() {
		b.pendingMu.Unlock()
		return natsMsg{}, ErrClosed
	}
	b.pending[reply] = ch
	b.pendingMu.Unlock()

	defer func() {
		b.pendingMu.Lock()
		delete(b.pending, reply)
		b.pendingMu.Unlock()
	}()

	if err := nc.sendPUB(subject, reply, payload); err != nil {
		return natsMsg{}, err
	}

	select {
	case msg, ok := <-ch:
		if !ok {
			return natsMsg{}, errNATSDisconnected
		}
		if msg.Status == 503 {
			return natsMsg{}, errNATSNoResponders
		}
		return msg, nil
	case <-reqCtx.Done():
		return natsMsg{}, reqCtx.Err()
	}
}

func (b *NATSBus) failAllPending() {
	b.pendingMu.Lock()
	for k, ch := range b.pending {
		close(ch)
		delete(b.pending, k)
	}
	b.pendingMu.Unlock()
}

func (b *NATSBus) streamInfo(ctx context.Context) (jsStreamInfoResponse, error) {
	msg, err := b.request(ctx, "$JS.API.STREAM.INFO."+b.stream, []byte("{}"))
	if err != nil {
		return jsStreamInfoResponse{}, err
	}
	var resp jsStreamInfoResponse
	if err := json.Unmarshal(msg.Payload, &resp); err != nil {
		return jsStreamInfoResponse{}, fmt.Errorf("bus/nats: decode STREAM.INFO: %w", err)
	}
	if resp.Error != nil {
		return resp, resp.Error
	}
	return resp, nil
}

func (b *NATSBus) ensureStream(ctx context.Context) error {
	resp, err := b.streamInfo(ctx)
	if err == nil {
		return nil
	}
	// 404 / 10059 indicates stream does not exist yet.
	if resp.Error == nil || (resp.Error.Code != 404 && resp.Error.ErrCode != 10059) {
		return fmt.Errorf("bus/nats: check stream %s: %w", b.stream, err)
	}

	reqBody, err := json.Marshal(jsStreamConfig{
		Name:      b.stream,
		Subjects:  []string{natsStateWildcard},
		Retention: "limits",
		Storage:   "file",
		MaxAge:    int64(defaultNATSStreamMaxAge),
		Discard:   "old",
	})
	if err != nil {
		return err
	}
	createMsg, err := b.request(ctx, "$JS.API.STREAM.CREATE."+b.stream, reqBody)
	if err != nil {
		return fmt.Errorf("bus/nats: create stream %s: %w", b.stream, err)
	}
	var createResp jsStreamInfoResponse
	if err := json.Unmarshal(createMsg.Payload, &createResp); err != nil {
		return fmt.Errorf("bus/nats: decode STREAM.CREATE: %w", err)
	}
	if createResp.Error != nil {
		// Handle concurrent creation race by another homogeneous replica.
		if createResp.Error.ErrCode == 10058 {
			_, infoErr := b.streamInfo(ctx)
			return infoErr
		}
		return fmt.Errorf("bus/nats: create stream %s: %w", b.stream, createResp.Error)
	}
	return nil
}

func (b *NATSBus) setupJSConsumer(ctx context.Context) error {
	info, err := b.streamInfo(ctx)
	if err != nil {
		return fmt.Errorf("bus/nats: stream info for consumer: %w", err)
	}

	b.jsMu.Lock()
	prevSeq := b.lastStreamSeq
	var (
		startSeq    uint64
		resetReason string
		resetFrom   int64
		resetTo     int64
	)

	switch {
	case prevSeq > 0 && info.State.LastSeq < prevSeq:
		// Stream was recreated or reset to a lower sequence.
		resetReason = "jetstream_stream_reset"
		resetFrom = int64(prevSeq)
		resetTo = int64(info.State.LastSeq)
		startSeq = info.State.FirstSeq
		if startSeq == 0 {
			startSeq = 1
		}
		b.lastStreamSeq = startSeq - 1
	case prevSeq > 0 && info.State.FirstSeq > prevSeq+1:
		// Messages in [prevSeq+1, first_seq-1] were purged by retention limits.
		resetReason = "jetstream_purged"
		resetFrom = int64(prevSeq)
		resetTo = int64(info.State.FirstSeq)
		startSeq = info.State.FirstSeq
		b.lastStreamSeq = startSeq - 1
	default:
		startSeq = prevSeq + 1
		if startSeq < info.State.FirstSeq {
			startSeq = info.State.FirstSeq
		}
	}

	b.consumerGen++
	deliverSubj := fmt.Sprintf("%s.js.%d", b.inboxPrefix, b.consumerGen)
	b.deliverSubj = deliverSubj
	b.expectedConsumerSeq = 1
	b.jsMu.Unlock()

	if resetReason != "" {
		b.enqueueEpochReset(resetReason, resetFrom, resetTo)
	}

	reqBody, err := json.Marshal(jsConsumerCreateRequest{
		StreamName: b.stream,
		Config: jsConsumerConfig{
			DeliverSubject:    deliverSubj,
			AckPolicy:         "none",
			DeliverPolicy:     "by_start_sequence",
			OptStartSeq:       startSeq,
			FilterSubject:     natsStateWildcard,
			InactiveThreshold: int64(time.Minute),
			MemStorage:        true,
			NumReplicas:       1,
		},
	})
	if err != nil {
		return err
	}

	respMsg, err := b.request(ctx, "$JS.API.CONSUMER.CREATE."+b.stream, reqBody)
	if err != nil {
		return fmt.Errorf("bus/nats: create consumer on %s: %w", b.stream, err)
	}
	var resp jsConsumerCreateResponse
	if err := json.Unmarshal(respMsg.Payload, &resp); err != nil {
		return fmt.Errorf("bus/nats: decode CONSUMER.CREATE: %w", err)
	}
	if resp.Error != nil {
		return fmt.Errorf("bus/nats: create consumer on %s: %w", b.stream, resp.Error)
	}
	return nil
}

func (b *NATSBus) enqueueEvent(ev Event) {
	if b.closed.Load() {
		return
	}
	select {
	case b.dispatchCh <- ev:
	default:
		// Queue saturated under extreme backpressure; signal epoch reset on next opportunity.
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
	b.enqueueEvent(Event{
		Topic:     TopicEpochReset,
		NodeID:    b.cfg.NodeID,
		Timestamp: b.nowTime(),
		Payload:   raw,
	})
}

func (b *NATSBus) dispatchLoop(ctx context.Context) {
	defer b.wg.Done()
	for {
		select {
		case <-ctx.Done():
			return
		case ev := <-b.dispatchCh:
			_ = b.local.Dispatch(ctx, ev)
		}
	}
}

func (b *NATSBus) jsRecoverLoop(ctx context.Context) {
	defer b.wg.Done()
	for {
		select {
		case <-ctx.Done():
			return
		case <-b.jsGapCh:
		}
		if b.closed.Load() {
			return
		}
		b.jsMu.Lock()
		active := b.consumingJS
		b.jsMu.Unlock()
		if !active {
			continue
		}
		recCtx, cancel := context.WithTimeout(ctx, b.cfg.RequestTimeout)
		_ = b.setupJSConsumer(recCtx)
		cancel()
	}
}

func (b *NATSBus) ioLoop(ctx context.Context, initial *natsConn) {
	defer b.wg.Done()
	nc := initial
	backoff := b.cfg.ReconnectWait

	for {
		if ctx.Err() != nil || b.closed.Load() {
			if nc != nil {
				nc.close()
			}
			return
		}

		if nc == nil {
			dialCtx, cancel := context.WithTimeout(ctx, b.cfg.ConnectTimeout)
			nextConn, err := b.dialAny(dialCtx)
			cancel()
			if err != nil {
				select {
				case <-ctx.Done():
					return
				case <-time.After(backoff):
				}
				if backoff < maxNATSReconnectWait {
					backoff *= 2
					if backoff > maxNATSReconnectWait {
						backoff = maxNATSReconnectWait
					}
				}
				continue
			}
			if err := b.installBaseSubs(nextConn); err != nil {
				nextConn.close()
				continue
			}

			b.connMu.Lock()
			if b.closed.Load() {
				b.connMu.Unlock()
				nextConn.close()
				return
			}
			b.conn = nextConn
			b.connMu.Unlock()

			nc = nextConn
			backoff = b.cfg.ReconnectWait

			// Re-verify stream and resume JetStream consumer in background so readLoop
			// is actively reading JetStream API replies.
			b.wg.Add(1)
			go func() {
				defer b.wg.Done()
				b.onReconnect(ctx)
			}()
		}

		// Launch periodic keepalive PING for this connection.
		pingStop := make(chan struct{})
		pingDone := make(chan struct{})
		go func(c *natsConn) {
			defer close(pingDone)
			ticker := time.NewTicker(b.cfg.PingInterval)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-pingStop:
					return
				case <-ticker.C:
					if err := c.sendPING(); err != nil {
						c.close()
						return
					}
				}
			}
		}(nc)

		_ = b.readConn(nc)
		close(pingStop)
		<-pingDone
		nc.close()

		b.connMu.Lock()
		if b.conn == nc {
			b.conn = nil
		}
		b.connMu.Unlock()
		b.failAllPending()
		nc = nil
	}
}

func (b *NATSBus) onReconnect(ctx context.Context) {
	recCtx, cancel := context.WithTimeout(ctx, b.cfg.RequestTimeout)
	defer cancel()
	if err := b.ensureStream(recCtx); err != nil {
		return
	}
	b.jsMu.Lock()
	active := b.consumingJS
	b.jsMu.Unlock()
	if active {
		_ = b.setupJSConsumer(recCtx)
	}
}

func (b *NATSBus) readConn(nc *natsConn) error {
	for {
		line, err := nc.br.ReadString('\n')
		if err != nil {
			return err
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			continue
		}

		switch {
		case strings.HasPrefix(line, "MSG "):
			msg, err := readNATSMSG(nc.br, line)
			if err != nil {
				return err
			}
			b.handleIncomingMsg(msg)

		case strings.HasPrefix(line, "HMSG "):
			msg, err := readNATSHMSG(nc.br, line)
			if err != nil {
				return err
			}
			b.handleIncomingMsg(msg)

		case line == "PING":
			if err := nc.sendPONG(); err != nil {
				return err
			}

		case line == "PONG":
			select {
			case b.pongCh <- struct{}{}:
			default:
			}

		case strings.HasPrefix(line, "INFO "):
			var info natsServerInfo
			if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "INFO ")), &info); err == nil {
				nc.info = info
			}

		case line == "+OK":
			continue

		case strings.HasPrefix(line, "-ERR"):
			return fmt.Errorf("bus/nats: server error: %s", line)
		}
	}
}

func (b *NATSBus) handleIncomingMsg(msg natsMsg) {
	// 1. Request-reply inbox response.
	if strings.HasPrefix(msg.Subject, b.reqPrefix) {
		b.pendingMu.Lock()
		ch, ok := b.pending[msg.Subject]
		if ok {
			delete(b.pending, msg.Subject)
		}
		b.pendingMu.Unlock()
		if ok {
			select {
			case ch <- msg:
			default:
			}
		}
		return
	}

	// 2. Ephemeral NATS Core signaling topic (goby.signal.<topic>).
	if strings.HasPrefix(msg.Subject, natsSignalPrefix) {
		var ev Event
		if err := json.Unmarshal(msg.Payload, &ev); err != nil {
			return
		}
		if ev.Topic == "" {
			ev.Topic = Topic(strings.TrimPrefix(msg.Subject, natsSignalPrefix))
		}
		ev.Seq = 0
		b.enqueueEvent(ev)
		return
	}

	// 3. Durable JetStream ordered consumer delivery.
	b.jsMu.Lock()
	activeDeliver := b.deliverSubj
	if activeDeliver == "" || msg.Subject != activeDeliver {
		b.jsMu.Unlock()
		return
	}

	// JetStream heartbeat/status control messages carry empty payloads with 100 status headers.
	if msg.Status == 100 && len(msg.Payload) == 0 {
		b.jsMu.Unlock()
		return
	}

	streamSeq, consumerSeq, hasSeq := parseJSReplySeqs(msg.Reply)
	var (
		emitReset   bool
		resetReason string
		resetFrom   int64
		resetTo     int64
		deliver     = true
	)

	if hasSeq {
		if consumerSeq < b.expectedConsumerSeq || (b.lastStreamSeq > 0 && streamSeq <= b.lastStreamSeq) {
			deliver = false
		} else {
			if consumerSeq > b.expectedConsumerSeq {
				emitReset = true
				resetReason = "jetstream_consumer_gap"
				resetFrom = int64(b.lastStreamSeq)
				resetTo = int64(streamSeq)
			} else if b.lastStreamSeq > 0 && streamSeq > b.lastStreamSeq+1 {
				emitReset = true
				resetReason = "jetstream_sequence_gap"
				resetFrom = int64(b.lastStreamSeq)
				resetTo = int64(streamSeq)
			}
			b.lastStreamSeq = streamSeq
			b.expectedConsumerSeq = consumerSeq + 1
		}
	}
	b.jsMu.Unlock()

	if emitReset {
		b.enqueueEpochReset(resetReason, resetFrom, resetTo)
		select {
		case b.jsGapCh <- struct{}{}:
		default:
		}
	}
	if !deliver {
		return
	}

	var ev Event
	if err := json.Unmarshal(msg.Payload, &ev); err != nil {
		return
	}
	if hasSeq {
		ev.Seq = int64(streamSeq)
	}
	b.enqueueEvent(ev)
}

func (b *NATSBus) dialAny(ctx context.Context) (*natsConn, error) {
	var lastErr error
	for _, ep := range b.endpoints {
		nc, err := dialNATSEndpoint(ctx, ep, b.cfg)
		if err == nil {
			return nc, nil
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = errors.New("bus/nats: no endpoints configured")
	}
	return nil, lastErr
}

func dialNATSEndpoint(ctx context.Context, ep natsServerEndpoint, cfg NATSConfig) (*natsConn, error) {
	dialer := &net.Dialer{Timeout: cfg.ConnectTimeout}
	rawConn, err := dialer.DialContext(ctx, "tcp", ep.addr)
	if err != nil {
		return nil, fmt.Errorf("bus/nats: dial %s: %w", ep.addr, err)
	}

	deadline := time.Now().Add(cfg.ConnectTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	_ = rawConn.SetDeadline(deadline)

	br := bufio.NewReaderSize(rawConn, 32*1024)
	infoLine, err := br.ReadString('\n')
	if err != nil {
		_ = rawConn.Close()
		return nil, fmt.Errorf("bus/nats: read INFO from %s: %w", ep.addr, err)
	}
	infoLine = strings.TrimRight(infoLine, "\r\n")
	if !strings.HasPrefix(infoLine, "INFO ") {
		_ = rawConn.Close()
		return nil, fmt.Errorf("bus/nats: expected INFO from %s, got %q", ep.addr, infoLine)
	}
	var info natsServerInfo
	if err := json.Unmarshal([]byte(strings.TrimPrefix(infoLine, "INFO ")), &info); err != nil {
		_ = rawConn.Close()
		return nil, fmt.Errorf("bus/nats: parse INFO: %w", err)
	}

	useTLS := ep.useTLS || info.TLSRequired
	if useTLS {
		var tlsCfg *tls.Config
		if cfg.TLSConfig != nil {
			tlsCfg = cfg.TLSConfig.Clone()
		} else {
			tlsCfg = &tls.Config{MinVersion: tls.VersionTLS12}
		}
		if tlsCfg.ServerName == "" {
			tlsCfg.ServerName = ep.host
		}
		tlsConn := tls.Client(rawConn, tlsCfg)
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			_ = rawConn.Close()
			return nil, fmt.Errorf("bus/nats: TLS handshake %s: %w", ep.addr, err)
		}
		rawConn = tlsConn
		br = bufio.NewReaderSize(rawConn, 32*1024)
	}

	bw := bufio.NewWriterSize(rawConn, 32*1024)
	connectPayload, err := json.Marshal(natsConnectPayload{
		Verbose:      false,
		Pedantic:     false,
		TLSRequired:  useTLS,
		AuthToken:    ep.token,
		User:         ep.user,
		Pass:         ep.pass,
		Name:         "goby-" + cfg.NodeID,
		Lang:         "go",
		Version:      "goby-nats-2",
		Protocol:     1,
		Headers:      true,
		NoResponders: true,
	})
	if err != nil {
		_ = rawConn.Close()
		return nil, err
	}
	if _, err := fmt.Fprintf(bw, "CONNECT %s\r\nPING\r\n", connectPayload); err != nil {
		_ = rawConn.Close()
		return nil, fmt.Errorf("bus/nats: write CONNECT: %w", err)
	}
	if err := bw.Flush(); err != nil {
		_ = rawConn.Close()
		return nil, fmt.Errorf("bus/nats: flush CONNECT: %w", err)
	}

	for {
		line, err := br.ReadString('\n')
		if err != nil {
			_ = rawConn.Close()
			return nil, fmt.Errorf("bus/nats: read PONG: %w", err)
		}
		line = strings.TrimRight(line, "\r\n")
		switch {
		case line == "PONG":
			_ = rawConn.SetDeadline(time.Time{})
			return &natsConn{
				raw:  rawConn,
				br:   br,
				bw:   bw,
				info: info,
			}, nil
		case line == "+OK" || strings.HasPrefix(line, "INFO "):
			continue
		case line == "PING":
			_, _ = bw.WriteString("PONG\r\n")
			_ = bw.Flush()
		case strings.HasPrefix(line, "-ERR"):
			_ = rawConn.Close()
			return nil, fmt.Errorf("bus/nats: connect rejected: %s", line)
		}
	}
}

func readNATSMSG(br *bufio.Reader, line string) (natsMsg, error) {
	fields := strings.Fields(line)
	if len(fields) != 4 && len(fields) != 5 {
		return natsMsg{}, fmt.Errorf("bus/nats: malformed MSG header %q", line)
	}
	var (
		subject = fields[1]
		sid     = fields[2]
		reply   string
		sizeStr string
	)
	if len(fields) == 4 {
		sizeStr = fields[3]
	} else {
		reply = fields[3]
		sizeStr = fields[4]
	}
	n, err := strconv.Atoi(sizeStr)
	if err != nil || n < 0 {
		return natsMsg{}, fmt.Errorf("bus/nats: invalid MSG length %q", sizeStr)
	}
	buf := make([]byte, n+2)
	if _, err := io.ReadFull(br, buf); err != nil {
		return natsMsg{}, err
	}
	return natsMsg{
		Subject: subject,
		SID:     sid,
		Reply:   reply,
		Payload: buf[:n],
	}, nil
}

func readNATSHMSG(br *bufio.Reader, line string) (natsMsg, error) {
	fields := strings.Fields(line)
	if len(fields) != 5 && len(fields) != 6 {
		return natsMsg{}, fmt.Errorf("bus/nats: malformed HMSG header %q", line)
	}
	var (
		subject    = fields[1]
		sid        = fields[2]
		reply      string
		hdrSizeStr string
		totSizeStr string
	)
	if len(fields) == 5 {
		hdrSizeStr = fields[3]
		totSizeStr = fields[4]
	} else {
		reply = fields[3]
		hdrSizeStr = fields[4]
		totSizeStr = fields[5]
	}
	hdrLen, err := strconv.Atoi(hdrSizeStr)
	if err != nil || hdrLen < 0 {
		return natsMsg{}, fmt.Errorf("bus/nats: invalid HMSG header len %q", hdrSizeStr)
	}
	totLen, err := strconv.Atoi(totSizeStr)
	if err != nil || totLen < hdrLen {
		return natsMsg{}, fmt.Errorf("bus/nats: invalid HMSG total len %q", totSizeStr)
	}
	buf := make([]byte, totLen+2)
	if _, err := io.ReadFull(br, buf); err != nil {
		return natsMsg{}, err
	}
	status, headers := parseNATSHeaders(buf[:hdrLen])
	return natsMsg{
		Subject: subject,
		SID:     sid,
		Reply:   reply,
		Status:  status,
		Headers: headers,
		Payload: buf[hdrLen:totLen],
	}, nil
}

func parseNATSHeaders(raw []byte) (int, map[string]string) {
	lines := strings.Split(string(raw), "\r\n")
	if len(lines) == 0 {
		return 0, nil
	}
	status := 0
	if strings.HasPrefix(lines[0], "NATS/1.0") {
		parts := strings.Fields(lines[0])
		if len(parts) >= 2 {
			status, _ = strconv.Atoi(parts[1])
		}
	}
	hdrs := make(map[string]string)
	for _, l := range lines[1:] {
		if l == "" {
			continue
		}
		if k, v, ok := strings.Cut(l, ":"); ok {
			hdrs[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	return status, hdrs
}

// parseJSReplySeqs extracts (streamSeq, consumerSeq) from a NATS JetStream
// $JS.ACK reply subject in both standard (9-token) and domain (11+-token) forms.
func parseJSReplySeqs(reply string) (streamSeq, consumerSeq uint64, ok bool) {
	if !strings.HasPrefix(reply, "$JS.ACK.") {
		return 0, 0, false
	}
	parts := strings.Split(reply, ".")
	var sIdx, cIdx int
	switch {
	case len(parts) == 9:
		// $JS.ACK.<stream>.<consumer>.<delivered>.<stream_seq>.<consumer_seq>.<ts>.<pending>
		sIdx, cIdx = 5, 6
	case len(parts) >= 11:
		// $JS.ACK.<domain>.<acc_hash>.<stream>.<consumer>.<delivered>.<stream_seq>.<consumer_seq>.<ts>.<pending>[.<token>]
		sIdx, cIdx = 7, 8
	default:
		return 0, 0, false
	}
	sSeq, err1 := strconv.ParseUint(parts[sIdx], 10, 64)
	cSeq, err2 := strconv.ParseUint(parts[cIdx], 10, 64)
	if err1 != nil || err2 != nil {
		return 0, 0, false
	}
	return sSeq, cSeq, true
}

func parseNATSURLs(rawURL, tokenOverride string) ([]natsServerEndpoint, error) {
	if strings.TrimSpace(rawURL) == "" {
		return nil, errors.New("bus/nats: empty URL")
	}
	var endpoints []natsServerEndpoint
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
			return nil, fmt.Errorf("bus/nats: invalid URL %q: %w", part, err)
		}
		var useTLS bool
		switch strings.ToLower(u.Scheme) {
		case "nats":
			useTLS = false
		case "tls":
			useTLS = true
		default:
			return nil, fmt.Errorf("bus/nats: unsupported URL scheme %q (use nats:// or tls://)", u.Scheme)
		}
		host := u.Hostname()
		if host == "" {
			return nil, fmt.Errorf("bus/nats: missing host in URL %q", part)
		}
		port := u.Port()
		if port == "" {
			port = "4222"
		}
		ep := natsServerEndpoint{
			addr:   net.JoinHostPort(host, port),
			host:   host,
			useTLS: useTLS,
			token:  tokenOverride,
		}
		if u.User != nil {
			if pass, hasPass := u.User.Password(); hasPass {
				ep.user = u.User.Username()
				ep.pass = pass
			} else if ep.token == "" {
				ep.token = u.User.Username()
			}
		}
		endpoints = append(endpoints, ep)
	}
	if len(endpoints) == 0 {
		return nil, errors.New("bus/nats: no valid server URLs")
	}
	return endpoints, nil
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

func randomInboxPrefix() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
