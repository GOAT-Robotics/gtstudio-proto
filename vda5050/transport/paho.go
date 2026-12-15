package transport

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
)

// Logger is the minimal logging surface the transport needs. herdIQ passes
// its logrus entry; tests pass nil.
type Logger interface {
	Debugf(format string, args ...any)
	Infof(format string, args ...any)
	Warnf(format string, args ...any)
	Errorf(format string, args ...any)
}

type nopLogger struct{}

func (nopLogger) Debugf(string, ...any) {}
func (nopLogger) Infof(string, ...any)  {}
func (nopLogger) Warnf(string, ...any)  {}
func (nopLogger) Errorf(string, ...any) {}

// LastWill is the message the broker publishes if this client vanishes.
// A fleet control rarely needs one — it is the vehicles that must set a will
// on their `connection` topic — but a will lets herdIQ advertise its own
// availability to dashboards and standby instances.
type LastWill struct {
	Topic   string
	Payload []byte
	QoS     byte
	Retain  bool
}

// PahoBroker is a Broker backed by eclipse/paho.mqtt.golang, already a
// dependency of herdIQ for its gt_actions MQTT integration.
//
// paho runs with OrderMatters(true), so its router calls the per-filter
// callback for every message in arrival order on one goroutine. That
// callback never blocks: it only appends the message to its vehicle's
// bounded queue (see Handler), drained by one goroutine per vehicle that
// exits once the queue is empty.
type PahoBroker struct {
	cfg    Config
	log    Logger
	client mqtt.Client

	mu       sync.RWMutex
	subs     map[string]*subscription
	retrying map[string]bool
	closed   bool
	done     chan struct{}

	qmu    sync.Mutex
	queues map[string]*vehicleQueue

	logLimit logLimiter
}

type subscription struct {
	qos      byte
	handlers []Handler
	// acked is set once the broker granted this filter on the current
	// session and cleared when the session drops.
	acked bool
}

type delivery struct {
	filter string
	msg    Message
}

type vehicleQueue struct {
	items   []delivery
	running bool
}

func newPahoBroker(cfg Config, log Logger) *PahoBroker {
	if log == nil {
		log = nopLogger{}
	}
	return &PahoBroker{
		cfg:      cfg.withDefaults(),
		log:      log,
		subs:     make(map[string]*subscription),
		retrying: make(map[string]bool),
		done:     make(chan struct{}),
		queues:   make(map[string]*vehicleQueue),
		logLimit: logLimiter{every: time.Minute},
	}
}

// New returns a Broker for cfg. When cfg.URL is empty it returns Disabled, so
// that a deployment without an MQTT broker keeps working with VDA5050 simply
// switched off rather than failing to start.
func New(cfg Config, log Logger, will *LastWill) Broker {
	if !cfg.Enabled() {
		return Disabled{}
	}
	b := newPahoBroker(cfg, log)
	cfg, log = b.cfg, b.log

	opts := mqtt.NewClientOptions().
		AddBroker(cfg.URL).
		SetClientID(cfg.ClientID).
		SetKeepAlive(cfg.KeepAlive).
		SetConnectTimeout(cfg.ConnectTimeout).
		SetWriteTimeout(cfg.WriteTimeout).
		SetCleanSession(cfg.CleanSession).
		SetAutoReconnect(true).
		SetMaxReconnectInterval(cfg.ReconnectInterval).
		// Without ConnectRetry the first failed attempt is final, so a broker
		// that comes up after this service would leave VDA5050 dark until a
		// restart. With it paho keeps trying the initial connection too.
		SetConnectRetry(true).
		SetConnectRetryInterval(cfg.ReconnectInterval).
		SetResumeSubs(false).
		// Ordered: paho calls the router callbacks one message at a time.
		// They only enqueue (see route), so this never stalls the client.
		SetOrderMatters(true)

	if cfg.Username != "" {
		opts.SetUsername(cfg.Username)
		opts.SetPassword(cfg.Password)
	}
	if will != nil {
		opts.SetBinaryWill(will.Topic, will.Payload, will.QoS, will.Retain)
	}

	opts.SetConnectionLostHandler(func(_ mqtt.Client, err error) {
		b.log.Warnf("[vda5050] broker connection lost: %v", err)
		b.mu.Lock()
		for _, s := range b.subs {
			s.acked = false
		}
		b.mu.Unlock()
	})
	// Subscriptions are re-established here rather than relying on the
	// broker's stored session: with CleanSession the broker forgets them, and
	// re-subscribing explicitly means the same code path runs on first
	// connect and on every reconnect.
	opts.SetOnConnectHandler(func(c mqtt.Client) {
		b.log.Infof("[vda5050] connected to broker %s as %s", cfg.URL, cfg.ClientID)
		b.resubscribe(c)
	})

	if cfg.CACert != "" || cfg.ClientCert != "" || cfg.InsecureSkipVerify {
		tlsCfg, err := buildTLS(cfg)
		if err != nil {
			// Returning Disabled rather than a broken client keeps a
			// misconfigured certificate from taking herdIQ down: VDA5050 goes
			// dark, native robots keep running, and the log says why.
			log.Errorf("[vda5050] TLS configuration failed, disabling VDA5050: %v", err)
			return Disabled{}
		}
		opts.SetTLSConfig(tlsCfg)
	}

	b.client = mqtt.NewClient(opts)
	return b
}

