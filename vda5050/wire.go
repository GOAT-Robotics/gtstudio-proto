package vda5050

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
)

// WireAdapter is the MQTT wire-format boundary for a robot protocol revision
// or vendor profile. Fleet control works only with the canonical VDA 3 model;
// adapters translate messages at ingress and egress. A future protocol can
// implement this interface without leaking its wire model into backend or
// herdIQ.
type WireAdapter interface {
	Name() string
	SupportedVersions() []string
	Subscriptions() []WireSubscription
	VehicleSubscriptions(Identity) []WireSubscription
	Decode(wireTopic string, payload []byte) (DecodedWireMessage, error)
	Encode(id Identity, version string, topic Topic, canonical any) (WireMessage, error)
}

// OutgoingValidator is implemented by wire adapters that can check an
// encoded message against the official schema of the version it was encoded
// for. The fleet control calls it after Encode when Options.ValidateOutgoing
// is set. V3WireAdapter does not need it: its Encode always validates.
type OutgoingValidator interface {
	ValidateOutgoing(version string, topic Topic, msg WireMessage) error
}

type WireSubscription struct {
	Filter string
	Topic  Topic
	QoS    byte
}

type WireMessage struct {
	Topic    string
	Payload  []byte
	QoS      byte
	Retained bool
}

type DecodedWireMessage struct {
	Identity Identity
	Topic    Topic
	Version  string
	Payload  []byte // canonical JSON
}

// V3WireAdapter implements the native VDA 5050 3.0.0 wire format.
type V3WireAdapter struct{ Scheme TopicScheme }

func NewV3WireAdapter(prefix string) *V3WireAdapter {
	return &V3WireAdapter{Scheme: NewTopicScheme(prefix)}
}

func (a *V3WireAdapter) Name() string                { return "vda5050-v3" }
func (a *V3WireAdapter) SupportedVersions() []string { return []string{ProtocolVersion} }

func (a *V3WireAdapter) Subscriptions() []WireSubscription {
	return wireSubscriptions(a.Scheme, Identity{}, true, RobotTopics, nil)
}

func (a *V3WireAdapter) VehicleSubscriptions(id Identity) []WireSubscription {
	return wireSubscriptions(a.Scheme, id, false, RobotTopics, nil)
}

func (a *V3WireAdapter) Decode(wireTopic string, payload []byte) (DecodedWireMessage, error) {
	id, topic, err := a.Scheme.Parse(wireTopic)
	if err != nil {
		return DecodedWireMessage{}, err
	}
	var h struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(payload, &h); err != nil {
		return DecodedWireMessage{}, err
	}
	// Any 3.x.y: minor and patch releases are backward compatible, so a
	// vehicle on 3.1.0 is still driven with the 3.0.0 model.
	if !IsV3Version(h.Version) {
		return DecodedWireMessage{}, fmt.Errorf("vda5050: v3 adapter received version %q", h.Version)
	}
	return DecodedWireMessage{Identity: id, Topic: topic, Version: h.Version, Payload: payload}, nil
}

// Encode marshals a canonical message and always validates it against the
// 3.0.0 schema (through ValidateWire), whatever the fleet's options say. A
// vehicle that reported any 3.x.y version is sent 3.0.0 messages.
func (a *V3WireAdapter) Encode(id Identity, version string, topic Topic, canonical any) (WireMessage, error) {
	if version != "" && !IsV3Version(version) {
		return WireMessage{}, fmt.Errorf("vda5050: v3 adapter cannot encode version %q", version)
	}
	payload, err := json.Marshal(canonical)
	if err != nil {
		return WireMessage{}, fmt.Errorf("vda5050: marshalling %s message: %w", topic, err)
	}
	if err := ValidateWire(ProtocolVersion, topic, payload); err != nil {
		return WireMessage{}, err
	}
	return WireMessage{Topic: a.Scheme.Build(id, topic), Payload: payload, QoS: topic.QoS(), Retained: topic.Retained()}, nil
}

// Validate checks the adapter's topic levels (see ValidateTopicPrefix).
func (a *V3WireAdapter) Validate() error { return a.Scheme.Validate() }

