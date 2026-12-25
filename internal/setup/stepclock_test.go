package setup

import (
	"context"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// lockedBuffer is a terminal the clock and a step's process write to at once.
type lockedBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// slowStep runs a real install step that prints, then stays silent for a
// while, through the clock — what `npm ci` did on the person's terminal.
func slowStep(t *testing.T, verbose bool) string {
	t.Helper()
	term := &lockedBuffer{}
	clock := newStepClock(term, verbose, 80*time.Millisecond, time.Now)
	_, _ = clock.Write([]byte("step: the plugin's install step 1 of 2\n"))
	err := runManifestStep(context.Background(), StepInstall, 0, PluginStep{}, stepRun{
		Argv: []string{"/bin/sh", "-c", "echo streamed output; sleep 0.4"},
		Dir:  t.TempDir(), Out: clock, Env: os.Environ(),
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = clock.Write([]byte("step: run uffici doctor\n"))
	clock.Close()
	return term.String()
}

// 🔴 #3507: without --verbose a long step is never silent — it is spoken of
// once per interval, between its own lines, never inside one.
func TestALongStepSaysItIsStillRunningWithoutVerbose(t *testing.T) {
	out := slowStep(t, false)
	if !strings.Contains(out, "streamed output\n") {
		t.Fatalf("the step's own output did not reach the terminal:\n%s", out)
	}
	if !strings.Contains(out, "\nstill running: the plugin's install step 1 of 2 (") {
		t.Fatalf("a long step said nothing while it ran:\n%s", out)
	}
	if strings.Contains(out, "took ") {
		t.Fatalf("a run without --verbose timed its steps:\n%s", out)
	}
	if strings.Contains(out, "still running: run uffici doctor") {
		t.Fatalf("a step that ended quickly was spoken of:\n%s", out)
	}
}

// 🔴 #3507: with --verbose the step's output streams and every step's elapsed
// time is said when it ends, the last one at Close.
func TestVerboseSaysHowLongEveryStepTook(t *testing.T) {
	out := slowStep(t, true)
	for _, want := range []string{
		"streamed output\n",
		"took 1s: the plugin's install step 1 of 2\n",
		"took 1s: run uffici doctor\n",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("want %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, "still running") {
		t.Fatalf("a verbose run printed progress lines too:\n%s", out)
	}
	if strings.Index(out, "streamed output") > strings.Index(out, "took 1s: the plugin's install step 1 of 2") {
		t.Fatalf("a step was timed before it ended:\n%s", out)
	}
}

// A question at the terminal, the pairing and a sign-in are not talked over:
// the clock is silent while the person is asked, and counts its interval
// again from the answer.
func TestTheClockIsSilentWhileThePersonIsAsked(t *testing.T) {
	term := &lockedBuffer{}
	clock := newStepClock(term, false, 40*time.Millisecond, time.Now)
	opts := clock.hold(Options{
		Confirm: func(string) (bool, bool) { time.Sleep(250 * time.Millisecond); return true, true },
		Ask:     func(string) (string, bool) { time.Sleep(250 * time.Millisecond); return "y", true },
		Pair:    func(context.Context) int { time.Sleep(250 * time.Millisecond); return 0 },
	})
	_, _ = clock.Write([]byte("step: pair this machine with your agent\n"))
	if yes, answered := opts.Confirm("Install this key? [Y/n] "); !yes || !answered {
		t.Fatal("the held question lost its answer")
	}
	if line, answered := opts.Ask("Folders: "); line != "y" || !answered {
		t.Fatal("the held line lost its answer")
	}
	if code := opts.Pair(context.Background()); code != 0 {
		t.Fatalf("the held pairing lost its exit %d", code)
	}
	holdWhile(clock, func() { time.Sleep(250 * time.Millisecond) })
	clock.Close()
	if out := term.String(); strings.Contains(out, "still running") {
		t.Fatalf("the clock talked over a wait on the person:\n%s", out)
	}
}

// A line written in pieces is one line: a step announced across two writes is
// still a step, and a piece that is not at a line's start is never one.
func TestTheClockReadsLinesAcrossWrites(t *testing.T) {
	term := &lockedBuffer{}
	clock := newStepClock(term, true, time.Hour, time.Now)
	_, _ = clock.Write([]byte("npm: "))
	_, _ = clock.Write([]byte("step: not one\nstep: one\n"))
	clock.Close()
	out := term.String()
	if out != "npm: step: not one\nstep: one\ntook 1s: one\n" {
		t.Fatalf("got %q", out)
	}
	if got := seconds(2600 * time.Millisecond); got != "3s" {
		t.Fatalf("seconds rounded to %q", got)
	}
}
