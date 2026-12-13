package created

import (
	"os"
	"path/filepath"
	"testing"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// MkdirAll marks what it created inside the home and the target, never a
// parent it created outside the home, and never a directory that existed.
func TestMkdirAllMarksWhatItCreated(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "home")
	must(t, MkdirAll(filepath.Join(home, "plugins", "p", "1"), 0o700, home))
	for _, dir := range []string{home, filepath.Join(home, "plugins"), filepath.Join(home, "plugins", "p", "1")} {
		if !Names(dir, home) {
			t.Fatalf("%s is not marked", dir)
		}
	}
	info, err := os.Stat(filepath.Join(home, Marker))
	must(t, err)
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("the marker's mode is %v", info.Mode().Perm())
	}
	outside := filepath.Join(base, "a", "b", "workspace")
	must(t, MkdirAll(outside, 0o700, home))
	if Names(filepath.Join(base, "a"), home) || !Names(outside, home) {
		t.Fatal("a parent outside the home was marked, or the target was not")
	}
	existing := filepath.Join(base, "mine")
	must(t, os.MkdirAll(existing, 0o700))
	must(t, MkdirAll(existing, 0o700, home))
	if Names(existing, home) {
		t.Fatal("a directory that existed was marked")
	}
	must(t, MkdirAll(filepath.Join(base, "nohome"), 0o700, ""))
	if _, err := os.Lstat(filepath.Join(base, "nohome", Marker)); err == nil {
		t.Fatal("an empty home marked a directory")
	}
	if Names(filepath.Join(home, "plugins"), filepath.Join(base, "another")) {
		t.Fatal("a marker named another home")
	}
}

// 🔴 Backfill marks only an empty directory or one holding the companion's own
// names — never a person's file, another home's marker or a link.
func TestBackfillIsOnlyForWhatIsCertain(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "home")
	must(t, os.MkdirAll(home, 0o700))
	own := func(name string) bool { return name == "conversations" || name == Marker }

	empty := filepath.Join(base, "empty")
	must(t, os.MkdirAll(empty, 0o700))
	ours := filepath.Join(base, "ours")
	must(t, os.MkdirAll(filepath.Join(ours, "conversations"), 0o700))
	person := filepath.Join(base, "person")
	must(t, os.MkdirAll(filepath.Join(person, "conversations"), 0o700))
	must(t, os.WriteFile(filepath.Join(person, "plan.md"), []byte("x"), 0o600))
	other := filepath.Join(base, "other")
	must(t, os.MkdirAll(other, 0o700))
	must(t, Mark(other, filepath.Join(base, "another")))
	link := filepath.Join(base, "link")
	must(t, os.Symlink(empty, link))

	for dir, want := range map[string]bool{empty: true, ours: true, person: false, other: false, link: false, filepath.Join(base, "absent"): false} {
		if got := Backfill(dir, home, own); got != want {
			t.Errorf("%s: backfilled %v, want %v", filepath.Base(dir), got, want)
		}
	}
	if !Backfill(empty, home, own) {
		t.Fatal("a marked directory reads unmarked")
	}
	if _, err := os.Lstat(filepath.Join(empty, Marker)); err != nil {
		t.Fatal("the link's target was not the one marked")
	}
	if Names(link, home) {
		t.Fatal("a link reads as marked")
	}
	// An oversized marker is no marker.
	big := filepath.Join(base, "big")
	must(t, os.MkdirAll(big, 0o700))
	must(t, os.WriteFile(filepath.Join(big, Marker), make([]byte, maxMarkerBytes+1), 0o600))
	if Names(big, home) {
		t.Fatal("an oversized marker was read")
	}
}

func TestHomeIDOfAnAbsentHome(t *testing.T) {
	absent := filepath.Join(t.TempDir(), "absent")
	if HomeID(absent) != absent {
		t.Fatalf("HomeID = %q", HomeID(absent))
	}
	if err := Mark(filepath.Join(absent, "x"), absent); err == nil {
		t.Fatal("a marker was written into a missing directory")
	}
}
