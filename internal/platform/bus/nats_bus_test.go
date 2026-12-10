package bus

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// mockNATSServer is a lightweight in-process NATS 2.x Core + JetStream wire
// server for deterministic offline -race protocol testing.
type mockNATSServer struct {
	ln          net.Listener
	tlsConfig   *tls.Config
	authToken   string
	mu          sync.Mutex
	closed      bool
	clients     map[*mockNATSClient]struct{}
	streams     map[string]*mockJSStream
	corePubs    int
	jsStored    int
	consumerSeq atomic.Uint64
	wg          sync.WaitGroup
}

type mockJSRecord struct {
	seq     uint64
	subject string
	payload []byte
	ts      time.Time
}

type mockJSConsumer struct {
	name          string
	deliverSubj   string
	filterSubj    string
	nextStreamSeq uint64
	consumerSeq   uint64
}

type mockJSStream struct {
	name      string
	subjects  []string
	firstSeq  uint64
	lastSeq   uint64
	records   []mockJSRecord
	consumers []*mockJSConsumer
}

type mockNATSClient struct {
	srv     *mockNATSServer
	conn    net.Conn
	br      *bufio.Reader
	bw      *bufio.Writer
	writeMu sync.Mutex
	subsMu  sync.Mutex
	subs    map[string]string // sid -> subject
}

func startMockNATSServer(t *testing.T, authToken string, tlsCfg *tls.Config) *mockNATSServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("mockNATS listen: %v", err)
	}
	s := &mockNATSServer{
		ln:        ln,
		tlsConfig: tlsCfg,
		authToken: authToken,
		clients:   make(map[*mockNATSClient]struct{}),
		streams:   make(map[string]*mockJSStream),
	}
	s.wg.Add(1)
	go s.acceptLoop()
	t.Cleanup(func() { s.Close() })
	return s
}

func (s *mockNATSServer) URL() string {
	scheme := "nats"
	if s.tlsConfig != nil {
		scheme = "tls"
	}
	return scheme + "://" + s.ln.Addr().String()
}

func (s *mockNATSServer) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	_ = s.ln.Close()
	for c := range s.clients {
		_ = c.conn.Close()
	}
	s.mu.Unlock()
	s.wg.Wait()
}

func (s *mockNATSServer) DropAllClients() {
	s.mu.Lock()
	for c := range s.clients {
		_ = c.conn.Close()
	}
	s.mu.Unlock()
}

func (s *mockNATSServer) JSStoredCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.jsStored
}

func (s *mockNATSServer) CorePublishCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.corePubs
}

func (s *mockNATSServer) StreamExists(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.streams[name]
	return ok
}

func (s *mockNATSServer) PurgeBefore(streamName string, newFirstSeq uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.streams[streamName]
	if st == nil {
		return
	}
	var kept []mockJSRecord
	for _, r := range st.records {
		if r.seq >= newFirstSeq {
			kept = append(kept, r)
		}
	}
	st.records = kept
	st.firstSeq = newFirstSeq
	if st.lastSeq < newFirstSeq {
		st.lastSeq = newFirstSeq
	}
}

func (s *mockNATSServer) InjectConsumerGap(streamName string, streamSeq, consumerSeq uint64, payload []byte) {
	s.mu.Lock()
	st := s.streams[streamName]
	if st == nil || len(st.consumers) == 0 {
		s.mu.Unlock()
		return
	}
	cons := st.consumers[len(st.consumers)-1]
	deliverSubj := cons.deliverSubj
	consName := cons.name
	s.mu.Unlock()

	reply := fmt.Sprintf("$JS.ACK.%s.%s.1.%d.%d.%d.0", streamName, consName, streamSeq, consumerSeq, time.Now().UTC().UnixNano())
	s.deliverToSubscribers(deliverSubj, reply, payload)
}

func (s *mockNATSServer) acceptLoop() {
	defer s.wg.Done()
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.wg.Add(1)
		go s.serveClient(conn)
	}
}

