package app

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/uffici-ai/uffici-companion/internal/contracts"
	"github.com/uffici-ai/uffici-companion/internal/registry"
	"github.com/uffici-ai/uffici-companion/internal/setup"
	"github.com/uffici-ai/uffici-companion/internal/testwait"
)

// 🔴 #3426: two agents' homes on one machine, one program. Each companion
// answers its own fixture's rings through its own plugin, and each plugin is
// told the other agent's home is never its harness's to read or write.
func TestTwoHomesOnOneMachineEachAnswerTheirOwnRings(t *testing.T) {
	user, err := os.MkdirTemp("", "u")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(user) })
	t.Setenv("HOME", user)
	t.Setenv("XDG_CONFIG_HOME", "")
	first := setup.DefaultHome(user)
	second := filepath.Join(setup.ProfilesRoot(user), "second")
	for _, dir := range []string{first, second} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		// Each home holds its key, as a paired one does: an empty folder is not a home.
		if err := os.WriteFile(filepath.Join(dir, "agent-key"), []byte("k\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), testwait.Eventually)
	defer cancel()

	type run struct {
		home, other string
		done        chan int
		logs        *syncBuffer
	}
	runs := []*run{{home: first, other: second}, {home: second, other: first}}
	for _, r := range runs {
		r.done, r.logs = make(chan int, 1), &syncBuffer{}
		token, err := EnsureToken(r.home, "")
		if err != nil {
			t.Fatal(err)
		}
		socket := filepath.Join(r.home, SocketFile)
		config := Config{
			Home: r.home, FixturePath: fixturePath(t), Once: true,
			Transport: contracts.TransportSocket, SocketPath: socket,
			AgentsHost: registry.KindFixture, Version: "test",
		}
		go func(r *run) {
			code, _ := Run(ctx, config, r.logs)
			r.done <- code
		}(r)
		plugin := dialPlugin(t, socket, token)
		machine, _ := plugin.hello["machine"].(map[string]any)
		roots, _ := machine["denyRoots"].([]any)
		other, err := filepath.EvalSymlinks(r.other)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(roots, any(other)) {
			t.Errorf("the plugin of %s was not told the other home %s: %v", r.home, other, roots)
		}
		pluginCtx, stop := context.WithCancel(ctx)
		t.Cleanup(stop)
		go plugin.answer(pluginCtx, t)
	}
	for _, r := range runs {
		select {
		case code := <-r.done:
			if code != ExitOK {
				t.Errorf("the companion of %s exited %d\n%s", r.home, code, r.logs.misses())
			}
		case <-ctx.Done():
			t.Fatalf("the companion of %s never finished", r.home)
		}
	}
}
