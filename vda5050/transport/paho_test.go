package transport

import (
	"context"
	"net"
	"testing"
	"time"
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
