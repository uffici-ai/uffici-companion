// Package app wires the companion together and runs it.
//
// It exists so `cmd/uffici/main.go` stays a flag parser: everything that could
// be wrong — configuration, the token, the transport, the fixture — is decided
// here, where it can be tested without a process.
package app

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/uffici-ai/uffici-companion/internal/approvalops"
	"github.com/uffici-ai/uffici-companion/internal/build"
	"github.com/uffici-ai/uffici-companion/internal/contracts"
	"github.com/uffici-ai/uffici-companion/internal/created"
	"github.com/uffici-ai/uffici-companion/internal/infra/fixture"
	"github.com/uffici-ai/uffici-companion/internal/infra/gateway"
	wstransport "github.com/uffici-ai/uffici-companion/internal/infra/transport/websocket"
	"github.com/uffici-ai/uffici-companion/internal/logship"
	"github.com/uffici-ai/uffici-companion/internal/memoryops"
	"github.com/uffici-ai/uffici-companion/internal/observe"
	"github.com/uffici-ai/uffici-companion/internal/pluginrun"
	"github.com/uffici-ai/uffici-companion/internal/reconcile"
	"github.com/uffici-ai/uffici-companion/internal/redact"
	"github.com/uffici-ai/uffici-companion/internal/registry"
	"github.com/uffici-ai/uffici-companion/internal/requests"
	"github.com/uffici-ai/uffici-companion/internal/runner"
	"github.com/uffici-ai/uffici-companion/internal/setup"
	"github.com/uffici-ai/uffici-companion/internal/statedir"
	"github.com/uffici-ai/uffici-companion/internal/surface"
	"github.com/uffici-ai/uffici-companion/internal/tools"
	"github.com/uffici-ai/uffici-companion/internal/transfer"
	wirepkg "github.com/uffici-ai/uffici-companion/internal/wire"
)

// Exit codes, as the issue names them.
const (
	// ExitOK — every expectation held.
	ExitOK = 0
	// ExitMiss — the run completed and something did not hold.
	ExitMiss = 1
	// ExitConfig — the companion could not start.
	//
	// 🔴 Distinct from ExitMiss on purpose: "your script failed" and "this build
	// never ran your script" are different answers, and a CI job that collapsed
	// them would report a misconfiguration as a product defect.
	ExitConfig = 2
)

// SocketFile is the wire socket's name inside `$UFFICI_HOME`.
const SocketFile = "wire.sock"

// DefaultTCPPort is the loopback port for the pod shape.
const DefaultTCPPort = 7411

// Config is everything the companion needs to run.
type Config struct {
	Home        string
	FixturePath string
	AgentsHost  registry.AgentsHostKind
	Transport   contracts.TransportKind
	SocketPath  string
	TCPAddr     string
	Once        bool
	LogLevel    slog.Level
	// ShipLevel is the threshold at which the companion's own lines are captured
	// for shipping (`UFFICI_LOG_SHIPPING_LEVEL`, default info). Independent of
	// LogLevel: stdout keeps its own threshold.
	ShipLevel slog.Level
	// LogShipping is this machine's switch (`UFFICI_LOG_SHIPPING`, default on):
	// off captures nothing and never asks Uffici for a logs ticket.
	LogShipping bool
	// HarnessLogLevel is this machine's floor for the harness's own lines
	// (`UFFICI_LOG_LEVEL_HARNESS`, default warn). The stricter of it and the
	// agent's level in Uffici wins.
	HarnessLogLevel string
	Version         string
	// AttachWait bounds how long a `--once` run waits for a plugin whose harness
	// is READY. Zero takes the runner's own default; a CI runner that gives a
	// cold container minutes to boot passes a matching value, or the companion
	// gives up first and the failure blames the wrong half.
	AttachWait time.Duration
	// Token is a wire token supplied from outside, for a deployment where the
	// plugin cannot read the companion's file — the pod shape, where the two are
	// separate containers with separate filesystems. Empty means "mint and keep
	// one in $UFFICI_HOME", which is what a laptop does.
	//
	// 🔴 Never logged, never written to disk, never quoted in an error string:
	// it is the only thing stopping another local process from answering this
	// agent's briefs.
	Token string
	// GatewayURL is the agents host the gateway kind connects to
	// (`UFFICI_GATEWAY_URL`): `https://agents.uffici.ai`, or a local stack's origin.
	GatewayURL string
	// CAFile is an extra PEM bundle to trust (`UFFICI_CA_FILE`) — the local
	// stack's dev CA. Go also honours `SSL_CERT_FILE`.
	CAFile string
	// AgentKey is `UFFICI_AGENT_KEY`, the pod shape's Secret mount. The file in
	// $UFFICI_HOME wins when both exist. 🔴 SECRET-CLASS.
	AgentKey string
	// Workspace is the one directory files are moved in and out of (#2673):
	// `UFFICI_WORKSPACE`, else the workspace `uffici setup` recorded from the
	// plugin's manifest, else `$UFFICI_HOME/workspace`. WorkspaceFrom says which.
	Workspace     string
	WorkspaceFrom string
	// WorkspaceEnvIgnored reports a UFFICI_WORKSPACE left unused (#3426
	// requirement 20): an agent's home under the profiles directory takes it only
	// when it lies inside that home, so two agents never share one workspace.
	WorkspaceEnvIgnored bool
	// WorkspaceAllowDotfiles is `UFFICI_WORKSPACE_ALLOW_DOTFILES=1`: the fence
	// then admits hidden names inside the workspace.
	WorkspaceAllowDotfiles bool
	// UploadChunkBytes is an upload's tus chunk (`UFFICI_UPLOAD_CHUNK_BYTES`).
	UploadChunkBytes int64
	// PrefetchMaxBytes caps a brief's attachment prefetch
	// (`UFFICI_PREFETCH_MAX_BYTES`); the plugin's ask can only lower it.
	PrefetchMaxBytes int64
	// FixturePluginLog is `--fixture-plugin-log` (#3254 requirement 44): with
	// a fixture, every plugin entry a `logs.push` delivered, after redaction
	// and clip, one JSON object per line. Refused without a fixture.
	FixturePluginLog string
	// Env is the environment the plugin process's pass-through names are read
	// from (#3254 requirement 11); LoadConfig sets it.
	Env Env

	// beforeLogsPush and afterScript are test seams (#3468), never set outside
	// this package's tests: they force a `logs.push` handler to run after the
	// fixture script has finished, the interleaving that dropped a line.
	beforeLogsPush func()
	afterScript    func()
}

// Env is the environment, injected so tests need no process state.
type Env func(string) string

