package gateway_test

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/uffici-ai/uffici-companion/internal/contracts"
	"github.com/uffici-ai/uffici-companion/internal/infra/gateway"
	"github.com/uffici-ai/uffici-companion/internal/infra/gateway/gatewaytest"
)

// The conversations #3420's status cases ask about.
const (
	liveConversation   = "5d2b6a07-8e9f-4bd2-8a6d-7f1e0c9b8a76"
	purgedConversation = "6e3c7b18-9fa0-4ce3-9b7e-8a2f1d0c9b87"
	organizationID     = "7f4d8c29-a0b1-4df4-8c8f-9b3a2e1d0c98"
	// featureMarker is a feature's name: the companion logs the list's count,
	// never its words.
	featureMarker = "feature-marker-never-logged"
)

func statusAnswer(t *testing.T, r *rig, ids ...string) (map[string]contracts.ConversationStatus, error) {
	t.Helper()
	return r.host.ConversationStatuses(context.Background(), ids)
}

func assertNoReconcileTicketLogged(t *testing.T, r *rig) {
	t.Helper()
	if strings.Contains(r.logs.String(), "reconcile-ticket-") {
		t.Fatalf("a log line carries the reconcile ticket:\n%s", r.logs.String())
	}
}

func TestStatusesAreAskedUnderOneReusableReconcileTicket(t *testing.T) {
	r := newRig(t)
	r.double.SetConversationStatus(purgedConversation, "purged")
	r.double.SetConversationStatus(liveConversation, "live")
	for range 2 {
		got, err := statusAnswer(t, r, liveConversation, purgedConversation)
		if err != nil {
			t.Fatalf("ConversationStatuses: %v", err)
		}
		if got[liveConversation] != contracts.StatusLive || got[purgedConversation] != contracts.StatusPurged {
			t.Fatalf("answered %v", got)
		}
	}
	if mints := r.double.Mints("reconcile"); mints != 1 {
		t.Fatalf("minted %d reconcile tickets for two calls, want 1: the ticket is reusable for its life", mints)
	}
	if refusals := r.double.Refusals(); len(refusals) != 0 {
		t.Fatalf("the double refused a body: %v", refusals)
	}
	if !strings.Contains(r.logs.String(), "the conversation statuses were answered") {
		t.Fatalf("no line said the statuses were answered:\n%s", r.logs.String())
	}
	assertNoReconcileTicketLogged(t, r)
}

func TestAnEmptyListAsksNothing(t *testing.T) {
	r := newRig(t)
	got, err := statusAnswer(t, r)
	if err != nil || len(got) != 0 || got == nil {
		t.Fatalf("an empty list answered %v %v, want an empty map", got, err)
	}
	if mints := r.double.Mints("reconcile"); mints != 0 {
		t.Fatalf("an empty list minted %d tickets", mints)
	}
}

func TestARefusedReconcileTicketIsReMintedOnceAndNoMore(t *testing.T) {
	r := newRig(t)
	expired := gatewaytest.Injected{Status: 401, Body: gatewaytest.Envelope("ticket_expired", false, nil)}
	r.double.Inject("reconcile-status", expired)
	if _, err := statusAnswer(t, r, liveConversation); err != nil {
		t.Fatalf("one refused ticket was not cured by a fresh one: %v", err)
	}
	if mints := r.double.Mints("reconcile"); mints != 2 {
		t.Fatalf("minted %d, want 2: the refused ticket is replaced once", mints)
	}

	r.double.Inject("reconcile-status", expired, expired)
	_, err := statusAnswer(t, r, liveConversation)
	if classOf(err) != "ticket_expired" {
		t.Fatalf("two refusals answered %v, want the class ticket_expired", err)
	}
	if mints := r.double.Mints("reconcile"); mints != 3 {
		t.Fatalf("minted %d, want 3: a second refusal is not re-minted again", mints)
	}
	assertNoReconcileTicketLogged(t, r)
}

// 🔴 An older platform answers the route with a codeless 404, which the gateway
// turns into `unsupported`; a newer one may say `not_found`. Both are "no
// answer" — never a status the caller would act on.
func TestEveryFailureIsAnErrorAndNothingIsRetried(t *testing.T) {
	for _, testCase := range []struct {
		name   string
		answer gatewaytest.Injected
		class  string
	}{
		{"unsupported", gatewaytest.Injected{Status: 404, Body: gatewaytest.Envelope("unsupported", false, nil)}, "unsupported"},
		{"not found", gatewaytest.Injected{Status: 404, Body: gatewaytest.Envelope("not_found", false, nil)}, "not_found"},
		{"unavailable", gatewaytest.Injected{Status: 503, Body: gatewaytest.Envelope("platform_unavailable", true, nil)}, "platform_unavailable"},
		{"a status outside the five", gatewaytest.Injected{Status: 200, Body: `{"statuses":{"` + liveConversation + `":"gone"}}`}, "platform_error"},
		{"no statuses", gatewaytest.Injected{Status: 200, Body: `{}`}, "platform_error"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			r := newRig(t)
			r.double.SetConversationStatus(liveConversation, "live")
			r.double.Inject("reconcile-status", testCase.answer)
			got, err := statusAnswer(t, r, liveConversation)
			if err == nil || got != nil {
				t.Fatalf("answered %v %v, want an error and no statuses", got, err)
			}
			if classOf(err) != testCase.class {
				t.Fatalf("class %q, want %q", classOf(err), testCase.class)
			}
			if mints := r.double.Mints("reconcile"); mints != 1 {
				t.Fatalf("minted %d: nothing but a refused ticket is tried again", mints)
			}
			if !strings.Contains(r.logs.String(), "the conversation statuses were not answered") {
				t.Fatalf("no line said the statuses went unanswered:\n%s", r.logs.String())
			}
		})
	}
}

