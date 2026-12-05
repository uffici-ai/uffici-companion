package fixture

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/uffici-ai/uffici-companion/internal/contracts"
)

const (
	firstOrg  = "8a5e9d3a-b1c2-4e05-9d9a-0c4b3f2e1da9"
	secondOrg = "9b6fae4b-c2d3-4f16-8eab-1d5c4a3f2eba"
)

func openFixtureDoorbell(t *testing.T, host *Host) contracts.DoorbellClaim {
	t.Helper()
	claim, err := host.OpenDoorbell(context.Background(), contracts.Handlers{
		OnRing: func(contracts.Ring) {}, OnCancel: func(string, contracts.CancelReason) {}, OnDisconnect: func(string) {},
	})
	if err != nil {
		t.Fatalf("OpenDoorbell: %v", err)
	}
	return claim
}

// #3420: ChangeOrganization moves only the NEXT ticket's answer, and every
// opening is recorded with the facts and the organization it answered.
func TestChangeOrganizationMovesTheNextTicketAndConnectsRecordsEachOpening(t *testing.T) {
	script := testScript()
	script.OrganizationID = firstOrg
	host, err := New(script)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, known := host.Organization(); known {
		t.Fatal("the organization was known before any ticket answered it")
	}
	claim := openFixtureDoorbell(t, host)
	if id, known := host.Organization(); !known || id != firstOrg {
		t.Fatalf("after connect: %q %v", id, known)
	}
	host.ChangeOrganization(secondOrg)
	if id, _ := host.Organization(); id != firstOrg {
		t.Fatalf("the change reached the host before a ticket answered it: %q", id)
	}
	if _, err := host.ReadSince(context.Background(), "conv_1", "c0001", "c0004", 0); err != nil {
		t.Fatalf("ReadSince: %v", err)
	}
	if id, _ := host.Organization(); id != secondOrg {
		t.Fatalf("after a conversation ticket: %q", id)
	}
	_ = claim.Close()

	host.SetConnectFacts(contracts.ConnectFacts{})
	second := openFixtureDoorbell(t, host)
	defer func() { _ = second.Close() }()
	connects := host.Connects()
	if len(connects) != 2 || connects[0].OrganizationID != firstOrg || connects[1].OrganizationID != secondOrg {
		t.Fatalf("Connects: %+v", connects)
	}
	connects[0].OrganizationID = "changed"
	if host.Connects()[0].OrganizationID != firstOrg {
		t.Fatal("Connects handed out the host's own record")
	}
}

func TestAScriptWithNoOrganizationNamesNone(t *testing.T) {
	host := newTestHost(t)
	claim := openFixtureDoorbell(t, host)
	defer func() { _ = claim.Close() }()
	if _, err := host.ReadOpener(context.Background(), "conv_1", "c0004", 48000); err != nil {
		t.Fatalf("ReadOpener: %v", err)
	}
	if id, known := host.Organization(); known || id != "" {
		t.Fatalf("Organization: %q %v", id, known)
	}
	if connects := host.Connects(); len(connects) != 1 || connects[0].OrganizationID != "" {
		t.Fatalf("Connects: %+v", connects)
	}
}

func TestTheFeatureListIsTheScriptsFromTheStart(t *testing.T) {
	host := newTestHost(t)
	if features, known := host.PlatformFeatures(); !known || features == nil || len(features) != 0 {
		t.Fatalf("a script naming none: %v %v, want the empty list", features, known)
	}
	script := testScript()
	script.PlatformFeatures = []string{"reconcile"}
	named, err := New(script)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if features, _ := named.PlatformFeatures(); !slices.Equal(features, []string{"reconcile"}) {
		t.Fatalf("PlatformFeatures: %v", features)
	}
	named.SetPlatformFeatures(nil)
	if features, known := named.PlatformFeatures(); !known || features == nil || len(features) != 0 {
		t.Fatalf("set to none: %v %v", features, known)
	}
}

func TestRefusedStatusesAreAnErrorUntilAnswerable(t *testing.T) {
	host := newTestHost(t)
	host.SetConversationStatus(firstOrg, contracts.StatusLeft)
	host.RefuseStatuses(true)
	if got, err := host.ConversationStatuses(context.Background(), []string{firstOrg}); err == nil || got != nil {
		t.Fatalf("refused: %v %v", got, err)
	}
	host.RefuseStatuses(false)
	got, err := host.ConversationStatuses(context.Background(), []string{firstOrg, secondOrg})
	if err != nil || got[firstOrg] != contracts.StatusLeft || got[secondOrg] != contracts.StatusUnknown {
		t.Fatalf("answered: %v %v", got, err)
	}
	ids := make([]string, contracts.ConversationStatusMaxIDs+1)
	if _, err := host.ConversationStatuses(context.Background(), ids); !errors.Is(err, contracts.ErrTooManyConversations) {
		t.Fatalf("over the bound: %v", err)
	}
}

// The script's two fields go through the schema, bounds included.
func TestTheSchemaTakesTheOrganizationAndTheFeatureListWithinTheirBounds(t *testing.T) {
	loadable := testScript()
	loadable.Assert.RingsDelivered = 1
	base, err := json.Marshal(loadable)
	if err != nil {
		t.Fatal(err)
	}
	with := func(fields string) string {
		return strings.TrimSuffix(string(base), "}") + "," + fields + "}"
	}
	accepted := with(`"organizationId":"` + firstOrg + `","platformFeatures":["reconcile"]`)
	script, err := Load(bytes.NewReader([]byte(accepted)))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if script.OrganizationID != firstOrg || !slices.Equal(script.PlatformFeatures, []string{"reconcile"}) {
		t.Fatalf("loaded %q %v", script.OrganizationID, script.PlatformFeatures)
	}
	tooMany := make([]string, 33)
	for i := range tooMany {
		tooMany[i] = `"f"`
	}
	for _, refused := range []string{
		`"organizationId":"not-a-uuid"`,
		`"platformFeatures":[` + strings.Join(tooMany, ",") + `]`,
		`"platformFeatures":[""]`,
		`"platformFeatures":["` + strings.Repeat("f", 65) + `"]`,
	} {
		if _, err := Load(bytes.NewReader([]byte(with(refused)))); err == nil {
			t.Fatalf("the schema took %s", refused)
		}
	}
}
