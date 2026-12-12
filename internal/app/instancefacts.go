package app

import (
	"slices"
	"strconv"

	"github.com/uffici-ai/uffici-companion/internal/contracts"
	wstransport "github.com/uffici-ai/uffici-companion/internal/infra/transport/websocket"
	"github.com/uffici-ai/uffici-companion/internal/surface"
)

// pushInstanceFacts hands the host the instance's facts for its next connect
// ticket (#3432): built from the surface's InstanceFacts() and nothing else,
// and set only while the platform's features name `instanceFacts` — an older
// platform is sent none. 🔴 Relayed, never read: the host reconnects once at
// its next heartbeat when they differ from what its ticket carried.
func pushInstanceFacts(host contracts.AgentsHost, wire *surface.Surface) {
	if wire == nil {
		host.SetConnectFacts(contracts.ConnectFacts{})
		return
	}
	setInstanceFacts(host, wire.InstanceFacts)
}

// setInstanceFacts is pushInstanceFacts over any source of the facts.
func setInstanceFacts(host contracts.AgentsHost, facts func() *contracts.InstanceFacts) {
	features, _ := host.PlatformFeatures()
	if !slices.Contains(features, contracts.FeatureInstanceFacts) {
		host.SetConnectFacts(contracts.ConnectFacts{})
		return
	}
	host.SetConnectFacts(contracts.ConnectFacts{Instance: facts()})
}

// settingsRefusals is a host that says how large the last refused settings
// block was (#3433) — the gateway host; a stand-in answers its refusals to the
// caller instead.
type settingsRefusals interface {
	HarnessSettingsRefused() int
}

// healthSettings is the settings relay's state for `/healthz` (#3433): the
// latest block's revision and the last refusal's size, nil while neither.
func healthSettings(host contracts.AgentsHost) *wstransport.HealthHarnessSettings {
	health := &wstransport.HealthHarnessSettings{}
	if block, known := host.HarnessSettings(); known {
		revision := block.Revision
		health.Revision = &revision
	}
	if refusals, ok := host.(settingsRefusals); ok {
		health.RefusedBytes = refusals.HarnessSettingsRefused()
	}
	if health.Revision == nil && health.RefusedBytes == 0 {
		return nil
	}
	return health
}

// describeSettingsRelay is the doctor's `settings relay` line (#3433).
func describeSettingsRelay(relay *wstransport.HealthHarnessSettings) string {
	if relay == nil {
		return "no settings block received"
	}
	line := "no settings block received"
	if relay.Revision != nil {
		line = "revision " + strconv.Itoa(*relay.Revision) + " held"
	}
	if relay.RefusedBytes > 0 {
		line += "; the last block refused (" + strconv.Itoa(relay.RefusedBytes) + " bytes) — the previous one stays"
	}
	return line
}
