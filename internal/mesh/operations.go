package mesh

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

const (
	maxLeaseSeconds     = 900
	defaultLeaseSeconds = 60
	// Heartbeats renew often, so a short lease frees a dead worker's paths sooner.
	heartbeatLeaseSeconds = 300
	revisionHelp          = "Read data.revision with --op snapshot. It starts at 0 and advances once per newly accepted task (accept), never on an identical retry."
)

type schema = map[string]any

type operation struct {
	run       func(context.Context, *Store, json.RawMessage) (any, error)
	input     schema
	discovery bool
	compile   func() (*jsonschema.Schema, error)
}

var handlers map[string]*operation

func init() {
	lease := defaultedInt(maxLeaseSeconds, defaultLeaseSeconds)
	revision := schema{"type": "integer", "minimum": 0, "description": "Global ledger revision from snapshot."}
	handlers = map[string]*operation{
		"list": {run: listOperations, discovery: true, input: object("List input schemas. Fields outside required are optional. Each input is limited to 16384 bytes.", schema{})},
		"describe": {run: describeOperation, discovery: true, input: object("Return one operation's input JSON Schema.", schema{
			"op": schema{"type": "string", "minLength": 1, "description": "An operation name from --op list."},
		}, "op")},
		"register":      {run: msgRegister, input: registrationSchema()},
		"quota-publish": {run: msgQuotaPublish, input: quotaSchema()},
		"send": {run: msgSend, input: actor("Send a message. For pong, payload must contain only ping_id identifying a pending reverse ping.", schema{
			"message_id":     idSchema(),
			"to_node":        idSchema(),
			"to_incarnation": idSchema(),
			"kind":           nonemptyString(),
			"payload":        schema{"type": "object", "description": "Up to 16384 bytes including request framing."},
		}, "message_id", "to_node", "to_incarnation", "kind", "payload")},
		"inbox": {run: msgInbox, input: actor("Read pending messages.", schema{
			"limit": schema{"type": "integer", "minimum": 1, "maximum": 50, "default": 50},
		})},
		"wait": {run: msgWait, input: actor("Wait for pending messages.", schema{
			"timeout_ms": schema{"type": "integer", "minimum": 0, "maximum": 60000, "default": 0},
		})},
		"ack": {run: msgAck, input: ackSchema()},
		"claim": {run: claimHandler, input: actor("Claim non-overlapping paths. "+revisionHelp, schema{
			"task_id":          nonemptyString(),
			"resource":         nonemptyString(),
			"context_revision": revision,
			"lease_seconds":    lease,
			"paths":            schema{"type": "array", "minItems": 1, "items": nonemptyString(), "description": "Literal relative slash paths without traversal, wildcards, backslashes or NUL."},
		}, "task_id", "resource", "paths", "context_revision")},
		"renew": {run: claimRenewHandler, input: actor("Extend an owned live claim without shortening or changing scope. Renew before expiry. "+revisionHelp, schema{
			"task_id":       nonemptyString(),
			"lease_seconds": lease,
		}, "task_id")},
		"release": {run: claimReleaseHandler, input: actor("Release an owned live claim.", schema{"task_id": nonemptyString()}, "task_id")},
		"accept": {run: claimAcceptHandler, input: actor("Accept an artifact for a live claim. "+revisionHelp, schema{
			"task_id":          nonemptyString(),
			"context_revision": revision,
			"artifact_ref":     schema{"type": "string", "minLength": 1, "maxLength": 2048, "description": "At most 2048 bytes."},
			"artifact_sha256":  schema{"type": "string", "pattern": "^[0-9A-Fa-f]{64}$"},
		}, "task_id", "context_revision", "artifact_ref", "artifact_sha256")},
		"snapshot": {run: msgSnapshot, input: object(revisionHelp, schema{})},
		"prune": {run: msgPrune, input: object("Prune old acknowledged messages, tombstones and expired claims.", schema{
			"older_than": schema{"type": "string", "description": "Go duration of at least 1h. Empty uses default.", "default": "168h"},
			"dry_run":    schema{"type": "boolean", "default": false},
		})},
	}
	for name, op := range handlers {
		op.compile = sync.OnceValues(func() (*jsonschema.Schema, error) {
			return compileInput(name, op.input)
		})
	}
}

func compileInput(name string, input schema) (*jsonschema.Schema, error) {
	raw, err := json.Marshal(input)
	if err != nil {
		return nil, err
	}
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	c := jsonschema.NewCompiler()
	uri := "g8s://mesh/" + name + ".json"
	if err := c.AddResource(uri, doc); err != nil {
		return nil, err
	}
	return c.Compile(uri)
}