// V2WireOptions describes a standards-compliant VDA 2.x topic layout or a
// vendor dialect. The canonical model is never changed by these options.
type V2WireOptions struct {
	Name                   string
	Prefix                 string
	InterfaceName          string
	VersionLevel           string
	DefaultVersion         string
	TopicAliases           map[Topic]string
	HeaderVersionPrefix    string
	NumericConnectionState map[int]ConnectionState
	// OriginalV200Schema targets vehicles built against the JSON schemas first
	// published with 2.0.0, which VDA corrected in 2024 without changing the
	// specification: actionName instead of actionType in instantActions,
	// allowedDeviationXy instead of allowedDeviationXY, and no orientationType.
	OriginalV200Schema bool
}

// V2WireAdapter supports both 2.0.0 and the backward-compatible 2.1.0.
// The exact version is retained per vehicle and used for outbound messages.
type V2WireAdapter struct {
	opts V2WireOptions

	// VDA 2 reports instant actions inside actionStates; VDA 3 reports them in
	// instantActionStates. The actionIds sent as instant actions are remembered
	// per vehicle so state can be split the way canonical consumers expect.
	mu      sync.Mutex
	instant map[Identity][]string
}

// v2InstantActionMemory bounds the remembered instant actionIds per vehicle.
// A vehicle reports an instant action until its next order clears it, so only
// recent ids matter.
const v2InstantActionMemory = 128

func NewV2WireAdapter(opts V2WireOptions) *V2WireAdapter {
	if opts.Name == "" {
		opts.Name = "vda5050-v2"
	}
	if opts.InterfaceName == "" {
		opts.InterfaceName = "uagv"
	}
	if opts.VersionLevel == "" {
		opts.VersionLevel = "v2"
	}
	opts.Prefix = strings.Trim(opts.Prefix, "/")
	return &V2WireAdapter{opts: opts, instant: make(map[Identity][]string)}
}

func (a *V2WireAdapter) rememberInstantActions(id Identity, actions []any) {
	a.mu.Lock()
	defer a.mu.Unlock()
	ids := a.instant[id]
	for _, item := range actions {
		if actionID := stringValue(object(item)["actionId"]); actionID != "" {
			ids = append(ids, actionID)
		}
	}
	if len(ids) > v2InstantActionMemory {
		ids = append([]string(nil), ids[len(ids)-v2InstantActionMemory:]...)
	}
	a.instant[id] = ids
}

// Forget drops what the adapter remembers about a vehicle. The fleet control
// calls it on deregistration so a long-running process does not keep state
// for vehicles that are gone.
func (a *V2WireAdapter) Forget(id Identity) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.instant, id)
}

// splitInstantActionStates moves the states of instant actions sent by this
// fleet control from actionStates into the canonical instantActionStates.
func (a *V2WireAdapter) splitInstantActionStates(id Identity, body map[string]any) {
	a.mu.Lock()
	sent := make(map[string]bool, len(a.instant[id]))
	for _, actionID := range a.instant[id] {
		sent[actionID] = true
	}
	a.mu.Unlock()
	order := []any{}
	instant := array(body["instantActionStates"])
	if instant == nil {
		instant = []any{}
	}
	for _, item := range array(body["actionStates"]) {
		if sent[stringValue(object(item)["actionId"])] {
			instant = append(instant, item)
		} else {
			order = append(order, item)
		}
	}
	body["actionStates"], body["instantActionStates"] = order, instant
}

func (a *V2WireAdapter) Name() string { return a.opts.Name }
func (a *V2WireAdapter) SupportedVersions() []string {
	return []string{"2.0.0", "2.1.0"}
}

var v2RobotTopics = []Topic{TopicState, TopicVisualization, TopicConnection, TopicFactsheet}

func (a *V2WireAdapter) Subscriptions() []WireSubscription {
	return a.subscriptions(Identity{}, true)
}

func (a *V2WireAdapter) VehicleSubscriptions(id Identity) []WireSubscription {
	return a.subscriptions(id, false)
}