func (s *mockNATSServer) serveClient(conn net.Conn) {
	defer s.wg.Done()

	info := natsServerInfo{
		ServerID:    "mock-nats-1",
		Version:     "2.10.0-mock",
		MaxPayload:  1024 * 1024,
		Headers:     true,
		TLSRequired: s.tlsConfig != nil,
	}
	infoBytes, _ := json.Marshal(info)
	if _, err := fmt.Fprintf(conn, "INFO %s\r\n", infoBytes); err != nil {
		_ = conn.Close()
		return
	}

	if s.tlsConfig != nil {
		tlsConn := tls.Server(conn, s.tlsConfig)
		if err := tlsConn.Handshake(); err != nil {
			_ = conn.Close()
			return
		}
		conn = tlsConn
	}

	c := &mockNATSClient{
		srv:  s,
		conn: conn,
		br:   bufio.NewReaderSize(conn, 32*1024),
		bw:   bufio.NewWriterSize(conn, 32*1024),
		subs: make(map[string]string),
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = conn.Close()
		return
	}
	s.clients[c] = struct{}{}
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		delete(s.clients, c)
		s.mu.Unlock()
		_ = conn.Close()
	}()

	for {
		line, err := c.br.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			continue
		}

		switch {
		case strings.HasPrefix(line, "CONNECT "):
			var cp natsConnectPayload
			if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "CONNECT ")), &cp); err != nil {
				c.sendLine("-ERR 'invalid connect'")
				return
			}
			if s.authToken != "" && cp.AuthToken != s.authToken {
				c.sendLine("-ERR 'Authorization Violation'")
				return
			}

		case line == "PING":
			c.sendLine("PONG")

		case line == "PONG":
			continue

		case strings.HasPrefix(line, "SUB "):
			fields := strings.Fields(line)
			if len(fields) == 3 {
				c.subsMu.Lock()
				c.subs[fields[2]] = fields[1]
				c.subsMu.Unlock()
			} else if len(fields) == 4 {
				c.subsMu.Lock()
				c.subs[fields[3]] = fields[1]
				c.subsMu.Unlock()
			}

		case strings.HasPrefix(line, "UNSUB "):
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				c.subsMu.Lock()
				delete(c.subs, fields[1])
				c.subsMu.Unlock()
			}

		case strings.HasPrefix(line, "PUB "):
			fields := strings.Fields(line)
			var subj, reply string
			var n int
			if len(fields) == 3 {
				subj = fields[1]
				n, _ = strconv.Atoi(fields[2])
			} else if len(fields) == 4 {
				subj = fields[1]
				reply = fields[2]
				n, _ = strconv.Atoi(fields[3])
			} else {
				return
			}
			buf := make([]byte, n+2)
			if _, err := io.ReadFull(c.br, buf); err != nil {
				return
			}
			s.handlePublish(subj, reply, buf[:n])
		}
	}
}

func (c *mockNATSClient) sendLine(line string) {
	c.writeMu.Lock()
	_, _ = c.bw.WriteString(line + "\r\n")
	_ = c.bw.Flush()
	c.writeMu.Unlock()
}

func (c *mockNATSClient) sendMSG(subj, sid, reply string, payload []byte) {
	c.writeMu.Lock()
	if reply != "" {
		_, _ = fmt.Fprintf(c.bw, "MSG %s %s %s %d\r\n", subj, sid, reply, len(payload))
	} else {
		_, _ = fmt.Fprintf(c.bw, "MSG %s %s %d\r\n", subj, sid, len(payload))
	}
	_, _ = c.bw.Write(payload)
	_, _ = c.bw.WriteString("\r\n")
	_ = c.bw.Flush()
	c.writeMu.Unlock()
}