// LoadConfig builds a Config from the environment and already-parsed flags.
func LoadConfig(env Env, flags Config) (Config, error) {
	config := flags

	if config.Home == "" {
		config.Home = env("UFFICI_HOME")
	}
	if config.Home == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return config, fmt.Errorf("no --home and no home directory: %w", err)
		}
		config.Home = filepath.Join(home, ".uffici")
	}

	kind, err := registry.ParseAgentsHostKind(env("UFFICI_AGENTS_HOST"))
	if err != nil {
		return config, err
	}
	config.AgentsHost = kind
	if kind == registry.KindFixture {
		// The flags win; the environment is how a container whose command is
		// fixed selects a script — the pod shape's CI run (#2078).
		if config.FixturePath == "" {
			config.FixturePath = strings.TrimSpace(env("UFFICI_FIXTURE"))
		}
		if !config.Once {
			config.Once = strings.TrimSpace(env("UFFICI_ONCE")) == "1"
		}
	}
	if kind == registry.KindGateway {
		if err := loadGatewayConfig(env, &config); err != nil {
			return config, err
		}
	}
	if config.FixturePluginLog != "" && (kind != registry.KindFixture || config.FixturePath == "") {
		return config, fmt.Errorf("--fixture-plugin-log is valid only with --fixture")
	}
	if config.Env == nil {
		config.Env = env
	}

	if config.Token == "" {
		config.Token = strings.TrimSpace(env("UFFICI_WIRE_TOKEN"))
	}

	if config.Transport == "" {
		switch strings.TrimSpace(env("UFFICI_WIRE_TRANSPORT")) {
		case string(contracts.TransportTCP):
			config.Transport = contracts.TransportTCP
		case "", string(contracts.TransportSocket):
			config.Transport = contracts.TransportSocket
		default:
			return config, fmt.Errorf(
				"UFFICI_WIRE_TRANSPORT is %q; this build serves %q and %q",
				env("UFFICI_WIRE_TRANSPORT"), contracts.TransportSocket, contracts.TransportTCP)
		}
	}
	if config.SocketPath == "" {
		config.SocketPath = filepath.Join(config.Home, SocketFile)
	}
	// 🔴 Two agents on one machine never share the wire's port (#3426
	// requirement 20): an agent's home under the profiles directory names its own.
	if config.Transport == contracts.TransportTCP && config.TCPAddr == "" && setup.IsProfileHome(config.Home) &&
		strings.TrimSpace(env("UFFICI_COMPANION_PORT")) == "" {
		return config, fmt.Errorf("this agent's home serves the wire over TCP, which needs its own port beside the machine's other agents: pass --tcp 127.0.0.1:<port> or set UFFICI_COMPANION_PORT")
	}
	if config.TCPAddr == "" {
		port := DefaultTCPPort
		if raw := strings.TrimSpace(env("UFFICI_COMPANION_PORT")); raw != "" {
			parsed, err := strconv.Atoi(raw)
			if err != nil || parsed <= 0 || parsed > 65535 {
				return config, fmt.Errorf("UFFICI_COMPANION_PORT is %q, which is not a port", raw)
			}
			port = parsed
		}
		// 🔴 Loopback, always. A wildcard bind would put the wire — whose only
		// authentication is a local token — on every interface of a pod.
		config.TCPAddr = fmt.Sprintf("127.0.0.1:%d", port)
	}
	// 🔴 And an explicit --tcp is held to the same rule: the wire's token and
	// its unauthenticated /health never leave this machine.
	if host, _, err := net.SplitHostPort(config.TCPAddr); err != nil || !loopbackHost(host) {
		return config, fmt.Errorf("--tcp is %q; the wire serves on a loopback address only, like 127.0.0.1:%d", config.TCPAddr, DefaultTCPPort)
	}

	level, err := parseLevel("UFFICI_LOG_LEVEL", env("UFFICI_LOG_LEVEL"))
	if err != nil {
		return config, err
	}
	config.LogLevel = level
	shipLevel, err := parseLevel("UFFICI_LOG_SHIPPING_LEVEL", env("UFFICI_LOG_SHIPPING_LEVEL"))
	if err != nil {
		return config, err
	}
	config.ShipLevel = shipLevel
	switch strings.ToLower(strings.TrimSpace(env("UFFICI_LOG_SHIPPING"))) {
	case "", "on":
		config.LogShipping = true
	case "off":
		config.LogShipping = false
	default:
		return config, fmt.Errorf("UFFICI_LOG_SHIPPING is %q; use on or off", env("UFFICI_LOG_SHIPPING"))
	}
	switch value := strings.ToLower(strings.TrimSpace(env("UFFICI_LOG_LEVEL_HARNESS"))); value {
	case "":
		config.HarnessLogLevel = "warn"
	case "debug", "info", "warn", "error":
		config.HarnessLogLevel = value
	default:
		return config, fmt.Errorf("UFFICI_LOG_LEVEL_HARNESS is %q; use debug, info, warn or error", env("UFFICI_LOG_LEVEL_HARNESS"))
	}
	if err := loadTransferConfig(env, &config); err != nil {
		return config, err
	}
	return config, nil
}

// loadTransferConfig reads the workspace and the transfer settings (#2673).
//
// 🔴 The workspace's default is the PLUGIN's, through its manifest as `uffici
// setup` recorded it — this program names no harness's directory of its own.
func loadTransferConfig(env Env, config *Config) error {
	if config.Workspace == "" {
		config.Workspace, config.WorkspaceFrom = strings.TrimSpace(env("UFFICI_WORKSPACE")), "UFFICI_WORKSPACE"
		if config.Workspace != "" && setup.IsProfileHome(config.Home) && !insideHome(config.Workspace, config.Home) {
			config.Workspace, config.WorkspaceFrom, config.WorkspaceEnvIgnored = "", "", true
		}
	}
	if config.Workspace == "" {
		if record, err := setup.ReadRecord(config.Home); err == nil && record.Workspace != "" {
			config.Workspace, config.WorkspaceFrom = record.Workspace, "the plugin's manifest, recorded by uffici setup"
		}
	}
	if config.Workspace == "" {
		config.Workspace, config.WorkspaceFrom = filepath.Join(config.Home, "workspace"), "the default"
	}
	if !filepath.IsAbs(config.Workspace) {
		return fmt.Errorf("UFFICI_WORKSPACE is %q; it must be an absolute path", config.Workspace)
	}
	config.Workspace = filepath.Clean(config.Workspace)
	switch value := strings.TrimSpace(env("UFFICI_WORKSPACE_ALLOW_DOTFILES")); value {
	case "", "0":
	case "1":
		config.WorkspaceAllowDotfiles = true
	default:
		return fmt.Errorf("UFFICI_WORKSPACE_ALLOW_DOTFILES is %q; use 1 or leave it unset", value)
	}
	chunk, err := byteSetting(env, "UFFICI_UPLOAD_CHUNK_BYTES", transfer.DefaultChunkBytes, 1, transfer.MaxChunkBytes)
	if err != nil {
		return err
	}
	config.UploadChunkBytes = chunk
	prefetch, err := byteSetting(env, "UFFICI_PREFETCH_MAX_BYTES", transfer.DefaultPrefetchMaxBytes, 1, 1<<53)
	if err != nil {
		return err
	}
	config.PrefetchMaxBytes = prefetch
	return nil
}

// byteSetting reads a byte count from the environment, bounded.
func byteSetting(env Env, name string, fallback, lowest, highest int64) (int64, error) {
	raw := strings.TrimSpace(env(name))
	if raw == "" {
		return fallback, nil
	}
	value, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || value < lowest || value > highest {
		return 0, fmt.Errorf("%s is %q; use a number of bytes from %d to %d", name, raw, lowest, highest)
	}
	return value, nil
}