func buildTLS(cfg Config) (*tls.Config, error) {
	t := &tls.Config{InsecureSkipVerify: cfg.InsecureSkipVerify} //nolint:gosec // opt-in, documented
	if cfg.CACert != "" {
		pem, err := os.ReadFile(cfg.CACert)
		if err != nil {
			return nil, fmt.Errorf("reading CA certificate: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("no certificates found in %s", cfg.CACert)
		}
		t.RootCAs = pool
	}
	if cfg.ClientCert != "" || cfg.ClientKey != "" {
		cert, err := tls.LoadX509KeyPair(cfg.ClientCert, cfg.ClientKey)
		if err != nil {
			return nil, fmt.Errorf("loading client key pair: %w", err)
		}
		t.Certificates = []tls.Certificate{cert}
	}
	return t, nil
}

// Connect starts the session and waits up to ConnectTimeout for it to come
// up. A broker that is not reachable yet is not an error: paho keeps retrying
// every ReconnectInterval in the background, and the OnConnect handler
// installs every recorded subscription once it succeeds. Only ctx ending, or
// paho giving up for good, is reported.
func (b *PahoBroker) Connect(ctx context.Context) error {
	b.mu.Lock()
	if b.closed {
		// Reopening after Close: delivery and retries resume.
		b.closed = false
		b.done = make(chan struct{})
	}
	b.mu.Unlock()
	tok := b.client.Connect()
	wait := time.NewTimer(b.cfg.ConnectTimeout)
	defer wait.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-wait.C:
		b.log.Warnf("[vda5050] broker %s not reachable yet; retrying every %s in the background", b.cfg.URL, b.cfg.ReconnectInterval)
		return nil
	case <-tok.Done():
		if err := tok.Error(); err != nil {
			return fmt.Errorf("vda5050: connecting to broker %s: %w", b.cfg.URL, err)
		}
		return nil
	}
}

// Publish sends a message and waits for paho to finish with it: the local
// write for QoS 0, the PUBACK for QoS 1. It returns ctx.Err() if ctx ends
// first. A ctx without a deadline is bounded by WriteTimeout (QoS 0) or
// WriteTimeout+ConnectTimeout (QoS 1), so a lost PUBACK on a flaky link
// cannot hang the caller.
func (b *PahoBroker) Publish(ctx context.Context, topic string, qos byte, retain bool, payload []byte) error {
	if !b.client.IsConnectionOpen() {
		return fmt.Errorf("vda5050: not connected to broker, dropping publish to %s", topic)
	}
	tok := b.client.Publish(topic, qos, retain, payload)
	var timeout <-chan time.Time
	if _, ok := ctx.Deadline(); !ok {
		limit := b.cfg.WriteTimeout
		if qos > 0 {
			limit += b.cfg.ConnectTimeout
		}
		t := time.NewTimer(limit)
		defer t.Stop()
		timeout = t.C
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timeout:
		return fmt.Errorf("vda5050: publish to %s not completed (qos %d) in time", topic, qos)
	case <-tok.Done():
		if err := tok.Error(); err != nil {
			return fmt.Errorf("vda5050: publishing to %s: %w", topic, err)
		}
		return nil
	}
}

