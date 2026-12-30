package transfer

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"path/filepath"
	"strings"

	"github.com/uffici-ai/uffici-companion/internal/contracts"
	"github.com/uffici-ai/uffici-companion/internal/created"
	"github.com/uffici-ai/uffici-companion/internal/surface"
	"github.com/uffici-ai/uffici-companion/internal/wire"
)

// folderMode is a conversation's folder: the companion's user alone (#3255).
const folderMode fs.FileMode = 0o700

// scope is where a request's transfers resolve: the whole workspace (base
// empty), or — when the plugin asked for it — the request's conversation's
// folder, `conversations/<conversationId>`, relative to the workspace (#3255).
// Every localPath on the wire is relative to the scope.
type scope struct {
	base string
}

// scopeOf is a request's conversation and scope. 🔴 The conversation is the
// companion's own record of the request it delivered, never the plugin's word.
func (e *Engine) scopeOf(requestID string) (string, scope, error) {
	conversationID, known := e.host.ConversationOf(requestID)
	if !known {
		return "", scope{}, contracts.ErrUnknownRequest
	}
	if !e.folders() {
		return conversationID, scope{}, nil
	}
	// A sub-conversation works in its tree's folder (the platform's word on the
	// ring, never the plugin's): the folder is named by the workspace's id.
	workspaceID, known := e.host.WorkspaceOf(requestID)
	if !known {
		return "", scope{}, contracts.ErrUnknownRequest
	}
	dir, err := e.ensureFolder(workspaceID)
	if err != nil {
		return "", scope{}, err
	}
	return conversationID, scope{base: dir}, nil
}

// ensureFolder creates a conversation's folder on first use, through the root,
// mode 0700 — and refuses one that is not a directory of its own (a link put
// where the folder goes). Its path is relative to the workspace.
func (e *Engine) ensureFolder(conversationID string) (string, error) {
	dir, err := conversationDir(conversationID)
	if err != nil {
		return "", err
	}
	if err := e.ws.mkdirMarked(ConversationsDir, ConversationsDir); err != nil {
		return "", fail(ClassLocalWriteFailed, err)
	}
	mkErr := e.ws.fs.Mkdir(filepath.FromSlash(dir), folderMode)
	if mkErr != nil && !errors.Is(mkErr, fs.ErrExist) {
		return "", fail(ClassLocalWriteFailed, mkErr)
	}
	info, err := e.ws.fs.Lstat(filepath.FromSlash(dir))
	if err != nil || !info.IsDir() {
		return "", &FenceError{Reason: FenceOutside}
	}
	// The conversation's folder is the companion's own (#3427): marked, so an
	// organization change removes it even from a `conversations/` it did not create.
	e.ws.mark(dir, mkErr == nil)
	return dir, nil
}

// resolveIn fences a name relative to the scope — or absolute — and refuses one
// that resolves outside it: a `..`, another conversation's folder, a link
// leading out of the folder.
func (e *Engine) resolveIn(in scope, name string) (string, error) {
	candidate := name
	if in.base != "" && !filepath.IsAbs(name) {
		if strings.TrimSpace(name) == "" {
			return "", &FenceError{Reason: FenceEmpty}
		}
		// 🔴 Joined as a string: Resolve refuses a `..` as written, which a clean
		// would remove first.
		candidate = in.base + "/" + name
	}
	resolved, err := e.ws.Resolve(candidate)
	if err != nil {
		return "", err
	}
	if in.base != "" {
		if _, inside := lexicallyInside(filepath.FromSlash(in.base), filepath.FromSlash(e.ws.Rel(resolved))); !inside {
			return "", &FenceError{Reason: FenceOutside}
		}
	}
	return resolved, nil
}

// localPath is a resolved path as the wire carries it: relative to the scope.
func (e *Engine) localPath(in scope, resolved string) string {
	rel := e.ws.Rel(resolved)
	if in.base == "" {
		return rel
	}
	inner, _ := lexicallyInside(filepath.FromSlash(in.base), filepath.FromSlash(rel))
	return inner
}

type folderPayload struct {
	RequestID string `json:"requestId"`
}

type folderResult struct {
	Path string `json:"path"`
}

// serveFolder is `files.folder`: `{requestId}` → `{path}`, the absolute folder
// the request works in — its conversation's, or its tree's shared folder when
// the ring named one — created — so a plugin never builds it by hand.
// 🔴 Answered `unknown_op` to a plugin that did not ask for folders.
func (e *Engine) serveFolder(_ context.Context, payload json.RawMessage) (json.RawMessage, error) {
	if !e.folders() {
		return nil, &surface.CallFailure{Class: wire.ClassUnknownOp}
	}
	var request folderPayload
	if err := decode(wire.OpFilesFolder, payload, &request); err != nil {
		return nil, err
	}
	workspaceID, known := e.host.WorkspaceOf(request.RequestID)
	if !known {
		return nil, callFailure(contracts.ErrUnknownRequest)
	}
	dir, err := e.ensureFolder(workspaceID)
	if err != nil {
		return nil, callFailure(err)
	}
	return answer(wire.OpFilesFolder, folderResult{Path: filepath.Join(e.ws.Root(), filepath.FromSlash(dir))})
}

// ErrNotOwnFolder is a conversation's folder that is not a directory of its own —
// a link or a file put where the folder goes (#3427): never removed.
var ErrNotOwnFolder = errors.New("the conversation's folder is not a directory of its own")

// RemoveConversationFolder removes `conversations/<conversationId>/` and nothing
// else, through the root (#3427). An id that is not a canonical lower-case UUID is
// a FenceError; a folder already gone is nil; a link or a file in its place is
// ErrNotOwnFolder. 🔴 The caller decides WHETHER: this only removes, and is called
// only on Uffici's own `purged` or `left`.
func (e *Engine) RemoveConversationFolder(conversationID string) error {
	dir, err := conversationDir(conversationID)
	if err != nil {
		return err
	}
	name := filepath.FromSlash(dir)
	info, err := e.ws.fs.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return ErrNotOwnFolder
	}
	e.ws.act(actRemove)
	return e.ws.fs.RemoveAll(name)
}

// CreatedMarker is the file the companion writes into a directory it created
// (#3427): `uffici uninstall` removes a directory only when it holds one naming
// its home. Never removed with the folders it guards.
const CreatedMarker = created.Marker

// ClearOrganizationFolders removes the folders of an organization the agent
// left (#3427) — through the root — and answers how many it removed. The rule is
// uninstall's: what the companion created. Under `conversations/` and `files/`
// that the companion created (their marker names this home), every entry goes;
// under one it did not create — a person's, in a workspace they named — only the
// folders inside it the companion made and marked, a conversation's own folder
// among them. The two directories and their markers stay. 🔴 The caller decides
// WHETHER: only on an organization change.
func (e *Engine) ClearOrganizationFolders() (int, error) {
	removed := 0
	for _, dir := range []string{ConversationsDir, FilesDir} {
		entries, err := e.ws.readDir(dir)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return removed, err
		}
		whole := e.ws.markedHere(dir)
		for _, entry := range entries {
			if entry.Name() == CreatedMarker {
				continue
			}
			if !whole && (!entry.IsDir() || !e.ws.markedHere(filepath.Join(dir, entry.Name()))) {
				continue
			}
			e.ws.act(actRemove)
			if err := e.ws.fs.RemoveAll(filepath.Join(dir, entry.Name())); err != nil {
				return removed, err
			}
			removed++
		}
	}
	return removed, nil
}