// loadGatewayConfig reads what only the gateway kind needs, and refuses what it
// cannot use.
func loadGatewayConfig(env Env, config *Config) error {
	if config.Once {
		return fmt.Errorf("--once plays a fixture script to a verdict; it has no meaning against the gateway")
	}
	raw := strings.TrimSpace(env("UFFICI_GATEWAY_URL"))
	if raw == "" {
		return fmt.Errorf("UFFICI_AGENTS_HOST=gateway needs UFFICI_GATEWAY_URL, like https://agents.uffici.ai — or run uffici setup, which records it for this home")
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil ||
		(parsed.Path != "" && parsed.Path != "/") || parsed.RawQuery != "" {
		// 🔴 https only, and the URL is echoed so the operator sees what was read —
		// except credentials in it, which are never echoed.
		shown := raw
		if err == nil && parsed.User != nil {
			parsed.User = url.User("REDACTED")
			shown = parsed.String()
		}
		return fmt.Errorf("UFFICI_GATEWAY_URL is %q; it must be the agents host's https origin, like https://agents.uffici.ai", shown)
	}
	config.GatewayURL = parsed.Scheme + "://" + parsed.Host
	config.CAFile = strings.TrimSpace(env("UFFICI_CA_FILE"))
	config.AgentKey = strings.TrimSpace(env("UFFICI_AGENT_KEY"))
	return nil
}

func parseLevel(name, value string) (slog.Level, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", "info":
		return slog.LevelInfo, nil
	case "debug":
		return slog.LevelDebug, nil
	case "warn", "warning":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	default:
		return slog.LevelInfo, fmt.Errorf("%s is %q; use debug, info, warn or error", name, value)
	}
}

