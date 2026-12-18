// Package master implements the VDA5050 fleet-control (master control) role.
//
// It subscribes to the topics vehicles publish (state, connection, factsheet,
// visualization), keeps a live view of every vehicle, and publishes the topics
// fleet control owns (order, instantActions, zoneSet, responses).
//
// The package deliberately knows nothing about herdIQ's traffic control,
// pathfinding or task model. herdIQ drives it from the outside: it decides
// where a vehicle should go, hands over a vda5050.Route, and reads back the
// vehicle's reported state. That boundary keeps protocol conformance testable
// on its own and stops VDA5050 concepts leaking into the fleet logic.
package master

import (
	"sync"
	"time"

	"github.com/GOAT-Robotics/gtstudio-proto/vda5050"
)

// Vehicle is the fleet control's view of one VDA5050 mobile robot: the last
// message received on each topic, plus the order lifecycle state.
//
// A Vehicle is safe for concurrent use. Accessors return copies or immutable
// snapshots so that callers cannot mutate the stored message.
type Vehicle struct {
	// ID is the manufacturer/serialNumber pair addressing this vehicle.
	ID vda5050.Identity

	// Orders tracks orderIds, orderUpdateIds and the base/horizon split.
	Orders *vda5050.OrderTracker

	// adapter and protocolVersion identify the wire profile used by this
	// vehicle. Backend and herdIQ only see the canonical model.
	adapter         vda5050.WireAdapter
	protocolVersion string

	mu sync.RWMutex

	state    *vda5050.State
	stateAt  time.Time
	stateSeq headerSeq
	// statePrev is set when the vehicle reconnects and cleared by the new
	// connection's first live state: the kept state and stateAt then belong
	// to the previous session and must not make the vehicle dispatchable.
	statePrev bool

	conn    vda5050.ConnectionState
	connAt  time.Time
	connSeq headerSeq

	factsheet   *vda5050.Factsheet
	factsheetAt time.Time

	vis   *vda5050.Visualization
	visAt time.Time

	// firstSeen is when this vehicle was first observed on the bus.
	firstSeen time.Time
}

func newVehicle(id vda5050.Identity, headers *vda5050.HeaderCounter, adapter vda5050.WireAdapter, version string) *Vehicle {
	return &Vehicle{
		ID:              id,
		Orders:          vda5050.NewOrderTracker(id, headers),
		adapter:         adapter,
		protocolVersion: version,
		firstSeen:       time.Now(),
		// A vehicle that has not published a connection message yet is
		// treated as offline rather than online: assuming the optimistic case
		// would let herdIQ dispatch to a vehicle that is not listening.
		conn: vda5050.ConnectionStateOffline,
	}
}

// Protocol reports the selected ingress/egress adapter and exact wire
// version. It is safe to expose in status APIs and logs.
func (v *Vehicle) Protocol() (adapter, version string) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	if v.adapter != nil {
		adapter = v.adapter.Name()
	}
	return adapter, v.protocolVersion
}

func (v *Vehicle) setProtocol(adapter vda5050.WireAdapter, version string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.adapter, v.protocolVersion = adapter, version
}

func (v *Vehicle) wireProtocol() (vda5050.WireAdapter, string) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return v.adapter, v.protocolVersion
}

// State returns the most recent state message, or nil if none has arrived.
func (v *Vehicle) State() *vda5050.State {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return v.state
}

// StateAge reports how long ago the last state message arrived. Vehicles must
// publish at least every 30 seconds (§6.6), so an age well beyond that means
// the vehicle has stopped reporting even if MQTT still shows it connected.
func (v *Vehicle) StateAge() time.Duration {
	v.mu.RLock()
	defer v.mu.RUnlock()
	if v.stateAt.IsZero() {
		return time.Since(v.firstSeen)
	}
	return time.Since(v.stateAt)
}

// StateAt reports when the last state message arrived; zero if none has.
func (v *Vehicle) StateAt() time.Time {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return v.stateAt
}

// FactsheetAt reports when the last factsheet arrived; zero if none has. A
// factsheetRequest is answered by a factsheet newer than the request.
func (v *Vehicle) FactsheetAt() time.Time {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return v.factsheetAt
}

// ConnectionState returns the last reported MQTT-level connection state.
func (v *Vehicle) ConnectionState() vda5050.ConnectionState {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return v.conn
}

// Factsheet returns the vehicle's factsheet, or nil if it has not published
// one. The factsheet is retained on the broker, so it normally arrives on
// subscribe; if it does not, send a factsheetRequest instant action.
func (v *Vehicle) Factsheet() *vda5050.Factsheet {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return v.factsheet
}

// Visualization returns the last high-frequency pose update, or nil.
func (v *Vehicle) Visualization() *vda5050.Visualization {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return v.vis
}