func (a *V2WireAdapter) subscriptions(id Identity, wildcard bool) []WireSubscription {
	out := make([]WireSubscription, 0, len(v2RobotTopics))
	for _, topic := range v2RobotTopics {
		wireName := a.wireTopicName(topic)
		parts := a.leadingLevels()
		if wildcard {
			parts = append(parts, "+", "+", wireName)
		} else {
			parts = append(parts, id.Manufacturer, id.SerialNumber, wireName)
		}
		out = append(out, WireSubscription{Filter: strings.Join(parts, "/"), Topic: topic, QoS: topic.QoS()})
	}
	return out
}

func (a *V2WireAdapter) leadingLevels() []string {
	levels := []string{}
	if a.opts.Prefix != "" {
		levels = append(levels, strings.Split(a.opts.Prefix, "/")...)
	}
	return append(levels, a.opts.InterfaceName, a.opts.VersionLevel)
}

func (a *V2WireAdapter) parseTopic(wireTopic string) (Identity, Topic, error) {
	parts := strings.Split(strings.Trim(wireTopic, "/"), "/")
	lead := a.leadingLevels()
	if len(parts) != len(lead)+3 {
		return Identity{}, "", errors.New("topic does not match adapter")
	}
	for i := range lead {
		if parts[i] != lead[i] {
			return Identity{}, "", errors.New("topic does not match adapter")
		}
	}
	wireName := parts[len(parts)-1]
	topic := Topic(wireName)
	for canonical, alias := range a.opts.TopicAliases {
		if wireName == alias {
			topic = canonical
			break
		}
	}
	known := false
	for _, candidate := range v2RobotTopics {
		known = known || candidate == topic
	}
	if !known {
		return Identity{}, "", fmt.Errorf("unsupported VDA 2 topic %q", wireName)
	}
	id := Identity{Manufacturer: parts[len(lead)], SerialNumber: parts[len(lead)+1]}
	return id, topic, id.Valid()
}

func (a *V2WireAdapter) Decode(wireTopic string, payload []byte) (DecodedWireMessage, error) {
	id, topic, err := a.parseTopic(wireTopic)
	if err != nil {
		return DecodedWireMessage{}, err
	}
	var body map[string]any
	if err := json.Unmarshal(payload, &body); err != nil {
		return DecodedWireMessage{}, fmt.Errorf("vda5050: decoding %s: %w", topic, err)
	}
	version := normalizeV2Version(stringValue(body["version"]))
	if version == "" {
		// A configured dialect may omit the header version. Its explicit
		// default supplies the version; standard VDA messages remain strict.
		version = normalizeV2Version(a.opts.DefaultVersion)
	}
	if version != "2.0.0" && version != "2.1.0" {
		return DecodedWireMessage{}, fmt.Errorf("vda5050: unsupported VDA 2 version %q", body["version"])
	}
	body["version"] = version
	body["manufacturer"] = id.Manufacturer
	body["serialNumber"] = id.SerialNumber
	if err := a.toCanonical(topic, body); err != nil {
		return DecodedWireMessage{}, err
	}
	if topic == TopicState {
		a.splitInstantActionStates(id, body)
	}
	canonical, err := json.Marshal(body)
	if err != nil {
		return DecodedWireMessage{}, err
	}
	return DecodedWireMessage{Identity: id, Topic: topic, Version: version, Payload: canonical}, nil
}