// Run starts the companion and returns its exit code.
func Run(ctx context.Context, config Config, out io.Writer) (int, error) {
	token, err := EnsureToken(config.Home, config.Token)
	if err != nil {
		return ExitConfig, err
	}
	logging := newLogging(config, out, token)
	logger := logging.logger

	// The fixture host is built here rather than through the registry when a
	// script is in play, because the runner needs the concrete host to drive it.
	var (
		host        contracts.AgentsHost
		fixtureHost *fixture.Host
		script      *fixture.Script
		// wire is filled in below; the gateway host reads the attached
		// harness's facts through it at each connection.
		wire *surface.Surface
	)
	switch config.AgentsHost {
	case registry.KindGateway:
		host, err = buildGatewayHost(config, logger, func() (string, string) {
			if wire == nil {
				return "", ""
			}
			return wire.HarnessFacts()
		}, func() string {
			if wire == nil {
				return ""
			}
			return wire.PluginVersion()
		})
		if err != nil {
			return ExitConfig, err
		}
		defer func() { _ = host.Close() }()
	default:
		script, fixtureHost, err = loadFixture(config.FixturePath)
		if err != nil {
			return ExitConfig, err
		}
		host = fixtureHost
		// The run log carries the host's `instance report` lines (#3432).
		fixtureHost.SetLogger(logger)
	}

	// The runner is built before the surface exists, so its plugin control is
	// filled in once both do — the two refer to each other by construction.
	control := &daemonPlugin{}
	var scriptRunner *runner.Runner
	observer := observe.Logging(logger, nil)
	if script != nil {
		scriptRunner, err = runner.New(script, fixtureHost, control)
		if err != nil {
			return ExitConfig, err
		}
		if config.AttachWait > 0 {
			scriptRunner.SetAttachWait(config.AttachWait)
		}
		scriptRunner.SetAnnounce(func(line string, args ...any) { logger.Info(line, args...) })
		// The script's expectations and the operational log both watch the
		// state machine, which takes one observer.
		observer = observe.Fanout(scriptRunner.Observer(), observer)
	}
	// The surface, for /healthz (#2406) and the prefetch ask (#2673): published
	// once built, read atomically, because both read before it exists.
	var served atomic.Pointer[surface.Surface]

	// Files between Uffici and the workspace (#2673): only over a host that moves
	// them. The engine aborts a request's transfers when the request ends, so it
	// watches the state machine beside everything else.
	// Directories an older companion created unmarked are marked once, where
	// that is certain (#3427 requirement 5).
	BackfillMarkers(config)
	if config.WorkspaceEnvIgnored {
		// 🔴 Never the path: it names the person's directories.
		logger.Warn("UFFICI_WORKSPACE is ignored: this agent's home is one of several on the machine and takes a workspace only inside itself",
			slog.String("event", "workspace.env_ignored"))
	}
	// 🔴 A workspace another agent's home owns is never served (#3426
	// requirement 20): its files are that agent's.
	if err := checkWorkspaceOwner(config.Workspace, config.Home); err != nil {
		return ExitConfig, err
	}
	files, workspace := buildTransfers(config, host, logger, func() (int64, bool) {
		if wire := served.Load(); wire != nil {
			return wire.PrefetchAsked()
		}
		return 0, false
	}, func() bool {
		// The plugin's ask for a folder per conversation (#3255).
		if wire := served.Load(); wire != nil {
			return wire.ConversationFoldersAsked()
		}
		return false
	})
	// The agent moving to another organization (#3427): asked after each connect
	// ticket and before each brief, run off the doorbell's goroutine. Its plugin
	// and request hooks are filled in once those exist.
	organization := &reconcile.Organization{
		StateDir: statedir.Path(config.Home), Current: host.Organization,
		Logger: logger.With("component", "reconcile"),
	}
	if files != nil {
		organization.Clear = files.ClearOrganizationFolders
	}
	options := requests.Options{Observer: observer, HoldBrief: organization.Owed}
	if files != nil {
		options.Observer = observe.Fanout(files.Observer(), observer)
		options.Prefetch = files.Prefetch
		// A brief with attachments is delivered off the doorbell's goroutine
		// (#2673): its failure is heard here, as OnRing's would be.
		options.Report = func(requestID string, _ error) {
			logger.Error("handling a ring", slog.String("request", requestID))
		}
	}
	manager := requests.New(host, options)
	control.manager = manager
	organization.DropRequests = manager.DropBriefed
	organization.Resume = func(ctx context.Context) {
		if err := manager.RedeliverOpen(ctx); err != nil {
			logger.Warn("briefing what the organization change held", slog.String("event", "reconcile.organization_resume_failed"), slog.String("errorName", classifyTickError(err)))
		}
	}
	// Filled in below, once the surface exists; /healthz reads it through
	// logging.shipper, which is atomic, never through this variable.
	var shipper *logship.Shipper

	// The agent's Uffici tools (#2349), over whichever host is running. Built
	// before the listener: /healthz reports the last catalog's size.
	toolCalls := &tools.Handler{Host: host, Logger: logger}

	listener, err := wstransport.Listen(wstransport.Options{
		Kind: config.Transport, SocketPath: config.SocketPath, TCPAddr: config.TCPAddr,
		Health: func() wstransport.Health {
			health := wstransport.Health{
				Status: "ok", AgentsHost: string(config.AgentsHost), PluginAttached: manager.Attached(),
				Version: config.Version,
			}
			if reporter, ok := host.(doorbellReporter); ok {
				health.Doorbell = wstransport.DoorbellReconnecting
				if connected, id := reporter.DoorbellState(); connected {
					health.Doorbell, health.ConnectionID = wstransport.DoorbellConnected, id
				}
			}
			// Through the atomic pointer: this closure serves before the shipper exists.
			health.Logs = logsHealth(config, logging.shipper.Load(), logging.ring)
			health.HarnessSettings = healthSettings(host)
			if listed, ok := toolCalls.CatalogSize(); ok {
				health.Tools = &wstransport.HealthTools{Listed: listed}
			}
			if wire := served.Load(); wire != nil {
				health.Drift = healthDrift(wire.Drift())
				health.PluginVersion = wire.PluginVersion()
				// 🔴 One moment (#2414): the surface clears its flag before it tells the
				// manager, so a separate manager read could say "attached" while the
				// surface already reports no harness.
				health.Harness = healthHarness(wire)
				health.PluginAttached = health.PluginAttached && health.Harness != nil
			}
			return health
		},
	})
	if err != nil {
		return ExitConfig, err
	}
	defer func() { _ = listener.Close() }()

	// A machine's log lines (#2264): the shipper runs only where the switch is on
	// and the host takes logs; the plugin's `logs.push` is served either way, so
	// a switched-off machine answers `disabled` rather than `unknown_op`.
	shipper = newShipper(config, host, logging, func() contracts.LogClient {
		client := contracts.LogClient{Name: gateway.ClientName, Version: config.Version}
		if wire != nil {
			client.HarnessKind, client.HarnessVersion = wire.HarnessFacts()
			client.PluginVersion = wire.PluginVersion()
		}
		return client
	})
	pushes := &logship.PushHandler{Shipper: shipper, Ring: logging.ring, Redactor: logging.redactor}
	pluginLog, err := openPluginLog(config.FixturePluginLog)
	if err != nil {
		return ExitConfig, err
	}
	defer func() { _ = pluginLog.Close() }()
	pushes.Tap = pluginLog.Write
	logsPush := pushes.Handle
	if config.beforeLogsPush != nil {
		logsPush = func(ctx context.Context, payload json.RawMessage) (json.RawMessage, error) {
			config.beforeLogsPush()
			return pushes.Handle(ctx, payload)
		}
	}
	// 🔴 Every other agent's home and the companion's own program, refused to
	// every sandbox folder (#3426, #3673): too many to tell a plugin refuses to
	// start rather than send a shortened list.
	denyRoots, err := machineDenyRoots(config, os.Executable, os.UserHomeDir, os.Getenv)
	if err != nil {
		return ExitConfig, fmt.Errorf("the plugin was not started: %w", err)
	}
	// The plugin process this home's record names (#3254), told of every hello.
	var supervisor atomic.Pointer[pluginrun.Supervisor]
	wire, err = surface.New(listener, manager, surface.Options{
		Token: token, Logger: logger, Version: config.Version, Workspace: workspace,
		DenyRoots: denyRoots,
		// The plugin's last status report, kept for `uffici doctor` (#3255).
		StateDir: filepath.Join(config.Home, surface.StateDir),
		Calls: callHandlers(map[string]surface.CallHandler{
			wireOpLogsPush:      logsPush,
			wirepkg.OpToolsList: toolCalls.List,
			wirepkg.OpToolsCall: toolCalls.Call,
			// A re-run of a recorded call (#2454): served beside the tool ops, so the
			// hello advertises `rerun` with `tools`.
			wirepkg.OpToolsRerun: toolCalls.Rerun,
		}, (&memoryops.Handler{Host: host, Logger: logger.With("component", "memory"),
			// The plugin's ask for its agent's brain on every recall (#4165).
			BrainAsked: func() bool {
				if wire := served.Load(); wire != nil {
					return wire.BrainRecallAsked()
				}
				return false
			}}).Handlers(), files.Handlers(),
			// A person's approval for the harness's own command (#3416): all three
			// ops, so the hello advertises `approvals`.
			(&approvalops.Handler{Host: host, Logger: logger.With("component", "approvals")}).Handlers(),
			// The machine's housekeeping (#3427): both ops over the workspace, so the hello
			// advertises `reconcile` only where folders can be removed.
			reconcileHandlers(host, files, manager, logger)),
		OnHello: func() { supervisor.Load().Hello() },
		// The organization the workspace was last used under (#3427).
		Organization: organization.Recorded,
		// The instance's facts follow the instance to the platform (#3432).
		OnInstanceFacts: func() { pushInstanceFacts(host, served.Load()) },
	})
	if err != nil {
		return ExitConfig, err
	}
	control.surface = wire
	served.Store(wire)
	control.transport = wstransport.Options{
		Kind: config.Transport, SocketPath: config.SocketPath, TCPAddr: config.TCPAddr,
	}

	serveCtx, stopServing := context.WithCancel(ctx)
	defer stopServing()
	// 🔴 Registered AFTER stopServing and the listener's close, so it runs BEFORE
	// both: the plugin is told why the wire is going away while the wire is still
	// there to say it on. The reverse order buys nothing but a bare EOF.
	defer wire.Shutdown()
	go func() { _ = wire.Serve(serveCtx) }()

	// The plugin that is its own process (#3254 requirement 22), in every mode.
	// Its stop is deferred after the wire's shutdown, so it runs BEFORE it: the
	// plugin is stopped while the wire is still there for it to close its
	// requests on, and the companion's own shutdown waits for its group.
	pluginOptions := pluginrun.Options{
		Home: config.Home, DevBuild: config.Version == build.DevVersion, Env: config.Env, GOOS: runtime.GOOS,
		UID: os.Getuid(), WireSocket: wireAddress(config), WireTokenFile: wireTokenFile(config),
		Logger: logger.With("component", "plugin-process"), Line: logging.pluginLine,
	}
	startPlugin := func() {
		running, err := pluginrun.Start(ctx, pluginOptions)
		if err != nil {
			logger.Warn("the plugin was not started", slog.String("event", "plugin.not_started"), slog.String("reason", "socket_dir"))
		}
		supervisor.Store(running)
	}
	startPlugin()
	// 🔴 The plugin running NOW: an organization change stops one and starts another.
	defer func() { supervisor.Load().Stop() }()
	organization.StopPlugin = func() { supervisor.Load().Stop() }
	organization.StartPlugin = startPlugin
	organization.Start(serveCtx)

	claim, err := host.OpenDoorbell(serveCtx, contracts.Handlers{
		// Every step that must pass before a connection's first ring (#3254
		// requirement 39), run by the host after each connect ticket.
		BeforeRings: func(ctx context.Context) error {
			return runBeforeRings(ctx, append(slices.Clone(beforeRings), beforeRingStep{
				name: "organization", run: organization.Check,
			}), logger)
		},
		OnRing: func(ring contracts.Ring) {
			// 🔴 Acknowledged on RECEIPT, before the harness has seen anything:
			// the ack means "this daemon has it", not "the agent answered".
			if err := host.Ack(serveCtx, ring.RingID); err != nil {
				logger.Warn("acknowledging a ring", slog.String("request", ring.RequestID),
					slog.String("error", classifyTickError(err)))
			}
			if err := manager.OnRing(serveCtx, ring); err != nil {
				logger.Error("handling a ring", slog.String("request", ring.RequestID))
			}
		},
		OnCancel: func(requestID string, reason contracts.CancelReason) {
			if err := manager.OnPlatformCancel(serveCtx, requestID, reason); err != nil {
				logger.Error("handling a cancel", slog.String("request", requestID))
			}
		},
		OnRelease: func(conversationID string, reason contracts.ReleaseReason) {
			logger.Info("releasing a conversation",
				slog.String("conversation", conversationID), slog.String("reason", string(reason)))
			if err := manager.OnPlatformRelease(serveCtx, conversationID, reason); err != nil {
				logger.Warn("passing a release to the plugin", slog.String("conversation", conversationID))
			}
		},
		OnDisconnect: func(reason string) {
			logger.Warn("the agents host disconnected", slog.String("reason", reason))
		},
		// The agent's harness settings, relayed to the plugin unread (#3433) —
		// the OnRelease pattern.
		OnHarnessSettings: wire.SetHarnessSettings,
		// A person's ask to read the model catalog again, relayed unread to a
		// plugin that answers it (#3606); none attached, it is dropped.
		OnCatalogRefresh: wire.SendRefresh,
		// A feature list naming `instanceFacts` for the first time makes the
		// facts sendable (#3432): the host reconnects once to carry them.
		OnPlatformFeatures: func([]string) { pushInstanceFacts(host, served.Load()) },
	})
	if err != nil {
		return ExitConfig, err
	}
	defer func() { _ = claim.Close() }()

	logger.Info("companion listening",
		slog.String("transport", string(config.Transport)),
		slog.String("address", listener.Addr()),
		slog.String("agentsHost", string(config.AgentsHost)),
		slog.String("version", config.Version),
	)

	// The deadline and ack-timeout sweep. Cheap, and the only thing that turns a
	// passed deadline into an expiry.
	go tick(serveCtx, manager, logger)

	// The shipper stops with the serve context and makes one flush of at most
	// two seconds on its way out; waiting for it keeps that flush inside Run.
	shipCtx, stopShipping := context.WithCancel(serveCtx)
	defer stopShipping()
	shipperDone := make(chan struct{})
	if shipper != nil {
		go func() {
			defer close(shipperDone)
			shipper.Run(shipCtx)
		}()
	} else {
		close(shipperDone)
	}
	defer func() { <-shipperDone }()
	defer stopServing()

	if !config.Once {
		<-serveCtx.Done()
		return ExitOK, nil
	}

	if scriptRunner == nil {
		// Unreachable: LoadConfig refuses --once without a fixture script.
		return ExitConfig, fmt.Errorf("--once needs a fixture script")
	}
	result, err := scriptRunner.Run(serveCtx)
	if err != nil && !errors.Is(err, context.Canceled) {
		return ExitConfig, err
	}
	report(logger, result)
	if config.afterScript != nil {
		config.afterScript()
	}
	// 🔴 Every call the plugin sent before the frame that finished the script is
	// answered off the read loop and may not have run yet (#3468): wait for them
	// before the plugin log closes and the canaries go in, or an accepted
	// `logs.push` is dropped from the log and its in-flight flag answers a
	// canary `busy`. Bounded; a drain that times out fails the run.
	// A call the plugin sends after this point is refused, never raced.
	drainCtx, cancelDrain := context.WithTimeout(context.WithoutCancel(serveCtx), callDrainTimeout)
	drainErr := wire.DrainCalls(drainCtx)
	cancelDrain()
	if drainErr != nil {
		logger.Warn("a plugin call was still running when the fixture run ended", slog.String("event", "fixture.calls_unfinished"))
	}
	// The lines this run shipped (#2267). Canaries first — the wire token through
	// every source's own capture path, so "no line carries the token" is a claim
	// about redaction and not about a run that never tried — then the shipper is
	// STOPPED and its shutdown flush drains the ring, so nothing races the count.
	// The plugin log closes first: the canaries are not the plugin's lines.
	pluginLogErr := pluginLog.Close()
	injectRedactionCanaries(serveCtx, logging, pushes, token)
	stopShipping()
	<-shipperDone
	reportLogs(logger, logReportOf(fixtureHost.Batches(), token, result.Restarts))
	if pluginLogErr != nil {
		logger.Error("the fixture's plugin log could not be written", slog.String("event", "fixture.plugin_log_failed"), slog.String("path", config.FixturePluginLog))
		return ExitMiss, nil
	}
	if drainErr != nil {
		// The plugin log may have closed under a live handler: the run cannot
		// vouch for what it holds.
		return ExitMiss, nil
	}
	if !result.OK() {
		return ExitMiss, nil
	}
	return ExitOK, nil
}

