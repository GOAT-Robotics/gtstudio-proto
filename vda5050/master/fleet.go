package master

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/GOAT-Robotics/gtstudio-proto/vda5050"
	"github.com/GOAT-Robotics/gtstudio-proto/vda5050/transport"
)

// Logger is the logging surface the fleet control needs.
type Logger interface {
	Infof(format string, args ...any)
	Warnf(format string, args ...any)
	Errorf(format string, args ...any)
	Debugf(format string, args ...any)
}

type nopLogger struct{}

func (nopLogger) Infof(string, ...any)  {}
func (nopLogger) Warnf(string, ...any)  {}
func (nopLogger) Errorf(string, ...any) {}
func (nopLogger) Debugf(string, ...any) {}

// Options configures a Fleet.
type Options struct {
	// Scheme controls how topics are built. The zero value uses the layout
	// suggested by §4.2 with no broker prefix.
	Scheme vda5050.TopicScheme

	// Adapters are independent MQTT wire profiles that translate to and from
	// the canonical model. The first adapter is the default for legacy callers
	// of Register. When empty, a single native VDA 3 adapter is used.
	Adapters []vda5050.WireAdapter

	// Discover subscribes with manufacturer/serialNumber wildcards so that any
	// vehicle publishing on the bus is picked up automatically. With it off,
	// only vehicles registered through Register are subscribed to — which is
	// what you want on a broker shared with other systems, or where the fleet
	// roster is authoritative.
	Discover bool

	// ValidateOutgoing checks every published message against the official
	// JSON schema of the vehicle's wire version before it goes out, and
	// refuses to publish one that fails. It costs a validation pass per
	// publish and is worth keeping on: a malformed order is otherwise
	// diagnosed only by the vehicle rejecting it, several seconds later and
	// with less detail. The native VDA 3 adapter validates in Encode whether
	// or not this is set; other adapters are checked through
	// vda5050.OutgoingValidator when they implement it.
	ValidateOutgoing bool

	// ValidateIncoming checks received messages against their schema. Failures
	// are logged but the message is still processed: a vehicle slightly out of
	// spec is more useful under supervision than silently dropped.
	ValidateIncoming bool

	// MaxPayloadBytes is the largest received message the fleet decodes
	// (default 1 MiB). Larger ones are dropped before decoding and logged.
	MaxPayloadBytes int

	// StaleAfter is how long without a state message before a vehicle is
	// considered stale. Defaults to three times the specification's 30-second
	// maximum state interval.
	StaleAfter time.Duration

	// Log receives diagnostics.
	Log Logger

	// Hooks. All are optional and run on the transport's delivery goroutines:
	// one vehicle's messages are handled one at a time in arrival order (see
	// transport.Handler), so a hook that blocks delays that vehicle's later
	// messages and, once its queue is full, makes the transport drop them.
	// Hand slow work to a queue.
	OnState         func(*Vehicle, *vda5050.State)
	OnConnection    func(*Vehicle, vda5050.ConnectionState)
	OnFactsheet     func(*Vehicle, *vda5050.Factsheet)
	OnVisualization func(*Vehicle, *vda5050.Visualization)

	// OnZoneRequest and OnEdgeRequest decide requests raised by a vehicle in
	// its state (§6.9): zone access or replanning, and corridor use. Returning
	// a zero Decision leaves the request unanswered, which the vehicle treats
	// as "not granted". Wire these into herdIQ's traffic layer so that VDA5050
	// vehicles contend for space on the same terms as native robots.
	OnZoneRequest func(*Vehicle, vda5050.ZoneRequest) Decision
	OnEdgeRequest func(*Vehicle, vda5050.EdgeRequest) Decision

	// ReviewActiveRequests also passes requests the fleet control has already
	// answered -- those sitting in QUEUED or GRANTED -- back to the hooks on
	// every state message, so that a decision can be changed after the fact.
	//
	// Without it there is no path to REVOKED at all: §6.9 has the fleet
	// control withdraw a permission it has granted, and Figure 16 shows
	// exactly that transition, but a hook that only ever sees REQUESTED can
	// never issue one. The cost is that the hooks are called once per active
	// request per state message, so a hook that logs unconditionally will be
	// noisy; returning a zero Decision means "no change" and is free.
	ReviewActiveRequests bool
}

