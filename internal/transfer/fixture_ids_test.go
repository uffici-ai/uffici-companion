package transfer

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// #3462: the companion's acceptance script is run by every plugin, and a plugin
// that asks for conversation folders gets one only for an id the ONE builder
// accepts. A script id it refuses turns every turn into `files.folder`'s
// not_permitted — so each of the script's conversations must pass the builder.
func TestTheAcceptanceScriptsConversationsHaveFolders(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "fixture", "basic.json"))
	if err != nil {
		t.Fatalf("read fixture/basic.json: %v", err)
	}
	var script struct {
		Conversations map[string]struct {
			ID string `json:"id"`
		} `json:"conversations"`
	}
	if err := json.Unmarshal(raw, &script); err != nil {
		t.Fatalf("parse fixture/basic.json: %v", err)
	}
	if len(script.Conversations) == 0 {
		t.Fatal("fixture/basic.json names no conversation")
	}
	for name, conversation := range script.Conversations {
		if _, err := conversationDir(conversation.ID); err != nil {
			t.Errorf("conversation %q's id %q has no folder: %v", name, conversation.ID, err)
		}
	}
}
