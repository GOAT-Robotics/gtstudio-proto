package vda5050

import (
	"bytes"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"sync"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// Schemas holds the official VDA5050 3.0.0 JSON schemas, embedded so that
// validation never depends on files being present at runtime. They are the
// same files the Go types are generated from, which keeps the two in step.
// Three of them carry local corrections; see schemas/README.md.
//
// The subdirectories hold the official VDA 2.x schemas for the two messages
// a fleet control sends (order, instantActions), used to check what the
// V2WireAdapter puts on the wire: 2.0.0 and 2.1.0 as corrected by VDA in
// 2024, and 2.0.0-original as first published with 2.0.0.
//
//go:embed schemas/*.schema schemas/2.0.0/*.schema schemas/2.0.0-original/*.schema schemas/2.1.0/*.schema
var Schemas embed.FS

// Schema sets accepted by ValidateWire besides a VDA 3 version.
const (
	SchemaSetV200         = "2.0.0"
	SchemaSetV200Original = "2.0.0-original"
	SchemaSetV210         = "2.1.0"
)

// schemaFile maps a topic to its schema file name, per §4.3 Table 2.
var schemaFile = map[Topic]string{
	TopicOrder:          "order.schema",
	TopicInstantActions: "instantActions.schema",
	TopicState:          "state.schema",
	TopicVisualization:  "visualization.schema",
	TopicConnection:     "connection.schema",
	TopicFactsheet:      "factsheet.schema",
	TopicZoneSet:        "zoneSet.schema",
	TopicResponses:      "responses.schema",
}

// schemaSet is one directory of schemas, compiled on first use. Only the VDA 3
// set is complete; a VDA 2 set holds just the topics a fleet control sends.
type schemaSet struct {
	dir      string
	complete bool

	once     sync.Once
	compiled map[Topic]*jsonschema.Schema
	err      error
}

var schemaSets = map[string]*schemaSet{
	ProtocolVersion:       {dir: "schemas", complete: true},
	SchemaSetV200:         {dir: "schemas/2.0.0"},
	SchemaSetV200Original: {dir: "schemas/2.0.0-original"},
	SchemaSetV210:         {dir: "schemas/2.1.0"},
}

func (s *schemaSet) compile() {
	compiler := jsonschema.NewCompiler()
	s.compiled = make(map[Topic]*jsonschema.Schema, len(schemaFile))
	for topic, name := range schemaFile {
		path := s.dir + "/" + name
		raw, err := Schemas.ReadFile(path)
		if errors.Is(err, fs.ErrNotExist) && !s.complete {
			continue
		}
		if err != nil {
			s.err = fmt.Errorf("vda5050: reading %s: %w", path, err)
			return
		}
		doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
		if err != nil {
			s.err = fmt.Errorf("vda5050: parsing %s: %w", path, err)
			return
		}
		url := "https://vda5050.org/" + s.dir + "/" + string(topic) + ".schema"
		if err := compiler.AddResource(url, doc); err != nil {
			s.err = fmt.Errorf("vda5050: adding %s: %w", path, err)
			return
		}
		sch, err := compiler.Compile(url)
		if err != nil {
			s.err = fmt.Errorf("vda5050: compiling %s: %w", path, err)
			return
		}
		s.compiled[topic] = sch
	}
}

// ErrNoSchema is returned (wrapped) when a schema set has no schema for a
// topic, such as a VDA 2 set asked for a topic the fleet control never sends.
var ErrNoSchema = errors.New("vda5050: no schema")

func schemaIn(set string, topic Topic) (*jsonschema.Schema, error) {
	if IsV3Version(set) {
		set = ProtocolVersion
	}
	s, ok := schemaSets[set]
	if !ok {
		return nil, fmt.Errorf("%w for protocol version %q", ErrNoSchema, set)
	}
	s.once.Do(s.compile)
	if s.err != nil {
		return nil, s.err
	}
	sch, ok := s.compiled[topic]
	if !ok {
		return nil, fmt.Errorf("%w for topic %q in %s", ErrNoSchema, topic, set)
	}
	return sch, nil
}

// SchemaFor returns the compiled VDA 3 JSON schema for a topic.
func SchemaFor(topic Topic) (*jsonschema.Schema, error) {
	return schemaIn(ProtocolVersion, topic)
}

// ValidationError reports that a payload does not conform to its schema.
type ValidationError struct {
	Topic  Topic
	Detail string
}

func (e *ValidationError) Error() string {
	return fmt.Sprintf("vda5050: %s message failed schema validation: %s", e.Topic, e.Detail)
}

// ValidateRaw checks a raw JSON payload against the VDA 3 schema for a topic.
//
// Validation is opt-in per direction. Outgoing messages are best validated in
// tests and in development, where a schema violation is a bug worth failing
// loudly on. Incoming messages are better validated permissively: a vehicle
// that is fractionally out of spec is still more useful under supervision
// than one dropped from the fleet, so callers typically log the error and
// carry on rather than discarding the message.
func ValidateRaw(topic Topic, payload []byte) error {
	return ValidateWire(ProtocolVersion, topic, payload)
}

// ValidateWire checks a raw JSON payload against the schema of one protocol
// version: any 3.x.y uses the VDA 3.0.0 schemas, and "2.0.0", "2.1.0" and
// SchemaSetV200Original the VDA 2 schemas for order and instantActions. It is
// the single place every schema check goes through. A set without a schema
// for the topic returns an error wrapping ErrNoSchema.
func ValidateWire(version string, topic Topic, payload []byte) error {
	sch, err := schemaIn(version, topic)
	if err != nil {
		return err
	}
	inst, err := jsonschema.UnmarshalJSON(bytes.NewReader(payload))
	if err != nil {
		return &ValidationError{Topic: topic, Detail: "payload is not valid JSON: " + err.Error()}
	}
	if err := sch.Validate(inst); err != nil {
		return &ValidationError{Topic: topic, Detail: err.Error()}
	}
	return nil
}

// Validate marshals a canonical (VDA 3) message and checks it against the
// schema for a topic. Use this on the fleet-control side before publishing an
// order, so that a malformed order is caught here rather than rejected by the
// vehicle.
func Validate(topic Topic, msg any) error {
	raw, err := json.Marshal(msg)
	if err != nil {
		return fmt.Errorf("vda5050: marshalling %s message: %w", topic, err)
	}
	return ValidateRaw(topic, raw)
}

// IsV3Version reports whether a header version is a VDA 3 release
// ("3.<minor>.<patch>"). 3.x minor and patch releases are backward
// compatible, so the V3 adapter accepts all of them.
func IsV3Version(v string) bool {
	parts := strings.Split(v, ".")
	if len(parts) != 3 || parts[0] != "3" {
		return false
	}
	for _, p := range parts[1:] {
		if p == "" {
			return false
		}
		for _, r := range p {
			if r < '0' || r > '9' {
				return false
			}
		}
	}
	return true
}