// Decision is the fleet control's answer to a vehicle request.
type Decision struct {
	// Grant is the verdict. The zero value ("") means "do not answer yet".
	Grant vda5050.GrantType
	// LeaseExpiry bounds a GRANTED decision. Zero means no expiry. Prefer a
	// lease: an unbounded grant cannot be reclaimed if the fleet control
	// restarts and forgets it was given.
	LeaseExpiry time.Time
}

// Grant permits a request until expiry. A zero expiry means no time limit.
func Grant(expiry time.Time) Decision {
	return Decision{Grant: vda5050.GrantTypeGranted, LeaseExpiry: expiry}
}

// Queue acknowledges a request without granting it.
func Queue() Decision { return Decision{Grant: vda5050.GrantTypeQueued} }

// Reject refuses a request.
func Reject() Decision { return Decision{Grant: vda5050.GrantTypeRejected} }

// Revoke withdraws a permission granted earlier.
func Revoke() Decision { return Decision{Grant: vda5050.GrantTypeRevoked} }

// Fleet is the VDA5050 fleet control. It owns the broker connection, the
// vehicle registry and the publish/subscribe plumbing.
type Fleet struct {
	broker   transport.Broker
	scheme   vda5050.TopicScheme
	adapters []vda5050.WireAdapter
	headers  *vda5050.HeaderCounter
	opts     Options
	log      Logger

	mu       sync.RWMutex
	vehicles map[string]*Vehicle
	// subs records the broker subscriptions this fleet installed, keyed by
	// filter and adapter, so that repeated Start/Register calls do not add
	// duplicate handlers (the broker fans a filter out to every handler).
	subs map[subKey]bool

	started bool

	oversizeLogged atomic.Int64
}

type subKey struct{ filter, adapter string }

// NewFleet builds a fleet control over the given broker. Passing a disabled
// broker (transport.Disabled, which transport.New returns when no broker URL
// is configured) yields a Fleet whose Start is a no-op and which reports no
// vehicles, so callers need no conditional wiring.
func NewFleet(broker transport.Broker, opts Options) *Fleet {
	if opts.Log == nil {
		opts.Log = nopLogger{}
	}
	if opts.MaxPayloadBytes <= 0 {
		opts.MaxPayloadBytes = 1 << 20
	}
	if opts.StaleAfter <= 0 {
		opts.StaleAfter = 3 * vda5050.StateIntervalSeconds * time.Second
	}
	scheme := opts.Scheme
	if scheme.InterfaceName == "" && scheme.Version == "" && scheme.Prefix == "" {
		scheme = vda5050.NewTopicScheme("")
	}
	adapters := opts.Adapters
	if len(adapters) == 0 {
		adapters = []vda5050.WireAdapter{&vda5050.V3WireAdapter{Scheme: scheme}}
	}
	return &Fleet{
		broker:   broker,
		scheme:   scheme,
		adapters: adapters,
		headers:  vda5050.NewHeaderCounter(),
		opts:     opts,
		log:      opts.Log,
		vehicles: make(map[string]*Vehicle),
		subs:     make(map[subKey]bool),
	}
}

// validateTopics checks the configured topic levels of an adapter that can
// check them (vda5050.V3WireAdapter, vda5050.V2WireAdapter).
func validateTopics(adapter vda5050.WireAdapter) error {
	if v, ok := adapter.(interface{ Validate() error }); ok {
		if err := v.Validate(); err != nil {
			return fmt.Errorf("vda5050: wire adapter %s: %w", adapter.Name(), err)
		}
	}
	return nil
}

// subscribe installs one wire subscription for an adapter unless this fleet
// already did. A failed Subscribe is still recorded: the broker keeps the
// handler and retries it in the background.
func (f *Fleet) subscribe(ctx context.Context, adapter vda5050.WireAdapter, sub vda5050.WireSubscription) error {
	key := subKey{sub.Filter, adapter.Name()}
	f.mu.Lock()
	if f.subs[key] {
		f.mu.Unlock()
		return nil
	}
	f.subs[key] = true
	f.mu.Unlock()
	if err := f.broker.Subscribe(ctx, sub.Filter, sub.QoS, f.handler(adapter, sub.Topic)); err != nil {
		return fmt.Errorf("vda5050: subscribing to %s: %w", sub.Filter, err)
	}
	return nil
}