// Subscribe registers a handler for a topic filter. Every handler is
// recorded so it can be reinstated after a reconnect; a second handler for a
// filter already subscribed is added to it without another SUBSCRIBE, unless
// it asks for a higher QoS.
//
// A refused (SUBACK 0x80) or unanswered subscription is returned as an error,
// and retried in the background every ReconnectInterval until it succeeds or
// the filter is unsubscribed.
func (b *PahoBroker) Subscribe(ctx context.Context, filter string, qos byte, h Handler) error {
	if h == nil {
		return errors.New("vda5050: subscribe needs a handler")
	}
	b.mu.Lock()
	s, existing := b.subs[filter]
	if !existing {
		s = &subscription{qos: qos}
		b.subs[filter] = s
	}
	s.handlers = append(s.handlers, h)
	raise := qos > s.qos
	if raise {
		s.qos = qos
	}
	qos = s.qos
	b.mu.Unlock()

	if existing && !raise {
		return nil
	}
	if !b.client.IsConnectionOpen() {
		// Not an error: the OnConnect handler will subscribe once the session
		// comes up, so callers can wire everything before connecting.
		return nil
	}
	b.client.AddRoute(filter, b.route(filter))
	filters := map[string]byte{filter: qos}
	tok := b.client.SubscribeMultiple(filters, nil)
	select {
	case <-ctx.Done():
		// The answer is still coming; check it in the background so a
		// refusal is retried rather than forgotten.
		go func() {
			if err := b.subscribeResult(tok, filters)[filter]; err != nil {
				b.log.Warnf("[vda5050] subscribing to %s failed, retrying: %v", filter, err)
				b.startRetry(filter)
			}
		}()
		return ctx.Err()
	case <-tok.Done():
	}
	if err := b.subscribeResult(tok, filters)[filter]; err != nil {
		b.startRetry(filter)
		return fmt.Errorf("vda5050: subscribing to %s: %w", filter, err)
	}
	return nil
}

// Unsubscribe removes a subscription with all its handlers.
func (b *PahoBroker) Unsubscribe(ctx context.Context, filter string) error {
	b.mu.Lock()
	delete(b.subs, filter)
	b.mu.Unlock()

	if !b.client.IsConnectionOpen() {
		return nil
	}
	tok := b.client.Unsubscribe(filter)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-tok.Done():
		return tok.Error()
	}
}

// Connected reports the session state. IsConnected would also report true
// while ConnectRetry is still trying, so the open connection is checked.
func (b *PahoBroker) Connected() bool { return b.client != nil && b.client.IsConnectionOpen() }

// disconnectGraceMillis is how long Close waits for in-flight writes before
// dropping the connection.
const disconnectGraceMillis = 250

// Close disconnects, allowing a short grace period for in-flight writes. It
// also stops a connect retry still in progress, so it is called even when
// the session is not up. Queued messages not yet delivered are discarded and
// subscription retries stop. Subscriptions stay recorded, so a later Connect
// reinstates them.
func (b *PahoBroker) Close() error {
	b.mu.Lock()
	if !b.closed {
		b.closed = true
		close(b.done)
	}
	b.mu.Unlock()
	b.qmu.Lock()
	for key, q := range b.queues {
		q.items = nil
		if !q.running {
			delete(b.queues, key)
		}
	}
	b.qmu.Unlock()
	if b.client != nil {
		b.client.Disconnect(disconnectGraceMillis)
	}
	return nil
}

func (b *PahoBroker) isClosed() bool {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.closed
}

// resubscribe installs every recorded subscription with one SUBSCRIBE packet
// and retries, filter by filter, those the broker did not grant.
func (b *PahoBroker) resubscribe(c mqtt.Client) {
	b.mu.RLock()
	filters := make(map[string]byte, len(b.subs))
	for f, s := range b.subs {
		filters[f] = s.qos
	}
	b.mu.RUnlock()
	if len(filters) == 0 {
		return
	}
	for f := range filters {
		c.AddRoute(f, b.route(f))
	}
	tok := c.SubscribeMultiple(filters, nil)
	if !tok.WaitTimeout(b.cfg.ConnectTimeout) {
		// No SUBACK within ConnectTimeout: on a slow link it is often lost,
		// and assuming success would leave the topics silently unsubscribed
		// until the next reconnect.
		b.log.Errorf("[vda5050] no SUBACK within %s for %d filters, retrying", b.cfg.ConnectTimeout, len(filters))
		for f := range filters {
			b.startRetry(f)
		}
		return
	}
	failed := b.subscribeResult(tok, filters)
	for f, qos := range filters {
		if err := failed[f]; err != nil {
			b.log.Errorf("[vda5050] re-subscribing to %s failed, retrying: %v", f, err)
			b.startRetry(f)
			continue
		}
		b.log.Debugf("[vda5050] subscribed to %s (qos %d)", f, qos)
	}
}

