// Command uffici is the companion: the one program a customer runs next to
// their AI-agent harness to connect it to Uffici.
//
// It is deliberately thin. Everything that can be wrong — configuration, the
// token, the transport, the fixture — is decided in `internal/app`, where it is
// tested without starting a process.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/uffici-ai/uffici-companion/internal/app"
	"github.com/uffici-ai/uffici-companion/internal/build"
	"github.com/uffici-ai/uffici-companion/internal/contracts"
	"github.com/uffici-ai/uffici-companion/internal/pluginrun"
	"github.com/uffici-ai/uffici-companion/internal/protocol"
	"github.com/uffici-ai/uffici-companion/internal/runner"
	"github.com/uffici-ai/uffici-companion/internal/setup"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// run takes writers rather than files so the flag surface and every exit
// code are testable without starting a process.
func run(args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 && args[0] == "doctor" {
		return doctor(args[1:], stdout, stderr)
	}
	if len(args) > 0 && args[0] == "pair" {
		return pair(args[1:], stdout, stderr)
	}
	if len(args) > 0 && args[0] == "setup" {
		return setupCommand(args[1:], stdout, stderr)
	}
	if len(args) > 0 && args[0] == "sign-in" {
		return signInCommand(args[1:], stdout, stderr)
	}
	// `update` is `upgrade` by the name harnesses use for their own (#2688).
	if len(args) > 0 && (args[0] == "upgrade" || args[0] == "update") {
		return upgradeCommand(args[1:], stdout, stderr)
	}
	if len(args) > 0 && args[0] == "downgrade" {
		return downgradeCommand(args[1:], stdout, stderr)
	}
	if len(args) > 0 && args[0] == "uninstall" {
		return uninstallCommand(args[1:], stdout, stderr)
	}
	if len(args) > 0 && args[0] == "profiles" {
		return profilesCommand(args[1:], stdout, stderr)
	}
	flags := flag.NewFlagSet("uffici", flag.ContinueOnError)
	flags.SetOutput(stderr)
	showVersion := flags.Bool("version", false, "print the version and exit")
	fixturePath := flags.String("fixture", "", "path to a fixture script")
	once := flags.Bool("once", false, "play the fixture script, then exit with its verdict")
	socket := flags.String("socket", "", "serve the wire on this Unix socket")
	tcp := flags.String("tcp", "", "serve the wire on this loopback address")
	home := flags.String("home", "", "the companion's home directory (default $UFFICI_HOME or ~/.uffici)")
	agent := flags.String("agent", "", "the agent this works on, by its short name or id, on a machine that runs several (`uffici profiles` lists them)")
	// 🔴 Settable because the default is a LAPTOP's number. A `--once` run waits
	// this long for a plugin whose harness can answer, and since the `ready`
	// frame that means waiting for a whole harness to boot — which in a cold
	// container is longer than 15s. A CI runner that gives the harness four
	// minutes needs to say so here too, or the companion gives up first and the
	// failure reads as "the harness never attached" when it was simply slow.
	fixturePluginLog := flags.String("fixture-plugin-log", "", "with --fixture: append every plugin line the plugin pushes, after redaction, to this file")
	attachWait := flags.Duration("attach-wait", runner.AttachWait,
		"how long --once waits for a plugin whose harness is ready")
	gatewayURL := flags.String("gateway-url", "", "the agents gateway's https origin (default $UFFICI_GATEWAY_URL, then the one uffici setup recorded, then "+setup.DefaultGatewayURL+")")

	// `uffici run --fixture …` — the verb is optional so both spellings work.
	if len(args) > 0 && args[0] == "run" {
		args = args[1:]
	}
	if err := flags.Parse(args); err != nil {
		return app.ExitConfig
	}
	// 🔴 The flag set stops at the first word that is not a flag, so a mistyped
	// or unknown command would otherwise start the daemon in the foreground
	// (#2688).
	if flags.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "uffici: unknown command %q — the commands are run, setup, pair, sign-in, doctor, profiles, upgrade (or update), downgrade and uninstall\n", flags.Arg(0))
		return app.ExitConfig
	}
	// The version is the program's, whichever home it would serve: answered
	// before a home is chosen, so a machine with several agents answers too.
	if *showVersion {
		_, _ = fmt.Fprintf(stdout, "%s %s\n", build.Name, build.Version())
		return app.ExitOK
	}
	// A fixture run is a test's; only a daemon serving an agent picks a home.
	if *fixturePath == "" {
		picked, ok := selectHome("uffici", *home, *agent, stderr)
		if !ok {
			return app.ExitConfig
		}
		*home = picked
		if refuseOtherOrganization("uffici", picked, stderr) {
			return app.ExitConfig
		}
	}

	config := app.Config{
		Home: *home, FixturePath: *fixturePath, Once: *once,
		SocketPath: *socket, TCPAddr: *tcp, Version: build.Version(),
		AttachWait: *attachWait, FixturePluginLog: *fixturePluginLog,
	}
	// 🔴 An explicit --tcp picks the TCP transport; otherwise the socket is the
	// default. Silently serving loopback TCP when someone asked for a socket
	// would put the wire on an interface they never chose.
	if *tcp != "" {
		config.Transport = contracts.TransportTCP
	} else if *socket != "" {
		config.Transport = contracts.TransportSocket
	}

	environment, line, err := daemonEnvironment(*gatewayURL, *home, os.Getenv)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "uffici: %v\n", err)
		return app.ExitConfig
	}
	if line != "" {
		_, _ = fmt.Fprintf(stderr, "uffici: %s\n", line)
	}
	resolved, err := app.LoadConfig(environment, config)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "uffici: %v\n", err)
		return app.ExitConfig
	}

	// 🔴 SIGTERM and SIGINT both stop serving, which closes the plugin
	// connection with `shutting_down` rather than dropping it: a plugin that
	// learns why can say so, and one that simply loses its socket cannot.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	code, err := app.Run(ctx, resolved, stdout)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "uffici: %v\n", err)
	}
	return code
}

// pair is `uffici pair` (#1966): pair this machine with an agent — the code an
// admin approves in the portal, and the key delivered straight to $UFFICI_HOME.
// Like doctor, it always talks to the GATEWAY.
func pair(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("uffici pair", flag.ContinueOnError)
	flags.SetOutput(stderr)
	home := flags.String("home", "", "the companion's home directory (default $UFFICI_HOME or ~/.uffici)")
	agent := flags.String("agent", "", "the agent this works on, by its short name or id, on a machine that runs several (`uffici profiles` lists them)")
	harness := flags.String("harness", "unknown", "the harness this companion will serve, as the admin sees it: the kind your portal's install line names")
	harnessVersion := flags.String("harness-version", "unknown", "that harness's version")
	yes := flags.Bool("yes", false, "install the key without asking which agent and org it is for")
	codeFlag := flags.String("code", "", "a pairing code from the portal (XXXX-XXXX) — pairs with no approval and no question")
	if err := flags.Parse(args); err != nil {
		return app.ExitConfig
	}
	picked, ok := selectHome("uffici pair", *home, *agent, stderr)
	if !ok {
		return app.ExitConfig
	}
	*home = picked
	code := ""
	if *codeFlag != "" {
		parsed, err := app.ParsePairingCode(*codeFlag)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "uffici pair: --code %v\n", err)
			return app.ExitConfig
		}
		code = parsed
	}
	resolved, err := app.LoadConfig(gatewayEnvironment(*home, os.Getenv), app.Config{Home: *home, Version: build.Version()})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "uffici pair: %v\n", err)
		return app.ExitConfig
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	userHome, err := os.UserHomeDir()
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "uffici pair: cannot find your home directory: %v\n", err)
		return app.ExitConfig
	}
	// `uffici pair` acts on one home (#3426 requirement 24): the key is that
	// home's agent's, or a first agent's the machine's rules allow.
	check := setup.PairedCheck{
		UserHome: userHome, GOOS: runtime.GOOS, Home: *home, GatewayURL: resolved.GatewayURL,
		Identify: func(home string) (setup.AgentIdentity, bool) {
			agentID, slug, organizationID, ok := app.IdentifyHome(ctx, resolved, home)
			return setup.AgentIdentity{AgentID: agentID, Slug: slug, OrganizationID: organizationID}, ok
		},
	}
	if record, err := setup.ReadRecord(*home); err == nil && record.IsPluginProcess() {
		check.Plugin = record.Plugin
	}
	return app.Pair(ctx, resolved, stdout, app.PairOptions{
		Harness:   protocol.HarnessFacts{Kind: *harness, Version: *harnessVersion},
		In:        os.Stdin,
		AssumeYes: *yes,
		Code:      code,
		Accept: func(agentID, agentSlug, organizationID string) error {
			_, err := setup.CheckPairedAgent(check, agentID, agentSlug, organizationID)
			return err
		},
	})
}