// unsubscribe removes a filter with every handler this fleet installed on it.
func (f *Fleet) unsubscribe(ctx context.Context, filter string) {
	f.mu.Lock()
	for key := range f.subs {
		if key.filter == filter {
			delete(f.subs, key)
		}
	}
	f.mu.Unlock()
	_ = f.broker.Unsubscribe(ctx, filter)
}

// Enabled reports whether VDA5050 is switched on for this deployment.
func (f *Fleet) Enabled() bool {
	_, disabled := f.broker.(transport.Disabled)
	return !disabled
}

// Start connects to the broker and installs subscriptions. It is safe to call
// when VDA5050 is disabled: it returns nil and does nothing, so herdIQ can
// call it unconditionally.
func (f *Fleet) Start(ctx context.Context) error {
	if !f.Enabled() {
		f.log.Infof("[vda5050] no broker configured; VDA5050 fleet control is disabled")
		return nil
	}
	if err := f.scheme.Validate(); err != nil {
		return err
	}
	for _, adapter := range f.adapterList() {
		if err := validateTopics(adapter); err != nil {
			return err
		}
	}

	// Subscribe before connecting: the transport records the handlers and
	// installs them in its OnConnect callback, so no retained message
	// published between connect and subscribe can slip past.
	if f.opts.Discover {
		for _, adapter := range f.adapterList() {
			for _, sub := range adapter.Subscriptions() {
				if err := f.subscribe(ctx, adapter, sub); err != nil {
					return err
				}
			}
		}
	} else {
		// started is set in the same critical section as the snapshot: a
		// vehicle registered before it is in the snapshot, one registered
		// after it sees started and subscribes itself. Setting it only after
		// Connect left a window in which a registration did neither.
		f.mu.Lock()
		f.started = true
		known := make([]vda5050.Identity, 0, len(f.vehicles))
		for _, v := range f.vehicles {
			known = append(known, v.ID)
		}
		f.mu.Unlock()
		for _, id := range known {
			if err := f.subscribeVehicle(ctx, id); err != nil {
				return err
			}
		}
	}

	f.mu.Lock()
	f.started = true
	f.mu.Unlock()

	// started stays set if Connect fails: the broker has recorded every
	// subscription and installs them once it connects, so vehicles
	// registered meanwhile must keep being subscribed.
	return f.broker.Connect(ctx)
}

// Stop disconnects from the broker.
func (f *Fleet) Stop() error {
	f.mu.Lock()
	f.started = false
	f.mu.Unlock()
	return f.broker.Close()
}

// Register adds a vehicle to the roster and, once started, subscribes to its
// topics. It is idempotent, so it is safe to call on every config refresh.
func (f *Fleet) Register(ctx context.Context, id vda5050.Identity) (*Vehicle, error) {
	adapter := f.adapterList()[0]
	versions := adapter.SupportedVersions()
	version := ""
	if len(versions) != 0 {
		version = versions[0]
	}
	return f.RegisterProtocol(ctx, id, adapter.Name(), version)
}

// RegisterProtocol registers a vehicle against an exact adapter/version. This
// is used for persisted devices; discovery learns the same values from wire
// messages. It is safe to call repeatedly as fresher protocol information is
// observed.
func (f *Fleet) RegisterProtocol(ctx context.Context, id vda5050.Identity, adapterName, version string) (*Vehicle, error) {
	if err := id.Valid(); err != nil {
		return nil, err
	}
	adapter := f.adapter(adapterName)
	if adapter == nil {
		return nil, fmt.Errorf("vda5050: unknown wire adapter %q", adapterName)
	}
	if version == "" {
		versions := adapter.SupportedVersions()
		if len(versions) != 0 {
			version = versions[0]
		}
	}
	f.mu.Lock()
	v, ok := f.vehicles[id.String()]
	if !ok {
		v = newVehicle(id, f.headers, adapter, version)
		f.vehicles[id.String()] = v
	}
	started := f.started
	f.mu.Unlock()
	var previous vda5050.WireAdapter
	if ok {
		previous, _ = v.wireProtocol()
		v.setProtocol(adapter, version)
	}

	if !ok {
		f.log.Infof("[vda5050] registered vehicle %s", id)
	}
	// With discovery on, the wildcard subscription already covers this
	// vehicle; adding a specific one would only duplicate deliveries.
	if !started || !f.Enabled() || f.opts.Discover {
		return v, nil
	}
	switch {
	case !ok:
	case previous != nil && previous.Name() != adapter.Name():
		// A changed wire profile listens on different topics, or decodes the
		// same ones differently: drop the old filters and subscribe afresh.
		// Shared filters are dropped too, since the broker would otherwise
		// keep the old adapter's handler next to the new one. connection and
		// factsheet are retained, so the broker replays them on resubscribe.
		for _, sub := range previous.VehicleSubscriptions(id) {
			f.unsubscribe(ctx, sub.Filter)
		}
		f.log.Infof("[vda5050] %s wire protocol %s -> %s", id, previous.Name(), adapter.Name())
	default:
		return v, nil
	}
	if err := f.subscribeVehicle(ctx, id); err != nil {
		return v, err
	}
	return v, nil
}

