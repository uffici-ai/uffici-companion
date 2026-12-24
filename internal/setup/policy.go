package setup

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/uffici-ai/uffici-companion/internal/created"
)

// PolicyFile is the machine owner's local policy, inside the companion's home
// (#3687): what the agent's page in Uffici may set on this machine. Setup
// writes it from the answers given at the terminal and never again; the plugin
// reads it and refuses a setting above it.
const PolicyFile = "policy.json"

// policyVersion is the file's one version.
const policyVersion = 1

// cappedGroup is the settings group a policy caps: the settings that widen what
// a harness may do on the machine.
const cappedGroup = "advanced"

// policyTries is how often a folder question is asked before setup gives up.
const policyTries = 3

// LocalPolicy is the file: per setting key, its cap.
type LocalPolicy struct {
	Version  int                  `json:"version"`
	Settings map[string]PolicyCap `json:"settings"`
}

// PolicyCap is one setting's cap, exactly one of the two: the enum values
// allowed beside the default, or the folders a path list's entries sit under.
type PolicyCap struct {
	Allow *[]string `json:"allow,omitempty"`
	Under *[]string `json:"under,omitempty"`
}

// errNoAnswer is a policy question nobody answered.
var errNoAnswer = errors.New("this machine's limits need an answer and this run has no terminal to ask on — re-run from a terminal, or with --yes to set none")

// decidePolicy asks, before anything is paired, what the agent's page may set
// on this machine. It answers nil when there is nothing to write: no setting to
// cap, a policy already there (the owner's, never replaced), --yes, or a dry run.
func decidePolicy(opts Options, settings []Setting, say func(string, ...any)) (*LocalPolicy, error) {
	var capped []Setting
	for _, s := range settings {
		if s.Group == cappedGroup {
			capped = append(capped, s)
		}
	}
	if len(capped) == 0 {
		return nil, nil
	}
	path := filepath.Join(opts.CompanionHome, PolicyFile)
	switch _, err := os.Lstat(path); {
	case err == nil:
		say("keeping this machine's local policy, %s", path)
		return nil, nil
	case !errors.Is(err, os.ErrNotExist):
		return nil, fmt.Errorf("reading this machine's local policy: %w", err)
	case opts.AssumeYes:
		say("no local policy set (--yes): the agent's page decides every setting on this machine; %s would cap them", path)
		return nil, nil
	case opts.DryRun:
		say("would ask what the agent's page may set on this machine, and write the answers to %s", path)
		return nil, nil
	case opts.Ask == nil:
		return nil, errNoAnswer
	}
	say("People who manage this agent can change its settings from Uffici. Choose the most they may set on this machine; Enter keeps the default. The agent's help page in Uffici explains each setting. The answers are written to %s, which only you can change.", path)
	policy := &LocalPolicy{Version: policyVersion, Settings: map[string]PolicyCap{}}
	for _, s := range capped {
		limit, err := askCap(opts, s, say)
		if err != nil {
			return nil, err
		}
		policy.Settings[s.Key] = limit
	}
	return policy, nil
}

// askCap asks for one setting's cap. Only a plain yes, or folders typed out,
// allows more than the default.
func askCap(opts Options, s Setting, say func(string, ...any)) (PolicyCap, error) {
	if s.Type == "pathList" {
		for range policyTries {
			line, ok := opts.Ask(fmt.Sprintf("Folders %s may be set inside, separated by commas (Enter for none): ", s.Key))
			if !ok {
				return PolicyCap{}, errNoAnswer
			}
			folders, err := policyFolders(line, opts.UserHome)
			if err == nil {
				return PolicyCap{Under: &folders}, nil
			}
			say("%v", err)
		}
		return PolicyCap{}, fmt.Errorf("no usable folders for %s after %d tries; nothing was installed and no pairing code was used", s.Key, policyTries)
	}
	others := []string{}
	for _, value := range s.Values {
		if value != s.Default {
			others = append(others, value)
		}
	}
	if len(others) == 0 {
		return PolicyCap{Allow: &others}, nil
	}
	line, ok := opts.Ask(fmt.Sprintf("Allow %s to be set to %s? The default is %v. [y/N] ", s.Key, strings.Join(others, " or "), s.Default))
	if !ok {
		return PolicyCap{}, errNoAnswer
	}
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes":
	default:
		others = []string{}
	}
	return PolicyCap{Allow: &others}, nil
}

// policyFolders reads the typed list: each an absolute path, or one under `~/`.
func policyFolders(line, userHome string) ([]string, error) {
	folders := []string{}
	for _, part := range strings.Split(line, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if rest, ok := strings.CutPrefix(part, "~/"); ok {
			part = filepath.Join(userHome, rest)
		}
		if !filepath.IsAbs(part) {
			return nil, fmt.Errorf("%q is not a full path: start it with / or ~/", part)
		}
		folders = append(folders, filepath.Clean(part))
	}
	return folders, nil
}

// writePolicy stores the policy, private to the user. It never replaces one.
func writePolicy(companionHome string, policy LocalPolicy) error {
	raw, err := json.MarshalIndent(policy, "", "  ")
	if err != nil {
		return err
	}
	if err := created.MkdirAll(companionHome, 0o700, companionHome); err != nil {
		return err
	}
	path := filepath.Join(companionHome, PolicyFile)
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	return finishPolicy(file, path, append(raw, '\n'))
}

// finishPolicy writes the file writePolicy created. One left half written would
// be kept as the owner's by every later setup, so a failure removes it.
func finishPolicy(file io.WriteCloser, path string, raw []byte) error {
	_, err := file.Write(raw)
	if err = errors.Join(err, file.Close()); err != nil {
		return errors.Join(err, os.Remove(path))
	}
	return nil
}