// terminalConfirm asks on this process's terminal — /dev/tty, so the pipe a
// `curl | sh` feeds stdin never answers — and reports no answer when there is no
// terminal at all (#2278).
func terminalConfirm(out io.Writer) func(string) (bool, bool) {
	return askOn(openTTY, out, true)
}

// goBackConfirm is downgrade's question (#3537 review): the same terminal, but
// an empty answer — Enter at "[y/N]" — is NO.
func goBackConfirm(open func() (io.ReadCloser, error), out io.Writer) func(string) (bool, bool) {
	return askOn(open, out, false)
}

// selectHome is the home a one-home command works on (#3426 requirement 24):
// --home, --agent, $UFFICI_HOME, else the machine's only home. A machine with
// several homes and no selection is refused, naming --agent.
func selectHome(command, home, agent string, stderr io.Writer) (string, bool) {
	homes, ok := selectHomes(command, home, agent, false, stderr)
	if !ok {
		return "", false
	}
	return homes[0], true
}

// selectHomes is selectHome for a command that covers every home when none is
// selected (doctor, profiles, upgrade).
func selectHomes(command, home, agent string, coverAll bool, stderr io.Writer) ([]string, bool) {
	userHome, err := os.UserHomeDir()
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: cannot find your home directory: %v\n", command, err)
		return nil, false
	}
	homes, err := setup.SelectHomes(setup.HomeSources{UserHome: userHome, GOOS: runtime.GOOS}, setup.Selection{
		Home: home, Agent: agent, EnvHome: os.Getenv("UFFICI_HOME"), CoverAll: coverAll, Command: command,
	})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", command, err)
		return nil, false
	}
	return homes, true
}

// previewOutcomes reads the app's preview result as setup's outcome.
var previewOutcomes = map[app.PreviewResult]setup.PreviewOutcome{
	app.PreviewNamed:        setup.PreviewOK,
	app.PreviewGone:         setup.PreviewNotFound,
	app.PreviewOlderGateway: setup.PreviewUnsupported,
	app.PreviewFailed:       setup.PreviewUnavailable,
}

// openTTY opens this process's terminal.
func openTTY() (io.ReadCloser, error) { return os.Open("/dev/tty") }

// askOn asks on what open answers, an empty answer meaning defaultYes; no
// terminal is no answer.
func askOn(open func() (io.ReadCloser, error), out io.Writer, defaultYes bool) func(string) (bool, bool) {
	return func(question string) (bool, bool) {
		tty, err := open()
		if err != nil {
			return false, false
		}
		defer func() { _ = tty.Close() }()
		return setup.AskYesNo(tty, out, question, defaultYes)
	}
}

// terminalPause waits for Enter on this process's terminal, as terminalConfirm
// asks there (#2688); false when there is none or it closes first.
func terminalPause(out io.Writer) func([]string, string) bool {
	return func(lead []string, prompt string) bool {
		tty, err := os.Open("/dev/tty")
		if err != nil {
			return false
		}
		defer func() { _ = tty.Close() }()
		return setup.WaitForEnter(tty, out, lead, prompt)
	}
}

// gatewayEnvironment is the environment `uffici doctor` and `uffici pair` read
// (#2294): the gateway kind, and the agents host from UFFICI_GATEWAY_URL or —
// when that is unset, as it is in a person's shell — from the record `uffici
// setup` wrote in the same home, which is how `uffici upgrade` finds it too. The
// home resolves as LoadConfig resolves it (--home, $UFFICI_HOME, ~/.uffici).
func gatewayEnvironment(home string, getenv func(string) string) app.Env {
	recorded := ""
	if strings.TrimSpace(getenv("UFFICI_GATEWAY_URL")) == "" {
		recorded = recordedGateway(home, getenv)
	}
	return func(key string) string {
		switch key {
		case "UFFICI_AGENTS_HOST":
			return "gateway"
		case "UFFICI_GATEWAY_URL":
			if value := getenv(key); strings.TrimSpace(value) != "" {
				return value
			}
			return recorded
		}
		return getenv(key)
	}
}

// companionHome is the home LoadConfig resolves (--home, $UFFICI_HOME,
// ~/.uffici), read with a kind that needs no agents host.
func companionHome(home string, getenv func(string) string) (string, error) {
	resolved, err := app.LoadConfig(func(key string) string {
		if key == "UFFICI_AGENTS_HOST" {
			return "fixture"
		}
		return getenv(key)
	}, app.Config{Home: home})
	return resolved.Home, err
}

// recordedGateway is the agents gateway `uffici setup` recorded in the home;
// empty when there is no record.
func recordedGateway(home string, getenv func(string) string) string {
	resolved, err := companionHome(home, getenv)
	if err != nil {
		return ""
	}
	record, err := setup.ReadRecord(resolved)
	if err != nil {
		return ""
	}
	return record.GatewayURL
}

// daemonEnvironment is the environment `uffici run` reads (#2382). Against
// the gateway — UFFICI_AGENTS_HOST=gateway, or a --gateway-url — the gateway is
// resolved like setup's: the flag, UFFICI_GATEWAY_URL, the record, the default;
// line names it and where it came from. Any other kind is left as it is.
func daemonEnvironment(flagURL, home string, getenv func(string) string) (app.Env, string, error) {
	kind := strings.TrimSpace(getenv("UFFICI_AGENTS_HOST"))
	if strings.TrimSpace(flagURL) == "" && kind != "gateway" {
		return getenv, "", nil
	}
	if kind != "" && kind != "gateway" {
		return nil, "", fmt.Errorf("--gateway-url names an agents gateway, and UFFICI_AGENTS_HOST is %q", kind)
	}
	gateway, from := setup.ResolveGateway(flagURL, getenv, recordedGateway(home, getenv))
	return func(key string) string {
		switch key {
		case "UFFICI_AGENTS_HOST":
			return "gateway"
		case "UFFICI_GATEWAY_URL":
			return gateway
		}
		return getenv(key)
	}, fmt.Sprintf("agents gateway: %s (%s)", gateway, from), nil
}