func (f *Fleet) adapter(name string) vda5050.WireAdapter {
	f.mu.RLock()
	defer f.mu.RUnlock()
	for _, adapter := range f.adapters {
		if adapter.Name() == name {
			return adapter
		}
	}
	return nil
}

// adapterList returns a copy of the wire adapters, safe to range over while
// another goroutine adds one.
func (f *Fleet) adapterList() []vda5050.WireAdapter {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return append([]vda5050.WireAdapter(nil), f.adapters...)
}

// AddAdapter makes a wire adapter available to RegisterProtocol after the
// fleet was built, such as a vehicle's own message format stored with its
// device rather than in the deployment's configuration. An adapter whose
// name is already known is left as it is, so adding the same format again
// is a no-op. With discovery on, its wildcard subscriptions are installed
// once the fleet has started.
func (f *Fleet) AddAdapter(ctx context.Context, adapter vda5050.WireAdapter) error {
	if adapter == nil || adapter.Name() == "" {
		return errors.New("vda5050: wire adapter needs a name")
	}
	if err := validateTopics(adapter); err != nil {
		return err
	}
	f.mu.Lock()
	for _, existing := range f.adapters {
		if existing.Name() == adapter.Name() {
			f.mu.Unlock()
			return nil
		}
	}
	f.adapters = append(f.adapters, adapter)
	subscribe := f.started && f.opts.Discover && f.Enabled()
	f.mu.Unlock()
	if !subscribe {
		return nil
	}
	for _, sub := range adapter.Subscriptions() {
		if err := f.subscribe(ctx, adapter, sub); err != nil {
			return err
		}
	}
	return nil
}

// Deregister removes a vehicle and its subscriptions.
func (f *Fleet) Deregister(ctx context.Context, id vda5050.Identity) {
	f.mu.Lock()
	v := f.vehicles[id.String()]
	delete(f.vehicles, id.String())
	f.mu.Unlock()
	if v == nil {
		return
	}
	f.headers.Reset(id)
	for _, adapter := range f.adapterList() {
		if a, ok := adapter.(interface{ Forget(vda5050.Identity) }); ok {
			a.Forget(id)
		}
	}

	if f.Enabled() && !f.opts.Discover {
		if adapter, _ := v.wireProtocol(); adapter != nil {
			for _, sub := range adapter.VehicleSubscriptions(id) {
				f.unsubscribe(ctx, sub.Filter)
			}
		}
	}
	f.log.Infof("[vda5050] deregistered vehicle %s", id)
}

func (f *Fleet) subscribeVehicle(ctx context.Context, id vda5050.Identity) error {
	v := f.Vehicle(id)
	if v == nil {
		return ErrNotRegistered
	}
	adapter, _ := v.wireProtocol()
	if adapter == nil {
		return errors.New("vda5050: vehicle has no wire adapter")
	}
	for _, sub := range adapter.VehicleSubscriptions(id) {
		if err := f.subscribe(ctx, adapter, sub); err != nil {
			return err
		}
	}
	return nil
}

// Vehicle returns a registered vehicle, or nil.
func (f *Fleet) Vehicle(id vda5050.Identity) *Vehicle {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.vehicles[id.String()]
}

