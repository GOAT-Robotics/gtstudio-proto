package master

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/GOAT-Robotics/gtstudio-proto/vda5050"
)

func TestDelayedHeaderNearZeroIsNotARestart(t *testing.T) {
	var q headerSeq
	q.admit(8, "2026-01-01T00:00:08Z")
	if q.admit(7, "2026-01-01T00:00:07Z") {
		t.Fatal("older state 7 accepted after state 8")
	}
}

// A dialect without timestamps that restarts its counter (100 -> 0) must be
// heard straight away; a header just below the last is still a late one.
func TestHeaderSeqRestartWithoutTimestamps(t *testing.T) {
	var q headerSeq
	if !q.admit(8, "") || q.admit(7, "") {
		t.Fatal("without timestamps, header 7 right after 8 is a late message, not a restart")
	}
	if !q.admit(100, "") || !q.admit(0, "") {
		t.Fatal("without timestamps, a counter reset near zero from far above is a restart")
	}
}

// A vehicle whose lower headers are all refused (restarted with its clock
// behind, no session change seen) must not stay unheard forever.
func TestHeaderSeqTakesALowerHeaderAfterASilence(t *testing.T) {
	var q headerSeq
	now := time.Now()
	if !q.admit(500, vda5050.Timestamp(now)) {
		t.Fatal("first message refused")
	}
	if q.admit(3, vda5050.Timestamp(now.Add(-time.Hour))) {
		t.Fatal("an older header was taken straight away")
	}
	q.admittedAt = time.Now().Add(-headerRestartQuiet - time.Second)
	if !q.admit(4, vda5050.Timestamp(now.Add(-time.Hour))) {
		t.Fatal("a lower header after a long silence must be taken as a restart")
	}
	if q.admit(2, vda5050.Timestamp(now.Add(-2*time.Hour))) {
		t.Fatal("the silence fallback must not stay open once a message was taken")
	}
}

// Header 8 then an older header 7 must not pass as a counter restart; a
// lower header with a newer timestamp is one.
func TestOlderHeaderJustBelowTheLastIsNotARestart(t *testing.T) {
	b := newFakeBroker()
	f := NewFleet(b, Options{})
	ctx := context.Background()
	_, _ = f.Register(ctx, testID)
	_ = f.Start(ctx)
	base := time.Now()
	send := func(header uint32, at time.Time, soc float64) {
		s := vda5050.State{HeaderID: header, PowerSupply: vda5050.PowerSupply{StateOfCharge: soc}}
		var m map[string]any
		_ = json.Unmarshal(stateJSON(t, s), &m)
		m["timestamp"] = vda5050.Timestamp(at)
		raw, _ := json.Marshal(m)
		b.deliver("vda5050/v3/KIT/0001/state", raw)
	}
	soc := func() float64 { v, _ := f.Vehicle(testID).BatteryCharge(); return v }

	send(8, base, 50)
	send(7, base.Add(-time.Second), 40)
	if got := soc(); got != 50 {
		t.Fatalf("older header 7 after header 8 was accepted: soc=%v", got)
	}
	send(0, base.Add(time.Second), 60) // real restart: counter reset, newer timestamp
	if got := soc(); got != 60 {
		t.Fatalf("a real restart with a newer timestamp was dropped: soc=%v", got)
	}
}

func sendConnection(t *testing.T, b *fakeBroker, header uint32, at time.Time, s vda5050.ConnectionState) {
	t.Helper()
	raw, err := json.Marshal(vda5050.Connection{
		HeaderID: header, Timestamp: vda5050.Timestamp(at), Version: vda5050.ProtocolVersion,
		Manufacturer: testID.Manufacturer, SerialNumber: testID.SerialNumber, ConnectionState: s,
	})
	if err != nil {
		t.Fatal(err)
	}
	b.deliver("vda5050/v3/KIT/0001/connection", raw)
}

// The fleet missed the vehicle's reconnect (it restarted with its clock
// behind and its counters reset), so no new session reset the sequences.
// Once the old session has gone quiet, the restarted vehicle is heard on
// both state and connection.
func TestMissedRestartIsHeardAfterASilence(t *testing.T) {
	b := newFakeBroker()
	f := NewFleet(b, Options{})
	ctx := context.Background()
	_, _ = f.Register(ctx, testID)
	_ = f.Start(ctx)
	v := f.Vehicle(testID)
	now := time.Now()
	sendState := func(header uint32, at time.Time, soc float64) {
		s := vda5050.State{HeaderID: header, PowerSupply: vda5050.PowerSupply{StateOfCharge: soc}}
		var m map[string]any
		_ = json.Unmarshal(stateJSON(t, s), &m)
		m["timestamp"] = vda5050.Timestamp(at)
		raw, _ := json.Marshal(m)
		b.deliver("vda5050/v3/KIT/0001/state", raw)
	}
	soc := func() float64 { s, _ := v.BatteryCharge(); return s }

	sendConnection(t, b, 500, now, vda5050.ConnectionStateOffline)
	sendState(900, now, 50)

	// The vehicle restarted, clock an hour behind, counters from 1.
	sendConnection(t, b, 1, now.Add(-time.Hour), vda5050.ConnectionStateOnline)
	sendState(1, now.Add(-time.Hour), 40)
	if got := v.ConnectionState(); got != vda5050.ConnectionStateOffline {
		t.Fatalf("a lower connection header was taken straight away: %s", got)
	}
	if got := soc(); got != 50 {
		t.Fatalf("a lower state header was taken straight away: soc=%v", got)
	}

	v.mu.Lock()
	v.connSeq.admittedAt = time.Now().Add(-headerRestartQuiet - time.Second)
	v.stateSeq.admittedAt = time.Now().Add(-headerRestartQuiet - time.Second)
	v.mu.Unlock()
	sendConnection(t, b, 2, now.Add(-time.Hour), vda5050.ConnectionStateOnline)
	sendState(2, now.Add(-time.Hour), 41)
	if got := v.ConnectionState(); got != vda5050.ConnectionStateOnline {
		t.Fatalf("the restarted vehicle's ONLINE stayed unheard after a silence: %s", got)
	}
	if got := soc(); got != 41 {
		t.Fatalf("the restarted vehicle's state stayed unheard after a silence: soc=%v", got)
	}
}

