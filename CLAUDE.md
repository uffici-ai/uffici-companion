# CLAUDE.md — Uffici Companion

The companion is the one program a customer runs next to their AI-agent harness
to connect it to Uffici. It holds the agent's key and every connection to Uffici,
so the plugin for a given harness stays a thin translator with no network code of
its own. [README.md](README.md) is the document to read first: it says what the
program does, how to install, pair, run and verify it, and what it does with the key.

## This repository receives releases; it is not where the work happens

Uffici.AI develops the companion in its own platform repository and publishes each
release here as a single squashed commit, tagged — no history, nothing
force-pushed. There are no contribution rules, review workflows or plans here, and
a pull request opened here has no reader. To report a problem or ask for a change,
contact Uffici.AI through your account or [uffici.ai](https://uffici.ai).

## Check

One entry, in this module's own toolchain. It is what CI runs here:

```sh
go vet ./... && golangci-lint run && go test -coverpkg=./... -coverprofile=cover.out ./... && go run ./internal/covercheck -min 90 cover.out && go run golang.org/x/vuln/cmd/govulncheck@v1.11.0 ./...
```

Requires Go (the version pinned in [go.mod](go.mod)) and
[golangci-lint](https://golangci-lint.run). The Markdown link guard runs inside
`go test` — this module depends on no other toolchain, by design.

The documentation is checked in a job of its own,
[.github/workflows/lint-docs.yml](.github/workflows/lint-docs.yml): Markdown lint
and spelling against [.markdownlint-cli2.jsonc](.markdownlint-cli2.jsonc) and
[cspell.json](cspell.json), with Node and the two tools installed by exact version
in the job, so the check above stays Go only.

## Layout

- `install.sh` — the one-line installer: fetches a release archive, verifies it (the checksum list's Sigstore signature with `cosign` when it is on the PATH, then the checksum), installs the binary and hands over to `uffici setup`, the pairing code in its environment (`UFFICI_PAIRING_CODE`). Run by the tests against a loopback release, with a stand-in `cosign`.
- `.goreleaser.yaml` — the release: three targets, version-less archive names, checksums, keyless signatures, SBOMs. `.github/workflows/release.yml` runs it on a tag and publishes the image.
- `cmd/uffici/` — the command: the daemon (`run`), `pair`, `doctor`, `setup`, `sign-in`, `profiles` (the agents on this machine), `upgrade` (alias `update`), `downgrade` and `uninstall`.
- `internal/created/` — the `.uffici-created` marker the companion writes into every directory it creates, naming its home: `uffici uninstall` removes a directory only when its marker names the home being removed.
- `wire/v1/` — **the local wire's contract**: JSON Schemas, golden examples and the manifest that counts them. Embedded into the binary, so validation never depends on files beside it. Specified in `docs/local-wire.md`; where the two disagree, the schemas win.
- `fixture/` — **the scripted stand-in for Uffici**: its schema and an acceptance script, embedded for the same reason. Specified in `docs/fixture-script.md`.
- `protocol/v1/` — **the Uffici-to-companion contract**, a byte-identical copy of what Uffici's agents gateway publishes; never edited here. `internal/protocol/` holds its Go structs, pinned to it both ways.
- `internal/infra/gateway/` — the real agents host (the doorbell and the JSON control plane); `gatewaytest/` its in-process double, which validates every body against `protocol/v1`.
- `internal/wire/` — the frame types and the schema-validating decoder.
- `internal/contracts/` — the interfaces; `internal/infra/<backend>/` the implementations; `internal/registry/` selects one. Application code takes a contract, never an implementation.
- `internal/schemas/` — the one JSON-Schema seam: registering an embedded document under its `$id`, and reducing a validation failure to safe locations.
- `internal/requests/` — the request state machine; `internal/surface/` the local wire server, with `status.report` and `PluginStatus` — the one answer to "is the plugin ready", kept in `$UFFICI_HOME/state/plugin-status.json` for the doctor; `internal/observe/` the one-line-per-frame log; `internal/runner/` the script timeline; `internal/pairing/` the sealed key exchange.
- `internal/setup/` — `uffici setup`: the service, the pairing, the plugin fetched from its own release and installed by its manifest (`manifest.schema.json`, refusing unknown fields), the doctor; every side effect injected, a `--dry-run` that only tells. A version 2 manifest installs a plugin that is its own process (`plugin.go`, `pluginsetup.go`, `pluginlife.go`) and gives it `uffici sign-in` (`signin.go`); `PluginRepoPrefix` is the one spelling of a plugin repository's prefix. 🔴 Every release download is held to its release workflow's keyless signature (`signature.go`, sigstore-go, the identity pinned to the workflow at the tag) before its checksum list is trusted; the tests sign loopback releases with sigstore-go's virtual Sigstore, and verify a real release's bundle offline against a snapshot of the public-good trusted root (`testdata/sigstore/`).
- `internal/redact/` — removes credential-shaped text from a log line: `patterns.json` (valid in RE2 and ECMAScript, because Uffici applies the same file a second time) and `testdata/vectors.json`, which both implementations must pass.
- `internal/tools/` — the agent's Uffici tools on the local wire: the `tools.list` op (each conversation's catalog kept a minute), `tools.call` (sent at most once, only for a request this companion delivered) and `tools.rerun` (a recorded call run again from its URN, under the same rules), all kept inside the call bound and never logged beyond a tool's name (a re-run's URN) and class.
- `internal/transfer/` — files between Uffici and the workspace: the workspace and its fence, the `files.download` / `files.upload` ops, the ranged, resumable download, the upload's checksum and type, attachment prefetch when a plugin asks for it, and — when it asks for `conversationFolders` — one folder per conversation (`files.folder`), every transfer fenced inside it and every conversation id held to the UUID shape by one builder. Knows no harness — a test fails on any harness's name in it. 🔴 Every filesystem act goes through the workspace's `os.Root`, never a path string; `Resolve` is only the check that names a refusal (`fence_act_test.go` swaps a directory for a link between the two). The bytes cross in `internal/infra/gateway/files.go` (tus uploads through `go-tus`, ranged downloads).
- `internal/approvalops/` — a person's approval for the harness's own command on the local wire: `approvals.open`, `approvals.read` and `approvals.claim`, each bound to a request this companion delivered; the action never reaches a log line, only its length. `internal/infra/approvalsim/` — the stand-in hosts' approvals: one pending per conversation, a grant claimed once, and the platform's sentences.
- `internal/reconcile/` — the agent moving to another organization: before a connection's first ring and before each brief, the old organization's working folders are removed and the plugin restarted, the id kept in `$UFFICI_HOME/state/workspace-organization`. And the machine's housekeeping on the local wire: `conversations.status` relays Uffici's answer about the conversations a plugin holds, and `files.remove_folder` removes one conversation's working folder only when Uffici itself says it was deleted for good or is no longer the agent's, never while a request of it is open, and never on the plugin's word. Ids and closed words only in its log lines.
- `internal/waits/` — the one context-aware sleep every retry loop waits through.
- `internal/testwait/` — `Eventually`, the one bound a test waits for something that must happen; its test refuses a wait bounded by literal seconds in any test file, because a release's Check runs on a shared, loaded runner.
- `internal/pluginrun/` — a plugin that is its own process: started from the record's run step in its own process group, in the run step's environment only, restarted with a backoff, stopped as a group, rolled back when an upgrade never says hello; its state kept for the doctor. Knows no harness.
- `internal/procgroup/` — starting, signalling and stopping a process group, and a process's start time. `internal/statedir/` — `$UFFICI_HOME/state`, the one place the daemon leaves state for the doctor, and where it keeps the platform's feature list (`platform-features.json`) so a restart with no network still has it.
- `internal/logship/` — log lines on their way to Uffici: a tee beside stdout, a bounded ring that drops the oldest line rather than block, the plugin's `logs.push` op, and the shipper — its own connection, only while the control plane is idle, one push at a time.
- `internal/infra/logsim/` — the stand-in hosts' log side: a scriptable policy and every pushed batch recorded, which a `--once` run reports.
- `internal/build/` — the identity a release stamps into the binary.
- `internal/docs/` — the Markdown link guard.

The plugin repositories carry a **byte-identical copy** of `wire/v1/`; the copies are
held equal at the source.

## License

Apache-2.0 ([LICENSE](LICENSE), [NOTICE](NOTICE)).