func (s *mockNATSServer) handlePublish(subj, reply string, payload []byte) {
	// 1. JetStream API endpoints
	if strings.HasPrefix(subj, "$JS.API.STREAM.INFO.") {
		name := strings.TrimPrefix(subj, "$JS.API.STREAM.INFO.")
		s.mu.Lock()
		st := s.streams[name]
		var resp jsStreamInfoResponse
		if st == nil {
			resp.Error = &jsAPIError{Code: 404, ErrCode: 10059, Description: "stream not found"}
		} else {
			var totalBytes uint64
			for _, r := range st.records {
				totalBytes += uint64(len(r.payload))
			}
			resp.State = jsStreamState{
				Messages: uint64(len(st.records)),
				Bytes:    totalBytes,
				FirstSeq: st.firstSeq,
				LastSeq:  st.lastSeq,
			}
		}
		s.mu.Unlock()
		raw, _ := json.Marshal(resp)
		s.deliverToSubscribers(reply, "", raw)
		return
	}

	if strings.HasPrefix(subj, "$JS.API.STREAM.CREATE.") {
		name := strings.TrimPrefix(subj, "$JS.API.STREAM.CREATE.")
		var cfg jsStreamConfig
		_ = json.Unmarshal(payload, &cfg)
		s.mu.Lock()
		st := s.streams[name]
		if st == nil {
			st = &mockJSStream{
				name:     name,
				subjects: cfg.Subjects,
			}
			s.streams[name] = st
		}
		resp := jsStreamInfoResponse{
			State: jsStreamState{
				Messages: uint64(len(st.records)),
				FirstSeq: st.firstSeq,
				LastSeq:  st.lastSeq,
			},
		}
		s.mu.Unlock()
		raw, _ := json.Marshal(resp)
		s.deliverToSubscribers(reply, "", raw)
		return
	}

	if strings.HasPrefix(subj, "$JS.API.CONSUMER.CREATE.") {
		name := strings.TrimPrefix(subj, "$JS.API.CONSUMER.CREATE.")
		var req jsConsumerCreateRequest
		_ = json.Unmarshal(payload, &req)

		s.mu.Lock()
		st := s.streams[name]
		if st == nil {
			s.mu.Unlock()
			raw, _ := json.Marshal(jsConsumerCreateResponse{
				Error: &jsAPIError{Code: 404, ErrCode: 10059, Description: "stream not found"},
			})
			s.deliverToSubscribers(reply, "", raw)
			return
		}
		consName := fmt.Sprintf("c%d", s.consumerSeq.Add(1))
		startSeq := req.Config.OptStartSeq
		if startSeq == 0 {
			startSeq = 1
		}
		cons := &mockJSConsumer{
			name:          consName,
			deliverSubj:   req.Config.DeliverSubject,
			filterSubj:    req.Config.FilterSubject,
			nextStreamSeq: startSeq,
		}
		st.consumers = append(st.consumers, cons)

		type pendingDelivery struct {
			deliverSubj string
			reply       string
			payload     []byte
		}
		var replay []pendingDelivery
		for _, rec := range st.records {
			if rec.seq < startSeq {
				continue
			}
			if cons.filterSubj != "" && !natsSubjectMatches(cons.filterSubj, rec.subject) {
				continue
			}
			cons.consumerSeq++
			cons.nextStreamSeq = rec.seq + 1
			ackReply := fmt.Sprintf("$JS.ACK.%s.%s.1.%d.%d.%d.0", st.name, cons.name, rec.seq, cons.consumerSeq, rec.ts.UnixNano())
			replay = append(replay, pendingDelivery{
				deliverSubj: cons.deliverSubj,
				reply:       ackReply,
				payload:     rec.payload,
			})
		}
		s.mu.Unlock()

		respRaw, _ := json.Marshal(jsConsumerCreateResponse{
			StreamName: name,
			Name:       consName,
		})
		s.deliverToSubscribers(reply, "", respRaw)

		for _, d := range replay {
			s.deliverToSubscribers(d.deliverSubj, d.reply, d.payload)
		}
		return
	}

	// 2. Check if subject matches any JetStream stream.
	s.mu.Lock()
	var matchedStream *mockJSStream
	for _, st := range s.streams {
		for _, pattern := range st.subjects {
			if natsSubjectMatches(pattern, subj) {
				matchedStream = st
				break
			}
		}
		if matchedStream != nil {
			break
		}
	}

	if matchedStream != nil {
		matchedStream.lastSeq++
		seq := matchedStream.lastSeq
		if matchedStream.firstSeq == 0 {
			matchedStream.firstSeq = seq
		}
		cp := make([]byte, len(payload))
		copy(cp, payload)
		rec := mockJSRecord{
			seq:     seq,
			subject: subj,
			payload: cp,
			ts:      time.Now().UTC(),
		}
		matchedStream.records = append(matchedStream.records, rec)
		s.jsStored++

		type liveDelivery struct {
			deliverSubj string
			reply       string
			payload     []byte
		}
		var deliveries []liveDelivery
		for _, cons := range matchedStream.consumers {
			if cons.filterSubj != "" && !natsSubjectMatches(cons.filterSubj, subj) {
				continue
			}
			if seq < cons.nextStreamSeq {
				continue
			}
			cons.consumerSeq++
			cons.nextStreamSeq = seq + 1
			ackReply := fmt.Sprintf("$JS.ACK.%s.%s.1.%d.%d.%d.0", matchedStream.name, cons.name, seq, cons.consumerSeq, rec.ts.UnixNano())
			deliveries = append(deliveries, liveDelivery{
				deliverSubj: cons.deliverSubj,
				reply:       ackReply,
				payload:     cp,
			})
		}
		streamName := matchedStream.name
		s.mu.Unlock()

		if reply != "" {
			ackBytes, _ := json.Marshal(jsPubAck{Stream: streamName, Seq: seq})
			s.deliverToSubscribers(reply, "", ackBytes)
		}
		for _, d := range deliveries {
			s.deliverToSubscribers(d.deliverSubj, d.reply, d.payload)
		}
		return
	}

	// 3. Pure NATS Core ephemeral subject (zero JetStream storage!).
	s.corePubs++
	s.mu.Unlock()
	s.deliverToSubscribers(subj, reply, payload)
}