// OFFLINE then ONLINE under the same headerId, the ONLINE with an older
// timestamp (clock went back): the change must be taken, or the vehicle
// stays OFFLINE. A same-header replay that changes nothing is still dropped,
// and a same-header ONLINE does not override the last will.
func TestSameHeaderConnectionChangeIsTaken(t *testing.T) {
	b := newFakeBroker()
	f := NewFleet(b, Options{})
	ctx := context.Background()
	_, _ = f.Register(ctx, testID)
	_ = f.Start(ctx)
	v := f.Vehicle(testID)
	now := time.Now()

	sendConnection(t, b, 5, now, vda5050.ConnectionStateOffline)
	sendConnection(t, b, 5, now.Add(-time.Hour), vda5050.ConnectionStateOnline)
	if got := v.ConnectionState(); got != vda5050.ConnectionStateOnline {
		t.Fatalf("ONLINE under the same headerId with an older timestamp was dropped: %s", got)
	}

	sendConnection(t, b, 9, now, vda5050.ConnectionStateOnline)
	sendConnection(t, b, 9, now.Add(-time.Hour), vda5050.ConnectionStateOnline)
	if got := v.ConnectionState(); got != vda5050.ConnectionStateOnline {
		t.Fatalf("unexpected state: %s", got)
	}

	sendConnection(t, b, 3, now.Add(-2*time.Hour), vda5050.ConnectionStateConnectionBroken)
	sendConnection(t, b, 9, now.Add(-time.Hour), vda5050.ConnectionStateOnline)
	if got := v.ConnectionState(); got != vda5050.ConnectionStateConnectionBroken {
		t.Fatalf("a same-header ONLINE replay overrode the last will: %s", got)
	}
}

// A reconnect resets the state sequence but keeps when the vehicle was last
// heard, so StateAge reports the real silence, not the time since first seen.
// The previous session's state is not live, though: dispatch stays blocked
// until the new connection's first state.
func TestReconnectKeepsStateAge(t *testing.T) {
	b := newFakeBroker()
	f := NewFleet(b, Options{})
	ctx := context.Background()
	_, _ = f.Register(ctx, testID)
	_ = f.Start(ctx)
	v := f.Vehicle(testID)
	now := time.Now()

	sendConnection(t, b, 1, now, vda5050.ConnectionStateOnline)
	idle := vda5050.State{
		HeaderID:      50,
		OperatingMode: vda5050.OperatingModeAutomatic,
		SafetyState:   vda5050.SafetyState{ActiveEmergencyStop: vda5050.ActiveEmergencyStopNone},
	}
	b.deliver("vda5050/v3/KIT/0001/state", stateJSON(t, idle))
	if ok, reason := v.Dispatchable(0); !ok {
		t.Fatalf("live idle state not dispatchable: %s", reason)
	}
	at := v.StateAt()
	if at.IsZero() {
		t.Fatal("live state did not set stateAt")
	}
	v.mu.Lock()
	v.firstSeen = now.Add(-72 * time.Hour)
	v.mu.Unlock()
	sendConnection(t, b, 2, now.Add(time.Second), vda5050.ConnectionStateOffline)
	sendConnection(t, b, 3, now.Add(2*time.Second), vda5050.ConnectionStateOnline)
	if !v.StateAt().Equal(at) {
		t.Fatalf("a reconnect cleared stateAt: %s", v.StateAt())
	}
	if age := v.StateAge(); age > time.Hour {
		t.Fatalf("StateAge after a reconnect fell back to time since first seen: %s", age)
	}
	if ok, _ := v.Dispatchable(0); ok {
		t.Fatal("the previous session's state made the vehicle dispatchable after a reconnect")
	}
	if v.Online(0) {
		t.Fatal("the previous session's state made the vehicle online after a reconnect")
	}

	// A duplicate ONLINE in the same session does not block it again.
	idle.HeaderID = 1
	b.deliver("vda5050/v3/KIT/0001/state", stateJSON(t, idle))
	if ok, reason := v.Dispatchable(0); !ok {
		t.Fatalf("first state of the new connection did not restore dispatch: %s", reason)
	}
	sendConnection(t, b, 4, now.Add(3*time.Second), vda5050.ConnectionStateOnline)
	if ok, reason := v.Dispatchable(0); !ok {
		t.Fatalf("a repeated ONLINE blocked dispatch: %s", reason)
	}
}
