package vda5050

import "encoding/json"

// MarshalJSON writes an ACTION zone's entry, during and exit action lists even
// when empty: the schema requires all three for ACTION zones, and the
// generated omitempty would drop an empty one, so a zone with only entry
// actions would be rejected. Other zone types are written as generated.
func (z Zone) MarshalJSON() ([]byte, error) {
	type plain Zone // the same fields, without this method
	if z.ZoneType != ZoneTypeAction {
		return json.Marshal(plain(z))
	}
	orEmpty := func(a []ZoneAction) []ZoneAction {
		if a == nil {
			return []ZoneAction{}
		}
		return a
	}
	return json.Marshal(struct {
		plain
		EntryActions  []ZoneAction `json:"entryActions"`
		DuringActions []ZoneAction `json:"duringActions"`
		ExitActions   []ZoneAction `json:"exitActions"`
	}{plain(z), orEmpty(z.EntryActions), orEmpty(z.DuringActions), orEmpty(z.ExitActions)})
}
