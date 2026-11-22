# Ownward

Personal information infrastructure owned by the user—not any intelligent entity—shared by intelligent entities of any present or future form, and continuously growing through use.

Ownward keeps the user's durable information assets independent from agents, models, indexes, protocols, and any one generation of its own kernel. External agents use one core to search, read, create, and update those assets; Ownward organizes their semantic relationships and keeps every derived representation rebuildable.

> Ownward is in first-version development. The repository does not yet publish a stable release.

## Architecture

```text
User <-> external agent <-> replaceable adapter <-> stable core contract
                                                       |
                                      +----------------+----------------+
                                      |                                 |
                              durable user assets              rebuildable derived state
```

External agents handle task conversations and semantic work. The embedded owner window lets the owner read original information, follow its relationships, write plain-text drafts, and control access directly. Both the window and the MCP adapter use the same authority; Ownward does not include an internal agent. Product intent, architecture invariants, and the exact first-version boundary are maintained in [docs](docs/README.md).

## Get and open Ownward

Ask an agent with permission to run local programs: **“Install and open Ownward.”**
The agent obtains a release for the device's operating system and processor,
verifies its published checksum, and runs the bundle's installation command.
The repository is still in development; an agent must not claim that an
unpublished release is available. Developers can build a complete bundle below.

For a new user, after confirming there is no existing information to resume:

```sh
<release>/bin/ownward install --new --open
```

For existing information, use `install --data-dir <existing-directory> --open`.
Use `ownward.exe` on Windows. Add `--desktop` only when a desktop entry is wanted.
The installer never grants the agent access to the information. It reports
newline-delimited `ownward.install/v1` JSON: `working`, `ready`, `needs_input`, or
`failed`, with the actual phase and a retry indication. A `needs_input` result is
not success; retain the current installation and resolve the stated decision.
Successful results include the installed executable's persistent path.

After installation, click **Ownward** in Start/search (Windows), your Applications
folder (macOS), or the application menu (Linux). The entry opens your information
in the default browser without an agent. A later agent can run the installed
executable with `owner-window`. Closing the page does not lose saved drafts.
The program also offers a first-use dialog when opened without arguments.
Linux desktop interaction requires a graphical session, `zenity`, and `xdg-open`;
headless devices retain command access and do not claim to display a browser.
No store account, paid registration, administrator installation or automatic
startup service is required.

Settings → restore results opens recovered information directly. Choosing it as
the daily default is a separate confirmation; existing connections and the
original information are retained. An unavailable selected directory is never
replaced by an empty library.

## Build

Requirements: Go 1.25. The first release target also requires the exact
EmbeddingGemma and llama.cpp artifacts pinned in
[the vector model selection](docs/research/vector-model-selection.md).

```sh
go test ./...
go run ./cmd/ownward-bundle \
  --model <embeddinggemma-300m-qat-Q8_0.gguf> \
  --runtime-archive <pinned-ownward-runtime.zip> \
  --legal-root third_party \
  --output bin/embedding
go run ./cmd/ownward-release \
  --build --version <version> \
  --embedding bin/embedding \
  --output dist/ownward-<os>-<arch>
```

Run release construction on the target platform. It seals the actual vector
bundle into the executable through a build overlay, leaving the source
composition unchanged, and writes a complete runnable bundle to
`dist/ownward-<os>-<arch>/` containing the matched executable
(`bin/ownward.exe` on Windows, `bin/ownward` on Linux/macOS) and
`bin/embedding/`. Windows releases use the GUI subsystem, preserving
automation streams while avoiding a console flash when clicked. Packaging
checks the platform, runtime executable and all distributed file hashes.

For Linux/macOS, build the pinned CPU runtime with Python, CMake, Ninja and a
C++17 compiler, then pass its receipt to the bundle builder:

```sh
python third_party/llama.cpp/build_portable_runtime.py \
  --source-archive <pinned-llama-source.tar.gz> --output .tmp/native-runtime
go run ./cmd/ownward-bundle \
  --model <embeddinggemma-300m-qat-Q8_0.gguf> \
  --runtime-archive .tmp/native-runtime/llama-b10488-ownward-<os>-<arch>.zip \
  --runtime-build .tmp/native-runtime/build-identity.json \
  --legal-root third_party --output bin/embedding
```

