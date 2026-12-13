package reconcile

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/uffici-ai/uffici-companion/internal/statedir"
	"github.com/uffici-ai/uffici-companion/internal/testwait"
)

const (
	orgOld = "5e2a9d1c-3b7f-4a8e-b6c2-9f1d4e7a2b5c"
	orgNew = "9c1d2e3f-4a5b-4c6d-8e7f-0a1b2c3d4e5f"
)

// orgRig is an Organization over stand-in hooks that record their order.
type orgRig struct {
	o    *Organization
	dir  string
	logs *syncBuffer

	mu      sync.Mutex
	current string
	calls   []string
	// failures is how many removals fail before one succeeds.
	failures int
	// gate, when set, holds the removal until it is closed.
	gate chan struct{}
	// markerAtClear is the marker as the removal saw it.
	markerAtClear string
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func newOrgRig(t *testing.T) *orgRig {
	t.Helper()
	r := &orgRig{dir: filepath.Join(t.TempDir(), "state"), logs: &syncBuffer{}}
	r.o = &Organization{
		StateDir: r.dir,
		Current: func() (string, bool) {
			r.mu.Lock()
			defer r.mu.Unlock()
			return r.current, r.current != ""
		},
		Clear: func() (int, error) {
			r.record("clear")
			if r.gate != nil {
				<-r.gate
			}
			r.mu.Lock()
			defer r.mu.Unlock()
			r.markerAtClear, _ = r.o.read()
			if r.failures > 0 {
				r.failures--
				return 0, errors.New("a folder could not be removed")
			}
			return 3, nil
		},
		DropRequests: func(context.Context) int { r.record("drop"); return 2 },
		StopPlugin:   func() { r.record("stop") },
		StartPlugin:  func() { r.record("start") },
		Resume:       func(context.Context) { r.record("resume") },
		Retry:        5 * time.Millisecond,
		Logger:       slog.New(slog.NewJSONHandler(r.logs, nil)),
	}
	return r
}

func (r *orgRig) record(call string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, call)
}

func (r *orgRig) called() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.calls)
}

func (r *orgRig) setCurrent(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.current = id
}

