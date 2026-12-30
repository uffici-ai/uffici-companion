package transfer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/uffici-ai/uffici-companion/internal/contracts"
	"github.com/uffici-ai/uffici-companion/internal/surface"
	"github.com/uffici-ai/uffici-companion/internal/wire"
)

// The two requests of #3255's tests, each in a conversation of its own.
const (
	requestA      = "11111111-1111-4111-8111-111111111111"
	requestB      = "22222222-2222-4222-8222-222222222222"
	conversationA = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	conversationB = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
)

// folderHost is the fake host with one conversation recorded per request: the
// companion's own record, which the plugin never names.
type folderHost struct {
	*fakeHost
	conversations map[string]string
	// workspaces is what a ring named as the tree's shared folder (#3952).
	workspaces map[string]string
}

func (h *folderHost) ConversationOf(requestID string) (string, bool) {
	id, ok := h.conversations[requestID]
	return id, ok
}

func (h *folderHost) WorkspaceOf(requestID string) (string, bool) {
	if id, ok := h.workspaces[requestID]; ok {
		return id, true
	}
	return h.ConversationOf(requestID)
}

func (h *folderHost) GrantTransfer(ctx context.Context, _ string, ask contracts.TransferAsk) (contracts.TransferGrant, error) {
	return h.fakeHost.GrantTransfer(ctx, testRequest, ask)
}

func newFolderEngine(t *testing.T, folders bool, conversations map[string]string) (*Engine, *Workspace, *folderHost) {
	t.Helper()
	host := &folderHost{fakeHost: newFakeHost([]byte("%PDF-1.7 body")), conversations: conversations}
	ws, err := OpenWorkspace(t.TempDir(), false, "", false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ws.Close() })
	engine, err := New(Options{
		Host: host, Workspace: ws,
		ConversationFolders: func() bool { return folders },
		PrefetchAsked:       func() (int64, bool) { return 1 << 20, true },
	})
	if err != nil {
		t.Fatal(err)
	}
	return engine, ws, host
}

func twoConversations() map[string]string {
	return map[string]string{requestA: conversationA, requestB: conversationB}
}

func isFence(err error) bool {
	var fence *FenceError
	return errors.As(err, &fence)
}

// 🔴 #3255: with folders, a request's transfers resolve inside its own
// conversation's folder and nowhere else.
func TestAConversationsTransfersStayInItsFolder(t *testing.T) {
	engine, ws, _ := newFolderEngine(t, true, twoConversations())
	ctx := context.Background()

	got, err := engine.Download(ctx, requestA, DownloadTarget{AttachmentID: "7.0"})
	if err != nil {
		t.Fatal(err)
	}
	if got.LocalPath != "7.0-invoice.pdf" {
		t.Fatalf("an attachment's localPath is %q, want it relative to the folder", got.LocalPath)
	}
	folderA := filepath.Join(ws.Root(), "conversations", conversationA)
	if _, err := os.Stat(filepath.Join(folderA, got.LocalPath)); err != nil {
		t.Fatalf("the attachment is not in its conversation's folder: %v", err)
	}
	info, err := os.Stat(folderA)
	if err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("the folder's mode is %v (%v), want 0700", info.Mode().Perm(), err)
	}
	// The other conversation's folder holds nothing of it.
	folderB, err := engine.ensureFolder(conversationB)
	if err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(filepath.Join(ws.Root(), filepath.FromSlash(folderB)))
	if len(entries) != 0 {
		t.Fatalf("conversation B's folder holds %v", entries)
	}

	// An upload naming the other conversation's folder is refused, written
	// either way.
	mustWrite(t, filepath.Join(ws.Root(), filepath.FromSlash(folderB), "b.txt"))
	for _, localPath := range []string{
		"../" + conversationB + "/b.txt",
		filepath.Join(ws.Root(), filepath.FromSlash(folderB), "b.txt"),
		filepath.Join(ws.Root(), "conversations", conversationB, "b.txt"),
	} {
		if _, err := engine.Upload(ctx, requestA, UploadRequest{LocalPath: localPath}); !isFence(err) {
			t.Errorf("request A uploaded %q from B's folder: %v", localPath, err)
		}
	}
	// …while its own folder's file is read, relative to the folder.
	mustWrite(t, filepath.Join(folderA, "a.txt"))
	if _, err := engine.Upload(ctx, requestA, UploadRequest{LocalPath: "a.txt"}); err != nil {
		t.Fatalf("an upload relative to the folder: %v", err)
	}
	if _, err := engine.Upload(ctx, requestA, UploadRequest{LocalPath: filepath.Join(folderA, "a.txt")}); err != nil {
		t.Fatalf("an absolute upload inside the folder: %v", err)
	}
}

