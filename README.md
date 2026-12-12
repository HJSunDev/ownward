# Ownward

Ownward is a local information store for people who use more than one agent. Save a decision, a correction or a lesson in one session and verify the original evidence in another. Your information stays separate from the model, search indexes and host application.

> Ownward is in first-version development focused on the Layer-1 Core Memory Engine. The repository does not yet publish a stable binary release.

## Architecture

```text
User <-> external agent / host <-> local MCP connector <-> Core Memory Engine
                                                                       |
                                                      +----------------+----------------+
                                                      |                                 |
                                              durable user assets              rebuildable derived state
                                        (chunks, originals, links,        (lexical postings, 512-d vectors,
                                         epochs, purge barriers)           grounded semantic graph)
```

Agents handle reasoning and decide what evidence to use. A write publishes the text, explicit links and lexical index together. Search and navigation can use them immediately. Local vectors for short notes and windows of longer documents are generated separately.

Product intent, architecture invariants, and the first-version delivery boundary are maintained in [docs](docs/README.md).

## Build

Build with Go 1.25. For a complete release, use the pinned EmbeddingGemma model and runtime listed in [vector model selection](docs/research/vector-model-selection.md).

```sh
go test ./...
go run ./cmd/ownward-bundle \
  --model <embeddinggemma-300m-qat-Q8_0.gguf> \
  --runtime-archive <pinned-ownward-runtime.zip> \
  --legal-root third_party \
  --output dist/isolated-vector-bundle
go run ./cmd/ownward-release \
  --build --version <release-identity> \
  --embedding dist/isolated-vector-bundle \
  --output dist/ownward-<os>-<arch>
```

Run release construction on the target platform. It seals the verified vector bundle into the executable via a build overlay, leaving the repository's tracked composition manifest clean, and outputs a self-contained directory `dist/ownward-<os>-<arch>/` containing `bin/ownward` (`bin/ownward.exe` on Windows), `bin/embedding/`, `LICENSE`, and `README.md`.

On Windows the CLI runs in the console. Ownward starts the shared service and local model server in the background without opening additional console windows.

For Linux and macOS, build the pinned CPU runtime with Python, CMake, Ninja and a C++17 compiler. Pass the build receipt to `ownward-bundle`.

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

The release includes the quantized model, the `llama.cpp` server, third-party notices, terms and licenses. The build verifies the bundle and the runtime checks its identity. If vector inference is temporarily unavailable, exact reads, durable writes, lexical search and explicit links remain usable. Check `vector_degraded` on search results.

Choose a library with `--data-dir` or set `OWNWARD_DATA_DIR`. The command-line flag takes precedence. Without either setting Ownward uses the current account's default library. Keep personal data and exported backups out of the repository.

## Use

Run commands from an extracted release directory (`dist/ownward-<os>-<arch>/`). On Windows, use `bin/ownward.exe`.

### Connect an MCP agent host

Configure a standard MCP stdio host to launch the executable. Use absolute paths in the host configuration.

```sh
bin/ownward mcp
```

To connect to a specific library, include its directory.

```sh
bin/ownward mcp --data-dir <data-directory>
```

The first connection starts a loopback service for that directory. Sessions share one SQLite writer and one local inference runtime. Point every session that should share information at the same absolute directory. Use a separate empty directory for tests.

Start with `ownward_rules`. The default connection exposes twelve tools.

| Goal | Tools | What to check |
| --- | --- | --- |
| Save or revise | `ownward_create`, `ownward_create_batch`, `ownward_update` | Save the ID and revision. Supply `expected_revision` for an update. Use `patches` for local edits and `keep_original` to retain the original. Retry a write with the same `client_operation_id` and unchanged arguments. |
| Locate and verify | `ownward_search`, `ownward_read`, `ownward_check` | A hit marked `usable_directly` carries the text and its `basis`. Otherwise read the source. Check saved bases before reuse and read outstanding corrections even when the base is unchanged. |
| Explore | `ownward_navigate`, `ownward_evidence_search`, `ownward_evidence_read` | Follow complete relations, including conditions. Use evidence search inside a known source and read the original passages together. An incomplete result leaves material unexamined. |
| Manage retention | `ownward_curate`, `ownward_purge` | Prefer reversible changes for everyday cleanup. Confirm the exact scope of any permanent erasure with the user. |

