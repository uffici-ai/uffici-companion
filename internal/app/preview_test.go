package app

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/uffici-ai/uffici-companion/internal/infra/gateway/gatewaytest"
	"github.com/uffici-ai/uffici-companion/internal/registry"
	"github.com/uffici-ai/uffici-companion/internal/setup"
	"github.com/uffici-ai/uffici-companion/internal/testwait"
)

const (
	previewAgent = "e2a7f46c-aa42-48ec-ae37-a63815f4a700"
	previewOrg   = "44ba097b-4e0a-4165-9dc3-aba24790df65"
)

func previewConfig(t *testing.T, double *gatewaytest.Double) Config {
	t.Helper()
	return Config{GatewayURL: double.URL(), CAFile: writeCA(t, double, t.TempDir()), Version: "9.9.9"}
}

func TestAPreviewIsReadAsSetupNeedsIt(t *testing.T) {
	double := gatewaytest.New()
	t.Cleanup(double.Close)
	config := previewConfig(t, double)
	double.OfferPairingIn("K7QP-2XMD", gatewaytest.PairingOffer{
		AgentID: previewAgent, OrgSlug: "acme", AgentSlug: "smith", Key: "uffici_live_key_9e9c", OrganizationID: previewOrg,
	})
	answer, result, _ := PreviewPairing(context.Background(), config, "K7QP-2XMD")
	if result != PreviewNamed || answer.AgentSlug != "smith" || answer.OrganizationID != previewOrg {
		t.Fatalf("a named code: %+v, %d", answer, result)
	}
	if _, result, _ := PreviewPairing(context.Background(), config, "ZZZZ-ZZZZ"); result != PreviewGone {
		t.Fatalf("an unknown code: %d", result)
	}
	// A gateway from before the preview: a bare 404 that is not its envelope.
	double.Inject("pairing-preview", gatewaytest.Injected{Status: 404, ContentType: "text/plain", Body: "Not Found"})
	if _, result, _ := PreviewPairing(context.Background(), config, "K7QP-2XMD"); result != PreviewOlderGateway {
		t.Fatalf("an older gateway: %d", result)
	}
	// The gateway's own 404 with another class, or an outage, is a failure, never "older".
	double.Inject("pairing-preview", gatewaytest.Injected{Status: 503, Body: gatewaytest.Envelope("unavailable", true, nil)})
	if _, result, class := PreviewPairing(context.Background(), config, "K7QP-2XMD"); result != PreviewFailed || class != "unavailable" {
		t.Fatalf("an outage: %d %q", result, class)
	}
}

func TestIdentifyHomeNamesTheAgentOfAKeyAndNothingWithout(t *testing.T) {
	double := gatewaytest.New()
	t.Cleanup(double.Close)
	double.NameAgent(previewAgent, "smith")
	double.SetOrganization(previewOrg)
	config := previewConfig(t, double)
	home := t.TempDir()
	if _, _, _, ok := IdentifyHome(context.Background(), config, home); ok {
		t.Fatal("a home with no key was identified")
	}
	writeKey(t, home, 0o600)
	if _, err := EnsureInstanceID(home); err != nil {
		t.Fatal(err)
	}
	agentID, slug, org, ok := IdentifyHome(context.Background(), config, home)
	if !ok || agentID != previewAgent || slug != "smith" || org != previewOrg {
		t.Fatalf("IdentifyHome = %q %q %q %v", agentID, slug, org, ok)
	}
}

// 🔴 Every accepted connect ticket keeps the home's agent.json current — the
// short name a portal rename moves included — and a home that names another
// agent is never written over (#3426 requirement 8).
func TestTheDaemonKeepsItsHomesAgentFileCurrent(t *testing.T) {
	double := gatewaytest.New()
	t.Cleanup(double.Close)
	double.NameAgent(previewAgent, "smith-renamed")
	double.SetOrganization(previewOrg)
	home := shortHome(t)
	writeKey(t, home, 0o600)
	if err := setup.WriteAgentIdentity(home, setup.AgentIdentity{AgentID: previewAgent, Slug: "smith", OrganizationID: previewOrg}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int, 1)
	go func() {
		code, _ := Run(ctx, Config{
			Home: home, AgentsHost: registry.KindGateway, GatewayURL: double.URL(),
			CAFile: writeCA(t, double, home), Transport: "socket",
			SocketPath: filepath.Join(home, SocketFile), TCPAddr: "127.0.0.1:0", Version: "9.9.9",
		}, &syncBuffer{})
		done <- code
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(testwait.Eventually):
			t.Error("the daemon did not stop")
		}
	})
	deadline := time.Now().Add(testwait.Eventually)
	for {
		identity, err := setup.ReadAgentIdentity(home)
		if err == nil && identity.Slug == "smith-renamed" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("agent.json was not refreshed: %+v, %v", identity, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := os.Stat(filepath.Join(home, setup.AgentFile)); err != nil {
		t.Fatal(err)
	}
}