// callDrainTimeout bounds how long a fixture run's end waits for calls the
// plugin already sent (#3468).
// A var only so this package's tests can shorten it.
var callDrainTimeout = 10 * time.Second

// wireOpLogsPush is the local wire's log op, named once here for the call map.
const wireOpLogsPush = wirepkg.OpLogsPush

// logging is the companion's logger and what ships its lines.
type logging struct {
	logger   *slog.Logger
	ring     *logship.Ring
	redactor *redact.Redactor
	// tee is the ship side alone — a logger over it writes nothing to stdout.
	tee *logship.Tee
	// shipper is set once the host is known; the tee reads it on every record,
	// so a switch-off in Uffici stops capture without rebuilding the logger.
	shipper atomic.Pointer[logship.Shipper]
}

// newLogging builds the companion's logger: stdout exactly as before, teed into
// the ship ring at the shipping threshold. The redactor knows this process's
// wire token and, for the gateway kind, its agent key, so neither can ship even
// if a line quotes it verbatim.
//
// 🔴 With the machine switch off the tee captures nothing, ever.
func newLogging(config Config, out io.Writer, token string) *logging {
	stdout := slog.NewJSONHandler(out, &slog.HandlerOptions{Level: config.LogLevel})
	secrets := []string{token}
	if config.AgentsHost == registry.KindGateway {
		if key, err := LoadAgentKey(config.Home, config.AgentKey); err == nil {
			secrets = append(secrets, key)
		}
	}
	l := &logging{
		ring: logship.NewRing(logship.DefaultMaxEntries, logship.DefaultMaxBytes, func() string {
			return logship.FormatTS(time.Now())
		}),
		redactor: redact.New(secrets...),
	}
	tee := logship.NewTee(logship.TeeOptions{
		Ring: l.ring, Redactor: l.redactor, Level: config.ShipLevel,
		Enabled: func() bool {
			if !config.LogShipping {
				return false
			}
			if shipper := l.shipper.Load(); shipper != nil {
				return shipper.Capturing()
			}
			return true
		},
	})
	l.tee = tee
	l.logger = slog.New(slog.NewMultiHandler(stdout, tee))
	return l
}

