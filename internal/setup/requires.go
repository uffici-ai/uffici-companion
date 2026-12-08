package setup

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// RecordedTool is a `requires` tool as setup found it (#3254 requirement 9):
// the path AS FOUND on the person's search path, never resolved through links,
// so a shim a package manager repoints keeps working.
type RecordedTool struct {
	Tool    string `json:"tool"`
	Path    string `json:"path"`
	Version string `json:"version"`
}

// dottedNumber is the first dotted number a version probe prints.
var dottedNumber = regexp.MustCompile(`[0-9]+(\.[0-9]+)+`)

// probeFacts is what a version probe needs beside the tool.
type probeFacts struct {
	PassEnv []string
	Env     func(string) string
	GOOS    string
}

// resolveRequires looks every tool up on the person's search path, checks its
// permissions and probes its version, in manifest order — before anything is
// written and before pairing.
func resolveRequires(ctx context.Context, reqs []Requirement, lookPath func(string) (string, error), facts probeFacts) ([]RecordedTool, error) {
	var found []RecordedTool
	for _, req := range reqs {
		path, err := lookPath(req.Tool)
		if err != nil {
			return nil, fmt.Errorf("%s is not on your PATH — the plugin needs %s %s or newer installed first", req.Tool, req.Tool, req.MinVersion)
		}
		if !filepath.IsAbs(path) {
			if path, err = filepath.Abs(path); err != nil {
				return nil, err
			}
		}
		tool := RecordedTool{Tool: req.Tool, Path: path}
		version, err := checkTool(ctx, tool, req, append(found, tool), facts)
		if err != nil {
			return nil, err
		}
		tool.Version = version
		found = append(found, tool)
	}
	return found, nil
}

// checkRecordedTools re-checks recorded tools against a manifest's `requires`:
// present, permissions, version (#3254 requirement 9). Nothing is looked up
// again; a tool the manifest requires that was never recorded is a refusal too.
func checkRecordedTools(ctx context.Context, recorded []RecordedTool, reqs []Requirement, facts probeFacts) ([]RecordedTool, error) {
	byTool := map[string]RecordedTool{}
	for _, tool := range recorded {
		byTool[tool.Tool] = tool
	}
	var checked []RecordedTool
	for _, req := range reqs {
		tool, ok := byTool[req.Tool]
		if !ok {
			return nil, fmt.Errorf("the plugin needs %s, which setup did not record — run uffici setup again", req.Tool)
		}
		version, err := checkTool(ctx, tool, req, append(checked, tool), facts)
		if err != nil {
			return nil, fmt.Errorf("%w — run uffici setup again", err)
		}
		tool.Version = version
		checked = append(checked, tool)
	}
	return checked, nil
}

// checkTool checks one tool's file and directory permissions and probes its
// version under the steps' environment, never the person's own.
func checkTool(ctx context.Context, tool RecordedTool, req Requirement, pathSoFar []RecordedTool, facts probeFacts) (string, error) {
	if _, err := os.Lstat(tool.Path); err != nil {
		return "", fmt.Errorf("%s is gone from %s", tool.Tool, tool.Path)
	}
	if err := toolPermissions(tool); err != nil {
		return "", err
	}
	home, err := os.MkdirTemp("", "uffici-probe-")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(home) }()
	env := StepEnv(StepProbe, StepFacts{Tools: pathSoFar, PassEnv: facts.PassEnv, Env: facts.Env, GOOS: facts.GOOS, TempHome: home})
	var output bytes.Buffer
	code, err := runStepProcess(ctx, stepRun{
		Argv: append([]string{tool.Path}, req.VersionArgv...), Dir: home, Env: env,
		Bound: bounds.probe, Out: &limitedBuffer{buf: &output, max: 64 << 10},
	})
	if err != nil || code != 0 {
		return "", fmt.Errorf("%s did not answer its version check (%s) in the environment the plugin's steps get — the plugin needs %s %s or newer, runnable without your shell's set-up", tool.Tool, strings.Join(append([]string{tool.Tool}, req.VersionArgv...), " "), tool.Tool, req.MinVersion)
	}
	version := dottedNumber.FindString(output.String())
	if version == "" {
		return "", fmt.Errorf("%s printed no version — the plugin needs %s %s or newer", tool.Tool, tool.Tool, req.MinVersion)
	}
	if compareDotted(version, req.MinVersion) < 0 {
		return "", fmt.Errorf("%s is %s; the plugin needs %s %s or newer", tool.Tool, version, tool.Tool, req.MinVersion)
	}
	return version, nil
}

// toolPermissions refuses a tool whose real file, or that file's directory, is
// writable by group or others: anyone who can replace it runs as this person.
func toolPermissions(tool RecordedTool) error {
	resolved, err := filepath.EvalSymlinks(tool.Path)
	if err != nil {
		return fmt.Errorf("%s at %s cannot be resolved", tool.Tool, tool.Path)
	}
	for _, path := range []string{resolved, filepath.Dir(resolved)} {
		info, err := os.Stat(path)
		if err != nil {
			return fmt.Errorf("%s at %s cannot be checked", tool.Tool, path)
		}
		if info.Mode().Perm()&0o022 != 0 {
			return fmt.Errorf("%s resolves to %s, and %s is writable by other users — refusing to run it", tool.Tool, resolved, path)
		}
	}
	return nil
}

// compareDotted compares two dotted numbers segment by segment, a missing
// segment counting as zero.
func compareDotted(a, b string) int {
	as, bs := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < max(len(as), len(bs)); i++ {
		var x, y int
		if i < len(as) {
			x, _ = strconv.Atoi(as[i])
		}
		if i < len(bs) {
			y, _ = strconv.Atoi(bs[i])
		}
		switch {
		case x < y:
			return -1
		case x > y:
			return 1
		}
	}
	return 0
}

// limitedBuffer keeps at most max bytes and drops the rest.
type limitedBuffer struct {
	buf *bytes.Buffer
	max int
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if room := l.max - l.buf.Len(); room > 0 {
		l.buf.Write(p[:min(room, len(p))])
	}
	return len(p), nil
}
