// Command scripted stands in, in the companion's tests, for a plugin and for
// the tools a plugin's manifest requires (#3254): no real harness, no network
// registry, no credential. What it does is chosen by its arguments and by
// files beside it, never by its environment — the environment is what the
// tests examine.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	ws "github.com/coder/websocket"
	"golang.org/x/sys/unix"
)

func main() {
	args := os.Args[1:]
	// As a required tool: `<tool> <versionArgv…>` prints the version written
	// beside it, unless it needs a file in $HOME that is not there.
	if len(args) > 0 && args[0] == "--version" {
		self := os.Args[0]
		if _, err := os.Stat(self + ".dumpenv"); err == nil {
			dumpEnv(self + ".env")
		}
		if _, err := os.Stat(self + ".needs-rc"); err == nil {
			if _, err := os.Stat(filepath.Join(os.Getenv("HOME"), ".toolrc")); err != nil {
				fmt.Fprintln(os.Stderr, "no configuration in your home")
				os.Exit(3)
			}
		}
		raw, err := os.ReadFile(self + ".version")
		if err != nil {
			os.Exit(4)
		}
		fmt.Printf("tool version %s\n", strings.TrimSpace(string(raw)))
		return
	}
	if len(args) == 0 {
		os.Exit(2)
	}
	switch args[0] {
	case "dumpenv":
		dumpEnv(args[1])
		fmt.Println("step stdout: token=ghp_0123456789abcdefghijklmnopqrstuvwxyz") // a fake, credential-shaped line — secret-scan: allow gitleaks:allow
		fmt.Fprintln(os.Stderr, "step stderr line")
		if len(args) > 2 {
			code, _ := strconv.Atoi(args[2])
			os.Exit(code)
		}
	case "ttycheck":
		// Which of standard input, output and error are a terminal, written to
		// the named file: a step "attached to a pseudo-terminal" says so here.
		var got []string
		for _, f := range []*os.File{os.Stdin, os.Stdout, os.Stderr} {
			_, err := unix.IoctlGetWinsize(int(f.Fd()), unix.TIOCGWINSZ)
			got = append(got, strconv.FormatBool(err == nil))
		}
		_ = os.WriteFile(args[1], []byte(strings.Join(got, ",")), 0o600)
		fmt.Println("step on the terminal")
	case "exit":
		fmt.Println("step output marker")
		code, _ := strconv.Atoi(args[1])
		os.Exit(code)
	case "sleepgroup":
		sleepGroup(args[1])
	case "sleepchild":
		time.Sleep(time.Hour)
	case "hash":
		sum := fileHash(args[1])
		must(os.WriteFile(args[2], []byte(sum), 0o600))
		fmt.Println("hashed the program")
	case "plugin":
		plugin()
	default:
		os.Exit(2)
	}
}

func must(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(5)
	}
}

func dumpEnv(path string) {
	env := os.Environ()
	slices.Sort(env)
	must(os.WriteFile(path, []byte(strings.Join(env, "\n")+"\n"), 0o600))
}

func fileHash(path string) string {
	raw, err := os.ReadFile(path)
	must(err)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// sleepGroup starts a grandchild in the step's own process group, writes both pids
// and sleeps: what a stop must reach.
func sleepGroup(pidFile string) {
	child := exec.Command(os.Args[0], "sleepchild")
	must(child.Start())
	must(os.WriteFile(pidFile, []byte(fmt.Sprintf("%d %d", os.Getpid(), child.Process.Pid)), 0o600))
	time.Sleep(time.Hour)
}

// behaviour is the plugin's script, read from behave.json in its directory.
type behaviour struct {
	// Hello is whether it connects and says hello.
	Hello bool `json:"hello"`
	// CheckHash refuses to start when the hash file differs from the program.
	CheckHash string `json:"checkHash"`
	// Stderr lines are written before anything else.
	Stderr []string `json:"stderr"`
	// Logs are pushed by logs.push after the hello.
	Logs []map[string]any `json:"logs"`
	// Grandchild writes the pid of a child it starts in its own group.
	Grandchild string `json:"grandchild"`
	// EnvFile receives the environment.
	EnvFile string `json:"envFile"`
	// ExitAfterMs ends the process after that long, with ExitCode.
	ExitAfterMs int `json:"exitAfterMs"`
	ExitCode    int `json:"exitCode"`
	// StartsFile is appended a line at every start.
	StartsFile string `json:"startsFile"`
}

func plugin() {
	var b behaviour
	raw, err := os.ReadFile("behave.json")
	must(err)
	must(json.Unmarshal(raw, &b))
	if b.StartsFile != "" {
		f, err := os.OpenFile(b.StartsFile, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		must(err)
		_, _ = fmt.Fprintf(f, "%d\n", os.Getpid())
		_ = f.Close()
	}
	if b.EnvFile != "" {
		dumpEnv(b.EnvFile)
	}
	for _, line := range b.Stderr {
		fmt.Fprintln(os.Stderr, line)
	}
	if b.CheckHash != "" {
		want, err := os.ReadFile(b.CheckHash)
		if err != nil || strings.TrimSpace(string(want)) != fileHash(os.Args[0]) {
			fmt.Fprintln(os.Stderr, "this program is not the one installed")
			os.Exit(7)
		}
	}
	if b.Grandchild != "" {
		child := exec.Command(os.Args[0], "sleepchild")
		must(child.Start())
		must(os.WriteFile(b.Grandchild, []byte(strconv.Itoa(child.Process.Pid)), 0o600))
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	defer stop()
	if b.ExitAfterMs > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(b.ExitAfterMs)*time.Millisecond)
		defer cancel()
	}
	if b.Hello {
		go connect(ctx, b)
	}
	<-ctx.Done()
	if b.ExitAfterMs > 0 {
		os.Exit(b.ExitCode)
	}
}

func connect(ctx context.Context, b behaviour) {
	token, err := os.ReadFile(os.Getenv("UFFICI_WIRE_TOKEN_FILE"))
	if err != nil {
		fmt.Fprintln(os.Stderr, "no token file")
		return
	}
	socket := os.Getenv("UFFICI_WIRE_SOCKET")
	client := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socket)
		},
	}}
	for ctx.Err() == nil {
		if attach(ctx, client, strings.TrimSpace(string(token)), b) {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func attach(ctx context.Context, client *http.Client, token string, b behaviour) bool {
	conn, _, err := ws.Dial(ctx, "ws://companion/v1/ring", &ws.DialOptions{HTTPClient: client})
	if err != nil {
		return false
	}
	write := func(frame map[string]any) {
		raw, _ := json.Marshal(frame)
		_ = conn.Write(ctx, ws.MessageText, raw)
	}
	write(map[string]any{
		"v": 1, "type": "hello", "harness": "example", "harnessVersion": "1.0.0",
		"pluginVersion": "0.1.0", "token": token, "contextBudgetTokens": 48000,
	})
	_, answer, err := conn.Read(ctx)
	if err != nil {
		return false
	}
	var frame map[string]any
	if json.Unmarshal(answer, &frame) != nil || frame["type"] != "hello" {
		return false
	}
	write(map[string]any{"v": 1, "type": "ready", "harnessVersion": "1.0.0"})
	if len(b.Logs) > 0 {
		write(map[string]any{
			"v": 1, "type": "call", "callId": "logs-1", "op": "logs.push", "deadlineMs": 10000,
			"payload": map[string]any{"entries": b.Logs},
		})
	}
	for {
		if _, _, err := conn.Read(ctx); err != nil {
			return true
		}
	}
}
