package master

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GOAT-Robotics/gtstudio-proto/vda5050"
	"github.com/GOAT-Robotics/gtstudio-proto/vda5050/transport"
)

// fakeBroker is an in-memory MQTT stand-in. It records what the fleet control
// published and lets a test feed messages back as if a vehicle had sent them,
// so the whole master-control loop can be exercised without a broker.
type fakeBroker struct {
	mu        sync.Mutex
	published []publication
	subs      map[string]transport.Handler
	connected bool
	// subscribeCalls and unsubscribed record what the fleet asked for.
	subscribeCalls int
	unsubscribed   []string
}

type publication struct {
	Topic   string
	QoS     byte
	Retain  bool
	Payload []byte
}

func newFakeBroker() *fakeBroker {
	return &fakeBroker{subs: map[string]transport.Handler{}}
}

func (b *fakeBroker) Connect(context.Context) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.connected = true
	return nil
}

func (b *fakeBroker) Publish(_ context.Context, topic string, qos byte, retain bool, payload []byte) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.published = append(b.published, publication{topic, qos, retain, append([]byte(nil), payload...)})
	return nil
}

func (b *fakeBroker) Subscribe(_ context.Context, filter string, _ byte, h transport.Handler) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.subs[filter] = h
	b.subscribeCalls++
	return nil
}

func (b *fakeBroker) Unsubscribe(_ context.Context, filter string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.subs, filter)
	b.unsubscribed = append(b.unsubscribed, filter)
	return nil
}

func (b *fakeBroker) Connected() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.connected
}

func (b *fakeBroker) Close() error { return nil }

// deliver routes a message to every handler whose filter matches, applying
// MQTT '+' single-level wildcard semantics.
func (b *fakeBroker) deliver(topic string, payload []byte) {
	b.mu.Lock()
	handlers := make([]transport.Handler, 0, len(b.subs))
	for filter, h := range b.subs {
		if topicMatches(filter, topic) {
			handlers = append(handlers, h)
		}
	}
	b.mu.Unlock()
	for _, h := range handlers {
		h(transport.Message{Topic: topic, Payload: payload})
	}
}

func topicMatches(filter, topic string) bool {
	f, t := strings.Split(filter, "/"), strings.Split(topic, "/")
	if len(f) != len(t) {
		return false
	}
	for i := range f {
		if f[i] != "+" && f[i] != t[i] {
			return false
		}
	}
	return true
}

func (b *fakeBroker) sent() []publication {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]publication(nil), b.published...)
}

func TestV2AdapterRunsBehindCanonicalFleet(t *testing.T) {
	b := newFakeBroker()
	adapter := vda5050.NewV2WireAdapter(vda5050.V2WireOptions{
		Name: "custom-v2", VersionLevel: "v2.0.0", DefaultVersion: "2.0.0",
		TopicAliases:        map[vda5050.Topic]string{vda5050.TopicConnection: "connect"},
		HeaderVersionPrefix: "v", NumericConnectionState: map[int]vda5050.ConnectionState{2: vda5050.ConnectionStateOnline},
	})
	// ValidateOutgoing as the backend runs it: the dialect's order must pass
	// the official VDA 2.0.0 schema.
	f := NewFleet(b, Options{Adapters: []vda5050.WireAdapter{vda5050.NewV3WireAdapter(""), adapter}, ValidateOutgoing: true})
	ctx := context.Background()
	id := vda5050.Identity{Manufacturer: "ACME", SerialNumber: "R-001"}
	if _, err := f.RegisterProtocol(ctx, id, adapter.Name(), "2.0.0"); err != nil {
		t.Fatal(err)
	}
	if err := f.Start(ctx); err != nil {
		t.Fatal(err)
	}

	b.deliver("uagv/v2.0.0/ACME/R-001/state", []byte(`{"actionStates":[],"agvPosition":{"mapId":"L1","positionInitialized":true,"theta":0,"x":1,"y":2},"batteryState":{"batteryCharge":75,"charging":false},"driving":false,"edgeStates":[],"errors":[],"headerId":1,"lastNodeId":"","lastNodeSequenceId":0,"nodeStates":[],"operatingMode":"AUTOMATIC","orderId":"","orderUpdateId":0,"safetyState":{"eStop":"NONE","fieldViolation":false},"timestamp":"2026-09-16T00:00:00Z","version":"v2.0.0"}`))
	v := f.Vehicle(id)
	if v.State() == nil {
		t.Fatal("VDA 2 state did not reach canonical fleet")
	}
	if got, _ := v.BatteryCharge(); got != 75 {
		t.Fatalf("battery=%v", got)
	}

	order := &vda5050.Order{HeaderID: 2, Timestamp: vda5050.Now(), Version: vda5050.ProtocolVersion,
		Manufacturer: id.Manufacturer, SerialNumber: id.SerialNumber, OrderID: "o1",
		Nodes: []vda5050.Node{{NodeID: "n1", Actions: []vda5050.Action{}}}, Edges: []vda5050.Edge{}}
	if err := f.SendOrder(ctx, id, order); err != nil {
		t.Fatal(err)
	}
	sent := b.sent()
	if len(sent) != 1 || sent[0].Topic != "uagv/v2.0.0/ACME/R-001/order" {
		t.Fatalf("unexpected VDA 2 publish: %+v", sent)
	}
}