// gatewayReleaseLine asks the agents gateway what it names for its machines,
// for the doctor's release line (#2382).
func gatewayReleaseLine(gatewayURL, caFile string) func(ctx context.Context) string {
	return func(ctx context.Context) string {
		client, err := app.HTTPClient(caFile)
		if err != nil {
			return setup.DescribeGatewayRelease(setup.GatewayRelease{}, err)
		}
		return setup.DescribeGatewayRelease(setup.Release{Client: client}.GatewayVersion(ctx, gatewayURL))
	}
}

// pairingNeedsTerminal decides whether `uffici setup` must read pairing's
// confirmation from the terminal: only when it will pair, ask (no --yes, no
// portal-issued code — the admin who issued it chose the agent), actually act
// (not a dry run), and stdin is not already a terminal.
func pairingNeedsTerminal(noPair, yes, dryRun, hasCode, stdinIsTerminal bool) bool {
	return !noPair && !yes && !dryRun && !hasCode && !stdinIsTerminal
}

// doctor is `uffici doctor`: the gateway probe, against the agents host the
// environment names. It always probes the GATEWAY — a fixture has nothing to
// prove — so `UFFICI_AGENTS_HOST` is not consulted.
func doctor(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("uffici doctor", flag.ContinueOnError)
	flags.SetOutput(stderr)
	home := flags.String("home", "", "the companion's home directory (default $UFFICI_HOME or ~/.uffici)")
	agent := flags.String("agent", "", "the agent this works on, by its short name or id, on a machine that runs several (`uffici profiles` lists them)")
	resetSettings := flags.Bool("reset-settings", false, "run the plugin's doctor step with --reset-settings and print its answer, nothing else")
	if err := flags.Parse(args); err != nil {
		return app.ExitConfig
	}
	if *resetSettings {
		picked, ok := selectHome("uffici doctor", *home, *agent, stderr)
		if !ok {
			return app.ExitConfig
		}
		*home = picked
		// The plugin's own step on this machine: no gateway is asked.
		dir, err := companionHome(*home, os.Getenv)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "uffici doctor: %v\n", err)
			return app.ExitConfig
		}
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
		defer stop()
		return app.ResetSettings(ctx, app.Config{Home: dir}, stdout)
	}
	homes, ok := selectHomes("uffici doctor", *home, *agent, true, stderr)
	if !ok {
		return app.ExitConfig
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	if len(homes) > 1 {
		printMachineHomes(stdout)
	}
	worst := app.ExitOK
	for _, dir := range homes {
		if len(homes) > 1 {
			_, _ = fmt.Fprintf(stdout, "\n── %s\n", homeHeading(dir))
		}
		resolved, err := app.LoadConfig(gatewayEnvironment(dir, os.Getenv), app.Config{Home: dir, Version: build.Version()})
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "uffici doctor: %v\n", err)
			worst = max(worst, app.ExitConfig)
			continue
		}
		worst = max(worst, app.DoctorWith(ctx, resolved, stdout, app.DoctorOptions{Release: gatewayReleaseLine(resolved.GatewayURL, resolved.CAFile)}))
	}
	return worst
}

// refuseOtherOrganization stops a start or a sign-in while another home on
// this machine holds an agent of another organization (#3426 requirement 16a).
func refuseOtherOrganization(command, home string, stderr io.Writer) bool {
	homes, err := machineHomes()
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: cannot list this machine's homes: %v\n", command, err)
		return true
	}
	if conflict := setup.OrgConflict(homes, home); conflict != "" {
		_, _ = fmt.Fprintf(stderr, "%s: %s\n", command, conflict)
		return true
	}
	return false
}

// homeHeading names a home by its agent, never by its folder alone.
func homeHeading(home string) string {
	identity, err := setup.ReadAgentIdentity(home)
	if err != nil {
		return home + " (no agent named yet)"
	}
	return fmt.Sprintf("%s (%s) — %s", identity.Slug, identity.AgentID, home)
}

// printMachineHomes is the notice every report of several homes carries (#3426
// requirement 27), and the homes of other organizations, flagged.
func printMachineHomes(out io.Writer) {
	userHome, err := os.UserHomeDir()
	if err != nil {
		return
	}
	homes, err := setup.ListHomes(setup.HomeSources{UserHome: userHome, GOOS: runtime.GOOS})
	if err != nil {
		return
	}
	for _, line := range setup.MachineNotice(homes) {
		_, _ = fmt.Fprintln(out, line)
	}
}