// subackFailure is the SUBACK return code for a refused subscription.
const subackFailure = 0x80

// subscribeResult waits for a SUBSCRIBE to complete and returns the filters
// the broker did not grant. paho treats a SUBACK as success whatever its
// return codes, so a refusal (0x80, e.g. an ACL denial) is only visible in
// the token's per-filter result.
func (b *PahoBroker) subscribeResult(tok mqtt.Token, filters map[string]byte) map[string]error {
	failed := map[string]error{}
	if !tok.WaitTimeout(b.cfg.ConnectTimeout) {
		for f := range filters {
			failed[f] = fmt.Errorf("no SUBACK within %s", b.cfg.ConnectTimeout)
		}
		return failed
	}
	if err := tok.Error(); err != nil {
		for f := range filters {
			failed[f] = err
		}
		return failed
	}
	st, ok := tok.(interface{ Result() map[string]byte })
	if !ok {
		return failed
	}
	result := st.Result()
	granted := make(map[string]byte, len(result))
	for f, code := range result {
		granted[f] = code
	}
	for f := range filters {
		code, ok := granted[f]
		switch {
		case !ok:
			failed[f] = errors.New("SUBACK carries no return code for this filter")
		case code == subackFailure:
			failed[f] = errors.New("broker refused the subscription (SUBACK 0x80)")
		case code > 2:
			failed[f] = fmt.Errorf("unexpected SUBACK return code 0x%02x", code)
		default:
			b.mu.Lock()
			if s := b.subs[f]; s != nil {
				s.acked = true
			}
			b.mu.Unlock()
		}
	}
	return failed
}

// startRetry starts retrySubscribe for filter unless one is already running.
func (b *PahoBroker) startRetry(filter string) {
	b.mu.Lock()
	if b.closed || b.retrying[filter] {
		b.mu.Unlock()
		return
	}
	b.retrying[filter] = true
	b.mu.Unlock()
	go b.retrySubscribe(filter)
}

// retrySubscribe retries a failed subscription every ReconnectInterval until
// the broker grants it, the filter is unsubscribed, or the broker is closed.
// While the session is down it only waits: the next OnConnect re-subscribes
// everything, and this loop then stops as soon as the filter is acked.
func (b *PahoBroker) retrySubscribe(filter string) {
	defer func() {
		b.mu.Lock()
		delete(b.retrying, filter)
		b.mu.Unlock()
	}()
	b.mu.RLock()
	done := b.done
	b.mu.RUnlock()
	t := time.NewTimer(b.cfg.ReconnectInterval)
	defer t.Stop()
	for {
		select {
		case <-done:
			return
		case <-t.C:
		}
		t.Reset(b.cfg.ReconnectInterval)

		b.mu.RLock()
		s, ok := b.subs[filter]
		var qos byte
		var acked bool
		if ok {
			qos, acked = s.qos, s.acked
		}
		b.mu.RUnlock()
		if !ok || acked {
			return
		}
		if !b.client.IsConnectionOpen() {
			continue
		}
		filters := map[string]byte{filter: qos}
		b.client.AddRoute(filter, b.route(filter))
		if err := b.subscribeResult(b.client.SubscribeMultiple(filters, nil), filters)[filter]; err != nil {
			b.log.Warnf("[vda5050] re-subscribing to %s failed, retrying: %v", filter, err)
			continue
		}
		b.log.Infof("[vda5050] subscribed to %s (qos %d) after retry", filter, qos)
		return
	}
}

// handlers returns the handlers currently registered for filter.
func (b *PahoBroker) handlers(filter string) []Handler {
	b.mu.RLock()
	defer b.mu.RUnlock()
	s := b.subs[filter]
	if s == nil {
		return nil
	}
	return append([]Handler(nil), s.handlers...)
}

// route is the paho callback for one filter. paho calls it in arrival order
// (OrderMatters), and it must not block, so it only queues the message.
func (b *PahoBroker) route(filter string) mqtt.MessageHandler {
	return func(_ mqtt.Client, m mqtt.Message) {
		b.enqueue(filter, Message{Topic: m.Topic(), Payload: m.Payload(), Retained: m.Retained()})
	}
}