// A VDA 2 vehicle reports cancelOrder in actionStates. The backend waits for it
// in instantActionStates, so a cancellation would otherwise never complete.
func TestV2CancelOrderIsReportedAsInstantAction(t *testing.T) {
	b := newFakeBroker()
	f := NewFleet(b, Options{Adapters: vda5050.DefaultWireAdapters("")})
	ctx := context.Background()
	id := vda5050.Identity{Manufacturer: "KIT", SerialNumber: "7"}
	if _, err := f.RegisterProtocol(ctx, id, "vda5050-v2", "2.1.0"); err != nil {
		t.Fatal(err)
	}
	if err := f.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := f.SendInstantActions(ctx, id, vda5050.CancelOrder("o1")); err != nil {
		t.Fatal(err)
	}
	sent := b.sent()
	if len(sent) != 1 || sent[0].Topic != "uagv/v2/KIT/7/instantActions" {
		t.Fatalf("unexpected VDA 2 publish: %+v", sent)
	}
	var wire struct {
		Actions []struct {
			ActionID   string `json:"actionId"`
			ActionType string `json:"actionType"`
		} `json:"actions"`
	}
	if err := json.Unmarshal(sent[0].Payload, &wire); err != nil {
		t.Fatal(err)
	}
	if len(wire.Actions) != 1 || wire.Actions[0].ActionType != vda5050.ActionCancelOrder {
		t.Fatalf("unexpected instant actions: %s", sent[0].Payload)
	}
	cancelID := wire.Actions[0].ActionID

	b.deliver("uagv/v2/KIT/7/state", []byte(`{"headerId":1,"timestamp":"2026-09-16T00:00:00Z","version":"2.1.0","manufacturer":"KIT","serialNumber":"7","orderId":"o1","orderUpdateId":0,"lastNodeId":"n1","lastNodeSequenceId":0,"nodeStates":[],"edgeStates":[],"driving":false,"operatingMode":"AUTOMATIC","errors":[],"batteryState":{"batteryCharge":75,"charging":false},"safetyState":{"eStop":"NONE","fieldViolation":false},"actionStates":[{"actionId":"`+cancelID+`","actionType":"cancelOrder","actionStatus":"FINISHED"}]}`))
	st := f.Vehicle(id).State()
	if st == nil || len(st.InstantActionStates) != 1 || st.InstantActionStates[0].ActionID != cancelID ||
		st.InstantActionStates[0].ActionStatus != vda5050.ActionStatusFinished {
		t.Fatalf("cancelOrder not reported as an instant action: %+v", st)
	}
	if len(st.ActionStates) != 0 {
		t.Fatalf("cancelOrder left in order action states: %+v", st.ActionStates)
	}
}

// ---------------------------------------------------------------------------

var testID = vda5050.Identity{Manufacturer: "KIT", SerialNumber: "0001"}

func stateJSON(t *testing.T, s vda5050.State) []byte {
	t.Helper()
	s.Version = vda5050.ProtocolVersion
	s.Manufacturer, s.SerialNumber = testID.Manufacturer, testID.SerialNumber
	s.Timestamp = vda5050.Now()
	if s.NodeStates == nil {
		s.NodeStates = []vda5050.NodeState{}
	}
	if s.EdgeStates == nil {
		s.EdgeStates = []vda5050.EdgeState{}
	}
	if s.ActionStates == nil {
		s.ActionStates = []vda5050.ActionState{}
	}
	if s.InstantActionStates == nil {
		s.InstantActionStates = []vda5050.ActionState{}
	}
	if s.Errors == nil {
		s.Errors = []vda5050.Error{}
	}
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatalf("marshal state: %v", err)
	}
	return raw
}

