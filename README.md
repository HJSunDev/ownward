# Ownward

Personal information infrastructure owned by the user—not any intelligent entity—shared by intelligent entities of any present or future form, and continuously growing through use.

Ownward keeps the user's durable information assets independent from agents, models, indexes, protocols, and any one generation of its own kernel. External agents connect through a stable contract to create, update, search, navigate, verify, and read those assets; Ownward maintains deterministic lexical indexes, bundled local CPU vector representations, and grounded semantic relationships while keeping every derived representation rebuildable from the authoritative assets alone.

> Ownward is in first-version development focused on the Layer-1 Core Memory Engine. The repository does not yet publish a stable binary release.

## Architecture

```text
User <-> external agent / host <-> local MCP or CLI adapter <-> Core Memory Engine
                                                                       |
                                                      +----------------+----------------+
                                                      |                                 |
                                              durable user assets              rebuildable derived state
                                        (chunks, originals, links,        (lexical postings, 512-d vectors,
                                         epochs, forget barriers)          grounded semantic graph)
```

External agents handle task reasoning and open-world semantic understanding; Ownward never embeds a task-answering LLM inside its kernel. Foreground writes commit durable chunks, explicit relations (including `qualifies` corrections), and deterministic lexical postings in one SQLite transaction (`0 ms` immediate lexical visibility) without blocking on model inference. Short-text local vectors (`<= 320` UTF-8 bytes) and multi-source semantic organization continue asynchronously or on demand within a strict `20 MiB` in-process memory budget and `<= 270 MiB` full process-tree RSS ceiling (including `llama-server`).

Product intent, architecture invariants, and the first-version delivery boundary are maintained in [docs](docs/README.md).

## Build

Requirements: Go 1.25. Building a complete release package also requires the pinned EmbeddingGemma (`embeddinggemma-300m-qat-Q8_0.gguf`) and `llama.cpp` runtime artifacts documented in [the vector model selection](docs/research/vector-model-selection.md).

```sh
go test ./...
go run ./cmd/ownward-bundle \
  --model <embeddinggemma-300m-qat-Q8_0.gguf> \
  --runtime-archive <pinned-ownward-runtime.zip> \
  --legal-root third_party \
  --output dist/isolated-vector-bundle
go run ./cmd/ownward-release \
  --build --version <commit-sha-or-semver> \
  --embedding dist/isolated-vector-bundle \
  --output dist/ownward-<os>-<arch>
```

Run release construction on the target platform. It seals the verified vector bundle into the executable via a build overlay, leaving the repository's tracked composition manifest clean, and outputs a self-contained directory `dist/ownward-<os>-<arch>/` containing `bin/ownward` (`bin/ownward.exe` on Windows), `bin/embedding/`, `LICENSE`, and `README.md`.

Windows builds use the standard console subsystem so interactive terminal workflows (`ownward forget --approve`) work natively in PowerShell and Windows Terminal, while background child processes spawned by Ownward (`mcp-http` and `llama-server.exe`) run detached with hidden windows (`CREATE_NO_WINDOW` / `HideWindow`) so GUI agent hosts never flash console popups.

For Linux/macOS, build the pinned CPU runtime with Python, CMake, Ninja, and a C++17 compiler, then pass its build receipt to `ownward-bundle`:

```sh
python third_party/llama.cpp/build_portable_runtime.py \
  --source-archive <pinned-llama-source.tar.gz> --output .tmp/native-runtime
go run ./cmd/ownward-bundle \
  --model <embeddinggemma-300m-qat-Q8_0.gguf> \
  --runtime-archive .tmp/native-runtime/llama-b10488-ownward-<os>-<arch>.zip \
  --runtime-build .tmp/native-runtime/build-identity.json \
  --legal-root third_party --output dist/isolated-vector-bundle
```

## Bundled vector capability

The release bundle ships the quantized EmbeddingGemma model, `llama.cpp` inference server, Gemma terms and use restrictions, model notice and modification statement, and the `llama.cpp` license. Packaging and release validation verify every SHA-256 digest and legal-material binding; runtime startup checks technical artifact integrity without writing per-install confirmation files.

If the local vector runtime is temporarily unavailable or a warm query exceeds the `450 ms` query-embedding sub-timeout, durable writes, exact reads, and deterministic lexical + graph retrieval remain available with `vector_degraded: true`. Open-world semantic organization for longer or cross-source assets is supplied through Ownward's semantic work contract (`ownward_semantic_jobs`, `ownward_semantic_work`, `ownward_semantic_submit`) by the connected external agent or an optional host executor—no separate API key is required for core memory use.

For local calls, `--data-dir` takes precedence over `OWNWARD_DATA_DIR`, then any existing read-only daily store binding, then the OS user configuration directory. Never commit personal information directories or backups.

## Use

Run commands from an extracted release directory (`dist/ownward-<os>-<arch>/`). On Windows, use `bin/ownward.exe`.

### Connect an MCP agent host

Configure your MCP client (including standard `capabilities: {}` stdio hosts) to launch:

```sh
bin/ownward mcp
```

Or target an explicit store directory:

```sh
bin/ownward mcp --data-dir <data-directory>
```