// setupCommand is `uffici setup` (#2182): the part of the install a shell
// script should not do. The installer script fetches the binary and hands
// over here; a person with the binary already can run it directly.
func setupCommand(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("uffici setup", flag.ContinueOnError)
	flags.SetOutput(stderr)
	home := flags.String("home", "", "the companion's home directory (default $UFFICI_HOME or ~/.uffici)")
	harness := flags.String("harness", "", "the harness kind to install the plugin for — the kind your portal's install line names; empty installs no plugin")
	harnessVersion := flags.String("harness-version", "unknown", "that harness's version, as the admin sees it when approving the pairing")
	harnessHome := flags.String("harness-home", "", "the harness's home directory (default: the manifest's variable, then its default)")
	gatewayURL := flags.String("gateway-url", "", "the agents gateway's https origin (default $UFFICI_GATEWAY_URL, then the one recorded here, then "+setup.DefaultGatewayURL+")")
	version := flags.String("version", "", "the release the installer chose for this machine; the plugin follows it unless --plugin-version pins its own (default: the latest stable release)")
	pluginVersion := flags.String("plugin-version", "", "pin the plugin release (default: --version, else the latest stable release)")
	noPair := flags.Bool("no-pair", false, "skip pairing (the key is already in place, or mounted)")
	noService := flags.Bool("no-service", false, "skip installing the companion as a service")
	yes := flags.Bool("yes", false, "install the key without asking which agent and org it is for")
	dryRun := flags.Bool("dry-run", false, "print every action and perform none")
	verbose := flags.Bool("verbose", false, "say how long every step took when it ends; without it, a step running longer than ten seconds says it is still running")
	takeOver := flags.Bool("take-over", false, "answer yes when the agent already runs from another installation: it answers from this machine from now on (`--yes` never answers this)")
	codeFlag := flags.String("pairing-code", "", "the pairing code in the command the portal gave (XXXX-XXXX); pairs with no question, and again over a key already in place (default $"+PairingCodeEnv+", which keeps it out of the process list)")
	logShipping := flags.String("log-shipping", "", "send this machine's companion, plugin and harness log lines to Uffici: on or off (default: as the last setup left it, else on)")
	harnessLogLevel := flags.String("harness-log-level", "", "the lowest level of the harness's own lines that may leave this machine: debug, info, warn or error (default: as the last setup left it, else warn)")
	restart := flags.Bool("restart-harness", false, "restart the harness once its plugin is installed, without asking (only where it runs as its own service)")
	noRestart := flags.Bool("no-restart-harness", false, "never restart the harness; say how to instead")
	plugin := flags.String("plugin", "", "the plugin to install, a program of its own the companion starts and supervises: its release is uffici's plugin repository of that name; needs --harness")
	pluginDir := flags.String("plugin-dir", "", "a development build only: set the plugin up from this unpacked folder, with no download and no signature")
	// Words the plugin defines and the companion only records and passes on to
	// the plugin's steps; `none` clears them. Not in the help.
	pluginOption := flags.String("plugin-option", "", "")
	flags.Usage = func() { printDocumentedFlags(flags, stderr) }
	if err := flags.Parse(args); err != nil {
		return setup.ExitConfig
	}
	if *plugin != "" && !harnessName.MatchString(*plugin) {
		_, _ = fmt.Fprintf(stderr, "uffici setup: %q is not a plugin name (lowercase letters, digits and dashes)\n", *plugin)
		return setup.ExitConfig
	}
	if *pluginDir != "" && build.Version() != build.DevVersion {
		_, _ = fmt.Fprintln(stderr, "uffici setup: --plugin-dir sets a plugin up from a local folder, which only a development build of the companion does; this is a release build")
		return setup.ExitConfig
	}
	if !oneOf(*logShipping, "", "on", "off") {
		_, _ = fmt.Fprintf(stderr, "uffici setup: --log-shipping is %q; use on or off\n", *logShipping)
		return setup.ExitConfig
	}
	optionGiven := flagSet(flags, "plugin-option")
	givenOptions := ""
	if optionGiven {
		parsed, err := setup.ParsePluginOptions(*pluginOption)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "uffici setup: %v\n", err)
			return setup.ExitConfig
		}
		givenOptions = parsed
	}
	if !oneOf(*harnessLogLevel, "", "debug", "info", "warn", "error") {
		_, _ = fmt.Fprintf(stderr, "uffici setup: --harness-log-level is %q; use debug, info, warn or error\n", *harnessLogLevel)
		return setup.ExitConfig
	}
	restartChoice, err := setup.ParseRestartChoice(*restart, *noRestart)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "uffici setup: %v\n", err)
		return setup.ExitConfig
	}
	pairingCode, err := setupPairingCode(*codeFlag, os.Getenv, os.Unsetenv)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "uffici setup: %v\n", err)
		return setup.ExitConfig
	}
	if flags.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "uffici setup: unexpected argument %q — the harness is a flag: --harness %s\n", flags.Arg(0), flags.Arg(0))
		return setup.ExitConfig
	}
	for _, pin := range []struct{ flag, value string }{{"--version", *version}, {"--plugin-version", *pluginVersion}} {
		if pin.value != "" && !setup.IsReleaseVersion(pin.value) {
			_, _ = fmt.Fprintf(stderr, "uffici setup: %s is %q, which is not a release version (like 1.2.3)\n", pin.flag, pin.value)
			return setup.ExitConfig
		}
	}
	if *harness != "" && !harnessName.MatchString(*harness) {
		_, _ = fmt.Fprintf(stderr, "uffici setup: %q is not a harness name (lowercase letters, digits and dashes: the kind your portal's install line names)\n", *harness)
		return setup.ExitConfig
	}
	if runtime.GOOS == "windows" {
		_, _ = fmt.Fprintln(stderr, "uffici setup: Windows is not supported; see the README for the platforms that are")
		return setup.ExitConfig
	}
	// --gateway-url, UFFICI_GATEWAY_URL, the record of this home, the default
	// (#2382) — whichever answers is written into the service and the record.
	gateway, gatewayFrom := setup.ResolveGateway(*gatewayURL, os.Getenv, recordedGateway(*home, os.Getenv))
	// The same environment the service, the pairing and the doctor will see.
	environment := func(key string) string {
		switch key {
		case "UFFICI_AGENTS_HOST":
			return "gateway"
		case "UFFICI_GATEWAY_URL":
			return gateway
		}
		return os.Getenv(key)
	}
	resolved, err := app.LoadConfig(environment, app.Config{Home: *home, Version: build.Version()})
	if err != nil && (!*noPair || !*noService) {
		_, _ = fmt.Fprintf(stderr, "uffici setup: %v\n", err)
		return setup.ExitConfig
	}
	binary, err := os.Executable()
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "uffici setup: cannot find this binary's path: %v\n", err)
		return setup.ExitFailed
	}
	userHome, err := os.UserHomeDir()
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "uffici setup: cannot find your home directory: %v\n", err)
		return setup.ExitFailed
	}
	client, err := app.HTTPClient(os.Getenv("UFFICI_CA_FILE"))
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "uffici setup: %v\n", err)
		return setup.ExitConfig
	}
	// Pairing asks which agent the key is for. Under `curl | sh` stdin is the
	// pipe the script came down, so the answer is read from the terminal; with
	// no terminal and no --yes, the question cannot be answered and the run is
	// refused before a key is minted for nothing.
	// A code from the portal asks nothing, so it needs no terminal (#2209).
	answers := io.Reader(os.Stdin)
	info, statErr := os.Stdin.Stat()
	stdinIsTerminal := statErr != nil || info.Mode()&os.ModeCharDevice != 0
	if pairingNeedsTerminal(*noPair, *yes, *dryRun, pairingCode != "", stdinIsTerminal) {
		tty, ttyErr := os.Open("/dev/tty")
		if ttyErr != nil {
			_, _ = fmt.Fprintln(stderr, "uffici setup: pairing needs a terminal to confirm which agent the key is for, and this run has none. Re-run with --yes, with --no-pair if the key is already in place, or from a terminal.")
			return setup.ExitConfig
		}
		defer func() { _ = tty.Close() }()
		answers = tty
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	// One setup or upgrade at a time on this machine (#3426 requirement 19).
	if !*dryRun {
		lock, err := machineLock()
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "uffici setup: %v\n", err)
			return setup.ExitConfig
		}
		defer lock.Release()
	}
	// #3426: a code from the portal names its agent before it is spent, and the
	// agent's home is chosen by that name — its own home repaired, else a new one.
	var choice setup.HomeChoice
	if pairingCode != "" && !*noPair && *dryRun {
		_, _ = fmt.Fprintln(stdout, "would ask the agents gateway which agent the code is for, and set it up in that agent's home on this machine")
	}
	if pairingCode != "" && !*noPair && !*dryRun {
		choice, err = setup.ChooseHome(ctx, setup.ChooseHomeOptions{
			UserHome: userHome, GOOS: runtime.GOOS,
			Home:     setup.NonEmpty(*home, os.Getenv("UFFICI_HOME")),
			Resolved: resolved.Home, GatewayURL: gateway, Plugin: *plugin,
			Preview: func(ctx context.Context) (setup.PairingPreview, setup.PreviewOutcome, string) {
				answer, result, instruction := app.PreviewPairing(ctx, resolved, pairingCode)
				preview := setup.PairingPreview{
					AgentID: answer.AgentID, AgentSlug: answer.AgentSlug,
					OrganizationID: answer.OrganizationID, InstalledElsewhere: answer.InstalledElsewhere,
				}
				return preview, previewOutcomes[result], instruction
			},
			Identify: func(ctx context.Context, home string) (setup.AgentIdentity, bool) {
				agentID, slug, organizationID, ok := app.IdentifyHome(ctx, resolved, home)
				return setup.AgentIdentity{AgentID: agentID, Slug: slug, OrganizationID: organizationID}, ok
			},
			TakeOver: *takeOver,
			Confirm:  goBackConfirm(openTTY, stdout),
			DryRun:   *dryRun,
		}, stdout)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "uffici setup: %v\n", err)
			return setup.ExitConfig
		}
		if choice.Home != resolved.Home {
			if resolved, err = app.LoadConfig(environment, app.Config{Home: choice.Home, Version: build.Version()}); err != nil {
				_, _ = fmt.Fprintf(stderr, "uffici setup: %v\n", err)
				return setup.ExitConfig
			}
		}
	}
	organizationID := ""
	if choice.Identity != nil {
		organizationID = choice.Identity.OrganizationID
	}
	// The agent this home will name: the preview's, else the paired answer's
	// once it passed the same rules (#3426 requirement 14).
	agentIdentity := &setup.AgentIdentity{}
	if choice.Identity != nil {
		*agentIdentity = *choice.Identity
	}
	// Beside another home, every plugin setup installs confines its commands —
	// a repair's too, and a setup with no portal code (requirement 16).
	requireConfined := choice.RequireConfined
	if !requireConfined {
		others, err := setup.OtherHomes(setup.HomeSources{UserHome: userHome, GOOS: runtime.GOOS}, resolved.Home)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "uffici setup: cannot list this machine's homes: %v\n", err)
			return setup.ExitConfig
		}
		requireConfined = others
	}
	acceptPaired := pairedAcceptor(choice.Identity, setup.PairedCheck{
		UserHome: userHome, GOOS: runtime.GOOS, Home: resolved.Home, GatewayURL: gateway, Plugin: *plugin,
		Identify: func(home string) (setup.AgentIdentity, bool) {
			agentID, slug, organizationID, ok := app.IdentifyHome(ctx, resolved, home)
			return setup.AgentIdentity{AgentID: agentID, Slug: slug, OrganizationID: organizationID}, ok
		},
	}, agentIdentity)
	verifier, devIdentity := releaseSignatures(resolved.Home, os.Getenv, stdout)
	// A re-run without the flags keeps what the last setup wrote into the service.
	logs := setup.LogSettings{Shipping: *logShipping, HarnessLevel: *harnessLogLevel}
	if previous, err := setup.ReadRecord(resolved.Home); err == nil {
		logs.Shipping = setup.NonEmpty(logs.Shipping, previous.LogShipping)
		logs.HarnessLevel = setup.NonEmpty(logs.HarnessLevel, previous.HarnessLogLevel)
	}
	pluginOptions, err := setup.RerunPluginOptions(resolved.Home, optionGiven, givenOptions, *plugin != "")
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "uffici setup: %v\n", err)
		return setup.ExitConfig
	}
	defaultHome := filepath.Join(userHome, ".uffici")
	return setup.Run(ctx, setup.Options{
		Logs:            logs,
		PluginOptions:   pluginOptions,
		Agent:           agentIdentity,
		RequireConfined: requireConfined,
		Plugin:          *plugin,
		PluginDir:       *pluginDir,
		DevBuild:        build.Version() == build.DevVersion,
		SignInTerminal:  openTerminal(),
		DefaultHome:     defaultHome,
		Harness:         *harness,
		HarnessVersion:  *harnessVersion,
		HarnessHome:     *harnessHome,
		GatewayURL:      gateway,
		GatewayFrom:     gatewayFrom,
		Version:         *version,
		PluginVersion:   *pluginVersion,
		PairingCode:     pairingCode,
		NoPair:          *noPair,
		NoService:       *noService,
		AssumeYes:       *yes,
		DryRun:          *dryRun,
		Verbose:         *verbose,
		RestartHarness:  restartChoice,
		Confirm:         terminalConfirm(stdout),
		Ask:             typedConfirm(openTTY, stdout),
		Pause:           terminalPause(stdout),
		GOOS:            runtime.GOOS,
		UserHome:        userHome,
		CompanionHome:   resolved.Home,
		Binary:          binary,
		UID:             strconv.Itoa(os.Getuid()),
		Env:             os.Getenv,
		LookPath:        exec.LookPath,
		Runner:          setup.ExecRunner{},
		Release: func(repo string) setup.Release {
			return setup.Release{
				// The version is the run's to choose (setup.Run sets it).
				Owner: "uffici-ai", Repo: repo,
				// 🔴 Read from the environment, never a flag: a flag's value is
				// in the process list and the shell history. Only needed while a
				// plugin repository is private.
				Token:   os.Getenv("UFFICI_GITHUB_TOKEN"),
				BaseURL: os.Getenv("UFFICI_RELEASES_BASE_URL"),
				APIURL:  os.Getenv("UFFICI_RELEASES_API_URL"),
				Client:  client,
				// 🔴 Every download is held to Uffici's release workflow's
				// signature (#3118), wherever the redirects above point.
				Verifier: verifier, DevIdentity: devIdentity,
			}
		},
		Pair: func(ctx context.Context) int {
			return app.Pair(ctx, resolved, stdout, app.PairOptions{
				Harness:        protocol.HarnessFacts{Kind: setup.NonEmpty(*harness, "unknown"), Version: *harnessVersion},
				In:             answers,
				AssumeYes:      *yes,
				Code:           pairingCode,
				OrganizationID: organizationID,
				Accept:         acceptPaired,
			})
		},
		// Setup has just restarted the service it installed: wait for it to
		// answer, so the doctor asks it rather than replacing its doorbell (#2257).
		Doctor: func(ctx context.Context) int {
			options := app.DoctorOptions{}
			if !*noService {
				options.AwaitCompanion = setupAwaitCompanion
				options.ExpectVersion = build.Version()
			}
			return app.DoctorWith(ctx, resolved, stdout, options)
		},
	}, stdout)
}

