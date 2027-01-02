// Package pluginrun starts and supervises a plugin that is its own process
// (#3254 requirements 22–28, 37): the recorded run step, in the environment
// setup builds for steps, in a process group of its own, restarted with a
// backoff when it exits, stopped as a group, rolled back to the previous
// version when an upgraded one never says hello, and never run twice.
//
// It knows no harness: the record and the plugin's manifest say what runs.
package pluginrun

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"

	"github.com/uffici-ai/uffici-companion/internal/procgroup"
	"github.com/uffici-ai/uffici-companion/internal/setup"
	"github.com/uffici-ai/uffici-companion/internal/statedir"
	"github.com/uffici-ai/uffici-companion/internal/waits"
)

// The supervision's numbers (#3254 requirements 19, 24, 25, 27).
const (
	InitialBackoff = time.Second
	MaxBackoff     = 60 * time.Second
	ResetAfter     = 300 * time.Second
	StopGrace      = 10 * time.Second
	HelloWait      = 60 * time.Second
	LinesPerMinute = 200
)

// PidFile is the running plugin's group and start time, in its data directory.
const PidFile = "plugin.pid"

// StateFile is the process's state for `uffici doctor`, in the state directory.
const StateFile = "plugin-process.json"

// The process states the doctor names.
const (
	StateRunning    = "running"
	StateRestarting = "restarting"
	StateNotStarted = "not_started"
	StateStopped    = "stopped"
)

// State is what the doctor reads of the plugin process.
type State struct {
	State         string `json:"state"`
	PluginVersion string `json:"pluginVersion,omitempty"`
	LastExitCode  *int   `json:"lastExitCode,omitempty"`
	Restarts      int    `json:"restarts"`
	// Reason is a refusal's closed reason (setup's RunRefusal) when the plugin
	// was not started.
	Reason string `json:"reason,omitempty"`
	// RolledBackFrom is the version this run rolled back from.
	RolledBackFrom string `json:"rolledBackFrom,omitempty"`
}

// ReadState reads the last state a companion wrote in home; absent is false.
func ReadState(home string) (State, bool) {
	raw, ok, err := statedir.ReadFile(statedir.Path(home), StateFile)
	if !ok || err != nil {
		return State{}, false
	}
	var state State
	if json.Unmarshal(raw, &state) != nil {
		return State{}, false
	}
	return state, true
}

// Options is what a supervisor runs from.
type Options struct {
	Home     string
	DevBuild bool
	Env      func(string) string
	GOOS     string
	UID      int
	// WireSocket and WireTokenFile reach the plugin as its environment. An empty
	// WireTokenFile is a token supplied from outside, never on disk: the plugin
	// is then not started (ReasonTokenSupplied).
	WireSocket, WireTokenFile string
	Logger                    *slog.Logger
	// Line takes one line of the plugin's standard output or error; stream is
	// `stdout` or `stderr`. The caller redacts, clips and keeps it.
	Line func(stream, line string)

	// Tuning, for tests; zero takes the constants above.
	InitialBackoff, MaxBackoff, ResetAfter, StopGrace, HelloWait time.Duration
	// TempBase is the socket directory's fallback base; empty is /tmp.
	TempBase string
}