func (a *V2WireAdapter) toCanonical(topic Topic, body map[string]any) error {
	switch topic {
	case TopicState:
		rename(body, "agvPosition", "mobileRobotPosition")
		rename(body, "batteryState", "powerSupply")
		if p := object(body["mobileRobotPosition"]); p != nil {
			rename(p, "positionInitialized", "localized")
		}
		if p := object(body["powerSupply"]); p != nil {
			rename(p, "batteryCharge", "stateOfCharge")
			rename(p, "reach", "range")
		}
		if s := object(body["safetyState"]); s != nil {
			rename(s, "eStop", "activeEmergencyStop")
			// VDA 3 dropped AUTOACK. It signals a bumper or protective-field
			// stop that clears itself, which VDA 3 reports as fieldViolation.
			// The mapping is deliberate: mapping AUTOACK to a VDA 3 e-stop
			// (MANUAL/REMOTE) would report a latched stop that needs an
			// acknowledgement the vehicle does not need; NONE alone would hide
			// the stop. NONE plus fieldViolation keeps it visible as what it
			// is, a self-clearing safety-field stop.
			if s["activeEmergencyStop"] == "AUTOACK" {
				s["activeEmergencyStop"] = string(ActiveEmergencyStopNone)
				s["fieldViolation"] = true
			}
		}
		if body["operatingMode"] == "TEACHIN" {
			body["operatingMode"] = string(OperatingModeTeachIn)
		}
		for _, item := range array(body["actionStates"]) {
			if action := object(item); action != nil {
				rename(action, "actionDescription", "actionDescriptor")
				rename(action, "resultDescription", "actionResult")
				canonicalV2ActionType(action)
			}
		}
		for _, item := range array(body["nodeStates"]) {
			if state := object(item); state != nil {
				rename(state, "nodeDescription", "nodeDescriptor")
			}
		}
		for _, item := range array(body["edgeStates"]) {
			if state := object(item); state != nil {
				rename(state, "edgeDescription", "edgeDescriptor")
			}
		}
		for _, item := range array(body["information"]) {
			if info := object(item); info != nil {
				rename(info, "infoDescription", "infoDescriptor")
			}
		}
		for _, item := range array(body["errors"]) {
			if e := object(item); e != nil {
				if t, ok := e["errorType"].(string); ok {
					if canonical, known := v2ErrorTypes[t]; known {
						e["errorType"] = canonical
					}
				}
			}
		}
	case TopicVisualization:
		rename(body, "agvPosition", "mobileRobotPosition")
		if p := object(body["mobileRobotPosition"]); p != nil {
			rename(p, "positionInitialized", "localized")
		}
	case TopicConnection:
		if n, ok := numberAsInt(body["connectionState"]); ok {
			state, exists := a.opts.NumericConnectionState[n]
			if !exists {
				return fmt.Errorf("vda5050: %s unknown numeric connectionState %d", a.Name(), n)
			}
			body["connectionState"] = string(state)
		}
		if body["connectionState"] == "CONNECTIONBROKEN" {
			body["connectionState"] = string(ConnectionStateConnectionBroken)
		}
		if _, ok := body["headerId"]; !ok {
			body["headerId"] = float64(0)
		}
	case TopicFactsheet:
		rename(body, "agvGeometry", "mobileRobotGeometry")
		rename(body, "vehicleConfig", "mobileRobotConfiguration")
		// Some implementations wrap these sections in a same-named object.
		unwrap(body, "protocolFeatures")
		unwrap(body, "protocolLimits")
		if geometry := object(body["mobileRobotGeometry"]); geometry != nil {
			for _, item := range array(geometry["envelopes2d"]) {
				if envelope := object(item); envelope != nil {
					rename(envelope, "set", "envelope2dId")
					rename(envelope, "polygonPoints", "vertices")
				}
			}
		}
		if ts := object(body["typeSpecification"]); ts != nil {
			rename(ts, "agvKinematic", "mobileRobotKinematics")
			rename(ts, "agvClass", "mobileRobotClass")
			rename(ts, "maxLoadMass", "maximumLoadMass")
		}
		if physical := object(body["physicalParameters"]); physical != nil {
			rename(physical, "speedMin", "minimumSpeed")
			rename(physical, "speedMax", "maximumSpeed")
			rename(physical, "accelerationMax", "maximumAcceleration")
			rename(physical, "decelerationMax", "maximumDeceleration")
			rename(physical, "heightMin", "minimumHeight")
			rename(physical, "heightMax", "maximumHeight")
		}
		if limits := object(body["protocolLimits"]); limits != nil {
			rename(limits, "maxStringLens", "maximumStringLengths")
			rename(limits, "maxArrayLens", "maximumArrayLengths")
			if strings := object(limits["maximumStringLengths"]); strings != nil {
				rename(strings, "msgLen", "maximumMessageLength")
				rename(strings, "topicSerialLen", "maximumTopicSerialLength")
				rename(strings, "topicElemLen", "maximumTopicElementLength")
				rename(strings, "idLen", "maximumIdLength")
				rename(strings, "loadIdLen", "maximumLoadIdLength")
			}
			if timing := object(limits["timing"]); timing != nil {
				rename(timing, "minOrderInterval", "minimumOrderInterval")
				rename(timing, "minStateInterval", "minimumStateInterval")
			}
		}
		if pf := object(body["protocolFeatures"]); pf != nil {
			rename(pf, "agvActions", "mobileRobotActions")
			for _, item := range array(pf["mobileRobotActions"]) {
				if action := object(item); action != nil {
					rename(action, "resultDescription", "actionResult")
					canonicalV2ActionType(action)
					for _, p := range array(action["actionParameters"]) {
						// VDA 3 folds FLOAT into NUMBER; some implementations
						// write INT for INTEGER.
						if param := object(p); param != nil {
							switch param["valueDataType"] {
							case "FLOAT":
								param["valueDataType"] = string(ValueDataTypeNumber)
							case "INT":
								param["valueDataType"] = string(ValueDataTypeInteger)
							}
						}
					}
					if _, ok := action["pauseAllowed"]; !ok {
						action["pauseAllowed"] = false
					}
					if _, ok := action["cancelAllowed"]; !ok {
						action["cancelAllowed"] = false
					}
				}
			}
		}
	}
	return nil
}