func TestStateIsIngestedAndSurfaced(t *testing.T) {
	b := newFakeBroker()
	f := NewFleet(b, Options{})
	ctx := context.Background()

	if _, err := f.Register(ctx, testID); err != nil {
		t.Fatalf("Register: %v", err)
	}
	if err := f.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}

	b.deliver("vda5050/v3/KIT/0001/state", stateJSON(t, vda5050.State{
		OperatingMode: vda5050.OperatingModeAutomatic,
		Driving:       true,
		PowerSupply:   vda5050.PowerSupply{StateOfCharge: 82.5},
		MobileRobotPosition: &vda5050.MobileRobotPosition{
			X: 3.5, Y: -1.25, Theta: 1.57, MapID: "level_1", Localized: true,
		},
	}))

	v := f.Vehicle(testID)
	if v == nil {
		t.Fatal("vehicle should be registered")
	}
	if v.State() == nil {
		t.Fatal("state should have been ingested")
	}
	if soc, ok := v.BatteryCharge(); !ok || soc != 82.5 {
		t.Errorf("battery = %v (ok=%v), want 82.5", soc, ok)
	}
	x, y, _, mapID, ok := v.Position()
	if !ok || x != 3.5 || y != -1.25 || mapID != "level_1" {
		t.Errorf("position = (%v,%v,%q) ok=%v", x, y, mapID, ok)
	}
	if !v.Driving() {
		t.Error("vehicle should report driving")
	}
}

func TestUnlocalisedPositionIsNotReported(t *testing.T) {
	// A vehicle that is not localised is publishing a pose it does not trust.
	// Passing it on would let the traffic layer reserve lanes around a
	// position the vehicle is not at.
	b := newFakeBroker()
	f := NewFleet(b, Options{})
	ctx := context.Background()
	_, _ = f.Register(ctx, testID)
	_ = f.Start(ctx)

	b.deliver("vda5050/v3/KIT/0001/state", stateJSON(t, vda5050.State{
		OperatingMode:       vda5050.OperatingModeAutomatic,
		MobileRobotPosition: &vda5050.MobileRobotPosition{X: 9, Y: 9, MapID: "level_1", Localized: false},
	}))

	if _, _, _, _, ok := f.Vehicle(testID).Position(); ok {
		t.Error("an unlocalised position must not be reported as usable")
	}
}

func TestDispatchableGuards(t *testing.T) {
	b := newFakeBroker()
	f := NewFleet(b, Options{})
	ctx := context.Background()
	_, _ = f.Register(ctx, testID)
	_ = f.Start(ctx)
	v := f.Vehicle(testID)

	// safe is what a healthy, conformant vehicle reports.
	safe := vda5050.SafetyState{ActiveEmergencyStop: vda5050.ActiveEmergencyStopNone}

	cases := []struct {
		name  string
		state vda5050.State
		want  bool
	}{
		{"automatic and healthy", vda5050.State{
			OperatingMode: vda5050.OperatingModeAutomatic, SafetyState: safe,
		}, true},
		{"manual mode", vda5050.State{
			OperatingMode: vda5050.OperatingModeManual, SafetyState: safe,
		}, false},
		{"service mode", vda5050.State{
			OperatingMode: vda5050.OperatingModeService, SafetyState: safe,
		}, false},
		{"paused", vda5050.State{
			OperatingMode: vda5050.OperatingModeAutomatic, SafetyState: safe, Paused: vda5050.Bool(true),
		}, false},
		{"emergency stop", vda5050.State{
			OperatingMode: vda5050.OperatingModeAutomatic,
			SafetyState:   vda5050.SafetyState{ActiveEmergencyStop: vda5050.ActiveEmergencyStopManual},
		}, false},
		{"remote emergency stop", vda5050.State{
			OperatingMode: vda5050.OperatingModeAutomatic,
			SafetyState:   vda5050.SafetyState{ActiveEmergencyStop: vda5050.ActiveEmergencyStopRemote},
		}, false},
		{"protective field violated", vda5050.State{
			OperatingMode: vda5050.OperatingModeAutomatic,
			SafetyState:   vda5050.SafetyState{ActiveEmergencyStop: vda5050.ActiveEmergencyStopNone, FieldViolation: true},
		}, false},
		{"fatal error", vda5050.State{
			OperatingMode: vda5050.OperatingModeAutomatic, SafetyState: safe,
			Errors: []vda5050.Error{{ErrorType: "motorFault", ErrorLevel: vda5050.ErrorLevelFatal}},
		}, false},
		{"critical error", vda5050.State{
			OperatingMode: vda5050.OperatingModeAutomatic, SafetyState: safe,
			Errors: []vda5050.Error{{ErrorType: "lidarBlind", ErrorLevel: vda5050.ErrorLevelCritical}},
		}, false},
		// WARNING and URGENT are informational: 3.0.0 introduced URGENT
		// precisely so that "needs attention soon" is distinguishable from
		// "stop using this vehicle".
		{"warning error", vda5050.State{
			OperatingMode: vda5050.OperatingModeAutomatic, SafetyState: safe,
			Errors: []vda5050.Error{{ErrorType: "lowInk", ErrorLevel: vda5050.ErrorLevelWarning}},
		}, true},
		{"urgent error", vda5050.State{
			OperatingMode: vda5050.OperatingModeAutomatic, SafetyState: safe,
			Errors: []vda5050.Error{{ErrorType: "batteryAging", ErrorLevel: vda5050.ErrorLevelUrgent}},
		}, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b.deliver("vda5050/v3/KIT/0001/connection", connectionJSON(t, vda5050.ConnectionStateOnline))
			b.deliver("vda5050/v3/KIT/0001/state", stateJSON(t, tc.state))
			got, reason := v.Dispatchable(time.Minute)
			if got != tc.want {
				t.Errorf("Dispatchable = %v (%s), want %v", got, reason, tc.want)
			}
		})
	}
}

