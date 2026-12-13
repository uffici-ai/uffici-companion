package wire

import (
	"fmt"
	"io/fs"
	"strings"
	"sync"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/uffici-ai/uffici-companion/internal/schemas"
	contract "github.com/uffici-ai/uffici-companion/wire"
)

// OpLogsPush is the call op a plugin hands its own log lines and its harness's
// over (#2264): the first op the companion serves in production.
const OpLogsPush = "logs.push"

// OpToolsList and OpToolsCall are the agent's Uffici tools (#2349): the catalog
// for one conversation, and one call on the request being answered.
const (
	OpToolsList = "tools.list"
	OpToolsCall = "tools.call"
)

// OpToolsRerun re-runs a call the platform recorded, named by its `tool_call` URN,
// on the request being answered (#2454): a NEW call with the recorded arguments.
const OpToolsRerun = "tools.rerun"

// The agent's memory (#2385): four call ops, served only together. Each is bound to
// a request this companion delivered, like a tool call.
const (
	OpMemoryRecall   = "memory.recall"
	OpMemoryRemember = "memory.remember"
	OpMemoryForget   = "memory.forget"
	OpMemoryUnfold   = "memory.unfold"
)

// Files between Uffici and the workspace (#2673): two call ops, served only
// together, each bound to a request this companion delivered. The same two for
// every plugin — a harness's own conventions are its plugin's.
const (
	OpFilesDownload = "files.download"
	OpFilesUpload   = "files.upload"
	// OpFilesFolder answers the conversation's folder (#3255), only to a plugin
	// that declared `capabilities.conversationFolders`.
	OpFilesFolder = "files.folder"
)

// The machine's housekeeping (#3427): two call ops, served only together. Neither
// is bound to a request: `conversations.status` relays Uffici's answer unread, and
// `files.remove_folder` removes one conversation's folder only on Uffici's own
// `purged` or `left`, asked by the companion itself.
const (
	OpConversationsStatus = "conversations.status"
	OpFilesRemoveFolder   = "files.remove_folder"
)

// A person's approval for the harness's own command (#3416): three call ops,
// served only together, each bound to a request this companion delivered.
const (
	OpApprovalsOpen  = "approvals.open"
	OpApprovalsRead  = "approvals.read"
	OpApprovalsClaim = "approvals.claim"
)

// OpStatusReport is the plugin's statement that its harness instance can, or
// cannot, answer (#3255). Served by the surface itself.
const OpStatusReport = "status.report"

// OpInstanceReport is the plugin's report of its instance's sign-in state and
// the harness settings in force (#3432), relayed unread on the connect facts.
// Served by the surface itself.
const OpInstanceReport = "instance.report"

// The closed reasons a `status.report {ready: false}` carries (#3255): what is
// wrong with the INSTANCE, never with one turn, and none names a harness.
const (
	StatusSignInRequired         = "sign_in_required"
	StatusMachinePolicy          = "machine_policy"
	StatusModeRefused            = "mode_refused"
	StatusConfinementUnavailable = "confinement_unavailable"
	StatusDrift                  = "drift"
)

// Op payload directions.
const (
	OpRequest = "request"
	OpResult  = "result"
)

// opSchemaBase is the `$id` prefix every op schema declares.
const opSchemaBase = schemaBase + "ops/"

var (
	opsOnce     sync.Once
	opsCompiled map[string]*jsonschema.Schema
	opsErr      error
)

// OpSchemaNames lists the embedded op schemas as `<op>.<direction>`.
func OpSchemaNames() ([]string, error) {
	entries, err := fs.ReadDir(contract.FS(), "ops")
	if err != nil {
		return nil, fmt.Errorf("reading ops/: %w", err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, strings.TrimSuffix(entry.Name(), ".schema.json"))
	}
	return names, nil
}

func compileOps() (map[string]*jsonschema.Schema, error) {
	names, err := OpSchemaNames()
	if err != nil {
		return nil, err
	}
	compiler := jsonschema.NewCompiler()
	for _, name := range names {
		raw, readErr := fs.ReadFile(contract.FS(), "ops/"+name+".schema.json")
		if readErr != nil {
			return nil, fmt.Errorf("reading op schema %s: %w", name, readErr)
		}
		if addErr := schemas.AddResource(compiler, opSchemaBase+name+".schema.json", raw); addErr != nil {
			return nil, addErr
		}
	}
	out := make(map[string]*jsonschema.Schema, len(names))
	for _, name := range names {
		schema, compileErr := compiler.Compile(opSchemaBase + name + ".schema.json")
		if compileErr != nil {
			return nil, fmt.Errorf("compiling op schema %s: %w", name, compileErr)
		}
		out[name] = schema
	}
	return out, nil
}

// ValidateOpPayload checks one op payload against its schema. The error names
// only WHERE the payload failed (schemas.SafeLocations), never what it held:
// a logs.push payload is a harness's log lines.
func ValidateOpPayload(op, direction string, raw []byte) error {
	opsOnce.Do(func() { opsCompiled, opsErr = compileOps() })
	if opsErr != nil {
		return opsErr
	}
	schema, ok := opsCompiled[op+"."+direction]
	if !ok {
		return fmt.Errorf("no %s schema for op %q", direction, op)
	}
	instance, err := schemas.Parse(raw)
	if err != nil {
		return fmt.Errorf("the %s payload is not JSON", direction)
	}
	if err := schema.Validate(instance); err != nil {
		return fmt.Errorf("the %s payload failed its schema at %s", direction, strings.Join(schemas.SafeLocations(err), ", "))
	}
	return nil
}