// v2ErrorTypes maps the camelCase error types of VDA 2.x (and the vehicles
// built on it) to their VDA 3 names, so an order rejection is recognised as one.
// Without this a refused order leaves no nodes behind and reads as finished.
var v2ErrorTypes = map[string]string{
	"noRouteError":     ErrNoRouteToTarget,
	"validationError":  ErrValidationFailure,
	"orderError":       ErrInvalidOrder,
	"orderActionError": ErrInvalidOrderAction,
	"orderUpdateError": ErrOutdatedOrderUpdate,
}

// unwrap replaces body[key] with body[key][key] when that is its only field,
// e.g. {"protocolFeatures": {"protocolFeatures": {...}}}.
func unwrap(body map[string]any, key string) {
	outer := object(body[key])
	if outer == nil || len(outer) != 1 {
		return
	}
	if inner := object(outer[key]); inner != nil {
		body[key] = inner
	}
}

func (a *V2WireAdapter) Encode(id Identity, version string, topic Topic, canonical any) (WireMessage, error) {
	version = normalizeV2Version(version)
	if version != "2.0.0" && version != "2.1.0" {
		return WireMessage{}, fmt.Errorf("vda5050: VDA 2 adapter cannot encode version %q", version)
	}
	if topic == TopicZoneSet || topic == TopicResponses {
		return WireMessage{}, fmt.Errorf("vda5050: topic %s is unavailable before VDA 3.0.0", topic)
	}
	raw, err := json.Marshal(canonical)
	if err != nil {
		return WireMessage{}, err
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		return WireMessage{}, err
	}
	body["version"] = a.opts.HeaderVersionPrefix + version
	body["manufacturer"], body["serialNumber"] = id.Manufacturer, id.SerialNumber
	if err := fromCanonicalV2(version, version == "2.0.0" && a.opts.OriginalV200Schema, topic, body); err != nil {
		return WireMessage{}, err
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return WireMessage{}, err
	}
	if topic == TopicInstantActions {
		a.rememberInstantActions(id, array(body["actions"]))
	}
	wireName := a.wireTopicName(topic)
	parts := append(a.leadingLevels(), id.Manufacturer, id.SerialNumber, wireName)
	return WireMessage{Topic: strings.Join(parts, "/"), Payload: payload, QoS: topic.QoS(), Retained: topic.Retained()}, nil
}