func connectionJSON(t *testing.T, s vda5050.ConnectionState) []byte {
	t.Helper()
	raw, err := json.Marshal(vda5050.Connection{
		HeaderID: 1, Timestamp: vda5050.Now(), Version: vda5050.ProtocolVersion,
		Manufacturer: testID.Manufacturer, SerialNumber: testID.SerialNumber,
		ConnectionState: s,
	})
	if err != nil {
		t.Fatalf("marshal connection: %v", err)
	}
	return raw
}

func TestSendOrderPublishesToTheRightTopicAtTheRightQoS(t *testing.T) {
	b := newFakeBroker()
	f := NewFleet(b, Options{ValidateOutgoing: true})
	ctx := context.Background()
	v, _ := f.Register(ctx, testID)
	_ = f.Start(ctx)

	r := vda5050.Route{Nodes: []vda5050.RouteNode{
		{NodeID: "a", Position: &vda5050.NodePosition{X: 0, Y: 0, MapID: "level_1"}},
		{NodeID: "b", Position: &vda5050.NodePosition{X: 5, Y: 0, MapID: "level_1"}},
	}, Edges: []vda5050.RouteEdge{{EdgeID: "e1"}}}

	order, err := v.Orders.Start(r, 1)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := f.SendOrder(ctx, testID, order); err != nil {
		t.Fatalf("SendOrder: %v", err)
	}

	sent := b.sent()
	if len(sent) != 1 {
		t.Fatalf("want exactly 1 publication, got %d", len(sent))
	}
	p := sent[0]
	if p.Topic != "vda5050/v3/KIT/0001/order" {
		t.Errorf("topic = %q", p.Topic)
	}
	if p.QoS != 0 {
		t.Errorf("order must go out at QoS 0, got %d", p.QoS)
	}
	if p.Retain {
		t.Error("orders must not be retained: a reconnecting vehicle would replay a stale order")
	}
	if err := vda5050.ValidateRaw(vda5050.TopicOrder, p.Payload); err != nil {
		t.Errorf("published order does not conform: %v", err)
	}
}

func TestPublishToAnUnknownVehicleIsRejected(t *testing.T) {
	b := newFakeBroker()
	f := NewFleet(b, Options{})
	ctx := context.Background()
	_ = f.Start(ctx)

	err := f.SendInstantActions(ctx, testID, vda5050.StartPause())
	if err == nil {
		t.Fatal("want an error when publishing to an unregistered vehicle")
	}
}

func TestRequestsAreAnsweredOnTheResponsesTopic(t *testing.T) {
	b := newFakeBroker()
	expiry := time.Now().Add(30 * time.Second)
	f := NewFleet(b, Options{
		OnEdgeRequest: func(*Vehicle, vda5050.EdgeRequest) Decision { return Grant(expiry) },
		OnZoneRequest: func(*Vehicle, vda5050.ZoneRequest) Decision { return Reject() },
	})
	ctx := context.Background()
	_, _ = f.Register(ctx, testID)
	_ = f.Start(ctx)

	b.deliver("vda5050/v3/KIT/0001/state", stateJSON(t, vda5050.State{
		OperatingMode: vda5050.OperatingModeAutomatic,
		EdgeRequests: []vda5050.EdgeRequest{{
			RequestID: "edge-1", RequestType: vda5050.EdgeRequestRequestTypeCorridor,
			EdgeID: "e1", SequenceID: 1, RequestStatus: vda5050.RequestStatusRequested,
		}},
		ZoneRequests: []vda5050.ZoneRequest{
			{
				RequestID: "zone-1", RequestType: vda5050.RequestTypeAccess,
				ZoneID: "z1", ZoneSetID: "zs1", RequestStatus: vda5050.RequestStatusRequested,
			},
			{
				// Already decided. Answering it again would churn the
				// vehicle's state for no reason, so it must be skipped.
				RequestID: "zone-2", RequestType: vda5050.RequestTypeAccess,
				ZoneID: "z2", ZoneSetID: "zs1", RequestStatus: vda5050.RequestStatusGranted,
			},
		},
	}))

	sent := b.sent()
	if len(sent) != 1 {
		t.Fatalf("want one responses publication, got %d", len(sent))
	}
	if sent[0].Topic != "vda5050/v3/KIT/0001/responses" {
		t.Errorf("topic = %q", sent[0].Topic)
	}

	var msg vda5050.Responses
	if err := json.Unmarshal(sent[0].Payload, &msg); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(msg.Responses) != 2 {
		t.Fatalf("want 2 responses, got %d", len(msg.Responses))
	}
	byID := map[string]vda5050.Response{}
	for _, r := range msg.Responses {
		byID[r.RequestID] = r
	}
	if got := byID["edge-1"]; got.GrantType != vda5050.GrantTypeGranted || got.LeaseExpiry == nil {
		t.Errorf("edge request should be granted with a lease, got %+v", got)
	}
	if got := byID["zone-1"]; got.GrantType != vda5050.GrantTypeRejected {
		t.Errorf("zone request should be rejected, got %+v", got)
	}
	if got := byID["zone-1"]; got.LeaseExpiry != nil {
		t.Error("a lease is only meaningful on a grant")
	}
	if _, answered := byID["zone-2"]; answered {
		t.Error("a request that is no longer REQUESTED must not be answered again")
	}
	if err := vda5050.ValidateRaw(vda5050.TopicResponses, sent[0].Payload); err != nil {
		t.Errorf("responses message does not conform: %v", err)
	}
}