func (s *mockNATSServer) deliverToSubscribers(subj, reply string, payload []byte) {
	if subj == "" {
		return
	}
	s.mu.Lock()
	clients := make([]*mockNATSClient, 0, len(s.clients))
	for c := range s.clients {
		clients = append(clients, c)
	}
	s.mu.Unlock()

	for _, c := range clients {
		c.subsMu.Lock()
		var matchedSIDs []string
		for sid, pattern := range c.subs {
			if natsSubjectMatches(pattern, subj) {
				matchedSIDs = append(matchedSIDs, sid)
			}
		}
		c.subsMu.Unlock()
		for _, sid := range matchedSIDs {
			c.sendMSG(subj, sid, reply, payload)
		}
	}
}

func natsSubjectMatches(pattern, subject string) bool {
	if pattern == subject || pattern == ">" {
		return true
	}
	pTokens := strings.Split(pattern, ".")
	sTokens := strings.Split(subject, ".")
	for i := 0; i < len(pTokens); i++ {
		if pTokens[i] == ">" {
			return i < len(sTokens)
		}
		if i >= len(sTokens) {
			return false
		}
		if pTokens[i] != "*" && pTokens[i] != sTokens[i] {
			return false
		}
	}
	return len(pTokens) == len(sTokens)
}

func selfSignedTLSConfigs(t *testing.T) (serverTLS, clientTLS *tls.Config) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate ecdsa key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	cert := tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
	pool := x509.NewCertPool()
	parsed, _ := x509.ParseCertificate(der)
	pool.AddCert(parsed)

	return &tls.Config{Certificates: []tls.Certificate{cert}},
		&tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
}

