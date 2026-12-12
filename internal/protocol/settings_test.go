package protocol

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/uffici-ai/uffici-companion/internal/contracts"
)

const (
	settingsAgent = "0b7c4f3e-6a1d-4e2b-9c8f-2d5e7a1b3c4d"
	settingsOrg   = "5e2a9d1c-3b7f-4a8e-b6c2-9f1d4e7a2b5c"
)

func block(t *testing.T, fields map[string]any) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestAcceptHarnessSettingsRelaysTheBlockUnread(t *testing.T) {
	// A secret-shaped value and a key the companion has never heard of: both
	// pass through byte for byte — the companion reads no key.
	settings := json.RawMessage(`{"model":"gpt-6.2-sol","future.key":"sk-live-0123456789abcdef","sandbox.extraReadFolders":["/home/ana"]}`) // a fake, credential-shaped value — secret-scan: allow gitleaks:allow
	got, err := AcceptHarnessSettings(block(t, map[string]any{
		"agentId": settingsAgent, "organizationId": settingsOrg, "revision": 7, "settings": settings,
	}))
	if err != nil {
		t.Fatalf("refused a valid block: %v", err)
	}
	if got.AgentID != settingsAgent || got.OrganizationID != settingsOrg || got.Revision != 7 {
		t.Fatalf("ids or revision changed: %+v", got)
	}
	if !bytes.Equal(got.Settings, settings) {
		t.Fatalf("settings were rewritten:\n got  %s\n want %s", got.Settings, settings)
	}
	// `{}` is a block: a kindless agent's.
	if _, err := AcceptHarnessSettings(block(t, map[string]any{
		"agentId": settingsAgent, "organizationId": settingsOrg, "revision": 0, "settings": map[string]any{},
	})); err != nil {
		t.Fatalf("refused the empty block: %v", err)
	}
}

func TestAcceptHarnessSettingsRefusesWhatItCannotRelay(t *testing.T) {
	big := map[string]any{"k": strings.Repeat("x", contracts.HarnessSettingsMaxBytes)}
	cases := map[string]map[string]any{
		"settings not an object": {"agentId": settingsAgent, "organizationId": settingsOrg, "revision": 1, "settings": []any{1}},
		"settings null":          {"agentId": settingsAgent, "organizationId": settingsOrg, "revision": 1, "settings": nil},
		"settings absent":        {"agentId": settingsAgent, "organizationId": settingsOrg, "revision": 1},
		"no agent id":            {"organizationId": settingsOrg, "revision": 1, "settings": map[string]any{}},
		"empty agent id":         {"agentId": "", "organizationId": settingsOrg, "revision": 1, "settings": map[string]any{}},
		"no organization id":     {"agentId": settingsAgent, "revision": 1, "settings": map[string]any{}},
		"an id not a string":     {"agentId": 7, "organizationId": settingsOrg, "revision": 1, "settings": map[string]any{}},
		"no revision":            {"agentId": settingsAgent, "organizationId": settingsOrg, "settings": map[string]any{}},
		"negative revision":      {"agentId": settingsAgent, "organizationId": settingsOrg, "revision": -1, "settings": map[string]any{}},
		"over 16 KiB":            {"agentId": settingsAgent, "organizationId": settingsOrg, "revision": 1, "settings": big},
	}
	for name, fields := range cases {
		t.Run(name, func(t *testing.T) {
			if got, err := AcceptHarnessSettings(block(t, fields)); err == nil {
				t.Fatalf("accepted %+v", got)
			}
		})
	}
	if _, err := AcceptHarnessSettings(json.RawMessage(`[1]`)); err == nil {
		t.Fatal("accepted a block that is not an object")
	}
}

func TestTheSettingsBoundIsTheSerializedField(t *testing.T) {
	// Exactly 16 KiB of settings passes; one byte more does not.
	pad := contracts.HarnessSettingsMaxBytes - len(`{"k":""}`)
	fits := map[string]any{"k": strings.Repeat("x", pad)}
	raw := block(t, map[string]any{"agentId": settingsAgent, "organizationId": settingsOrg, "revision": 1, "settings": fits})
	if _, err := AcceptHarnessSettings(raw); err != nil {
		t.Fatalf("refused a block at the bound: %v", err)
	}
	over := map[string]any{"k": strings.Repeat("x", pad+1)}
	raw = block(t, map[string]any{"agentId": settingsAgent, "organizationId": settingsOrg, "revision": 1, "settings": over})
	if _, err := AcceptHarnessSettings(raw); err == nil {
		t.Fatal("accepted a block one byte over the bound")
	}
}

func TestTheRelayDeliversEachBlockOnce(t *testing.T) {
	var relay SettingsRelay
	if _, known := relay.Latest(); known {
		t.Fatal("known before any block")
	}
	first := contracts.HarnessSettings{AgentID: settingsAgent, OrganizationID: settingsOrg, Revision: 1, Settings: json.RawMessage(`{}`)}
	relay.Keep(first)
	if !relay.Deliver(first) {
		t.Fatal("the first block was not delivered")
	}
	if relay.Deliver(first) {
		t.Fatal("the same block was delivered twice")
	}
	// The same revision under another organization is a new block (a transfer).
	moved := first
	moved.OrganizationID = "6f3b0e2d-4c8a-4b9f-a7d3-0a2e5f8b3c6d"
	if !relay.Deliver(moved) {
		t.Fatal("a block for another organization was not delivered")
	}
	// A lower revision is still delivered: the revision rule is the plugin's.
	older := moved
	older.Revision = 0
	if !relay.Deliver(older) {
		t.Fatal("a lower revision was swallowed — that rule is the plugin's (#3431)")
	}
}

func TestARefusalKeepsThePreviousBlock(t *testing.T) {
	var relay SettingsRelay
	good := block(t, map[string]any{"agentId": settingsAgent, "organizationId": settingsOrg, "revision": 2, "settings": map[string]any{"a": "b"}})
	if _, err := relay.Accept(good); err != nil {
		t.Fatal(err)
	}
	bad := block(t, map[string]any{"agentId": settingsAgent, "organizationId": settingsOrg, "revision": 3, "settings": "x"})
	if _, err := relay.Accept(bad); err == nil {
		t.Fatal("accepted a non-object")
	}
	latest, known := relay.Latest()
	if !known || latest.Revision != 2 {
		t.Fatalf("the previous block did not stay: %+v %v", latest, known)
	}
	if got := relay.RefusedBytes(); got != len(bad) {
		t.Fatalf("refused bytes %d, want %d", got, len(bad))
	}
}