func TestConnectionStateTransitions(t *testing.T) {
	b := newFakeBroker()
	var seen []vda5050.ConnectionState
	var mu sync.Mutex
	f := NewFleet(b, Options{
		OnConnection: func(_ *Vehicle, s vda5050.ConnectionState) {
			mu.Lock()
			seen = append(seen, s)
			mu.Unlock()
		},
	})
	ctx := context.Background()
	_, _ = f.Register(ctx, testID)
	_ = f.Start(ctx)

	for _, s := range []vda5050.ConnectionState{
		vda5050.ConnectionStateOnline,
		vda5050.ConnectionStateConnectionBroken,
		vda5050.ConnectionStateOnline,
		vda5050.ConnectionStateOffline,
	} {
		b.deliver("vda5050/v3/KIT/0001/connection", connectionJSON(t, s))
	}

	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 4 {
		t.Fatalf("want 4 connection callbacks, got %d", len(seen))
	}
	if f.Vehicle(testID).ConnectionState() != vda5050.ConnectionStateOffline {
		t.Error("the vehicle should end up OFFLINE")
	}
}

func TestForeignTrafficIsIgnored(t *testing.T) {
	// Discovery on a shared broker must not adopt messages from another
	// system, or a vehicle belonging to someone else joins the fleet.
	b := newFakeBroker()
	f := NewFleet(b, Options{Discover: true})
	ctx := context.Background()
	if err := f.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}

	b.deliver("someothersystem/telemetry/robot1", []byte(`{"x":1}`))
	if n := len(f.Vehicles()); n != 0 {
		t.Errorf("no vehicle should have been created from foreign traffic, got %d", n)
	}

	b.deliver("vda5050/v3/ACME/9/state", stateJSON(t, vda5050.State{OperatingMode: vda5050.OperatingModeAutomatic}))
	if n := len(f.Vehicles()); n != 1 {
		t.Errorf("discovery should have adopted the VDA5050 vehicle, got %d", n)
	}
}

func TestDisabledFleetIsInert(t *testing.T) {
	// The path a deployment with no MQTT broker takes: everything must be
	// callable and do nothing, so herdIQ needs no conditional wiring.
	f := NewFleet(transport.Disabled{}, Options{})
	if f.Enabled() {
		t.Fatal("a fleet over a disabled broker must report itself disabled")
	}
	if err := f.Start(context.Background()); err != nil {
		t.Errorf("Start on a disabled fleet should be a silent no-op, got %v", err)
	}
	if n := len(f.Vehicles()); n != 0 {
		t.Errorf("want no vehicles, got %d", n)
	}
	if err := f.Stop(); err != nil {
		t.Errorf("Stop: %v", err)
	}
}