// pairedAcceptor judges setup's paired answer before its key is written (#3426
// requirement 14): with a preview, only the previewed agent; without one, the
// home and sharing rules — and what passed is the agent the home will name.
func pairedAcceptor(previewed *setup.AgentIdentity, check setup.PairedCheck, named *setup.AgentIdentity) func(agentID, agentSlug, organizationID string) error {
	return func(agentID, agentSlug, organizationID string) error {
		if previewed != nil {
			if agentID != previewed.AgentID {
				return fmt.Errorf("the key that arrived is for agent %q (%s), not the agent this command was for — nothing was written; get a new command from the agent's page in the portal", agentSlug, agentID)
			}
			return nil
		}
		identity, err := setup.CheckPairedAgent(check, agentID, agentSlug, organizationID)
		if err == nil {
			*named = identity
		}
		return err
	}
}

// upgradeCommand is `uffici upgrade` (#2250): the companion and the attached
// harness's plugin to their latest releases, with nothing to type — the setup
// record names the harness, its home and the agents host.
func upgradeCommand(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("uffici upgrade", flag.ContinueOnError)
	flags.SetOutput(stderr)
	home := flags.String("home", "", "the companion's home directory (default $UFFICI_HOME or ~/.uffici)")
	agent := flags.String("agent", "", "the agent this works on, by its short name or id, on a machine that runs several (`uffici profiles` lists them)")
	check := flags.Bool("check", false, "only report installed versus latest: exit 0 when current, 10 when an upgrade exists")
	dryRun := flags.Bool("dry-run", false, "announce every step and perform none")
	version := flags.String("version", "", "install a NEWER companion release by name, a development train included (default: the latest stable release); upgrade only moves forward — uffici downgrade goes back one release")
	pluginVersion := flags.String("plugin-version", "", "install a newer plugin release by name (default: --version, else the latest stable release)")
	gatewayURL := flags.String("gateway-url", "", "the agents gateway's https origin (default $UFFICI_GATEWAY_URL, then the one recorded here, then "+setup.DefaultGatewayURL+")")
	// Set by the replaced binary when it hands over to the new one: the version
	// it had, for the before → after line. Not for people.
	fromVersion := flags.String("from-version", "", "")
	// Set by the replaced binary on a machine with several homes (#3426): the new
	// program finishes every one. Not for people.
	allHomes := flags.Bool("all-homes", false, "")
	restart := flags.Bool("restart-harness", false, "restart the harness once its plugin is upgraded, without asking (only where it runs as its own service)")
	noRestart := flags.Bool("no-restart-harness", false, "never restart the harness; say how to instead")
	if err := flags.Parse(args); err != nil {
		return setup.ExitConfig
	}
	restartChoice, err := setup.ParseRestartChoice(*restart, *noRestart)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "uffici upgrade: %v\n", err)
		return setup.ExitConfig
	}
	if flags.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "uffici upgrade: unexpected argument %q\n", flags.Arg(0))
		return setup.ExitConfig
	}
	if *allHomes && (*home != "" || *agent != "") {
		_, _ = fmt.Fprintln(stderr, "uffici upgrade: --all-homes takes no --home or --agent")
		return setup.ExitConfig
	}
	// One upgrade or setup at a time on this machine (#3426 requirement 19); a
	// check or a dry run changes nothing and takes no lock. The homes are read
	// once the lock is held, so a home a waiting setup just made is among them.
	if !*check && !*dryRun {
		lock, err := machineLock()
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "uffici upgrade: %v\n", err)
			return setup.ExitConfig
		}
		defer lock.Release()
	}
	homes, ok := selectHomes("uffici upgrade", *home, *agent, true, stderr)
	if !ok {
		return setup.ExitConfig
	}
	listed, err := machineHomes()
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "uffici upgrade: cannot list this machine's homes: %v\n", err)
		return setup.ExitConfig
	}
	all := *allHomes || len(homes) > 1
	var failed []string
	worst, available := setup.ExitOK, false
	for _, dir := range homes {
		if len(homes) > 1 {
			_, _ = fmt.Fprintf(stdout, "\n── %s\n", homeHeading(dir))
		}
		opts, ctx, stop, code := machineOptions("uffici upgrade", dir, stdout, stderr)
		if code != setup.ExitOK {
			failed = append(failed, homeHeading(dir))
			worst = max(worst, code)
			continue
		}
		opts.Check, opts.DryRun, opts.Version, opts.PluginVersion, opts.GatewayURL = *check, *dryRun, *version, *pluginVersion, *gatewayURL
		opts.FromVersion, opts.RestartHarness = *fromVersion, restartChoice
		opts.Homes, opts.AllHomes = listed, all
		// A home after the first finds the program already moved: it runs only its
		// own plugin step and restart.
		code = setup.Upgrade(ctx, opts, stdout)
		stop()
		didNotFinish, upgradeExists := upgradeOutcome(*check, code)
		available = available || upgradeExists
		if didNotFinish {
			failed = append(failed, homeHeading(dir))
			worst = max(worst, code)
		}
	}
	if len(failed) == 0 && available {
		return setup.ExitUpgradeAvailable
	}
	if len(failed) > 0 && len(homes) > 1 {
		_, _ = fmt.Fprintln(stdout, upgradeSummary(*check, len(failed), len(homes), failed))
	}
	return worst
}

