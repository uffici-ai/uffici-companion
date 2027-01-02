package surface

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/uffici-ai/uffici-companion/internal/statedir"
	"github.com/uffici-ai/uffici-companion/internal/wire"
)

// StateDir is the companion's state directory under `$UFFICI_HOME` (#3255):
// the one place for its own small state (#3254, `internal/statedir`).
const StateDir = statedir.Dir

// PluginStatusFile is the plugin's last `status.report`, kept in the
// companion's state directory for `uffici doctor` (#3255).
const PluginStatusFile = "plugin-status.json"

// PluginStatusReport is the companion's ONE answer to "is the plugin ready"
// (#3255). Ready is true only when the plugin's `ready` frame has arrived on the
// connection AND its last `status.report`, if any, was `{ready: true}` —
// exactly when a brief goes through. Reported is false ("no report yet") from
// the start of a connection until the `ready` frame or a `{ready: false}`
// report, and again once the plugin disconnects; the other fields are then zero.
// It says nothing of the instance's sign-in.
type PluginStatusReport struct {
	Reported bool
	Ready    bool
	Reason   string
	// Detail is the plugin's one word naming which part of the instance is at
	// fault (#3515), never interpreted here; empty when it named none.
	Detail string
	Since  time.Time
}

// statusReportRequest is `status.report`'s payload, already schema-checked.
type statusReportRequest struct {
	Ready  bool   `json:"ready"`
	Reason string `json:"reason,omitempty"`
	Detail string `json:"detail,omitempty"`
}

// pluginStatusFile is the state file's shape: `{ready, reason?, detail?, since}`.
type pluginStatusFile struct {
	Ready  bool   `json:"ready"`
	Reason string `json:"reason,omitempty"`
	Detail string `json:"detail,omitempty"`
	Since  string `json:"since"`
}

// connStatus is the attached connection's readiness: the `ready` frame and the
// plugin's last report. Reset at every connection's start and end.
type connStatus struct {
	readyFrame bool
	// report is the last `status.report`, nil while none was made.
	report *statusReportRequest
	// current is the derived status, and since when it has held.
	current PluginStatusReport
}

// derive computes the one status rule from the connection's facts.
func (c *connStatus) derive() PluginStatusReport {
	switch {
	case c.report != nil && !c.report.Ready:
		return PluginStatusReport{Reported: true, Reason: c.report.Reason, Detail: c.report.Detail}
	case c.readyFrame:
		return PluginStatusReport{Reported: true, Ready: true}
	default:
		return PluginStatusReport{}
	}
}

// held is whether delivery to the plugin is held by its own report: a plugin
// that has not sent `ready` is held by having no sink at all.
func (c *connStatus) held() bool {
	return c.report != nil && !c.report.Ready
}

// PluginStatus reports the attached plugin's readiness (#3255).
func (s *Surface) PluginStatus() PluginStatusReport {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.status.current
}

// ConversationFoldersAsked reports whether the attached plugin asked, in its
// hello, for a folder per conversation (#3255) — the plugin's choice.
func (s *Surface) ConversationFoldersAsked() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.foldersAsked
}

// BrainRecallAsked reports whether the attached plugin asked, in its hello, for
// its agent's brain on every recall (#4165): the plugin's choice.
func (s *Surface) BrainRecallAsked() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.brainAsked
}

// serveStatusReport answers `status.report` (#3255). Served inline, in frame
// order, so a report and the `ready` frame are never applied out of order.
func (s *Surface) serveStatusReport(ctx context.Context, connID string, payload json.RawMessage) (json.RawMessage, error) {
	if err := wire.ValidateOpPayload(wire.OpStatusReport, "request", payload); err != nil {
		return nil, &CallFailure{Class: wire.ClassMalformedPayload}
	}
	var report statusReportRequest
	if err := json.Unmarshal(payload, &report); err != nil {
		return nil, &CallFailure{Class: wire.ClassMalformedPayload}
	}
	if s.applyStatus(connID, func(c *connStatus) { c.report = &report }) {
		// Released on an attached plugin: what was held goes out, as on `ready`.
		if err := s.manager.RedeliverOpen(ctx); err != nil {
			s.log.Error("redelivering open requests",
				slog.String("conn", connID), slog.String("error", classify(err)))
		}
	}
	return json.RawMessage("{}"), nil
}