The model, source and allocation patch remain pinned. Each platform's artifact
identity is distinct; existing vector data must follow the normal migration and
rebuild rules. A successful cross-build alone does not qualify a release: run
the complete installation, desktop opening and real vector tests on the target.

## Bundled vector capability

The release bundle includes the model, runtime, Gemma terms and use restrictions,
model notice and modification statement, and the llama.cpp license. Packaging and
release validation bind those legal materials to the distributed model. Product
runtime validates only the model, inference runtime, and vector-space artifacts;
it does not create or require a per-install terms-confirmation record. If the
local vector runtime is unavailable, durable assets, stable reads, and non-vector
retrieval remain available while vector state stays visibly pending.

Open-world semantic organization is supplied through Ownward's separate semantic
work contract by the connected external agent. Ownward does not require an
additional model endpoint or API key and never replaces missing understanding
with content-specific heuristics.

An explicit `--data-dir` or existing connection selects its original store.
For new local calls, `--data-dir` takes precedence over `OWNWARD_DATA_DIR`, then
the saved daily selection, then the operating system's user configuration
directory. Clicking the system entry uses the saved selection regardless of
inherited environment variables. Never commit personal information assets.

## Use

Run the commands below from a built release directory (`dist/ownward-<os>-<arch>/`).
On Windows, use `bin/ownward.exe` instead of `bin/ownward`.

```sh
bin/ownward rules
bin/ownward setup
bin/ownward create --content "A durable piece of user information"
bin/ownward search --query "What should I remember?"
bin/ownward backup --output ownward-backup.zip
```

Open the owner window for an existing information store, with no agent connection required:

```sh
bin/ownward owner-window --data-dir <data-directory>
```

This opens a locally verified browser window using the existing shared service.
The five surfaces cover drafts, information, relationships, activity, and owner
controls. Closing the window leaves the information service running. The page
is embedded in the binary and requires no frontend build or external web assets.
See [the owner-window design and validation](docs/tasks/owner-window.md).

Run the MCP adapter with:

```sh
bin/ownward mcp
```

`mcp` is a connect-or-start stdio adapter: the first client starts one authenticated loopback
core for that data directory, and later clients connect to the same authoritative
core. Client exit does not create or destroy private product state. The MCP server
supplies agents with Ownward's collaboration rules; adapter-private prompts are not
required.

On a host that supports MCP form elicitation, the connector handles owner setup,
access approval and management confirmation inside the host, then resumes the
original operation. Credentials stay in the OS-protected connector store and never
enter tool results. Direct CLI use initializes the local owner with `setup`;
`recover-owner` restores that protected management connection. These local commands
belong to the trusted OS-user boundary. See [user control](docs/modules/information-control/README.md)
for authorization, revocation and forgetting guarantees.

### Codex integration

The Windows release is also a native Codex plugin. Install from its extracted
directory using Codex's normal plugin flow:

```sh
codex plugin marketplace add <release-directory>
codex plugin add ownward@ownward
```

Open Codex and review the Ownward hooks in its normal trust dialog. This
integration has been verified with Codex CLI 0.149.0; a host must support native
plugins, MCP tool hooks and MCP confirmation forms. An unsupported host or an
untrusted hook does not provide automatic material checking. `/hooks` shows the
enabled state. Configure this connection once, using the plugin instead of a
duplicate manual MCP entry.

The plugin supplies the existing tools and rules, remembers a bounded set of
recent source references, and checks them when work resumes or a new user turn
starts. Changed sources are reread in the original task; checks require no model
call and do not rescan the corpus. Full and fragment reads include explicit
clarification locations, so a current fragment cannot silently hide a correction
elsewhere in its source. See [information changes](docs/modules/information-change/README.md).

