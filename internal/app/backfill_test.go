package app

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/uffici-ai/uffici-companion/internal/contracts"
	"github.com/uffici-ai/uffici-companion/internal/created"
	"github.com/uffici-ai/uffici-companion/internal/setup"
	"github.com/uffici-ai/uffici-companion/internal/transfer"
)

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// #3427: at start, the default workspace and its two folders are marked when
// they hold nothing but the companion's own entries; a workspace a person named,
// or one holding a person's file, never is.
func TestBackfillMarkersOnlyWhereCertain(t *testing.T) {
	home := t.TempDir()
	workspace := filepath.Join(home, "workspace")
	conversation := filepath.Join(workspace, "conversations", "3e1f5a7c-2b4d-4c6e-8f0a-1b3d5e7f9a2c")
	for _, dir := range []string{conversation, filepath.Join(workspace, "files", "report"), filepath.Join(workspace, ".uffici", "partial")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	BackfillMarkers(Config{Home: home, Workspace: workspace, WorkspaceFrom: "the default"})
	if !created.Names(workspace, home) || !created.Names(filepath.Join(workspace, "conversations"), home) {
		t.Fatal("the default workspace or its conversations folder was not marked")
	}
	if created.Names(filepath.Join(workspace, "files"), home) {
		t.Fatal("files/ holding a person's folder was marked")
	}

	named := filepath.Join(t.TempDir(), "work")
	if err := os.MkdirAll(filepath.Join(named, "conversations"), 0o700); err != nil {
		t.Fatal(err)
	}
	BackfillMarkers(Config{Home: home, Workspace: named, WorkspaceFrom: "UFFICI_WORKSPACE"})
	if created.Names(named, home) || !created.Names(filepath.Join(named, "conversations"), home) {
		t.Fatal("a named workspace was marked, or its own conversations folder was not")
	}

	person := filepath.Join(home, "other-workspace")
	if err := os.MkdirAll(person, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(person, "plan.md"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	BackfillMarkers(Config{Home: home, Workspace: person, WorkspaceFrom: "the plugin's manifest, recorded by uffici setup"})
	if created.Names(person, home) {
		t.Fatal("a workspace holding a person's file was marked")
	}
	BackfillMarkers(Config{})
	if !insideDir(filepath.Join(home, "a"), home) || insideDir(home, home) || insideDir("/elsewhere", home) {
		t.Fatal("insideDir")
	}
}

func TestBackfillMarkersTheFoldersSetupRecordedForItsPlugin(t *testing.T) {
	home := t.TempDir()
	instance := filepath.Join(home, "instances", "kit")
	for _, dir := range []string{filepath.Join(home, "plugins", "kit-example", "1"), filepath.Join(home, "plugin-data", "kit-example"), instance} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := setup.WriteRecord(home, setup.Record{
		ManifestVersion: 2, Harness: "example", Plugin: "kit", PluginSource: setup.PluginSourceRelease,
		PluginPath: filepath.Join(home, "plugins", "kit-example", "1"), DataDir: filepath.Join(home, "plugin-data", "kit-example"),
		InstanceHome: instance, RunStep: &setup.PluginStep{Command: []string{"/bin/true"}}, PluginFacts: &setup.PluginFacts{},
	}); err != nil {
		t.Fatal(err)
	}
	BackfillMarkers(Config{Home: home})
	for _, dir := range []string{filepath.Join(home, "plugins"), filepath.Join(home, "plugin-data"), filepath.Join(home, "instances"), instance} {
		if !created.Names(dir, home) {
			t.Fatalf("%s was not marked", dir)
		}
	}
	if created.Names(home, home) {
		t.Fatal("the home itself was marked by the back-fill")
	}
	if dirs := setup.RecordedPluginDirs(home, setup.Record{}); dirs != nil {
		t.Fatalf("a record naming no plugin process named %v", dirs)
	}
	outside := setup.RecordedPluginDirs(home, setup.Record{ManifestVersion: 2, InstanceHome: "/elsewhere/kit"})
	for _, dir := range outside {
		if dir == "/elsewhere/kit" || dir == "/elsewhere" {
			t.Fatalf("a folder outside the home was named: %v", outside)
		}
	}
}

// runsNothing is a setup.Runner that runs no command.
type runsNothing struct{}

func (runsNothing) Run(context.Context, string, ...string) (string, error)    { return "", nil }
func (runsNothing) Stdout(context.Context, string, ...string) (string, error) { return "", nil }

// 🔴 #3427 review: a workspace a person named, which did not exist until the
// companion created it, is theirs — never marked — and a file they later put in
// it stays with it through `uffici uninstall`, back-fill included.
func TestUninstallKeepsANamedWorkspaceTheCompanionCreated(t *testing.T) {
	_, host, err := loadFixture("../../fixture/ci/wave1.json")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = host.Close() })
	if _, err := host.OpenDoorbell(context.Background(), contracts.Handlers{
		OnRing: func(contracts.Ring) {}, OnCancel: func(string, contracts.CancelReason) {}, OnDisconnect: func(string) {},
	}); err != nil {
		t.Fatal(err)
	}
	if err := host.DeliverRing(contracts.Ring{RingID: "r", RequestID: "req_1", ConversationID: "c1f11e50-0000-4000-8000-00000000f11e", ThroughCursor: "c0001"}); err != nil {
		t.Fatal(err)
	}
	user := t.TempDir()
	home := filepath.Join(user, ".uffici")
	if err := created.MkdirAll(home, 0o700, home); err != nil {
		t.Fatal(err)
	}
	named := filepath.Join(user, "projects", "work")
	config := Config{Home: home, Workspace: named, WorkspaceFrom: "UFFICI_WORKSPACE", UploadChunkBytes: 1 << 20, PrefetchMaxBytes: 1 << 20}
	engine, _ := buildTransfers(config, host, slog.New(slog.DiscardHandler), func() (int64, bool) { return 1 << 20, true }, func() bool { return true })
	if engine == nil {
		t.Fatal("the scripted host serves no files")
	}
	if _, err := engine.Download(context.Background(), "req_1", transfer.DownloadTarget{AttachmentID: "f1.0"}); err != nil {
		t.Fatalf("download: %v (%s)", err, transfer.ClassOf(err))
	}
	if created.Names(named, home) {
		t.Fatal("the companion marked a workspace a person named")
	}
	person := filepath.Join(named, "plan.md")
	if err := os.WriteFile(person, []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	BackfillMarkers(config)
	var out bytes.Buffer
	if err := setup.Uninstall(context.Background(), setup.UninstallOptions{
		Home: home, UserHome: user, Workspace: named, WorkspaceNamed: config.WorkspaceNamed(),
		GOOS: "linux", Yes: true, Out: &out, Runner: runsNothing{},
	}); err != nil {
		t.Fatalf("uninstall: %v\n%s", err, out.String())
	}
	if !exists(named) || !exists(person) {
		t.Fatalf("the named workspace or the person's file was removed:\n%s", out.String())
	}
}
