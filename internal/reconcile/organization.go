package reconcile

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/uffici-ai/uffici-companion/internal/statedir"
	"github.com/uffici-ai/uffici-companion/internal/waits"
)

// OrganizationFile is the organization id the workspace was last used under
// (#3427), in `$UFFICI_HOME/state/` — never inside the workspace it cleans.
const OrganizationFile = "workspace-organization"

// OrganizationRetry is how soon a failed organization change is tried again.
const OrganizationRetry = 60 * time.Second

// maxOrganizationBytes bounds the marker read: an opaque id, never more.
const maxOrganizationBytes = 256

// Organization is the companion's part of an agent moving to another
// organization (#3427 requirement 4). Asked after each connect ticket and
// before each brief, it compares the organization the workspace was last used
// under with the one Uffici's newest ticket answer named. A difference starts
// the change OFF the caller's goroutine — the doorbell's dispatch goroutine
// carries a person's stop, which must never wait on it — and holds every brief
// until it completes: once, the requests already handed to the plugin are
// ended (closed upstream as errors where their tickets still answer); then the
// plugin is stopped, the companion's own folders under `conversations/` and
// `files/` are removed, the new id is recorded, and the plugin is started
// again, whose hello names the new organization. A failure is retried every
// OrganizationRetry until it completes. Ids and counts only in its lines.
type Organization struct {
	// StateDir is `$UFFICI_HOME/state`.
	StateDir string
	// Current is the organization Uffici's newest ticket answer named.
	Current func() (string, bool)
	// Clear removes the old organization's folders and answers how many; nil
	// removes nothing (a host that moves no files has no workspace).
	Clear func() (int, error)
	// DropRequests ends the requests the plugin holds and answers how many;
	// run once per change.
	DropRequests func(context.Context) int
	// StopPlugin and StartPlugin stop and start the plugin process; nil does
	// nothing (a plugin the companion does not run).
	StopPlugin  func()
	StartPlugin func()
	// Resume briefs what was held, once the change completed (an attaching
	// plugin does the same; both are idempotent).
	Resume func(context.Context)
	// Retry is how soon a failed change is tried again; OrganizationRetry when 0.
	Retry  time.Duration
	Logger *slog.Logger

	mu      sync.Mutex
	ctx     context.Context
	running bool
	done    sync.WaitGroup
}

// Start gives the change its lifetime: a change runs until it completes or ctx
// ends. Without a Start, a change runs under context.Background.
func (o *Organization) Start(ctx context.Context) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.ctx = ctx
}

// Wait returns once no change is running; for a clean shutdown and for tests.
func (o *Organization) Wait() { o.done.Wait() }

// Recorded is the organization the workspace was last used under, else the
// newest answer's — the id the companion's hello names; "" when neither is known.
func (o *Organization) Recorded() string {
	if id, ok := o.read(); ok {
		return id
	}
	if id, known := o.current(); known {
		return id
	}
	return ""
}

// Check is the before-ring step (#3254's list): it starts a change it sees and
// never waits for it — the rings it would hold are held by Owed.
func (o *Organization) Check(context.Context) error {
	o.Owed()
	return nil
}

// Owed reports whether an organization change is owed: true holds a brief. A
// change seen for the first time is started in the background; it never blocks.
func (o *Organization) Owed() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.running {
		return true
	}
	current, known := o.current()
	if !known {
		return false
	}
	recorded, ok := o.read()
	if !ok {
		// The first use under any organization: recorded, nothing removed. Not a
		// change, so not the change's event.
		if err := statedir.WriteFile(o.StateDir, OrganizationFile, []byte(current)); err != nil {
			o.log().Warn("the workspace's organization could not be recorded", slog.String("event", "reconcile.organization_record_failed"), slog.String("errorName", "write_failed"))
		}
		return false
	}
	if recorded == current {
		return false
	}
	o.running = true
	ctx := o.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	o.done.Add(1)
	go o.change(ctx)
	return true
}

// change runs one change to completion, retrying what failed.
func (o *Organization) change(ctx context.Context) {
	defer o.done.Done()
	dropped := 0
	if o.DropRequests != nil {
		dropped = o.DropRequests(ctx)
	}
	if o.StopPlugin != nil {
		o.StopPlugin()
	}
	retry := o.Retry
	if retry <= 0 {
		retry = OrganizationRetry
	}
	removed := 0
	for {
		var ok bool
		if removed, ok = o.attempt(); ok {
			break
		}
		if waits.Sleep(ctx, retry) != nil {
			// The process is ending: the change stays owed, and the next start
			// finds the old id still recorded and runs it again.
			return
		}
	}
	o.mu.Lock()
	o.running = false
	o.mu.Unlock()
	if ctx.Err() != nil {
		// Shutting down: the recorded change stands, and nothing is started.
		return
	}
	if o.StartPlugin != nil {
		o.StartPlugin()
	}
	o.log().Info("the agent moved to another organization; its old folders were removed", slog.String("event", "reconcile.organization_changed"), slog.Int("folders", removed), slog.Int("requests", dropped))
	if o.Resume != nil {
		o.Resume(ctx)
	}
}

// attempt removes the folders, then records the newest id.
func (o *Organization) attempt() (int, bool) {
	removed := 0
	if o.Clear != nil {
		var err error
		if removed, err = o.Clear(); err != nil {
			o.log().Warn("the organization change could not remove the old organization's folders", slog.String("event", "reconcile.organization_change_failed"), slog.String("errorName", "remove_failed"))
			return 0, false
		}
	}
	current, known := o.current()
	if !known {
		return removed, false
	}
	// 🔴 Written only after the removal: a marker moved first would leave the old
	// organization's folders behind for good.
	if err := statedir.WriteFile(o.StateDir, OrganizationFile, []byte(current)); err != nil {
		o.log().Warn("the organization change could not be recorded", slog.String("event", "reconcile.organization_change_failed"), slog.String("errorName", "write_failed"))
		return removed, false
	}
	return removed, true
}

// current is the newest answer's organization; false when unknown or unwired.
func (o *Organization) current() (string, bool) {
	if o.Current == nil {
		return "", false
	}
	return o.Current()
}

// read is the marker's id; false when there is none or it holds no id.
func (o *Organization) read() (string, bool) {
	raw, ok, err := statedir.ReadFile(o.StateDir, OrganizationFile)
	if err != nil || !ok || len(raw) > maxOrganizationBytes {
		return "", false
	}
	id := strings.TrimSpace(string(raw))
	return id, id != ""
}

func (o *Organization) log() *slog.Logger {
	if o.Logger == nil {
		return slog.New(slog.DiscardHandler)
	}
	return o.Logger
}
