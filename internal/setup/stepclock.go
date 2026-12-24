package setup

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"
)

// ProgressInterval is how long a step runs before the person is told it is
// still running, and how often after that (#3507): a silent terminal reads as
// a hang.
const ProgressInterval = 10 * time.Second

// stepPrefix starts every line that announces a step.
const stepPrefix = "step: "

// stepClock is setup's output as the person sees it, timed by its steps
// (#3507). It passes every byte through unchanged and watches for the lines
// that start a step: without verbose, a step still running after the interval
// gets one `still running` line per interval; with verbose, every step's
// elapsed time is printed when the next one starts, and the last at Close.
//
// 🔴 It prints only a step's own announcement, which never carries a pairing
// code, a key or a token — nothing it adds can disclose what the rest of setup
// masks.
type stepClock struct {
	mu       sync.Mutex
	out      io.Writer
	verbose  bool
	interval time.Duration
	now      func() time.Time

	// current is the running step's announcement, without its prefix.
	current string
	started time.Time
	// lastSaid is when the running step was last spoken of.
	lastSaid time.Time
	// atLineStart is whether the output ends a line: a progress line is never
	// written into the middle of a step's own output.
	atLineStart bool
	// holds counts the waits on the person in progress: no progress line then.
	holds int

	stop chan struct{}
	done chan struct{}
}

// newStepClock starts the clock over out; Close stops it.
func newStepClock(out io.Writer, verbose bool, interval time.Duration, now func() time.Time) *stepClock {
	if interval <= 0 {
		interval = ProgressInterval
	}
	c := &stepClock{
		out: out, verbose: verbose, interval: interval, now: now,
		atLineStart: true, stop: make(chan struct{}), done: make(chan struct{}),
	}
	go c.tick()
	return c
}

// Write passes p through, noting every step a line of it announces.
func (c *stepClock) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	rest := p
	for len(rest) > 0 {
		line := rest
		if i := bytes.IndexByte(rest, '\n'); i >= 0 {
			line = rest[:i+1]
		}
		if c.atLineStart && bytes.HasPrefix(line, []byte(stepPrefix)) {
			c.begin(strings.TrimSpace(string(line[len(stepPrefix):])))
		}
		c.atLineStart = line[len(line)-1] == '\n'
		rest = rest[len(line):]
	}
	return c.out.Write(p)
}

// begin ends the running step and starts the next. Holds mu.
func (c *stepClock) begin(step string) {
	c.finish()
	c.current, c.started = step, c.now()
	c.lastSaid = c.started
}

// finish says how long the running step took, when verbose. Holds mu.
func (c *stepClock) finish() {
	if c.current == "" || !c.verbose {
		return
	}
	c.say(fmt.Sprintf("took %s: %s", seconds(c.now().Sub(c.started)), c.current))
}

// say writes one line of the clock's own, on a line of its own. Holds mu.
func (c *stepClock) say(line string) {
	if !c.atLineStart {
		_, _ = io.WriteString(c.out, "\n")
	}
	_, _ = io.WriteString(c.out, line+"\n")
	c.atLineStart = true
}

// tick speaks of a long step once per interval, without verbose.
func (c *stepClock) tick() {
	defer close(c.done)
	ticker := time.NewTicker(c.interval / 4)
	defer ticker.Stop()
	for {
		select {
		case <-c.stop:
			return
		case <-ticker.C:
			c.mu.Lock()
			now := c.now()
			if !c.verbose && c.holds == 0 && c.current != "" && c.atLineStart && now.Sub(c.lastSaid) >= c.interval {
				c.say(fmt.Sprintf("still running: %s (%s)", c.current, seconds(now.Sub(c.started))))
				c.lastSaid = now
			}
			c.mu.Unlock()
		}
	}
}

// Close stops the clock and, when verbose, says how long the last step took.
func (c *stepClock) Close() {
	close(c.stop)
	<-c.done
	c.mu.Lock()
	defer c.mu.Unlock()
	c.finish()
	c.current = ""
}

// seconds is a duration as a person reads it: whole seconds, at least one.
func seconds(d time.Duration) string {
	s := int(d.Round(time.Second) / time.Second)
	if s < 1 {
		s = 1
	}
	return fmt.Sprintf("%ds", s)
}

// held runs fn with the clock silent: a question waiting at the terminal, or a
// pairing that prints its own wait, must not be talked over.
func (c *stepClock) held(fn func()) {
	c.mu.Lock()
	c.holds++
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		c.holds--
		c.lastSaid = c.now()
		c.mu.Unlock()
	}()
	fn()
}

// hold wraps every side of opts that waits on the person or speaks for itself.
func (c *stepClock) hold(opts Options) Options {
	if confirm := opts.Confirm; confirm != nil {
		opts.Confirm = func(question string) (yes, answered bool) {
			c.held(func() { yes, answered = confirm(question) })
			return yes, answered
		}
	}
	if ask := opts.Ask; ask != nil {
		opts.Ask = func(prompt string) (line string, answered bool) {
			c.held(func() { line, answered = ask(prompt) })
			return line, answered
		}
	}
	if pause := opts.Pause; pause != nil {
		opts.Pause = func(lead []string, prompt string) (ok bool) {
			c.held(func() { ok = pause(lead, prompt) })
			return ok
		}
	}
	if pair := opts.Pair; pair != nil {
		opts.Pair = func(ctx context.Context) (code int) {
			c.held(func() { code = pair(ctx) })
			return code
		}
	}
	return opts
}

// holdWhile runs fn with out's clock silent, when out is one.
func holdWhile(out io.Writer, fn func()) {
	if clock, ok := out.(*stepClock); ok {
		clock.held(fn)
		return
	}
	fn()
}