`ownward mcp` is a zero-setup, connect-or-start stdio connector:
- On first connection to a data directory, it automatically starts a single loopback `mcp-http` daemon (`127.0.0.1:0`) for that store and proxies requests over loopback HTTP. Multiple concurrent agent sessions share the same single-writer SQLite engine and warm `llama-server` process.
- Same-OS-user isolation uses two separate 256-bit random tokens under `<data-dir>/runtime/` protected by explicit OS permissions (`0700/0600` on POSIX, current-user protected DACL on Windows): `mcp-service.json` (`bearer_token` loaded by `ownward mcp` for normal read/write/search/organization and non-destructive forget proposals) and `mcp-control.json` (`control_token` reserved exclusively for local CLI `forget --approve/--decline`, `backup`, `maintain`, and `rebuild`). No manual `setup` step, OS credential popup, or MCP Elicitation form is required.
- Short, unambiguous search hits (`<= 512` characters, `<= 1,536` UTF-8 bytes, top-8 on the page, and free of external `qualifies` corrections) return `usable_directly: true` with full authoritative content, `revision`, and a verifiable `basis` in a single tool round within a `<= 48,000`-character envelope. Longer or qualified records return `usable_directly: false` with `clarifications`, `srch1:` pagination cursors, and stateless `nav3:` graph navigation cursors for multi-step exploration.

### Command-line operations

When a shared `mcp-http` daemon is active for the target directory, CLI commands automatically delegate to it; otherwise they open the store directly under the exclusive `assets/.ownward.lock` file lock:

```sh
bin/ownward rules
bin/ownward create --content "User coffee preference: iced Americano, no sugar, no caffeine after 15:00"
bin/ownward search --query "coffee preference"
bin/ownward read --id <asset-id>
bin/ownward update --id <asset-id> --revision 1 --content "Updated preference..." --keep-original
bin/ownward check --basis <basis-token>
bin/ownward maintain
bin/ownward rebuild
bin/ownward backup --output ownward-backup.zip
bin/ownward restore --data-dir <new-empty-dir> --backup ownward-backup.zip
```

### Auditable two-phase forgetting

Permanent whole-asset deletion never executes from an unverified agent tool call alone:
1. An agent calls `ownward_forget_request` with verified `(id, expected_revision)` targets, recording a non-destructive proposal (`awaiting_owner_confirmation`) and returning an authoritative content preview. Proposed assets remain 100% live and readable.
2. The user reviews the authoritative preview and enters the printed verification code in a real interactive terminal (TTY):
   ```sh
   bin/ownward forget --data-dir <data-directory> --approve <operation-id>
   ```
   (Use `--decline <operation-id>` to reject.) `ownward forget --approve` verifies or launches the background `mcp-http` daemon before committing the durable stop-use barrier, then returns immediately while the daemon finishes erasing chunks, originals, derived indexes, and controlled copies in the background (`ownward_forget_status` / `bin/ownward forget --status <operation-id>`).

### Migrating legacy `v1` stores

Existing `sqlite_format = 1` stores upgrade in place under an exclusive pre-candidate isolation barrier (`migrating-v2` -> copy-on-write conversion & verification -> atomic `storage.json` switch -> source cleanup):

```sh
bin/ownward migrate --data-dir <v1-data-directory>
```

If a legacy `v1` store or backup contains unpublished drafts (`owner_drafts > 0`), `migrate` and `restore` block by default to prevent silent data loss; export them first with `bin/ownward export-drafts --data-dir <v1-dir> --output <export-dir>`, then pass `--drop-drafts --draft-export <export-dir>/export-manifest.json`. To fork a frozen or retired legacy archive under a fresh identity, pass `--new-system-id` to `restore`.

### Codex integration

The Windows release includes a native Codex plugin. Configure local plugin descriptors with `bin/ownward.exe codex-configure` if needed, then add from the release directory:

```sh
codex plugin marketplace add <release-directory>
codex plugin add ownward@ownward
```

After enabling hooks in Codex's trust dialog, the plugin tracks a bounded working set of recent `basis` references and runs zero-model `ownward_check` verification when resuming sessions or starting new turns. See [information changes](docs/modules/information-change/README.md).

Optional host-side extensions:
- `OWNWARD_INFORMATION_USE_PATHS=v1`: adds fast/deep retrieval continuation guidance (`ownward_organize`) to the Codex connector; see [information-use integration](docs/modules/information-use/README.md#可选快速取用与接续).
- `OWNWARD_ORGANIZATION_PROFILE=<abs-path-to-profile.json>`: opts the Windows Codex connector into a resource-bounded background Codex App Server semantic executor; without it, core writes, reads, lexical search, and local short-text vectors work standalone with zero external model calls. See [optional organization executor](docs/modules/information-change/README.md#可选组织执行器).

## Verify

```sh
go run ./cmd/ownward-composition verify
gofmt -l $(git ls-files '*.go')
go mod verify
go vet ./...
go test ./...
go build ./...
python benchmarks/acceptance/suite/run.py check
python benchmarks/acceptance/suite/run.py self-check
```

To verify `20,000`-asset production storage and full process-tree delivery resource gates against a release bundle built with `--version <40-hex-commit-sha>` in an isolated directory:

```sh
go run ./cmd/ownward-production-storage \
  --binary <release-dir>/bin/ownward \
  --candidate <40-hex-commit-sha> \
  --workspace <empty-temp-dir>/prod-storage \
  --output <empty-temp-dir>/production-storage-report.json

python benchmarks/acceptance/suite/adapters/product_resource/verify.py \
  --package <release-dir> \
  --candidate <40-hex-commit-sha> \
  --production-storage-report <empty-temp-dir>/production-storage-report.json \
  --workspace <empty-temp-dir>/resource-ws \
  --evidence-dir <empty-temp-dir>/resource-evidence \
  --output <empty-temp-dir>/delivery-resource-report.json
```

Optional Codex workspace development settings are documented in [the development configuration](.codex/README.md). The [Ownward Acceptance Suite v1](benchmarks/acceptance/suite/README.md) defines the core-frontier loop and three formal evidence layers.

See [Contributing](CONTRIBUTING.md), [Security](SECURITY.md), and the [Apache 2.0 license](LICENSE).
