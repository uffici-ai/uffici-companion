package app

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/uffici-ai/uffici-companion/internal/contracts"
	"github.com/uffici-ai/uffici-companion/internal/registry"
	"github.com/uffici-ai/uffici-companion/internal/setup"
	"github.com/uffici-ai/uffici-companion/internal/testwait"
)

// #3426 requirement 20: the first home to serve a workspace owns it; a second
// agent's home pointed at the same folder is refused, the first is not.
func TestASecondHomeOnOneWorkspaceIsRefused(t *testing.T) {
	user := t.TempDir()
	first := setup.DefaultHome(user)
	second := filepath.Join(setup.ProfilesRoot(user), "other")
	workspace := filepath.Join(t.TempDir(), "shared")
	for _, dir := range []string{first, second, workspace} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := checkWorkspaceOwner(workspace, first); err != nil {
		t.Fatalf("an unowned workspace was refused: %v", err)
	}
	if err := claimWorkspace(workspace, first); err != nil {
		t.Fatal(err)
	}
	if err := checkWorkspaceOwner(workspace, first); err != nil {
		t.Fatalf("its owner was refused: %v", err)
	}
	err := checkWorkspaceOwner(workspace, second)
	if err == nil || !strings.Contains(err.Error(), "another agent's") {
		t.Fatalf("a second home was not refused: %v", err)
	}
	if strings.Contains(err.Error(), workspace) || strings.Contains(err.Error(), first) {
		t.Fatalf("the refusal names a folder: %v", err)
	}
	if err := checkWorkspaceOwner(filepath.Join(t.TempDir(), "absent"), second); err != nil {
		t.Fatalf("a workspace not made yet was refused: %v", err)
	}
}

// A workspace whose owning home was moved or deleted by hand is not another
// agent's any more: the next home claims it (#3426 review).
func TestAWorkspaceWhoseOwnerIsGoneIsClaimable(t *testing.T) {
	user := t.TempDir()
	gone := filepath.Join(setup.ProfilesRoot(user), "gone")
	next := setup.DefaultHome(user)
	workspace := filepath.Join(t.TempDir(), "shared")
	for _, dir := range []string{gone, next, workspace} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := claimWorkspace(workspace, gone); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(gone); err != nil {
		t.Fatal(err)
	}
	if err := checkWorkspaceOwner(workspace, next); err != nil {
		t.Fatalf("a workspace whose owner is gone was refused: %v", err)
	}
}

// A profile home takes UFFICI_WORKSPACE only inside itself; the default home
// keeps taking it anywhere.
func TestAProfileHomeIgnoresAWorkspaceOutsideIt(t *testing.T) {
	user := t.TempDir()
	profile := filepath.Join(setup.ProfilesRoot(user), "other")
	if err := os.MkdirAll(profile, 0o700); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "ws")
	config, err := LoadConfig(env(map[string]string{"UFFICI_HOME": profile, "UFFICI_WORKSPACE": outside}), Config{})
	if err != nil {
		t.Fatal(err)
	}
	if !config.WorkspaceEnvIgnored || config.Workspace != filepath.Join(profile, "workspace") {
		t.Fatalf("an outside workspace was taken: %+v", config.Workspace)
	}
	inside := filepath.Join(profile, "mine")
	config, err = LoadConfig(env(map[string]string{"UFFICI_HOME": profile, "UFFICI_WORKSPACE": inside}), Config{})
	if err != nil || config.WorkspaceEnvIgnored || config.Workspace != inside {
		t.Fatalf("a workspace inside the home was not taken: %v %s", err, config.Workspace)
	}
	config, err = LoadConfig(env(map[string]string{"UFFICI_HOME": setup.DefaultHome(user), "UFFICI_WORKSPACE": outside}), Config{})
	if err != nil || config.WorkspaceEnvIgnored || config.Workspace != outside {
		t.Fatalf("the default home lost its named workspace: %v %s", err, config.Workspace)
	}
}

// Two agents never share the wire's port: a profile home over TCP names one.
func TestAProfileHomeOverTCPNamesItsPort(t *testing.T) {
	user := t.TempDir()
	profile := filepath.Join(setup.ProfilesRoot(user), "other")
	tcp := map[string]string{"UFFICI_HOME": profile, "UFFICI_WIRE_TRANSPORT": string(contracts.TransportTCP)}
	if _, err := LoadConfig(env(tcp), Config{}); err == nil || !strings.Contains(err.Error(), "its own port") {
		t.Fatalf("the default port was taken: %v", err)
	}
	tcp["UFFICI_COMPANION_PORT"] = "7499"
	if config, err := LoadConfig(env(tcp), Config{}); err != nil || config.TCPAddr != "127.0.0.1:7499" {
		t.Fatalf("a named port was refused: %v", err)
	}
	if _, err := LoadConfig(env(map[string]string{"UFFICI_HOME": profile}), Config{TCPAddr: "127.0.0.1:7498", Transport: contracts.TransportTCP}); err != nil {
		t.Fatalf("--tcp was refused: %v", err)
	}
	if _, err := LoadConfig(env(map[string]string{"UFFICI_HOME": setup.DefaultHome(user), "UFFICI_WIRE_TRANSPORT": "tcp"}), Config{}); err != nil {
		t.Fatalf("the default home lost the default port: %v", err)
	}
}

// The daemon itself refuses to start on a workspace another home owns.
func TestRunRefusesAWorkspaceAnotherHomeOwns(t *testing.T) {
	workspace := t.TempDir()
	if err := claimWorkspace(workspace, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	home := shortHome(t)
	ctx, cancel := context.WithTimeout(context.Background(), testwait.Eventually)
	defer cancel()
	code, err := Run(ctx, Config{
		Home: home, FixturePath: fixturePath(t), Once: true, Workspace: workspace,
		Transport: contracts.TransportSocket, SocketPath: filepath.Join(home, SocketFile),
		AgentsHost: registry.KindFixture, Version: "test",
	}, io.Discard)
	if code != ExitConfig || err == nil || !strings.Contains(err.Error(), "another agent's") {
		t.Fatalf("exit %d, %v", code, err)
	}
}

// More folders than a plugin can be told: the plugin is not started, never
// handed a shortened list (#3426 requirement 22).
func TestRunStartsNoPluginBesideTooManyHomes(t *testing.T) {
	user := t.TempDir()
	t.Setenv("HOME", user)
	for i := 0; i <= setup.MaxDenyRoots; i++ {
		dir := filepath.Join(setup.ProfilesRoot(user), "agent-"+strconv.Itoa(i))
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		// A home holds a key: an empty folder is not one.
		if err := os.WriteFile(filepath.Join(dir, "agent-key"), []byte("k\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	home := shortHome(t)
	ctx, cancel := context.WithTimeout(context.Background(), testwait.Eventually)
	defer cancel()
	code, err := Run(ctx, Config{
		Home: home, FixturePath: fixturePath(t), Once: true,
		Transport: contracts.TransportSocket, SocketPath: filepath.Join(home, SocketFile),
		AgentsHost: registry.KindFixture, Version: "test",
	}, io.Discard)
	if code != ExitConfig || err == nil || !strings.Contains(err.Error(), "the plugin was not started") {
		t.Fatalf("exit %d, %v", code, err)
	}
}