// Vehicles returns every known vehicle, ordered by identity so that callers
// rendering a fleet view get a stable list rather than Go's randomised map
// iteration order.
func (f *Fleet) Vehicles() []*Vehicle {
	f.mu.RLock()
	out := make([]*Vehicle, 0, len(f.vehicles))
	for _, v := range f.vehicles {
		out = append(out, v)
	}
	f.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool { return out[i].ID.String() < out[j].ID.String() })
	return out
}

// ---------------------------------------------------------------------------
// Publishing
// ---------------------------------------------------------------------------

// ErrNotRegistered is returned when publishing to an unknown vehicle.
var ErrNotRegistered = errors.New("vda5050: vehicle is not registered with this fleet control")

// SendOrder publishes an order. Build it with the vehicle's OrderTracker so
// that orderId, orderUpdateId, sequence IDs and the base/horizon split are
// consistent with what has already been sent.
func (f *Fleet) SendOrder(ctx context.Context, id vda5050.Identity, o *vda5050.Order) error {
	return f.publish(ctx, id, vda5050.TopicOrder, o)
}

// ExtendOrder releases more of a vehicle's active order (see
// OrderTracker.Extend) and publishes the update. If the publish fails the
// tracker is left as it was, so a retry resends the same orderUpdateId
// instead of one the vehicle would reject as skipping an update. Prefer it to
// Orders.Extend followed by SendOrder.
func (f *Fleet) ExtendOrder(ctx context.Context, id vda5050.Identity, route vda5050.Route, releaseThrough int) (*vda5050.Order, error) {
	v := f.Vehicle(id)
	if v == nil {
		return nil, fmt.Errorf("%w: %s", ErrNotRegistered, id)
	}
	return v.Orders.ExtendAndPublish(route, releaseThrough, func(o *vda5050.Order) error {
		return f.SendOrder(ctx, id, o)
	})
}

// SendInstantActions publishes one or more instant actions.
func (f *Fleet) SendInstantActions(ctx context.Context, id vda5050.Identity, actions ...vda5050.InstantAction) error {
	if len(actions) == 0 {
		return nil
	}
	msg := &vda5050.InstantActions{Actions: actions}
	f.headers.NewHeader(id, vda5050.TopicInstantActions).ApplyInstantActions(msg)
	return f.publish(ctx, id, vda5050.TopicInstantActions, msg)
}

// SendZoneSet publishes a zone set (§6.4, new in 3.0). Zones let fleet
// control shape vehicle behaviour by area — blocked regions, speed limits,
// one-way corridors — without encoding it into every edge of every order.
func (f *Fleet) SendZoneSet(ctx context.Context, id vda5050.Identity, zs vda5050.ZoneSet) error {
	msg := &vda5050.ZoneSetMessage{ZoneSet: zs}
	f.headers.NewHeader(id, vda5050.TopicZoneSet).ApplyZoneSet(msg)
	return f.publish(ctx, id, vda5050.TopicZoneSet, msg)
}

// SendResponses answers requests a vehicle raised in its state (§6.9).
func (f *Fleet) SendResponses(ctx context.Context, id vda5050.Identity, responses ...vda5050.Response) error {
	if len(responses) == 0 {
		return nil
	}
	msg := &vda5050.Responses{Responses: responses}
	f.headers.NewHeader(id, vda5050.TopicResponses).ApplyResponses(msg)
	return f.publish(ctx, id, vda5050.TopicResponses, msg)
}

// CancelOrder cancels a vehicle's active order and marks its tracker so that
// no further updates are sent for that orderId (§6.1.3.1). The order is not
// finished until the vehicle reports the cancelOrder action FINISHED.
func (f *Fleet) CancelOrder(ctx context.Context, id vda5050.Identity) error {
	v := f.Vehicle(id)
	if v == nil {
		return ErrNotRegistered
	}
	action, err := v.Orders.Cancel()
	if err != nil {
		return err
	}
	return f.SendInstantActions(ctx, id, action)
}

// Pause and Resume drive the mandatory startPause/stopPause instant actions.
func (f *Fleet) Pause(ctx context.Context, id vda5050.Identity) error {
	return f.SendInstantActions(ctx, id, vda5050.StartPause())
}

// Resume lifts a pause applied with Pause.
func (f *Fleet) Resume(ctx context.Context, id vda5050.Identity) error {
	return f.SendInstantActions(ctx, id, vda5050.StopPause())
}