// upgradeSummary is the last line of a run over several homes some of which
// did not finish: a check installs nothing, so it never says the others moved.
func upgradeSummary(check bool, failed, homes int, headings []string) string {
	if check {
		return fmt.Sprintf("\nuffici upgrade: %d of %d homes could not be checked: %s", failed, homes, strings.Join(headings, "; "))
	}
	return fmt.Sprintf("\nuffici upgrade: %d of %d homes did not finish; the others run the new version: %s", failed, homes, strings.Join(headings, "; "))
}

// upgradeOutcome reads one home's upgrade answer: with --check, "an upgrade
// exists" is the question's answer, never a home that did not finish.
func upgradeOutcome(check bool, code int) (didNotFinish, upgradeExists bool) {
	if check && code == setup.ExitUpgradeAvailable {
		return false, true
	}
	return code != setup.ExitOK, false
}

// machineHomes is every home this machine lists (#3426 requirement 11).
// An unreadable list is an error, never an empty machine: every caller decides
// a rule over all homes, and an empty list would pass it.
func machineHomes() ([]setup.ListedHome, error) {
	userHome, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	return setup.ListHomes(setup.HomeSources{UserHome: userHome, GOOS: runtime.GOOS})
}

// machineLock takes this user's one setup-and-upgrade lock.
func machineLock() (*setup.MachineLock, error) {
	userHome, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	return setup.AcquireMachineLock(context.Background(), userHome, setup.LockWait)
}

// downgradeCommand is `uffici downgrade` (#3527): one released version back,
// the companion and its plugin, no version argument.
func downgradeCommand(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("uffici downgrade", flag.ContinueOnError)
	flags.SetOutput(stderr)
	home := flags.String("home", "", "the companion's home directory (default $UFFICI_HOME or ~/.uffici)")
	agent := flags.String("agent", "", "the agent this works on, by its short name or id, on a machine that runs several (`uffici profiles` lists them)")
	dryRun := flags.Bool("dry-run", false, "say where one release back is and what would change, and change nothing")
	yes := flags.Bool("yes", false, "go back one release without asking")
	if err := flags.Parse(args); err != nil {
		return setup.ExitConfig
	}
	if flags.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "uffici downgrade: unexpected argument %q — downgrade takes no version: it goes back one release; run it again to go back further\n", flags.Arg(0))
		return setup.ExitConfig
	}
	// The program goes back for every agent on this machine: one change at a
	// time (#3426 requirement 19), and only on a machine with one agent.
	if !*dryRun {
		lock, err := machineLock()
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "uffici downgrade: %v\n", err)
			return setup.ExitConfig
		}
		defer lock.Release()
	}
	listed, err := machineHomes()
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "uffici downgrade: cannot list this machine's homes: %v\n", err)
		return setup.ExitConfig
	}
	if refusal := downgradeRefusal(listed); refusal != "" {
		_, _ = fmt.Fprintf(stderr, "uffici downgrade: %s\n", refusal)
		return setup.ExitConfig
	}
	picked, ok := selectHome("uffici downgrade", *home, *agent, stderr)
	if !ok {
		return setup.ExitConfig
	}
	*home = picked
	opts, ctx, stop, code := machineOptions("uffici downgrade", *home, stdout, stderr)
	if code != setup.ExitOK {
		return code
	}
	defer stop()
	opts.DryRun = *dryRun
	opts.Homes = listed
	return setup.Downgrade(ctx, setup.DowngradeOptions{UpgradeOptions: opts, Yes: *yes, ConfirmGoBack: goBackConfirm(openTTY, stdout)}, stdout)
}

// downgradeRefusal refuses going back on a machine with several agents (#3426):
// the program they share would go back for all of them while only one agent's
// plugin and service moved, and a second run would go back another release.
func downgradeRefusal(homes []setup.ListedHome) string {
	if len(homes) < 2 {
		return ""
	}
	labels := make([]string, 0, len(homes))
	for _, h := range homes {
		labels = append(labels, h.Label())
	}
	return fmt.Sprintf("this machine runs %d agents that share one program (%s), and going back one release works on a machine with one agent only — nothing was changed. Remove the other agents first (`uffici uninstall --agent <id>`), or install the release you want with the install command from the agent's page", len(homes), strings.Join(labels, "; "))
}