func TestAnIDTheAnswerLeavesOutIsUnknownAndOneNotAskedIsDropped(t *testing.T) {
	r := newRig(t)
	r.double.Inject("reconcile-status", gatewaytest.Injected{
		Status: 200, Body: `{"statuses":{"` + purgedConversation + `":"purged","` + organizationID + `":"live"}}`,
	})
	got, err := statusAnswer(t, r, liveConversation, purgedConversation)
	if err != nil {
		t.Fatalf("ConversationStatuses: %v", err)
	}
	if len(got) != 2 || got[liveConversation] != contracts.StatusUnknown || got[purgedConversation] != contracts.StatusPurged {
		t.Fatalf("answered %v", got)
	}
}

func TestTooManyConversationsAreRefusedBeforeAnyCall(t *testing.T) {
	r := newRig(t)
	ids := make([]string, contracts.ConversationStatusMaxIDs+1)
	for i := range ids {
		ids[i] = liveConversation
	}
	if _, err := statusAnswer(t, r, ids...); !errors.Is(err, contracts.ErrTooManyConversations) {
		t.Fatalf("answered %v", err)
	}
	if mints := r.double.Mints("reconcile"); mints != 0 {
		t.Fatalf("minted %d for a call refused locally", mints)
	}
}

// ── The organization and the feature list ──────────────────────────────────

func TestAnOlderGatewayNamesNoOrganizationAndAnEmptyFeatureList(t *testing.T) {
	r := newRig(t)
	if _, known := r.host.PlatformFeatures(); known {
		t.Fatal("the list was known before the platform said anything")
	}
	r.open(t)
	r.connected(t)
	waitFor(t, "the hello's list", func() bool { _, known := r.host.PlatformFeatures(); return known })
	features, _ := r.host.PlatformFeatures()
	if len(features) != 0 || features == nil {
		t.Fatalf("an older gateway's hello left %v, want the empty list", features)
	}
	if id, known := r.host.Organization(); known || id != "" {
		t.Fatalf("an answer naming no organization reported %q", id)
	}
}

func TestTheOrganizationComesFromTheConnectTicket(t *testing.T) {
	r := newRig(t, func(d *gatewaytest.Double) { d.SetOrganization(organizationID) })
	r.open(t)
	r.connected(t)
	if id, known := r.host.Organization(); !known || id != organizationID {
		t.Fatalf("Organization: %q %v", id, known)
	}
}

func TestAListOutsideThePlatformsBoundsIsKeptAsEmpty(t *testing.T) {
	long := make([]string, 33)
	for i := range long {
		long[i] = "f"
	}
	r := newRig(t, func(d *gatewaytest.Double) { d.SetPlatformFeatures([]string{"a"}) })
	r.open(t)
	r.connected(t)
	waitFor(t, "the hello's list", func() bool { f, _ := r.host.PlatformFeatures(); return len(f) == 1 })
	// The conversation ticket carries the next list; one too long is not the platform speaking.
	r.double.SetPlatformFeatures(long)
	if _, err := r.host.ReadOpener(context.Background(), conversationID, "1043", 48000); err != nil {
		t.Fatalf("ReadOpener: %v", err)
	}
	if f, known := r.host.PlatformFeatures(); !known || len(f) != 0 {
		t.Fatalf("a 33-entry list was kept as %v", f)
	}
}