func object(description string, fields schema, required ...string) schema {
	return schema{"type": "object", "description": description, "properties": fields, "required": append([]string{}, required...), "additionalProperties": false}
}

func actor(description string, fields schema, required ...string) schema {
	fields["node_id"], fields["incarnation"] = idSchema(), idSchema()
	return object(description, fields, append([]string{"node_id", "incarnation"}, required...)...)
}

func idSchema() schema {
	return schema{"type": "string", "pattern": "^[A-Za-z0-9_.-]{1,128}$"}
}

func nonemptyString() schema {
	return schema{"type": "string", "minLength": 1}
}

func defaultedInt(maximum, fallback int) schema {
	return schema{"type": "integer", "minimum": 0, "maximum": maximum, "default": fallback, "description": fmt.Sprintf("1..%d, zero or omitted uses default.", maximum)}
}

func registrationSchema() schema {
	return actor("Register or refresh a node (64 nodes maximum).", schema{
		"capabilities":  schema{"type": "object"},
		"surface_state": schema{"type": "string", "enum": []string{"ready", "modal", "busy", ""}, "description": "Empty resets to ready. Omission preserves current state."},
		"transport": object("Optional recipient policy.", schema{
			"window_size":         defaultedInt(1000, DefaultFlowWindow),
			"retry_budget":        defaultedInt(100, DefaultRetryBudget),
			"cool_off_seconds":    defaultedInt(3600, DefaultCoolOffSeconds),
			"keepalive_seconds":   defaultedInt(3600, DefaultKeepaliveSeconds),
			"keepalive_threshold": defaultedInt(100, DefaultKeepaliveThreshold),
		}),
	})
}

func quotaSchema() schema {
	percent := schema{"type": []string{"number", "null"}, "minimum": 0, "maximum": 100}
	window := object("Observed requires positive window_minutes and at least one percentage. Both must sum to 100. Unknown requires absent or null percentages.", schema{
		"name":              nonemptyString(),
		"status":            schema{"type": "string", "enum": []string{"observed", "unknown"}},
		"window_minutes":    schema{"type": "integer", "minimum": 0},
		"used_percent":      percent,
		"remaining_percent": percent,
		"resets_at":         schema{"type": []string{"string", "null"}, "format": "date-time"},
	}, "name", "status")
	observation := object("Quota observation.", schema{
		"source":      nonemptyString(),
		"observed_at": schema{"type": "string", "format": "date-time"},
		"windows":     schema{"type": "array", "minItems": 1, "maxItems": 16, "items": window},
	}, "source", "observed_at", "windows")
	return actor("Publish observed quota.", schema{"observation": observation}, "observation")
}

func ackSchema() schema {
	s := actor("Provide message_id or cumulative seq. If both are provided they must identify the same message.", schema{
		"message_id": idSchema(),
		"seq":        schema{"type": "integer", "minimum": 1},
	})
	s["anyOf"] = []schema{{"required": []string{"message_id"}}, {"required": []string{"seq"}}}
	return s
}

func listOperations(context.Context, *Store, json.RawMessage) (any, error) {
	catalog := make(map[string]schema, len(handlers))
	for name, op := range handlers {
		catalog[name] = op.input
	}
	return catalog, nil
}

func describeOperation(_ context.Context, _ *Store, raw json.RawMessage) (any, error) {
	var req struct {
		Op string `json:"op"`
	}
	if err := decode(raw, &req); err != nil {
		return nil, err
	}
	if err := CheckOperation(req.Op); err != nil {
		return nil, err
	}
	return handlers[req.Op].input, nil
}

// CheckOperation includes the available alternatives in an unknown operation error.
func CheckOperation(op string) error {
	if !ValidOperation(op) {
		return fmt.Errorf("unknown operation %q (valid operations: %s)", op, strings.Join(Operations(), ", "))
	}
	return nil
}

// IsDiscovery reports whether op can run without opening the ledger.
func IsDiscovery(op string) bool {
	h, ok := handlers[op]
	return ok && h.discovery
}

// ExecuteInDir opens a ledger for one operation, except for schema discovery.
func ExecuteInDir(ctx context.Context, dir, op string, input json.RawMessage) (json.RawMessage, error) {
	if IsDiscovery(op) {
		return new(Store).Execute(ctx, op, input)
	}
	store, err := Open(dir)
	if err != nil {
		return nil, fmt.Errorf("open mesh store: %w", err)
	}
	defer store.Close()
	return store.Execute(ctx, op, input)
}