// The transport delivers concurrently, so a state overtaken in transit can
// arrive after a newer one. It must not overwrite it, but a vehicle that
// restarted its counter must still be heard.
func TestOutOfOrderStateIsDropped(t *testing.T) {
	b := newFakeBroker()
	f := NewFleet(b, Options{})
	ctx := context.Background()
	_, _ = f.Register(ctx, testID)
	_ = f.Start(ctx)
	topic := "vda5050/v3/KIT/0001/state"
	base := time.Now()
	send := func(header uint32, at time.Time, soc float64) {
		s := vda5050.State{HeaderID: header, PowerSupply: vda5050.PowerSupply{StateOfCharge: soc}}
		raw := stateJSON(t, s)
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		m["timestamp"] = vda5050.Timestamp(at)
		raw, _ = json.Marshal(m)
		b.deliver(topic, raw)
	}
	soc := func() float64 { v, _ := f.Vehicle(testID).BatteryCharge(); return v }

	send(100, base, 50)
	send(99, base.Add(-time.Second), 40) // late
	if got := soc(); got != 50 {
		t.Fatalf("a late state overwrote a newer one: soc=%v", got)
	}
	send(101, base.Add(time.Second), 51)
	if got := soc(); got != 51 {
		t.Fatalf("a newer state was dropped: soc=%v", got)
	}
	send(40, base.Add(2*time.Second), 70) // restart: lower headerId, later timestamp
	if got := soc(); got != 70 {
		t.Fatalf("a restarted vehicle with a later timestamp was dropped: soc=%v", got)
	}
	b.deliver("vda5050/v3/KIT/0001/connection", connectionJSON(t, vda5050.ConnectionStateOffline))
	b.deliver("vda5050/v3/KIT/0001/connection", connectionJSON(t, vda5050.ConnectionStateOnline))
	send(0, base.Add(-time.Hour), 60) // restart with its clock behind
	if got := soc(); got != 60 {
		t.Fatalf("a restarted counter near zero was dropped: soc=%v", got)
	}
}

func TestOutOfOrderConnectionIsDropped(t *testing.T) {
	b := newFakeBroker()
	f := NewFleet(b, Options{})
	ctx := context.Background()
	_, _ = f.Register(ctx, testID)
	_ = f.Start(ctx)
	send := func(header uint32, at time.Time, s vda5050.ConnectionState) {
		raw, _ := json.Marshal(vda5050.Connection{
			HeaderID: header, Timestamp: vda5050.Timestamp(at), Version: vda5050.ProtocolVersion,
			Manufacturer: testID.Manufacturer, SerialNumber: testID.SerialNumber, ConnectionState: s,
		})
		b.deliver("vda5050/v3/KIT/0001/connection", raw)
	}
	now := time.Now()
	send(20, now, vda5050.ConnectionStateOffline)
	send(19, now.Add(-time.Second), vda5050.ConnectionStateOnline)
	if got := f.Vehicle(testID).ConnectionState(); got != vda5050.ConnectionStateOffline {
		t.Fatalf("a late ONLINE overrode OFFLINE: %s", got)
	}
	send(21, now.Add(time.Second), vda5050.ConnectionStateOnline)
	if got := f.Vehicle(testID).ConnectionState(); got != vda5050.ConnectionStateOnline {
		t.Fatalf("newer ONLINE was dropped: %s", got)
	}
}

// The last will (CONNECTIONBROKEN) is composed when the vehicle connects and
// published by the broker when the connection dies, so it carries an older
// headerId and timestamp than the vehicle's latest messages. It must still be
// taken, and must not stop the vehicle's next ONLINE from being taken.
func TestLastWillIsTakenAlthoughItsHeaderIsOlder(t *testing.T) {
	b := newFakeBroker()
	f := NewFleet(b, Options{})
	ctx := context.Background()
	_, _ = f.Register(ctx, testID)
	_ = f.Start(ctx)
	send := func(header uint32, at time.Time, s vda5050.ConnectionState) {
		raw, _ := json.Marshal(vda5050.Connection{
			HeaderID: header, Timestamp: vda5050.Timestamp(at), Version: vda5050.ProtocolVersion,
			Manufacturer: testID.Manufacturer, SerialNumber: testID.SerialNumber, ConnectionState: s,
		})
		b.deliver("vda5050/v3/KIT/0001/connection", raw)
	}
	connectedAt := time.Now().Add(-time.Hour)
	send(3, time.Now(), vda5050.ConnectionStateOnline)
	send(0, connectedAt, vda5050.ConnectionStateConnectionBroken) // the last will
	if got := f.Vehicle(testID).ConnectionState(); got != vda5050.ConnectionStateConnectionBroken {
		t.Fatalf("the last will was dropped as out of order: %s", got)
	}
	send(4, time.Now().Add(time.Second), vda5050.ConnectionStateOnline)
	if got := f.Vehicle(testID).ConnectionState(); got != vda5050.ConnectionStateOnline {
		t.Fatalf("ONLINE after the last will was dropped: %s", got)
	}
}

func TestHeaderSeqToleratesWraparound(t *testing.T) {
	var q headerSeq
	if !q.admit(^uint32(0), "") || !q.admit(0, "") || !q.admit(1, "") {
		t.Fatal("a counter wrapping past 2^32 must count as newer")
	}
	if q.admit(^uint32(0), "") {
		t.Fatal("the pre-wrap headerId is older")
	}
}

// Deregistering a vehicle that is not (or no longer) registered, e.g. a
// device deleted twice, must be a no-op rather than a panic.
func TestDeregisterUnknownVehicleIsANoOp(t *testing.T) {
	b := newFakeBroker()
	f := NewFleet(b, Options{})
	ctx := context.Background()
	_ = f.Start(ctx)
	f.Deregister(ctx, testID)

	_, _ = f.Register(ctx, testID)
	f.Deregister(ctx, testID)
	f.Deregister(ctx, testID)
	if f.Vehicle(testID) != nil {
		t.Fatal("vehicle should be gone")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.subs) != 0 {
		t.Fatalf("subscriptions left behind: %v", b.subs)
	}
}

