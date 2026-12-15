# 从源码构建 Ownward · Build and verify

已有完整程序包可直接看[使用指南](../delivery/package-guide.md)。从源码构建请在目标平台上使用 Go 1.25，在仓库根目录运行命令。程序需要匹配的向量模型、运行时和许可文件。

Run these commands from the repository root on the target platform with Go 1.25. A standalone Go binary still needs the matching model, runtime and notices. If you have the complete package, skip to the [user guide](../delivery/package-guide.md).

## 1. 准备输入 · Inputs

已有本平台的完整向量包时，把它放在 `dist/isolated-vector-bundle/`，使清单位于 `dist/isolated-vector-bundle/manifest.json`，直接到[第 3 步](#package)。与本版本匹配的 Ownward 程序包中，向量包就是整个 `bin/embedding/` 目录。

If you have a compatible vector bundle for this platform, place it in `dist/isolated-vector-bundle/` with `manifest.json` at its root. Skip to [step 3](#package). A matching Ownward package contains the entire bundle under `bin/embedding/`.

**只有源码时，先核对平台要求。** Windows x64 还需要项目锁定的运行时 ZIP。仅凭仓库源码和上游下载无法完成这一步。Linux 和 macOS 可以从下表所列的源码构建运行时。

**Check the platform requirements before downloading.** Windows x64 needs the exact Ownward runtime ZIP in addition to the source. The repository and upstream downloads alone are insufficient. On Linux and macOS you can build the runtime from the source archive below.

按平台准备两份文件，存入 `.tmp/inputs/`。保留下表中的文件名。

Save the two inputs for your platform in `.tmp/inputs/` using the filenames below.

| 平台 / Platform | 文件 / File | 来源 / Source |
| --- | --- | --- |
| 全部 / All | `embeddinggemma-300m-qat-Q8_0.gguf` | [EmbeddingGemma 300M Q8_0](https://huggingface.co/ggml-org/embeddinggemma-300m-qat-q8_0-GGUF/tree/main) |
| Windows x64 | `ownward-pinned.zip` | Ownward 定制运行时，见[校验值 / Required SHA-256](../../internal/embedding/builder.go) |
| Linux / macOS | `llama.cpp-b10488.tar.gz` | [llama.cpp b10488 · 9d77fa172](https://codeload.github.com/ggml-org/llama.cpp/tar.gz/9d77fa172) |

请查看 [Gemma 使用条款](../../third_party/embeddinggemma/GEMMA_TERMS_OF_USE.md)和[用途限制](../../third_party/embeddinggemma/USE_RESTRICTIONS.md)。组包时会校验模型和运行时的 SHA-256。

Review the [Gemma terms](../../third_party/embeddinggemma/GEMMA_TERMS_OF_USE.md) and [use restrictions](../../third_party/embeddinggemma/USE_RESTRICTIONS.md). The bundle builder checks the SHA-256 hashes of the model and runtime.

## 2. 按平台构建向量包 · Build the vector bundle

只选本机对应的一组命令。使用新的输出路径，保留已有程序和资料。

Choose your platform below. Use fresh output directories. Keep existing installations and data separate.

### Windows x64 · PowerShell

将可信来源的 Ownward 运行时 ZIP 另存为 `.tmp/inputs/ownward-pinned.zip`。组包工具按整个 ZIP 校验。上游 Windows CPU 包和[本地编译脚本](../../third_party/llama.cpp/build_runtime.py)直接生成的 ZIP 都无法通过当前校验。

Save the trusted Ownward runtime archive as `.tmp/inputs/ownward-pinned.zip`. The builder checks the entire ZIP. Both the upstream Windows CPU package and the archive produced by the current [local build script](../../third_party/llama.cpp/build_runtime.py) fail this check.

```powershell
go run ./cmd/ownward-bundle `
  --model .tmp/inputs/embeddinggemma-300m-qat-Q8_0.gguf `
  --runtime-archive .tmp/inputs/ownward-pinned.zip `
  --legal-root third_party `
  --output dist/isolated-vector-bundle
```

### Linux / macOS · Bash

需要 Python 3、CMake、Ninja 和支持 C++17 的编译器。[本机构建脚本](../../third_party/llama.cpp/build_portable_runtime.py)支持 amd64 和 arm64。请使用上表中短提交号 `9d77fa172` 对应的压缩包。脚本核对源码摘要并应用[输出缓冲补丁](../../third_party/llama.cpp/embedding-allocation.patch)。运行时 ZIP 和构建记录必须来自同一次构建。

Use Python 3, CMake, Ninja and a C++17 toolchain. The [native build script](../../third_party/llama.cpp/build_portable_runtime.py) targets amd64 and arm64. Use the exact archive linked above for the short commit ID `9d77fa172`. The script checks its hash and applies the [allocation patch](../../third_party/llama.cpp/embedding-allocation.patch). Supply the archive and build receipt produced by the same run.

```bash
python3 third_party/llama.cpp/build_portable_runtime.py \
  --source-archive .tmp/inputs/llama.cpp-b10488.tar.gz \
  --output .tmp/native-runtime
```

```bash
platform="$(go env GOOS)-$(go env GOARCH)"
go run ./cmd/ownward-bundle \
  --model .tmp/inputs/embeddinggemma-300m-qat-Q8_0.gguf \
  --runtime-archive ".tmp/native-runtime/llama-b10488-ownward-${platform}.zip" \
  --runtime-build .tmp/native-runtime/build-identity.json \
  --legal-root third_party \
  --output dist/isolated-vector-bundle
```

<a id="package"></a>
## 3. 组包并确认版本 · Package and check the version

选择一组命令。组包会把本平台的向量包信息写入可执行文件，保留仓库原有的组合清单。试用版本名为 `local`，包内的 `README.md` 是可离线阅读的使用指南。

Choose one command below. It embeds the platform bundle identity without changing the tracked composition manifest. The trial build uses version `local` and includes the standalone user guide as `README.md`.

**PowerShell**

```powershell
go run ./cmd/ownward-release --build --version local `
  --embedding dist/isolated-vector-bundle `
  --readme docs/delivery/package-guide.md `
  --output dist/ownward-windows-amd64
```

**Bash**

```bash
go run ./cmd/ownward-release --build --version local \
  --embedding dist/isolated-vector-bundle \
  --readme docs/delivery/package-guide.md \
  --output "dist/ownward-$(go env GOOS)-$(go env GOARCH)"
```

进入生成的 `dist/ownward-<os>-<arch>/`。Windows 运行 `bin/ownward.exe version`，Linux 和 macOS 运行 `./bin/ownward version`，预期输出 `local`。保留整个目录，再按[接入步骤](../../README.md#use)用空目录试一次。

From the generated `dist/ownward-<os>-<arch>/`, run `bin/ownward.exe version` on Windows or `./bin/ownward version` on Linux and macOS. Expect `local`. Keep the directory intact and [connect an agent](../../README.en.md#use) to an empty library.

## 开发验证 · Developer checks

在仓库根目录运行，确保 `python` 指向 Python 3。离线验证使用独立的测试目录和账户环境，勿设置 `OWNWARD_ORGANIZATION_ENDPOINT` 或 `OWNWARD_ORGANIZATION_COMMAND`。仅指定 `--data-dir` 无法关闭外部执行器。

Use Python 3 for the commands below. For offline tests, isolate the account and library and leave `OWNWARD_ORGANIZATION_ENDPOINT` and `OWNWARD_ORGANIZATION_COMMAND` unset. A separate data directory alone does not disable external executors.

```sh
gofmt -l $(git ls-files '*.go')
go mod verify
go vet ./...
go test ./...
go build ./...
python benchmarks/acceptance/suite/run.py check
python benchmarks/acceptance/suite/run.py self-check
```

`go run ./cmd/ownward-composition verify` 校验仓库中锁定的组合和对应平台制品。其他平台组包时，`ownward-release --build` 会按本机制品重新封存。

Use `go run ./cmd/ownward-composition verify` to check the tracked composition against its pinned artifacts. For another platform, `ownward-release --build` seals that platform's bundle during the build.

<details>
<summary>Windows 正式存储和资源核验 · Windows release checks</summary>

使用冻结候选的 40 或 64 位小写十六进制标识，替换第 3 步的 `local`，重新组包到新目录。两次验证使用同一候选和同一程序包，并在非系统盘准备独立空目录。分别核对空闲、后台推理及重建并发期间的读写、检索和导航。

Replace `local` in step 3 with the frozen candidate's 40- or 64-character lowercase hexadecimal identity and build into a fresh directory. Use that same identity and package for both checks. Use empty workspaces on a non-system drive. Also measure reads, writes, search and navigation at idle and during inference and rebuilds.

先把 `$package` 和 `$work` 设为实际的发布目录和空工作目录。以下路径仅为示例。

Set `$package` and `$work` to your release and empty workspace. The paths below are examples.

```powershell
$package = "D:/OwnwardRelease"
$work = "D:/OwnwardChecks"
$candidate = & "$package/bin/ownward.exe" version

go run ./cmd/ownward-production-storage `
  --binary "$package/bin/ownward.exe" --candidate $candidate `
  --workspace "$work/storage" --output "$work/production-storage.json"

python benchmarks/acceptance/suite/adapters/product_resource/verify.py `
  --package $package --candidate $candidate `
  --production-storage-report "$work/production-storage.json" `
  --workspace "$work/resources" --evidence-dir "$work/evidence" `
  --output "$work/delivery-resource.json"
```

</details>

[验收体系 / Acceptance suite](../../benchmarks/acceptance/suite/README.md) · [交付定义 / Release criteria](../delivery/first-version-delivery-definition.md) · [Codex 开发配置 / Development settings](../../.codex/README.md)
