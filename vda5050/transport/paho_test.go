package transport

import (
	"context"
	"errors"
	"net"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
)

// A broker that is down when the service starts must not leave VDA5050 off
// for good: Connect returns, and paho keeps retrying in the background.
func TestConnectToAnUnreachableBrokerKeepsRetrying(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close() // nothing listens here any more

	b := New(Config{
		URL: "tcp://" + addr, ClientID: "test",
		ConnectTimeout: 200 * time.Millisecond, ReconnectInterval: 50 * time.Millisecond,
	}, nil, nil)
	defer b.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := b.Connect(ctx); err != nil {
		t.Fatalf("Connect should not fail while the broker is down: %v", err)
	}
	if b.Connected() {
		t.Fatal("Connected must stay false until the broker answers")
	}
	if err := b.Publish(ctx, "x", 1, false, nil); err == nil {
		t.Fatal("publishing while disconnected must fail fast")
	}
}

// fakeToken is a completed paho token; result, when set, makes it a
// subscribe token carrying per-filter SUBACK return codes.
type fakeToken struct {
	done   chan struct{}
	err    error
	result map[string]byte
}

func completedToken(err error, result map[string]byte) *fakeToken {
	t := &fakeToken{done: make(chan struct{}), err: err, result: result}
	close(t.done)
	return t
}

func (t *fakeToken) Wait() bool { <-t.done; return true }
func (t *fakeToken) WaitTimeout(d time.Duration) bool {
	select {
	case <-t.done:
		return true
	case <-time.After(d):
		return false
	}
}
func (t *fakeToken) Done() <-chan struct{}   { return t.done }
func (t *fakeToken) Error() error            { return t.err }
func (t *fakeToken) Result() map[string]byte { return t.result }
func (t *fakeToken) String() string          { return "fake" }

// fakeClient is a connected paho client whose SUBACK return codes and
// publish tokens are scripted by the test.
type fakeClient struct {
	mqtt.Client

	mu         sync.Mutex
	open       bool
	refuse     map[string]int // filter -> SUBACKs still to refuse
	subscribes [][]string
	routes     map[string]mqtt.MessageHandler
	publish    func() mqtt.Token
}

func newFakeClient() *fakeClient {
	return &fakeClient{open: true, refuse: map[string]int{}, routes: map[string]mqtt.MessageHandler{}}
}

func (c *fakeClient) IsConnectionOpen() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.open }
func (c *fakeClient) AddRoute(topic string, h mqtt.MessageHandler) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.routes[topic] = h
}
func (c *fakeClient) SubscribeMultiple(filters map[string]byte, _ mqtt.MessageHandler) mqtt.Token {
	c.mu.Lock()
	defer c.mu.Unlock()
	result := map[string]byte{}
	var names []string
	for f, qos := range filters {
		names = append(names, f)
		if c.refuse[f] > 0 {
			c.refuse[f]--
			result[f] = 0x80
			continue
		}
		result[f] = qos
	}
	sort.Strings(names)
	c.subscribes = append(c.subscribes, names)
	return completedToken(nil, result)
}
func (c *fakeClient) Unsubscribe(...string) mqtt.Token { return completedToken(nil, nil) }
func (c *fakeClient) Publish(string, byte, bool, any) mqtt.Token {
	return c.publish()
}
func (c *fakeClient) Disconnect(uint) {}

func (c *fakeClient) subscribeCount(filter string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, names := range c.subscribes {
		for _, f := range names {
			if f == filter {
				n++
			}
		}
	}
	return n
}

func (c *fakeClient) deliver(filter, topic, payload string) {
	c.mu.Lock()
	h := c.routes[filter]
	c.mu.Unlock()
	h(c, fakeMessage{topic: topic, payload: []byte(payload)})
}

type fakeMessage struct {
	mqtt.Message
	topic   string
	payload []byte
}

func (m fakeMessage) Topic() string     { return m.topic }
func (m fakeMessage) Payload() []byte   { return m.payload }
func (m fakeMessage) Retained() bool    { return false }
func (m fakeMessage) Duplicate() bool   { return false }
func (m fakeMessage) Qos() byte         { return 0 }
func (m fakeMessage) MessageID() uint16 { return 0 }
func (m fakeMessage) Ack()              {}