// A download by Files path lands under the conversation's own `files/`, and the
// workspace's shared `files/` gains nothing.
func TestAFilesDownloadLandsUnderTheConversationsFolder(t *testing.T) {
	engine, ws, _ := newFolderEngine(t, true, twoConversations())
	got, err := engine.Download(context.Background(), requestA, DownloadTarget{Path: "/reports/q3.pdf"})
	if err != nil {
		t.Fatal(err)
	}
	if got.LocalPath != "files/reports/q3.pdf" {
		t.Fatalf("localPath %q, want files/reports/q3.pdf relative to the folder", got.LocalPath)
	}
	if _, err := os.Stat(filepath.Join(ws.Root(), "conversations", conversationA, "files", "reports", "q3.pdf")); err != nil {
		t.Fatalf("not under the folder's files/: %v", err)
	}
	if _, err := os.Stat(filepath.Join(ws.Root(), FilesDir)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the shared files/ exists: %v", err)
	}
}

// A link inside the folder leading out of it is refused both ways — out of the
// workspace, and into the workspace's shared tree.
func TestALinkOutOfTheFolderIsRefused(t *testing.T) {
	engine, ws, _ := newFolderEngine(t, true, twoConversations())
	ctx := context.Background()
	folder, err := engine.ensureFolder(conversationA)
	if err != nil {
		t.Fatal(err)
	}
	folderPath := filepath.Join(ws.Root(), filepath.FromSlash(folder))
	outside := t.TempDir()
	mustWrite(t, filepath.Join(outside, "secret.txt"))
	shared := filepath.Join(ws.Root(), "shared")
	if err := os.MkdirAll(shared, 0o750); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(shared, "secret.txt"))
	for name, target := range map[string]string{"out": outside, "up": "../../shared"} {
		if err := os.Symlink(target, filepath.Join(folderPath, name)); err != nil {
			t.Fatal(err)
		}
		if _, err := engine.Upload(ctx, requestA, UploadRequest{LocalPath: name + "/secret.txt"}); !isFence(err) {
			t.Errorf("an upload through the %s link: %v", name, err)
		}
	}
	// The folder's `files` itself a link out: a download by path is refused.
	if err := os.Symlink(outside, filepath.Join(folderPath, FilesDir)); err != nil {
		t.Fatal(err)
	}
	if _, err := engine.Download(ctx, requestA, DownloadTarget{Path: "x.pdf"}); !isFence(err) {
		t.Errorf("a download through a files/ link: %v", err)
	}
	if _, err := os.Stat(filepath.Join(outside, "x.pdf")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a download was written outside the folder")
	}
}

// 🔴 A recorded conversation id that is not a UUID never becomes a path: every
// builder refuses it, with folders or without, and nothing is created.
func TestAConversationIDThatIsNotAUUIDIsRefused(t *testing.T) {
	for _, folders := range []bool{true, false} {
		for _, id := range []string{".", "", "..", "../x", "A1B2C3D4-E5F6-4789-8ABC-DEF012345678", "a/b", "conv_1"} {
			engine, ws, _ := newFolderEngine(t, folders, map[string]string{requestA: id})
			ctx := context.Background()
			mustWrite(t, filepath.Join(ws.Root(), "a.txt"))
			if _, err := engine.Download(ctx, requestA, DownloadTarget{AttachmentID: "7.0"}); !isFence(err) {
				t.Errorf("folders=%v id %q: an attachment download answered %v", folders, id, err)
			}
			if folders {
				if _, err := engine.Download(ctx, requestA, DownloadTarget{Path: "x.pdf"}); !isFence(err) {
					t.Errorf("id %q: a Files download answered %v", id, err)
				}
				if _, err := engine.Upload(ctx, requestA, UploadRequest{LocalPath: "a.txt"}); !isFence(err) {
					t.Errorf("id %q: an upload answered %v", id, err)
				}
				_, failure := callFolder(t, engine, requestA)
				if failure == nil || failure.Class != wire.ClassNotPermitted {
					t.Errorf("id %q: files.folder answered %+v", id, failure)
				}
			}
			if _, err := os.Stat(filepath.Join(ws.Root(), ConversationsDir)); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("folders=%v id %q: conversations/ was created", folders, id)
			}
		}
	}
}

