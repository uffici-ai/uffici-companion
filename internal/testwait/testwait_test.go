package testwait

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// seconds is a literal number of seconds, `N * time.Second`.
const seconds = `\d+\s*\*\s*time\.Second`

// literalWaits are the shapes of a wait, or a ceiling on a timing, bounded by
// literal seconds. Matched over the whole file, so a call split across lines is
// still one call. Each must be Eventually; a quiet window stays in milliseconds.
var literalWaits = []*regexp.Regexp{
	// A channel wait for something that must arrive.
	regexp.MustCompile(`time\.After\(\s*` + seconds + `\s*\)`),
	// An operation's context, its arguments possibly over several lines.
	regexp.MustCompile(`context\.WithTimeout\([^;{]*?,\s*` + seconds + `\s*,?\s*\)`),
	// A polling loop's deadline.
	regexp.MustCompile(`deadline\s*:?=\s*time\.Now\(\)\.Add\(\s*` + seconds + `\s*\)`),
	// An option that waits: AwaitCompanion, PendingWait, HelloWait….
	regexp.MustCompile(`\b\w*(?:Wait|Await\w*)\s*:\s*` + seconds + `\b`),
	// A helper that waits, by its name — a function, never a method (b.next).
	regexp.MustCompile(`(?:^|[^.\w])(?:next|wait\w*|await\w*|receive\w*|expect\w*)\([^;{]*?,\s*` + seconds + `\s*\)`),
	// The ceiling on how long something took.
	regexp.MustCompile(`(?:elapsed|waited|took|time\.Since\([^)]*\))\s*>\s*[^\n{]*?` + seconds),
}

// offenders lists every literal wait in a file's text, by line.
func offenders(text string) []int {
	var lines []int
	for _, pattern := range literalWaits {
		for _, at := range pattern.FindAllStringIndex(text, -1) {
			lines = append(lines, 1+strings.Count(text[:at[0]], "\n"))
		}
	}
	return lines
}

// 🔴 A release's Check runs on a shared, loaded runner; a wait of a few
// seconds that a laptop never meets expires there and leaves a tagged release
// with no files (0.26.0-dev.452).
func TestEveryWaitForSomethingThatMustHappenIsEventually(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	read := 0
	var found []string
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && (d.Name() == "testdata" || strings.HasPrefix(d.Name(), ".")) && path != root {
			return filepath.SkipDir
		}
		if d.IsDir() || !strings.HasSuffix(path, "_test.go") {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		read++
		lines := strings.Split(string(raw), "\n")
		for _, n := range offenders(string(raw)) {
			rel, _ := filepath.Rel(root, path)
			found = append(found, rel+":"+strconv.Itoa(n)+": "+strings.TrimSpace(lines[n-1]))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// A path move would empty the walk and leave the guard green.
	if read < 100 {
		t.Fatalf("read %d test files; the walk lost the module", read)
	}
	for _, o := range found {
		t.Errorf("a wait bounded by literal seconds — use testwait.Eventually: %s", o)
	}
}

func TestTheGuardCatchesEachShape(t *testing.T) {
	// Split, so this file's own lines are not offenders.
	sec := "time." + "Second"
	for _, text := range []string{
		"case <-time.After(5 * " + sec + "):",
		"ctx, cancel := context.WithTimeout(context.Background(), 2*" + sec + ")",
		"ctx, cancel := context.WithTimeout(\n\tcontext.Background(),\n\t2*" + sec + ",\n)",
		"deadline := time.Now().Add(10 * " + sec + ")",
		"DoctorOptions{AwaitCompanion: 10 * " + sec + "}",
		"PendingWait: 5 * " + sec + ",",
		`frame := next("refresh", 5*` + sec + ")",
		"if elapsed := time.Since(started); elapsed > ProbeGrace+2*" + sec + " {",
		"if time.Since(start) > 10*" + sec + " {",
	} {
		if len(offenders(text)) == 0 {
			t.Errorf("not caught: %q", text)
		}
	}
	for _, text := range []string{
		"case <-time.After(50 * time.Millisecond):",
		"case <-time.After(Eventually):",
		"Deadline: time.Now().Add(5 * time.Minute).UTC(),",
		"clock = clock.Add(2 * " + sec + ")",
		"StopGrace: 2 * " + sec + ",",
		"if d := b.next(endTransient, 90*" + sec + "); d != 90*" + sec + " {",
	} {
		if n := offenders(text); len(n) != 0 {
			t.Errorf("caught by mistake: %q", text)
		}
	}
}