// RequestFactsheet asks a vehicle to republish its factsheet.
func (f *Fleet) RequestFactsheet(ctx context.Context, id vda5050.Identity) error {
	return f.SendInstantActions(ctx, id, vda5050.FactsheetRequest())
}

// RequestState asks a vehicle to publish a state message immediately rather
// than waiting for its next scheduled one.
func (f *Fleet) RequestState(ctx context.Context, id vda5050.Identity) error {
	return f.SendInstantActions(ctx, id, vda5050.StateRequest())
}

func (f *Fleet) publish(ctx context.Context, id vda5050.Identity, topic vda5050.Topic, msg any) error {
	if !f.Enabled() {
		return transport.ErrDisabled
	}
	v := f.Vehicle(id)
	if v == nil {
		return fmt.Errorf("%w: %s", ErrNotRegistered, id)
	}
	adapter, version := v.wireProtocol()
	if adapter == nil {
		return errors.New("vda5050: vehicle has no wire adapter")
	}
	wire, err := adapter.Encode(id, version, topic, msg)
	if err != nil {
		return err
	}
	if v, ok := adapter.(vda5050.OutgoingValidator); ok && f.opts.ValidateOutgoing {
		if err := v.ValidateOutgoing(version, topic, wire); err != nil {
			return fmt.Errorf("vda5050: not publishing %s to %s: %w", topic, id, err)
		}
	}
	f.log.Debugf("[vda5050] -> %s via %s/%s (%d bytes)", wire.Topic, adapter.Name(), version, len(wire.Payload))
	return f.broker.Publish(ctx, wire.Topic, wire.QoS, wire.Retained, wire.Payload)
}

// ---------------------------------------------------------------------------
// Receiving
// ---------------------------------------------------------------------------

func (f *Fleet) handler(adapter vda5050.WireAdapter, topic vda5050.Topic) transport.Handler {
	return func(m transport.Message) {
		if len(m.Payload) > f.opts.MaxPayloadBytes {
			// At most one warning a minute: a flood must not flood the log.
			now := time.Now().UnixNano()
			if last := f.oversizeLogged.Load(); now-last < int64(time.Minute) || !f.oversizeLogged.CompareAndSwap(last, now) {
				return
			}
			f.log.Warnf("[vda5050] dropping %d-byte message on %s: larger than %d bytes", len(m.Payload), m.Topic, f.opts.MaxPayloadBytes)
			return
		}
		// Replayed state and position are not live observations. Do not let
		// them refresh online status, advance orders or answer old requests.
		if m.Retained && (topic == vda5050.TopicState || topic == vda5050.TopicVisualization) {
			return
		}
		decoded, err := adapter.Decode(m.Topic, m.Payload)
		if err != nil {
			// Another system's traffic on a shared broker; ignore quietly.
			f.log.Debugf("[vda5050] ignoring message on %s: %v", m.Topic, err)
			return
		}
		if decoded.Topic != topic {
			return
		}
		if f.opts.ValidateIncoming && adapter.Name() == "vda5050-v3" {
			if err := vda5050.ValidateRaw(topic, decoded.Payload); err != nil {
				f.log.Warnf("[vda5050] %s from %s does not match the schema, processing anyway: %v", topic, decoded.Identity, err)
			}
		}
		canonical := transport.Message{Topic: m.Topic, Payload: decoded.Payload, Retained: m.Retained}
		if err := f.dispatch(decoded.Identity, topic, canonical, adapter, decoded.Version); err != nil {
			f.log.Errorf("[vda5050] handling %s from %s: %v", topic, decoded.Identity, err)
		}
	}
}

