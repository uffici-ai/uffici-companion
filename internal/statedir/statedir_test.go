package statedir

import (
	"os"
	"path/filepath"
	"testing"
)

func TestWriteReadRemove(t *testing.T) {
	home := t.TempDir()
	dir := Path(home)
	if dir != filepath.Join(home, "state") {
		t.Fatalf("Path %s", dir)
	}
	if _, ok, err := ReadFile(dir, "x.json"); ok || err != nil {
		t.Fatalf("absent read %v %v", ok, err)
	}
	if err := WriteFile(dir, "x.json", []byte("one")); err != nil {
		t.Fatal(err)
	}
	if err := WriteFile(dir, "x.json", []byte("two")); err != nil {
		t.Fatal(err)
	}
	raw, ok, err := ReadFile(dir, "x.json")
	if string(raw) != "two" || !ok || err != nil {
		t.Fatalf("read %q %v %v", raw, ok, err)
	}
	for path, want := range map[string]os.FileMode{dir: 0o700, filepath.Join(dir, "x.json"): 0o600} {
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != want {
			t.Errorf("%s: %v %v, want %v", path, err, info.Mode().Perm(), want)
		}
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Errorf("a temporary file was left: %v", entries)
	}
	if err := Remove(dir, "x.json"); err != nil {
		t.Fatal(err)
	}
	if err := Remove(dir, "x.json"); err != nil {
		t.Errorf("removing an absent file: %v", err)
	}
}

func TestFailures(t *testing.T) {
	home := t.TempDir()
	blocker := filepath.Join(home, "file")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := WriteFile(filepath.Join(blocker, "state"), "x", nil); err == nil {
		t.Errorf("wrote under a file")
	}
	if err := os.Mkdir(filepath.Join(home, "ro"), 0o500); err != nil {
		t.Fatal(err)
	}
	if err := WriteFile(filepath.Join(home, "ro"), "x", nil); err == nil {
		t.Errorf("wrote into a read-only directory")
	}
	if _, _, err := ReadFile(blocker, "x"); err == nil {
		t.Errorf("read under a file")
	}
	if err := Remove(blocker, "x"); err == nil {
		t.Errorf("removed under a file")
	}
}
