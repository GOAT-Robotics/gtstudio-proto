# VDA 5050 JSON schemas

`*.schema` in this directory are the official VDA 5050 **3.0.0** JSON schemas
from <https://github.com/VDA5050/VDA5050> (`json_schemas/`). They are embedded
into the binary (`validate.go`) and are the input of `gen_types.py`, which
generates `types.gen.go` (`go generate ./vda5050`).

## Local edits

Three files differ from the upstream copies. Keep these edits when updating the
schemas, or the generated types and the validator will disagree with the
specification text:

| File | Edit | Why |
| --- | --- | --- |
| `order.schema` | edge property `maxRotationSpeed` renamed to `maximumRotationSpeed` | The normative table in section 7.3 spells it `maximumRotationSpeed`; the published schema kept the 2.x name. Section 7 says the document wins where the schemas differ. The VDA 2 adapter renames it back to `maxRotationSpeed` on the wire. |
| `instantActions.schema` | `retriable` (boolean, default false) added to actions | Present in the 3.0.0 action definition used by orders but missing from the instantActions schema. |
| `state.schema` | zone/edge `requestStatus` enum extended with `QUEUED` and `REJECTED` | Section 6.9 (Figure 16) defines the full request life cycle; the published enum lacked them. |

## VDA 2 schemas

`2.0.0/`, `2.1.0/` (as corrected by VDA in 2024) and `2.0.0-original/` (as first
published with 2.0.0) hold the official schemas for the two messages a fleet
control sends on VDA 2: `order` and `instantActions`. They are used unmodified,
by `V2WireAdapter.ValidateOutgoing` and the tests, to check VDA 2 wire output.