func (f *Fleet) dispatch(id vda5050.Identity, topic vda5050.Topic, m transport.Message, adapter vda5050.WireAdapter, version string) error {
	v := f.Vehicle(id)
	if v == nil {
		if !f.opts.Discover {
			// Not ours to manage.
			return nil
		}
		var err error
		v, err = f.RegisterProtocol(context.Background(), id, adapter.Name(), version)
		if err != nil {
			return err
		}
		f.log.Infof("[vda5050] discovered vehicle %s", id)
	}
	v.setProtocol(adapter, version)

	switch topic {
	case vda5050.TopicState:
		var s vda5050.State
		if err := json.Unmarshal(m.Payload, &s); err != nil {
			return fmt.Errorf("decoding state: %w", err)
		}
		v.mu.Lock()
		if !v.stateSeq.admit(s.HeaderID, s.Timestamp) {
			v.mu.Unlock()
			f.log.Debugf("[vda5050] dropping out-of-order state %d from %s", s.HeaderID, id)
			return nil
		}
		v.state, v.stateAt, v.statePrev = &s, time.Now(), false
		// A vehicle that has never sent a connection message at all, but
		// publishes live state, is connected: some implementations publish
		// ONLINE once without the retain flag, so a fleet control started
		// after them never sees it. A retained state may be old and proves
		// nothing, and a vehicle that did report its connection is left to
		// that report (and the last will).
		inferred := v.connAt.IsZero()
		if inferred {
			v.conn, v.connAt = vda5050.ConnectionStateOnline, time.Now()
		}
		v.mu.Unlock()
		if inferred {
			f.log.Infof("[vda5050] %s connection -> ONLINE (live state, no connection message)", id)
			if f.opts.OnConnection != nil {
				f.opts.OnConnection(v, vda5050.ConnectionStateOnline)
			}
		}
		f.answerRequests(v, &s)
		if f.opts.OnState != nil {
			f.opts.OnState(v, &s)
		}

	case vda5050.TopicConnection:
		var c vda5050.Connection
		if err := json.Unmarshal(m.Payload, &c); err != nil {
			return fmt.Errorf("decoding connection: %w", err)
		}
		v.mu.Lock()
		// CONNECTIONBROKEN is the vehicle's last will: composed when it
		// connected and published by the broker when that connection dies,
		// so it always carries an older headerId and timestamp than what the
		// vehicle sent since. It is never stale for that reason, and dropping
		// it would leave a dead vehicle ONLINE. It does not move the sequence,
		// so the vehicle's next message is still compared with its last one.
		lastWill := c.ConnectionState == vda5050.ConnectionStateConnectionBroken
		// A change of state under the same headerId (OFFLINE then ONLINE
		// from a vehicle whose clock went back) is news, not a duplicate:
		// dropping it would leave the vehicle in its old state. A change
		// away from the last will is left to the sequence, so a replay
		// cannot revive a dead vehicle.
		changed := c.ConnectionState != v.conn && v.conn != vda5050.ConnectionStateConnectionBroken
		if !lastWill && !v.connSeq.admit(c.HeaderID, c.Timestamp) &&
			!(changed && v.connSeq.admitSameHeader(c.HeaderID, c.Timestamp)) {
			v.mu.Unlock()
			f.log.Debugf("[vda5050] dropping out-of-order connection %d from %s", c.HeaderID, id)
			return nil
		}
		prev := v.conn
		if !prev.IsConnected() && c.ConnectionState.IsConnected() && !v.connAt.IsZero() {
			// A new connection can start with a reset clock and sequence.
			// stateAt is kept: it is when the vehicle was last heard, which
			// StateAge reports until the new session's first state. That
			// state is from the previous session, so it does not count as
			// live until the new session reports.
			v.stateSeq = headerSeq{}
			v.statePrev = v.state != nil
		}
		v.conn, v.connAt = c.ConnectionState, time.Now()
		v.mu.Unlock()
		if prev != c.ConnectionState {
			f.log.Infof("[vda5050] %s connection %s -> %s", id, prev, c.ConnectionState)
		}
		if f.opts.OnConnection != nil {
			f.opts.OnConnection(v, c.ConnectionState)
		}

	case vda5050.TopicFactsheet:
		var fs vda5050.Factsheet
		if err := json.Unmarshal(m.Payload, &fs); err != nil {
			return fmt.Errorf("decoding factsheet: %w", err)
		}
		v.mu.Lock()
		v.factsheet, v.factsheetAt = &fs, time.Now()
		v.mu.Unlock()
		f.log.Infof("[vda5050] %s factsheet: series=%q class=%s kinematics=%s protocol=%s",
			id, fs.TypeSpecification.SeriesName, fs.TypeSpecification.MobileRobotClass,
			fs.TypeSpecification.MobileRobotKinematics, fs.Version)
		if f.opts.OnFactsheet != nil {
			f.opts.OnFactsheet(v, &fs)
		}

	case vda5050.TopicVisualization:
		var vis vda5050.Visualization
		if err := json.Unmarshal(m.Payload, &vis); err != nil {
			return fmt.Errorf("decoding visualization: %w", err)
		}
		v.mu.Lock()
		v.vis, v.visAt = &vis, time.Now()
		v.mu.Unlock()
		if f.opts.OnVisualization != nil {
			f.opts.OnVisualization(v, &vis)
		}
	}
	return nil
}

