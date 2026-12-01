package master

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/GOAT-Robotics/gtstudio-proto/vda5050"
)

// A vehicle's own message format can be added after the fleet started; the
// vehicle is then subscribed on that format's topics, and adding the same
// format again changes nothing.
func TestAddAdapterAtRuntime(t *testing.T) {
	b := newFakeBroker()
	ctx := context.Background()
	f := NewFleet(b, Options{Adapters: []vda5050.WireAdapter{vda5050.NewV3WireAdapter("")}})
	_ = f.Start(ctx)

	custom := vda5050.NewV2WireAdapter(vda5050.V2WireOptions{Name: "format-a", VersionLevel: "v2.0.0",
		TopicAliases: map[vda5050.Topic]string{vda5050.TopicConnection: "connect"}})
	if _, err := f.RegisterProtocol(ctx, testID, "format-a", "2.0.0"); err == nil {
		t.Fatal("an unknown format must be refused before it is added")
	}
	if err := f.AddAdapter(ctx, custom); err != nil {
		t.Fatal(err)
	}
	if err := f.AddAdapter(ctx, vda5050.NewV2WireAdapter(vda5050.V2WireOptions{Name: "format-a"})); err != nil {
		t.Fatal(err)
	}
	if got := len(f.adapterList()); got != 2 {
		t.Fatalf("adding a known format again must be a no-op, have %d adapters", got)
	}
	if _, err := f.RegisterProtocol(ctx, testID, "format-a", "2.0.0"); err != nil {
		t.Fatal(err)
	}
	b.mu.Lock()
	_, state := b.subs["uagv/v2.0.0/KIT/0001/state"]
	_, conn := b.subs["uagv/v2.0.0/KIT/0001/connect"]
	b.mu.Unlock()
	if !state || !conn {
		t.Fatalf("vehicle not subscribed on its own format's topics: %v", b.subs)
	}
}

func v2StatePayload(t *testing.T) []byte {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{
		"headerId": 1, "timestamp": vda5050.Timestamp(time.Now()), "version": "2.0.0",
		"manufacturer": testID.Manufacturer, "serialNumber": testID.SerialNumber,
		"orderId": "", "orderUpdateId": 0, "lastNodeId": "", "lastNodeSequenceId": 0,
		"nodeStates": []any{}, "edgeStates": []any{}, "driving": false, "actionStates": []any{},
		"operatingMode": "AUTOMATIC", "errors": []any{}, "information": []any{},
		"batteryState": map[string]any{"batteryCharge": 50, "charging": false},
		"safetyState":  map[string]any{"eStop": "NONE", "fieldViolation": false},
	})
	return raw
}

// A vehicle that never sent a connection message but publishes live state is
// online; one that reported its connection is left to that report.
func TestLiveStateMarksOnlineOnlyWithoutConnectionMessage(t *testing.T) {
	b := newFakeBroker()
	ctx := context.Background()
	v2 := vda5050.NewV2WireAdapter(vda5050.V2WireOptions{})
	f := NewFleet(b, Options{Adapters: []vda5050.WireAdapter{v2}})
	_ = f.Start(ctx)
	if _, err := f.RegisterProtocol(ctx, testID, v2.Name(), "2.0.0"); err != nil {
		t.Fatal(err)
	}
	b.deliver("uagv/v2/KIT/0001/state", v2StatePayload(t))
	if got := f.Vehicle(testID).ConnectionState(); got != vda5050.ConnectionStateOnline {
		t.Fatalf("live state without any connection message must count as ONLINE, got %s", got)
	}

	other := vda5050.Identity{Manufacturer: "KIT", SerialNumber: "0002"}
	if _, err := f.RegisterProtocol(ctx, other, v2.Name(), "2.0.0"); err != nil {
		t.Fatal(err)
	}
	conn, _ := json.Marshal(map[string]any{"headerId": 1, "timestamp": vda5050.Timestamp(time.Now()),
		"version": "2.0.0", "manufacturer": "KIT", "serialNumber": "0002", "connectionState": "CONNECTIONBROKEN"})
	b.deliver("uagv/v2/KIT/0002/connection", conn)
	state := v2StatePayload(t)
	var m map[string]any
	_ = json.Unmarshal(state, &m)
	m["serialNumber"] = "0002"
	state, _ = json.Marshal(m)
	b.deliver("uagv/v2/KIT/0002/state", state)
	if got := f.Vehicle(other).ConnectionState(); got != vda5050.ConnectionStateConnectionBroken {
		t.Fatalf("a reported connection state must not be overridden by state, got %s", got)
	}
}
