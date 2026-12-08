package app

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/uffici-ai/uffici-companion/internal/contracts"
	"github.com/uffici-ai/uffici-companion/internal/logship"
	"github.com/uffici-ai/uffici-companion/internal/redact"
	"github.com/uffici-ai/uffici-companion/internal/waits"
)

// wireAddress is where the plugin process finds the wire: the socket, or the
// loopback address in the TCP shape.
func wireAddress(config Config) string {
	if config.Transport == contracts.TransportTCP {
		return config.TCPAddr
	}
	return config.SocketPath
}

// pluginLine keeps one line of the plugin process's standard output or error
// (#3254 requirement 27): redacted, clipped, into the ring as source `plugin`
// with the stream named — and only while this machine captures lines.
func (l *logging) pluginLine(stream, line string) {
	shipper := l.shipper.Load()
	if shipper == nil || !shipper.Capturing() {
		return
	}
	message, n := l.redactor.Apply(line)
	level := "info"
	if stream == "stderr" {
		level = "warn"
	}
	attrs, _ := json.Marshal(map[string]string{"stream": stream})
	l.ring.Push(logship.Entry{
		TS: logship.FormatTS(time.Now()), Source: logship.SourcePlugin, Level: level, Logger: "process",
		Message: redact.Clip(message, logship.MaxMessageBytes), Attrs: string(attrs), Redactions: n,
	})
}

// beforeRingStep is one step that must pass before the companion accepts its
// first ring (#3254 requirement 39).
type beforeRingStep struct {
	name string
	run  func(ctx context.Context) error
	// retry is how soon a failed step is tried again.
	retry time.Duration
}

// beforeRings is the ONE ordered list of those steps — empty here; later
// issues register theirs (#3427, #3420).
var beforeRings []beforeRingStep

// errBeforeRingsFailed is a step that failed and asked for no retry of its
// own: it is tried again at the next connect ticket.
var errBeforeRingsFailed = errors.New("a step before the first ring failed")

// runBeforeRings runs every step in order and returns nil once all have
// passed. A failed step that names a retry interval is retried in place; one
// that names none returns errBeforeRingsFailed, and the doorbell holds rings
// until the next connect ticket runs the list again. The context's error ends
// it.
func runBeforeRings(ctx context.Context, steps []beforeRingStep, logger *slog.Logger) error {
	for _, step := range steps {
		for {
			err := step.run(ctx)
			if err == nil {
				break
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			logger.Warn("a step before the first ring failed", slog.String("event", "rings.before_failed"), slog.String("step", step.name))
			if step.retry == 0 {
				return errBeforeRingsFailed
			}
			if err := waits.Sleep(ctx, step.retry); err != nil {
				return err
			}
		}
	}
	return nil
}

// pluginLog is `--fixture-plugin-log`'s file (#3254 requirement 44); nil
// writes nothing.
type pluginLog struct {
	mu     sync.Mutex
	file   *os.File
	err    error
	closed bool
}

// openPluginLog creates the file 0600, truncated; an empty path is none.
func openPluginLog(path string) (*pluginLog, error) {
	if path == "" {
		return nil, nil
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	if err := file.Chmod(0o600); err != nil {
		_ = file.Close()
		return nil, err
	}
	return &pluginLog{file: file}, nil
}

// Write appends one plugin entry, with the entry's own keys.
func (p *pluginLog) Write(e logship.Entry) {
	if p == nil || e.Source != logship.SourcePlugin {
		return
	}
	line := struct {
		TS      string          `json:"ts"`
		Source  string          `json:"source"`
		Level   string          `json:"level"`
		Logger  string          `json:"logger,omitempty"`
		Message string          `json:"message"`
		Attrs   json.RawMessage `json:"attrs,omitempty"`
	}{TS: e.TS, Source: e.Source, Level: e.Level, Logger: e.Logger, Message: e.Message}
	if e.Attrs != "" {
		line.Attrs = json.RawMessage(e.Attrs)
	}
	raw, err := json.Marshal(line)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err != nil || p.closed {
		return
	}
	if err == nil {
		_, err = p.file.Write(append(raw, '\n'))
	}
	p.err = err
}

// Close flushes and closes the file, reporting the first failure; a second
// close reports the same.
func (p *pluginLog) Close() error {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.closed {
		p.closed = true
		if err := p.file.Sync(); err != nil && p.err == nil {
			p.err = err
		}
		if err := p.file.Close(); err != nil && p.err == nil {
			p.err = err
		}
	}
	if p.err != nil {
		return errors.Join(errPluginLog, p.err)
	}
	return nil
}

var errPluginLog = errors.New("writing the fixture's plugin log")