func (r *orgRig) marker(t *testing.T) string {
	t.Helper()
	raw, ok, err := statedir.ReadFile(r.dir, OrganizationFile)
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

func (r *orgRig) write(t *testing.T, id string) {
	t.Helper()
	if err := statedir.WriteFile(r.dir, OrganizationFile, []byte(id)); err != nil {
		t.Fatal(err)
	}
}

// 🔴 The change, in order: the plugin's requests ended once, the plugin
// stopped, the folders removed while the OLD id is still recorded, the new id
// recorded, the plugin started, what was held briefed. Ids never reach a line.
func TestOrganizationChangeRemovesBeforeItRecords(t *testing.T) {
	r := newOrgRig(t)
	r.write(t, orgOld)
	r.setCurrent(orgNew)
	if !r.o.Owed() {
		t.Fatal("a changed organization is not owed")
	}
	r.o.Wait()
	if got := r.called(); !slices.Equal(got, []string{"drop", "stop", "clear", "start", "resume"}) {
		t.Fatalf("the change ran %v", got)
	}
	if r.markerAtClear != orgOld || r.marker(t) != orgNew {
		t.Fatalf("the marker read %q during the removal and %q after", r.markerAtClear, r.marker(t))
	}
	if r.o.Owed() || len(r.called()) != 5 {
		t.Fatal("a completed change is still owed, or ran again")
	}
	logs := r.logs.String()
	if !strings.Contains(logs, `"event":"reconcile.organization_changed"`) || !strings.Contains(logs, `"folders":3`) || !strings.Contains(logs, `"requests":2`) {
		t.Fatalf("the change's line: %s", logs)
	}
	if strings.Contains(logs, orgOld) || strings.Contains(logs, orgNew) {
		t.Fatal("an organization id reached a log line")
	}
	if r.o.Recorded() != orgNew {
		t.Fatalf("Recorded = %q", r.o.Recorded())
	}
}

// 🔴 A failed removal is retried; the requests are ended and the plugin stopped
// ONCE, and every brief is held — Owed — until the change completes.
func TestOrganizationChangeThatFailsIsRetried(t *testing.T) {
	r := newOrgRig(t)
	r.write(t, orgOld)
	r.setCurrent(orgNew)
	r.failures = 2
	r.gate = make(chan struct{})
	if !r.o.Owed() {
		t.Fatal("not owed")
	}
	if !r.o.Owed() {
		t.Fatal("a running change is not owed")
	}
	close(r.gate)
	r.o.Wait()
	got := r.called()
	if !slices.Equal(got, []string{"drop", "stop", "clear", "clear", "clear", "start", "resume"}) {
		t.Fatalf("the change ran %v", got)
	}
	if !strings.Contains(r.logs.String(), `"event":"reconcile.organization_change_failed"`) || r.marker(t) != orgNew {
		t.Fatalf("the failures were not heard, or the change did not complete: %s", r.logs.String())
	}
}

// 🔴 Asking never waits on the change: the doorbell's goroutine carries a
// person's stop. A removal held open leaves Owed answering at once.
func TestOwedNeverWaitsOnTheChange(t *testing.T) {
	r := newOrgRig(t)
	r.write(t, orgOld)
	r.setCurrent(orgNew)
	r.gate = make(chan struct{})
	answered := make(chan bool, 2)
	go func() { answered <- r.o.Owed(); answered <- r.o.Owed() }()
	for range 2 {
		select {
		case owed := <-answered:
			if !owed {
				t.Fatal("a held change is not owed")
			}
		case <-time.After(testwait.Eventually):
			t.Fatal("Owed waited on the change")
		}
	}
	close(r.gate)
	r.o.Wait()
	if got := r.called(); !slices.Equal(got, []string{"drop", "stop", "clear", "start", "resume"}) {
		t.Fatalf("two asks started %v", got)
	}
}

// The first use under any organization is recorded and removes nothing; a
// record that cannot be written is its own event, never the change's.
func TestOrganizationFirstUseAndUnknown(t *testing.T) {
	r := newOrgRig(t)
	if r.o.Owed() || r.o.Check(context.Background()) != nil || r.o.Recorded() != "" {
		t.Fatal("an unknown organization did something")
	}
	r.setCurrent(orgNew)
	if r.o.Owed() || r.marker(t) != orgNew || len(r.called()) != 0 {
		t.Fatalf("the first use: marker %q, calls %v", r.marker(t), r.called())
	}

	blocked := newOrgRig(t)
	if err := os.WriteFile(blocked.dir, []byte("a file where the state folder goes"), 0o600); err != nil {
		t.Fatal(err)
	}
	blocked.setCurrent(orgNew)
	if blocked.o.Owed() {
		t.Fatal("an unrecordable first use is owed")
	}
	logs := blocked.logs.String()
	if !strings.Contains(logs, `"event":"reconcile.organization_record_failed"`) || strings.Contains(logs, "organization_change_failed") {
		t.Fatalf("the first record's failure: %s", logs)
	}

	unwired := &Organization{StateDir: t.TempDir()}
	if unwired.Owed() || unwired.Recorded() != "" {
		t.Fatal("an Organization with no Current answered")
	}
}

// A process ending mid-change starts nothing; the old id stays recorded, so the
// next start runs the change again.
func TestOrganizationChangeStopsWithTheProcess(t *testing.T) {
	r := newOrgRig(t)
	r.write(t, orgOld)
	r.setCurrent(orgNew)
	r.failures = 1 << 30
	r.o.Retry = time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	r.o.Start(ctx)
	if !r.o.Owed() {
		t.Fatal("not owed")
	}
	waitFor(t, func() bool { return slices.Contains(r.called(), "clear") })
	cancel()
	r.o.Wait()
	if slices.Contains(r.called(), "start") || r.marker(t) != orgOld {
		t.Fatalf("a stopped process started %v, recorded %q", r.called(), r.marker(t))
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(testwait.Eventually)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("waited too long")
		}
		time.Sleep(time.Millisecond)
	}
}