// machineOptions is what upgrade and downgrade both act through: this binary,
// this home, the releases and their signatures, the service and the doctor.
func machineOptions(name, home string, stdout, stderr io.Writer) (setup.UpgradeOptions, context.Context, context.CancelFunc, int) {
	if runtime.GOOS == "windows" {
		_, _ = fmt.Fprintf(stderr, "%s: Windows is not supported; see the README for the platforms that are\n", name)
		return setup.UpgradeOptions{}, nil, nil, setup.ExitConfig
	}
	// The record names the agents host; the doctor's environment is set from
	// it below, once it has been read.
	resolved, err := app.LoadConfig(func(key string) string {
		if key == "UFFICI_AGENTS_HOST" {
			return "fixture"
		}
		return os.Getenv(key)
	}, app.Config{Home: home, Version: build.Version()})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", name, err)
		return setup.UpgradeOptions{}, nil, nil, setup.ExitConfig
	}
	binary, err := os.Executable()
	if err == nil {
		binary, err = filepath.EvalSymlinks(binary)
	}
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: cannot find this binary's path: %v\n", name, err)
		return setup.UpgradeOptions{}, nil, nil, setup.ExitFailed
	}
	userHome, err := os.UserHomeDir()
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: cannot find your home directory: %v\n", name, err)
		return setup.UpgradeOptions{}, nil, nil, setup.ExitFailed
	}
	client, err := app.HTTPClient(os.Getenv("UFFICI_CA_FILE"))
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", name, err)
		return setup.UpgradeOptions{}, nil, nil, setup.ExitConfig
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	verifier, devIdentity := releaseSignatures(resolved.Home, os.Getenv, stdout)
	// The doctor waits for this binary's version — or, after a downgrade, for
	// the older one now on disk.
	expect := build.Version()
	opts := setup.UpgradeOptions{
		Current: build.Version(), ExpectRunning: func(version string) { expect = version },
		Confirm: terminalConfirm(stdout), Pause: terminalPause(stdout),
		GOOS: runtime.GOOS, GOARCH: runtime.GOARCH, UserHome: userHome, CompanionHome: resolved.Home,
		Binary: binary, UID: strconv.Itoa(os.Getuid()),
		Env: os.Getenv, LookPath: exec.LookPath, Runner: setup.ExecRunner{},
		Release: func(repo, version string) setup.Release {
			return setup.Release{
				Owner: "uffici-ai", Repo: repo, Version: version,
				// 🔴 Read from the environment, never a flag: a flag's value is in
				// the process list and the shell history.
				Token:   os.Getenv("UFFICI_GITHUB_TOKEN"),
				BaseURL: os.Getenv("UFFICI_RELEASES_BASE_URL"),
				APIURL:  os.Getenv("UFFICI_RELEASES_API_URL"),
				Client:  client,
				// 🔴 Every download is held to Uffici's release workflow's
				// signature (#3118), wherever the redirects above point.
				Verifier: verifier, DevIdentity: devIdentity,
			}
		},
		// The environment travels as it is (the token with it, never in argv).
		Exec: func(path string, argv []string) error {
			return syscall.Exec(path, append([]string{path}, argv...), os.Environ())
		},
		RunningVersion: func(ctx context.Context) (string, bool) {
			return app.RunningCompanionVersion(ctx, resolved)
		},
		Doctor: func(ctx context.Context) int {
			record, err := setup.ReadRecord(resolved.Home)
			if err != nil || record.GatewayURL == "" {
				// Set up with neither service nor pairing: nothing to prove.
				_, _ = fmt.Fprintf(stdout, "%s: no agents host is recorded, so the doctor has nothing to prove\n", name)
				return setup.ExitOK
			}
			doctorConfig, err := app.LoadConfig(func(key string) string {
				switch key {
				case "UFFICI_AGENTS_HOST":
					return "gateway"
				case "UFFICI_GATEWAY_URL":
					return record.GatewayURL
				}
				return os.Getenv(key)
			}, app.Config{Home: resolved.Home, Version: build.Version()})
			if err != nil {
				_, _ = fmt.Fprintf(stdout, "%s: %v\n", name, err)
				return setup.ExitConfig
			}
			options := app.DoctorOptions{}
			if record.Service {
				options = app.DoctorOptions{AwaitCompanion: setupAwaitCompanion, ExpectVersion: expect}
			}
			return app.DoctorWith(ctx, doctorConfig, stdout, options)
		},
	}
	return opts, ctx, stop, setup.ExitOK
}

// PairingCodeEnv carries the portal's pairing code into `uffici setup` without
// putting it in argv (#3119): an argument is in the process list for every
// local user and in the shell's history; the environment of a process is
// readable only by its own user (and root).
const PairingCodeEnv = "UFFICI_PAIRING_CODE"

// setupPairingCode is the code setup pairs with: --pairing-code, else
// $UFFICI_PAIRING_CODE. The variable is removed from this process's
// environment once read, so no command setup runs — the harness's own CLI
// among them — inherits it. 🔴 Neither value is ever printed.
func setupPairingCode(flagValue string, getenv func(string) string, unsetenv func(string) error) (string, error) {
	fromEnv := getenv(PairingCodeEnv)
	if fromEnv != "" {
		_ = unsetenv(PairingCodeEnv)
	}
	source, value := "--pairing-code", flagValue
	if value == "" {
		source, value = PairingCodeEnv, fromEnv
	}
	if value == "" {
		return "", nil
	}
	parsed, err := app.ParsePairingCode(value)
	if err != nil {
		return "", fmt.Errorf("%s %v", source, err)
	}
	return parsed, nil
}

// releaseVerifier builds the signature check every release download goes
// through (#3118): Sigstore's public-good instance, its trusted root fetched
// through TUF and cached under the companion's home. A variable so the
// command's tests can stand a virtual Sigstore in its place.
var releaseVerifier = func(home string) setup.SignatureVerifier {
	cache := ""
	if home != "" {
		cache = filepath.Join(home, "sigstore")
	}
	return setup.PublicGoodVerifier(cache)
}

// releaseSignatures is the verifier and the development switch for one run,
// with the switch's warning printed the moment it is read.
func releaseSignatures(home string, getenv func(string) string, out io.Writer) (setup.SignatureVerifier, string) {
	devIdentity := strings.TrimSpace(getenv(setup.DevReleaseIdentityEnv))
	if devIdentity != "" {
		_, _ = fmt.Fprintln(out, setup.DevIdentityWarning(devIdentity))
	}
	return releaseVerifier(home), devIdentity
}

// setupAwaitCompanion is how long setup's doctor waits for the service it just
// restarted to answer on the wire.
const setupAwaitCompanion = 10 * time.Second

// signInCommand is `uffici sign-in` (#3254 requirement 42): the recorded
// plugin's sign-in step, attached to the person's terminal, for a sign-in
// skipped at setup or expired since; `--print-command` prints the commands the
// plugin declares and runs nothing.
func signInCommand(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("uffici sign-in", flag.ContinueOnError)
	flags.SetOutput(stderr)
	home := flags.String("home", "", "the companion's home directory (default $UFFICI_HOME or ~/.uffici)")
	agent := flags.String("agent", "", "the agent this works on, by its short name or id, on a machine that runs several (`uffici profiles` lists them)")
	printCommand := flags.Bool("print-command", false, "print the commands this plugin declares for signing in by hand, and run nothing")
	if err := flags.Parse(args); err != nil {
		return setup.ExitConfig
	}
	picked, ok := selectHome("uffici sign-in", *home, *agent, stderr)
	if !ok {
		return setup.ExitConfig
	}
	*home = picked
	if refuseOtherOrganization("uffici sign-in", picked, stderr) {
		return setup.ExitConfig
	}
	if flags.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "uffici sign-in: unexpected argument %q\n", flags.Arg(0))
		return setup.ExitConfig
	}
	resolved, err := app.LoadConfig(os.Getenv, app.Config{Home: *home, Version: build.Version()})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "uffici sign-in: %v\n", err)
		return setup.ExitConfig
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	var terminal *setup.Terminal
	if !*printCommand {
		terminal = openTerminal()
	}
	if terminal != nil {
		defer func() { _ = terminal.In.Close() }()
	}
	return setup.SignIn(ctx, setup.SignInOptions{
		CompanionHome: resolved.Home, PrintCommand: *printCommand, Terminal: terminal,
		Env: os.Getenv, GOOS: runtime.GOOS,
	}, stdout)
}