// Online reports whether the vehicle is connected and reporting recently
// enough to be dispatched to. staleAfter bounds the acceptable state age;
// pass 0 for the specification's 30-second interval with a safety margin.
func (v *Vehicle) Online(staleAfter time.Duration) bool {
	if staleAfter <= 0 {
		staleAfter = 3 * vda5050.StateIntervalSeconds * time.Second
	}
	v.mu.RLock()
	conn, state, at, prev := v.conn, v.state, v.stateAt, v.statePrev
	v.mu.RUnlock()

	if !conn.IsConnected() || state == nil || at.IsZero() || prev {
		return false
	}
	return time.Since(at) <= staleAfter
}

// Dispatchable reports whether the fleet control may send this vehicle an
// order right now: connected, reporting, in an automatic operating mode, not
// paused, not emergency-stopped and free of blocking errors.
func (v *Vehicle) Dispatchable(staleAfter time.Duration) (bool, string) {
	if !v.Online(staleAfter) {
		return false, "vehicle is offline or its state is stale"
	}
	s := v.State()
	// Table 11 governs which modes accept an order, and it is wider than the
	// set in which fleet control does the steering: an INTERVENED vehicle is
	// being handled locally but may still be given an order to execute once it
	// returns to AUTOMATIC or SEMIAUTOMATIC. §6.1.4.9 agrees -- it raises
	// MOBILE_ROBOT_NOT_AVAILABLE only outside those three modes.
	if !s.OperatingMode.AcceptsOrders() {
		return false, "vehicle is in operating mode " + string(s.OperatingMode)
	}
	if vda5050.BoolOr(s.Paused, false) {
		return false, "vehicle is paused"
	}
	// Block only on a *known* active emergency stop. safetyState is a required
	// field, so an empty value means the vehicle sent a non-conformant message
	// rather than that its e-stop is engaged — and grounding a fleet because a
	// vendor omitted a field, with no explanation of why, is worse than
	// letting incoming schema validation report the real problem. A genuinely
	// e-stopped vehicle also leaves AUTOMATIC mode, which is checked above.
	switch s.SafetyState.ActiveEmergencyStop {
	case vda5050.ActiveEmergencyStopManual, vda5050.ActiveEmergencyStopRemote:
		return false, "vehicle emergency stop is active (" + string(s.SafetyState.ActiveEmergencyStop) + ")"
	}
	if s.SafetyState.FieldViolation {
		return false, "vehicle reports a protective field violation"
	}
	for _, e := range s.Errors {
		if e.ErrorLevel.IsBlocking() {
			return false, "vehicle reports a " + string(e.ErrorLevel) + " error: " + e.ErrorType
		}
	}
	return true, ""
}

// BatteryCharge returns the state of charge in percent, and whether the
// vehicle has reported a state at all.
func (v *Vehicle) BatteryCharge() (float64, bool) {
	s := v.State()
	if s == nil {
		return 0, false
	}
	return s.PowerSupply.StateOfCharge, true
}

// Charging reports whether the vehicle is currently charging.
func (v *Vehicle) Charging() bool {
	s := v.State()
	return s != nil && s.PowerSupply.Charging
}

// Position returns the vehicle's pose. ok is false when the vehicle does not
// publish a position (line-guided vehicles often do not) or when its
// localisation is not yet initialised — publishing a stale pose as if it were
// current is worse than reporting none.
func (v *Vehicle) Position() (x, y, theta float64, mapID string, ok bool) {
	s := v.State()
	if s == nil || s.MobileRobotPosition == nil {
		return 0, 0, 0, "", false
	}
	p := s.MobileRobotPosition
	if !p.Localized {
		return 0, 0, 0, "", false
	}
	return p.X, p.Y, p.Theta, p.MapID, true
}

// Driving reports whether the vehicle is in motion.
func (v *Vehicle) Driving() bool {
	s := v.State()
	return s != nil && s.Driving
}

// WorstError returns the highest-severity error the vehicle is reporting.
func (v *Vehicle) WorstError() *vda5050.Error {
	s := v.State()
	if s == nil {
		return nil
	}
	var worst *vda5050.Error
	for i := range s.Errors {
		if worst == nil || s.Errors[i].ErrorLevel.Severity() > worst.ErrorLevel.Severity() {
			worst = &s.Errors[i]
		}
	}
	return worst
}

// ActionsNeedingIntervention returns actions sitting in RETRIABLE, which wait
// for a retry or skipRetry instant action from the fleet control and will
// otherwise stall the order indefinitely.
func (v *Vehicle) ActionsNeedingIntervention() []vda5050.ActionState {
	s := v.State()
	if s == nil {
		return nil
	}
	var out []vda5050.ActionState
	for _, a := range s.ActionStates {
		if a.ActionStatus.NeedsIntervention() {
			out = append(out, a)
		}
	}
	for _, a := range s.InstantActionStates {
		if a.ActionStatus.NeedsIntervention() {
			out = append(out, a)
		}
	}
	return out
}