// newShipper builds the log shipper, or nil — and nil means nothing ships and
// nothing is minted: 🔴 the machine switch is off, or the host takes no logs.
func newShipper(config Config, host contracts.AgentsHost, logging *logging, client func() contracts.LogClient) *logship.Shipper {
	logHost, ok := host.(contracts.LogHost)
	if !ok || !config.LogShipping {
		return nil
	}
	activity, _ := host.(contracts.ControlPlaneActivity)
	shipper := logship.NewShipper(logship.ShipperOptions{
		Host: logHost, Activity: activity, Ring: logging.ring,
		MachineHarnessLevel: config.HarnessLogLevel, PluginLevel: levelName(config.ShipLevel),
		Logger: logging.logger, Client: client,
	})
	logging.shipper.Store(shipper)
	return shipper
}

// healthDrift is the attached plugin's drift report as `/healthz` carries it
// (#2406), nil when the plugin sent none.
func healthDrift(drift *wirepkg.Drift) *wstransport.HealthDrift {
	if drift == nil {
		return nil
	}
	return &wstransport.HealthDrift{MCPServers: drift.MCPServers, Channels: drift.Channels, LocalMemory: drift.LocalMemory, Instance: drift.Instance}
}

// healthHarness is the attached plugin's harness as `/healthz` carries it
// (#2414).
func healthHarness(wire *surface.Surface) *wstransport.HealthHarness {
	attached, kind, version, support := wire.AttachedHarness()
	if !attached {
		return nil
	}
	harness := &wstransport.HealthHarness{Kind: kind, Version: version}
	if support != nil {
		harness.Range, harness.Supported = support.Range, support.Supported
	}
	return harness
}

// logsHealth is the shipper's state as `/healthz` reports it.
func logsHealth(config Config, shipper *logship.Shipper, ring *logship.Ring) *wstransport.HealthLogs {
	logs := &wstransport.HealthLogs{Machine: "off", Uffici: "unknown", HarnessFloor: config.HarnessLogLevel,
		Dropped: ring.Dropped()}
	if !config.LogShipping || shipper == nil {
		return logs
	}
	logs.Machine = "on"
	logs.Uffici = "on"
	if !shipper.Capturing() {
		logs.Uffici = "off"
	}
	logs.HarnessFloor, _ = shipper.Floors()
	logs.Dropped += shipper.Dropped()
	return logs
}

// levelName is a slog level as the platform names it.
func levelName(level slog.Level) string { return logship.LevelName(level) }

// daemonPlugin is the runner's control over the attached plugin, implemented
// against the real surface and transport.
//
// 🔴 It exists so `disconnectPlugin` and `secondConnection` exercise the DAEMON
// rather than a stand-in. Both steps assert behaviour that only the real
// surface has: dropping a live connection, and refusing a second one before a
// token is read.
type daemonPlugin struct {
	surface   *surface.Surface
	transport wstransport.Options
	manager   *requests.Manager
}

// 🔴 Each method checks its field. They are filled in after construction, and
// today every write and the only reader are on Run's own goroutine — but that
// ordering is invisible and unenforced, and a `/healthz` hook or a Run moved
// into a goroutine would turn it into a nil dereference that kills the daemon.
// A refusal that names what is missing costs three lines.
func (d *daemonPlugin) Disconnect() error {
	if d.surface == nil {
		return fmt.Errorf("plugin control: the surface is not built yet")
	}
	return d.surface.DropAttached()
}

func (d *daemonPlugin) DialSecond(ctx context.Context) (string, error) {
	if d.transport.Kind == "" && d.transport.SocketPath == "" && d.transport.TCPAddr == "" {
		return "", fmt.Errorf("plugin control: the transport is not configured yet")
	}
	return wstransport.ProbeClose(ctx, d.transport)
}

func (d *daemonPlugin) Attached() bool { return d.manager != nil && d.manager.Attached() }

// tick is the deadline and ack-timeout sweep — the one autonomous path in the
// companion, which is why its error is LOGGED rather than discarded. A sweep
// that silently fails takes the expiry with it, and expiry is what turns a
// passed deadline into a cancel the platform hears about.
func tick(ctx context.Context, manager *requests.Manager, logger *slog.Logger) {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := manager.Tick(ctx); err != nil {
				logger.Error("the expiry sweep failed", slog.String("error", classifyTickError(err)))
			}
		}
	}
}

// classifyTickError reduces a sweep failure to something safe to publish: the
// error can wrap a host error that quotes a URL or a payload ([logging.md]).
// A host's own classified error publishes its class.
func classifyTickError(err error) string {
	var classified contracts.ClassifiedError
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return "context_ended"
	case errors.As(err, &classified):
		return classified.ErrorClass()
	default:
		return "sweep_failed"
	}
}

// report logs the verdict — counts and misses, never content.
func report(logger *slog.Logger, result runner.Result) {
	logger.Info("script complete",
		slog.Int("ringsDelivered", result.RingsDelivered),
		slog.Int("briefs", result.Counts.Briefs),
		slog.Int("openers", result.Counts.Openers),
		slog.Int("posts", result.Counts.Posts),
		slog.Int("toolCalls", result.Counts.ToolCalls),
		slog.Int("toolReruns", result.Counts.ToolReruns),
		// The files (#2679): read by both e2e judges, pinned from the platform's root.
		slog.Int("uploads", result.Counts.Uploads),
		slog.Int("uploadsResumed", result.Counts.UploadsResumed),
		slog.Int("downloads", result.Counts.Downloads),
		slog.Int("attachmentsPosted", result.Counts.AttachmentsPosted),
		slog.Int("redeliveries", result.Counts.Redeliveries),
		slog.Int("unmet", len(result.Unmet)),
	)
	for _, miss := range result.Unmet {
		logger.Error("unmet expectation", slog.String("detail", miss))
	}
	if result.RingsDelivered == 0 {
		logger.Error("no ring was delivered — every expectation held over nothing at all")
	}
}

// LogReport is what an --once run shipped, by source — counts only, never a
// line (#2267). TokenLeaks counts shipped lines that still carry this run's wire
// token: the plugin presents it in every hello, so it is the one secret a
// fixture run holds, and any line carrying it is a redaction that failed.
// Canaries counts the SOURCES whose own canary line shipped redacted — a total
// of redactions could be met by ordinary traffic while a canary path was broken,
// and zero leaks would then be a claim about nothing (#2259 review).
// Restarts counts the run's harness restarts, and RestartsWithLastWords those
// whose window holds a shipped harness line at warn or above — the dying
// process's own shutdown warning. A per-source count cannot see it: any harness
// line passes that, while the lines lost at a restart's edges are exactly the
// ones an operator reads the Logs tab for (#2313). The window opens at the ask,
// not at the driver's signal (the companion cannot see that), so a warning the
// old process logs in the driver's poll gap before it signals counts too — a
// bounded blind spot of about a second, not a substitute for the shutdown line.
type LogReport struct {
	Companion, Plugin, Harness, Redactions, TokenLeaks, Canaries int
	Restarts, RestartsWithLastWords                              int
}

// canaryMessage starts every canary line; the token follows it, and redaction
// replaces only the token.
const canaryMessage = "redaction canary "

