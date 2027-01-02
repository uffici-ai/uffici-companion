package gateway

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"slices"
	"sync"

	"github.com/uffici-ai/uffici-companion/internal/contracts"
	"github.com/uffici-ai/uffici-companion/internal/protocol"
	"github.com/uffici-ai/uffici-companion/internal/statedir"
)

// PlatformFeaturesFile is the platform's feature list as this companion last
// heard it (#3420), under `$UFFICI_HOME/state/`. Not secret: a list of words.
const PlatformFeaturesFile = "platform-features.json"

// The platform's own bounds on its list: a longer one, or a longer entry, is
// not the platform speaking and is kept as an empty list instead.
const (
	platformFeaturesMax      = 32
	platformFeatureMaxLength = 64
)

// storedFeatures is the file's shape.
type storedFeatures struct {
	Features []string `json:"features"`
}

// platformFacts is what the gateway told this host about where it stands
// (#3420): the organization from the newest ticket answer, and the platform's
// feature list from the newest hello or conversation-ticket answer — the list
// kept in the state directory so a restart with no network still has it.
//
// 🔴 The companion never branches on a feature it does not know, and never logs
// the list's contents: a line carries its count.
type platformFacts struct {
	dir string
	log *slog.Logger
	// onAgent hears a connect ticket's agent (#3426).
	onAgent func(agentID, slug, organizationID string)

	mu            sync.Mutex
	org           string
	features      []string
	featuresKnown bool
	connectFacts  contracts.ConnectFacts
	// featuresChanged signals the doorbell that the list changed (#3432), so
	// its handlers hear of it whichever answer carried it. Buffered: a change
	// while no doorbell runs waits for the next one.
	featuresChanged chan struct{}
	// instanceSet signals the doorbell that the instance's facts were set
	// (#3592), so a gateway that takes the facts frame hears of a change at
	// once rather than at the next heartbeat. Buffered like featuresChanged.
	instanceSet chan struct{}
}

// newPlatformFacts loads the stored list from dir; an empty dir keeps nothing.
func newPlatformFacts(dir string, log *slog.Logger) *platformFacts {
	facts := &platformFacts{dir: dir, log: log, featuresChanged: make(chan struct{}, 1), instanceSet: make(chan struct{}, 1)}
	if dir == "" {
		return facts
	}
	raw, ok, err := statedir.ReadFile(dir, PlatformFeaturesFile)
	if err != nil {
		log.Warn("the stored platform feature list could not be read", slog.String("errorName", "read_failed"))
		return facts
	}
	if !ok {
		return facts
	}
	var stored storedFeatures
	if json.Unmarshal(raw, &stored) != nil || stored.Features == nil || !validFeatures(stored.Features) {
		log.Warn("the stored platform feature list is not readable; it is ignored", slog.String("errorName", "unreadable"))
		return facts
	}
	facts.features, facts.featuresKnown = stored.Features, true
	return facts
}

// validFeatures reports whether a list is within the platform's own bounds.
func validFeatures(features []string) bool {
	if len(features) > platformFeaturesMax {
		return false
	}
	for _, feature := range features {
		if feature == "" || len(feature) > platformFeatureMaxLength {
			return false
		}
	}
	return true
}

// setOrganization records the organization a ticket answer named; an answer
// naming none (an older gateway) leaves what was known.
func (f *platformFacts) setOrganization(id string) {
	if id == "" {
		return
	}
	f.mu.Lock()
	f.org = id
	f.mu.Unlock()
}

// setAgent hands a connect ticket's agent to the host's listener.
func (f *platformFacts) setAgent(agentID, slug, organizationID string) {
	if f.onAgent != nil && agentID != "" {
		f.onAgent(agentID, slug, organizationID)
	}
}

func (f *platformFacts) organization() (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.org, f.org != ""
}

// setFeatures replaces the list whole with what the platform just sent — none
// (an older gateway) is the empty list — and stores it when it changed.
func (f *platformFacts) setFeatures(features []string) bool {
	next := slices.Clone(features)
	if next == nil || !validFeatures(next) {
		next = []string{}
	}
	f.mu.Lock()
	changed := !f.featuresKnown || !slices.Equal(f.features, next)
	f.features, f.featuresKnown = next, true
	f.mu.Unlock()
	if changed {
		select {
		case f.featuresChanged <- struct{}{}:
		default:
		}
	}
	if !changed || f.dir == "" {
		return changed
	}
	raw, _ := json.Marshal(storedFeatures{Features: next})
	if err := statedir.WriteFile(f.dir, PlatformFeaturesFile, raw); err != nil {
		f.log.Warn("the platform feature list could not be stored", slog.String("errorName", "write_failed"))
		return changed
	}
	f.log.Info("the platform feature list changed", slog.Int("count", len(next)))
	return changed
}

func (f *platformFacts) platformFeatures() ([]string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.featuresKnown {
		return nil, false
	}
	return slices.Clone(f.features), true
}