// Maps returns the maps the vehicle currently holds (§6.3.2). An empty result
// means either that the vehicle has no maps or that it does not report them;
// HasMap distinguishes the cases only in the sense that it answers false for
// both, which is the safe reading.
func (v *Vehicle) Maps() []vda5050.Map {
	s := v.State()
	if s == nil {
		return nil
	}
	return append([]vda5050.Map(nil), s.Maps...)
}

// HasMap reports whether the vehicle holds a map with this mapId in any
// version, and whether one of those versions is ENABLED.
//
// §6.3.1 requires the vehicle to reject an order whose nodes reference a mapId
// it does not hold, with UNKNOWN_MAP_ID. Checking before dispatch turns that
// rejection -- which arrives asynchronously on the state topic, several
// seconds later, after the task has already been counted as sent -- into a
// decision the fleet control can act on while it still has options.
func (v *Vehicle) HasMap(mapID string) (held, enabled bool) {
	s := v.State()
	if s == nil {
		return false, false
	}
	for _, m := range s.Maps {
		if m.MapID != mapID {
			continue
		}
		held = true
		if m.MapStatus == vda5050.MapStatusEnabled {
			enabled = true
		}
	}
	return held, enabled
}

// EnabledMap returns the version of a mapId the vehicle currently has enabled.
// At most one version of a given mapId may be ENABLED at a time (§6.3.2).
func (v *Vehicle) EnabledMap(mapID string) (vda5050.Map, bool) {
	s := v.State()
	if s == nil {
		return vda5050.Map{}, false
	}
	for _, m := range s.Maps {
		if m.MapID == mapID && m.MapStatus == vda5050.MapStatusEnabled {
			return m, true
		}
	}
	return vda5050.Map{}, false
}

// ReportsMaps tells whether the vehicle publishes a maps array at all. A
// vehicle that never reports one is not necessarily non-conformant -- the
// field is optional -- but it means HasMap can never be trusted to say "no",
// so a caller must not refuse to dispatch on the strength of it.
func (v *Vehicle) ReportsMaps() bool {
	s := v.State()
	return s != nil && s.Maps != nil
}

// ZoneSets returns the zone sets the vehicle holds (§6.4.2).
func (v *Vehicle) ZoneSets() []vda5050.ZoneSetInfo {
	s := v.State()
	if s == nil {
		return nil
	}
	return append([]vda5050.ZoneSetInfo(nil), s.ZoneSets...)
}

// EnabledZoneSet returns the zone set currently active for a map. At most one
// zone set per map may be ENABLED (§6.4.2).
func (v *Vehicle) EnabledZoneSet(mapID string) (vda5050.ZoneSetInfo, bool) {
	s := v.State()
	if s == nil {
		return vda5050.ZoneSetInfo{}, false
	}
	for _, z := range s.ZoneSets {
		if z.MapID == mapID && z.ZoneSetStatus == vda5050.ZoneSetStatusEnabled {
			return z, true
		}
	}
	return vda5050.ZoneSetInfo{}, false
}

// OpenRequests returns the zone and corridor requests the vehicle is waiting
// on -- those still in REQUESTED. A vehicle sitting on one of these is not
// stuck and not faulted; it is waiting for the fleet control to answer, and
// will wait indefinitely (§6.9).
func (v *Vehicle) OpenRequests() (zones []vda5050.ZoneRequest, edges []vda5050.EdgeRequest) {
	s := v.State()
	if s == nil {
		return nil, nil
	}
	for _, r := range s.ZoneRequests {
		if r.RequestStatus == vda5050.RequestStatusRequested {
			zones = append(zones, r)
		}
	}
	for _, r := range s.EdgeRequests {
		if r.RequestStatus == vda5050.RequestStatusRequested {
			edges = append(edges, r)
		}
	}
	return zones, edges
}

// Rejection returns the order rejection the vehicle is reporting, if any
// (§6.1.4). Every rejection is reported "until a new order is accepted", so
// its presence means the last order this fleet control sent was not taken.
func (v *Vehicle) Rejection() *vda5050.Error {
	return vda5050.RejectionIn(v.State())
}

// SupportsZone reports whether the factsheet advertises support for a zone
// type (§6.4, typeSpecification.supportedZones). Sending a zone set a vehicle
// cannot interpret is worse than sending none: the vehicle will drive through
// a BLOCKED area believing it is free.
func (v *Vehicle) SupportsZone(zoneType vda5050.ZoneType) bool {
	fs := v.Factsheet()
	if fs == nil {
		return false
	}
	for _, z := range fs.TypeSpecification.SupportedZones {
		if string(z) == string(zoneType) {
			return true
		}
	}
	return false
}