// logReportOf counts the fixture host's recorded pushes.
func logReportOf(batches []contracts.LogBatch, token string, restarts []runner.Window) LogReport {
	out := LogReport{Restarts: len(restarts)}
	canaries := map[string]bool{}
	spoke := make([]bool, len(restarts))
	for _, batch := range batches {
		for _, entry := range batch.Entries {
			if i := lastWordsOf(entry, restarts); i >= 0 {
				spoke[i] = true
			}
			switch entry.Source {
			case "companion":
				out.Companion++
			case "plugin":
				out.Plugin++
			case "harness":
				out.Harness++
			}
			out.Redactions += entry.Redactions
			leaked := token != "" && (strings.Contains(entry.Message, token) ||
				strings.Contains(entry.Attrs, token) || strings.Contains(entry.Logger, token))
			if leaked {
				out.TokenLeaks++
			}
			if strings.HasPrefix(entry.Message, canaryMessage) && entry.Redactions > 0 && !leaked {
				canaries[entry.Source] = true
			}
		}
	}
	for _, source := range []string{"companion", "plugin", "harness"} {
		if canaries[source] {
			out.Canaries++
		}
	}
	for _, said := range spoke {
		if said {
			out.RestartsWithLastWords++
		}
	}
	return out
}

// lastWordsOf is the index of the restart window a harness warning was logged
// in, or -1. The line's own timestamp decides, never when it was pushed: the
// plugin's final push ships the shutdown's lines after they were logged. TS is
// millisecond-precise (floored), so a window opens ON its first millisecond and
// closes BEFORE its last: a line stamped with the close's own millisecond may
// have been logged just after it, and is never credited to the window.
func lastWordsOf(entry contracts.LogEntry, restarts []runner.Window) int {
	if entry.Source != "harness" || (entry.Level != "warn" && entry.Level != "error") {
		return -1
	}
	at, err := time.Parse(time.RFC3339Nano, entry.TS)
	if err != nil {
		return -1
	}
	for i, window := range restarts {
		if window.To.IsZero() {
			continue
		}
		if !at.Before(window.From.Truncate(time.Millisecond)) && at.Before(window.To.Truncate(time.Millisecond)) {
			return i
		}
	}
	return -1
}

// injectRedactionCanaries hands the capture paths one line per source that
// carries the wire token, in its text and in an attribute: the companion's
// through the tee (never stdout), the plugin's and the harness's through the
// `logs.push` handler, exactly as a plugin would. A fixture run only.
func injectRedactionCanaries(ctx context.Context, l *logging, pushes *logship.PushHandler, token string) {
	slog.New(l.tee).Warn(canaryMessage+token, slog.String("probe", token))
	entry := func(source string) map[string]any {
		return map[string]any{
			"ts": logship.FormatTS(time.Now()), "source": source, "level": "warn",
			"logger": "uffici.canary", "message": canaryMessage + token,
			"attrs": map[string]any{"probe": token},
		}
	}
	payload, err := json.Marshal(map[string]any{"entries": []any{entry("plugin"), entry("harness")}})
	if err == nil {
		_, _ = pushes.Handle(ctx, payload)
	}
}

// reportLogs logs the shipped-lines verdict beside the script's own.
func reportLogs(logger *slog.Logger, r LogReport) {
	logger.Info("logs shipped",
		slog.Int("companion", r.Companion),
		slog.Int("plugin", r.Plugin),
		slog.Int("harness", r.Harness),
		slog.Int("redactions", r.Redactions),
		slog.Int("tokenLeaks", r.TokenLeaks),
		slog.Int("canaries", r.Canaries),
		slog.Int("restarts", r.Restarts),
		slog.Int("restartsWithLastWords", r.RestartsWithLastWords),
	)
}

// buildGatewayHost reads the key and the instance id from $UFFICI_HOME and
// builds the real host through the registry.
func buildGatewayHost(config Config, logger *slog.Logger, harness func() (string, string), plugin func() string) (contracts.AgentsHost, error) {
	key, err := LoadAgentKey(config.Home, config.AgentKey)
	if err != nil {
		return nil, err
	}
	instanceID, err := EnsureInstanceID(config.Home)
	if err != nil {
		return nil, err
	}
	httpClient, err := HTTPClient(config.CAFile)
	if err != nil {
		return nil, err
	}
	// 🔴 A SECOND client, not a copy of the first: HTTPClient clones the default
	// transport per call, so log pushes get a connection pool of their own and
	// never queue behind — or ahead of — a call a person is waiting on.
	logsClient, err := HTTPClient(config.CAFile)
	if err != nil {
		return nil, err
	}
	// A third pool, for a transfer's bytes (#2673) — and no whole-request
	// timeout on it: a file takes as long as it takes, and the call's or the
	// request's deadline bounds it instead.
	filesClient, err := HTTPClient(config.CAFile)
	if err != nil {
		return nil, err
	}
	filesClient.Timeout = 0
	reg, err := registry.New(registry.Config{AgentsHost: registry.KindGateway, Gateway: gateway.Options{
		BaseURL: config.GatewayURL, Key: key, InstanceID: instanceID, Version: config.Version,
		// #3426: the home keeps its agent's name current; a key that is not the
		// home's agent is said, never written over.
		OnAgent: func(agentID, slug, organizationID string) {
			if err := setup.RefreshAgentIdentity(config.Home, agentID, slug, organizationID); err != nil {
				logger.Warn("this home's agent file could not be kept current", slog.String("event", "home.agent_file_failed"), slog.String("errorName", "refresh_failed"))
			}
		},
		Harness: harness, Plugin: plugin, HTTPClient: httpClient, LogsHTTPClient: logsClient, FilesHTTPClient: filesClient,
		Logger: logger.With(slog.String("component", "gateway")),
		// The platform's feature list survives a restart with no network (#3420).
		StateDir: statedir.Path(config.Home),
	}})
	if err != nil {
		return nil, err
	}
	logger.Info("connecting to the agents host",
		slog.String("gatewayUrl", config.GatewayURL), slog.String("instanceId", instanceID))
	return reg.AgentsHost(), nil
}

// HTTPClient is the client every platform call and the doorbell's upgrade use:
// the system's trust store, plus `caFile` when one is named.
func HTTPClient(caFile string) (*http.Client, error) {
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	if caFile != "" {
		pem, readErr := os.ReadFile(caFile) //nolint:gosec // an operator-named CA bundle is the point
		if readErr != nil {
			return nil, fmt.Errorf("reading UFFICI_CA_FILE: %w", readErr)
		}
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("UFFICI_CA_FILE at %s holds no PEM certificate", caFile)
		}
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	return &http.Client{Transport: transport, Timeout: 30 * time.Second}, nil
}

