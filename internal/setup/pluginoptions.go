package setup

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// PluginOptionsNone is the value that clears the recorded plugin options.
const PluginOptionsNone = "none"

// pluginOptionWord is one plugin option: a short lower-case word the plugin
// defines. The companion never interprets one; it records and passes it on.
var pluginOptionWord = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)

// maxPluginOptions bounds how many words one machine records.
const maxPluginOptions = 8

// ParsePluginOptions normalizes a --plugin-option value: comma-separated
// words, sorted and without repeats. PluginOptionsNone is the empty set.
func ParsePluginOptions(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == PluginOptionsNone {
		return "", nil
	}
	var words []string
	for _, word := range strings.Split(value, ",") {
		word = strings.TrimSpace(word)
		if word == PluginOptionsNone {
			return "", fmt.Errorf("--plugin-option takes %s alone, never in a list", PluginOptionsNone)
		}
		if !pluginOptionWord.MatchString(word) {
			return "", fmt.Errorf("--plugin-option takes comma-separated lower-case words (or %s), and %q is not one", PluginOptionsNone, word)
		}
		if !slices.Contains(words, word) {
			words = append(words, word)
		}
	}
	if len(words) > maxPluginOptions {
		return "", fmt.Errorf("--plugin-option takes at most %d words", maxPluginOptions)
	}
	slices.Sort(words)
	return strings.Join(words, ","), nil
}

// RerunPluginOptions is what a setup of home records: the recorded options
// unless the flag was given, in which case its parsed value (empty for none)
// replaces them. The flag without --plugin is refused on a home whose record
// holds a plugin: setup without --plugin writes a record with none, so the
// machine would lose its plugin, not just the option.
func RerunPluginOptions(home string, given bool, parsed string, pluginGiven bool) (string, error) {
	recorded := ""
	previous, err := ReadRecord(home)
	if err == nil {
		recorded = previous.PluginOptions
	}
	if given && !pluginGiven && err == nil && previous.IsPluginProcess() {
		return "", fmt.Errorf("--plugin-option changes this machine's plugin setup: run the uffici setup command this machine was set up with again (its --plugin, --harness, --plugin-version and --home), adding --plugin-option")
	}
	return KeptPluginOptions(recorded, given, parsed), nil
}

// KeptPluginOptions is what a setup records: the recorded options unless the
// flag was given, in which case its parsed value (empty for none) replaces them.
func KeptPluginOptions(recorded string, given bool, parsed string) string {
	if given {
		return parsed
	}
	return recorded
}
