package master

import (
	"context"
	"testing"

	v "github.com/GOAT-Robotics/gtstudio-proto/vda5050"
	"github.com/GOAT-Robotics/gtstudio-proto/vda5050/transport"
)

func TestRetainedStateCannotEnableDispatch(t *testing.T) {
	b := newFakeBroker()
	callbacks := 0
	f := NewFleet(b, Options{OnState: func(*Vehicle, *v.State) { callbacks++ }})
	ctx := context.Background()
	vehicle, err := f.Register(ctx, testID)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Start(ctx); err != nil {
		t.Fatal(err)
	}
	b.deliver("vda5050/v3/KIT/0001/connection", connectionJSON(t, v.ConnectionStateOnline))
	topic := "vda5050/v3/KIT/0001/state"
	for filter, h := range b.subs {
		if topicMatches(filter, topic) {
			h(transport.Message{Topic: topic, Retained: true, Payload: []byte(`{"manufacturer":"KIT","serialNumber":"0001","version":"3.0.0","timestamp":"2024-01-01T00:00:00Z","operatingMode":"AUTOMATIC"}`)})
		}
	}
	if callbacks != 0 || vehicle.State() != nil {
		t.Fatal("retained state reached the live cache")
	}
	if ok, _ := vehicle.Dispatchable(0); ok {
		t.Fatal("retained historical state accepted as fresh and dispatchable")
	}
	b.deliver(topic, stateJSON(t, v.State{OperatingMode: v.OperatingModeAutomatic}))
	if ok, reason := vehicle.Dispatchable(0); !ok || callbacks != 1 {
		t.Fatal(reason)
	}
}

// A retained state must not infer ONLINE for a vehicle that sent no
// connection message.
func TestRetainedStateDoesNotInferOnline(t *testing.T) {
	b := newFakeBroker()
	f := NewFleet(b, Options{})
	ctx := context.Background()
	_, _ = f.Register(ctx, testID)
	_ = f.Start(ctx)
	topic := "vda5050/v3/KIT/0001/state"
	for filter, h := range b.subs {
		if topicMatches(filter, topic) {
			h(transport.Message{Topic: topic, Retained: true, Payload: stateJSON(t, v.State{OperatingMode: v.OperatingModeAutomatic})})
		}
	}
	if got := f.Vehicle(testID).ConnectionState(); got.IsConnected() {
		t.Fatalf("a retained state inferred a connection: %s", got)
	}
}