func (f *platformFacts) setConnectFacts(facts contracts.ConnectFacts) {
	f.mu.Lock()
	f.connectFacts = facts
	f.mu.Unlock()
	select {
	case f.instanceSet <- struct{}{}:
	default:
	}
}

// takesFactsFrame reports whether the platform's feature list, as last heard,
// says the doorbell takes the facts frame (#3592).
func (f *platformFacts) takesFactsFrame() bool {
	features, _ := f.platformFeatures()
	return slices.Contains(features, protocol.PlatformFeatureInstanceFactsFrame)
}

// Organization is the organization id from the newest connect-ticket or
// conversation-ticket answer (#3420).
func (h *Host) Organization() (string, bool) { return h.facts.organization() }

// PlatformFeatures is the platform's feature list as this host last heard it,
// or as an earlier run stored it (#3420).
func (h *Host) PlatformFeatures() ([]string, bool) { return h.facts.platformFeatures() }

// SetConnectFacts sets what the next connect-ticket request carries beyond the
// host's construction-time fields (#3420): the instance's facts (#3432). A
// change reaches the platform at once on the open doorbell when the gateway
// takes the facts frame (#3592), else at the doorbell's next heartbeat, once,
// by a reconnect.
func (h *Host) SetConnectFacts(facts contracts.ConnectFacts) { h.facts.setConnectFacts(facts) }

// instance is the connect ticket's `instance`, as the companion last set it;
// nil sends none.
func (f *platformFacts) instance() *protocol.InstanceFacts {
	f.mu.Lock()
	defer f.mu.Unlock()
	return toProtocolInstance(f.connectFacts.Instance)
}

// toProtocolInstance maps the facts one to one — relayed, never read.
func toProtocolInstance(facts *contracts.InstanceFacts) *protocol.InstanceFacts {
	if facts == nil {
		return nil
	}
	var ready *bool
	if facts.Ready != nil {
		value := *facts.Ready
		ready = &value
	}
	return &protocol.InstanceFacts{
		Ready: ready, NotReadyReason: facts.NotReadyReason, SignInState: facts.SignInState,
		SettingsInForce: bytes.Clone(facts.SettingsInForce), Model: facts.Model, AdapterVersion: facts.AdapterVersion,
		Models: bytes.Clone(facts.Models), CatalogRefresh: bytes.Clone(facts.CatalogRefresh),
	}
}

// instanceChanged reports whether the facts set now differ from those a
// connection was minted with (#3432): an equal report changes nothing, and
// neither does one differing only in `settingsInForce.openAnswers` — a
// volatile count a busy agent re-reports on every answer while a restart is
// pending. The next reconnect for any other reason carries the latest count.
func instanceChanged(minted, current *protocol.InstanceFacts) bool {
	return !withoutVolatile(toContractsInstance(minted)).Equal(withoutVolatile(toContractsInstance(current)))
}

// volatileSettingsField is the one field of the wire's SettingsInForce the
// companion strips for the reconnect comparison; every other key is relayed
// and compared unread.
const volatileSettingsField = "openAnswers"

// withoutVolatile is facts with `settingsInForce.openAnswers` removed, parsed
// generically as a JSON object (its values kept as raw bytes, never read); a
// block that is not one is compared as sent.
func withoutVolatile(facts *contracts.InstanceFacts) *contracts.InstanceFacts {
	if facts == nil || len(facts.SettingsInForce) == 0 {
		return facts
	}
	var object map[string]json.RawMessage
	if json.Unmarshal(facts.SettingsInForce, &object) != nil || object == nil {
		return facts
	}
	// Both sides are re-encoded, present or not, so the top level's key order
	// never reads as a change.
	delete(object, volatileSettingsField)
	stripped, err := json.Marshal(object)
	if err != nil {
		return facts
	}
	clone := *facts
	clone.SettingsInForce = stripped
	return &clone
}

func toContractsInstance(facts *protocol.InstanceFacts) *contracts.InstanceFacts {
	if facts == nil {
		return nil
	}
	return &contracts.InstanceFacts{
		Ready: facts.Ready, NotReadyReason: facts.NotReadyReason, SignInState: facts.SignInState,
		SettingsInForce: facts.SettingsInForce, Model: facts.Model, AdapterVersion: facts.AdapterVersion,
		Models: facts.Models, CatalogRefresh: facts.CatalogRefresh,
	}
}

// HarnessSettings is the latest harness settings block this host accepted
// (#3433), kept across doorbell reconnects.
func (h *Host) HarnessSettings() (contracts.HarnessSettings, bool) { return h.settings.Latest() }

// HarnessSettingsRefused is the byte count of the last block this host refused,
// 0 when none was — what `/healthz` reports, never the block (#3433).
func (h *Host) HarnessSettingsRefused() int { return h.settings.RefusedBytes() }
