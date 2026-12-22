package app

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// The hello names the companion's own folder when it lies in the person's home
// (#3673), so a sandbox write folder can never cover the program.
func TestProgramDenyRootsNamesAProgramInTheHome(t *testing.T) {
	home := t.TempDir()
	bin := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	program := filepath.Join(bin, "uffici")
	if err := os.WriteFile(program, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	realBin, _ := filepath.EvalSymlinks(bin)
	got := programDenyRoots(func() (string, error) { return program, nil }, func() (string, error) { return home, nil })
	if len(got) != 1 || got[0] != realBin {
		t.Fatalf("programDenyRoots = %v, want [%s]", got, realBin)
	}
}

func TestProgramDenyRootsNamesNothingOutsideTheHomeOrWhenUnknown(t *testing.T) {
	home := t.TempDir()
	elsewhere := filepath.Join(t.TempDir(), "uffici")
	userHome := func() (string, error) { return home, nil }
	if got := programDenyRoots(func() (string, error) { return elsewhere, nil }, userHome); got != nil {
		t.Fatalf("a program outside the home named %v", got)
	}
	if got := programDenyRoots(func() (string, error) { return "", errors.New("no") }, userHome); got != nil {
		t.Fatalf("an unknown program named %v", got)
	}
}