func testBroker(c *fakeClient, cfg Config) *PahoBroker {
	if cfg.ReconnectInterval == 0 {
		cfg.ReconnectInterval = 20 * time.Millisecond
	}
	if cfg.ConnectTimeout == 0 {
		cfg.ConnectTimeout = time.Second
	}
	b := newPahoBroker(cfg, nil)
	b.client = c
	return b
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// paho reports a SUBACK as success whatever its return codes; a refused
// filter (0x80, e.g. an ACL denial) must be an error and must be retried.
func TestSubscribeRefusedBySubackIsAnErrorAndRetried(t *testing.T) {
	c := newFakeClient()
	c.refuse["a/+/state"] = 2
	b := testBroker(c, Config{})
	defer b.Close()

	err := b.Subscribe(context.Background(), "a/+/state", 0, func(Message) {})
	if err == nil || !strings.Contains(err.Error(), "0x80") {
		t.Fatalf("a refused SUBACK must be reported, got %v", err)
	}
	waitFor(t, "retry to succeed", func() bool { return c.subscribeCount("a/+/state") == 3 })
	waitFor(t, "retry to stop", func() bool {
		b.mu.RLock()
		defer b.mu.RUnlock()
		return !b.retrying["a/+/state"] && b.subs["a/+/state"].acked
	})
	time.Sleep(60 * time.Millisecond)
	if n := c.subscribeCount("a/+/state"); n != 3 {
		t.Fatalf("an acked filter must not be subscribed again, got %d SUBSCRIBEs", n)
	}
}

// Reconnecting re-subscribes everything in one packet; only the refused
// filters are retried, each by a single goroutine however often it fails.
func TestResubscribeUsesOnePacketAndRetriesRefusedFiltersOnce(t *testing.T) {
	c := newFakeClient()
	c.open = false
	b := testBroker(c, Config{})
	defer b.Close()
	for _, f := range []string{"x/1/state", "x/2/state", "x/3/state"} {
		if err := b.Subscribe(context.Background(), f, 0, func(Message) {}); err != nil {
			t.Fatal(err)
		}
	}
	c.mu.Lock()
	c.open = true
	c.refuse["x/2/state"] = 1000
	c.mu.Unlock()

	b.resubscribe(c)
	b.resubscribe(c) // a second OnConnect must not start a second retry loop
	if len(c.subscribes) != 2 || len(c.subscribes[0]) != 3 {
		t.Fatalf("want one SUBSCRIBE with every filter per connect, got %v", c.subscribes)
	}
	b.mu.RLock()
	retrying := len(b.retrying)
	b.mu.RUnlock()
	if retrying != 1 {
		t.Fatalf("want exactly one retry loop, got %d", retrying)
	}
	if err := b.Unsubscribe(context.Background(), "x/2/state"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "retry to stop after unsubscribe", func() bool {
		b.mu.RLock()
		defer b.mu.RUnlock()
		return len(b.retrying) == 0
	})
}

// Two subscribers to one filter both receive its messages; the second does
// not replace the first.
func TestSecondSubscriberToAFilterIsAdded(t *testing.T) {
	c := newFakeClient()
	b := testBroker(c, Config{})
	defer b.Close()
	var mu sync.Mutex
	got := map[string]int{}
	for _, name := range []string{"one", "two"} {
		name := name
		if err := b.Subscribe(context.Background(), "v/+/+/state", 0, func(Message) {
			mu.Lock()
			got[name]++
			mu.Unlock()
		}); err != nil {
			t.Fatal(err)
		}
	}
	if n := c.subscribeCount("v/+/+/state"); n != 1 {
		t.Fatalf("a second handler at the same QoS needs no SUBSCRIBE, got %d", n)
	}
	c.deliver("v/+/+/state", "v/m/s/state", "{}")
	waitFor(t, "both handlers", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return got["one"] == 1 && got["two"] == 1
	})
}