For example, save a short note with `ownward_create` using `{"content":"Project Atlas review starts at 14:00."}`. Search with `{"query":"Atlas review"}`. If the time changes, read the note and use its current revision to update it. To preserve a historical statement and add a qualification, create a separate note with an explicit `qualifies` relation to the original.

For long sources, keep the same query and pass `next_cursor` as `cursor` for another evidence search. Stop automatic follow-ups after eight seconds for the same information need and report any missing evidence. For reading and navigation, use the returned `continuation` and any requested fields in `resume_requires`. If the source changes, locate the passage again.

### Reversible changes and permanent erasure

Use `ownward_curate` with `quiet` to reduce broad search visibility and `normal` to undo it. Use `remove` to move an item out of active use. Search with `scope: "archived"` to find it. For `restore`, supply the current revision and the matching `expected_archive_op`.

Use `ownward_purge` only for permanent erasure that the user has explicitly authorized. Verify the target, revision and scope before sending `action: "execute"`.

| Scope | Effect |
| --- | --- |
| `asset` | Permanently removes the entire item, including the retained original. |
| `history` | Keeps the current text. Permanently removes the original saved with `keep_original` and old-version remnants. If the user still wants the original, do not run this operation. |
| `span_redact` | Erases the specified text. Check matches in both the current text and any retained original before submitting. |

Save the returned operation ID. While the state is `cleaning`, use `action: "status"` with that ID. Report completion only at `completed`. Previously exported backups are separate copies.

### Optional semantic worker

Start a separate connection with `bin/ownward mcp --role semantic-worker --data-dir <absolute-directory>`. This exposes `ownward_semantic_jobs`, `ownward_semantic_work`, `ownward_semantic_submit` and `ownward_semantic_submit_batch`. The worker claims a job, reads all required pages, then submits a result tied to that work. Keep this role separate from the default connection. External organization is optional. Choose a trusted executor before sharing any material with it.

### Command-line operations

Use the CLI for service and storage operations. Use an empty target directory for a restore. The original library and restored library have separate runtime identities.

```sh
bin/ownward version
bin/ownward maintain --data-dir <library>
bin/ownward rebuild --data-dir <library>
bin/ownward rebuild --status --data-dir <library>
bin/ownward backup --data-dir <library> --output <new-backup.zip>
bin/ownward restore --data-dir <empty-directory> --backup <backup.zip>
bin/ownward stop --data-dir <library>
```

When the matching service is running, maintenance, rebuild and backup use that writer. A rebuild derives a new generation from authoritative assets. Check its status after an interruption. Run `rebuild` to resume or `rebuild --cancel` to discard the unfinished generation. `mcp-http` starts the local service explicitly. Ordinary stdio clients can let `mcp` start it automatically.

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

Run the full process-tree resource check on Windows. Build with a frozen lowercase 40- or 64-hex identity as the version. Use the same identity for both checks and empty workspaces on a non-system drive.

For offline verification, start with a clean process environment. Leave `OWNWARD_ORGANIZATION_ENDPOINT` and `OWNWARD_ORGANIZATION_COMMAND` unset. The data directory selects the library and does not disable external executors. The benchmark harness strips inherited organization settings from its isolated child processes. Measure writes, reads and navigation separately under both idle and concurrent workloads.

```sh
go run ./cmd/ownward-production-storage \
  --binary <release-dir>/bin/ownward \
  --candidate <release-identity> \
  --workspace <empty-temp-dir>/prod-storage \
  --output <empty-temp-dir>/production-storage-report.json

python benchmarks/acceptance/suite/adapters/product_resource/verify.py \
  --package <release-dir> \
  --candidate <release-identity> \
  --production-storage-report <empty-temp-dir>/production-storage-report.json \
  --workspace <empty-temp-dir>/resource-ws \
  --evidence-dir <empty-temp-dir>/resource-evidence \
  --output <empty-temp-dir>/delivery-resource-report.json
```

Optional Codex workspace development settings are documented in [the development configuration](.codex/README.md). The [Ownward Acceptance Suite v1](benchmarks/acceptance/suite/README.md) defines the core-frontier loop and three formal evidence layers.

See [Contributing](CONTRIBUTING.md), [Security](SECURITY.md), and the [Apache 2.0 license](LICENSE).