// ValidateOutgoing checks an encoded order or instantActions message against
// the official VDA 2 schema of its version: 2.1.0, the corrected 2.0.0, or
// the originally published 2.0.0 when OriginalV200Schema is set. Topics a
// fleet control does not send on VDA 2 have no schema here and pass.
func (a *V2WireAdapter) ValidateOutgoing(version string, topic Topic, msg WireMessage) error {
	set := normalizeV2Version(version)
	if set == SchemaSetV200 && a.opts.OriginalV200Schema {
		set = SchemaSetV200Original
	}
	err := ValidateWire(set, topic, msg.Payload)
	if errors.Is(err, ErrNoSchema) {
		return nil
	}
	return err
}

// Validate checks the adapter's topic levels: prefix, interface name,
// version level and topic aliases (see ValidateTopicPrefix).
func (a *V2WireAdapter) Validate() error {
	if err := ValidateTopicPrefix(a.opts.Prefix); err != nil {
		return err
	}
	if err := validPrefixLevel("interface name", a.opts.InterfaceName); err != nil {
		return err
	}
	if err := validPrefixLevel("version level", a.opts.VersionLevel); err != nil {
		return err
	}
	for topic, alias := range a.opts.TopicAliases {
		if alias == "" {
			continue
		}
		if err := validPrefixLevel("alias for "+string(topic), alias); err != nil {
			return err
		}
	}
	return nil
}

func (a *V2WireAdapter) wireTopicName(topic Topic) string {
	if alias := a.opts.TopicAliases[topic]; alias != "" {
		return alias
	}
	return string(topic)
}

// fromCanonicalV2 follows the corrected VDA 2 schemas; original200 selects the
// schemas first published with 2.0.0 (see V2WireOptions.OriginalV200Schema).
func fromCanonicalV2(version string, original200 bool, topic Topic, body map[string]any) error {
	switch topic {
	case TopicOrder:
		delete(body, "orderDescription")
		nodes := array(body["nodes"])
		for _, item := range nodes {
			if node := object(item); node != nil {
				rename(node, "nodeDescriptor", "nodeDescription")
				v2NodePosition(object(node["nodePosition"]), original200)
				v2Actions(array(node["actions"]), original200, false)
			}
		}
		for i, item := range array(body["edges"]) {
			edge := object(item)
			if edge == nil {
				continue
			}
			rename(edge, "edgeDescriptor", "edgeDescription")
			rename(edge, "maximumSpeed", "maxSpeed")
			rename(edge, "maximumMobileRobotHeight", "maxHeight")
			rename(edge, "minimumLoadHandlingDeviceHeight", "minHeight")
			rename(edge, "maximumRotationSpeed", "maxRotationSpeed")
			delete(edge, "reachOrientationBeforeEntering")
			if err := v2EdgeGeometry(edge, version, original200); err != nil {
				return fmt.Errorf("vda5050: edge %v: %w", edge["edgeId"], err)
			}
			if i < len(nodes)-1 {
				edge["startNodeId"] = object(nodes[i])["nodeId"]
				edge["endNodeId"] = object(nodes[i+1])["nodeId"]
			}
			v2Actions(array(edge["actions"]), original200, false)
		}
	case TopicInstantActions:
		v2Actions(array(body["actions"]), original200, true)
	}
	return nil
}

// v2NodePosition converts the VDA 3 deviation ellipse to the VDA 2 radius.
// The smaller semi-axis keeps the vehicle inside the requested ellipse.
func v2NodePosition(position map[string]any, original200 bool) {
	if position == nil {
		return
	}
	key := "allowedDeviationXY"
	if original200 {
		key = "allowedDeviationXy"
	}
	if ellipse := object(position["allowedDeviationXY"]); ellipse != nil {
		delete(position, "allowedDeviationXY")
		a, aok := ellipse["a"].(float64)
		b, bok := ellipse["b"].(float64)
		switch {
		case aok && bok:
			position[key] = math.Min(a, b)
		case aok:
			position[key] = a
		case bok:
			position[key] = b
		}
		return
	}
	rename(position, "allowedDeviationXY", key)
}