// openTerminal opens this process's terminal for a step attached to it — the
// person types into the plugin's step, never into the companion — or nil when
// there is none.
func openTerminal() *setup.Terminal {
	tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return nil
	}
	return &setup.Terminal{In: tty, Out: tty}
}

// harnessName is what --harness may be: it becomes a repository name.
var harnessName = regexp.MustCompile(`^[a-z][a-z0-9-]{1,31}$`)

// oneOf reports whether value is one of the allowed spellings.
func oneOf(value string, allowed ...string) bool {
	for _, a := range allowed {
		if value == a {
			return true
		}
	}
	return false
}

// uninstallCommand is `uffici uninstall` (#3427): one home off this machine —
// its service, the plugin's own clean-up, what the companion created and
// marked, and the program when no other home uses it. It says what it removes
// and leaves first, and asks for a typed confirmation.
func uninstallCommand(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("uffici uninstall", flag.ContinueOnError)
	flags.SetOutput(stderr)
	home := flags.String("home", "", "the companion's home directory (default $UFFICI_HOME or ~/.uffici)")
	agent := flags.String("agent", "", "the agent this works on, by its short name or id, on a machine that runs several (`uffici profiles` lists them)")
	yes := flags.Bool("yes", false, "remove without asking")
	if err := flags.Parse(args); err != nil {
		return setup.ExitConfig
	}
	picked, ok := selectHome("uffici uninstall", *home, *agent, stderr)
	if !ok {
		return setup.ExitConfig
	}
	*home = picked
	if flags.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "uffici uninstall: unexpected argument %q\n", flags.Arg(0))
		return setup.ExitConfig
	}
	config, err := app.LoadConfig(func(key string) string {
		if key == "UFFICI_AGENTS_HOST" {
			return "fixture"
		}
		return os.Getenv(key)
	}, app.Config{Home: *home})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "uffici uninstall: %v\n", err)
		return setup.ExitConfig
	}
	// A home an older companion made holds no markers yet: the same back-fill a start
	// runs, so what setup recorded is removed too. A marker writes nothing a person
	// keeps; the plan below still asks before anything goes.
	app.BackfillMarkers(config)
	userHome, _ := os.UserHomeDir()
	executable, _ := os.Executable()
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	err = setup.Uninstall(ctx, setup.UninstallOptions{
		Home: config.Home, UserHome: userHome, Workspace: config.Workspace,
		WorkspaceNamed: config.WorkspaceNamed(),
		Executable:     executable, InstallPrefix: os.Getenv("UFFICI_INSTALL_PREFIX"),
		GOOS: runtime.GOOS, UID: strconv.Itoa(os.Getuid()), Yes: *yes,
		Confirm: typedConfirm(openTTY, stdout), Out: stdout, Runner: setup.ExecRunner{},
		PluginStep: func(ctx context.Context) error {
			return setup.PluginUninstallStep(ctx, setup.PluginDoctorOptions{Home: config.Home, Env: os.Getenv, GOOS: runtime.GOOS, Out: stdout})
		},
		StopPlugin: func() {
			if record, err := setup.ReadRecord(config.Home); err == nil {
				pluginrun.StopLeftover(record.DataDir)
			}
		},
		DaemonRunning: func() bool { return socketAnswers(config.SocketPath) },
	})
	switch {
	case err == nil:
		return setup.ExitOK
	case errors.Is(err, setup.ErrUninstallRefused):
		return setup.ExitConfig
	default:
		_, _ = fmt.Fprintf(stderr, "uffici uninstall: %v\n", err)
		return 1
	}
}

// typedConfirm reads one line from the terminal; no terminal is no answer.
func typedConfirm(open func() (io.ReadCloser, error), out io.Writer) func(string) (string, bool) {
	return func(prompt string) (string, bool) {
		tty, err := open()
		if err != nil {
			return "", false
		}
		defer func() { _ = tty.Close() }()
		_, _ = fmt.Fprint(out, prompt)
		line, err := bufio.NewReader(tty).ReadString('\n')
		if err != nil && line == "" {
			return "", false
		}
		return line, true
	}
}

// socketAnswers reports whether a companion still serves the home's wire
// socket: a connection accepted is a daemon running.
func socketAnswers(path string) bool {
	if path == "" {
		return false
	}
	conn, err := net.DialTimeout("unix", path, time.Second)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// profilesCommand is `uffici profiles` (#3426 requirement 27): every home on
// this machine, by its agent. With --check-install it is the installer's
// question before it replaces the program: may this machine move to --version
// on --gateway-url (requirements 17, 18, 28)?
func profilesCommand(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("uffici profiles", flag.ContinueOnError)
	flags.SetOutput(stderr)
	checkInstall := flags.Bool("check-install", false, "exit non-zero, saying why, when this machine's homes refuse the program --version on --gateway-url (for the installer)")
	gatewayURL := flags.String("gateway-url", "", "with --check-install: the agents gateway the new program is installed for")
	version := flags.String("version", "", "with --check-install: the release the installer is about to put in place")
	if err := flags.Parse(args); err != nil {
		return setup.ExitConfig
	}
	if flags.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "uffici profiles: unexpected argument %q\n", flags.Arg(0))
		return setup.ExitConfig
	}
	userHome, err := os.UserHomeDir()
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "uffici profiles: cannot find your home directory: %v\n", err)
		return setup.ExitFailed
	}
	homes, err := setup.ListHomes(setup.HomeSources{UserHome: userHome, GOOS: runtime.GOOS})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "uffici profiles: %v\n", err)
		return setup.ExitFailed
	}
	if *checkInstall {
		if refusal := setup.InstallRefusal(homes, *gatewayURL, *version); refusal != "" {
			_, _ = fmt.Fprintf(stderr, "uffici: %s\n", refusal)
			return setup.ExitConfig
		}
		return setup.ExitOK
	}
	for _, line := range setup.ProfileLines(homes, setup.ExecRunner{}, runtime.GOOS) {
		_, _ = fmt.Fprintln(stdout, line)
	}
	for _, line := range setup.MachineNotice(homes) {
		_, _ = fmt.Fprintln(stdout, line)
	}
	return setup.ExitOK
}

// flagSet reports whether the command line named the flag.
func flagSet(flags *flag.FlagSet, name string) bool {
	set := false
	flags.Visit(func(f *flag.Flag) { set = set || f.Name == name })
	return set
}

// printDocumentedFlags is a command's help without the flags it keeps out of
// it: a flag with no usage text is for the program itself or for testing.
func printDocumentedFlags(flags *flag.FlagSet, out io.Writer) {
	shown := flag.NewFlagSet(flags.Name(), flag.ContinueOnError)
	shown.SetOutput(out)
	flags.VisitAll(func(f *flag.Flag) {
		if f.Usage != "" {
			shown.Var(f.Value, f.Name, f.Usage)
			// Var takes the PARSED value as the default; a given --pairing-code would
			// print. Each flag keeps its own default.
			shown.Lookup(f.Name).DefValue = f.DefValue
		}
	})
	_, _ = fmt.Fprintf(out, "Usage of %s:\n", flags.Name())
	shown.PrintDefaults()
}