// hookBroker runs onSubscribe once, before the first subscription, to put
// work exactly where Start is between its roster snapshot and connecting.
type hookBroker struct {
	*fakeBroker
	fired       bool // only touched from the test goroutine
	onSubscribe func()
}

func (b *hookBroker) Subscribe(ctx context.Context, filter string, qos byte, h transport.Handler) error {
	if !b.fired {
		b.fired = true
		b.onSubscribe()
	}
	return b.fakeBroker.Subscribe(ctx, filter, qos, h)
}

// A vehicle registered while Start is running must still be subscribed.
func TestVehicleRegisteredDuringStartIsSubscribed(t *testing.T) {
	ctx := context.Background()
	late := vda5050.Identity{Manufacturer: "KIT", SerialNumber: "0002"}
	b := &hookBroker{fakeBroker: newFakeBroker()}
	f := NewFleet(b, Options{})
	b.onSubscribe = func() {
		if _, err := f.Register(ctx, late); err != nil {
			t.Errorf("Register: %v", err)
		}
	}
	_, _ = f.Register(ctx, testID)
	if err := f.Start(ctx); err != nil {
		t.Fatal(err)
	}

	b.deliver("vda5050/v3/KIT/0002/state", stateJSON(t, vda5050.State{PowerSupply: vda5050.PowerSupply{StateOfCharge: 33}}))
	if got, _ := f.Vehicle(late).BatteryCharge(); got != 33 {
		t.Fatal("a vehicle registered during Start was never subscribed")
	}
}

// failingBroker refuses every publish, like a broker link that just dropped.
type failingBroker struct{ *fakeBroker }

func (failingBroker) Publish(context.Context, string, byte, bool, []byte) error {
	return errors.New("not connected")
}