func callFolder(t *testing.T, engine *Engine, requestID string) (map[string]any, *surface.CallFailure) {
	t.Helper()
	raw, err := engine.Handlers()[wire.OpFilesFolder](context.Background(), json.RawMessage(`{"requestId":"`+requestID+`"}`))
	if err != nil {
		var failure *surface.CallFailure
		if !errors.As(err, &failure) {
			t.Fatalf("files.folder answered an unclassified %v", err)
		}
		return nil, failure
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out, nil
}

// `files.folder` names the absolute folder, created 0700; a request the
// companion holds none of is refused; a plugin that did not ask gets
// `unknown_op` and today's single workspace.
func TestFilesFolder(t *testing.T) {
	engine, ws, _ := newFolderEngine(t, true, twoConversations())
	got, failure := callFolder(t, engine, requestB)
	want := filepath.Join(ws.Root(), "conversations", conversationB)
	if failure != nil || got["path"] != want {
		t.Fatalf("files.folder answered %v %+v, want %s", got, failure, want)
	}
	if info, err := os.Stat(want); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("the folder: %v %v", info, err)
	}
	if _, failure := callFolder(t, engine, "33333333-3333-4333-8333-333333333333"); failure == nil || failure.Class != wire.ClassNotPermitted {
		t.Fatalf("an unknown request answered %+v", failure)
	}

	plain, plainWS, _ := newFolderEngine(t, false, twoConversations())
	if _, failure := callFolder(t, plain, requestA); failure == nil || failure.Class != wire.ClassUnknownOp {
		t.Fatalf("a plugin without the capability got %+v", failure)
	}
	got2, err := plain.Download(context.Background(), requestA, DownloadTarget{AttachmentID: "7.0"})
	if err != nil || got2.LocalPath != "conversations/"+conversationA+"/7.0-invoice.pdf" {
		t.Fatalf("without folders the localPath is %q (%v), want it relative to the workspace", got2.LocalPath, err)
	}
	if _, err := plain.Download(context.Background(), requestA, DownloadTarget{Path: "r.pdf"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(plainWS.Root(), FilesDir, "r.pdf")); err != nil {
		t.Fatalf("without folders a Files download lands in the shared files/: %v", err)
	}
}

// 🔴 #3952: a sub-conversation works in its tree's folder, the one the ring
// named — never a folder of its own, and never by the plugin's word.
func TestASubConversationWorksInItsTreesFolder(t *testing.T) {
	engine, ws, host := newFolderEngine(t, true, twoConversations())
	host.workspaces = map[string]string{requestB: conversationA}
	shared := filepath.Join(ws.Root(), "conversations", conversationA)
	got, failure := callFolder(t, engine, requestB)
	if failure != nil || got["path"] != shared {
		t.Fatalf("the child's files.folder answered %v %+v, want %s", got, failure, shared)
	}
	if _, err := engine.Download(context.Background(), requestB, DownloadTarget{Path: "r.pdf"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(shared, "files", "r.pdf")); err != nil {
		t.Fatalf("the child's download is not in the tree's folder: %v", err)
	}
	if _, err := os.Stat(filepath.Join(ws.Root(), "conversations", conversationB)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the child got a folder of its own: %v", err)
	}
	// The folder follows its owner: removing the child's removes nothing shared.
	if err := engine.RemoveConversationFolder(conversationB); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(shared, "files", "r.pdf")); err != nil {
		t.Fatalf("the child's removal took the tree's folder: %v", err)
	}
}

// With folders and prefetch both asked, a prefetched attachment sits at the top
// of its conversation's folder and its localPath joins to it from there.
func TestAPrefetchedAttachmentIsAtTheTopOfItsFolder(t *testing.T) {
	engine, ws, _ := newFolderEngine(t, true, twoConversations())
	entries := []contracts.Entry{{ID: "e1", Attachments: []contracts.Attachment{{ID: "7.0", Name: "invoice.pdf"}}}}
	out := engine.Prefetch(context.Background(), requestA, entries)
	local := out[0].Attachments[0].LocalPath
	if local != "7.0-invoice.pdf" || strings.Contains(local, "/") {
		t.Fatalf("the prefetched localPath is %q (class %q)", local, out[0].Attachments[0].PrefetchClass)
	}
	if _, err := os.Stat(filepath.Join(ws.Root(), "conversations", conversationA, local)); err != nil {
		t.Fatalf("the prefetched file does not join from the folder: %v", err)
	}
	// A second download of the same attachment is answered from disk, still
	// relative to the folder.
	again, err := engine.Download(context.Background(), requestA, DownloadTarget{AttachmentID: "7.0"})
	if err != nil || again.LocalPath != local {
		t.Fatalf("the cached answer is %q (%v)", again.LocalPath, err)
	}
}

// RemoveConversationFolder removes exactly `conversations/<id>/`, through the root
// (#3427): never a sibling, never through a link, never on an id that is not a
// canonical lower-case UUID.
func TestRemoveConversationFolderRemovesThatFolderOnly(t *testing.T) {
	engine, ws, _ := newFolderEngine(t, true, twoConversations())
	for _, id := range []string{conversationA, conversationB} {
		if _, err := engine.ensureFolder(id); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(ws.Root(), ConversationsDir, id, "note.txt"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(ws.Root(), ConversationsDir, conversationA, "deep"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := engine.RemoveConversationFolder(conversationA); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(ws.Root(), ConversationsDir, conversationA)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the folder is still there: %v", err)
	}
	if _, err := os.Stat(filepath.Join(ws.Root(), ConversationsDir, conversationB, "note.txt")); err != nil {
		t.Fatalf("the sibling's file is gone: %v", err)
	}
	// Already gone: removed.
	if err := engine.RemoveConversationFolder(conversationA); err != nil {
		t.Fatalf("an absent folder answered %v", err)
	}
	for _, id := range []string{"", ".", "..", strings.ToUpper(conversationB), "../x"} {
		var fence *FenceError
		if err := engine.RemoveConversationFolder(id); !errors.As(err, &fence) {
			t.Fatalf("%q answered %v, want a fence error", id, err)
		}
	}
	if _, err := os.Stat(filepath.Join(ws.Root(), ConversationsDir, conversationB)); err != nil {
		t.Fatal("an invalid id removed something")
	}
}

func TestRemoveConversationFolderNeverFollowsALink(t *testing.T) {
	engine, ws, _ := newFolderEngine(t, true, twoConversations())
	outside := t.TempDir()
	keep := filepath.Join(outside, "keep.txt")
	if err := os.WriteFile(keep, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(ws.Root(), ConversationsDir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(ws.Root(), ConversationsDir, conversationA)); err != nil {
		t.Fatal(err)
	}
	if err := engine.RemoveConversationFolder(conversationA); !errors.Is(err, ErrNotOwnFolder) {
		t.Fatalf("a linked folder answered %v, want ErrNotOwnFolder", err)
	}
	if err := os.WriteFile(filepath.Join(ws.Root(), ConversationsDir, conversationB), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := engine.RemoveConversationFolder(conversationB); !errors.Is(err, ErrNotOwnFolder) {
		t.Fatalf("a file in the folder's place answered %v", err)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatal("a file outside the workspace was removed")
	}
}

// markedEngine is a folder engine whose workspace marks for a home, its log
// lines kept.
func markedEngine(t *testing.T) (*Engine, *Workspace, *bytes.Buffer) {
	t.Helper()
	home := t.TempDir()
	ws, err := OpenWorkspace(filepath.Join(t.TempDir(), "workspace"), false, home, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ws.Close() })
	logs := &bytes.Buffer{}
	engine, err := New(Options{
		Host: &folderHost{fakeHost: newFakeHost([]byte("%PDF-1.7 body")), conversations: twoConversations()}, Workspace: ws,
		ConversationFolders: func() bool { return true },
		Logger:              slog.New(slog.NewJSONHandler(logs, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	return engine, ws, logs
}

func mustWriteFile(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// ClearOrganizationFolders empties a `conversations/` and a `files/` the
// companion created (#3427): every entry under them goes, and nothing else —
// the workspace's other entries, the two directories, their markers and a
// link's target stay.
func TestClearOrganizationFoldersEmptiesTheCompanionsFolders(t *testing.T) {
	engine, ws, _ := markedEngine(t)
	for _, id := range []string{conversationA, conversationB} {
		if _, err := engine.ensureFolder(id); err != nil {
			t.Fatal(err)
		}
	}
	if err := ws.mkdirParent(FilesDir + "/report.pdf"); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	keep := filepath.Join(outside, "keep.txt")
	mustWriteFile(t, keep)
	mustWriteFile(t, filepath.Join(ws.Root(), FilesDir, "report.pdf"))
	mustWriteFile(t, filepath.Join(ws.Root(), "person.txt"))
	if err := os.Symlink(outside, filepath.Join(ws.Root(), FilesDir, "linked")); err != nil {
		t.Fatal(err)
	}
	removed, err := engine.ClearOrganizationFolders()
	if err != nil {
		t.Fatal(err)
	}
	if removed != 4 {
		t.Fatalf("removed %d entries, want 4 (two folders, a file, a link)", removed)
	}
	for _, dir := range []string{ConversationsDir, FilesDir} {
		entries, err := os.ReadDir(filepath.Join(ws.Root(), dir))
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 1 || entries[0].Name() != CreatedMarker {
			t.Fatalf("%s still holds %v", dir, entries)
		}
	}
	for _, path := range []string{keep, filepath.Join(ws.Root(), "person.txt")} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("%s is gone: %v", path, err)
		}
	}
	// Nothing left: removes nothing, and two absent directories are no error.
	if removed, err := engine.ClearOrganizationFolders(); err != nil || removed != 0 {
		t.Fatalf("a second clear answered %d, %v", removed, err)
	}
	for _, dir := range []string{ConversationsDir, FilesDir} {
		if err := os.RemoveAll(filepath.Join(ws.Root(), dir)); err != nil {
			t.Fatal(err)
		}
	}
	if removed, err := engine.ClearOrganizationFolders(); err != nil || removed != 0 {
		t.Fatalf("absent directories answered %d, %v", removed, err)
	}
}

// 🔴 #3427 review: a `conversations/` and a `files/` a person made — a workspace
// they named — are theirs. Only the conversation folders the companion made in
// them go; a person's file, folder and an unmarked folder in the place of a
// conversation's stay.
func TestClearOrganizationFoldersKeepsAPersonsFolders(t *testing.T) {
	engine, ws, _ := markedEngine(t)
	mustWriteFile(t, filepath.Join(ws.Root(), ConversationsDir, "notes.md"))
	mustWriteFile(t, filepath.Join(ws.Root(), ConversationsDir, conversationB, "draft.md"))
	mustWriteFile(t, filepath.Join(ws.Root(), FilesDir, "report.pdf"))
	mustWriteFile(t, filepath.Join(ws.Root(), FilesDir, "mine", "plan.md"))
	if _, err := engine.ensureFolder(conversationA); err != nil {
		t.Fatal(err)
	}
	if _, err := engine.ensureFolder(conversationB); err != nil {
		t.Fatal(err)
	}
	removed, err := engine.ClearOrganizationFolders()
	if err != nil || removed != 1 {
		t.Fatalf("removed %d, %v — want the companion's one folder", removed, err)
	}
	if _, err := os.Stat(filepath.Join(ws.Root(), ConversationsDir, conversationA)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the companion's conversation folder stayed")
	}
	for _, name := range []string{
		ConversationsDir + "/notes.md", ConversationsDir + "/" + conversationB + "/draft.md",
		FilesDir + "/report.pdf", FilesDir + "/mine/plan.md",
	} {
		if _, err := os.Stat(filepath.Join(ws.Root(), filepath.FromSlash(name))); err != nil {
			t.Fatalf("%s is gone", name)
		}
	}
}

// A directory the companion created whose mark cannot be written is heard
// (`transfer.mark_failed`) and the act goes on; its next use marks it.
func TestAMarkThatFailsIsHeardAndRetried(t *testing.T) {
	engine, ws, logs := markedEngine(t)
	obstacle := filepath.Join(ws.Root(), ConversationsDir, CreatedMarker+".tmp")
	ws.beforeAct = func(act string) {
		if act == actMkdir {
			ws.beforeAct = nil
			mustWriteFile(t, filepath.Join(obstacle, "held"))
		}
	}
	if _, err := engine.ensureFolder(conversationA); err != nil {
		t.Fatalf("a mark that failed failed the act: %v", err)
	}
	if !strings.Contains(logs.String(), `"event":"transfer.mark_failed"`) || ws.markedHere(ConversationsDir) {
		t.Fatalf("the failed mark: %s", logs.String())
	}
	if err := os.RemoveAll(obstacle); err != nil {
		t.Fatal(err)
	}
	if _, err := engine.ensureFolder(conversationB); err != nil {
		t.Fatal(err)
	}
	if !ws.markedHere(ConversationsDir) {
		t.Fatal("the next use did not mark the directory")
	}
}

// A `conversations` that is a link out of the workspace is refused, never listed.
func TestClearOrganizationFoldersNeverFollowsALinkedDirectory(t *testing.T) {
	engine, ws, _ := newFolderEngine(t, true, twoConversations())
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "keep.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(ws.Root(), ConversationsDir)); err != nil {
		t.Fatal(err)
	}
	if _, err := engine.ClearOrganizationFolders(); err == nil {
		t.Fatal("a linked conversations directory was cleared")
	}
	if _, err := os.Stat(filepath.Join(outside, "keep.txt")); err != nil {
		t.Fatalf("the link's target lost a file: %v", err)
	}
}