func loadFixture(path string) (*fixture.Script, *fixture.Host, error) {
	if strings.TrimSpace(path) == "" {
		return nil, nil, fmt.Errorf("the fixture agents host needs a script: pass --fixture <path>")
	}
	file, err := os.Open(path) //nolint:gosec // an operator-supplied script path is the point of the flag
	if err != nil {
		return nil, nil, fmt.Errorf("opening the fixture script: %w", err)
	}
	defer func() { _ = file.Close() }()

	script, err := fixture.Load(file)
	if err != nil {
		return nil, nil, err
	}
	host, err := fixture.New(script)
	if err != nil {
		return nil, nil, err
	}
	// 🔴 The scripted host's bytes cross the gateway host's OWN client (#2679), so a
	// fixture run proves the tus resume and the ranged download a companion runs.
	host.UseBytesClient(func(baseURL string) fixture.BytesClient {
		return &gateway.FilesClient{BaseURL: baseURL, UserAgent: gateway.ClientName + "/fixture"}
	})
	return script, host, nil
}

// buildTransfers builds the file transfer engine over a host that moves files,
// and returns it with the workspace's real path — or nil and "" when the host
// moves none or the workspace cannot be opened, which serves no file op and
// announces no `files` feature rather than stopping the companion: a machine
// whose disk refuses the workspace still answers in text.
func buildTransfers(config Config, host contracts.AgentsHost, logger *slog.Logger, asked func() (int64, bool), folders func() bool) (*transfer.Engine, string) {
	transferHost, ok := host.(contracts.TransferHost)
	if !ok {
		return nil, ""
	}
	root := config.Workspace
	if root == "" {
		root = filepath.Join(config.Home, "workspace")
	}
	ws, err := transfer.OpenWorkspace(root, config.WorkspaceAllowDotfiles, config.Home, config.WorkspaceNamed())
	if err == nil {
		var engine *transfer.Engine
		engine, err = transfer.New(transfer.Options{
			Host: transferHost, Workspace: ws, ChunkBytes: config.UploadChunkBytes,
			PrefetchMaxBytes: config.PrefetchMaxBytes, Backoff: gateway.RetryDelay, PrefetchAsked: asked, ConversationFolders: folders,
			Logger: logger.With(slog.String("component", "files")),
		})
		if err == nil {
			if err := claimWorkspace(ws.Root(), config.Home); err != nil {
				logger.Warn("the workspace's owner could not be recorded", slog.String("event", "workspace.owner_failed"), slog.String("error", errorKind(err)))
			}
			return engine, ws.Root()
		}
	}
	// 🔴 Never the path or the error's text: both name the person's directories.
	logger.Warn("the workspace could not be opened; files are not served", slog.String("error", errorKind(err)))
	return nil, ""
}

// BackfillMarkers marks the workspace and its two folders when an older
// companion created them without a marker (#3427 requirement 5) — only at a
// location the companion itself names, and only while they hold nothing but
// what it puts there — and the plugin's folders `setup.json` records. Run at
// every start and by `uffici uninstall` before it plans. 🔴 Never a workspace a person named: `uffici uninstall`
// removes a marked directory whole.
func BackfillMarkers(config Config) {
	if config.Home == "" {
		return
	}
	workspace := config.Workspace
	if workspace == "" {
		workspace = filepath.Join(config.Home, "workspace")
	}
	home := filepath.Clean(config.Home)
	named := config.WorkspaceNamed()
	if !named && (filepath.Clean(workspace) == filepath.Join(home, "workspace") || insideDir(workspace, home)) {
		created.Backfill(workspace, home, setup.WorkspaceOwnEntry)
	}
	for _, name := range []string{transfer.ConversationsDir, transfer.FilesDir} {
		created.Backfill(filepath.Join(workspace, name), home, setup.FolderOwnEntry)
	}
	// The plugin's folders: setup.json is the proof `uffici setup` made them.
	if record, err := setup.ReadRecord(home); err == nil {
		for _, dir := range setup.RecordedPluginDirs(home, record) {
			created.Backfill(dir, home, func(string) bool { return true })
		}
	}
}

// WorkspaceNamed reports whether a person named the workspace with
// UFFICI_WORKSPACE (#3427): such a workspace is theirs — never marked, never
// removed; only the companion's own folders in it are.
func (c Config) WorkspaceNamed() bool { return c.WorkspaceFrom == "UFFICI_WORKSPACE" }

// insideDir reports whether path is strictly inside dir, lexically.
// machineDenyRoots is the hello's `machine.denyRoots` (#3426 requirement 22,
// #3673): every agent's home on this machine and what else a plugin's harness
// must never reach, built by setup.MachineDenyRoots. An error is the sentence
// the companion refuses to start its plugin with, never a shortened list.
func machineDenyRoots(config Config, executable func() (string, error), userHome func() (string, error), getenv func(string) string) ([]string, error) {
	home, err := userHome()
	if err != nil || home == "" {
		return nil, nil
	}
	program, err := executable()
	if err != nil {
		program = ""
	}
	return setup.MachineDenyRoots(setup.DenyRootSources{
		UserHome: home, Home: config.Home, Workspace: config.Workspace, Executable: program,
		GOOS: runtime.GOOS, XDGConfigHome: getenv("XDG_CONFIG_HOME"),
	})
}

func insideDir(path, dir string) bool {
	return filepath.Clean(path) != filepath.Clean(dir) && created.Within(filepath.Clean(path), filepath.Clean(dir))
}

// errorKind reduces a filesystem error to a closed word for a log line.
func errorKind(err error) string {
	switch {
	case errors.Is(err, os.ErrPermission):
		return "permission"
	case errors.Is(err, os.ErrNotExist):
		return "not_found"
	default:
		return "unavailable"
	}
}

// reconcileHandlers serves `conversations.status` and `files.remove_folder` over the
// workspace (#3427), or neither when no workspace is served.
func reconcileHandlers(host contracts.AgentsHost, files *transfer.Engine, manager *requests.Manager, logger *slog.Logger) map[string]surface.CallHandler {
	if files == nil {
		return nil
	}
	return (&reconcile.Handler{
		Host: host, Folders: files, NotOwn: reconcile.IsNotOwn(transfer.ErrNotOwnFolder),
		Open: openInWorkspace(host, manager), Logger: logger.With("component", "reconcile"),
	}).Handlers()
}

// openInWorkspace answers whether a conversation's folder is in use: a request
// of its own, or of a task working in it (#3952, panel point 9).
func openInWorkspace(host contracts.AgentsHost, manager *requests.Manager) func(string) bool {
	workspaces, _ := host.(interface {
		WorkspaceOf(requestID string) (string, bool)
	})
	return func(conversationID string) bool {
		if workspaces == nil {
			return manager.OpenFor(conversationID)
		}
		return manager.OpenInWorkspace(conversationID, workspaces.WorkspaceOf)
	}
}

// callHandlers merges the call-op tables: the agent's memory (#2385) is four ops
// served together, beside the logs and tool ops.
func callHandlers(tables ...map[string]surface.CallHandler) map[string]surface.CallHandler {
	out := map[string]surface.CallHandler{}
	for _, table := range tables {
		for op, handler := range table {
			if _, taken := out[op]; taken {
				// Two families serving one op would silently lose one of them.
				panic("companion: two call handlers for the op " + op)
			}
			out[op] = handler
		}
	}
	return out
}

// loopbackHost reports whether host names this machine: `localhost` or a
// loopback IP.
func loopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