func (o *Options) defaults() {
	pick := func(v *time.Duration, d time.Duration) {
		if *v == 0 {
			*v = d
		}
	}
	pick(&o.InitialBackoff, InitialBackoff)
	pick(&o.MaxBackoff, MaxBackoff)
	pick(&o.ResetAfter, ResetAfter)
	pick(&o.StopGrace, StopGrace)
	pick(&o.HelloWait, HelloWait)
	if o.TempBase == "" {
		o.TempBase = "/tmp"
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	if o.Line == nil {
		o.Line = func(string, string) {}
	}
}

// Supervisor runs one plugin process.
type Supervisor struct {
	o         Options
	plan      *setup.RunPlan
	socketDir string

	// helloBy is when an upgraded plugin pending its first hello is rolled
	// back — across its restarts, so a plugin that crashes at once is too.
	helloBy time.Time

	stop  context.CancelFunc
	done  chan struct{}
	hello chan time.Time

	mu    sync.Mutex
	state State
}

// Start starts the plugin the record names and supervises it until Stop. A
// record with no version 2 plugin starts nothing and returns nil; a refusal
// starts nothing, logs one warn line and leaves its reason for the doctor.
func Start(ctx context.Context, o Options) (*Supervisor, error) {
	o.defaults()
	plan, refusal := setup.PlanPluginRun(ctx, o.Home, o.DevBuild, o.Env, o.GOOS)
	if refusal != nil {
		o.Logger.Warn("the plugin was not started", slog.String("event", "plugin.not_started"), slog.String("reason", refusal.Reason))
		writeState(o.Home, State{State: StateNotStarted, Reason: refusal.Reason})
		return nil, nil
	}
	if plan == nil {
		_ = statedir.Remove(statedir.Path(o.Home), StateFile)
		return nil, nil
	}
	if o.WireTokenFile == "" {
		// A token supplied from outside is never written to disk, so no file can
		// carry it to a plugin process: whoever supplied it runs the plugin.
		o.Logger.Warn("the plugin was not started", slog.String("event", "plugin.not_started"), slog.String("reason", ReasonTokenSupplied))
		writeState(o.Home, State{State: StateNotStarted, Reason: ReasonTokenSupplied})
		return nil, nil
	}
	socketDir, err := SocketDir(o.Home, o.Env, o.UID, o.TempBase)
	if err != nil {
		writeState(o.Home, State{State: StateNotStarted, Reason: "socket_dir"})
		return nil, err
	}
	stopOld(plan.Record.DataDir, o.StopGrace)
	runCtx, cancel := context.WithCancel(context.Background())
	s := &Supervisor{o: o, plan: plan, socketDir: socketDir, stop: cancel, done: make(chan struct{}), hello: make(chan time.Time, 1)}
	if plan.Record.PendingUpgrade {
		s.helloBy = time.Now().Add(o.HelloWait)
	}
	go s.loop(runCtx)
	go func() {
		select {
		case <-ctx.Done():
			s.Stop()
		case <-s.done:
		}
	}()
	return s, nil
}

// Hello is the surface's word that a plugin said hello: a pending upgrade is
// confirmed, and the hello wait ends.
func (s *Supervisor) Hello() {
	if s == nil {
		return
	}
	select {
	case s.hello <- time.Now():
	default:
	}
}

// Stop stops the plugin's group (SIGTERM, then SIGKILL after the grace) and
// waits until it is gone and the socket directory removed.
func (s *Supervisor) Stop() {
	if s == nil {
		return
	}
	s.stop()
	<-s.done
}

// State is the supervisor's current state.
func (s *Supervisor) State() State {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state
}

func (s *Supervisor) setState(change func(*State)) {
	s.mu.Lock()
	change(&s.state)
	state := s.state
	s.mu.Unlock()
	writeState(s.o.Home, state)
}

// stopped records a stop, keeping a not-started state's reason.
func (s *Supervisor) stopped() {
	s.setState(func(st *State) {
		if st.State != StateNotStarted {
			st.State = StateStopped
		}
	})
}

func writeState(home string, state State) {
	raw, err := json.Marshal(state)
	if err == nil {
		_ = statedir.WriteFile(statedir.Path(home), StateFile, raw)
	}
}

// ReasonTokenSupplied is the refusal when the wire token was supplied from
// outside rather than kept in `$UFFICI_HOME/wire-token`.
const ReasonTokenSupplied = "wire_token_supplied"

// loop starts, waits and restarts until the context ends.
func (s *Supervisor) loop(ctx context.Context) {
	defer close(s.done)
	defer func() { _ = os.RemoveAll(s.socketDir) }()
	log := s.o.Logger
	backoff := s.o.InitialBackoff
	for {
		started := time.Now()
		run, err := s.start()
		if err != nil {
			log.Warn("the plugin could not start", slog.String("event", "plugin.start_failed"), slog.String("errorName", errName(err)))
		} else {
			s.setState(func(st *State) { st.State, st.PluginVersion = StateRunning, s.plan.Record.PluginVersion })
			code, stopped, rolledBack := s.watch(ctx, run)
			if stopped {
				s.stopped()
				return
			}
			if rolledBack {
				backoff = s.o.InitialBackoff
				continue
			}
			s.setState(func(st *State) { st.State, st.LastExitCode, st.Restarts = StateRestarting, &code, st.Restarts+1 })
			log.Warn("the plugin exited", slog.String("event", "plugin.exited"), slog.Int("code", code))
		}
		if s.plan.Record.PendingUpgrade && !time.Now().Before(s.helloBy) {
			switch s.rollBack(ctx) {
			case rollbackDone:
				backoff = s.o.InitialBackoff
				continue
			case rollbackNothing:
				return
			}
		}
		if time.Since(started) >= s.o.ResetAfter {
			backoff = s.o.InitialBackoff
		}
		if waits.Sleep(ctx, backoff) != nil {
			s.stopped()
			return
		}
		backoff = min(backoff*2, s.o.MaxBackoff)
	}
}

// running is one started plugin process.
type running struct {
	cmd    *exec.Cmd
	exited chan int
	output sync.WaitGroup
}

// start starts the plugin process in a group of its own, standard input
// closed, its output read line by line.
func (s *Supervisor) start() (*running, error) {
	plan := s.plan
	argv := plan.RunCommand()
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = plan.Record.PluginPath
	cmd.Env = setup.StepEnv(setup.StepRun, setup.StepFacts{
		Tools: plan.Tools, PassEnv: plan.Manifest.Run.PassEnv, Env: s.o.Env, GOOS: s.o.GOOS,
		DataDir: plan.Record.DataDir, InstanceHome: plan.Record.InstanceHome,
		WireSocket: s.o.WireSocket, WireTokenFile: s.o.WireTokenFile, SocketDir: s.socketDir,
		RunEnv: plan.Record.RunStep.Env, PluginOptions: plan.Record.PluginOptions,
	})
	procgroup.Prepare(cmd)
	// Plain pipes, not exec's: the process is waited for on its own, so a
	// member of its group still holding the output never hides its exit.
	readers := map[string]*os.File{}
	var writers []*os.File
	closeAll := func() {
		for _, f := range readers {
			_ = f.Close()
		}
		for _, f := range writers {
			_ = f.Close()
		}
	}
	for _, stream := range []string{"stdout", "stderr"} {
		read, write, err := os.Pipe()
		if err != nil {
			closeAll()
			return nil, err
		}
		readers[stream], writers = read, append(writers, write)
	}
	cmd.Stdout, cmd.Stderr = writers[0], writers[1]
	if err := cmd.Start(); err != nil {
		closeAll()
		return nil, err
	}
	for _, f := range writers {
		_ = f.Close()
	}
	writePid(plan.Record.DataDir, cmd.Process.Pid)
	r := &running{cmd: cmd, exited: make(chan int, 1)}
	limit := newLineLimit(s.o.Logger)
	for stream, pipe := range readers {
		r.output.Add(1)
		go func() {
			defer r.output.Done()
			defer func() { _ = pipe.Close() }()
			s.readLines(stream, pipe, limit)
		}()
	}
	go func() {
		err := cmd.Wait()
		code := -1
		var exit *exec.ExitError
		switch {
		case err == nil:
			code = 0
		case errors.As(err, &exit):
			code = exit.ExitCode()
		}
		r.exited <- code
	}()
	return r, nil
}

// watch waits for the process to exit, for a stop, or — while an upgrade is
// pending — for the hello that confirms it.
func (s *Supervisor) watch(ctx context.Context, r *running) (code int, stopped, rolledBack bool) {
	var helloTimeout <-chan time.Time
	if s.plan.Record.PendingUpgrade {
		timer := time.NewTimer(time.Until(s.helloBy))
		defer timer.Stop()
		helloTimeout = timer.C
	}
	for {
		select {
		case code := <-r.exited:
			// What the plugin left behind in its group goes with it.
			procgroup.Stop(context.Background(), r.cmd.Process.Pid, s.o.StopGrace)
			r.output.Wait()
			s.cleanPid()
			return code, false, false
		case <-ctx.Done():
			s.stopGroup(r)
			return 0, true, false
		case helloAt := <-s.hello:
			if s.plan.Record.PendingUpgrade {
				// The instant the surface accepted the hello — after it cleared the
				// outgoing plugin's status, before this connection could report one.
				if err := setup.ConfirmPluginStartedAt(s.o.Home, helloAt); err != nil {
					s.o.Logger.Warn("confirming the upgraded plugin", slog.String("event", "plugin.confirm_failed"), slog.String("errorName", errName(err)))
				}
				s.plan.Record.PendingUpgrade = false
				helloTimeout = nil
			}
		case <-helloTimeout:
			s.stopGroup(r)
			switch s.rollBack(ctx) {
			case rollbackDone:
				return 0, false, true
			case rollbackNothing:
				return 0, true, false
			}
			return -1, false, false
		}
	}
}

// The outcomes of a rollback.
const (
	rollbackDone = iota
	rollbackFailed
	rollbackNothing
)

// rollBack puts the previous version back and plans to run it; nothing to run
// afterwards is rollbackNothing.
func (s *Supervisor) rollBack(ctx context.Context) int {
	from := s.plan.Record.PluginVersion
	s.o.Logger.Warn("the upgraded plugin did not say hello; rolling back", slog.String("event", "plugin.rolled_back"),
		slog.String("version", from))
	if _, err := setup.RollBackPlugin(s.o.Home, s.o.Env, s.o.GOOS); err != nil {
		s.o.Logger.Warn("rolling the plugin back", slog.String("event", "plugin.rollback_failed"), slog.String("errorName", errName(err)))
		s.helloBy = time.Now().Add(s.o.HelloWait)
		return rollbackFailed
	}
	plan, refusal := setup.PlanPluginRun(ctx, s.o.Home, s.o.DevBuild, s.o.Env, s.o.GOOS)
	if refusal != nil || plan == nil {
		s.setState(func(st *State) { st.State, st.RolledBackFrom = StateNotStarted, from })
		return rollbackNothing
	}
	s.plan = plan
	s.setState(func(st *State) { st.RolledBackFrom, st.PluginVersion = from, plan.Record.PluginVersion })
	return rollbackDone
}

// stopGroup ends the process's group and waits for the process.
func (s *Supervisor) stopGroup(r *running) {
	procgroup.Stop(context.Background(), r.cmd.Process.Pid, s.o.StopGrace)
	<-r.exited
	r.output.Wait()
	s.cleanPid()
}

func (s *Supervisor) cleanPid() { _ = os.Remove(filepath.Join(s.plan.Record.DataDir, PidFile)) }

// readLines hands every line of one stream to the caller, within the limit.
func (s *Supervisor) readLines(stream string, pipe io.Reader, limit *lineLimit) {
	scanner := bufio.NewScanner(pipe)
	scanner.Buffer(make([]byte, 64<<10), 1<<20)
	for scanner.Scan() {
		if limit.admit() {
			s.o.Line(stream, scanner.Text())
		}
	}
	// A line longer than the scanner holds ends the reading; drain the rest so
	// the plugin never blocks on a full pipe.
	_, _ = io.Copy(io.Discard, pipe)
}

// lineLimit keeps at most LinesPerMinute lines a minute and logs the count of
// the rest once a minute.
type lineLimit struct {
	mu      sync.Mutex
	logger  *slog.Logger
	window  time.Time
	kept    int
	dropped int
}

func newLineLimit(logger *slog.Logger) *lineLimit { return &lineLimit{logger: logger} }

func (l *lineLimit) admit() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if now.Sub(l.window) >= time.Minute {
		if l.dropped > 0 {
			l.logger.Warn("plugin output lines dropped", slog.String("event", "plugin.output_dropped"), slog.Int("count", l.dropped))
		}
		l.window, l.kept, l.dropped = now, 0, 0
	}
	if l.kept >= LinesPerMinute {
		l.dropped++
		return false
	}
	l.kept++
	return true
}