func TestExtendOrderKeepsTrackerOnPublishFailure(t *testing.T) {
	ctx := context.Background()
	b := failingBroker{newFakeBroker()}
	f := NewFleet(b, Options{})
	v, _ := f.Register(ctx, testID)
	_ = f.Start(ctx)
	r := vda5050.Route{
		Nodes: []vda5050.RouteNode{{NodeID: "a"}, {NodeID: "b"}, {NodeID: "c"}},
		Edges: []vda5050.RouteEdge{{EdgeID: "ab"}, {EdgeID: "bc"}},
	}
	if _, err := v.Orders.Start(r, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := f.ExtendOrder(ctx, testID, r, 2); err == nil {
		t.Fatal("want the publish error")
	}
	if v.Orders.UpdateID() != 0 {
		t.Fatalf("tracker advanced past an update the vehicle never got: %d", v.Orders.UpdateID())
	}
	if _, err := f.ExtendOrder(ctx, vda5050.Identity{Manufacturer: "X", SerialNumber: "Y"}, r, 2); !errors.Is(err, ErrNotRegistered) {
		t.Fatalf("unknown vehicle: %v", err)
	}
}

// Re-registering a vehicle under another wire profile must move its
// subscriptions, or it keeps listening on the old profile's topics.
func TestRegisterProtocolChangeResubscribes(t *testing.T) {
	ctx := context.Background()
	b := newFakeBroker()
	v2 := vda5050.NewV2WireAdapter(vda5050.V2WireOptions{})
	f := NewFleet(b, Options{Adapters: []vda5050.WireAdapter{vda5050.NewV3WireAdapter(""), v2}})
	_, _ = f.Register(ctx, testID)
	_ = f.Start(ctx)
	if _, err := f.RegisterProtocol(ctx, testID, v2.Name(), "2.0.0"); err != nil {
		t.Fatal(err)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for filter := range b.subs {
		if strings.HasPrefix(filter, "vda5050/v3/") {
			t.Errorf("old VDA 3 subscription kept: %s", filter)
		}
	}
	if _, ok := b.subs["uagv/v2/KIT/0001/state"]; !ok {
		t.Errorf("VDA 2 state not subscribed: %v", b.subs)
	}
}

// rejectingAdapter is a VDA 2 adapter whose outgoing validation always fails.
type rejectingAdapter struct{ *vda5050.V2WireAdapter }

func (rejectingAdapter) ValidateOutgoing(string, vda5050.Topic, vda5050.WireMessage) error {
	return errors.New("schema says no")
}

func TestValidateOutgoingIsRoutedToTheAdapter(t *testing.T) {
	ctx := context.Background()
	id := vda5050.Identity{Manufacturer: "KIT", SerialNumber: "7"}
	for _, validate := range []bool{true, false} {
		b := newFakeBroker()
		adapter := rejectingAdapter{vda5050.NewV2WireAdapter(vda5050.V2WireOptions{})}
		f := NewFleet(b, Options{Adapters: []vda5050.WireAdapter{adapter}, ValidateOutgoing: validate})
		if _, err := f.RegisterProtocol(ctx, id, adapter.Name(), "2.0.0"); err != nil {
			t.Fatal(err)
		}
		err := f.RequestState(ctx, id)
		if validate && (err == nil || !strings.Contains(err.Error(), "schema says no") || len(b.sent()) != 0) {
			t.Fatalf("ValidateOutgoing on: want the publish refused, got err=%v sent=%d", err, len(b.sent()))
		}
		if !validate && (err != nil || len(b.sent()) != 1) {
			t.Fatalf("ValidateOutgoing off: want the publish sent, got err=%v sent=%d", err, len(b.sent()))
		}
	}
}

func TestOversizedPayloadIsNotDecoded(t *testing.T) {
	b := newFakeBroker()
	f := NewFleet(b, Options{MaxPayloadBytes: 64})
	ctx := context.Background()
	id := vda5050.Identity{Manufacturer: "ACME", SerialNumber: "R-001"}
	if _, err := f.Register(ctx, id); err != nil {
		t.Fatal(err)
	}
	if err := f.Start(ctx); err != nil {
		t.Fatal(err)
	}
	b.deliver("vda5050/v3/ACME/R-001/connection", []byte(`{"headerId":1,"timestamp":"2026-09-16T00:00:00Z","version":"3.0.0","manufacturer":"ACME","serialNumber":"R-001","connectionState":"ONLINE"}`))
	if got := f.Vehicle(id).ConnectionState(); got == vda5050.ConnectionStateOnline {
		t.Fatal("a payload above MaxPayloadBytes must be dropped before decoding")
	}
}

// Start and Register may run more than once; the broker fans a filter out to
// every handler, so the fleet must not subscribe the same one twice.
func TestRepeatedStartDoesNotDuplicateSubscriptions(t *testing.T) {
	ctx := context.Background()
	for _, discover := range []bool{true, false} {
		b := newFakeBroker()
		f := NewFleet(b, Options{Adapters: vda5050.DefaultWireAdapters(""), Discover: discover})
		id := vda5050.Identity{Manufacturer: "ACME", SerialNumber: "R-001"}
		if _, err := f.Register(ctx, id); err != nil {
			t.Fatal(err)
		}
		if err := f.Start(ctx); err != nil {
			t.Fatal(err)
		}
		first := b.subscribeCalls
		if err := f.Start(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := f.Register(ctx, id); err != nil {
			t.Fatal(err)
		}
		if b.subscribeCalls != first || first == 0 {
			t.Fatalf("discover=%v: %d subscriptions after the first Start, %d after repeating it", discover, first, b.subscribeCalls)
		}
	}
}

// Switching a vehicle to another adapter on the same topics must drop the old
// adapter's handlers, then subscribe the new adapter's.
func TestProtocolSwitchResubscribesSharedFilters(t *testing.T) {
	ctx := context.Background()
	b := newFakeBroker()
	a := vda5050.NewV2WireAdapter(vda5050.V2WireOptions{Name: "a"})
	c := vda5050.NewV2WireAdapter(vda5050.V2WireOptions{Name: "c"})
	f := NewFleet(b, Options{Adapters: []vda5050.WireAdapter{a, c}})
	id := vda5050.Identity{Manufacturer: "ACME", SerialNumber: "R-001"}
	if err := f.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := f.RegisterProtocol(ctx, id, "a", "2.0.0"); err != nil {
		t.Fatal(err)
	}
	before := b.subscribeCalls
	if _, err := f.RegisterProtocol(ctx, id, "c", "2.0.0"); err != nil {
		t.Fatal(err)
	}
	n := len(c.VehicleSubscriptions(id))
	if len(b.unsubscribed) != n || b.subscribeCalls != before+n {
		t.Fatalf("want %d unsubscribes and %d new subscribes, got %v and %d", n, n, b.unsubscribed, b.subscribeCalls-before)
	}
}

func TestStartRejectsWildcardTopicPrefix(t *testing.T) {
	f := NewFleet(newFakeBroker(), Options{Adapters: []vda5050.WireAdapter{vda5050.NewV3WireAdapter("plant/#")}})
	if err := f.Start(context.Background()); err == nil {
		t.Fatal("a wildcard in the topic prefix must stop Start")
	}
	if err := NewFleet(newFakeBroker(), Options{}).AddAdapter(context.Background(), vda5050.NewV2WireAdapter(vda5050.V2WireOptions{Name: "x", Prefix: "a/+"})); err == nil {
		t.Fatal("AddAdapter must reject a wildcard prefix")
	}
}
