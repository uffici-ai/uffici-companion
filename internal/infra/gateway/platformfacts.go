package gateway

import (
	"encoding/json"
	"log/slog"
	"slices"
	"sync"

	"github.com/uffici-ai/uffici-companion/internal/contracts"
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

	mu            sync.Mutex
	org           string
	features      []string
	featuresKnown bool
	connectFacts  contracts.ConnectFacts
}

// newPlatformFacts loads the stored list from dir; an empty dir keeps nothing.
func newPlatformFacts(dir string, log *slog.Logger) *platformFacts {
	facts := &platformFacts{dir: dir, log: log}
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

func (f *platformFacts) organization() (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.org, f.org != ""
}

// setFeatures replaces the list whole with what the platform just sent — none
// (an older gateway) is the empty list — and stores it when it changed.
func (f *platformFacts) setFeatures(features []string) {
	next := slices.Clone(features)
	if next == nil || !validFeatures(next) {
		next = []string{}
	}
	f.mu.Lock()
	changed := !f.featuresKnown || !slices.Equal(f.features, next)
	f.features, f.featuresKnown = next, true
	f.mu.Unlock()
	if !changed || f.dir == "" {
		return
	}
	raw, _ := json.Marshal(storedFeatures{Features: next})
	if err := statedir.WriteFile(f.dir, PlatformFeaturesFile, raw); err != nil {
		f.log.Warn("the platform feature list could not be stored", slog.String("errorName", "write_failed"))
		return
	}
	f.log.Info("the platform feature list changed", slog.Int("count", len(next)))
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
}

// Organization is the organization id from the newest connect-ticket or
// conversation-ticket answer (#3420).
func (h *Host) Organization() (string, bool) { return h.facts.organization() }

// PlatformFeatures is the platform's feature list as this host last heard it,
// or as an earlier run stored it (#3420).
func (h *Host) PlatformFeatures() ([]string, bool) { return h.facts.platformFeatures() }

// SetConnectFacts sets what the next connect-ticket request carries beyond the
// host's construction-time fields (#3420). ConnectFacts has no field yet, so
// nothing reaches the wire; #3432 adds the instance's facts.
func (h *Host) SetConnectFacts(facts contracts.ConnectFacts) { h.facts.setConnectFacts(facts) }