// Messages of one vehicle reach the handler in arrival order even when the
// handler is slow, and a full queue sheds visualization before state.
func TestDeliveryIsOrderedPerVehicleAndBounded(t *testing.T) {
	c := newFakeClient()
	b := testBroker(c, Config{DeliveryQueue: 4})
	defer b.Close()

	release := make(chan struct{})
	var mu sync.Mutex
	var got []string
	if err := b.Subscribe(context.Background(), "v/m/s/+", 0, func(m Message) {
		<-release
		mu.Lock()
		got = append(got, string(m.Payload))
		mu.Unlock()
	}); err != nil {
		t.Fatal(err)
	}
	// The first message is taken by the worker and blocks there; the next
	// four fill the queue.
	c.deliver("v/m/s/+", "v/m/s/state", "s1")
	waitFor(t, "worker to pick up s1", func() bool {
		b.qmu.Lock()
		defer b.qmu.Unlock()
		return len(b.queues["v/m/s"].items) == 0
	})
	c.deliver("v/m/s/+", "v/m/s/visualization", "v1")
	c.deliver("v/m/s/+", "v/m/s/connection", "c1")
	c.deliver("v/m/s/+", "v/m/s/state", "s2")
	c.deliver("v/m/s/+", "v/m/s/visualization", "v2")
	// Full: s3 evicts the oldest visualization (v1), and v3 evicts the
	// next one (v2). Connection and state are never displaced by them.
	c.deliver("v/m/s/+", "v/m/s/state", "s3")
	c.deliver("v/m/s/+", "v/m/s/visualization", "v3")
	close(release)

	waitFor(t, "queue to drain", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(got) >= 5
	})
	time.Sleep(20 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	want := []string{"s1", "c1", "s2", "s3", "v3"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("delivery order %v, want %v", got, want)
	}
	b.qmu.Lock()
	defer b.qmu.Unlock()
	if len(b.queues) != 0 {
		t.Fatalf("an idle vehicle must leave no queue behind: %v", b.queues)
	}
}

func TestOversizedMessagesAreDropped(t *testing.T) {
	c := newFakeClient()
	b := testBroker(c, Config{MaxPayload: 8})
	defer b.Close()
	got := make(chan string, 2)
	if err := b.Subscribe(context.Background(), "v/m/s/state", 0, func(m Message) { got <- string(m.Payload) }); err != nil {
		t.Fatal(err)
	}
	c.deliver("v/m/s/state", "v/m/s/state", "0123456789")
	c.deliver("v/m/s/state", "v/m/s/state", "small")
	if p := <-got; p != "small" {
		t.Fatalf("got %q, the oversized message must be dropped", p)
	}
}

// Publish waits for paho for every QoS, reports its error, and honours ctx;
// without a ctx deadline it is bounded by WriteTimeout.
func TestPublishWaitsForTheTokenAndHonoursContext(t *testing.T) {
	c := newFakeClient()
	b := testBroker(c, Config{WriteTimeout: 30 * time.Millisecond, ConnectTimeout: 30 * time.Millisecond})
	defer b.Close()

	c.publish = func() mqtt.Token { return completedToken(errors.New("write failed"), nil) }
	if err := b.Publish(context.Background(), "t", 0, false, nil); err == nil || !strings.Contains(err.Error(), "write failed") {
		t.Fatalf("a QoS 0 write error must be returned, got %v", err)
	}

	never := func() mqtt.Token { return &fakeToken{done: make(chan struct{})} }
	c.publish = never
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := b.Publish(ctx, "t", 1, false, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("a cancelled ctx must return ctx.Err(), got %v", err)
	}
	start := time.Now()
	if err := b.Publish(context.Background(), "t", 1, false, nil); err == nil {
		t.Fatal("a publish paho never completes must time out")
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("publish without a ctx deadline took %s", d)
	}
}

func TestEvictIndexKeepsConnectionAndStateOverVisualization(t *testing.T) {
	q := func(levels ...string) []delivery {
		out := make([]delivery, len(levels))
		for i, l := range levels {
			out[i] = delivery{msg: Message{Topic: "v/m/s/" + l}}
		}
		return out
	}
	for _, tc := range []struct {
		queue    []delivery
		incoming string
		want     int
	}{
		{q("state", "visualization", "visualization"), "v/m/s/state", 1},
		{q("connection", "state", "state"), "v/m/s/visualization", -1},
		{q("connection", "state", "state"), "v/m/s/state", 1},
		{q("connection", "connection"), "v/m/s/connection", 0},
	} {
		if got := evictIndex(tc.queue, tc.incoming); got != tc.want {
			t.Errorf("evictIndex(%v, %s) = %d, want %d", tc.queue, tc.incoming, got, tc.want)
		}
	}
}