// vehicleKey groups the topics of one vehicle: every level but the last.
func vehicleKey(topic string) string {
	if i := strings.LastIndexByte(topic, '/'); i > 0 {
		return topic[:i]
	}
	return topic
}

func lastLevel(topic string) string {
	return topic[strings.LastIndexByte(topic, '/')+1:]
}

const (
	levelVisualization = "visualization"
	levelConnection    = "connection"
)

// enqueue appends a message to its vehicle's queue, making room as described
// on Handler, and starts the vehicle's worker if it is idle.
func (b *PahoBroker) enqueue(filter string, msg Message) {
	if len(msg.Payload) > b.cfg.MaxPayload {
		if ok, n := b.logLimit.allow("oversize"); ok {
			b.log.Warnf("[vda5050] dropping %d-byte message on %s: larger than %d bytes (%d more suppressed)", len(msg.Payload), msg.Topic, b.cfg.MaxPayload, n)
		}
		return
	}
	key := vehicleKey(msg.Topic)

	b.qmu.Lock()
	if b.isClosed() {
		b.qmu.Unlock()
		return
	}
	q := b.queues[key]
	if q == nil {
		q = &vehicleQueue{}
		b.queues[key] = q
	}
	if len(q.items) >= b.cfg.DeliveryQueue {
		i := evictIndex(q.items, msg.Topic)
		if i < 0 {
			b.qmu.Unlock()
			if ok, n := b.logLimit.allow("drop-visualization"); ok {
				b.log.Debugf("[vda5050] delivery queue for %s full, dropping visualization (%d more suppressed)", key, n)
			}
			return
		}
		dropped := q.items[i].msg.Topic
		q.items = append(q.items[:i], q.items[i+1:]...)
		if lastLevel(dropped) == levelVisualization {
			if ok, n := b.logLimit.allow("drop-visualization"); ok {
				b.log.Debugf("[vda5050] delivery queue for %s full, dropping visualization (%d more suppressed)", key, n)
			}
		} else if ok, n := b.logLimit.allow("drop"); ok {
			b.log.Warnf("[vda5050] delivery queue for %s full (%d), dropped oldest message on %s; handlers are too slow (%d more suppressed)", key, b.cfg.DeliveryQueue, dropped, n)
		}
	}
	q.items = append(q.items, delivery{filter: filter, msg: msg})
	start := !q.running
	q.running = true
	b.qmu.Unlock()
	if start {
		go b.drain(key)
	}
}

// evictIndex picks the queued message to drop for an incoming one on topic,
// or -1 to drop the incoming one: the oldest visualization; else nothing if
// the incoming message is a visualization; else the oldest message that is
// not a connection message; else the oldest.
func evictIndex(items []delivery, incoming string) int {
	for i, d := range items {
		if lastLevel(d.msg.Topic) == levelVisualization {
			return i
		}
	}
	if lastLevel(incoming) == levelVisualization {
		return -1
	}
	for i, d := range items {
		if lastLevel(d.msg.Topic) != levelConnection {
			return i
		}
	}
	return 0
}

// drain delivers one vehicle's queue in order and exits when it is empty, so
// a vehicle that goes quiet leaves no goroutine behind.
func (b *PahoBroker) drain(key string) {
	for {
		b.qmu.Lock()
		q := b.queues[key]
		if len(q.items) == 0 || b.isClosed() {
			delete(b.queues, key)
			b.qmu.Unlock()
			return
		}
		d := q.items[0]
		q.items[0] = delivery{}
		q.items = q.items[1:]
		b.qmu.Unlock()

		for _, h := range b.handlers(d.filter) {
			h(d.msg)
		}
	}
}

// logLimiter lets one message per key through every interval and counts the
// rest, so a flood of drops cannot flood the log.
type logLimiter struct {
	every      time.Duration
	mu         sync.Mutex
	last       map[string]time.Time
	suppressed map[string]int
}

func (l *logLimiter) allow(key string) (bool, int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.last == nil {
		l.last, l.suppressed = map[string]time.Time{}, map[string]int{}
	}
	now := time.Now()
	if t, ok := l.last[key]; ok && now.Sub(t) < l.every {
		l.suppressed[key]++
		return false, 0
	}
	n := l.suppressed[key]
	l.last[key], l.suppressed[key] = now, 0
	return true, n
}
