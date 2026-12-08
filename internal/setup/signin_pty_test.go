package setup

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// #3254 acceptance: `uffici sign-in` runs the recorded step ATTACHED TO A
// PSEUDO-TERMINAL — its input, output and error all the terminal — prints the
// sign-in notice there first, and none of the step's output reaches the
// companion's own output.
func TestSignInRunsTheStepOnAPseudoTerminal(t *testing.T) {
	r := newPluginRig(t)
	if code := r.run(); code != ExitOK {
		t.Fatalf("exit %d:\n%s", code, r.out)
	}
	ttyFile := filepath.Join(r.homes().DataDir, "tty")
	record := r.record()
	record.SignInStep = &PluginStep{Command: []string{"kit", "ttycheck", ttyFile}}
	must(t, WriteRecord(r.home, record))

	control, terminal, err := openPTY()
	if err != nil {
		t.Fatalf("opening a pseudo-terminal: %v", err)
	}
	t.Cleanup(func() { _ = control.Close() })
	screen := make(chan string, 1)
	go func() {
		var seen strings.Builder
		_, _ = io.Copy(&seen, control) // ends with EIO once the terminal side closes
		screen <- seen.String()
	}()

	var out strings.Builder
	code := SignIn(context.Background(), SignInOptions{
		CompanionHome: r.home, Env: r.opts.Env, GOOS: r.opts.GOOS,
		Terminal: &Terminal{In: terminal, Out: terminal},
	}, &out)
	_ = terminal.Close()
	if code != ExitOK {
		t.Fatalf("sign-in exited %d: %q", code, out.String())
	}
	raw, err := os.ReadFile(ttyFile)
	if err != nil {
		t.Fatalf("the step did not run: %v", err)
	}
	if string(raw) != "true,true,true" {
		t.Errorf("whether the step's input, output and error were the terminal: %s, want true,true,true", raw)
	}
	seen := <-screen
	notice := strings.Index(seen, "Sign in to the example harness now.")
	step := strings.Index(seen, "step on the terminal")
	if notice < 0 || step < 0 || notice > step {
		t.Errorf("the terminal did not show the notice and then the step: %q", seen)
	}
	if strings.Contains(out.String(), "step on the terminal") {
		t.Errorf("the step's output reached the companion's output: %q", out.String())
	}
}
