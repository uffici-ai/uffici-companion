package fixture

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"sort"
	"strconv"
	"strings"

	"github.com/uffici-ai/uffici-companion/internal/contracts"
)

// InstanceReport is one `instance report` line (#3432): the instance's facts
// as the fixture host logged them. 🔴 States, reasons and indexes only — never a
// value, a path or a model id: the run log is a published surface.
type InstanceReport struct {
	Ready          *bool
	NotReadyReason string
	SignInState    string
	// Settings is the settings in force, nil when the plugin reported none.
	Settings *SettingsReport
}

// SettingsReport is the settings in force, without a value.
type SettingsReport struct {
	Revision int
	// LastRefused is the revision of the last block refused as stale, nil when
	// none was.
	LastRefused *int
	Keys        map[string]KeyReport
}

// KeyReport is one key's state, its reason, and a path list's entries.
type KeyReport struct {
	State   string
	Reason  string
	Entries []EntryReport
}

// EntryReport is one path-list entry, by the SAVED list's index.
type EntryReport struct {
	Index  int
	State  string
	Reason string
}

// settingsInForceWire is the plugin's report as the local wire carries it;
// `value` is deliberately not read.
type settingsInForceWire struct {
	Revision    int `json:"revision"`
	LastRefused *struct {
		Revision int `json:"revision"`
	} `json:"lastRefused"`
	Keys map[string]struct {
		State   string `json:"state"`
		Reason  string `json:"reason"`
		Entries []struct {
			Index  int    `json:"index"`
			State  string `json:"state"`
			Reason string `json:"reason"`
		} `json:"entries"`
	} `json:"keys"`
}

func instanceReportOf(facts *contracts.InstanceFacts) InstanceReport {
	report := InstanceReport{NotReadyReason: facts.NotReadyReason, SignInState: facts.SignInState}
	if facts.Ready != nil {
		ready := *facts.Ready
		report.Ready = &ready
	}
	var wire settingsInForceWire
	if len(facts.SettingsInForce) > 0 && json.Unmarshal(facts.SettingsInForce, &wire) == nil {
		settings := &SettingsReport{Revision: wire.Revision, Keys: map[string]KeyReport{}}
		if wire.LastRefused != nil {
			revision := wire.LastRefused.Revision
			settings.LastRefused = &revision
		}
		for key, value := range wire.Keys {
			entry := KeyReport{State: value.State, Reason: value.Reason}
			for _, e := range value.Entries {
				entry.Entries = append(entry.Entries, EntryReport{Index: e.Index, State: e.State, Reason: e.Reason})
			}
			settings.Keys[key] = entry
		}
		report.Settings = settings
	}
	return report
}

// logAttrs is the line's attributes: the keys sorted, each `key=state` with
// `/reason` and a path list's `[index:state/reason,…]`.
func (r InstanceReport) logAttrs() []any {
	var attrs []any
	if r.Ready != nil {
		attrs = append(attrs, slog.Bool("ready", *r.Ready))
	}
	if r.NotReadyReason != "" {
		attrs = append(attrs, slog.String("notReadyReason", r.NotReadyReason))
	}
	if r.SignInState != "" {
		attrs = append(attrs, slog.String("signInState", r.SignInState))
	}
	if s := r.Settings; s != nil {
		attrs = append(attrs, slog.Int("settingsRevision", s.Revision))
		if s.LastRefused != nil {
			attrs = append(attrs, slog.Int("lastRefusedRevision", *s.LastRefused))
		}
		names := make([]string, 0, len(s.Keys))
		for name := range s.Keys {
			names = append(names, name)
		}
		sort.Strings(names)
		parts := make([]string, 0, len(names))
		for _, name := range names {
			parts = append(parts, name+"="+s.Keys[name].describe())
		}
		attrs = append(attrs, slog.String("keys", strings.Join(parts, ";")))
	}
	return attrs
}

func (k KeyReport) describe() string {
	out := withReason(k.State, k.Reason)
	if len(k.Entries) == 0 {
		return out
	}
	entries := make([]string, 0, len(k.Entries))
	for _, e := range k.Entries {
		entries = append(entries, strconv.Itoa(e.Index)+":"+withReason(e.State, e.Reason))
	}
	return out + "[" + strings.Join(entries, ",") + "]"
}

func withReason(state, reason string) string {
	if reason == "" {
		return state
	}
	return state + "/" + reason
}

func cloneInstance(facts *contracts.InstanceFacts) *contracts.InstanceFacts {
	if facts == nil {
		return nil
	}
	copied := *facts
	if facts.Ready != nil {
		ready := *facts.Ready
		copied.Ready = &ready
	}
	copied.SettingsInForce = bytes.Clone(facts.SettingsInForce)
	return &copied
}

// InstanceReports is every `instance report` the host logged, in order.
func (h *Host) InstanceReports() []InstanceReport {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]InstanceReport(nil), h.platform.reports...)
}

// SetLogger sets the run log the host writes its own lines to — the
// `instance report` lines (#3432); nil writes none.
func (h *Host) SetLogger(logger *slog.Logger) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.logger = logger
}

// HarnessSettings is the latest block SetHarnessSettings accepted (#3433).
func (h *Host) HarnessSettings() (contracts.HarnessSettings, bool) { return h.settings.Latest() }

// SetHarnessSettings plays the platform relaying a harness settings block
// (#3433): stamped with the script's agent id and the current organization,
// through the one parse every block takes. A refusal is returned unchanged and
// the previous block stays; an accepted block reaches OnHarnessSettings — now,
// when the doorbell is open, else when it opens — only when its revision or
// organization differs from the last delivered.
func (h *Host) SetHarnessSettings(revision int, settings json.RawMessage) error {
	h.mu.Lock()
	agent, org := h.script.AgentID, h.platform.current
	h.mu.Unlock()
	if agent == "" {
		agent = DefaultAgentID
	}
	block, err := h.settings.StandInBlock(agent, org, revision, settings)
	if err != nil {
		return err
	}
	h.mu.Lock()
	open, handler := h.open, h.handlers.OnHarnessSettings
	h.mu.Unlock()
	if open && h.settings.Deliver(block) && handler != nil {
		handler(block)
	}
	return nil
}

// HarnessSettingsRefused is the byte count of the last block refused, 0 when
// none was (#3433).
func (h *Host) HarnessSettingsRefused() int { return h.settings.RefusedBytes() }

// SendCatalogRefresh plays a person asking the machine to read its model
// catalog again (#3606): the id reaches OnCatalogRefresh while a doorbell is
// open, and is dropped while none is — never queued, never replayed by a later
// connection, as the platform's `refresh` frame is not.
func (h *Host) SendCatalogRefresh(refreshID int64) error {
	h.mu.Lock()
	open, handler := h.open, h.handlers.OnCatalogRefresh
	h.mu.Unlock()
	if open && handler != nil {
		handler(refreshID)
	}
	return nil
}