// decidable reports whether a request in this state still wants a decision
// from the fleet control.
//
// REQUESTED always does. QUEUED and GRANTED do only when the fleet control
// asked to review them, which is what makes revocation and lease extension
// possible. REJECTED, REVOKED and EXPIRED are terminal: the vehicle is about
// to drop the request from its state, and answering again would churn it.
func (f *Fleet) decidable(status vda5050.RequestStatus) bool {
	switch status {
	case vda5050.RequestStatusRequested:
		return true
	case vda5050.RequestStatusQueued, vda5050.RequestStatusGranted:
		return f.opts.ReviewActiveRequests
	}
	return false
}

// answerRequests replies to zone and corridor requests carried in a state
// message (§6.9).
func (f *Fleet) answerRequests(v *Vehicle, s *vda5050.State) {
	if f.opts.OnZoneRequest == nil && f.opts.OnEdgeRequest == nil {
		return
	}
	var responses []vda5050.Response

	if f.opts.OnZoneRequest != nil {
		for _, r := range s.ZoneRequests {
			if !f.decidable(r.RequestStatus) {
				continue
			}
			if resp, ok := toResponse(r.RequestID, f.opts.OnZoneRequest(v, r)); ok {
				responses = append(responses, resp)
			}
		}
	}
	if f.opts.OnEdgeRequest != nil {
		for _, r := range s.EdgeRequests {
			if !f.decidable(r.RequestStatus) {
				continue
			}
			if resp, ok := toResponse(r.RequestID, f.opts.OnEdgeRequest(v, r)); ok {
				responses = append(responses, resp)
			}
		}
	}
	if len(responses) == 0 {
		return
	}
	if err := f.SendResponses(context.Background(), v.ID, responses...); err != nil {
		f.log.Errorf("[vda5050] answering requests from %s: %v", v.ID, err)
	}
}

// RevokeRequests withdraws permissions the fleet control granted earlier
// (§6.9). The vehicle reacts according to the releaseLossBehavior defined for
// the resource: stopping, continuing, or evacuating a zone; returning to the
// predefined trajectory of an edge.
//
// A revoked grant is not instantaneous. The fleet control "shall assume a
// REVOKED request as still being GRANTED until the requestStatus of the
// mobile robot is set to REVOKED", so the space stays committed until the
// vehicle's own state confirms it has let go.
func (f *Fleet) RevokeRequests(ctx context.Context, id vda5050.Identity, requestIDs ...string) error {
	if len(requestIDs) == 0 {
		return nil
	}
	responses := make([]vda5050.Response, 0, len(requestIDs))
	for _, rid := range requestIDs {
		responses = append(responses, vda5050.Response{
			RequestID: rid,
			GrantType: vda5050.GrantTypeRevoked,
		})
	}
	return f.SendResponses(ctx, id, responses...)
}

// ExtendLease re-grants a request with a later expiry (§6.9). Sending an
// updated response with the same requestId and a new leaseExpiry is the only
// way to keep a vehicle inside a RELEASE zone past its original lease.
func (f *Fleet) ExtendLease(ctx context.Context, id vda5050.Identity, requestID string, until time.Time) error {
	resp, ok := toResponse(requestID, Grant(until))
	if !ok {
		return errors.New("vda5050: lease extension needs a grant decision")
	}
	return f.SendResponses(ctx, id, resp)
}

func toResponse(requestID string, d Decision) (vda5050.Response, bool) {
	if d.Grant == "" {
		return vda5050.Response{}, false
	}
	r := vda5050.Response{RequestID: requestID, GrantType: d.Grant}
	// A lease is only meaningful on a grant; §7.5 restricts leaseExpiry to
	// responses that grant a request.
	if d.Grant == vda5050.GrantTypeGranted && !d.LeaseExpiry.IsZero() {
		r.LeaseExpiry = vda5050.Str(vda5050.Timestamp(d.LeaseExpiry))
	}
	return r, true
}