// pidRecord is the plugin.pid file.
type pidRecord struct {
	PGID      int    `json:"pgid"`
	StartTime string `json:"startTime"`
}

func writePid(dataDir string, pid int) {
	started, _ := procgroup.StartTime(pid)
	raw, _ := json.Marshal(pidRecord{PGID: pid, StartTime: started})
	_ = os.WriteFile(filepath.Join(dataDir, PidFile), raw, 0o600)
}

// stopOld stops a plugin a previous companion left running: a pid file naming
// a group still alive with the same start time (#3254 requirement 26).
func stopOld(dataDir string, grace time.Duration) {
	path := filepath.Join(dataDir, PidFile)
	raw, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var old pidRecord
	if json.Unmarshal(raw, &old) == nil && old.PGID > 0 && procgroup.Alive(old.PGID) {
		if started, err := procgroup.StartTime(old.PGID); err == nil && started != "" && started == old.StartTime {
			procgroup.Stop(context.Background(), old.PGID, grace)
		}
	}
	_ = os.Remove(path)
}

// errName is an error's class for a log line, never its message.
func errName(err error) string {
	var exit *exec.Error
	switch {
	case errors.As(err, &exit):
		return "exec"
	case errors.Is(err, os.ErrNotExist):
		return "not_found"
	case errors.Is(err, os.ErrPermission):
		return "permission"
	}
	return fmt.Sprintf("%T", err)
}

// StopLeftover stops a plugin a companion of this home left running (#3427:
// `uffici uninstall` leaves nothing running), the stop a starting supervisor
// makes, with the default grace.
func StopLeftover(dataDir string) {
	if dataDir == "" {
		return
	}
	stopOld(dataDir, StopGrace)
}