// SupportsAction reports whether the factsheet advertises an action type. It
// returns true for the three mandatory actions even without a factsheet, and
// false for everything else until one arrives — an unknown capability is
// safer treated as absent.
func (v *Vehicle) SupportsAction(actionType string) bool {
	for _, m := range vda5050.MandatoryActions {
		if m == actionType {
			return true
		}
	}
	fs := v.Factsheet()
	if fs == nil {
		return false
	}
	for _, a := range fs.ProtocolFeatures.MobileRobotActions {
		if a.ActionType == actionType {
			return true
		}
	}
	return false
}

// MinStateInterval returns the shortest interval between state messages the
// vehicle guarantees, taken from its factsheet. It bounds how quickly fleet
// control can expect to observe the effect of an order.
func (v *Vehicle) MinStateInterval() (time.Duration, bool) {
	fs := v.Factsheet()
	if fs == nil || fs.ProtocolLimits.Timing.MinimumStateInterval == 0 {
		return 0, false
	}
	return time.Duration(fs.ProtocolLimits.Timing.MinimumStateInterval * float64(time.Second)), true
}

// MinOrderInterval returns the shortest interval the vehicle accepts between
// two order messages. Publishing order updates faster than this risks the
// vehicle rejecting them, so herdIQ's base-extension loop should rate-limit
// itself to this value.
func (v *Vehicle) MinOrderInterval() (time.Duration, bool) {
	fs := v.Factsheet()
	if fs == nil || fs.ProtocolLimits.Timing.MinimumOrderInterval == 0 {
		return 0, false
	}
	return time.Duration(fs.ProtocolLimits.Timing.MinimumOrderInterval * float64(time.Second)), true
}

// headerResetBelow is how small a headerId must be, after one at least this
// much larger, to be read as the vehicle having restarted its counter rather
// than as a late message. It is used only when the messages carry no
// timestamps to compare.
const headerResetBelow = 8

// headerRestartQuiet is how long a topic must have gone without an accepted
// message before a lower (or equal but older) headerId is taken as a restart
// anyway. It covers a vehicle that restarted with its clock behind and whose
// new session the fleet control did not see, which would otherwise stay
// unheard until its counter climbed past the old one. Vehicles publish state
// at least every StateIntervalSeconds, so a silence this long is not a
// message overtaken in transit.
const headerRestartQuiet = 2 * vda5050.StateIntervalSeconds * time.Second

// headerSeq remembers the newest message accepted on one topic, so that a
// message overtaken in transit does not overwrite a newer one. MQTT keeps
// order per subscription only, and the transport delivers concurrently.
type headerSeq struct {
	set    bool
	header uint32
	at     time.Time
	// admittedAt is when the last message was accepted, by the local clock.
	admittedAt time.Time
}

// admit reports whether a message is not older than the last one accepted,
// and records it if so. Callers hold v.mu.
//
// headerId is compared with serial-number arithmetic so that a counter
// wrapping past 2^32 still counts as newer. A later timestamp can
// establish a restart within a session. Some dialects omit headerId.
// Without timestamps to compare, a headerId near zero, far below the last,
// is a restart. Whatever the headerId, a message is taken once nothing has
// been accepted on the topic for headerRestartQuiet.
func (q *headerSeq) admit(header uint32, timestamp string) bool {
	at, _ := vda5050.ParseTimestamp(timestamp)
	now := time.Now()
	if q.set && now.Sub(q.admittedAt) < headerRestartQuiet {
		delta := int32(header - q.header)
		if delta < 0 {
			if !at.IsZero() && !q.at.IsZero() {
				if !at.After(q.at) {
					return false
				}
			} else if header >= headerResetBelow || q.header-header < headerResetBelow {
				return false
			}
		}
		if delta == 0 && !at.IsZero() && at.Before(q.at) {
			return false
		}
	}
	q.record(header, at, now)
	return true
}

// admitSameHeader takes a message with the same headerId as the last one
// accepted, whatever its timestamp, and reports whether it did. Callers use
// it for a message admit refused that still carries news, such as a change
// of connection state. Callers hold v.mu.
func (q *headerSeq) admitSameHeader(header uint32, timestamp string) bool {
	if !q.set || header != q.header {
		return false
	}
	at, _ := vda5050.ParseTimestamp(timestamp)
	q.record(header, at, time.Now())
	return true
}

func (q *headerSeq) record(header uint32, at, now time.Time) {
	q.set, q.header, q.at, q.admittedAt = true, header, at, now
}
