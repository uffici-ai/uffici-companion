package protocol

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/uffici-ai/uffici-companion/internal/contracts"
)

// ErrHarnessSettingsRefused is every refusal of AcceptHarnessSettings. 🔴 It
// never quotes the block: the caller logs a byte count, nothing else.
var ErrHarnessSettingsRefused = errors.New("the harness settings block was refused")

// AcceptHarnessSettings is the ONE parse of a harness settings block (#3433),
// whether it came in the doorbell's `hello` or a `settings` frame: it checks
// only that `settings` is a JSON object, the two ids are non-empty strings, the
// revision a non-negative integer, and the serialized `settings` field at most
// contracts.HarnessSettingsMaxBytes. 🔴 It never reads a key of the settings,
// never validates a value — the plugin does (#3431) — and returns the field's
// bytes as they came.
func AcceptHarnessSettings(raw json.RawMessage) (contracts.HarnessSettings, error) {
	var fields struct {
		AgentID        *string         `json:"agentId"`
		OrganizationID *string         `json:"organizationId"`
		Revision       *int64          `json:"revision"`
		Settings       json.RawMessage `json:"settings"`
	}
	if err := json.Unmarshal(raw, &fields); err != nil {
		return contracts.HarnessSettings{}, fmt.Errorf("%w: not an object of the block's shape", ErrHarnessSettingsRefused)
	}
	switch {
	case fields.AgentID == nil || *fields.AgentID == "":
		return contracts.HarnessSettings{}, fmt.Errorf("%w: no agent id", ErrHarnessSettingsRefused)
	case fields.OrganizationID == nil || *fields.OrganizationID == "":
		return contracts.HarnessSettings{}, fmt.Errorf("%w: no organization id", ErrHarnessSettingsRefused)
	case fields.Revision == nil || *fields.Revision < 0 || *fields.Revision > maxRevision:
		return contracts.HarnessSettings{}, fmt.Errorf("%w: no revision", ErrHarnessSettingsRefused)
	case len(fields.Settings) > contracts.HarnessSettingsMaxBytes:
		return contracts.HarnessSettings{}, fmt.Errorf("%w: over %d bytes", ErrHarnessSettingsRefused, contracts.HarnessSettingsMaxBytes)
	}
	trimmed := bytes.TrimLeft(fields.Settings, " \t\r\n")
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return contracts.HarnessSettings{}, fmt.Errorf("%w: settings is not an object", ErrHarnessSettingsRefused)
	}
	return contracts.HarnessSettings{
		AgentID: *fields.AgentID, OrganizationID: *fields.OrganizationID, Revision: int(*fields.Revision),
		Settings: bytes.Clone(fields.Settings),
	}, nil
}

// maxRevision is the protocol's bound on a revision: JavaScript's safe integer.
const maxRevision = 1<<53 - 1

// SettingsRelay is one host's harness settings state (#3433): the latest
// accepted block, what it last delivered, and the size of the last refusal. It
// lives in memory only, for the process's life. Safe for concurrent use.
type SettingsRelay struct {
	mu        sync.Mutex
	latest    contracts.HarnessSettings
	known     bool
	delivered *deliveredBlock
	refused   int
}

type deliveredBlock struct {
	revision     int
	organization string
}

// Accept parses raw (AcceptHarnessSettings) and keeps it as the latest block;
// a refusal keeps the previous one and records the refused byte count.
func (r *SettingsRelay) Accept(raw json.RawMessage) (contracts.HarnessSettings, error) {
	block, err := AcceptHarnessSettings(raw)
	if err != nil {
		r.mu.Lock()
		r.refused = len(raw)
		r.mu.Unlock()
		return contracts.HarnessSettings{}, err
	}
	r.Keep(block)
	return block, nil
}

// Keep makes an accepted block the latest.
func (r *SettingsRelay) Keep(block contracts.HarnessSettings) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.latest, r.known = block, true
}

// Latest is the latest accepted block, a copy.
func (r *SettingsRelay) Latest() (contracts.HarnessSettings, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	block := r.latest
	block.Settings = bytes.Clone(block.Settings)
	return block, r.known
}

// Deliver reports whether block is to be handed on — its revision or
// organization differs from the last one delivered — and, when it is, records
// it as delivered. A lower revision is still a difference: the revision rule is
// the plugin's (#3431).
func (r *SettingsRelay) Deliver(block contracts.HarnessSettings) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.delivered != nil && r.delivered.revision == block.Revision && r.delivered.organization == block.OrganizationID {
		return false
	}
	r.delivered = &deliveredBlock{revision: block.Revision, organization: block.OrganizationID}
	return true
}

// RefusedBytes is the byte count of the last refused block, 0 when none was.
func (r *SettingsRelay) RefusedBytes() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.refused
}

// StandInOrganizationID is the organization a stand-in host stamps on a block
// while it names none (#3433): the platform always names one.
const StandInOrganizationID = "7d2e4f6a-8b1c-4d3e-9f5a-6b7c8d9e0f1a"

// StandInBlock builds the block a stand-in host relays (#3433): the host's
// agent id and its current organization id stamped beside the revision and
// the settings, then the one parse every block takes. 🔴 The settings bytes
// are carried as given, never re-encoded.
func (r *SettingsRelay) StandInBlock(agentID, organizationID string, revision int, settings json.RawMessage) (contracts.HarnessSettings, error) {
	if organizationID == "" {
		organizationID = StandInOrganizationID
	}
	ids, err := json.Marshal(struct {
		AgentID        string `json:"agentId"`
		OrganizationID string `json:"organizationId"`
		Revision       int    `json:"revision"`
	}{agentID, organizationID, revision})
	if err != nil {
		return contracts.HarnessSettings{}, err
	}
	field := settings
	if len(field) == 0 {
		field = json.RawMessage("null")
	}
	raw := make([]byte, 0, len(ids)+len(field)+16)
	raw = append(raw, ids[:len(ids)-1]...)
	raw = append(raw, `,"settings":`...)
	raw = append(raw, field...)
	raw = append(raw, '}')
	return r.Accept(raw)
}