An opt-in Windows organization executor can continue organizing saved sources
outside the foreground conversation. It requires a separately verified resource
reservation and an explicit `OWNWARD_ORGANIZATION_PROFILE`; without it, the
existing write behavior is unchanged. See [executor setup and limits](docs/modules/information-change/README.md#可选组织执行器).
This path remains disabled by default pending the fast/deep feature's overall acceptance.

`OWNWARD_INFORMATION_USE_PATHS=v1` opts the connector into fast/deep retrieval
instructions. The existing agent chooses within its task; no extra
classifier call is added. Quick retrieval carries valid sources and accumulated
usage into deeper work when needed. The connector exposes `ownward_organize` for
sources required by the foreground task: it claims the pending work and returns
the materials for the caller to organize and submit; no background executor is
required. Remove the variable and reconnect to restore the original instructions;
saved data and completed organization are retained. See the [integration contract](docs/modules/information-use/README.md#可选快速取用与接续).

Local use needs no connection file. To select a remote information system, run
`bin/ownward.exe codex-configure --connection connection.json` from the release
directory, then reopen Codex. The file supplies public trust information only;
the existing connector handles authorization. Run `codex-configure` without
options to return to local use. Source references remain independent of location.

### Connect from another location

Install the Windows release on a user-controlled, reachable host. Run the installation
command with that host's administrator authorization; network ingress remains a
deployment responsibility. Installation reports local readiness, not Internet reachability.

```sh
ownward.exe service-install --data-dir <service-dir> --endpoint https://ownward.example:8443 --listen :8443 --output source.json
ownward.exe service-invite --data-dir <service-dir> --output connection.json
```

On the agent's host, configure the MCP stdio command as
`ownward.exe connect --connection connection.json`. Only the connector binary is
needed there. For the first management connection, run
`ownward.exe service-approve --data-dir <service-dir>` on the service host, compare
the marker displayed on the requesting host, then approve with
`--id <request-id> --marker <marker> --approve`. Subsequent connections and decisions
use the trusted agent host's `ownward_connect` tool and MCP confirmation form.
Connection files contain public trust information, never credentials; deliver them
through a channel the user controls.

To move, install the same release at an empty destination with
`service-install --data-dir <new-dir> --endpoint <new-https-address> --receive-from source.json --output destination.json`.
The trusted agent host's `ownward_migrate` tool accepts that destination descriptor
and handles confirmation, transfer and continuation. It preserves assets, grants,
valid organization results and unfinished operations without model calls. The old
service permanently stops serving data before the destination activates. If a device
missed the location handoff, retain its original `--connection` file and add
`--location destination.json`; its existing identity and permissions remain intact.

The OS service restarts after failure; rerunning the identical installation command
resumes a partial installation. `service-recover --data-dir <service-dir>` restores
the protected local management entry. See [access and migration](docs/modules/access/README.md)
for interruption, cancellation and cleanup guarantees.

## Verify

```sh
gofmt -l $(git ls-files '*.go')
go vet ./...
go test ./...
go build ./...
python benchmarks/acceptance/suite/run.py check
python benchmarks/acceptance/suite/run.py self-check
```

To verify production-scale storage against a release bundle built with `--version COMMIT_SHA` under [Build](#build), pass its sealed executable inside `dist/ownward-<os>-<arch>/` (`bin/ownward.exe` on Windows, `bin/ownward` on Linux/macOS):

```sh
go run ./cmd/ownward-production-storage --binary dist/ownward-<os>-<arch>/bin/ownward --candidate COMMIT_SHA --workspace .tmp/production-storage --output production-storage-report.json
```

Optional Codex settings for repository development are documented in [the development configuration](.codex/README.md).

The [Ownward Acceptance Suite v1](benchmarks/acceptance/suite/README.md) binds one core-frontier optimization loop and exactly three evidence layers to the same release candidate: a deterministic core baseline, the fixed Ownward product dataset, and the pinned official cleaned LongMemEval-S benchmark. Historical harnesses are not independent completion gates.

See [Contributing](CONTRIBUTING.md), [Security](SECURITY.md), and the [Apache 2.0 license](LICENSE).
