package setup

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/uffici-ai/uffici-companion/internal/created"
)

// RecordFile is what `uffici setup` remembers about the machine, inside
// `$UFFICI_HOME`, so `uffici upgrade` needs no flags (#2250).
const RecordFile = "setup.json"

// Record is the machine's setup, as the last successful `uffici setup` left it.
//
// 🔴 Never a key, a pairing code or a token: it is read by a command that
// prints what it found, and it outlives the run that wrote it.
type Record struct {
	// ManifestVersion 2 selects a plugin that is its own process (#3254
	// requirement 17), read BEFORE Harness; absent is version 1, as before.
	ManifestVersion int `json:"manifestVersion,omitempty"`
	// Harness is the kind whose plugin was installed; empty when none was.
	Harness string `json:"harness"`
	// HarnessHome is the resolved harness home the plugin went into.
	HarnessHome string `json:"harnessHome,omitempty"`
	// PluginDir is the plugin's directory under HarnessHome, from its manifest.
	PluginDir string `json:"pluginDir,omitempty"`
	// GatewayURL is the agents host the service was installed against.
	GatewayURL string `json:"gatewayUrl,omitempty"`
	// Service reports whether setup installed the companion as a service.
	Service bool `json:"service"`
	// LogShipping and HarnessLogLevel are the machine's log settings as the
	// service was written with them — what a re-run without the flags keeps.
	LogShipping     string `json:"logShipping,omitempty"`
	HarnessLogLevel string `json:"harnessLogLevel,omitempty"`
	// PluginOptions are the plugin options the last setup was given, normalized
	// (ParsePluginOptions): what a re-run, an upgrade and a downgrade keep.
	PluginOptions string `json:"pluginOptions,omitempty"`
	// Workspace is the workspace the plugin's manifest named, resolved inside
	// HarnessHome (#2673): the daemon's default when UFFICI_WORKSPACE is unset.
	// Empty when the manifest names none.
	Workspace string `json:"workspace,omitempty"`

	// The version 2 plugin (#3254 requirement 17); none of these is written
	// for version 1.
	Plugin                  string `json:"plugin,omitempty"`
	PluginVersion           string `json:"pluginVersion,omitempty"`
	PluginSource            string `json:"pluginSource,omitempty"`
	PluginPath              string `json:"pluginPath,omitempty"`
	PreviousPluginPath      string `json:"previousPluginPath,omitempty"`
	PreviousPluginVersion   string `json:"previousPluginVersion,omitempty"`
	RolledBackPluginVersion string `json:"rolledBackPluginVersion,omitempty"`
	PendingUpgrade          bool   `json:"pendingUpgrade,omitempty"`
	// PluginHelloAt is when the surface accepted the hello that confirmed the
	// pending upgrade (#3531 review): the ready wait counts only a status made
	// since then, never one the outgoing plugin left.
	PluginHelloAt     time.Time      `json:"pluginHelloAt,omitzero"`
	DataDir           string         `json:"dataDir,omitempty"`
	InstanceHome      string         `json:"instanceHome,omitempty"`
	Requires          []RecordedTool `json:"requires,omitempty"`
	RunStep           *PluginStep    `json:"runStep,omitempty"`
	SignInStep        *PluginStep    `json:"signInStep,omitempty"`
	DoctorStep        *PluginStep    `json:"doctorStep,omitempty"`
	UninstallStep     *PluginStep    `json:"uninstallStep,omitempty"`
	SignInCommandHint []string       `json:"signInCommandHint,omitempty"`
	RefuseHomeUnder   []string       `json:"refuseHomeUnder,omitempty"`
	NoticeConfirmed   string         `json:"noticeConfirmed,omitempty"`
	// PluginFacts is present on a version 2 record only, so its two keys are
	// written there — `denyRoots` as `[]` when the manifest has none — and
	// never on a version 1 record.
	*PluginFacts
}

// PluginFacts are what a version 2 manifest states that later issues read
// (#3426, #3431): recorded as declared, read by nothing here.
type PluginFacts struct {
	ConfinesCommands bool     `json:"confinesCommands"`
	DenyRoots        []string `json:"denyRoots"`
}

// IsPluginProcess reports whether the record holds a version 2 plugin.
func (r Record) IsPluginProcess() bool { return r.ManifestVersion == 2 }

// HarnessName is what a harness may be called: it becomes a repository name.
var HarnessName = regexp.MustCompile(`^[a-z][a-z0-9-]{1,31}$`)

// ErrNoRecord is ReadRecord's answer for a machine set up before the record
// existed, or never set up.
var ErrNoRecord = errors.New("no setup record")

// WriteRecord stores the record, private to the user.
func WriteRecord(companionHome string, record Record) error {
	raw, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return err
	}
	if err := created.MkdirAll(companionHome, 0o700, companionHome); err != nil {
		return err
	}
	path := filepath.Join(companionHome, RecordFile)
	if err := os.WriteFile(path, append(raw, '\n'), 0o600); err != nil {
		return err
	}
	// WriteFile keeps an existing file's mode; the record is private either way.
	return os.Chmod(path, 0o600)
}

// ReadRecord reads the record, or ErrNoRecord when there is none.
func ReadRecord(companionHome string) (Record, error) {
	raw, err := os.ReadFile(filepath.Join(companionHome, RecordFile))
	if errors.Is(err, os.ErrNotExist) {
		return Record{}, ErrNoRecord
	}
	if err != nil {
		return Record{}, err
	}
	var record Record
	if err := json.Unmarshal(raw, &record); err != nil {
		return Record{}, fmt.Errorf("%s is not a setup record: %w", RecordFile, err)
	}
	// Setup's own rules, again: the harness names a repository, and the home is
	// where the plugin directory is replaced.
	if record.Harness != "" && !HarnessName.MatchString(record.Harness) {
		return Record{}, fmt.Errorf("%s names the harness %q, which is not a harness name", RecordFile, record.Harness)
	}
	if record.HarnessHome != "" && !filepath.IsAbs(record.HarnessHome) {
		return Record{}, fmt.Errorf("%s names a harness home that is not an absolute path", RecordFile)
	}
	if record.Workspace != "" && !filepath.IsAbs(record.Workspace) {
		return Record{}, fmt.Errorf("%s names a workspace that is not an absolute path", RecordFile)
	}
	if record.ManifestVersion != 0 && record.ManifestVersion != 2 {
		return Record{}, fmt.Errorf("%s has manifestVersion %d, which this companion does not know — update the companion", RecordFile, record.ManifestVersion)
	}
	if record.IsPluginProcess() {
		if !HarnessName.MatchString(record.Plugin) || record.Harness == "" {
			return Record{}, fmt.Errorf("%s names no plugin and kind", RecordFile)
		}
		for _, path := range []string{record.PluginPath, record.DataDir, record.InstanceHome} {
			if !filepath.IsAbs(path) {
				return Record{}, fmt.Errorf("%s names a plugin directory that is not an absolute path", RecordFile)
			}
		}
		if record.PluginSource != PluginSourceRelease && record.PluginSource != PluginSourceDir {
			return Record{}, fmt.Errorf("%s names the plugin source %q", RecordFile, record.PluginSource)
		}
		if record.RunStep == nil || len(record.RunStep.Command) == 0 {
			return Record{}, fmt.Errorf("%s holds no run step for its plugin", RecordFile)
		}
	}
	return record, nil
}