func TestNATSBusEndToEndDurableLargePayloadAndEphemeralCore(t *testing.T) {
	ctx := context.Background()
	srv := startMockNATSServer(t, "", nil)

	pub, err := NewNATSBus(ctx, NATSConfig{
		NodeID: "node-pub",
		URL:    srv.URL(),
		Stream: "GOBY_STATE",
	})
	if err != nil {
		t.Fatalf("NewNATSBus pub: %v", err)
	}
	defer func() { _ = pub.Close() }()

	if !srv.StreamExists("GOBY_STATE") {
		t.Fatal("expected GOBY_STATE stream to be auto-provisioned")
	}

	sub, err := NewNATSBus(ctx, NATSConfig{
		NodeID: "node-sub",
		URL:    srv.URL(),
		Stream: "GOBY_STATE",
	})
	if err != nil {
		t.Fatalf("NewNATSBus sub: %v", err)
	}
	defer func() { _ = sub.Close() }()

	// 1. Durable >20 KB JetStream publish & delivery with ack.
	largeBlob := strings.Repeat("Z", 20*1024)
	gotLarge := make(chan Event, 1)
	sub.Subscribe(TopicCatalogDelta, func(_ context.Context, ev Event) {
		gotLarge <- ev
	})

	if err := pub.Publish(ctx, TopicCatalogDelta, map[string]any{"library_id": 7, "blob": largeBlob}); err != nil {
		t.Fatalf("Publish(>20KB durable): %v", err)
	}
	select {
	case ev := <-gotLarge:
		if ev.Seq != 1 || ev.NodeID != "node-pub" {
			t.Fatalf("unexpected durable event meta: seq=%d node=%q", ev.Seq, ev.NodeID)
		}
		var m map[string]any
		if err := json.Unmarshal(ev.Payload, &m); err != nil {
			t.Fatalf("unmarshal large payload: %v", err)
		}
		if s, _ := m["blob"].(string); len(s) != 20*1024 {
			t.Fatalf("large payload len = %d, want %d", len(s), 20*1024)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for >20KB durable JetStream event")
	}

	if got := srv.JSStoredCount(); got != 1 {
		t.Fatalf("JSStoredCount = %d, want 1", got)
	}

	// 2. Ephemeral signaling topics traverse NATS Core with ZERO JetStream storage.
	gotSignals := make(chan Event, 4)
	for _, topic := range []Topic{TopicJobsWakeup, TopicLiveSession, TopicWorkerState, TopicSeekPreempt} {
		sub.Subscribe(topic, func(_ context.Context, ev Event) {
			gotSignals <- ev
		})
	}
	for _, topic := range []Topic{TopicJobsWakeup, TopicLiveSession, TopicWorkerState, TopicSeekPreempt} {
		if err := pub.Publish(ctx, topic, map[string]string{"kind": string(topic)}); err != nil {
			t.Fatalf("Publish(ephemeral %s): %v", topic, err)
		}
	}

	seenSignals := make(map[Topic]bool)
	for i := 0; i < 4; i++ {
		select {
		case ev := <-gotSignals:
			if ev.Seq != 0 {
				t.Fatalf("ephemeral event %s had non-zero Seq %d", ev.Topic, ev.Seq)
			}
			seenSignals[ev.Topic] = true
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for ephemeral signals; got %v", seenSignals)
		}
	}
	if srv.JSStoredCount() != 1 {
		t.Fatalf("ephemeral topics unexpectedly persisted to JetStream: JSStoredCount=%d, want 1", srv.JSStoredCount())
	}
	if srv.CorePublishCount() < 4 {
		t.Fatalf("expected >=4 NATS Core publishes, got %d", srv.CorePublishCount())
	}
}

func TestNATSBusWatermarkStartFromReplay(t *testing.T) {
	ctx := context.Background()
	srv := startMockNATSServer(t, "", nil)

	pub, err := NewNATSBus(ctx, NATSConfig{
		NodeID: "node-pub",
		URL:    srv.URL(),
	})
	if err != nil {
		t.Fatalf("NewNATSBus pub: %v", err)
	}
	defer func() { _ = pub.Close() }()

	// Publish seq 1, 2, 3 before new node captures W0.
	for i := 1; i <= 3; i++ {
		if err := pub.Publish(ctx, TopicRevocation, map[string]int{"n": i}); err != nil {
			t.Fatalf("Publish %d: %v", i, err)
		}
	}

	sub, err := NewNATSBusDeferred(ctx, NATSConfig{
		NodeID: "node-sub",
		URL:    srv.URL(),
	})
	if err != nil {
		t.Fatalf("NewNATSBusDeferred sub: %v", err)
	}
	defer func() { _ = sub.Close() }()

	w0, err := sub.CurrentWatermark(ctx)
	if err != nil {
		t.Fatalf("CurrentWatermark: %v", err)
	}
	if w0 != 3 {
		t.Fatalf("CurrentWatermark = %d, want 3", w0)
	}

	// Publish seq 4 and 5 while node-sub is loading snapshots (before StartFrom).
	for i := 4; i <= 5; i++ {
		if err := pub.Publish(ctx, TopicRevocation, map[string]int{"n": i}); err != nil {
			t.Fatalf("Publish %d: %v", i, err)
		}
	}

	var resets atomic.Int32
	sub.Subscribe(TopicEpochReset, func(_ context.Context, _ Event) {
		resets.Add(1)
	})
	gotSeqs := make(chan int64, 8)
	sub.Subscribe(TopicRevocation, func(_ context.Context, ev Event) {
		gotSeqs <- ev.Seq
	})

	if err := sub.StartFrom(ctx, w0); err != nil {
		t.Fatalf("StartFrom(%d): %v", w0, err)
	}

	var replayed []int64
	for len(replayed) < 2 {
		select {
		case seq := <-gotSeqs:
			replayed = append(replayed, seq)
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for StartFrom replay; got %v", replayed)
		}
	}
	if replayed[0] != 4 || replayed[1] != 5 {
		t.Fatalf("StartFrom(3) replayed seqs %v, want [4 5]", replayed)
	}
	if resets.Load() != 0 {
		t.Fatalf("unexpected TopicEpochReset during clean StartFrom replay: %d", resets.Load())
	}
}

func TestNATSBusSequenceGapAndReconnectPurgeEpochReset(t *testing.T) {
	ctx := context.Background()
	srv := startMockNATSServer(t, "", nil)

	pub, err := NewNATSBus(ctx, NATSConfig{
		NodeID:        "node-pub",
		URL:           srv.URL(),
		ReconnectWait: 20 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewNATSBus pub: %v", err)
	}
	defer func() { _ = pub.Close() }()

	sub, err := NewNATSBus(ctx, NATSConfig{
		NodeID:        "node-sub",
		URL:           srv.URL(),
		ReconnectWait: 20 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewNATSBus sub: %v", err)
	}
	defer func() { _ = sub.Close() }()

	resets := make(chan EpochResetPayload, 8)
	sub.Subscribe(TopicEpochReset, func(_ context.Context, ev Event) {
		var p EpochResetPayload
		if err := json.Unmarshal(ev.Payload, &p); err == nil {
			resets <- p
		}
	})
	gotPS := make(chan Event, 16)
	sub.Subscribe(TopicPlaystate, func(_ context.Context, ev Event) {
		gotPS <- ev
	})

	// Deliver seq 1 normally.
	if err := pub.Publish(ctx, TopicPlaystate, map[string]int{"UserID": 1, "ItemID": 10}); err != nil {
		t.Fatalf("Publish 1: %v", err)
	}
	select {
	case ev := <-gotPS:
		if ev.Seq != 1 {
			t.Fatalf("got seq %d, want 1", ev.Seq)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for seq 1")
	}

	// Part A: Inject a consumer sequence gap (expected consumer_seq=2, inject consumer_seq=5, stream_seq=4).
	gapPayload, _ := json.Marshal(Event{Topic: TopicPlaystate, NodeID: "node-pub", Payload: json.RawMessage(`{"UserID":1,"ItemID":14}`)})
	srv.InjectConsumerGap("GOBY_STATE", 4, 5, gapPayload)

	select {
	case rst := <-resets:
		if rst.Reason != "jetstream_consumer_gap" || rst.FromSeq != 1 || rst.ToSeq != 4 {
			t.Fatalf("unexpected consumer gap EpochReset: %+v", rst)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for jetstream_consumer_gap TopicEpochReset")
	}

	// Drain event 4.
	select {
	case <-gotPS:
	case <-time.After(2 * time.Second):
	}

	// Part B: Purge JetStream ahead of lastStreamSeq and force disconnect -> reconnect emits jetstream_purged!
	srv.PurgeBefore("GOBY_STATE", 50)
	srv.DropAllClients()

	select {
	case rst := <-resets:
		if rst.Reason != "jetstream_purged" || rst.ToSeq != 50 {
			t.Fatalf("unexpected reconnect purge EpochReset: %+v", rst)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for jetstream_purged TopicEpochReset on reconnect")
	}
}

func TestNATSBusTokenAuthTLSAndGracefulClose(t *testing.T) {
	ctx := context.Background()
	srvTLS, cliTLS := selfSignedTLSConfigs(t)
	srv := startMockNATSServer(t, "secret-nats-tok", srvTLS)

	// Wrong token must fail handshake.
	if _, err := NewNATSBus(ctx, NATSConfig{
		NodeID:    "bad-auth",
		URL:       srv.URL(),
		Token:     "wrong-tok",
		TLSConfig: cliTLS,
	}); err == nil {
		t.Fatal("expected auth failure with wrong NATS token")
	}

	// Correct token + TLS succeeds.
	b, err := NewNATSBus(ctx, NATSConfig{
		NodeID:    "tls-node",
		URL:       srv.URL(),
		Token:     "secret-nats-tok",
		TLSConfig: cliTLS,
	})
	if err != nil {
		t.Fatalf("NewNATSBus TLS+token: %v", err)
	}

	got := make(chan Event, 1)
	b.Subscribe(TopicJobsWakeup, func(_ context.Context, ev Event) {
		got <- ev
	})
	if err := b.Publish(ctx, TopicJobsWakeup, map[string]bool{"ok": true}); err != nil {
		t.Fatalf("Publish over TLS: %v", err)
	}
	select {
	case ev := <-got:
		if ev.Topic != TopicJobsWakeup {
			t.Fatalf("got topic %q, want %q", ev.Topic, TopicJobsWakeup)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for TLS signal")
	}

	if err := b.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := b.Publish(ctx, TopicJobsWakeup, nil); !errors.Is(err, ErrClosed) {
		t.Fatalf("Publish after Close = %v, want ErrClosed", err)
	}
	if _, err := b.CurrentWatermark(ctx); !errors.Is(err, ErrClosed) {
		t.Fatalf("CurrentWatermark after Close = %v, want ErrClosed", err)
	}
}

func TestParseJSReplySeqs(t *testing.T) {
	// Standard 9-token JetStream ACK subject.
	sSeq, cSeq, ok := parseJSReplySeqs("$JS.ACK.GOBY_STATE.c1.1.42.7.1700000000000.0")
	if !ok || sSeq != 42 || cSeq != 7 {
		t.Fatalf("standard parseJSReplySeqs = (%d, %d, %v), want (42, 7, true)", sSeq, cSeq, ok)
	}
	// Domain 11-token JetStream ACK subject.
	sSeq, cSeq, ok = parseJSReplySeqs("$JS.ACK.prod.acc123.GOBY_STATE.c1.1.99.12.1700000000000.0")
	if !ok || sSeq != 99 || cSeq != 12 {
		t.Fatalf("domain parseJSReplySeqs = (%d, %d, %v), want (99, 12, true)", sSeq, cSeq, ok)
	}
	if _, _, ok := parseJSReplySeqs("_INBOX.abc"); ok {
		t.Fatal("expected false for non-JS reply subject")
	}
}