// 🔴 The list is stored 0600 and read back on a restart with no network, and
// its words never reach a log line.
func TestTheFeatureListSurvivesARestartWithNoNetwork(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "state")
	double := gatewaytest.New()
	t.Cleanup(double.Close)
	double.SetPlatformFeatures([]string{featureMarker})
	logs := &syncBuffer{}
	logger := slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	host, err := gateway.New(gateway.Options{
		BaseURL: double.URL(), Key: gatewaytest.Key, InstanceID: instanceID, HTTPClient: double.Client(),
		Logger: logger, StateDir: stateDir, Sleep: func(context.Context, time.Duration) error { return nil },
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	claim, err := host.OpenDoorbell(context.Background(), contracts.Handlers{
		OnRing: func(contracts.Ring) {}, OnCancel: func(string, contracts.CancelReason) {}, OnDisconnect: func(string) {},
	})
	if err != nil {
		t.Fatalf("OpenDoorbell: %v", err)
	}
	waitFor(t, "the list to be stored", func() bool {
		_, err := os.Stat(filepath.Join(stateDir, gateway.PlatformFeaturesFile))
		return err == nil
	})
	_ = claim.Close()
	_ = host.Close()

	info, err := os.Stat(filepath.Join(stateDir, gateway.PlatformFeaturesFile))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("stored as %v %v, want 0600", info, err)
	}
	raw, _ := os.ReadFile(filepath.Join(stateDir, gateway.PlatformFeaturesFile))
	if string(raw) != `{"features":["`+featureMarker+`"]}` {
		t.Fatalf("stored %s", raw)
	}

	offline, err := gateway.New(gateway.Options{
		BaseURL: "https://127.0.0.1:1", Key: gatewaytest.Key, InstanceID: instanceID,
		Logger: logger, StateDir: stateDir,
	})
	if err != nil {
		t.Fatalf("New offline: %v", err)
	}
	t.Cleanup(func() { _ = offline.Close() })
	if features, known := offline.PlatformFeatures(); !known || !slices.Equal(features, []string{featureMarker}) {
		t.Fatalf("after a restart with no network: %v %v", features, known)
	}
	if strings.Contains(logs.String(), featureMarker) {
		t.Fatalf("a log line carries a feature's name:\n%s", logs.String())
	}
	if !strings.Contains(logs.String(), `"count":1`) {
		t.Fatalf("the change was not logged by its count:\n%s", logs.String())
	}
}

func TestAnUnreadableStoredListIsIgnoredAndSaidSo(t *testing.T) {
	stateDir := t.TempDir()
	for _, content := range []string{`not json`, `{"features":null}`, `{"features":[""]}`} {
		if err := os.WriteFile(filepath.Join(stateDir, gateway.PlatformFeaturesFile), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		logs := &syncBuffer{}
		host, err := gateway.New(gateway.Options{
			BaseURL: "https://127.0.0.1:1", Key: gatewaytest.Key, InstanceID: instanceID, StateDir: stateDir,
			Logger: slog.New(slog.NewJSONHandler(logs, nil)),
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if _, known := host.PlatformFeatures(); known {
			t.Fatalf("%s was read as a list", content)
		}
		if !strings.Contains(logs.String(), "the stored platform feature list is not readable") {
			t.Fatalf("%s was ignored with nothing said:\n%s", content, logs.String())
		}
		_ = host.Close()
	}
}

func TestAStateDirectoryThatIsAFileIsReportedNotFatal(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "state")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	logs := &syncBuffer{}
	double := gatewaytest.New()
	t.Cleanup(double.Close)
	double.SetPlatformFeatures([]string{"a"})
	host, err := gateway.New(gateway.Options{
		BaseURL: double.URL(), Key: gatewaytest.Key, InstanceID: instanceID, HTTPClient: double.Client(),
		StateDir: blocker, Logger: slog.New(slog.NewJSONHandler(logs, nil)),
		Sleep: func(context.Context, time.Duration) error { return nil },
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = host.Close() })
	claim, err := host.OpenDoorbell(context.Background(), contracts.Handlers{
		OnRing: func(contracts.Ring) {}, OnCancel: func(string, contracts.CancelReason) {}, OnDisconnect: func(string) {},
	})
	if err != nil {
		t.Fatalf("OpenDoorbell: %v", err)
	}
	t.Cleanup(func() { _ = claim.Close() })
	waitFor(t, "the store failure to be said", func() bool {
		return strings.Contains(logs.String(), "the platform feature list could not be stored")
	})
	if features, known := host.PlatformFeatures(); !known || !slices.Equal(features, []string{"a"}) {
		t.Fatalf("a failed store lost the list in memory: %v %v", features, known)
	}
}

func TestAReconcileMintWithNoTicketIsAPlatformError(t *testing.T) {
	r := newRig(t)
	r.double.Inject("reconcile-ticket", gatewaytest.Injected{Status: 200, Body: `{"ticket":"","expiresAt":"2026-12-05T10:00:00Z"}`})
	if _, err := statusAnswer(t, r, liveConversation); classOf(err) != "platform_error" {
		t.Fatalf("a mint answering no ticket gave %v", err)
	}
	r.double.Inject("reconcile-ticket", gatewaytest.Injected{Status: 401, Body: gatewaytest.Envelope("unauthorized", false, nil)})
	if _, err := statusAnswer(t, r, liveConversation); classOf(err) != "unauthorized" {
		t.Fatalf("a refused mint gave %v", err)
	}
}