// applyStatus changes the connection's readiness and acts on a change: the
// manager's hold, the state file and one log line. It answers whether an
// attached plugin was just released, so the caller briefs what was held.
func (s *Surface) applyStatus(connID string, change func(*connStatus)) bool {
	s.mu.Lock()
	before := s.status.current
	wasHeld := s.status.held()
	change(&s.status)
	after := s.status.derive()
	changed := after.Reported != before.Reported || after.Ready != before.Ready || after.Reason != before.Reason ||
		after.Detail != before.Detail
	if changed {
		if after.Reported {
			after.Since = s.now()
		}
		s.status.current = after
	}
	held, attached := s.status.held(), s.status.readyFrame
	// The hold is set under the surface's lock, so a report and the `ready`
	// frame's attach never interleave.
	s.manager.SetHold(held)
	s.mu.Unlock()

	released := attached && wasHeld && !held
	if !changed {
		return released
	}
	s.writeStatusFile(after)
	// Readiness is one of the instance's facts (#3432).
	s.instanceChanged()
	switch {
	case after.Reported && !after.Ready:
		attrs := []any{slog.String("conn", connID), slog.String("reason", after.Reason)}
		if after.Detail != "" {
			attrs = append(attrs, slog.String("detail", after.Detail))
		}
		s.log.Warn("plugin not ready", attrs...)
	case after.Ready && before.Reported && !before.Ready:
		s.log.Info("plugin ready again", slog.String("conn", connID))
	}
	return released
}

// resetStatus clears the connection's readiness, at the start and the end of a
// connection: a restarted plugin starts held, and the state file goes.
func (s *Surface) resetStatus() {
	s.mu.Lock()
	s.status = connStatus{}
	s.manager.SetHold(false)
	s.mu.Unlock()
	s.writeStatusFile(PluginStatusReport{})
}

// writeStatusFile keeps the state file equal to the status: present exactly
// while it is reported, written whole through a rename, mode 0600 in a 0700
// directory. A failure is logged and never stops delivery.
func (s *Surface) writeStatusFile(status PluginStatusReport) {
	if s.stateDir == "" {
		return
	}
	target := filepath.Join(s.stateDir, PluginStatusFile)
	if !status.Reported {
		if err := os.Remove(target); err != nil && !errors.Is(err, os.ErrNotExist) {
			s.log.Warn("removing the plugin status file", slog.String("error", classify(err)))
		}
		return
	}
	if err := writePluginStatus(s.stateDir, status); err != nil {
		s.log.Warn("writing the plugin status file", slog.String("error", classify(err)))
	}
}

func writePluginStatus(dir string, status PluginStatusReport) error {
	raw, err := json.Marshal(pluginStatusFile{
		Ready: status.Ready, Reason: status.Reason, Detail: status.Detail, Since: status.Since.UTC().Format(time.RFC3339Nano),
	})
	if err != nil {
		return err
	}
	return statedir.WriteFile(dir, PluginStatusFile, raw)
}

// ReadPluginStatus reads the state file `uffici doctor` reports from: absent
// is "no report yet", never an error.
func ReadPluginStatus(stateDir string) (PluginStatusReport, error) {
	raw, err := os.ReadFile(filepath.Join(stateDir, PluginStatusFile))
	if errors.Is(err, os.ErrNotExist) {
		return PluginStatusReport{}, nil
	}
	if err != nil {
		return PluginStatusReport{}, err
	}
	var file pluginStatusFile
	if err := json.Unmarshal(raw, &file); err != nil {
		return PluginStatusReport{}, fmt.Errorf("the plugin status file is not JSON")
	}
	since, _ := time.Parse(time.RFC3339Nano, file.Since)
	return PluginStatusReport{Reported: true, Ready: file.Ready, Reason: file.Reason, Detail: file.Detail, Since: since}, nil
}