// v2EdgeGeometry keeps the edge constraints a VDA 2 version can express and
// rejects those it cannot, rather than silently loosening them.
func v2EdgeGeometry(edge map[string]any, version string, original200 bool) error {
	if original200 {
		// The original 2.0.0 schema interprets orientation tangentially only.
		if edge["orientationType"] == string(OrientationTypeGlobal) && edge["orientation"] != nil {
			return errors.New("GLOBAL orientation is unavailable in the original VDA 2.0.0 schema")
		}
		delete(edge, "orientationType")
	}
	if version == "2.0.0" {
		// 2.0.0 has no corridor; without one the vehicle keeps strictly to
		// its path, which is the tighter constraint.
		delete(edge, "corridor")
		return nil
	}
	corridor := object(edge["corridor"])
	if corridor == nil {
		return nil
	}
	if released, _ := corridor["releaseRequired"].(bool); released {
		return errors.New("corridor release is unavailable before VDA 3.0.0")
	}
	delete(corridor, "releaseRequired")
	delete(corridor, "releaseLossBehavior")
	rename(corridor, "corridorReferencePoint", "corridorRefPoint")
	if corridor["corridorRefPoint"] == "KINEMATIC_CENTER" {
		corridor["corridorRefPoint"] = "KINEMATICCENTER"
	}
	return nil
}

func v2Actions(items []any, original200, instant bool) {
	for _, item := range items {
		action := object(item)
		if action == nil {
			continue
		}
		rename(action, "actionDescriptor", "actionDescription")
		if action["actionType"] == ActionInitializePosition {
			action["actionType"] = "initPosition"
		}
		// SINGLE is VDA 3 only; HARD is the stricter VDA 2 equivalent.
		if action["blockingType"] == string(BlockingTypeSingle) {
			action["blockingType"] = string(BlockingTypeHard)
		}
		if instant && original200 {
			rename(action, "actionType", "actionName")
		}
		delete(action, "retriable")
	}
}

// canonicalV2ActionType reverses the predefined action renamed in VDA 3.
func canonicalV2ActionType(action map[string]any) {
	if action["actionType"] == "initPosition" {
		action["actionType"] = ActionInitializePosition
	}
}

func wireSubscriptions(s TopicScheme, id Identity, wildcard bool, topics []Topic, aliases map[Topic]string) []WireSubscription {
	out := make([]WireSubscription, 0, len(topics))
	for _, topic := range topics {
		filter := s.Build(id, topic)
		if wildcard {
			filter = s.SubscribeAll(topic)
		}
		if alias := aliases[topic]; alias != "" {
			filter = strings.TrimSuffix(filter, string(topic)) + alias
		}
		out = append(out, WireSubscription{Filter: filter, Topic: topic, QoS: topic.QoS()})
	}
	return out
}

func normalizeV2Version(v string) string {
	v = strings.TrimSpace(strings.TrimPrefix(v, "v"))
	if v == "2" || v == "2.0" {
		return "2.0.0"
	}
	if v == "2.1" {
		return "2.1.0"
	}
	return v
}

func rename(m map[string]any, old, next string) {
	if v, ok := m[old]; ok {
		if _, exists := m[next]; !exists {
			m[next] = v
		}
		delete(m, old)
	}
}
func object(v any) map[string]any { m, _ := v.(map[string]any); return m }
func array(v any) []any           { a, _ := v.([]any); return a }
func stringValue(v any) string    { s, _ := v.(string); return s }
func numberAsInt(v any) (int, bool) {
	switch n := v.(type) {
	case float64:
		return int(n), n == float64(int(n))
	case int:
		return n, true
	case json.Number:
		i, err := strconv.Atoi(n.String())
		return i, err == nil
	default:
		return 0, false
	}
}

// DefaultWireAdapters enables only standards-compliant wire formats.
// Deployment-specific dialects are supplied as additional V2WireAdapters.
func DefaultWireAdapters(prefix string) []WireAdapter {
	return []WireAdapter{
		NewV3WireAdapter(prefix),
		NewV2WireAdapter(V2WireOptions{Prefix: prefix}),
	}
}
